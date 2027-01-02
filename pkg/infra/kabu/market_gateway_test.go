package kabu

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/r-umemoto/trading-bot/pkg/domain/market"
	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/tick"
	"github.com/r-umemoto/trading-bot/pkg/infra/kabu/api"
)

// MockKabuClient は KabuClient の振る舞いを模倣します
type MockKabuClient struct {
	Orders          []api.Order
	Positions       []api.Position
	LastSendRequest *api.OrderRequest
	GetTokenCount   int
	RegisterCount   int
	GetBoardCount   int
	GetBoardFunc       func(symbol string) (*api.BoardResponse, error)
	GetPositionsErr    error
	SendOrderFunc      func(req api.OrderRequest) (*api.OrderResponse, error)
	RegisterSymbolFunc func(req api.RegisterSymbolRequest) (*api.RegisterSymbolResponse, error)
	UnregisterAllFunc  func() (*api.UnregisterSymbolAllResponse, error)
}

func (m *MockKabuClient) GetToken() error {
	m.GetTokenCount++
	return nil
}
func (m *MockKabuClient) GetTokenContext(ctx context.Context) error {
	return m.GetToken()
}

func (m *MockKabuClient) GetOrders() ([]api.Order, error) {
	return m.Orders, nil
}
func (m *MockKabuClient) GetOrdersContext(ctx context.Context) ([]api.Order, error) {
	return m.GetOrders()
}

func (m *MockKabuClient) SendOrder(req api.OrderRequest) (*api.OrderResponse, error) {
	m.LastSendRequest = &req
	if m.SendOrderFunc != nil {
		return m.SendOrderFunc(req)
	}
	return &api.OrderResponse{OrderId: "test-order-id"}, nil
}
func (m *MockKabuClient) SendOrderContext(ctx context.Context, req api.OrderRequest) (*api.OrderResponse, error) {
	return m.SendOrder(req)
}
func (m *MockKabuClient) CancelOrder(req api.CancelRequest) (*api.CancelResponse, error) {
	return nil, nil
}
func (m *MockKabuClient) CancelOrderContext(ctx context.Context, req api.CancelRequest) (*api.CancelResponse, error) {
	return m.CancelOrder(req)
}
func (m *MockKabuClient) GetPositions(product api.ProductType) ([]api.Position, error) {
	if m.GetPositionsErr != nil {
		return nil, m.GetPositionsErr
	}
	return m.Positions, nil
}
func (m *MockKabuClient) GetPositionsContext(ctx context.Context, product api.ProductType) ([]api.Position, error) {
	return m.GetPositions(product)
}
func (m *MockKabuClient) RegisterSymbol(req api.RegisterSymbolRequest) (*api.RegisterSymbolResponse, error) {
	if m.RegisterSymbolFunc != nil {
		return m.RegisterSymbolFunc(req)
	}
	m.RegisterCount++
	return nil, nil
}
func (m *MockKabuClient) RegisterSymbolContext(ctx context.Context, req api.RegisterSymbolRequest) (*api.RegisterSymbolResponse, error) {
	return m.RegisterSymbol(req)
}
func (m *MockKabuClient) UnregisterSymbolAll() (*api.UnregisterSymbolAllResponse, error) {
	if m.UnregisterAllFunc != nil {
		return m.UnregisterAllFunc()
	}
	return nil, nil
}
func (m *MockKabuClient) UnregisterSymbolAllContext(ctx context.Context) (*api.UnregisterSymbolAllResponse, error) {
	return m.UnregisterSymbolAll()
}
func (m *MockKabuClient) GetSymbol(symbol string, exchange api.ExchageType) (*api.SymbolSuccess, error) {
	return nil, nil
}
func (m *MockKabuClient) GetSymbolContext(ctx context.Context, symbol string, exchange api.ExchageType) (*api.SymbolSuccess, error) {
	return m.GetSymbol(symbol, exchange)
}
func (m *MockKabuClient) GetBoard(symbol string) (*api.BoardResponse, error) {
	m.GetBoardCount++
	if m.GetBoardFunc != nil {
		return m.GetBoardFunc(symbol)
	}
	return &api.BoardResponse{Symbol: symbol, CurrentPrice: 5000.0}, nil
}
func (m *MockKabuClient) GetBoardContext(ctx context.Context, symbol string) (*api.BoardResponse, error) {
	return m.GetBoard(symbol)
}
func (m *MockKabuClient) GetBoardForExchangeContext(ctx context.Context, symbol string, exchange api.ExchageType) (*api.BoardResponse, error) {
	return m.GetBoard(symbol)
}

func TestMarketGateway_GetOrders(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := &MarketGateway{
		client: mockClient,
	}

	// テストケース: 様々な API レスポンスのパターン
	tests := []struct {
		name     string
		apiOrder api.Order
		expected order.OrderStatus
	}{
		{
			name: "State 4: Canceling",
			apiOrder: api.Order{
				ID:    "order-1",
				State: api.STATE_CANCELING,
			},
			expected: order.ORDER_STATUS_CANCEL_SENT,
		},
		{
			name: "State 5 with RecType 6: Canceled",
			apiOrder: api.Order{
				ID:    "order-2",
				State: api.STATE_FINISHED,
				Details: []api.OrderDetail{
					{RecType: api.RECTYPE_CANCELED},
				},
			},
			expected: order.ORDER_STATUS_CANCELED,
		},
		{
			name: "State 5 with Full Fill",
			apiOrder: api.Order{
				ID:       "order-3",
				State:    api.STATE_FINISHED,
				OrderQty: 100,
				CumQty:   100,
			},
			expected: order.ORDER_STATUS_FILLED,
		},
		{
			name: "State 5 with RecType 7: Expired",
			apiOrder: api.Order{
				ID:    "order-4",
				State: api.STATE_FINISHED,
				Details: []api.OrderDetail{
					{RecType: api.RECTYPE_INVALID},
				},
			},
			expected: order.ORDER_STATUS_EXPIRED,
		},
		{
			name: "State 5 with Market Order FrontOrderType 10",
			apiOrder: api.Order{
				ID:             "order-5",
				State:          api.STATE_FINISHED,
				OrderQty:       200,
				CumQty:         200,
				Price:          1618.5, // 買い成行でカブコムから返るストップ高拘束価格
				FrontOrderType: 10,     // 成行
			},
			expected: order.ORDER_STATUS_FILLED,
		},
		{
			name: "State PROCESSED (3) with CumQty == OrderQty is mapped to FILLED",
			apiOrder: api.Order{
				ID:             "order-6",
				State:          api.STATE_PROCESSED,
				OrderQty:       1200,
				CumQty:         1200,
				FrontOrderType: 10,
			},
			expected: order.ORDER_STATUS_FILLED,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient.Orders = []api.Order{tt.apiOrder}
			ords, err := gateway.GetOrders(context.Background())
			if err != nil {
				t.Fatalf("GetOrders failed: %v", err)
			}

			if len(ords.Orders) != 1 {
				t.Fatalf("expected 1 order, got %d", len(ords.Orders))
			}

			if ords.Orders[0].Status() != tt.expected {
				t.Errorf("expected status %d, got %d", tt.expected, ords.Orders[0].Status())
			}

			if tt.apiOrder.FrontOrderType == 10 {
				if ords.Orders[0].Type != order.ORDER_TYPE_MARKET {
					t.Errorf("expected Type ORDER_TYPE_MARKET, got %v", ords.Orders[0].Type)
				}
				if ords.Orders[0].OrderPrice != 0 {
					t.Errorf("expected normalized OrderPrice 0, got %v", ords.Orders[0].OrderPrice)
				}
			}
		})
	}
}

func TestMarketGateway_GetOrders_CreatedAtParsing(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := &MarketGateway{
		client: mockClient,
	}

	loc, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		loc = time.FixedZone("Asia/Tokyo", 9*60*60)
	}
	todayStr := time.Now().In(loc).Format("20060102")
	yesterdayStr := time.Now().In(loc).AddDate(0, 0, -1).Format("20060102")
	recvTimeStr := time.Now().In(loc).Format("2006-01-02T15:04:05.123456-07:00")

	mockClient.Orders = []api.Order{
		{
			ID:       todayStr + "0001",
			State:    api.STATE_PROCESSING,
			RecvTime: recvTimeStr,
		},
		{
			ID:    todayStr + "0002", // Test ID prefix fallback when RecvTime is empty
			State: api.STATE_PROCESSING,
		},
		{
			ID:    yesterdayStr + "0003", // Test multi-day order retrieval and fallback parsing
			State: api.STATE_PROCESSING,
		},
	}

	ords, err := gateway.GetOrders(context.Background())
	if err != nil {
		t.Fatalf("GetOrders failed: %v", err)
	}

	if len(ords.Orders) != 3 {
		t.Fatalf("expected exactly 3 orders, got %d", len(ords.Orders))
	}

	// Verify order 1 has CreatedAt parsed from RecvTime
	expectedRecvTime, _ := time.Parse(time.RFC3339, recvTimeStr)
	if !ords.Orders[0].CreatedAt.Equal(expectedRecvTime) {
		t.Errorf("expected CreatedAt to match RecvTime %v, got %v", expectedRecvTime, ords.Orders[0].CreatedAt)
	}

	// Verify order 2 has CreatedAt fallback from ID prefix
	expectedFallbackDate, _ := time.ParseInLocation("20060102", todayStr, loc)
	if !ords.Orders[1].CreatedAt.Equal(expectedFallbackDate) {
		t.Errorf("expected CreatedAt to match ID prefix date %v, got %v", expectedFallbackDate, ords.Orders[1].CreatedAt)
	}

	// Verify order 3 (yesterday's order) is retrieved and has CreatedAt fallback from yesterday ID prefix
	expectedYesterdayFallback, _ := time.ParseInLocation("20060102", yesterdayStr, loc)
	if !ords.Orders[2].CreatedAt.Equal(expectedYesterdayFallback) {
		t.Errorf("expected CreatedAt to match yesterday ID prefix date %v, got %v", expectedYesterdayFallback, ords.Orders[2].CreatedAt)
	}
}

func TestMarketGateway_SendOrderRaw_DelivType(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := &MarketGateway{
		client: mockClient,
	}

	tests := []struct {
		name             string
		cashMargin       order.CashMarginType
		action           order.Action
		closePosOrder    order.ClosePositionOrder
		closePos         []order.ClosePosition
		expectedDelivType int32
	}{
		{
			name:             "現物買 -> DelivType=2",
			cashMargin:       order.CASH_MARGIN_CASH,
			action:           order.ACTION_BUY,
			expectedDelivType: 2,
		},
		{
			name:             "現物売 -> DelivType=0",
			cashMargin:       order.CASH_MARGIN_CASH,
			action:           order.ACTION_SELL,
			expectedDelivType: 0,
		},
		{
			name:             "信用新規 -> DelivType=0",
			cashMargin:       order.CASH_MARGIN_MARGIN_ENTRY,
			action:           order.ACTION_BUY,
			expectedDelivType: 0,
		},
		{
			name:             "信用返済 (ClosePositionOrder指定) -> DelivType=2",
			cashMargin:       order.CASH_MARGIN_MARGIN_EXIT,
			action:           order.ACTION_SELL,
			closePosOrder:    order.CLOSE_POSITION_ASC_DAY_DEC_PL,
			expectedDelivType: 2,
		},
		{
			name:             "信用返済 (ClosePositions指定) -> DelivType=2",
			cashMargin:       order.CASH_MARGIN_MARGIN_EXIT,
			action:           order.ACTION_SELL,
			closePos:         []order.ClosePosition{{HoldID: "test-id", Qty: 100}},
			expectedDelivType: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ord := order.NewOrder("test-local-id", "8801", tt.action, 1000, 100)
			ord.CashMargin = tt.cashMargin

			ord.Request = &order.OrderRequest{
				Exchange:           order.EXCHANGE_TOSHO,
				SecurityType:       order.SECURITY_TYPE_STOCK,
				MarginTradeType:    order.TRADE_TYPE_SYSTEM,
				AccountType:        order.ACCOUNT_SPECIAL,
				ClosePositionOrder: tt.closePosOrder,
				ClosePositions:     tt.closePos,
			}
			ord.Type = order.ORDER_TYPE_LIMIT

			_, err := gateway.SendOrderRaw(context.Background(), order.SendOrderInput{
				Order:   ord,
			})

			if err != nil {
				t.Fatalf("SendOrderRaw failed: %v", err)
			}

			if mockClient.LastSendRequest == nil {
				t.Fatal("API request was not captured by mock client")
			}

			if mockClient.LastSendRequest.DelivType != tt.expectedDelivType {
				t.Errorf("expected DelivType %d, got %d", tt.expectedDelivType, mockClient.LastSendRequest.DelivType)
			}
		})
	}
}

func TestMarketGateway_StartWebSocketLoop(t *testing.T) {
	// 1. WebSocketサーバの起動
	upgrader := websocket.Upgrader{}
	wsCh := make(chan string, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// クライアントからの切断指示や接続終了を待つループ
		for {
			select {
			case msg, ok := <-wsCh:
				if !ok {
					return
				}
				_ = conn.WriteMessage(websocket.TextMessage, []byte(msg))
			default:
				time.Sleep(10 * time.Millisecond)
			}
		}
	}))
	defer server.Close()
	defer close(wsCh)

	// 2. Gatewayの準備
	mockClient := &MockKabuClient{}
	wsURL := strings.Replace(server.URL, "http://", "ws://", 1) + "/websocket"
	wsClient := api.NewWSClient(wsURL)

	gateway := NewMarketGateway(nil, wsClient)
	gateway.client = mockClient

	// 監視対象としてあらかじめ銘柄登録しておく
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err := gateway.RegisterSymbols(ctx, []market.ResisterSymbolRequest{
		{Symbol: "7201", Exchange: order.EXCHANGE_TOSHO},
	})
	if err != nil {
		t.Fatalf("RegisterSymbols failed: %v", err)
	}

	// startWebSocketLoop を非同期起動
	gateway.startWebSocketLoop(ctx, nil)

	// 3. 通常の WebSocket 受信テスト
	// ダミー価格データをプッシュ
	dummyMsg := `{"Symbol":"7201","CurrentPrice":3990.0,"CurrentPriceTime":"2026-06-01T09:00:00+09:00"}`
	wsCh <- dummyMsg

	// DataPool が更新されるのを待つ
	tickCh := gateway.tickChannels["7201"]
	select {
	case tk := <-tickCh:
		if tk.Symbol != "7201" || tk.Price != 3990.0 {
			t.Errorf("Unexpected tick received: %+v", tk)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Timeout waiting for WebSocket tick")
	}

	// 4. DataPool の検証
	var state tick.MarketState = gateway.DataPool().GetState("7201")
	if state.LatestTick.Price != 3990.0 {
		t.Errorf("Expected LatestTick Price to be 3990.0, got %f", state.LatestTick.Price)
	}
}

func TestMarketGateway_CheckAndFireIFD_PartialFill(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	// 親注文と子注文テンプレートの作成
	parentID := "parent-1"
	parent := order.NewOrder(parentID, "7203", order.ACTION_BUY, 2000, 100)
	
	childTemplate := order.NewOrder("child-local-id", "7203", order.ACTION_SELL, 2005, 100)
	childTemplate.Request = &order.OrderRequest{
		Exchange:        order.EXCHANGE_TOSHO,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
		AccountType:     order.ACCOUNT_SPECIAL,
	}

	gateway.ifdTracker[parentID] = childTemplate

	// 1. 部分約定 (30株) の発生
	exec1 := order.Execution{
		ID:            "exec-1",
		Price:         2000,
		Qty:           30,
		ExecutionTime: time.Now(),
	}
	parent.AddExecution(exec1)
	parent.CumQty = 30
	parent.BypassTransition(order.ORDER_STATUS_IN_PROGRESS, order.STATE_ACTIVE)

	report := order.Orders{
		Orders: []order.Order{*parent},
	}

	gateway.checkAndFireIFD(context.Background(), report)

	// 非同期の Submit を少し待つ
	time.Sleep(10 * time.Millisecond)

	// Dispatcher から送信されたジョブを取得して検証
	job := gateway.dispatcher.pickBestJob()
	if job == nil {
		t.Fatal("expected a child order job to be submitted to dispatcher")
	}

	if job.OrderPtr == nil {
		t.Fatal("expected order pointer in job")
	}

	if job.OrderPtr.OrderQty != 30 {
		t.Errorf("expected child order qty 30, got %f", job.OrderPtr.OrderQty)
	}

	if len(job.OrderPtr.Request.ClosePositions) != 1 {
		t.Fatalf("expected 1 close position, got %d", len(job.OrderPtr.Request.ClosePositions))
	}

	if job.OrderPtr.Request.ClosePositions[0].HoldID != "exec-1" {
		t.Errorf("expected HoldID exec-1, got %s", job.OrderPtr.Request.ClosePositions[0].HoldID)
	}

	if !gateway.firedExecutions["exec-1"] {
		t.Error("expected exec-1 to be marked as fired")
	}

	// 2. 重複チェック（再度 checkAndFireIFD を呼んでも exec-1 に対して重複発注されないこと）
	gateway.checkAndFireIFD(context.Background(), report)
	
	time.Sleep(10 * time.Millisecond)
	
	job2 := gateway.dispatcher.pickBestJob()
	if job2 != nil {
		t.Error("expected no duplicate order job to be submitted")
	}

	// 3. 追加の部分約定 (50株) の発生
	exec2 := order.Execution{
		ID:            "exec-2",
		Price:         2000,
		Qty:           50,
		ExecutionTime: time.Now(),
	}
	parent.AddExecution(exec2)
	parent.CumQty = 80

	report2 := order.Orders{
		Orders: []order.Order{*parent},
	}

	gateway.checkAndFireIFD(context.Background(), report2)

	time.Sleep(10 * time.Millisecond)

	job3 := gateway.dispatcher.pickBestJob()
	if job3 == nil {
		t.Fatal("expected a child order job for exec-2 to be submitted")
	}

	if job3.OrderPtr.OrderQty != 50 {
		t.Errorf("expected child order qty 50, got %f", job3.OrderPtr.OrderQty)
	}

	if job3.OrderPtr.Request.ClosePositions[0].HoldID != "exec-2" {
		t.Errorf("expected HoldID exec-2, got %s", job3.OrderPtr.Request.ClosePositions[0].HoldID)
	}
}

func TestKabuHistoricalFeeder_FetchPreviousClose(t *testing.T) {
	mockClient := &MockKabuClient{
		GetBoardFunc: func(symbol string) (*api.BoardResponse, error) {
			return &api.BoardResponse{
				Symbol:        symbol,
				PreviousClose: 1234.5,
			}, nil
		},
	}

	feeder := &KabuHistoricalFeeder{
		symbol: "8604",
		client: mockClient,
	}

	val, err := feeder.FetchPreviousClose()
	if err != nil {
		t.Fatalf("FetchPreviousClose failed: %v", err)
	}
	if val != 1234.5 {
		t.Errorf("expected 1234.5, got %f", val)
	}
}

type regulatedMockClient struct {
	MockKabuClient
	sendOrderFunc func(req api.OrderRequest) (*api.OrderResponse, error)
}

func (m *regulatedMockClient) SendOrder(req api.OrderRequest) (*api.OrderResponse, error) {
	if m.sendOrderFunc != nil {
		return m.sendOrderFunc(req)
	}
	return m.MockKabuClient.SendOrder(req)
}

func (m *regulatedMockClient) SendOrderContext(ctx context.Context, req api.OrderRequest) (*api.OrderResponse, error) {
	return m.SendOrder(req)
}

func TestMarketGateway_ShortRegulation(t *testing.T) {
	mockClient := &regulatedMockClient{}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateway.dispatcher.Start(ctx)

	// 1. First order fails with 100302
	mockClient.sendOrderFunc = func(req api.OrderRequest) (*api.OrderResponse, error) {
		return nil, &api.KabuAPIError{
			StatusCode: 400,
			Code:       100302,
			Message:    "売建規制エラーです",
		}
	}

	ord := order.NewOrder("order-1", "7203", order.ACTION_SELL, 2000, 100)
	ord.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY
	ord.Request = &order.OrderRequest{
		Exchange:        order.EXCHANGE_TOSHO,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
		AccountType:     order.ACCOUNT_SPECIAL,
	}

	_, err := gateway.SendOrder(context.Background(), order.SendOrderInput{Order: ord})
	if err == nil || !errors.Is(err, order.ErrShortRegulated) {
		t.Fatalf("expected ErrShortRegulated error, got %v", err)
	}

	// Verify symbol is marked as short-disabled
	gateway.shortDisabledMu.RLock()
	until, ok := gateway.shortDisabledUntil["7203"]
	gateway.shortDisabledMu.RUnlock()
	if !ok || time.Now().After(until) {
		t.Error("expected 7203 to be marked as short disabled until some future time")
	}

	// 2. Subsequent short entry order should be blocked locally
	ord2 := order.NewOrder("order-2", "7203", order.ACTION_SELL, 2000, 100)
	ord2.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY
	ord2.Request = ord.Request

	_, err = gateway.SendOrder(context.Background(), order.SendOrderInput{Order: ord2})
	if err == nil || !errors.Is(err, order.ErrOrderSkipped) {
		t.Fatalf("expected ErrOrderSkipped error, got %v", err)
	}

	// 3. Long entry order should still be allowed
	mockClient.sendOrderFunc = func(req api.OrderRequest) (*api.OrderResponse, error) {
		return &api.OrderResponse{OrderId: "long-order-id"}, nil
	}
	ordLong := order.NewOrder("order-long", "7203", order.ACTION_BUY, 2000, 100)
	ordLong.CashMargin = order.CASH_MARGIN_MARGIN_ENTRY
	ordLong.Request = ord.Request

	res, err := gateway.SendOrder(context.Background(), order.SendOrderInput{Order: ordLong})
	if err != nil {
		t.Fatalf("expected long entry to be allowed, got error %v", err)
	}
	if res.ID != "long-order-id" {
		t.Errorf("expected order ID 'long-order-id', got '%s'", res.ID)
	}

	// 4. Exit/Close short order should still be allowed
	mockClient.sendOrderFunc = func(req api.OrderRequest) (*api.OrderResponse, error) {
		return &api.OrderResponse{OrderId: "exit-order-id"}, nil
	}
	ordExit := order.NewOrder("order-exit", "7203", order.ACTION_BUY, 2000, 100)
	ordExit.CashMargin = order.CASH_MARGIN_MARGIN_EXIT
	ordExit.Request = &order.OrderRequest{
		Exchange:        order.EXCHANGE_TOSHO,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
		AccountType:     order.ACCOUNT_SPECIAL,
		ClosePositions:  []order.ClosePosition{{HoldID: "exec-1", Qty: 100}},
	}

	resExit, err := gateway.SendOrder(context.Background(), order.SendOrderInput{Order: ordExit})
	if err != nil {
		t.Fatalf("expected exit/close order to be allowed, got error %v", err)
	}
	if resExit.ID != "exit-order-id" {
		t.Errorf("expected order ID 'exit-order-id', got '%s'", resExit.ID)
	}
}

func TestMarketGateway_GetOrders_RestoresClosePositions(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	// 1. Setup childToParent and childClosePositions manually
	childOrderID := "child-order-1"
	parentOrderID := "parent-order-1"
	closePositions := []order.ClosePosition{
		{HoldID: "exec-1", Qty: 100},
	}

	gateway.ifdMu.Lock()
	gateway.childToParent[childOrderID] = parentOrderID
	gateway.childClosePositions[childOrderID] = closePositions
	gateway.ifdMu.Unlock()

	// 2. Setup mockClient.Orders
	mockClient.Orders = []api.Order{
		{
			ID:         childOrderID,
			Symbol:     "7203",
			Side:       api.SIDE_SELL,
			OrderQty:   100,
			CumQty:     0,
			CashMargin: int(order.CASH_MARGIN_MARGIN_EXIT),
			State:      api.STATE_PROCESSING,
		},
	}

	// 3. Call GetOrders and verify it restores ClosePositions
	ords, err := gateway.GetOrders(context.Background())
	if err != nil {
		t.Fatalf("GetOrders failed: %v", err)
	}

	if len(ords.Orders) != 1 {
		t.Fatalf("expected 1 order, got %d", len(ords.Orders))
	}

	o := ords.Orders[0]
	if o.ParentOrderID != parentOrderID {
		t.Errorf("expected ParentOrderID to be %s, got %s", parentOrderID, o.ParentOrderID)
	}

	if o.Request == nil {
		t.Fatal("expected Request to be non-nil")
	}

	if len(o.Request.ClosePositions) != 1 {
		t.Fatalf("expected 1 close position, got %d", len(o.Request.ClosePositions))
	}

	cp := o.Request.ClosePositions[0]
	if cp.HoldID != "exec-1" || cp.Qty != 100 {
		t.Errorf("unexpected close position: %+v", cp)
	}
}

func TestMarketGateway_CancelOrder_LocalBypass(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	gateway.dispatcher.Start(context.Background())

	// シナリオ1: キューに存在するローカル注文のキャンセル
	ord := order.NewOrder("local-test-id-1", "7203", order.ACTION_BUY, 2000, 100)
	resCh := gateway.dispatcher.Submit("job-1", "7203", ord, "", 10)

	// キャンセルを実行
	err := gateway.CancelOrder(context.Background(), "local-test-id-1")
	if err != nil {
		t.Fatalf("expected cancellation to succeed, got %v", err)
	}

	// キューから発注ジョブが削除され、Bypass エラーが返ることを確認
	select {
	case res := <-resCh:
		if !errors.Is(res.Error, order.ErrDispatchQueueBypass) {
			t.Errorf("expected ErrDispatchQueueBypass, got %v", res.Error)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("timeout waiting for order result channel")
	}

	// シナリオ2: キューに存在しないローカル注文 hometown (API呼び出しを行わずにエラーになるべき)
	err = gateway.CancelOrder(context.Background(), "local-test-id-not-exist")
	if err == nil {
		t.Fatal("expected error for non-existent local order cancellation, got nil")
	}
	if !errors.Is(err, order.ErrDispatchQueueBypass) {
		t.Errorf("expected ErrDispatchQueueBypass, got %v", err)
	}
}

func TestMarketGateway_SendOrderRaw_RecordsOrderRTT(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	ord := order.NewOrder("rtt-test-1", "7203", order.ACTION_BUY, 2000, 100)
	ord.Request = &order.OrderRequest{
		Exchange:        order.EXCHANGE_TOSHO,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
		AccountType:     order.ACCOUNT_SPECIAL,
	}
	if _, err := gateway.SendOrderRaw(context.Background(), order.SendOrderInput{Order: ord}); err != nil {
		t.Fatalf("SendOrderRaw failed: %v", err)
	}
	var buf [30]float64
	n := gateway.DataPool().OrderRTTSamples(buf[:])
	if n != 1 {
		t.Fatalf("expected 1 RTT sample recorded in DataPool, got %d", n)
	}
	if buf[0] < 0 {
		t.Fatalf("expected non-negative RTT sample, got %v", buf[0])
	}
}

func TestMarketGateway_GetPositions_MapsHoldQty(t *testing.T) {
	mockClient := &MockKabuClient{
		Positions: []api.Position{
			{
				ExecutionID:     "E_001",
				Symbol:          "7203",
				Exchange:        api.EXCHANGE_TYPE_TOSHO,
				Side:            string(api.SIDE_BUY),
				MarginTradeType: 3,
				AccountType:     4,
				LeavesQty:       300,
				HoldQty:         100,
				Price:           2500,
			},
		},
	}
	gateway := &MarketGateway{client: mockClient}

	positions, err := gateway.GetPositions(context.Background(), order.PRODUCT_MARGIN)
	if err != nil {
		t.Fatalf("GetPositions failed: %v", err)
	}
	if len(positions) != 1 {
		t.Fatalf("expected 1 position, got %d", len(positions))
	}
	if positions[0].LeavesQty != 300 || positions[0].HoldQty != 100 || positions[0].CloseableQty() != 200 {
		t.Errorf("unexpected position quantities: LeavesQty=%f, HoldQty=%f, CloseableQty=%f",
			positions[0].LeavesQty, positions[0].HoldQty, positions[0].CloseableQty())
	}
}

func TestMarketGateway_DispatchOrderReport_DropsOldestWhenFull(t *testing.T) {
	gateway := &MarketGateway{}
	ch := make(chan order.Orders, 1)

	oldReport := order.Orders{Orders: []order.Order{{ID: "old-order"}}}
	newReport := order.Orders{Orders: []order.Order{{ID: "new-order"}}}

	// 1件目で満杯にする
	gateway.dispatchOrderReport("7203", ch, oldReport)
	// 2件目: ブロックせず古いレポートを捨てて最新レポートを投入すること
	gateway.dispatchOrderReport("7203", ch, newReport)

	select {
	case got := <-ch:
		if len(got.Orders) != 1 || got.Orders[0].ID != "new-order" {
			t.Fatalf("expected latest report 'new-order', got %+v", got.Orders)
		}
	default:
		t.Fatal("expected latest order report to be queued")
	}
}

func TestMarketGateway_BuildOrderJobKey(t *testing.T) {
	entryA := order.NewOrder("local-1", "7203", order.ACTION_BUY, 2500, 100, order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY))
	entryB := order.NewOrder("local-2", "7203", order.ACTION_BUY, 2500, 100, order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY))

	keyA, prioA := buildOrderJobKey(order.SendOrderInput{Order: entryA, SniperID: "micro_flow_long_7203"})
	keyB, prioB := buildOrderJobKey(order.SendOrderInput{Order: entryB, SniperID: "stage_action_long_7203"})
	if prioA != 10 || prioB != 10 {
		t.Fatalf("expected entry priority 10, got %d / %d", prioA, prioB)
	}
	if keyA == keyB {
		t.Fatalf("expected distinct job keys for different snipers, got same key %q", keyA)
	}

	// SniperID 未指定時は後方互換キーにフォールバック
	keyDefault, _ := buildOrderJobKey(order.SendOrderInput{Order: entryA})
	if keyDefault != "entry_7203_BUY" {
		t.Errorf("expected fallback key 'entry_7203_BUY', got %q", keyDefault)
	}

	// 複数 ClosePositions の場合は全 HoldID をキーに含める（先頭が同じでも別組み合わせなら別キー）
	exit1 := order.NewOrder("local-3", "7203", order.ACTION_SELL, 0, 100,
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			ClosePositions: []order.ClosePosition{{HoldID: "H1", Qty: 100}},
		}),
	)
	exit2 := order.NewOrder("local-4", "7203", order.ACTION_SELL, 0, 200,
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			ClosePositions: []order.ClosePosition{{HoldID: "H1", Qty: 100}, {HoldID: "H2", Qty: 100}},
		}),
	)
	exitKey1, exitPrio1 := buildOrderJobKey(order.SendOrderInput{Order: exit1})
	exitKey2, exitPrio2 := buildOrderJobKey(order.SendOrderInput{Order: exit2})
	if exitPrio1 != 20 || exitPrio2 != 20 {
		t.Fatalf("expected exit priority 20, got %d / %d", exitPrio1, exitPrio2)
	}
	if exitKey1 == exitKey2 {
		t.Fatalf("expected distinct exit keys for different hold sets, got same key %q", exitKey1)
	}
	if exitKey2 != "exit_hold_H1+H2" {
		t.Errorf("expected 'exit_hold_H1+H2', got %q", exitKey2)
	}
}

func TestMarketGateway_SendOrder_DifferentSnipersDoNotCollide(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateway.dispatcher.Start(ctx)

	req := &order.OrderRequest{
		Exchange:        order.EXCHANGE_TOSHO,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
		AccountType:     order.ACCOUNT_SPECIAL,
	}

	ord1 := order.NewOrder("local-s1", "7203", order.ACTION_BUY, 2500, 100, order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY), order.WithRequest(req))
	ord2 := order.NewOrder("local-s2", "7203", order.ACTION_BUY, 2500, 100, order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY), order.WithRequest(req))

	// 別スナイパーなら同一銘柄・同方向でも1秒以内に両方成功すること
	if _, err := gateway.SendOrder(ctx, order.SendOrderInput{Order: ord1, SniperID: "sniper_A"}); err != nil {
		t.Fatalf("sniper_A SendOrder failed: %v", err)
	}
	if _, err := gateway.SendOrder(ctx, order.SendOrderInput{Order: ord2, SniperID: "sniper_B"}); err != nil {
		t.Fatalf("sniper_B SendOrder should not collide with sniper_A, got error: %v", err)
	}

	// 同一スナイパーの1秒以内の連射は従来通り ErrOrderSkipped で抑止されること
	ord1Dup := order.NewOrder("local-s1-dup", "7203", order.ACTION_BUY, 2500, 100, order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY), order.WithRequest(req))
	_, err := gateway.SendOrder(ctx, order.SendOrderInput{Order: ord1Dup, SniperID: "sniper_A"})
	if !errors.Is(err, order.ErrOrderSkipped) {
		t.Fatalf("expected ErrOrderSkipped for duplicate sniper_A entry within 1s, got: %v", err)
	}
}

func TestMarketGateway_GetPositions_WrapsUnderlyingError(t *testing.T) {
	sentinel := errors.New("kabu 503 service unavailable")
	mockClient := &MockKabuClient{
		GetPositionsErr: sentinel,
	}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	_, err := gateway.GetPositions(context.Background(), order.PRODUCT_MARGIN)
	if err == nil {
		t.Fatal("expected error from GetPositions, got nil")
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected GetPositions error to wrap underlying sentinel error, got: %v", err)
	}
}

func TestMarketGateway_CheckAndFireIFD_RetriesOnTransientError(t *testing.T) {
	attempts := 0
	mockClient := &MockKabuClient{
		SendOrderFunc: func(req api.OrderRequest) (*api.OrderResponse, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("transient broker lag")
			}
			return &api.OrderResponse{OrderId: "ifd-child-ok"}, nil
		},
	}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateway.dispatcher.Start(ctx)

	childTemplate := order.NewOrder("local-child", "7203", order.ACTION_SELL, 2050, 100,
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			Exchange:        order.EXCHANGE_TOSHO,
			SecurityType:    order.SECURITY_TYPE_STOCK,
			MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
			AccountType:     order.ACCOUNT_SPECIAL,
		}),
	)
	gateway.ifdMu.Lock()
	gateway.ifdTracker["parent-1"] = childTemplate
	gateway.ifdMu.Unlock()

	parentOrd := order.NewOrder("parent-1", "7203", order.ACTION_BUY, 2000, 100)
	parentOrd.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	parentOrd.AddExecution(order.Execution{ID: "exec-p1", Price: 2000, Qty: 100})

	// 1回目: 一時エラーで失敗 -> ifdTracker に残り、firedExecutions は未確定であること
	gateway.checkAndFireIFD(ctx, order.Orders{Orders: []order.Order{*parentOrd}})
	time.Sleep(250 * time.Millisecond)

	gateway.ifdMu.Lock()
	_, stillTracked := gateway.ifdTracker["parent-1"]
	confirmedAfterFail := gateway.firedExecutions["exec-p1"]
	gateway.ifdMu.Unlock()
	if !stillTracked || confirmedAfterFail {
		t.Fatalf("expected parent to remain tracked and exec unconfirmed after transient error (tracked=%v, confirmed=%v)", stillTracked, confirmedAfterFail)
	}

	// 2回目: 次回ポーリングでリトライ成功 -> firedExecutions が確定し childToParent に登録されること
	gateway.checkAndFireIFD(ctx, order.Orders{Orders: []order.Order{*parentOrd}})
	time.Sleep(250 * time.Millisecond)

	gateway.ifdMu.Lock()
	confirmedAfterRetry := gateway.firedExecutions["exec-p1"]
	parentID := gateway.childToParent["ifd-child-ok"]
	gateway.ifdMu.Unlock()
	if !confirmedAfterRetry || parentID != "parent-1" {
		t.Fatalf("expected IFD child retry to succeed (confirmed=%v, parentID=%q)", confirmedAfterRetry, parentID)
	}
}

func TestMarketGateway_SetDataDir_CreatesCSVInConfiguredDir(t *testing.T) {
	tempDir := t.TempDir()
	mockClient := &MockKabuClient{}
	gateway := NewMarketGateway(nil, api.NewWSClient("ws://127.0.0.1:1/unused"))
	gateway.client = mockClient
	gateway.SetDataDir(tempDir)

	ctx, cancel := context.WithCancel(context.Background())
	_, err := gateway.Listen(ctx)
	if err != nil {
		t.Fatalf("Listen failed: %v", err)
	}
	cancel()
	gateway.Close()

	jst := time.FixedZone("JST", 9*60*60)
	today := time.Now().In(jst).Format("20060102")
	expectedPath := filepath.Join(tempDir, today, "all_"+today+".csv")
	if _, err := os.Stat(expectedPath); err != nil {
		t.Fatalf("expected CSV file in configured dataDir (%s): %v", expectedPath, err)
	}
}

// TestMarketGateway_SendAndCancelBeforeListen_DoesNotDeadlock は、
// 起動時クリーンアップ (CleanupOnStartup) のように Listen() 呼び出し前に CancelOrder / SendOrder が
// 呼ばれた場合でも OrderDispatcher 未起動によるデッドロックが起きないことを検証します (Issue #155)。
func TestMarketGateway_SendAndCancelBeforeListen_DoesNotDeadlock(t *testing.T) {
	tempDir := t.TempDir()
	mockClient := &MockKabuClient{}
	gateway := NewMarketGateway(nil, api.NewWSClient("ws://127.0.0.1:1/unused"))
	gateway.client = mockClient
	gateway.SetDataDir(tempDir)
	defer gateway.Close()

	// 1. Listen() 前の CancelOrder がブロックせず完了すること
	cancelCtx, cancelTimeout := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelTimeout()
	if err := gateway.CancelOrder(cancelCtx, "server-stale-order-1"); err != nil {
		t.Fatalf("CancelOrder before Listen() failed: %v", err)
	}

	// 2. Listen() 前の SendOrder（残存建玉の強制決済相当）がブロックせず完了すること
	exitOrd := order.NewOrder(
		order.GenerateLocalID(),
		"7203",
		order.ACTION_SELL,
		0,
		100,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			Exchange:        order.EXCHANGE_TOSHO,
			SecurityType:    order.SECURITY_TYPE_STOCK,
			MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
			AccountType:     order.ACCOUNT_SPECIAL,
			ClosePositions:  []order.ClosePosition{{HoldID: "E_STALE_1", Qty: 100}},
		}),
		order.WithReason("FORCE_EXIT"),
	)
	sendCtx, sendTimeout := context.WithTimeout(context.Background(), 2*time.Second)
	defer sendTimeout()
	sent, err := gateway.SendOrder(sendCtx, order.SendOrderInput{Order: exitOrd})
	if err != nil {
		t.Fatalf("SendOrder before Listen() failed: %v", err)
	}
	if sent.ID != "test-order-id" {
		t.Errorf("expected sent order ID 'test-order-id', got %q", sent.ID)
	}

	// 3. その後 Listen(ctx) を呼び出してキャンセルした場合、Close() を呼ぶ前に AfterFunc 連動で dispatcher が停止すること
	listenCtx, listenCancel := context.WithCancel(context.Background())
	if _, err := gateway.Listen(listenCtx); err != nil {
		t.Fatalf("Listen() after startup cleanup failed: %v", err)
	}
	listenCancel()

	deadline := time.Now().Add(1 * time.Second)
	for !gateway.dispatcher.IsStopped() {
		if time.Now().After(deadline) {
			t.Fatal("expected dispatcher to stop via Listen(ctx) AfterFunc before Close()")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 4. 停止後の SendOrder はデッドロックせず ErrDispatcherStopped を返すこと
	postStopCtx, postStopCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer postStopCancel()
	if _, err := gateway.SendOrder(postStopCtx, order.SendOrderInput{Order: exitOrd}); !errors.Is(err, ErrDispatcherStopped) {
		t.Fatalf("expected ErrDispatcherStopped after stop, got %v", err)
	}

	gateway.Close()
}

func TestMarketGateway_CheckAndFireIFD_PrunesCompletedTrackingMaps(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient
	gateway.ifdChildRetainTTL = 20 * time.Millisecond

	parentOrd := order.NewOrder("parent-done", "7203", order.ACTION_BUY, 2000, 100)
	parentOrd.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	parentOrd.AddExecution(order.Execution{ID: "exec-done-1", Price: 2000, Qty: 100})

	childOrd := order.NewOrder("child-done", "7203", order.ACTION_SELL, 2050, 100)
	childOrd.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)

	gateway.ifdMu.Lock()
	gateway.ifdTracker["parent-done"] = order.NewOrder("tpl", "7203", order.ACTION_SELL, 2050, 100)
	gateway.firedExecutions["exec-done-1"] = true
	gateway.failedExecAttempts["exec-done-1"] = 1
	gateway.childToParent["child-done"] = "parent-done"
	gateway.childClosePositions["child-done"] = []order.ClosePosition{{HoldID: "exec-done-1", Qty: 100}}
	gateway.ifdMu.Unlock()

	report := order.Orders{Orders: []order.Order{*parentOrd, *childOrd}}

	// 1回目: 親完了により ifdTracker / firedExecutions / failedExecAttempts は即解放される。
	// 子注文メタ情報は配信猶予期間（TTL）内のためまだ残る。
	gateway.checkAndFireIFD(context.Background(), report)

	gateway.ifdMu.Lock()
	if _, ok := gateway.ifdTracker["parent-done"]; ok {
		t.Error("expected parent-done to be removed from ifdTracker")
	}
	if _, ok := gateway.firedExecutions["exec-done-1"]; ok {
		t.Error("expected exec-done-1 to be pruned from firedExecutions")
	}
	if _, ok := gateway.failedExecAttempts["exec-done-1"]; ok {
		t.Error("expected exec-done-1 to be pruned from failedExecAttempts")
	}
	if _, ok := gateway.childToParent["child-done"]; !ok {
		t.Error("expected child-done to remain in childToParent during retain TTL")
	}
	gateway.ifdMu.Unlock()

	// 2回目: TTL 経過後に /orders レスポンスから子注文が消えていても childToParent / childClosePositions / completedChildSeen が解放されること
	time.Sleep(30 * time.Millisecond)
	gateway.checkAndFireIFD(context.Background(), order.Orders{})

	gateway.ifdMu.Lock()
	defer gateway.ifdMu.Unlock()
	if len(gateway.childToParent) != 0 || len(gateway.childClosePositions) != 0 || len(gateway.completedChildSeen) != 0 {
		t.Fatalf("expected completed child maps to be pruned even when absent from report, got childToParent=%v childClosePositions=%v seen=%v",
			gateway.childToParent, gateway.childClosePositions, gateway.completedChildSeen)
	}
}

func TestIsActiveTSEMarketHours(t *testing.T) {
	tests := []struct {
		name string
		t    time.Time
		want bool
	}{
		{"PreOpen_0859", time.Date(2026, 12, 29, 8, 59, 59, 0, kabuJSTLocation), false},
		{"MorningStart_0900", time.Date(2026, 12, 29, 9, 0, 0, 0, kabuJSTLocation), true},
		{"MorningMid_1030", time.Date(2026, 12, 29, 10, 30, 0, 0, kabuJSTLocation), true},
		{"MorningEnd_1128", time.Date(2026, 12, 29, 11, 28, 59, 0, kabuJSTLocation), true},
		{"LunchBuffer_1129", time.Date(2026, 12, 29, 11, 29, 0, 0, kabuJSTLocation), false},
		{"Lunch_1200", time.Date(2026, 12, 29, 12, 0, 0, 0, kabuJSTLocation), false},
		{"LunchEnd_1229", time.Date(2026, 12, 29, 12, 29, 59, 0, kabuJSTLocation), false},
		{"AfternoonStart_1230", time.Date(2026, 12, 29, 12, 30, 0, 0, kabuJSTLocation), true},
		{"AfternoonEnd_1523", time.Date(2026, 12, 29, 15, 23, 59, 0, kabuJSTLocation), true},
		{"ClosingAuction_1524", time.Date(2026, 12, 29, 15, 24, 0, 0, kabuJSTLocation), false},
		{"AfterHours_1530", time.Date(2026, 12, 29, 15, 30, 0, 0, kabuJSTLocation), false},
		{"Saturday_1000", time.Date(2026, 12, 26, 10, 0, 0, 0, kabuJSTLocation), false},
		{"Sunday_1000", time.Date(2026, 12, 27, 10, 0, 0, 0, kabuJSTLocation), false},
		{"YearEndHoliday_1231", time.Date(2026, 12, 31, 10, 0, 0, 0, kabuJSTLocation), false},
		{"NewYearHoliday_0101", time.Date(2027, 1, 1, 10, 0, 0, 0, kabuJSTLocation), false},
		{"NewYearHoliday_0103", time.Date(2027, 1, 3, 10, 0, 0, 0, kabuJSTLocation), false},
		{"DaiHakkai_0104", time.Date(2027, 1, 4, 10, 0, 0, 0, kabuJSTLocation), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isActiveTSEMarketHours(tc.t); got != tc.want {
				t.Errorf("isActiveTSEMarketHours(%v) = %v, want %v", tc.t, got, tc.want)
			}
		})
	}
}

func TestMarketGateway_ZeroTickWatchdog_ReconnectsOnSilentStall(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var connectCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		n := connectCount.Add(1)
		if n >= 2 {
			// 2回目以降の再接続では正常にTickを配信する
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"Symbol":"9984","CurrentPrice":10500.0,"CurrentPriceTime":"2026-12-29T09:10:05+09:00"}`))
		}
		// 1回目はサイレント無音のまま接続を維持し、クライアントからの切断を待つ
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	var registerCalls atomic.Int32
	var unregisterAllCalls atomic.Int32
	mockClient := &MockKabuClient{
		RegisterSymbolFunc: func(req api.RegisterSymbolRequest) (*api.RegisterSymbolResponse, error) {
			registerCalls.Add(1)
			return nil, nil
		},
		UnregisterAllFunc: func() (*api.UnregisterSymbolAllResponse, error) {
			unregisterAllCalls.Add(1)
			return nil, nil
		},
	}

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1) + "/websocket"
	wsClient := api.NewWSClient(wsURL)
	gateway := NewMarketGateway(nil, wsClient)
	gateway.client = mockClient
	gateway.zeroTickTimeout = 80 * time.Millisecond
	gateway.zeroTickCheckPeriod = 15 * time.Millisecond
	gateway.reconnectBackoff = 10 * time.Millisecond

	startWall := time.Now()
	baseMarketTime := time.Date(2026, 12, 29, 9, 10, 0, 0, kabuJSTLocation)
	gateway.nowFunc = func() time.Time {
		return baseMarketTime.Add(time.Since(startWall))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := gateway.RegisterSymbols(ctx, []market.ResisterSymbolRequest{
		{Symbol: "9984", Exchange: order.EXCHANGE_TOSHO},
	}); err != nil {
		t.Fatalf("RegisterSymbols failed: %v", err)
	}

	gateway.startWebSocketLoop(ctx, nil)

	// 無音検知後に再接続され、2回目の接続で配信されたTickを受信できること
	select {
	case tk := <-gateway.tickChannels["9984"]:
		if tk.Symbol != "9984" || tk.Price != 10500.0 {
			t.Fatalf("unexpected tick after watchdog reconnect: %+v", tk)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for tick after watchdog reconnect (connects=%d, unreg=%d, reg=%d)",
			connectCount.Load(), unregisterAllCalls.Load(), registerCalls.Load())
	}

	if connectCount.Load() < 2 {
		t.Errorf("expected at least 2 WS connections, got %d", connectCount.Load())
	}
	if unregisterAllCalls.Load() < 1 {
		t.Errorf("expected UnregisterSymbolAll to be called on reconnect, got %d", unregisterAllCalls.Load())
	}
	if registerCalls.Load() < 2 {
		t.Errorf("expected RegisterSymbol to be called again on reconnect (>=2), got %d", registerCalls.Load())
	}
}

func TestMarketGateway_ZeroTickWatchdog_DoesNotTriggerOutsideMarketHours(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var connectCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		connectCount.Add(1)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	mockClient := &MockKabuClient{}
	wsURL := strings.Replace(server.URL, "http://", "ws://", 1) + "/websocket"
	wsClient := api.NewWSClient(wsURL)
	gateway := NewMarketGateway(nil, wsClient)
	gateway.client = mockClient
	gateway.zeroTickTimeout = 40 * time.Millisecond
	gateway.zeroTickCheckPeriod = 10 * time.Millisecond
	gateway.reconnectBackoff = 10 * time.Millisecond

	startWall := time.Now()
	lunchTime := time.Date(2026, 12, 29, 12, 0, 0, 0, kabuJSTLocation)
	gateway.nowFunc = func() time.Time {
		return lunchTime.Add(time.Since(startWall))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := gateway.RegisterSymbols(ctx, []market.ResisterSymbolRequest{
		{Symbol: "9984", Exchange: order.EXCHANGE_TOSHO},
	}); err != nil {
		t.Fatalf("RegisterSymbols failed: %v", err)
	}

	gateway.startWebSocketLoop(ctx, nil)

	// 昼休み中は zeroTickTimeout を超えても再接続が発火しないこと
	time.Sleep(180 * time.Millisecond)
	if got := connectCount.Load(); got != 1 {
		t.Errorf("expected exactly 1 WS connection outside market hours, got %d", got)
	}
}

func TestMarketGateway_ZeroTickWatchdog_ReconnectsAfterReceivingTick(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var connectCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		n := connectCount.Add(1)
		if n == 1 {
			// 初回接続時に1件だけTickを送り、その後無音化する
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"Symbol":"9984","CurrentPrice":10000.0,"CurrentPriceTime":"2026-12-29T09:10:01+09:00"}`))
		} else {
			// 再接続後に復旧Tickを配信する
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"Symbol":"9984","CurrentPrice":10100.0,"CurrentPriceTime":"2026-12-29T09:12:00+09:00"}`))
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	mockClient := &MockKabuClient{}
	wsURL := strings.Replace(server.URL, "http://", "ws://", 1) + "/websocket"
	wsClient := api.NewWSClient(wsURL)
	gateway := NewMarketGateway(nil, wsClient)
	gateway.client = mockClient
	gateway.zeroTickTimeout = 80 * time.Millisecond
	gateway.zeroTickCheckPeriod = 15 * time.Millisecond
	gateway.reconnectBackoff = 10 * time.Millisecond
	gateway.boardSyncInterval = 1 * time.Millisecond

	startWall := time.Now()
	baseMarketTime := time.Date(2026, 12, 29, 9, 10, 0, 0, kabuJSTLocation)
	gateway.nowFunc = func() time.Time {
		return baseMarketTime.Add(time.Since(startWall))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := gateway.RegisterSymbols(ctx, []market.ResisterSymbolRequest{
		{Symbol: "9984", Exchange: order.EXCHANGE_TOSHO},
	}); err != nil {
		t.Fatalf("RegisterSymbols failed: %v", err)
	}

	gateway.startWebSocketLoop(ctx, nil)

	// 1件目のTickを受信
	select {
	case tk := <-gateway.tickChannels["9984"]:
		if tk.Price != 10000.0 {
			t.Fatalf("expected initial tick price 10000.0, got %f", tk.Price)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timeout waiting for initial tick")
	}

	// 無音化後にWatchdogが発火して再接続し、2件目のTickを受信できること
	select {
	case tk := <-gateway.tickChannels["9984"]:
		if tk.Price != 10100.0 {
			t.Fatalf("expected recovered tick price 10100.0, got %f", tk.Price)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for recovered tick after mid-session stall (connects=%d)", connectCount.Load())
	}

	if connectCount.Load() < 2 {
		t.Errorf("expected at least 2 WS connections, got %d", connectCount.Load())
	}
}

func TestMarketGateway_ZeroTickWatchdog_GracePeriodAfterSlowReconnect(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var connectCount atomic.Int32
	secondConnected := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		n := connectCount.Add(1)
		if n == 1 {
			// 初回はすぐ切断して再接続フローへ誘導する
			return
		}
		if n == 2 {
			select {
			case secondConnected <- struct{}{}:
			default:
			}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	// 再接続時の RegisterSymbol が silentTimeout(120ms) より長く(160ms)かかる状況を模擬
	var regAttempt atomic.Int32
	mockClient := &MockKabuClient{
		RegisterSymbolFunc: func(req api.RegisterSymbolRequest) (*api.RegisterSymbolResponse, error) {
			if regAttempt.Add(1) >= 2 {
				time.Sleep(160 * time.Millisecond)
			}
			return nil, nil
		},
	}

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1) + "/websocket"
	wsClient := api.NewWSClient(wsURL)
	gateway := NewMarketGateway(nil, wsClient)
	gateway.client = mockClient
	gateway.zeroTickTimeout = 120 * time.Millisecond
	gateway.zeroTickCheckPeriod = 15 * time.Millisecond
	gateway.reconnectBackoff = 10 * time.Millisecond
	gateway.boardSyncInterval = 1 * time.Millisecond

	startWall := time.Now()
	baseMarketTime := time.Date(2026, 12, 29, 9, 10, 0, 0, kabuJSTLocation)
	gateway.nowFunc = func() time.Time {
		return baseMarketTime.Add(time.Since(startWall))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := gateway.RegisterSymbols(ctx, []market.ResisterSymbolRequest{
		{Symbol: "9984", Exchange: order.EXCHANGE_TOSHO},
	}); err != nil {
		t.Fatalf("RegisterSymbols failed: %v", err)
	}

	gateway.startWebSocketLoop(ctx, nil)

	select {
	case <-secondConnected:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for second WS connection")
	}

	// 再接続完了直後（60ms < 120ms）は即切断されず2回目の接続を維持していること
	time.Sleep(60 * time.Millisecond)
	if got := connectCount.Load(); got != 2 {
		t.Errorf("expected newly reconnected WS session to keep full grace period (connects=2), got %d", got)
	}
}

func TestMarketGateway_UnregisterSymbolAll_ClearsRegisteredSymbols(t *testing.T) {
	mockClient := &MockKabuClient{}
	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	ctx := context.Background()
	if err := gateway.RegisterSymbols(ctx, []market.ResisterSymbolRequest{
		{Symbol: "9984", Exchange: order.EXCHANGE_TOSHO},
	}); err != nil {
		t.Fatalf("RegisterSymbols failed: %v", err)
	}
	if !gateway.hasRegisteredSymbols() {
		t.Fatal("expected hasRegisteredSymbols() == true after RegisterSymbols")
	}

	if err := gateway.UnregisterSymbolAll(ctx); err != nil {
		t.Fatalf("UnregisterSymbolAll failed: %v", err)
	}
	if gateway.hasRegisteredSymbols() {
		t.Fatal("expected hasRegisteredSymbols() == false after UnregisterSymbolAll")
	}
}

func TestMarketGateway_ToBaseKabuExchangeType_MapsSORToTosho(t *testing.T) {
	gw := NewMarketGateway(nil, nil)
	for _, ex := range []order.ExchangeMarket{order.EXCHANGE_TOSHO, order.EXCHANGE_TOSHO_PLUS, order.EXCHANGE_SOR} {
		if got := gw.toBaseKabuExchageType(ex); got != api.EXCHANGE_TYPE_TOSHO {
			t.Errorf("toBaseKabuExchageType(%v) = %v, want EXCHANGE_TYPE_TOSHO (1)", ex, got)
		}
	}
}

func TestMarketGateway_SendOrderRaw_SupportsGeneralAndCorporateAccounts(t *testing.T) {
	mockClient := &MockKabuClient{}
	gw := &MarketGateway{client: mockClient}

	cases := []struct {
		acct order.AccountType
		want int
	}{
		{order.ACCOUNT_GENERAL, 2},
		{order.ACCOUNT_SPECIAL, 4},
		{order.ACCOUNT_CORPORATE, 12},
	}
	for _, tc := range cases {
		ord := order.NewOrder("local-acct", "7203", order.ACTION_SELL, 0, 100,
			order.WithType(order.ORDER_TYPE_MARKET),
			order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
			order.WithRequest(&order.OrderRequest{
				Exchange:        order.EXCHANGE_TOSHO,
				SecurityType:    order.SECURITY_TYPE_STOCK,
				MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
				AccountType:     tc.acct,
				ClosePositions:  []order.ClosePosition{{HoldID: "H1", Qty: 100}},
			}),
		)
		if _, err := gw.SendOrderRaw(context.Background(), order.SendOrderInput{Order: ord}); err != nil {
			t.Fatalf("SendOrderRaw failed for AccountType=%v: %v", tc.acct, err)
		}
		if mockClient.LastSendRequest.AccountType != tc.want {
			t.Errorf("AccountType=%v -> sent %d, want %d", tc.acct, mockClient.LastSendRequest.AccountType, tc.want)
		}
	}
}

