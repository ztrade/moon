package core

// AggregateTicks 从 tick 合成 bar（1m 或任意周期）。
//
// 这是本库「bar 与 tick 同源」的关键：回测用的 bar 和撮合用的 tick 出自同一批原始数据。
// 若 bar 来自外部另采的表，回测差异里既有撮合精度、又有数据源差异，无法归因。
//
// 合成口径逐条对齐 ctpmonitor（~/code/trade/ctpmonitor/util/kline.go），那些坑都踩过：
//
//  1. **只有累计 Volume 增加的 tick 才算成交**，才参与 OHLC。无成交快照被跳过，
//     否则分钟边界的残值会变成下一根的开盘价。
//  2. **成交量的增量归属到「后一笔 tick 所在的 bar」**：新 bar 的第一条 tick 会把
//     它与上一笔 tick 之间的成交量计入本 bar。两笔快照跨着 bar 边界时无法按时间切分，
//     与 ctpmonitor 口径一致（它同样把增量记到当前 tick 的分钟）——不要在这里
//     把每个周期的第一条 tick 当基准丢增量，那样成交量会系统性少掉边界那一口。
//  3. **全局第一条 tick 只作累计量基准**（inc=0）。否则查询窗口起点之前累积的
//     「整夜量」会灌进第一根 bar，造出量级差几万倍的假 bar。
//  4. **TradingDay 变化时同样只作基准**。CTP 的 Volume 是交易日累计量：
//     有夜盘品种从 21:00 起算，无夜盘品种从日盘开盘起算。
//  5. **负增量一律按 0 处理**，不用当前累计值填补。任何断采/重启都会造成负增量，
//     拿累计值填补就会伪造尖峰。
//  6. **整周期无成交则不产 bar**，不补空 bar。
//
// period 为周期秒数（1m=60、30m=1800）。返回的 bar 按 Start 升序，
// Start 对齐到周期边界（epoch 秒），Close/Volume 只反映真实成交。
//
// 这是一次性喂完的便捷封装。要分多批喂（避免几百 MB tick 长期驻留内存），
// 用 NewTickAgg + Add 逐批累加——TDFeed.BarsFromTicks 就是这么做的。
func AggregateTicks(ticks []Tick, period int64) []Bar {
	a := NewTickAgg(period)
	a.Add(ticks)
	return a.Result()
}

// tickAgg 是**有状态**的合成器：可分多批喂 tick，跨批的累计量基准不会重置。
//
// 为什么要它：单品种 3.8 年约 1800 万条 tick，一次全载入要几 GB。
// 按天分批喂进来，内存峰值只有一天的量（约 4MB），而 TDengine 查询次数不变——
// 查询本来就是逐天发的，之前只是把结果拼成了一个大切片。
// TickAgg 是有状态的 tick→bar 合成器。
type TickAgg struct {
	period       int64
	bars         []Bar
	cur          Bar
	has          bool
	lastVol      float64
	lastDay      string
	lastContract string
	first        bool
}

func NewTickAgg(period int64) *TickAgg {
	if period <= 0 {
		period = 60
	}
	return &TickAgg{period: period, first: true}
}

// Add 喂入一批 tick（须按时间升序，且上一批的末尾早于下一批的开头）。
func (a *TickAgg) Add(ticks []Tick) {
	for _, t := range ticks {
		// 换月时合约切换：旧合约的 bar 立即收口，新合约的累计成交量重新建基准，
		// 否则新合约第一条 tick 会拿旧合约累计量做差，造出巨量/假 bar。
		if t.Contract != "" && a.lastContract != "" && t.Contract != a.lastContract {
			a.flush()
			a.lastVol = 0
			a.lastDay = ""
			a.first = true
		}
		if t.Contract != "" {
			a.lastContract = t.Contract
		}
		inc := t.Volume - a.lastVol
		if a.first {
			inc = 0 // 首条只作基准
			a.first = false
		} else if t.TradingDay != "" && a.lastDay != "" && t.TradingDay != a.lastDay {
			inc = 0 // 新交易日：累计量归零，本条只作新基准
		} else if inc < 0 {
			inc = 0 // 重置/缺口：不伪造尖峰
		}
		a.lastVol = t.Volume
		if t.TradingDay != "" {
			a.lastDay = t.TradingDay
		}
		if inc <= 0 {
			continue // 无成交快照不参与 OHLC
		}

		b := int64(t.Ts) / a.period * a.period
		if !a.has || b != a.cur.Start {
			a.flush()
			a.cur = Bar{Start: b, Contract: t.Contract, Open: t.Last, High: t.Last, Low: t.Last, Close: t.Last,
				TradingDay: ParseTradingDay(t.TradingDay)}
			a.has = true
		}
		if t.Last > a.cur.High {
			a.cur.High = t.Last
		}
		if t.Last < a.cur.Low {
			a.cur.Low = t.Last
		}
		a.cur.Close = t.Last
		a.cur.Volume += inc
	}
}

// parseTradingDay 把 CTP 的 "YYYYMMDD" 转成 int；解析不了返回 0（交由调用方兜底）。
// ParseTradingDay 把 CTP 的 "YYYYMMDD" 转成 int；解析不了返回 0。
func ParseTradingDay(s string) int {
	if len(s) != 8 {
		return 0
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func (a *TickAgg) flush() {
	if a.has {
		a.bars = append(a.bars, a.cur)
		a.has = false
	}
}

// Result 结束合成并返回所有 bar（调用后不要继续 Add）。
func (a *TickAgg) Result() []Bar {
	a.flush()
	return a.bars
}
