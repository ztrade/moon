package moon

import "math"

// Dir 方向。
type Dir int

const (
	Flat  Dir = 0
	Long  Dir = 1
	Short Dir = -1
)

// ExitReason 平仓原因。逐笔记录里必须有它，否则无法做归因。
type ExitReason string

const (
	ExitStop   ExitReason = "stop"   // 止损（穿价成交）
	ExitTarget ExitReason = "target" // 止盈
	ExitFlat   ExitReason = "flat"   // 时段强平
	ExitSignal ExitReason = "signal" // 策略主动平仓
	ExitEnd    ExitReason = "end"    // 回测结束强制平
)

// Position 当前持仓。
type Position struct {
	Dir  Dir
	Lots float64
}

// IsZero 报告是否空仓。
func (p Position) IsZero() bool { return p.Dir == Flat || p.Lots <= 0 }

// orderKind 委托是开仓还是平仓。
type orderKind int

const (
	ordNone orderKind = iota
	ordOpen
	ordClose
)

// orderType 成交方式，对应真实交易所的两类下单。
//
//	ordMarket 市价单：吃掉对手方挂单，**只要盘口有量就一定成交**，
//	          价格按对手方逐档吃（买入看卖档、卖出看买档），量大时均价更差。
//	ordLimit  限价单：挂在指定价格，**只有价格到达才成交，可能一直不成交**。
//	          判定用下一跳的成交价 last：买单要求 last ≤ limit、卖单要求 last ≥ limit，
//	          成交价取 limit 与 last 中更优的一方（买以更低者成交）。
//
// 两者的差别不是「哪个更保守」，而是**两类订单**：市价单赌能不能立刻成交（看量），
// 限价单赌价格会不会来（看价）。混为一谈就无法回答「挂限价单能不能改善成交价」。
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

// maxPendingOrders 待成交委托队列的上限。真实系统也有报单频率限制，
// 更重要的是防止策略写错循环下单把内存吃爆。
const maxPendingOrders = 16

// order 一张待成交的委托。
//
// 这些信息此前散在 engine 的 10 个字段里（pend/pendD/pendStop/pendTarget/pendF
// 与 tkPend/tkDir/... 各一套），加订单类型就无从下手。收敛成一个结构后，
// 不管策略在哪个回调里下单，委托都是这一个结构、一个队列。
type order struct {
	id int64 // 委托 ID（撤单用）

	kind   orderKind
	dir    Dir
	typ    orderType
	limit  float64 // 限价单的委托价，typ=ordLimit 时有效
	stop   float64
	target float64
	frac   float64 // 平仓比例（kind=ordClose 时用）
	ts     int64   // 下单时刻
}

// fillPrice 按订单类型算这一跳的成交价。ok=false 表示没成交（限价单没到价）。
//
// lots 只对市价单有意义（要按量逐档吃）。限价单不看量——它成交的前提是
// 「价格到了」，此时盘口必然有对应的对手单。
func fillPrice(o *order, t Tick, lots float64) (px float64, ok bool) {
	if o.typ == ordLimit {
		if o.dir == Long {
			if t.Last > o.limit {
				return 0, false
			}
			return math.Min(o.limit, t.Last), true
		}
		if t.Last < o.limit {
			return 0, false
		}
		return math.Max(o.limit, t.Last), true
	}
	// 市价单：吃对手方盘口
	if lots <= 0 {
		return t.Last, true
	}
	if o.dir == Long {
		return t.FillBuy(lots), true
	}
	return t.FillSell(lots), true
}
