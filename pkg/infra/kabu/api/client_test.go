package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/infra/kabu/api"
)

func TestKabuClient_REST_All(t *testing.T) {
	// Setup mock API server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// 1. Check common headers
		if r.URL.Path != "/token" {
			if key := r.Header.Get("X-API-KEY"); key != "dummy-token" {
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"Code":    401,
					"Message": "Unauthorized: missing or invalid token",
				})
				return
			}
		}

		switch r.Method {
		case "POST":
			switch r.URL.Path {
			case "/token":
				var req api.TokenRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.APIPassword == "wrong-pass" {
					w.WriteHeader(http.StatusBadRequest)
					json.NewEncoder(w).Encode(api.TokenResponse{
						ResultCode: -1,
					})
					return
				}
				json.NewEncoder(w).Encode(api.TokenResponse{
					ResultCode: 0,
					Token:      "dummy-token",
				})

			case "/sendorder":
				var req api.OrderRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.Symbol == "invalid" {
					w.WriteHeader(http.StatusBadRequest)
					json.NewEncoder(w).Encode(map[string]interface{}{
						"Code":    8,
						"Message": "Invalid symbol code",
					})
					return
				}
				json.NewEncoder(w).Encode(api.OrderResponse{
					Result:  0,
					OrderId: "order-id-1234",
				})

			default:
				w.WriteHeader(http.StatusNotFound)
			}

		case "PUT":
			switch r.URL.Path {
			case "/cancelorder":
				var req api.CancelRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				json.NewEncoder(w).Encode(api.CancelResponse{
					Result:  0,
					OrderID: req.OrderID,
				})

			case "/register":
				var req api.RegisterSymbolRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				items := []api.RegistListItem{}
				for _, s := range req.Symbols {
					items = append(items, api.RegistListItem{Symbol: s.Symbol, Exchange: s.Exchange})
				}
				json.NewEncoder(w).Encode(api.RegisterSymbolResponse{
					RegistList: items,
				})

			case "/unregister/all":
				json.NewEncoder(w).Encode(api.UnregisterSymbolAllResponse{
					RegistList: []api.RegistListItem{},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}

		case "GET":
			if r.URL.Path == "/orders" {
				json.NewEncoder(w).Encode([]api.Order{
					{ID: "order-1", Symbol: "7203", OrderQty: 100},
				})
			} else if r.URL.Path == "/positions" {
				prod := r.URL.Query().Get("product")
				if prod != "2" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				json.NewEncoder(w).Encode([]api.Position{
					{ExecutionID: "exec-1", Symbol: "7203", LeavesQty: 100},
				})
			} else if r.URL.Path == "/board/7203@1" {
				json.NewEncoder(w).Encode(api.BoardResponse{
					Symbol:     "7203",
					SymbolName: "Toyota",
				})
			} else if r.URL.Path == "/symbol/7203@1" {
				json.NewEncoder(w).Encode(api.SymbolSuccess{
					Symbol:          "7203",
					SymbolName:      "Toyota",
					PriceRangeGroup: "1",
				})
			} else {
				w.WriteHeader(http.StatusNotFound)
			}

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	// Initialize client
	cfg := api.Config{
		APIURL:    server.URL,
		Password:  "correct-pass",
	}
	client := api.NewKabuClient(cfg)

	// 1. GetToken Success
	err := client.GetToken()
	if err != nil {
		t.Fatalf("GetToken failed: %v", err)
	}
	if client.Token != "dummy-token" {
		t.Errorf("expected Token dummy-token, got %s", client.Token)
	}

	// 2. GetToken Failure
	clientErr := api.NewKabuClient(api.Config{
		APIURL:    server.URL,
		Password:  "wrong-pass",
	})
	err = clientErr.GetToken()
	if err == nil {
		t.Fatal("expected GetToken to fail with incorrect password")
	}

	// 3. GetSymbol
	sym, err := client.GetSymbol("7203", api.EXCHANGE_TYPE_TOSHO)
	if err != nil {
		t.Fatalf("GetSymbol failed: %v", err)
	}
	if sym.SymbolName != "Toyota" {
		t.Errorf("expected Toyota, got %s", sym.SymbolName)
	}

	// 4. RegisterSymbol
	regResp, err := client.RegisterSymbol(api.RegisterSymbolRequest{
		Symbols: []api.RegisterSymbolsItem{
			{Symbol: "7203", Exchange: api.EXCHANGE_TYPE_TOSHO},
		},
	})
	if err != nil {
		t.Fatalf("RegisterSymbol failed: %v", err)
	}
	if len(regResp.RegistList) != 1 || regResp.RegistList[0].Symbol != "7203" {
		t.Errorf("unexpected register response: %+v", regResp)
	}

	// 5. UnregisterSymbolAll
	unregResp, err := client.UnregisterSymbolAll()
	if err != nil {
		t.Fatalf("UnregisterSymbolAll failed: %v", err)
	}
	if len(unregResp.RegistList) != 0 {
		t.Errorf("expected empty register list, got %+v", unregResp.RegistList)
	}

	// 6. GetBoard
	board, err := client.GetBoard("7203")
	if err != nil {
		t.Fatalf("GetBoard failed: %v", err)
	}
	if board.SymbolName != "Toyota" {
		t.Errorf("expected Toyota, got %s", board.SymbolName)
	}

	// 7. SendOrder Success
	ordResp, err := client.SendOrder(api.OrderRequest{Symbol: "7203"})
	if err != nil {
		t.Fatalf("SendOrder failed: %v", err)
	}
	if ordResp.OrderId != "order-id-1234" {
		t.Errorf("expected order-id-1234, got %s", ordResp.OrderId)
	}

	// 8. SendOrder Failure (API Error validation)
	_, err = client.SendOrder(api.OrderRequest{Symbol: "invalid"})
	if err == nil {
		t.Fatal("expected SendOrder to fail for invalid symbol")
	}
	var apiErr *api.KabuAPIError
	if ok := errAs(err, &apiErr); !ok {
		t.Fatalf("expected KabuAPIError, got %T", err)
	}
	if apiErr.Code != 8 {
		t.Errorf("expected error code 8, got %d", apiErr.Code)
	}
	if !apiErr.IsClientError() {
		t.Error("expected Code 8 to be recognized as a client-side error")
	}
	if apiErr.Error() == "" {
		t.Error("expected APIError.Error() to be non-empty")
	}

	// 9. CancelOrder
	canResp, err := client.CancelOrder(api.CancelRequest{OrderID: "order-id-1234"})
	if err != nil {
		t.Fatalf("CancelOrder failed: %v", err)
	}
	if canResp.OrderID != "order-id-1234" {
		t.Errorf("expected order-id-1234, got %s", canResp.OrderID)
	}

	// 10. GetOrders
	orders, err := client.GetOrders()
	if err != nil {
		t.Fatalf("GetOrders failed: %v", err)
	}
	if len(orders) != 1 || orders[0].ID != "order-1" {
		t.Errorf("unexpected orders response: %+v", orders)
	}

	// 11. GetPositions
	positions, err := client.GetPositions(api.ProductMargin)
	if err != nil {
		t.Fatalf("GetPositions failed: %v", err)
	}
	if len(positions) != 1 || positions[0].ExecutionID != "exec-1" {
		t.Errorf("unexpected positions response: %+v", positions)
	}
}

func TestKabuClient_ContextCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	client := api.NewKabuClient(api.Config{APIURL: server.URL})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := client.GetOrdersContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from GetOrdersContext, got %v", err)
	}
	if _, err := client.GetBoardContext(ctx, "7203"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from GetBoardContext, got %v", err)
	}
	if _, err := client.SendOrderContext(ctx, api.OrderRequest{Symbol: "7203"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SendOrderContext, got %v", err)
	}
}

func TestKabuClient_HTTPErrorResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"Code":    4001001,
			"Message": "Bad request error",
		})
	}))
	defer server.Close()

	client := api.NewKabuClient(api.Config{APIURL: server.URL, Password: "pass"})
	client.Token = "dummy-token"

	assertAPIError := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error on HTTP 400, got nil", name)
		}
		var apiErr *api.KabuAPIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("%s: expected *KabuAPIError, got %T (%v)", name, err, err)
		}
		if apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != 4001001 {
			t.Errorf("%s: unexpected apiErr: %+v", name, apiErr)
		}
	}

	_, err := client.GetBoard("7203")
	assertAPIError("GetBoard", err)

	_, err = client.RegisterSymbol(api.RegisterSymbolRequest{
		Symbols: []api.RegisterSymbolsItem{{Symbol: "7203", Exchange: api.EXCHANGE_TYPE_TOSHO}},
	})
	assertAPIError("RegisterSymbol", err)

	_, err = client.UnregisterSymbolAll()
	assertAPIError("UnregisterSymbolAll", err)

	_, err = client.GetSymbol("7203", api.EXCHANGE_TYPE_TOSHO)
	assertAPIError("GetSymbol", err)
}

func TestKabuClient_ConcurrentTokenRefreshAndRequests(t *testing.T) {
	var tokenSeq atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			n := tokenSeq.Add(1)
			_ = json.NewEncoder(w).Encode(api.TokenResponse{
				ResultCode: 0,
				Token:      fmt.Sprintf("token-%d", n),
			})
		case "/board/7203@1":
			_ = json.NewEncoder(w).Encode(api.BoardResponse{Symbol: "7203"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := api.NewKabuClient(api.Config{APIURL: server.URL, Password: "pass"})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			if err := client.GetToken(); err != nil {
				t.Errorf("GetToken failed: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			if _, err := client.GetBoard("7203"); err != nil {
				t.Errorf("GetBoard failed: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

func TestKabuAPIError_IsRejected_TransientStatuses(t *testing.T) {
	cases := []struct {
		name     string
		err      api.KabuAPIError
		wantRej  bool
	}{
		{
			name:    "HTTP 400 business reject",
			err:     api.KabuAPIError{StatusCode: http.StatusBadRequest, Code: 1009001},
			wantRej: true,
		},
		{
			name:    "Code 8 position missing",
			err:     api.KabuAPIError{StatusCode: http.StatusBadRequest, Code: 8},
			wantRej: true,
		},
		{
			name:    "HTTP 429 rate limit is transient",
			err:     api.KabuAPIError{StatusCode: http.StatusTooManyRequests, Code: 429},
			wantRej: false,
		},
		{
			name:    "HTTP 401 unauthorized is transient",
			err:     api.KabuAPIError{StatusCode: http.StatusUnauthorized, Code: 401},
			wantRej: false,
		},
		{
			name:    "HTTP 500 server error is transient",
			err:     api.KabuAPIError{StatusCode: http.StatusInternalServerError},
			wantRej: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.IsRejected(); got != tc.wantRej {
				t.Errorf("IsRejected() = %v, want %v (err=%+v)", got, tc.wantRej, tc.err)
			}
		})
	}
}

// Helper function to check error type
func errAs(err error, target interface{}) bool {
	type wrapper interface {
		Unwrap() error
	}
	for err != nil {
		if val, ok := err.(interface{ As(interface{}) bool }); ok && val.As(target) {
			return true
		}
		// Directly check type assertion
		if pTarget, ok := target.(**api.KabuAPIError); ok {
			if actual, ok := err.(*api.KabuAPIError); ok {
				*pTarget = actual
				return true
			}
		}
		// Unwrap
		if wrap, ok := err.(wrapper); ok {
			err = wrap.Unwrap()
		} else {
			break
		}
	}
	return false
}

func TestKabuClient_AutoRefreshTokenOn401(t *testing.T) {
	var tokenCalls atomic.Int32
	var receivedSymbol atomic.Value

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(api.TokenResponse{
				ResultCode: 0,
				Token:      "fresh-token",
			})
			return
		}
		if r.Header.Get("X-API-KEY") != "fresh-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"Code":    4001009,
				"Message": "Unauthorized",
			})
			return
		}
		switch r.URL.Path {
		case "/orders":
			_ = json.NewEncoder(w).Encode([]api.Order{{ID: "ord-after-refresh", Symbol: "7203"}})
		case "/sendorder":
			var req api.OrderRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			receivedSymbol.Store(req.Symbol)
			_ = json.NewEncoder(w).Encode(api.OrderResponse{Result: 0, OrderId: "ord-post-refresh"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := api.NewKabuClient(api.Config{APIURL: server.URL, Password: "secret"})
	client.Token = "expired-token"

	// 1. POST (ボディあり) で 401 -> トークン自動再取得してボディ含めリトライ成功すること
	resp, err := client.SendOrder(api.OrderRequest{Symbol: "7203", Qty: 100})
	if err != nil {
		t.Fatalf("expected SendOrder to succeed after 401 auto-refresh, got: %v", err)
	}
	if resp.OrderId != "ord-post-refresh" {
		t.Errorf("expected OrderId 'ord-post-refresh', got %q", resp.OrderId)
	}
	if got, _ := receivedSymbol.Load().(string); got != "7203" {
		t.Errorf("expected retried POST body symbol '7203', got %q", got)
	}
	if tokenCalls.Load() != 1 {
		t.Errorf("expected exactly 1 /token call, got %d", tokenCalls.Load())
	}

	// 2. 更新済みトークンで後続の GET もそのまま成功すること
	ords, err := client.GetOrders()
	if err != nil {
		t.Fatalf("expected GetOrders to succeed with refreshed token, got: %v", err)
	}
	if len(ords) != 1 || ords[0].ID != "ord-after-refresh" {
		t.Errorf("unexpected orders: %+v", ords)
	}
}

func TestKabuClient_AutoRefreshTokenOn401_SingleFlightAndCooldown(t *testing.T) {
	var tokenCalls atomic.Int32
	var rejectAll atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			time.Sleep(20 * time.Millisecond)
			n := tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(api.TokenResponse{
				ResultCode: 0,
				Token:      fmt.Sprintf("new-token-%d", n),
			})
			return
		}
		if rejectAll.Load() || r.Header.Get("X-API-KEY") == "stale-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"Code": 4001009, "Message": "Unauthorized"})
			return
		}
		_ = json.NewEncoder(w).Encode([]api.Order{})
	}))
	defer server.Close()

	client := api.NewKabuClient(api.Config{APIURL: server.URL, Password: "secret"})
	client.TokenRefreshCooldown = 500 * time.Millisecond
	client.Token = "stale-token"

	// 複数ゴルーチンが同時に 401 を受けても /token は 1 回だけ呼ばれること
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.GetOrders(); err != nil {
				t.Errorf("GetOrders failed under concurrent 401 refresh: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected single-flight /token call count 1, got %d", got)
	}

	// クールダウン期間内に再び 401 が返っても /token を連打しないこと
	rejectAll.Store(true)
	_, err := client.GetOrders()
	if err == nil {
		t.Fatal("expected 401 error during cooldown")
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected /token not to be called again during cooldown, got %d", got)
	}
}
