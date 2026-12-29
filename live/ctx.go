package live

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ztrade/moon/core"
)

type liveActionKind int

const (
	liveActOpen liveActionKind = iota + 1
	liveActClose
	liveActCancel
	liveActStops
)

type liveAction struct {
	kind   liveActionKind
	id     int64
	symKey string
	dir    int
	qty    int
	limit  bool
	px     float64
	stop   float64
	target float64
	frac   float64
	client string
	stopPx float64
	takePx float64
	byPass bool
}

// liveContext 是实盘引擎交给策略的 Context，as-of 口径与回测一致：
// History 只含已收盘 bar，OnTick 看不到正在形成的 bar；下的单在回调返回后
// 由引擎校验并发往交易通道（不会在同一笔行情内伪造成交）。
type liveContext struct {
	e         *LiveEngine
	sym       *liveSymbol
	tick      *Tick
	now       int64
	bars      []Bar
	histories []liveContextHistory
	acts      []liveAction
}

// Bar prefixes shared by earlier callbacks stay immutable.
type liveContextHistory struct {
	position Position
	key      string
	contract string
	bars     []Bar
}

func (c *liveContext) Tick() *Tick { return c.tick }

func (c *liveContext) Symbol() string { return c.sym.key }

func (c *liveContext) Symbols() []string {
	out := make([]string, len(c.histories))
	for i, h := range c.histories {
		out[i] = h.key
	}
	return out
}

func (c *liveContext) History(n int) []Bar {
	return copyTailBars(c.bars, n)
}

func (c *liveContext) HistoryOf(symbol string, n int) []Bar {
	symbol = strings.TrimSpace(symbol)
	var contractBars []Bar
	for _, h := range c.histories {
		if strings.EqualFold(symbol, h.key) {
			return copyTailBars(h.bars, n)
		}
		if strings.EqualFold(symbol, h.contract) {
			contractBars = h.bars
		}
	}
	return copyTailBars(contractBars, n)
}

func copyTailBars(bars []Bar, n int) []Bar {
	if n <= 0 || len(bars) == 0 {
		return nil
	}
	hi := len(bars)
	lo := hi - n
	if lo < 0 {
		lo = 0
	}
	out := make([]Bar, hi-lo)
	copy(out, bars[lo:hi])
	return out
}

func (c *liveContext) Now() int64 { return c.now }

func (c *liveContext) Position() Position {
	return c.PositionOf(c.sym.key)
}

func (c *liveContext) PositionOf(symbol string) Position {
	symbol = strings.TrimSpace(symbol)
	for _, h := range c.histories {
		if strings.EqualFold(h.key, symbol) || strings.EqualFold(h.contract, symbol) {
			return h.position
		}
	}
	return Position{}
}

func (c *liveContext) Equity() float64 { return c.e.equityLocked(c.sym, 0) }

func (c *liveContext) checkRefPrice(px float64) error {
	if px <= 0 {
		return fmt.Errorf("moon: %s 尚无行情", c.sym.key)
	}
	return nil
}

func (c *liveContext) Enter(dir int, stop, target float64) (int64, error) {
	if dir != 1 && dir != -1 {
		return 0, fmt.Errorf("moon: bad dir %d", dir)
	}
	if stop <= 0 {
		return 0, fmt.Errorf("moon: stop required (need it to size the position)")
	}
	px := c.e.referencePriceLocked(c.sym, c.tick)
	if err := c.checkRefPrice(px); err != nil {
		return 0, err
	}
	if err := checkStopTarget(dir, px, stop, target); err != nil {
		return 0, err
	}
	id := c.e.nextIntentIDLocked()
	c.acts = append(c.acts, liveAction{
		kind: liveActOpen, id: id, symKey: c.sym.key, dir: dir,
		stop: stop, target: target,
	})
	return id, nil
}

func (c *liveContext) EnterLimit(dir int, limitPx, stop, target float64) (int64, error) {
	if dir != 1 && dir != -1 {
		return 0, fmt.Errorf("moon: bad dir %d", dir)
	}
	if limitPx <= 0 {
		return 0, fmt.Errorf("moon: limit price required")
	}
	if stop <= 0 {
		return 0, fmt.Errorf("moon: stop required (need it to size the position)")
	}
	if err := checkStopTarget(dir, limitPx, stop, target); err != nil {
		return 0, err
	}
	id := c.e.nextIntentIDLocked()
	c.acts = append(c.acts, liveAction{
		kind: liveActOpen, id: id, symKey: c.sym.key, dir: dir, limit: true,
		px: limitPx, stop: stop, target: target,
	})
	return id, nil
}

func checkStopTarget(dir int, px, stop, target float64) error {
	if dir > 0 && stop >= px {
		return fmt.Errorf("moon: long stop %.4f must be below price %.4f", stop, px)
	}
	if dir < 0 && stop <= px {
		return fmt.Errorf("moon: short stop %.4f must be above price %.4f", stop, px)
	}
	if target > 0 && ((dir > 0 && target <= px) || (dir < 0 && target >= px)) {
		return fmt.Errorf("moon: target %.4f on wrong side of price %.4f", target, px)
	}
	return nil
}

func (c *liveContext) ExitPart(frac float64) (int64, error) {
	if frac <= 0 || frac > 1 {
		return 0, fmt.Errorf("moon: frac must be in (0,1]")
	}
	id := c.e.nextIntentIDLocked()
	c.acts = append(c.acts, liveAction{
		kind: liveActClose, id: id, symKey: c.sym.key, frac: frac,
	})
	return id, nil
}

func (c *liveContext) ExitAll() (int64, error) {
	return c.ExitPart(1)
}

// ExitQty closes qty lots of one position side: dir=1 closes long (sell),
// dir=-1 closes short (buy). Unlike ExitPart it never touches the opposite
// side, which is required when the account holds both long and short legs.
func (c *liveContext) ExitQty(dir, qty int) (int64, error) {
	if dir != 1 && dir != -1 {
		return 0, fmt.Errorf("moon: bad dir %d", dir)
	}
	if qty <= 0 {
		return 0, fmt.Errorf("moon: qty must be > 0")
	}
	id := c.e.nextIntentIDLocked()
	c.acts = append(c.acts, liveAction{
		kind: liveActClose, id: id, symKey: c.sym.key, dir: dir, qty: qty,
	})
	return id, nil
}

func (c *liveContext) Cancel(id int64) error {
	// 同一回调里刚提交、尚未落地的委托直接撤销，不产生柜台报单。
	for i := len(c.acts) - 1; i >= 0; i-- {
		if c.acts[i].id == id && (c.acts[i].kind == liveActOpen || c.acts[i].kind == liveActClose) {
			c.acts = append(c.acts[:i], c.acts[i+1:]...)
			return nil
		}
	}
	if !c.e.intentActiveLocked(id) {
		return fmt.Errorf("moon: order %d not pending", id)
	}
	c.acts = append(c.acts, liveAction{
		kind: liveActCancel, id: id, symKey: c.sym.key,
	})
	return nil
}

func (c *liveContext) CancelAll() int {
	n := 0
	kept := c.acts[:0]
	for _, a := range c.acts {
		if a.kind == liveActOpen || a.kind == liveActClose {
			n++
			continue
		}
		kept = append(kept, a)
	}
	c.acts = kept
	clients := c.e.activeStrategyOrdersLocked(c.sym)
	for _, id := range clients {
		c.acts = append(c.acts, liveAction{
			kind: liveActCancel, symKey: c.sym.key, client: id,
		})
	}
	return n + len(clients)
}

func (c *liveContext) SetStops(stop, target float64) {
	c.acts = append(c.acts, liveAction{
		kind: liveActStops, symKey: c.sym.key, stopPx: stop, takePx: target,
	})
}

func (c *liveContext) Log(format string, args ...any) {
	c.e.logLocked("info", "%s", fmt.Sprintf(format, args...))
}

func (c *liveContext) Signal(format string, args ...any) {
	c.e.signalLocked(c.sym.key, fmt.Sprintf(format, args...))
}

// WorkingOrders 返回当前策略关联到意图 ID 的活跃委托。
func (c *liveContext) WorkingOrders() []core.Order {
	ids := make([]int64, 0, len(c.e.intentClients))
	for id := range c.e.intentClients {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]core.Order, 0, len(ids))
	for _, id := range ids {
		merged := core.Order{ID: id}
		found := false
		for _, client := range c.e.intentClients[id] {
			o, ok := c.e.findOrderLocked(client)
			if !ok || !IsActiveOrderStatus(o.Status) || o.Filled >= o.Qty {
				continue
			}
			found = true
			merged.Symbol = o.Symbol
			if o.Side == Buy {
				merged.Dir = core.Long
			} else {
				merged.Dir = core.Short
			}
			merged.Close = o.Offset.IsClose()
			merged.Price = o.Price
			merged.Qty += o.Qty
			merged.Filled += o.Filled
			merged.Status = o.Status
		}
		if found {
			out = append(out, merged)
		}
	}
	return out
}

// TickSize implements core.TickSizer (already in moon notional units).
func (c *liveContext) TickSize() float64 { return c.sym.tickSize }
