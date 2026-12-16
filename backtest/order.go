package backtest

// orderKind 委托是开仓还是平仓。
type orderKind int

const (
	ordNone orderKind = iota
	ordOpen
	ordClose
)

// orderType 成交方式，对应真实交易所的两类下单。
type orderType int

const (
	ordMarket orderType = iota
	ordLimit
)

func (t orderType) String() string {
	if t == ordLimit {
		return "limit"
	}
	return "market"
}

// fillResult 一张委托在某一笔行情上的处理结果。
type fillResult int

const (
	fillDone fillResult = iota // 成交，出队
	fillWait                   // 限价单没到价，留在队列里继续等
	fillDrop                   // 作废（被拒），出队
)

// maxPendingOrders 待成交委托队列的上限。
const maxPendingOrders = 16

// order 一张待成交的委托。
type order struct {
	id     int64
	total  float64
	kind   orderKind
	dir    Dir
	typ    orderType
	limit  float64
	stop   float64
	target float64
	frac   float64
	qty    float64
}

// limitTouchable 限价是否已经可以成交：看**对手盘**而不是最新价。
func limitTouchable(o *order, t Tick) bool {
	if o.dir == Long {
		if ask := t.Asks[0].Px; ask > 0 {
			return ask <= o.limit
		}
		return t.Last <= o.limit
	}
	if bid := t.Bids[0].Px; bid > 0 {
		return bid >= o.limit
	}
	return t.Last >= o.limit
}
