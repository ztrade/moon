package backtest

import (
	"fmt"
	"strings"
)

// ctxImpl 是 Context 的唯一实现，绑定在某一次回测的第 k 根 bar 上。
//
// ★ 关键：它只持有 engine 的引用和第 k 根的索引，History() 的右端恒为 k。
// 策略拿不到 k 之后的任何数据——这是 as-of 的结构性保证。
type ctxImpl struct {
	position Position
	e        *engine
	k        int
	contract string
	adjust   *rollAdjust
	// tick 仅在 OnTick 回调内非空；OnBar 时为 nil。
	tick *Tick
	// bar 为 true 表示在 OnBar 回调里：第 k 根已收盘，History 可以包含它。
	bar bool
	// now 空窗 tick 的回调时点（该 tick 所属空窗窗口的起点）；0 = 回落 bars[k].Start。
	// 空窗 tick 的 k 指向**下一根** bar（History 右端 = k-1），若 Now 直接读
	// bars[k].Start 会得到晚于当前行情的未来时间。
	now int64
}

// Tick 实现 Context。
func (c *ctxImpl) Tick() *Tick { return c.tick }

// History 最近 n 根**已收盘**的 bar。
//
// ★ as-of 的关键：OnTick 阶段第 k 根还在形成中，它的 High/Low/Close 是
// 「整根 bar 的最终值」——直接暴露就是未来函数。所以 OnTick 里右端收到 k-1，
// 只有 OnBar 才能看到第 k 根。
func (c *ctxImpl) History(n int) []Bar {
	if n <= 0 {
		return nil
	}
	hi := c.k
	if !c.bar {
		hi = c.k - 1
	}
	if hi < 0 {
		return nil
	}
	lo := hi - n + 1
	if lo < 0 {
		lo = 0
	}
	out := make([]Bar, hi-lo+1)
	copy(out, c.e.cfg.Bars[lo:hi+1])
	if c.adjust != nil {
		for i := range out {
			c.adjust.apply(&out[i], c.e.cfg.RollSchedule)
		}
	}
	return out
}

func (c *ctxImpl) Now() int64 {
	if c.now > 0 {
		return c.now
	}
	return c.e.cfg.Bars[c.k].Start
}

// Symbol 单品种回测里恒为 Spec.Code。
func (c *ctxImpl) Symbol() string { return c.e.spec.Code }

// Contract 当前正在交易的真实合约（换月回测里随换月切换；无映射时为空或配置值）。
func (c *ctxImpl) Contract() string { return c.contract }

// Symbols 单品种回测的品种全集只有当前品种。
func (c *ctxImpl) Symbols() []string { return []string{c.e.spec.Code} }

// HistoryOf 单品种回测里只有当前品种有数据，其它品种返回 nil。
func (c *ctxImpl) HistoryOf(symbol string, n int) []Bar {
	if !strings.EqualFold(strings.TrimSpace(symbol), c.e.spec.Code) {
		return nil
	}
	return c.History(n)
}

func (c *ctxImpl) Position() Position { return c.position }

// PositionOf 单品种回测里只有当前品种有仓。
func (c *ctxImpl) PositionOf(symbol string) Position {
	if !strings.EqualFold(strings.TrimSpace(symbol), c.e.spec.Code) {
		return Position{}
	}
	return c.position
}

// Equity 当前权益。
//
// ★ tick 阶段必须用这笔行情的成交价估值：markEquity 用的是第 k 根 bar 的
// Close，而 bar 还没收盘——策略从权益反推就能读到未来价（未实现盈亏直接
// 暴露收盘价）。OnBar 阶段 bar 已收盘，才可以用 Close。
func (c *ctxImpl) Equity() float64 {
	if c.tick != nil {
		return c.e.equityAt(c.tick.Last)
	}
	return c.e.markEquity(c.k)
}

// submit 把委托放进队列。所有下单都走这里，校验只有一份。
//
// 这里**不判断**「已有持仓不能开仓」——那是执行时的事。
// 否则「先平后开」的反手在同一 tick 里根本写不出来。
func (c *ctxImpl) submit(o *order) (int64, error) {
	if o.kind == ordOpen {
		if o.stop <= 0 {
			return 0, fmt.Errorf("moon: stop required (need it to size the position)")
		}
		// 方向校验用当前可见的最新价（tick 阶段用 tick.Last）。
		// ★ 尾段行情的 k 是 len(Bars)（没有对应 bar），必须只在 OnBar（tick==nil）
		// 时才读 Bars[c.k]，否则越界。
		var px float64
		if c.tick != nil {
			px = c.tick.Last
		} else {
			px = c.e.cfg.Bars[c.k].Close
		}
		if o.typ == ordLimit {
			px = o.limit // 限价单按委托价校验：成交价最多是它，止损必须相对它合理
		}
		if o.dir == Long && o.stop >= px {
			return 0, fmt.Errorf("moon: long stop %.4f must be below price %.4f", o.stop, px)
		}
		if o.dir == Short && o.stop <= px {
			return 0, fmt.Errorf("moon: short stop %.4f must be above price %.4f", o.stop, px)
		}
		// 止盈方向同样要校验：多头止盈必须高于参考价、空头必须低于。
		// 写反了会在下一笔行情立刻"命中止盈"，按错误价格平仓。
		if o.target > 0 && ((o.dir == Long && o.target <= px) || (o.dir == Short && o.target >= px)) {
			return 0, fmt.Errorf("moon: target %.4f on wrong side of price %.4f", o.target, px)
		}
	}
	if len(c.e.pend) >= maxPendingOrders {
		return 0, fmt.Errorf("moon: 待成交委托超过 %d 张", maxPendingOrders)
	}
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

func (c *ctxImpl) ExitQty(dir int, qty int) (int64, error) {
	if dir != 1 && dir != -1 {
		return 0, fmt.Errorf("moon: bad dir %d", dir)
	}
	if qty <= 0 {
		return 0, fmt.Errorf("moon: qty must be > 0")
	}
	return c.submit(&order{kind: ordClose, dir: Dir(dir), typ: ordMarket, qty: float64(qty)})
}

// SetStops 设置所有持仓的止损/止盈（多笔时统一设置）。
//
// ★ 传 0 就是**取消**该项，不是「保持不变」——这是接口约定。
// 早期实现写成 `if stop > 0 { ... }`，传 0 什么也不做，策略想移除止损位
// 时静默无效，回测仍按旧止损出场，与策略意图不符。
func (c *ctxImpl) SetStops(stop, target float64) {
	for _, dir := range []int{1, -1} {
		s := c.e.book.slice(dir)
		for i := range *s {
			(*s)[i].stop = stop
			(*s)[i].target = target
		}
	}
}

func (c *ctxImpl) Signal(format string, args ...any) {
	if !c.e.cfg.Verbose {
		return
	}
	fmt.Printf("[signal] "+format+"\n", args...)
}

func (c *ctxImpl) Log(format string, args ...any) {
	if !c.e.cfg.Verbose {
		return
	}
	fmt.Printf(format+"\n", args...)
}

// WorkingOrders 返回当前挂着的委托快照。
func (c *ctxImpl) WorkingOrders() []Order {
	out := make([]Order, 0, len(c.e.pend))
	for _, o := range c.e.pend {
		qty := int(o.qty)
		if o.total > 0 {
			qty = int(o.total)
		}
		price := 0.0
		if o.typ == ordLimit {
			price = o.limit
		}
		out = append(out, Order{
			ID: o.id, Symbol: c.e.spec.Code, Dir: o.dir,
			Close: o.kind == ordClose, Price: price, Qty: qty,
			Stop: o.stop, Target: o.target, Status: OrderWorking,
		})
	}
	return out
}

// TickSize implements core.TickSizer.
func (c *ctxImpl) TickSize() float64 { return c.e.cfg.TickSize }
