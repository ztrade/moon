// Package runner 是通用回测执行器：解析命令行、装载策略、跑回测、打印报告。
//
// 放在框架里的理由：这段逻辑（约 370 行）与任何具体策略无关，属于「框架能力」。
// 策略仓库的可执行器因此只需要 5 行：
//
//	import (
//	    "github.com/ztrade/moon/runner"
//	    _ "github.com/ztrade/futstrat"
//	)
//	func main() { runner.Main() }
//
// 依赖方向因此是单向的：cmd → 策略 → 框架，框架永不 import 策略。
//
// 单品种（详细报告）：
//
//	bt -strategy chan30_v16 -symbol eb -start 2023-01-01 -end 2026-11-01
//
// 列出已注册策略：
//
//	bt -list
package runner

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ztrade/moon"
)

var cst = time.FixedZone("CST", 8*3600)

func parseDay(s string) (int64, error) {
	t, err := time.ParseInLocation("2006-01-02", s, cst)
	if err != nil {
		return 0, err
	}
	return t.Unix(), nil
}

// opts 是全部回测参数，单品种与多品种共用。
type opts struct {
	strategy, paramS, startS, endS   string
	equity, risk, maxLots, marginCap float64
	flatBefore, tf                   int
	feeMult                          float64
	verbose                          bool
	tdURL, tdUser, tdPass            string
	cacheDir                         string
	contract                         string
	specFile                         string
	feeds                            map[string]*moon.TDFeed
	startTs, endTs                   int64
	bars                             map[string][]moon.Bar // 按品种缓存，多臂扫描不重复读库
}

// defaultCacheDir 默认缓存目录，避免每次回测都从 1800 万条 tick 重合成。
func defaultCacheDir() string {
	h, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(h, "futcore")
}

// Main 是回测执行器入口。策略由使用方通过 import 副作用注册。
func Main() {
	var (
		symbol     = flag.String("symbol", "", "单品种代码（详细报告）")
		stratN     = flag.String("strategy", "", "策略名（-list 查看）")
		paramS     = flag.String("param", "{}", "策略参数 JSON")
		startS     = flag.String("start", "2023-01-01", "开始日期")
		endS       = flag.String("end", "2026-11-01", "结束日期（不含当日）")
		equity     = flag.Float64("equity", 100000, "初始权益")
		risk       = flag.Float64("risk", 1000, "单笔风险预算（元），用于定手数")
		maxLots    = flag.Float64("maxlots", 0, "手数上限，0=不限")
		marginCap  = flag.Float64("margin-cap", 40, "保证金占用上限（占权益%）")
		flatBef    = flag.Int("flat-before", 30, "时段结束前多少分钟强制平仓")
		tf         = flag.Int("tf", 30, "合成周期（根 1m）")
		feeMult    = flag.Float64("fee-mult", 1, "费率倍数（把滑点并进成本）")
		outCSV     = flag.String("out", "", "逐笔 CSV 输出路径")
		jsonOut    = flag.Bool("json", false, "结果以 JSON 打到 stdout（替代文本报告）")
		reportJSON = flag.String("report-json", "", "结果另存为 JSON 文件（文本报告照常打印）")
		verbose    = flag.Bool("verbose", false, "打印策略日志")
		tdURL      = flag.String("td-url", "http://127.0.0.1:6041/rest/sql", "TDengine REST 地址（tick 模式用）")
		tdUser     = flag.String("td-user", "root", "TDengine 用户名")
		tdPass     = flag.String("td-pass", "taosdata", "TDengine 密码")
		cacheDir   = flag.String("cache", defaultCacheDir(), "合成 bar 的本地缓存目录（空=不缓存）")
		contractS  = flag.String("contract", "", "具体合约（如 fu2607）；给了才启用按合约/月份分化的费率与保证金")
		specFile   = flag.String("spec", "", "品种参数 JSON（乘数/保证金/手续费），覆盖内置表")
		dumpSpec   = flag.Bool("dump-spec", false, "把当前已注册的品种参数以 JSON 打到 stdout，用于生成配置文件")
		list       = flag.Bool("list", false, "列出已注册策略")
	)
	flag.Parse()

	if *list {
		fmt.Println("已注册策略：", moon.Names())
		return
	}
	if *dumpSpec {
		b, err := json.MarshalIndent(moon.DumpSpecs(), "", "  ")
		if err != nil {
			fatalf("导出品种参数失败：%v", err)
		}
		fmt.Println(string(b))
		return
	}
	if *stratN == "" {
		fatalf("必须给 -strategy（-list 查看）")
	}
	if *symbol == "" {
		fatalf("必须给 -symbol")
	}

	o := &opts{strategy: *stratN, paramS: *paramS, startS: *startS, endS: *endS,
		equity: *equity, risk: *risk, maxLots: *maxLots, marginCap: *marginCap,
		flatBefore: *flatBef, tf: *tf, feeMult: *feeMult,
		verbose: *verbose, bars: map[string][]moon.Bar{},
		tdURL: *tdURL, tdUser: *tdUser, tdPass: *tdPass,
		cacheDir: *cacheDir, specFile: *specFile, contract: *contractS, feeds: map[string]*moon.TDFeed{}}
	if o.specFile != "" {
		codes, err := moon.LoadSpecFile(o.specFile)
		if err != nil {
			fatalf("加载品种参数失败：%v", err)
		}
		// 走 stderr：stdout 要留给 -json 的机器可读输出
		fmt.Fprintf(os.Stderr, "品种参数：%s 载入 %d 个（%v）\n", o.specFile, len(codes), codes)
	}
	var err error
	if o.startTs, err = parseDay(*startS); err != nil {
		fatalf("start: %v", err)
	}
	if o.endTs, err = parseDay(*endS); err != nil {
		fatalf("end: %v", err)
	}

	res, cfg, err := o.runOne(*symbol)
	if err != nil {
		fatalf("%v", err)
	}
	rep := buildReport(o, *symbol, res)
	if *jsonOut {
		if err := printReportJSON(rep); err != nil {
			fatalf("输出 JSON 失败：%v", err)
		}
	} else {
		report(o, *symbol, cfg, res)
	}
	if *reportJSON != "" {
		if err := writeReportJSON(*reportJSON, rep); err != nil {
			fatalf("写 JSON 报告失败：%v", err)
		}
		if !*jsonOut {
			fmt.Printf("\nJSON 报告已写入 %s\n", *reportJSON)
		}
	}
	if *outCSV != "" {
		if err := writeCSV(*outCSV, res.Trades); err != nil {
			fatalf("写 CSV 失败：%v", err)
		}
		fmt.Printf("\n逐笔已写入 %s（%d 条腿）\n", *outCSV, len(res.Trades))
	}
}

// feed 按品种返回并缓存 TDengine tick 源，供「tick 合成 bar」与「tick 撮合」共用同一个实例。
func (o *opts) feed(symbol string, spec moon.Spec) (*moon.TDFeed, error) {
	if f, ok := o.feeds[symbol]; ok {
		return f, nil
	}
	f, err := moon.NewTDFeed(o.tdURL, o.tdUser, o.tdPass, strings.ToLower(symbol), spec.Mult)
	if err != nil {
		return nil, err
	}
	o.feeds[symbol] = f
	return f, nil
}

// runOne 跑一个品种。bar 按品种缓存，多臂扫描时不必重复读库。
func (o *opts) runOne(symbol string) (*moon.Result, moon.Config, error) {
	var cfg moon.Config
	spec, ok := moon.LookupSpec(symbol)
	if !ok {
		return nil, cfg, fmt.Errorf("未知品种 %q（内置：%v）", symbol, moon.BuiltinCodes())
	}
	strat, err := moon.New(o.strategy)
	if err != nil {
		return nil, cfg, err
	}
	var params moon.Params
	if err := json.Unmarshal([]byte(o.paramS), &params); err != nil {
		return nil, cfg, fmt.Errorf("param JSON 解析失败：%w", err)
	}
	params = moon.FillDefaults(strat, params)
	if err := strat.Init(params); err != nil {
		return nil, cfg, fmt.Errorf("策略 Init 失败：%w", err)
	}

	// 唯一数据来源：TDengine 里 ctpmonitor 采集的 tick，现合成 bar。
	// bar 一律由 tick 现合成，与撮合共用同一批原始数据。
	bars, ok := o.bars[symbol]
	if !ok {
		fd, err := o.feed(symbol, spec)
		if err != nil {
			return nil, cfg, fmt.Errorf("tick 源不可用：%w", err)
		}
		raw, fromCache, err := fd.BarsCached(o.cacheDir, symbol, o.startTs, o.endTs, int64(o.tf)*60)
		if err != nil {
			return nil, cfg, fmt.Errorf("tick 合成 bar 失败：%w", err)
		}
		_ = fromCache
		if len(raw) == 0 {
			return nil, cfg, fmt.Errorf("区间内 tick 合成不出 bar")
		}
		bars = raw
		o.bars[symbol] = bars
	}

	cfg = moon.Config{
		Spec: spec, Bars: bars, InitEquity: o.equity,
		RiskMoney: o.risk, MaxLots: o.maxLots, MarginCapPct: o.marginCap,
		FeeMult: o.feeMult, FlatBefore: o.flatBefore,
		TargetFrac: params.F("tpFrac"),
		Verbose:    o.verbose, Tag: o.strategy, Contract: o.contract,
	}
	if cfg.TargetFrac <= 0 {
		cfg.TargetFrac = 1
	}
	// 成交一律由 tick 判定：把同一个 tick 源挂给引擎，入场用首笔盘口、
	// 出场逐 tick 判穿价。没有 tick 的时段由引擎回落到 bar 级兜底。
	feed, err := o.feed(symbol, spec)
	if err != nil {
		return nil, cfg, fmt.Errorf("tick 源不可用：%w", err)
	}
	cfg.Feed = feed
	cfg.BarSeconds = int64(o.tf) * 60
	res, err := moon.Run(strat, cfg)
	if err != nil {
		return nil, cfg, fmt.Errorf("回测失败：%w", err)
	}
	return res, cfg, nil
}

func report(o *opts, symbol string, cfg moon.Config, res *moon.Result) {
	fmt.Printf("== %s / %s  %s → %s  tf=%dm  fee×%.2f  成交=次根首笔tick盘口 ==\n",
		o.strategy, symbol, o.startS, o.endS, o.tf, o.feeMult)
	fmt.Printf("bars=%d  腿=%d  回合=%d  被拒开仓=%d\n",
		res.Bars, len(res.Trades), len(moon.RS(res.Trades)), res.Rejected)

	st := moon.CalcStats(moon.RS(res.Trades))
	fmt.Printf("\n单笔总R   n=%d  均值=%+.4f  中位=%+.4f  胜率=%.1f%%  t=%+.2f  合计=%+.1f\n",
		st.N, st.MeanR, st.MedianR, st.WinRate, st.TStat, st.SumR)
	fmt.Printf("扣费后    净利/总风险额 = %+.4f  ← 与权益同号，可直接对照毛R\n",
		moon.NetPerRisk(res.Trades))
	a, b := moon.SplitHalf(res.Trades)
	fmt.Printf("前后半    前半=%+.4f（n=%d）  后半=%+.4f（n=%d）  同号=%v\n",
		a.MeanR, a.N, b.MeanR, b.N, (a.MeanR >= 0) == (b.MeanR >= 0))

	// 毛利 = 逐笔价差盈亏之和（不含费用），用于看成本吃掉多少
	gross := 0.0
	for _, t := range res.Trades {
		gross += (t.ExitPx - t.EntryPx) * float64(t.Dir) * t.Lots
	}
	fmt.Printf("\n权益      %.2f → %.2f  （%+.2f%%，%.1f 元）\n",
		res.InitEquity, res.EndEquity, 100*(res.EndEquity/res.InitEquity-1), res.EndEquity-res.InitEquity)
	fmt.Printf("最大回撤   %.2f%%\n", res.MaxDD)
	rs := res.Risk
	fmt.Printf("风险指标   年化=%+.1f%%  波动=%.1f%%  夏普=%+.2f  索提诺=%+.2f  Calmar=%+.2f\n",
		rs.AnnualReturn, rs.AnnualVol, rs.Sharpe, rs.Sortino, rs.Calmar)
	fmt.Printf("           交易日 %d 天（其中活跃 %d 天，盈利占比 %.1f%%）；夏普按全部交易日算，含无交易的零收益日\n",
		rs.Days, rs.ActiveDays, rs.WinDays)
	if gross > 0 {
		fmt.Printf("成本       手续费 %.2f 元 = 毛利的 %.1f%%（毛利 %.2f 元）\n",
			res.Fees, 100*res.Fees/gross, gross)
	} else {
		fmt.Printf("成本       手续费 %.2f 元（毛利为负 %.2f 元，无从谈占比）\n", res.Fees, gross)
	}

	cnt := map[moon.ExitReason]int{}
	for _, t := range res.Trades {
		cnt[t.Reason]++
	}
	fmt.Printf("出场原因  ")
	for _, r := range []moon.ExitReason{moon.ExitStop, moon.ExitTarget, moon.ExitFlat, moon.ExitSignal, moon.ExitEnd} {
		if cnt[r] > 0 {
			fmt.Printf("%s=%d ", r, cnt[r])
		}
	}
	fmt.Println()

	if len(res.Warnings) > 0 {
		fmt.Printf("警告 %d 条，首条：%s\n", len(res.Warnings), res.Warnings[0])
	}
	_ = cfg
}

func writeCSV(path string, trades []moon.Trade) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	defer w.Flush()
	hdr := []string{"tag", "symbol", "seq", "dir", "entryTs", "exitTs", "entryPx", "exitPx", "lots", "stopPx", "risk", "r", "fees", "reason"}
	if err := w.Write(hdr); err != nil {
		return err
	}
	for _, t := range trades {
		rec := []string{
			t.Tag, t.Symbol, fmt.Sprint(t.Seq), fmt.Sprint(int(t.Dir)),
			fmt.Sprint(t.EntryTs), fmt.Sprint(t.ExitTs),
			fmt.Sprintf("%.4f", t.EntryPx), fmt.Sprintf("%.4f", t.ExitPx),
			fmt.Sprintf("%.4f", t.Lots), fmt.Sprintf("%.4f", t.StopPx),
			fmt.Sprintf("%.4f", t.Risk), fmt.Sprintf("%.4f", t.R), fmt.Sprintf("%.2f", t.Fees), string(t.Reason),
		}
		if err := w.Write(rec); err != nil {
			return err
		}
	}
	return w.Error()
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "bt: "+format+"\n", args...)
	os.Exit(1)
}
