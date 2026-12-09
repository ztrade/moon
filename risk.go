package moon

import "math"

// RiskStats 由**日收益序列**推导的风险调整指标。
//
// 为什么必须按日频而不是按笔：夏普/索提诺的分母是收益的标准差，
// 逐笔收益的时间间隔不等（一天可能 0 笔也可能 3 笔），按笔算出来的
// 「波动率」没有时间量纲，年化不了，也就不能和别的策略比较。
//
// 年化系数固定 252（国内商品期货一年的交易日数约 244–250）。
type RiskStats struct {
	Days         int     // 有收益的交易日数
	AnnualReturn float64 // 年化收益 %（算术年化：日均收益 × 252）
	AnnualVol    float64 // 年化波动率 %
	Sharpe       float64 // (日均收益 / 日收益标准差) × √252
	Sortino      float64 // 同上，但分母只取下行标准差
	Calmar       float64 // 年化收益 / 最大回撤
	MaxDD        float64 // 最大回撤 %（与 Result.MaxDD 同一口径）
	ActiveDays   int     // 权益有变动的交易日数（≈ 有交易的日子）
	WinDays      float64 // 活跃日中的盈利比例 %
}

// DailyReturns 从逐 bar 权益序列提取**每个交易日的收益**。
//
// 交易日边界用 TradingDay（夜盘归下一交易日），所以日内策略每天一条收益；
// 持仓过夜的策略也只在交易日切换时结算一次。
// init 是起始权益，作为第一天的基准。
func DailyReturns(bars []Bar, equity []float64, init float64) []float64 {
	if len(bars) == 0 || len(bars) != len(equity) || init <= 0 {
		return nil
	}
	var out []float64
	prev := init
	curDay := TradingDay(bars[0].Start)
	for i := 1; i < len(bars); i++ {
		d := TradingDay(bars[i].Start)
		if d == curDay {
			continue
		}
		// bars[i-1] 是上一交易日的最后一根
		end := equity[i-1]
		if prev > 0 && end > 0 {
			out = append(out, end/prev-1)
			prev = end
		}
		curDay = d
	}
	// 最后一天
	end := equity[len(equity)-1]
	if prev > 0 && end > 0 {
		out = append(out, end/prev-1)
	}
	return out
}

// CalcRisk 从日收益序列算风险指标。
//
// 无风险利率取 0：本库对比的是不同策略之间的相对优劣，
// 扣掉 1.5% 的无风险收益只会在整体上平移，不改变排序。
// 若需要严格口径，调用方可自行在 AnnualReturn 上减。
func CalcRisk(daily []float64, maxDD float64) RiskStats {
	n := len(daily)
	if n == 0 {
		return RiskStats{}
	}
	sum, win, active := 0.0, 0, 0
	for _, r := range daily {
		sum += r
		if math.Abs(r) > 1e-12 { // 权益没动 = 当天没交易，不算「输」
			active++
			if r > 0 {
				win++
			}
		}
	}
	mean := sum / float64(n)
	var sq, downSq float64
	downN := 0
	for _, r := range daily {
		sq += (r - mean) * (r - mean)
		if r < 0 {
			downSq += r * r
			downN++
		}
	}
	std := math.Sqrt(sq / float64(n))
	downStd := 0.0
	if downN > 0 {
		downStd = math.Sqrt(downSq / float64(downN))
	}

	rs := RiskStats{
		Days:         n,
		ActiveDays:   active,
		AnnualReturn: mean * 252 * 100,
		AnnualVol:    std * math.Sqrt(252) * 100,
		MaxDD:        maxDD,
		WinDays:      pct(win, active),
	}
	if std > 0 {
		rs.Sharpe = mean / std * math.Sqrt(252)
	}
	if downStd > 0 {
		rs.Sortino = mean / downStd * math.Sqrt(252)
	}
	if maxDD > 0 {
		rs.Calmar = rs.AnnualReturn / maxDD
	}
	return rs
}

// pct 安全百分比（分母为 0 时返回 0）。
func pct(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return 100 * float64(a) / float64(b)
}
