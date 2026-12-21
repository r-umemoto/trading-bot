package usecase_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper/strategy"
	"github.com/r-umemoto/trading-bot/pkg/domain/symbol"
	"github.com/r-umemoto/trading-bot/pkg/infra/backtest"
	"github.com/r-umemoto/trading-bot/pkg/infra/kabu"
	"github.com/r-umemoto/trading-bot/pkg/infra/kabu/api"
	"github.com/r-umemoto/trading-bot/pkg/usecase"
)

func TestUseCaseHandler_Lifecycle(t *testing.T) {
	// 1. Setup mock gateway
	gateway := backtest.NewSyncBacktestGateway(backtest.ExecutionModelTouch, 0)

	// 2. Setup sniper and operation
	detail := symbol.Symbol{Code: "7203"}
	strategyA := sniper.NewInstructionStrategy()
	policy := &strategy.NoopPolicy{}
	s := sniper.NewSniper("test_sniper_7203", detail, strategyA, policy, order.EXCHANGE_TOSHO, nil)
	nest := sniper.NewSniperNest("7203", detail, []*sniper.Sniper{s}, nil)
	op := sniper.NewDefaultOperation("Op_7203", nest)

	operations := []sniper.Operation{op}

	// 3. Create usecases
	watchTargets := []symbol.WatchTarget{
		{
			Detail:       detail,
			Exchange:     order.EXCHANGE_TOSHO,
			StrategyName: "test_strategy",
		},
	}
	systemUC := usecase.NewSystemUseCase(watchTargets, operations, gateway)
	tradeUC := usecase.NewTradeUseCase(operations, gateway, nil)

	// 4. Create handler
	handler := usecase.NewUseCaseHandler(systemUC, tradeUC)
	if handler == nil {
		t.Fatal("expected NewUseCaseHandler to return a non-nil handler")
	}

	ctx := context.Background()

	// 5. Test Start
	err := handler.Start(ctx)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// 6. Test PrintReport
	handler.PrintReport(false)
	handler.PrintReport(true)

	// 6.5. Test ForceExit (trading stops while system stays alive)
	err = handler.ForceExit(ctx)
	if err != nil {
		t.Fatalf("ForceExit failed: %v", err)
	}

	// 7. Test Shutdown
	err = handler.Shutdown(ctx)
	if err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
}

// TestUseCaseHandler_Start_KabuStartupCleanupDoesNotDeadlock は、
// UseCaseHandler.Start の実経路 (Initialize -> CleanupOnStartup -> Listen) で
// 残存注文のキャンセルと残存建玉の強制決済が kabu.MarketGateway 上でデッドロックせず完了することを検証します (Issue #155)。
func TestUseCaseHandler_Start_KabuStartupCleanupDoesNotDeadlock(t *testing.T) {
	var (
		mu             sync.Mutex
		canceledOrders []string
		sentOrders     int
		posCleared     bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/orders":
			_ = json.NewEncoder(w).Encode([]api.Order{
				{ID: "stale-ord-1", Symbol: "7203", Side: api.SIDE_BUY, State: api.STATE_PROCESSED, OrderQty: 100},
			})
		case "/cancelorder":
			var req api.CancelRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			canceledOrders = append(canceledOrders, req.OrderID)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(api.CancelResponse{Result: 0, OrderID: req.OrderID})
		case "/positions":
			mu.Lock()
			cleared := posCleared
			mu.Unlock()
			if cleared {
				_ = json.NewEncoder(w).Encode([]api.Position{})
			} else {
				_ = json.NewEncoder(w).Encode([]api.Position{
					{
						ExecutionID:     "E_STALE_POS",
						Symbol:          "7203",
						Exchange:        api.EXCHANGE_TYPE_TOSHO,
						Side:            string(api.SIDE_BUY),
						MarginTradeType: 3,
						AccountType:     4,
						LeavesQty:       100,
						HoldQty:         0,
						Price:           2500,
					},
				})
			}
		case "/sendorder":
			mu.Lock()
			sentOrders++
			posCleared = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(api.OrderResponse{Result: 0, OrderId: "force-exit-1"})
		case "/register":
			_ = json.NewEncoder(w).Encode(api.RegisterSymbolResponse{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := api.NewKabuClient(api.Config{APIURL: srv.URL, Password: "test"})
	gateway := kabu.NewMarketGateway(client, api.NewWSClient("ws://127.0.0.1:1/unused"))
	gateway.SetDataDir(t.TempDir())
	defer gateway.Close()

	detail := symbol.Symbol{Code: "7203"}
	s := sniper.NewSniper("test_sniper_7203", detail, sniper.NewInstructionStrategy(), &strategy.NoopPolicy{}, order.EXCHANGE_TOSHO, nil)
	nest := sniper.NewSniperNest("7203", detail, []*sniper.Sniper{s}, nil)
	op := sniper.NewDefaultOperation("Op_7203", nest)

	watchTargets := []symbol.WatchTarget{
		{Detail: detail, Exchange: order.EXCHANGE_TOSHO, StrategyName: "test_strategy"},
	}
	systemUC := usecase.NewSystemUseCase(watchTargets, []sniper.Operation{op}, gateway)
	tradeUC := usecase.NewTradeUseCase([]sniper.Operation{op}, gateway, nil)
	handler := usecase.NewUseCaseHandler(systemUC, tradeUC)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := handler.Start(ctx); err != nil {
		t.Fatalf("UseCaseHandler.Start failed: %v", err)
	}
	cancel()

	mu.Lock()
	defer mu.Unlock()
	if len(canceledOrders) != 1 || canceledOrders[0] != "stale-ord-1" {
		t.Errorf("expected stale-ord-1 to be canceled, got %v", canceledOrders)
	}
	if sentOrders != 1 {
		t.Errorf("expected 1 force-exit order during startup cleanup, got %d", sentOrders)
	}
}
