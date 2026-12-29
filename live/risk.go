package live

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

const (
	livePendingExitFlatGrace = 5 * time.Second
	livePendingExitFreshness = 2 * time.Minute
	liveStopEventTimeout     = 5 * time.Second
)

func (e *LiveEngine) hasAnyTickLocked() bool {
	for _, sym := range e.symbols {
		if sym.hasTick {
			return true
		}
	}
	return false
}

func (e *LiveEngine) positionQtyLocked(sym *liveSymbol, dir int) int {
	n := 0
	if dir > 0 {
		n = int(math.Floor(sym.book.lots(1) + 1e-9))
	} else {
		n = int(math.Floor(sym.book.lots(-1) + 1e-9))
	}
	if sym.hasPos {
		if dir > 0 && sym.pos.LongQty > n {
			n = sym.pos.LongQty
		}
		if dir < 0 && sym.pos.ShortQty > n {
			n = sym.pos.ShortQty
		}
	}
	return n
}

func (e *LiveEngine) tagsForDirectionLocked(sym *liveSymbol, dir int) []string {
	s := sym.book.slice(dir)
	seen := make(map[string]bool)
	var tags []string
	for _, l := range *s {
		if l.lots <= 1e-9 || seen[l.tag] {
			continue
		}
		seen[l.tag] = true
		tags = append(tags, l.tag)
	}
	return tags
}

func (e *LiveEngine) scopeQtyLocked(sym *liveSymbol, dir int, tag string) int {
	if tag == tagAll {
		return e.positionQtyLocked(sym, dir)
	}
	n := int(math.Floor(sym.book.lotsByTag(dir, tag) + 1e-9))
	if n > 0 {
		return n
	}
	// Fallback when the local book has not been seeded yet but the broker
	// position exists and no tag split can be derived.
	if sym.book.empty() && sym.hasPos {
		if dir > 0 {
			return sym.pos.LongQty
		}
		return sym.pos.ShortQty
	}
	return 0
}

func (e *LiveEngine) checkLiveExitsLocked(sym *liveSymbol, t Tick) {
	if sym.book.empty() && sym.pos.TotalQty() == 0 {
		return
	}
	if e.cfg.FlatBefore > 0 && FlatWindow(int64(t.Ts), sym.spec, e.cfg.FlatBefore) {
		closed := false
		if qty := e.positionQtyLocked(sym, 1); qty > 0 {
			closed = e.triggerPositionExitLocked(sym, Sell, qty, "强平", 0) || closed
		}
		if qty := e.positionQtyLocked(sym, -1); qty > 0 {
			closed = e.triggerPositionExitLocked(sym, Buy, qty, "强平", 0) || closed
		}
		if closed {
			return
		}
	}

	longStopped := make(map[string]bool)
	for _, tag := range e.tagsForDirectionLocked(sym, 1) {
		if e.pendingExitForSideTagLocked(sym, Sell, tag) != nil {
			longStopped[tag] = true
			continue
		}
		var level float64
		for i := range sym.book.long {
			l := &sym.book.long[i]
			if l.tag != tag || l.born == sym.tickSeq || l.stop <= 0 || t.Last > l.stop {
				continue
			}
			level = l.stop
			break
		}
		if level > 0 {
			qty := e.scopeQtyLocked(sym, 1, tag)
			if qty > 0 && e.triggerPositionExitTagLocked(sym, Sell, qty, "止损", level, tag) {
				longStopped[tag] = true
			}
		}
	}
	for _, tag := range e.tagsForDirectionLocked(sym, -1) {
		if e.pendingExitForSideTagLocked(sym, Buy, tag) != nil {
			continue
		}
		var level float64
		for i := range sym.book.short {
			l := &sym.book.short[i]
			if l.tag != tag || l.born == sym.tickSeq || l.stop <= 0 || t.Last < l.stop {
				continue
			}
			level = l.stop
			break
		}
		if level > 0 {
			qty := e.scopeQtyLocked(sym, -1, tag)
			if qty > 0 {
				e.triggerPositionExitTagLocked(sym, Buy, qty, "止损", level, tag)
			}
		}
	}

	for _, tag := range e.tagsForDirectionLocked(sym, 1) {
		if longStopped[tag] || e.pendingExitForSideTagLocked(sym, Sell, tag) != nil {
			continue
		}
		var want int
		var level float64
		for i := range sym.book.long {
			l := &sym.book.long[i]
			if l.tag != tag || l.born == sym.tickSeq || l.target <= 0 || t.Last < l.target {
				continue
			}
			if level == 0 {
				level = l.target
			}
			want += int(targetLotsOfLive(l.lots, e.cfg.TargetFrac))
		}
		if want > 0 && e.triggerPositionExitTagLocked(sym, Sell, want, "止盈", level, tag) {
			for i := range sym.book.long {
				l := &sym.book.long[i]
				if l.tag == tag && l.target > 0 && t.Last >= l.target {
					l.target = 0
				}
			}
		}
	}
	for _, tag := range e.tagsForDirectionLocked(sym, -1) {
		if e.pendingExitForSideTagLocked(sym, Buy, tag) != nil {
			continue
		}
		var want int
		var level float64
		for i := range sym.book.short {
			l := &sym.book.short[i]
			if l.tag != tag || l.born == sym.tickSeq || l.target <= 0 || t.Last > l.target {
				continue
			}
			if level == 0 {
				level = l.target
			}
			want += int(targetLotsOfLive(l.lots, e.cfg.TargetFrac))
		}
		if want > 0 && e.triggerPositionExitTagLocked(sym, Buy, want, "止盈", level, tag) {
			for i := range sym.book.short {
				l := &sym.book.short[i]
				if l.tag == tag && l.target > 0 && t.Last <= l.target {
					l.target = 0
				}
			}
		}
	}
}

func targetLotsOfLive(lots, frac float64) float64 {
	if frac <= 0 || frac >= 1-1e-9 {
		return lots
	}
	n := math.Floor(lots*frac + 1e-9)
	if n < 1 || n > lots {
		return lots
	}
	return n
}

func (e *LiveEngine) triggerPositionExitLocked(sym *liveSymbol, side Side, qty int, reason string, level float64) bool {
	return e.triggerPositionExitTagLocked(sym, side, qty, reason, level, tagAll)
}

func (e *LiveEngine) triggerPositionExitTagLocked(sym *liveSymbol, side Side, qty int, reason string, level float64, tag string) bool {
	if qty <= 0 {
		return false
	}
	throttleKey := sym.key + ":" + side.String() + ":" + reason + ":" + tag
	if last, ok := e.riskExitAt[throttleKey]; ok && time.Since(last) < 2*time.Second {
		return false
	}
	started, err := e.startPendingExitLocked(sym, side, qty, reason, level, tag)
	if err != nil {
		e.riskExitAt[throttleKey] = time.Now()
		if started {
			return true
		}
		e.logLocked("error", "%s %s触发 %.2f，平仓失败：%v", sym.key, reason, level, err)
		return false
	}
	if started {
		e.riskExitAt[throttleKey] = time.Now()
	}
	return started
}

func pendingExitKey(key string, side Side, reason, tag string) string {
	return key + ":" + side.String() + ":" + reason + ":" + tag
}

func (e *LiveEngine) pendingExitForSideLocked(sym *liveSymbol, side Side) *livePendingExit {
	for _, p := range e.pendingExits {
		if p.Key == sym.key && p.Side == side {
			return p
		}
	}
	return nil
}

func (e *LiveEngine) pendingExitForSideTagLocked(sym *liveSymbol, side Side, tag string) *livePendingExit {
	for _, p := range e.pendingExits {
		if p.Key != sym.key || p.Side != side {
			continue
		}
		if p.Tag == tagAll || p.Tag == tag {
			return p
		}
	}
	return nil
}

func (e *LiveEngine) orderTagMatchesScopeLocked(orderID, scope string) bool {
	if scope == tagAll {
		return true
	}
	meta := e.orderMetaForIDLocked(orderID)
	if meta == nil {
		return scope == ""
	}
	return meta.tag == scope
}

// fallbackCloseSpillsOwnTagLocked reports whether fallback close orders for
// tag exceed the tag's own lots in the targeted bucket. If they fit inside the
// tag's own inventory they must not block another tag's close/stop.
func (e *LiveEngine) fallbackCloseSpillsOwnTagLocked(sym *liveSymbol, tag string, side Side, offset Offset) bool {
	switch offset {
	case OffsetCloseToday, OffsetCloseYesterday:
		ownToday, ownYd, found := e.bookDateQtyLocked(sym, side, tag, false)
		own := ownYd
		if offset == OffsetCloseToday {
			own = ownToday
		}
		committed := 0
		for _, other := range e.orders {
			if other.Symbol != sym.contract || other.Side != side || other.Offset != offset {
				continue
			}
			meta := e.orderMetaForIDLocked(other.ID)
			if meta == nil || meta.tag != tag || !meta.fallbackClose {
				continue
			}
			committed += e.closeOrderCommittedQtyLocked(other)
		}
		return !found || committed > own
	default:
		dir := -1
		if side == Sell {
			dir = 1
		}
		own := sym.book.lotsByTag(dir, tag)
		committed := 0
		for _, other := range e.orders {
			if other.Symbol != sym.contract || other.Side != side || !other.Offset.IsClose() {
				continue
			}
			meta := e.orderMetaForIDLocked(other.ID)
			if meta == nil || meta.tag != tag || !meta.fallbackClose {
				continue
			}
			committed += e.closeOrderCommittedQtyLocked(other)
		}
		return float64(committed) > own+1e-9
	}
}

// orderConflictsScopeLocked reports whether an existing close order blocks a
// close for scope. Same-tag, global (tagAll) and unknown orders always block.
// A manual/external fallback order from another tag only blocks if it spills
// beyond its own tag's lots and targets a bucket that scope also holds.
func (e *LiveEngine) orderConflictsScopeLocked(sym *liveSymbol, o Order, side Side, scope string) bool {
	if scope == tagAll {
		return true
	}
	meta := e.orderMetaForIDLocked(o.ID)
	if meta == nil {
		return true
	}
	if meta.tag == scope || meta.tag == tagAll {
		return true
	}
	if !meta.fallbackClose {
		return false
	}
	if !e.fallbackCloseSpillsOwnTagLocked(sym, meta.tag, side, o.Offset) {
		return false
	}
	switch o.Offset {
	case OffsetCloseToday:
		today, _, _ := e.bookDateQtyLocked(sym, side, scope, false)
		return today > 0
	case OffsetCloseYesterday:
		_, yesterday, _ := e.bookDateQtyLocked(sym, side, scope, false)
		return yesterday > 0
	default:
		return true
	}
}

func (e *LiveEngine) workingCloseQtyForScopeLocked(sym *liveSymbol, side Side, scope string) int {
	total := 0
	remaining := book{long: slices.Clone(sym.book.long), short: slices.Clone(sym.book.short)}
	dir := -1
	if side == Sell {
		dir = 1
	}
	day := e.tradingDayNum
	if sym.lastDay != 0 {
		day = sym.lastDay
	}
	for _, o := range e.orders {
		if o.Symbol != sym.contract || o.Side != side || !o.Offset.IsClose() {
			continue
		}
		committed := e.closeOrderCommittedQtyLocked(o)
		if committed <= 0 {
			continue
		}
		meta := e.orderMetaForIDLocked(o.ID)
		if meta == nil || scope == tagAll {
			total += committed
			continue
		}
		lots := remaining.takeTagFiltered(dir, float64(committed), meta.tag, meta.fallbackClose, closeDateFilter(o.Offset, day))
		for _, l := range lots {
			if l.tag == scope {
				total += int(l.lots)
			}
		}
	}
	return total
}

func (e *LiveEngine) hasWorkingCloseLocked(sym *liveSymbol, side Side, scope string) bool {
	for _, o := range e.orders {
		if o.Symbol != sym.contract || o.Side != side || !o.Offset.IsClose() {
			continue
		}
		if !IsActiveOrderStatus(o.Status) || o.Filled >= o.Qty {
			continue
		}
		if e.orderConflictsScopeLocked(sym, o, side, scope) {
			return true
		}
	}
	return false
}

func (e *LiveEngine) availableCloseQtyForScopeLocked(sym *liveSymbol, side Side, scope string) int {
	available := e.availableCloseQtyLocked(sym, side)
	if available <= 0 {
		return 0
	}
	if scope == tagAll {
		return available
	}
	dir := -1
	if side == Sell {
		dir = 1
	}
	owned := int(math.Floor(sym.book.lotsByTag(dir, scope) + 1e-9))
	scopeFree := owned - e.workingCloseQtyForScopeLocked(sym, side, scope)
	if scopeFree < 0 {
		scopeFree = 0
	}
	allToday, allYd := e.closeDateTotalsLocked(sym, side)
	usedToday, usedYd := e.usedCloseDateQtyLocked(sym, side)
	freeAllToday, freeAllYd := allToday-usedToday, allYd-usedYd
	if freeAllToday < 0 {
		freeAllToday = 0
	}
	if freeAllYd < 0 {
		freeAllYd = 0
	}
	ownToday, ownYd, found := e.bookDateQtyLocked(sym, side, scope, false)
	dateFree := freeAllToday + freeAllYd
	if found {
		usedOwnToday, usedOwnYd := e.usedCloseDateQtyForScopeLocked(sym, side, scope)
		ownToday -= usedOwnToday
		if ownToday < 0 {
			ownToday = 0
		}
		ownYd -= usedOwnYd
		if ownYd < 0 {
			ownYd = 0
		}
		if ownToday > freeAllToday {
			ownToday = freeAllToday
		}
		if ownYd > freeAllYd {
			ownYd = freeAllYd
		}
		dateFree = ownToday + ownYd
	}
	if scopeFree < dateFree {
		dateFree = scopeFree
	}
	if dateFree < available {
		return dateFree
	}
	return available
}

func (e *LiveEngine) startPendingExitLocked(sym *liveSymbol, side Side, qty int, reason string, level float64, tag string) (bool, error) {
	if qty <= 0 {
		return false, nil
	}
	if e.pendingExitForSideTagLocked(sym, side, tag) != nil {
		return false, nil
	}
	requested := qty
	qty = min(qty, e.availableCloseQtyForScopeLocked(sym, side, tag))
	if qty <= 0 {
		e.pendingExits[pendingExitKey(sym.key, side, reason, tag)] = &livePendingExit{
			Key: sym.key, Symbol: sym.contract, Side: side, Reason: reason, Tag: tag,
			TriggeredAt: time.Now(), StopPrice: level, Initial: requested,
			Remaining: requested, WaitForCloseQty: true,
		}
		return true, nil
	}
	if e.hasWorkingCloseLocked(sym, side, tag) {
		p := &livePendingExit{
			Key: sym.key, Symbol: sym.contract, Side: side, Reason: reason, Tag: tag,
			TriggeredAt: time.Now(), StopPrice: level, Initial: requested,
			Remaining: requested, WaitForCloseQty: true,
		}
		e.pendingExits[pendingExitKey(sym.key, side, reason, tag)] = p
		e.logLocked("warn", "%s %s触发 %.2f，已有活动平仓委托，暂不重复报单，等待其结束后补报",
			sym.key, reason, level)
		return true, nil
	}
	price, ok := e.aggressiveExitPriceLocked(sym, side)
	if !ok {
		return false, fmt.Errorf("%s 尚无行情", sym.key)
	}
	ids, err := e.submitCloseOrderLocked(sym, side, price, qty, reason, "risk", true, false, &liveOrderMeta{tag: tag})
	if err != nil && len(ids) == 0 {
		return false, err
	}
	now := time.Now()
	p := &livePendingExit{
		Key:             sym.key,
		Symbol:          sym.contract,
		Side:            side,
		Reason:          reason,
		Tag:             tag,
		StopPrice:       level,
		TriggeredAt:     now,
		Qty:             qty,
		Initial:         requested,
		Remaining:       requested,
		WaitForCloseQty: qty < requested || err != nil,
		OrderIDs:        append([]string(nil), ids...),
		Attempts:        1,
		FirstPrice:      price,
		LastPrice:       price,
	}
	if e.cfg.Risk.StopChaseMs > 0 && e.cfg.Risk.StopChaseMax > 0 {
		p.NextChaseAt = now.Add(time.Duration(e.cfg.Risk.StopChaseMs) * time.Millisecond)
	}
	e.pendingExits[pendingExitKey(sym.key, side, reason, tag)] = p
	if level > 0 {
		e.logLocked("warn", "%s %s触发 %.2f，超价 %d 跳报单 %d 手 @ %.2f",
			sym.key, reason, level, e.cfg.Risk.StopSlipTicks, qty, price)
	} else {
		e.logLocked("warn", "%s %s，超价 %d 跳报单 %d 手 @ %.2f",
			sym.key, reason, e.cfg.Risk.StopSlipTicks, qty, price)
	}
	if err != nil {
		// One leg of a SHFE/INE split was accepted and is now tracked by the
		// pending exit; the caller learns about the partial failure too.
		e.logLocked("error", "%s %s触发 %.2f，部分平仓报单失败：%v",
			sym.key, reason, level, err)
	}
	if qty < requested {
		e.logLocked("warn", "%s %s剩余 %d 手暂不可平，等待解冻", sym.key, reason, requested-qty)
	}
	return true, err
}

func (e *LiveEngine) riskCloseOrdersLocked(p *livePendingExit) []Order {
	cutoff := p.TriggeredAt.Add(-time.Minute)
	var out []Order
	for _, o := range e.orders {
		if o.Symbol != p.Symbol || o.Side != p.Side {
			continue
		}
		if !o.Offset.IsClose() || o.StrategyID != "risk" || o.Reason != p.Reason {
			continue
		}
		if !e.orderTagMatchesScopeLocked(o.ID, p.Tag) {
			continue
		}
		if !IsActiveOrderStatus(o.Status) || o.Filled >= o.Qty {
			continue
		}
		if !o.Time.IsZero() && o.Time.Before(cutoff) {
			continue
		}
		out = append(out, o)
	}
	return out
}

func (e *LiveEngine) cancelRiskCloseOrdersLocked(p *livePendingExit) {
	for _, o := range e.riskCloseOrdersLocked(p) {
		if err := e.cancelOrderLocked(o.ID); err != nil {
			e.logLocked("warn", "%s 撤销%s追价委托 %s 失败：%v", p.Key, p.Reason, o.ID, err)
		}
	}
}

func (e *LiveEngine) finishPendingExitLocked(sym *liveSymbol, closing *Fill) {
	for key, p := range e.pendingExits {
		if p.Key != sym.key {
			continue
		}
		for _, o := range e.riskCloseOrdersLocked(p) {
			if closing != nil && orderMatchesFillID(o, closing.OrderID) &&
				o.Filled+closing.Qty >= o.Qty {
				continue
			}
			if err := e.cancelOrderLocked(o.ID); err != nil {
				e.logLocked("warn", "%s 撤销%s追价委托 %s 失败：%v", p.Key, p.Reason, o.ID, err)
			}
		}
		delete(e.pendingExits, key)
	}
}

func orderMatchesFillID(o Order, fillOrderID string) bool {
	if fillOrderID == "" {
		return false
	}
	return o.ID == fillOrderID || (o.OrderSysID != "" && o.OrderSysID == fillOrderID) ||
		(o.OrderRef != "" && o.OrderRef == fillOrderID)
}

func (e *LiveEngine) clearPendingExitsLocked() {
	e.pendingExits = make(map[string]*livePendingExit)
}

// clearFailedPendingExitsLocked clears failed pending exits for one symbol
// (optionally scoped to a tag). If any matching pending exit is still running
// it returns an error without clearing anything, independent of map order.
func (e *LiveEngine) clearFailedPendingExitsLocked(sym *liveSymbol, tag string, all bool) error {
	var keys []string
	for key, p := range e.pendingExits {
		if p == nil || p.Key != sym.key {
			continue
		}
		if !all && tag != tagAll && p.Tag != tag && p.Tag != tagAll {
			continue
		}
		if !p.Failed {
			return fmt.Errorf("%s 止损平仓进行中，暂不能修改止损线", sym.key)
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil
	}
	for _, key := range keys {
		delete(e.pendingExits, key)
	}
	e.logLocked("warn", "%s 已清除失败的止损追价状态，请确认残留挂单", sym.key)
	return nil
}

func (e *LiveEngine) pendingExitMatchesFillLocked(p *livePendingExit, f *Fill) bool {
	if p == nil || f == nil || strings.TrimSpace(f.OrderID) == "" {
		return false
	}
	o, ok := e.findOrderLocked(f.OrderID)
	if !ok || o.Symbol != p.Symbol || o.Side != p.Side || o.StrategyID != "risk" || o.Reason != p.Reason {
		return false
	}
	if p.Tag == tagAll {
		return true
	}
	meta := e.orderMetaForIDLocked(o.ID)
	if meta == nil {
		return p.Tag == ""
	}
	return meta.tag == p.Tag
}

func (e *LiveEngine) pendingExitClosedQtyLocked(p *livePendingExit) int {
	if p == nil || len(p.OrderIDs) == 0 {
		return 0
	}
	seen := make(map[string]bool, len(p.OrderIDs))
	closed := 0
	for _, id := range p.OrderIDs {
		o, ok := e.findOrderLocked(id)
		if !ok {
			continue
		}
		if seen[o.ID] {
			continue
		}
		seen[o.ID] = true
		filled := o.Filled
		if q := e.orderFillQty[o.ID]; q > filled {
			filled = q
		}
		if filled > 0 {
			closed += filled
		}
	}
	if p.Initial > 0 && closed > p.Initial {
		closed = p.Initial
	}
	return closed
}

func (e *LiveEngine) reconcilePendingExitsLocked(sym *liveSymbol, closing *Fill) {
	for key, p := range e.pendingExits {
		if p.Key != sym.key {
			continue
		}
		if p.Initial <= 0 {
			p.Initial = p.Qty
		}
		switch {
		case len(p.OrderIDs) > 0:
			// Authoritative progress comes from the orders themselves, so an
			// order update confirming a partial fill reduces Remaining even
			// before the per-fill callback arrives.
			p.Remaining = p.Initial - e.pendingExitClosedQtyLocked(p)
		case closing != nil && e.pendingExitMatchesFillLocked(p, closing):
			p.Remaining -= closing.Qty
		}
		if p.Remaining <= 0 {
			for _, o := range e.riskCloseOrdersLocked(p) {
				if err := e.cancelOrderLocked(o.ID); err != nil {
					e.logLocked("warn", "%s 撤销%s追价委托 %s 失败：%v", p.Key, p.Reason, o.ID, err)
				}
			}
			delete(e.pendingExits, key)
			continue
		}
		dir := -1
		if p.Side == Sell {
			dir = 1
		}
		qty := e.scopeQtyLocked(sym, dir, p.Tag)
		if qty > 0 {
			if p.Remaining > qty {
				p.Remaining = qty
			}
			continue
		}
		for _, o := range e.riskCloseOrdersLocked(p) {
			if err := e.cancelOrderLocked(o.ID); err != nil {
				e.logLocked("warn", "%s 撤销%s追价委托 %s 失败：%v", p.Key, p.Reason, o.ID, err)
			}
		}
		delete(e.pendingExits, key)
	}
}

func (e *LiveEngine) clearPendingExitsForSymbolLocked(key string) {
	for k, p := range e.pendingExits {
		if p.Key == key {
			delete(e.pendingExits, k)
		}
	}
}

func (e *LiveEngine) handlePendingOrderLocked(o Order) {
	if o.StrategyID != "risk" || !o.Offset.IsClose() {
		return
	}
	for _, p := range e.pendingExits {
		if o.Symbol != p.Symbol || o.Side != p.Side {
			continue
		}
		owned := slices.Contains(p.OrderIDs, o.ID)
		if !owned {
			if o.Reason != p.Reason || !e.orderTagMatchesScopeLocked(o.ID, p.Tag) {
				continue
			}
			if len(p.OrderIDs) > 0 {
				continue
			}
			if !o.Time.IsZero() && o.Time.Before(p.TriggeredAt.Add(-time.Minute)) {
				continue
			}
		}
		switch o.Status {
		case OrderFilled:
			next := time.Now().Add(time.Second)
			if p.NextChaseAt.Before(next) {
				p.NextChaseAt = next
			}
		case OrderCanceled, OrderRejected:
			if _, _, enabled := e.chaseConfigFor(p); !enabled {
				p.Failed = true
				e.logLocked("error", "%s %s平仓委托已%s，未开启追价，请手动处理",
					p.Key, p.Reason, o.Status)
				return
			}
			if p.NextChaseAt.After(time.Now()) {
				p.NextChaseAt = time.Now()
			}
		}
		return
	}
}

func moreAggressiveExitPrice(side Side, next, current float64) bool {
	if current <= 0 {
		return true
	}
	if side == Sell {
		return next < current-1e-9
	}
	return next > current+1e-9
}

func (e *LiveEngine) slippageExceededLocked(sym *liveSymbol, p *livePendingExit, next float64) bool {
	maxSlip := e.cfg.Risk.StopChaseMaxSlipTicks
	if maxSlip <= 0 || p.FirstPrice <= 0 || sym.tickSize <= 0 {
		return false
	}
	slip := p.FirstPrice - next
	if p.Side == Buy {
		slip = next - p.FirstPrice
	}
	return slip > float64(maxSlip)*sym.tickSize+1e-6
}

func (e *LiveEngine) chasePendingExitsLocked(now time.Time) {
	if len(e.pendingExits) == 0 {
		return
	}
	for key, p := range e.pendingExits {
		sym := e.symbols[p.Key]
		if sym == nil {
			continue
		}
		dir := -1
		if p.Side == Sell {
			dir = 1
		}
		if p.Initial <= 0 {
			p.Initial = p.Qty
		}
		if len(p.OrderIDs) > 0 {
			p.Remaining = p.Initial - e.pendingExitClosedQtyLocked(p)
		}
		if p.Remaining <= 0 {
			e.cancelRiskCloseOrdersLocked(p)
			delete(e.pendingExits, key)
			continue
		}
		qty := e.scopeQtyLocked(sym, dir, p.Tag)
		if p.Remaining > 0 && p.Remaining < qty {
			qty = p.Remaining
		} else if p.Remaining <= 0 && qty > 0 {
			p.Remaining = qty
		}
		if qty <= 0 {
			if p.FlatSince.IsZero() {
				p.FlatSince = now
			}
			if now.Sub(p.FlatSince) < livePendingExitFlatGrace {
				continue
			}
			e.cancelRiskCloseOrdersLocked(p)
			delete(e.pendingExits, key)
			continue
		}
		p.FlatSince = time.Time{}
		p.Qty = qty
		interval, maxAttempts, chaseEnabled := e.chaseConfigFor(p)
		if p.Failed || (!chaseEnabled && !p.WaitForCloseQty) {
			continue
		}
		if e.feedOutage != nil || (e.hasStatus && !e.connected) || !e.tickFreshLocked(sym, now) {
			continue
		}
		active := e.riskCloseOrdersLocked(p)
		if len(active) > 0 {
			if !chaseEnabled {
				continue
			}
			if p.CancelSent {
				if now.Sub(p.CancelAt) < 3*time.Second {
					continue
				}
				if p.CancelTries >= 3 {
					p.Failed = true
					e.logLocked("error", "%s %s追价撤单超时，停止自动追价，请手动处理", p.Key, p.Reason)
					continue
				}
				p.CancelTries++
				p.CancelAt = now
				for _, o := range active {
					if err := e.cancelOrderLocked(o.ID); err != nil {
						e.logLocked("warn", "%s %s追价撤单失败 %s：%v", p.Key, p.Reason, o.ID, err)
					}
				}
				continue
			}
			if now.Before(p.NextChaseAt) {
				continue
			}
			next, ok := e.aggressiveExitPriceLocked(sym, p.Side)
			if !ok {
				continue
			}
			needsReprice := false
			for _, o := range active {
				if moreAggressiveExitPrice(p.Side, next, o.Price) {
					needsReprice = true
					break
				}
			}
			if !needsReprice {
				p.NextChaseAt = now.Add(interval)
				continue
			}
			if p.Attempts >= maxAttempts {
				p.Failed = true
				e.logLocked("error", "%s %s追价次数用尽（%d 次），保留最后挂单，请手动处理",
					p.Key, p.Reason, p.Attempts)
				continue
			}
			if e.slippageExceededLocked(sym, p, next) {
				p.Failed = true
				e.logLocked("error", "%s %s追价滑点超过 %d 跳，停止追价并保留最后挂单，请手动处理",
					p.Key, p.Reason, e.cfg.Risk.StopChaseMaxSlipTicks)
				continue
			}
			p.CancelSent = true
			p.CancelAt = now
			p.CancelTries = 0
			for _, o := range active {
				if err := e.cancelOrderLocked(o.ID); err != nil {
					e.logLocked("warn", "%s %s追价撤单失败 %s：%v", p.Key, p.Reason, o.ID, err)
				}
			}
			continue
		}
		p.CancelSent = false
		p.CancelTries = 0
		if now.Before(p.NextChaseAt) {
			continue
		}
		if chaseEnabled && p.Attempts >= maxAttempts {
			p.Failed = true
			e.logLocked("error", "%s %s追价次数用尽（%d 次），请手动处理",
				p.Key, p.Reason, p.Attempts)
			continue
		}
		if e.hasWorkingCloseLocked(sym, p.Side, p.Tag) {
			continue
		}
		qty = min(qty, e.availableCloseQtyForScopeLocked(sym, p.Side, p.Tag))
		if qty <= 0 {
			continue
		}
		next, ok := e.aggressiveExitPriceLocked(sym, p.Side)
		if !ok {
			continue
		}
		if chaseEnabled && e.slippageExceededLocked(sym, p, next) {
			p.Failed = true
			e.logLocked("error", "%s %s追价滑点超过 %d 跳，停止追价，请手动处理",
				p.Key, p.Reason, e.cfg.Risk.StopChaseMaxSlipTicks)
			continue
		}
		ids, err := e.submitCloseOrderLocked(sym, p.Side, next, qty, p.Reason, "risk", true, false, &liveOrderMeta{tag: p.Tag})
		if err != nil && len(ids) == 0 {
			e.logLocked("warn", "%s %s追价报单失败：%v", p.Key, p.Reason, err)
			p.NextChaseAt = now.Add(time.Second)
			continue
		}
		p.OrderIDs = append(p.OrderIDs, ids...)
		if p.FirstPrice <= 0 {
			p.FirstPrice = next
		}
		p.Attempts++
		p.LastPrice = next
		p.NextChaseAt = now.Add(interval)
		p.Remaining = p.Initial - e.pendingExitClosedQtyLocked(p)
		if chaseEnabled {
			e.logLocked("warn", "%s %s追价第 %d 次：%d 手 @ %.2f", p.Key, p.Reason, p.Attempts, qty, next)
		} else {
			e.logLocked("warn", "%s %s补报剩余 %d 手 @ %.2f", p.Key, p.Reason, qty, next)
		}
		if err != nil {
			e.logLocked("error", "%s %s追价部分报单失败：%v", p.Key, p.Reason, err)
		}
	}
}

func (e *LiveEngine) submitAggressiveExitLocked(sym *liveSymbol, side Side, qty int, reason string) error {
	price, ok := e.aggressiveExitPriceLocked(sym, side)
	if !ok {
		return fmt.Errorf("%s 尚无行情", sym.key)
	}
	_, err := e.submitCloseOrderLocked(sym, side, price, qty, reason, "risk", true, false, &liveOrderMeta{tag: tagAll})
	return err
}

func (e *LiveEngine) cancelAllWorkingOrdersLocked() {
	for _, o := range e.orders {
		if IsActiveOrderStatus(o.Status) {
			_ = e.cancelOrderLocked(o.ID)
		}
	}
}

func (e *LiveEngine) flattenLocked(reason string) {
	e.clearPendingExitsLocked()
	for _, sym := range e.symbols {
		e.flattenSymbolLocked(sym, reason)
	}
}
func (e *LiveEngine) flattenSymbolLocked(sym *liveSymbol, reason string) {
	now := time.Now()
	for _, dir := range []int{1, -1} {
		qty := e.positionQtyLocked(sym, dir)
		if qty <= 0 {
			continue
		}
		side := Sell
		if dir < 0 {
			side = Buy
		}
		if pending := e.pendingExitForSideLocked(sym, side); pending != nil && pending.ForceChase {
			pending.Initial = qty + e.pendingExitClosedQtyLocked(pending)
			pending.Remaining = qty
			continue
		}
		p := &livePendingExit{
			Key: sym.key, Symbol: sym.contract, Side: side, Reason: reason, Tag: tagAll,
			TriggeredAt: now, Qty: qty, Initial: qty, Remaining: qty, ForceChase: true, NextChaseAt: now,
		}
		interval, _, _ := e.chaseConfigFor(p)
		fresh := e.feedOutage == nil && (!e.hasStatus || e.connected) && e.tickFreshLocked(sym, now)
		qty = min(qty, e.availableCloseQtyLocked(sym, side))
		if fresh && qty > 0 {
			price, ok := e.aggressiveExitPriceLocked(sym, side)
			if ok {
				ids, err := e.submitCloseOrderLocked(sym, side, price, qty, reason, "risk", true, false, &liveOrderMeta{tag: tagAll})
				if len(ids) > 0 {
					p.OrderIDs = append(p.OrderIDs, ids...)
					p.Attempts = 1
					p.FirstPrice = price
					p.LastPrice = price
					p.NextChaseAt = now.Add(interval)
				}
				if err != nil {
					e.logLocked("error", "%s 平仓报单失败：%v", sym.key, err)
				}
			} else {
				e.logLocked("warn", "%s 尚无行情，等待行情恢复后自动平仓", sym.key)
			}
		} else if !fresh {
			e.logLocked("warn", "%s 行情不可用或已过期，暂不用缓存价平仓，等待行情恢复后自动平仓", sym.key)
		}
		e.pendingExits[pendingExitKey(sym.key, side, reason, tagAll)] = p
	}
}

func (e *LiveEngine) chaseConfigFor(p *livePendingExit) (interval time.Duration, maxAttempts int, enabled bool) {
	ms := e.cfg.Risk.StopChaseMs
	maxAttempts = e.cfg.Risk.StopChaseMax
	if p != nil && p.ForceChase {
		if ms <= 0 {
			ms = 500
		}
		if maxAttempts <= 0 {
			maxAttempts = 10
		}
	}
	return time.Duration(ms) * time.Millisecond, maxAttempts, ms > 0 && maxAttempts > 0
}

func (e *LiveEngine) triggerRiskLocked(reason string) {
	if e.riskTriggered {
		return
	}
	e.riskTriggered = true
	e.riskTriggerTime = time.Now()
	e.riskReason = reason
	e.strategyEnabled = false
	e.logLocked("error", "风控触发：%s，停止策略并平仓", reason)
	e.cancelAllWorkingOrdersLocked()
	e.flattenLocked("风控止损")
	e.emitLocked(LiveEvent{Type: LiveEventRisk, Message: reason, Level: "error"})
}

func (e *LiveEngine) checkRiskLocked(now time.Time) {
	if !e.ready || e.riskTriggered || e.cfg.Risk.MaxDailyLossPct <= 0 {
		return
	}
	if !e.hasAnyTickLocked() {
		return // 等至少一笔行情到达再触发，保证风控平仓有对手价可报
	}
	acc := e.effectiveAccountLocked()
	if acc.DayStartEquity <= 0 {
		return
	}
	maxLoss := acc.DayStartEquity * e.cfg.Risk.MaxDailyLossPct
	if maxLoss > 0 && acc.DayPnL <= -maxLoss {
		e.triggerRiskLocked(fmt.Sprintf("日内亏损 %.2f 超过限额 %.2f", -acc.DayPnL, maxLoss))
	}
}

func (e *LiveEngine) checkPositionRiskLocked(now time.Time) {
	if e.riskTriggered {
		return
	}
	if e.cfg.Risk.MaxLossPct <= 0 && e.cfg.Risk.MaxLossPoints <= 0 {
		return
	}
	acc := e.effectiveAccountLocked()
	equity := acc.DayStartEquity
	if equity <= 0 {
		equity = acc.InitialBalance
	}
	ratioLimit := 0.0
	if e.cfg.Risk.MaxLossPct > 0 && equity > 0 {
		ratioLimit = equity * e.cfg.Risk.MaxLossPct
	}
	for _, sym := range e.symbols {
		if sym.pos.TotalQty() == 0 {
			continue
		}
		last := sym.pos.Last
		if last <= 0 && sym.hasTick {
			last = sym.latest.Last
		}
		if last <= 0 {
			continue
		}
		if sym.pos.LongQty > 0 {
			points := sym.pos.LongAvg - last
			loss := points * float64(sym.pos.LongQty)
			if hitLossLimit(points, loss, ratioLimit, e.cfg.Risk) {
				if e.triggerPositionExitLocked(sym, Sell, sym.pos.LongQty, "单笔亏损止损", 0) {
					e.logLocked("warn", "%s 单笔亏损止损：不利 %.4g 点，亏损 %.2f",
						sym.key, points, loss)
				}
			}
		}
		if sym.pos.ShortQty > 0 {
			points := last - sym.pos.ShortAvg
			loss := points * float64(sym.pos.ShortQty)
			if hitLossLimit(points, loss, ratioLimit, e.cfg.Risk) {
				if e.triggerPositionExitLocked(sym, Buy, sym.pos.ShortQty, "单笔亏损止损", 0) {
					e.logLocked("warn", "%s 单笔亏损止损：不利 %.4g 点，亏损 %.2f",
						sym.key, points, loss)
				}
			}
		}
	}
}

func hitLossLimit(points, loss, ratioLimit float64, risk LiveRisk) bool {
	if risk.MaxLossPoints > 0 && points >= risk.MaxLossPoints {
		return true
	}
	return ratioLimit > 0 && loss >= ratioLimit
}

func (e *LiveEngine) recordStopFromFillLocked(sym *liveSymbol, f Fill, realized float64) {
	if f.Qty <= 0 || f.Offset == OffsetOpen || f.Offset == 0 {
		return
	}
	reason := strings.TrimSpace(f.Reason)
	explicitStop := strings.Contains(reason, "止损")
	// A take-profit fill can still realize a loss through slippage or a bad
	// trigger price. It is not a stop-loss exit and must not start a stop
	// cooldown or consume the strategy's daily stop budget.
	if strings.Contains(reason, "止盈") && !explicitStop {
		return
	}
	if !explicitStop && realized >= -1e-9 {
		return
	}
	source := strings.TrimSpace(f.StrategyID)
	meta := e.orderMetaForIDLocked(f.OrderID)
	strategyMeta := meta != nil && meta.strategyOrder
	manualSource := !strategyMeta && (source == "" || strings.EqualFold(source, "manual"))
	riskSource := !strategyMeta && strings.EqualFold(source, "risk")
	strategySource := strategyMeta || (!manualSource && !riskSource)
	strategyKey := source
	if strategyMeta {
		strategyKey = e.strategyID
	}
	at := f.Time
	if at.IsZero() {
		at = time.Now()
	}
	fillID := strings.TrimSpace(f.OrderID)
	if fillID == "" {
		fillID = strings.TrimSpace(f.ID)
	}
	if fillID != "" && e.stopRisk.seenFills[fillID] {
		return
	}
	var eventKey string
	switch {
	case strategySource:
		eventKey = "strategy:" + strategyKey + "|" + sym.key
	case riskSource:
		tag := ""
		if meta != nil && meta.tag != tagAll {
			tag = meta.tag
		}
		eventKey = "risk:" + tag + "|" + sym.key
	default:
		eventKey = "manual:" + sym.key
	}
	if last, ok := e.stopRisk.lastEvent[eventKey]; ok {
		if delta := at.Sub(last); delta >= 0 && delta < liveStopEventTimeout {
			if fillID != "" {
				e.stopRisk.seenFills[fillID] = true
			}
			return
		}
	}
	if fillID != "" {
		e.stopRisk.seenFills[fillID] = true
	}
	e.stopRisk.lastEvent[eventKey] = at

	if riskSource && !explicitStop {
		e.startManualStopCooldownLocked(sym.key, at)
		return
	}
	if riskSource && explicitStop {
		// A tag-scoped risk close belongs only to that bucket: a manual stop
		// must not cool down/halt the strategy, and a strategy stop must not
		// cancel manual open orders or block manual re-entry.
		defaultTag, externalTag := e.defaultOrderTag(), e.externalOrderTag()
		if meta != nil && defaultTag != externalTag {
			switch meta.tag {
			case defaultTag:
				if e.strategyEnabled {
					e.startStrategyStopCooldownLocked(e.strategyID, sym.key, at)
				}
				return
			case externalTag:
				e.startManualStopCooldownLocked(sym.key, at)
				return
			}
			// tagAll or a custom tag can span both buckets; fall back to the
			// legacy symbol-wide behavior below.
		}
	}
	if manualSource || riskSource {
		e.startManualStopCooldownLocked(sym.key, at)
	}
	if strategySource {
		e.startStrategyStopCooldownLocked(strategyKey, sym.key, at)
	}
	if riskSource && explicitStop && e.strategyEnabled {
		e.startStrategyStopCooldownLocked(e.strategyID, sym.key, at)
	}
}

func (e *LiveEngine) startManualStopCooldownLocked(key string, at time.Time) {
	minutes := e.cfg.Risk.ManualStopCooldownMin
	if minutes <= 0 {
		return
	}
	until := at.Add(time.Duration(minutes) * time.Minute)
	if old := e.stopRisk.manualCooldown[key]; old.After(until) {
		until = old
	}
	e.stopRisk.manualCooldown[key] = until
	e.logLocked("warn", "%s 止损：手动开仓冷却 %d 分钟，至 %s",
		key, minutes, until.Format("15:04:05"))
	e.cancelOpenOrdersForLocked(key, func(o Order) bool {
		if meta := e.orderMeta[o.ID]; meta != nil && meta.strategyOrder {
			return false
		}
		return o.StrategyID == "" || strings.EqualFold(o.StrategyID, "manual")
	})
}

func (e *LiveEngine) startStrategyStopCooldownLocked(strategyID, key string, at time.Time) {
	mapKey := strategyID + "|" + key
	if e.stopRisk.halted[mapKey] {
		return
	}
	if minutes := e.cfg.Risk.StrategyStopCooldownMin; minutes > 0 {
		until := at.Add(time.Duration(minutes) * time.Minute)
		if old := e.stopRisk.strategyCooldown[mapKey]; old.After(until) {
			until = old
		}
		e.stopRisk.strategyCooldown[mapKey] = until
		e.logLocked("warn", "%s %s 止损：策略冷却 %d 分钟，至 %s",
			key, strategyID, minutes, until.Format("15:04:05"))
		e.cancelOpenOrdersForLocked(key, func(o Order) bool {
			if meta := e.orderMeta[o.ID]; meta != nil {
				return meta.strategyOrder
			}
			return strategyID != "" && !strings.EqualFold(strategyID, "manual") &&
				!strings.EqualFold(strategyID, "risk") && o.StrategyID == strategyID
		})
	}
	maxStops := e.cfg.Risk.StrategyMaxDailyStops
	if maxStops <= 0 {
		return
	}
	e.stopRisk.strategyStops[mapKey]++
	count := e.stopRisk.strategyStops[mapKey]
	if count >= maxStops {
		e.stopRisk.halted[mapKey] = true
		e.cancelOpenOrdersForLocked(key, func(o Order) bool {
			if meta := e.orderMeta[o.ID]; meta != nil {
				return meta.strategyOrder
			}
			return strategyID != "" && !strings.EqualFold(strategyID, "manual") &&
				!strings.EqualFold(strategyID, "risk") && o.StrategyID == strategyID
		})
		e.logLocked("error", "%s %s 今日止损 %d 次，已停跑至下一交易日", key, strategyID, count)
		return
	}
	e.logLocked("warn", "%s %s 今日止损 %d/%d 次", key, strategyID, count, maxStops)
}

func (e *LiveEngine) cancelOpenOrdersForLocked(key string, match func(Order) bool) {
	sym := e.symbols[key]
	if sym == nil || e.cfg.Broker == nil {
		return
	}
	for _, o := range e.orders {
		if o.Symbol != sym.contract || o.Offset != OffsetOpen || !IsActiveOrderStatus(o.Status) || !match(o) {
			continue
		}
		if err := e.cancelOrderLocked(o.ID); err != nil {
			e.logLocked("warn", "止损冷却撤单失败 %s：%v", o.ID, err)
			continue
		}
		e.logLocked("info", "止损冷却：撤销未成交开仓委托 %s %s", o.Symbol, o.ID)
	}
}

func (e *LiveEngine) checkOpenCooldownLocked(key, strategyID string, meta *liveOrderMeta, now time.Time) error {
	strategyID = strings.TrimSpace(strategyID)
	strategyOrder := meta != nil && meta.strategyOrder
	if !strategyOrder && (strategyID == "" || strings.EqualFold(strategyID, "manual")) {
		if e.cfg.Risk.ManualStopCooldownMin <= 0 {
			return nil
		}
		if until := e.stopRisk.manualCooldown[key]; now.Before(until) {
			return fmt.Errorf("%s 止损冷却中（剩余 %s），禁止手动开仓", key, formatLiveCooldown(until.Sub(now)))
		}
		return nil
	}
	if !strategyOrder && strings.EqualFold(strategyID, "risk") {
		return nil
	}
	mapKey := strategyID + "|" + key
	if e.cfg.Risk.StrategyMaxDailyStops > 0 && e.stopRisk.halted[mapKey] {
		return fmt.Errorf("策略今日止损 %d 次，已停跑，下一交易日再启动", e.stopRisk.strategyStops[mapKey])
	}
	if e.cfg.Risk.StrategyStopCooldownMin > 0 {
		if until := e.stopRisk.strategyCooldown[mapKey]; now.Before(until) {
			return fmt.Errorf("%s 止损冷却中（剩余 %s），禁止策略开仓", key, formatLiveCooldown(until.Sub(now)))
		}
	}
	return nil
}

func formatLiveCooldown(d time.Duration) string {
	if d <= 0 {
		return "0秒"
	}
	secs := int(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	if secs < 60 {
		return fmt.Sprintf("%d秒", secs)
	}
	minutes := secs / 60
	seconds := secs % 60
	if seconds == 0 {
		return fmt.Sprintf("%d分钟", minutes)
	}
	return fmt.Sprintf("%d分%d秒", minutes, seconds)
}

func (e *LiveEngine) alignStopLevels(sym *liveSymbol, stop, take float64) liveLevels {
	if sym != nil && sym.tickSize > 0 {
		stop = alignLivePrice(stop, sym.tickSize)
		take = alignLivePrice(take, sym.tickSize)
	}
	if stop < 0 {
		stop = 0
	}
	if take < 0 {
		take = 0
	}
	return liveLevels{Stop: stop, Take: take}
}

func (e *LiveEngine) setStopsForTagLocked(sym *liveSymbol, tag string, stop, take float64) {
	if sym == nil {
		return
	}
	lv := e.alignStopLevels(sym, stop, take)
	e.setTagLevelsLocked(sym, tag, lv)
	for _, dir := range []int{1, -1} {
		s := sym.book.slice(dir)
		for i := range *s {
			if (*s)[i].tag != tag {
				continue
			}
			(*s)[i].stop = lv.Stop
			(*s)[i].target = lv.Take
			if lv.Stop > 0 {
				(*s)[i].risk = math.Abs((*s)[i].entryPx - lv.Stop)
			} else {
				(*s)[i].risk = 0
			}
		}
	}
	display := e.displayLevelsLocked(sym)
	sym.pos.StopPrice = display.Stop
	sym.pos.TakePrice = display.Take
	e.stateDirty = true
	e.saveStateLocked()
}

// setStopsLocked keeps the legacy symbol-wide behavior: it updates every lot
// and every stored tag level. Tag-aware callers should use SetStopsForTag.
func (e *LiveEngine) setStopsLocked(sym *liveSymbol, stop, take float64) {
	if sym == nil {
		return
	}
	lv := e.alignStopLevels(sym, stop, take)
	sym.levels = lv
	if sym.tagLevels == nil {
		sym.tagLevels = make(map[string]liveLevels)
	}
	sym.tagLevels[e.defaultOrderTag()] = lv
	sym.tagLevels[e.externalOrderTag()] = lv
	for _, dir := range []int{1, -1} {
		s := sym.book.slice(dir)
		for i := range *s {
			(*s)[i].stop = lv.Stop
			(*s)[i].target = lv.Take
			if lv.Stop > 0 {
				(*s)[i].risk = math.Abs((*s)[i].entryPx - lv.Stop)
			} else {
				(*s)[i].risk = 0
			}
			sym.tagLevels[(*s)[i].tag] = lv
		}
	}
	for tag := range sym.tagLevels {
		sym.tagLevels[tag] = lv
	}
	sym.pos.StopPrice = lv.Stop
	sym.pos.TakePrice = lv.Take
	e.stateDirty = true
	e.saveStateLocked()
}

// ResetRisk 清除风控触发状态、止损冷却与单日止损计数，并把日内基准重置为
// 当前权益。
func (e *LiveEngine) ResetRisk() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.riskTriggered = false
	e.riskTriggerTime = time.Time{}
	e.riskReason = ""
	e.riskExitAt = make(map[string]time.Time)
	e.stopRisk = newLiveStopRisk(e.tradingDayNum)
	e.strategyEnabled = true
	eq := e.equityLocked(nil, 0)
	if e.hasAccount {
		e.account.DayStartEquity = eq
		e.account.DayPnL = 0
	}
	e.stateDirty = true
	e.saveStateLocked()
	e.logLocked("warn", "风控状态已重置，日内基准重置为 %.2f；止损冷却与策略止损次数已清零", eq)
}

// TriggerRiskStop 手动触发全局风控：停止策略、撤单并平掉全部持仓。
func (e *LiveEngine) TriggerRiskStop() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.riskTriggered {
		return
	}
	e.triggerRiskLocked("手动触发风控止损")
}

// SetReduceOnly 打开/关闭只减仓模式。
func (e *LiveEngine) SetReduceOnly(on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reduceOnly = on
	e.cfg.Risk.ReduceOnly = on
	if on {
		e.logLocked("warn", "只减仓模式已开启：禁止开仓")
	} else {
		e.logLocked("info", "只减仓模式已关闭")
	}
}
