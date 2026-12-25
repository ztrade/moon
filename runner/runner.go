// Package runner 是通用回测执行器：解析命令行、装载策略、跑回测、打印报告。
//
// 放在框架里的理由：这段逻辑（约 370 行）与任何具体策略无关，属于「框架能力」。
// 策略仓库的可执行器因此只需要 5 行：
//
//	import (
//	    "github.com/ztrade/moon/runner"
//	    _ "example.com/mystrat"
//	)
package runner

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sort"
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
	tag                              string
	flatBefore, tf                   int
	feeMult                          float64
	verbose                          bool
	tdURL, tdUser, tdPass            string
	cacheDir                         string
	contract                         string
	specFile                         string
	feeds                            map[string]*moon.TDFeed
	startTs, endTs                   int64
	rollFile, rollDir, rollRule      string
	rollMode                         moon.RollMode
	rollAdjust                       moon.AdjustMode
	rollSchedules                    map[string]*moon.RollSchedule
	// bars 按 (品种:乘数) 缓存，多臂扫描不重复读库。
	// 键必须带乘数：-spec 的合约规则可以覆盖 Mult，不同合约的 bar 价格量纲不同，
	// 只按品种键会拿错量纲的 bar 去撮合。
	bars map[string][]moon.Bar
	// barCache 逐品种记录 bar 是否命中本地缓存（写进报告便于核对数据来源）。
	barCache map[string]bool
}

// defaultCacheDir 默认缓存目录，避免每次回测都从 1800 万条 tick 重合成。
func defaultCacheDir() string {
	h, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(h, "moon")
}

// Main 是回测执行器入口。策略由使用方通过 import 副作用注册。
// resolveTag 决定这一臂的标签。
//
// 多臂扫描时若每个臂都用策略名当 Tag，(Tag, OpenID) 归组会把不同臂的
// 同号仓合并。默认用「策略名 + 全部影响结果的输入」做指纹：
//
//	策略名、策略参数、risk / maxlots / margin-cap / fee-mult、
//	品种、周期、区间
//
// 少任何一项，用它做扫描时各臂的 Tag 就还是一样。输入相同 ⇒ 指纹相同 ⇒
// 结果可复现；输入不同 ⇒ Tag 不同 ⇒ 合并统计不会串。显式 -tag 则覆盖。
func resolveTag(explicit, strategy string, p moon.Params, o *opts, symbol string, spec moon.Spec) string {
	if explicit != "" {
		return explicit
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys) // map 遍历顺序随机，不排序会导致同输入算出不同指纹
	h := fnv.New64a()
	fmt.Fprintf(h, "%s|", strategy)
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%v;", k, p[k])
	}
	// 初始权益决定保证金允许的手数；品种规格决定乘数、费率与保证金率。
	//
	// 必须用 **Effective(contract) 之后**的值：-spec 里的 Rules 会按合约/月份
	// 覆盖乘数、保证金率与三档费率（例如 fu2607 的手续费是默认档的 40 倍）。
	// 直接哈希原始 spec 会把「同一份 spec、不同合约」算出同一个指纹——那正是
	// 费率分化生效的两种回测，结果不同却混在一起。
	eff := spec.Effective(o.contract)
	fmt.Fprintf(h, "|risk=%g|maxlots=%g|margincap=%g|feemult=%g|flat=%d|equity=%g|sym=%s|tf=%d|from=%d|to=%d|contract=%s|spec=%s|mult=%g|margin=%g|feeOpen=%g|feeClose=%g|feeToday=%g|feeByMoney=%v|nightEnd=%d|dayEnd=%d|rules=%d",
		o.risk, o.maxLots, o.marginCap, o.feeMult, o.flatBefore, o.equity,
		symbol, o.tf, o.startTs, o.endTs, o.contract,
		o.specFile, eff.Mult, eff.MarginRate,
		eff.FeeOpen, eff.FeeClose, eff.FeeToday, eff.FeeByMoney,
		eff.NightEnd, eff.DayEnd, len(spec.Rules))
	if rs := o.rollSchedule(symbol); rs != nil {
		fmt.Fprintf(h, "|roll=%s|rollMode=%s|rollAdjust=%s", rs.Hash(), o.rollMode, o.rollAdjust)
	}
	return fmt.Sprintf("%s:%016x", strategy, h.Sum64())
}

// resolvePortfolioTag 组合回测的臂标签：在单品种指纹的基础上再叠所有品种的
// 生效规格。品种列表必须已排序，否则同输入会算出不同指纹。
func resolvePortfolioTag(explicit, strategy string, p moon.Params, o *opts, syms []moon.SymbolConfig) string {
	if explicit != "" {
		return explicit
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := fnv.New64a()
	fmt.Fprintf(h, "%s|", strategy)
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%v;", k, p[k])
	}
	fmt.Fprintf(h, "|risk=%g|maxlots=%g|margincap=%g|feemult=%g|flat=%d|equity=%g|tf=%d|from=%d|to=%d|spec=%s",
		o.risk, o.maxLots, o.marginCap, o.feeMult, o.flatBefore, o.equity,
		o.tf, o.startTs, o.endTs, o.specFile)
	for _, sc := range syms {
		eff := sc.Spec.Effective(sc.Contract)
		fmt.Fprintf(h, "|sym=%s;mult=%g;margin=%g;feeOpen=%g;feeClose=%g;feeToday=%g;feeByMoney=%v;nightEnd=%d;dayEnd=%d;contract=%s",
			sc.Spec.Code, eff.Mult, eff.MarginRate,
			eff.FeeOpen, eff.FeeClose, eff.FeeToday, eff.FeeByMoney,
			eff.NightEnd, eff.DayEnd, sc.Contract)
		if rs := o.rollSchedule(sc.Spec.Code); rs != nil {
			fmt.Fprintf(h, ";roll=%s;rollMode=%s;rollAdjust=%s", rs.Hash(), o.rollMode, o.rollAdjust)
		}
	}
	return fmt.Sprintf("%s:%016x", strategy, h.Sum64())
}

func Main() {
	var (
		symbol      = flag.String("symbol", "", "单品种代码（详细报告）")
		symbolsS    = flag.String("symbols", "", "组合回测（逗号分隔，如 ap,eb,pp；单个品种也走组合路径；共享账户）；与 -symbol 二选一")
		stratN      = flag.String("strategy", "", "策略名（-list 查看）")
		paramS      = flag.String("param", "{}", "策略参数 JSON")
		startS      = flag.String("start", "2023-01-01", "开始日期")
		endS        = flag.String("end", "2026-11-01", "结束日期（不含当日）")
		equity      = flag.Float64("equity", 100000, "初始权益")
		risk        = flag.Float64("risk", 1000, "单笔风险预算（元），用于定手数")
		maxLots     = flag.Float64("maxlots", 0, "手数上限，0=不限")
		marginCap   = flag.Float64("margin-cap", 40, "保证金占用上限（占权益%）")
		tag         = flag.String("tag", "", "标签：多臂合并统计时区分不同臂。空=自动用「策略名+参数指纹」")
		flatBef     = flag.Int("flat-before", 30, "时段结束前多少分钟强制平仓")
		tf          = flag.Int("tf", 30, "合成周期（分钟，1=1m）")
		feeMult     = flag.Float64("fee-mult", 1, "费率倍数（把滑点并进成本）")
		outCSV      = flag.String("out", "", "逐笔 CSV 输出路径")
		jsonOut     = flag.Bool("json", false, "结果以 JSON 打到 stdout（替代文本报告）")
		reportJSON  = flag.String("report-json", "", "结果另存为 JSON 文件（文本报告照常打印）")
		verbose     = flag.Bool("verbose", false, "打印策略日志")
		tdURL       = flag.String("td-url", "ws://127.0.0.1:6041", "TDengine WebSocket 地址（taosWS，tick 模式用）")
		tdUser      = flag.String("td-user", "root", "TDengine 用户名")
		tdPass      = flag.String("td-pass", "taosdata", "TDengine 密码")
		cacheDir    = flag.String("cache", defaultCacheDir(), "合成 bar 的本地缓存目录（空=不缓存）")
		contractS   = flag.String("contract", "", "具体合约（如 fu2607）；给了才启用按合约/月份分化的费率与保证金")
		rollFile    = flag.String("roll-file", "", "单品种换月表 JSON（本地文件；不在回测时联网）")
		rollDir     = flag.String("roll-dir", "", "换月表目录：按 <symbol>.json 读取（组合回测用）")
		rollModeS   = flag.String("roll-mode", "", "换月处理：flat(默认)/transfer/none")
		rollAdjustS = flag.String("roll-adjust", "", "历史连续复权口径：diff(默认)/ratio/none")
		rollRule    = flag.String("roll-rule", "oi_lead_2d", "TDengine 推导换月表的规则：oi_lead_2d / volume_lead_2d 等")
		rollURL     = flag.String("roll-url", "", "ctpmonitor HTTP 地址（如 http://127.0.0.1:8000）；用于 -roll-sync 调用 /rolls")
		rollSource  = flag.String("roll-source", "auto", "roll-sync 数据源：auto(有 roll-url 优先 ctpmonitor，失败回退 TDengine) / ctpmonitor / tdengine")
		rollSync    = flag.Bool("roll-sync", false, "从 ctpmonitor/TDengine 生成/刷新换月表 JSON 后退出")
		specFile    = flag.String("spec", "", "品种参数 JSON（乘数/保证金/手续费），覆盖内置表")
		dumpSpec    = flag.Bool("dump-spec", false, "把当前已注册的品种参数以 JSON 打到 stdout，用于生成配置文件")
		list        = flag.Bool("list", false, "列出已注册策略")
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
	if *symbol != "" && *symbolsS != "" {
		fatalf("-symbol 与 -symbols 只能给一个")
	}
	var symbols []string
	if *symbolsS != "" {
		symbols = parseSymbols(*symbolsS)
		if len(symbols) == 0 {
			fatalf("-symbols 为空")
		}
	} else {
		if *symbol == "" {
			fatalf("必须给 -symbol 或 -symbols")
		}
		symbols = []string{strings.ToLower(strings.TrimSpace(*symbol))}
	}
	if *rollSync {
		if err := runRollSync(symbols, *tdURL, *tdUser, *tdPass, *rollFile, *rollDir, *rollRule, *startS, *endS, *rollURL, *rollSource); err != nil {
			fatalf("%v", err)
		}
		return
	}
	if *stratN == "" {
		fatalf("必须给 -strategy（-list 查看）")
	}

	rollMode := moon.RollNone
	if *rollModeS != "" {
		m, err := moon.ParseRollMode(*rollModeS)
		if err != nil {
			fatalf("%v", err)
		}
		rollMode = m
	} else if *rollFile != "" || *rollDir != "" {
		rollMode = moon.RollFlat
	}
	rollAdjust := moon.AdjustNone
	if *rollAdjustS != "" {
		a, err := moon.ParseAdjustMode(*rollAdjustS)
		if err != nil {
			fatalf("%v", err)
		}
		rollAdjust = a
	} else if *rollFile != "" || *rollDir != "" {
		rollAdjust = moon.AdjustDiff
	}
	o := &opts{strategy: *stratN, paramS: *paramS, startS: *startS, endS: *endS,
		equity: *equity, risk: *risk, maxLots: *maxLots, marginCap: *marginCap, tag: *tag,
		flatBefore: *flatBef, tf: *tf, feeMult: *feeMult,
		verbose: *verbose, bars: map[string][]moon.Bar{}, barCache: map[string]bool{},
		tdURL: *tdURL, tdUser: *tdUser, tdPass: *tdPass,
		cacheDir: *cacheDir, specFile: *specFile, contract: *contractS, feeds: map[string]*moon.TDFeed{},
		rollFile: *rollFile, rollDir: *rollDir, rollRule: *rollRule,
		rollMode: rollMode, rollAdjust: rollAdjust,
		rollSchedules: map[string]*moon.RollSchedule{}}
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

	if err := o.loadRollSchedules(symbols); err != nil {
		fatalf("%v", err)
	}
	if rollMode != moon.RollNone && o.contract != "" {
		fmt.Fprintf(os.Stderr, "注意：启用换月表后忽略 -contract %s（费率按换月表里的真实合约生效）\n", o.contract)
	}
	if len(symbols) > 1 && o.contract != "" && rollMode == moon.RollNone {
		fmt.Fprintf(os.Stderr, "注意：-contract %s 会作用到组合里所有品种，只有代码匹配的规则会命中\n", o.contract)
	}

	// -symbols 是组合入口，即使只给一个品种也走 RunPortfolio；
	// 报告的“组合字段”按这个模式输出，不能按品种数判断。
	portfolioMode := *symbolsS != ""
	var res *moon.Result
	if portfolioMode {
		res, err = o.runPortfolio(symbols)
	} else {
		res, err = o.runOne(symbols[0])
	}
	if err != nil {
		fatalf("%v", err)
	}

	rep := buildReport(o, symbols, portfolioMode, res)
	if *jsonOut {
		if err := printReportJSON(rep); err != nil {
			fatalf("输出 JSON 失败：%v", err)
		}
	} else {
		if portfolioMode {
			reportPortfolio(o, symbols, res)
		} else {
			report(o, symbols[0], res)
		}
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
		fmt.Fprintf(os.Stderr, "逐笔已写入 %s（%d 条腿）\n", *outCSV, len(res.Trades))
	}
}

// parseSymbols 解析 -symbols：小写、去空、去重、排序。
// 排序是为了让事件同秒的先后与 OnBar 回调顺序可复现。
func parseSymbols(s string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range strings.Split(s, ",") {
		x = strings.ToLower(strings.TrimSpace(x))
		if x == "" || seen[x] {
			continue
		}
		seen[x] = true
		out = append(out, x)
	}
	sort.Strings(out)
	return out
}

// rollSchedule 返回该品种启用的换月表；roll-mode=none 时视为未启用。
func (o *opts) rollSchedule(symbol string) *moon.RollSchedule {
	if o.rollMode == moon.RollNone || o.rollSchedules == nil {
		return nil
	}
	return o.rollSchedules[strings.ToLower(strings.TrimSpace(symbol))]
}

// feedFor 按品种返回并缓存 TDengine tick 源，供「tick 合成 bar」与「tick 撮合」共用同一个实例。
// 换月模式下传原始 spec（含 Rules），每个真实合约的乘数由 spec.Effective(contract) 解析；
// 普通模式仍按 Effective(contract) 折叠后的乘数。
func (o *opts) feedFor(symbol string, baseSpec moon.Spec) (*moon.TDFeed, error) {
	symbol = strings.ToLower(strings.TrimSpace(symbol))
	sched := o.rollSchedule(symbol)
	spec := baseSpec
	if sched == nil {
		spec = baseSpec.Effective(o.contract)
	}
	key := fmt.Sprintf("%s:%g", symbol, spec.Mult)
	if sched != nil {
		key += ":" + sched.ID()
	}
	if f, ok := o.feeds[key]; ok {
		return f, nil
	}
	var (
		f   *moon.TDFeed
		err error
	)
	if sched != nil {
		base := baseSpec
		f, err = moon.NewTDFeedWithRoll(o.tdURL, o.tdUser, o.tdPass, symbol, base.Mult, sched,
			func(contract string) float64 { return base.Effective(contract).Mult })
	} else {
		f, err = moon.NewTDFeed(o.tdURL, o.tdUser, o.tdPass, symbol, spec.Mult)
	}
	if err != nil {
		return nil, err
	}
	o.feeds[key] = f
	return f, nil
}

// barsFor 取（或合成）一个品种的 bar。bar 按 (品种:乘数[:换月表ID]) 缓存。
// 换月模式下 bar 带 Contract 字段，且缓存文件名带换月表 hash，换表自动失效。
func (o *opts) barsFor(symbol string, baseSpec moon.Spec) ([]moon.Bar, error) {
	symbol = strings.ToLower(strings.TrimSpace(symbol))
	sched := o.rollSchedule(symbol)
	eff := baseSpec
	if sched == nil {
		eff = baseSpec.Effective(o.contract)
	}
	barsKey := fmt.Sprintf("%s:%g", symbol, eff.Mult)
	if sched != nil {
		barsKey += ":" + sched.ID()
	}
	if bars, ok := o.bars[barsKey]; ok {
		return bars, nil
	}
	fd, err := o.feedFor(symbol, baseSpec)
	if err != nil {
		return nil, fmt.Errorf("%s: tick 源不可用：%w", symbol, err)
	}
	raw, fromCache, err := fd.BarsCached(o.cacheDir, symbol, o.startTs, o.endTs, int64(o.tf)*60)
	fd.Reset()
	if err != nil {
		return nil, fmt.Errorf("%s: tick 合成 bar 失败：%w", symbol, err)
	}
	o.barCache[symbol] = fromCache
	if len(raw) == 0 {
		return nil, fmt.Errorf("%s: 区间内 tick 合成不出 bar", symbol)
	}
	o.bars[barsKey] = raw
	return raw, nil
}

// newStrategy 解析参数、补齐默认值并初始化一份策略实例。
func (o *opts) newStrategy() (moon.Strategy, moon.Params, error) {
	strat, err := moon.New(o.strategy)
	if err != nil {
		return nil, nil, err
	}
	var params moon.Params
	if err := json.Unmarshal([]byte(o.paramS), &params); err != nil {
		return nil, nil, fmt.Errorf("param JSON 解析失败：%w", err)
	}
	params = moon.FillDefaults(strat, params)
	if err := strat.Init(params); err != nil {
		return nil, nil, fmt.Errorf("策略 Init 失败：%w", err)
	}
	return strat, params, nil
}

// runOne 跑一个品种。bar 按品种缓存，多臂扫描时不必重复读库。
func (o *opts) runOne(symbol string) (*moon.Result, error) {
	spec, ok := moon.LookupSpec(symbol)
	if !ok {
		return nil, fmt.Errorf("未知品种 %q（内置：%v）", symbol, moon.BuiltinCodes())
	}
	strat, params, err := o.newStrategy()
	if err != nil {
		return nil, err
	}
	sched := o.rollSchedule(symbol)
	eff := spec.Effective(o.contract)
	bars, err := o.barsFor(symbol, spec)
	if err != nil {
		return nil, err
	}
	feed, err := o.feedFor(symbol, spec)
	if err != nil {
		return nil, fmt.Errorf("tick 源不可用：%w", err)
	}
	cfgSpec, cfgContract := eff, o.contract
	if sched != nil {
		cfgSpec, cfgContract = spec, ""
	}
	cfg := moon.Config{
		Spec: cfgSpec, Bars: bars, Feed: feed, InitEquity: o.equity,
		RiskMoney: o.risk, MaxLots: o.maxLots, MarginCapPct: o.marginCap,
		FeeMult: o.feeMult, FlatBefore: o.flatBefore,
		TargetFrac: params.F("tpFrac"),
		Verbose:    o.verbose, Tag: resolveTag(o.tag, o.strategy, params, o, symbol, spec),
		Contract:     cfgContract,
		RollSchedule: sched, RollMode: o.rollMode, AdjustMode: o.rollAdjust,
		// 区间起止：首根 bar 之前与末根 bar 窗口之后的行情也进入引擎，
		// 结束强平按区间内最后一笔行情价成交，而不是较早的末根收盘。
		From: o.startTs, To: o.endTs,
	}
	if cfg.TargetFrac <= 0 {
		cfg.TargetFrac = 1
	}
	cfg.BarSeconds = int64(o.tf) * 60
	res, err := moon.Run(strat, cfg)
	if err != nil {
		return nil, fmt.Errorf("回测失败：%w", err)
	}
	return res, nil
}

// 组合回测里每个品种一份 TDFeed，日缓存窗口会按品种数叠加内存。
// 撮合按时间单调推进，2 天预取 + 2 天保留足够覆盖跨午夜的 bar 与短假日，
// 不需要单品种默认的 8 + 16 天。
const (
	portfolioPrefetchDays = 2
	portfolioKeepDays     = 2
)

// runPortfolio 跑一次多品种组合回测：一个账户共享资金/保证金。
func (o *opts) runPortfolio(symbols []string) (*moon.Result, error) {
	strat, params, err := o.newStrategy()
	if err != nil {
		return nil, err
	}
	syms := make([]moon.SymbolConfig, 0, len(symbols))
	for _, symbol := range symbols {
		spec, ok := moon.LookupSpec(symbol)
		if !ok {
			return nil, fmt.Errorf("未知品种 %q（内置：%v）", symbol, moon.BuiltinCodes())
		}
		eff := spec.Effective(o.contract)
		sched := o.rollSchedule(symbol)
		feed, err := o.feedFor(symbol, spec)
		if err != nil {
			return nil, fmt.Errorf("%s: tick 源不可用：%w", symbol, err)
		}
		feed.SetCacheWindow(portfolioPrefetchDays, portfolioKeepDays)
		bars, err := o.barsFor(symbol, spec)
		if err != nil {
			return nil, err
		}
		if sched != nil {
			syms = append(syms, moon.SymbolConfig{
				Spec: spec, Bars: bars, Feed: feed,
				RollSchedule: sched, RollMode: o.rollMode, AdjustMode: o.rollAdjust,
			})
		} else {
			syms = append(syms, moon.SymbolConfig{Spec: eff, Bars: bars, Feed: feed, Contract: o.contract})
		}
	}
	// 品种已在 parseSymbols 排序；RunPortfolio 也会再排一次。
	cfg := moon.PortfolioConfig{
		Symbols: syms, InitEquity: o.equity,
		RiskMoney: o.risk, MaxLots: o.maxLots, MarginCapPct: o.marginCap,
		FeeMult: o.feeMult, FlatBefore: o.flatBefore,
		TargetFrac: params.F("tpFrac"),
		BarSeconds: int64(o.tf) * 60,
		Verbose:    o.verbose,
		Tag:        resolvePortfolioTag(o.tag, o.strategy, params, o, syms),
		From:       o.startTs, To: o.endTs,
	}
	if cfg.TargetFrac <= 0 {
		cfg.TargetFrac = 1
	}
	res, err := moon.RunPortfolio(strat, cfg)
	if err != nil {
		return nil, fmt.Errorf("回测失败：%w", err)
	}
	return res, nil
}

// cacheStatus 汇总本次回测的 bar 数据来源。
func cacheStatus(o *opts, symbols []string) (string, map[string]bool) {
	bySym := make(map[string]bool, len(symbols))
	all := len(symbols) > 0
	for _, s := range symbols {
		hit := o.barCache[s]
		bySym[s] = hit
		all = all && hit
	}
	if all {
		return "本地缓存命中", bySym
	}
	return "tick 现合成", bySym
}

func report(o *opts, symbol string, res *moon.Result) {
	fmt.Printf("== %s / %s  %s → %s  tf=%dm  fee×%.2f  成交=次根首笔tick盘口 ==\n",
		o.strategy, symbol, o.startS, o.endS, o.tf, o.feeMult)
	barSrc, _ := cacheStatus(o, []string{symbol})
	fmt.Printf("bar 数据   %s（缓存目录：%s）\n", barSrc, o.cacheDir)
	printRollSummary(o, []string{symbol}, res)
	fmt.Printf("bars=%d  腿=%d  回合=%d  被拒开仓=%d\n",
		res.Bars, len(res.Trades), len(moon.RS(res.Trades)), res.Rejected)
	printResultStats(res)
}

// reportPortfolio 组合回测的文本报告：总账户 + 分品种拆解。
func reportPortfolio(o *opts, symbols []string, res *moon.Result) {
	fmt.Printf("== %s / %s（组合，共享账户）  %s → %s  tf=%dm  fee×%.2f  成交=次根首笔tick盘口 ==\n",
		o.strategy, strings.Join(symbols, ","), o.startS, o.endS, o.tf, o.feeMult)
	barSrc, bySym := cacheStatus(o, symbols)
	fmt.Printf("bar 数据   %s（缓存目录：%s）\n", barSrc, o.cacheDir)
	printRollSummary(o, symbols, res)
	for _, s := range symbols {
		src := "tick 现合成"
		if bySym[s] {
			src = "缓存命中"
		}
		fmt.Printf("           %s: %s\n", s, src)
	}
	fmt.Printf("bars=%d（各品种合计）  腿=%d  回合=%d  被拒开仓=%d\n",
		res.Bars, len(res.Trades), len(moon.RS(res.Trades)), res.Rejected)
	printResultStats(res)

	outs := buildSymbolOuts(res.Trades, symbols)
	if len(outs) > 0 {
		fmt.Println("\n分品种")
		for _, x := range outs {
			fmt.Printf("  %-6s n=%-4d 均值=%+.4f 胜率=%5.1f%% 净/风险=%+.4f 毛利=%+.2f 手续费=%.2f\n",
				x.Symbol, x.R.N, x.R.Mean, x.R.Win, x.Net, x.Gross, x.Fees)
		}
	}
}

// printRollSummary 打印换月表来源与触发的换月记录（未启用换月时静默）。
func printRollSummary(o *opts, symbols []string, res *moon.Result) {
	if o.rollMode == moon.RollNone || len(o.rollSchedules) == 0 {
		return
	}
	fmt.Printf("换月       模式=%s 复权=%s\n", o.rollMode, o.rollAdjust)
	for _, sym := range symbols {
		if rs := o.rollSchedules[sym]; rs != nil {
			fmt.Printf("           %s: schedule=%s 覆盖=[%s,%s) 轮数=%d 初始=%s\n",
				sym, rs.ID(), rs.Coverage.From, rs.Coverage.To, len(rs.Rolls), rs.Initial)
		}
	}
	if len(res.Rolls) > 0 {
		fmt.Printf("换月执行   %d 次：\n", len(res.Rolls))
		for _, r := range res.Rolls {
			fmt.Printf("           %s %s→%s @%d(%s) 旧价=%.4f 新价=%.4f 手数=%.0f 成本=%.2f\n",
				r.Symbol, r.Old, r.New, r.Ts, time.Unix(r.Ts, 0).In(cst).Format("2006-01-02 15:04"),
				r.OldPx, r.NewPx, r.Lots, r.Fees)
		}
	}
}

// printResultStats 打印账户层面的统计（文本报告共用）。
func printResultStats(res *moon.Result) {
	st := moon.CalcStats(moon.RS(res.Trades))
	fmt.Printf("\n单笔总R   n=%d  均值=%+.4f  中位=%+.4f  胜率=%.1f%%  t=%+.2f  合计=%+.1f\n",
		st.N, st.MeanR, st.MedianR, st.WinRate, st.TStat, st.SumR)
	fmt.Printf("扣费后    净利/总风险额 = %+.4f  ← 与权益同号，可直接对照毛R\n",
		moon.NetPerRisk(res.Trades))
	a, b := moon.SplitHalf(res.Trades)
	fmt.Printf("前后半    前半=%+.4f（n=%d）  后半=%+.4f（n=%d）  同号=%v\n",
		a.MeanR, a.N, b.MeanR, b.N, (a.MeanR >= 0) == (b.MeanR >= 0))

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
	for _, r := range []moon.ExitReason{moon.ExitStop, moon.ExitTarget, moon.ExitFlat, moon.ExitSignal, moon.ExitRoll, moon.ExitEnd} {
		if cnt[r] > 0 {
			fmt.Printf("%s=%d ", r, cnt[r])
		}
	}
	fmt.Println()

	if len(res.Warnings) > 0 {
		fmt.Printf("警告 %d 条，首条：%s\n", len(res.Warnings), res.Warnings[0])
	}
}

func writeCSV(path string, trades []moon.Trade) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	// openId 必须导出：一笔开仓可能对应多条平仓腿（半仓止盈 + 止损），
	// 下游要按 (tag, openId) 合并回同一个回合；也只有它能区分
	// 「同一秒、同方向的独立开仓」——那种情况下 entryTs 和 dir 完全一样。
	hdr := []string{"tag", "openId", "symbol", "seq", "dir", "entryTs", "exitTs", "entryPx", "exitPx", "lots", "stopPx", "risk", "r", "fees", "reason", "contract", "exitContract"}
	if err := w.Write(hdr); err != nil {
		return err
	}
	for _, t := range trades {
		rec := []string{
			t.Tag, fmt.Sprint(t.OpenID), t.Symbol, fmt.Sprint(t.Seq), fmt.Sprint(int(t.Dir)),
			fmt.Sprint(t.EntryTs), fmt.Sprint(t.ExitTs),
			fmt.Sprintf("%.4f", t.EntryPx), fmt.Sprintf("%.4f", t.ExitPx),
			fmt.Sprintf("%.4f", t.Lots), fmt.Sprintf("%.4f", t.StopPx),
			fmt.Sprintf("%.4f", t.Risk), fmt.Sprintf("%.4f", t.R), fmt.Sprintf("%.2f", t.Fees), string(t.Reason),
			t.Contract, t.ExitContract,
		}
		if err := w.Write(rec); err != nil {
			return err
		}
	}
	// 必须先 Flush 再查 Error：defer 的 Flush 在 return 之后才跑，
	// 缓冲区刷盘失败的错误就再也传不出来了，调用方会以为写成功了。
	w.Flush()
	return w.Error()
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "bt: "+format+"\n", args...)
	os.Exit(1)
}
