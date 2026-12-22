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

type mockNestStrategy struct {
	evaluateFn func(input strategy.StrategyInput) strategy.TargetPosition
}

func (m *mockNestStrategy) Name() string { return "nest-mock" }
func (m *mockNestStrategy) Evaluate(input strategy.StrategyInput) strategy.TargetPosition {
	if m.evaluateFn != nil {
		return m.evaluateFn(input)
	}
	return strategy.TargetPosition{}
}
func (m *mockNestStrategy) AnalysisLogger() *slog.Logger { return nil }

func TestSniperNest(t *testing.T) {
	sym := symbol.Symbol{Code: "7203", Name: "Toyota"}

	strat := &mockNestStrategy{}
	s1 := NewSniper("sniper-1", sym, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	s2 := NewSniper("sniper-2", sym, strat, &strategy.NoopPolicy{}, order.EXCHANGE_SOR, nil)

	nest := NewSniperNest("7203", sym, []*Sniper{s1, s2}, nil)

	// 1. GetSymbolCode and GetSymbolCodes
	if nest.GetSymbolCode() != "7203" {
		t.Errorf("expected GetSymbolCode '7203', got '%s'", nest.GetSymbolCode())
	}
	codes := nest.GetSymbolCodes()
	if len(codes) != 1 || codes[0] != "7203" {
		t.Errorf("unexpected GetSymbolCodes: %v", codes)
	}

	// 2. HasSniper
	if !nest.HasSniper("sniper-1") || !nest.HasSniper("sniper-2") {
		t.Error("expected nest to have sniper-1 and sniper-2")
	}
	if nest.HasSniper("unknown") {
		t.Error("expected nest not to have unknown sniper")
	}

	// 3. GetExchanges
	exchanges := nest.GetExchanges()
	if len(exchanges) != 2 {
		t.Fatalf("expected 2 exchanges, got %d", len(exchanges))
	}
	hasTosho, hasSor := false, false
	for _, ex := range exchanges {
		if ex == order.EXCHANGE_TOSHO {
			hasTosho = true
		}
		if ex == order.EXCHANGE_SOR {
			hasSor = true
		}
	}
	if !hasTosho || !hasSor {
		t.Errorf("unexpected exchanges list: %v", exchanges)
	}

	// 4. GetReportableTargets
	targets := nest.GetReportableTargets()
	if len(targets) != 2 {
		t.Fatalf("expected 2 reportable targets, got %d", len(targets))
	}
	if targets[0].GetID() != "sniper-1" || targets[1].GetID() != "sniper-2" {
		t.Errorf("unexpected reportable targets: %v", targets)
	}

	// 5. HandleTick
	strat.evaluateFn = func(input strategy.StrategyInput) strategy.TargetPosition {
		return strategy.TargetPosition{
			Qty:       10,
			Price:     2000,
			OrderType: order.ORDER_TYPE_LIMIT,
			Reason:    "TestBuy",
		}
	}

	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2000, TradingVolume: 100})
	if len(actions) != 2 {
		t.Fatalf("expected 2 fire actions, got %d", len(actions))
	}

	strat.evaluateFn = nil

	// 6. GetActiveOrders
	activeOrders := nest.GetActiveOrders()
	if len(activeOrders) != 2 {
		t.Errorf("expected 2 active orders in nest, got %d", len(activeOrders))
	}

	// 7. UpdateOrders
	completedOrder := activeOrders[0]
	completedOrder.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	completedOrder.CumQty = completedOrder.OrderQty

	report := order.Orders{
		Orders: []order.Order{*completedOrder},
	}
	nest.UpdateOrders(report)

	if len(nest.GetActiveOrders()) != 1 {
		t.Errorf("expected 1 active order after update, got %d", len(nest.GetActiveOrders()))
	}

	// 8. FailSendingOrder and UpdateOrderID
	failedOrder := nest.GetActiveOrders()[0]
	nest.FailSendingOrder("sniper-1", failedOrder)
	nest.FailSendingOrder("sniper-2", failedOrder)
	if len(nest.GetActiveOrders()) != 0 {
		t.Errorf("expected 0 active orders after fail sending, got %d", len(nest.GetActiveOrders()))
	}

	newOrd := order.NewOrder("temp-local", "7203", order.ACTION_BUY, 2000, 100)
	nest.AddOrder("sniper-1", newOrd)
	nest.UpdateOrderID("sniper-1", newOrd, "temp-api-id")
	if len(nest.GetActiveOrders()) != 1 || nest.GetActiveOrders()[0].ID != "temp-api-id" {
		t.Errorf("expected active order ID updated to temp-api-id, got %v", nest.GetActiveOrders())
	}

	// 9. GetPerformance and GetUnrealizedPnL
	perf := nest.GetPerformance("sniper-1")
	if perf.Trades != 0 {
		t.Errorf("expected 0 trades initially, got %d", perf.Trades)
	}
	pnl := nest.GetUnrealizedPnL("sniper-1", 2005.0)
	if pnl != 0.0 {
		t.Errorf("expected 0 unrealized PnL initially, got %f", pnl)
	}

	// 10. ForceExit
	nest.ForceExit()
	if s1.GetLifecycle() != LifecycleStopped || s2.GetLifecycle() != LifecycleStopped {
		t.Error("expected lifecycle to be Stopped after ForceExit")
	}
}

func TestObservation_HoldQty(t *testing.T) {
	obs := Observation{
		Positions: []position.Position{
			{LeavesQty: 10, Action: order.ACTION_BUY},
			{LeavesQty: 5, Action: order.ACTION_SELL},
		},
	}
	if obs.Positions.TotalHoldQty() != 5 {
		t.Errorf("expected 5, got %f", obs.Positions.TotalHoldQty())
	}
}

func TestSniperNest_PnLAndPerformance(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// Add positions
	nest.positions.positions = []position.Position{
		{LeavesQty: 10, Price: 2000, Action: order.ACTION_BUY},
		{LeavesQty: 5, Price: 2010, Action: order.ACTION_SELL},
	}

	// 1. GetUnrealizedPnL
	// Buy position: (2020 - 2000) * 10 = 200
	// Sell position: (2020 - 2010) * 5 * -1 = -50
	// Total: 150
	pnl := nest.GetUnrealizedPnL(sniperID, 2020)
	if pnl != 150.0 {
		t.Errorf("expected UnrealizedPnL 150.0, got %f", pnl)
	}

	// 2. GetPerformance / HoldQty
	if nest.HoldQty(sniperID) != 5 {
		t.Errorf("expected HoldQty 5, got %f", nest.HoldQty(sniperID))
	}
	perf := nest.GetPerformance(sniperID)
	if perf.Trades != 0 {
		t.Errorf("expected 0 trades initially, got %d", perf.Trades)
	}
}

func TestSniperNest_RevertOrderStatus(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	ord := order.NewOrder("order-1", "7203", order.ACTION_BUY, 2000, 100)
	nest.AddOrder(sniperID, ord)

	nest.RevertOrderStatus(sniperID, ord, order.ORDER_STATUS_CANCEL_SENT)
	if ord.Status() != order.ORDER_STATUS_CANCEL_SENT {
		t.Errorf("expected status reverted to CANCEL_SENT, got %v", ord.Status())
	}
}

func TestSniperNest_PrepareObservation_IfDoneChild(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	childOrd := order.NewOrder("child", "7203", order.ACTION_SELL, 2100, 100)
	parentOrd := order.NewOrder("parent", "7203", order.ACTION_BUY, 2000, 100)
	parentOrd.IfDone = childOrd
	parentOrd.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)

	nest.AddOrder(sniperID, parentOrd)

	// 1. When the child order is still in STATE_PREPARING (not yet placed by infrastructure),
	// PrepareObservation should keep the parent order active to block further actions.
	obs := nest.PrepareObservation(sniperID, tick.Tick{Price: 2000})
	if len(obs.ActiveOrders) != 1 || obs.ActiveOrders[0].ID != "parent" {
		t.Errorf("expected parent order to remain active while child is preparing, got: %v", obs.ActiveOrders)
	}

	// 2. Once the child order transitions to STATE_ACTIVE (placement confirmed),
	// PrepareObservation should extract the child order and remove the parent order.
	childOrd.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)
	obs = nest.PrepareObservation(sniperID, tick.Tick{Price: 2000})
	if len(obs.ActiveOrders) != 1 || obs.ActiveOrders[0].ID != "child" {
		t.Errorf("expected child order to be extracted once active, got: %v", obs.ActiveOrders)
	}
}

func TestSniperNest_ApplyExecution_DuplicateAndRequestFallbacks(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	exec := order.Execution{
		ID:            "exec-1",
		Price:         2000,
		Qty:           100,
		ExecutionTime: time.Now(),
	}

	// 1. First execution (no parentOrder)
	nest.applyExecution(sniperID, exec, order.ACTION_BUY, nil)
	if len(nest.positions.positions) != 1 {
		t.Fatalf("expected 1 position, got %d", len(nest.positions.positions))
	}

	// 2. Duplicate execution (should be ignored)
	nest.applyExecution(sniperID, exec, order.ACTION_BUY, nil)
	if len(nest.positions.positions) != 1 {
		t.Errorf("expected duplicate execution to be ignored, got positions: %d", len(nest.positions.positions))
	}
}

func TestSniperNest_ReducePositions_SpecifiedClose(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// Setup positions
	nest.positions.positions = []position.Position{
		{ExecutionID: "exec-1", Symbol: "7203", Price: 2000, LeavesQty: 100, Action: order.ACTION_BUY, Meta: position.PositionMeta{EntryTime: time.Now().Add(-1 * time.Hour)}},
		{ExecutionID: "exec-2", Symbol: "7203", Price: 2010, LeavesQty: 50, Action: order.ACTION_BUY, Meta: position.PositionMeta{EntryTime: time.Now()}},
	}

	// 1. New exit execution
	exec := order.Execution{
		ID:            "exec-exit-1",
		Price:         2020,
		Qty:           120, // closes exec-2 fully (50), exec-1 partially (70)
		ExecutionTime: time.Now(),
	}

	parentOrder := order.NewOrder("exit-order", "7203", order.ACTION_SELL, 2020, 120)
	parentOrder.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	parentOrder.Request = &order.OrderRequest{
		ClosePositions: []order.ClosePosition{
			{HoldID: "exec-2", Qty: 50},
			{HoldID: "exec-1", Qty: 70},
		},
	}

	nest.positions.ApplyExecution(sniperID, nest.Detail.Code, exec, order.ACTION_SELL, parentOrder, func(_ string, pnl float64) {
		nest.performance.RecordPnL(sniperID, pnl)
	})

	// exec-2 fully closed (deleted), exec-1 has 30 remaining
	remaining := nest.positions.positions
	if len(remaining) != 1 || remaining[0].ExecutionID != "exec-1" || remaining[0].LeavesQty != 30 {
		t.Errorf("unexpected remaining positions: %+v", remaining)
	}

	// Performance verification
	// PnL exec-2: (2020 - 2010) * 50 = 500
	// PnL exec-1: (2020 - 2000) * 70 = 1400
	// Total: 1900
	perf := nest.GetPerformance(sniperID)
	if perf.RealizedPnL != 1900 || perf.Trades != 2 || perf.Wins != 2 {
		t.Errorf("unexpected performance: %+v", perf)
	}
}

func TestSniperNest_ReducePositions_FIFOAndLossPerformance(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// Setup positions (exec-1 is older, exec-2 is newer)
	nest.positions.positions = []position.Position{
		{ExecutionID: "exec-1", Symbol: "7203", Price: 2000, LeavesQty: 100, Action: order.ACTION_BUY, Meta: position.PositionMeta{EntryTime: time.Now().Add(-1 * time.Hour)}},
		{ExecutionID: "exec-2", Symbol: "7203", Price: 2010, LeavesQty: 50, Action: order.ACTION_BUY, Meta: position.PositionMeta{EntryTime: time.Now()}},
	}

	// Exit Execution of 120 qty (FIFO: closes exec-1 fully (100) and exec-2 partially (20))
	exec := order.Execution{
		ID:            "exec-exit-1",
		Price:         1990, // Loss exit
		Qty:           120,
		ExecutionTime: time.Now(),
	}

	parentOrder := order.NewOrder("exit-order", "7203", order.ACTION_SELL, 1990, 120)
	parentOrder.CashMargin = order.CASH_MARGIN_MARGIN_EXIT

	nest.positions.ApplyExecution(sniperID, nest.Detail.Code, exec, order.ACTION_SELL, parentOrder, func(_ string, pnl float64) {
		nest.performance.RecordPnL(sniperID, pnl)
	})

	// Remaining: exec-2 with 30 qty
	remaining := nest.positions.positions
	if len(remaining) != 1 || remaining[0].ExecutionID != "exec-2" || remaining[0].LeavesQty != 30 {
		t.Errorf("unexpected remaining positions: %+v", remaining)
	}

	// Performance verification
	// PnL exec-1: (1990 - 2000) * 100 = -1000
	// PnL exec-2: (1990 - 2010) * 20 = -400
	// Total realized: -1400 (2 losses)
	perf := nest.GetPerformance(sniperID)
	if perf.RealizedPnL != -1400 || perf.Trades != 2 || perf.Losses != 2 {
		t.Errorf("unexpected performance: %+v", perf)
	}
}

func TestSniperNest_ReducePositions_FlatPnL(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	nest.positions.positions = []position.Position{
		{ExecutionID: "exec-1", Symbol: "7203", Price: 2000, LeavesQty: 100, Action: order.ACTION_BUY},
	}

	exec := order.Execution{
		ID:    "exec-exit-1",
		Price: 2000, // flat
		Qty:   100,
	}

	parentOrder := order.NewOrder("exit-order", "7203", order.ACTION_SELL, 2000, 100)
	parentOrder.CashMargin = order.CASH_MARGIN_MARGIN_EXIT

	nest.positions.ApplyExecution(sniperID, nest.Detail.Code, exec, order.ACTION_SELL, parentOrder, func(_ string, pnl float64) {
		nest.performance.RecordPnL(sniperID, pnl)
	})

	perf := nest.GetPerformance(sniperID)
	if perf.RealizedPnL != 0.0 || perf.Trades != 1 || perf.Wins != 0 || perf.Losses != 0 {
		t.Errorf("unexpected performance: %+v", perf)
	}
}

func TestSniperNest_TombstoneAndResurrection(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// 1. アクティブ注文の作成と登録
	ord := order.NewOrder("local-123", "7203", order.ACTION_BUY, 2000, 100)
	nest.AddOrder(sniperID, ord)

	// 2. 送信失敗 (FailSendingOrder) により、墓標（Tombstone）に退避させる
	nest.FailSendingOrder(sniperID, ord)

	// アクティブリストからは消えていることを確認
	if len(nest.GetSniperActiveOrders(sniperID)) != 0 {
		t.Fatal("expected 0 active orders after fail sending")
	}
	if len(nest.orders.tombstones[sniperID]) != 1 {
		t.Fatal("expected 1 order in tombstones")
	}

	// 3. 取引所から異なる確定ID（bt_order_99）で注文が返ってきたとシミュレート
	reportOrd := order.NewOrder("bt_order_99", "7203", order.ACTION_BUY, 2000, 100)
	reportOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

	report := order.Orders{
		Orders: []order.Order{*reportOrd},
	}

	// Updateを走らせる
	nest.Update(report, time.Now())

	// 4. 復活 (Resurrection) の検証
	// アクティブ注文リストに復活し、IDが bt_order_99 に更新されているはず
	activeOrders := nest.GetSniperActiveOrders(sniperID)
	if len(activeOrders) != 1 {
		t.Fatalf("expected 1 active order revived, got %d", len(activeOrders))
	}
	revived := activeOrders[0]
	if revived.ID != "bt_order_99" {
		t.Errorf("expected revived order ID to be updated to 'bt_order_99', got %s", revived.ID)
	}
	if revived.InternalState() != order.STATE_ACTIVE {
		t.Errorf("expected revived internal state to be STATE_ACTIVE, got %v", revived.InternalState())
	}

	// 墓標からは消えていることを確認
	if len(nest.orders.tombstones[sniperID]) != 0 {
		t.Errorf("expected tombstone list to be cleared after resurrection, got %d", len(nest.orders.tombstones[sniperID]))
	}
}

func TestSniperNest_TombstoneExpiration(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	ord := order.NewOrder("local-123", "7203", order.ACTION_BUY, 2000, 100)
	nest.AddOrder(sniperID, ord)

	// 送信失敗により墓標へ退避
	nest.FailSendingOrder(sniperID, ord)

	// 31秒進んだ未来の時刻でUpdateを走らせる (期限は30秒)
	futureTime := time.Now().Add(31 * time.Second)
	report := order.Orders{
		Orders: []order.Order{},
	}
	nest.Update(report, futureTime)

	// 墓標から完全に消え去っていることを確認
	if len(nest.orders.tombstones[sniperID]) != 0 {
		t.Errorf("expected tombstone to expire and be cleared, but got %d", len(nest.orders.tombstones[sniperID]))
	}
	if len(nest.GetSniperActiveOrders(sniperID)) != 0 {
		t.Errorf("expected active orders to remain 0, got %d", len(nest.GetSniperActiveOrders(sniperID)))
	}
}

func TestSniperNest_ActiveOrderFuzzyMatching_PartialFill(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// 1. Create a parent order that has an IfDone child template of 100 qty in STATE_PREPARING
	childOrd := order.NewOrder("local-child-123", "7203", order.ACTION_SELL, 2100, 100)
	parentOrd := order.NewOrder("parent-123", "7203", order.ACTION_BUY, 2000, 100)
	parentOrd.IfDone = childOrd

	nest.AddOrder(sniperID, parentOrd)

	// 2. Simulate a partial execution child order of 40 qty reported by the broker (API untracked)
	reportOrd1 := order.NewOrder("broker-child-40", "7203", order.ACTION_SELL, 2100, 40)
	reportOrd1.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	reportOrd1.ParentOrderID = "parent-123"

	report1 := order.Orders{
		Orders: []order.Order{*reportOrd1},
	}

	// 3. First update: this should match the nested o.IfDone and split it
	nest.Update(report1, time.Now())

	// Verified: parentOrd is still active, child template qty is reduced to 60, and a new active order of 40 qty is added.
	activeOrders := nest.GetSniperActiveOrders(sniperID)
	// Expect 2 active orders: parentOrd, and matchedChild (40 qty)
	if len(activeOrders) != 2 {
		t.Fatalf("expected 2 active orders, got %d", len(activeOrders))
	}

	var matchedChild *order.Order
	for _, o := range activeOrders {
		if o.ID == "broker-child-40" {
			matchedChild = o
		}
	}
	if matchedChild == nil {
		t.Fatal("expected matchedChild to be found in active orders")
	}
	if matchedChild.OrderQty != 40 {
		t.Errorf("expected matchedChild qty to be 40, got %f", matchedChild.OrderQty)
	}
	if parentOrd.IfDone == nil {
		t.Fatal("expected parentOrd.IfDone to still exist")
	}
	if parentOrd.IfDone.OrderQty != 60 {
		t.Errorf("expected parentOrd.IfDone qty to be reduced to 60, got %f", parentOrd.IfDone.OrderQty)
	}

	// 4. Simulate the second child order of 60 qty reported by the broker
	reportOrd2 := order.NewOrder("broker-child-60", "7203", order.ACTION_SELL, 2100, 60)
	reportOrd2.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	reportOrd2.ParentOrderID = "parent-123"

	report2 := order.Orders{
		Orders: []order.Order{*reportOrd1, *reportOrd2},
	}

	// 5. Second update: this should consume the remaining o.IfDone completely
	nest.Update(report2, time.Now())

	activeOrders2 := nest.GetSniperActiveOrders(sniperID)
	// Expect 3 active orders: parentOrd, matchedChild-40, matchedChild-60
	if len(activeOrders2) != 3 {
		t.Fatalf("expected 3 active orders, got %d", len(activeOrders2))
	}

	if parentOrd.IfDone != nil {
		t.Errorf("expected parentOrd.IfDone to be nil after fully consumed, got: %+v", parentOrd.IfDone)
	}
}

type mockCancelCheckerStrategy struct {
	mockNestStrategy
	shouldCancel bool
}

func (m *mockCancelCheckerStrategy) ShouldCancel(input strategy.StrategyInput, ord *order.Order) bool {
	return m.shouldCancel
}

func TestSniperNest_FailSendingOrder_Cooldown(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// 1. Fail exit order: should trigger cooldown
	exitOrd := order.NewOrder("exit-1", "7203", order.ACTION_SELL, 2000, 100)
	exitOrd.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	nest.AddOrder(sniperID, exitOrd)

	// lastTickTime is zero
	nest.FailSendingOrder(sniperID, exitOrd)
	if !nest.cooldowns.IsCoolingDown(sniperID, time.Now()) {
		t.Error("expected cooldown to be triggered for exit order failure")
	}

	// 2. Fail exit order with lastTickTime non-zero
	nest2 := NewSniperNest("7203", sym, nil, nil)
	nest2.lastTickTime = time.Now().Add(-10 * time.Second)
	exitOrd2 := order.NewOrder("exit-2", "7203", order.ACTION_SELL, 2000, 100)
	exitOrd2.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	nest2.AddOrder(sniperID, exitOrd2)
	nest2.FailSendingOrder(sniperID, exitOrd2)
	// Cooldown was triggered 10 seconds ago, so it should NOT be cooling down now
	if nest2.cooldowns.IsCoolingDown(sniperID, time.Now()) {
		t.Error("expected cooldown to be expired since lastTickTime was 10s ago")
	}
}

func TestSniperNest_ReportContainsID_Logic(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// Parent order (filled)
	parentOrd := order.NewOrder("parent-1", "7203", order.ACTION_BUY, 2000, 100)
	parentOrd.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)

	// Child order (pending, has ParentOrderID)
	childOrd := order.NewOrder("child-1", "7203", order.ACTION_SELL, 2100, 100)
	childOrd.ParentOrderID = "parent-1"
	childOrd.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_PENDING)

	nest.AddOrder(sniperID, childOrd)

	// Report contains parent-1, but does NOT contain child-1
	report := order.Orders{
		Orders: []order.Order{*parentOrd},
	}

	nest.Update(report, time.Now())

	// Child order should be preserved in active orders
	active := nest.GetSniperActiveOrders(sniperID)
	if len(active) != 1 || active[0].ID != "child-1" {
		t.Errorf("expected child order to be preserved, active orders: %v", active)
	}

	// Now report contains both parent-1 and child-1 (both parentContains and childContains are true)
	// It should transition the child ord status to whatever status child-1 has in the report
	reportChild := order.NewOrder("child-1", "7203", order.ACTION_SELL, 2100, 100)
	reportChild.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	report2 := order.Orders{
		Orders: []order.Order{*parentOrd, *reportChild},
	}
	nest.Update(report2, time.Now())
	active2 := nest.GetSniperActiveOrders(sniperID)
	if len(active2) != 1 || active2[0].Status() != order.ORDER_STATUS_IN_PROGRESS {
		t.Errorf("expected child order to transition, got status: %v", active2[0].Status())
	}
}

func TestSniperNest_Update_WithExecutions(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	ord := order.NewOrder("order-1", "7203", order.ACTION_BUY, 2000, 100)
	ord.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder(sniperID, ord)

	// 1. Report contains BUY execution
	reportOrd := order.NewOrder("order-1", "7203", order.ACTION_BUY, 2000, 100)
	reportOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	reportOrd.Executions = []order.Execution{
		{ID: "exec-new-1", Price: 2000, Qty: 50, ExecutionTime: time.Now()},
	}

	report := order.Orders{
		Orders: []order.Order{*reportOrd},
	}

	nest.Update(report, time.Now())

	// Position should be updated
	if nest.HoldQty(sniperID) != 50 {
		t.Errorf("expected HoldQty 50, got %f", nest.HoldQty(sniperID))
	}

	// 2. Add an exit SELL order
	exitOrd := order.NewOrder("order-2", "7203", order.ACTION_SELL, 2010, 50)
	exitOrd.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	exitOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder(sniperID, exitOrd)

	// Report contains SELL execution (reduces position, realizes PnL)
	reportOrd2 := order.NewOrder("order-2", "7203", order.ACTION_SELL, 2010, 50)
	reportOrd2.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	reportOrd2.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	reportOrd2.Executions = []order.Execution{
		{ID: "exec-exit-new", Price: 2010, Qty: 50, ExecutionTime: time.Now()},
	}

	report2 := order.Orders{
		Orders: []order.Order{*reportOrd2},
	}

	nest.Update(report2, time.Now())

	// Position should be flat
	if nest.HoldQty(sniperID) != 0 {
		t.Errorf("expected HoldQty 0, got %f", nest.HoldQty(sniperID))
	}

	// Performance should show PnL: (2010 - 2000) * 50 = 500
	perf := nest.GetPerformance(sniperID)
	if perf.RealizedPnL != 500 {
		t.Errorf("expected RealizedPnL 500, got %f", perf.RealizedPnL)
	}
}

func TestSniperNest_ReconcileTarget_MoreBranches(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// 1. Target is negative (-50, short entry)
	targetShort := strategy.TargetPosition{Qty: -50, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}
	bullet := nest.ReconcileTarget(sniperID, tick.Tick{Price: 2000}, targetShort, order.EXCHANGE_TOSHO, order.TRADE_TYPE_SYSTEM, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})
	orderBullet, ok := bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %+v", bullet)
	}
	if orderBullet.Order.Action != order.ACTION_SELL || orderBullet.Order.CashMargin != order.CASH_MARGIN_MARGIN_ENTRY {
		t.Errorf("expected new sell entry order for short position, got %+v", orderBullet.Order)
	}

	// 2. Virtual Qty is negative (-100), Target is 0 -> should BUY exit
	nest2 := NewSniperNest("7203", sym, nil, nil)
	nest2.positions.positions = []position.Position{
		{LeavesQty: 100, Price: 2000, Action: order.ACTION_SELL},
	}
	targetZero := strategy.TargetPosition{Qty: 0, Price: 0, OrderType: order.ORDER_TYPE_MARKET}
	bullet2 := nest2.ReconcileTarget(sniperID, tick.Tick{Price: 2000}, targetZero, order.EXCHANGE_TOSHO, order.TRADE_TYPE_SYSTEM, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})
	orderBullet2, ok2 := bullet2.(OrderBullet)
	if !ok2 {
		t.Fatalf("expected OrderBullet, got %+v", bullet2)
	}
	if orderBullet2.Order.Action != order.ACTION_BUY || orderBullet2.Order.CashMargin != order.CASH_MARGIN_MARGIN_EXIT {
		t.Errorf("expected buy exit order, got %+v", orderBullet2.Order)
	}

	// 3. Invalid order cancel check: effectiveTargetQty < 0 (short), but active order is BUY entry
	nest3 := NewSniperNest("7203", sym, nil, nil)
	ordBuy := order.NewOrder("buy-entry-ord", "7203", order.ACTION_BUY, 2000, 100)
	ordBuy.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest3.AddOrder(sniperID, ordBuy)

	bullet3 := nest3.ReconcileTarget(sniperID, tick.Tick{Price: 2000}, targetShort, order.EXCHANGE_TOSHO, order.TRADE_TYPE_SYSTEM, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})
	cancelBullet3, ok3 := bullet3.(CancelBullet)
	if !ok3 || cancelBullet3.OrderID != "buy-entry-ord" {
		t.Errorf("expected CancelBullet for buy-entry-ord, got %+v", bullet3)
	}
}


func TestSniperNest_ReconcileTarget_CancelCheck(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	strat := &mockCancelCheckerStrategy{
		shouldCancel: true,
	}
	s1 := NewSniper("sniper-1", sym, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{s1}, nil)

	// Setup position and active order
	nest.positions.positions = []position.Position{
		{LeavesQty: 100, Price: 2000, Action: order.ACTION_BUY},
	}
	ord := order.NewOrder("order-1", "7203", order.ACTION_BUY, 2000, 100)
	ord.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder("sniper-1", ord)

	target := strategy.TargetPosition{Qty: 100, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}
	bullet := nest.ReconcileTarget("sniper-1", tick.Tick{Price: 2000}, target, order.EXCHANGE_TOSHO, order.TRADE_TYPE_SYSTEM, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})

	cancelBullet, ok := bullet.(CancelBullet)
	if !ok || cancelBullet.OrderID != "order-1" {
		t.Errorf("expected CancelBullet for order-1, got %+v", bullet)
	}
}

func TestSniperNest_ReconcileTarget_ExitCooldown(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// Position exists
	nest.positions.positions = []position.Position{
		{LeavesQty: 100, Price: 2000, Action: order.ACTION_BUY},
	}

	// Trigger cooldown
	nest.cooldowns.Trigger(sniperID)

	// Target is 0 (exit)
	target := strategy.TargetPosition{Qty: 0, Price: 0, OrderType: order.ORDER_TYPE_MARKET}
	bullet := nest.ReconcileTarget(sniperID, tick.Tick{Price: 2000}, target, order.EXCHANGE_TOSHO, order.TRADE_TYPE_SYSTEM, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})

	if bullet != nil {
		t.Errorf("expected ReconcileTarget to return nil due to active cooldown, got %+v", bullet)
	}
}

func TestSniperNest_ReconcileTarget_PosInversion(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// Virtual Qty is positive (+100)
	nest.positions.positions = []position.Position{
		{LeavesQty: 100, Price: 2000, Action: order.ACTION_BUY},
	}

	// Target is negative (-50) -> position inversion safety valve should set effectiveTargetQty to 0
	target := strategy.TargetPosition{Qty: -50, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}
	bullet := nest.ReconcileTarget(sniperID, tick.Tick{Price: 2000}, target, order.EXCHANGE_TOSHO, order.TRADE_TYPE_SYSTEM, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})

	// Effective target is 0, virtual qty is 100 -> gap is -100 -> exit of 100 units
	orderBullet, ok := bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %+v", bullet)
	}
	if orderBullet.Order.Action != order.ACTION_SELL || orderBullet.Order.OrderQty != 100 {
		t.Errorf("expected exit sell order of 100 units due to safety valve, got: %+v", orderBullet.Order)
	}

	// Opposite case: Virtual Qty is negative (-100), Target is positive (+50)
	nest2 := NewSniperNest("7203", sym, nil, nil)
	nest2.positions.positions = []position.Position{
		{LeavesQty: 100, Price: 2000, Action: order.ACTION_SELL},
	}
	bullet2 := nest2.ReconcileTarget(sniperID, tick.Tick{Price: 2000}, strategy.TargetPosition{Qty: 50, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}, order.EXCHANGE_TOSHO, order.TRADE_TYPE_SYSTEM, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})
	orderBullet2, ok2 := bullet2.(OrderBullet)
	if !ok2 {
		t.Fatalf("expected OrderBullet, got %+v", bullet2)
	}
	if orderBullet2.Order.Action != order.ACTION_BUY || orderBullet2.Order.OrderQty != 100 {
		t.Errorf("expected exit buy order of 100 units due to safety valve, got: %+v", orderBullet2.Order)
	}
}

func TestObservation_CalculateVirtualPosition(t *testing.T) {
	s := &Sniper{}
	// Active orders contain entry BUY and entry SELL (short) which are FillExpected
	oBuy := order.NewOrder("oBuy", "7203", order.ACTION_BUY, 2000, 100)
	oBuy.BypassTransition(order.ORDER_STATUS_FILL_EXPECTED, order.STATE_ACTIVE)
	oBuy.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY

	oSell := order.NewOrder("oSell", "7203", order.ACTION_SELL, 2000, 40)
	oSell.BypassTransition(order.ORDER_STATUS_FILL_EXPECTED, order.STATE_ACTIVE)
	oSell.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY

	obs := Observation{
		Positions: []position.Position{
			{LeavesQty: 50, Price: 2000, Action: order.ACTION_BUY},
		},
		ActiveOrders: []*order.Order{oBuy, oSell},
	}

	vpos := s.CalculateVirtualPosition(obs.Positions, obs.ActiveOrders)
	// Physical position: 50
	// Entry Buy: +100
	// Entry Sell: -40
	// Expected total qty: 50 + 100 - 40 = 110
	if vpos.Qty != 110 {
		t.Errorf("expected virtual qty 110, got %f", vpos.Qty)
	}
	expectedPrice := (50*2000.0 + 100*2000.0 - 40*2000.0) / 110.0 // totalCost / totalQty
	if vpos.AveragePrice != expectedPrice {
		t.Errorf("expected avg price %f, got %f", expectedPrice, vpos.AveragePrice)
	}

	// Test case for purely short positions:
	obsShort := Observation{
		Positions: []position.Position{
			{LeavesQty: 100, Price: 2000, Action: order.ACTION_SELL},
		},
		ActiveOrders: []*order.Order{},
	}
	vposShort := s.CalculateVirtualPosition(obsShort.Positions, obsShort.ActiveOrders)
	if vposShort.Qty != -100 {
		t.Errorf("expected virtual qty -100, got %f", vposShort.Qty)
	}
	if vposShort.AveragePrice != 2000.0 {
		t.Errorf("expected avg price 2000.0 for short position, got %f", vposShort.AveragePrice)
	}
}

func TestSniperNest_HandleTick_StoppedLifecycle(t *testing.T) {
	sym := symbol.Symbol{Code: "7203", Name: "Toyota"}
	strat := &mockNestStrategy{
		evaluateFn: func(input strategy.StrategyInput) strategy.TargetPosition {
			return strategy.TargetPosition{
				Qty:       10,
				Price:     2000,
				OrderType: order.ORDER_TYPE_LIMIT,
				Reason:    "TestBuy",
			}
		},
	}
	s1 := NewSniper("sniper-1", sym, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	s1.ForceStop() // LifecycleをStoppedにする

	nest := NewSniperNest("7203", sym, []*Sniper{s1}, nil)

	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2000, TradingVolume: 100})
	if len(actions) != 0 {
		t.Fatalf("expected 0 fire actions for stopped sniper, got %d", len(actions))
	}
}

func TestSniperNest_ReconcileTarget_FlatTargetWithNonZeroPrice(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// 1. Setup active entry buy order (CASH_MARGIN_MARGIN_ENTRY)
	ord := order.NewOrder("buy-entry-ord", "7203", order.ACTION_BUY, 2000, 100)
	ord.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder(sniperID, ord)

	// 2. Target position qty is 0 (flat), but price is non-zero (limit exit order, e.g. stop loss)
	target := strategy.TargetPosition{
		Qty:       0,
		Price:     1995,
		OrderType: order.ORDER_TYPE_LIMIT,
		Reason:    "StopLoss",
	}

	// 3. We have virtual long position due to synthetic fill
	bullet := nest.ReconcileTarget(sniperID, tick.Tick{Price: 2000}, target, order.EXCHANGE_TOSHO, order.TRADE_TYPE_SYSTEM, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})

	// 4. Verify that the active entry order is cancelled instead of placing an exit order
	cancelBullet, ok := bullet.(CancelBullet)
	if !ok || cancelBullet.OrderID != "buy-entry-ord" {
		t.Errorf("expected CancelBullet for buy-entry-ord, got %+v", bullet)
	}
}

func TestSniperNest_InflightMarketOrder_NoDuplicateOrder(t *testing.T) {
	sym := symbol.Symbol{Code: "4527"}
	nest := NewSniperNest("4527", sym, nil, nil)
	sniperID := "sniper-1"

	// 1. Inflight Market entry order exists (waiting for execution report)
	mktOrd := order.NewOrder(order.GenerateLocalID(), "4527", order.ACTION_SELL, 0, 100,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	mktOrd.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)
	nest.AddOrder(sniperID, mktOrd)

	// 2. Next tick arrives, target is still short 100
	target := strategy.TargetPosition{
		Qty:       -100,
		Price:     0,
		OrderType: order.ORDER_TYPE_MARKET,
		Reason:    "ShortEntry",
	}

	bullet := nest.ReconcileTarget(sniperID, tick.Tick{Price: 2870}, target, order.EXCHANGE_TOSHO, order.TRADE_TYPE_GENERAL_DAY, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})

	if bullet != nil {
		t.Fatalf("expected nil bullet (no duplicate order while market order is inflight), got %+v", bullet)
	}
}

func TestSniperNest_InflightExitOrder_NoDuplicateExit(t *testing.T) {
	sym := symbol.Symbol{Code: "7186"}
	nest := NewSniperNest("7186", sym, nil, nil)
	sniperID := "sniper-1"

	// 1. Setup position
	nest.positions.ApplyExecution(sniperID, "7186", order.Execution{
		ID:    "hold-1",
		Price: 1700,
		Qty:   100,
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	// 2. Inflight exit order exists
	exitOrd := order.NewOrder(order.GenerateLocalID(), "7186", order.ACTION_SELL, 0, 100,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			ClosePositions: []order.ClosePosition{{HoldID: "hold-1", Qty: 100}},
		}),
	)
	exitOrd.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)
	nest.AddOrder(sniperID, exitOrd)

	// 3. Next tick arrives with Force Exit target 0
	target := strategy.TargetPosition{
		Qty:       0,
		Price:     0,
		OrderType: order.ORDER_TYPE_MARKET,
		Reason:    "LUNCH_BREAK_FORCE_EXIT",
	}

	bullet := nest.ReconcileTarget(sniperID, tick.Tick{Price: 1730}, target, order.EXCHANGE_TOSHO, order.TRADE_TYPE_GENERAL_DAY, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})

	if bullet != nil {
		t.Fatalf("expected nil bullet (no duplicate exit while previous exit order is inflight), got %+v", bullet)
	}
}

func TestSniperNest_InflightExitOrder_NotBlockedByEntryOrder(t *testing.T) {
	sym := symbol.Symbol{Code: "7201"}
	nest := NewSniperNest("7201", sym, nil, nil)
	sniperID := "sniper-1"

	// 1. Setup position
	nest.positions.ApplyExecution(sniperID, "7201", order.Execution{
		ID:    "hold-1",
		Price: 278,
		Qty:   1200,
	}, order.ACTION_SELL, nil, func(_ string, pnl float64) {})

	// 2. An entry order is somehow still tracked in ActiveOrders (e.g. state transition lag)
	mktEntryOrd := order.NewOrder(order.GenerateLocalID(), "7201", order.ACTION_SELL, 0, 1200,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	mktEntryOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder(sniperID, mktEntryOrd)

	// 3. Next tick arrives with Force Exit target 0
	target := strategy.TargetPosition{
		Qty:       0,
		Price:     0,
		OrderType: order.ORDER_TYPE_MARKET,
		Reason:    "LUNCH_BREAK_FORCE_EXIT",
	}

	bullet := nest.ReconcileTarget(sniperID, tick.Tick{Price: 278}, target, order.EXCHANGE_TOSHO, order.TRADE_TYPE_GENERAL_DAY, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})

	if bullet == nil {
		t.Fatalf("expected exit bullet even if entry order is in active orders, but got nil")
	}

	ordBullet, ok := bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", bullet)
	}
	if ordBullet.Order.CashMargin != order.CASH_MARGIN_MARGIN_EXIT {
		t.Fatalf("expected CashMargin CASH_MARGIN_MARGIN_EXIT, got %v", ordBullet.Order.CashMargin)
	}
	if ordBullet.Order.OrderQty != 1200 {
		t.Fatalf("expected OrderQty 1200, got %f", ordBullet.Order.OrderQty)
	}
}

type controllableStrategy struct {
	target strategy.TargetPosition
}

func (c *controllableStrategy) Name() string { return "controllable" }
func (c *controllableStrategy) Evaluate(input strategy.StrategyInput) strategy.TargetPosition {
	return c.target
}
func (c *controllableStrategy) AnalysisLogger() *slog.Logger { return slog.Default() }

func TestSniperNest_AggregatedReconciliation_OffsetExit(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratLong := &controllableStrategy{target: strategy.TargetPosition{Qty: 0}}
	stratShort := &controllableStrategy{target: strategy.TargetPosition{Qty: -100}}

	sniperLong := NewSniper("sniper-long", sym, stratLong, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sniperShort := NewSniper("sniper-short", sym, stratShort, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)

	nest := NewSniperNest("7203", sym, []*Sniper{sniperLong, sniperShort}, nil)

	// 1. ショート建玉（100株）を保有している状態を作る
	nest.positions.ApplyExecution("sniper-short", "7203", order.Execution{
		ID:    "exec-short-1",
		Price: 2000,
		Qty:   100,
	}, order.ACTION_SELL, nil, func(_ string, pnl float64) {})

	if nest.positions.HoldQty() != -100 {
		t.Fatalf("expected initial holdQty -100, got %f", nest.positions.HoldQty())
	}

	// 2. 次のTickでロングスナイパーが「上昇モメンタム検知で +100株 買いたい」と表明
	//    ショートスナイパーは依然として「自分は -100株 を持ちたい」と表明
	stratLong.target = strategy.TargetPosition{Qty: 100, Reason: "MOMENTUM_LONG_ENTRY"}
	stratShort.target = strategy.TargetPosition{Qty: -100, Reason: "HOLD_SHORT"}

	actions := nest.HandleTick(tick.Tick{Price: 2005, CurrentPriceTime: time.Now()})

	// 3. 検証:
	//    ネット目標数量 = (+100) + (-100) = 0株
	//    物理建玉(-100)に対してネット目標が0なので、ショート建玉の「相殺決済（返済買い注文 100株）」が発注されること！
	if len(actions) == 0 {
		t.Fatalf("expected offset exit action, but got 0 actions")
	}

	var exitOrderFound bool
	for _, act := range actions {
		if ordBullet, ok := act.Bullet.(OrderBullet); ok {
			ord := ordBullet.Order
			if ord.Action == order.ACTION_BUY && ord.CashMargin == order.CASH_MARGIN_MARGIN_EXIT {
				exitOrderFound = true
				if ord.OrderQty != 100 {
					t.Errorf("expected exit qty 100, got %f", ord.OrderQty)
				}
				if act.SniperID != "sniper-short" {
					t.Errorf("expected exit sniper 'sniper-short', got %s", act.SniperID)
				}
			}
			// ロングの新規エントリーは両建て防止のため相殺決済中は発注されないこと
			if ord.Action == order.ACTION_BUY && ord.CashMargin == order.CASH_MARGIN_MARGIN_ENTRY {
				t.Errorf("unexpected new long entry order while offset exit is executing")
			}
		}
	}

	if !exitOrderFound {
		t.Fatalf("expected offset buy-to-cover exit order, but not found in actions: %+v", actions)
	}
}

func TestSniperNest_AggregatedReconciliation_OffsetExit_LongToShort(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratLong := &controllableStrategy{target: strategy.TargetPosition{Qty: 100}}
	stratShort := &controllableStrategy{target: strategy.TargetPosition{Qty: 0}}

	sniperLong := NewSniper("sniper-long", sym, stratLong, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sniperShort := NewSniper("sniper-short", sym, stratShort, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)

	nest := NewSniperNest("7203", sym, []*Sniper{sniperLong, sniperShort}, nil)

	// 1. ロング建玉（100株）を保有している状態を作る
	nest.positions.ApplyExecution("sniper-long", "7203", order.Execution{
		ID:    "exec-long-1",
		Price: 2000,
		Qty:   100,
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	if nest.positions.HoldQty() != 100 {
		t.Fatalf("expected initial holdQty 100, got %f", nest.positions.HoldQty())
	}

	// 2. 次のTickでショートスナイパーが「下落モメンタム検知で -100株 売りたい」と表明
	//    ロングスナイパーは依然として「自分は +100株 を持ちたい」と表明
	stratLong.target = strategy.TargetPosition{Qty: 100, Reason: "HOLD_LONG"}
	stratShort.target = strategy.TargetPosition{Qty: -100, Reason: "MOMENTUM_SHORT_ENTRY"}

	actions := nest.HandleTick(tick.Tick{Price: 1995, CurrentPriceTime: time.Now()})

	// 3. 検証:
	//    ネット目標数量 = (+100) + (-100) = 0株
	//    物理建玉(+100)に対してネット目標が0なので、ロング建玉の「相殺決済（返済売り注文 100株）」が発注されること！
	if len(actions) == 0 {
		t.Fatalf("expected offset exit action, but got 0 actions")
	}

	var exitOrderFound bool
	for _, act := range actions {
		if ordBullet, ok := act.Bullet.(OrderBullet); ok {
			ord := ordBullet.Order
			if ord.Action == order.ACTION_SELL && ord.CashMargin == order.CASH_MARGIN_MARGIN_EXIT {
				exitOrderFound = true
				if ord.OrderQty != 100 {
					t.Errorf("expected exit qty 100, got %f", ord.OrderQty)
				}
				if act.SniperID != "sniper-long" {
					t.Errorf("expected exit sniper 'sniper-long', got %s", act.SniperID)
				}
			}
			// ショートの新規エントリーは両建て防止のため相殺決済中は発注されないこと
			if ord.Action == order.ACTION_SELL && ord.CashMargin == order.CASH_MARGIN_MARGIN_ENTRY {
				t.Errorf("unexpected new short entry order while offset exit is executing")
			}
		}
	}

	if !exitOrderFound {
		t.Fatalf("expected offset sell exit order, but not found in actions: %+v", actions)
	}
}

// TestSniperNest_AggregatedReconciliation_NoFriendlyFire は、
// ロング戦略が +100株 要求し、ショート戦略が 0株 要求のとき、
// ショート戦略がロング建玉を誤って返済決済（味方殺し）しないことを保証するテストです。
func TestSniperNest_AggregatedReconciliation_NoFriendlyFire(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratLong := &controllableStrategy{target: strategy.TargetPosition{Qty: 100}}
	stratShort := &controllableStrategy{target: strategy.TargetPosition{Qty: 0}}

	sniperLong := NewSniper("sniper-long", sym, stratLong, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sniperShort := NewSniper("sniper-short", sym, stratShort, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)

	nest := NewSniperNest("7203", sym, []*Sniper{sniperLong, sniperShort}, nil)

	// 1. 物理ロング建玉 100株 が既に存在している状態
	nest.positions.ApplyExecution("sniper-long", "7203", order.Execution{
		ID:    "exec-long-1",
		Price: 2000,
		Qty:   100,
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	if nest.positions.HoldQty() != 100 {
		t.Fatalf("expected initial holdQty 100, got %f", nest.positions.HoldQty())
	}

	// 2. Tick受信（ロングは+100維持、ショートは0表明）
	actions := nest.HandleTick(tick.Tick{Price: 2005, CurrentPriceTime: time.Now()})

	// 3. 検証:
	//    ネット目標数量は +100株。
	//    既に建玉 +100株 があるため、新規発注も返済決済もゼロ（actions = 0）であるべき！
	//    （以前のバグではショートのTarget=0が誤返済売りを発注していた）
	for _, act := range actions {
		if ordBullet, ok := act.Bullet.(OrderBullet); ok {
			ord := ordBullet.Order
			if ord.CashMargin == order.CASH_MARGIN_MARGIN_EXIT {
				t.Fatalf("🚨 味方殺し検知: ショートのTarget=0がロング建玉を返済売り決済しようとしました: %+v", ord)
			}
		}
	}
}

func TestSniperNest_PositionScaleDown_ExitOrder(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// 1. Long Scale Down: Hold 300 shares Long, Target drops to 200 shares Long
	nest.positions.ApplyExecution(sniperID, "7203", order.Execution{
		ID:    "exec-1",
		Price: 2000,
		Qty:   300,
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	targetLong200 := strategy.TargetPosition{
		Qty:       200,
		Price:     0,
		OrderType: order.ORDER_TYPE_MARKET,
		Reason:    "SCALE_DOWN_200",
	}

	bulletLong := nest.ReconcileTarget(sniperID, tick.Tick{Price: 2000}, targetLong200, order.EXCHANGE_TOSHO, order.TRADE_TYPE_GENERAL_DAY, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})
	if bulletLong == nil {
		t.Fatalf("expected exit bullet on scale down, got nil")
	}
	ordBulletLong, ok := bulletLong.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", bulletLong)
	}
	if ordBulletLong.Order.Action != order.ACTION_SELL {
		t.Errorf("expected ACTION_SELL for long scale down, got %v", ordBulletLong.Order.Action)
	}
	if ordBulletLong.Order.CashMargin != order.CASH_MARGIN_MARGIN_EXIT {
		t.Errorf("expected CASH_MARGIN_MARGIN_EXIT for long scale down, got %v", ordBulletLong.Order.CashMargin)
	}
	if ordBulletLong.Order.OrderQty != 100 {
		t.Errorf("expected OrderQty 100 for long scale down, got %f", ordBulletLong.Order.OrderQty)
	}

	// 2. Short Scale Down: Reset to hold 300 shares Short, Target drops to 200 shares Short
	nestShort := NewSniperNest("7203", sym, nil, nil)
	nestShort.positions.ApplyExecution(sniperID, "7203", order.Execution{
		ID:    "exec-2",
		Price: 2000,
		Qty:   300,
	}, order.ACTION_SELL, nil, func(_ string, pnl float64) {})

	targetShort200 := strategy.TargetPosition{
		Qty:       -200,
		Price:     0,
		OrderType: order.ORDER_TYPE_MARKET,
		Reason:    "SCALE_DOWN_SHORT_200",
	}

	bulletShort := nestShort.ReconcileTarget(sniperID, tick.Tick{Price: 2000}, targetShort200, order.EXCHANGE_TOSHO, order.TRADE_TYPE_GENERAL_DAY, order.ACCOUNT_SPECIAL, &strategy.NoopPolicy{})
	if bulletShort == nil {
		t.Fatalf("expected exit bullet on short scale down, got nil")
	}
	ordBulletShort, ok := bulletShort.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", bulletShort)
	}
	if ordBulletShort.Order.Action != order.ACTION_BUY {
		t.Errorf("expected ACTION_BUY for short scale down, got %v", ordBulletShort.Order.Action)
	}
	if ordBulletShort.Order.CashMargin != order.CASH_MARGIN_MARGIN_EXIT {
		t.Errorf("expected CASH_MARGIN_MARGIN_EXIT for short scale down, got %v", ordBulletShort.Order.CashMargin)
	}
	if ordBulletShort.Order.OrderQty != 100 {
		t.Errorf("expected OrderQty 100 for short scale down, got %f", ordBulletShort.Order.OrderQty)
	}
}

func TestSniperNest_SameDirectionMultipleSnipers_IndependentHoldingsAndPnL(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratA := &controllableStrategy{target: strategy.TargetPosition{Qty: 100, Reason: "HOLD_A"}}
	stratB := &controllableStrategy{target: strategy.TargetPosition{Qty: 100, Reason: "ENTRY_B"}}

	sniperA := NewSniper("sniper-long-a", sym, stratA, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sniperB := NewSniper("sniper-long-b", sym, stratB, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)

	nest := NewSniperNest("7203", sym, []*Sniper{sniperA, sniperB}, nil)

	// 1. sniper-long-a holds 100 @ 2000; sniper-long-b holds 0 and requests +100
	nest.positions.ApplyExecution("sniper-long-a", "7203", order.Execution{
		ID:    "hold-a-1",
		Price: 2000,
		Qty:   100,
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2010, CurrentPriceTime: time.Now()})
	if len(actions) != 1 {
		t.Fatalf("expected 1 entry action for sniper-long-b, got %d: %+v", len(actions), actions)
	}
	if actions[0].SniperID != "sniper-long-b" {
		t.Fatalf("expected action for sniper-long-b, got %s", actions[0].SniperID)
	}
	ordBullet, ok := actions[0].Bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", actions[0].Bullet)
	}
	if ordBullet.Order.Action != order.ACTION_BUY || ordBullet.Order.CashMargin != order.CASH_MARGIN_MARGIN_ENTRY || ordBullet.Order.OrderQty != 100 {
		t.Fatalf("unexpected entry order for sniper-long-b: %+v", ordBullet.Order)
	}

	// Simulate sniper-long-b's entry order filling at 2010
	nest.DestroySendingOrder("sniper-long-b", ordBullet.Order)
	nest.positions.ApplyExecution("sniper-long-b", "7203", order.Execution{
		ID:    "hold-b-1",
		Price: 2010,
		Qty:   100,
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	// 2. Verify per-sniper unrealized PnL at price 2020
	//    sniper-long-a: (2020 - 2000) * 100 = 2000
	//    sniper-long-b: (2020 - 2010) * 100 = 1000
	if pnlA := nest.GetUnrealizedPnL("sniper-long-a", 2020); pnlA != 2000 {
		t.Errorf("expected sniper-long-a unrealized PnL 2000, got %f", pnlA)
	}
	if pnlB := nest.GetUnrealizedPnL("sniper-long-b", 2020); pnlB != 1000 {
		t.Errorf("expected sniper-long-b unrealized PnL 1000, got %f", pnlB)
	}

	// 3. sniper-long-a exits (Qty: 0) while sniper-long-b holds (Qty: 100)
	//    Only sniper-long-a's hold-a-1 should be closed; sniper-long-b must remain untouched.
	stratA.target = strategy.TargetPosition{Qty: 0, OrderType: order.ORDER_TYPE_MARKET, Reason: "EXIT_A"}
	stratB.target = strategy.TargetPosition{Qty: 100, Reason: "HOLD_B"}

	exitActions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2020, CurrentPriceTime: time.Now()})
	if len(exitActions) != 1 {
		t.Fatalf("expected 1 exit action for sniper-long-a, got %d: %+v", len(exitActions), exitActions)
	}
	if exitActions[0].SniperID != "sniper-long-a" {
		t.Fatalf("expected exit action for sniper-long-a, got %s", exitActions[0].SniperID)
	}
	exitBullet, ok := exitActions[0].Bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", exitActions[0].Bullet)
	}
	if exitBullet.Order.CashMargin != order.CASH_MARGIN_MARGIN_EXIT || exitBullet.Order.OrderQty != 100 {
		t.Fatalf("unexpected exit order: %+v", exitBullet.Order)
	}
	if exitBullet.Order.Request == nil || len(exitBullet.Order.Request.ClosePositions) != 1 || exitBullet.Order.Request.ClosePositions[0].HoldID != "hold-a-1" {
		t.Fatalf("expected exit order to close hold-a-1 only, got %+v", exitBullet.Order.Request)
	}
}

func TestSniperNest_ExitOrderQtyClampedToMatchedClosePositions(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"

	// 200 shares held, 100 already locked by another order -> only 100 available
	nest.positions.ApplyExecution(sniperID, "7203", order.Execution{
		ID:    "hold-1",
		Price: 2000,
		Qty:   200,
	}, order.ACTION_BUY, nil, nil)
	if err := nest.positions.LockPositions("other-exit", []order.ClosePosition{{HoldID: "hold-1", Qty: 100}}); err != nil {
		t.Fatalf("LockPositions failed: %v", err)
	}

	entry, _ := nest.buildOrderPairFromTarget(
		sniperID,
		strategy.TargetPosition{Qty: 0, OrderType: order.ORDER_TYPE_MARKET, Reason: "EXIT"},
		order.ACTION_SELL,
		200,
		order.CASH_MARGIN_MARGIN_EXIT,
		order.EXCHANGE_TOSHO,
		order.TRADE_TYPE_GENERAL_DAY,
		order.ACCOUNT_SPECIAL,
	)
	if entry == nil {
		t.Fatalf("expected exit order for remaining 100 shares, got nil")
	}
	if entry.OrderQty != 100 {
		t.Fatalf("expected OrderQty clamped to matched ClosePositions sum (100), got %v", entry.OrderQty)
	}
	if len(entry.Request.ClosePositions) != 1 || entry.Request.ClosePositions[0].Qty != 100 {
		t.Fatalf("unexpected ClosePositions: %+v", entry.Request.ClosePositions)
	}
}

func TestSniperNest_PartialFill_NoDoubleCountingInCommittedAndVirtualPos(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	s := NewSniper("sniper-1", sym, &controllableStrategy{}, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{s}, nil)

	// 100 shares already physically filled from a 200-share market buy order
	nest.positions.ApplyExecution(s.ID, "7203", order.Execution{
		ID:    "exec-1",
		Price: 2000,
		Qty:   100,
	}, order.ACTION_BUY, nil, nil)

	partOrd := order.NewOrder("ord-1", "7203", order.ACTION_BUY, 0, 200,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	partOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	partOrd.CumQty = 100
	partOrd.AddExecution(order.Execution{ID: "exec-1", Price: 2000, Qty: 100})
	nest.AddOrder(s.ID, partOrd)

	committed := nest.GetCommittedPosition(s.ID)
	if committed.TotalQty != 200 {
		t.Errorf("expected CommittedPosition.TotalQty == 200 (100 physical + 100 remaining), got %v", committed.TotalQty)
	}

	obs := nest.PrepareObservation(s.ID, tick.Tick{Symbol: "7203", Price: 2000})
	vpos := s.CalculateVirtualPosition(obs.Positions, obs.ActiveOrders)
	if vpos.Qty != 200 {
		t.Errorf("expected VirtualPosition.Qty == 200 (no double counting), got %v", vpos.Qty)
	}
}

func TestSniperNest_LocalIDResolved_UpdatesPositionLockOrderID(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	nest := NewSniperNest("7203", sym, nil, nil)
	sniperID := "sniper-1"
	now := time.Now()

	// 1. Hold 100 shares and add a local-ID exit order that locks the position under local ID
	nest.positions.ApplyExecution(sniperID, "7203", order.Execution{
		ID:            "hold-1",
		Price:         2000,
		Qty:           100,
		ExecutionTime: now,
	}, order.ACTION_BUY, nil, nil)

	localID := order.GenerateLocalID()
	exitOrd := order.NewOrder(localID, "7203", order.ACTION_SELL, 2010, 100,
		order.WithType(order.ORDER_TYPE_LIMIT),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			ClosePositions: []order.ClosePosition{{HoldID: "hold-1", Qty: 100}},
		}),
	)
	exitOrd.CreatedAt = now
	exitOrd.ToPending()
	nest.AddOrder(sniperID, exitOrd)

	// 2. Polling report resolves localID -> server-999 AND already shows CANCELED
	serverOrd := order.NewOrder("server-999", "7203", order.ACTION_SELL, 2010, 100,
		order.WithType(order.ORDER_TYPE_LIMIT),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
	)
	serverOrd.CreatedAt = now
	serverOrd.BypassTransition(order.ORDER_STATUS_CANCELED, order.STATE_CLOSED)

	nest.Update(order.Orders{Orders: []order.Order{*serverOrd}}, now.Add(time.Second))

	// Lock must be completely released (AvailableQty == 100)
	posCopy := nest.positions.GetCopy()
	if len(posCopy) != 1 {
		t.Fatalf("expected 1 position, got %d", len(posCopy))
	}
	if posCopy[0].AvailableQty() != 100 {
		t.Fatalf("expected AvailableQty 100 after LOCAL_ID_RESOLVED cancel, got %v (locks=%+v)", posCopy[0].AvailableQty(), posCopy[0].Locks)
	}
}

func TestSniperNest_OffsetExit_MultipleOpposingSnipersParallel(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratShortA := &controllableStrategy{target: strategy.TargetPosition{Qty: -100}}
	stratShortB := &controllableStrategy{target: strategy.TargetPosition{Qty: -100}}
	stratLongC := &controllableStrategy{target: strategy.TargetPosition{Qty: 300}}

	sA := NewSniper("sniper-short-a", sym, stratShortA, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sB := NewSniper("sniper-short-b", sym, stratShortB, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sC := NewSniper("sniper-long-c", sym, stratLongC, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{sA, sB, sC}, nil)

	nest.positions.ApplyExecution("sniper-short-a", "7203", order.Execution{ID: "hold-sa", Price: 2000, Qty: 100}, order.ACTION_SELL, nil, nil)
	nest.positions.ApplyExecution("sniper-short-b", "7203", order.Execution{ID: "hold-sb", Price: 2000, Qty: 100}, order.ACTION_SELL, nil, nil)

	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2005, CurrentPriceTime: time.Now()})
	if len(actions) != 2 {
		t.Fatalf("expected 2 parallel offset exit actions (for short-a and short-b), got %d: %+v", len(actions), actions)
	}
	seen := make(map[string]bool)
	for _, act := range actions {
		seen[act.SniperID] = true
	}
	if !seen["sniper-short-a"] || !seen["sniper-short-b"] {
		t.Fatalf("expected both sniper-short-a and sniper-short-b to exit in parallel, got %+v", seen)
	}
}

func TestSniperNest_CancelOpposingEntry_ByOrderActionNotSniperID(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	// スナイパーIDに "long" / "short" を含まない命名でも注文の Action で反対側エントリーがキャンセルされること
	stratAlpha := &controllableStrategy{target: strategy.TargetPosition{Qty: 0}}
	stratBeta := &controllableStrategy{target: strategy.TargetPosition{Qty: 100, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}}

	sAlpha := NewSniper("alpha_bot_7203", sym, stratAlpha, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sBeta := NewSniper("beta_bot_7203", sym, stratBeta, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{sAlpha, sBeta}, nil)

	// alpha_bot_7203 に未約定の新規売り注文、beta_bot_7203 に未約定の新規買い注文を登録
	sellEntry := order.NewOrder("sell-entry-1", "7203", order.ACTION_SELL, 2010, 100,
		order.WithType(order.ORDER_TYPE_LIMIT),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	sellEntry.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)
	nest.AddOrder("alpha_bot_7203", sellEntry)

	buyEntry := order.NewOrder("buy-entry-1", "7203", order.ACTION_BUY, 2000, 100,
		order.WithType(order.ORDER_TYPE_LIMIT),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	buyEntry.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)
	nest.AddOrder("beta_bot_7203", buyEntry)

	// ネット目標 +100（ロング優勢）のとき、sell-entry-1 のみキャンセルされ buy-entry-1 は維持されること
	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2005, CurrentPriceTime: time.Now()})
	if len(actions) != 1 {
		t.Fatalf("expected 1 cancel action for sell-entry-1, got %d: %+v", len(actions), actions)
	}
	cb, ok := actions[0].Bullet.(CancelBullet)
	if !ok || cb.OrderID != "sell-entry-1" || actions[0].SniperID != "alpha_bot_7203" {
		t.Fatalf("expected CancelBullet for alpha_bot_7203/sell-entry-1, got %+v", actions[0])
	}
}

type testRejectError struct {
	posMissing bool
}

func (e testRejectError) Error() string           { return "test reject" }
func (e testRejectError) IsRejected() bool        { return true }
func (e testRejectError) IsPositionMissing() bool { return e.posMissing }

func TestSniperNest_HandleOrderRejection_TriggersExitCooldown(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	strat := &controllableStrategy{target: strategy.TargetPosition{Qty: 0, OrderType: order.ORDER_TYPE_MARKET, Reason: "EXIT"}}
	s := NewSniper("sniper-1", sym, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{s}, nil)

	// 100株のロング建玉を保有
	baseTime := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	nest.positions.ApplyExecution("sniper-1", "7203", order.Execution{
		ID:            "hold-1",
		Price:         2000,
		Qty:           100,
		ExecutionTime: baseTime.Add(-10 * time.Second),
	}, order.ACTION_BUY, nil, nil)

	// 初回Tickで返済注文が発行される
	acts := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2010, CurrentPriceTime: baseTime})
	if len(acts) != 1 {
		t.Fatalf("expected 1 exit action, got %d", len(acts))
	}
	exitOrd := acts[0].Bullet.(OrderBullet).Order

	// HTTP 400 (Code 8 以外: 例 建玉拘束解除待ち 1009001) による拒絶を通知
	nest.HandleOrderRejection("sniper-1", exitOrd, testRejectError{posMissing: false})

	// 建玉は削除されずに残っていること
	if got := nest.HoldQty("sniper-1"); got != 100 {
		t.Fatalf("expected position to remain 100 on non-Code8 reject, got %f", got)
	}

	// 100ms後の次Tickでは1秒クールダウン中のため返済注文を連射しないこと
	actsSoon := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2010, CurrentPriceTime: baseTime.Add(100 * time.Millisecond)})
	if len(actsSoon) != 0 {
		t.Fatalf("expected 0 actions during 1s exit cooldown, got %+v", actsSoon)
	}

	// 1.1秒後にはクールダウン解除され、再度返済注文が発行されること
	actsAfter := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2010, CurrentPriceTime: baseTime.Add(1100 * time.Millisecond)})
	if len(actsAfter) != 1 {
		t.Fatalf("expected 1 exit action after cooldown elapsed, got %d", len(actsAfter))
	}
}

func TestSniperNest_UpdateOrders_UsesWallClockByDefaultEvenWithStaleTick(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	strat := &controllableStrategy{target: strategy.TargetPosition{Qty: 0}}
	s := NewSniper("sniper-1", sym, strat, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{s}, nil)

	// 5分前の古いTickしか来ていない閑散銘柄を模擬
	nest.PrepareObservation("sniper-1", tick.Tick{
		Symbol:           "7203",
		Price:            2000,
		CurrentPriceTime: time.Now().Add(-5 * time.Minute),
	})

	// ローカル注文を追加し、直近の実時刻で取引所に受け付けられたAPI注文レポートを投入
	localOrd := order.NewOrder("local-stale-1", "7203", order.ACTION_BUY, 2000, 100)
	localOrd.ToPending()
	nest.AddOrder("sniper-1", localOrd)

	apiOrd := order.NewOrder("server-live-1", "7203", order.ACTION_BUY, 2000, 100)
	apiOrd.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)
	apiOrd.CreatedAt = time.Now()

	// デフォルト時計（本番）は time.Now() を使うため、lastTickTime が5分前でも正しくID解決されること
	nest.UpdateOrders(order.Orders{Orders: []order.Order{*apiOrd}})

	active := nest.GetActiveOrders()
	if len(active) != 1 || active[0].ID != "server-live-1" {
		t.Fatalf("expected local order ID to be resolved to server-live-1 even with stale lastTickTime, got %+v", active)
	}
}

// TestSniperNest_AggregatedReconciliation_CapsNewEntryToNetTarget は、
// 複数スナイパーで反対方向の希望があるとき、個別スナイパーの数量ではなく
// ネット目標数量（totalTargetQty）でキャップされた数量のみ発注されることを検証します (Issue #156)。
func TestSniperNest_AggregatedReconciliation_CapsNewEntryToNetTarget(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}

	// 1. ロング優勢: Long(+200) + Short(-100) = Net(+100) -> 買い新規は 100株 のみ
	stratLong := &controllableStrategy{target: strategy.TargetPosition{
		Qty:       200,
		Price:     2000,
		OrderType: order.ORDER_TYPE_LIMIT,
		Reason:    "LONG_ENTRY",
	}}
	stratShort := &controllableStrategy{target: strategy.TargetPosition{
		Qty:       -100,
		Price:     2005,
		OrderType: order.ORDER_TYPE_LIMIT,
		Reason:    "SHORT_ENTRY",
	}}
	sLong := NewSniper("sniper-long", sym, stratLong, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sShort := NewSniper("sniper-short", sym, stratShort, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{sLong, sShort}, nil)

	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2000, CurrentPriceTime: time.Now()})
	if len(actions) != 1 {
		t.Fatalf("expected 1 net-capped buy action, got %d: %+v", len(actions), actions)
	}
	ob, ok := actions[0].Bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", actions[0].Bullet)
	}
	if ob.Order.Action != order.ACTION_BUY || ob.Order.CashMargin != order.CASH_MARGIN_MARGIN_ENTRY {
		t.Fatalf("expected BUY ENTRY order, got %+v", ob.Order)
	}
	if ob.Order.OrderQty != 100 {
		t.Fatalf("expected OrderQty capped to net target 100, got %f", ob.Order.OrderQty)
	}
	if ob.Order.OrderPrice != 2000 || ob.Order.Type != order.ORDER_TYPE_LIMIT {
		t.Fatalf("expected limit order price 2000 preserved, got price=%f type=%v", ob.Order.OrderPrice, ob.Order.Type)
	}

	// 2. ショート優勢: Short(-300) + Long(+100) = Net(-200) -> 売り新規は 200株 のみ
	stratLong2 := &controllableStrategy{target: strategy.TargetPosition{Qty: 100, OrderType: order.ORDER_TYPE_MARKET}}
	stratShort2 := &controllableStrategy{target: strategy.TargetPosition{Qty: -300, OrderType: order.ORDER_TYPE_MARKET, Reason: "SHORT_ENTRY"}}
	sLong2 := NewSniper("sniper-long", sym, stratLong2, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sShort2 := NewSniper("sniper-short", sym, stratShort2, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest2 := NewSniperNest("7203", sym, []*Sniper{sLong2, sShort2}, nil)

	actions2 := nest2.HandleTick(tick.Tick{Symbol: "7203", Price: 2000, CurrentPriceTime: time.Now()})
	if len(actions2) != 1 {
		t.Fatalf("expected 1 net-capped sell action, got %d: %+v", len(actions2), actions2)
	}
	ob2, ok := actions2[0].Bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", actions2[0].Bullet)
	}
	if ob2.Order.Action != order.ACTION_SELL || ob2.Order.CashMargin != order.CASH_MARGIN_MARGIN_ENTRY || ob2.Order.OrderQty != 200 {
		t.Fatalf("expected SELL ENTRY 200, got %+v", ob2.Order)
	}
}

func TestSniperNest_AggregatedReconciliation_ScalesDownExistingHoldToNetTarget(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratLong := &controllableStrategy{target: strategy.TargetPosition{Qty: 200, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT, Reason: "HOLD_LONG"}}
	stratShort := &controllableStrategy{target: strategy.TargetPosition{Qty: -100, OrderType: order.ORDER_TYPE_MARKET, Reason: "SHORT_SIGNAL"}}

	sLong := NewSniper("sniper-long", sym, stratLong, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sShort := NewSniper("sniper-short", sym, stratShort, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{sLong, sShort}, nil)

	// sniper-long が既に 200株 保有中
	nest.positions.ApplyExecution("sniper-long", "7203", order.Execution{
		ID:    "hold-long-200",
		Price: 2000,
		Qty:   200,
	}, order.ACTION_BUY, nil, nil)

	// Net = +200 + (-100) = +100 -> 既存 200株 を 100株 に縮小するため成行返済売り 100株 が発注されること
	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2010, CurrentPriceTime: time.Now()})
	if len(actions) != 1 {
		t.Fatalf("expected 1 scale-down exit action, got %d: %+v", len(actions), actions)
	}
	ob, ok := actions[0].Bullet.(OrderBullet)
	if !ok {
		t.Fatalf("expected OrderBullet, got %T", actions[0].Bullet)
	}
	if ob.Order.Action != order.ACTION_SELL || ob.Order.CashMargin != order.CASH_MARGIN_MARGIN_EXIT {
		t.Fatalf("expected SELL EXIT order, got %+v", ob.Order)
	}
	if ob.Order.OrderQty != 100 {
		t.Fatalf("expected scale-down exit qty 100, got %f", ob.Order.OrderQty)
	}
	if ob.Order.Type != order.ORDER_TYPE_MARKET || ob.Order.OrderPrice != 0 {
		t.Fatalf("expected market order for net scale-down exit, got type=%v price=%f", ob.Order.Type, ob.Order.OrderPrice)
	}
}

func TestSniperNest_AggregatedReconciliation_PrioritizesExistingHoldAndCancelsExcessEntry(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratLongA := &controllableStrategy{target: strategy.TargetPosition{Qty: 100, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}}
	stratLongB := &controllableStrategy{target: strategy.TargetPosition{Qty: 100, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}}
	stratShort := &controllableStrategy{target: strategy.TargetPosition{Qty: -100, OrderType: order.ORDER_TYPE_MARKET}}

	sLongA := NewSniper("sniper-long-a", sym, stratLongA, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sLongB := NewSniper("sniper-long-b", sym, stratLongB, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sShort := NewSniper("sniper-short", sym, stratShort, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{sLongA, sLongB, sShort}, nil)

	// sniper-long-a が 100株 保有中、sniper-long-b は未約定の買い新規 100株 を保有
	nest.positions.ApplyExecution("sniper-long-a", "7203", order.Execution{
		ID:    "hold-a",
		Price: 2000,
		Qty:   100,
	}, order.ACTION_BUY, nil, nil)
	pendingBuyB := order.NewOrder("buy-b-1", "7203", order.ACTION_BUY, 2000, 100,
		order.WithType(order.ORDER_TYPE_LIMIT),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	pendingBuyB.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)
	nest.AddOrder("sniper-long-b", pendingBuyB)

	// Net = +100 + +100 - 100 = +100
	// 保有中の sniper-long-a が枠 +100 を維持し、未保有の sniper-long-b の未約定注文 buy-b-1 のみキャンセルされること
	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2005, CurrentPriceTime: time.Now()})
	if len(actions) != 1 {
		t.Fatalf("expected 1 cancel action for sniper-long-b, got %d: %+v", len(actions), actions)
	}
	cb, ok := actions[0].Bullet.(CancelBullet)
	if !ok || cb.OrderID != "buy-b-1" || actions[0].SniperID != "sniper-long-b" {
		t.Fatalf("expected CancelBullet for sniper-long-b/buy-b-1, got %+v", actions[0])
	}
}

func TestSniperNest_AggregatedReconciliation_ClearsOpposingHoldEvenWhenNetPhysicalIsPositive(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratLong := &controllableStrategy{target: strategy.TargetPosition{Qty: 200, OrderType: order.ORDER_TYPE_MARKET}}
	stratShort := &controllableStrategy{target: strategy.TargetPosition{Qty: -100, OrderType: order.ORDER_TYPE_MARKET}}

	sLong := NewSniper("sniper-long", sym, stratLong, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sShort := NewSniper("sniper-short", sym, stratShort, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{sLong, sShort}, nil)

	// ネット物理建玉は +100 (> 0) だが、ショート建玉 (-100) が残存している状態
	nest.positions.ApplyExecution("sniper-long", "7203", order.Execution{ID: "hold-l", Price: 2000, Qty: 200}, order.ACTION_BUY, nil, nil)
	nest.positions.ApplyExecution("sniper-short", "7203", order.Execution{ID: "hold-s", Price: 2000, Qty: 100}, order.ACTION_SELL, nil, nil)

	// Net target = +100 (> 0): まず残存ショート建玉の相殺決済が優先されること
	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2005, CurrentPriceTime: time.Now()})
	if len(actions) != 1 {
		t.Fatalf("expected 1 opposing short exit action, got %d: %+v", len(actions), actions)
	}
	ob, ok := actions[0].Bullet.(OrderBullet)
	if !ok || actions[0].SniperID != "sniper-short" || ob.Order.Action != order.ACTION_BUY || ob.Order.CashMargin != order.CASH_MARGIN_MARGIN_EXIT || ob.Order.OrderQty != 100 {
		t.Fatalf("expected BUY EXIT 100 for sniper-short, got %+v", actions[0])
	}
}

func TestSniperNest_AggregatedReconciliation_KeepHoldBeforeAddOn(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratA := &controllableStrategy{target: strategy.TargetPosition{Qty: 200, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}}
	stratB := &controllableStrategy{target: strategy.TargetPosition{Qty: 100, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}}
	stratC := &controllableStrategy{target: strategy.TargetPosition{Qty: -100, OrderType: order.ORDER_TYPE_MARKET}}

	sA := NewSniper("sniper-a", sym, stratA, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sB := NewSniper("sniper-b", sym, stratB, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sC := NewSniper("sniper-c", sym, stratC, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{sA, sB, sC}, nil)

	// sniper-a (+100), sniper-b (+100) 保有中。Net目標 = +200 + +100 - 100 = +200
	nest.positions.ApplyExecution("sniper-a", "7203", order.Execution{ID: "hold-a", Price: 2000, Qty: 100}, order.ACTION_BUY, nil, nil)
	nest.positions.ApplyExecution("sniper-b", "7203", order.Execution{ID: "hold-b", Price: 2000, Qty: 100}, order.ACTION_BUY, nil, nil)

	// パス1で両者の保有維持分 (+100, +100) が優先確保され、不要な往復売買（sniper-b決済＋sniper-a買い増し）が起きないこと
	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2005, CurrentPriceTime: time.Now()})
	if len(actions) != 0 {
		t.Fatalf("expected 0 actions when existing holdings match net target, got %d: %+v", len(actions), actions)
	}
}

func TestSniperNest_AggregatedReconciliation_CancelsStaleDominantEntryWhenTargetDrops(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratA := &controllableStrategy{target: strategy.TargetPosition{Qty: 0}}
	stratB := &controllableStrategy{target: strategy.TargetPosition{Qty: 200, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}}

	sA := NewSniper("sniper-a", sym, stratA, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sB := NewSniper("sniper-b", sym, stratB, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{sA, sB}, nil)

	// sniper-a が未約定の買い新規 100株 を残したまま目標 0 に変化
	staleBuy := order.NewOrder("stale-buy-a", "7203", order.ACTION_BUY, 2000, 100,
		order.WithType(order.ORDER_TYPE_LIMIT),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	staleBuy.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)
	nest.AddOrder("sniper-a", staleBuy)

	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2005, CurrentPriceTime: time.Now()})

	var canceledStale bool
	var orderedB bool
	for _, act := range actions {
		switch b := act.Bullet.(type) {
		case CancelBullet:
			if act.SniperID == "sniper-a" && b.OrderID == "stale-buy-a" {
				canceledStale = true
			}
		case OrderBullet:
			if act.SniperID == "sniper-b" && b.Order.Action == order.ACTION_BUY && b.Order.OrderQty == 200 {
				orderedB = true
			}
		}
	}
	if !canceledStale {
		t.Fatalf("expected stale-buy-a to be canceled, got actions: %+v", actions)
	}
	if !orderedB {
		t.Fatalf("expected sniper-b buy 200 order, got actions: %+v", actions)
	}
}

func TestSniperNest_AggregatedReconciliation_CancelsPendingAddOnWhenCappedToHoldQty(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	stratA := &controllableStrategy{target: strategy.TargetPosition{Qty: 200, Price: 2000, OrderType: order.ORDER_TYPE_LIMIT}}
	stratB := &controllableStrategy{target: strategy.TargetPosition{Qty: -100, OrderType: order.ORDER_TYPE_MARKET}}

	sA := NewSniper("sniper-a", sym, stratA, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	sB := NewSniper("sniper-b", sym, stratB, &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := NewSniperNest("7203", sym, []*Sniper{sA, sB}, nil)

	// sniper-a が +100 保有中かつ未約定の買い増し新規 100株 を出している状態
	nest.positions.ApplyExecution("sniper-a", "7203", order.Execution{ID: "hold-a", Price: 2000, Qty: 100}, order.ACTION_BUY, nil, nil)
	addOnBuy := order.NewOrder("addon-buy-a", "7203", order.ACTION_BUY, 2000, 100,
		order.WithType(order.ORDER_TYPE_LIMIT),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	addOnBuy.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)
	nest.AddOrder("sniper-a", addOnBuy)

	// Net = +200 - 100 = +100 (保有数と同額にキャップ -> 積み増し枠 0 -> addon-buy-a がキャンセルされること)
	actions := nest.HandleTick(tick.Tick{Symbol: "7203", Price: 2005, CurrentPriceTime: time.Now()})
	if len(actions) != 1 {
		t.Fatalf("expected 1 cancel action for addon-buy-a, got %d: %+v", len(actions), actions)
	}
	cb, ok := actions[0].Bullet.(CancelBullet)
	if !ok || actions[0].SniperID != "sniper-a" || cb.OrderID != "addon-buy-a" {
		t.Fatalf("expected CancelBullet for sniper-a/addon-buy-a, got %+v", actions[0])
	}
}
