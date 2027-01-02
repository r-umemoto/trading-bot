package usecase

import (
	"context"
	"errors"
	"fmt"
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

// ForceExitOrderTracker は強制撤退（15:23 / シャットダウン）による返済注文を
// ドメイン正規ルート（SniperNest / OrderTracker / PerformanceTracker）に登録して
// 約定・実現損益・勝敗数・POSITION_CLOSED ログを欠落なく計上するためのオプションインターフェースです。
type ForceExitOrderTracker interface {
	PrepareForceExitOrder(pos position.Position, qty float64) (string, *order.Order)
	UpdateOrderID(sniperID string, ord *order.Order, newID string)
	FailSendingOrder(sniperID string, ord *order.Order)
	DestroySendingOrder(sniperID string, ord *order.Order)
	HandleOrderRejection(sniperID string, ord *order.Order, err error)
	UpdateOrders(report order.Orders)
}

type multiSymbolTarget interface {
	GetSymbolCodes() []string
}

// IFDEmulationDisabler は強制撤退開始時にゲートウェイ側の IFD 子注文自動発火を停止するためのオプションインターフェースです。
type IFDEmulationDisabler interface {
	DisableIFDEmulation()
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
	fmt.Println("🧹 起動時のシステム状態チェックを開始します...")

	// 1. 未約定の注文をすべてキャンセル
	fmt.Println("🔍 未約定注文の確認...")
	canceledAny := false
	ords, err := c.marketGateway.GetOrders(ctx)
	if err != nil {
		fmt.Printf("⚠️ 注文取得エラー (スキップします): %v\n", err)
	} else {
		for _, o := range ords.Orders {
			if !o.IsCompleted() && o.Symbol != "" {
				fmt.Printf("🛑 前回の残存注文をキャンセルします: %s %s @%.1f\n", o.Symbol, o.Action, o.OrderPrice)
				if err := c.marketGateway.CancelOrder(ctx, o.ID); err != nil {
					fmt.Printf("❌ キャンセル失敗 (ID: %s): %v\n", o.ID, err)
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
	fmt.Println("🔍 残存建玉の確認...")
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
			fmt.Printf("⏳ [%s] 建玉(HoldID: %s, 残: %.0f株)は全量拘束中(HoldQty: %.0f株)のため新規返済をスキップし、反映を待機します\n",
				pos.Symbol, pos.ExecutionID, pos.LeavesQty, pos.HoldQty)
			cleaned = true
			continue
		}

		fmt.Printf("🔥 前回の残存建玉を発見。成行で強制決済します: %s %.0f株 (残: %.0f株, 拘束: %.0f株)\n",
			pos.Symbol, closeableQty, pos.LeavesQty, pos.HoldQty)

		ord := buildForceExitOrder(pos, closeableQty)

		updatedOrder, err := c.marketGateway.SendOrder(ctx, order.SendOrderInput{Order: ord})
		if err != nil {
			return fmt.Errorf("強制決済の発注エラー (%s): %w", pos.Symbol, err)
		}
		ord = updatedOrder
		cleaned = true
	}

	if cleaned {
		fmt.Println("⏳ クリーンアップの約定処理を待機中 (3秒)...")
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
		fmt.Println("✅ クリーンアップ完了。システムはノーポジションから開始します。")
	} else {
		fmt.Println("✅ 残存建玉はありません。クリーンな状態で起動します。")
	}

	return nil
}

// CleanAllPositions は強制撤退・終了時に全スナイパーを撤収させ、ノーポジになるまで見届けます
func (c *PositionCleaner) CleanAllPositions(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	fmt.Println("\n🚨 全スナイパーに緊急撤退命令を出します...")

	// 強制撤退突入と同時にゲートウェイ側の IFD 子注文自動発火を停止し、
	// 撤退中の親約定による利確指値子注文の遅発発火・建玉拘束デッドロックを防止する。
	if disabler, ok := c.marketGateway.(IFDEmulationDisabler); ok {
		disabler.DisableIFDEmulation()
	}

	for _, s := range c.targets {
		s.ForceExit()
		updater, hasUpdater := s.(OrderCancelStateUpdater)
		activeOrders := s.GetActiveOrders()
		symbolCode := s.GetSymbolCode()
		for _, rootOrd := range activeOrders {
			if rootOrd == nil {
				continue
			}
			type cancelCandidate struct {
				ord          *order.Order
				isChildIfDone bool
			}
			ordersToCancel := []cancelCandidate{{ord: rootOrd, isChildIfDone: false}}
			if rootOrd.IfDone != nil {
				ordersToCancel = append(ordersToCancel, cancelCandidate{ord: rootOrd.IfDone, isChildIfDone: true})
			}
			for _, item := range ordersToCancel {
				o := item.ord
				if o != nil && !o.IsCompleted() && !o.IsCancelSent() {
					if c.canceledOrderIDs != nil && c.canceledOrderIDs[o.ID] {
						continue
					}
					// 🌟 取引所に未到達の仮注文（IsPending）の場合も、親注文は OrderDispatcher の送信待ちキューに
					// 滞留している可能性があるため、必ず CancelOrder を呼んでキューから除去し撤退後の新規発注漏洩を防ぐ。
					// （未発火の IfDone テンプレート子注文はディスパッチャ未投入のためローカルのみキャンセルする）
					if o.IsPending() {
						if !item.isChildIfDone && o.ID != "" {
							if err := c.marketGateway.CancelOrder(ctx, o.ID); err != nil && !errors.Is(err, order.ErrDispatchQueueBypass) {
								fmt.Printf("⚠️ [%s] 送信前キュー注文(ID: %s)の取消エラー: %v\n", symbolCode, o.ID, err)
							}
						}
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
					fmt.Printf("🛑 [%s] 注文(ID: %s)をキャンセル中...\n", symbolCode, o.ID)
					err := c.marketGateway.CancelOrder(ctx, o.ID)
					if err != nil {
						fmt.Printf("❌ [%s] キャンセルエラー: %v\n", symbolCode, err)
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

	sentForceExitOrderIDs := make(map[string]bool)

	// In-Flight だった local- 注文が取引所で受付完了していた場合や遅発の未完了注文を
	// 取引所ベースで回収・キャンセルする。
	if err := c.cancelExchangeOpenOrders(ctx, sentForceExitOrderIDs); err != nil {
		return err
	}

	// --- 第二段階：証券会社側でのロック解除を待機しつつ、全決済を完遂する ---
	safety := 0
	var lastGetPosErr error
	lastRemainingCount := 0
	sentTrackedExit := false
	for {
		fmt.Println("🔍 最終ポジション確認を実行します...")
		if sentTrackedExit {
			c.syncTrackedOrders(ctx)
		}
		positions, err := c.marketGateway.GetPositions(ctx, order.PRODUCT_MARGIN)
		if err != nil {
			lastGetPosErr = err
			fmt.Printf("❌ 建玉取得エラー: %v\n", err)
		} else {
			lastGetPosErr = nil
			remainingCount := 0
			hasHeldPosition := false
			for _, pos := range positions {
				if pos.LeavesQty <= 0 {
					continue
				}
				remainingCount++
				closeableQty := pos.CloseableQty()
				if closeableQty <= 0 {
					hasHeldPosition = true
					fmt.Printf("⏳ [%s] 建玉(HoldID: %s, 残: %.0f株)は全量拘束中(HoldQty: %.0f株)のため、キャンセル浸透・約定完了を待機します\n",
						pos.Symbol, pos.ExecutionID, pos.LeavesQty, pos.HoldQty)
					continue
				}

				fmt.Printf("⚠️ 警告: 建玉が残っています！ 銘柄: %s, 発注可能数量: %.0f株 (残: %.0f株, 拘束: %.0f株), 状態: %s\n",
					pos.Symbol, closeableQty, pos.LeavesQty, pos.HoldQty, pos.Action)

				tracker := c.findForceExitTracker(pos.Symbol)
				var (
					sniperID string
					ord      *order.Order
				)
				if tracker != nil {
					sniperID, ord = tracker.PrepareForceExitOrder(pos, closeableQty)
				}
				if ord == nil {
					ord = buildForceExitOrder(pos, closeableQty)
					tracker = nil
				}
				fmt.Printf("🔥 成行で強制決済を試みます: %s (%s %.0f株)\n", pos.Symbol, ord.Action, ord.OrderQty)

				updatedOrder, err := c.marketGateway.SendOrder(ctx, order.SendOrderInput{Order: ord, SniperID: sniperID})
				if err != nil {
					fmt.Printf("❌ [%s] 強制決済エラー: %v\n", pos.Symbol, err)
					if tracker != nil {
						c.handleTrackedSendError(tracker, sniperID, ord, err)
						sentTrackedExit = true
					}
				} else {
					if updatedOrder != nil && updatedOrder.ID != "" {
						sentForceExitOrderIDs[updatedOrder.ID] = true
					}
					if tracker != nil {
						tracker.UpdateOrderID(sniperID, ord, updatedOrder.ID)
						sentTrackedExit = true
					}
					ord = updatedOrder
				}
				// 🌟 連射を避けるために少し待機
				if err := sleepWithContext(ctx, c.orderInterval); err != nil {
					return err
				}
			}
			lastRemainingCount = remainingCount

			if remainingCount == 0 {
				// 強制撤退前から板に出ていた決済注文の約定や、SendOrder タイムアウト後に取引所で約定した
				// 墓標注文も含め、終了前に必ず取引所の最新注文状態をドメインへ同期して日次損益を計上する。
				c.syncTrackedOrders(ctx)
				fmt.Println("✅ 【完全勝利】すべての建玉の決済が確認されました。ノーポジションです。")
				return nil
			}

			if hasHeldPosition {
				// 建玉が拘束中の場合、未把握の取引所注文が残っている可能性があるため再照会してキャンセルする
				if err := c.cancelExchangeOpenOrders(ctx, sentForceExitOrderIDs); err != nil {
					return err
				}
			}

			if safety == 0 {
				fmt.Printf("⏳ ポジション決済の発注が完了しました。約定の反映を待機しています... (残り %d 件)\n", remainingCount)
			} else {
				fmt.Printf("🚨 【緊急事態】未決済の建玉が %d 件残っています！ (リトライ %d 回目)\n", remainingCount, safety)
			}
		}

		safety++
		if safety > 5 { // リトライ回数を少し増やす
			fmt.Println("🔄 リトライ上限に達しました。")
			break
		}

		fmt.Println("🔄 10秒後に強制決済プロセスをリトライします...")
		if err := sleepWithContext(ctx, c.retryWait); err != nil {
			return err
		}
	}

	fmt.Println("⚠️ 警告: 一部の建玉が未決済のままですが、強制決済プロセスを終了します。持ち越しリスクに注意してください。")
	c.syncTrackedOrders(ctx)
	if lastGetPosErr != nil {
		return fmt.Errorf("強制決済プロセスがリトライ上限に達しました（建玉取得失敗）: %w", lastGetPosErr)
	}
	return fmt.Errorf("強制決済プロセスがリトライ上限に達しましたが、未決済の建玉が %d 件残っています（持ち越しリスクあり）", lastRemainingCount)
}

// cancelExchangeOpenOrders は取引所 API から未完了注文を直接照会し、
// PositionCleaner 自身が発注した強制決済注文以外の未完了注文を確実にキャンセルします。
func (c *PositionCleaner) cancelExchangeOpenOrders(ctx context.Context, skipOrderIDs map[string]bool) error {
	ords, err := c.marketGateway.GetOrders(ctx)
	if err != nil {
		fmt.Printf("⚠️ 取引所注文の再確認エラー (続行します): %v\n", err)
		return nil
	}
	for _, o := range ords.Orders {
		if o.ID == "" || o.Symbol == "" || o.IsCompleted() || o.IsCancelSent() {
			continue
		}
		if skipOrderIDs[o.ID] {
			continue
		}
		if c.canceledOrderIDs != nil && c.canceledOrderIDs[o.ID] {
			continue
		}
		fmt.Printf("🛑 [%s] 取引所残存注文(ID: %s)をキャンセル中...\n", o.Symbol, o.ID)
		if err := c.marketGateway.CancelOrder(ctx, o.ID); err != nil {
			fmt.Printf("❌ [%s] 取引所残存注文キャンセルエラー (ID: %s): %v\n", o.Symbol, o.ID, err)
		} else {
			now := time.Now()
			for _, t := range c.targets {
				if updater, ok := t.(OrderCancelStateUpdater); ok {
					updater.MarkOrderCancelSent(o.ID, now)
				}
			}
			if c.canceledOrderIDs != nil {
				c.canceledOrderIDs[o.ID] = true
			}
		}
		if err := sleepWithContext(ctx, c.orderInterval); err != nil {
			return err
		}
	}
	return nil
}

func (c *PositionCleaner) findForceExitTracker(symbolCode string) ForceExitOrderTracker {
	for _, t := range c.targets {
		tracker, ok := t.(ForceExitOrderTracker)
		if !ok {
			continue
		}
		if ms, ok := t.(multiSymbolTarget); ok {
			for _, code := range ms.GetSymbolCodes() {
				if code == symbolCode {
					return tracker
				}
			}
			continue
		}
		if t.GetSymbolCode() == symbolCode {
			return tracker
		}
	}
	return nil
}

func (c *PositionCleaner) handleTrackedSendError(tracker ForceExitOrderTracker, sniperID string, ord *order.Order, err error) {
	if errors.Is(err, order.ErrDispatchQueueBypass) || errors.Is(err, order.ErrOrderSkipped) {
		tracker.DestroySendingOrder(sniperID, ord)
		return
	}
	var rejectErr order.RejectError
	if errors.As(err, &rejectErr) && rejectErr.IsRejected() {
		tracker.HandleOrderRejection(sniperID, ord, err)
		return
	}
	tracker.FailSendingOrder(sniperID, ord)
}

func (c *PositionCleaner) syncTrackedOrders(ctx context.Context) {
	var trackers []ForceExitOrderTracker
	for _, t := range c.targets {
		if tracker, ok := t.(ForceExitOrderTracker); ok {
			trackers = append(trackers, tracker)
		}
	}
	if len(trackers) == 0 {
		return
	}
	ords, err := c.marketGateway.GetOrders(ctx)
	if err != nil || len(ords.Orders) == 0 {
		return
	}
	for _, tracker := range trackers {
		tracker.UpdateOrders(ords)
	}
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
