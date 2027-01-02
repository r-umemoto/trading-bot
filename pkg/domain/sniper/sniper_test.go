package sniper

import (
	"log/slog"
	"testing"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/position"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper/strategy"
	"github.com/r-umemoto/trading-bot/pkg/domain/symbol"
	"github.com/r-umemoto/trading-bot/pkg/domain/tick"
)

type ControllableStrategy struct {
	name       string
	evaluateFn func(input strategy.StrategyInput) strategy.TargetPosition
}

func (m *ControllableStrategy) Name() string {
	if m.name != "" {
		return m.name
	}
	return "controllable-strategy"
}

func (m *ControllableStrategy) Evaluate(input strategy.StrategyInput) strategy.TargetPosition {
	if m.evaluateFn != nil {
		return m.evaluateFn(input)
	}
	return strategy.TargetPosition{}
}

func (m *ControllableStrategy) AnalysisLogger() *slog.Logger { return nil }

func TestSniper_BasicGettersAndMetadata(t *testing.T) {
	detail := symbol.Symbol{Code: "9434", Name: "Softbank"}
	strat := &ControllableStrategy{name: "test-strat"}
	s := NewSniper("sniper-1", detail, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)

	if s.GetID() != "sniper-1" {
		t.Errorf("expected sniper-1, got %s", s.GetID())
	}
	if s.GetSymbolCode() != "9434" {
		t.Errorf("expected 9434, got %s", s.GetSymbolCode())
	}
	if s.GetStrategyName() != "test-strat" {
		t.Errorf("expected test-strat, got %s", s.GetStrategyName())
	}

	// Bullet methods
	ob := OrderBullet{}
	ob.isBullet()
	cb := CancelBullet{}
	cb.isBullet()
}

func testTick(s *Sniper, nest *SniperNest, obs Observation) Bullet {
	virtualPos := s.CalculateVirtualPosition(obs.Positions, obs.ActiveOrders)
	input := strategy.StrategyInput{
		Position:   virtualPos,
		LatestTick: obs.Tick,
	}
	target := s.Evaluate(input)
	return nest.ReconcileTarget(s.ID, obs.Tick, target, s.Exchange, s.MarginTradeType, s.AccountType, s.ExecutionPolicy)
}

func TestSniper_Tick_Lifecycle(t *testing.T) {
	detail := symbol.Symbol{Code: "9434"}
	strat := &ControllableStrategy{}
	s := NewSniper("sniper-1", detail, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("9434", detail, []*Sniper{s}, nil)

	// 1. LifecycleStopped
	s.ForceStop()
	if s.GetLifecycle() != LifecycleStopped {
		t.Errorf("expected LifecycleStopped, got %v", s.GetLifecycle())
	}
	obs := Observation{Tick: tick.Tick{Price: 2000, CurrentPriceTime: time.Now()}}
	if bullet := testTick(s, nest, obs); bullet != nil {
		t.Error("expected nil bullet when stopped")
	}

	// 2. LifecycleExiting with zero hold Qty
	s = NewSniper("sniper-1", detail, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	s.OrderlyExit()
	if s.GetLifecycle() != LifecycleExiting {
		t.Errorf("expected LifecycleExiting, got %v", s.GetLifecycle())
	}
	nest = NewSniperNest("9434", detail, []*Sniper{s}, nil)
	// Sniper orderly exits, hold Qty = 0 -> should evaluate signal to HOLD (returns nil bullet)
	bullet := testTick(s, nest, obs)
	if bullet != nil {
		t.Errorf("expected nil bullet on exit with zero positions, got %v", bullet)
	}

	// 3. LifecycleExiting with positive hold Qty -> should generate Selling Force Exit order
	obsWithPos := Observation{
		Tick: tick.Tick{Price: 2000, CurrentPriceTime: time.Now()},
		Positions: []position.Position{
			{LeavesQty: 10, Price: 2000, Action: order.ACTION_BUY},
		},
	}
	nest.positions.positions = obsWithPos.Positions
	bullet = testTick(s, nest, obsWithPos)
	if bullet == nil {
		t.Fatal("expected order bullet for force exit")
	}
	ob, ok := bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", bullet)
	}
	if ob.Order.Action != order.ACTION_SELL || ob.Order.OrderQty != 10 || ob.Order.Type != order.ORDER_TYPE_MARKET {
		t.Errorf("unexpected force exit order: %+v", ob.Order)
	}

	// 4. LifecycleExiting with negative hold Qty -> should generate Buying Force Exit order
	obsWithNegPos := Observation{
		Tick: tick.Tick{Price: 2000, CurrentPriceTime: time.Now()},
		Positions: []position.Position{
			{LeavesQty: 5, Price: 2000, Action: order.ACTION_SELL},
		},
	}
	nest.positions.positions = obsWithNegPos.Positions
	bullet = testTick(s, nest, obsWithNegPos)
	if bullet == nil {
		t.Fatal("expected order bullet for force exit")
	}
	ob, ok = bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", bullet)
	}
	if ob.Order.Action != order.ACTION_BUY || ob.Order.OrderQty != 5 || ob.Order.Type != order.ORDER_TYPE_MARKET {
		t.Errorf("unexpected force exit order: %+v", ob.Order)
	}
}

func TestSniper_Tick_CancellationAndCooldown(t *testing.T) {
	detail := symbol.Symbol{Code: "9434"}
	strat := &ControllableStrategy{}
	s := NewSniper("sniper-1", detail, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("9434", detail, []*Sniper{s}, nil)

	now := time.Now()
	ord := order.NewOrder("test-order", "9434", order.ACTION_BUY, 2000, 100)
	ord.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

	obs := Observation{
		Tick:         tick.Tick{Price: 2000, CurrentPriceTime: now},
		ActiveOrders: []*order.Order{ord},
	}
	nest.AddOrder(s.ID, ord)

	// 1. Should cancel active order
	strat.evaluateFn = func(input strategy.StrategyInput) strategy.TargetPosition {
		return strategy.TargetPosition{Qty: 0}
	}
	bullet := testTick(s, nest, obs)
	if bullet == nil {
		t.Fatal("expected cancel bullet")
	}
	cb, ok := bullet.(CancelBullet)
	if !ok {
		t.Fatalf("expected CancelBullet, got %T", bullet)
	}
	if cb.OrderID != "test-order" {
		t.Errorf("expected test-order, got %s", cb.OrderID)
	}
	if ord.Status() != order.ORDER_STATUS_CANCEL_SENT || ord.CancelSentAt != now {
		t.Errorf("unexpected canceled order state: %+v", ord)
	}

	nest.cooldowns.TriggerWithTime(s.ID, now)
	strat.evaluateFn = func(input strategy.StrategyInput) strategy.TargetPosition {
		return strategy.TargetPosition{Qty: 0}
	}
	obsWithPos := Observation{
		Tick: tick.Tick{Price: 2000, CurrentPriceTime: now.Add(500 * time.Millisecond)},
		Positions: []position.Position{
			{LeavesQty: 10, Price: 2000, Action: order.ACTION_BUY},
		},
	}
	nest.positions.positions = obsWithPos.Positions
	bullet = testTick(s, nest, obsWithPos)
	if bullet != nil {
		t.Errorf("expected cooldown block, but got bullet: %v", bullet)
	}
}

func TestSniper_Tick_PreparingOrderHandling(t *testing.T) {
	detail := symbol.Symbol{Code: "9434"}
	strat := &ControllableStrategy{}
	s := NewSniper("sniper-1", detail, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("9434", detail, []*Sniper{s}, nil)

	now := time.Now()
	// Preparing order represents order in queue waiting to be sent
	prepOrd := order.NewOrder("prep-order", "9434", order.ACTION_BUY, 2000, 100)

	obs := Observation{
		Tick:         tick.Tick{Price: 2000, CurrentPriceTime: now},
		ActiveOrders: []*order.Order{prepOrd},
	}
	nest.AddOrder(s.ID, prepOrd)

	// 1. Latest target is 0 (returns CancelBullet)
	strat.evaluateFn = func(input strategy.StrategyInput) strategy.TargetPosition {
		return strategy.TargetPosition{Qty: 0}
	}
	bullet := testTick(s, nest, obs)
	if bullet == nil {
		t.Fatal("expected cancel bullet for preparing order when target is 0")
	}
	cb, ok := bullet.(CancelBullet)
	if !ok || cb.OrderID != "prep-order" {
		t.Errorf("expected CancelBullet for prep-order, got %v", bullet)
	}

	// 2. Latest target matches preparing order exactly (returns nil block)
	strat.evaluateFn = func(input strategy.StrategyInput) strategy.TargetPosition {
		return strategy.TargetPosition{
			Qty:       100,
			Price:     2000,
			OrderType: order.ORDER_TYPE_LIMIT,
		}
	}
	bullet = testTick(s, nest, obs)
	if bullet != nil {
		t.Errorf("expected block (nil bullet) when signal matches prep order, got %v", bullet)
	}

	// 3. Latest target differs from prep order -> returns CancelBullet to cancel the prep order first
	strat.evaluateFn = func(input strategy.StrategyInput) strategy.TargetPosition {
		return strategy.TargetPosition{
			Qty:       50, // different qty
			Price:     2000,
			OrderType: order.ORDER_TYPE_LIMIT,
		}
	}
	bullet = testTick(s, nest, obs)
	if bullet == nil {
		t.Fatal("expected cancel bullet to cancel prep order first")
	}
	cb2, ok := bullet.(CancelBullet)
	if !ok || cb2.OrderID != "prep-order" {
		t.Errorf("expected CancelBullet for prep-order, got %+v", bullet)
	}

	// Simulate deletion of the cancelled order
	nest.orders.FailOrder(s.ID, prepOrd)
	obs.ActiveOrders = nil

	bullet = testTick(s, nest, obs)
	if bullet == nil {
		t.Fatal("expected order bullet after cancel")
	}
	ob, ok := bullet.(OrderBullet)
	if !ok || ob.Order.OrderQty != 50 {
		t.Errorf("expected new order with qty 50, got %+v", bullet)
	}
}

func TestSniper_BuildOrderPairWithIfDone(t *testing.T) {
	detail := symbol.Symbol{Code: "9434"}
	strat := &ControllableStrategy{}
	s := NewSniper("sniper-1", detail, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("9434", detail, []*Sniper{s}, nil)

	strat.evaluateFn = func(input strategy.StrategyInput) strategy.TargetPosition {
		return strategy.TargetPosition{
			Qty:           10,
			Price:         2000,
			OrderType:     order.ORDER_TYPE_LIMIT,
			HasIfDone:     true,
			ExitPrice:     2100,
			ExitOrderType: order.ORDER_TYPE_LIMIT,
			ExitReason:    "ProfitTake",
		}
	}

	obs := Observation{
		Tick: tick.Tick{Price: 2000, CurrentPriceTime: time.Now()},
	}

	bullet := testTick(s, nest, obs)
	if bullet == nil {
		t.Fatal("expected order pair bullet")
	}
	ob, ok := bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", bullet)
	}

	entry := ob.Order
	if entry.IfDone == nil {
		t.Fatal("expected IfDone order not to be nil")
	}
	exit := entry.IfDone
	if exit.Action != order.ACTION_SELL || exit.OrderPrice != 2100 || exit.OrderQty != 10 || exit.Reason != "ProfitTake" {
		t.Errorf("unexpected exit order details: %+v", exit)
	}
}

// C-5 回帰テスト: 保有ポジション返済・縮小・ドテン時に戦略が HasIfDone: true を返しても、
// 返済注文には IfDone 子注文が付与されず、かつ次Tickで無限キャンセル・再発注ループに陥らないことを検証する。
func TestSniper_ExitOrderNeverAttachesIfDoneOrLoopsCancelReplace(t *testing.T) {
	detail := symbol.Symbol{Code: "9434", PriceRangeGroup: symbol.PRICE_RANGE_GROUP_TSE_STANDARD}
	strat := &ControllableStrategy{}
	s := NewSniper("sniper-c5", detail, strat, &strategy.TouchTTLPolicy{TTL: time.Second}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("9434", detail, []*Sniper{s}, nil)

	// 200株ロング保有中
	nest.positions.ApplyExecution(s.ID, "9434", order.Execution{
		ID:    "hold-c5-1",
		Price: 2000,
		Qty:   200,
	}, order.ACTION_BUY, nil, nil)

	// 戦略が 100株への縮小（指値 2020 返済売り）を返しつつ HasIfDone: true (ExitPrice: 2100) もセットしていたケース
	target := strategy.TargetPosition{
		Qty:           100,
		Price:         2020,
		OrderType:     order.ORDER_TYPE_LIMIT,
		Reason:        "ScaleOutHalf",
		HasIfDone:     true,
		ExitPrice:     2100,
		ExitOrderType: order.ORDER_TYPE_LIMIT,
		ExitReason:    "TP",
	}

	now := time.Now()
	tk := tick.Tick{Symbol: "9434", Price: 2015, CurrentPriceTime: now}
	b1 := nest.ReconcileTarget(s.ID, tk, target, s.Exchange, s.MarginTradeType, s.AccountType, s.ExecutionPolicy)
	ob1, ok := b1.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet on 1st tick, got %T (%+v)", b1, b1)
	}
	if ob1.Order.CashMargin != order.CASH_MARGIN_MARGIN_EXIT {
		t.Fatalf("expected CASH_MARGIN_MARGIN_EXIT, got %v", ob1.Order.CashMargin)
	}
	if ob1.Order.IfDone != nil {
		t.Fatalf("expected exit order NEVER to carry IfDone child order, got %+v", ob1.Order.IfDone)
	}
	if ob1.Order.OrderPrice != 2020 {
		t.Fatalf("expected exit order price 2020, got %f", ob1.Order.OrderPrice)
	}

	// 取引所で受付完了した状態を模擬し、次Tickで同一ターゲットを再評価 -> CancelBullet が発火せず nil（維持）となること
	nest.AddOrder(s.ID, ob1.Order)
	nest.UpdateOrderID(s.ID, ob1.Order, "server-exit-c5")

	b2 := nest.ReconcileTarget(s.ID, tick.Tick{Symbol: "9434", Price: 2016, CurrentPriceTime: now.Add(time.Second)}, target, s.Exchange, s.MarginTradeType, s.AccountType, s.ExecutionPolicy)
	if b2 != nil {
		t.Fatalf("expected nil bullet on 2nd tick (no cancel-replace loop), got %T (%+v)", b2, b2)
	}
}

// レビュー指摘 #5 回帰テスト:
// 1) 既存指値エントリー注文がある状態で成行エントリー (Price=0, ORDER_TYPE_MARKET) に切り替えた場合、
//    HOLD 扱いにならず既存指値のキャンセルが発火すること。
// 2) 返済ターゲットで OrderType=0, Price=0 が省略された場合、ORDER_TYPE_MARKET に正規化されること。
func TestSniper_LimitToMarketEntrySwitchAndExitDefaultMarketType(t *testing.T) {
	detail := symbol.Symbol{Code: "9434", PriceRangeGroup: symbol.PRICE_RANGE_GROUP_TSE_STANDARD}
	s := NewSniper("sniper-r5", detail, &ControllableStrategy{}, &strategy.TouchTTLPolicy{TTL: time.Second}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("9434", detail, []*Sniper{s}, nil)
	now := time.Now()

	// 1. 既存の指値買いエントリー注文を登録
	limitEntry := order.NewOrder("server-lim-entry", "9434", order.ACTION_BUY, 2000, 100,
		order.WithType(order.ORDER_TYPE_LIMIT),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	limitEntry.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder(s.ID, limitEntry)

	// 戦略が成行買いエントリーへ切り替え
	mktTarget := strategy.TargetPosition{
		Qty:       100,
		Price:     0,
		OrderType: order.ORDER_TYPE_MARKET,
		Reason:    "BreakoutMarket",
	}
	b := nest.ReconcileTarget(s.ID, tick.Tick{Symbol: "9434", Price: 2005, CurrentPriceTime: now}, mktTarget, s.Exchange, s.MarginTradeType, s.AccountType, s.ExecutionPolicy)
	cb, ok := b.(CancelBullet)
	if !ok || cb.OrderID != "server-lim-entry" {
		t.Fatalf("expected CancelBullet for server-lim-entry when switching from LIMIT to MARKET, got %T (%+v)", b, b)
	}

	// 2. 保有建玉に対して OrderType=0, Price=0 の返済ターゲットを渡すと ORDER_TYPE_MARKET に正規化されること
	nest2 := NewSniperNest("9434", detail, []*Sniper{s}, nil)
	nest2.positions.ApplyExecution(s.ID, "9434", order.Execution{
		ID:    "hold-r5-1",
		Price: 2000,
		Qty:   100,
	}, order.ACTION_BUY, nil, nil)

	exitBullet := nest2.ReconcileTarget(s.ID, tick.Tick{Symbol: "9434", Price: 2010, CurrentPriceTime: now}, strategy.TargetPosition{
		Qty:    0,
		Reason: "OmittedOrderTypeExit",
	}, s.Exchange, s.MarginTradeType, s.AccountType, s.ExecutionPolicy)
	ob, ok := exitBullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet for exit, got %T (%+v)", exitBullet, exitBullet)
	}
	if ob.Order.Type != order.ORDER_TYPE_MARKET {
		t.Fatalf("expected omitted OrderType on zero-price exit to normalize to ORDER_TYPE_MARKET, got %v", ob.Order.Type)
	}
}

func TestSniper_MatchPositionsToClose(t *testing.T) {
	detail := symbol.Symbol{Code: "9434"}
	nest := NewSniperNest("9434", detail, nil, nil)

	// Positions: Long execution-1 (60 Qty), Long execution-2 (50 Qty)
	positions := []position.Position{
		{ExecutionID: "exec-1", Symbol: "9434", LeavesQty: 60, Price: 2000, Action: order.ACTION_BUY},
		{ExecutionID: "exec-2", Symbol: "9434", LeavesQty: 50, Price: 2010, Action: order.ACTION_BUY},
	}
	nest.positions.positions = positions

	// 1. Closes Long positions (exit Sell order matches Buy positions)
	closePositions, _ := nest.positions.MatchPositionsToClose(order.ACTION_SELL, 80)
	if len(closePositions) != 2 {
		t.Fatalf("expected 2 close positions, got %d", len(closePositions))
	}
	// first position should be fully closed (60)
	if closePositions[0].HoldID != "exec-1" || closePositions[0].Qty != 60 {
		t.Errorf("unexpected first close position: %+v", closePositions[0])
	}
	// second position should be partially closed (20)
	if closePositions[1].HoldID != "exec-2" || closePositions[1].Qty != 20 {
		t.Errorf("unexpected second close position: %+v", closePositions[1])
	}

	// 2. Closes Long positions skipping locked execution-1
	if err := nest.positions.LockPositions("dummy-order", []order.ClosePosition{{HoldID: "exec-1", Qty: 60}}); err != nil {
		t.Fatalf("failed to lock: %v", err)
	}
	closePositions, _ = nest.positions.MatchPositionsToClose(order.ACTION_SELL, 80)
	if len(closePositions) != 1 {
		t.Fatalf("expected 1 close position, got %d", len(closePositions))
	}
	if closePositions[0].HoldID != "exec-2" || closePositions[0].Qty != 50 {
		t.Errorf("unexpected close position when skipping exec-1: %+v", closePositions[0])
	}
}

func TestSniperNest_UpdateAndObserve(t *testing.T) {
	detail := symbol.Symbol{Code: "9434"}
	nest := NewSniperNest("9434", detail, nil, nil)
	sniperID := "test-sniper"

	// 1. 注文の作成
	ord := order.NewOrder("order-1", "9434", order.ACTION_BUY, 2000, 100)
	nest.AddOrder(sniperID, ord)

	// 2. 約定レポートの反映
	o1 := order.NewOrder("order-1", "9434", order.ACTION_BUY, 2000, 100)
	o1.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	o1.CumQty = 100
	o1.AddExecution(order.Execution{ID: "exec-1", Price: 2000, Qty: 100, ExecutionTime: time.Now()})

	report := order.Orders{
		Orders: []order.Order{*o1},
	}
	nest.Update(report, time.Now())

	// 3. Observation の確認
	obs := nest.PrepareObservation(sniperID, tick.Tick{Price: 2005})
	if len(obs.Positions) != 1 {
		t.Fatalf("expected 1 position, got %d", len(obs.Positions))
	}
	if obs.Positions.TotalHoldQty() != 100 {
		t.Errorf("expected hold qty 100, got %f", obs.Positions.TotalHoldQty())
	}
}

func TestSniperNest_Tick_Timeout(t *testing.T) {
	detail := symbol.Symbol{Code: "9434"}
	policy := &strategy.TouchTTLPolicy{TTL: 2 * time.Second}
	sniperID := "test-sniper"
	s := NewSniper(sniperID, detail, NewInstructionStrategy(), policy, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("9434", detail, []*Sniper{s}, nil)

	ord := order.NewOrder("test-order", "9434", order.ACTION_BUY, 2000, 100)
	ord.BypassTransition(order.ORDER_STATUS_FILL_EXPECTED, order.STATE_ACTIVE)
	ord.Synthetic = order.SyntheticFillState{
		ExpectedAt: time.Now().Add(-30 * time.Second), // タイムアウト済み
	}
	nest.AddOrder(sniperID, ord)

	nest.evaluateSyntheticFills(s, tick.Tick{Price: 2000, CurrentPriceTime: time.Now()})
	active := nest.GetSniperActiveOrders(sniperID)
	if len(active) != 1 {
		t.Fatalf("expected 1 active order, got %d", len(active))
	}
	if active[0].Status() != order.ORDER_STATUS_WAITING {
		t.Errorf("expected status to revert to WAITING, got %v", active[0].Status())
	}
}

func TestSniperNest_FailSendingOrder(t *testing.T) {
	detail := symbol.Symbol{Code: "9434"}
	nest := NewSniperNest("9434", detail, nil, nil)
	sniperID := "test-sniper"

	entry := &order.Order{ID: "entry"}
	exit := &order.Order{ID: "exit"}
	nest.AddOrder(sniperID, entry)
	nest.AddOrder(sniperID, exit)

	// 1. 注文の失敗テスト
	nest.FailSendingOrder(sniperID, exit)
	active := nest.GetSniperActiveOrders(sniperID)
	if len(active) != 1 {
		t.Errorf("expected 1 order left, but got %d", len(active))
	}

	nest.FailSendingOrder(sniperID, entry)
	active = nest.GetSniperActiveOrders(sniperID)
	if len(active) != 0 {
		t.Errorf("expected 0 orders left, but got %d", len(active))
	}
}

func TestSniperNest_NoSyntheticFillOnCancelSent(t *testing.T) {
	detail := symbol.Symbol{Code: "9434"}
	nest := NewSniperNest("9434", detail, nil, nil)
	policy := &strategy.StrictPiercePolicy{}
	sniperID := "test-sniper"

	// 1. すでにキャンセル送信済みの注文を用意
	ord := order.NewOrder("test-order", "9434", order.ACTION_BUY, 2000, 100)
	ord.BypassTransition(order.ORDER_STATUS_CANCEL_SENT, order.STATE_CANCELING)
	nest.AddOrder(sniperID, ord)

	// 2. 貫通する Tick を渡す（本来なら FILL_EXPECTED に上書きされる条件）
	ApplyPolicyHelper(policy, nest.GetSniperActiveOrders(sniperID), tick.Tick{Price: 1990, CurrentPriceTime: time.Now()})
	nest.PrepareObservation(sniperID, tick.Tick{Price: 1990, CurrentPriceTime: time.Now()})

	// 3. ステータスが上書きされていないことを確認
	if ord.Status() != order.ORDER_STATUS_CANCEL_SENT {
		t.Errorf("expected status to remain CANCEL_SENT, but got %v", ord.Status())
	}
}
