package sniper

import (
	"log/slog"
	"strings"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/domain/order"
	"github.com/r-umemoto/trading-bot/pkg/domain/symbol"
)

type tombstoneEntry struct {
	ord       *order.Order
	deletedAt time.Time
}

type pendingExecEntry struct {
	sniperID       string
	execution      *order.Execution
	action         order.Action
	orderCreatedAt time.Time
	parentOrder    *order.Order
}

// OrderTracker handles active orders, tombstones recovery, and execution deduplication.
//
// DESIGN DECISION:
// Although storing order status (activeOrders, tombstones) and updating/reconciling them
// (processedExecutions, Update) have conceptually different natures (data store vs. reconciliation engine),
// they are kept unified within OrderTracker. This represents a single domain responsibility:
// "managing the lifecycle and synchronization of active orders". Keeping them unified prevents
// boilerplate mutation APIs and simplifies package-internal state management.
type OrderTracker struct {
	activeOrders        map[string][]*order.Order
	tombstones          map[string][]tombstoneEntry
	processedExecutions map[string]bool
	logger              *slog.Logger
	pendingExits        map[string][]pendingExecEntry // Key: HoldID -> Value: 保留されている約定情報のリスト
	positions           *PositionTracker              // 🌟
}

func NewOrderTracker(positions *PositionTracker, logger *slog.Logger) *OrderTracker {
	return &OrderTracker{
		activeOrders:        make(map[string][]*order.Order),
		tombstones:          make(map[string][]tombstoneEntry),
		processedExecutions: make(map[string]bool),
		logger:              logger,
		pendingExits:        make(map[string][]pendingExecEntry),
		positions:           positions,
	}
}

func (ot *OrderTracker) Add(sniperID string, ord *order.Order) {
	ot.activeOrders[sniperID] = append(ot.activeOrders[sniperID], ord)
}

func (ot *OrderTracker) GetActive(sniperID string) []*order.Order {
	orders := ot.activeOrders[sniperID]
	ordersCopy := make([]*order.Order, len(orders))
	copy(ordersCopy, orders)
	return ordersCopy
}

// SignedQty は指定したスナイパーのアクティブ注文による純増減数量（買い+, 売り-）を返します
func (ot *OrderTracker) SignedQty(sniperID string) float64 {
	return order.ActiveOrders(ot.activeOrders[sniperID]).SignedQty()
}

// TotalSignedQty はネスト配下の全スナイパーのアクティブ注文による純増減数量（買い+, 売り-）を返します
func (ot *OrderTracker) TotalSignedQty() float64 {
	return order.ActiveOrders(ot.GetAllActive()).SignedQty()
}

func (ot *OrderTracker) GetAllActive() []*order.Order {
	var all []*order.Order
	for _, orders := range ot.activeOrders {
		all = append(all, orders...)
	}
	return all
}

func matchesTrackedOrder(o, target *order.Order) bool {
	if o == nil || target == nil {
		return false
	}
	if o == target {
		return true
	}
	if target.LocalID != "" && o.LocalID == target.LocalID {
		return true
	}
	if target.ID != "" && o.ID == target.ID {
		return true
	}
	return false
}

func (ot *OrderTracker) FailOrder(sniperID string, ord *order.Order) bool {
	return ot.FailOrderAt(sniperID, ord, time.Now())
}

// FailOrderAt は指定時刻（バックテスト時はシミュレーション時刻）で墓標を記録しつつ発注失敗を処理します。
func (ot *OrderTracker) FailOrderAt(sniperID string, ord *order.Order, deletedAt time.Time) bool {
	if deletedAt.IsZero() {
		deletedAt = time.Now()
	}
	orders := ot.activeOrders[sniperID]
	for i, o := range orders {
		if matchesTrackedOrder(o, ord) {
			ot.activeOrders[sniperID] = append(orders[:i], orders[i+1:]...)
			ot.tombstones[sniperID] = append(ot.tombstones[sniperID], tombstoneEntry{
				ord:       o,
				deletedAt: deletedAt,
			})
			if ot.positions != nil {
				ot.positions.UnlockPositions(o.ID)
			}
			return true
		}
	}
	return false
}

// DestroyOrder completely deletes an order from activeOrders without placing it into Tombstones.
// Used for definitive API reject errors (e.g. buying power insufficient).
func (ot *OrderTracker) DestroyOrder(sniperID string, ord *order.Order) bool {
	orders := ot.activeOrders[sniperID]
	for i, o := range orders {
		if matchesTrackedOrder(o, ord) {
			ot.activeOrders[sniperID] = append(orders[:i], orders[i+1:]...)
			if ot.positions != nil {
				ot.positions.UnlockPositions(o.ID)
			}
			return true
		}
	}
	return false
}

func (ot *OrderTracker) UpdateOrderID(sniperID string, ord *order.Order, newID string) {
	orders := ot.activeOrders[sniperID]
	for _, o := range orders {
		if matchesTrackedOrder(o, ord) {
			o.ID = newID
			if o.IsPending() {
				o.ToActive()
			}
			break
		}
	}
}

func (ot *OrderTracker) RevertOrderStatus(sniperID string, ord *order.Order, status order.OrderStatus) {
	orders := ot.activeOrders[sniperID]
	for _, o := range orders {
		if matchesTrackedOrder(o, ord) {
			o.BypassTransition(status, o.InternalState())
			break
		}
	}
}

// FailCancel はキャンセル送信に失敗した注文を CANCEL_SENT から WAITING へロールバックします。
// 既に完了済みまたは CANCEL_SENT 以外の注文には何もしません。
func (ot *OrderTracker) FailCancel(sniperID string, orderID string) bool {
	if orderID == "" {
		return false
	}
	orders := ot.activeOrders[sniperID]
	for _, o := range orders {
		if o == nil {
			continue
		}
		if o.ID == orderID || (o.LocalID != "" && o.LocalID == orderID) {
			if !o.IsCancelSent() {
				return false
			}
			nextInternal := o.InternalState()
			if nextInternal == order.STATE_CANCELING {
				nextInternal = order.STATE_ACTIVE
			}
			o.BypassTransition(order.ORDER_STATUS_WAITING, nextInternal)
			o.CancelSentAt = time.Time{}
			return true
		}
	}
	return false
}

// MarkOrderCancelSent は指定 orderID（IfDone子注文を含む）の実注文を CANCEL_SENT に遷移させます。
func (ot *OrderTracker) MarkOrderCancelSent(orderID string, sentAt time.Time) bool {
	if orderID == "" {
		return false
	}
	for _, orders := range ot.activeOrders {
		for _, o := range orders {
			if o == nil {
				continue
			}
			for _, candidate := range []*order.Order{o, o.IfDone} {
				if candidate == nil {
					continue
				}
				if candidate.ID == orderID || (candidate.LocalID != "" && candidate.LocalID == orderID) {
					candidate.ToCancelSent()
					candidate.CancelSentAt = sentAt
					return true
				}
			}
		}
	}
	return false
}

// CancelPendingOrder は未送信（IsPending）の仮注文（IfDone子注文を含む）をローカルで CANCELED/CLOSED に遷移させ、ロックを解放します。
func (ot *OrderTracker) CancelPendingOrder(orderID string) bool {
	if orderID == "" {
		return false
	}
	for _, orders := range ot.activeOrders {
		for _, o := range orders {
			if o == nil {
				continue
			}
			for _, candidate := range []*order.Order{o, o.IfDone} {
				if candidate == nil {
					continue
				}
				if candidate.ID == orderID || (candidate.LocalID != "" && candidate.LocalID == orderID) {
					if !candidate.IsPending() {
						return false
					}
					candidate.ToCanceled()
					candidate.ToClosed()
					if ot.positions != nil {
						ot.positions.UnlockPositions(candidate.ID)
					}
					return true
				}
			}
		}
	}
	return false
}

func (ot *OrderTracker) IsExecutionProcessed(id string) bool {
	return ot.processedExecutions[id]
}

func (ot *OrderTracker) MarkExecutionProcessed(id string) {
	ot.processedExecutions[id] = true
}

func (ot *OrderTracker) Update(report order.Orders, detail symbol.Symbol, now time.Time, onExecution func(sniperID string, exec order.Execution, action order.Action, orderCreatedAt time.Time, parentOrder *order.Order)) {
	allTrackedIDs := make(map[string]bool)
	for _, orders := range ot.activeOrders {
		for _, o := range orders {
			allTrackedIDs[o.ID] = true
		}
	}
	for _, tombstones := range ot.tombstones {
		for _, t := range tombstones {
			allTrackedIDs[t.ord.ID] = true
		}
	}

	for sniperID, orders := range ot.activeOrders {
		var untrackedAPIOrders []*order.Order
		for i := range report.Orders {
			ext := &report.Orders[i]
			if ext.Symbol == detail.Code && !allTrackedIDs[ext.ID] {
				untrackedAPIOrders = append(untrackedAPIOrders, ext)
			}
		}

		for _, o := range orders {
			if o.IfDone != nil && o.IfDone.IsPending() {
				for i, ext := range untrackedAPIOrders {
					if ext != nil && ext.ParentOrderID == o.ID {
						if ext.OrderQty <= o.IfDone.OrderQty {
							if ot.logger != nil {
								ot.logger.Info("🎯 [ID_RESOLVED] IFD子注文の発注を検知しました",
									slog.String("sniper", sniperID),
									slog.Float64("qty", ext.OrderQty),
									slog.String("serverID", ext.ID),
								)
							}

							matchedChild := order.NewOrder(
								ext.ID,
								o.IfDone.Symbol,
								o.IfDone.Action,
								o.IfDone.OrderPrice,
								ext.OrderQty,
								order.WithType(o.IfDone.Type),
								order.WithCashMargin(o.IfDone.CashMargin),
								order.WithRequest(ext.Request),
								order.WithReason(o.IfDone.Reason),
							)
							matchedChild.BypassTransition(ext.Status(), order.STATE_ACTIVE)
							ot.activeOrders[sniperID] = append(ot.activeOrders[sniperID], matchedChild)
							if ot.positions != nil && matchedChild.CashMargin == order.CASH_MARGIN_MARGIN_EXIT && matchedChild.Request != nil && len(matchedChild.Request.ClosePositions) > 0 {
								_ = ot.positions.LockPositions(matchedChild.ID, matchedChild.Request.ClosePositions)
							}
							orders = ot.activeOrders[sniperID]

							o.IfDone.OrderQty -= ext.OrderQty
							if o.IfDone.OrderQty <= 0 {
								o.IfDone = nil
							}

							untrackedAPIOrders[i] = nil
							allTrackedIDs[ext.ID] = true
							break
						}
					}
				}
			}
		}

		// 0. Resolve local IDs in active orders that have matching API orders
		for _, o := range orders {
			if strings.HasPrefix(o.ID, order.LOCAL_ID_PREFIX) {
				for i, ext := range untrackedAPIOrders {
					if matchesAPIOrder(o, ext, now) {
						if ot.logger != nil {
							ot.logger.Info("🎯 [LOCAL_ID_RESOLVED] アクティブ注文のローカルIDをAPI注文IDに自動解決しました",
								slog.String("sniper", sniperID),
								slog.String("localID", o.ID),
								slog.String("serverID", ext.ID),
							)
						}
						oldID := o.ID
						o.ID = ext.ID
						if ot.positions != nil {
							ot.positions.UpdateLockOrderID(oldID, ext.ID)
						}
						untrackedAPIOrders[i] = nil
						allTrackedIDs[ext.ID] = true
						break
					}
				}
			}
		}

		// 1. Identify which tombstone orders should be resurrected (those that actually exist in the API report)
		var resurrected []*order.Order
		resurrectedMap := make(map[string]bool)

		for _, t := range ot.tombstones[sniperID] {
			// A. If the server ID already exists in the report, it is resurrected
			if reportContainsID(report, t.ord.ID) {
				resurrected = append(resurrected, t.ord)
				resurrectedMap[t.ord.ID] = true
				continue
			}

			// B. If it is a local ID, try to match it with untracked API orders
			for i, ext := range untrackedAPIOrders {
				if matchesAPIOrder(t.ord, ext, now) {
					if ot.logger != nil {
						ot.logger.Info("🎯 [ID_RESOLVED] 送信エラーだった墓標注文が一致しました",
							slog.String("sniper", sniperID),
							slog.String("localID", t.ord.ID),
							slog.String("serverID", ext.ID),
						)
					}
					oldID := t.ord.ID
					t.ord.ID = ext.ID
					if ot.positions != nil {
						ot.positions.UpdateLockOrderID(oldID, ext.ID)
					}
					untrackedAPIOrders[i] = nil
					allTrackedIDs[ext.ID] = true

					resurrected = append(resurrected, t.ord)
					resurrectedMap[ext.ID] = true
					break
				}
			}
		}

		// 2. Only merge verified active orders and resurrected orders to pass to ReconcileOrders
		combined := make([]*order.Order, len(orders))
		copy(combined, orders)
		combined = append(combined, resurrected...)

		reconciled, newExecs := order.ReconcileOrders(combined, report, detail.Code, ot.processedExecutions, now)

		// 3. Clean up the tombstones list (remove resurrected ones and keep only ones created within 30s)
		var nextTombstones []tombstoneEntry
		for _, t := range ot.tombstones[sniperID] {
			if resurrectedMap[t.ord.ID] {
				if ot.logger != nil {
					ot.logger.Info("🎯 [TOMBSTONE_RESURRECTED] 復活を検知",
						slog.String("sniper", sniperID),
						slog.String("orderID", t.ord.ID),
					)
				}
				continue
			}
			if now.Sub(t.deletedAt) < 30*time.Second {
				nextTombstones = append(nextTombstones, t)
			}
		}

		ot.activeOrders[sniperID] = reconciled
		ot.tombstones[sniperID] = nextTombstones

		for _, pe := range newExecs {
			isEntry := true
			if pe.ParentOrder != nil {
				isEntry = pe.ParentOrder.CashMargin != order.CASH_MARGIN_MARGIN_EXIT
			}

			if isEntry {
				// --- 1. 親約定（ENTRY）の場合 ---
				// A. まず親約定をそのまま Nest コールバックして適用
				onExecution(sniperID, pe.Execution, pe.Action, pe.OrderCreatedAt, pe.ParentOrder)
				pe.ParentOrder.AddExecution(pe.Execution)
				ot.processedExecutions[pe.Execution.ID] = true

				// B. 保留されている決済約定があれば解決する
				if pending, exists := ot.pendingExits[pe.Execution.ID]; exists {
					parentRemainingQty := pe.Execution.Qty
					for _, pEntry := range pending {
						if parentRemainingQty <= 0 {
							break
						}

						// 1. 今届いた親の分の解決
						closeQty := pEntry.execution.Qty
						if pEntry.parentOrder != nil && pEntry.parentOrder.Request != nil {
							for _, cp := range pEntry.parentOrder.Request.ClosePositions {
								if cp.HoldID == pe.Execution.ID {
									closeQty = cp.Qty
									break
								}
							}
						}

						if closeQty > parentRemainingQty {
							closeQty = parentRemainingQty
						}
						if closeQty > pEntry.execution.Qty {
							closeQty = pEntry.execution.Qty
						}

						if closeQty > 0 {
							execToSend := *pEntry.execution
							execToSend.Qty = closeQty
							// 🌟 重複処理ガードを回避するため、HoldID を付与して約定IDをユニーク化
							execToSend.ID = execToSend.ID + "-" + pe.Execution.ID

							// この HoldID (pe.Execution.ID) だけを指定した注文コピーを渡してピンポイントで消し込む
							orderCopy := makeCloseOrderCopy(pEntry.parentOrder, pe.Execution.ID, closeQty)

							onExecution(pEntry.sniperID, execToSend, pEntry.action, pEntry.orderCreatedAt, orderCopy)
							pEntry.parentOrder.AddExecution(execToSend)

							pEntry.execution.Qty -= closeQty
							parentRemainingQty -= closeQty
						}

						// 2. すでにメモリ上に存在している他の親（processedExecutions に入っているもの）についても、この約定の残り数量を使って解決する
						if pEntry.execution.Qty > 0 && pEntry.parentOrder != nil && pEntry.parentOrder.Request != nil {
							for _, cp := range pEntry.parentOrder.Request.ClosePositions {
								if pEntry.execution.Qty <= 0 {
									break
								}
								hasOtherPos := false
								if ot.positions != nil {
									hasOtherPos = ot.positions.HasPosition(cp.HoldID)
								}
								if cp.HoldID != pe.Execution.ID && hasOtherPos {
									otherCloseQty := cp.Qty
									if otherCloseQty > pEntry.execution.Qty {
										otherCloseQty = pEntry.execution.Qty
									}

									if otherCloseQty > 0 {
										execToSend := *pEntry.execution
										execToSend.Qty = otherCloseQty
										// 🌟 重複処理ガードを回避するため、HoldID を付与して約定IDをユニーク化
										execToSend.ID = execToSend.ID + "-" + cp.HoldID

										// この HoldID (cp.HoldID) だけを指定した注文コピーを渡してピンポイントで消し込む
										orderCopy := makeCloseOrderCopy(pEntry.parentOrder, cp.HoldID, otherCloseQty)

										onExecution(pEntry.sniperID, execToSend, pEntry.action, pEntry.orderCreatedAt, orderCopy)
										pEntry.parentOrder.AddExecution(execToSend)

										pEntry.execution.Qty -= otherCloseQty
									}
								}
							}
						}

						// 3. 決済約定を完全に使い切った場合の処理
						if pEntry.execution.Qty <= 0 {
							ot.processedExecutions[pEntry.execution.ID] = true

							// すべての保留キーからこの約定IDを一斉消去してクリーンアップ
							for k, list := range ot.pendingExits {
								if k == pe.Execution.ID {
									continue
								}
								var filteredList []pendingExecEntry
								for _, item := range list {
									if item.execution.ID != pEntry.execution.ID {
										filteredList = append(filteredList, item)
									}
								}
								if len(filteredList) == 0 {
									delete(ot.pendingExits, k)
								} else {
									ot.pendingExits[k] = filteredList
								}
							}
						}
					}
					delete(ot.pendingExits, pe.Execution.ID)
				}

			} else {
				// --- 2. 決済約定（EXIT）の場合 ---
				// 複数ロット返済の分割約定（1回目の約定で先の建玉が消滅済み）や野良建玉採用後の分割約定を
				// 「親エントリー未着」と誤認して永久保留しないよう、現在保有中だけでなく既知・処理済み HoldID も解決済みと判定する。
				var missingHoldIDs []string
				if pe.ParentOrder != nil && pe.ParentOrder.Request != nil {
					for _, cp := range pe.ParentOrder.Request.ClosePositions {
						knownOrPresent := ot.processedExecutions[cp.HoldID]
						if !knownOrPresent && ot.positions != nil {
							knownOrPresent = ot.positions.WasPositionKnown(cp.HoldID)
						}
						if !knownOrPresent {
							missingHoldIDs = append(missingHoldIDs, cp.HoldID)
						}
					}
				}

				if len(missingHoldIDs) > 0 {
					// 親が1つでも未達なので、決済約定の適用を一切行わずに保留スタックに退避する
					// ヒープ上に約定の独立したコピーを明示的に確保
					execCopyPtr := new(order.Execution)
					*execCopyPtr = pe.Execution

					for _, holdID := range missingHoldIDs {
						ot.pendingExits[holdID] = append(ot.pendingExits[holdID], pendingExecEntry{
							sniperID:       sniperID,
							execution:      execCopyPtr,
							action:         pe.Action,
							orderCreatedAt: pe.OrderCreatedAt,
							parentOrder:    pe.ParentOrder,
						})
					}
				} else {
					// すべて揃っているので、そのまま適用
					onExecution(sniperID, pe.Execution, pe.Action, pe.OrderCreatedAt, pe.ParentOrder)
					pe.ParentOrder.AddExecution(pe.Execution)
					ot.processedExecutions[pe.Execution.ID] = true
				}
			}
		}

		// 約定の消し込み適用をすべて完了した後に、アクティブから外れた注文の建玉ロックおよび消し込み履歴を解放する
		for _, old := range combined {
			found := false
			for _, curr := range reconciled {
				if curr.ID == old.ID {
					found = true
					break
				}
			}
			if !found {
				if ot.positions != nil {
					ot.positions.UnlockPositions(old.ID)
				}
			}
		}
	}
}

// PrepareActiveOrders filters completed orders and promotes IFD child orders.
func (ot *OrderTracker) PrepareActiveOrders(sniperID string) []*order.Order {
	prev := ot.activeOrders[sniperID]
	aos := order.ActiveOrders(prev)
	aos.Prepare()
	next := []*order.Order(aos)
	if ot.positions != nil && len(prev) > 0 {
		remaining := make(map[string]bool, len(next))
		for _, o := range next {
			if o != nil {
				remaining[o.ID] = true
			}
		}
		for _, old := range prev {
			if old != nil && !remaining[old.ID] {
				ot.positions.UnlockPositions(old.ID)
			}
		}
	}
	ot.activeOrders[sniperID] = next
	return next
}

// GetInflightStats aggregates and categorizes active orders for a sniper.
func (ot *OrderTracker) GetInflightStats(sniperID string) order.InflightStats {
	orders := ot.activeOrders[sniperID]
	aos := order.ActiveOrders(orders)
	return aos.GetInflightStats()
}

func makeCloseOrderCopy(orig *order.Order, holdID string, qty float64) *order.Order {
	if orig == nil {
		return nil
	}
	orderCopy := *orig
	if orig.Request != nil {
		reqCopy := *orig.Request
		reqCopy.ClosePositions = []order.ClosePosition{
			{HoldID: holdID, Qty: qty},
		}
		orderCopy.Request = &reqCopy
	}
	return &orderCopy
}

// matchesAPIOrder determines whether a local order matches an untracked API order.
func matchesAPIOrder(local *order.Order, ext *order.Order, now time.Time) bool {
	if local == nil || ext == nil {
		return false
	}
	if local.Symbol != ext.Symbol || local.Action != ext.Action || local.OrderQty != ext.OrderQty {
		return false
	}

	isMarketMatch := local.IsMarket() && ext.IsMarket()
	isPriceMatch := (local.OrderPrice == ext.OrderPrice) || isMarketMatch
	if !isPriceMatch {
		return false
	}

	// API注文の作成時刻が現在（ポーリング時刻）から60秒以内のもののみマッチングを許可（前日等の古い注文の誤マッチングを防ぐ）
	timeDiff := now.Sub(ext.CreatedAt)
	if timeDiff < 0 {
		timeDiff = -timeDiff
	}
	if timeDiff > 60*time.Second {
		return false
	}

	return true
}
