package moon

import (
	"fmt"
	"math"
	"sort"
)

// Stats 一组逐笔交易的统计。R 是唯一跨品种可比的量（与仓位、价格量纲无关）。
type Stats struct {
	N       int
	MeanR   float64
	MedianR float64
	WinRate float64 // 百分比
	TStat   float64
	SumR    float64
}

// CalcStats 计算统计量。
//
// TStat 用总体标准差，仅作「是否显著不等于 0」的粗判：|t| < 2 时，
// 在 n 这个量级上基本等于「看不出差异」，不要据此宣称有效。
func CalcStats(rs []float64) Stats {
	n := len(rs)
	if n == 0 {
		return Stats{}
	}
	sum := 0.0
	for _, r := range rs {
		sum += r
	}
	mean := sum / float64(n)
	var sq float64
	for _, r := range rs {
		sq += (r - mean) * (r - mean)
	}
	std := math.Sqrt(sq / float64(n))
	t := 0.0
	if std > 0 && n > 1 {
		t = mean / (std / math.Sqrt(float64(n)))
	}
	s := append([]float64(nil), rs...)
	sort.Float64s(s)
	med := s[n/2]
	if n%2 == 0 {
		med = (s[n/2-1] + s[n/2]) / 2
	}
	win := 0
	for _, r := range rs {
		if r > 0 {
			win++
		}
	}
	return Stats{N: n, MeanR: mean, MedianR: med, WinRate: 100 * float64(win) / float64(n), TStat: t, SumR: sum}
}

// MaxDrawdown 权益曲线的最大回撤（正百分比）。init 是起始权益，作为初始峰值。
func MaxDrawdown(init float64, eq []float64) float64 {
	peak, mdd := init, 0.0
	for _, v := range eq {
		if v > peak {
			peak = v
		}
		if peak > 0 {
			if dd := (peak - v) / peak * 100; dd > mdd {
				mdd = dd
			}
		}
	}
	return mdd
}

// RS 把逐笔交易折算成按回合聚合的 R 序列（扣费前）。
//
// 部分平仓会产生多条腿（同一 EntryTs + 同方向），必须先按回合合并再加权：
// 单腿的 R × (该腿手数 / 回合总手数)。否则一次半仓止盈会被算成两笔独立交易，
// 把胜率和均值都扭曲。
func RS(trades []Trade) []float64 { return rsWith(trades) }

// NetPerRisk 扣费后的「每单位风险收益」= 净利 / 总风险额。
//
// ★ 不要用「每笔净 R 的简单平均」来表达扣费后的效果。
// 简单平均隐含假设每笔风险额相同，但实际上（受保证金上限、手数上限影响）
// 每笔风险额可以差 4 倍；风险额小的笔手续费占比天然更大，会把均值拉向负值，
// 得出与权益相反的方向。实测 ap：简单平均 -0.0035，金额加权 +0.0059，权益 +2.26%。
//
// 分母用 Σ(risk × lots)（真实投入的总风险额，元），分子是净利（元），
// 所以这个量与权益同号，可以直接和毛 R 的均值对照。
func NetPerRisk(trades []Trade) float64 {
	gross, fees, riskAmt := 0.0, 0.0, 0.0
	for _, t := range trades {
		gross += (t.ExitPx - t.EntryPx) * float64(t.Dir) * t.Lots
		fees += t.Fees
		riskAmt += t.Risk * t.Lots
	}
	if riskAmt <= 1e-12 {
		return 0
	}
	return (gross - fees) / riskAmt
}

func rsWith(trades []Trade) []float64 {
	// 归组键 = (Tag, OpenID)；OpenID 为 0 的旧数据回退到 (Tag, EntryTs, Dir)。
	//
	// 为什么用 Tag 而不是「运行的唯一编号」：
	//   回测必须**可重复**——相同输入跑两次，Trade 记录要逐字段一致。
	//   用 time.Now() 之类的运行标识会让结果不可复现，也无法并发比较。
	//   Tag 是调用方为「臂」设置的标签（多臂参数扫描时每个臂一个），
	//   相同输入自然产生相同 Tag ⇒ 可复现；不同臂靠 Tag 天然区分。
	//
	// ★ 用法约束：合并多个臂的 Trades 做统计时，**每个臂必须设不同的 Tag**，
	//   否则同一个 Tag 内 OpenID 会从 1 重新计数，不同臂的同号仓会被合并。
	type key struct {
		tag  string
		kind int8 // 1 = 按 OpenID；0 = 旧数据按 (EntryTs, Dir)
		a, b int64
	}
	keyOf := func(t Trade) key {
		if t.OpenID > 0 {
			return key{tag: t.Tag, kind: 1, a: t.OpenID}
		}
		return key{tag: t.Tag, kind: 0, a: t.EntryTs, b: int64(t.Dir)}
	}
	total := map[key]float64{}
	for _, t := range trades {
		total[keyOf(t)] += t.Lots
	}
	agg := map[key]float64{}
	for _, t := range trades {
		k := keyOf(t)
		w := 1.0
		if total[k] > 0 {
			w = t.Lots / total[k]
		}
		agg[k] += t.R * w
	}
	out := make([]float64, 0, len(agg))
	for _, v := range agg {
		out = append(out, v)
	}
	sort.Float64s(out)
	return out
}

// SplitHalf 按进场时间中位数把交易切成前后两半，用于检测稳定性。
// 前后两半不同号 = 结论不稳，不得当作有效。
func SplitHalf(trades []Trade) (Stats, Stats) {
	if len(trades) == 0 {
		return Stats{}, Stats{}
	}
	// ★ 按**回合**切半，不能按腿切：部分平仓会让一个回合产生多条共享 OpenID 的腿，
	// 按腿数切片时切点可能落在这个回合内部，同一笔交易被同时计入前后两半。
	type round struct {
		key  string
		ts   int64
		legs []Trade
	}
	var order []*round
	idx := map[string]*round{}
	for _, t := range trades {
		// OpenID=0 的旧数据没有笔标识，退化成 (EntryTs, Dir) 归组——
		// 与 RS 的旧数据口径一致。缺了 EntryTs 会把同 Tag 同方向的所有旧记录
		// 并成一个回合，前后半的交易数与稳定性指标都失真。
		k := fmt.Sprintf("%s|%d|%d", t.Tag, t.EntryTs, t.Dir)
		if t.OpenID > 0 {
			k = fmt.Sprintf("%s|%d", t.Tag, t.OpenID)
		}
		r, ok := idx[k]
		if !ok {
			r = &round{key: k, ts: t.EntryTs}
			idx[k] = r
			order = append(order, r)
		}
		if t.EntryTs < r.ts {
			r.ts = t.EntryTs
		}
		r.legs = append(r.legs, t)
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i].ts < order[j].ts })
	mid := len(order) / 2
	var a, b []Trade
	for i, r := range order {
		if i < mid {
			a = append(a, r.legs...)
		} else {
			b = append(b, r.legs...)
		}
	}
	return CalcStats(RS(a)), CalcStats(RS(b))
}
