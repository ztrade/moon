package backtest

import "fmt"

// portfolioCtx 组合回测的 Context 实现：绑定在某个品种的某根 bar / 某笔行情上。
//
// as-of 与单品种完全一致：History 的右端是该品种**已收盘**的 bar（closedK），
// 其它品种同理——它们的 close 事件在同一个时间戳批次里更早处理，所以能看到
// 彼此刚收盘的 bar；但看不到任何尚未发生的行情。
type portfolioCtx struct {
	e       *portfolioEngine
	sym     *pSym
	k       int
	tick    *Tick
	history map[*pSym]portfolioHistory
	now     int64
}

type portfolioHistory struct {
	position Position
	bars     []Bar
	adjust   *rollAdjust
	contract string
}

// All callbacks between bar closes and rolls share the same immutable prefixes.
func (pe *portfolioEngine) historyView() map[*pSym]portfolioHistory {
	if pe.history == nil {
		pe.history = make(map[*pSym]portfolioHistory, len(pe.syms))
		for _, s := range pe.syms {
			pe.history[s] = portfolioHistory{bars: s.bars[:s.closedK+1], adjust: s.adjust, contract: s.contract, position: s.pos}
		}
	}
	return pe.history
}

func (c *portfolioCtx) Tick() *Tick { return c.tick }

func (c *portfolioCtx) Symbol() string { return c.sym.code }

// Contract 当前品种正在交易的真实合约（换月后切换）。
func (c *portfolioCtx) Contract() string { return c.history[c.sym].contract }

func (c *portfolioCtx) Symbols() []string {
	out := make([]string, len(c.e.codes))
	copy(out, c.e.codes)
	return out
}

func (c *portfolioCtx) History(n int) []Bar { return c.HistoryOf(c.sym.code, n) }

// HistoryOf 返回指定品种截至当前事件时刻已收盘的最近 n 根 bar。
//
// closedK 只在该品种的 bar 收盘事件处理时推进，所以：
//   - OnBar 里包含刚收盘的那根；
//   - OnTick 里不包含正在形成的 bar；
//   - 其它品种返回它们各自已经收盘的部分，不会提前看到同一时刻之后的数据。
func (c *portfolioCtx) HistoryOf(symbol string, n int) []Bar {
	if n <= 0 {
		return nil
	}
	s := c.e.lookup(symbol)
	h := c.history[s]
	if len(h.bars) == 0 {
		return nil
	}
	out := append([]Bar(nil), h.bars[max(0, len(h.bars)-n):]...)
	if h.adjust != nil {
		for i := range out {
			h.adjust.apply(&out[i], s.roll)
		}
	}
	return out
}

func (c *portfolioCtx) Now() int64 {
	if c.now > 0 {
		return c.now
	}
	if c.k >= 0 && c.k < len(c.sym.bars) {
		return c.sym.bars[c.k].Start
	}
	if len(c.sym.bars) > 0 {
		return c.sym.bars[len(c.sym.bars)-1].Start
	}
	return c.e.curTs
}

func (c *portfolioCtx) Position() Position { return c.history[c.sym].position }

func (c *portfolioCtx) PositionOf(symbol string) Position {
	s := c.e.lookup(symbol)
	if s == nil {
		return Position{}
	}
	return c.history[s].position
}

// Equity 组合共享账户的总权益（所有品种的现金 + 浮盈，扣过手续费）。
func (c *portfolioCtx) Equity() float64 { return c.e.markEquity() }

func (c *portfolioCtx) submit(s *pSym, o *order) (int64, error) {
	if o.kind == ordOpen {
		if o.stop <= 0 {
			return 0, fmt.Errorf("moon: stop required (need it to size the position)")
		}
		var px float64
		if c.tick != nil {
			px = c.tick.Last
		} else if c.k >= 0 && c.k < len(s.bars) {
			px = s.bars[c.k].Close
		} else if len(s.bars) > 0 {
			px = s.bars[len(s.bars)-1].Close
		}
		if o.typ == ordLimit {
			px = o.limit
		}
		if o.dir == Long && o.stop >= px {
			return 0, fmt.Errorf("moon: long stop %.4f must be below price %.4f", o.stop, px)
		}
		if o.dir == Short && o.stop <= px {
			return 0, fmt.Errorf("moon: short stop %.4f must be above price %.4f", o.stop, px)
		}
		if o.target > 0 && ((o.dir == Long && o.target <= px) || (o.dir == Short && o.target >= px)) {
			return 0, fmt.Errorf("moon: target %.4f on wrong side of price %.4f", o.target, px)
		}
	}
	if len(s.pend) >= maxPendingOrders {
		return 0, fmt.Errorf("moon: %s 待成交委托超过 %d 张", s.code, maxPendingOrders)
	}
	c.e.nextOrdID++
	o.id = c.e.nextOrdID
	s.pend = append(s.pend, o)
	return o.id, nil
}

func (c *portfolioCtx) Enter(dir int, stop, target float64) (int64, error) {
	if dir != 1 && dir != -1 {
		return 0, fmt.Errorf("moon: bad dir %d", dir)
	}
	return c.submit(c.sym, &order{kind: ordOpen, dir: Dir(dir), typ: ordMarket, stop: stop, target: target})
}

func (c *portfolioCtx) EnterLimit(dir int, limitPx, stop, target float64) (int64, error) {
	if dir != 1 && dir != -1 {
		return 0, fmt.Errorf("moon: bad dir %d", dir)
	}
	if limitPx <= 0 {
		return 0, fmt.Errorf("moon: limit price required")
	}
	return c.submit(c.sym, &order{kind: ordOpen, dir: Dir(dir), typ: ordLimit, limit: limitPx, stop: stop, target: target})
}

func (c *portfolioCtx) ExitPart(frac float64) (int64, error) {
	if frac <= 0 || frac > 1 {
		return 0, fmt.Errorf("moon: frac must be in (0,1]")
	}
	return c.submit(c.sym, &order{kind: ordClose, typ: ordMarket, frac: frac})
}

func (c *portfolioCtx) ExitAll() (int64, error) {
	return c.submit(c.sym, &order{kind: ordClose, typ: ordMarket, frac: 1})
}

func (c *portfolioCtx) ExitQty(dir int, qty int) (int64, error) {
	if dir != 1 && dir != -1 {
		return 0, fmt.Errorf("moon: bad dir %d", dir)
	}
	if qty <= 0 {
		return 0, fmt.Errorf("moon: qty must be > 0")
	}
	return c.submit(c.sym, &order{kind: ordClose, dir: Dir(dir), typ: ordMarket, qty: float64(qty)})
}

func (c *portfolioCtx) cancel(s *pSym, id int64) bool {
	for i, o := range s.pend {
		if o.id == id {
			s.pend = append(s.pend[:i], s.pend[i+1:]...)
			return true
		}
	}
	return false
}

// Cancel 按委托 ID 撤销。ID 在组合内全局唯一，所以可以撤销其它品种的挂单。
func (c *portfolioCtx) Cancel(id int64) error {
	for _, s := range c.e.syms {
		if c.cancel(s, id) {
			return nil
		}
	}
	return fmt.Errorf("moon: order %d not pending", id)
}

func (c *portfolioCtx) CancelAll() int {
	n := len(c.sym.pend)
	c.sym.pend = c.sym.pend[:0]
	return n
}

// SetStops 修改**当前品种**所有持仓的止损/止盈（0 表示取消该项）。
func (c *portfolioCtx) SetStops(stop, target float64) {
	for _, dir := range []int{1, -1} {
		s := c.sym.book.slice(dir)
		for i := range *s {
			(*s)[i].stop = stop
			(*s)[i].target = target
		}
	}
}

func (c *portfolioCtx) Signal(format string, args ...any) {
	if !c.e.cfg.Verbose {
		return
	}
	fmt.Printf("[signal] "+format+"\n", args...)
}

func (c *portfolioCtx) Log(format string, args ...any) {
	if !c.e.cfg.Verbose {
		return
	}
	fmt.Printf(format+"\n", args...)
}

// WorkingOrders 返回当前品种挂着的委托快照。
func (c *portfolioCtx) WorkingOrders() []Order {
	out := make([]Order, 0, len(c.sym.pend))
	for _, o := range c.sym.pend {
		qty := int(o.qty)
		if o.total > 0 {
			qty = int(o.total)
		}
		price := 0.0
		if o.typ == ordLimit {
			price = o.limit
		}
		out = append(out, Order{
			ID: o.id, Symbol: c.sym.code, Dir: o.dir,
			Close: o.kind == ordClose, Price: price, Qty: qty,
			Stop: o.stop, Target: o.target, Status: OrderWorking,
		})
	}
	return out
}

// TickSize implements core.TickSizer.
func (c *portfolioCtx) TickSize() float64 { return c.sym.tickSize }
