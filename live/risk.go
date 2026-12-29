package live

import (
	"fmt"
	"math"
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

	longStopped, shortStopped := false, false
	for i := range sym.book.long {
		l := &sym.book.long[i]
		if l.born == sym.tickSeq || l.stop <= 0 || t.Last > l.stop {
			continue
		}
		qty := e.positionQtyLocked(sym, 1)
		if qty > 0 && e.triggerPositionExitLocked(sym, Sell, qty, "止损", l.stop) {
			longStopped = true
		}
		break
	}
	for i := range sym.book.short {
		l := &sym.book.short[i]
		if l.born == sym.tickSeq || l.stop <= 0 || t.Last < l.stop {
			continue
		}
		qty := e.positionQtyLocked(sym, -1)
		if qty > 0 && e.triggerPositionExitLocked(sym, Buy, qty, "止损", l.stop) {
			shortStopped = true
		}
		break
	}

	if !longStopped {
		var want int
		var level float64
		for i := range sym.book.long {
			l := &sym.book.long[i]
			if l.born == sym.tickSeq || l.target <= 0 || t.Last < l.target {
				continue
			}
			if level == 0 {
				level = l.target
			}
			want += int(targetLotsOfLive(l.lots, e.cfg.TargetFrac))
		}
		if want > 0 && e.triggerPositionExitLocked(sym, Sell, want, "止盈", level) {
			for i := range sym.book.long {
				l := &sym.book.long[i]
				if l.target > 0 && t.Last >= l.target {
					l.target = 0
				}
			}
		}
	}
	if !shortStopped {
		var want int
		var level float64
		for i := range sym.book.short {
			l := &sym.book.short[i]
			if l.born == sym.tickSeq || l.target <= 0 || t.Last > l.target {
				continue
			}
			if level == 0 {
				level = l.target
			}
			want += int(targetLotsOfLive(l.lots, e.cfg.TargetFrac))
		}
		if want > 0 && e.triggerPositionExitLocked(sym, Buy, want, "止盈", level) {
			for i := range sym.book.short {
				l := &sym.book.short[i]
				if l.target > 0 && t.Last <= l.target {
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
	if qty <= 0 {
		return false
	}
	throttleKey := sym.key + ":" + side.String() + ":" + reason
	if last, ok := e.riskExitAt[throttleKey]; ok && time.Since(last) < 2*time.Second {
		return false
	}
	started, err := e.startPendingExitLocked(sym, side, qty, reason, level)
	if err != nil {
		e.riskExitAt[throttleKey] = time.Now()
		e.logLocked("error", "%s %s触发 %.2f，平仓失败：%v", sym.key, reason, level, err)
		return false
	}
	if started {
		e.riskExitAt[throttleKey] = time.Now()
	}
	return started
}

func pendingExitKey(key string, side Side, reason string) string {
	return key + ":" + side.String() + ":" + reason
}

func (e *LiveEngine) pendingExitForSideLocked(sym *liveSymbol, side Side) *livePendingExit {
	for _, p := range e.pendingExits {
		if p.Key == sym.key && p.Side == side {
			return p
		}
	}
	return nil
}

func (e *LiveEngine) hasWorkingCloseLocked(sym *liveSymbol, side Side) bool {
	for _, o := range e.orders {
		if o.Symbol != sym.contract || o.Side != side || !o.Offset.IsClose() {
			continue
		}
		if IsActiveOrderStatus(o.Status) && o.Filled < o.Qty {
			return true
		}
	}
	return false
}

func (e *LiveEngine) startPendingExitLocked(sym *liveSymbol, side Side, qty int, reason string, level float64) (bool, error) {
	if qty <= 0 {
		return false, nil
	}
	if e.pendingExitForSideLocked(sym, side) != nil {
		return false, nil
	}
	if e.hasWorkingCloseLocked(sym, side) {
		return false, nil
	}
	price, ok := e.aggressiveExitPriceLocked(sym, side)
	if !ok {
		return false, fmt.Errorf("%s 尚无行情", sym.key)
	}
	if _, err := e.submitCloseOrderLocked(sym, side, price, qty, reason, "risk", true, false, nil); err != nil {
		return false, err
	}
	now := time.Now()
	p := &livePendingExit{
		Key:         sym.key,
		Symbol:      sym.contract,
		Side:        side,
		Reason:      reason,
		StopPrice:   level,
		TriggeredAt: now,
		Qty:         qty,
		Attempts:    1,
		FirstPrice:  price,
		LastPrice:   price,
	}
	if e.cfg.Risk.StopChaseMs > 0 && e.cfg.Risk.StopChaseMax > 0 {
		p.NextChaseAt = now.Add(time.Duration(e.cfg.Risk.StopChaseMs) * time.Millisecond)
	}
	e.pendingExits[pendingExitKey(sym.key, side, reason)] = p
	if level > 0 {
		e.logLocked("warn", "%s %s触发 %.2f，超价 %d 跳报单 %d 手 @ %.2f",
			sym.key, reason, level, e.cfg.Risk.StopSlipTicks, qty, price)
	} else {
		e.logLocked("warn", "%s %s，超价 %d 跳报单 %d 手 @ %.2f",
			sym.key, reason, e.cfg.Risk.StopSlipTicks, qty, price)
	}
	return true, nil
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
		if o.Symbol != p.Symbol || o.Side != p.Side || o.Reason != p.Reason {
			continue
		}
		if !o.Time.IsZero() && o.Time.Before(p.TriggeredAt.Add(-time.Minute)) {
			continue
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
		qty := 0
		if p.Side == Sell {
			qty = e.positionQtyLocked(sym, 1)
		} else {
			qty = e.positionQtyLocked(sym, -1)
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
		if p.Failed || !chaseEnabled {
			continue
		}
		if e.feedOutage != nil || (e.hasStatus && !e.connected) || !e.tickFreshLocked(sym, now) {
			continue
		}
		active := e.riskCloseOrdersLocked(p)
		if len(active) > 0 {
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
		if p.Attempts >= maxAttempts {
			p.Failed = true
			e.logLocked("error", "%s %s追价次数用尽（%d 次），请手动处理",
				p.Key, p.Reason, p.Attempts)
			continue
		}
		if e.hasWorkingCloseLocked(sym, p.Side) {
			continue
		}
		next, ok := e.aggressiveExitPriceLocked(sym, p.Side)
		if !ok {
			continue
		}
		if e.slippageExceededLocked(sym, p, next) {
			p.Failed = true
			e.logLocked("error", "%s %s追价滑点超过 %d 跳，停止追价，请手动处理",
				p.Key, p.Reason, e.cfg.Risk.StopChaseMaxSlipTicks)
			continue
		}
		if _, err := e.submitCloseOrderLocked(sym, p.Side, next, p.Qty, p.Reason, "risk", true, false, nil); err != nil {
			e.logLocked("warn", "%s %s追价报单失败：%v", p.Key, p.Reason, err)
			p.NextChaseAt = now.Add(time.Second)
			continue
		}
		if p.FirstPrice <= 0 {
			p.FirstPrice = next
		}
		p.Attempts++
		p.LastPrice = next
		p.NextChaseAt = now.Add(interval)
		e.logLocked("warn", "%s %s追价第 %d 次：%d 手 @ %.2f", p.Key, p.Reason, p.Attempts, p.Qty, next)
	}
}

func (e *LiveEngine) submitAggressiveExitLocked(sym *liveSymbol, side Side, qty int, reason string) error {
	price, ok := e.aggressiveExitPriceLocked(sym, side)
	if !ok {
		return fmt.Errorf("%s 尚无行情", sym.key)
	}
	_, err := e.submitCloseOrderLocked(sym, side, price, qty, reason, "risk", true, false, nil)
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
	now := time.Now()
	for _, sym := range e.symbols {
		for _, dir := range []int{1, -1} {
			qty := e.positionQtyLocked(sym, dir)
			if qty <= 0 {
				continue
			}
			side := Sell
			if dir < 0 {
				side = Buy
			}
			p := &livePendingExit{
				Key: sym.key, Symbol: sym.contract, Side: side, Reason: reason,
				TriggeredAt: now, Qty: qty, ForceChase: true, NextChaseAt: now,
			}
			interval, _, _ := e.chaseConfigFor(p)
			fresh := e.feedOutage == nil && (!e.hasStatus || e.connected) && e.tickFreshLocked(sym, now)
			if fresh {
				price, ok := e.aggressiveExitPriceLocked(sym, side)
				if ok {
					if _, err := e.submitCloseOrderLocked(sym, side, price, qty, reason, "risk", true, false, nil); err != nil {
						e.logLocked("error", "%s 平仓报单失败：%v", sym.key, err)
					} else {
						p.Attempts = 1
						p.FirstPrice = price
						p.LastPrice = price
						p.NextChaseAt = now.Add(interval)
					}
				} else {
					e.logLocked("warn", "%s 尚无行情，等待行情恢复后自动平仓", sym.key)
				}
			} else {
				e.logLocked("warn", "%s 行情不可用或已过期，暂不用缓存价平仓，等待行情恢复后自动平仓", sym.key)
			}
			e.pendingExits[pendingExitKey(sym.key, side, reason)] = p
		}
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

func symbolLossLimits(risk LiveRisk, key, contract string) (pct, pointsLimit float64) {
	pct, pointsLimit = risk.MaxLossPct, risk.MaxLossPoints
	match := func(k string) bool {
		k = strings.TrimSpace(k)
		return strings.EqualFold(k, key) || strings.EqualFold(k, contract)
	}
	for k, v := range risk.SymbolMaxLossPct {
		if match(k) {
			pct = v
			break
		}
	}
	for k, v := range risk.SymbolMaxLossPoints {
		if match(k) {
			pointsLimit = v
			break
		}
	}
	return pct, pointsLimit
}

func (e *LiveEngine) checkPositionRiskLocked(now time.Time) {
	if e.riskTriggered {
		return
	}
	acc := e.effectiveAccountLocked()
	equity := acc.DayStartEquity
	if equity <= 0 {
		equity = acc.InitialBalance
	}
	for _, sym := range e.symbols {
		if sym.pos.TotalQty() == 0 {
			continue
		}
		lossPct, lossPoints := symbolLossLimits(e.cfg.Risk, sym.key, sym.contract)
		if lossPct <= 0 && lossPoints <= 0 {
			continue
		}
		ratioLimit := 0.0
		if lossPct > 0 && equity > 0 {
			ratioLimit = equity * lossPct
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
			if hitLossLimit(points, loss, ratioLimit, lossPoints) {
				if e.triggerPositionExitLocked(sym, Sell, sym.pos.LongQty, "单笔亏损止损", 0) {
					e.logLocked("warn", "%s 单笔亏损止损：不利 %.4g 点，亏损 %.2f，已超价报单 %d 手",
						sym.key, points, loss, sym.pos.LongQty)
				}
			}
		}
		if sym.pos.ShortQty > 0 {
			points := last - sym.pos.ShortAvg
			loss := points * float64(sym.pos.ShortQty)
			if hitLossLimit(points, loss, ratioLimit, lossPoints) {
				if e.triggerPositionExitLocked(sym, Buy, sym.pos.ShortQty, "单笔亏损止损", 0) {
					e.logLocked("warn", "%s 单笔亏损止损：不利 %.4g 点，亏损 %.2f，已超价报单 %d 手",
						sym.key, points, loss, sym.pos.ShortQty)
				}
			}
		}
	}
}

func hitLossLimit(points, loss, ratioLimit, pointsLimit float64) bool {
	if pointsLimit > 0 && points >= pointsLimit {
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
	if !explicitStop && realized >= -1e-9 {
		return
	}
	source := strings.TrimSpace(f.StrategyID)
	manualSource := source == "" || strings.EqualFold(source, "manual")
	riskSource := strings.EqualFold(source, "risk")
	strategySource := !manualSource && !riskSource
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
		eventKey = "strategy:" + source + "|" + sym.key
	case riskSource:
		eventKey = "risk:" + sym.key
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
	if manualSource || riskSource {
		e.startManualStopCooldownLocked(sym.key, at)
	}
	if strategySource {
		e.startStrategyStopCooldownLocked(source, sym.key, at)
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
			return o.StrategyID == strategyID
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
			return o.StrategyID == strategyID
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

func (e *LiveEngine) checkOpenCooldownLocked(key, strategyID string, now time.Time) error {
	strategyID = strings.TrimSpace(strategyID)
	if strategyID == "" || strings.EqualFold(strategyID, "manual") {
		if e.cfg.Risk.ManualStopCooldownMin <= 0 {
			return nil
		}
		if until := e.stopRisk.manualCooldown[key]; now.Before(until) {
			return fmt.Errorf("%s 止损冷却中（剩余 %s），禁止手动开仓", key, formatLiveCooldown(until.Sub(now)))
		}
		return nil
	}
	if strings.EqualFold(strategyID, "risk") {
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

func (e *LiveEngine) setStopsLocked(sym *liveSymbol, stop, take float64) {
	if sym == nil {
		return
	}
	if sym.tickSize > 0 {
		stop = alignLivePrice(stop, sym.tickSize)
		take = alignLivePrice(take, sym.tickSize)
	}
	if stop < 0 {
		stop = 0
	}
	if take < 0 {
		take = 0
	}
	sym.levels = liveLevels{Stop: stop, Take: take}
	for _, dir := range []int{1, -1} {
		s := sym.book.slice(dir)
		for i := range *s {
			(*s)[i].stop = stop
			(*s)[i].target = take
			if stop > 0 {
				(*s)[i].risk = math.Abs((*s)[i].entryPx - stop)
			} else {
				(*s)[i].risk = 0
			}
		}
	}
	sym.pos.StopPrice = stop
	sym.pos.TakePrice = take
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
