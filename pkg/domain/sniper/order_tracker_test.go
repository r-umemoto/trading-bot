package sniper_test

import (
	"testing"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/position"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper/strategy"
	"github.com/r-umemoto/trading-bot/pkg/domain/symbol"
	"github.com/r-umemoto/trading-bot/pkg/domain/tick"
)

func TestOrderTracker_BasicOperations(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"

	// 1. Add and GetActive / GetAllActive
	ord := order.NewOrder("local-1", "7203", order.ACTION_BUY, 2000, 100)
	ot.Add(sniperID, ord)

	active := ot.GetActive(sniperID)
	if len(active) != 1 || active[0].ID != "local-1" {
		t.Errorf("expected 1 active order, got %v", active)
	}

	allActive := ot.GetAllActive()
	if len(allActive) != 1 || allActive[0].ID != "local-1" {
		t.Errorf("expected 1 all active order, got %v", allActive)
	}

	// 2. UpdateOrderID
	ot.UpdateOrderID(sniperID, ord, "api-1")
	if ord.ID != "api-1" {
		t.Errorf("expected ID to be updated to api-1, got %s", ord.ID)
	}
	active = ot.GetActive(sniperID)
	if len(active) != 1 || active[0].ID != "api-1" {
		t.Errorf("expected active order ID updated in tracker, got %v", active)
	}

	// 3. RevertOrderStatus
	ot.RevertOrderStatus(sniperID, ord, order.ORDER_STATUS_WAITING)
	if ord.Status() != order.ORDER_STATUS_WAITING {
		t.Errorf("expected status to revert to WAITING, got %v", ord.Status())
	}

	// 4. Execution deduplication
	if ot.IsExecutionProcessed("exec-1") {
		t.Error("expected exec-1 to not be processed yet")
	}
	ot.MarkExecutionProcessed("exec-1")
	if !ot.IsExecutionProcessed("exec-1") {
		t.Error("expected exec-1 to be processed after marking")
	}
}

func TestOrderTracker_FailOrder(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"

	ord := order.NewOrder("local-1", "7203", order.ACTION_BUY, 2000, 100)
	ot.Add(sniperID, ord)

	// Non-existent order fail should return false
	ordUnknown := order.NewOrder("local-unknown", "7203", order.ACTION_BUY, 2000, 100)
	if ot.FailOrder(sniperID, ordUnknown) {
		t.Error("expected FailOrder for unknown order to return false")
	}

	// Active order fail should return true, transition, and move to tombstones
	if !ot.FailOrder(sniperID, ord) {
		t.Error("expected FailOrder for active order to return true")
	}
	if len(ot.GetActive(sniperID)) != 0 {
		t.Error("expected 0 active orders after fail")
	}
}

func TestOrderTracker_GetInflightStats(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"

	// Nil element handling
	ot.Add(sniperID, nil)

	// 1. Preparing Entry Buy
	o1 := order.NewOrder("o1", "7203", order.ACTION_BUY, 2000, 100)
	o1.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_PREPARING)
	o1.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY

	// 2. Outstanding Exit Buy with ClosePositions (exits lock)
	o2 := order.NewOrder("o2", "7203", order.ACTION_BUY, 2010, 50)
	o2.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	o2.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	o2.Request = &order.OrderRequest{
		ClosePositions: []order.ClosePosition{
			{HoldID: "exec-parent-1", Qty: 50},
		},
	}

	// 3. Outstanding Entry Sell (short entry)
	o3 := order.NewOrder("o3", "7203", order.ACTION_SELL, 1990, 30)
	o3.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	o3.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY

	// 4. Cancel Sent Order
	o4 := order.NewOrder("o4", "7203", order.ACTION_BUY, 2000, 10)
	o4.BypassTransition(order.ORDER_STATUS_CANCEL_SENT, order.STATE_CANCELING)

	// 5. Parent order with executions and IfDone exit
	oParent := order.NewOrder("oParent", "7203", order.ACTION_BUY, 2000, 100)
	oParent.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	oParent.AddExecution(order.Execution{ID: "exec-child-buy", Qty: 80, Price: 2000})
	oParent.AddExecution(order.Execution{ID: "exec-parent-1", Qty: 50, Price: 2000}) // Already covered by o2 ClosePositions, should be ignored for exit

	oChildBuy := order.NewOrder("oChildBuy", "7203", order.ACTION_BUY, 2010, 100)
	oChildBuy.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	oParent.IfDone = oChildBuy

	// 6. Parent order (short) with IfDone exit (sell exit)
	oParentShort := order.NewOrder("oParentShort", "7203", order.ACTION_SELL, 2000, 100)
	oParentShort.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	oParentShort.AddExecution(order.Execution{ID: "exec-child-sell", Qty: 40, Price: 2000})

	oChildSell := order.NewOrder("oChildSell", "7203", order.ACTION_SELL, 1990, 100)
	oChildSell.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	oParentShort.IfDone = oChildSell

	// 7. Synthetic Fill Expected order with IfDone exit (sell exit)
	oSynth := order.NewOrder("oSynth", "7203", order.ACTION_BUY, 2000, 15)
	oSynth.BypassTransition(order.ORDER_STATUS_FILL_EXPECTED, order.STATE_ACTIVE)
	oSynth.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY

	oSynthChild := order.NewOrder("oSynthChild", "7203", order.ACTION_SELL, 2020, 15)
	oSynthChild.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	oSynth.IfDone = oSynthChild

	// 8. Outstanding Exit Sell
	oExitSell := order.NewOrder("oExitSell", "7203", order.ACTION_SELL, 1990, 20)
	oExitSell.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	oExitSell.CashMargin = order.CASH_MARGIN_MARGIN_EXIT

	// 9. Synthetic Fill Expected order with IfDone exit (buy exit)
	oSynthShort := order.NewOrder("oSynthShort", "7203", order.ACTION_SELL, 2000, 25)
	oSynthShort.BypassTransition(order.ORDER_STATUS_FILL_EXPECTED, order.STATE_ACTIVE)
	oSynthShort.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY

	oSynthChild2 := order.NewOrder("oSynthChild2", "7203", order.ACTION_BUY, 1980, 25)
	oSynthChild2.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	oSynthShort.IfDone = oSynthChild2

	ot.Add(sniperID, o1)
	ot.Add(sniperID, o2)
	ot.Add(sniperID, o3)
	ot.Add(sniperID, o4)
	ot.Add(sniperID, oParent)
	ot.Add(sniperID, oParentShort)
	ot.Add(sniperID, oSynth)
	ot.Add(sniperID, oExitSell)
	ot.Add(sniperID, oSynthShort)

	stats := ot.GetInflightStats(sniperID)

	// Inflight entries
	// o1 (100) + oParent (100) = 200
	if stats.InflightBuyEntry != 200 {
		t.Errorf("expected InflightBuyEntry 200, got %f", stats.InflightBuyEntry)
	}
	// o3 (30) + oParentShort (100) = 130
	if stats.InflightSellEntry != 130 {
		t.Errorf("expected InflightSellEntry 130, got %f", stats.InflightSellEntry)
	}

	// Inflight exits
	// o2 exit buy (50) + oParent exit buy (80) + oSynthShort exit buy (25) = 155
	if stats.InflightBuyExit != 155 {
		t.Errorf("expected InflightBuyExit 155, got %f", stats.InflightBuyExit)
	}
	// oParentShort exit sell (40) + oSynth exit sell (15) + oExitSell exit sell (20) = 75
	if stats.InflightSellExit != 75 {
		t.Errorf("expected InflightSellExit 75, got %f", stats.InflightSellExit)
	}

	// Canceling orders
	if len(stats.CancelingOrders) != 1 || stats.CancelingOrders[0].ID != "o4" {
		t.Errorf("expected canceling orders list to contain o4, got %v", stats.CancelingOrders)
	}

	// Preparing order
	if stats.PreparingOrder != o1 {
		t.Errorf("expected preparing order to be o1, got %+v", stats.PreparingOrder)
	}

	// Outstanding order
	if stats.OutstandingOrder == nil {
		t.Error("expected outstanding order not to be nil")
	}
}

func TestOrderTracker_Update(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"
	sym := symbol.Symbol{Code: "7203"}

	// 1. Setup active order and tombstone
	ord := order.NewOrder("order-1", "7203", order.ACTION_BUY, 2000, 100)
	ord.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	ot.Add(sniperID, ord)

	// Add a tombstone order that should remain (younger than 30s)
	tombstoneOrd := order.NewOrder("tombstone-local", "7203", order.ACTION_BUY, 2000, 100)
	ot.Add(sniperID, tombstoneOrd)
	ot.FailOrder(sniperID, tombstoneOrd) // puts it in tombstones

	// 2. Setup report containing completed order (status FILLED) and execution
	reportOrd := order.NewOrder("order-1", "7203", order.ACTION_BUY, 2000, 100)
	reportOrd.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	reportOrd.Executions = []order.Execution{
		{ID: "exec-1", Price: 2000, Qty: 100, ExecutionTime: time.Now()},
	}

	report := order.Orders{
		Orders: []order.Order{*reportOrd},
	}

	executionCalled := false
	ot.Update(report, sym, time.Now(), func(sID string, exec order.Execution, act order.Action, createdAt time.Time, parentOrder *order.Order) {
		if sID != sniperID || exec.ID != "exec-1" || act != order.ACTION_BUY || parentOrder != ord {
			t.Errorf("unexpected execution callback parameters: sID=%s, exec=%+v, act=%s, parent=%+v", sID, exec, act, parentOrder)
		}
		executionCalled = true
	})

	if !executionCalled {
		t.Error("expected execution callback to be called")
	}

	// Check that the order is no longer active
	if len(ot.GetActive(sniperID)) != 0 {
		t.Error("expected order-1 to be pruned from active orders since it is completed")
	}

	// Tombstone should still be there (now < entry.deletedAt + 30s)
	// Now call Update with future time (now + 31s) to trigger tombstone cleanup
	ot.Update(report, sym, time.Now().Add(31*time.Second), func(sID string, exec order.Execution, act order.Action, createdAt time.Time, parentOrder *order.Order) {})
}

func TestOrderTracker_PrepareActiveOrders(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"

	// Add preparing order
	ord := order.NewOrder("local-1", "7203", order.ACTION_BUY, 2000, 100)
	ot.Add(sniperID, ord)

	sniper.ApplyPolicyHelper(&strategy.NoopPolicy{}, ot.GetActive(sniperID), tick.Tick{Price: 2000})
	active := ot.PrepareActiveOrders(sniperID)
	if len(active) != 1 || active[0].ID != "local-1" {
		t.Errorf("expected 1 active order, got %v", active)
	}

	// The status should remain preparing
	if ord.InternalState() != order.STATE_PREPARING {
		t.Errorf("expected internal state to remain STATE_PREPARING, got %v", ord.InternalState())
	}
}

func TestOrderTracker_Update_IFDPromotion(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"
	sym := symbol.Symbol{Code: "7203"}

	// Parent order with IFD child
	parent := order.NewOrder("parent-1", "7203", order.ACTION_BUY, 2000, 100)
	parent.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)

	child := order.NewOrder("child-temp", "7203", order.ACTION_SELL, 2010, 100)
	child.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_PENDING) // pending state
	parent.IfDone = child

	ot.Add(sniperID, parent)

	// API Report with untracked child order (ParentOrderID = parent-1)
	untrackedChild := order.NewOrder("api-child-1", "7203", order.ACTION_SELL, 2010, 100)
	untrackedChild.ParentOrderID = "parent-1"
	untrackedChild.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

	report := order.Orders{
		Orders: []order.Order{*untrackedChild},
	}

	ot.Update(report, sym, time.Now(), func(sID string, exec order.Execution, act order.Action, createdAt time.Time, parentOrder *order.Order) {})

	// Verification
	active := ot.GetActive(sniperID)
	// The parent order should be pruned as it is completed.
	// The untracked child should be promoted and added to active orders.
	if len(active) != 1 {
		t.Fatalf("expected 1 active order (the promoted child), got %d", len(active))
	}
	if active[0].ID != "api-child-1" {
		t.Errorf("expected promoted child ID to be api-child-1, got %s", active[0].ID)
	}
	if parent.IfDone != nil {
		t.Errorf("expected parent's IfDone to be nil after full promotion, got %+v", parent.IfDone)
	}
}

func TestOrderTracker_Update_TombstoneResurrection(t *testing.T) {
	// Path A: Tombstone order matches an ID directly present in the report
	t.Run("Resurrection Path A", func(t *testing.T) {
		ot := sniper.NewOrderTracker(nil, nil)
		sniperID := "test-sniper"
		sym := symbol.Symbol{Code: "7203"}

		o := order.NewOrder("server-id-1", "7203", order.ACTION_BUY, 2000, 100)
		o.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
		ot.Add(sniperID, o)
		ot.FailOrder(sniperID, o) // Moves to tombstone

		// Report contains the tombstone's ID (with same active state)
		reportOrd := order.NewOrder("server-id-1", "7203", order.ACTION_BUY, 2000, 100)
		reportOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

		report := order.Orders{
			Orders: []order.Order{*reportOrd},
		}

		ot.Update(report, sym, time.Now(), func(sID string, exec order.Execution, act order.Action, createdAt time.Time, parentOrder *order.Order) {})

		// Verification
		active := ot.GetActive(sniperID)
		if len(active) != 1 || active[0].ID != "server-id-1" {
			t.Errorf("expected tombstone to be resurrected to active orders, got %v", active)
		}
	})

	// Path B: Tombstone local ID matches untracked API order properties
	t.Run("Resurrection Path B", func(t *testing.T) {
		ot := sniper.NewOrderTracker(nil, nil)
		sniperID := "test-sniper"
		sym := symbol.Symbol{Code: "7203"}

		o := order.NewOrder("local-temp-id", "7203", order.ACTION_BUY, 2000, 100)
		ot.Add(sniperID, o)
		ot.FailOrder(sniperID, o) // Moves to tombstone

		// Report contains an untracked API order matching properties
		untracked := order.NewOrder("api-resolved-id", "7203", order.ACTION_BUY, 2000, 100)
		untracked.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

		report := order.Orders{
			Orders: []order.Order{*untracked},
		}

		ot.Update(report, sym, time.Now(), func(sID string, exec order.Execution, act order.Action, createdAt time.Time, parentOrder *order.Order) {})

		// Verification
		active := ot.GetActive(sniperID)
		if len(active) != 1 {
			t.Fatalf("expected 1 resurrected active order, got %d", len(active))
		}
		if active[0].ID != "api-resolved-id" {
			t.Errorf("expected resurrected order ID to be updated to api-resolved-id, got %s", active[0].ID)
		}
	})
}

type mockPolicy struct {
	strategy.NoopPolicy
	applied []*order.Order
}

func (m *mockPolicy) ShouldFill(o *order.Order, t tick.Tick) bool {
	m.applied = append(m.applied, o)
	return true
}

func TestOrderTracker_PrepareActiveOrders_Full(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"

	// 1. Completed parent order with IfDone child (not preparing)
	p1 := order.NewOrder("p1", "7203", order.ACTION_BUY, 2000, 100)
	p1.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	c1 := order.NewOrder("c1", "7203", order.ACTION_SELL, 2010, 100)
	c1.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_PENDING)
	p1.IfDone = c1

	// 2. Completed parent order with IfDone child (preparing)
	p2 := order.NewOrder("p2", "7203", order.ACTION_BUY, 2000, 100)
	p2.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	c2 := order.NewOrder("c2", "7203", order.ACTION_SELL, 2010, 100)
	c2.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_PREPARING)
	p2.IfDone = c2

	// 3. Outstanding active order
	oActive := order.NewOrder("active-1", "7203", order.ACTION_BUY, 2000, 100)
	oActive.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

	ot.Add(sniperID, p1)
	ot.Add(sniperID, p2)
	ot.Add(sniperID, oActive)

	policy := &mockPolicy{}
	sniper.ApplyPolicyHelper(policy, ot.GetActive(sniperID), tick.Tick{Price: 2000})
	active := ot.PrepareActiveOrders(sniperID)

	// Verification
	// - p1 is completed & filled, its child c1 (pending) is promoted and p1 is discarded.
	// - p2 is completed & filled, but its child c2 is preparing, so p2 is kept.
	// - oActive is outstanding active.
	// Thus, active should contain: c1, p2, oActive.
	if len(active) != 3 {
		t.Fatalf("expected 3 active orders, got %d", len(active))
	}

	// Confirm promotion
	foundC1 := false
	foundP2 := false
	foundActive := false
	for _, o := range active {
		if o.ID == "c1" {
			foundC1 = true
		}
		if o.ID == "p2" {
			foundP2 = true
		}
		if o.ID == "active-1" {
			foundActive = true
		}
	}
	if !foundC1 || !foundP2 || !foundActive {
		t.Errorf("unexpected active orders list: %+v", active)
	}

	// ApplySyntheticFill should be called only on oActive (since c1 is promoted within the loop, the loop continues and c1 doesn't go through ApplySyntheticFill in the same call)
	if len(policy.applied) != 1 {
		t.Errorf("expected ApplySyntheticFill to be called once, got %d times", len(policy.applied))
	}
}

func TestOrderTracker_Update_PreservesChildRequest(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"
	symbolDetail := symbol.Symbol{Code: "7203"}

	// 1. Setup parent order in tracker with IfDone
	parent := order.NewOrder("parent-1", "7203", order.ACTION_BUY, 2000, 100)
	parent.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

	childTemplate := order.NewOrder("child-local", "7203", order.ACTION_SELL, 2005, 100)
	childTemplate.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	parent.IfDone = childTemplate

	ot.Add(sniperID, parent)

	// 2. Setup mock execution on parent order
	parent.AddExecution(order.Execution{
		ID:            "exec-1",
		Price:         2000,
		Qty:           100,
		ExecutionTime: time.Now(),
	})

	// 3. Setup the API report containing the child order
	// In the report, the child order has a Request (populated with ClosePositions)
	apiChild := order.NewOrder("child-server-1", "7203", order.ACTION_SELL, 2005, 100)
	apiChild.ParentOrderID = "parent-1"
	apiChild.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	apiChild.Request = &order.OrderRequest{
		ClosePositions: []order.ClosePosition{
			{HoldID: "exec-1", Qty: 100},
		},
	}

	report := order.Orders{
		Orders: []order.Order{
			*parent,
			*apiChild,
		},
	}

	// 4. Call Update
	ot.Update(report, symbolDetail, time.Now(), func(sid string, exec order.Execution, act order.Action, oca time.Time, po *order.Order) {
	})

	// 5. Verify child order was added to tracker with Request (ClosePositions) preserved
	activeOrders := ot.GetActive(sniperID)
	var child *order.Order
	for _, o := range activeOrders {
		if o.ID == "child-server-1" {
			child = o
			break
		}
	}

	if child == nil {
		t.Fatalf("expected child-server-1 to be in active orders, got: %+v", activeOrders)
	}

	if child.Request == nil {
		t.Fatal("expected child order Request to be preserved, got nil")
	}

	if len(child.Request.ClosePositions) != 1 {
		t.Fatalf("expected 1 close position, got %d", len(child.Request.ClosePositions))
	}

	cp := child.Request.ClosePositions[0]
	if cp.HoldID != "exec-1" || cp.Qty != 100 {
		t.Errorf("expected HoldID exec-1, Qty 100; got %+v", cp)
	}
}

func TestOrderTracker_LocalIDAutoResolution(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"
	symbolDetail := symbol.Symbol{Code: "4527"}

	// 1. Local order in active orders before server ID was returned (race condition)
	localID := order.GenerateLocalID()
	localOrd := order.NewOrder(localID, "4527", order.ACTION_SELL, 0, 100,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	ot.Add(sniperID, localOrd)

	// 2. Incoming report with server ID and execution
	serverID := "20261015A02N76431354"
	apiOrder := *localOrd
	apiOrder.ID = serverID
	apiOrder.Executions = []order.Execution{
		{
			ID:            "E2026101502IR2",
			ExecutionTime: time.Now(),
			Price:         2869.5,
			Qty:           100,
		},
	}
	report := order.Orders{Orders: []order.Order{apiOrder}}

	var executedID string
	ot.Update(report, symbolDetail, time.Now(), func(sid string, exec order.Execution, act order.Action, oca time.Time, po *order.Order) {
		executedID = exec.ID
	})

	// 3. Verify execution was processed via auto-resolved local ID
	if executedID != "E2026101502IR2" {
		t.Errorf("expected execution E2026101502IR2 to be processed, got '%s'", executedID)
	}

	if localOrd.ID != serverID {
		t.Errorf("expected local order ID to be updated to server ID '%s', got '%s'", serverID, localOrd.ID)
	}
}

func TestOrderTracker_Update_ResolveLocalID_MarketBuyNonZeroPrice(t *testing.T) {
	ot := sniper.NewOrderTracker(nil, nil)
	sniperID := "test-sniper"
	symbolDetail := symbol.Symbol{Code: "4751"}

	// 1. Local order (Buy Market, Price=0)
	localID := order.GenerateLocalID()
	localOrd := order.NewOrder(localID, "4751", order.ACTION_BUY, 0, 200,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
	)
	ot.Add(sniperID, localOrd)

	// 2. Incoming report from KabuStation: Price contains upper price limit (e.g. 1618.5)
	// and ext.Type is ORDER_TYPE_MARKET (mapped from FrontOrderType: 10)
	serverID := "20261019A02N80999333"
	apiOrder := order.Order{
		ID:         serverID,
		Symbol:     "4751",
		Action:     order.ACTION_BUY,
		OrderQty:   200,
		OrderPrice: 0, // normalized or matched via Type
		Type:       order.ORDER_TYPE_MARKET,
		CreatedAt:  time.Now(),
		Executions: []order.Execution{
			{
				ID:            "20261019E02N80999335",
				ExecutionTime: time.Now(),
				Price:         1325.5,
				Qty:           200,
			},
		},
	}
	report := order.Orders{Orders: []order.Order{apiOrder}}

	var executedID string
	ot.Update(report, symbolDetail, time.Now(), func(sid string, exec order.Execution, act order.Action, oca time.Time, po *order.Order) {
		executedID = exec.ID
	})

	if executedID != "20261019E02N80999335" {
		t.Errorf("expected execution 20261019E02N80999335 to be processed, got '%s'", executedID)
	}
	if localOrd.ID != serverID {
		t.Errorf("expected local order ID to be updated to '%s', got '%s'", serverID, localOrd.ID)
	}
}

func TestOrderTracker_Update_ExitExecutionWithKnownHoldID(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"
	symbolDetail := symbol.Symbol{Code: "9501"}

	// 1. 事前に建玉 E2026102201V7U (HoldID) を PositionTracker に登録
	pt.ApplyExecution(sniperID, "9501", order.Execution{
		ID:            "E2026102201V7U",
		Price:         505.8,
		Qty:           600,
		ExecutionTime: time.Now(),
	}, order.ACTION_SELL, nil, func(_ string, pnl float64) {})

	ot := sniper.NewOrderTracker(pt, nil)

	// 2. この建玉を指定した返済注文
	exitOrd := order.NewOrder(
		"local-exit-1",
		"9501",
		order.ACTION_BUY,
		0,
		600,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			ClosePositions: []order.ClosePosition{
				{HoldID: "E2026102201V7U", Qty: 600},
			},
		}),
	)
	ot.Add(sniperID, exitOrd)

	// 3. 取引所から届いた約定レポート (ExecutionID はカブコム約定番号で、HoldID とは異なる体系)
	report := order.Orders{
		Orders: []order.Order{
			{
				ID:         "local-exit-1",
				Symbol:     "9501",
				Action:     order.ACTION_BUY,
				OrderQty:   600,
				CashMargin: order.CASH_MARGIN_MARGIN_EXIT,
				Type:       order.ORDER_TYPE_MARKET,
				Executions: []order.Execution{
					{
						ID:            "20261022E02N87546499",
						Price:         507.1,
						Qty:           600,
						ExecutionTime: time.Now(),
					},
				},
			},
		},
	}

	var executedID string
	ot.Update(report, symbolDetail, time.Now(), func(sid string, exec order.Execution, act order.Action, oca time.Time, po *order.Order) {
		executedID = exec.ID
	})

	// 4. HoldID と ExecutionID が異なっていても、PositionTracker に建玉が存在するため保留されず直ちに適用されること
	if executedID != "20261022E02N87546499" {
		t.Fatalf("expected exit execution to be processed immediately, but got '%s'", executedID)
	}
}

// C-1 回帰テスト: 複数建玉（H1, H2）を束ねた返済注文が分割約定（Exec1 -> Exec2）した際、
// 1回目の約定で H1 が消滅しても 2回目の約定が「H1未着」として永久保留されず、全ロットの決済と実現損益が計上されること。
func TestOrderTracker_Update_MultiLotPartialFillExit_AppliesAllExecutions(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	s := sniper.NewSniper("s1", sym, sniper.NewInstructionStrategy(), &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := sniper.NewSniperNest("7203", sym, []*sniper.Sniper{s}, nil)
	now := time.Now()

	// 野良建玉採用ルート（processedExecutions 未経由の H1）と通常エントリー約定ルート（H2）の混在でも検証
	nest.ReconcilePositions([]position.Position{
		{
			ExecutionID: "H1_ORPHAN",
			Symbol:      "7203",
			Exchange:    order.EXCHANGE_TOSHO,
			Action:      order.ACTION_BUY,
			TradeType:   order.TRADE_TYPE_GENERAL_DAY,
			AccountType: order.ACCOUNT_SPECIAL,
			LeavesQty:   200, // 200株中100株のみを今回の返済注文で決済するケースも同時に検証
			Price:       2000,
		},
	})

	entry2 := order.NewOrder("ord-entry-2", "7203", order.ACTION_BUY, 2010, 100)
	entry2.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder("s1", entry2)
	nest.Update(order.Orders{
		Orders: []order.Order{
			{
				ID:         "ord-entry-2",
				Symbol:     "7203",
				Action:     order.ACTION_BUY,
				OrderQty:   100,
				CumQty:     100,
				CashMargin: order.CASH_MARGIN_MARGIN_ENTRY,
				Executions: []order.Execution{
					{ID: "H2_NORMAL", Price: 2010, Qty: 100, ExecutionTime: now},
				},
			},
		},
	}, now)

	// H1 から 100株 + H2 から 100株 = 計 200株の返済注文
	exitOrd := order.NewOrder("ord-exit-multi", "7203", order.ACTION_SELL, 0, 200,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			ClosePositions: []order.ClosePosition{
				{HoldID: "H1_ORPHAN", Qty: 100},
				{HoldID: "H2_NORMAL", Qty: 100},
			},
		}),
	)
	exitOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder("s1", exitOrd)

	// 分割約定1回目 (100株 @ 2030 -> H1_ORPHAN の 100株分を決済、PnL = +3000)
	apiExit := *exitOrd
	apiExit.CumQty = 100
	apiExit.Executions = []order.Execution{
		{ID: "EXIT_EXEC_1", Price: 2030, Qty: 100, ExecutionTime: now.Add(time.Second)},
	}
	nest.Update(order.Orders{Orders: []order.Order{apiExit}}, now.Add(time.Second))

	if gotHold := nest.HoldQty("s1"); gotHold != 200 {
		t.Fatalf("expected 200 shares remaining after 1st partial exit, got %f", gotHold)
	}

	// 分割約定2回目 (100株 @ 2040 -> H1_ORPHAN の残り100株ではなく H2_NORMAL の100株分を決済、PnL = +3000)
	apiExit.CumQty = 200
	apiExit.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	apiExit.Executions = append(apiExit.Executions, order.Execution{
		ID: "EXIT_EXEC_2", Price: 2040, Qty: 100, ExecutionTime: now.Add(2 * time.Second),
	})
	nest.Update(order.Orders{Orders: []order.Order{apiExit}}, now.Add(2*time.Second))

	// H1_ORPHAN の残り100株のみ保有（H2_NORMAL は完全決済済み）、実現損益 +6000 (2トレード分) が計上されていること
	if gotHold := nest.HoldQty("s1"); gotHold != 100 {
		t.Fatalf("expected 100 shares (H1 remainder) after 2nd partial exit, got %f", gotHold)
	}
	perf := nest.GetPerformance("s1")
	if perf.RealizedPnL != 6000 {
		t.Fatalf("expected RealizedPnL 6000 (+3000 on H1 + +3000 on H2), got %f", perf.RealizedPnL)
	}

	// レビュー指摘 #3: 既に全指定数量を消し込み済みの注文に対して万一再呼び出しが起きても、
	// 無制限 FIFO に落下して H1_ORPHAN の残り 100株を誤消去しないこと。
	pt := sniper.NewPositionTracker(nil)
	pt.ApplyExecution("s1", "7203", order.Execution{ID: "H_PART", Price: 2000, Qty: 200}, order.ACTION_BUY, nil, nil)
	exitReq := order.NewOrder("ord-exhaust", "7203", order.ACTION_SELL, 0, 100,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			ClosePositions: []order.ClosePosition{{HoldID: "H_PART", Qty: 100}},
		}),
	)
	pt.ApplyExecution("s1", "7203", order.Execution{ID: "EX_1", Price: 2010, Qty: 100}, order.ACTION_SELL, exitReq, nil)
	pt.ApplyExecution("s1", "7203", order.Execution{ID: "EX_2_DUP", Price: 2010, Qty: 100}, order.ACTION_SELL, exitReq, nil)
	if got := pt.HoldQty(); got != 100 {
		t.Fatalf("expected remaining 100 shares of H_PART not to be wiped by FIFO fallback, got %f", got)
	}
}


