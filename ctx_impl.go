package moon

import "fmt"

// ctxImpl 是 Context 的唯一实现，绑定在某一次回测的第 k 根 bar 上。
//
// ★ 关键：它只持有 engine 的引用和第 k 根的索引，History() 的右端恒为 k。
// 策略拿不到 k 之后的任何数据——这是 as-of 的结构性保证。
type ctxImpl struct {
	e *engine
	k int
	// tick 仅在 OnTick 回调内非空；OnBar 时为 nil。
	tick *Tick
}

// Tick 实现 Context。
func (c *ctxImpl) Tick() *Tick { return c.tick }

func (c *ctxImpl) History(n int) []Bar {
	if n <= 0 {
		return nil
	}
	lo := c.k - n + 1
	if lo < 0 {
		lo = 0
	}
	out := make([]Bar, c.k-lo+1)
	copy(out, c.e.cfg.Bars[lo:c.k+1])
	return out
}

func (c *ctxImpl) Now() int64 { return c.e.cfg.Bars[c.k].Start }

func (c *ctxImpl) Position() Position { return c.e.pos }

func (c *ctxImpl) Equity() float64 { return c.e.markEquity(c.k) }

// submit 把委托放进队列。所有下单都走这里，校验只有一份。
//
// 这里**不判断**「已有持仓不能开仓」——那是执行时的事。
// 否则「先平后开」的反手在同一 tick 里根本写不出来。
func (c *ctxImpl) submit(o *order) (int64, error) {
	if o.kind == ordOpen {
		if o.stop <= 0 {
			return 0, fmt.Errorf("moon: stop required (need it to size the position)")
		}
		// 方向校验用当前可见的最新价（tick 阶段用 tick.Last）
		px := c.e.cfg.Bars[c.k].Close
		if c.tick != nil {
			px = c.tick.Last
		}
		if o.dir == Long && o.stop >= px {
			return 0, fmt.Errorf("moon: long stop %.4f must be below price %.4f", o.stop, px)
		}
		if o.dir == Short && o.stop <= px {
			return 0, fmt.Errorf("moon: short stop %.4f must be above price %.4f", o.stop, px)
		}
	}
	if len(c.e.pend) >= maxPendingOrders {
		return 0, fmt.Errorf("moon: 待成交委托超过 %d 张", maxPendingOrders)
	}
	o.ts = c.Now()
	c.e.nextOrdID++
	o.id = c.e.nextOrdID
	c.e.pend = append(c.e.pend, o)
	return o.id, nil
}

// Cancel 撤销一张未成交的委托。
func (c *ctxImpl) Cancel(id int64) error {
	if !c.e.cancel(id) {
		return fmt.Errorf("moon: order %d not pending", id)
	}
	return nil
}

// CancelAll 撤销全部未成交委托，返回撤销张数。
func (c *ctxImpl) CancelAll() int {
	n := len(c.e.pend)
	c.e.pend = c.e.pend[:0]
	return n
}

// Enter 市价开仓：吃掉对手方挂单（按量逐档），一定成交。
func (c *ctxImpl) Enter(dir int, stop, target float64) (int64, error) {
	if dir != 1 && dir != -1 {
		return 0, fmt.Errorf("moon: bad dir %d", dir)
	}
	return c.submit(&order{kind: ordOpen, dir: Dir(dir), typ: ordMarket, stop: stop, target: target})
}

// EnterLimit 限价开仓：挂在 limitPx，**只有价格到达才成交，可能不成交**。
//
// 判定用下一跳的成交价：买单要求 last ≤ limit、卖单要求 last ≥ limit，
// 成交价取 limit 与 last 中更优的一方。
func (c *ctxImpl) EnterLimit(dir int, limitPx, stop, target float64) (int64, error) {
	if dir != 1 && dir != -1 {
		return 0, fmt.Errorf("moon: bad dir %d", dir)
	}
	if limitPx <= 0 {
		return 0, fmt.Errorf("moon: limit price required")
	}
	return c.submit(&order{kind: ordOpen, dir: Dir(dir), typ: ordLimit, limit: limitPx, stop: stop, target: target})
}

func (c *ctxImpl) ExitPart(frac float64) (int64, error) {
	if frac <= 0 || frac > 1 {
		return 0, fmt.Errorf("moon: frac must be in (0,1]")
	}
	return c.submit(&order{kind: ordClose, typ: ordMarket, frac: frac})
}

func (c *ctxImpl) ExitAll() (int64, error) {
	return c.submit(&order{kind: ordClose, typ: ordMarket, frac: 1})
}

// SetStops 调整所有持仓的止损/止盈（多笔时统一设置）。
func (c *ctxImpl) SetStops(stop, target float64) {
	for _, dir := range []int{1, -1} {
		s := c.e.book.slice(dir)
		for i := range *s {
			if stop > 0 {
				(*s)[i].stop = stop
			}
			if target > 0 {
				(*s)[i].target = target
			}
		}
	}
}

func (c *ctxImpl) Log(format string, args ...any) {
	if !c.e.cfg.Verbose {
		return
	}
	fmt.Printf(format+"\n", args...)
}
