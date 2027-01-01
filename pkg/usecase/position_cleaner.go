package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/market"
	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/position"
)

type CleanableTarget interface {
	ForceExit()
	GetSymbolCode() string
	GetActiveOrders() []*order.Order
}

// OrderCancelStateUpdater は GetActiveOrders() がクローンを返す実装において、
// ドメイン本体の実注文状態をスレッドセーフに更新するためのオプションインターフェースです。
type OrderCancelStateUpdater interface {
	MarkOrderCancelSent(orderID string, sentAt time.Time)
	CancelPendingOrder(orderID string)
}

// PositionCleaner はシステムの起動・強制撤退・終了時に、不要な建玉を強制決済してお掃除するアプリケーションサービスです。
type PositionCleaner struct {
	targets          []CleanableTarget
	marketGateway    market.MarketGateway
	mu               sync.Mutex
	canceledOrderIDs map[string]bool
	cancelWait       time.Duration
	startupWait      time.Duration
	retryWait        time.Duration
	orderInterval    time.Duration
}

func NewPositionCleaner(targets []CleanableTarget, marketGateway market.MarketGateway) *PositionCleaner {
	return &PositionCleaner{
		targets:          targets,
		marketGateway:    marketGateway,
		canceledOrderIDs: make(map[string]bool),
		cancelWait:       1 * time.Second,
		startupWait:      3 * time.Second,
		retryWait:        10 * time.Second,
		orderInterval:    200 * time.Millisecond,
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// CleanupOnStartup は起動時に残存している「注文」と「建玉」をすべてクリーンアップします
func (c *PositionCleaner) CleanupOnStartup(ctx context.Context) error {
	slog.Info("🧹 起動時のシステム状態チェックを開始します...")

	// 1. 未約定の注文をすべてキャンセル
	slog.Info("🔍 未約定注文の確認...")
	canceledAny := false
	ords, err := c.marketGateway.GetOrders(ctx)
	if err != nil {
		slog.Warn("⚠️ 注文取得エラー (スキップします)", slog.Any("error", err))
	} else {
		for _, o := range ords.Orders {
			if !o.IsCompleted() && o.Symbol != "" {
				slog.Info("🛑 前回の残存注文をキャンセルします",
					slog.String("symbol", o.Symbol),
					slog.String("action", string(o.Action)),
					slog.Float64("price", o.OrderPrice),
					slog.String("orderID", o.ID),
				)
				if err := c.marketGateway.CancelOrder(ctx, o.ID); err != nil {
					slog.Error("❌ キャンセル失敗", slog.String("orderID", o.ID), slog.Any("error", err))
				} else {
					canceledAny = true
				}
			}
		}
	}

	// キャンセルした返済注文による建玉拘束（HoldQty）の解除が反映されるのを待機
	if canceledAny {
		if err := sleepWithContext(ctx, c.cancelWait); err != nil {
			return err
		}
	}

	// 2. 建玉の強制決済
	slog.Info("🔍 残存建玉の確認...")
	initialPositions, err := c.marketGateway.GetPositions(ctx, order.PRODUCT_MARGIN)
	if err != nil {
		return fmt.Errorf("建玉取得エラー: %w", err)
	}

	cleaned := false
	for _, pos := range initialPositions {
		if pos.LeavesQty <= 0 {
			continue
		}
		closeableQty := pos.CloseableQty()
		if closeableQty <= 0 {
			slog.Info("⏳ 建玉は全量拘束中のため新規返済をスキップし反映を待機します",
				slog.String("symbol", pos.Symbol),
				slog.String("holdID", pos.ExecutionID),
				slog.Float64("leaves_qty", pos.LeavesQty),
				slog.Float64("hold_qty", pos.HoldQty),
			)
			cleaned = true
			continue
		}

		slog.Warn("🔥 前回の残存建玉を発見。成行で強制決済します",
			slog.String("symbol", pos.Symbol),
			slog.Float64("closeable_qty", closeableQty),
			slog.Float64("leaves_qty", pos.LeavesQty),
			slog.Float64("hold_qty", pos.HoldQty),
		)

		ord := buildForceExitOrder(pos, closeableQty)

		updatedOrder, err := c.marketGateway.SendOrder(ctx, order.SendOrderInput{Order: ord})
		if err != nil {
			return fmt.Errorf("強制決済の発注エラー (%s): %w", pos.Symbol, err)
		}
		ord = updatedOrder
		cleaned = true
	}

	if cleaned {
		slog.Info("⏳ クリーンアップの約定処理を待機中 (3秒)...")
		if err := sleepWithContext(ctx, c.startupWait); err != nil {
			return err
		}

		finalPositions, err := c.marketGateway.GetPositions(ctx, order.PRODUCT_MARGIN)
		if err != nil {
			return fmt.Errorf("最終確認での建玉取得エラー: %w", err)
		}
		for _, pos := range finalPositions {
			if pos.LeavesQty > 0 {
				return fmt.Errorf("🚨 クリーンアップ後も建玉が残っています (%s: %f株)。手動で確認してください", pos.Symbol, pos.LeavesQty)
			}
		}
		slog.Info("✅ クリーンアップ完了。システムはノーポジションから開始します")
	} else {
		slog.Info("✅ 残存建玉はありません。クリーンな状態で起動します")
	}

	return nil
}

// CleanAllPositions は強制撤退・終了時に全スナイパーを撤収させ、ノーポジになるまで見届けます
func (c *PositionCleaner) CleanAllPositions(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	slog.Warn("🚨 全スナイパーに緊急撤退命令を出します...")

	for _, s := range c.targets {
		s.ForceExit()
		updater, hasUpdater := s.(OrderCancelStateUpdater)
		activeOrders := s.GetActiveOrders()
		symbolCode := s.GetSymbolCode()
		for _, o := range activeOrders {
			// エントリーと決済の両方の注文をチェックしてキャンセル
			ordersToCancel := []*order.Order{o}
			if o.IfDone != nil {
				ordersToCancel = append(ordersToCancel, o.IfDone)
			}
			for _, o := range ordersToCancel {
				if o != nil && !o.IsCompleted() && !o.IsCancelSent() {
					if c.canceledOrderIDs != nil && c.canceledOrderIDs[o.ID] {
						continue
					}
					// 🌟 取引所にまだ送信されていない仮注文は、APIキャンセルを送らずにローカルでCANCELED状態にする
					if o.IsPending() {
						if hasUpdater {
							updater.CancelPendingOrder(o.ID)
						} else {
							o.ToCanceled()
							o.ToClosed()
						}
						if c.canceledOrderIDs != nil {
							c.canceledOrderIDs[o.ID] = true
						}
						continue
					}
					slog.Info("🛑 注文をキャンセル中", slog.String("symbol", symbolCode), slog.String("orderID", o.ID))
					err := c.marketGateway.CancelOrder(ctx, o.ID)
					if err != nil {
						slog.Error("❌ キャンセルエラー", slog.String("symbol", symbolCode), slog.String("orderID", o.ID), slog.Any("error", err))
					} else {
						// 🌟 強制的にCANCELEDにBypassするのではなく、通常のドメインルールに従ってToCancelSentに遷移させる。
						// ドメイン本体（OrderTracker）の実注文状態もスレッドセーフに更新する。
						now := time.Now()
						if hasUpdater {
							updater.MarkOrderCancelSent(o.ID, now)
						} else {
							o.ToCancelSent()
							o.CancelSentAt = now
						}
						if c.canceledOrderIDs != nil {
							c.canceledOrderIDs[o.ID] = true
						}
					}
					if err := sleepWithContext(ctx, c.orderInterval); err != nil {
						return err
					}
				}
			}
		}
	}

	// 🌟 キャンセルが浸透するまで少し待つ
	if err := sleepWithContext(ctx, c.cancelWait); err != nil {
		return err
	}

	// --- 第二段階：証券会社側でのロック解除を待機しつつ、全決済を完遂する ---
	safety := 0
	var lastGetPosErr error
	lastRemainingCount := 0
	for {
		slog.Info("🔍 最終ポジション確認を実行します...")
		positions, err := c.marketGateway.GetPositions(ctx, order.PRODUCT_MARGIN)
		if err != nil {
			lastGetPosErr = err
			slog.Error("❌ 建玉取得エラー", slog.Any("error", err))
		} else {
			lastGetPosErr = nil
			remainingCount := 0
			for _, pos := range positions {
				if pos.LeavesQty <= 0 {
					continue
				}
				remainingCount++
				closeableQty := pos.CloseableQty()
				if closeableQty <= 0 {
					slog.Info("⏳ 建玉は全量拘束中のためキャンセル浸透・約定完了を待機します",
						slog.String("symbol", pos.Symbol),
						slog.String("holdID", pos.ExecutionID),
						slog.Float64("leaves_qty", pos.LeavesQty),
						slog.Float64("hold_qty", pos.HoldQty),
					)
					continue
				}

				slog.Warn("⚠️ 建玉が残っています",
					slog.String("symbol", pos.Symbol),
					slog.Float64("closeable_qty", closeableQty),
					slog.Float64("leaves_qty", pos.LeavesQty),
					slog.Float64("hold_qty", pos.HoldQty),
					slog.String("action", string(pos.Action)),
				)

				ord := buildForceExitOrder(pos, closeableQty)
				slog.Warn("🔥 成行で強制決済を試みます",
					slog.String("symbol", pos.Symbol),
					slog.String("action", string(ord.Action)),
					slog.Float64("qty", ord.OrderQty),
				)

				updatedOrder, err := c.marketGateway.SendOrder(ctx, order.SendOrderInput{Order: ord})
				if err != nil {
					slog.Error("❌ 強制決済エラー", slog.String("symbol", pos.Symbol), slog.Any("error", err))
				} else {
					ord = updatedOrder
				}
				// 🌟 連射を避けるために少し待機
				if err := sleepWithContext(ctx, c.orderInterval); err != nil {
					return err
				}
			}
			lastRemainingCount = remainingCount

			if remainingCount == 0 {
				slog.Info("✅ 【完全勝利】すべての建玉の決済が確認されました。ノーポジションです")
				return nil
			}

			if safety == 0 {
				slog.Info("⏳ ポジション決済の発注が完了しました。約定の反映を待機しています...", slog.Int("remaining", remainingCount))
			} else {
				slog.Warn("🚨 【緊急事態】未決済の建玉が残っています", slog.Int("remaining", remainingCount), slog.Int("retry", safety))
			}
		}

		safety++
		if safety > 5 { // リトライ回数を少し増やす
			slog.Warn("🔄 リトライ上限に達しました")
			break
		}

		slog.Info("🔄 10秒後に強制決済プロセスをリトライします...")
		if err := sleepWithContext(ctx, c.retryWait); err != nil {
			return err
		}
	}

	slog.Warn("⚠️ 一部の建玉が未決済のままですが、強制決済プロセスを終了します。持ち越しリスクに注意してください")
	if lastGetPosErr != nil {
		return fmt.Errorf("強制決済プロセスがリトライ上限に達しました（建玉取得失敗）: %w", lastGetPosErr)
	}
	return fmt.Errorf("強制決済プロセスがリトライ上限に達しましたが、未決済の建玉が %d 件残っています（持ち越しリスクあり）", lastRemainingCount)
}

func buildForceExitOrder(pos position.Position, qty float64) *order.Order {
	action := order.ACTION_SELL
	if pos.Action == order.ACTION_SELL {
		action = order.ACTION_BUY
	}

	req := &order.OrderRequest{
		Exchange:        pos.Exchange,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: pos.TradeType,
		AccountType:     pos.AccountType,
	}
	if pos.ExecutionID != "" {
		req.ClosePositions = []order.ClosePosition{
			{HoldID: pos.ExecutionID, Qty: qty},
		}
	} else {
		req.ClosePositionOrder = order.CLOSE_POSITION_ASC_DAY_DEC_PL
	}

	return order.NewOrder(
		order.GenerateLocalID(),
		pos.Symbol,
		action,
		0,
		qty,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(req),
		order.WithReason("FORCE_EXIT"),
	)
}
