package moon

import (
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
	type key struct {
		ts  int64
		dir Dir
	}
	total := map[key]float64{}
	for _, t := range trades {
		total[key{t.EntryTs, t.Dir}] += t.Lots
	}
	agg := map[key]float64{}
	for _, t := range trades {
		k := key{t.EntryTs, t.Dir}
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
	ts := make([]int64, 0, len(trades))
	for _, t := range trades {
		ts = append(ts, t.EntryTs)
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
	mid := ts[len(ts)/2]
	var a, b []Trade
	for _, t := range trades {
		if t.EntryTs <= mid {
			a = append(a, t)
		} else {
			b = append(b, t)
		}
	}
	return CalcStats(RS(a)), CalcStats(RS(b))
}
