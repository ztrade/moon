package live

import (
	"fmt"
	"math"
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
			e.setStopsLocked(target, a.stopPx, a.takePx)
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
		key: sym.key, open: true, dir: a.dir,
		stop: a.stop, target: a.target, intentID: a.id,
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
	if a.qty > 0 {
		if a.dir != 1 && a.dir != -1 {
			e.logLocked("warn", "%s 平仓失败：方向无效 %d", sym.key, a.dir)
			return
		}
		side := Sell
		if a.dir < 0 {
			side = Buy
		}
		clients, err := e.submitCloseOrderLocked(sym, side, 0, a.qty, "策略平仓", e.strategyID, false, true, nil)
		if err != nil {
			e.logLocked("warn", "%s 平仓失败：%v", sym.key, err)
			return
		}
		if a.id > 0 {
			e.intentClients[a.id] = append(e.intentClients[a.id], clients...)
		}
		return
	}
	for _, dir := range []int{1, -1} {
		total := sym.book.lots(dir)
		if total < 1 {
			continue
		}
		n := partLotsLive(total, a.frac)
		if n < 1 {
			continue
		}
		side := Sell
		if dir < 0 {
			side = Buy
		}
		clients, err := e.submitCloseOrderLocked(sym, side, 0, int(n), "策略平仓", e.strategyID, false, true, nil)
		if err != nil {
			e.logLocked("warn", "%s 平仓失败：%v", sym.key, err)
			continue
		}
		if a.id > 0 {
			e.intentClients[a.id] = append(e.intentClients[a.id], clients...)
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
		qty := sym.book.lots(1) + sym.book.lots(-1)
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
	if e.hasAccount && e.account.Margin > est {
		return e.account.Margin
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

func (e *LiveEngine) pendingOpenQtyLocked(sym *liveSymbol) int {
	pending := 0
	for _, o := range e.orders {
		if !strings.EqualFold(strings.TrimSpace(o.Symbol), sym.contract) {
			continue
		}
		if o.Offset != OffsetOpen || !IsActiveOrderStatus(o.Status) || o.Filled >= o.Qty {
			continue
		}
		pending += o.Qty - o.Filled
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
	return n + e.pendingOpenQtyLocked(sym)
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
	localWorking := 0
	for _, o := range e.orders {
		if o.Symbol != sym.contract || o.Side != side || !o.Offset.IsClose() {
			continue
		}
		if IsActiveOrderStatus(o.Status) && o.Filled < o.Qty {
			localWorking += o.Qty - o.Filled
		}
	}
	if localWorking > frozen {
		frozen = localWorking
	}
	available := total - frozen
	if available < 0 {
		return 0
	}
	return available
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
		today, yesterday := e.closeDateQtyLocked(sym, side)
		if today > 0 && yesterday > 0 && qty > today && qty <= today+yesterday {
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
	if meta == nil || meta.orderRef == "" {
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
	if e.cfg.ReadOnly {
		return "", fmt.Errorf("只读模式，禁止下单")
	}
	if e.cfg.Broker == nil {
		return "", fmt.Errorf("没有交易通道")
	}
	if offset == 0 {
		return "", fmt.Errorf("开平标志无效")
	}
	if side != Buy && side != Sell {
		return "", fmt.Errorf("买卖方向无效")
	}
	if qty <= 0 {
		return "", fmt.Errorf("数量必须大于 0")
	}
	if price <= 0 {
		return "", fmt.Errorf("价格必须大于 0")
	}
	if !sym.hasTick || sym.latest.Last <= 0 {
		return "", fmt.Errorf("%s 尚无行情", sym.key)
	}
	t := sym.latest
	price = alignLivePrice(price, sym.tickSize)
	if price <= 0 {
		return "", fmt.Errorf("价格必须大于 0")
	}
	if t.UpperLimit > 0 && price > t.UpperLimit {
		return "", fmt.Errorf("报价 %.2f 高于涨停价 %.2f", price, t.UpperLimit)
	}
	if t.LowerLimit > 0 && price < t.LowerLimit {
		return "", fmt.Errorf("报价 %.2f 低于跌停价 %.2f", price, t.LowerLimit)
	}
	if reason == "" {
		if offset == OffsetOpen {
			if strategyID == "manual" {
				reason = "手动开仓"
			} else {
				reason = "开仓"
			}
		} else if strategyID == "manual" {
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
			if OpenBlackout(ts) {
				return "", fmt.Errorf("开盘禁入窗口，禁止开仓")
			}
			if e.cfg.FlatBefore > 0 && FlatWindow(ts, sym.spec, e.cfg.FlatBefore) {
				return "", fmt.Errorf("临近强平窗口，禁止开仓")
			}
			if err := e.checkOpenCooldownLocked(sym.key, strategyID, time.Now()); err != nil {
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
	} else if offset.IsClose() {
		if !bypass {
			available := e.availableCloseQtyLocked(sym, side)
			if available <= 0 {
				return "", fmt.Errorf("无持仓可平（可用 0，可能已被挂单冻结）")
			}
			if qty > available {
				return "", fmt.Errorf("平仓数量 %d 超过可平持仓 %d（已扣除冻结）", qty, available)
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
	if len(e.orders) > maxLiveOrders {
		e.orders = e.orders[len(e.orders)-maxLiveOrders:]
	}
	if meta != nil {
		cp := *meta
		cp.key = sym.key
		e.orderMeta[clientID] = &cp
	}
	idx := len(e.orders) - 1
	e.emitOrderLocked(sym, e.orders[idx])
	orderRef := ""
	if meta != nil {
		orderRef = meta.orderRef
	}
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
	for i := range e.orders {
		if e.orders[i].OrderSysID != "" && e.orders[i].OrderSysID == id {
			return i
		}
	}
	for i := range e.orders {
		if e.orders[i].OrderRef != "" && e.orders[i].OrderRef == id {
			return i
		}
	}
	return -1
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
		if o.Symbol != sym.contract || o.StrategyID != e.strategyID {
			continue
		}
		if IsActiveOrderStatus(o.Status) && o.Filled < o.Qty {
			out = append(out, o.ID)
		}
	}
	return out
}

func (e *LiveEngine) cancelOrderLocked(clientID string) error {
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
	if err != nil && o.OrderSysID != "" {
		err = e.cfg.Broker.CancelOrder(o.OrderSysID)
	}
	if err != nil && o.OrderRef != "" {
		err = e.cfg.Broker.CancelOrder(o.OrderRef)
	}
	if err != nil {
		e.logLocked("error", "撤单失败 %s：%v", o.ID, err)
		return err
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
		e.applyPositionsLocked(ev.Positions)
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
	if sym := e.lookupSymbolLocked(merged.Symbol); sym != nil {
		if changed {
			e.logLocked("info", "委托 %s %s %s %d/%d %s",
				merged.ID, sym.key, merged.Side, merged.Filled, merged.Qty, merged.Status)
			e.emitOrderLocked(sym, merged)
		}
		e.handlePendingOrderLocked(merged)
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
		if o.OrderSysID != "" && old.OrderSysID == o.OrderSysID {
			idx = i
			break
		}
	}
	if idx < 0 {
		e.orders = append(e.orders, o)
		if len(e.orders) > maxLiveOrders {
			e.orders = e.orders[len(e.orders)-maxLiveOrders:]
		}
		return o, true
	}
	old := e.orders[idx]
	update := o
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
			switch {
			case ev.CancelFinished && o.Qty > 0 && o.Filled >= o.Qty:
				o.Status = OrderFilled
				o.Reason = "柜台回报已全成交"
			case ev.CancelFinished:
				o.Status = OrderCanceled
				o.Reason = "柜台回报已全成交或已撤销，停止撤单"
			case ev.ErrorID == 25:
				o.Reason = "柜台未找到该委托，请核对柜台"
			}
			if sym := e.lookupSymbolLocked(o.Symbol); sym != nil {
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
		if (o.ID != "" && seen[o.ID]) || (o.OrderSysID != "" && seen[o.OrderSysID]) ||
			(o.OrderRef != "" && seen[o.OrderRef]) {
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
		o.Status = OrderCanceled
		o.Reason = "柜台连续多次查询无此活动委托"
		if sym := e.lookupSymbolLocked(o.Symbol); sym != nil {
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

func (e *LiveEngine) applyPositionsLocked(list []BrokerPosition) {
	e.seenPositions = true
	e.lastPositions = append([]BrokerPosition(nil), list...)
	next := make(map[string]BrokerPosition, len(e.codes))
	for _, code := range e.codes {
		sym := e.symbols[code]
		next[code] = BrokerPosition{Symbol: sym.contract, Multiplier: sym.spec.Mult}
	}
	for _, p := range list {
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
	for _, code := range e.codes {
		sym := e.symbols[code]
		p := next[code]
		if p.Multiplier <= 0 {
			p.Multiplier = sym.spec.Mult
		}
		if sym.levels.Stop > 0 {
			p.StopPrice = sym.levels.Stop
		}
		if sym.levels.Take > 0 {
			p.TakePrice = sym.levels.Take
		}
		sym.pos = p
		sym.hasPos = true
		e.consumeRestoredLocked(sym)
		e.reconcileBookLocked(sym)
		e.markSymbolLocked(sym)
		out = append(out, p)
	}
	e.saveStateLocked()
	e.emitLocked(LiveEvent{Type: LiveEventPosition, Positions: out})
}

func (e *LiveEngine) reconcileBookLocked(sym *liveSymbol) {
	changed := false
	adjust := func(dir, target int, avg float64) {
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
			stop, take := sym.levels.Stop, sym.levels.Take
			if dir > 0 {
				if stop >= avg {
					stop = 0
				}
				if take > 0 && take <= avg {
					take = 0
				}
			} else {
				if stop > 0 && stop <= avg {
					stop = 0
				}
				if take > 0 && take >= avg {
					take = 0
				}
			}
			risk := 0.0
			if stop > 0 && avg > 0 {
				risk = math.Abs(avg - stop)
			}
			e.nextLot++
			sym.book.add(lot{
				id: e.nextLot, dir: dir, lots: diff, entryPx: avg,
				entryTs: time.Now().Unix(), stop: stop, target: take,
				risk: risk, openedDay: e.tradingDayNum,
			})
			changed = true
		} else if diff < -1e-9 {
			sym.book.take(dir, -diff)
			changed = true
		}
	}
	adjust(1, sym.pos.LongQty, sym.pos.LongAvg)
	adjust(-1, sym.pos.ShortQty, sym.pos.ShortAvg)
	if changed {
		e.stateDirty = true
	}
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
	if e.appliedFills[f.ID] {
		return
	}
	e.appliedFills[f.ID] = true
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
	if f.Side == 0 || f.Qty <= 0 || f.Price <= 0 {
		return
	}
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
	sym.pos.applyFill(f.Side, f.Offset, f.Price, f.Qty)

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
		stop, take := sym.levels.Stop, sym.levels.Take
		if meta := e.orderMeta[f.OrderID]; meta != nil && meta.open {
			stop, take = meta.stop, meta.target
		}
		if dir > 0 {
			if stop >= f.Price {
				stop = 0
			}
			if take > 0 && take <= f.Price {
				take = 0
			}
		} else {
			if stop > 0 && stop <= f.Price {
				stop = 0
			}
			if take > 0 && take >= f.Price {
				take = 0
			}
		}
		if meta := e.orderMeta[f.OrderID]; meta != nil && meta.open {
			// 保护价写入 symbol-level 状态，便于图表/快照展示与持久化恢复；
			// 每笔 lot 仍保留各自更精确的止损止盈。
			sym.levels = liveLevels{Stop: stop, Take: take}
		}
		fee := e.feeLocked(sym, f.Price, float64(f.Qty), true, false)
		e.cash -= fee
		if l := findLotByOrder(&sym.book, f.OrderID); l != nil {
			total := l.lots + float64(f.Qty)
			l.entryPx = (l.entryPx*l.lots + f.Price*float64(f.Qty)) / total
			l.lots = total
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
				id: e.nextLot, dir: dir, lots: float64(f.Qty), entryPx: f.Price,
				entryTs: f.Time.Unix(), born: sym.tickSeq, stop: stop, target: take,
				risk: risk, feeOpen: fee, openedDay: today, orderID: f.OrderID,
			})
		}
	} else {
		closeDir := 1
		if f.Side == Buy {
			closeDir = -1
		}
		taken := sym.book.take(closeDir, float64(f.Qty))
		realized = e.recordCloseLotsLocked(sym, taken, f)
	}
	e.ensureOrderFromFillLocked(sym, f)
	e.recordStopFromFillLocked(sym, f, realized)
	f.Realized = realized
	e.upsertFillHistoryLocked(f)
	fc := f
	e.emitLocked(LiveEvent{Type: LiveEventFill, Key: sym.key, Symbol: sym.contract, Fill: &fc})
	e.logLocked("trade", "%s %s 成交 %d 手 @ %.2f · %s", sym.key, f.Side, f.Qty, f.Price, f.Reason)
	if sym.book.empty() && sym.pos.TotalQty() == 0 {
		e.finishPendingExitLocked(sym, &f)
		sym.levels = liveLevels{}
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

// mergeHistoricalFillsLocked 合并柜台查询回来的当日历史成交：只补录成交/
// 委托历史，不改变本地持仓簿、资金或回合统计（避免进程重启后把当日历史
// 成交当成新成交重复扣减）。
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
		if f.Time.IsZero() {
			f.Time = time.Now()
		}
		f.Symbol = sym.contract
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

func (e *LiveEngine) recordCloseLotsLocked(sym *liveSymbol, lots []lot, f Fill) float64 {
	day := e.tradingDayNum
	if sym.lastDay != 0 {
		day = sym.lastDay
	}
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
	if len(e.orders) > maxLiveOrders {
		e.orders = e.orders[len(e.orders)-maxLiveOrders:]
	}
	sort.SliceStable(e.orders, func(i, j int) bool { return e.orders[i].Time.Before(e.orders[j].Time) })
	e.emitOrderLocked(sym, o)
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
