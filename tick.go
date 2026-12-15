package moon

import "math"

// Level 一档盘口。
type Level struct {
	Px  float64 // 价格
	Vol float64 // 挂单量（手）
}

// Tick 是一笔 CTP 行情快照。
//
// ★ 重要事实：国内期货 CTP 行情是约 **500ms 一笔的快照**，不是逐笔成交。
// 所以本库 tick 级回测的精度上限就是 500ms；不要指望它模拟盘口排队或毫秒级抢单。
// 它解决的是一个具体问题：**用 bar 的 High/Low 猜穿价会系统性偏乐观**
// （实测 262 笔样本，平均高估 1.21 点 ≈ 0.084R，78% 的止损被高估）。
//
// 保留 5 档盘口是为了回答「这笔单到底吃不吃得下」：
// 实测 AP 一档挂单量中位仅 11 手、p10 只有 2 手，而手数在宽止损时能到 10 手；
// 只按一档价成交会低估成本。
type Tick struct {
	// Symbol 实盘行情的合约代码（如 AP2701）。回测里 tick 源按品种隔离，
	// 通常留空；实盘多品种共用一个行情流时用它区分来源。
	Symbol string
	Ts     float64 // 秒（含小数，500ms 快照需要毫秒精度）
	Last   float64 // 最新价
	Volume float64 // 累计成交量（交易日累计，合成 bar 时靠 TradingDay 判断重置）
	// TradingDay 交易所交易日（如 "20261119"）。
	TradingDay string
	// UpperLimit/LowerLimit 涨跌停价；0 表示未知（回测数据通常不带）。
	UpperLimit float64
	LowerLimit float64

	Bids [5]Level // 买 1–5 档，价格递减
	Asks [5]Level // 卖 1–5 档，价格递增
}

// FillBuy 买入 lots 手：从卖一开始逐档吃到量够为止，返回加权成交均价。
//
// 五档吃穿后仍有剩余时，按最后一档有效价计入（相当于继续吃更深的档）。
// 这是保守估计：真实情况要么滑点更大，要么部分成交。
// 盘口缺失时退回最新价。
func (t Tick) FillBuy(lots float64) float64 {
	if lots <= 0 {
		return t.Last
	}
	return eatBook(t.Asks[:], lots, t.Last)
}

// FillSell 卖出 lots 手：从买一开始逐档吃，返回加权成交均价。
func (t Tick) FillSell(lots float64) float64 {
	if lots <= 0 {
		return t.Last
	}
	return eatBook(t.Bids[:], lots, t.Last)
}

// eatBook 按档位吃单。levels 是**对手方**的挂单（买入看卖档、卖出看买档）。
// bookUse 记录「某一笔行情上已经被吃掉多少挂单量」。
//
// 同一 tick 里可能有多张委托（加仓、反手），它们共享同一份盘口——
// 不扣减就会让第二张单按完整的卖盘量成交，把可成交量凭空放大一倍。
type bookUse struct {
	ask [5]float64 // 卖盘各档已吃掉的量
	bid [5]float64 // 买盘各档已吃掉的量
}

func eatBook(levels []Level, lots float64, fallback float64) float64 {
	return eatBookUse(levels, lots, fallback, nil)
}

// eatBookUse 同 eatBook，但按 used 记录扣减已被本 tick 其它委托吃掉的量。
func eatBookUse(levels []Level, lots float64, fallback float64, used *[5]float64) float64 {
	remain := lots
	sum := 0.0
	lastPx := 0.0
	for i, lv := range levels {
		if lv.Px <= 0 || lv.Vol <= 0 {
			continue
		}
		// ★ 先记价格再判量：档位被本 tick 前序委托吃光时，仍要用它的价
		// 作为「继续往下吃」的参考。否则所有档耗尽会退回 fallback（Last），
		// 而 Last 通常在买卖之间——给后续单一个比可见盘口更有利的成交价。
		lastPx = lv.Px
		avail := lv.Vol
		if used != nil && i < len(used) {
			avail -= used[i]
			if avail <= 0 {
				continue
			}
		}
		take := math.Min(remain, avail)
		if used != nil && i < len(used) {
			used[i] += take
		}
		sum += take * lv.Px
		remain -= take
		if remain <= 1e-9 {
			return sum / lots
		}
	}
	if lastPx <= 0 {
		return fallback // 盘口全空
	}
	// 档位不够：剩余按最后一档价计（保守，等价于继续吃更深的档）
	sum += remain * lastPx
	return sum / lots
}

// TickFeed 按时间区间提供 tick。
//
// 引擎对**每根 bar 的窗口**以及**稀疏 bar 之间的空窗**各调用一次 Ticks——
// OnTick 是逐笔行情回调，撮合又是 tick 级，任何一段行情都不能跳过。
// 能跑完几年数据的关键不在「少调」，而在**调用方按需加载 + 缓存**：
// TDFeed 一天只查一次库，之后按区间过滤；引擎侧同一根 bar 只向数据源要一次。
type TickFeed interface {
	// Ticks 返回 [from, to) 内按时间升序的 tick。
	// 区间可能覆盖多天；实现方应避免对同一批数据反复全量扫描/拉取。
	Ticks(from, to int64) ([]Tick, error)
}

// eatLimitBook 限价单逐档吃：只吃价格还在限价内的档位，返回加权均价与实际成交量。
//
// 与市价单的区别：市价单可以「继续吃更深的档」（按最后一档价补足），
// 限价单不能——超出限价的档位不该成交，那部分手数只能等。
func eatLimitBook(o *order, t Tick, lots float64, use *bookUse) (px, filled float64, ok bool) {
	levels := t.Asks[:]
	used := &use.ask
	if o.dir == Short {
		levels = t.Bids[:]
		used = &use.bid
	}
	remain := lots
	sum := 0.0
	for i, lv := range levels {
		if lv.Px <= 0 || lv.Vol <= 0 {
			continue
		}
		// 超出限价的档位及更深档一律不碰
		if o.dir == Long && lv.Px > o.limit {
			break
		}
		if o.dir == Short && lv.Px < o.limit {
			break
		}
		avail := lv.Vol - used[i]
		if avail <= 0 {
			continue
		}
		take := math.Min(remain, avail)
		used[i] += take
		sum += take * lv.Px
		remain -= take
		if remain <= 1e-9 {
			break
		}
	}
	filled = lots - remain
	if filled < 1e-9 {
		return 0, 0, false
	}
	return sum / filled, filled, true
}
