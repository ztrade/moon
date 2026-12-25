package core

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
	// Contract 该 tick 所属的真实合约（如 AP2701）。换月回测里由 TDFeed 按
	// 换月表打标；为空表示未启用合约映射（旧的主连行为）。
	Contract     string
	Ts           float64 // 秒（含小数，500ms 快照需要毫秒精度）
	Last         float64 // 最新价
	Open         float64 // 当日开盘价（可选）
	High         float64 // 当日最高价（可选）
	Low          float64 // 当日最低价（可选）
	PreClose     float64 // 昨收/昨结（可选）
	Volume       float64 // 累计成交量（交易日累计，合成 bar 时靠 TradingDay 判断重置）
	OpenInterest float64 // 持仓量（可选）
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
		return fallback
	}
	sum += remain * lastPx
	return sum / lots
}

// TickFeed 按时间区间提供 tick。
type TickFeed interface {
	// Ticks 返回 [from, to) 内按时间升序的 tick。
	Ticks(from, to int64) ([]Tick, error)
}
