package sniper

import (
	"log/slog"
	"sync"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/position"
)

const (
	defaultReconcileGracePeriod       = 5 * time.Second
	defaultReconcileLockProtectPeriod = 30 * time.Second
)

// PositionTracker tracks physical positions, close matching, and PnL for a symbol.
// It acts as a thread-safe repository and domain service managing a unified position pool for the nest.
type PositionTracker struct {
	mu                         sync.RWMutex
	positions                  position.Positions
	addedAt                    map[string]time.Time
	lockedAt                   map[string]time.Time // Key: OrderID -> ロック取得時刻
	knownHoldIDs               map[string]bool      // これまでに観測・約定・採用された建玉ID（分割返済時の親未着誤判定防止）
	consumedExitHoldQty        map[string]float64   // Key: orderID + "\x00" + holdID -> 当該返済注文で既に消し込み済みの数量
	reconcileGracePeriod       time.Duration
	reconcileLockProtectPeriod time.Duration
	nowFunc                    func() time.Time
	logger                     *slog.Logger
}

func NewPositionTracker(logger *slog.Logger) *PositionTracker {
	return &PositionTracker{
		positions:                  make(position.Positions, 0),
		addedAt:                    make(map[string]time.Time),
		lockedAt:                   make(map[string]time.Time),
		knownHoldIDs:               make(map[string]bool),
		consumedExitHoldQty:        make(map[string]float64),
		reconcileGracePeriod:       defaultReconcileGracePeriod,
		reconcileLockProtectPeriod: defaultReconcileLockProtectPeriod,
		nowFunc:                    time.Now,
		logger:                     logger,
	}
}

func exitHoldConsumptionKey(orderID, holdID string) string {
	return orderID + "\x00" + holdID
}

func (pt *PositionTracker) markHoldIDKnownLocked(holdID string) {
	if holdID == "" {
		return
	}
	if pt.knownHoldIDs == nil {
		pt.knownHoldIDs = make(map[string]bool)
	}
	pt.knownHoldIDs[holdID] = true
}

// SetReconcileGracePeriod は新規登録直後の建玉を Reconcile でゴースト誤消去しないための猶予期間を設定します。
func (pt *PositionTracker) SetReconcileGracePeriod(d time.Duration) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	pt.reconcileGracePeriod = d
}

// SetReconcileLockProtectPeriod はロック中建玉を Reconcile で保護する上限時間を設定します。
func (pt *PositionTracker) SetReconcileLockProtectPeriod(d time.Duration) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	pt.reconcileLockProtectPeriod = d
}

func (pt *PositionTracker) hasFreshLockLocked(p position.Position, now time.Time) bool {
	if len(p.Locks) == 0 {
		return false
	}
	if pt.reconcileLockProtectPeriod <= 0 {
		return true
	}
	for ordID := range p.Locks {
		ts, ok := pt.lockedAt[ordID]
		if !ok || now.Sub(ts) < pt.reconcileLockProtectPeriod {
			return true
		}
	}
	return false
}

func (pt *PositionTracker) now() time.Time {
	if pt.nowFunc != nil {
		return pt.nowFunc()
	}
	return time.Now()
}

func (pt *PositionTracker) pruneAddedAtLocked() {
	if len(pt.addedAt) == 0 {
		return
	}
	existing := make(map[string]bool, len(pt.positions))
	for _, p := range pt.positions {
		existing[p.ExecutionID] = true
	}
	for id := range pt.addedAt {
		if !existing[id] {
			delete(pt.addedAt, id)
		}
	}
}

func (pt *PositionTracker) ApplyExecution(sniperID string, symbolCode string, exec order.Execution, action order.Action, parentOrder *order.Order, recordPnL func(string, float64)) {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	isExit := false
	exchange := order.EXCHANGE_TOSHO
	tradeType := order.TRADE_TYPE_GENERAL_DAY
	accountType := order.ACCOUNT_SPECIAL

	if parentOrder != nil {
		isExit = (parentOrder.CashMargin == order.CASH_MARGIN_MARGIN_EXIT)
		if parentOrder.Request != nil {
			exchange = parentOrder.Request.Exchange
			tradeType = parentOrder.Request.MarginTradeType
			accountType = parentOrder.Request.AccountType
		}
	}

	if !isExit {
		if pt.addedAt == nil {
			pt.addedAt = make(map[string]time.Time)
		}
		pt.addedAt[exec.ID] = pt.now()
		pt.markHoldIDKnownLocked(exec.ID)
		pt.positions = append(pt.positions, position.Position{
			ExecutionID: exec.ID,
			SniperID:    sniperID, // 🌟 エントリー元のスナイパーIDを記録
			Symbol:      symbolCode,
			Exchange:    exchange,
			Action:      action,
			TradeType:   tradeType,
			AccountType: accountType,
			LeavesQty:   exec.Qty,
			Price:       exec.Price,
			Meta:        position.PositionMeta{EntryTime: exec.ExecutionTime},
		})
		if pt.logger != nil {
			pt.logger.Info("FILLED",
				slog.String("sniper", sniperID),
				slog.String("symbol", symbolCode),
				slog.String("action", string(action)),
				slog.Float64("qty", exec.Qty),
				slog.Float64("price", exec.Price),
				slog.String("exit_reason", func() string {
					if parentOrder != nil {
						return parentOrder.Reason
					}
					return ""
				}()),
			)
		}
	} else {
		var closePositions []order.ClosePosition
		reason := ""
		orderID := ""
		if parentOrder != nil {
			if parentOrder.Request != nil {
				closePositions = parentOrder.Request.ClosePositions
			}
			reason = parentOrder.Reason
			orderID = parentOrder.ID
		}
		pt.reducePositions(sniperID, symbolCode, exec.Qty, exec.Price, exec.ExecutionTime, closePositions, orderID, reason, recordPnL)
	}
}

func (pt *PositionTracker) reducePositions(
	sniperID string,
	symbolCode string,
	sellQty float64,
	sellPrice float64,
	sellTime time.Time,
	closePositions []order.ClosePosition,
	orderID string,
	closeReason string,
	recordPnL func(string, float64),
) {
	for _, p := range pt.positions {
		pt.markHoldIDKnownLocked(p.ExecutionID)
	}

	effectiveClosePositions := closePositions
	var beforeLeaves map[string]float64
	if orderID != "" && len(closePositions) > 0 {
		beforeLeaves = make(map[string]float64, len(pt.positions))
		for _, p := range pt.positions {
			beforeLeaves[p.ExecutionID] = p.LeavesQty
		}
		effectiveClosePositions = make([]order.ClosePosition, 0, len(closePositions))
		for _, cp := range closePositions {
			consumed := pt.consumedExitHoldQty[exitHoldConsumptionKey(orderID, cp.HoldID)]
			rem := cp.Qty - consumed
			if rem > 0 {
				effectiveClosePositions = append(effectiveClosePositions, order.ClosePosition{
					HoldID: cp.HoldID,
					Qty:    rem,
				})
			}
		}
		if len(effectiveClosePositions) == 0 {
			// この注文が指定した全 HoldID の数量は既に消し込み済みのため、
			// 空スライスを渡して Positions.Reduce の無制限 FIFO 分岐へ落下するのを防ぐ。
			return
		}
	}

	// Domain Logic Delegation (FIFO matching and reduction)
	totalTradePnL, earliestEntryTime, avgEntryPrice := pt.positions.Reduce(sellQty, sellPrice, effectiveClosePositions, orderID, func(entrySniperID string, pnl float64) {
		targetSniper := entrySniperID
		if targetSniper == "" {
			targetSniper = sniperID
		}
		if recordPnL != nil {
			recordPnL(targetSniper, pnl)
		}
	})

	if orderID != "" && len(beforeLeaves) > 0 {
		afterLeaves := make(map[string]float64, len(pt.positions))
		for _, p := range pt.positions {
			afterLeaves[p.ExecutionID] = p.LeavesQty
		}
		if pt.consumedExitHoldQty == nil {
			pt.consumedExitHoldQty = make(map[string]float64)
		}
		for holdID, prevQty := range beforeLeaves {
			closed := prevQty - afterLeaves[holdID]
			if closed > 0 {
				pt.consumedExitHoldQty[exitHoldConsumptionKey(orderID, holdID)] += closed
			}
		}
	}

	pt.pruneAddedAtLocked()

	holdTimeSec := 0.0
	if !earliestEntryTime.IsZero() && !sellTime.IsZero() {
		holdTimeSec = sellTime.Sub(earliestEntryTime).Seconds()
		if holdTimeSec < 0 {
			holdTimeSec = 0
		}
	}
	if pt.logger != nil {
		pt.logger.Info("POSITION_CLOSED",
			slog.String("sniper", sniperID),
			slog.String("symbol", symbolCode),
			slog.Float64("pnl", totalTradePnL),
			slog.Float64("entry_price", avgEntryPrice),
			slog.Float64("exit_price", sellPrice),
			slog.Float64("hold_time_sec", holdTimeSec),
			slog.String("exit_reason", closeReason),
			slog.Time("entry_time", earliestEntryTime),
			slog.Time("exit_time", sellTime),
		)
	}
}

// HoldQty returns the total physical holding quantity of this symbol pool (positive for long, negative for short).
func (pt *PositionTracker) HoldQty() float64 {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	return pt.positions.TotalHoldQty()
}

// HoldQtyForSniper returns physical holding quantity for a specific sniper.
func (pt *PositionTracker) HoldQtyForSniper(sniperID string) float64 {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	return pt.positions.TotalHoldQtyForSniper(sniperID)
}

func (pt *PositionTracker) GetUnrealizedPnL(currentPrice float64) float64 {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	return pt.positions.CalculateUnrealizedPnL(currentPrice)
}

func (pt *PositionTracker) GetUnrealizedPnLForSniper(sniperID string, currentPrice float64) float64 {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	return pt.positions.CalculateUnrealizedPnLForSniper(sniperID, currentPrice)
}

func (pt *PositionTracker) LockPositions(orderID string, closePositions []order.ClosePosition) error {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	for _, cp := range closePositions {
		if err := pt.positions.Lock(orderID, cp.HoldID, cp.Qty); err != nil {
			if pt.logger != nil {
				pt.logger.Warn("⚠️ [PositionTracker] ロック対象の建玉のロックに失敗しました",
					slog.String("orderID", orderID),
					slog.String("holdID", cp.HoldID),
					slog.String("error", err.Error()),
				)
			}
			return err
		}
	}
	if len(closePositions) > 0 {
		if pt.lockedAt == nil {
			pt.lockedAt = make(map[string]time.Time)
		}
		pt.lockedAt[orderID] = pt.now()
	}
	return nil
}

func (pt *PositionTracker) UnlockPositions(orderID string) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	pt.positions.Unlock(orderID)
	delete(pt.lockedAt, orderID)
	if orderID != "" && len(pt.consumedExitHoldQty) > 0 {
		prefix := orderID + "\x00"
		for k := range pt.consumedExitHoldQty {
			if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
				delete(pt.consumedExitHoldQty, k)
			}
		}
	}
}

func (pt *PositionTracker) UpdateLockOrderID(oldID, newID string) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	pt.positions.UpdateLockOrderID(oldID, newID)
	if pt.lockedAt != nil {
		if ts, ok := pt.lockedAt[oldID]; ok {
			delete(pt.lockedAt, oldID)
			pt.lockedAt[newID] = ts
		}
	}
	if oldID != "" && newID != "" && oldID != newID && len(pt.consumedExitHoldQty) > 0 {
		oldPrefix := oldID + "\x00"
		for k, val := range pt.consumedExitHoldQty {
			if len(k) >= len(oldPrefix) && k[:len(oldPrefix)] == oldPrefix {
				holdID := k[len(oldPrefix):]
				delete(pt.consumedExitHoldQty, k)
				pt.consumedExitHoldQty[exitHoldConsumptionKey(newID, holdID)] += val
			}
		}
	}
}

func (pt *PositionTracker) HasPosition(holdID string) bool {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	for _, p := range pt.positions {
		if p.ExecutionID == holdID {
			return true
		}
	}
	return false
}

// EnsurePositionAndGetSniperID は指定された実建玉がメモリ上に未登録であれば採用・登録した上で、
// その建玉を保有するスナイパーIDを返します（強制撤退注文のドメイン正規ルート紐付け用）。
func (pt *PositionTracker) EnsurePositionAndGetSniperID(pos position.Position, fallbackSniperID string) string {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	if pos.ExecutionID != "" {
		for i := range pt.positions {
			if pt.positions[i].ExecutionID == pos.ExecutionID {
				if pt.positions[i].SniperID == "" && fallbackSniperID != "" {
					pt.positions[i].SniperID = fallbackSniperID
				}
				pt.markHoldIDKnownLocked(pos.ExecutionID)
				return pt.positions[i].SniperID
			}
		}
		adopted := pos.Clone()
		if adopted.SniperID == "" {
			adopted.SniperID = fallbackSniperID
		}
		if pt.addedAt == nil {
			pt.addedAt = make(map[string]time.Time)
		}
		pt.addedAt[adopted.ExecutionID] = pt.now()
		pt.markHoldIDKnownLocked(adopted.ExecutionID)
		pt.positions = append(pt.positions, adopted)
		return adopted.SniperID
	}

	return fallbackSniperID
}

// WasPositionKnown は指定 holdID の建玉が現在保有中、または過去にこのトラッカーで登録・採用・決済済みかを返します。
func (pt *PositionTracker) WasPositionKnown(holdID string) bool {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	if pt.knownHoldIDs[holdID] {
		return true
	}
	for _, p := range pt.positions {
		if p.ExecutionID == holdID {
			return true
		}
	}
	return false
}

func (pt *PositionTracker) MatchPositionsToClose(action order.Action, qty float64) ([]order.ClosePosition, order.ClosePositionOrder) {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	return pt.positions.MatchToClose(action, qty)
}

func (pt *PositionTracker) MatchPositionsToCloseForSniper(sniperID string, action order.Action, qty float64) ([]order.ClosePosition, order.ClosePositionOrder) {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	return pt.positions.MatchToCloseForSniper(sniperID, action, qty)
}

func (pt *PositionTracker) GetCopy() []position.Position {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	posCopy := make([]position.Position, len(pt.positions))
	for i, p := range pt.positions {
		posCopy[i] = p.Clone()
	}
	return posCopy
}

// RemovePosition removes a specific position by holdID from the symbol pool (used for reconciliation on definitive reject).
func (pt *PositionTracker) RemovePosition(holdID string) {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	var newPositions []position.Position
	for _, p := range pt.positions {
		if p.ExecutionID == holdID {
			if pt.logger != nil {
				pt.logger.Warn("❌ [PositionTracker] 取引所拒絶によりメモリ上の建玉を強制抹消しました",
					slog.String("holdID", holdID),
					slog.Float64("qty", p.LeavesQty),
				)
			}
			continue
		}
		newPositions = append(newPositions, p)
	}
	pt.positions = newPositions
	delete(pt.addedAt, holdID)
}

// Reconcile は取引所に実在する建玉リストとメモリ上の建玉リストを突き合わせ、
// 未追跡の野良建玉があれば自動登録し、取引所ですでに消失したゴースト建玉があれば消去します。
func (pt *PositionTracker) Reconcile(symbolCode string, actualPositions []position.Position) {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	// 該当銘柄の実建玉マップを作成
	actualMap := make(map[string]position.Position)
	for _, p := range actualPositions {
		if p.Symbol == symbolCode {
			actualMap[p.ExecutionID] = p
			pt.markHoldIDKnownLocked(p.ExecutionID)
		}
	}
	for _, p := range pt.positions {
		pt.markHoldIDKnownLocked(p.ExecutionID)
	}

	now := pt.now()

	// 1. メモリ上に存在するが、取引所にもう存在しないゴースト建玉を消去
	var activePositions []position.Position
	for _, p := range pt.positions {
		if actual, exists := actualMap[p.ExecutionID]; exists {
			// 返済注文でロック中（保護上限時間内）の建玉は OrderTracker.Update の約定消し込み（Reduce）との
			// 二重減算を防ぐため、LeavesQty を直接上書きしない
			if !pt.hasFreshLockLocked(p, now) {
				p.LeavesQty = actual.LeavesQty
			}
			p.HoldQty = actual.HoldQty
			activePositions = append(activePositions, p)
		} else {
			// 1) 登録直後の建玉は /positions 反映ラグやスナップショット取得中の約定による誤消去を防ぐため猶予期間内は保持
			inGrace := false
			if pt.reconcileGracePeriod > 0 && pt.addedAt != nil {
				if trackedAt, ok := pt.addedAt[p.ExecutionID]; ok && now.Sub(trackedAt) < pt.reconcileGracePeriod {
					inGrace = true
				}
			}
			// 2) 返済注文でロック中（保護上限時間内）の建玉は OrderTracker.Update が約定適用・PnL計上を完了するまで保持
			if inGrace || pt.hasFreshLockLocked(p, now) {
				activePositions = append(activePositions, p)
				continue
			}

			delete(pt.addedAt, p.ExecutionID)
			for ordID := range p.Locks {
				delete(pt.lockedAt, ordID)
			}
			if pt.logger != nil {
				pt.logger.Info("🧹 [GHOST_POSITION_CLEARED] 取引所ですでに決済済みの建玉をメモリから消去しました",
					slog.String("symbol", symbolCode),
					slog.String("holdID", p.ExecutionID),
					slog.Float64("qty", p.LeavesQty),
				)
			}
		}
	}

	// 2. 取引所に実在するが、Botのメモリに登録されていない野良建玉（未追跡建玉）を復旧・登録
	memMap := make(map[string]bool)
	for _, p := range activePositions {
		memMap[p.ExecutionID] = true
	}

	for holdID, act := range actualMap {
		if !memMap[holdID] {
			activePositions = append(activePositions, act)
			if pt.logger != nil {
				pt.logger.Warn("🚨 [ORPHAN_POSITION_ADOPTED] 取引所に実在する未追跡建玉を検知し、Botの管理下に自動復旧しました",
					slog.String("symbol", symbolCode),
					slog.String("holdID", holdID),
					slog.String("action", string(act.Action)),
					slog.Float64("qty", act.LeavesQty),
					slog.Float64("price", act.Price),
				)
			}
		}
	}

	pt.positions = activePositions
}

// AdoptOrphanPositions は SniperID が空の野良建玉に、指定されたデフォルトスナイパーを割り当てます。
func (pt *PositionTracker) AdoptOrphanPositions(defaultLongSniper, defaultShortSniper string) {
	pt.mu.Lock()
	defer pt.mu.Unlock()

	for i := range pt.positions {
		if pt.positions[i].SniperID == "" {
			if pt.positions[i].Action == order.ACTION_SELL {
				pt.positions[i].SniperID = defaultShortSniper
			} else {
				pt.positions[i].SniperID = defaultLongSniper
			}
			if pt.logger != nil {
				pt.logger.Info("🏠 [ORPHAN_ASSIGNED] 野良建玉に親スナイパーを紐付けました",
					slog.String("holdID", pt.positions[i].ExecutionID),
					slog.String("sniper", pt.positions[i].SniperID),
					slog.Float64("qty", pt.positions[i].LeavesQty),
				)
			}
		}
	}
}
