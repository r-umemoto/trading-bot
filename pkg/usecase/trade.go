// internal/usecase/trade_usecase.go
package usecase

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/market"
	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/report"
	"github.com/r-umemoto/trading-bot/pkg/domain/service"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper"
	"github.com/r-umemoto/trading-bot/pkg/domain/tick"
)

// TradeUseCase は価格更新イベントを受け取り、該当するスナイパーに伝達するユースケースです
type TradeUseCase struct {
	operations          []sniper.Operation
	gateway             market.MarketGateway
	lastZombieReconcile map[string]time.Time
	zombieMu            sync.Mutex
	reportRepo          report.Repository
}

func NewTradeUseCase(operations []sniper.Operation, gateway market.MarketGateway, reportRepo report.Repository) *TradeUseCase {
	return &TradeUseCase{
		operations:          operations,
		gateway:             gateway,
		lastZombieReconcile: make(map[string]time.Time),
		reportRepo:          reportRepo,
	}
}

// Start は市場データ受信を開始し、各作戦ごとのイベントループを起動します
func (u *TradeUseCase) Start(ctx context.Context, chs *market.MarketChannels) {
	activeTickSymbols := make(map[string]bool)
	activeOrderSymbols := make(map[string]bool)

	for _, op := range u.operations {
		symbols := op.GetSymbolCodes()
		for _, sym := range symbols {
			activeTickSymbols[sym] = true
		}

		mergedTickCh := make(chan tick.Tick, 100)
		mergedOrderCh := make(chan order.Orders, 100)
		subscribedOrderCh := false

		for _, sym := range symbols {
			tickCh := chs.Ticks[sym]
			orderCh := chs.Orders[sym]
			if tickCh != nil {
				go func(c <-chan tick.Tick) {
					for t := range c {
						select {
						case <-ctx.Done():
							return
						case mergedTickCh <- t:
						}
					}
				}(tickCh)
			}
			// MarketGateway は全銘柄分の注文一覧を各銘柄チャネルへブロードキャストするため、
			// 複数銘柄を持つ作戦（PairTradingOperation等）では代表1チャネルのみ購読して重複UpdateOrdersを防ぐ
			if orderCh != nil && !subscribedOrderCh {
				subscribedOrderCh = true
				activeOrderSymbols[sym] = true
				go func(c <-chan order.Orders) {
					for o := range c {
						select {
						case <-ctx.Done():
							return
						case mergedOrderCh <- o:
						}
					}
				}(orderCh)
			}
		}

		go u.runOperationEventLoop(ctx, op, mergedTickCh, mergedOrderCh)
	}

	// 実取引で使用されていない（観測用・複数銘柄作戦の副チャネル等の）チャネルをドレインして詰まりを防ぐ
	if chs != nil {
		for sym, tickCh := range chs.Ticks {
			if !activeTickSymbols[sym] {
				go func(c <-chan tick.Tick) {
					for range c {
						// 観測用なので捨てる
					}
				}(tickCh)
			}
		}
		for sym, orderCh := range chs.Orders {
			if !activeOrderSymbols[sym] {
				go func(c <-chan order.Orders) {
					for range c {
						// 観測用または副チャネルなので捨てる
					}
				}(orderCh)
			}
		}
	}

	// 🌟 取引所建玉の定期自動照合・自己復旧ループを起動
	go u.startPositionReconciliationLoop(ctx)
}

// runOperationEventLoop は特定の作戦のイベントループを非同期に監視します
func (u *TradeUseCase) runOperationEventLoop(ctx context.Context, op sniper.Operation, tickCh <-chan tick.Tick, orderCh <-chan order.Orders) {
	// ゾンビ注文監視（2秒〜10秒タイムアウト）は毎Tickで全注文をクローンせず1秒周期で実行する
	// （閑散銘柄でTickが途絶えても定期検知できる利点も兼ねる）
	zombieTicker := time.NewTicker(1 * time.Second)
	defer zombieTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case t := <-tickCh:
			// ドメイン集約にビジネスロジックの評価を委譲 (純粋関数)
			actions := op.HandleTick(t)
			for _, act := range actions {
				go u.fire(ctx, op, act.SniperID, act.Bullet)
			}
		case ords := <-orderCh:
			op.UpdateOrders(ords)
		case <-zombieTicker.C:
			// ゾンビ注文（キャンセル応答なしで膠着状態の注文）の自動監視と自己修復
			u.checkZombieOrders(ctx, op)
		}
	}
}

// checkZombieOrders はアクティブ注文に時間超過したキャンセル送信中注文がないか監視します
func (u *TradeUseCase) checkZombieOrders(ctx context.Context, op sniper.Operation) {
	now := time.Now()
	var hasZombie bool

	for _, ord := range op.GetActiveOrders() {
		if ord.IsCancelSent() && !ord.CancelSentAt.IsZero() {
			timeout := ord.GetCancelTimeout()
			if now.Sub(ord.CancelSentAt) > timeout {
				hasZombie = true
				slog.Warn("🚨 [ZOMBIE_ORDER_DETECTED] キャンセル送信タイムアウト超過を検知しました",
					slog.String("opID", op.GetID()),
					slog.String("orderID", ord.ID),
					slog.String("symbol", ord.Symbol),
					slog.String("reason", ord.Reason),
					slog.Duration("elapsed", now.Sub(ord.CancelSentAt)),
					slog.Duration("timeout", timeout),
				)
			}
		}
	}

	if hasZombie {
		u.zombieMu.Lock()
		lastReconcile := u.lastZombieReconcile[op.GetID()]
		if now.Sub(lastReconcile) > 5*time.Second {
			u.lastZombieReconcile[op.GetID()] = now
			u.zombieMu.Unlock()
			go u.reconcileZombieOrder(ctx, op)
		} else {
			u.zombieMu.Unlock()
		}
	}
}

// reconcileZombieOrder は最新の注文・建玉一覧を能動照会し、自己復旧を試みます
func (u *TradeUseCase) reconcileZombieOrder(ctx context.Context, op sniper.Operation) {
	slog.Info("🔍 [ZOMBIE_RECONCILIATION] 最新の注文・建玉状態を取引所APIに能動照会し、自己復旧を試みます...", slog.String("opID", op.GetID()))
	ords, err := u.gateway.GetOrders(ctx)
	if err != nil {
		slog.Error("❌ [ZOMBIE_RECONCILIATION] 注文状態の取得に失敗しました", slog.String("opID", op.GetID()), slog.Any("error", err))
		return
	}
	op.UpdateOrders(ords)

	positions, err := u.gateway.GetPositions(ctx, order.PRODUCT_MARGIN)
	if err == nil {
		op.ReconcilePositions(positions)
	}

	slog.Info("✅ [ZOMBIE_RECONCILIATION] 自己復旧用の同期照会が完了しました", slog.String("opID", op.GetID()))
}

// startPositionReconciliationLoop は取引所の建玉一覧を定期的に照会し、
// Botのメモリ上の建玉と突合して野良建玉の自動復旧やゴースト建玉の消去を行います。
func (u *TradeUseCase) startPositionReconciliationLoop(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			positions, err := u.gateway.GetPositions(ctx, order.PRODUCT_MARGIN)
			if err != nil {
				slog.Warn("⚠️ [POSITION_RECONCILIATION] 取引所建玉の定期照会に失敗しました（次回再試行）", slog.Any("error", err))
				continue
			}

			for _, op := range u.operations {
				op.ReconcilePositions(positions)
			}
		}
	}
}

// fire は実際の発注・キャンセル処理を API ゲートウェイに対して非同期に実行します
func (u *TradeUseCase) fire(ctx context.Context, op sniper.Operation, sniperID string, b sniper.Bullet) {
	if b == nil {
		return
	}

	switch act := b.(type) {
	case sniper.CancelBullet:
		err := u.gateway.CancelOrder(ctx, act.OrderID)
		if err != nil {
			slog.Error("❌ キャンセル注文の送信に失敗しました。注文ステータスをロールバックします",
				slog.String("sniperID", sniperID),
				slog.String("orderID", act.OrderID),
				slog.Any("error", err),
			)
			op.FailCancelingOrder(sniperID, act.OrderID)
		}
	case sniper.OrderBullet:
		updatedOrder, err := u.gateway.SendOrder(ctx, order.SendOrderInput{Order: act.Order, SniperID: sniperID})
		if err != nil {
			if errors.Is(err, order.ErrDispatchQueueBypass) {
				slog.Info("ℹ️ [SendOrder_API_BYPASS] 注文は送信前にキュー内で上書きまたはキャンセルされました。",
					slog.String("symbol", act.Order.Symbol),
					slog.String("localID", act.Order.ID),
					slog.Any("error", err),
				)
				op.DestroySendingOrder(sniperID, act.Order)
			} else if errors.Is(err, order.ErrOrderSkipped) {
				slog.Debug("ℹ️ [SendOrder_API_SKIPPED] " + err.Error())
				op.DestroySendingOrder(sniperID, act.Order)
			} else {
				var rejectErr order.RejectError
				isDefinitiveReject := errors.As(err, &rejectErr) && rejectErr.IsRejected()

				if isDefinitiveReject {
					slog.Error("❌ [SendOrder_REJECTED] 発注が取引所側で完全に拒絶されました。注文を即座に抹消し、関連建玉をクリーンアップします。",
						slog.String("symbol", act.Order.Symbol),
						slog.String("localID", act.Order.ID),
						slog.Any("error", err),
					)
					op.HandleOrderRejection(sniperID, act.Order, err)
				} else {
					slog.Warn("⚠️ [SendOrder_API_ERROR] 発注処理中にエラーまたはタイムアウトを検知しました。注文を一時的に墓標へ退避させます。",
						slog.String("symbol", act.Order.Symbol),
						slog.String("localID", act.Order.ID),
						slog.Any("error", err),
					)
					op.FailSendingOrder(sniperID, act.Order)
				}
			}
			return
		}
		op.UpdateOrderID(sniperID, act.Order, updatedOrder.ID)
	}
}

func (u *TradeUseCase) PrintPerformanceReport(enableCSV bool) {
	var targets []sniper.ReportableTarget
	for _, op := range u.operations {
		targets = append(targets, op.GetReportableTargets()...)
	}
	reportData := service.GeneratePerformanceReport(u, targets, u.gateway.DataPool())
	presenter := NewReportPresenter()
	presenter.PrintPerformanceReport(reportData)

	// 自動保存ロジックの追加
	mapAggregated := func(p *service.AggregatedPerformance) report.AggregatedPerformance {
		if p == nil {
			return report.AggregatedPerformance{}
		}
		winRate := 0.0
		if p.Trades > 0 {
			winRate = float64(p.Wins) / float64(p.Trades) * 100
		}
		return report.AggregatedPerformance{
			Name:          p.Name,
			Trades:        p.Trades,
			Wins:          p.Wins,
			Losses:        p.Losses,
			Draws:         p.Trades - p.Wins - p.Losses,
			WinRate:       winRate,
			RealizedPnL:   p.RealizedPnL,
			UnrealizedPnL: p.UnrealizedPnL,
			TotalPnL:      p.RealizedPnL + p.UnrealizedPnL,
		}
	}

	mapSorted := func(m map[string]*service.AggregatedPerformance) []report.AggregatedPerformance {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		res := make([]report.AggregatedPerformance, 0, len(keys))
		for _, k := range keys {
			res = append(res, mapAggregated(m[k]))
		}
		return res
	}

	symbols := mapSorted(reportData.Symbols)
	strats := mapSorted(reportData.Strats)
	combined := mapSorted(reportData.Combined)

	// 日本時間 (JST) での日付文字列を取得（tzdata 未導入環境でも UTC+9 固定でフォールバック）
	jst, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		jst = time.FixedZone("JST", 9*60*60)
	}
	dateStr := time.Now().In(jst).Format("2006-01-02")

	dailyReport := &report.DailyReport{
		Date:      dateStr,
		UpdatedAt: time.Now(),
		Total:     mapAggregated(reportData.Total),
		Symbols:   symbols,
		Strats:    strats,
		Combined:  combined,
	}

	if enableCSV && u.reportRepo != nil {
		if err := u.reportRepo.Save(context.Background(), dailyReport); err != nil {
			slog.Error("❌ 成績の自動保存に失敗しました", slog.Any("error", err))
		} else {
			slog.Info("💾 成績を自動保存しました", slog.String("date", dailyReport.Date))
		}
	}
}

func (u *TradeUseCase) GetPerformance(sniperID string) sniper.Performance {
	for _, op := range u.operations {
		if op.HasSniper(sniperID) {
			return op.GetPerformance(sniperID)
		}
	}
	return sniper.Performance{}
}

func (u *TradeUseCase) GetUnrealizedPnL(sniperID string, currentPrice float64) float64 {
	for _, op := range u.operations {
		if op.HasSniper(sniperID) {
			return op.GetUnrealizedPnL(sniperID, currentPrice)
		}
	}
	return 0
}
