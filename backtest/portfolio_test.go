package backtest

import (
	"math"
	"strings"
	"testing"
)

// pfSpec 测试用品种：费率固定 1 元/手，保证金率可调。
func pfSpec(code string, marginRate float64) Spec {
	return Spec{Code: code, Exchange: "TEST", Mult: 1, MarginRate: marginRate,
		FeeOpen: 1, FeeClose: 1, FeeToday: 1}
}

func pfSym(code string, marginRate float64, bars []Bar) SymbolConfig {
	return SymbolConfig{Spec: pfSpec(code, marginRate), Bars: bars, Feed: autoFeed(bars)}
}

func pfCfg(syms ...SymbolConfig) PortfolioConfig {
	return PortfolioConfig{
		Symbols: syms, InitEquity: 100000,
		RiskMoney: 1000, MarginCapPct: 90, FeeMult: 1, TargetFrac: 1,
		BarSeconds: 60,
	}
}

// 组合账户共享保证金：先成交的品种吃掉额度，后成交的品种被拒。
func TestPortfolioSharedMarginAcrossSymbols(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		h := c.History(5)
		if len(h) != 1 {
			return
		}
		switch c.Symbol() {
		case "aa", "bb":
			_, _ = c.Enter(1, 90, 0)
		}
	}}
	cfg := pfCfg(
		pfSym("aa", 100, bars), // 每手保证金 = 100 × 100% = 100
		pfSym("bb", 100, bars),
	)
	cfg.InitEquity = 10000
	cfg.RiskMoney = 1e9 // 只让保证金上限约束
	cfg.MarginCapPct = 40
	res, err := RunPortfolio(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rejected != 1 {
		t.Fatalf("第二个品种应因共享保证金不足被拒，Rejected=%d", res.Rejected)
	}
	if len(res.Trades) != 1 {
		t.Fatalf("只有先成交的品种应持仓，得 %d 条腿：%+v", len(res.Trades), res.Trades)
	}
	tr := res.Trades[0]
	if tr.Symbol != "aa" {
		t.Fatalf("先成交的应是 aa（同秒按代码序），得 %s", tr.Symbol)
	}
	// 权益 10000 × 40% = 4000；每手保证金 100 → 40 手，占总保证金上限。
	if tr.Lots != 40 {
		t.Errorf("共享保证金下 aa 应开 40 手，得 %v", tr.Lots)
	}
	if tr.Reason != ExitEnd {
		t.Errorf("结束强平，得 %s", tr.Reason)
	}
}

// 同一时刻先收所有 bar、再统一回调 OnBar：OnBar 里必须看得到其它品种
// 刚在同一时刻收盘的 bar。
func TestPortfolioBarCloseSynchronized(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{101, 102, 100, 101, 1},
		{102, 103, 101, 102, 1},
	})
	checked := 0
	s := &testStrat{fn: func(i int, c Context) {
		if c.Symbol() != "aa" {
			return
		}
		h := c.History(5)
		if len(h) != 2 {
			return
		}
		hb := c.HistoryOf("bb", 5)
		if len(hb) != 2 {
			t.Fatalf("同一时刻收盘的 bb 应已可被看到：HistoryOf(bb)=%d 根", len(hb))
		}
		if hb[1].Start != h[1].Start {
			t.Errorf("bb 最近收盘 bar 起点 %d，aa 为 %d", hb[1].Start, h[1].Start)
		}
		checked++
	}}
	cfg := pfCfg(pfSym("aa", 14, bars), pfSym("bb", 14, bars))
	if _, err := RunPortfolio(s, cfg); err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("测试点未执行到")
	}
}

// OnTick 的 as-of：当前品种正在形成的 bar 与其它品种尚未收盘的 bar 都不可见。
func TestPortfolioHistoryOfAsOf(t *testing.T) {
	b0 := ts("2026-12-09 10:00")
	bars := []Bar{
		{Start: b0, Open: 100, High: 100, Low: 100, Close: 100},
		{Start: b0 + 60, Open: 100, High: 100, Low: 100, Close: 100},
		{Start: b0 + 120, Open: 100, High: 100, Low: 100, Close: 100},
	}
	aaBars := bars
	bbBars := bars
	aaFeed := &mockFeed{all: []Tick{
		{Ts: float64(b0), Last: 100, Bids: lv(100, 50), Asks: lv(100, 50)},
		{Ts: float64(b0 + 90), Last: 100, Bids: lv(100, 50), Asks: lv(100, 50)},
	}}
	bbFeed := &mockFeed{all: []Tick{
		{Ts: float64(b0 + 30), Last: 100, Bids: lv(100, 50), Asks: lv(100, 50)},
		{Ts: float64(b0 + 70), Last: 100, Bids: lv(100, 50), Asks: lv(100, 50)},
	}}
	checked := 0
	s := &testStrat{fn: func(i int, c Context) {}, onTick: func(c Context) {
		if c.Symbol() != "aa" {
			return
		}
		tk := c.Tick()
		if int64(tk.Ts) != b0+90 {
			return
		}
		ha := c.HistoryOf("aa", 5)
		if len(ha) != 1 || ha[0].Start != b0 {
			t.Errorf("OnTick 里当前品种应只看到已收盘的 bar0，得 %+v", ha)
		}
		hb := c.HistoryOf("bb", 5)
		if len(hb) != 1 || hb[0].Start != b0 {
			t.Errorf("bb 的 bar1 尚未收盘，不应可见，得 %+v", hb)
		}
		if c.Now() != b0+60 {
			t.Errorf("Now 应为当前 bar 起点 %d，得 %d", b0+60, c.Now())
		}
		checked++
	}}
	symA := SymbolConfig{Spec: pfSpec("aa", 14), Bars: aaBars, Feed: aaFeed}
	symB := SymbolConfig{Spec: pfSpec("bb", 14), Bars: bbBars, Feed: bbFeed}
	if _, err := RunPortfolio(s, pfCfg(symA, symB)); err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("OnTick 测试点未执行到")
	}
}

// 结束强平覆盖所有品种，Trade.Symbol 与账户盈亏可对账。
func TestPortfolioEndCloseAllSymbols(t *testing.T) {
	aaBars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
	})
	bbBars := mkBars([][5]float64{
		{200, 201, 199, 200, 1},
		{200, 201, 199, 200, 1},
		{200, 201, 199, 200, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		if len(c.History(5)) != 1 {
			return
		}
		switch c.Symbol() {
		case "aa":
			_, _ = c.Enter(1, 90, 0)
		case "bb":
			_, _ = c.Enter(1, 180, 0)
		}
	}}
	cfg := pfCfg(pfSym("aa", 14, aaBars), pfSym("bb", 14, bbBars))
	res, err := RunPortfolio(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 2 {
		t.Fatalf("两个品种应各有一条结束强平腿，得 %d", len(res.Trades))
	}
	seen := map[string]bool{}
	gross, lotsSum := 0.0, 0.0
	for _, tr := range res.Trades {
		seen[tr.Symbol] = true
		if tr.Reason != ExitEnd {
			t.Errorf("%s 应为结束强平，得 %s", tr.Symbol, tr.Reason)
		}
		gross += (tr.ExitPx - tr.EntryPx) * float64(tr.Dir) * tr.Lots
		lotsSum += tr.Lots
	}
	if !seen["aa"] || !seen["bb"] {
		t.Fatalf("Trade.Symbol 应覆盖两个品种：%v", seen)
	}
	// 开平各 1 元/手，各品种手数不同（AA 风险距离 10 → 100 手，BB 20 → 50 手）。
	if math.Abs(res.Fees-lotsSum*2) > 1e-9 {
		t.Errorf("手续费应 = 总手数 × 2 = %.2f，得 %.4f", lotsSum*2, res.Fees)
	}
	if math.Abs(res.EndEquity-(res.InitEquity+gross-res.Fees)) > 1e-6 {
		t.Errorf("权益应可对账：end=%.4f, init+gross-fees=%.4f", res.EndEquity, res.InitEquity+gross-res.Fees)
	}
}

// failFeed 让指定品种的数据源失败，组合回测必须立刻返回错误。
func TestPortfolioFeedErrorStops(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {}}
	cfg := pfCfg(
		SymbolConfig{Spec: pfSpec("aa", 14), Bars: bars, Feed: autoFeed(bars)},
		SymbolConfig{Spec: pfSpec("bb", 14), Bars: bars, Feed: &failFeed{}},
	)
	_, err := RunPortfolio(s, cfg)
	if err == nil || !strings.Contains(err.Error(), "tick feed") {
		t.Fatalf("应返回数据源错误，得 %v", err)
	}
}

// 组合回测的 as-of 守门测试：半段区间与全量区间的重叠成交必须逐笔一致。
func TestPortfolioAsofTruncationInvariance(t *testing.T) {
	mk := func(phase float64) []Bar {
		const n = 400
		out := make([]Bar, n)
		base := ts("2026-12-09 10:00")
		p := 100.0
		for i := range out {
			o := p
			c := p + math.Sin(float64(i)/7+phase)*2
			out[i] = Bar{Start: base + int64(i)*1800, Open: o,
				High: math.Max(o, c) + 0.5, Low: math.Min(o, c) - 0.5, Close: c}
			p = c
		}
		return out
	}
	aa := mk(0)
	bb := mk(1.3)
	run := func(aBars, bBars []Bar) *Result {
		s := &testStrat{fn: func(i int, c Context) {
			if !c.Position().IsZero() {
				return
			}
			h := c.History(5)
			if len(h) < 5 {
				return
			}
			last, prev := h[len(h)-1], h[len(h)-2]
			rng := last.High - last.Low
			if rng <= 0 {
				return
			}
			if last.Close >= prev.Close {
				_, _ = c.Enter(1, last.Close-0.3*rng, 0)
			} else {
				_, _ = c.Enter(-1, last.Close+0.3*rng, 0)
			}
		}}
		cfg := pfCfg(pfSym("aa", 14, aBars), pfSym("bb", 14, bBars))
		cfg.FlatBefore = 0
		r, err := RunPortfolio(s, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	half := len(aa) / 2
	cut := aa[half-1].Start
	a := run(aa[:half], bb[:half])
	b := run(aa, bb)
	keep := func(ts []Trade) []Trade {
		var out []Trade
		for _, tr := range ts {
			if tr.Reason == ExitEnd {
				continue
			}
			if tr.EntryTs <= cut && tr.ExitTs <= cut {
				out = append(out, tr)
			}
		}
		return out
	}
	ra, rb := keep(a.Trades), keep(b.Trades)
	if len(ra) < 10 {
		t.Fatalf("样本太少（%d 笔），测试无效", len(ra))
	}
	if len(ra) != len(rb) {
		t.Fatalf("截断前后成交笔数不一致：%d vs %d", len(ra), len(rb))
	}
	for i := range ra {
		x, y := ra[i], rb[i]
		if x.Symbol != y.Symbol || x.EntryTs != y.EntryTs || x.ExitTs != y.ExitTs ||
			math.Abs(x.EntryPx-y.EntryPx) > 1e-9 || math.Abs(x.ExitPx-y.ExitPx) > 1e-9 ||
			math.Abs(x.R-y.R) > 1e-9 {
			t.Fatalf("第 %d 笔不一致：\n a=%+v\n b=%+v（说明能看到未来数据）", i, x, y)
		}
	}
}

// 相同输入跑两次必须逐笔一致。
func TestPortfolioDeterministic(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{101, 102, 100, 101, 1},
		{102, 103, 101, 102, 1},
	})
	run := func() *Result {
		s := &testStrat{fn: func(i int, c Context) {
			if len(c.History(5)) == 1 {
				_, _ = c.Enter(1, 95, 0)
			}
		}}
		r, err := RunPortfolio(s, pfCfg(pfSym("aa", 14, bars), pfSym("bb", 14, bars)))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	a, b := run(), run()
	if len(a.Trades) != len(b.Trades) || a.EndEquity != b.EndEquity {
		t.Fatalf("两次结果不一致：trades %d vs %d, equity %v vs %v",
			len(a.Trades), len(b.Trades), a.EndEquity, b.EndEquity)
	}
	for i := range a.Trades {
		if a.Trades[i] != b.Trades[i] {
			t.Fatalf("第 %d 笔不一致：%+v vs %+v", i, a.Trades[i], b.Trades[i])
		}
	}
}

// 平今/平昨必须用**该品种自己**的交易日。这个用例让两个品种的最后交易日
// 不同：旧实现用组合级 curDay（最后一个事件=bb 的交易日）给 aa 强平，
// 会把 aa 的同日平仓误判成平昨。
func TestPortfolioFeeUsesOwnTradingDay(t *testing.T) {
	b0 := ts("2026-12-09 10:00")
	mk := func(day int) []Bar {
		return []Bar{
			{Start: b0, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: day},
			{Start: b0 + 60, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: day},
		}
	}
	aaBars := mk(20261209)
	bbBars := mk(20261210)
	aaFeed := &mockFeed{all: []Tick{
		{Ts: float64(b0 + 60), Last: 100, TradingDay: "20261209",
			Bids: lv(100, 50), Asks: lv(100, 50)},
	}}
	bbFeed := &mockFeed{all: []Tick{
		{Ts: float64(b0 + 61), Last: 100, TradingDay: "20261210",
			Bids: lv(100, 50), Asks: lv(100, 50)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if len(c.History(5)) != 1 { // 只在 bar0 收盘开仓
			return
		}
		_, _ = c.Enter(1, 50, 0)
	}}
	spec := func(code string) Spec {
		sp := pfSpec(code, 14)
		sp.FeeOpen, sp.FeeClose, sp.FeeToday = 1, 2, 5
		return sp
	}
	cfg := pfCfg(
		SymbolConfig{Spec: spec("aa"), Bars: aaBars, Feed: aaFeed},
		SymbolConfig{Spec: spec("bb"), Bars: bbBars, Feed: bbFeed},
	)
	res, err := RunPortfolio(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 2 {
		t.Fatalf("两个品种应各有一笔结束强平，得 %d", len(res.Trades))
	}
	// 价格 100、止损 50 → 风险距离 50，RiskMoney=1000 → 20 手。
	// 同日开平：开 1 元/手 + 平今 5 元/手 = 120 元。
	for _, tr := range res.Trades {
		if tr.Reason != ExitEnd {
			t.Errorf("%s 应为结束强平，得 %s", tr.Symbol, tr.Reason)
		}
		if tr.Lots != 20 || math.Abs(tr.Fees-120) > 1e-9 {
			t.Errorf("%s: lots=%v fees=%.2f，应按同日平仓收开 20 + 平今 100 = 120",
				tr.Symbol, tr.Lots, tr.Fees)
		}
	}
}

// 组合日轴必须单调：品种交易日在事件序列里来回切换时，同一个交易日只能
// 产生一条日收益，否则 Sharpe/Sortino 会按重复的天数计算。
func TestPortfolioDailyReturnsNoDuplicateDays(t *testing.T) {
	// 直接测聚合口径：D1→D2→D1→D2 的采样只能归并成 2 个交易日。
	samples := []eqSample{
		{day: 20261209, eq: 100},
		{day: 20261210, eq: 110},
		{day: 20261209, eq: 120},
		{day: 20261210, eq: 130},
	}
	daily := dailyReturnsSamples(samples, 100)
	if len(daily) != 2 {
		t.Fatalf("同一交易日被拆成 %d 条日收益：%v", len(daily), daily)
	}
	if math.Abs(daily[0]-0.2) > 1e-9 || math.Abs(daily[1]-130.0/120.0+1) > 1e-9 {
		t.Errorf("日收益计算错误：%v", daily)
	}

	// 端到端：aa 的交易日 D1、bb 的 D2，且两者 bar 在同一时刻收盘。
	// 旧实现会按事件顺序把 D1/D2 反复切开，Risk.Days 远大于 2。
	b0 := ts("2026-12-09 10:00")
	mk := func(day int) []Bar {
		return []Bar{
			{Start: b0, Open: 100, High: 101, Low: 99, Close: 100, TradingDay: day},
			{Start: b0 + 60, Open: 100, High: 101, Low: 99, Close: 100, TradingDay: day},
		}
	}
	aaBars, bbBars := mk(20261209), mk(20261210)
	aaFeed, bbFeed := autoFeed(aaBars), autoFeed(bbBars)
	for i := range aaFeed.all {
		aaFeed.all[i].TradingDay = "20261209"
	}
	for i := range bbFeed.all {
		bbFeed.all[i].TradingDay = "20261210"
	}
	s := &testStrat{fn: func(i int, c Context) {}}
	res, err := RunPortfolio(s, pfCfg(
		SymbolConfig{Spec: pfSpec("aa", 14), Bars: aaBars, Feed: aaFeed},
		SymbolConfig{Spec: pfSpec("bb", 14), Bars: bbBars, Feed: bbFeed},
	))
	if err != nil {
		t.Fatal(err)
	}
	if res.Risk.Days != 2 {
		t.Fatalf("组合日收益应有 2 个交易日，得 %d（日收益重复计日）", res.Risk.Days)
	}
}

func TestPortfolioSavedContextKeepsHistory(t *testing.T) {
	bars := mkBars([][5]float64{{100, 101, 99, 100, 1}, {101, 102, 100, 101, 1}})
	var saved Context
	s := &testStrat{fn: func(i int, c Context) {
		if c.Symbol() != "aa" {
			return
		}
		if saved == nil {
			saved = c
			if got := len(saved.HistoryOf("bb", 10)); got != 1 {
				t.Fatalf("initial HistoryOf len %d", got)
			}
		} else if got := len(saved.HistoryOf("bb", 10)); got != 1 {
			t.Fatalf("saved HistoryOf len %d; want same first bar", got)
		}
	}}
	if _, err := RunPortfolio(s, pfCfg(pfSym("aa", 10, bars), pfSym("bb", 10, bars))); err != nil {
		t.Fatal(err)
	}
}

func TestPortfolioSavedTickHistoryAcrossRoll(t *testing.T) {
	bars := rollBarsForTest()
	var before Context
	s := &testStrat{fn: func(int, Context) {}, onTick: func(c Context) {
		if c.Symbol() == "ap" && c.Tick().Contract == "AP2601" && len(c.History(1)) > 0 {
			before = c
		}
	}}
	cfg := pfCfg(SymbolConfig{Spec: rollSpecForTest(), Bars: bars, Feed: &mockFeed{all: rollTicksForTest(115)}, RollSchedule: rollScheduleForTest()})
	if _, err := RunPortfolio(s, cfg); err != nil {
		t.Fatal(err)
	}
	if before == nil {
		t.Fatal("missing pre-roll tick")
	}
	h := before.History(2)
	if len(h) != 1 || h[0].Close != 100 || before.(ContractContext).Contract() != "AP2601" {
		t.Fatalf("pre-roll context changed: history=%+v contract=%s", h, before.(ContractContext).Contract())
	}
}
