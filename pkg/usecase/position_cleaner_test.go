package usecase

import (
	"context"
	"testing"

	"github.com/r-umemoto/trading-bot/pkg/domain/market"
	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/position"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper/strategy"
	"github.com/r-umemoto/trading-bot/pkg/domain/symbol"
)

type mockCleanableTarget struct {
	forceExitCalled bool
	symbolCode      string
	activeOrders    []*order.Order
}

func (m *mockCleanableTarget) ForceExit() {
	m.forceExitCalled = true
}

func (m *mockCleanableTarget) GetSymbolCode() string {
	return m.symbolCode
}

func (m *mockCleanableTarget) GetActiveOrders() []*order.Order {
	return m.activeOrders
}

type mockGateway struct {
	market.MarketGateway
	cancelCalledWith []string
	cancelErr        error
	positionsQueue   [][]position.Position
	getPosCallCount  int
	sentOrders       []*order.Order
}

func (m *mockGateway) CancelOrder(ctx context.Context, orderID string) error {
	m.cancelCalledWith = append(m.cancelCalledWith, orderID)
	return m.cancelErr
}

func (m *mockGateway) GetPositions(ctx context.Context, product order.ProductType) ([]position.Position, error) {
	if len(m.positionsQueue) > 0 {
		idx := m.getPosCallCount
		m.getPosCallCount++
		if idx < len(m.positionsQueue) {
			return m.positionsQueue[idx], nil
		}
		return nil, nil
	}
	// Return empty positions to terminate CleanAllPositions loop early without retrying/waiting
	return nil, nil
}

func (m *mockGateway) SendOrder(ctx context.Context, input order.SendOrderInput) (*order.Order, error) {
	m.sentOrders = append(m.sentOrders, input.Order)
	return input.Order, nil
}

func (m *mockGateway) GetOrders(ctx context.Context) (order.Orders, error) {
	return order.Orders{}, nil
}

func TestPositionCleaner_CleanAllPositions(t *testing.T) {
	// 1. Arrange: set up mock cleanable target with active orders
	o1 := order.NewOrder("order-1", "7203", order.ACTION_BUY, 2000, 100)
	o1.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

	o2 := order.NewOrder("local-2", "7203", order.ACTION_BUY, 2000, 100)
	// local-2 is pending (has not been sent to API yet, may be sitting in OrderDispatcher queue)
	// Attach an unsent IfDone child template to ensure child templates do NOT invoke gateway.CancelOrder
	o2.IfDone = order.NewOrder("local-2-ifd-child", "7203", order.ACTION_SELL, 2050, 100)

	target := &mockCleanableTarget{
		symbolCode:   "7203",
		activeOrders: []*order.Order{o1, o2},
	}

	gateway := &mockGateway{}

	cleaner := NewPositionCleaner([]CleanableTarget{target}, gateway)

	// 2. Act: call CleanAllPositions
	err := cleaner.CleanAllPositions(context.Background())
	if err != nil {
		t.Fatalf("CleanAllPositions failed: %v", err)
	}

	// 3. Assert:
	// - target.ForceExit should be called
	if !target.forceExitCalled {
		t.Errorf("expected target.ForceExit to be called")
	}

	// - o1 (sent order) should transition to CANCEL_SENT
	if o1.Status() != order.ORDER_STATUS_CANCEL_SENT {
		t.Errorf("expected o1 status to transition to CANCEL_SENT, got %v", o1.Status())
	}
	if o1.CancelSentAt.IsZero() {
		t.Errorf("expected o1.CancelSentAt to be set")
	}

	// - o2 (pending order) should transition to CANCELED and STATE_CLOSED locally
	if o2.Status() != order.ORDER_STATUS_CANCELED {
		t.Errorf("expected o2 status to transition to CANCELED, got %v", o2.Status())
	}
	if o2.InternalState() != order.STATE_CLOSED {
		t.Errorf("expected o2 internal state to transition to STATE_CLOSED, got %v", o2.InternalState())
	}

	// - gateway.CancelOrder should be called for o1 AND root pending order o2 (to purge OrderDispatcher queue),
	//   but NOT for unsent child template o2.IfDone
	if len(gateway.cancelCalledWith) != 2 || gateway.cancelCalledWith[0] != "order-1" || gateway.cancelCalledWith[1] != "local-2" {
		t.Errorf("expected gateway.CancelOrder to be called with ['order-1', 'local-2'], got %v", gateway.cancelCalledWith)
	}

	// - Calling CleanAllPositions a second time (e.g. ForceExit followed by Shutdown) should not re-cancel orders
	if err := cleaner.CleanAllPositions(context.Background()); err != nil {
		t.Fatalf("second CleanAllPositions failed: %v", err)
	}
	if len(gateway.cancelCalledWith) != 2 {
		t.Errorf("expected no duplicate CancelOrder calls on second CleanAllPositions, got %v", gateway.cancelCalledWith)
	}
}

type cloningCleanableTarget struct {
	mockCleanableTarget
}

func (m *cloningCleanableTarget) GetActiveOrders() []*order.Order {
	res := make([]*order.Order, len(m.activeOrders))
	for i, o := range m.activeOrders {
		res[i] = o.Clone()
	}
	return res
}

func TestPositionCleaner_CleanAllPositions_NoDuplicateCancelWithClonedOrders(t *testing.T) {
	o1 := order.NewOrder("order-clone-1", "7203", order.ACTION_BUY, 2000, 100)
	o1.BypassTransition(order.ORDER_STATUS_WAITING, order.STATE_ACTIVE)

	target := &cloningCleanableTarget{
		mockCleanableTarget: mockCleanableTarget{
			symbolCode:   "7203",
			activeOrders: []*order.Order{o1},
		},
	}
	gateway := &mockGateway{}
	cleaner := NewPositionCleaner([]CleanableTarget{target}, gateway)
	cleaner.cancelWait = 0
	cleaner.retryWait = 0
	cleaner.orderInterval = 0

	if err := cleaner.CleanAllPositions(context.Background()); err != nil {
		t.Fatalf("first CleanAllPositions failed: %v", err)
	}
	if err := cleaner.CleanAllPositions(context.Background()); err != nil {
		t.Fatalf("second CleanAllPositions failed: %v", err)
	}
	if len(gateway.cancelCalledWith) != 1 || gateway.cancelCalledWith[0] != "order-clone-1" {
		t.Fatalf("expected CancelOrder called once even with cloned GetActiveOrders, got %v", gateway.cancelCalledWith)
	}
}

func TestPositionCleaner_BuildForceExitOrder_SetsMarginExitAndHoldID(t *testing.T) {
	pos := position.Position{
		ExecutionID: "E_20261125_001",
		Symbol:      "7203",
		Exchange:    order.EXCHANGE_TOSHO,
		Action:      order.ACTION_BUY,
		TradeType:   order.TRADE_TYPE_GENERAL_DAY,
		AccountType: order.ACCOUNT_SPECIAL,
		LeavesQty:   200,
		HoldQty:     100,
	}

	qty := pos.CloseableQty()
	if qty != 100 {
		t.Fatalf("expected CloseableQty 100, got %f", qty)
	}

	ord := buildForceExitOrder(pos, qty)
	if ord.CashMargin != order.CASH_MARGIN_MARGIN_EXIT {
		t.Errorf("expected CASH_MARGIN_MARGIN_EXIT, got %v", ord.CashMargin)
	}
	if ord.Type != order.ORDER_TYPE_MARKET {
		t.Errorf("expected ORDER_TYPE_MARKET, got %v", ord.Type)
	}
	if ord.Action != order.ACTION_SELL {
		t.Errorf("expected ACTION_SELL for closing BUY position, got %v", ord.Action)
	}
	if ord.OrderQty != 100 {
		t.Errorf("expected OrderQty 100, got %f", ord.OrderQty)
	}
	if ord.Request == nil || len(ord.Request.ClosePositions) != 1 {
		t.Fatalf("expected 1 ClosePosition, got %+v", ord.Request)
	}
	if ord.Request.ClosePositions[0].HoldID != "E_20261125_001" || ord.Request.ClosePositions[0].Qty != 100 {
		t.Errorf("unexpected ClosePosition: %+v", ord.Request.ClosePositions[0])
	}
}

func TestPositionCleaner_CleanAllPositions_RespectsHoldQty(t *testing.T) {
	gateway := &mockGateway{
		positionsQueue: [][]position.Position{
			// 1回目: Aは200株中100株拘束（100株のみ発注可能）、Bは100株全量拘束（発注スキップ）
			{
				{
					ExecutionID: "HOLD_A",
					Symbol:      "7203",
					Exchange:    order.EXCHANGE_TOSHO,
					Action:      order.ACTION_BUY,
					TradeType:   order.TRADE_TYPE_GENERAL_DAY,
					AccountType: order.ACCOUNT_SPECIAL,
					LeavesQty:   200,
					HoldQty:     100,
				},
				{
					ExecutionID: "HOLD_B",
					Symbol:      "7203",
					Exchange:    order.EXCHANGE_TOSHO,
					Action:      order.ACTION_BUY,
					TradeType:   order.TRADE_TYPE_GENERAL_DAY,
					AccountType: order.ACCOUNT_SPECIAL,
					LeavesQty:   100,
					HoldQty:     100,
				},
			},
			// 2回目: Aは決済完了、Bはキャンセル浸透して拘束解除（100株発注可能に）
			{
				{
					ExecutionID: "HOLD_B",
					Symbol:      "7203",
					Exchange:    order.EXCHANGE_TOSHO,
					Action:      order.ACTION_BUY,
					TradeType:   order.TRADE_TYPE_GENERAL_DAY,
					AccountType: order.ACCOUNT_SPECIAL,
					LeavesQty:   100,
					HoldQty:     0,
				},
			},
			// 3回目: ノーポジ確認
			{},
		},
	}

	cleaner := NewPositionCleaner(nil, gateway)
	cleaner.cancelWait = 0
	cleaner.retryWait = 0
	cleaner.orderInterval = 0

	if err := cleaner.CleanAllPositions(context.Background()); err != nil {
		t.Fatalf("CleanAllPositions failed: %v", err)
	}

	if len(gateway.sentOrders) != 2 {
		t.Fatalf("expected 2 exit orders (HOLD_A:100 then HOLD_B:100), got %d", len(gateway.sentOrders))
	}

	first := gateway.sentOrders[0]
	if first.CashMargin != order.CASH_MARGIN_MARGIN_EXIT || first.OrderQty != 100 || first.Request.ClosePositions[0].HoldID != "HOLD_A" {
		t.Errorf("unexpected first exit order: %+v (ClosePositions: %+v)", first, first.Request.ClosePositions)
	}

	second := gateway.sentOrders[1]
	if second.CashMargin != order.CASH_MARGIN_MARGIN_EXIT || second.OrderQty != 100 || second.Request.ClosePositions[0].HoldID != "HOLD_B" {
		t.Errorf("unexpected second exit order: %+v (ClosePositions: %+v)", second, second.Request.ClosePositions)
	}
}

func TestPositionCleaner_CleanupOnStartup_RespectsHoldQtyAndHoldID(t *testing.T) {
	gateway := &mockGateway{
		positionsQueue: [][]position.Position{
			{
				{
					ExecutionID: "HOLD_1",
					Symbol:      "7203",
					Exchange:    order.EXCHANGE_TOSHO,
					Action:      order.ACTION_BUY,
					TradeType:   order.TRADE_TYPE_GENERAL_DAY,
					AccountType: order.ACCOUNT_SPECIAL,
					LeavesQty:   200,
					HoldQty:     100,
				},
				{
					ExecutionID: "HOLD_2",
					Symbol:      "7203",
					Exchange:    order.EXCHANGE_TOSHO,
					Action:      order.ACTION_SELL,
					TradeType:   order.TRADE_TYPE_GENERAL_DAY,
					AccountType: order.ACCOUNT_SPECIAL,
					LeavesQty:   100,
					HoldQty:     0,
				},
			},
			{},
		},
	}

	cleaner := NewPositionCleaner(nil, gateway)
	cleaner.cancelWait = 0
	cleaner.startupWait = 0

	if err := cleaner.CleanupOnStartup(context.Background()); err != nil {
		t.Fatalf("CleanupOnStartup failed: %v", err)
	}

	if len(gateway.sentOrders) != 2 {
		t.Fatalf("expected 2 exit orders, got %d", len(gateway.sentOrders))
	}
	if gateway.sentOrders[0].OrderQty != 100 || gateway.sentOrders[0].Request.ClosePositions[0].HoldID != "HOLD_1" || gateway.sentOrders[0].Action != order.ACTION_SELL {
		t.Errorf("unexpected first startup exit order: %+v", gateway.sentOrders[0])
	}
	if gateway.sentOrders[1].OrderQty != 100 || gateway.sentOrders[1].Request.ClosePositions[0].HoldID != "HOLD_2" || gateway.sentOrders[1].Action != order.ACTION_BUY {
		t.Errorf("unexpected second startup exit order: %+v", gateway.sentOrders[1])
	}
}

func TestPositionCleaner_CleanAllPositions_ReturnsErrorWhenPositionsRemain(t *testing.T) {
	stuckPos := []position.Position{
		{
			ExecutionID: "HOLD_STUCK",
			Symbol:      "7203",
			Exchange:    order.EXCHANGE_TOSHO,
			Action:      order.ACTION_BUY,
			TradeType:   order.TRADE_TYPE_GENERAL_DAY,
			AccountType: order.ACCOUNT_SPECIAL,
			LeavesQty:   100,
			HoldQty:     0,
		},
	}
	// 全リトライ（初回＋5回＝計6回）で建玉が消えない状態を模擬
	gateway := &mockGateway{
		positionsQueue: [][]position.Position{
			stuckPos, stuckPos, stuckPos, stuckPos, stuckPos, stuckPos,
		},
	}

	cleaner := NewPositionCleaner(nil, gateway)
	cleaner.cancelWait = 0
	cleaner.retryWait = 0
	cleaner.orderInterval = 0

	err := cleaner.CleanAllPositions(context.Background())
	if err == nil {
		t.Fatal("expected CleanAllPositions to return an error when unclosed positions remain after retries")
	}
}

func TestPositionCleaner_CleanAllPositions_UpdatesRealSniperNestOrderStates(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	s := sniper.NewSniper("s1", sym, sniper.NewInstructionStrategy(), &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := sniper.NewSniperNest("7203", sym, []*sniper.Sniper{s}, nil)
	op := sniper.NewDefaultOperation("op-7203", nest)

	activeOrd := order.NewOrder("server-ord-1", "7203", order.ACTION_BUY, 2000, 100)
	activeOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder("s1", activeOrd)

	pendingOrd := order.NewOrder("local-ord-2", "7203", order.ACTION_BUY, 1990, 100)
	nest.AddOrder("s1", pendingOrd)

	gateway := &mockGateway{}
	cleaner := NewPositionCleaner([]CleanableTarget{op}, gateway)
	cleaner.cancelWait = 0
	cleaner.orderInterval = 0

	if err := cleaner.CleanAllPositions(context.Background()); err != nil {
		t.Fatalf("CleanAllPositions failed: %v", err)
	}

	// GetActiveOrders() はクローンを返すが、ドメイン本体の実注文状態が更新されていること
	byID := make(map[string]*order.Order)
	for _, o := range op.GetActiveOrders() {
		byID[o.ID] = o
	}
	if o1 := byID["server-ord-1"]; o1 == nil || !o1.IsCancelSent() || o1.CancelSentAt.IsZero() {
		t.Fatalf("expected server-ord-1 in domain to be CANCEL_SENT with CancelSentAt, got %+v", o1)
	}
	if o2 := byID["local-ord-2"]; o2 == nil || !o2.IsCanceled() || o2.InternalState() != order.STATE_CLOSED {
		t.Fatalf("expected local-ord-2 in domain to be CANCELED/CLOSED, got %+v", o2)
	}
}

type forceExitPnLMockGateway struct {
	mockGateway
	ordersReport order.Orders
}

func (g *forceExitPnLMockGateway) SendOrder(ctx context.Context, input order.SendOrderInput) (*order.Order, error) {
	cp := input.Order.Clone()
	cp.ID = "server-force-exit-1"
	g.sentOrders = append(g.sentOrders, cp)

	filled := cp.Clone()
	filled.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	filled.CumQty = cp.OrderQty
	filled.AddExecution(order.Execution{
		ID:            "E_FORCE_EXIT_FILL_1",
		Price:         2050,
		Qty:           cp.OrderQty,
		ExecutionTime: cp.CreatedAt,
	})
	g.ordersReport = order.Orders{Orders: []order.Order{*filled}}
	return cp, nil
}

func (g *forceExitPnLMockGateway) GetOrders(ctx context.Context) (order.Orders, error) {
	return g.ordersReport, nil
}

// C-4 回帰テスト: 15:23 強制撤退 / シャットダウン時の PositionCleaner.CleanAllPositions が
// SniperNest 正規ルート経由で強制決済注文を追跡・約定同期し、実現損益・勝敗数が計上されることを検証する。
func TestPositionCleaner_CleanAllPositions_RecordsRealizedPnLViaSniperNest(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	s := sniper.NewSniper("trend_7203", sym, sniper.NewInstructionStrategy(), &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := sniper.NewSniperNest("7203", sym, []*sniper.Sniper{s}, nil)
	op := sniper.NewDefaultOperation("op-7203", nest)

	// エントリー約定済みの建玉 (100株 @ 2000円 買い) をセットアップ
	entryOrd := order.NewOrder("server-entry-1", "7203", order.ACTION_BUY, 2000, 100)
	entryOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder("trend_7203", entryOrd)
	nest.UpdateOrders(order.Orders{
		Orders: []order.Order{
			{
				ID:         "server-entry-1",
				Symbol:     "7203",
				Action:     order.ACTION_BUY,
				OrderQty:   100,
				CumQty:     100,
				CashMargin: order.CASH_MARGIN_MARGIN_ENTRY,
				Executions: []order.Execution{
					{ID: "HOLD_ENTRY_1", Price: 2000, Qty: 100},
				},
			},
		},
	})

	gw := &forceExitPnLMockGateway{
		mockGateway: mockGateway{
			positionsQueue: [][]position.Position{
				{
					{
						ExecutionID: "HOLD_ENTRY_1",
						Symbol:      "7203",
						Exchange:    order.EXCHANGE_TOSHO,
						Action:      order.ACTION_BUY,
						TradeType:   order.TRADE_TYPE_GENERAL_DAY,
						AccountType: order.ACCOUNT_SPECIAL,
						LeavesQty:   100,
						HoldQty:     0,
						Price:       2000,
					},
				},
				{}, // 2回目の確認で決済完了
			},
		},
	}

	cleaner := NewPositionCleaner([]CleanableTarget{op}, gw)
	cleaner.cancelWait = 0
	cleaner.retryWait = 0
	cleaner.orderInterval = 0

	if err := cleaner.CleanAllPositions(context.Background()); err != nil {
		t.Fatalf("CleanAllPositions failed: %v", err)
	}

	perf := op.GetPerformance("trend_7203")
	if perf.Trades != 1 || perf.Wins != 1 || perf.RealizedPnL != 5000 {
		t.Fatalf("expected ForceExit PnL to be recorded (Trades=1, Wins=1, RealizedPnL=5000), got %+v", perf)
	}
	if hold := nest.HoldQty("trend_7203"); hold != 0 {
		t.Fatalf("expected HoldQty 0 after ForceExit sync, got %f", hold)
	}
}

type residualExchangeMockGateway struct {
	mockGateway
	ifdDisabled  bool
	ordersReport order.Orders
}

func (g *residualExchangeMockGateway) DisableIFDEmulation() {
	g.ifdDisabled = true
}

func (g *residualExchangeMockGateway) GetOrders(ctx context.Context) (order.Orders, error) {
	return g.ordersReport, nil
}

// レビュー指摘 #1 & #4 回帰テスト:
// CleanAllPositions が IFD エミュレーションを無効化し、取引所にすり抜けた未完了注文をキャンセルし、
// さらに強制決済発注を行わずとも既存決済注文の約定を終了前に同期して PnL を計上することを検証する。
func TestPositionCleaner_CleanAllPositions_DisablesIFDCancelsExchangeOrdersAndSyncsPreExistingExit(t *testing.T) {
	sym := symbol.Symbol{Code: "7203"}
	s := sniper.NewSniper("trend_7203", sym, sniper.NewInstructionStrategy(), &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := sniper.NewSniperNest("7203", sym, []*sniper.Sniper{s}, nil)
	op := sniper.NewDefaultOperation("op-7203", nest)

	// エントリー済み建玉 (100株 @ 2000円) と、撤退前から板に出ていた決済注文が既に約定済みの状態を作る
	entryOrd := order.NewOrder("entry-1", "7203", order.ACTION_BUY, 2000, 100)
	entryOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder("trend_7203", entryOrd)
	nest.UpdateOrders(order.Orders{
		Orders: []order.Order{
			{
				ID:         "entry-1",
				Symbol:     "7203",
				Action:     order.ACTION_BUY,
				OrderQty:   100,
				CumQty:     100,
				CashMargin: order.CASH_MARGIN_MARGIN_ENTRY,
				Executions: []order.Execution{{ID: "HOLD_1", Price: 2000, Qty: 100}},
			},
		},
	})

	preExit := order.NewOrder("pre-exit-1", "7203", order.ACTION_SELL, 2030, 100,
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			ClosePositions: []order.ClosePosition{{HoldID: "HOLD_1", Qty: 100}},
		}),
	)
	preExit.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)
	nest.AddOrder("trend_7203", preExit)

	// 取引所側には (1) 既に約定完了した pre-exit-1 と、(2) ドメイン未把握のすり抜け注文 leaked-entry-99 がある
	filledPreExit := preExit.Clone()
	filledPreExit.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	filledPreExit.CumQty = 100
	filledPreExit.AddExecution(order.Execution{ID: "EXEC_PRE_EXIT_1", Price: 2030, Qty: 100})

	leakedOrd := order.NewOrder("leaked-entry-99", "7203", order.ACTION_BUY, 1980, 100)
	leakedOrd.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

	gw := &residualExchangeMockGateway{
		ordersReport: order.Orders{Orders: []order.Order{*filledPreExit, *leakedOrd}},
	}

	cleaner := NewPositionCleaner([]CleanableTarget{op}, gw)
	cleaner.cancelWait = 0
	cleaner.retryWait = 0
	cleaner.orderInterval = 0

	if err := cleaner.CleanAllPositions(context.Background()); err != nil {
		t.Fatalf("CleanAllPositions failed: %v", err)
	}

	if !gw.ifdDisabled {
		t.Error("expected DisableIFDEmulation to be called at start of CleanAllPositions")
	}
	foundLeakedCancel := false
	for _, id := range gw.cancelCalledWith {
		if id == "leaked-entry-99" {
			foundLeakedCancel = true
			break
		}
	}
	if !foundLeakedCancel {
		t.Errorf("expected leaked exchange order 'leaked-entry-99' to be canceled, got %v", gw.cancelCalledWith)
	}
	perf := op.GetPerformance("trend_7203")
	if perf.Trades != 1 || perf.RealizedPnL != 3000 {
		t.Errorf("expected pre-existing exit fill to be synced unconditionally (Trades=1, PnL=3000), got %+v", perf)
	}
}
