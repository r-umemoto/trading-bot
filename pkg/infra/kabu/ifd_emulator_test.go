package kabu

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/infra/kabu/api"
)

// C-3 (後半): SendOrder の呼び出し元 ctx がタイムアウトしても、SendOrderRaw が取引所で受付成功していれば
// IFDEmulator に親注文が確実に登録され、親約定時に決済子注文が自動発火することを検証する。
func TestIFDEmulator_RegisteredOnSendOrderRaw_SurvivesCallerContextTimeout(t *testing.T) {
	var sentReqs []api.OrderRequest
	var mu sync.Mutex

	mockClient := &MockKabuClient{
		SendOrderFunc: func(req api.OrderRequest) (*api.OrderResponse, error) {
			mu.Lock()
			idx := len(sentReqs)
			sentReqs = append(sentReqs, req)
			mu.Unlock()
			if idx == 0 {
				// 親注文は受付に 60ms かかり、呼び出し元の 20ms ctx タイムアウト後に成功する
				time.Sleep(60 * time.Millisecond)
				return &api.OrderResponse{OrderId: "parent-accepted-after-timeout"}, nil
			}
			return &api.OrderResponse{OrderId: "child-exit-order-1"}, nil
		},
	}

	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	gateway.dispatcher.Start(bgCtx)

	req := &order.OrderRequest{
		Exchange:        order.EXCHANGE_TOSHO,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
		AccountType:     order.ACCOUNT_SPECIAL,
	}
	parent := order.NewOrder("local-parent-c3", "7203", order.ACTION_BUY, 2000, 100,
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_ENTRY),
		order.WithRequest(req),
	)
	parent.IfDone = order.NewOrder("local-child-c3", "7203", order.ACTION_SELL, 2050, 100,
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(req),
	)

	callerCtx, callerCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer callerCancel()

	_, err := gateway.SendOrder(callerCtx, order.SendOrderInput{Order: parent, SniperID: "sniper-c3"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected caller context DeadlineExceeded, got %v", err)
	}

	// SendOrderRaw の完了を待つ
	time.Sleep(90 * time.Millisecond)

	// 親注文が約定したレポートを投入すると、IFDEmulator が登録済みの子注文を発火すること
	filledParent := order.NewOrder("parent-accepted-after-timeout", "7203", order.ACTION_BUY, 2000, 100)
	filledParent.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	filledParent.AddExecution(order.Execution{ID: "exec-c3-1", Price: 2000, Qty: 100})

	gateway.checkAndFireIFD(bgCtx, order.Orders{Orders: []order.Order{*filledParent}})

	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		mu.Lock()
		n := len(sentReqs)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected IFD child exit order to fire even after caller ctx timeout, sentReqs=%d", n)
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	childReq := sentReqs[1]
	mu.Unlock()
	if childReq.CashMargin != int(order.CASH_MARGIN_MARGIN_EXIT) || len(childReq.ClosePositions) != 1 || childReq.ClosePositions[0].HoldID != "exec-c3-1" {
		t.Fatalf("unexpected child exit request: %+v", childReq)
	}
}

// C-3 (前半): ディスパッチャキュー待機中に呼び出し元 ctx がキャンセルされた場合、
// キューからジョブが取り消され取引所へ孤児注文が送信されないことを検証する。
func TestMarketGateway_SendOrder_ContextCancelPurgesPendingDispatcherJob(t *testing.T) {
	var sendCalls atomic.Int32
	mockClient := &MockKabuClient{
		SendOrderFunc: func(req api.OrderRequest) (*api.OrderResponse, error) {
			n := sendCalls.Add(1)
			return &api.OrderResponse{OrderId: "ord-" + req.Symbol + "-" + string(rune('0'+n))}, nil
		},
	}

	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	gateway.dispatcher.Start(bgCtx)

	req := &order.OrderRequest{
		Exchange:        order.EXCHANGE_TOSHO,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
		AccountType:     order.ACCOUNT_SPECIAL,
	}

	// 1件目を即時ディスパッチさせて 100ms のレート制限ペーシングを発動させる
	ord1 := order.NewOrder("local-first", "7203", order.ACTION_BUY, 2000, 100, order.WithRequest(req))
	if _, err := gateway.SendOrder(bgCtx, order.SendOrderInput{Order: ord1, SniperID: "s1"}); err != nil {
		t.Fatalf("first SendOrder failed: %v", err)
	}

	// 2件目はペーシング待機中（15ms）に ctx タイムアウトさせる
	ord2 := order.NewOrder("local-queued-cancel", "9984", order.ACTION_BUY, 5000, 100, order.WithRequest(req))
	shortCtx, shortCancel := context.WithTimeout(bgCtx, 15*time.Millisecond)
	defer shortCancel()

	_, err := gateway.SendOrder(shortCtx, order.SendOrderInput{Order: ord2, SniperID: "s2"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on queued order, got %v", err)
	}

	// ペーシング間隔（100ms）経過後も2件目が送信されていないこと
	time.Sleep(150 * time.Millisecond)
	if got := sendCalls.Load(); got != 1 {
		t.Fatalf("expected canceled pending order NOT to be sent after pacing window, sendCalls=%d", got)
	}
}

// H-3: IFDEmulator で template.Request が nil でもパニックせず、かつ5回以上の連続一時エラーでも
// retryTTL 内であれば永久放棄せずリトライ成功することを検証する。
func TestIFDEmulator_NilChildRequestAndTimeBasedRetryTTL(t *testing.T) {
	var attempts atomic.Int32
	mockClient := &MockKabuClient{
		SendOrderFunc: func(req api.OrderRequest) (*api.OrderResponse, error) {
			n := attempts.Add(1)
			if n <= 6 {
				// 旧実装 (maxIFDRetryAttempts=5) なら5回目で永久破棄されていた回数
				return nil, errors.New("temporary 429 rate limit")
			}
			return &api.OrderResponse{OrderId: "ifd-child-after-6-failures"}, nil
		},
	}

	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient
	gateway.dispatcher.minInterval = 1 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateway.dispatcher.Start(ctx)

	// Request が nil の子注文テンプレート
	childNilReq := order.NewOrder("local-nil-req-child", "7203", order.ACTION_SELL, 2050, 100)
	childNilReq.Request = nil
	gateway.ifd.RegisterParent("parent-nil-req", childNilReq)

	parentOrd := order.NewOrder("parent-nil-req", "7203", order.ACTION_BUY, 2000, 100,
		order.WithRequest(&order.OrderRequest{
			Exchange:        order.EXCHANGE_SOR,
			SecurityType:    order.SECURITY_TYPE_STOCK,
			MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
			AccountType:     order.ACCOUNT_SPECIAL,
		}),
	)
	parentOrd.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	parentOrd.AddExecution(order.Execution{ID: "exec-retry-7", Price: 2000, Qty: 100})
	report := order.Orders{Orders: []order.Order{*parentOrd}}

	for i := 0; i < 7; i++ {
		gateway.checkAndFireIFD(ctx, report)
		time.Sleep(20 * time.Millisecond)
	}

	if got := attempts.Load(); got != 7 {
		t.Fatalf("expected 7 attempts (6 failures + 1 success without premature abandonment), got %d", got)
	}
	gateway.ifd.mu.Lock()
	gotParent := gateway.ifd.childToParent["ifd-child-after-6-failures"]
	gateway.ifd.mu.Unlock()
	if gotParent != "parent-nil-req" {
		t.Fatalf("expected child order to succeed on 7th attempt and map to parent-nil-req, got %q", gotParent)
	}
}

// H-3: IFDEmulator の発注ジョブキーがドメイン返済注文と同一の "exit_hold_<HoldID>" に統一され、
// 同一建玉に対する二重返済が OrderDispatcher で重複排除されることを検証する。
func TestIFDEmulator_UnifiedExitHoldJobKey_DeduplicatesWithDomainExit(t *testing.T) {
	var sentCount atomic.Int32
	mockClient := &MockKabuClient{
		SendOrderFunc: func(req api.OrderRequest) (*api.OrderResponse, error) {
			sentCount.Add(1)
			time.Sleep(80 * time.Millisecond)
			return &api.OrderResponse{OrderId: "exit-once"}, nil
		},
	}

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
	gateway.ifd.RegisterParent("parent-dedupe", order.NewOrder("child-tpl", "7203", order.ACTION_SELL, 2050, 100, order.WithRequest(req)))

	parentOrd := order.NewOrder("parent-dedupe", "7203", order.ACTION_BUY, 2000, 100, order.WithRequest(req))
	parentOrd.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	parentOrd.AddExecution(order.Execution{ID: "HOLD_SAME_1", Price: 2000, Qty: 100})

	// 1. IFDEmulator が HOLD_SAME_1 の決済子注文を発火
	gateway.checkAndFireIFD(ctx, order.Orders{Orders: []order.Order{*parentOrd}})
	time.Sleep(15 * time.Millisecond)

	// 2. 同時にドメイン側から同じ HOLD_SAME_1 への返済注文が SendOrder された場合、ErrOrderSkipped で遮断されること
	domainExit := order.NewOrder("domain-exit-dup", "7203", order.ACTION_SELL, 0, 100,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(&order.OrderRequest{
			Exchange:        order.EXCHANGE_TOSHO,
			SecurityType:    order.SECURITY_TYPE_STOCK,
			MarginTradeType: order.TRADE_TYPE_GENERAL_DAY,
			AccountType:     order.ACCOUNT_SPECIAL,
			ClosePositions:  []order.ClosePosition{{HoldID: "HOLD_SAME_1", Qty: 100}},
		}),
	)
	_, err := gateway.SendOrder(ctx, order.SendOrderInput{Order: domainExit, SniperID: "s1"})
	if !errors.Is(err, order.ErrOrderSkipped) {
		t.Fatalf("expected domain duplicate exit for HOLD_SAME_1 to be deduplicated with ErrOrderSkipped, got %v", err)
	}

	time.Sleep(100 * time.Millisecond)
	if got := sentCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 exit order sent to broker, got %d", got)
	}
}

// H-2: 失敗したジョブは completedKeys に入らず即時リトライ可能であり、
// UpdateCount を何回重ねても Entry(10) が Exit(20) や Cancel(30) の優先度を逆転しないことを検証する。
func TestOrderDispatcher_FailedJobAllowsImmediateRetryAndCapsPriorityBoost(t *testing.T) {
	sender := &MockSender{
		CancelErr: errors.New("temporary network error"),
	}
	dispatcher := NewOrderDispatcher(sender)
	dispatcher.minInterval = 1 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dispatcher.Start(ctx)

	// 1回目: キャンセル失敗
	res1 := <-dispatcher.Submit("cancel_ord-1", "7203", nil, "ord-1", 30)
	if res1.Error == nil {
		t.Fatal("expected first cancel to fail")
	}

	// 2回目 (1秒未満の即時再試行): ErrOrderSkipped にならず再送信が通ること
	sender.mu.Lock()
	sender.CancelErr = nil
	sender.mu.Unlock()

	res2 := <-dispatcher.Submit("cancel_ord-1", "7203", nil, "ord-1", 30)
	if res2.Error != nil {
		t.Fatalf("expected immediate retry after failure to succeed (not ErrOrderSkipped), got %v", res2.Error)
	}

	// 優先度逆転防止の検証（停止状態の別ディスパッチャでキュー順序を検証）
	d2 := NewOrderDispatcher(&MockSender{})
	for i := 0; i < 25; i++ {
		ord := order.NewOrder("entry-noisy", "7203", order.ACTION_BUY, float64(2000+i), 100)
		_ = d2.Submit("entry_s1_7203_BUY", "7203", ord, "", 10)
	}
	exitOrd := order.NewOrder("exit-urgent", "7203", order.ACTION_SELL, 0, 100, order.WithType(order.ORDER_TYPE_MARKET))
	_ = d2.Submit("exit_hold_H1", "7203", exitOrd, "", 20)
	_ = d2.Submit("cancel_999", "7203", nil, "999", 30)

	first := d2.pickBestJob()
	second := d2.pickBestJob()
	third := d2.pickBestJob()
	if first == nil || first.OrderID != "999" {
		t.Fatalf("expected Cancel(30) first despite 25 entry updates, got %+v", first)
	}
	if second == nil || second.Key != "exit_hold_H1" {
		t.Fatalf("expected Exit(20) second despite 25 entry updates, got %+v", second)
	}
	if third == nil || third.Key != "entry_s1_7203_BUY" {
		t.Fatalf("expected Entry(10) last, got %+v", third)
	}
}

// レビュー指摘 #1: Disable() 呼び出し後は未発火親注文の追跡がクリアされ、
// 親約定が届いても IFD 子注文が新規発火しないことを検証する。
func TestIFDEmulator_DisableStopsFutureFires(t *testing.T) {
	var sentCount atomic.Int32
	mockClient := &MockKabuClient{
		SendOrderFunc: func(req api.OrderRequest) (*api.OrderResponse, error) {
			sentCount.Add(1)
			return &api.OrderResponse{OrderId: "should-not-fire"}, nil
		},
	}

	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateway.dispatcher.Start(ctx)

	gateway.ifd.RegisterParent("parent-before-disable", order.NewOrder("child-tpl", "7203", order.ACTION_SELL, 2050, 100))
	gateway.DisableIFDEmulation()

	// Disable 後の新規登録も無視されること
	gateway.ifd.RegisterParent("parent-after-disable", order.NewOrder("child-tpl-2", "7203", order.ACTION_SELL, 2060, 100))

	filled := order.NewOrder("parent-before-disable", "7203", order.ACTION_BUY, 2000, 100)
	filled.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	filled.AddExecution(order.Execution{ID: "exec-after-disable", Price: 2000, Qty: 100})

	gateway.checkAndFireIFD(ctx, order.Orders{Orders: []order.Order{*filled}})
	time.Sleep(50 * time.Millisecond)

	if got := sentCount.Load(); got != 0 {
		t.Fatalf("expected 0 IFD child orders after DisableIFDEmulation, got %d", got)
	}
}

// レビュー指摘 #2: 取引所の確定拒絶 (HTTP 400 KabuAPIError 等) 時は 60秒リトライせず即座に打ち切ることを検証する。
func TestIFDEmulator_StopsRetryingOnTerminalRejectError(t *testing.T) {
	var attempts atomic.Int32
	mockClient := &MockKabuClient{
		SendOrderFunc: func(req api.OrderRequest) (*api.OrderResponse, error) {
			attempts.Add(1)
			return nil, &api.KabuAPIError{
				StatusCode: 400,
				Code:       1009001,
				Message:    "建玉が選択されていません。",
			}
		},
	}

	gateway := NewMarketGateway(nil, nil)
	gateway.client = mockClient
	gateway.dispatcher.minInterval = 1 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateway.dispatcher.Start(ctx)

	gateway.ifd.RegisterParent("parent-rej", order.NewOrder("child-tpl", "7203", order.ACTION_SELL, 2050, 100))

	filled := order.NewOrder("parent-rej", "7203", order.ACTION_BUY, 2000, 100)
	filled.BypassTransition(order.ORDER_STATUS_FILLED, order.STATE_CLOSED)
	filled.AddExecution(order.Execution{ID: "exec-rej-1", Price: 2000, Qty: 100})
	report := order.Orders{Orders: []order.Order{*filled}}

	// 3回ポーリングしても確定拒絶により 1回目の試行のみで打ち切られること
	for i := 0; i < 3; i++ {
		gateway.checkAndFireIFD(ctx, report)
		time.Sleep(25 * time.Millisecond)
	}

	if got := attempts.Load(); got != 1 {
		t.Fatalf("expected exactly 1 attempt on terminal 400 RejectError, got %d", got)
	}
}
