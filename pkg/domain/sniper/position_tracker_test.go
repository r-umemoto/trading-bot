package sniper_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/position"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper"
)

func TestPositionTracker_ApplyExecution_Entry(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"

	// 1. Entry Buy with nil parentOrder (uses defaults)
	exec1 := order.Execution{
		ID:            "exec-1",
		Qty:           100,
		Price:         2000,
		ExecutionTime: time.Now(),
	}
	pt.ApplyExecution(sniperID, "7203", exec1, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	positions := pt.GetCopy()
	if len(positions) != 1 {
		t.Fatalf("expected 1 position, got %d", len(positions))
	}
	p := positions[0]
	if p.ExecutionID != "exec-1" || p.Exchange != order.EXCHANGE_TOSHO || p.LeavesQty != 100 || p.Price != 2000 {
		t.Errorf("unexpected position values: %+v", p)
	}

	// 2. Entry Sell with parentOrder custom properties
	exec2 := order.Execution{
		ID:            "exec-2",
		Qty:           50,
		Price:         2010,
		ExecutionTime: time.Now(),
	}
	parent := order.NewOrder("order-parent", "7203", order.ACTION_SELL, 2010, 50)
	parent.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY
	parent.Request = &order.OrderRequest{
		Exchange:        order.EXCHANGE_SOR,
		MarginTradeType: order.TRADE_TYPE_GENERAL,
		AccountType:     order.ACCOUNT_GENERAL,
	}

	pt.ApplyExecution(sniperID, "7203", exec2, order.ACTION_SELL, parent, func(_ string, pnl float64) {})

	positions = pt.GetCopy()
	if len(positions) != 2 {
		t.Fatalf("expected 2 positions, got %d", len(positions))
	}
	p2 := positions[1]
	if p2.ExecutionID != "exec-2" || p2.Exchange != order.EXCHANGE_SOR || p2.TradeType != order.TRADE_TYPE_GENERAL || p2.AccountType != order.ACCOUNT_GENERAL {
		t.Errorf("unexpected position custom properties: %+v", p2)
	}
}

func TestPositionTracker_ApplyExecution_Exit_FIFO(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"

	now := time.Now()

	// Setup three Buy positions (Long)
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exec-1", Qty: 100, Price: 2000, ExecutionTime: now.Add(-10 * time.Minute)}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exec-2", Qty: 100, Price: 2010, ExecutionTime: now.Add(-5 * time.Minute)}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exec-3", Qty: 100, Price: 2020, ExecutionTime: now.Add(-1 * time.Minute)}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	// Exit (Sell) with FIFO reduction (leavesQty = 150)
	// Closes full exec-1 (100 qty @ 2000 -> PnL: (2020-2000)*100 = 2000)
	// Closes partial exec-2 (50 qty @ 2010 -> PnL: (2020-2010)*50 = 500)
	// Leaves exec-3 untouched (triggers remainingToSell <= 0)
	// Total PnL: 2500
	exitParent := order.NewOrder("order-exit", "7203", order.ACTION_SELL, 2020, 150)
	exitParent.CashMargin = order.CASH_MARGIN_MARGIN_EXIT

	var pnlCalls []float64
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exit-exec", Qty: 150, Price: 2020, ExecutionTime: now}, order.ACTION_SELL, exitParent, func(_ string, pnl float64) {
		pnlCalls = append(pnlCalls, pnl)
	})

	positions := pt.GetCopy()
	if len(positions) != 2 {
		t.Fatalf("expected 2 remaining positions, got %d", len(positions))
	}
	if positions[0].ExecutionID != "exec-2" || positions[0].LeavesQty != 50 {
		t.Errorf("unexpected remaining position 1: %+v", positions[0])
	}
	if positions[1].ExecutionID != "exec-3" || positions[1].LeavesQty != 100 {
		t.Errorf("unexpected remaining position 2: %+v", positions[1])
	}

	var totalPnL float64
	for _, p := range pnlCalls {
		totalPnL += p
	}
	if totalPnL != 2500 {
		t.Errorf("expected total realized PnL of 2500, got %f", totalPnL)
	}

	// Short Position FIFO Exit (Setup Short Position)
	shortPT := sniper.NewPositionTracker(nil)
	shortPT.ApplyExecution(sniperID, "7203", order.Execution{ID: "exec-short-1", Qty: 100, Price: 2000, ExecutionTime: now.Add(-10 * time.Minute)}, order.ACTION_SELL, nil, func(_ string, pnl float64) {})
	
	// Exit (Buy) with FIFO reduction (100 qty @ 1980 -> PnL: (1980-2000)*100*(-1) = 2000)
	buyExitParent := order.NewOrder("order-exit-buy", "7203", order.ACTION_BUY, 1980, 100)
	buyExitParent.CashMargin = order.CASH_MARGIN_MARGIN_EXIT

	var shortPnl float64
	shortPT.ApplyExecution(sniperID, "7203", order.Execution{ID: "exit-exec-buy", Qty: 100, Price: 1980, ExecutionTime: now}, order.ACTION_BUY, buyExitParent, func(_ string, pnl float64) {
		shortPnl += pnl
	})

	if shortPnl != 2000 {
		t.Errorf("expected realized PnL for short position exit to be 2000, got %f", shortPnl)
	}
}

func TestPositionTracker_ApplyExecution_Exit_ClosePositions(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"
	now := time.Now()

	// Setup three Buy positions (Long)
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exec-1", Qty: 100, Price: 2000, ExecutionTime: now.Add(-10 * time.Minute)}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exec-2", Qty: 100, Price: 2010, ExecutionTime: now.Add(-5 * time.Minute)}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exec-3", Qty: 100, Price: 2020, ExecutionTime: now.Add(-1 * time.Minute)}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	// Specific Exit using ClosePositions: Specifying to close exec-2 (100 qty) and exec-3 (80 qty, but bounded by remainingToSell 15)
	exitParent := order.NewOrder("order-exit-specific", "7203", order.ACTION_SELL, 2030, 115)
	exitParent.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	exitParent.Request = &order.OrderRequest{
		ClosePositions: []order.ClosePosition{
			{HoldID: "exec-2", Qty: 100},
			{HoldID: "exec-3", Qty: 80},
		},
	}

	var totalPnL float64
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exit-exec-specific", Qty: 115, Price: 2030, ExecutionTime: now}, order.ACTION_SELL, exitParent, func(_ string, pnl float64) {
		totalPnL += pnl
	})

	// Expected Remaining:
	// - exec-1: 100 qty (untouched)
	// - exec-3: 85 qty
	positions := pt.GetCopy()
	if len(positions) != 2 {
		t.Fatalf("expected 2 remaining positions, got %d", len(positions))
	}

	posMap := make(map[string]position.Position)
	for _, p := range positions {
		posMap[p.ExecutionID] = p
	}

	if posMap["exec-1"].LeavesQty != 100 {
		t.Errorf("expected exec-1 qty to be 100, got %f", posMap["exec-1"].LeavesQty)
	}
	if _, exists := posMap["exec-2"]; exists {
		t.Errorf("expected exec-2 to be completely closed and removed")
	}
	if posMap["exec-3"].LeavesQty != 85 {
		t.Errorf("expected exec-3 qty to be 85, got %f", posMap["exec-3"].LeavesQty)
	}

	// Realized PnL:
	// exec-2: (2030 - 2010) * 100 = 2000
	// exec-3: (2030 - 2020) * 15 = 150
	// Total: 2150
	if totalPnL != 2150 {
		t.Errorf("expected total realized PnL of 2150, got %f", totalPnL)
	}

	// --- Specific Exit of Short positions ---
	shortPT := sniper.NewPositionTracker(nil)
	// Setup three Sell positions (Short)
	shortPT.ApplyExecution(sniperID, "7203", order.Execution{ID: "short-exec-1", Qty: 100, Price: 2050, ExecutionTime: now.Add(-10 * time.Minute)}, order.ACTION_SELL, nil, func(_ string, pnl float64) {})

	// Specific Exit using ClosePositions specifying short-exec-1 (50 qty)
	buyExitParent := order.NewOrder("order-exit-buy-specific", "7203", order.ACTION_BUY, 2030, 50)
	buyExitParent.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	buyExitParent.Request = &order.OrderRequest{
		ClosePositions: []order.ClosePosition{
			{HoldID: "short-exec-1", Qty: 50},
		},
	}

	var shortTotalPnL float64
	shortPT.ApplyExecution(sniperID, "7203", order.Execution{ID: "exit-short-exec-specific", Qty: 50, Price: 2030, ExecutionTime: now}, order.ACTION_BUY, buyExitParent, func(_ string, pnl float64) {
		shortTotalPnL += pnl
	})

	// Realized PnL:
	// short-exec-1: (2030 - 2050) * 50 * (-1) = 1000
	if shortTotalPnL != 1000 {
		t.Errorf("expected short total realized PnL of 1000, got %f", shortTotalPnL)
	}
}

func TestPositionTracker_HoldQty(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"

	if pt.HoldQty() != 0.0 {
		t.Errorf("expected 0 holding qty, got %f", pt.HoldQty())
	}

	// Buy position (Long +100)
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exec-1", Qty: 100, Price: 2000}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})
	// Sell position (Short -50)
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "exec-2", Qty: 50, Price: 2010}, order.ACTION_SELL, nil, func(_ string, pnl float64) {})

	if pt.HoldQty() != 50.0 {
		t.Errorf("expected 50 holding qty, got %f", pt.HoldQty())
	}
}

func TestPositionTracker_GetUnrealizedPnL(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"

	// Setup Long (qty 100 @ 2000) and Short (qty 50 @ 2050)
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "long", Qty: 100, Price: 2000}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "short", Qty: 50, Price: 2050}, order.ACTION_SELL, nil, func(_ string, pnl float64) {})

	// Market Price: 2020
	// Long PnL: (2020 - 2000) * 100 = 2000
	// Short PnL: (2020 - 2050) * 50 * (-1) = 1500
	// Total Unrealized: 3500
	unrealized := pt.GetUnrealizedPnL(2020)
	if unrealized != 3500 {
		t.Errorf("expected unrealized PnL to be 3500, got %f", unrealized)
	}
}

func TestPositionTracker_MatchPositionsToClose(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"

	// Setup positions
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "buy-1", Qty: 100, Price: 2000}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "sell-1", Qty: 50, Price: 2050}, order.ACTION_SELL, nil, func(_ string, pnl float64) {})
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "buy-2", Qty: 80, Price: 2010}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "buy-3", Qty: 80, Price: 2015}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	// Lock buy-1 using order ID "dummy-order"
	if err := pt.LockPositions("dummy-order", []order.ClosePosition{{HoldID: "buy-1", Qty: 100}}); err != nil {
		t.Fatalf("failed to lock: %v", err)
	}

	// We want to sell 50 shares. This means we must close existing Buy positions.
	// buy-1 is locked, buy-2 has 80, so buy-2 will fulfill the 50 shares completely.
	// This will cause remainingQty to become <= 0 and trigger the break condition when checking buy-3.
	closePos, orderType := pt.MatchPositionsToClose(order.ACTION_SELL, 50)
	if orderType != order.CLOSE_POSITION_ORDER_NONE {
		t.Errorf("unexpected close position order type: %v", orderType)
	}

	if len(closePos) != 1 {
		t.Fatalf("expected 1 matched close position, got %d", len(closePos))
	}

	if closePos[0].HoldID != "buy-2" || closePos[0].Qty != 50 {
		t.Errorf("unexpected matched position: %+v", closePos[0])
	}
}

func TestPositionTracker_GetCopy(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"

	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "buy-1", Qty: 100, Price: 2000}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	copy1 := pt.GetCopy()
	copy1[0].LeavesQty = 0 // mutate copy

	copy2 := pt.GetCopy()
	if copy2[0].LeavesQty != 100 {
		t.Error("mutating copy affected internal state of PositionTracker")
	}
}

func TestPositionTracker_ReducePositions_SkipFIFOSignaled(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"

	// 1. 古い建玉A（buy-A）を登録
	pt.ApplyExecution(sniperID, "7203", order.Execution{ID: "buy-A", Qty: 100, Price: 2000}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	// 2. 存在しない建玉Bを指定した返済約定（決済売り）を適用する
	exitOrder := order.NewOrder(
		"exit-1",
		"7203",
		order.ACTION_SELL,
		2100,
		100,
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			ClosePositions: []order.ClosePosition{
				{HoldID: "buy-B", Qty: 100}, // 未登録の建玉Bを指定
			},
		}),
	)

	// 返済の Execution を適用
	pt.ApplyExecution(
		sniperID,
		"7203",
		order.Execution{ID: "exit-exec-1", Qty: 100, Price: 2100},
		order.ACTION_SELL,
		exitOrder,
		func(_ string, pnl float64) {},
	)

	// 3. 安全ガードにより、無関係な建玉A（buy-A）が誤って消し込まれず、100株残っていることを検証する
	pos := pt.GetCopy()
	if len(pos) != 1 {
		t.Fatalf("expected 1 position to remain, got %d", len(pos))
	}
	if pos[0].ExecutionID != "buy-A" || pos[0].LeavesQty != 100 {
		t.Errorf("expected buy-A to remain with 100 qty, got %+v", pos[0])
	}
}

func TestPositionTracker_Reconcile(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	pt.SetReconcileGracePeriod(0) // ゴースト即時消去ケースを検証するため猶予期間を0に設定

	// 初期状態: メモリ上に buy-1 (100株) と ghost-1 (50株) が存在
	pt.ApplyExecution("test-sniper", "7201", order.Execution{
		ID:            "buy-1",
		Qty:           100,
		Price:         278,
		ExecutionTime: time.Now(),
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	pt.ApplyExecution("test-sniper", "7201", order.Execution{
		ID:            "ghost-1",
		Qty:           50,
		Price:         280,
		ExecutionTime: time.Now(),
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	// 取引所（カブコム）の最新実建玉:
	// - buy-1 は一部返済されて 80株 に減少
	// - ghost-1 は取引所に存在しない（手動決済済み）
	// - orphan-1 (未追跡の野良建玉、1200株) が新たに存在
	actualFromExchange := []position.Position{
		{
			ExecutionID: "buy-1",
			Symbol:      "7201",
			Action:      order.ACTION_BUY,
			LeavesQty:   80,
			Price:       278,
		},
		{
			ExecutionID: "orphan-1",
			Symbol:      "7201",
			Action:      order.ACTION_SELL,
			LeavesQty:   1200,
			Price:       277.9,
		},
		{
			ExecutionID: "other-sym-1",
			Symbol:      "6762",
			Action:      order.ACTION_BUY,
			LeavesQty:   100,
			Price:       2920,
		},
	}

	// 7201 の突合を実行
	pt.Reconcile("7201", actualFromExchange)

	positions := pt.GetCopy()
	if len(positions) != 2 {
		t.Fatalf("expected 2 positions after reconcile, got %d", len(positions))
	}

	posMap := make(map[string]position.Position)
	for _, p := range positions {
		posMap[p.ExecutionID] = p
	}

	// 1. buy-1 は 80株 に更新されていること
	buy1, exists := posMap["buy-1"]
	if !exists {
		t.Errorf("expected buy-1 to exist")
	} else if buy1.LeavesQty != 80 {
		t.Errorf("expected buy-1 LeavesQty 80, got %f", buy1.LeavesQty)
	}

	// 2. ghost-1 は消去されていること
	if _, exists := posMap["ghost-1"]; exists {
		t.Errorf("expected ghost-1 to be cleared, but it still exists")
	}

	// 3. orphan-1 は自動登録（復旧）されていること
	orphan, exists := posMap["orphan-1"]
	if !exists {
		t.Errorf("expected orphan-1 to be adopted")
	} else {
		if orphan.Action != order.ACTION_SELL || orphan.LeavesQty != 1200 {
			t.Errorf("expected orphan-1 to be SELL 1200, got %+v", orphan)
		}
	}
}

func TestPositionTracker_PartialCloseReducesLock(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	sniperID := "test-sniper"
	now := time.Now()

	// 1. Create a 200-share long position and lock all 200 shares with exit-ord-1
	pt.ApplyExecution(sniperID, "7203", order.Execution{
		ID:            "hold-1",
		Qty:           200,
		Price:         2000,
		ExecutionTime: now,
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})

	matched, _ := pt.MatchPositionsToClose(order.ACTION_SELL, 200)
	if len(matched) != 1 || matched[0].Qty != 200 {
		t.Fatalf("expected 1 matched close position of 200, got %+v", matched)
	}
	if err := pt.LockPositions("exit-ord-1", matched); err != nil {
		t.Fatalf("LockPositions failed: %v", err)
	}

	// Partial fill of 80 shares on exit-ord-1
	exitOrd1 := order.NewOrder("exit-ord-1", "7203", order.ACTION_SELL, 2010, 200)
	exitOrd1.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	exitOrd1.Request = &order.OrderRequest{
		ClosePositions: []order.ClosePosition{{HoldID: "hold-1", Qty: 200}},
	}
	pt.ApplyExecution(sniperID, "7203", order.Execution{
		ID:            "exec-part-1",
		Qty:           80,
		Price:         2010,
		ExecutionTime: now.Add(time.Second),
	}, order.ACTION_SELL, exitOrd1, func(_ string, pnl float64) {})

	positions := pt.GetCopy()
	if len(positions) != 1 {
		t.Fatalf("expected 1 remaining position, got %d", len(positions))
	}
	if positions[0].LeavesQty != 120 {
		t.Errorf("expected LeavesQty 120, got %f", positions[0].LeavesQty)
	}
	if positions[0].Locks["exit-ord-1"] != 120 {
		t.Errorf("expected lock for exit-ord-1 to be decremented to 120, got %f", positions[0].Locks["exit-ord-1"])
	}
	if positions[0].AvailableQty() != 0 {
		t.Errorf("expected AvailableQty 0 (not negative), got %f", positions[0].AvailableQty())
	}

	// 2. Partial lock case: 200 shares total, lock 100 with exit-ord-2, partial fill 40
	//    LeavesQty = 160, lock = 60, AvailableQty = 100
	pt2 := sniper.NewPositionTracker(nil)
	pt2.ApplyExecution(sniperID, "7203", order.Execution{
		ID:            "hold-2",
		Qty:           200,
		Price:         2000,
		ExecutionTime: now,
	}, order.ACTION_BUY, nil, func(_ string, pnl float64) {})
	matched2, _ := pt2.MatchPositionsToClose(order.ACTION_SELL, 100)
	if len(matched2) != 1 || matched2[0].Qty != 100 {
		t.Fatalf("expected 1 matched close position of 100, got %+v", matched2)
	}
	if err := pt2.LockPositions("exit-ord-2", matched2); err != nil {
		t.Fatalf("LockPositions failed: %v", err)
	}

	exitOrd2 := order.NewOrder("exit-ord-2", "7203", order.ACTION_SELL, 2010, 100)
	exitOrd2.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	exitOrd2.Request = &order.OrderRequest{
		ClosePositions: []order.ClosePosition{{HoldID: "hold-2", Qty: 100}},
	}
	pt2.ApplyExecution(sniperID, "7203", order.Execution{
		ID:            "exec-part-2",
		Qty:           40,
		Price:         2010,
		ExecutionTime: now.Add(time.Second),
	}, order.ACTION_SELL, exitOrd2, func(_ string, pnl float64) {})

	pos2 := pt2.GetCopy()
	if len(pos2) != 1 {
		t.Fatalf("expected 1 remaining position, got %d", len(pos2))
	}
	if pos2[0].LeavesQty != 160 {
		t.Errorf("expected LeavesQty 160, got %f", pos2[0].LeavesQty)
	}
	if pos2[0].Locks["exit-ord-2"] != 60 {
		t.Errorf("expected lock for exit-ord-2 to be 60, got %f", pos2[0].Locks["exit-ord-2"])
	}
	if pos2[0].AvailableQty() != 100 {
		t.Errorf("expected AvailableQty 100, got %f", pos2[0].AvailableQty())
	}
}

func TestPositionTracker_HoldTimeSec_NeverNegative(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	pt := sniper.NewPositionTracker(logger)
	now := time.Now()

	// Entry time slightly ahead of exit time (e.g., clock skew between broker execution timestamps)
	pt.ApplyExecution("sniper-1", "7203", order.Execution{
		ID:            "hold-skew",
		Qty:           100,
		Price:         2000,
		ExecutionTime: now.Add(5 * time.Second),
	}, order.ACTION_BUY, nil, nil)

	buf.Reset()
	exitOrd := order.NewOrder("exit-skew", "7203", order.ACTION_SELL, 2010, 100)
	exitOrd.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	pt.ApplyExecution("sniper-1", "7203", order.Execution{
		ID:            "exec-skew",
		Qty:           100,
		Price:         2010,
		ExecutionTime: now,
	}, order.ACTION_SELL, exitOrd, nil)

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("failed to parse JSON log: %v (raw=%q)", err, buf.String())
	}
	holdTime, ok := entry["hold_time_sec"].(float64)
	if !ok {
		t.Fatalf("expected hold_time_sec float64 in log, got %+v", entry)
	}
	if holdTime < 0 {
		t.Fatalf("expected non-negative hold_time_sec, got %v", holdTime)
	}
}

func TestPositionTracker_GetCopy_DeepCopiesLocks(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	pt.ApplyExecution("sniper-1", "7203", order.Execution{
		ID:    "hold-deep",
		Qty:   100,
		Price: 2000,
	}, order.ACTION_BUY, nil, nil)
	if err := pt.LockPositions("ord-1", []order.ClosePosition{{HoldID: "hold-deep", Qty: 60}}); err != nil {
		t.Fatalf("LockPositions failed: %v", err)
	}

	cp := pt.GetCopy()
	if len(cp) != 1 {
		t.Fatalf("expected 1 position, got %d", len(cp))
	}
	// Mutating copied Locks map must NOT affect PositionTracker's internal Locks
	cp[0].Locks["ord-1"] = 999
	cp[0].Locks["injected"] = 50

	cp2 := pt.GetCopy()
	if cp2[0].Locks["ord-1"] != 60 {
		t.Errorf("internal Locks was mutated via shallow copy: got %v, want 60", cp2[0].Locks["ord-1"])
	}
	if _, exists := cp2[0].Locks["injected"]; exists {
		t.Errorf("injected key leaked into internal Locks map")
	}
}

func TestPositionTracker_Reconcile_PreservesRecentlyAddedPosition(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	pt.SetReconcileGracePeriod(5 * time.Second)

	// 取引所の /positions スナップショット取得中に約定が反映された直後の建玉を模擬
	pt.ApplyExecution("sniper-1", "7203", order.Execution{
		ID:            "fresh-exec-1",
		Qty:           100,
		Price:         2000,
		ExecutionTime: time.Now(),
	}, order.ACTION_BUY, nil, nil)

	// 古いスナップショット（空の建玉一覧）で Reconcile が走っても、猶予期間内なので誤消去されないこと
	pt.Reconcile("7203", nil)

	positions := pt.GetCopy()
	if len(positions) != 1 || positions[0].ExecutionID != "fresh-exec-1" || positions[0].LeavesQty != 100 {
		t.Fatalf("expected fresh position to be preserved during grace period, got %+v", positions)
	}
}

func TestPositionTracker_Reconcile_DoesNotOverwriteOrDeleteLockedPosition(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	pt.SetReconcileGracePeriod(0)

	// 200株の建玉を作成し、返済注文 exit-ord-1 で全量ロック
	pt.ApplyExecution("sniper-1", "7203", order.Execution{
		ID:            "locked-hold-1",
		Qty:           200,
		Price:         2000,
		ExecutionTime: time.Now().Add(-1 * time.Minute),
	}, order.ACTION_BUY, nil, nil)
	if err := pt.LockPositions("exit-ord-1", []order.ClosePosition{{HoldID: "locked-hold-1", Qty: 200}}); err != nil {
		t.Fatalf("LockPositions failed: %v", err)
	}

	// ケース1: OrderTracker.Update より先に /positions が部分約定後の 100株 を返してきた場合
	// ロック中のため LeavesQty は 200 のまま維持され、後続の ApplyExecution で二重減算されないこと
	pt.Reconcile("7203", []position.Position{
		{
			ExecutionID: "locked-hold-1",
			Symbol:      "7203",
			Action:      order.ACTION_BUY,
			LeavesQty:   100,
			HoldQty:     100,
			Price:       2000,
		},
	})
	pos := pt.GetCopy()
	if len(pos) != 1 || pos[0].LeavesQty != 200 {
		t.Fatalf("expected locked position LeavesQty to remain 200 before OrderTracker applies partial fill, got %+v", pos)
	}

	// 後続の OrderTracker.Update が 100株 の部分約定を適用 -> 正確に 100株 残ること（0にならないこと）
	exitOrd := order.NewOrder("exit-ord-1", "7203", order.ACTION_SELL, 2010, 200)
	exitOrd.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	exitOrd.Request = &order.OrderRequest{
		ClosePositions: []order.ClosePosition{{HoldID: "locked-hold-1", Qty: 200}},
	}
	pt.ApplyExecution("sniper-1", "7203", order.Execution{
		ID:            "exit-part-1",
		Qty:           100,
		Price:         2010,
		ExecutionTime: time.Now(),
	}, order.ACTION_SELL, exitOrd, nil)

	pos = pt.GetCopy()
	if len(pos) != 1 || pos[0].LeavesQty != 100 {
		t.Fatalf("expected 100 shares remaining after partial fill without double reduction, got %+v", pos)
	}

	// ケース2: 全約定して取引所から建玉が消えた直後でも、ロックが残っている間は PnL 計上前に消去しないこと
	pt.Reconcile("7203", nil)
	pos = pt.GetCopy()
	if len(pos) != 1 || pos[0].ExecutionID != "locked-hold-1" {
		t.Fatalf("expected locked position to be preserved until exit execution unlocks it, got %+v", pos)
	}

	// ロック解除後に取引所に存在しなければ正常にゴースト消去されること
	pt.UnlockPositions("exit-ord-1")
	pt.Reconcile("7203", nil)
	if got := pt.GetCopy(); len(got) != 0 {
		t.Fatalf("expected unlocked ghost position to be cleared, got %+v", got)
	}
}

func TestPositionTracker_Reconcile_ClearsStaleLockedGhostAfterProtectPeriod(t *testing.T) {
	pt := sniper.NewPositionTracker(nil)
	pt.SetReconcileGracePeriod(0)
	pt.SetReconcileLockProtectPeriod(20 * time.Millisecond)

	pt.ApplyExecution("sniper-1", "7203", order.Execution{
		ID:            "stale-lock-hold",
		Qty:           100,
		Price:         2000,
		ExecutionTime: time.Now().Add(-1 * time.Minute),
	}, order.ACTION_BUY, nil, nil)
	if err := pt.LockPositions("stuck-exit-ord", []order.ClosePosition{{HoldID: "stale-lock-hold", Qty: 100}}); err != nil {
		t.Fatalf("LockPositions failed: %v", err)
	}

	// 保護期間内は保持される
	pt.Reconcile("7203", nil)
	if got := pt.GetCopy(); len(got) != 1 {
		t.Fatalf("expected locked position to be protected initially, got %d", len(got))
	}

	// 保護上限時間超過後は残留ロックによる永久ゴースト化を防いで自動消去されること
	time.Sleep(30 * time.Millisecond)
	pt.Reconcile("7203", nil)
	if got := pt.GetCopy(); len(got) != 0 {
		t.Fatalf("expected stale locked ghost position to be cleared after protect period, got %+v", got)
	}
}
