package kabu

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/market"
	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/position"
	"github.com/r-umemoto/trading-bot/pkg/domain/symbol"
	"github.com/r-umemoto/trading-bot/pkg/domain/tick"

	"github.com/r-umemoto/trading-bot/pkg/infra/kabu/api"
	"github.com/r-umemoto/trading-bot/pkg/infra/kabu/storage"
)

var kabuJSTLocation = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Tokyo"); err == nil {
		return loc
	}
	return time.FixedZone("Asia/Tokyo", 9*60*60)
}()

func NewMarketGateway(client *api.KabuClient, wsClient *api.WSClient) *MarketGateway {
	m := &MarketGateway{
		client:              client,
		wsClient:            wsClient,
		tickChannels:        make(map[string]chan tick.Tick),
		orderChannels:       make(map[string]chan order.Orders),
		ifdTracker:          make(map[string]*order.Order),
		childToParent:       make(map[string]string),
		childClosePositions: make(map[string][]order.ClosePosition),
		firedExecutions:     make(map[string]bool),
		inFlightExecutions:  make(map[string]bool),
		failedExecAttempts:  make(map[string]int),
		completedChildSeen:  make(map[string]time.Time),
		ifdChildRetainTTL:   defaultIFDChildRetainTTL,
		registeredSymbols:   make(map[string]market.ResisterSymbolRequest),
		shortDisabledUntil:  make(map[string]time.Time),
		dataDir:             "./data/ticks",
	}
	kabuProvider := NewKabuHistoricalFeederProvider(m.client)
	m.dataPool = tick.NewDefaultDataPool(kabuProvider)
	m.dispatcher = NewOrderDispatcher(m)
	return m
}

type KabuClientInterface interface {
	GetToken() error
	GetTokenContext(ctx context.Context) error
	GetOrders() ([]api.Order, error)
	GetOrdersContext(ctx context.Context) ([]api.Order, error)
	SendOrder(req api.OrderRequest) (*api.OrderResponse, error)
	SendOrderContext(ctx context.Context, req api.OrderRequest) (*api.OrderResponse, error)
	CancelOrder(req api.CancelRequest) (*api.CancelResponse, error)
	CancelOrderContext(ctx context.Context, req api.CancelRequest) (*api.CancelResponse, error)
	GetPositions(product api.ProductType) ([]api.Position, error)
	GetPositionsContext(ctx context.Context, product api.ProductType) ([]api.Position, error)
	RegisterSymbol(req api.RegisterSymbolRequest) (*api.RegisterSymbolResponse, error)
	RegisterSymbolContext(ctx context.Context, req api.RegisterSymbolRequest) (*api.RegisterSymbolResponse, error)
	UnregisterSymbolAll() (*api.UnregisterSymbolAllResponse, error)
	UnregisterSymbolAllContext(ctx context.Context) (*api.UnregisterSymbolAllResponse, error)
	GetSymbol(symbol string, exchange api.ExchageType) (*api.SymbolSuccess, error)
	GetSymbolContext(ctx context.Context, symbol string, exchange api.ExchageType) (*api.SymbolSuccess, error)
	GetBoard(symbol string) (*api.BoardResponse, error)
	GetBoardContext(ctx context.Context, symbol string) (*api.BoardResponse, error)
	GetBoardForExchangeContext(ctx context.Context, symbol string, exchange api.ExchageType) (*api.BoardResponse, error)
}

type MarketGateway struct {
	client        KabuClientInterface
	wsClient      *api.WSClient
	chMu          sync.RWMutex
	tickChannels  map[string]chan tick.Tick
	orderChannels map[string]chan order.Orders
	dataPool      tick.DataPool
	dispatcher    *OrderDispatcher

	// IFD tracking fields
	ifdMu               sync.Mutex
	ifdTracker          map[string]*order.Order          // Key: Parent Order ID -> Value: Child Order
	childToParent       map[string]string                // Key: Child Broker ID -> Value: Parent Broker ID
	childClosePositions map[string][]order.ClosePosition // Key: Child Broker ID -> Value: ClosePositions specified
	firedExecutions     map[string]bool                  // Key: Execution ID -> Value: Confirmed child order sent
	inFlightExecutions  map[string]bool                  // Key: Execution ID -> Value: Child order currently in-flight
	failedExecAttempts  map[string]int                   // Key: Execution ID -> Value: Consecutive failed attempts
	completedChildSeen  map[string]time.Time             // Key: Child Broker ID -> Value: First completed observation time
	ifdChildRetainTTL   time.Duration                    // 完了済み IFD 子注文メタ情報の保持期間（デフォルト 30秒）

	// Registered symbols tracking for reconnection
	regMu             sync.RWMutex
	registeredSymbols map[string]market.ResisterSymbolRequest

	shortDisabledMu    sync.RWMutex
	shortDisabledUntil map[string]time.Time // key: symbol

	csvLoggerMu sync.Mutex
	csvLogger   *storage.CSVLogger
	dataDir     string

	dispatcherMu        sync.Mutex
	dispatcherCancel    context.CancelFunc
	dispatcherAfterStop func() bool

	// Zero-tick silent stall watchdog
	zeroTickTimeout        time.Duration    // ザラ場中に全銘柄でTickが0件続いた際の再接続閾値（デフォルト 90秒）
	zeroTickCheckPeriod    time.Duration    // 無音監視のチェック間隔（デフォルト 15秒）
	reconnectBackoff       time.Duration    // 再接続の初期バックオフ（デフォルト 1秒）
	boardSyncInterval      time.Duration    // 再接続時のREST /board同期のレート制限間隔（デフォルト 200ms）
	nowFunc                func() time.Time // テスト用時計注入（nil の場合は time.Now）
	lastTickUnixNano       atomic.Int64     // 最後にTickを受信した時刻 (UnixNano)
	wsSessionStartUnixNano atomic.Int64     // 現在のWSセッション開始時刻 (UnixNano、未接続/再接続中は 0)
}

const (
	maxIFDRetryAttempts        = 5
	defaultIFDChildRetainTTL   = 30 * time.Second
	defaultZeroTickTimeout     = 90 * time.Second
	defaultZeroTickCheckPeriod = 15 * time.Second
	defaultReconnectBackoff    = 1 * time.Second
	defaultBoardSyncInterval   = 200 * time.Millisecond
	defaultBoardSyncReqTimeout = 3 * time.Second
	maxZeroTickBackoffShift    = 3 // 最大 2^3 = 8倍（90s -> 180s -> 360s -> 720s）
)

func (m *MarketGateway) now() time.Time {
	if m.nowFunc != nil {
		return m.nowFunc()
	}
	return time.Now()
}

func (m *MarketGateway) hasRegisteredSymbols() bool {
	m.regMu.RLock()
	n := len(m.registeredSymbols)
	m.regMu.RUnlock()
	return n > 0
}

// isActiveTSEMarketHours は東証ザラ場中の無音監視対象時間帯（平日 09:00-11:29 / 12:30-15:24 JST）かを判定します。
// 土日および年末年始の東証固定休場日（12/31〜1/3）、昼休み、クロージングオークション直前以降は除外します。
func isActiveTSEMarketHours(t time.Time) bool {
	jst := t.In(kabuJSTLocation)
	wd := jst.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return false
	}
	month, day := jst.Month(), jst.Day()
	if (month == time.December && day == 31) || (month == time.January && day <= 3) {
		return false
	}
	hhmm := jst.Hour()*100 + jst.Minute()
	return (hhmm >= 900 && hhmm < 1129) || (hhmm >= 1230 && hhmm < 1524)
}

// SetDataDir は Tick 収録用 CSV の保存ルートディレクトリを設定します（デフォルト: "./data/ticks"）。
func (m *MarketGateway) SetDataDir(dir string) {
	m.csvLoggerMu.Lock()
	defer m.csvLoggerMu.Unlock()
	m.dataDir = dir
}

var _ market.MarketGateway = (*MarketGateway)(nil)
var _ Sender = (*MarketGateway)(nil)

func (m *MarketGateway) Listen(ctx context.Context) (*market.MarketChannels, error) {
	// 0. Tick収録用 CSVLogger を同期初期化（ゴルーチン内での log.Fatalf による異常終了を防止）
	today := time.Now().In(kabuJSTLocation).Format("20060102")
	m.csvLoggerMu.Lock()
	baseDir := m.dataDir
	if baseDir == "" {
		baseDir = "./data/ticks"
	}
	m.csvLoggerMu.Unlock()
	csvLogger, err := storage.NewCSVLogger("all", today, filepath.Join(baseDir, today))
	if err != nil {
		return nil, fmt.Errorf("CSVロガーの初期化に失敗しました: %w", err)
	}
	m.csvLoggerMu.Lock()
	m.csvLogger = csvLogger
	m.csvLoggerMu.Unlock()

	// 1. 各種ワーカーを起動
	go m.startWebSocketLoop(ctx, csvLogger)
	go m.startPollingLoop(ctx)
	m.startDispatcherForListen(ctx)

	// 2. チャネルを整理して返す
	m.chMu.RLock()
	ticks := make(map[string]<-chan tick.Tick, len(m.tickChannels))
	for sym, ch := range m.tickChannels {
		ticks[sym] = ch
	}
	orders := make(map[string]<-chan order.Orders, len(m.orderChannels))
	for sym, ch := range m.orderChannels {
		orders[sym] = ch
	}
	m.chMu.RUnlock()

	return &market.MarketChannels{
		Ticks:  ticks,
		Orders: orders,
	}, nil
}

func (m *MarketGateway) DataPool() tick.DataPool {
	return m.dataPool
}

// SendOrder は market.MarketGateway (Orderer) の実装です。
// 結果が出るまで内部的にブロックします（SniperNest等から非同期で呼ばれる想定）。
func (m *MarketGateway) SendOrder(ctx context.Context, input order.SendOrderInput) (*order.Order, error) {
	ord := input.Order

	// Check if this is a short entry order and it is locally disabled due to regulation
	isShortEntry := (ord.CashMargin == order.CASH_MARGIN_MARGIN_ENTRY && ord.Action == order.ACTION_SELL)
	if isShortEntry {
		m.shortDisabledMu.RLock()
		until, ok := m.shortDisabledUntil[ord.Symbol]
		m.shortDisabledMu.RUnlock()
		if ok && time.Now().Before(until) {
			return ord, fmt.Errorf("%w: %w: 売建規制銘柄のため、新規の売建（ショート）注文の発注を見合わせます (Symbol: %s)", order.ErrOrderSkipped, order.ErrShortRegulated, ord.Symbol)
		}
	}

	m.ensureDispatcherStarted()
	jobID, priority := buildOrderJobKey(input)
	resCh := m.dispatcher.Submit(jobID, input.Order.Symbol, input.Order, "", priority)
	select {
	case <-ctx.Done():
		return input.Order, ctx.Err()
	case res := <-resCh:
		if res.Error != nil {
			var apiErr *api.KabuAPIError
			if errors.As(res.Error, &apiErr) && (apiErr.Code == 100302 || apiErr.Code == 4002013) {
				m.shortDisabledMu.Lock()
				m.shortDisabledUntil[ord.Symbol] = time.Now().Add(1 * time.Hour)
				m.shortDisabledMu.Unlock()
				slog.Error("🚫 売建規制（100302 または 4002013）を検知したため、新規売建を1時間禁止します", slog.String("symbol", ord.Symbol))
				return input.Order, fmt.Errorf("%w: %w", order.ErrShortRegulated, res.Error)
			}
			return input.Order, res.Error
		}
		if res.Order != nil {
			if res.Order.IfDone != nil {
				m.ifdMu.Lock()
				m.ifdTracker[res.Order.ID] = res.Order.IfDone
				m.ifdMu.Unlock()
			}
			return res.Order, nil
		}
		return input.Order, nil
	}
}

func buildOrderJobKey(input order.SendOrderInput) (string, int) {
	ord := input.Order
	priority := 10 // Entry
	jobID := ord.ID

	if ord.CashMargin == order.CASH_MARGIN_MARGIN_EXIT {
		priority = 20 // Exit
		if ord.Request != nil && len(ord.Request.ClosePositions) > 0 {
			if len(ord.Request.ClosePositions) == 1 {
				jobID = "exit_hold_" + ord.Request.ClosePositions[0].HoldID
			} else {
				holdIDs := make([]string, len(ord.Request.ClosePositions))
				for i, cp := range ord.Request.ClosePositions {
					holdIDs[i] = cp.HoldID
				}
				sort.Strings(holdIDs)
				jobID = "exit_hold_" + strings.Join(holdIDs, "+")
			}
		} else if input.SniperID != "" {
			jobID = fmt.Sprintf("exit_%s_%s_%s", input.SniperID, ord.Symbol, ord.Action)
		} else {
			jobID = fmt.Sprintf("exit_%s_%s", ord.Symbol, ord.Action)
		}
	} else if ord.CashMargin == order.CASH_MARGIN_MARGIN_ENTRY {
		// 同一スナイパーの連射を遮断しつつ、同一銘柄の別戦略同士の衝突を防ぐため SniperID をキーに含める
		if input.SniperID != "" {
			jobID = fmt.Sprintf("entry_%s_%s_%s", input.SniperID, ord.Symbol, ord.Action)
		} else {
			jobID = fmt.Sprintf("entry_%s_%s", ord.Symbol, ord.Action)
		}
	}
	return jobID, priority
}

// SendOrderRaw は実際にAPIを叩く低レベルメソッドです
func (m *MarketGateway) SendOrderRaw(ctx context.Context, input order.SendOrderInput) (*order.Order, error) {
	ord := input.Order
	req := ord.Request
	if req == nil {
		return ord, fmt.Errorf("注文リクエスト情報(Request)が指定されていません (Symbol: %s)", ord.Symbol)
	}

	side := api.SIDE_SELL
	if ord.Action == order.ACTION_BUY {
		side = api.SIDE_BUY
	}

	cashMargin := ord.CashMargin
	if cashMargin == order.CASH_MARGIN_NONE {
		return ord, fmt.Errorf("CashMarginが指定されていません (Symbol: %s)", ord.Symbol)
	}

	if req.ClosePositionOrder != order.CLOSE_POSITION_ORDER_NONE || len(req.ClosePositions) > 0 {
		cashMargin = order.CASH_MARGIN_MARGIN_EXIT // 返済指示があれば「返済」
	}
	ord.CashMargin = cashMargin

	AccountType := 0
	switch req.AccountType {
	case order.ACCOUNT_SPECIAL:
		AccountType = 4
	}
	if AccountType == 0 {
		return ord, fmt.Errorf("口座種別が不正です")
	}

	securityType := 0
	switch req.SecurityType {
	case order.SECURITY_TYPE_STOCK:
		securityType = 1
	}
	if securityType == 0 {
		return ord, fmt.Errorf("商品が不正です")
	}

	tradeType := 0
	switch req.MarginTradeType {
	case order.TRADE_TYPE_SYSTEM:
		tradeType = 1
	case order.TRADE_TYPE_GENERAL:
		tradeType = 2
	case order.TRADE_TYPE_GENERAL_DAY:
		tradeType = 3
	}
	if tradeType == 0 {
		return ord, fmt.Errorf("取引種別が不正です (MarginTradeType: %d)", req.MarginTradeType)
	}

	orderType := 0
	switch ord.Type {
	case order.ORDER_TYPE_MARKET:
		orderType = 10
		if ord.OrderPrice > 0 {
			return ord, fmt.Errorf("バリデーションエラー: 成行注文に価格が指定されています (Price: %f)", ord.OrderPrice)
		}
	case order.ORDER_TYPE_LIMIT:
		orderType = 20
	}
	if orderType == 0 {
		return ord, fmt.Errorf("注文種別が不正です")
	}

	deliverType := 0
	switch cashMargin {
	case order.CASH_MARGIN_CASH:
		switch ord.Action {
		case order.ACTION_BUY:
			deliverType = 2
		case order.ACTION_SELL:
			deliverType = 0
		}
	case order.CASH_MARGIN_MARGIN_ENTRY:
		deliverType = 0
	case order.CASH_MARGIN_MARGIN_EXIT:
		deliverType = 2
	}

	// APIへリクエスト
	var closePositions []api.ClosePosition
	for _, cp := range req.ClosePositions {
		closePositions = append(closePositions, api.ClosePosition{
			HoldID: cp.HoldID,
			Qty:    cp.Qty,
		})
	}

	var closePositionOrder *int32
	if len(closePositions) == 0 && req.ClosePositionOrder != order.CLOSE_POSITION_ORDER_NONE {
		var val int32
		switch req.ClosePositionOrder {
		case order.CLOSE_POSITION_ASC_DAY_DEC_PL:
			val = 0 // カブコムAPI仕様: 0 = 日付（古い順）、損益（高い順）
		default:
			val = 0
		}
		closePositionOrder = &val
	}

	// 信用返済（CASH_MARGIN_MARGIN_EXIT）の場合、決済指定（ClosePositions または ClosePositionOrder）が必須。
	// どちらも指定されていない場合は、不正なパラメータとして発注前にバリデーションエラーにします。
	if ord.CashMargin == order.CASH_MARGIN_MARGIN_EXIT {
		if len(closePositions) == 0 && closePositionOrder == nil {
			return ord, fmt.Errorf("返済注文バリデーションエラー: 信用返済ですが決済指定(ClosePositions または ClosePositionOrder)がありません (Symbol: %s)", ord.Symbol)
		}
	}

	kabReq := api.OrderRequest{
		Symbol:             ord.Symbol,
		Exchange:           m.toKabuExchageType(req.Exchange),
		SecurityType:       securityType,
		Side:               string(side),
		CashMargin:         int(ord.CashMargin),
		MarginTradeType:    tradeType,
		AccountType:        AccountType,
		ExpireDay:          0,
		Qty:                ord.OrderQty,
		FrontOrderType:     int32(orderType),
		Price:              ord.OrderPrice,
		DelivType:          int32(deliverType),
		ClosePositionOrder: closePositionOrder,
		ClosePositions:     closePositions,
	}

	slog.Info("発注リクエスト送信",
		slog.String("symbol", kabReq.Symbol),
		slog.String("side", kabReq.Side),
		slog.Int("cash_margin", kabReq.CashMargin),
		slog.Float64("qty", kabReq.Qty),
		slog.Float64("price", kabReq.Price),
		slog.Int("front_order_type", int(kabReq.FrontOrderType)),
	)

	reqStart := time.Now()
	resp, err := m.client.SendOrderContext(ctx, kabReq)
	if err != nil {
		return ord, fmt.Errorf("カブコムAPI発注失敗: %w", err)
	}
	if m.dataPool != nil {
		m.dataPool.RecordOrderRTT(time.Since(reqStart))
	}

	ord.ID = resp.OrderId
	ord.ToWaiting()
	ord.ToPending()
	ord.ToActive() // API送信成功・受付完了としてACTIVEへ遷移

	return ord, nil
}

// CancelOrder は market.MarketGateway (Orderer) の実装です
func (m *MarketGateway) CancelOrder(ctx context.Context, orderID string) error {
	// 1. 送信前のキュー（Dispatcher）に存在するか確認し、あれば削除して終了する
	if m.dispatcher.CancelPendingJob(orderID) {
		return nil
	}

	// 2. ローカルIDの場合は、キューになければ取引所に送信しても無効なため、
	// 取引所への送信は行わずにエラーを返す。
	if strings.HasPrefix(orderID, order.LOCAL_ID_PREFIX) {
		return fmt.Errorf("%w: local order not in queue (might be in-flight or already processed)", order.ErrDispatchQueueBypass)
	}

	// 3. なければ、取引所に対して実際にキャンセルを送信する
	m.ensureDispatcherStarted()
	jobID := "cancel_" + orderID
	resCh := m.dispatcher.Submit(jobID, "", nil, orderID, 30)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case res := <-resCh:
		return res.Error
	}
}

// CancelOrderRaw は実際にAPIを叩く低レベルメソッドです
func (m *MarketGateway) CancelOrderRaw(ctx context.Context, orderID string) error {
	req := api.CancelRequest{OrderID: orderID}
	_, err := m.client.CancelOrderContext(ctx, req)
	if err != nil {
		return fmt.Errorf("キャンセル失敗 (OrderID: %s): %w", orderID, err)
	}
	return nil
}

func (m *MarketGateway) GetOrders(ctx context.Context) (order.Orders, error) {
	ords, err := m.client.GetOrdersContext(ctx)
	if err != nil {
		return order.Orders{}, fmt.Errorf("注文取得失敗: %w", err)
	}

	domainOrders := make([]order.Order, 0, len(ords))
	for _, ord := range ords {
		action := order.ACTION_BUY
		if ord.Side == api.SIDE_SELL {
			action = order.ACTION_SELL
		}

		// api.Order.State を order.OrderStatus にマッピング
		// カブコム仕様: 1:待機, 2:処理中, 3:処理済, 4:訂正取消送信中, 5:終了
		// 🌟 約定数量（CumQty）が注文数量（OrderQty）に達している場合は、
		// カブコムAPIの State が 3 (処理済) であっても確実に ORDER_STATUS_FILLED に遷移させる。
		status := order.ORDER_STATUS_WAITING
		if ord.CumQty >= ord.OrderQty && ord.OrderQty > 0 {
			status = order.ORDER_STATUS_FILLED
		} else {
			switch ord.State {
			case api.STATE_WAITING, api.STATE_PROCESSING:
				status = order.ORDER_STATUS_WAITING
			case api.STATE_PROCESSED:
				status = order.ORDER_STATUS_IN_PROGRESS
			case api.STATE_CANCELING:
				status = order.ORDER_STATUS_CANCEL_SENT // 訂正取消送信中
			case api.STATE_FINISHED:
				// 取消・失効・期限切れのいずれか
				// デフォルトを CANCELED とし、明細から詳細を判断
				status = order.ORDER_STATUS_CANCELED
				for _, detail := range ord.Details {
					if detail.RecType == api.RECTYPE_CANCELED { // 取消
						status = order.ORDER_STATUS_CANCELED
						break
					}
					if detail.RecType == api.RECTYPE_EXPIRED || detail.RecType == api.RECTYPE_INVALID { // 期限切れ・失効
						status = order.ORDER_STATUS_EXPIRED
						break
					}
				}
			}
		}

		ordType := order.ORDER_TYPE_LIMIT
		orderPrice := ord.Price
		if ord.FrontOrderType == 10 || ord.Price == 0 {
			ordType = order.ORDER_TYPE_MARKET
			orderPrice = 0 // 成行注文は価格0に正規化（買い成行時にカブコムが返す制限値幅上限価格を0にする）
		}

		o := order.NewOrder(ord.ID, ord.Symbol, action, orderPrice, ord.OrderQty, order.WithType(ordType))
		internalState := order.STATE_ACTIVE
		if status == order.ORDER_STATUS_FILLED || status == order.ORDER_STATUS_CANCELED || status == order.ORDER_STATUS_EXPIRED {
			internalState = order.STATE_CLOSED
		}
		o.BypassTransition(status, internalState)
		o.CumQty = ord.CumQty
		o.CashMargin = order.CashMarginType(ord.CashMargin)

		// APIの受注日時（RecvTime）を優先的にパースして CreatedAt とする
		var orderTime time.Time
		if ord.RecvTime != "" {
			orderTime = parseExecutionTime(ord.RecvTime)
		}
		if orderTime.IsZero() {
			// Fallback: APIの明細履歴（Details）から最古のタイムスタンプ（受付時刻など）をパース
			for _, detail := range ord.Details {
				t := parseExecutionTime(detail.ExecutionDay)
				if !t.IsZero() && (orderTime.IsZero() || t.Before(orderTime)) {
					orderTime = t
				}
			}
		}
		if !orderTime.IsZero() {
			o.CreatedAt = orderTime
		} else if len(ord.ID) >= 8 {
			// Fallback: If details contain no parsable timestamps (e.g. cancelled order with empty ExecutionDay),
			// parse the date from the order ID prefix to ensure a correct non-today CreatedAt day is set.
			if dateVal, err := time.ParseInLocation("20060102", ord.ID[:8], kabuJSTLocation); err == nil {
				o.CreatedAt = dateVal
			}
		}

		for _, execution := range ord.Details {
			// RecType が RECTYPE_EXECUTION (8: 約定) の場合のみ Execution として追加
			if execution.RecType != api.RECTYPE_EXECUTION || execution.ID == "" {
				continue
			}

			// 約定日時のパース
			execTime := parseExecutionTime(execution.ExecutionDay)

			o.AddExecution(
				order.Execution{
					ID:            execution.ID,
					Price:         execution.Price,
					Qty:           execution.Qty,
					ExecutionTime: execTime,
				},
			)
		}
		m.ifdMu.Lock()
		if m.childToParent != nil {
			if parentID, ok := m.childToParent[ord.ID]; ok {
				o.ParentOrderID = parentID
			}
		}
		if m.childClosePositions != nil {
			if closePositions, ok := m.childClosePositions[ord.ID]; ok {
				o.Request = &order.OrderRequest{
					ClosePositions: closePositions,
				}
			}
		}
		m.ifdMu.Unlock()

		domainOrders = append(domainOrders, *o)
	}

	return order.Orders{Orders: domainOrders}, nil
}

func (m *MarketGateway) GetPositions(ctx context.Context, product order.ProductType) ([]position.Position, error) {
	arg := api.ProductMargin
	if product != order.PRODUCT_MARGIN {
		// 現状は信用取引しかしてない
		return nil, fmt.Errorf("productが不正です %d", product)
	}
	positions, err := m.client.GetPositionsContext(ctx, arg)
	if err != nil {
		return nil, fmt.Errorf("建玉取得失敗 (product=%d): %w", product, err)
	}

	decodePositons := make([]position.Position, 0, len(positions))
	for _, pos := range positions {
		decodePositons = append(decodePositons, position.Position{
			ExecutionID: pos.ExecutionID,
			Symbol:      pos.Symbol,
			Exchange:    m.toMarketExchageType(pos.Exchange),
			Action:      m.toMakerAction(pos.Side),
			TradeType:   m.toMakerTradeType(pos.MarginTradeType),
			AccountType: m.toAccountType(pos.AccountType),
			LeavesQty:   pos.LeavesQty,
			HoldQty:     pos.HoldQty,
			Price:       pos.Price,
		})
	}

	return decodePositons, nil
}

func (m *MarketGateway) toMakerAction(side string) order.Action {
	switch side {
	case string(api.SIDE_SELL):
		return order.ACTION_SELL
	case string(api.SIDE_BUY):
		return order.ACTION_BUY
	default:
		return ""
	}
}

func (m *MarketGateway) toMakerTradeType(tradeType int32) order.MarginTradeType {
	switch tradeType {
	case 1:
		return order.TRADE_TYPE_SYSTEM
	case 2:
		return order.TRADE_TYPE_GENERAL
	case 3:
		return order.TRADE_TYPE_GENERAL_DAY
	default:
		return order.TRADE_TYPE_NONE
	}
}

func (m *MarketGateway) toAccountType(accountType int32) order.AccountType {
	switch accountType {
	case 2:
		return order.ACCOUNT_GENERAL
	case 4:
		return order.ACCOUNT_SPECIAL
	case 12:
		return order.ACCOUNT_CORPORATE
	default:
		return order.ACCOUNT_NONE
	}
}

func (m *MarketGateway) startPollingLoop(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond) // 500ms間隔に短縮
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case <-ticker.C:
			ords, err := m.GetOrders(ctx)
			if err != nil {
				slog.Warn("注文ポーリングエラー", slog.Any("error", err))
				continue
			}

			// 自動発注されるIFD子注文のチェック
			m.checkAndFireIFD(ctx, ords)

			// 注文一覧を全銘柄のチャネルへ安全にディスパッチ
			m.chMu.RLock()
			orderChSnapshot := make(map[string]chan order.Orders, len(m.orderChannels))
			for symbol, ch := range m.orderChannels {
				orderChSnapshot[symbol] = ch
			}
			m.chMu.RUnlock()
			for symbol, ch := range orderChSnapshot {
				m.dispatchOrderReport(symbol, ch, ords)
			}
		}
	}
}

func (m *MarketGateway) dispatchOrderReport(symbol string, ch chan order.Orders, ords order.Orders) {
	select {
	case ch <- ords:
		return
	default:
		// ポーリング結果は常に最新スナップショットのため、満杯時は古い1件を捨てて最新を投入する（無制限ゴルーチン生成を防止）
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- ords:
			slog.Warn("⚠️ OrdersReportチャネルがフルのため古いレポートを破棄して最新レポートを投入しました", slog.String("symbol", symbol))
		default:
			slog.Warn("⚠️ OrdersReportチャネルがフルのためレポートをスキップしました（次回ポーリングで再送）", slog.String("symbol", symbol))
		}
	}
}

func (m *MarketGateway) checkAndFireIFD(ctx context.Context, ords order.Orders) {
	m.ifdMu.Lock()
	defer m.ifdMu.Unlock()

	if len(m.ifdTracker) == 0 && len(m.childToParent) == 0 && len(m.childClosePositions) == 0 {
		return
	}

	now := time.Now()
	retainTTL := m.ifdChildRetainTTL
	if retainTTL <= 0 {
		retainTTL = defaultIFDChildRetainTTL
	}

	for _, ord := range ords.Orders {
		// 完了済みの IFD 子注文メタ情報 (childToParent / childClosePositions) の初回完了時刻を記録
		if ord.IsCompleted() {
			_, hasParent := m.childToParent[ord.ID]
			_, hasClose := m.childClosePositions[ord.ID]
			if hasParent || hasClose {
				if m.completedChildSeen == nil {
					m.completedChildSeen = make(map[string]time.Time)
				}
				if _, exists := m.completedChildSeen[ord.ID]; !exists {
					m.completedChildSeen[ord.ID] = now
				}
			}
		}

		childTemplate, tracked := m.ifdTracker[ord.ID]
		if !tracked {
			continue
		}

		// 親注文に紐づく約定をすべてチェック
		for _, exec := range ord.Executions {
			// すでに発注成功済み・送信中・リトライ上限超過ならスキップ
			if m.firedExecutions[exec.ID] || m.inFlightExecutions[exec.ID] || m.failedExecAttempts[exec.ID] >= maxIFDRetryAttempts {
				continue
			}

			slog.Info("⚡ [MarketGateway] IFD部分約定を検知 -> 子注文を即時発注します",
				slog.String("parentID", ord.ID),
				slog.String("execID", exec.ID),
				slog.Float64("qty", exec.Qty),
			)

			// 二重送信防止のため送信中・発火中マークを立て、失敗時はロールバックして次回ポーリングで再試行する
			if m.firedExecutions == nil {
				m.firedExecutions = make(map[string]bool)
			}
			m.firedExecutions[exec.ID] = true
			if m.inFlightExecutions == nil {
				m.inFlightExecutions = make(map[string]bool)
			}
			m.inFlightExecutions[exec.ID] = true

			// この部分約定専用の決済注文をクローンして作成
			execChild := m.cloneChildOrderForExecution(childTemplate, exec)
			execID := exec.ID

			go func(c *order.Order, parentID string, eid string) {
				resCh := m.dispatcher.Submit(c.ID, c.Symbol, c, "", 20)
				res := <-resCh
				m.ifdMu.Lock()
				delete(m.inFlightExecutions, eid)
				if res.Error != nil {
					delete(m.firedExecutions, eid)
					if m.failedExecAttempts == nil {
						m.failedExecAttempts = make(map[string]int)
					}
					m.failedExecAttempts[eid]++
					attempts := m.failedExecAttempts[eid]
					m.ifdMu.Unlock()
					slog.Warn("⚠️ [MarketGateway] 部分決済自動発注失敗",
						slog.String("symbol", c.Symbol),
						slog.String("execID", eid),
						slog.Int("attempt", attempts),
						slog.Int("max_attempts", maxIFDRetryAttempts),
						slog.Any("error", res.Error),
					)
				} else {
					m.firedExecutions[eid] = true
					if m.childToParent == nil {
						m.childToParent = make(map[string]string)
					}
					m.childToParent[res.OrderID] = parentID
					if m.childClosePositions == nil {
						m.childClosePositions = make(map[string][]order.ClosePosition)
					}
					var closePos []order.ClosePosition
					if c.Request != nil {
						closePos = c.Request.ClosePositions
					}
					m.childClosePositions[res.OrderID] = closePos
					m.ifdMu.Unlock()
					slog.Info("✅ [MarketGateway] 部分決済自動発注成功",
						slog.String("orderID", res.OrderID),
						slog.String("execID", eid),
					)
				}
			}(execChild, ord.ID, execID)
		}

		// 親注文が完全に終了（完全約定、キャンセル、失効）し、
		// かつすべての約定に対して決済が確定（またはリトライ上限到達）したら、トラッカーおよび約定追跡マップから解放する
		if ord.IsCompleted() && m.allExecutionsResolved(ord) {
			delete(m.ifdTracker, ord.ID)
			for _, exec := range ord.Executions {
				delete(m.firedExecutions, exec.ID)
				delete(m.failedExecAttempts, exec.ID)
			}
		}
	}

	// 配信猶予期間（retainTTL）を経過した完了済み子注文は、/orders レスポンスから消えた後でも確実に解放する
	for childID, firstSeen := range m.completedChildSeen {
		if now.Sub(firstSeen) >= retainTTL {
			delete(m.childToParent, childID)
			delete(m.childClosePositions, childID)
			delete(m.completedChildSeen, childID)
		}
	}
}

// allExecutionsResolved は親注文のすべての約定に対して、決済注文が確定（またはリトライ上限到達）したかを判定します
func (m *MarketGateway) allExecutionsResolved(ord order.Order) bool {
	for _, exec := range ord.Executions {
		if m.inFlightExecutions[exec.ID] {
			return false
		}
		if !m.firedExecutions[exec.ID] && m.failedExecAttempts[exec.ID] < maxIFDRetryAttempts {
			return false
		}
	}
	return true
}

// cloneChildOrderForExecution は子注文のテンプレートから特定の約定用の決済注文を作成します
func (m *MarketGateway) cloneChildOrderForExecution(template *order.Order, exec order.Execution) *order.Order {
	child := order.NewOrder(
		order.GenerateLocalID(),
		template.Symbol,
		template.Action,
		template.OrderPrice,
		exec.Qty, // 部分約定した数量と同じにする
		order.WithType(template.Type),
		order.WithCashMargin(template.CashMargin),
		order.WithReason(template.Reason),
	)

	// 決済指定（ClosePositions）をピンポイントで構築
	child.Request = &order.OrderRequest{
		Exchange:        template.Request.Exchange,
		SecurityType:    template.Request.SecurityType,
		MarginTradeType: template.Request.MarginTradeType,
		AccountType:     template.Request.AccountType,
		ClosePositions: []order.ClosePosition{
			{
				HoldID: exec.ID, // 取引所から届いた本物の約定ID
				Qty:    exec.Qty,
			},
		},
		ClosePositionOrder: order.CLOSE_POSITION_ORDER_NONE,
	}

	return child
}

// ensureDispatcherStarted は Listen() 呼び出し前（例: 起動時 CleanupOnStartup）に
// SendOrder / CancelOrder が呼ばれた場合でもデッドロックしないよう、未起動の dispatcher を安全に起動します。
func (m *MarketGateway) ensureDispatcherStarted() {
	if m.dispatcher == nil || m.dispatcher.IsStarted() {
		return
	}
	m.dispatcherMu.Lock()
	defer m.dispatcherMu.Unlock()
	if m.dispatcher.IsStarted() {
		return
	}
	dCtx, cancel := context.WithCancel(context.Background())
	m.dispatcherCancel = cancel
	m.dispatcher.Start(dCtx)
}

// startDispatcherForListen は Listen(ctx) 開始時に dispatcher を起動し、
// 既に起動済みの場合も ctx キャンセル時に確実に停止するよう連動させます。
func (m *MarketGateway) startDispatcherForListen(ctx context.Context) {
	if m.dispatcher == nil {
		return
	}
	m.dispatcherMu.Lock()
	defer m.dispatcherMu.Unlock()
	if !m.dispatcher.IsStarted() {
		dCtx, cancel := context.WithCancel(ctx)
		m.dispatcherCancel = cancel
		m.dispatcher.Start(dCtx)
		return
	}
	if m.dispatcherCancel != nil && m.dispatcherAfterStop == nil {
		m.dispatcherAfterStop = context.AfterFunc(ctx, m.stopDispatcher)
	}
}

func (m *MarketGateway) stopDispatcher() {
	m.dispatcherMu.Lock()
	cancel := m.dispatcherCancel
	m.dispatcherCancel = nil
	stopAfter := m.dispatcherAfterStop
	m.dispatcherAfterStop = nil
	m.dispatcherMu.Unlock()

	if stopAfter != nil {
		stopAfter()
	}
	if cancel != nil {
		cancel()
	}
}

// Close は Tick 収録用 CSVLogger の未フラッシュ分を完全に書き出して安全に閉じ、
// 内部で起動した OrderDispatcher も確実に停止します（冪等）。
func (m *MarketGateway) Close() {
	m.stopDispatcher()
	m.csvLoggerMu.Lock()
	logger := m.csvLogger
	m.csvLogger = nil
	m.csvLoggerMu.Unlock()
	if logger != nil {
		logger.Close()
	}
}

func (s *MarketGateway) startWebSocketLoop(ctx context.Context, logger *storage.CSVLogger) {
	// 寄り付き直後などのバースト受信時に PushTick 処理がソケット読み取りをブロックしないようバッファを持たせる
	rawCh := make(chan api.PushMessage, 4096)

	var wsSessionMu sync.Mutex
	var wsSessionCancel context.CancelFunc
	cancelCurrentWSSession := func() {
		wsSessionMu.Lock()
		cancelFn := wsSessionCancel
		wsSessionMu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
	}

	// 🔄 変換層（アダプター処理）
	go func() {
		defer func() {
			if logger != nil {
				logger.Close()
			}
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-rawCh:
				s.lastTickUnixNano.Store(s.now().UnixNano())
				t := s.toTick(api.BoardResponse(msg))
				if logger != nil {
					logger.Log(t)
				}

				// 内部の DataPool を更新
				s.dataPool.PushTick(t)

				// 該当する銘柄のチャネルへルーティング (skip-on-full)
				s.chMu.RLock()
				ch, ok := s.tickChannels[t.Symbol]
				s.chMu.RUnlock()
				if ok {
					select {
					case ch <- t:
					default:
						slog.Warn("⚠️ ワーカー過負荷: TickチャネルがフルのためTickを破棄します", slog.String("symbol", t.Symbol))
					}
				}
			}
		}
	}()

	// 🛡️ ザラ場中のサイレント無音検知ウォッチドッグ（WebSocket接続は維持されたままPUSHが途絶えた場合の自動復旧）
	go func() {
		silentTimeout := s.zeroTickTimeout
		if silentTimeout <= 0 {
			silentTimeout = defaultZeroTickTimeout
		}
		checkPeriod := s.zeroTickCheckPeriod
		if checkPeriod <= 0 {
			checkPeriod = defaultZeroTickCheckPeriod
		}

		ticker := time.NewTicker(checkPeriod)
		defer ticker.Stop()

		var activeSince time.Time
		var consecutiveTriggers uint
		var lastObservedTickNano int64

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				now := s.now()
				sessionStartNano := s.wsSessionStartUnixNano.Load()
				// 場外・登録銘柄なし・再接続フロー実行中（WS未接続）は監視をスキップ
				if !isActiveTSEMarketHours(now) || !s.hasRegisteredSymbols() || sessionStartNano == 0 {
					activeSince = time.Time{}
					continue
				}

				lastNano := s.lastTickUnixNano.Load()
				if lastNano > lastObservedTickNano {
					lastObservedTickNano = lastNano
					consecutiveTriggers = 0
				}

				if activeSince.IsZero() {
					activeSince = now
					continue
				}

				// 基準時刻は max(監視開始時刻, 現WSセッション開始時刻, 最終Tick時刻)
				// これにより再接続直後の新セッションには必ず満額の猶予時間を保証する
				refTime := activeSince
				if sessionStart := time.Unix(0, sessionStartNano); sessionStart.After(refTime) {
					refTime = sessionStart
				}
				if lastNano > 0 {
					if lastTick := time.Unix(0, lastNano); lastTick.After(refTime) {
						refTime = lastTick
					}
				}

				// 連続して無音のまま再接続を繰り返す場合（祝日休場や障害継続時）は監視間隔を段階的に伸長（最大8倍）
				shift := consecutiveTriggers
				if shift > maxZeroTickBackoffShift {
					shift = maxZeroTickBackoffShift
				}
				effectiveTimeout := silentTimeout << shift

				if silentDur := now.Sub(refTime); silentDur >= effectiveTimeout {
					slog.Warn("⚠️ [ZeroTickWatchdog] ザラ場中に全銘柄でTick受信が途絶えたため、WebSocket再接続および銘柄再登録を実行します",
						slog.Duration("silent_duration", silentDur.Round(time.Second)),
						slog.Duration("threshold", effectiveTimeout.Round(time.Second)),
						slog.Uint64("consecutive_triggers", uint64(consecutiveTriggers+1)),
						slog.Time("reference_time", refTime.In(kabuJSTLocation)))
					consecutiveTriggers++
					activeSince = now
					cancelCurrentWSSession()
				}
			}
		}
	}()

	// 🔄 WebSocketの切断監視＆再接続ループ
	go func() {
		isReconnect := false
		initialBackoff := s.reconnectBackoff
		if initialBackoff <= 0 {
			initialBackoff = defaultReconnectBackoff
		}
		boardInterval := s.boardSyncInterval
		if boardInterval <= 0 {
			boardInterval = defaultBoardSyncInterval
		}
		backoff := initialBackoff

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			var pendingBoardSync []market.ResisterSymbolRequest
			if isReconnect {
				slog.Info("🔄 WebSocket disconnected. Attempting to reconnect...", slog.String("backoff", backoff.String()))
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}

				// 指数関数的バックオフ (MAX 30秒)
				backoff = backoff * 2
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}

				// 1. トークンの再取得
				slog.Info("🔄 Fetching new API Token...")
				if err := s.client.GetTokenContext(ctx); err != nil {
					slog.Error("❌ Failed to fetch new API token", slog.Any("error", err))
					continue
				}
				slog.Info("🔑 API Token successfully refreshed.")

				// 2. 登録済み銘柄の再取得・再登録
				s.regMu.RLock()
				var reqs []market.ResisterSymbolRequest
				for _, req := range s.registeredSymbols {
					reqs = append(reqs, req)
				}
				s.regMu.RUnlock()

				if len(reqs) > 0 {
					// kabuステーション側のPUSH購読状態をクリーンにリセットするため全解除を試行（失敗しても再登録は継続）
					if _, err := s.client.UnregisterSymbolAllContext(ctx); err != nil {
						slog.Warn("⚠️ Reconnect前の銘柄全解除に失敗しましたが再登録を続行します", slog.Any("error", err))
					}

					slog.Info("🔄 Re-registering symbols...", slog.Int("count", len(reqs)))
					if err := s.RegisterSymbols(ctx, reqs); err != nil {
						slog.Error("❌ Failed to re-register symbols", slog.Any("error", err))
						continue
					}
					slog.Info("✅ Registered symbols re-subscribed.")
					pendingBoardSync = reqs
				}
			}

			// 初回の接続または再接続の実行
			isReconnect = true
			sessionStartTickNano := s.lastTickUnixNano.Load()

			sessionCtx, sessionCancel := context.WithCancel(ctx)
			wsSessionMu.Lock()
			wsSessionCancel = sessionCancel
			wsSessionMu.Unlock()
			s.wsSessionStartUnixNano.Store(s.now().UnixNano())

			// 3. WS再接続をブロックせず、情報系APIレート制限（10 req/sec）を超えない間隔で非同期にREST板同期を行う
			if len(pendingBoardSync) > 0 {
				go s.syncBoardsAsync(sessionCtx, pendingBoardSync, boardInterval)
			}

			err := s.wsClient.Listen(sessionCtx, rawCh)

			s.wsSessionStartUnixNano.Store(0)
			wsSessionMu.Lock()
			wsSessionCancel = nil
			wsSessionMu.Unlock()
			sessionCancel()

			if err != nil {
				if ctx.Err() != nil {
					// 親contextが終了した場合はループを抜ける
					return
				}
				// 直前のセッションで1件でもTickを受信できていればバックオフを初期化する
				// （連続して無音のまま再接続を繰り返す場合はバックオフを維持して過剰リトライを防止）
				if s.lastTickUnixNano.Load() > sessionStartTickNano {
					backoff = initialBackoff
				}
				if errors.Is(err, context.Canceled) {
					slog.Warn("🔄 WebSocket session canceled for forced reconnect")
				} else {
					slog.Error("❌ WebSocket Listen returned error", slog.Any("error", err))
				}
			} else {
				// 正常にListenが終了した場合（contextキャンセル等を除き通常はエラーで戻るはずだが）バックオフをリセット
				backoff = initialBackoff
			}
		}
	}()
}

// syncBoardsAsync は再接続後に情報系APIレート制限（10 req/sec）を守りつつ、
// WebSocket受信をブロックせずに DataPool を REST /board で補完同期します。
func (s *MarketGateway) syncBoardsAsync(ctx context.Context, reqs []market.ResisterSymbolRequest, interval time.Duration) {
	slog.Info("🔄 Synchronizing DataPool via REST API (async, rate-limited)...", slog.Int("count", len(reqs)))
	for i, req := range reqs {
		if i > 0 && interval > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
		if ctx.Err() != nil {
			return
		}
		reqCtx, cancel := context.WithTimeout(ctx, defaultBoardSyncReqTimeout)
		board, err := s.client.GetBoardForExchangeContext(reqCtx, req.Symbol, s.toBaseKabuExchageType(req.Exchange))
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("⚠️ Failed to fetch board via REST for sync", slog.String("symbol", req.Symbol), slog.Any("error", err))
			continue
		}
		if board != nil {
			t := s.toTick(*board)
			// 非同期REST取得中にWS側が先に新しいTickを受信済みなら、古いスナップショットでの巻き戻し（出来高二重計上等）を防ぐ
			latest := s.dataPool.GetState(req.Symbol).LatestTick
			if t.TradingVolume < latest.TradingVolume ||
				(!latest.CurrentPriceTime.IsZero() && !t.CurrentPriceTime.After(latest.CurrentPriceTime)) {
				continue
			}
			s.dataPool.PushTick(t)
		}
	}
	slog.Info("✅ Completed async DataPool sync via REST API", slog.Int("count", len(reqs)))
}

func (s *MarketGateway) toTick(msg api.BoardResponse) tick.Tick {
	sellBoard := []tick.Quote{
		{Price: msg.Sell1.Price, Qty: msg.Sell1.Qty},
		{Price: msg.Sell2.Price, Qty: msg.Sell2.Qty},
		{Price: msg.Sell3.Price, Qty: msg.Sell3.Qty},
		{Price: msg.Sell4.Price, Qty: msg.Sell4.Qty},
		{Price: msg.Sell5.Price, Qty: msg.Sell5.Qty},
		{Price: msg.Sell6.Price, Qty: msg.Sell6.Qty},
		{Price: msg.Sell7.Price, Qty: msg.Sell7.Qty},
		{Price: msg.Sell8.Price, Qty: msg.Sell8.Qty},
		{Price: msg.Sell9.Price, Qty: msg.Sell9.Qty},
		{Price: msg.Sell10.Price, Qty: msg.Sell10.Qty},
	}
	buyBoard := []tick.Quote{
		{Price: msg.Buy1.Price, Qty: msg.Buy1.Qty},
		{Price: msg.Buy2.Price, Qty: msg.Buy2.Qty},
		{Price: msg.Buy3.Price, Qty: msg.Buy3.Qty},
		{Price: msg.Buy4.Price, Qty: msg.Buy4.Qty},
		{Price: msg.Buy5.Price, Qty: msg.Buy5.Qty},
		{Price: msg.Buy6.Price, Qty: msg.Buy6.Qty},
		{Price: msg.Buy7.Price, Qty: msg.Buy7.Qty},
		{Price: msg.Buy8.Price, Qty: msg.Buy8.Qty},
		{Price: msg.Buy9.Price, Qty: msg.Buy9.Qty},
		{Price: msg.Buy10.Price, Qty: msg.Buy10.Qty},
	}

	return tick.NewTick(
		msg.Symbol,
		msg.CurrentPrice,
		msg.VWAP,
		msg.TradingVolume,
		msg.CurrentPriceTime,
		tick.FirstQuote{
			Price: msg.Sell1.Price,
			Qty:   msg.Sell1.Qty,
			Time:  msg.Sell1.Time,
			Sign:  msg.Sell1.Sign,
		},
		tick.FirstQuote{
			Price: msg.Buy1.Price,
			Qty:   msg.Buy1.Qty,
			Time:  msg.Buy1.Time,
			Sign:  msg.Buy1.Sign,
		},
		sellBoard,
		buyBoard,
		s.toPriceStatus(msg.CurrentPriceStatus),
		s.toPriceChangeStatus(msg.CurrentPriceChangeStatus),
		msg.OpeningPrice,
		msg.PreviousClose,
		msg.TradingValue,
		msg.MarketOrderSellQty,
		msg.MarketOrderBuyQty,
		msg.OverSellQty,
		msg.UnderBuyQty,
	)
}

func (m *MarketGateway) RegisterSymbol(ctx context.Context, req market.ResisterSymbolRequest) error {
	return m.RegisterSymbols(ctx, []market.ResisterSymbolRequest{req})
}

func (m *MarketGateway) RegisterSymbols(ctx context.Context, reqs []market.ResisterSymbolRequest) error {
	if len(reqs) == 0 {
		return nil
	}

	m.regMu.Lock()
	for _, req := range reqs {
		m.registeredSymbols[req.Symbol] = req
	}
	m.regMu.Unlock()

	// 0. チャネルマップの初期化
	m.chMu.Lock()
	for _, req := range reqs {
		if _, exists := m.tickChannels[req.Symbol]; !exists {
			m.tickChannels[req.Symbol] = make(chan tick.Tick, 1000)
			m.orderChannels[req.Symbol] = make(chan order.Orders, 1000)
		}
	}
	m.chMu.Unlock()

	// 50銘柄ずつバッチ処理
	const batchSize = 50
	for i := 0; i < len(reqs); i += batchSize {
		end := i + batchSize
		if end > len(reqs) {
			end = len(reqs)
		}

		batch := reqs[i:end]
		clientReq := api.RegisterSymbolRequest{
			Symbols: make([]api.RegisterSymbolsItem, 0, len(batch)),
		}

		for _, req := range batch {
			clientReq.Symbols = append(clientReq.Symbols, api.RegisterSymbolsItem{
				Symbol:   req.Symbol,
				Exchange: m.toBaseKabuExchageType(req.Exchange),
			})
		}

		_, err := m.client.RegisterSymbolContext(ctx, clientReq)
		if err != nil {
			return fmt.Errorf("銘柄一括登録失敗 (batch %d-%d): %w", i, end, err)
		}
		slog.Info("✅ 銘柄一括登録完了",
			slog.Int("registered", end),
			slog.Int("total", len(reqs)),
			slog.Int("batch_size", len(batch)),
		)

		// レート制限（秒間上限）を考慮し、複数バッチある場合は少し待機
		if end < len(reqs) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(1 * time.Second):
			}
		}
	}

	return nil
}

func (m *MarketGateway) GetSymbol(ctx context.Context, symbolCode string, exchange order.ExchangeMarket) (symbol.Symbol, error) {
	resp, err := m.client.GetSymbolContext(ctx, symbolCode, m.toBaseKabuExchageType(exchange))
	if err != nil {
		return symbol.Symbol{}, fmt.Errorf("銘柄情報取得失敗: %w", err)
	}

	prg, err := strconv.Atoi(resp.PriceRangeGroup)
	if err != nil {
		return symbol.Symbol{}, fmt.Errorf("PriceRangeGroupの数値変換失敗 (%s): %w", resp.PriceRangeGroup, err)
	}
	return symbol.Symbol{
		Code:            resp.Symbol,
		Name:            resp.SymbolName,
		PriceRangeGroup: symbol.PriceRangeGroup(prg),
	}, nil
}

func (m *MarketGateway) UnregisterSymbolAll(ctx context.Context) error {
	_, err := m.client.UnregisterSymbolAllContext(ctx)
	if err != nil {
		return fmt.Errorf("銘柄登録全解除失敗: %w", err)
	}
	m.regMu.Lock()
	clear(m.registeredSymbols)
	m.regMu.Unlock()
	return nil
}

func (m *MarketGateway) toMarketExchageType(exchange api.ExchageType) order.ExchangeMarket {
	switch exchange {
	case api.EXCHANGE_TYPE_TOSHO:
		return order.EXCHANGE_TOSHO
	case api.EXCHANGE_TYPE_TOSHO_PLS:
		return order.EXCHANGE_TOSHO_PLUS
	case api.EXCHANGE_TYPE_TOSHO_SOR:
		return order.EXCHANGE_SOR
	}
	return order.EXCHANGE_SOR
}

func (m *MarketGateway) toKabuExchageType(exchange order.ExchangeMarket) api.ExchageType {
	switch exchange {
	case order.EXCHANGE_TOSHO:
		return api.EXCHANGE_TYPE_TOSHO
	case order.EXCHANGE_TOSHO_PLUS:
		return api.EXCHANGE_TYPE_TOSHO_PLS
	case order.EXCHANGE_SOR:
		return api.EXCHANGE_TYPE_TOSHO_SOR
	}
	return api.EXCHANGE_TYPE_TOSHO_SOR
}

func (m *MarketGateway) toBaseKabuExchageType(exchange order.ExchangeMarket) api.ExchageType {
	switch exchange {
	case order.EXCHANGE_TOSHO, order.EXCHANGE_TOSHO_PLUS: // API仕様で東証+はない
		return api.EXCHANGE_TYPE_TOSHO
	case order.EXCHANGE_SOR:
		return api.EXCHANGE_TYPE_TOSHO_SOR
	}
	return api.EXCHANGE_TYPE_TOSHO_SOR
}
func (m *MarketGateway) toPriceStatus(kabuStatus int) tick.PriceStatus {
	// カブコム仕様: 1:現値, 3:寄付, 4:前引, 5:大引, 2:特別気配, 6:特成...
	// ドメイン仕様にマッピング
	switch kabuStatus {
	case 1:
		return tick.PRICE_STATUS_CURRENT
	case 3:
		return tick.PRICE_STATUS_OPENING
	case 4:
		return tick.PRICE_STATUS_PRE_CLOSE
	case 5:
		return tick.PRICE_STATUS_CLOSE
	case 2, 6, 7, 8, 9: // 特別気配系
		return tick.PRICE_STATUS_SPECIAL
	default:
		return tick.PRICE_STATUS_NONE
	}
}

func (m *MarketGateway) toPriceChangeStatus(kabuStatus string) tick.PriceChangeStatus {
	// カブコム仕様: '0000': 変わらず, '0056': 上昇, '0057': 下落...
	switch kabuStatus {
	case "0056":
		return tick.PRICE_CHANGE_UP
	case "0057":
		return tick.PRICE_CHANGE_DOWN
	case "0000":
		return tick.PRICE_CHANGE_UNCHANGED
	default:
		return tick.PRICE_CHANGE_NONE
	}
}

// parseExecutionTime はカブコムAPIが返却する多様な約定日時の文字列フォーマットに対応し、
// 正確に time.Time へ変換するための堅牢なヘルパー関数です。
func parseExecutionTime(timeStr string) time.Time {
	if timeStr == "" {
		return time.Time{}
	}

	// 1. RFC3339 形式 (例: "2020-10-23T11:21:40+09:00" や "2026-05-18T09:01:33.456+09:00")
	if t, err := time.Parse(time.RFC3339, timeStr); err == nil {
		return t
	}

	// 2. 日本国内の金融APIやシステムで頻出する各種フォーマット
	formats := []string{
		"2006/01/02 15:04:05.000",
		"2006/01/02 15:04:05",
		"2006-01-02 15:04:05.000",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"20060102150405",
	}

	// タイムゾーンが明示されない場合は、カブコムAPIの仕様に従い日本時間 (Asia/Tokyo) としてパース
	loc, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		loc = time.FixedZone("Asia/Tokyo", 9*60*60)
	}

	for _, fmtStr := range formats {
		if t, err := time.ParseInLocation(fmtStr, timeStr, loc); err == nil {
			return t
		}
	}

	return time.Time{}
}

// KabuHistoricalFeederProvider は KabuClient を利用する HistoricalFeederProvider です
type KabuHistoricalFeederProvider struct {
	client KabuClientInterface
}

var _ tick.HistoricalFeederProvider = (*KabuHistoricalFeederProvider)(nil)

func NewKabuHistoricalFeederProvider(client KabuClientInterface) *KabuHistoricalFeederProvider {
	return &KabuHistoricalFeederProvider{
		client: client,
	}
}

func (p *KabuHistoricalFeederProvider) GetFeeder(symbol string) tick.HistoricalFeeder {
	return &KabuHistoricalFeeder{
		symbol: symbol,
		client: p.client,
	}
}

// KabuHistoricalFeeder は前日終値の取得にカブコムの REST API (/board) を利用します
type KabuHistoricalFeeder struct {
	symbol string
	client KabuClientInterface
}

var _ tick.HistoricalFeeder = (*KabuHistoricalFeeder)(nil)

func (f *KabuHistoricalFeeder) FetchSMA(period int) (float64, error) {
	return 0, fmt.Errorf("SMA is not supported by KabuHistoricalFeeder")
}

func (f *KabuHistoricalFeeder) FetchPreviousClose() (float64, error) {
	slog.Info("Fetching previous close from KabuStation API", slog.String("symbol", f.symbol))
	board, err := f.client.GetBoard(f.symbol)
	if err != nil {
		return 0, fmt.Errorf("failed to fetch previous close from KabuStation API: %w", err)
	}
	if board == nil {
		return 0, fmt.Errorf("failed to fetch previous close: board response is empty")
	}
	if board.PreviousClose <= 0 {
		return 0, fmt.Errorf("failed to fetch previous close: PreviousClose returned by KabuStation is invalid: %.2f", board.PreviousClose)
	}

	slog.Info("Successfully fetched previous close from KabuStation API", slog.String("symbol", f.symbol), slog.Float64("previous_close", board.PreviousClose))
	return board.PreviousClose, nil
}
