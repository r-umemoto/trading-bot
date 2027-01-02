package sniper

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/position"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper/brain"
	"github.com/r-umemoto/trading-bot/pkg/domain/sniper/strategy"
	"github.com/r-umemoto/trading-bot/pkg/domain/symbol"
	"github.com/r-umemoto/trading-bot/pkg/domain/tick"
)

// ReportableTarget はレポート出力の対象となるエンティティのインターフェースです。
type ReportableTarget interface {
	GetID() string
	GetSymbolCode() string
	GetStrategyName() string
}

// Observation は SniperNest が観測し、整理した「現在の事実」です。
// Sniper はこれを受け取って判断を下します。
type Observation struct {
	Tick         tick.Tick
	Positions    position.Positions
	ActiveOrders []*order.Order
}

// FireAction はスナイパーの意思決定と、実行すべきアクションのペアです。
type FireAction struct {
	SniperID string
	Bullet   Bullet
}

// SniperNest は特定の銘柄（Symbol）におけるスナイパーたちを束ねるドメイン集約（Aggregate Root）です。
// 子コンポーネント（OrderTracker, PositionTracker, PerformanceTracker, CooldownTracker）をオーケストレートし、銘柄ごとの取引状態を保護します。
type SniperNest struct {
	SymbolCode   string
	Detail       symbol.Symbol // 銘柄情報
	snipers      []*Sniper
	orders       *OrderTracker
	positions    *PositionTracker
	performance  *PerformanceTracker
	cooldowns    *CooldownTracker
	Logger       *slog.Logger
	mu           sync.Mutex
	lastTickTime time.Time        // 🌟 最新のシミュレーション時刻を保存（エラー発生時の時間軸統一用）
	clockFunc    func() time.Time // バックテスト時のみシミュレーション時計を注入（本番は nil -> time.Now()）
}

func NewSniperNest(code string, detail symbol.Symbol, snipers []*Sniper, logger *slog.Logger) *SniperNest {
	if logger == nil {
		logger = slog.Default()
	}
	positions := NewPositionTracker(logger)
	return &SniperNest{
		SymbolCode:  code,
		Detail:      detail,
		snipers:     snipers,
		orders:      NewOrderTracker(positions, logger),
		positions:   positions,
		performance: NewPerformanceTracker(),
		cooldowns:   NewCooldownTracker(),
		Logger:      logger,
	}
}

// GetSymbolCodes は対象の全銘柄コードのリストを返します。
func (n *SniperNest) GetSymbolCodes() []string {
	return []string{n.SymbolCode}
}

// HandleTick は時価（Tick）の更新を受け取り、配下の全スナイパーのターゲットポジションを集約調停（相殺・ドテン自動執行）します。
func (n *SniperNest) HandleTick(t tick.Tick) []FireAction {
	return n.handleTickAggregated(t)
}

func (n *SniperNest) evaluateSyntheticFills(s *Sniper, t tick.Tick) {
	policy := s.ExecutionPolicy
	if policy == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()

	activeOrders := n.orders.GetActive(s.ID)
	for _, curr := range activeOrders {
		if !curr.IsEligibleForSyntheticFill() {
			continue
		}

		policy.UpdateState(curr, t)

		if policy.ShouldReset(curr, t) {
			curr.ResetSynthetic()
			fmt.Printf("🔄 [%s] 価格が離れたため疑似約定ステータスをリセットしました: %s\n", curr.Symbol, curr.ID)
			continue
		}

		if curr.IsFillExpected() {
			if policy.ShouldTimeout(curr, t) {
				curr.MarkAsTimedOut()
				fmt.Printf("💔 [%s] 疑似約定がタイムアウトしました: %s\n", curr.Symbol, curr.ID)
			}
			continue
		}

		if policy.ShouldFill(curr, t) {
			curr.MarkAsFillExpected(t.CurrentPriceTime)
			fmt.Printf("⚡ [%s] 疑似約定を検知しました: %s (Price: %f, Tick: %f)\n", curr.Symbol, curr.ID, curr.OrderPrice, t.Price)
		}
	}
}

// cancelActiveEntries は指定スナイパーの未約定新規エントリー注文をキャンセルします。
// targetAction が空文字以外の場合は、その売買方向（ACTION_BUY / ACTION_SELL）の注文のみを対象とします。
func (n *SniperNest) cancelActiveEntries(sniperID string, targetAction order.Action, now time.Time) []FireAction {
	n.mu.Lock()
	defer n.mu.Unlock()

	var acts []FireAction
	stats := n.orders.GetInflightStats(sniperID)
	for _, o := range stats.ActiveOrders {
		if o == nil || !o.CanCancel() || o.CashMargin != order.CASH_MARGIN_MARGIN_ENTRY {
			continue
		}
		if targetAction != "" && o.Action != targetAction {
			continue
		}
		o.ToCancelSent()
		o.CancelSentAt = now
		acts = append(acts, FireAction{
			SniperID: sniperID,
			Bullet:   CancelBullet{OrderID: o.ID},
		})
	}
	return acts
}

type sniperEval struct {
	sniper *Sniper
	target strategy.TargetPosition
	obs    Observation
}

func (n *SniperNest) fireTarget(s *Sniper, obs Observation, target strategy.TargetPosition) []FireAction {
	var acts []FireAction
	bullet := n.ReconcileTarget(s.ID, obs.Tick, target, s.Exchange, s.MarginTradeType, s.AccountType, s.ExecutionPolicy)
	if bullet != nil {
		if ordBullet, ok := bullet.(OrderBullet); ok {
			n.AddOrder(s.ID, ordBullet.Order)
			acts = append(acts, FireAction{
				SniperID: s.ID,
				Bullet:   OrderBullet{Order: ordBullet.Order.Clone()},
			})
		} else {
			acts = append(acts, FireAction{SniperID: s.ID, Bullet: bullet})
		}
	}
	return acts
}

// allocateAndFireDominant は、ネット目標数量 (netBudget) を上限枠として優勢方向のスナイパーへ配分し、
// 超過エントリー注文のキャンセルおよび目標ポジションの調停・発注を行います。
func (n *SniperNest) allocateAndFireDominant(evals []sniperEval, isLongSide bool, netBudget float64, now time.Time) []FireAction {
	var acts []FireAction
	remaining := netBudget

	holdMatches := func(h float64) bool {
		if isLongSide {
			return h > 0
		}
		return h < 0
	}
	targetMatches := func(tp strategy.TargetPosition) bool {
		if isLongSide {
			return tp.IsLong()
		}
		return tp.IsShort()
	}

	dominantAction := order.ACTION_BUY
	flatReason := "NET_OFFSET_FLAT_LONG"
	scaleDownReason := "NET_OFFSET_SCALE_DOWN_LONG"
	cancelReason := "NET_OFFSET_CANCEL_LONG"
	sign := 1.0
	if !isLongSide {
		dominantAction = order.ACTION_SELL
		flatReason = "NET_OFFSET_FLAT_SHORT"
		scaleDownReason = "NET_OFFSET_SCALE_DOWN_SHORT"
		cancelReason = "NET_OFFSET_CANCEL_SHORT"
		sign = -1.0
	}

	holdQtys := make([]float64, len(evals))
	for i, ev := range evals {
		holdQtys[i] = n.HoldQty(ev.sniper.ID)
	}

	allocated := make([]float64, len(evals))
	eligible := make([]bool, len(evals))

	// パス1: 既存保有スナイパーの「保有維持分」のみを優先配分する（追加の買い増し・売り増し希望で他保有者の枠を奪わない）
	for i, ev := range evals {
		if !holdMatches(holdQtys[i]) {
			continue
		}
		eligible[i] = true
		if targetMatches(ev.target) {
			keep := math.Min(ev.target.AbsQty(), math.Abs(holdQtys[i]))
			alloc := math.Min(keep, remaining)
			allocated[i] = alloc
			remaining -= alloc
		}
	}

	// パス2: 残枠を既存保有スナイパーの追加希望分および未保有スナイパーの新規希望分へ配分する
	for i, ev := range evals {
		if !targetMatches(ev.target) {
			continue
		}
		eligible[i] = true
		extraWant := ev.target.AbsQty() - allocated[i]
		if extraWant <= 0 {
			continue
		}
		alloc := math.Min(extraWant, remaining)
		allocated[i] += alloc
		remaining -= alloc
	}

	for i, ev := range evals {
		if !eligible[i] {
			// 優勢方向の保有も希望もないスナイパーに前Tickの未約定エントリーが残っていればキャンセルする
			acts = append(acts, n.cancelActiveEntries(ev.sniper.ID, dominantAction, now)...)
			continue
		}

		hAbs := math.Abs(holdQtys[i])
		alloc := allocated[i]
		adjTarget := ev.target

		if holdMatches(holdQtys[i]) {
			// これ以上の積み増し枠がない場合は、同方向の未約定エントリー（買い増し・売り増し注文）をキャンセルする
			if hAbs >= alloc {
				acts = append(acts, n.cancelActiveEntries(ev.sniper.ID, dominantAction, now)...)
			}
			if !targetMatches(ev.target) {
				// スナイパー自身が手仕舞い(0)を要求している場合はその指定を尊重し、反対方向への反転要求なら一旦フラット化
				if ev.target.Qty != 0 {
					adjTarget = strategy.TargetPosition{
						Qty:       0,
						Price:     0,
						OrderType: order.ORDER_TYPE_MARKET,
						Reason:    flatReason,
					}
				}
			} else {
				want := ev.target.AbsQty()
				if alloc < want && hAbs > alloc {
					// ネット上限キャップにより既存建玉の縮小・全決済が必要な場合は成行返済で確実に解消する
					reason := scaleDownReason
					if alloc == 0 {
						reason = flatReason
					}
					adjTarget = strategy.TargetPosition{
						Qty:       sign * alloc,
						Price:     0,
						OrderType: order.ORDER_TYPE_MARKET,
						Reason:    reason,
					}
				} else {
					adjTarget.Qty = sign * alloc
				}
			}
		} else {
			if alloc == 0 {
				adjTarget = strategy.TargetPosition{
					Qty:       0,
					Price:     0,
					OrderType: order.ORDER_TYPE_MARKET,
					Reason:    cancelReason,
				}
			} else {
				adjTarget.Qty = sign * alloc
			}
		}

		acts = append(acts, n.fireTarget(ev.sniper, ev.obs, adjTarget)...)
	}
	return acts
}

// handleTickAggregated は真のターゲットポジション集約（相殺・ドテン自動執行）ロジックです。
// 全スナイパーの希望数量を集約し、反対建玉が存在する場合は即座に相殺決済を行います。
func (n *SniperNest) handleTickAggregated(t tick.Tick) []FireAction {
	var evals []sniperEval
	totalTargetQty := 0.0

	var longSniper, shortSniper *Sniper
	var longObs, shortObs Observation

	for _, s := range n.snipers {
		if s.GetLifecycle() == LifecycleStopped {
			continue
		}

		n.evaluateSyntheticFills(s, t)

		obs := n.PrepareObservation(s.ID, t)
		virtualPos := s.CalculateVirtualPosition(obs.Positions, obs.ActiveOrders)

		input := strategy.StrategyInput{
			Position:   virtualPos,
			LatestTick: obs.Tick,
		}

		target := s.Evaluate(input)
		evals = append(evals, sniperEval{
			sniper: s,
			target: target,
			obs:    obs,
		})
		totalTargetQty += target.Qty

		if target.IsLong() {
			longSniper = s
			longObs = obs
		} else if longSniper == nil && strings.Contains(s.ID, "long") {
			longSniper = s
			longObs = obs
		}

		if target.IsShort() {
			shortSniper = s
			shortObs = obs
		} else if shortSniper == nil && strings.Contains(s.ID, "short") {
			shortSniper = s
			shortObs = obs
		}
	}

	// 物理確定建玉
	physicalHoldQty := n.positions.HoldQty()

	cancelActiveEntries := func(sniperID string, targetAction order.Action) []FireAction {
		return n.cancelActiveEntries(sniperID, targetAction, t.CurrentPriceTime)
	}

	var actions []FireAction

	// 🌟 全スナイパーの集約目標 (totalTargetQty) に基づく調停
	switch {
	case totalTargetQty > 0:
		// 【ロング優勢】ショート建玉があればまずドテン相殺決済（建玉解消までロング発注は待機）
		hasShortHold := physicalHoldQty < 0
		if !hasShortHold {
			for _, ev := range evals {
				if n.HoldQty(ev.sniper.ID) < 0 {
					hasShortHold = true
					break
				}
			}
		}
		if hasShortHold {
			var offsetActions []FireAction
			for _, ev := range evals {
				if n.HoldQty(ev.sniper.ID) < 0 {
					offsetActions = append(offsetActions, n.fireTarget(ev.sniper, ev.obs, strategy.TargetPosition{
						Qty:       0,
						Price:     0,
						OrderType: order.ORDER_TYPE_MARKET,
						Reason:    "NET_OFFSET_EXIT_SHORT",
					})...)
				}
				offsetActions = append(offsetActions, cancelActiveEntries(ev.sniper.ID, order.ACTION_SELL)...)
			}
			if len(offsetActions) > 0 {
				return offsetActions
			}
			if shortSniper != nil {
				return n.fireTarget(shortSniper, shortObs, strategy.TargetPosition{
					Qty:       0,
					Price:     0,
					OrderType: order.ORDER_TYPE_MARKET,
					Reason:    "NET_OFFSET_EXIT_SHORT",
				})
			}
			return nil
		}
		// 反対方向（売り新規）の未約定エントリー注文をキャンセル（スナイパーID名に依存せず注文方向で判定）
		for _, ev := range evals {
			actions = append(actions, cancelActiveEntries(ev.sniper.ID, order.ACTION_SELL)...)
		}
		// ネット目標数量 (totalTargetQty) を上限として各ロングスナイパーへ配分して発注・維持
		actions = append(actions, n.allocateAndFireDominant(evals, true, totalTargetQty, t.CurrentPriceTime)...)

	case totalTargetQty < 0:
		// 【ショート優勢】ロング建玉があればまずドテン相殺決済（建玉解消までショート発注は待機）
		hasLongHold := physicalHoldQty > 0
		if !hasLongHold {
			for _, ev := range evals {
				if n.HoldQty(ev.sniper.ID) > 0 {
					hasLongHold = true
					break
				}
			}
		}
		if hasLongHold {
			var offsetActions []FireAction
			for _, ev := range evals {
				if n.HoldQty(ev.sniper.ID) > 0 {
					offsetActions = append(offsetActions, n.fireTarget(ev.sniper, ev.obs, strategy.TargetPosition{
						Qty:       0,
						Price:     0,
						OrderType: order.ORDER_TYPE_MARKET,
						Reason:    "NET_OFFSET_EXIT_LONG",
					})...)
				}
				offsetActions = append(offsetActions, cancelActiveEntries(ev.sniper.ID, order.ACTION_BUY)...)
			}
			if len(offsetActions) > 0 {
				return offsetActions
			}
			if longSniper != nil {
				return n.fireTarget(longSniper, longObs, strategy.TargetPosition{
					Qty:       0,
					Price:     0,
					OrderType: order.ORDER_TYPE_MARKET,
					Reason:    "NET_OFFSET_EXIT_LONG",
				})
			}
			return nil
		}
		// 反対方向（買い新規）の未約定エントリー注文をキャンセル（スナイパーID名に依存せず注文方向で判定）
		for _, ev := range evals {
			actions = append(actions, cancelActiveEntries(ev.sniper.ID, order.ACTION_BUY)...)
		}
		// ネット目標数量 (|totalTargetQty|) を上限として各ショートスナイパーへ配分して発注・維持
		actions = append(actions, n.allocateAndFireDominant(evals, false, math.Abs(totalTargetQty), t.CurrentPriceTime)...)

	default:
		// 【中立・手仕舞い（Target = 0）】建玉があれば決済、未約定エントリーは全キャンセル
		for _, ev := range evals {
			hQty := n.HoldQty(ev.sniper.ID)
			if hQty > 0 {
				actions = append(actions, n.fireTarget(ev.sniper, ev.obs, strategy.TargetPosition{
					Qty:       0,
					Price:     0,
					OrderType: order.ORDER_TYPE_MARKET,
					Reason:    "NET_OFFSET_FLAT_LONG",
				})...)
			} else if hQty < 0 {
				actions = append(actions, n.fireTarget(ev.sniper, ev.obs, strategy.TargetPosition{
					Qty:       0,
					Price:     0,
					OrderType: order.ORDER_TYPE_MARKET,
					Reason:    "NET_OFFSET_FLAT_SHORT",
				})...)
			}
			actions = append(actions, cancelActiveEntries(ev.sniper.ID, "")...)
		}
	}

	return actions
}

// ForceExit は PositionCleaner 等による一括強制決済の前段として、配下の全スナイパーのTick評価を即座に完全停止します。
func (n *SniperNest) ForceExit() {
	for _, s := range n.snipers {
		s.ForceExit()
	}
}

// OrderlyExit は配下の全スナイパーを撤退中（LifecycleExiting）に遷移させ、次回Tickで保有建玉を成行手仕舞いさせます。
func (n *SniperNest) OrderlyExit() {
	for _, s := range n.snipers {
		s.OrderlyExit()
	}
}

// GetSymbolCode は対象の銘柄コードを返します。
func (n *SniperNest) GetSymbolCode() string {
	return n.SymbolCode
}

func cloneOrderSlice(orders []*order.Order) []*order.Order {
	if len(orders) == 0 {
		return nil
	}
	res := make([]*order.Order, len(orders))
	for i, o := range orders {
		res[i] = o.Clone()
	}
	return res
}

// GetActiveOrders は配下の全スナイパーが追跡中の未完了注文を集約して返します（Data Race防止のためスナップショットを返却）。
func (n *SniperNest) GetActiveOrders() []*order.Order {
	n.mu.Lock()
	defer n.mu.Unlock()
	return cloneOrderSlice(n.orders.GetAllActive())
}

// SetClock は注文照合・墓標タイムアウト判定に使用する時計関数を注入します（バックテスト用）。
// 未設定（nil）の場合は本番用に time.Now() を使用します。
func (n *SniperNest) SetClock(fn func() time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.clockFunc = fn
}

func (n *SniperNest) orderClockLocked() time.Time {
	if n.clockFunc != nil {
		if t := n.clockFunc(); !t.IsZero() {
			return t
		}
	}
	return time.Now()
}

// UpdateOrders は注文・約定レポートをもとに、内部の状態を更新します。
func (n *SniperNest) UpdateOrders(report order.Orders) {
	n.mu.Lock()
	now := n.orderClockLocked()
	n.mu.Unlock()
	n.Update(report, now)
}

// ReconcilePositions は取引所から直接取得した実建玉一覧をもとに、メモリ上の建玉状態を自己修復・同期します。
func (n *SniperNest) ReconcilePositions(actualPositions []position.Position) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.positions.Reconcile(n.SymbolCode, actualPositions)

	// 🌟 野良建玉（取引所から直接復元された SniperID が空の建玉）に里親スナイパーを自動割り当て
	defaultLongSniper := ""
	defaultShortSniper := ""
	for _, s := range n.snipers {
		if strings.Contains(s.ID, "long") && defaultLongSniper == "" {
			defaultLongSniper = s.ID
		}
		if strings.Contains(s.ID, "short") && defaultShortSniper == "" {
			defaultShortSniper = s.ID
		}
	}
	if len(n.snipers) > 0 {
		if defaultLongSniper == "" {
			defaultLongSniper = n.snipers[0].ID
		}
		if defaultShortSniper == "" {
			defaultShortSniper = n.snipers[0].ID
		}
	}
	n.positions.AdoptOrphanPositions(defaultLongSniper, defaultShortSniper)
}

// GetPerformance は指定したスナイパーの成績を取得します。
func (n *SniperNest) GetPerformance(sniperID string) Performance {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.performance.Get(sniperID)
}

// GetUnrealizedPnL は指定したスナイパーが保有する建玉の含み損益を計算します。
func (n *SniperNest) GetUnrealizedPnL(sniperID string, currentPrice float64) float64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.positions.GetUnrealizedPnLForSniper(sniperID, currentPrice)
}

// GetExchanges はこのネスト内のスナイパーが動作する一意な取引所のリストを返します。
func (n *SniperNest) GetExchanges() []order.ExchangeMarket {
	seen := make(map[order.ExchangeMarket]bool)
	var list []order.ExchangeMarket
	for _, s := range n.snipers {
		if !seen[s.Exchange] {
			seen[s.Exchange] = true
			list = append(list, s.Exchange)
		}
	}
	return list
}

// GetReportableTargets は内部のスナイパー群を ReportableTarget インターフェースの型にキャストして返します。
func (n *SniperNest) GetReportableTargets() []ReportableTarget {
	var targets []ReportableTarget
	for _, s := range n.snipers {
		targets = append(targets, s)
	}
	return targets
}

// HasSniper は指定したスナイパーIDがこのネスト内に存在するか判定します。
func (n *SniperNest) HasSniper(sniperID string) bool {
	for _, s := range n.snipers {
		if s.ID == sniperID {
			return true
		}
	}
	return false
}

// FailSendingOrder は対象のスナイパーに発注失敗を通知します。
func (n *SniperNest) FailSendingOrder(sniperID string, ord *order.Order) {
	n.mu.Lock()
	defer n.mu.Unlock()
	tombstoneTime := n.orderClockLocked()
	if n.orders.FailOrderAt(sniperID, ord, tombstoneTime) {
		if ord.CashMargin == order.CASH_MARGIN_MARGIN_EXIT {
			errTime := n.lastTickTime
			if errTime.IsZero() {
				errTime = time.Now()
			}
			n.cooldowns.TriggerWithTime(sniperID, errTime)
		}
	}
}

// FailCancelingOrder はキャンセル送信失敗時に CANCEL_SENT 状態をロールバックし、注文スタックを防ぎます。
func (n *SniperNest) FailCancelingOrder(sniperID string, orderID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.orders.FailCancel(sniperID, orderID) {
		n.Logger.Warn("↩️ [CANCEL_ROLLBACK] キャンセル送信失敗のため注文ステータスを WAITING にロールバックしました",
			slog.String("symbol", n.SymbolCode),
			slog.String("sniper", sniperID),
			slog.String("orderID", orderID),
		)
	}
}

// DestroySendingOrder は対象のスナイパーから注文を即座に完全抹消します（確定失敗用）
func (n *SniperNest) DestroySendingOrder(sniperID string, ord *order.Order) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.orders.DestroyOrder(sniperID, ord)
}

// HandleOrderRejection は発注が取引所で拒絶された際のクリーンアップを行います
func (n *SniperNest) HandleOrderRejection(sniperID string, ord *order.Order, err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.orders.DestroyOrder(sniperID, ord)

	// 建玉強制削除は、「決済指定内容に誤りがある（取引所にその建玉IDが実在しない）エラー」の時のみ行う。
	var rejectErr order.RejectError
	isPosMissing := errors.As(err, &rejectErr) && rejectErr.IsPositionMissing()
	if ord.CashMargin == order.CASH_MARGIN_MARGIN_EXIT {
		if isPosMissing && ord.Request != nil && len(ord.Request.ClosePositions) > 0 {
			for _, cp := range ord.Request.ClosePositions {
				n.positions.RemovePosition(cp.HoldID)
			}
		} else if !isPosMissing {
			// 建玉拘束解除待ち（HTTP 400 1009001 等）による一時的な返済拒絶で毎Tick連射しないよう
			// 1秒間の返済クールダウンを発動する
			errTime := n.lastTickTime
			if errTime.IsZero() {
				errTime = time.Now()
			}
			n.cooldowns.TriggerWithTime(sniperID, errTime)
		}
	}
}

// UpdateOrderID は対象のスナイパーが持つ注文IDを最新に更新します。
func (n *SniperNest) UpdateOrderID(sniperID string, ord *order.Order, newID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	oldID := ord.ID
	if ord.LocalID != "" {
		oldID = ord.LocalID
	}
	n.positions.UpdateLockOrderID(oldID, newID)
	n.orders.UpdateOrderID(sniperID, ord, newID)
}

// RevertOrderStatus は注文ステータスを強制的にロールバックします（ゾンビ修復用）
func (n *SniperNest) RevertOrderStatus(sniperID string, ord *order.Order, status order.OrderStatus) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.orders.RevertOrderStatus(sniperID, ord, status)
}

// MarkOrderCancelSent は PositionCleaner 等の外部キャンセル実行後に、ドメイン本体の実注文を CANCEL_SENT に遷移させます。
func (n *SniperNest) MarkOrderCancelSent(orderID string, sentAt time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.orders.MarkOrderCancelSent(orderID, sentAt)
}

// CancelPendingOrder は未送信（IsPending）の実注文をローカルで CANCELED / CLOSED 状態に遷移させます。
func (n *SniperNest) CancelPendingOrder(orderID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.orders.CancelPendingOrder(orderID)
}

func (n *SniperNest) resolveDefaultSniperIDLocked(posAction order.Action) string {
	wantShort := (posAction == order.ACTION_SELL)
	for _, s := range n.snipers {
		if wantShort && strings.Contains(s.ID, "short") {
			return s.ID
		}
		if !wantShort && strings.Contains(s.ID, "long") {
			return s.ID
		}
	}
	if len(n.snipers) > 0 {
		return n.snipers[0].ID
	}
	return n.SymbolCode
}

// PrepareForceExitOrder は強制撤退（15:23 / シャットダウン）による成行返済注文を
// SniperNest / OrderTracker / PositionTracker の正規ルートに登録して返します。
// これにより強制決済約定時も通常取引と同様に実現損益・勝敗数・POSITION_CLOSED ログが計上されます。
func (n *SniperNest) PrepareForceExitOrder(pos position.Position, qty float64) (string, *order.Order) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if pos.Symbol != n.SymbolCode || qty <= 0 {
		return "", nil
	}

	fallbackSniperID := n.resolveDefaultSniperIDLocked(pos.Action)
	sniperID := n.positions.EnsurePositionAndGetSniperID(pos, fallbackSniperID)
	if sniperID == "" {
		sniperID = fallbackSniperID
	}

	exitAction := order.ACTION_SELL
	if pos.Action == order.ACTION_SELL {
		exitAction = order.ACTION_BUY
	}

	req := &order.OrderRequest{
		Exchange:        pos.Exchange,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: pos.TradeType,
		AccountType:     pos.AccountType,
	}
	if req.Exchange == order.EXCHANGE_NONE && len(n.snipers) > 0 {
		req.Exchange = n.snipers[0].Exchange
	}
	if req.MarginTradeType == order.TRADE_TYPE_NONE {
		req.MarginTradeType = order.TRADE_TYPE_GENERAL_DAY
	}
	if req.AccountType == order.ACCOUNT_NONE {
		req.AccountType = order.ACCOUNT_SPECIAL
	}
	if pos.ExecutionID != "" {
		req.ClosePositions = []order.ClosePosition{
			{HoldID: pos.ExecutionID, Qty: qty},
		}
	} else {
		req.ClosePositionOrder = order.CLOSE_POSITION_ASC_DAY_DEC_PL
	}

	ord := order.NewOrder(
		order.GenerateLocalID(),
		pos.Symbol,
		exitAction,
		0,
		qty,
		order.WithType(order.ORDER_TYPE_MARKET),
		order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
		order.WithRequest(req),
		order.WithReason("FORCE_EXIT"),
	)
	ord.CreatedAt = n.orderClockLocked()
	ord.ToPending()

	n.addOrderLocked(sniperID, ord)
	return sniperID, ord.Clone()
}

func (n *SniperNest) addOrderLocked(sniperID string, ord *order.Order) {
	n.orders.Add(sniperID, ord)
	if ord.CashMargin == order.CASH_MARGIN_MARGIN_EXIT && ord.Request != nil {
		_ = n.positions.LockPositions(ord.ID, ord.Request.ClosePositions)
	}
}

// AddOrder は新規注文を追跡対象に追加します。
func (n *SniperNest) AddOrder(sniperID string, ord *order.Order) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.addOrderLocked(sniperID, ord)
}

// GetSniperActiveOrders は特定のスナイパーのアクティブな注文リストを返します（Data Race防止のためスナップショットを返却）。
func (n *SniperNest) GetSniperActiveOrders(sniperID string) []*order.Order {
	n.mu.Lock()
	defer n.mu.Unlock()
	return cloneOrderSlice(n.orders.GetActive(sniperID))
}

// HoldQty は特定のスナイパーの物理保有数量を返します。
func (n *SniperNest) HoldQty(sniperID string) float64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	if sniperID != "" {
		return n.positions.HoldQtyForSniper(sniperID)
	}
	return n.positions.HoldQty()
}

func reportContainsID(report order.Orders, id string) bool {
	for _, ext := range report.Orders {
		if ext.ID == id {
			return true
		}
	}
	return false
}

func (n *SniperNest) applyExecution(sniperID string, exec order.Execution, action order.Action, parentOrder *order.Order) {
	if n.orders.IsExecutionProcessed(exec.ID) {
		return
	}
	n.orders.MarkExecutionProcessed(exec.ID)

	n.positions.ApplyExecution(sniperID, n.Detail.Code, exec, action, parentOrder, func(targetSniperID string, pnl float64) {
		n.performance.RecordPnL(targetSniperID, pnl)
	})
}

// Update は API からの注文レポートを受け取り、内部の「事実」を更新します。
func (n *SniperNest) Update(report order.Orders, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.orders.Update(report, n.Detail, now, func(sniperID string, exec order.Execution, action order.Action, orderCreatedAt time.Time, parentOrder *order.Order) {
		n.applyExecution(sniperID, exec, action, parentOrder)
	})
}

// PrepareObservation は最新の Tick をもとに、指定した Sniper に渡すためのスナップショットを作成します。
func (n *SniperNest) PrepareObservation(sniperID string, t tick.Tick) Observation {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.lastTickTime = t.CurrentPriceTime // 🌟 最新 of simulation time

	activeOrders := n.orders.PrepareActiveOrders(sniperID)
	allPos := n.positions.GetCopy()
	var posCopy []position.Position
	for _, p := range allPos {
		if sniperID == "" || p.SniperID == sniperID || p.SniperID == "" {
			posCopy = append(posCopy, p)
		}
	}

	return Observation{
		Tick:         t,
		Positions:    posCopy,
		ActiveOrders: cloneOrderSlice(activeOrders),
	}
}

func (n *SniperNest) getCommittedPositionLocked(sniperID string) CommittedPosition {
	physicalQty := n.positions.HoldQtyForSniper(sniperID)
	orderQty := n.orders.SignedQty(sniperID)

	return CommittedPosition{
		TotalQty: physicalQty + orderQty,
	}
}

func (n *SniperNest) getTotalCommittedPositionLocked() CommittedPosition {
	physicalQty := n.positions.HoldQty()
	orderQty := n.orders.TotalSignedQty()

	return CommittedPosition{
		TotalQty: physicalQty + orderQty,
	}
}

// GetCommittedPosition は物理確定建玉とアクティブ注文から、市場に既にコミットしている執行中・約定済みポジションを計算して返します
func (n *SniperNest) GetCommittedPosition(sniperID string) CommittedPosition {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.getCommittedPositionLocked(sniperID)
}

// GetTotalCommittedPosition は物理確定建玉とネスト全体の全アクティブ注文からコミット中ポジションを計算して返します
func (n *SniperNest) GetTotalCommittedPosition() CommittedPosition {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.getTotalCommittedPositionLocked()
}

func (n *SniperNest) ReconcileTarget(
	sniperID string,
	t tick.Tick,
	target strategy.TargetPosition,
	exchange order.ExchangeMarket,
	marginType order.MarginTradeType,
	accountType order.AccountType,
	policy strategy.ExecutionPolicy,
) Bullet {
	n.mu.Lock()
	defer n.mu.Unlock()

	now := t.CurrentPriceTime
	if now.IsZero() {
		now = time.Now()
	}

	if target.Price > 0 {
		target.Price = n.Detail.RoundPrice(target.Price)
	}
	if target.HasIfDone && target.ExitPrice > 0 {
		target.ExitPrice = n.Detail.RoundPrice(target.ExitPrice)
	}

	// --- 1. インフライト注文の分類と集計 ---
	stats := n.orders.GetInflightStats(sniperID)

	// キャンセル送信中の注文がある場合は、その確定を待つため新規発注をブロック
	if len(stats.CancelingOrders) > 0 {
		return nil
	}

	// 物理確定建玉と市場コミット中ポジション（CommittedPosition）の取得（スナイパー単位で分離）
	physicalHoldQty := n.positions.HoldQtyForSniper(sniperID)
	committedPos := n.getCommittedPositionLocked(sniperID)

	// ポジション反転の安全弁:
	// 反対ポジションを持つ場合は、両建てを防ぐため一旦全決済（Target=0）を優先する（エンティティの執行ポリシー）
	effectiveTarget := target
	if committedPos.RequiresReversal(target) {
		effectiveTarget = strategy.TargetPosition{
			Qty:       0,
			Price:     0,
			OrderType: order.ORDER_TYPE_MARKET,
			Reason:    target.Reason,
		}
	}
	effectiveTargetQty := effectiveTarget.Qty

	// --- 2. 矛盾注文のキャンセル処理 ---
	for _, o := range stats.ActiveOrders {
		if o == nil || !o.CanCancel() {
			continue
		}
		shouldCancel := false

		// もし戦略が自前のキャンセルロジック（CancelChecker）を持っているなら、それを最優先する
		var s *Sniper
		for _, sniper := range n.snipers {
			if sniper.ID == sniperID {
				s = sniper
				break
			}
		}
		if s != nil {
			if checker, isChecker := s.Strategy.(strategy.CancelChecker); isChecker {
				shouldCancel = checker.ShouldCancel(strategy.StrategyInput{
					Position:   strategy.Position{Qty: committedPos.TotalQty},
					LatestTick: t,
				}, o)
				goto afterCheck
			}
		}

		if effectiveTarget.IsLong() {
			if (o.Action == order.ACTION_SELL && o.CashMargin == order.CASH_MARGIN_MARGIN_ENTRY) ||
				(o.Action == order.ACTION_BUY && o.CashMargin == order.CASH_MARGIN_MARGIN_EXIT) {
				shouldCancel = true
			}
		} else if effectiveTarget.IsShort() {
			if (o.Action == order.ACTION_BUY && o.CashMargin == order.CASH_MARGIN_MARGIN_ENTRY) ||
				(o.Action == order.ACTION_SELL && o.CashMargin == order.CASH_MARGIN_MARGIN_EXIT) {
				shouldCancel = true
			}
		} else {
			if o.CashMargin == order.CASH_MARGIN_MARGIN_ENTRY {
				shouldCancel = true
			} else if effectiveTarget.OrderType == order.ORDER_TYPE_MARKET && !o.IsMarket() {
				shouldCancel = true
			}
		}

	afterCheck:
		if shouldCancel {
			fmt.Printf("🔄 [%s] 目標ポジション変更により矛盾注文(%s)をキャンセルします [Status:%v, Target:%f]\n",
				n.Detail.Code, o.ID, o.Status(), effectiveTargetQty)
			if o.InternalState() != order.STATE_PREPARING {
				o.ToCancelSent()
				o.CancelSentAt = now
			}
			return CancelBullet{OrderID: o.ID}
		}
	}

	// --- 3. 目標方向に基づくアクション・口座区分の決定と差分計算 ---
	var action order.Action
	var cashMargin order.CashMarginType
	var desiredQty float64

	if effectiveTarget.IsLong() {
		if physicalHoldQty > effectiveTarget.Qty {
			// ロング建玉が目標を超過しているため、一部返済売り（ポジション縮小）
			action = order.ACTION_SELL
			cashMargin = order.CASH_MARGIN_MARGIN_EXIT
			desiredQty = physicalHoldQty - effectiveTarget.Qty
		} else if physicalHoldQty < 0 {
			// ショート建玉が残っているため返済買い
			action = order.ACTION_BUY
			cashMargin = order.CASH_MARGIN_MARGIN_EXIT
			desiredQty = math.Abs(physicalHoldQty)
		} else {
			// 新規買い（エントリーまたは買い増し）
			action = order.ACTION_BUY
			cashMargin = order.CASH_MARGIN_MARGIN_ENTRY
			desiredQty = effectiveTarget.AbsQty()
		}
	} else if effectiveTarget.IsShort() {
		if physicalHoldQty < effectiveTarget.Qty {
			// ショート建玉が目標を超過しているため、一部返済買い（ポジション縮小）
			action = order.ACTION_BUY
			cashMargin = order.CASH_MARGIN_MARGIN_EXIT
			desiredQty = math.Abs(physicalHoldQty) - effectiveTarget.AbsQty()
		} else if physicalHoldQty > 0 {
			// ロング建玉が残っているため返済売り
			action = order.ACTION_SELL
			cashMargin = order.CASH_MARGIN_MARGIN_EXIT
			desiredQty = physicalHoldQty
		} else {
			// 新規売り（エントリーまたは売り増し）
			action = order.ACTION_SELL
			cashMargin = order.CASH_MARGIN_MARGIN_ENTRY
			desiredQty = effectiveTarget.AbsQty()
		}
	} else {
		// 目標ノーポジ（手仕舞い決済）
		if physicalHoldQty > 0 {
			action = order.ACTION_SELL
			cashMargin = order.CASH_MARGIN_MARGIN_EXIT
			desiredQty = physicalHoldQty
		} else if physicalHoldQty < 0 {
			action = order.ACTION_BUY
			cashMargin = order.CASH_MARGIN_MARGIN_EXIT
			desiredQty = math.Abs(physicalHoldQty)
		} else {
			// 物理建玉も0、目標も0（未約定注文の整理はセクション2で完了済み）
			return nil
		}
	}

	gap := committedPos.GapTo(effectiveTarget)
	absGap := math.Abs(gap)

	// 同方向かつ同口座区分の進行中注文があるか確認
	var matchingOrder *order.Order
	for _, o := range stats.ActiveOrders {
		if o == nil {
			continue
		}
		if o.Action == action && o.CashMargin == cashMargin {
			if o.InternalState() == order.STATE_PREPARING {
				matchingOrder = o
				break
			}
			matchingOrder = o
		}
	}

	// 期待される注文内容を定義
	// 契約: IFD (HasIfDone / ExitPrice / ExitOrderType / ExitReason) は新規エントリー注文専用。
	// 返済注文（手仕舞い・縮小・ドテンフラット化）単体を発注する際は effectiveTarget の価格・種別・理由を一貫して使用する。
	var desiredPrice float64
	var desiredOrderType order.OrderType
	var desiredReason string

	if cashMargin == order.CASH_MARGIN_MARGIN_EXIT {
		desiredPrice = effectiveTarget.Price
		desiredOrderType = effectiveTarget.OrderType
		desiredReason = effectiveTarget.Reason
		// 戦略が手仕舞い時に OrderType を省略（Price=0, OrderType=0）した場合は成行返済へ正規化し、
		// 本番 API での「注文種別が不正です」拒絶やバックテストでの0円指値約定との乖離を防ぐ。
		if desiredOrderType == 0 && desiredPrice == 0 {
			desiredOrderType = order.ORDER_TYPE_MARKET
		}
	} else {
		desiredPrice = effectiveTarget.Price
		desiredOrderType = effectiveTarget.OrderType
		desiredReason = effectiveTarget.Reason
		// 既存のエントリー注文があり、かつターゲット価格が 0 (HOLDなど) の場合は、
		// 既存注文の価格とタイプを引き継ぐことで、不要なキャンセルを防ぐ。
		// ただし明示的な成行エントリー（ORDER_TYPE_MARKET）への切替時は引き継がない。
		if matchingOrder != nil && matchingOrder.CashMargin == order.CASH_MARGIN_MARGIN_ENTRY &&
			effectiveTarget.Price == 0 && effectiveTarget.OrderType != order.ORDER_TYPE_MARKET {
			desiredPrice = matchingOrder.OrderPrice
			desiredOrderType = matchingOrder.Type
		}
	}

	var desiredTradeType brain.TradeType
	if cashMargin == order.CASH_MARGIN_MARGIN_EXIT {
		desiredTradeType = brain.TradeExit
	} else {
		desiredTradeType = brain.TradeEntry
	}

	desiredSignal := brain.Signal{
		Action:    brain.Action(action),
		TradeType: desiredTradeType,
		Quantity:  desiredQty,
		Price:     desiredPrice,
		OrderType: desiredOrderType,
		Reason:    desiredReason,
	}

	// ギャップが極小で、かつ既存注文の更新も必要ない場合は早期リターン
	if absGap < 1.0 {
		if matchingOrder == nil {
			return nil
		}

		isIdentical := matchingOrder.Action == action &&
			matchingOrder.Type == desiredSignal.OrderType &&
			matchingOrder.OrderQty == desiredSignal.Quantity &&
			(matchingOrder.OrderPrice == desiredSignal.Price || (math.IsNaN(matchingOrder.OrderPrice) && math.IsNaN(desiredSignal.Price))) &&
			matchingOrder.CashMargin == cashMargin

		if isIdentical || policy.IsOrderDesired(matchingOrder, desiredSignal, n.Detail) {
			return nil
		}
	}

	// 目標価格が NaN の場合は、新規発注や既存注文の上書きを行わない（ガードレール）
	if math.IsNaN(desiredSignal.Price) {
		return nil
	}

	// 返済エラー時のクールダウン
	isExit := (cashMargin == order.CASH_MARGIN_MARGIN_EXIT)
	if isExit && n.cooldowns.IsCoolingDown(sniperID, now) {
		n.Logger.Warn("⏳ 前回の返済エラーから1秒未満のため、返済注文の発注を一時見合わせます（建玉反映待ち）",
			slog.String("symbol", n.Detail.Code),
		)
		return nil
	}

	if matchingOrder != nil {
		isIdentical := matchingOrder.Action == action &&
			matchingOrder.Type == desiredSignal.OrderType &&
			matchingOrder.OrderQty == desiredSignal.Quantity &&
			(matchingOrder.OrderPrice == desiredSignal.Price || (math.IsNaN(matchingOrder.OrderPrice) && math.IsNaN(desiredSignal.Price))) &&
			matchingOrder.CashMargin == cashMargin

		if isIdentical || policy.IsOrderDesired(matchingOrder, desiredSignal, n.Detail) {
			return nil
		}

		fmt.Printf("🔄 [%s] 目標値変更により、既存注文(%s)を上書きします [Status:%v, OldQty:%f, NewQty:%f, OldPrice:%f, NewPrice:%f]\n",
			n.Detail.Code, matchingOrder.ID, matchingOrder.Status(),
			matchingOrder.OrderQty, desiredQty, matchingOrder.OrderPrice, desiredPrice)

		if !matchingOrder.CanCancel() {
			// API送信中やキャンセル送信中のため、安全のため完了するまで上書きを保留する
			return nil
		}

		matchingOrder.ToCancelSent()
		matchingOrder.CancelSentAt = now
		return CancelBullet{OrderID: matchingOrder.ID}
	}

	// 🌟 新規発注・重複返済の安全弁（Inflight Guard）:
	// 取引所での受付・約定および建玉同期が完了するまで、多重発注や重複返済を厳格に保留・防止する。
	isExitOrder := (cashMargin == order.CASH_MARGIN_MARGIN_EXIT)

	for _, o := range stats.ActiveOrders {
		if o == nil || o.IsCompleted() {
			continue
		}

		if isExitOrder {
			// 【返済注文の発注時】
			// 既に未完了の返済注文が存在する場合のみ、二重返済防止のため保留する。
			// （新規注文のスタックや未約定によって手仕舞い返済が阻害されるのを防ぐ）
			if o.CashMargin == order.CASH_MARGIN_MARGIN_EXIT {
				return nil
			}
		} else {
			// 【新規エントリー注文の発注時】
			// 1. 送信中（PREPARING/PENDING）の注文がある場合は完了まで新規発注を保留
			if o.InternalState() == order.STATE_PREPARING || o.InternalState() == order.STATE_PENDING {
				return nil
			}
			// 2. 約定待ちの成行新規注文がある場合は多重エントリーを防止するため保留
			if o.IsMarket() && o.CashMargin == order.CASH_MARGIN_MARGIN_ENTRY && o.CumQty < o.OrderQty {
				return nil
			}
			// 3. 決済中のポジションがある場合は新規エントリーを保留（両建て・混乱防止）
			if o.CashMargin == order.CASH_MARGIN_MARGIN_EXIT {
				return nil
			}
		}
	}

	orderQty := desiredQty
	if absGap < orderQty {
		orderQty = absGap
	}
	if isExitOrder && desiredQty > 0 && desiredQty < orderQty {
		orderQty = desiredQty
	}

	resolvedTarget := target
	resolvedTarget.Price = desiredSignal.Price
	resolvedTarget.OrderType = desiredSignal.OrderType
	resolvedTarget.Reason = desiredSignal.Reason

	entry, exit := n.buildOrderPairFromTarget(sniperID, resolvedTarget, action, orderQty, cashMargin, exchange, marginType, accountType)
	if entry == nil {
		return nil
	}
	if exit != nil {
		entry.IfDone = exit
	}

	entry.CreatedAt = now

	return OrderBullet{Order: entry}
}

func (n *SniperNest) buildOrderPairFromTarget(
	sniperID string,
	target strategy.TargetPosition,
	action order.Action,
	qty float64,
	cashMargin order.CashMarginType,
	exchange order.ExchangeMarket,
	marginType order.MarginTradeType,
	accountType order.AccountType,
) (*order.Order, *order.Order) {
	isExit := (cashMargin == order.CASH_MARGIN_MARGIN_EXIT)

	var closePositions []order.ClosePosition
	if isExit {
		closePositions, _ = n.positions.MatchPositionsToCloseForSniper(sniperID, action, qty)
		if len(closePositions) == 0 {
			// 🌟 信用返済時、ロック可能な建玉が1つもない（すべて決済中または残存ゼロ）場合は、
			// 誤って重複返済や空返済を行わないよう発注を中止する。
			return nil, nil
		}
		// 実際の返済指定合計数量（ClosePositions）と注文数量（OrderQty）を一致させる（Code 8 拒絶防止）
		var matchedQty float64
		for _, cp := range closePositions {
			matchedQty += cp.Qty
		}
		if matchedQty <= 0 {
			return nil, nil
		}
		if matchedQty < qty {
			qty = matchedQty
		}
	}

	entryReq := &order.OrderRequest{
		Exchange:        exchange,
		SecurityType:    order.SECURITY_TYPE_STOCK,
		MarginTradeType: marginType,
		AccountType:     accountType,
	}
	if isExit {
		entryReq.ClosePositions = closePositions
	}

	entry := order.NewOrder(
		order.GenerateLocalID(),
		n.Detail.Code,
		action,
		target.Price,
		qty,
		order.WithType(target.OrderType),
		order.WithCashMargin(cashMargin),
		order.WithRequest(entryReq),
		order.WithReason(target.Reason),
	)
	entry.ToPending()

	// 契約: IFD決済子注文は新規エントリー注文 (!isExit) にのみ付与可能。
	// 返済注文に IFD 子注文が誤付与されるのを構造的に遮断する。
	var exit *order.Order
	if !isExit && target.HasIfDone {
		var exitAction order.Action
		if action == order.ACTION_BUY {
			exitAction = order.ACTION_SELL
		} else {
			exitAction = order.ACTION_BUY
		}

		exitReq := &order.OrderRequest{
			Exchange:           exchange,
			SecurityType:       order.SECURITY_TYPE_STOCK,
			MarginTradeType:    marginType,
			AccountType:        accountType,
			ClosePositionOrder: order.CLOSE_POSITION_ASC_DAY_DEC_PL,
		}

		exit = order.NewOrder(
			order.GenerateLocalID(),
			n.Detail.Code,
			exitAction,
			target.ExitPrice,
			qty,
			order.WithType(target.ExitOrderType),
			order.WithCashMargin(order.CASH_MARGIN_MARGIN_EXIT),
			order.WithRequest(exitReq),
			order.WithReason(target.ExitReason),
		)
	}

	return entry, exit
}


