package kabu

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
)

const (
	defaultIFDRetryTTL       = 60 * time.Second
	defaultIFDChildRetainTTL = 30 * time.Second
)

// IFDEmulator は kabuステーションAPI のように信用返済ネイティブ IFD を持たないブローカー向けに、
// 親注文の約定（部分約定を含む）を監視して決済子注文（IfDone）を自動発火・紐付け管理するインフラコンポーネントです。
type IFDEmulator struct {
	mu                  sync.Mutex
	tracker             map[string]*order.Order          // Key: Parent Broker Order ID -> Value: Child Order Template
	childToParent       map[string]string                // Key: Child Broker Order ID -> Value: Parent Broker Order ID
	childClosePositions map[string][]order.ClosePosition // Key: Child Broker Order ID -> Value: ClosePositions specified
	firedExecutions     map[string]bool                  // Key: Execution ID -> Value: Confirmed child order sent (or in-flight)
	inFlightExecutions  map[string]bool                  // Key: Execution ID -> Value: Child order currently in-flight
	failedExecAttempts  map[string]int                   // Key: Execution ID -> Value: Consecutive failed attempts
	firstFailedAt       map[string]time.Time             // Key: Execution ID -> Value: Timestamp of first failed attempt
	completedChildSeen  map[string]time.Time             // Key: Child Broker Order ID -> Value: First completed observation time

	retryTTL       time.Duration
	childRetainTTL time.Duration
	nowFunc        func() time.Time
	disabled       bool
}

// NewIFDEmulator は新しい IFDEmulator を初期化して返します。
func NewIFDEmulator() *IFDEmulator {
	return &IFDEmulator{
		tracker:             make(map[string]*order.Order),
		childToParent:       make(map[string]string),
		childClosePositions: make(map[string][]order.ClosePosition),
		firedExecutions:     make(map[string]bool),
		inFlightExecutions:  make(map[string]bool),
		failedExecAttempts:  make(map[string]int),
		firstFailedAt:       make(map[string]time.Time),
		completedChildSeen:  make(map[string]time.Time),
		retryTTL:            defaultIFDRetryTTL,
		childRetainTTL:      defaultIFDChildRetainTTL,
	}
}

func (e *IFDEmulator) now() time.Time {
	if e.nowFunc != nil {
		return e.nowFunc()
	}
	return time.Now()
}

// Disable は強制撤退・シャットダウン開始時に新規の IFD 子注文自動発火を永続停止し、
// 未発火の親注文追跡（tracker）を即座にクリアします。
// 既に発火済みの子注文メタ情報復元と TTL 解放は継続されます。
func (e *IFDEmulator) Disable() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.disabled = true
	clear(e.tracker)
	e.mu.Unlock()
}

// RegisterParent は取引所で受付確定した親注文IDと決済子注文テンプレートをアトミックに登録します。
// SendOrderRaw の API 受付成功直後に呼び出すことで、呼び出し元 Context のキャンセル競合による登録漏れを防ぎます。
func (e *IFDEmulator) RegisterParent(parentOrderID string, childTemplate *order.Order) {
	if e == nil || parentOrderID == "" || childTemplate == nil {
		return
	}
	cloned := childTemplate.Clone()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.disabled {
		return
	}
	if e.tracker == nil {
		e.tracker = make(map[string]*order.Order)
	}
	e.tracker[parentOrderID] = cloned
}

// RestoreChildMetadata は /orders から構築したドメイン注文に対して、
// IFD 子注文としての親注文IDおよび返済建玉指定（ClosePositions）を復元します。
func (e *IFDEmulator) RestoreChildMetadata(o *order.Order) {
	if e == nil || o == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.childToParent != nil {
		if parentID, ok := e.childToParent[o.ID]; ok {
			o.ParentOrderID = parentID
		}
	}
	if e.childClosePositions != nil {
		if closePositions, ok := e.childClosePositions[o.ID]; ok {
			cpCopy := make([]order.ClosePosition, len(closePositions))
			copy(cpCopy, closePositions)
			if o.Request == nil {
				o.Request = &order.OrderRequest{}
			}
			o.Request.ClosePositions = cpCopy
		}
	}
}

// CheckAndFire は最新の注文スナップショットを検査し、未発火の親約定に対する IFD 決済子注文を自動発注します。
// また、完了済み親注文および保持期間（childRetainTTL）を経過した子注文メタ情報のメモリ解放を行います。
func (e *IFDEmulator) CheckAndFire(ctx context.Context, ords order.Orders, dispatcher *OrderDispatcher) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if len(e.tracker) == 0 && len(e.childToParent) == 0 && len(e.childClosePositions) == 0 {
		return
	}

	now := e.now()
	retainTTL := e.childRetainTTL
	if retainTTL <= 0 {
		retainTTL = defaultIFDChildRetainTTL
	}
	retryTTL := e.retryTTL
	if retryTTL <= 0 {
		retryTTL = defaultIFDRetryTTL
	}

	for _, ord := range ords.Orders {
		// 完了済みの IFD 子注文メタ情報 (childToParent / childClosePositions) の初回完了時刻を記録
		if ord.IsCompleted() {
			_, hasParent := e.childToParent[ord.ID]
			_, hasClose := e.childClosePositions[ord.ID]
			if hasParent || hasClose {
				if e.completedChildSeen == nil {
					e.completedChildSeen = make(map[string]time.Time)
				}
				if _, exists := e.completedChildSeen[ord.ID]; !exists {
					e.completedChildSeen[ord.ID] = now
				}
			}
		}

		childTemplate, tracked := e.tracker[ord.ID]
		if !tracked || childTemplate == nil || e.disabled {
			continue
		}

		for _, exec := range ord.Executions {
			if e.firedExecutions[exec.ID] || e.inFlightExecutions[exec.ID] || e.isRetryExpiredLocked(exec.ID, now, retryTTL) {
				continue
			}
			if dispatcher == nil {
				continue
			}

			fmt.Printf("⚡ [IFDEmulator] IFD部分約定を検知: 親注文(%s) 約定ID(%s) %.0f株 -> 子注文を即時発注します\n",
				ord.ID, exec.ID, exec.Qty)

			if e.firedExecutions == nil {
				e.firedExecutions = make(map[string]bool)
			}
			if e.inFlightExecutions == nil {
				e.inFlightExecutions = make(map[string]bool)
			}
			e.firedExecutions[exec.ID] = true
			e.inFlightExecutions[exec.ID] = true

			execChild := cloneChildOrderForExecution(childTemplate, ord.Request, exec)
			execID := exec.ID
			parentID := ord.ID

			// ドメイン側の返済注文と同一のジョブキー体系 ("exit_hold_<HoldID>") を使用して二重返済を防止する
			jobKey, priority := buildOrderJobKey(order.SendOrderInput{Order: execChild})

			go func(c *order.Order, pID string, eid string, jKey string, prio int) {
				resCh := dispatcher.Submit(jKey, c.Symbol, c, "", prio)
				res := <-resCh

				e.mu.Lock()
				delete(e.inFlightExecutions, eid)
				failedNow := e.now()
				if res.Error != nil {
					if isTerminalIFDError(res.Error) {
						// ドメイン返済・PositionCleanerによる上書き/重複排除、ディスパッチャ停止、
						// または取引所確定拒絶時はリトライを打ち切り、古い利確指値の再発火・API連射を防止する。
						e.firedExecutions[eid] = true
						delete(e.failedExecAttempts, eid)
						delete(e.firstFailedAt, eid)
						e.mu.Unlock()
						fmt.Printf("🛑 [IFDEmulator] 非一時エラーのため部分決済自動発注のリトライを終了します (Symbol: %s, ExecID: %s): %v\n",
							c.Symbol, eid, res.Error)
						return
					}
					delete(e.firedExecutions, eid)
					if e.failedExecAttempts == nil {
						e.failedExecAttempts = make(map[string]int)
					}
					if e.firstFailedAt == nil {
						e.firstFailedAt = make(map[string]time.Time)
					}
					if _, exists := e.firstFailedAt[eid]; !exists {
						e.firstFailedAt[eid] = failedNow
					}
					e.failedExecAttempts[eid]++
					attempts := e.failedExecAttempts[eid]
					elapsed := failedNow.Sub(e.firstFailedAt[eid])
					e.mu.Unlock()
					fmt.Printf("⚠️ [IFDEmulator] 部分決済自動発注失敗 (Symbol: %s, ExecID: %s, Attempt: %d, Elapsed: %v): %v\n",
						c.Symbol, eid, attempts, elapsed.Round(100*time.Millisecond), res.Error)
					return
				}

				e.firedExecutions[eid] = true
				delete(e.failedExecAttempts, eid)
				delete(e.firstFailedAt, eid)
				if e.childToParent == nil {
					e.childToParent = make(map[string]string)
				}
				e.childToParent[res.OrderID] = pID
				if e.childClosePositions == nil {
					e.childClosePositions = make(map[string][]order.ClosePosition)
				}
				var closePos []order.ClosePosition
				if c.Request != nil {
					closePos = make([]order.ClosePosition, len(c.Request.ClosePositions))
					copy(closePos, c.Request.ClosePositions)
				}
				e.childClosePositions[res.OrderID] = closePos
				e.mu.Unlock()
				fmt.Printf("✅ [IFDEmulator] 部分決済自動発注成功 (ID: %s, ExecID: %s)\n",
					res.OrderID, eid)
			}(execChild, parentID, execID, jobKey, priority)
		}

		// 親注文が完了し、かつ全約定分の決済発注が確定（またはリトライTTL満了）したらトラッカーから解放する
		if ord.IsCompleted() && e.allExecutionsResolvedLocked(ord, now, retryTTL) {
			delete(e.tracker, ord.ID)
			for _, exec := range ord.Executions {
				delete(e.firedExecutions, exec.ID)
				delete(e.failedExecAttempts, exec.ID)
				delete(e.firstFailedAt, exec.ID)
			}
		}
	}

	// 配信猶予期間（retainTTL）を経過した完了済み子注文は、/orders レスポンスから消えた後でも確実に解放する
	for childID, firstSeen := range e.completedChildSeen {
		if now.Sub(firstSeen) >= retainTTL {
			delete(e.childToParent, childID)
			delete(e.childClosePositions, childID)
			delete(e.completedChildSeen, childID)
		}
	}
}

func isTerminalIFDError(err error) bool {
	if errors.Is(err, order.ErrDispatchQueueBypass) ||
		errors.Is(err, order.ErrOrderSkipped) ||
		errors.Is(err, ErrDispatcherStopped) {
		return true
	}
	var rejectErr order.RejectError
	return errors.As(err, &rejectErr) && rejectErr.IsRejected()
}

func (e *IFDEmulator) isRetryExpiredLocked(execID string, now time.Time, retryTTL time.Duration) bool {
	firstFail, ok := e.firstFailedAt[execID]
	if !ok {
		return false
	}
	return now.Sub(firstFail) >= retryTTL
}

func (e *IFDEmulator) allExecutionsResolvedLocked(ord order.Order, now time.Time, retryTTL time.Duration) bool {
	for _, exec := range ord.Executions {
		if e.inFlightExecutions[exec.ID] {
			return false
		}
		if !e.firedExecutions[exec.ID] && !e.isRetryExpiredLocked(exec.ID, now, retryTTL) {
			return false
		}
	}
	return true
}

// cloneChildOrderForExecution は子注文テンプレートから特定約定に対するピンポイント返済注文を生成します。
// template.Request が nil の場合でもパニックせず親注文または安全な既定値から OrderRequest を補完します。
func cloneChildOrderForExecution(template *order.Order, parentReq *order.OrderRequest, exec order.Execution) *order.Order {
	child := order.NewOrder(
		order.GenerateLocalID(),
		template.Symbol,
		template.Action,
		template.OrderPrice,
		exec.Qty,
		order.WithType(template.Type),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithReason(template.Reason),
	)

	exchange := order.EXCHANGE_TOSHO
	securityType := order.SECURITY_TYPE_STOCK
	marginTradeType := order.TRADE_TYPE_GENERAL_DAY
	accountType := order.ACCOUNT_SPECIAL

	srcReq := template.Request
	if srcReq == nil {
		srcReq = parentReq
	}
	if srcReq != nil {
		if srcReq.Exchange != order.EXCHANGE_NONE {
			exchange = srcReq.Exchange
		}
		if srcReq.SecurityType != order.SECURITY_TYPE_NONE {
			securityType = srcReq.SecurityType
		}
		if srcReq.MarginTradeType != order.TRADE_TYPE_NONE {
			marginTradeType = srcReq.MarginTradeType
		}
		if srcReq.AccountType != order.ACCOUNT_NONE {
			accountType = srcReq.AccountType
		}
	}

	child.Request = &order.OrderRequest{
		Exchange:        exchange,
		SecurityType:    securityType,
		MarginTradeType: marginTradeType,
		AccountType:     accountType,
		ClosePositions: []order.ClosePosition{
			{
				HoldID: exec.ID,
				Qty:    exec.Qty,
			},
		},
		ClosePositionOrder: order.CLOSE_POSITION_ORDER_NONE,
	}

	return child
}
