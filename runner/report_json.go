package runner

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/ztrade/moon"
)

// Report 是回测结果的**机器可读**形式（`-report-json`）。
//
// 为什么要它：文本报告给人看，但脚本要跨参数臂、跨品种聚合时必须能直接消费。
// 反复用正则去抠文本迟早出错，而且格式一改就全崩。
//
// 字段命名保持稳定（视作对外契约）；新增字段只追加、不改语义。
// 逐笔明细不在这里——用 `-out` 导出 CSV，避免单个 JSON 涨到几 MB。
type Report struct {
	Strategy string  `json:"strategy"`
	Symbol   string  `json:"symbol"`
	Start    string  `json:"start"`
	End      string  `json:"end"`
	TF       int     `json:"tf"`
	FeeMult  float64 `json:"fee_mult"`
	BarCache bool    `json:"bar_from_cache"` // bar 是否命中本地缓存（false=由 tick 现合成）

	Bars     int `json:"bars"`
	Legs     int `json:"legs"`     // 成交明细条数（半仓止盈会产生多条腿）
	Rounds   int `json:"rounds"`   // 完整交易回合数
	Rejected int `json:"rejected"` // 被拒开仓次数（保证金或手数不足）

	R      RStats         `json:"r"`            // 毛 R（不含手续费）
	Net    float64        `json:"net_per_risk"` // 净利 ÷ 总风险额（与权益同号）
	Half   HalfR          `json:"half"`         // 前后半稳定性
	Equity EqStats        `json:"equity"`
	Risk   RiskOut        `json:"risk"`
	Cost   CostOut        `json:"cost"`
	Exits  map[string]int `json:"exits"` // 出场原因分布

	Fees float64  `json:"-"`
	Warn []string `json:"warnings,omitempty"`
}

// RStats 单笔 R 的分布特征。
type RStats struct {
	N      int     `json:"n"`
	Mean   float64 `json:"mean"`
	Median float64 `json:"median"`
	Win    float64 `json:"win_pct"`
	T      float64 `json:"t"`
	Sum    float64 `json:"sum"`
}

// HalfR 前后半的分段表现，用于看稳定性。
type HalfR struct {
	FirstMean  float64 `json:"first_mean"`
	FirstN     int     `json:"first_n"`
	SecondMean float64 `json:"second_mean"`
	SecondN    int     `json:"second_n"`
	SameSign   bool    `json:"same_sign"`
}

// EqStats 权益曲线。
type EqStats struct {
	Init      float64 `json:"init"`
	End       float64 `json:"end"`
	ReturnPct float64 `json:"return_pct"`
	MaxDDPct  float64 `json:"max_dd_pct"`
}

// RiskOut 风险调整指标（按日频）。
type RiskOut struct {
	Days         int     `json:"days"`
	ActiveDays   int     `json:"active_days"`
	WinDaysPct   float64 `json:"win_days_pct"`
	AnnualReturn float64 `json:"annual_return_pct"`
	AnnualVol    float64 `json:"annual_vol_pct"`
	Sharpe       float64 `json:"sharpe"`
	Sortino      float64 `json:"sortino"`
	Calmar       float64 `json:"calmar"`
}

// CostOut 成本诊断。
type CostOut struct {
	Fees         float64 `json:"fees"`
	FeePctEquity float64 `json:"fee_pct_equity"`
	Gross        float64 `json:"gross_pnl"`
	FeeOverGross float64 `json:"fee_over_gross_pct"` // 手续费 / 毛利，>100% 说明毛利被成本吃穿
}

// buildReport 把内部结果转成对外的 JSON 结构。
func buildReport(o *opts, symbol string, res *moon.Result) Report {
	rs := moon.RS(res.Trades)
	st := moon.CalcStats(rs)
	a, b := moon.SplitHalf(res.Trades)

	gross := 0.0
	for _, t := range res.Trades {
		gross += (t.ExitPx - t.EntryPx) * float64(t.Dir) * t.Lots
	}
	feeOverGross := 0.0
	if gross > 0 {
		feeOverGross = 100 * res.Fees / gross
	}
	cnt := map[string]int{}
	for _, t := range res.Trades {
		cnt[string(t.Reason)]++
	}

	return Report{
		Strategy: o.strategy, Symbol: symbol,
		Start: o.startS, End: o.endS, TF: o.tf, FeeMult: o.feeMult,
		BarCache: o.barFromCache,
		Bars:     res.Bars, Legs: len(res.Trades), Rounds: st.N, Rejected: res.Rejected,
		R:   RStats{N: st.N, Mean: st.MeanR, Median: st.MedianR, Win: st.WinRate, T: st.TStat, Sum: st.SumR},
		Net: moon.NetPerRisk(res.Trades),
		Half: HalfR{
			FirstMean: a.MeanR, FirstN: a.N, SecondMean: b.MeanR, SecondN: b.N,
			SameSign: (a.MeanR >= 0) == (b.MeanR >= 0),
		},
		Equity: EqStats{
			Init: res.InitEquity, End: res.EndEquity,
			ReturnPct: 100 * (res.EndEquity/res.InitEquity - 1), MaxDDPct: res.MaxDD,
		},
		Risk: RiskOut{
			Days: res.Risk.Days, ActiveDays: res.Risk.ActiveDays, WinDaysPct: res.Risk.WinDays,
			AnnualReturn: res.Risk.AnnualReturn, AnnualVol: res.Risk.AnnualVol,
			Sharpe: res.Risk.Sharpe, Sortino: res.Risk.Sortino, Calmar: res.Risk.Calmar,
		},
		Cost: CostOut{
			Fees: res.Fees, FeePctEquity: 100 * res.Fees / res.InitEquity,
			Gross: gross, FeeOverGross: feeOverGross,
		},
		Exits: cnt,
		Fees:  res.Fees,
		Warn:  res.Warnings,
	}
}

// writeReportJSON 把报告写成 JSON 文件。
func writeReportJSON(path string, r Report) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o644)
}

// printReportJSON 把报告打到 stdout（与文本报告互斥）。
func printReportJSON(r Report) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}
