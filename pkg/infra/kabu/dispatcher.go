package kabu

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
)

// ErrDispatcherStopped は停止済みの OrderDispatcher に対してジョブが投入または保留されていた場合に返されるエラーです。
var ErrDispatcherStopped = errors.New("order dispatcher is stopped")

type OrderJob struct {
	Key         string // deduplication key (JobID)
	Symbol      string
	OrderID     string // キャンセルの場合に使用
	OrderPtr    *order.Order
	Priority    int // アクション・戦略に基づく優先度
	UpdateCount int
	RequestedAt time.Time
	ResultChan  chan order.OrderResult // 追加: 結果を返すためのチャネル
}

// Sender は Dispatcher が実際に発注・キャンセルを実行するためのインターフェースです
type Sender interface {
	SendOrderRaw(ctx context.Context, input order.SendOrderInput) (*order.Order, error)
	CancelOrderRaw(ctx context.Context, orderID string) error
}

const (
	defaultDispatchMinInterval = 100 * time.Millisecond // 秒間10発注制限
	inFlightDedupeWindow       = 15 * time.Second       // APIタイムアウト(10秒)より長い安全マージンを確保
	maxPriorityUpdateBoost     = 9                      // Entry(10)がExit(20)を、Exit(20)がCancel(30)を追い越さない上限
)

// OrderDispatcher は秒間発注制限を維持しながら優先度順に発注を配信するインフラ層の門番です
type OrderDispatcher struct {
	sender        Sender
	pendingJobs   []*OrderJob
	inFlightKeys  map[string]time.Time
	completedKeys map[string]time.Time
	notifyCh      chan struct{}
	minInterval   time.Duration
	started       bool
	stopped       bool
	jobMu         sync.Mutex
}

func NewOrderDispatcher(sender Sender) *OrderDispatcher {
	return &OrderDispatcher{
		sender:        sender,
		pendingJobs:   make([]*OrderJob, 0),
		inFlightKeys:  make(map[string]time.Time),
		completedKeys: make(map[string]time.Time),
		notifyCh:      make(chan struct{}, 1),
		minInterval:   defaultDispatchMinInterval,
	}
}

// Start はディスパッチワーカーを起動します（冪等：2回目以降の呼び出しは無視されます）。
func (d *OrderDispatcher) Start(ctx context.Context) {
	d.jobMu.Lock()
	if d.started {
		d.jobMu.Unlock()
		return
	}
	d.started = true
	d.jobMu.Unlock()
	go d.dispatchWorker(ctx)
}

// IsStarted はディスパッチワーカーが一度でも起動されたかどうかを返します（停止後も true を返します）。
func (d *OrderDispatcher) IsStarted() bool {
	d.jobMu.Lock()
	defer d.jobMu.Unlock()
	return d.started
}

// IsStopped はディスパッチワーカーが終了済みかどうかを返します。
func (d *OrderDispatcher) IsStopped() bool {
	d.jobMu.Lock()
	defer d.jobMu.Unlock()
	return d.stopped
}

func (d *OrderDispatcher) markStoppedAndDrain() {
	d.jobMu.Lock()
	d.stopped = true
	pending := d.pendingJobs
	d.pendingJobs = nil
	d.jobMu.Unlock()

	for _, job := range pending {
		job.ResultChan <- order.OrderResult{
			Symbol:  job.Symbol,
			OrderID: job.OrderID,
			Order:   job.OrderPtr,
			Error:   ErrDispatcherStopped,
		}
		close(job.ResultChan)
	}
}

func (d *OrderDispatcher) Submit(jobID string, symbol string, ord *order.Order, cancelID string, priority int) <-chan order.OrderResult {
	resCh := make(chan order.OrderResult, 1)

	d.jobMu.Lock()
	defer d.jobMu.Unlock()

	if d.stopped {
		resCh <- order.OrderResult{
			Symbol:  symbol,
			OrderID: cancelID,
			Order:   ord,
			Error:   ErrDispatcherStopped,
		}
		close(resCh)
		return resCh
	}

	now := time.Now()

	// 1. 同一キーが現在 API 送信中 (In-Flight) の場合は二重送信を厳格に遮断
	if jobID != "" {
		if inFlightSince, exists := d.inFlightKeys[jobID]; exists {
			// APIタイムアウト(10s)＋マージン(15s)以内は In-Flight 中として重複排除
			if now.Sub(inFlightSince) < inFlightDedupeWindow {
				resCh <- order.OrderResult{
					Symbol: symbol,
					Order:  ord,
					Error:  fmt.Errorf("%w: identical order/job is already in-flight (%s)", order.ErrOrderSkipped, jobID),
				}
				close(resCh)
				return resCh
			}
		}

		// 2. 直近 (1秒以内) に同一キーが送信完了したばかりの場合の連射（リバウンド）を防止
		if completedAt, exists := d.completedKeys[jobID]; exists {
			if now.Sub(completedAt) < 1*time.Second {
				resCh <- order.OrderResult{
					Symbol: symbol,
					Order:  ord,
					Error:  fmt.Errorf("%w: identical order/job completed recently (%s)", order.ErrOrderSkipped, jobID),
				}
				close(resCh)
				return resCh
			}
		}
	}

	requestedAt := now
	updateCount := 0

	// 同じ jobID の既存ジョブを探して上書き（古い方をエラーでクローズして削除）
	for i, old := range d.pendingJobs {
		if old.Key == jobID {
			requestedAt = old.RequestedAt
			updateCount = old.UpdateCount + 1

			old.ResultChan <- order.OrderResult{
				Symbol: old.Symbol,
				Order:  old.OrderPtr,
				Error:  fmt.Errorf("%w: order overwritten in dispatch queue", order.ErrDispatchQueueBypass),
			}
			close(old.ResultChan)
			d.pendingJobs = append(d.pendingJobs[:i], d.pendingJobs[i+1:]...)
			break
		}
	}

	if ord == nil && cancelID == "" {
		close(resCh)
		return resCh
	}

	var jobOrder *order.Order
	if ord != nil {
		// 呼び出し元の *order.Order とインフラ層の非同期実行でポインタを共有しないようディープコピーする
		jobOrder = ord.Clone()
	}

	d.pendingJobs = append(d.pendingJobs, &OrderJob{
		Key:         jobID,
		Symbol:      symbol,
		OrderID:     cancelID,
		OrderPtr:    jobOrder,
		Priority:    priority,
		UpdateCount: updateCount,
		RequestedAt: requestedAt,
		ResultChan:  resCh,
	})
	if d.notifyCh != nil {
		select {
		case d.notifyCh <- struct{}{}:
		default:
		}
	}
	return resCh
}

func (d *OrderDispatcher) hasPendingJobs() bool {
	d.jobMu.Lock()
	defer d.jobMu.Unlock()
	return len(d.pendingJobs) > 0
}

func (d *OrderDispatcher) dispatchWorker(ctx context.Context) {
	defer d.markStoppedAndDrain()

	minInterval := d.minInterval
	if minInterval <= 0 {
		minInterval = defaultDispatchMinInterval
	}

	cleanupTicker := time.NewTicker(10 * time.Second)
	defer cleanupTicker.Stop()

	var (
		lastDispatch time.Time
		paceTimer    *time.Timer
		paceCh       <-chan time.Time
	)
	stopPaceTimer := func() {
		if paceTimer != nil {
			if !paceTimer.Stop() {
				select {
				case <-paceTimer.C:
				default:
				}
			}
			paceTimer = nil
			paceCh = nil
		}
	}
	defer stopPaceTimer()

	armPaceTimer := func(wait time.Duration) {
		stopPaceTimer()
		paceTimer = time.NewTimer(wait)
		paceCh = paceTimer.C
	}

	tryDispatch := func() {
		if !d.hasPendingJobs() {
			return
		}
		if !lastDispatch.IsZero() {
			if elapsed := time.Since(lastDispatch); elapsed < minInterval {
				armPaceTimer(minInterval - elapsed)
				return
			}
		}
		job := d.pickBestJob()
		if job == nil {
			return
		}
		lastDispatch = time.Now()
		go d.executeJob(ctx, job)
		if d.hasPendingJobs() {
			armPaceTimer(minInterval)
		}
	}

	// Start 前に既に積まれていたジョブがあれば即座に処理する
	tryDispatch()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-cleanupTicker.C:
			d.cleanupStaleKeys(now)
		case <-d.notifyCh:
			tryDispatch()
		case <-paceCh:
			paceTimer = nil
			paceCh = nil
			tryDispatch()
		}
	}
}

func (d *OrderDispatcher) cleanupStaleKeys(now time.Time) {
	d.jobMu.Lock()
	defer d.jobMu.Unlock()
	for k, t := range d.completedKeys {
		if now.Sub(t) > 30*time.Second {
			delete(d.completedKeys, k)
		}
	}
	for k, t := range d.inFlightKeys {
		if now.Sub(t) > 30*time.Second {
			delete(d.inFlightKeys, k)
		}
	}
}

func (d *OrderDispatcher) pickBestJob() *OrderJob {
	d.jobMu.Lock()
	defer d.jobMu.Unlock()

	if len(d.pendingJobs) == 0 {
		return nil
	}

	bestIdx := 0
	jobScore := func(j *OrderJob) int {
		boost := j.UpdateCount
		if boost > maxPriorityUpdateBoost {
			boost = maxPriorityUpdateBoost
		}
		return j.Priority + boost
	}
	for i := 1; i < len(d.pendingJobs); i++ {
		scoreI := jobScore(d.pendingJobs[i])
		scoreBest := jobScore(d.pendingJobs[bestIdx])
		if scoreI > scoreBest {
			bestIdx = i
		} else if scoreI == scoreBest {
			if d.pendingJobs[i].RequestedAt.Before(d.pendingJobs[bestIdx].RequestedAt) {
				bestIdx = i
			}
		}
	}

	best := d.pendingJobs[bestIdx]
	d.pendingJobs = append(d.pendingJobs[:bestIdx], d.pendingJobs[bestIdx+1:]...)

	if best.Key != "" {
		d.inFlightKeys[best.Key] = time.Now()
	}

	return best
}

func (d *OrderDispatcher) executeJob(ctx context.Context, job *OrderJob) {
	var finalized bool
	// ResultChan への送信（待機ゴルーチンの起床）より前に inFlightKeys / completedKeys を確定させ、
	// 失敗直後の即時リトライと inFlightKeys 削除のスケジューリング競合を防ぐ（happens-before 保証）。
	finalize := func(succeeded bool) {
		if finalized {
			return
		}
		finalized = true
		if job.Key != "" {
			d.jobMu.Lock()
			delete(d.inFlightKeys, job.Key)
			// 送信に成功したジョブのみ1秒間のリバウンド抑止（completedKeys）を記録する。
			// 一時エラー時に記録するとキャンセル再試行やIFD子注文リトライまで ErrOrderSkipped で握り潰されるのを防ぐ。
			if succeeded {
				d.completedKeys[job.Key] = time.Now()
			}
			d.jobMu.Unlock()
		}
	}
	defer close(job.ResultChan)
	defer finalize(false)

	apiCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if job.OrderID != "" {
		err := d.sender.CancelOrderRaw(apiCtx, job.OrderID)
		finalize(err == nil)
		job.ResultChan <- order.OrderResult{
			Symbol:  job.Symbol,
			OrderID: job.OrderID,
			Error:   err,
		}
		return
	}

	if job.OrderPtr != nil {
		updatedOrder, err := d.sender.SendOrderRaw(apiCtx, order.SendOrderInput{Order: job.OrderPtr})
		if err != nil {
			finalize(false)
			job.ResultChan <- order.OrderResult{
				Symbol: job.Symbol,
				Order:  job.OrderPtr,
				Error:  err,
			}
			return
		}
		// 指針: 内部の状態を更新
		*job.OrderPtr = *updatedOrder
		finalize(true)
		job.ResultChan <- order.OrderResult{
			Symbol:  job.Symbol,
			OrderID: updatedOrder.ID,
			Order:   job.OrderPtr,
		}
	}
}

// CancelPendingJob は指定された orderID を持つ送信前ジョブをキューから見つけて削除し、
// そのジョブの ResultChan に上書きキャンセルエラーを送ってクローズします。
// 削除に成功した場合は true を返します。
func (d *OrderDispatcher) CancelPendingJob(orderID string) bool {
	d.jobMu.Lock()
	defer d.jobMu.Unlock()

	for i, job := range d.pendingJobs {
		if job.OrderPtr != nil && job.OrderPtr.ID == orderID {
			job.ResultChan <- order.OrderResult{
				Symbol: job.Symbol,
				Order:  job.OrderPtr,
				Error:  fmt.Errorf("%w: order canceled in dispatch queue", order.ErrDispatchQueueBypass),
			}
			close(job.ResultChan)
			d.pendingJobs = append(d.pendingJobs[:i], d.pendingJobs[i+1:]...)
			return true
		}
	}
	return false
}
