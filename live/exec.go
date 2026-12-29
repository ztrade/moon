package live

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const liveOrderMissLimit = 3

// ---- Context 动作落地 ----

func (e *LiveEngine) applyActionsLocked(sym *liveSymbol, acts []liveAction) {
	for _, a := range acts {
		target := e.lookupSymbolLocked(a.symKey)
		if target == nil {
			target = sym
		}
		switch a.kind {
		case liveActOpen:
			e.applyOpenActionLocked(target, a)
		case liveActClose:
			e.applyCloseActionLocked(target, a)
		case liveActCancel:
			if a.client != "" {
				if err := e.cancelOrderLocked(a.client); err != nil {
					e.logLocked("warn", "撤单失败 %s：%v", a.client, err)
				}
				continue
			}
			for _, client := range e.intentClients[a.id] {
				if err := e.cancelOrderLocked(client); err != nil {
					e.logLocked("warn", "撤单失败 %s：%v", client, err)
				}
			}
		case liveActStops:
			e.setStopsForTagLocked(target, e.defaultOrderTag(), a.stopPx, a.takePx)
		}
	}
}

func (e *LiveEngine) applyOpenActionLocked(sym *liveSymbol, a liveAction) {
	if !sym.hasTick || sym.latest.Last <= 0 {
		e.logLocked("warn", "%s 开仓失败：尚无行情", sym.key)
		return
	}
	side := Buy
	if a.dir < 0 {
		side = Sell
	}
	var px float64
	if a.limit {
		px = alignLivePrice(a.px, sym.tickSize)
	} else {
		p, ok := e.marketablePriceLocked(sym, side)
		if !ok {
			e.logLocked("warn", "%s 开仓失败：盘口无价", sym.key)
			return
		}
		px = p
	}
	if px <= 0 {
		e.logLocked("warn", "%s 开仓失败：价格无效", sym.key)
		return
	}
	if err := checkStopTarget(a.dir, px, a.stop, a.target); err != nil {
		e.logLocked("warn", "%s 开仓失败：%v", sym.key, err)
		return
	}
	if e.cfg.ReadOnly {
		e.logLocked("warn", "%s 开仓被拒：只读模式", sym.key)
		return
	}
	lots := e.calcLotsLocked(sym, px, a.stop)
	if lots < 1 {
		e.logLocked("warn", "%s 开仓被拒：风险预算/保证金不足（无法开 1 手）", sym.key)
		return
	}
	meta := &liveOrderMeta{
		key: sym.key, open: true, dir: a.dir, strategyOrder: true,
		stop: a.stop, target: a.target, intentID: a.id,
		tag: e.defaultOrderTag(),
	}
	client, err := e.submitWithPriceLocked(sym, side, OffsetOpen, px, int(lots), "策略开仓", e.strategyID, false, meta)
	if err != nil {
		e.logLocked("warn", "%s 开仓失败：%v", sym.key, err)
		return
	}
	if a.id > 0 {
		e.intentClients[a.id] = append(e.intentClients[a.id], client)
	}
}

func (e *LiveEngine) applyCloseActionLocked(sym *liveSymbol, a liveAction) {
	tag := e.defaultOrderTag()
	meta := &liveOrderMeta{tag: tag, strategyOrder: true, intentID: a.id}
	if a.qty > 0 {
		if a.dir != 1 && a.dir != -1 {
			e.logLocked("warn", "%s 平仓失败：方向无效 %d", sym.key, a.dir)
			return
		}
		side := Sell
		if a.dir < 0 {
			side = Buy
		}
		// 策略只能平自己标签下的仓位，不能把同合约的手动/外部仓位算进来，
		// 也不能重复使用已被同标签活动平仓委托占用的可平量。
		available := e.availableCloseQtyForScopeLocked(sym, side, tag)
		if available <= 0 {
			e.logLocked("warn", "%s 策略平仓失败：策略可平持仓为 0", sym.key)
			return
		}
		qty := a.qty
		if qty > available {
			qty = available
		}
		clients, err := e.submitCloseOrderLocked(sym, side, 0, qty, "策略平仓", e.strategyID, false, true, meta)
		if a.id > 0 && len(clients) > 0 {
			e.intentClients[a.id] = append(e.intentClients[a.id], clients...)
		}
		if err != nil {
			e.logLocked("warn", "%s 平仓报单失败（已提交 %d 笔）：%v", sym.key, len(clients), err)
		}
		return
	}
	for _, dir := range []int{1, -1} {
		side := Sell
		if dir < 0 {
			side = Buy
		}
		total := e.availableCloseQtyForScopeLocked(sym, side, tag)
		if total < 1 {
			continue
		}
		n := partLotsLive(float64(total), a.frac)
		if n < 1 {
			continue
		}
		clients, err := e.submitCloseOrderLocked(sym, side, 0, int(n), "策略平仓", e.strategyID, false, true, meta)
		if a.id > 0 && len(clients) > 0 {
			e.intentClients[a.id] = append(e.intentClients[a.id], clients...)
		}
		if err != nil {
			e.logLocked("warn", "%s 平仓报单失败（已提交 %d 笔）：%v", sym.key, len(clients), err)
		}
	}
}

func partLotsLive(total, frac float64) float64 {
	if frac >= 1-1e-9 {
		return math.Floor(total + 1e-9)
	}
	if frac <= 0 || total < 1 {
		return 0
	}
	n := math.Floor(total*frac + 1e-9)
	if n < 1 {
		n = 1
	}
	if n > total {
		n = total
	}
	return n
}

// ---- 价格与手数 ----

func alignLivePrice(px, tick float64) float64 {
	if px <= 0 || tick <= 0 {
		return px
	}
	return math.Round(px/tick) * tick
}

func (e *LiveEngine) tickFreshLocked(sym *liveSymbol, now time.Time) bool {
	if !sym.hasTick || sym.latest.Last <= 0 || sym.lastTickAt.IsZero() {
		return false
	}
	maxAge := e.cfg.MaxTickAge
	if maxAge <= 0 {
		maxAge = 5 * time.Second
	}
	return now.Sub(sym.lastTickAt) <= maxAge
}

func (e *LiveEngine) marketablePriceLocked(sym *liveSymbol, side Side) (float64, bool) {
	if !sym.hasTick || sym.latest.Last <= 0 {
		return 0, false
	}
	t := sym.latest
	px := t.Last
	if side == Buy {
		if t.Asks[0].Px > 0 {
			px = t.Asks[0].Px
		}
	} else if t.Bids[0].Px > 0 {
		px = t.Bids[0].Px
	}
	px = alignLivePrice(px, sym.tickSize)
	if side == Buy && t.UpperLimit > 0 && px > t.UpperLimit {
		px = t.UpperLimit
	}
	if side == Sell && t.LowerLimit > 0 && px < t.LowerLimit {
		px = t.LowerLimit
	}
	return px, px > 0
}

func (e *LiveEngine) aggressiveExitPriceLocked(sym *liveSymbol, side Side) (float64, bool) {
	if !sym.hasTick || sym.latest.Last <= 0 {
		return 0, false
	}
	t := sym.latest
	tickSize := sym.tickSize
	slip := e.cfg.Risk.StopSlipTicks
	if slip < 0 {
		slip = 0
	}
	var px float64
	if side == Sell {
		px = t.Bids[0].Px
		if px <= 0 {
			px = t.Last
		}
		if tickSize > 0 {
			px -= float64(slip) * tickSize
			if t.LowerLimit > 0 && px < t.LowerLimit {
				px = t.LowerLimit
			}
			px = math.Floor(px/tickSize+1e-6) * tickSize
		}
	} else {
		px = t.Asks[0].Px
		if px <= 0 {
			px = t.Last
		}
		if tickSize > 0 {
			px += float64(slip) * tickSize
			if t.UpperLimit > 0 && px > t.UpperLimit {
				px = t.UpperLimit
			}
			px = math.Ceil(px/tickSize-1e-6) * tickSize
		}
	}
	return px, px > 0
}

func (e *LiveEngine) equityLocked(cur *liveSymbol, px float64) float64 {
	if e.hasAccount && e.account.Equity > 0 {
		return e.account.Equity
	}
	total := e.cash
	for _, sym := range e.symbols {
		mark := 0.0
		switch {
		case sym == cur && px > 0:
			mark = px
		case sym.hasTick:
			mark = sym.latest.Last
		case sym.pos.TotalQty() > 0:
			if sym.pos.LongQty > 0 {
				mark = sym.pos.LongAvg
			} else {
				mark = sym.pos.ShortAvg
			}
		}
		if mark <= 0 {
			continue
		}
		total += sym.book.unrealized(mark)
	}
	return total
}

func (e *LiveEngine) usedMarginLocked(cur *liveSymbol, px float64) float64 {
	var est float64
	for _, sym := range e.symbols {
		qty := sym.book.lots(1) + sym.book.lots(-1) + float64(sym.pos.UnconfirmedLong+sym.pos.UnconfirmedShort)
		if qty <= 0 {
			continue
		}
		mark := 0.0
		switch {
		case sym == cur && px > 0:
			mark = px
		case sym.hasTick:
			mark = sym.latest.Last
		case sym.pos.LongQty > 0:
			mark = sym.pos.LongAvg
		case sym.pos.ShortQty > 0:
			mark = sym.pos.ShortAvg
		}
		if mark <= 0 {
			continue
		}
		est += sym.spec.MarginPerLot(mark) * qty
	}
	if e.hasAccount {
		est = max(est, e.account.Margin)
	}
	for _, o := range e.orders {
		if o.Offset != OffsetOpen {
			continue
		}
		if s := e.lookupSymbolLocked(o.Symbol); s != nil {
			est += s.spec.MarginPerLot(o.Price) * float64(e.openReserveLocked(o))
		}
	}
	return est
}

func (e *LiveEngine) calcLotsLocked(sym *liveSymbol, refPx, stop float64) float64 {
	risk := math.Abs(refPx - stop)
	if risk <= 0 {
		return 0
	}
	lots := math.Inf(1)
	if e.cfg.RiskMoney > 0 {
		lots = math.Floor(e.cfg.RiskMoney / risk)
	}
	if e.cfg.MaxLots > 0 {
		lots = math.Min(lots, e.cfg.MaxLots)
	}
	if mpl := sym.spec.MarginPerLot(refPx); mpl > 0 {
		avail := e.equityLocked(sym, refPx)*e.cfg.MarginCapPct/100.0 - e.usedMarginLocked(sym, refPx)
		if avail < mpl {
			return 0
		}
		lots = math.Min(lots, math.Floor(avail/mpl))
	}
	lots = math.Floor(lots)
	if lots < 1 || math.IsInf(lots, 1) {
		return 0
	}
	return lots
}

func (e *LiveEngine) positionLimitLocked(key string) int {
	for k, limit := range e.cfg.Risk.SymbolMaxPositions {
		if limit > 0 && strings.EqualFold(strings.TrimSpace(k), key) {
			return limit
		}
	}
	if e.cfg.Risk.MaxPosition > 0 {
		return e.cfg.Risk.MaxPosition
	}
	return 0
}

func (e *LiveEngine) openReserveLocked(o Order) int {
	return activeOrderRemaining(o) + max(0, e.orderUnappliedFilledQtyForOrderLocked(o)-max(0, e.orderPosApplied[o.ID]-e.orderBookApplied[o.ID]))
}

func (e *LiveEngine) pendingOpenQtyLocked(sym *liveSymbol) int {
	pending := 0
	for _, o := range e.orders {
		if !strings.EqualFold(strings.TrimSpace(o.Symbol), sym.contract) {
			continue
		}
		if o.Offset != OffsetOpen {
			continue
		}
		pending += e.openReserveLocked(o)
	}
	return pending
}

func (e *LiveEngine) totalPositionLocked(sym *liveSymbol) int {
	n := int(math.Floor(sym.book.lots(1) + sym.book.lots(-1) + 1e-9))
	if sym.hasPos {
		if p := sym.pos.TotalQty(); p > n {
			n = p
		}
	}
	return n + sym.pos.UnconfirmedLong + sym.pos.UnconfirmedShort + e.pendingOpenQtyLocked(sym)
}

func (e *LiveEngine) availableCloseQtyLocked(sym *liveSymbol, side Side) int {
	var total, frozen int
	if sym.hasPos {
		switch {
		case side == Sell && sym.pos.LongQty > 0:
			total, frozen = sym.pos.LongQty, sym.pos.ShortFrozen
		case side == Buy && sym.pos.ShortQty > 0:
			total, frozen = sym.pos.ShortQty, sym.pos.LongFrozen
		default:
			return 0
		}
	} else {
		switch {
		case side == Sell && sym.book.lots(1) > 0:
			total = int(math.Floor(sym.book.lots(1) + 1e-9))
		case side == Buy && sym.book.lots(-1) > 0:
			total = int(math.Floor(sym.book.lots(-1) + 1e-9))
		default:
			return 0
		}
	}
	var snapshotCommitted, newCommitted, brokerCommitted int
	localFrozen := sym.snapshotCloseFrozen[side]
	for _, o := range e.orders {
		if o.Symbol != sym.contract || o.Side != side || !o.Offset.IsClose() {
			continue
		}
		reserved := e.closeOrderPosReservedQtyLocked(o)
		meta := e.orderMeta[o.ID]
		switch {
		case meta == nil:
			if !sym.freezeAsOf.IsZero() && o.Time.After(sym.freezeAsOf) {
				newCommitted += reserved
			} else {
				brokerCommitted += reserved
			}
		case meta.snapshotSeq >= e.snapshotSeq || !meta.submittedBy(sym.lastPositionAt):
			newCommitted += reserved
		default:
			snapshotCommitted += max(0, reserved-localFrozen[o.ID])
		}
	}
	// Orders discovered through the broker can already account for the
	// snapshot's unattributed freeze. They cannot overlap known local freezes.
	unattributed := frozen
	for _, qty := range localFrozen {
		unattributed -= qty
	}
	frozen += max(0, brokerCommitted-unattributed)
	poolDir := -1
	if side == Sell {
		poolDir = 1
	}
	snapshotCommitted = max(0, snapshotCommitted-sym.snapshotCloseReserveCredit[poolDir])
	return max(0, total-frozen-snapshotCommitted-newCommitted)
}

func (e *LiveEngine) closeDateQtyLocked(sym *liveSymbol, side Side) (today, yesterday int) {
	if sym.hasPos {
		switch {
		case side == Sell && sym.pos.LongQty > 0:
			return sym.pos.LongToday, sym.pos.LongYd
		case side == Buy && sym.pos.ShortQty > 0:
			return sym.pos.ShortToday, sym.pos.ShortYd
		default:
			return 0, 0
		}
	}
	// 柜台持仓尚未返回时，本地成交形成的仓位按今仓处理。
	switch {
	case side == Sell && sym.book.lots(1) > 0:
		return int(math.Floor(sym.book.lots(1) + 1e-9)), 0
	case side == Buy && sym.book.lots(-1) > 0:
		return int(math.Floor(sym.book.lots(-1) + 1e-9)), 0
	}
	return 0, 0
}

func (e *LiveEngine) bookDateQtyLocked(sym *liveSymbol, side Side, tag string, all bool) (today, yesterday int, found bool) {
	dir := -1
	if side == Sell {
		dir = 1
	}
	day := e.tradingDayNum
	if sym.lastDay != 0 {
		day = sym.lastDay
	}
	s := sym.book.slice(dir)
	for _, l := range *s {
		if l.lots <= 1e-9 {
			continue
		}
		if !all && l.tag != tag {
			continue
		}
		found = true
		qty := int(math.Floor(l.lots + 1e-9))
		if qty <= 0 {
			continue
		}
		if l.openedDay == 0 || l.openedDay == day {
			today += qty
		} else {
			yesterday += qty
		}
	}
	return today, yesterday, found
}

func (e *LiveEngine) closeDateTotalsLocked(sym *liveSymbol, side Side) (today, yesterday int) {
	today, yesterday, found := e.bookDateQtyLocked(sym, side, "", true)
	if found {
		return today, yesterday
	}
	return e.closeDateQtyLocked(sym, side)
}

func (e *LiveEngine) orderUnappliedFilledQtyForOrderLocked(o Order) int {
	if o.Filled <= 0 && e.orderFillQty[o.ID] <= 0 {
		return 0
	}
	// Only orders submitted by this engine have an order meta entry; never
	// reserve synthetic/historical fill rows that are not tied to a live order.
	if e.orderMeta[o.ID] == nil {
		return 0
	}
	filled := o.Filled
	if q := e.orderFillQty[o.ID]; q > filled {
		filled = q
	}
	applied := e.orderBookApplied[o.ID]
	if filled <= applied {
		return 0
	}
	return filled - applied
}

// closeOrderCommittedQtyLocked is the quantity a close order still reserves:
// the active unfilled remainder plus confirmed fills that have not yet been
// applied to the local position book by a fill callback.
func (e *LiveEngine) closeOrderCommittedQtyLocked(o Order) int {
	if !o.Offset.IsClose() {
		return 0
	}
	committed := 0
	if IsActiveOrderStatus(o.Status) && o.Filled < o.Qty {
		committed += o.Qty - o.Filled
	}
	committed += e.orderUnappliedFilledQtyForOrderLocked(o)
	return committed
}

func activeOrderRemaining(o Order) int {
	if !IsActiveOrderStatus(o.Status) || o.Filled >= o.Qty {
		return 0
	}
	return o.Qty - o.Filled
}

// recordSnapshotFrozenLocked attributes frozen lots only when the new
// aggregate can cover every acknowledged remainder on that side while
// preserving the previous snapshot's unattributed frozen quantity.
func (e *LiveEngine) recordSnapshotFrozenLocked(sym *liveSymbol, p BrokerPosition, queryAt time.Time) (possiblyLocal [Sell + 1]int) {
	var candidates [Sell + 1]map[string]int
	var required [Sell + 1]int
	for _, o := range e.orders {
		if o.Symbol != sym.contract || !o.Offset.IsClose() || (o.Side != Buy && o.Side != Sell) {
			continue
		}
		meta := e.orderMeta[o.ID]
		working, acknowledged := e.orderWorking[o.ID]
		remaining := activeOrderRemaining(o)
		if remaining == 0 || meta == nil || meta.cancelPending || !acknowledged || working.snapshotSeq >= e.snapshotSeq {
			continue
		}
		if !queryAt.IsZero() && queryAt.Before(working.at) {
			// A working report received during the query cannot prove this
			// snapshot already included the order's frozen lots.
			continue
		}
		if candidates[o.Side] == nil {
			candidates[o.Side] = make(map[string]int)
		}
		candidates[o.Side][o.ID] = remaining
		required[o.Side] += remaining
	}
	previous := [Sell + 1]int{Buy: sym.pos.LongFrozen, Sell: sym.pos.ShortFrozen}
	next := [Sell + 1]int{Buy: p.LongFrozen, Sell: p.ShortFrozen}
	for _, side := range [...]Side{Buy, Sell} {
		unattributed := previous[side]
		for _, qty := range sym.snapshotCloseFrozen[side] {
			unattributed -= qty
		}
		unattributed = max(0, unattributed)
		sym.snapshotExternalFrozen[side] = min(next[side], max(unattributed, sym.snapshotExternalFrozen[side]))
		qtyChanged := (side == Sell && p.LongQty != sym.pos.LongQty) ||
			(side == Buy && p.ShortQty != sym.pos.ShortQty)
		switch {
		case next[side] < previous[side] && !qtyChanged:
			// The canceled order may be local or external. Count the possible
			// overlap for reservations, but retain the external freeze on release.
			possiblyLocal[side] = min(required[side], next[side])
		default:
			possiblyLocal[side] = max(0, next[side]-unattributed)
		}
		if required[side] > possiblyLocal[side] {
			candidates[side] = nil
		}
	}
	sym.snapshotCloseFrozen = candidates
	return possiblyLocal
}

func (e *LiveEngine) releaseSnapshotFrozenLocked(sym *liveSymbol, o Order, delta int) {
	if sym == nil || delta <= 0 || !o.Offset.IsClose() || (o.Side != Buy && o.Side != Sell) {
		return
	}
	frozen := sym.snapshotCloseFrozen[o.Side]
	release := min(delta, frozen[o.ID])
	if release == 0 {
		return
	}
	if frozen[o.ID] == release {
		delete(frozen, o.ID)
	} else {
		frozen[o.ID] -= release
	}
	if o.Side == Sell {
		sym.pos.ShortFrozen = max(sym.snapshotExternalFrozen[Sell], sym.pos.ShortFrozen-release)
	} else {
		sym.pos.LongFrozen = max(sym.snapshotExternalFrozen[Buy], sym.pos.LongFrozen-release)
	}
}

// closeOrderPosReservedQtyLocked excludes fills already covered by the
// position snapshot (orderPosApplied).
func (e *LiveEngine) closeOrderPosReservedQtyLocked(o Order) int {
	return e.closeOrderPosReservedForOrderLocked(o)
}

func (e *LiveEngine) closeOrderPosReservedForOrderLocked(o Order) int {
	if !o.Offset.IsClose() {
		return 0
	}
	committed := 0
	if IsActiveOrderStatus(o.Status) && o.Filled < o.Qty {
		committed += o.Qty - o.Filled
	}
	if e.orderMeta[o.ID] != nil {
		filled := e.orderFilledQtyLocked(o)
		applied := e.orderBookApplied[o.ID]
		covered := e.orderPosApplied[o.ID]
		floor := applied
		if covered > floor {
			floor = covered
		}
		if filled > floor {
			committed += filled - floor
		}
	}
	return committed
}

// usedCloseDateQtyLocked returns today/yesterday quantities already committed
// by close orders: active order remainder plus confirmed fills whose fill
// callback has not yet been applied to the book.
func (e *LiveEngine) usedCloseDateQtyLocked(sym *liveSymbol, side Side) (today, yesterday int) {
	add := func(offset Offset, qty int) {
		if qty <= 0 {
			return
		}
		switch offset {
		case OffsetCloseToday:
			today += qty
		case OffsetCloseYesterday:
			yesterday += qty
		}
	}
	for _, o := range e.orders {
		if o.Symbol != sym.contract || o.Side != side || !o.Offset.IsClose() {
			continue
		}
		add(o.Offset, e.closeOrderCommittedQtyLocked(o))
	}
	return today, yesterday
}

// usedCloseDateQtyForScopeLocked is the tag-scoped counterpart of
// usedCloseDateQtyLocked. A tag's own close orders must reserve that tag's
// today/yesterday lots even when other tags still hold lots in the same date
// bucket.
func (e *LiveEngine) usedCloseDateQtyForScopeLocked(sym *liveSymbol, side Side, scope string) (today, yesterday int) {
	if scope == tagAll {
		return e.usedCloseDateQtyLocked(sym, side)
	}
	add := func(offset Offset, qty int) {
		if qty <= 0 {
			return
		}
		switch offset {
		case OffsetCloseToday:
			today += qty
		case OffsetCloseYesterday:
			yesterday += qty
		}
	}
	for _, o := range e.orders {
		if o.Symbol != sym.contract || o.Side != side || !o.Offset.IsClose() {
			continue
		}
		meta := e.orderMetaForIDLocked(o.ID)
		if meta == nil || (meta.tag != scope && meta.tag != tagAll) {
			continue
		}
		add(o.Offset, e.closeOrderCommittedQtyLocked(o))
	}
	return today, yesterday
}

func (e *LiveEngine) availableCloseDatesLocked(sym *liveSymbol, side Side) (today, yesterday int) {
	allToday, allYd := e.closeDateTotalsLocked(sym, side)
	usedToday, usedYd := e.usedCloseDateQtyLocked(sym, side)
	return max(0, allToday-usedToday), max(0, allYd-usedYd)
}

func (e *LiveEngine) closeDateQtyForOrderLocked(sym *liveSymbol, side Side, qty int, tag string, fallback bool) (today, yesterday int) {
	freeAllToday, freeAllYd := e.availableCloseDatesLocked(sym, side)
	if tag == tagAll || qty > freeAllToday+freeAllYd {
		return freeAllToday, freeAllYd
	}
	ownToday, ownYd, found := e.bookDateQtyLocked(sym, side, tag, false)
	if !found {
		return freeAllToday, freeAllYd
	}
	usedOwnToday, usedOwnYd := e.usedCloseDateQtyForScopeLocked(sym, side, tag)
	ownToday = min(freeAllToday, max(0, ownToday-usedOwnToday))
	ownYd = min(freeAllYd, max(0, ownYd-usedOwnYd))
	if fallback && qty > ownToday+ownYd {
		// The caller submits the today leg first. Leave room for the tag's
		// available yesterday lots before using another tag's today lots.
		return min(freeAllToday, qty-ownYd), freeAllYd
	}
	return ownToday, ownYd
}

// ---- 报单与撤单 ----

func (e *LiveEngine) submitCloseOrderLocked(sym *liveSymbol, side Side, price float64, qty int,
	reason, strategyID string, bypass, market bool, meta *liveOrderMeta,
) ([]string, error) {
	if qty <= 0 {
		return nil, fmt.Errorf("数量必须大于 0")
	}
	if market {
		p, ok := e.marketablePriceLocked(sym, side)
		if !ok {
			return nil, fmt.Errorf("%s 尚无行情", sym.key)
		}
		price = p
	}
	if price <= 0 {
		return nil, fmt.Errorf("价格必须大于 0")
	}
	price = alignLivePrice(price, sym.tickSize)
	if sym.exchange == "SHFE" || sym.exchange == "INE" {
		today, yesterday := e.closeDateQtyForOrderLocked(sym, side, qty, meta.tag, meta.fallbackClose)
		if qty > today+yesterday {
			return nil, fmt.Errorf("%s 可平今昨数量不足（今 %d / 昨 %d，需 %d）", sym.key, today, yesterday, qty)
		}
		if today > 0 && yesterday > 0 && qty > today && qty <= today+yesterday {
			if !bypass {
				if err := e.checkCloseQtyLocked(sym, side, qty); err != nil {
					return nil, err
				}
			}
			meta1, meta2 := splitOrderMeta(meta)
			c1, err := e.submitWithPriceLocked(sym, side, OffsetCloseToday, price, today, reason, strategyID, bypass, meta1)
			if err != nil {
				return nil, err
			}
			c2, err := e.submitWithPriceLocked(sym, side, OffsetCloseYesterday, price, qty-today, reason, strategyID, bypass, meta2)
			if err != nil {
				return []string{c1}, err
			}
			return []string{c1, c2}, nil
		}
		var offset Offset
		switch {
		case today > 0 && (yesterday == 0 || qty <= today):
			offset = OffsetCloseToday
		case yesterday > 0:
			offset = OffsetCloseYesterday
		default:
			offset = OffsetClose
		}
		c, err := e.submitWithPriceLocked(sym, side, offset, price, qty, reason, strategyID, bypass, meta)
		if err != nil {
			return nil, err
		}
		return []string{c}, nil
	}
	c, err := e.submitWithPriceLocked(sym, side, OffsetClose, price, qty, reason, strategyID, bypass, meta)
	if err != nil {
		return nil, err
	}
	return []string{c}, nil
}

func splitOrderMeta(meta *liveOrderMeta) (*liveOrderMeta, *liveOrderMeta) {
	if meta.orderRef == "" {
		return meta, meta
	}
	base, err := strconv.ParseUint(meta.orderRef, 10, 64)
	if err != nil {
		return meta, meta
	}
	m1 := *meta
	m2 := *meta
	m1.orderRef = strconv.FormatUint(base, 10)
	m2.orderRef = strconv.FormatUint(base+1, 10)
	return &m1, &m2
}

func (e *LiveEngine) submitWithPriceLocked(sym *liveSymbol, side Side, offset Offset,
	price float64, qty int, reason, strategyID string, bypass bool, meta *liveOrderMeta,
) (string, error) {
	if e.started && !e.ready {
		return "", fmt.Errorf("引擎交易通道尚未就绪")
	}
	if e.cfg.ReadOnly {
		return "", fmt.Errorf("只读模式，禁止下单")
	}
	if e.cfg.Broker == nil {
		return "", fmt.Errorf("没有交易通道")
	}
	if offset != OffsetOpen && !offset.IsClose() {
		return "", fmt.Errorf("开平标志无效")
	}
	if side != Buy && side != Sell {
		return "", fmt.Errorf("买卖方向无效")
	}
	if qty <= 0 {
		return "", fmt.Errorf("数量必须大于 0")
	}
	if price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		return "", fmt.Errorf("价格必须是有限正数")
	}
	if !sym.hasTick || sym.latest.Last <= 0 {
		return "", fmt.Errorf("%s 尚无行情", sym.key)
	}
	t := sym.latest
	price = alignLivePrice(price, sym.tickSize)
	if price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		return "", fmt.Errorf("价格必须是有限正数")
	}
	if t.UpperLimit > 0 && price > t.UpperLimit {
		return "", fmt.Errorf("报价 %.2f 高于涨停价 %.2f", price, t.UpperLimit)
	}
	if t.LowerLimit > 0 && price < t.LowerLimit {
		return "", fmt.Errorf("报价 %.2f 低于跌停价 %.2f", price, t.LowerLimit)
	}
	if reason == "" {
		manualOrder := strategyID == "manual" && (meta == nil || !meta.strategyOrder)
		if offset == OffsetOpen {
			if manualOrder {
				reason = "手动开仓"
			} else {
				reason = "开仓"
			}
		} else if manualOrder {
			reason = "手动平仓"
		} else {
			reason = "平仓"
		}
	}
	if !bypass {
		if e.feedOutage != nil || (e.hasStatus && !e.connected) {
			return "", fmt.Errorf("%s 行情连接断开，禁止下单", sym.key)
		}
		if !e.tickFreshLocked(sym, time.Now()) {
			return "", fmt.Errorf("%s 行情已过期，禁止使用缓存报价下单", sym.key)
		}
	}
	if offset == OffsetOpen {
		if !bypass {
			if sym.pos.UnconfirmedLong+sym.pos.UnconfirmedShort > 0 {
				return "", fmt.Errorf("%s 正等待成交与柜台持仓对账", sym.key)
			}
			if issue := e.feedIssues[sym.key]; issue != nil {
				return "", fmt.Errorf("%s 行情订阅异常，禁止开仓", sym.key)
			}
			if e.riskTriggered {
				return "", fmt.Errorf("风控已触发，禁止新开仓")
			}
			if e.reduceOnly {
				return "", fmt.Errorf("只减仓模式已开启，禁止开仓")
			}
			if strategyID == e.strategyID && !e.strategyEnabled {
				return "", fmt.Errorf("策略已暂停，禁止开仓")
			}
			ts := int64(t.Ts)
			if e.cfg.FlatBefore > 0 && FlatWindow(ts, sym.spec, e.cfg.FlatBefore) {
				return "", fmt.Errorf("临近强平窗口，禁止开仓")
			}
			if err := e.checkOpenCooldownLocked(sym.key, strategyID, meta, time.Now()); err != nil {
				return "", err
			}
			if e.cfg.Risk.MaxOrderQty > 0 && qty > e.cfg.Risk.MaxOrderQty {
				return "", fmt.Errorf("超过单笔上限 %d 手", e.cfg.Risk.MaxOrderQty)
			}
			if limit := e.positionLimitLocked(sym.key); limit > 0 {
				projected := e.totalPositionLocked(sym) + qty
				if projected > limit {
					return "", fmt.Errorf("%s 超过最大持仓 %d 手", sym.key, limit)
				}
			}
			if e.cfg.Risk.MaxPriceDevPct > 0 && t.Last > 0 {
				dev := math.Abs(price-t.Last) / t.Last * 100
				if dev > e.cfg.Risk.MaxPriceDevPct {
					return "", fmt.Errorf("报价偏离最新价 %.2f%%，超过阈值 %.2f%%", dev, e.cfg.Risk.MaxPriceDevPct)
				}
			}
		}
	} else if offset.IsClose() && !bypass {
		if err := e.checkCloseQtyLocked(sym, side, qty); err != nil {
			return "", err
		}
		if offset == OffsetCloseToday || offset == OffsetCloseYesterday {
			today, yesterday := e.availableCloseDatesLocked(sym, side)
			available := today
			if offset == OffsetCloseYesterday {
				available = yesterday
			}
			if qty > available {
				return "", fmt.Errorf("%s %s数量 %d 超过可平数量 %d", sym.key, offset, qty, available)
			}
		}
	}

	e.nextOrder++
	clientID := fmt.Sprintf("ORD-%06d", e.nextOrder)
	o := Order{
		ID: clientID, Symbol: sym.contract, Exchange: sym.exchange,
		Side: side, Offset: offset, Price: price, Qty: qty,
		Status: OrderPending, Time: time.Now(), Reason: reason, StrategyID: strategyID,
	}
	e.orders = append(e.orders, o)
	e.pruneOrdersLocked()
	cp := *meta
	cp.key = sym.key
	cp.snapshotSeq = e.snapshotSeq
	cp.submittedAt = o.Time
	if offset == OffsetOpen {
		cp.open = true
	}
	e.orderMeta[clientID] = &cp
	idx := len(e.orders) - 1
	e.emitOrderLocked(sym, e.orders[idx])
	orderRef := meta.orderRef
	err := e.cfg.Broker.PlaceOrder(OrderRequest{
		ClientID: clientID, OrderRef: orderRef, Symbol: sym.contract, Exchange: sym.exchange,
		Side: side, Offset: offset, Price: price, Qty: qty,
		Reason: reason, StrategyID: strategyID,
	})
	if err != nil {
		e.orders[idx].Status = OrderRejected
		e.orders[idx].Reason = err.Error()
		e.logLocked("error", "报单失败 %s %s：%v", clientID, sym.key, err)
		e.emitOrderLocked(sym, e.orders[idx])
		return "", err
	}
	e.logLocked("info", "报单 %s %s %s %s %d 手 @ %.2f %s", clientID, sym.key, side, offset, qty, price, reason)
	return clientID, nil
}

func (e *LiveEngine) checkCloseQtyLocked(sym *liveSymbol, side Side, qty int) error {
	available := e.availableCloseQtyLocked(sym, side)
	if available <= 0 {
		return fmt.Errorf("无持仓可平（可用 0，可能已被挂单冻结）")
	}
	if qty > available {
		return fmt.Errorf("平仓数量 %d 超过可平持仓 %d（已扣除冻结）", qty, available)
	}
	return nil
}

func (e *LiveEngine) emitOrderLocked(sym *liveSymbol, o Order) {
	key := ""
	if sym != nil {
		key = sym.key
	}
	cp := o
	e.emitLocked(LiveEvent{Type: LiveEventOrder, Key: key, Symbol: o.Symbol, Order: &cp})
}

func (e *LiveEngine) orderIndexLocked(id string) int {
	id = strings.TrimSpace(id)
	if id == "" {
		return -1
	}
	for i := range e.orders {
		if e.orders[i].ID == id {
			return i
		}
	}
	found := -1
	for i, o := range e.orders {
		if o.OrderSysID == id || o.OrderRef == id {
			if found >= 0 {
				return -1
			}
			found = i
		}
	}
	return found
}

func (e *LiveEngine) findOrderLocked(id string) (Order, bool) {
	idx := e.orderIndexLocked(id)
	if idx < 0 {
		return Order{}, false
	}
	return e.orders[idx], true
}

func (e *LiveEngine) intentActiveLocked(id int64) bool {
	for _, client := range e.intentClients[id] {
		if o, ok := e.findOrderLocked(client); ok && IsActiveOrderStatus(o.Status) && o.Filled < o.Qty {
			return true
		}
	}
	return false
}

func (e *LiveEngine) activeStrategyOrdersLocked(sym *liveSymbol) []string {
	var out []string
	for _, o := range e.orders {
		if o.Symbol != sym.contract {
			continue
		}
		if meta := e.orderMeta[o.ID]; meta != nil {
			if !meta.strategyOrder {
				continue
			}
		} else if o.StrategyID != e.strategyID || e.strategyID == "" ||
			strings.EqualFold(e.strategyID, "manual") || strings.EqualFold(e.strategyID, "risk") {
			continue
		}
		if IsActiveOrderStatus(o.Status) && o.Filled < o.Qty {
			out = append(out, o.ID)
		}
	}
	return out
}

func (e *LiveEngine) cancelOrderLocked(clientID string) error {
	if e.cfg.ReadOnly {
		return fmt.Errorf("只读模式，禁止撤单")
	}
	if e.cfg.Broker == nil {
		return fmt.Errorf("没有交易通道，无法撤单")
	}
	idx := e.orderIndexLocked(clientID)
	if idx < 0 {
		return fmt.Errorf("委托 %s 不存在", clientID)
	}
	o := e.orders[idx]
	if !IsActiveOrderStatus(o.Status) {
		return nil
	}
	err := e.cfg.Broker.CancelOrder(o.ID)
	if err != nil && o.OrderSysID != "" && e.orderIndexLocked(o.OrderSysID) == idx {
		err = e.cfg.Broker.CancelOrder(o.OrderSysID)
	}
	if err != nil && o.OrderRef != "" && e.orderIndexLocked(o.OrderRef) == idx {
		err = e.cfg.Broker.CancelOrder(o.OrderRef)
	}
	if err != nil {
		e.logLocked("error", "撤单失败 %s：%v", o.ID, err)
		return err
	}
	if meta := e.orderMeta[o.ID]; meta != nil && o.Offset.IsClose() {
		meta.cancelPending = true
	}
	e.logLocked("info", "撤单请求已发送 %s", o.ID)
	return nil
}

// ---- 交易通道事件 ----

func (e *LiveEngine) handleBrokerEvent(ev BrokerEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch ev.Type {
	case EventOrder:
		if ev.Order != nil {
			e.handleOrderLocked(*ev.Order)
		}
	case EventFill:
		if ev.Fill != nil {
			e.applyBrokerFillLocked(*ev.Fill)
		}
	case EventFills:
		e.mergeHistoricalFillsLocked(ev.Fills)
	case EventPositions:
		if ev.PositionDay > 0 {
			e.rollDayLocked(ev.PositionDay)
		}
		e.applyPositionsLocked(ev.Positions, ev.SyncedAt, ev.PositionResponseAt, ev.PositionAsOf)
	case EventAccount:
		if ev.Account != nil {
			e.applyAccountLocked(*ev.Account)
		}
	case EventInstruments:
		e.applyInstrumentsLocked(ev.Instruments)
	case EventOrdersSynced:
		e.handleOrdersSyncedLocked(ev)
	case EventCancelRejected:
		e.handleCancelRejectedLocked(ev)
	case EventLog:
		e.logLocked("info", "%s", ev.Message)
	case EventError:
		e.logLocked("error", "%s", ev.Message)
	}
}

func (e *LiveEngine) handleOrderLocked(in Order) {
	merged, changed := e.upsertOrderLocked(in)
	delete(e.orderMisses, merged.ID)
	if in.Status == OrderWorking || (in.Status == OrderPartial && merged.Offset.IsClose()) {
		e.recordOrderWorkingLocked(merged.ID)
	}
	if sym := e.lookupSymbolLocked(merged.Symbol); sym != nil {
		if changed {
			e.logLocked("info", "委托 %s %s %s %d/%d %s",
				merged.ID, sym.key, merged.Side, merged.Filled, merged.Qty, merged.Status)
			e.emitOrderLocked(sym, merged)
		}
		e.handlePendingOrderLocked(merged)
		e.reconcilePendingExitsLocked(sym, nil)
	}
}

func (e *LiveEngine) recordOrderWorkingLocked(id string) {
	if e.orderWorking == nil {
		e.orderWorking = make(map[string]liveOrderWorking)
	}
	if _, exists := e.orderWorking[id]; !exists {
		e.orderWorking[id] = liveOrderWorking{snapshotSeq: e.snapshotSeq, at: time.Now()}
	}
}

func (e *LiveEngine) pruneOrdersLocked() {
	if len(e.orders) <= maxLiveOrders {
		return
	}
	for i, o := range e.orders[:len(e.orders)-1] {
		if IsActiveOrderStatus(o.Status) || e.orderUnappliedFilledQtyForOrderLocked(o) > 0 {
			continue
		}
		pinned := false
		for _, p := range e.pendingExits {
			if slices.Contains(p.OrderIDs, o.ID) {
				pinned = true
				break
			}
		}
		if pinned {
			continue
		}
		if meta := e.orderMeta[o.ID]; meta != nil && meta.intentID != 0 {
			ids := slices.DeleteFunc(e.intentClients[meta.intentID], func(id string) bool { return id == o.ID })
			if len(ids) == 0 {
				delete(e.intentClients, meta.intentID)
			} else {
				e.intentClients[meta.intentID] = ids
			}
		}
		delete(e.orderMeta, o.ID)
		delete(e.orderMisses, o.ID)
		delete(e.orderWorking, o.ID)
		delete(e.orderFillQty, o.ID)
		delete(e.orderBookApplied, o.ID)
		delete(e.orderPosApplied, o.ID)
		e.orders = slices.Delete(e.orders, i, i+1)
		return
	}
}

func (e *LiveEngine) upsertOrderLocked(o Order) (Order, bool) {
	idx := -1
	for i := range e.orders {
		old := e.orders[i]
		if old.ID != "" && o.ID != "" && old.ID == o.ID {
			idx = i
			break
		}
		if o.OrderSysID != "" && old.OrderSysID == o.OrderSysID && strings.EqualFold(old.Exchange, o.Exchange) && strings.EqualFold(old.Symbol, o.Symbol) {
			idx = i
			break
		}
	}
	if idx < 0 {
		if o.Time.IsZero() {
			o.Time = time.Now()
		}
		e.orders = append(e.orders, o)
		e.pruneOrdersLocked()
		return o, true
	}
	old := e.orders[idx]
	update := o
	if update.Time.IsZero() {
		update.Time = old.Time
		if update.Time.IsZero() {
			update.Time = time.Now()
		}
	}
	if old.ID != "" {
		update.ID = old.ID
	}
	if update.OrderRef == "" {
		update.OrderRef = old.OrderRef
	}
	if update.OrderSysID == "" {
		update.OrderSysID = old.OrderSysID
	}
	if update.Exchange == "" {
		update.Exchange = old.Exchange
	}
	if old.StrategyID != "" {
		update.StrategyID = old.StrategyID
	}
	if old.Reason != "" && old.Reason != "查询" && !strings.HasPrefix(old.Reason, "CTP:") {
		update.Reason = old.Reason
	} else if update.Reason == "" || update.Reason == "查询" || strings.HasPrefix(update.Reason, "CTP:") {
		if old.Reason != "" {
			update.Reason = old.Reason
		}
	}
	// Fill callbacks are cumulative; an out-of-order/partial order status
	// event must never make Filled go backwards or reopen a filled order.
	if update.Filled < old.Filled {
		update.Filled = old.Filled
	}
	if update.Qty > 0 && update.Filled >= update.Qty && IsActiveOrderStatus(update.Status) {
		update.Status = OrderFilled
	}
	if !old.Synthetic && old.Status == OrderFilled && update.Status != OrderFilled && old.Qty > 0 && old.Filled >= old.Qty {
		update.Status = OrderFilled
	}
	// A stale order-query response can arrive after a cancel/reject callback.
	// Never resurrect a terminal order through an older active status.
	if (old.Status == OrderCanceled || old.Status == OrderRejected) &&
		!(update.Status == OrderFilled && update.Qty > 0 && update.Filled >= update.Qty) {
		update.Status = old.Status
	}
	if oldActive, newActive := activeOrderRemaining(old), activeOrderRemaining(update); oldActive > newActive {
		// Rejected orders were never accepted/frozen by the broker; a rejected
		// local order must not clear an external order's frozen quantity from
		// an older snapshot.
		if update.Status != OrderRejected {
			if sym := e.lookupSymbolLocked(old.Symbol); sym != nil {
				e.releaseSnapshotFrozenLocked(sym, old, oldActive-newActive)
			}
		}
	}
	changed := old.Status != update.Status || old.Filled != update.Filled ||
		old.Price != update.Price || old.Qty != update.Qty ||
		old.Reason != update.Reason || old.Exchange != update.Exchange ||
		old.StrategyID != update.StrategyID ||
		old.OrderRef != update.OrderRef || old.OrderSysID != update.OrderSysID
	e.orders[idx] = update
	return update, changed
}

func (e *LiveEngine) handleCancelRejectedLocked(ev BrokerEvent) {
	matched := false
	for i := range e.orders {
		o := &e.orders[i]
		if o.ID != ev.ClientID && o.OrderSysID != ev.ClientID && o.OrderRef != ev.ClientID {
			continue
		}
		matched = true
		if IsActiveOrderStatus(o.Status) {
			oldActive := activeOrderRemaining(*o)
			if meta := e.orderMeta[o.ID]; meta != nil {
				meta.cancelPending = false
			}
			switch {
			case ev.CancelFinished && o.Qty > 0 && o.Filled >= o.Qty:
				o.Status = OrderFilled
				o.Reason = "柜台回报已全成交"
			case ev.CancelFinished:
				o.Status = OrderCanceled
				o.Reason = "柜台回报已全成交或已撤销，停止撤单"
			case ev.ErrorID == 25:
				// Keep the original order/fill reason: risk tracking matches
				// working close orders by it. The error is logged below.
			}
			if sym := e.lookupSymbolLocked(o.Symbol); sym != nil {
				if newActive := activeOrderRemaining(*o); oldActive > newActive {
					e.releaseSnapshotFrozenLocked(sym, *o, oldActive-newActive)
				}
				e.reconcilePendingExitsLocked(sym, nil)
				e.handlePendingOrderLocked(*o)
				e.emitOrderLocked(sym, *o)
			}
		}
	}
	if ev.CancelFinished && matched {
		e.logLocked("warn", "委托 %s 已结束（全部成交或已撤销），停止撤单", ev.ClientID)
		return
	}
	e.logLocked("error", "撤单/改价失败 %s：%s", ev.ClientID, ev.Message)
}

func liveOrderSeenIn(o Order, seen map[string]bool) bool {
	if o.ID != "" && seen[o.ID] {
		return true
	}
	sysID := strings.TrimSpace(o.OrderSysID)
	if sysID != "" {
		if seen[sysID] || seen[o.OrderSysID] {
			return true
		}
		if ex := strings.ToUpper(strings.TrimSpace(o.Exchange)); ex != "" &&
			seen["Q-"+ex+":"+sysID] {
			return true
		}
	}
	ref := strings.TrimSpace(o.OrderRef)
	return ref != "" && (seen[ref] || seen[o.OrderRef])
}

func (e *LiveEngine) handleOrdersSyncedLocked(ev BrokerEvent) {
	seen := make(map[string]bool, len(ev.OrderKeys))
	for _, key := range ev.OrderKeys {
		if key != "" {
			seen[key] = true
		}
	}
	at := ev.SyncedAt
	if at.IsZero() {
		at = time.Now()
	}
	cutoff := at.Add(-time.Minute)
	for i := range e.orders {
		o := &e.orders[i]
		if !IsActiveOrderStatus(o.Status) {
			delete(e.orderMisses, o.ID)
			continue
		}
		if !o.Time.IsZero() && !o.Time.Before(cutoff) {
			continue
		}
		if liveOrderSeenIn(*o, seen) {
			delete(e.orderMisses, o.ID)
			continue
		}
		e.orderMisses[o.ID]++
		if e.orderMisses[o.ID] < liveOrderMissLimit {
			if e.orderMisses[o.ID] == 1 {
				e.logLocked("info", "委托 %s 本次查询未返回，继续观察（%d/%d）",
					o.ID, e.orderMisses[o.ID], liveOrderMissLimit)
			}
			continue
		}
		delete(e.orderMisses, o.ID)
		oldActive := activeOrderRemaining(*o)
		o.Status = OrderCanceled
		o.Reason = "柜台连续多次查询无此活动委托"
		if sym := e.lookupSymbolLocked(o.Symbol); sym != nil {
			if newActive := activeOrderRemaining(*o); oldActive > newActive {
				e.releaseSnapshotFrozenLocked(sym, *o, oldActive-newActive)
			}
			e.reconcilePendingExitsLocked(sym, nil)
			e.handlePendingOrderLocked(*o)
			e.emitOrderLocked(sym, *o)
		}
		e.logLocked("warn", "委托 %s 连续 %d 次查询未返回，按撤销处理（请核对柜台）",
			o.ID, liveOrderMissLimit)
	}
}

func (e *LiveEngine) applyAccountLocked(a Account) {
	e.seenAccount = true
	if a.InitialBalance <= 0 {
		a.InitialBalance = e.account.InitialBalance
		if a.InitialBalance <= 0 {
			a.InitialBalance = e.cfg.InitEquity
		}
	}
	if a.DayStartEquity <= 0 {
		a.DayStartEquity = a.InitialBalance
	}
	e.account = a
	e.hasAccount = true
	cp := a
	e.emitLocked(LiveEvent{Type: LiveEventAccount, Account: &cp})
	e.checkRiskLocked(time.Now())
}

func (e *LiveEngine) applyInstrumentsLocked(list []Instrument) {
	if len(list) == 0 {
		return
	}
	for _, in := range list {
		sym := e.byContract[strings.ToUpper(strings.TrimSpace(in.Symbol))]
		if sym == nil {
			continue
		}
		if in.Exchange != "" && sym.exchange == "" {
			sym.exchange = in.Exchange
		}
		if in.TickSize > 0 {
			// 柜台目录的 PriceTick 是原始报价量纲，换算成 moon 每手名义价。
			mult := sym.spec.Mult
			if mult <= 0 {
				mult = in.Multiplier
			}
			if mult <= 0 {
				mult = 1
			}
			sym.tickSize = in.TickSize * mult
		}
	}
}

func (e *LiveEngine) applyPositionsLocked(list []BrokerPosition, queryAt, responseAt, asOf time.Time) {
	if queryAt.IsZero() {
		queryAt = asOf
	}
	if !queryAt.IsZero() {
		if !queryAt.After(e.lastPositionQueryAt) {
			return
		}
		e.lastPositionQueryAt = queryAt
	}
	responseAtExplicit := !responseAt.IsZero()
	if responseAt.IsZero() {
		responseAt = time.Now()
	}
	if responseAt.Before(queryAt) {
		responseAt = queryAt
		responseAtExplicit = false
	}
	e.snapshotSeq++
	e.lastPositionSnapshot = livePositionSnapshot{
		positions: append([]BrokerPosition(nil), list...), queryAt: queryAt, responseAt: responseAt,
		responseAtExplicit: responseAtExplicit, asOf: asOf,
	}
	e.syncPositionsLocked(e.lastPositionSnapshot, false)
}

// Keep the execution details needed to roll an overlapping snapshot forward.
// Between queries the buffer is bounded; excess opens still reserve risk.
func (sym *liveSymbol) recordPositionFill(f livePositionFill) {
	if len(sym.positionFills) < maxLiveFills {
		sym.positionFills = append(sym.positionFills, f)
		return
	}
	sym.positionFillsOverflow = true
	if f.offset == OffsetOpen {
		if f.side == Buy {
			sym.overflowOpenLong += f.qty
		} else {
			sym.overflowOpenShort += f.qty
		}
	}
}

func (sym *liveSymbol) reconcileConcurrentFills(p *BrokerPosition, snapshot livePositionSnapshot) bool {
	canReplay := !snapshot.asOf.IsZero() && !sym.positionFillsOverflow
	upperLong := p.LongQty + sym.overflowOpenLong
	upperShort := p.ShortQty + sym.overflowOpenShort
	for _, f := range sym.positionFills {
		if !fillMayFollow(f.at, snapshot.queryAt) {
			continue
		}
		if f.at.IsZero() || (!snapshot.asOf.IsZero() && !f.at.After(snapshot.asOf) && fillMayFollow(f.at, snapshot.asOf)) {
			canReplay = false
		}
		if f.offset == OffsetOpen {
			if f.side == Buy {
				upperLong += f.qty
			} else {
				upperShort += f.qty
			}
		}
	}
	if !canReplay {
		// Either the local open or an identical external open could be in the snapshot.
		sym.pos.UnconfirmedLong = max(sym.pos.UnconfirmedLong, upperLong-sym.pos.LongQty)
		sym.pos.UnconfirmedShort = max(sym.pos.UnconfirmedShort, upperShort-sym.pos.ShortQty)
		return false
	}
	sort.SliceStable(sym.positionFills, func(i, j int) bool { return sym.positionFills[i].at.Before(sym.positionFills[j].at) })
	for _, f := range sym.positionFills {
		if f.at.After(snapshot.asOf) {
			p.applyFill(f.side, f.offset, f.price, f.qty)
		}
	}
	return true
}

func (e *LiveEngine) syncPositionsLocked(snapshot livePositionSnapshot, onlyNewSymbols bool) {
	queryAt, responseAt := snapshot.queryAt, snapshot.responseAt
	next := make(map[string]BrokerPosition, len(e.codes))
	for _, code := range e.codes {
		sym := e.symbols[code]
		next[code] = BrokerPosition{Symbol: sym.contract, Multiplier: sym.spec.Mult}
	}
	for _, p := range snapshot.positions {
		sym := e.lookupSymbolLocked(p.Symbol)
		if sym == nil {
			continue
		}
		dst := next[sym.key]
		if p.LongQty > 0 {
			total := dst.LongAvg*float64(dst.LongQty) + p.LongAvg*float64(p.LongQty)
			dst.LongQty += p.LongQty
			dst.LongToday += p.LongToday
			dst.LongYd += p.LongYd
			if dst.LongQty > 0 {
				dst.LongAvg = total / float64(dst.LongQty)
			}
		}
		if p.ShortQty > 0 {
			total := dst.ShortAvg*float64(dst.ShortQty) + p.ShortAvg*float64(p.ShortQty)
			dst.ShortQty += p.ShortQty
			dst.ShortToday += p.ShortToday
			dst.ShortYd += p.ShortYd
			if dst.ShortQty > 0 {
				dst.ShortAvg = total / float64(dst.ShortQty)
			}
		}
		dst.LongFrozen += p.LongFrozen
		dst.ShortFrozen += p.ShortFrozen
		dst.Realized += p.Realized
		dst.Unrealized += p.Unrealized
		if p.Multiplier > 0 {
			dst.Multiplier = p.Multiplier
		}
		next[sym.key] = dst
	}
	out := make([]BrokerPosition, 0, len(e.codes))
	allPositionsSynced := true
	for _, code := range e.codes {
		sym := e.symbols[code]
		// Adding a symbol can seed it from the cached broker response without
		// replaying an older position or freeze over existing symbols.
		if onlyNewSymbols && sym.hasPos {
			out = append(out, sym.pos)
			continue
		}
		p := next[code]
		overlap := !queryAt.IsZero() && queryAt.Before(sym.lastFillAppliedAt)
		if overlap && !sym.reconcileConcurrentFills(&p, snapshot) {
			out = append(out, sym.pos)
			allPositionsSynced = allPositionsSynced && sym.hasPos
			continue
		}
		if !overlap {
			sym.positionFills = sym.positionFills[:0]
			sym.positionFillsOverflow = false
			sym.overflowOpenLong, sym.overflowOpenShort = 0, 0
		}
		if p.Multiplier <= 0 {
			p.Multiplier = sym.spec.Mult
		}
		lv := e.displayLevelsLocked(sym)
		p.StopPrice = lv.Stop
		p.TakePrice = lv.Take
		possiblyLocalFrozen := e.recordSnapshotFrozenLocked(sym, p, queryAt)
		sym.pos = p
		sym.hasPos = true
		e.consumeRestoredLocked(sym)
		e.reconcileBookLocked(sym, possiblyLocalFrozen, queryAt, responseAt, snapshot.responseAtExplicit)
		if e.riskTriggered {
			e.flattenSymbolLocked(sym, "风控止损")
		}
		sym.freezeAsOf = queryAt
		if snapshot.responseAtExplicit {
			sym.freezeAsOf = responseAt
		}
		sym.lastPositionAt = queryAt
		if queryAt.IsZero() {
			sym.lastPositionAt = responseAt
		}
		e.markSymbolLocked(sym)
		out = append(out, p)
	}
	e.seenPositions = allPositionsSynced
	if e.seenPositions {
		e.awaitRestoreBaseline = false
	}
	e.saveStateLocked()
	e.emitLocked(LiveEvent{
		Type: LiveEventPosition, Positions: out,
		PositionTags: e.allTagPositionsLocked(),
	})
}

func (e *LiveEngine) orderFilledQtyLocked(o Order) int {
	filled := o.Filled
	if q := e.orderFillQty[o.ID]; q > filled {
		filled = q
	}
	return filled
}

func (e *LiveEngine) orderUnbookedFilledQtyLocked(o Order) int {
	if e.orderMeta[o.ID] == nil {
		return 0
	}
	filled := e.orderFilledQtyLocked(o)
	applied := e.orderBookApplied[o.ID]
	if filled <= applied {
		return 0
	}
	return filled - applied
}

func (e *LiveEngine) pendingGenericCloseDatesLocked(sym *liveSymbol, o Order, pending, day int) (today, yd int) {
	dir := -1
	if o.Side == Sell {
		dir = 1
	}
	meta := e.orderMetaForIDLocked(o.ID)
	tag := ""
	fallback := false
	all := false
	if meta != nil {
		tag = meta.tag
		fallback = meta.fallbackClose
		all = tag == tagAll
	} else {
		fallback = true
	}
	rem := pending
	consume := func(own bool) {
		if rem <= 0 {
			return
		}
		s := sym.book.slice(dir)
		for _, l := range *s {
			if rem <= 0 || l.lots <= 1e-9 {
				continue
			}
			match := all || l.tag == tag
			if !own {
				if !fallback {
					continue
				}
				match = l.tag != tag
			}
			if !match {
				continue
			}
			qty := int(math.Floor(l.lots + 1e-9))
			if qty > rem {
				qty = rem
			}
			if qty <= 0 {
				continue
			}
			if l.openedDay == 0 || l.openedDay == day {
				today += qty
			} else {
				yd += qty
			}
			rem -= qty
		}
	}
	consume(true)
	if rem > 0 && fallback && !all {
		consume(false)
	}
	if rem > 0 {
		today += rem
	}
	return today, yd
}

// CTP reports executions to the second. Such a fill may have happened anywhere
// in [at, at+1s). Missing execution times cannot establish an ordering either.
func fillMayFollow(at, cutoff time.Time) bool {
	return at.IsZero() || at.After(cutoff) || (at.Nanosecond() == 0 && at.Add(time.Second).After(cutoff))
}

func fillInSnapshotWindow(at, after, through time.Time) bool {
	return !at.IsZero() && !through.IsZero() && !at.After(through) && fillMayFollow(at, after)
}

func (e *LiveEngine) matchSnapshotCloseLocked(sym *liveSymbol, f Fill) (index, qty int) {
	if !f.Offset.IsClose() || len(sym.snapshotRemoved) == 0 ||
		e.orderMetaForIDLocked(f.OrderID) != nil {
		return -1, 0
	}
	if src := strings.TrimSpace(f.StrategyID); src != "" && !strings.EqualFold(src, "manual") {
		return -1, 0
	}
	dir := 1
	if f.Side == Buy {
		dir = -1
	}
	// Use the first response that can account for this fill. A subsequent
	// response's window can overlap the preceding query while it was in flight.
	// Fills without an execution timestamp still have to match a pending
	// snapshot reduction; otherwise the already-removed lot would keep its
	// cost and the trade would never be booked.
	for i := range sym.snapshotRemoved {
		r := &sym.snapshotRemoved[i]
		if r.dir != dir || (!f.Time.IsZero() && !fillInSnapshotWindow(f.Time, r.after, r.through)) {
			continue
		}
		allow := closeDateFilter(f.Offset, r.day)
		for _, l := range r.lots {
			if allow == nil || allow(l) {
				qty += int(l.lots)
			}
		}
		if qty > 0 {
			return i, min(qty, f.Qty)
		}
	}
	return -1, 0
}

func (e *LiveEngine) recordSnapshotAdditionLocked(sym *liveSymbol, dir int, added []lot,
	queryAt, responseAt time.Time, responseAtExplicit bool,
) {
	if len(added) == 0 {
		return
	}
	openSide := Sell
	if dir > 0 {
		openSide = Buy
	}
	candidates := make(map[string]bool)
	for _, o := range e.orders {
		if o.Symbol != sym.contract || o.Side != openSide || o.Offset != OffsetOpen {
			continue
		}
		meta := e.orderMeta[o.ID]
		if !meta.submittedBy(queryAt) || e.orderBookApplied[o.ID] >= o.Qty {
			continue
		}
		if !IsActiveOrderStatus(o.Status) && o.Filled <= 0 {
			continue
		}
		orderQty := o.Qty
		if orderQty <= 0 || o.Price <= 0 {
			continue
		}
		candidates[o.ID] = true
	}
	if len(candidates) == 0 && queryAt.IsZero() {
		return
	}
	if sym.snapshotAdded == nil {
		sym.snapshotAdded = make(map[int][]*liveSnapshotAddition)
	}
	rec := &liveSnapshotAddition{
		Lots:               append([]lot(nil), added...),
		Orders:             candidates,
		Seq:                e.snapshotSeq,
		After:              sym.lastPositionAt,
		QueryAt:            queryAt,
		ReceivedAt:         responseAt,
		ResponseAtExplicit: responseAtExplicit, AsOf: e.lastPositionSnapshot.asOf,
	}
	recs := append(sym.snapshotAdded[dir], rec)
	if len(recs) > maxLiveFills {
		recs = slices.Delete(recs, 0, len(recs)-maxLiveFills)
	}
	sym.snapshotAdded[dir] = recs
}

// markSnapshotAddedClosed records that part of a snapshot-added lot has
// already left the book (via a close fill or another snapshot reduction), so
// a delayed open-fill detail cannot resurrect it.
func markSnapshotAddedClosed(sym *liveSymbol, dir int, taken []lot) {
	if sym == nil || len(taken) == 0 {
		return
	}
	for _, rec := range sym.snapshotAdded[dir] {
		for _, sold := range taken {
			for _, added := range rec.Lots {
				if sold.id != added.id || sold.openedDay != added.openedDay ||
					sold.entryPx != added.entryPx {
					continue
				}
				if rec.Closed == nil {
					rec.Closed = make(map[int64]float64)
				}
				rec.Closed[sold.id] += sold.lots
				break
			}
		}
	}
}

func (e *LiveEngine) removeBookLotQtyLocked(sym *liveSymbol, dir int, id int64, qty float64) {
	s := sym.book.slice(dir)
	for i := 0; i < len(*s) && qty > 1e-9; {
		l := &(*s)[i]
		if l.id != id {
			i++
			continue
		}
		if l.lots <= qty+1e-9 {
			qty -= l.lots
			*s = slices.Delete(*s, i, i+1)
			continue
		}
		l.feeOpen *= 1 - qty/l.lots
		l.lots -= qty
		return
	}
}

func (e *LiveEngine) consumeSnapshotAdditionLocked(sym *liveSymbol, dir int, orderID string, local bool, f Fill) (matched bool, alreadyClosed int) {
	recs := sym.snapshotAdded[dir]
	if len(recs) == 0 {
		return false, 0
	}
	qty, fillPrice := float64(f.Qty), f.Price
	liveQty := make(map[int64]float64)
	for _, l := range *sym.book.slice(dir) {
		liveQty[l.id] += l.lots
	}
	tol := sym.tickSize * 0.51
	if tol < 1e-6 {
		tol = 1e-6
	}
	canMatch := func(rec *liveSnapshotAddition, exactOnly bool) bool {
		if local && !rec.Orders[orderID] {
			return false
		}
		if rec.QueryAt.IsZero() {
			if !local || f.Time.After(rec.ReceivedAt) {
				return false
			}
		} else {
			through := rec.QueryAt
			if !local || rec.ResponseAtExplicit {
				through = rec.ReceivedAt
			}
			if !rec.AsOf.IsZero() {
				through = rec.AsOf
			}
			if !f.Time.IsZero() && !fillInSnapshotWindow(f.Time, rec.After, through) {
				return false
			}
		}
		if working, ok := e.orderWorking[orderID]; ok && working.snapshotSeq >= rec.Seq {
			// Working can arrive after a snapshot that already contains the fill.
			// Without an earlier acknowledgement, require a matching snapshot price.
			exactOnly = true
		}
		total, cost := 0.0, 0.0
		for _, l := range rec.Lots {
			n := min(l.lots, liveQty[l.id]+rec.Closed[l.id])
			total += n
			cost += n * l.entryPx
		}
		if total+1e-9 < qty {
			return false
		}
		exact := math.Abs(cost/total-fillPrice) <= tol
		if total <= qty+1e-9 {
			return exact
		}
		if exactOnly && !exact {
			return false
		}
		// A snapshot can combine opens at different prices. The remaining
		// lots must retain a cost consistent with the exchange's limits.
		implied := (cost - fillPrice*qty) / (total - qty)
		return implied > 0 &&
			(sym.latest.UpperLimit <= 0 || implied <= sym.latest.UpperLimit+tol) &&
			(sym.latest.LowerLimit <= 0 || implied >= sym.latest.LowerLimit-tol)
	}
	pick := -1
	// Prefer an exact price match across queued snapshot additions.
	for i, rec := range recs {
		if canMatch(rec, true) {
			pick = i
			break
		}
	}
	if pick < 0 {
		for i, rec := range recs {
			if canMatch(rec, false) {
				pick = i
				break
			}
		}
	}
	if pick < 0 {
		return false, 0
	}
	rec := recs[pick]
	cutoff := rec.AsOf
	if cutoff.IsZero() {
		cutoff = rec.QueryAt
	}
	if rec.Seq == e.snapshotSeq && fillMayFollow(f.Time, cutoff) {
		if dir > 0 {
			sym.pos.UnconfirmedLong += f.Qty
		} else {
			sym.pos.UnconfirmedShort += f.Qty
		}
		e.logLocked("warn", "%s 查询期间成交归属待确认，等待下一次持仓对账", sym.contract)
	}
	rem := qty
	var remaining, remainingCost float64
	var left []lot
	for _, l := range rec.Lots {
		l.lots = min(l.lots, liveQty[l.id]+rec.Closed[l.id])
		remainingCost += l.lots * l.entryPx
		take := min(l.lots, rem)
		if take > 1e-9 {
			closed := min(take, rec.Closed[l.id])
			if closed > 0 {
				rec.Closed[l.id] -= closed
				alreadyClosed += int(closed)
			}
			e.removeBookLotQtyLocked(sym, dir, l.id, take-closed)
			rem -= take
			l.lots -= take
		}
		if l.lots > 1e-9 {
			remaining += l.lots
			left = append(left, l)
		}
	}
	rec.Lots = left
	if remaining <= 1e-9 {
		recs = slices.Delete(recs, pick, pick+1)
	} else {
		newPrice := (remainingCost - fillPrice*qty) / remaining
		ids := make(map[int64]bool, len(rec.Lots))
		for i := range rec.Lots {
			rec.Lots[i].entryPx = newPrice
			ids[rec.Lots[i].id] = true
		}
		if len(ids) > 0 {
			for i := range *sym.book.slice(dir) {
				l := &(*sym.book.slice(dir))[i]
				if ids[l.id] {
					l.entryPx = newPrice
				}
			}
		}
	}
	if len(recs) == 0 {
		delete(sym.snapshotAdded, dir)
	} else {
		sym.snapshotAdded[dir] = recs
	}
	return true, alreadyClosed
}

func (e *LiveEngine) reduceSnapshotCloseCreditLocked(sym *liveSymbol, side Side, offset Offset, delta int) {
	if sym == nil || delta <= 0 || !offset.IsClose() || sym.snapshotCloseReserveCredit == nil {
		return
	}
	dir := -1
	if side == Sell {
		dir = 1
	}
	if credit := sym.snapshotCloseReserveCredit[dir]; credit > 0 {
		if credit > delta {
			credit = delta
		}
		creditLeft := sym.snapshotCloseReserveCredit[dir] - credit
		if creditLeft <= 0 {
			delete(sym.snapshotCloseReserveCredit, dir)
		} else {
			sym.snapshotCloseReserveCredit[dir] = creditLeft
		}
	}
}

// remainingBookLocked projects confirmed closes whose fill details have not
// arrived. Those lots must remain in the real book for FIFO trade accounting.
func (e *LiveEngine) remainingBookLocked(sym *liveSymbol, dir, day int, covered map[string]int) book {
	var remaining book
	*remaining.slice(dir) = slices.Clone(*sym.book.slice(dir))
	if len(covered) == 0 {
		return remaining
	}
	for _, o := range e.orders {
		qty := covered[o.ID]
		if qty == 0 || o.Symbol != sym.contract || !o.Offset.IsClose() ||
			(dir > 0 && o.Side != Sell) || (dir < 0 && o.Side != Buy) {
			continue
		}
		meta := e.orderMeta[o.ID]
		remaining.takeTagFiltered(dir, float64(qty), meta.tag, meta.fallbackClose, closeDateFilter(o.Offset, day))
	}
	return remaining
}

func closeDateFilter(offset Offset, day int) func(lot) bool {
	switch offset {
	case OffsetCloseToday:
		return func(l lot) bool { return l.openedDay == 0 || l.openedDay == day }
	case OffsetCloseYesterday:
		return func(l lot) bool { return l.openedDay != 0 && l.openedDay != day }
	default:
		return nil
	}
}

func (e *LiveEngine) reconcileBookLocked(sym *liveSymbol, possiblyLocalFrozen [Sell + 1]int,
	queryAt, responseAt time.Time, responseAtExplicit bool,
) {
	changed := false
	day := e.tradingDayNum
	if sym.lastDay != 0 {
		day = sym.lastDay
	}
	type pendingLeg struct {
		orderID   string
		value     int
		synthetic bool
	}
	var longTodayLegs, longYdLegs, shortTodayLegs, shortYdLegs []pendingLeg
	addLeg := func(dst *[]pendingLeg, id string, v int) {
		if v != 0 {
			*dst = append(*dst, pendingLeg{orderID: id, value: v})
		}
	}
	addSynthLeg := func(dst *[]pendingLeg, v int) {
		if v != 0 {
			*dst = append(*dst, pendingLeg{value: v, synthetic: true})
		}
	}
	for _, o := range e.orders {
		if o.Symbol != sym.contract || !e.orderMeta[o.ID].submittedBy(queryAt) {
			continue
		}
		pending := e.orderUnbookedFilledQtyLocked(o)
		if pending <= 0 {
			continue
		}
		switch o.Offset {
		case OffsetOpen:
			// Open fills are matched against snapshot additions by actual
			// fill price when the fill detail arrives.
			continue
		default:
			if !o.Offset.IsClose() {
				continue
			}
			if o.Side == Sell {
				switch o.Offset {
				case OffsetCloseToday:
					addLeg(&longTodayLegs, o.ID, -pending)
				case OffsetCloseYesterday:
					addLeg(&longYdLegs, o.ID, -pending)
				default:
					t, y := e.pendingGenericCloseDatesLocked(sym, o, pending, day)
					addLeg(&longTodayLegs, o.ID, -t)
					addLeg(&longYdLegs, o.ID, -y)
				}
			} else if o.Side == Buy {
				switch o.Offset {
				case OffsetCloseToday:
					addLeg(&shortTodayLegs, o.ID, -pending)
				case OffsetCloseYesterday:
					addLeg(&shortYdLegs, o.ID, -pending)
				default:
					t, y := e.pendingGenericCloseDatesLocked(sym, o, pending, day)
					addLeg(&shortTodayLegs, o.ID, -t)
					addLeg(&shortYdLegs, o.ID, -y)
				}
			}
		}
	}
	covered := make(map[string]int)
	synthLongToday, synthLongYd := 0, 0
	synthShortToday, synthShortYd := 0, 0
	synthLongFallback, synthShortFallback := 0, 0
	coverBucket := func(delta int, legs []pendingLeg, synth *int) int {
		if delta == 0 {
			return 0
		}
		sign := 1
		if delta < 0 {
			sign = -1
		}
		rem := delta * sign
		matched := 0
		for _, lg := range legs {
			if rem <= 0 {
				break
			}
			if lg.value == 0 || (lg.value > 0) != (sign > 0) {
				continue
			}
			v := lg.value * sign
			if v > rem {
				v = rem
			}
			if v <= 0 {
				continue
			}
			if lg.synthetic {
				*synth += v
			} else {
				covered[lg.orderID] += v
			}
			rem -= v
			matched += sign * v
		}
		return matched
	}
	bookLong := sym.book.lots(1)
	bookShort := sym.book.lots(-1)
	bookLT, bookLY := 0, 0
	for _, l := range sym.book.long {
		if l.lots <= 1e-9 {
			continue
		}
		q := int(math.Floor(l.lots + 1e-9))
		if l.openedDay == 0 || l.openedDay == day {
			bookLT += q
		} else {
			bookLY += q
		}
	}
	bookST, bookSY := 0, 0
	for _, l := range sym.book.short {
		if l.lots <= 1e-9 {
			continue
		}
		q := int(math.Floor(l.lots + 1e-9))
		if l.openedDay == 0 || l.openedDay == day {
			bookST += q
		} else {
			bookSY += q
		}
	}
	// Active close orders that are no longer fully frozen reflect fills that
	// arrived in the snapshot before their order status updated. Allocate
	// the inferred fill quantity to the date bucket that actually shrank in
	// the snapshot before falling back to order order.
	activeLongRemaining := 0
	activeShortRemaining := 0
	for _, o := range e.orders {
		if o.Symbol != sym.contract || !e.orderMeta[o.ID].submittedBy(queryAt) || !o.Offset.IsClose() || !IsActiveOrderStatus(o.Status) {
			continue
		}
		done := e.orderFilledQtyLocked(o)
		if done >= o.Qty {
			continue
		}
		if o.Side == Sell {
			activeLongRemaining += o.Qty - done
		} else if o.Side == Buy {
			activeShortRemaining += o.Qty - done
		}
	}
	reduceLong := int(math.Floor(bookLong+1e-9)) - sym.pos.LongQty
	if reduceLong < 0 {
		reduceLong = 0
	}
	reduceShort := int(math.Floor(bookShort+1e-9)) - sym.pos.ShortQty
	if reduceShort < 0 {
		reduceShort = 0
	}
	inferredLong := activeLongRemaining - possiblyLocalFrozen[Sell]
	if inferredLong > reduceLong {
		inferredLong = reduceLong
	}
	if inferredLong < 0 {
		inferredLong = 0
	}
	inferredShort := activeShortRemaining - possiblyLocalFrozen[Buy]
	if inferredShort > reduceShort {
		inferredShort = reduceShort
	}
	if inferredShort < 0 {
		inferredShort = 0
	}
	allocateSynth := func(side Side, legToday, legYd *[]pendingLeg, inferred int, bookToday, bookYd, rawToday, rawYd, rawQty int) {
		if inferred <= 0 {
			return
		}
		rem := inferred
		used := make(map[string]int)
		datesValid := rawToday+rawYd == rawQty
		capToday, capYd := 0, 0
		if datesValid {
			capToday = bookToday - rawToday
			capYd = bookYd - rawYd
			if capToday < 0 {
				capToday = 0
			}
			if capYd < 0 {
				capYd = 0
			}
		}
		if datesValid && (capToday > 0 || capYd > 0) {
			for _, o := range e.orders {
				if rem <= 0 || o.Symbol != sym.contract || !e.orderMeta[o.ID].submittedBy(queryAt) ||
					o.Side != side || !o.Offset.IsClose() || !IsActiveOrderStatus(o.Status) {
					continue
				}
				avail := o.Qty - e.orderFilledQtyLocked(o) - used[o.ID]
				if avail <= 0 {
					continue
				}
				tAvail, yAvail := 0, 0
				switch o.Offset {
				case OffsetCloseToday:
					tAvail = avail
				case OffsetCloseYesterday:
					yAvail = avail
				default:
					tAvail, yAvail = e.pendingGenericCloseDatesLocked(sym, o, avail, day)
				}
				tTake := tAvail
				if tTake > capToday {
					tTake = capToday
				}
				if tTake > rem {
					tTake = rem
				}
				yTake := yAvail
				if yTake > capYd {
					yTake = capYd
				}
				if yTake > rem-tTake {
					yTake = rem - tTake
				}
				if tTake <= 0 && yTake <= 0 {
					continue
				}
				if tTake > 0 {
					addSynthLeg(legToday, -tTake)
					capToday -= tTake
				}
				if yTake > 0 {
					addSynthLeg(legYd, -yTake)
					capYd -= yTake
				}
				take := tTake + yTake
				used[o.ID] += take
				rem -= take
			}
		}
		if rem > 0 {
			for _, o := range e.orders {
				if rem <= 0 || o.Symbol != sym.contract || !e.orderMeta[o.ID].submittedBy(queryAt) ||
					o.Side != side || !o.Offset.IsClose() || !IsActiveOrderStatus(o.Status) {
					continue
				}
				avail := o.Qty - e.orderFilledQtyLocked(o) - used[o.ID]
				if avail <= 0 {
					continue
				}
				take := avail
				if take > rem {
					take = rem
				}
				switch o.Offset {
				case OffsetCloseToday:
					addSynthLeg(legToday, -take)
				case OffsetCloseYesterday:
					addSynthLeg(legYd, -take)
				default:
					t, y := e.pendingGenericCloseDatesLocked(sym, o, take, day)
					addSynthLeg(legToday, -t)
					addSynthLeg(legYd, -y)
				}
				used[o.ID] += take
				rem -= take
			}
		}
	}
	allocateSynth(Sell, &longTodayLegs, &longYdLegs, inferredLong, bookLT, bookLY, sym.pos.LongToday, sym.pos.LongYd, sym.pos.LongQty)
	allocateSynth(Buy, &shortTodayLegs, &shortYdLegs, inferredShort, bookST, bookSY, sym.pos.ShortToday, sym.pos.ShortYd, sym.pos.ShortQty)
	longTarget, longToday, longYd := sym.pos.LongQty, sym.pos.LongToday, sym.pos.LongYd
	shortTarget, shortToday, shortYd := sym.pos.ShortQty, sym.pos.ShortToday, sym.pos.ShortYd
	if sym.pos.LongToday+sym.pos.LongYd == sym.pos.LongQty {
		mt := coverBucket(sym.pos.LongToday-bookLT, longTodayLegs, &synthLongToday)
		my := coverBucket(sym.pos.LongYd-bookLY, longYdLegs, &synthLongYd)
		longToday = sym.pos.LongToday - mt
		longYd = sym.pos.LongYd - my
		longTarget = longToday + longYd
	} else {
		legs := append(append([]pendingLeg{}, longTodayLegs...), longYdLegs...)
		matched := coverBucket(sym.pos.LongQty-int(bookLong), legs, &synthLongFallback)
		external := sym.pos.LongQty - int(bookLong) - matched
		longTarget = sym.pos.LongQty - matched
		longToday = bookLT + external
		if longToday < 0 {
			longToday = 0
		}
		if longToday > longTarget {
			longToday = longTarget
		}
		longYd = longTarget - longToday
	}
	if sym.pos.ShortToday+sym.pos.ShortYd == sym.pos.ShortQty {
		mt := coverBucket(sym.pos.ShortToday-bookST, shortTodayLegs, &synthShortToday)
		my := coverBucket(sym.pos.ShortYd-bookSY, shortYdLegs, &synthShortYd)
		shortToday = sym.pos.ShortToday - mt
		shortYd = sym.pos.ShortYd - my
		shortTarget = shortToday + shortYd
	} else {
		legs := append(append([]pendingLeg{}, shortTodayLegs...), shortYdLegs...)
		matched := coverBucket(sym.pos.ShortQty-int(bookShort), legs, &synthShortFallback)
		external := sym.pos.ShortQty - int(bookShort) - matched
		shortTarget = sym.pos.ShortQty - matched
		shortToday = bookST + external
		if shortToday < 0 {
			shortToday = 0
		}
		if shortToday > shortTarget {
			shortToday = shortTarget
		}
		shortYd = shortTarget - shortToday
	}
	if synthLongToday > 0 || synthLongYd > 0 || synthShortToday > 0 || synthShortYd > 0 ||
		synthLongFallback > 0 || synthShortFallback > 0 || len(sym.snapshotClosePool) > 0 ||
		len(sym.snapshotCloseToday) > 0 || len(sym.snapshotCloseYd) > 0 ||
		len(sym.snapshotCloseReserveCredit) > 0 {
		setPool := func(m *map[int]int, dir, qty int) {
			if *m == nil {
				*m = make(map[int]int)
			}
			if qty > 0 {
				(*m)[dir] = qty
			} else {
				delete(*m, dir)
			}
		}
		setPool(&sym.snapshotCloseToday, 1, synthLongToday)
		setPool(&sym.snapshotCloseToday, -1, synthShortToday)
		setPool(&sym.snapshotCloseYd, 1, synthLongYd)
		setPool(&sym.snapshotCloseYd, -1, synthShortYd)
		setPool(&sym.snapshotClosePool, 1, synthLongFallback)
		setPool(&sym.snapshotClosePool, -1, synthShortFallback)
		if sym.snapshotCloseReserveCredit == nil {
			sym.snapshotCloseReserveCredit = make(map[int]int)
		}
		setCred := func(dir, qty int) {
			if qty > 0 {
				sym.snapshotCloseReserveCredit[dir] = qty
			} else {
				delete(sym.snapshotCloseReserveCredit, dir)
			}
		}
		setCred(1, synthLongToday+synthLongYd+synthLongFallback)
		setCred(-1, synthShortToday+synthShortYd+synthShortFallback)
	}
	if e.orderPosApplied == nil {
		e.orderPosApplied = make(map[string]int)
	}
	for _, o := range e.orders {
		if o.Symbol != sym.contract || e.orderMeta[o.ID] == nil {
			continue
		}
		desired := e.orderBookApplied[o.ID] + covered[o.ID]
		e.orderPosApplied[o.ID] = desired
	}
	if longTarget < 0 {
		longTarget = 0
	}
	if shortTarget < 0 {
		shortTarget = 0
	}
	if longToday < 0 {
		longToday = 0
	}
	if longYd < 0 {
		longYd = 0
	}
	if shortToday < 0 {
		shortToday = 0
	}
	if shortYd < 0 {
		shortYd = 0
	}
	adjust := func(dir, target int, avg float64, brokerToday, brokerYd int) {
		if target < 0 {
			target = 0
		}
		have := sym.book.lots(dir)
		diff := float64(target) - have
		if diff > 1e-9 {
			if avg <= 0 {
				if sym.hasTick {
					avg = sym.latest.Last
				}
				if avg <= 0 {
					avg = sym.pos.LongAvg
					if avg <= 0 {
						avg = sym.pos.ShortAvg
					}
				}
			}
			tag := e.externalOrderTag()
			lv := e.tagLevelsFor(sym, tag)
			stop, take := lv.Stop, lv.Take
			need := int(math.Floor(diff + 0.5))
			if need < 1 {
				need = int(math.Ceil(diff - 1e-9))
			}
			// Seed the missing reconcile lots with the broker's today/yesterday
			// split so SHFE/INE close offsets can still match the actual lots.
			existingToday := 0
			for _, l := range *sym.book.slice(dir) {
				qty := int(math.Floor(l.lots + 1e-9))
				if qty <= 0 {
					continue
				}
				if l.openedDay == 0 || l.openedDay == day {
					existingToday += qty
				}
			}
			existingYd := int(math.Floor(have+1e-9)) - existingToday
			needToday, needYd := 0, 0
			if brokerToday+brokerYd == target && target > 0 {
				needToday = brokerToday - existingToday
				if needToday < 0 {
					needToday = 0
				}
				if needToday > need {
					needToday = need
				}
				needYd = brokerYd - existingYd
				if needYd < 0 {
					needYd = 0
				}
				if needYd > need-needToday {
					needYd = need - needToday
				}
				if needToday+needYd < need {
					needToday += need - needToday - needYd
				}
			} else {
				needToday = need
			}
			prevQty := have
			prevAvg := sym.book.avgPx(dir)
			if len(covered) > 0 {
				remaining := e.remainingBookLocked(sym, dir, day, covered)
				prevQty, prevAvg = remaining.lots(dir), remaining.avgPx(dir)
			}
			addedPrice := avg
			if prevQty > 1e-9 && prevAvg > 0 && float64(need) > 1e-9 {
				addedPrice = (avg*(prevQty+float64(need)) - prevAvg*prevQty) / float64(need)
			}
			// Validate protective levels against this lot's marginal entry price,
			// not the account-wide average across different-cost lots.
			if dir > 0 {
				if stop >= addedPrice {
					stop = 0
				}
				if take > 0 && take <= addedPrice {
					take = 0
				}
			} else {
				if stop > 0 && stop <= addedPrice {
					stop = 0
				}
				if take > 0 && take >= addedPrice {
					take = 0
				}
			}
			risk := 0.0
			if stop > 0 && addedPrice > 0 {
				risk = math.Abs(addedPrice - stop)
			}
			var addedLots []lot
			addLot := func(qty int, openedDay int) {
				if qty <= 0 {
					return
				}
				e.nextLot++
				l := lot{
					id: e.nextLot, dir: dir, lots: float64(qty), entryPx: addedPrice,
					entryTs: time.Now().Unix(), stop: stop, target: take,
					risk: risk, openedDay: openedDay, tag: tag,
				}
				sym.book.add(l)
				addedLots = append(addedLots, l)
			}
			if needYd > 0 {
				ydDay := day - 1
				if ydDay == 0 {
					ydDay = -1
				}
				addLot(needYd, ydDay)
			}
			addLot(needToday, day)
			e.recordSnapshotAdditionLocked(sym, dir, addedLots, queryAt, responseAt, responseAtExplicit)
			changed = true
		} else if diff < -1e-9 {
			// Select the external reduction from lots that are still available
			// after the covered closes, preferring the external tag in each date.
			remaining := e.remainingBookLocked(sym, dir, day, covered)
			need := -diff
			var taken []lot
			take := func(qty float64, offset Offset) {
				part := remaining.takeTagFiltered(dir, qty, e.externalOrderTag(), true, closeDateFilter(offset, day))
				for _, l := range part {
					need -= l.lots
				}
				taken = append(taken, part...)
			}
			if brokerToday+brokerYd == target {
				existingToday, existingYd := bookLT, bookLY
				if dir < 0 {
					existingToday, existingYd = bookST, bookSY
				}
				take(min(need, float64(existingToday-brokerToday)), OffsetCloseToday)
				take(min(need, float64(existingYd-brokerYd)), OffsetCloseYesterday)
			}
			take(need, OffsetClose)
			markSnapshotAddedClosed(sym, dir, taken)
			sym.book.removeSelected(dir, taken)
			if len(taken) > 0 && !sym.lastPositionAt.IsZero() && queryAt.After(sym.lastPositionAt) {
				sym.snapshotRemoved = append(sym.snapshotRemoved, snapshotClose{
					after: sym.lastPositionAt, through: responseAt, dir: dir, day: day, lots: taken,
				})
				if len(sym.snapshotRemoved) > maxLiveFills {
					sym.snapshotRemoved = slices.Delete(sym.snapshotRemoved, 0, 1)
				}
			}
			e.cleanupClosedLotTagsLocked(sym, taken)
			changed = true
		}
	}
	adjust(1, longTarget, sym.pos.LongAvg, longToday, longYd)
	adjust(-1, shortTarget, sym.pos.ShortAvg, shortToday, shortYd)
	dateExplainedLong, dateExplainedShort := false, false
	if sym.pos.LongToday+sym.pos.LongYd == sym.pos.LongQty &&
		(sym.pos.LongToday != bookLT || sym.pos.LongYd != bookLY) {
		needOpen, needClose := false, false
		if sym.pos.LongToday > bookLT || sym.pos.LongYd > bookLY {
			needOpen = true
		}
		if sym.pos.LongToday < bookLT || sym.pos.LongYd < bookLY {
			needClose = true
		}
		hasOpen, hasClose := false, false
		for _, o := range e.orders {
			if o.Symbol != sym.contract || !e.orderMeta[o.ID].submittedBy(queryAt) || !IsActiveOrderStatus(o.Status) || o.Filled >= o.Qty {
				continue
			}
			if o.Side == Buy && o.Offset == OffsetOpen {
				hasOpen = true
			}
			if o.Side == Sell && o.Offset.IsClose() {
				hasClose = true
			}
		}
		if (!needOpen || hasOpen) && (!needClose || hasClose) {
			dateExplainedLong = true
		}
	}
	if sym.pos.ShortToday+sym.pos.ShortYd == sym.pos.ShortQty &&
		(sym.pos.ShortToday != bookST || sym.pos.ShortYd != bookSY) {
		needOpen, needClose := false, false
		if sym.pos.ShortToday > bookST || sym.pos.ShortYd > bookSY {
			needOpen = true
		}
		if sym.pos.ShortToday < bookST || sym.pos.ShortYd < bookSY {
			needClose = true
		}
		hasOpen, hasClose := false, false
		for _, o := range e.orders {
			if o.Symbol != sym.contract || !e.orderMeta[o.ID].submittedBy(queryAt) || !IsActiveOrderStatus(o.Status) || o.Filled >= o.Qty {
				continue
			}
			if o.Side == Sell && o.Offset == OffsetOpen {
				hasOpen = true
			}
			if o.Side == Buy && o.Offset.IsClose() {
				hasClose = true
			}
		}
		if (!needOpen || hasOpen) && (!needClose || hasClose) {
			dateExplainedShort = true
		}
	}
	if !dateExplainedLong && e.reconcileBookDatesLocked(sym, 1, day, longTarget, longToday, longYd) {
		changed = true
	}
	if !dateExplainedShort && e.reconcileBookDatesLocked(sym, -1, day, shortTarget, shortToday, shortYd) {
		changed = true
	}
	if changed {
		e.stateDirty = true
	}
}

// reconcileBookDatesLocked aligns lot open dates with the broker's today/yd
// split even when total position quantity is unchanged. This matters for
// positions seeded before the first tick (openedDay unknown) after crossing a
// trading day: the broker then reports the same 1 lot as yesterday while the
// local book still classifies it as today.
func (e *LiveEngine) reconcileBookDatesLocked(sym *liveSymbol, dir, day, target, brokerToday, brokerYd int) bool {
	if target <= 0 {
		return false
	}
	if brokerToday < 0 {
		brokerToday = 0
	}
	if brokerYd < 0 {
		brokerYd = 0
	}
	if brokerToday+brokerYd != target {
		return false
	}
	s := sym.book.slice(dir)
	if len(*s) == 0 {
		return false
	}
	todayCount := 0
	total := 0
	for _, l := range *s {
		if l.lots <= 1e-9 {
			continue
		}
		qty := int(math.Floor(l.lots + 1e-9))
		total += qty
		if l.openedDay == 0 || l.openedDay == day {
			todayCount += qty
		}
	}
	if total != target {
		return false
	}
	if todayCount == brokerToday {
		return false
	}
	ydDay := day - 1
	if ydDay == 0 {
		ydDay = -1
	}
	changed := false
	convertLots := func(amount int, pred func(lot) bool, newDay int) {
		if amount <= 0 {
			return
		}
		converted := 0
		old := *s
		out := make([]lot, 0, len(old)+1)
		for _, l := range old {
			if converted >= amount || l.lots <= 1e-9 || !pred(l) {
				out = append(out, l)
				continue
			}
			qty := int(math.Floor(l.lots + 1e-9))
			if qty <= 0 {
				out = append(out, l)
				continue
			}
			rem := amount - converted
			if qty <= rem {
				l.openedDay = newDay
				converted += qty
				out = append(out, l)
				continue
			}
			part := l
			origLots := l.lots
			origFee := l.feeOpen
			part.lots = float64(rem)
			part.feeOpen = origFee * float64(rem) / origLots
			part.openedDay = newDay
			l.lots = origLots - float64(rem)
			l.feeOpen = origFee - part.feeOpen
			out = append(out, l, part)
			converted += rem
		}
		*s = out
		if converted > 0 {
			changed = true
		}
	}
	if todayCount > brokerToday {
		excess := todayCount - brokerToday
		// Prefer converting lots with an unknown openedDay first; these are
		// typically startup-reconciled positions whose date was never known.
		unknownQty := 0
		for _, l := range *s {
			if l.lots <= 1e-9 || l.openedDay != 0 {
				continue
			}
			if day == 0 || l.openedDay == day {
				unknownQty += int(math.Floor(l.lots + 1e-9))
			}
		}
		first := excess
		if first > unknownQty {
			first = unknownQty
		}
		convertLots(first, func(l lot) bool {
			return l.openedDay == 0 && (day == 0 || l.openedDay == day)
		}, ydDay)
		remaining := excess - first
		convertLots(remaining, func(l lot) bool {
			return l.openedDay == day && (day != 0 || l.openedDay == 0)
		}, ydDay)
	} else {
		need := brokerToday - todayCount
		convertLots(need, func(l lot) bool {
			return l.openedDay != 0 && l.openedDay != day
		}, day)
	}
	return changed
}

func (p *BrokerPosition) applyFill(side Side, offset Offset, price float64, qty int) int {
	if qty <= 0 || price <= 0 {
		return 0
	}
	if offset == OffsetOpen || offset == 0 {
		if side == Buy {
			total := p.LongAvg*float64(p.LongQty) + price*float64(qty)
			p.LongQty += qty
			p.LongToday += qty
			if p.LongQty > 0 {
				p.LongAvg = total / float64(p.LongQty)
			}
		} else {
			total := p.ShortAvg*float64(p.ShortQty) + price*float64(qty)
			p.ShortQty += qty
			p.ShortToday += qty
			if p.ShortQty > 0 {
				p.ShortAvg = total / float64(p.ShortQty)
			}
		}
		p.Last = price
		return qty
	}
	applied := 0
	if side == Buy {
		applied = qty
		if applied > p.ShortQty {
			applied = p.ShortQty
		}
		if applied > 0 {
			p.Realized += (p.ShortAvg - price) * float64(applied)
			p.ShortQty -= applied
			reduceBrokerDate(offset, &p.ShortToday, &p.ShortYd, applied)
			if p.ShortQty == 0 {
				p.ShortAvg = 0
			}
		}
	} else {
		applied = qty
		if applied > p.LongQty {
			applied = p.LongQty
		}
		if applied > 0 {
			p.Realized += (price - p.LongAvg) * float64(applied)
			p.LongQty -= applied
			reduceBrokerDate(offset, &p.LongToday, &p.LongYd, applied)
			if p.LongQty == 0 {
				p.LongAvg = 0
			}
		}
	}
	p.Last = price
	return applied
}

func reduceBrokerDate(offset Offset, today, yesterday *int, qty int) {
	takeFirst := func(a, b *int, n int) {
		take := min(n, *a)
		*a -= take
		n -= take
		if n > 0 {
			*b -= min(n, *b)
		}
	}
	switch offset {
	case OffsetCloseToday:
		takeFirst(today, yesterday, qty)
	case OffsetCloseYesterday:
		takeFirst(yesterday, today, qty)
	default:
		takeFirst(today, yesterday, qty)
	}
}

func (e *LiveEngine) applyBrokerFillLocked(f Fill) {
	if f.ID == "" {
		f.ID = fmt.Sprintf("F-%d-%d", len(e.fills)+1, time.Now().UnixNano())
	}
	if e.appliedFills[f.ID] || e.previousFills[f.ID] {
		return
	}
	sym := e.lookupSymbolLocked(f.Symbol)
	if sym == nil {
		e.logLocked("warn", "忽略未知合约成交 %s", f.Symbol)
		return
	}
	if f.OrderID != "" {
		if o, ok := e.findOrderLocked(f.OrderID); ok {
			if f.Reason == "" {
				f.Reason = o.Reason
			}
			if f.StrategyID == "" {
				f.StrategyID = o.StrategyID
			}
			if f.Offset == 0 {
				f.Offset = o.Offset
			}
			if f.Side == 0 {
				f.Side = o.Side
			}
		}
	}
	if f.Offset == 0 {
		if f.Side == Buy {
			if sym.pos.ShortQty > 0 || sym.book.lots(-1) > 0 {
				f.Offset = OffsetClose
			} else {
				f.Offset = OffsetOpen
			}
		} else if f.Side == Sell {
			if sym.pos.LongQty > 0 || sym.book.lots(1) > 0 {
				f.Offset = OffsetClose
			} else {
				f.Offset = OffsetOpen
			}
		}
	}
	if (f.Side != Buy && f.Side != Sell) || (f.Offset != OffsetOpen && !f.Offset.IsClose()) ||
		f.Qty <= 0 || !(f.Price > 0) || math.IsInf(f.Price, 0) {
		return
	}
	// A close may reach the engine before its startup position query. Match it
	// against the saved inventory, then reconcile the remainder to the broker.
	if f.Offset.IsClose() && !sym.hasPos && !sym.stateRestored {
		if ps, ok := e.restored[sym.key]; ok && len(ps.Lots) > 0 {
			prior := sym.pos
			sym.pos.LongQty = int(sym.book.lots(1))
			sym.pos.ShortQty = int(sym.book.lots(-1))
			for _, l := range ps.Lots {
				if l.Dir == 1 {
					sym.pos.LongQty += int(l.Lots)
				} else if l.Dir == -1 {
					sym.pos.ShortQty += int(l.Lots)
				}
			}
			e.consumeRestoredLocked(sym)
			sym.pos = prior
			e.awaitRestoreBaseline = true
		}
	}
	if e.previousFillDay > 0 && !f.Time.IsZero() && TradingDay(f.Time.Unix()) < e.previousFillDay {
		e.upsertFillHistoryLocked(f)
		return
	}
	if e.previousFillDay > 0 && !f.Time.IsZero() && TradingDay(f.Time.Unix()) == e.previousFillDay {
		e.previousFills[f.ID] = true
	} else {
		e.appliedFills[f.ID] = true
	}
	// Keep the original cost and fees of lots already removed by a position
	// query. Only the outstanding quantity can change the current position.
	var removed []lot
	removedDay := 0
	index, removedQty := e.matchSnapshotCloseLocked(sym, f)
	if removedQty > 0 {
		r := &sym.snapshotRemoved[index]
		removedDay = r.day
		allow := closeDateFilter(f.Offset, r.day)
		removed, _ = takeMatchingLots(&r.lots, nil, float64(removedQty), func(l lot) bool {
			return allow == nil || allow(l)
		})
		if len(r.lots) == 0 {
			sym.snapshotRemoved = slices.Delete(sym.snapshotRemoved, index, index+1)
		}
	}
	if removedQty < f.Qty {
		sym.lastFillAppliedAt = time.Now()
	}
	executionAt := f.Time
	if f.Time.IsZero() {
		f.Time = time.Now()
	}
	if f.Reason == "" {
		if f.Offset == OffsetOpen {
			f.Reason = "成交开仓"
		} else {
			f.Reason = "成交平仓"
		}
	}
	if f.Symbol != sym.contract {
		f.Symbol = sym.contract
	}
	canonicalID := ""
	if strings.TrimSpace(f.OrderID) != "" {
		canonicalID = strings.TrimSpace(f.OrderID)
		if idx := e.orderIndexLocked(canonicalID); idx >= 0 && e.orders[idx].ID != "" {
			canonicalID = e.orders[idx].ID
		}
	}
	e.applyFillToOrderLocked(sym, f)
	meta := e.orderMetaForIDLocked(f.OrderID)
	f.Tag = e.fillTagLocked(f, meta)
	closedOpenQty := 0
	posQty := f.Qty - removedQty
	if f.Offset == OffsetOpen {
		openDir := 1
		if f.Side == Sell {
			openDir = -1
		}
		report := f
		report.Time = executionAt
		if matched, closed := e.consumeSnapshotAdditionLocked(sym, openDir, canonicalID, meta != nil, report); matched {
			closedOpenQty = closed
			posQty = 0
		}
	}
	if canonicalID != "" {
		if e.orderBookApplied == nil {
			e.orderBookApplied = make(map[string]int)
		}
		if e.orderPosApplied == nil {
			e.orderPosApplied = make(map[string]int)
		}
		e.orderBookApplied[canonicalID] += f.Qty
		bookQty := e.orderBookApplied[canonicalID]
		covered := e.orderPosApplied[canonicalID]
		if covered >= bookQty {
			posQty = 0
		} else if rem := bookQty - covered; rem < posQty {
			posQty = rem
		}
		if f.Offset.IsClose() && posQty > 0 && meta.submittedBy(sym.lastPositionAt) {
			closeDir := 1
			if f.Side == Buy {
				closeDir = -1
			}
			poolTaken := 0
			consumeMap := func(m map[int]int) {
				if m == nil || posQty <= 0 {
					return
				}
				pool := m[closeDir]
				if pool <= 0 {
					return
				}
				take := pool
				if take > posQty {
					take = posQty
				}
				if pool-take <= 0 {
					delete(m, closeDir)
				} else {
					m[closeDir] = pool - take
				}
				posQty -= take
				poolTaken += take
			}
			switch f.Offset {
			case OffsetCloseToday:
				consumeMap(sym.snapshotCloseToday)
				consumeMap(sym.snapshotClosePool)
			case OffsetCloseYesterday:
				consumeMap(sym.snapshotCloseYd)
				consumeMap(sym.snapshotClosePool)
			default:
				consumeMap(sym.snapshotClosePool)
				consumeMap(sym.snapshotCloseToday)
				consumeMap(sym.snapshotCloseYd)
			}
			if poolTaken > 0 {
				e.reduceSnapshotCloseCreditLocked(sym, f.Side, f.Offset, poolTaken)
			}
		}
		if covered < bookQty {
			e.orderPosApplied[canonicalID] = bookQty
		}
	}
	if posQty > 0 {
		sym.pos.applyFill(f.Side, f.Offset, f.Price, posQty)
		sym.recordPositionFill(livePositionFill{at: executionAt, side: f.Side, offset: f.Offset, price: f.Price, qty: posQty})
	}

	var realized float64
	today := e.tradingDayNum
	if sym.lastDay != 0 {
		today = sym.lastDay
	}
	if f.Offset == OffsetOpen {
		dir := 1
		if f.Side == Sell {
			dir = -1
		}
		tag := f.Tag
		stop, take := e.tagLevelsFor(sym, tag).Stop, e.tagLevelsFor(sym, tag).Take
		if meta != nil && meta.open {
			if meta.stop > 0 || meta.target > 0 {
				stop, take = meta.stop, meta.target
			}
		}
		if dir > 0 {
			if stop >= f.Price && (meta == nil || !meta.open) {
				stop = 0
			}
			if take > 0 && take <= f.Price {
				take = 0
			}
		} else {
			if stop > 0 && stop <= f.Price && (meta == nil || !meta.open) {
				stop = 0
			}
			if take > 0 && take >= f.Price {
				take = 0
			}
		}
		if meta != nil && meta.open && (meta.stop > 0 || meta.target > 0) {
			// 策略开仓的保护价只写回本策略标签，不覆盖其他标签的止损止盈。
			e.setTagLevelsLocked(sym, tag, liveLevels{Stop: stop, Take: take})
		}
		fee := e.feeLocked(sym, f.Price, float64(f.Qty), true, false)
		e.cash -= fee
		openQty := f.Qty - closedOpenQty
		if openQty > 0 {
			fee *= float64(openQty) / float64(f.Qty)
			if l := findLotByOrder(&sym.book, f.OrderID); l != nil {
				total := l.lots + float64(openQty)
				l.entryPx = (l.entryPx*l.lots + f.Price*float64(openQty)) / total
				l.lots = total
				l.tag = tag
				l.feeOpen += fee
				if l.stop > 0 {
					l.risk = math.Abs(l.entryPx - l.stop)
				}
			} else {
				risk := 0.0
				if stop > 0 {
					risk = math.Abs(f.Price - stop)
				}
				e.nextLot++
				sym.book.add(lot{
					id: e.nextLot, dir: dir, lots: float64(openQty), entryPx: f.Price,
					entryTs: f.Time.Unix(), born: sym.tickSeq, stop: stop, target: take,
					risk: risk, feeOpen: fee, openedDay: today, orderID: f.OrderID, tag: tag,
				})
			}
		}
	} else {
		closeDir := 1
		if f.Side == Buy {
			closeDir = -1
		}
		tag := f.Tag
		fallback := meta == nil || meta.fallbackClose
		if meta == nil {
			src := strings.TrimSpace(f.StrategyID)
			fallback = src != e.strategyID || strings.EqualFold(src, "manual")
		}
		taken := sym.book.takeTagFiltered(closeDir, float64(f.Qty-removedQty), tag, fallback, closeDateFilter(f.Offset, today))
		if f.Offset == OffsetClose && posQty > 0 && len(taken) > 0 {
			t, y, _ := e.bookDateQtyLocked(sym, f.Side, "", true)
			if f.Side == Sell && t+y == sym.pos.LongQty {
				sym.pos.LongToday, sym.pos.LongYd = t, y
			}
			if f.Side == Buy && t+y == sym.pos.ShortQty {
				sym.pos.ShortToday, sym.pos.ShortYd = t, y
			}
		}
		markSnapshotAddedClosed(sym, closeDir, taken)
		realized = e.recordCloseLotsLocked(sym, removed, f, removedDay)
		realized += e.recordCloseLotsLocked(sym, taken, f, today)
		e.cleanupClosedLotTagsLocked(sym, taken)
		e.reconcilePendingExitsLocked(sym, &f)
	}
	if f.Offset == OffsetOpen && e.riskTriggered {
		e.flattenSymbolLocked(sym, "风控止损")
	}
	e.recordStopFromFillLocked(sym, f, realized)
	f.Realized = realized
	e.upsertFillHistoryLocked(f)
	fc := f
	e.emitLocked(LiveEvent{Type: LiveEventFill, Key: sym.key, Symbol: sym.contract, Fill: &fc})
	e.logLocked("trade", "%s %s 成交 %d 手 @ %.2f · %s", sym.key, f.Side, f.Qty, f.Price, f.Reason)
	if sym.book.empty() && sym.pos.TotalQty() == 0 {
		e.finishPendingExitLocked(sym, &f)
		e.clearAllLevelsLocked(sym)
	}
	e.markSymbolLocked(sym)
	e.stateDirty = true
	e.saveStateLocked()
}

func (e *LiveEngine) upsertFillHistoryLocked(f Fill) {
	for i := range e.fills {
		if e.fills[i].ID == f.ID {
			e.fills[i] = f
			return
		}
	}
	e.fills = append(e.fills, f)
	if len(e.fills) > maxLiveFills {
		e.fills = e.fills[len(e.fills)-maxLiveFills:]
	}
}

// Historical fills normally only populate history. A tracked local order or a
// matching reduction observed in this session can supply missing fill details.
func (e *LiveEngine) mergeHistoricalFillsLocked(in []Fill) {
	changed := false
	for _, f := range in {
		if f.ID == "" {
			continue
		}
		sym := e.lookupSymbolLocked(f.Symbol)
		if sym == nil {
			continue
		}
		if f.OrderID != "" {
			if o, ok := e.findOrderLocked(f.OrderID); ok {
				if f.Reason == "" {
					f.Reason = o.Reason
				}
				if f.StrategyID == "" {
					f.StrategyID = o.StrategyID
				}
				if f.Offset == 0 {
					f.Offset = o.Offset
				}
				if f.Side == 0 {
					f.Side = o.Side
				}
			}
		}
		f.Symbol = sym.contract
		if e.appliedFills[f.ID] || e.previousFills[f.ID] {
			continue
		}
		// A previous trade query may have recorded this row before the
		// position query supplied the lot and its opening cost.
		if _, qty := e.matchSnapshotCloseLocked(sym, f); qty > 0 && qty == f.Qty {
			e.applyBrokerFillLocked(f)
			changed = true
			continue
		}
		exists := false
		for i := range e.fills {
			if e.fills[i].ID == f.ID {
				exists = true
				break
			}
		}
		if exists {
			continue
		}
		if f.OrderID != "" {
			if idx := e.orderIndexLocked(f.OrderID); idx >= 0 {
				o := e.orders[idx]
				if e.orderMeta[o.ID] != nil && o.Qty > 0 && e.orderBookApplied[o.ID] < o.Qty {
					// This is a missed/partial live fill for an order we are
					// tracking: apply it through the normal fill path (book +
					// reservation release) even when the stale order status
					// still reports a smaller cumulative Filled quantity.
					e.applyBrokerFillLocked(f)
					changed = true
					continue
				}
			}
		}
		if f.Time.IsZero() {
			f.Time = time.Now()
		}
		e.fills = append(e.fills, f)
		e.ensureOrderFromFillLocked(sym, f)
		changed = true
	}
	if changed {
		if len(e.fills) > maxLiveFills {
			e.fills = e.fills[len(e.fills)-maxLiveFills:]
		}
		sort.SliceStable(e.fills, func(i, j int) bool { return e.fills[i].Time.Before(e.fills[j].Time) })
	}
}

func (e *LiveEngine) recordCloseLotsLocked(sym *liveSymbol, lots []lot, f Fill, day int) float64 {
	var realized float64
	for _, l := range lots {
		pnl := (f.Price - l.entryPx) * float64(l.dir) * l.lots
		closeToday := f.Offset == OffsetCloseToday ||
			(f.Offset == OffsetClose && (l.openedDay == 0 || day == l.openedDay))
		fee := e.feeLocked(sym, f.Price, l.lots, false, closeToday)
		e.cash += pnl - fee
		realized += pnl
		r := 0.0
		if l.risk > 1e-12 {
			r = (f.Price - l.entryPx) / l.risk * float64(l.dir)
		}
		e.tradeSeq++
		e.trades = append(e.trades, Trade{
			Tag: e.cfg.Tag, Symbol: sym.key, Seq: e.tradeSeq, Dir: Dir(l.dir),
			EntryTs: l.entryTs, ExitTs: f.Time.Unix(), OpenID: l.id,
			EntryPx: l.entryPx, ExitPx: f.Price, Lots: l.lots,
			StopPx: l.stop, Risk: l.risk, R: r, Fees: fee + l.feeOpen,
			Reason: exitReasonFromFill(f.Reason),
		})
	}
	if len(e.trades) > maxLiveTrades {
		e.trades = e.trades[len(e.trades)-maxLiveTrades:]
	}
	return realized
}

func exitReasonFromFill(reason string) ExitReason {
	switch {
	case strings.Contains(reason, "止损"):
		return ExitStop
	case strings.Contains(reason, "止盈"):
		return ExitTarget
	case strings.Contains(reason, "强平"):
		return ExitFlat
	default:
		return ExitSignal
	}
}

func findLotByOrder(b *book, orderID string) *lot {
	if orderID == "" {
		return nil
	}
	for i := range b.long {
		if b.long[i].orderID == orderID {
			return &b.long[i]
		}
	}
	for i := range b.short {
		if b.short[i].orderID == orderID {
			return &b.short[i]
		}
	}
	return nil
}

func (e *LiveEngine) ensureOrderFromFillLocked(sym *liveSymbol, f Fill) {
	if _, ok := e.findOrderLocked(f.OrderID); ok {
		return
	}
	id := f.OrderID
	if id == "" {
		id = "TRD-" + f.ID
	}
	o := Order{
		ID: id, Symbol: sym.contract, Exchange: sym.exchange,
		Side: f.Side, Offset: f.Offset, Price: f.Price, Qty: f.Qty, Filled: f.Qty,
		Status: OrderFilled, Time: f.Time, Reason: f.Reason,
		StrategyID: f.StrategyID, Synthetic: true,
	}
	e.orders = append(e.orders, o)
	e.pruneOrdersLocked()
	sort.SliceStable(e.orders, func(i, j int) bool { return e.orders[i].Time.Before(e.orders[j].Time) })
	e.emitOrderLocked(sym, o)
}

// applyFillToOrderLocked keeps the local order row in sync when a trade
// callback arrives before the order-status callback. Without this a fully
// filled risk exit still looked active and could be canceled immediately.
func (e *LiveEngine) applyFillToOrderLocked(sym *liveSymbol, f Fill) {
	if f.OrderID == "" {
		e.ensureOrderFromFillLocked(sym, f)
		return
	}
	if e.orderFillQty == nil {
		e.orderFillQty = make(map[string]int)
	}
	canonicalID := f.OrderID
	if old, ok := e.findOrderLocked(f.OrderID); ok {
		canonicalID = old.ID
	}
	e.orderFillQty[canonicalID] += f.Qty
	total := e.orderFillQty[canonicalID]
	idx := e.orderIndexLocked(f.OrderID)
	if idx < 0 {
		e.ensureOrderFromFillLocked(sym, f)
		if idx = e.orderIndexLocked(f.OrderID); idx < 0 {
			return
		}
	}
	o := &e.orders[idx]
	oldActive := activeOrderRemaining(*o)
	updated := false
	if total > o.Filled {
		o.Filled = total
		updated = true
		if o.Qty > 0 && o.Filled >= o.Qty {
			o.Filled = o.Qty
			o.Status = OrderFilled
		} else if o.Status == OrderPending || o.Status == "" {
			o.Status = OrderPartial
		}
	}
	if o.Qty > 0 && o.Filled >= o.Qty && o.Status != OrderFilled {
		o.Filled = o.Qty
		o.Status = OrderFilled
		updated = true
	}
	if o.StrategyID == "" && f.StrategyID != "" {
		o.StrategyID = f.StrategyID
		updated = true
	}
	if newActive := activeOrderRemaining(*o); oldActive > newActive {
		e.releaseSnapshotFrozenLocked(sym, *o, oldActive-newActive)
	}
	if o.Offset.IsClose() && activeOrderRemaining(*o) > 0 {
		e.recordOrderWorkingLocked(o.ID)
	}
	if updated {
		e.emitOrderLocked(sym, *o)
	}
}

func (e *LiveEngine) feeLocked(sym *liveSymbol, px, lots float64, isOpen, closeToday bool) float64 {
	s := sym.spec
	rate := s.FeeOpen
	if !isOpen {
		rate = s.FeeClose
		if closeToday {
			rate = s.FeeToday
		}
	}
	var f float64
	if s.FeeByMoney {
		f = px * lots * rate / 10000.0
	} else {
		f = lots * rate
	}
	return f * e.cfg.FeeMult
}
