package backtest

import (
	"errors"
	"math"
	"strings"
	"testing"
)

// testStrat 用脚本驱动，避免测试依赖任何真实策略。
type testStrat struct {
	n  int
	fn func(i int, c Context)
	// onTick 可选：需要在 OnTick 阶段检查时用。
	onTick func(c Context)
}

func (s *testStrat) Name() string          { return "test" }
func (s *testStrat) ParamSpec() []ParamDef { return nil }
func (s *testStrat) Init(p Params) error   { return nil }
func (s *testStrat) OnTick(c Context) {
	if s.onTick != nil {
		s.onTick(c)
	}
}

func (s *testStrat) OnBar(c Context) { s.fn(s.n, c); s.n++ }

func mkBars(rows [][5]float64) []Bar {
	base := ts("2026-12-09 10:00")
	out := make([]Bar, len(rows))
	for i, r := range rows {
		out[i] = Bar{Start: base + int64(i)*60, Open: r[0], High: r[1], Low: r[2], Close: r[3], Volume: r[4]}
	}
	return out
}

func baseCfg(bars []Bar) Config {
	spec, _ := BuiltinSpec("eb")
	return Config{
		Spec: spec, Bars: bars, InitEquity: 100000,
		RiskMoney: 1000, MarginCapPct: 90, FeeMult: 1,
		TargetFrac: 1,
		Feed:       autoFeed(bars), // 本框架是 tick 级的，测试也必须给 tick
		BarSeconds: 60,
	}
}

// autoFeed 把 bar 展开成 4 笔行情（O → L → H → C），盘口无价差、量取大值。
//
// 这是**测试专用**的粗粒度构造：真实 tick 约 500ms 一笔，价格是连续路径；
// 这里只有 4 笔，所以「价格穿过止损位」会被简化成「直接落在极值」，
// 导致止损成交价落在 Low/High 而非止损价本身。凡是对成交价敏感的判断，
// 用显式构造的 tick 序列（见 tick_exit_test.go），不要依赖这个 helper。
func autoFeed(bars []Bar) *mockFeed {
	var all []Tick
	for _, b := range bars {
		for i, px := range []float64{b.Open, b.Low, b.High, b.Close} {
			all = append(all, Tick{
				Ts:   float64(b.Start) + float64(i)*15,
				Last: px,
				Bids: lv(px, 1e6),
				Asks: lv(px, 1e6),
			})
		}
	}
	return &mockFeed{all: all}
}

func TestEnterAtNextOpen(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{102, 103, 101, 102, 1},
		{103, 104, 102, 103, 1},
		{103, 104, 102, 103, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			if _, err := c.Enter(1, 95, 0); err != nil {
				t.Fatal(err)
			}
		}
	}}
	res, err := Run(s, baseCfg(bars))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 1 {
		t.Fatalf("want 1 trade, got %d", len(res.Trades))
	}
	if got, want := res.Trades[0].EntryPx, 102.0; got != want {
		t.Errorf("入场价应为次根开盘 %v，得 %v", want, got)
	}
	if got := res.Trades[0].EntryTs; got != bars[1].Start {
		t.Errorf("入场时间应为次根 %d，得 %d", bars[1].Start, got)
	}
}

func TestStopLongGapThrough(t *testing.T) {
	// 入场 102，止损 98；第三根跳空低开 96 → 成交价应是 96（穿价），不是 98
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{102, 103, 101, 102, 1},
		{96, 97, 95, 96, 1},
		{96, 97, 95, 96, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 98, 0)
		}
	}}
	res, _ := Run(s, baseCfg(bars))
	tr := res.Trades[0]
	if tr.Reason != ExitStop {
		t.Fatalf("want stop, got %s", tr.Reason)
	}
	if tr.ExitPx != 96 {
		t.Errorf("跳空穿价应成交在开盘 96，得 %v", tr.ExitPx)
	}
	if tr.R >= 0 {
		t.Errorf("止损 R 必须为负，得 %v", tr.R)
	}
}

func TestStopShortGapThrough(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{98, 99, 97, 98, 1},
		{104, 105, 103, 104, 1}, // 跳空高开越过止损 102
		{104, 105, 103, 104, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(-1, 102, 0)
		}
	}}
	res, _ := Run(s, baseCfg(bars))
	tr := res.Trades[0]
	if tr.Reason != ExitStop {
		t.Fatalf("want stop, got %s", tr.Reason)
	}
	if tr.ExitPx != 104 {
		t.Errorf("空头跳空应成交在开盘 104，得 %v", tr.ExitPx)
	}
}

func TestStopWinsOverTargetSameBar(t *testing.T) {
	// 同一根同时触及止损 95 与止盈 108 → 悲观优先，记止损
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 110, 90, 100, 1},
		{100, 101, 99, 100, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 95, 108)
		}
	}}
	res, _ := Run(s, baseCfg(bars))
	if got := res.Trades[0].Reason; got != ExitStop {
		t.Errorf("同根双触发应记止损（悲观优先），得 %s", got)
	}
}

func TestTargetFullClose(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 110, 99, 105, 1},
		{105, 106, 104, 105, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 95, 108)
		}
	}}
	cfg := baseCfg(bars)
	res, _ := Run(s, cfg)
	tr := res.Trades[0]
	if tr.Reason != ExitTarget {
		t.Fatalf("want target, got %s", tr.Reason)
	}
	if math.Abs(tr.R-1.6) > 1e-6 { // (108-100)/5 = 1.6
		t.Errorf("R 应为 (108-100)/5=1.6，得 %.4f", tr.R)
	}
}

func TestTargetFraction(t *testing.T) {
	// 半仓止盈：先平一半，剩余被止损平掉 → 两条腿，权重各 0.5
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 110, 99, 105, 1}, // 触及止盈 108
		{105, 106, 95, 95, 1},  // 触及止损 95（autoFeed 只有 4 笔，穿过位会落到极值，故取恰好触及）
		{91, 92, 90, 91, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 95, 108)
		}
	}}
	cfg := baseCfg(bars)
	cfg.TargetFrac = 0.5
	res, _ := Run(s, cfg)
	if len(res.Trades) != 2 {
		t.Fatalf("半仓止盈应产生 2 条腿，得 %d", len(res.Trades))
	}
	rs := RS(res.Trades)
	if len(rs) != 1 {
		t.Fatalf("两条腿应合并为 1 个回合，得 %d", len(rs))
	}
	// 期望 = 0.5×(+1.6) + 0.5×(−1.0) = +0.3（按入场 100、止损 95 算）
	if math.Abs(rs[0]-0.3) > 1e-6 {
		t.Errorf("回合总 R 应约 0.3，得 %.4f", rs[0])
	}
}

func TestMarginCapLimitsLots(t *testing.T) {
	bars := mkBars([][5]float64{
		{100000, 100001, 99999, 100000, 1},
		{100000, 100001, 99999, 100000, 1},
		{100000, 100001, 99999, 100000, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 90000, 0)
		}
	}}
	cfg := baseCfg(bars)
	cfg.RiskMoney = 1e9 // 风险预算极大，必然由保证金上限约束
	cfg.MarginCapPct = 40
	res, _ := Run(s, cfg)
	if len(res.Trades) == 0 {
		t.Fatal("应至少成交一笔")
	}
	// 每手保证金 = 100000 × 14% = 14000（价格已是每手价，不再乘 Mult）；
	// 权益 100000 × 40% = 40000 → 最多 2 手
	if got := res.Trades[0].Lots; got != 2 {
		t.Errorf("保证金上限应只允许 2 手，得 %v", got)
	}
}

func TestFeePerLotAndToday(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 90, 0)
		}
		if i == 1 {
			_, _ = c.ExitAll()
		}
	}}
	cfg := baseCfg(bars)
	cfg.FeeMult = 1
	res, _ := Run(s, cfg)
	// EB 手续费 1 元/手：同日开平各一次 → 总计 lots × 1 × 2
	lots := res.Trades[0].Lots
	if want := lots * 2; math.Abs(res.Fees-want) > 1e-9 {
		t.Errorf("EB %.0f 手同日开平应共 %.2f 元手续费，得 %.4f", lots, want, res.Fees)
	}
}

func TestAsofTruncationInvariance(t *testing.T) {
	// ★ 防自欺闸门：用前一半数据跑，与用全量数据跑但只取前一半时间**已完整平仓**的成交，
	// 必须逐笔一致。若策略偷看未来，两者会分叉。
	//
	// 过滤规则排除两类边界：① 回测结束强平（ExitEnd）——截断跑必然多出这一笔，
	// 而全量跑不会；② cut 之后才平仓的，因为那时截断跑已没有后续数据。
	full := make([]Bar, 400)
	base := ts("2026-12-09 10:00")
	p := 100.0
	for i := range full {
		o := p
		c := p + math.Sin(float64(i)/7)*2
		full[i] = Bar{Start: base + int64(i)*1800, Open: o, High: math.Max(o, c) + 0.5, Low: math.Min(o, c) - 0.5, Close: c}
		p = c
	}
	mk := func(bars []Bar) *Result {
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
		cfg := baseCfg(bars)
		cfg.FlatBefore = 0
		r, err := Run(s, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	half := len(full) / 2
	cut := full[half-1].Start
	a := mk(full[:half])
	b := mk(full)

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
	ra, rb := RS(keep(a.Trades)), RS(keep(b.Trades))
	if len(ra) < 5 {
		t.Fatalf("样本太少（%d 笔），测试无效", len(ra))
	}
	if len(ra) != len(rb) {
		t.Fatalf("截断前后成交笔数不一致：%d vs %d", len(ra), len(rb))
	}
	for i := range ra {
		if math.Abs(ra[i]-rb[i]) > 1e-9 {
			t.Fatalf("第 %d 笔 R 不一致：%.6f vs %.6f（说明策略能看到未来数据）", i, ra[i], rb[i])
		}
	}
}

// failFeed 每次 Ticks 都返回错误。
type failFeed struct{ n int }

func (f *failFeed) Ticks(from, to int64) ([]Tick, error) {
	f.n++
	return nil, errors.New("feed down")
}

func TestFeedErrorStopsImmediately(t *testing.T) {
	// 数据源失败后必须**立即**中止：把剩余 bar 当「无 tick」走完会触发
	// 缺口兜底平仓、并继续回调 OnBar——策略拿着根本没撮合过的行情做决策。
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
	})
	feed := &failFeed{}
	onBar := 0
	s := &testStrat{fn: func(i int, c Context) { onBar++ }}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	if _, err := Run(s, cfg); err == nil {
		t.Fatal("feed 失败必须让 Run 返回错误")
	}
	if feed.n != 1 {
		t.Errorf("第一个 bar 失败后不该再向数据源要行情，调用了 %d 次", feed.n)
	}
	if onBar != 0 {
		t.Errorf("feed 失败后不能再回调 OnBar，实际调了 %d 次", onBar)
	}
}

func TestBarGapInvalidPriceSkipped(t *testing.T) {
	// 缺口兜底遇到价格非法的 bar（Open/Close<=0，缓存被改或数据损坏）：
	// 跳过出场判定并记警告，绝不能以 0 价平仓把巨亏写进现金。
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{0, 90, 80, 0, 1}, // 无 tick 且价格非法
		{100, 100, 100, 100, 1},
	})
	b0, b1, b3 := bars[0].Start, bars[1].Start, bars[3].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		// bar2 故意不给 tick
		{Ts: float64(b3) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 95, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range res.Trades {
		if tr.ExitPx <= 0 {
			t.Fatalf("非法 bar 上不能产生 0 价成交：%+v", tr)
		}
	}
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "OHLC 非法") {
			found = true
		}
	}
	if !found {
		t.Errorf("应记录 OHLC 非法警告，warns=%v", res.Warnings)
	}
}

func TestBarGapInvalidHighLowSkipped(t *testing.T) {
	// 开收价正常、高低价异常的损坏 bar：Low=0 会把所有多头止损误判为触发，
	// High=0 会让空头止盈误判——缺口兜底必须校验完整 OHLC，不能只看开收。
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 0, 0, 100, 1}, // 无 tick 且高低价非法（开收正常）
		{100, 100, 100, 100, 1},
	})
	b0, b1, b3 := bars[0].Start, bars[1].Start, bars[3].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		// bar2 故意不给 tick
		{Ts: float64(b3) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 95, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Low=0 若被误用，止损 95 会被判触发并提前平仓；合法行为是持仓延续到结束强平。
	for _, tr := range res.Trades {
		if tr.Reason == ExitStop {
			t.Fatalf("高低价非法的 bar 不能触发止损：%+v", tr)
		}
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应有结束强平（rejected=%d warns=%v）", res.Rejected, res.Warnings)
	}
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "OHLC 非法") {
			found = true
		}
	}
	if !found {
		t.Errorf("应记录 OHLC 非法警告，warns=%v", res.Warnings)
	}
}

// TestSparseBarGapTicksAreConsumed 稀疏 bar 之间的空窗行情必须进入引擎：
// AggregateTicks 只在有成交量时产 bar，两根 bar 之间可能隔着几分钟到几小时的
// 无成交行情——挂单撮合、止损止盈、OnTick 都不能跳过这些时段。
func TestSparseBarGapTicksAreConsumed(t *testing.T) {
	bars := []Bar{
		{Start: ts("2026-12-09 10:00"), Open: 100, High: 100, Low: 100, Close: 100},
		{Start: ts("2026-12-09 10:03"), Open: 100, High: 100, Low: 100, Close: 100}, // 中间 10:01-10:03 无 bar
	}
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b0) + 15, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b0) + 61, Last: 90, Bids: lv(90, 500), Asks: lv(90.1, 500)}, // 空窗 10:01
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
	}}
	onTick := 0
	type moment struct {
		now, ts int64
	}
	var moments []moment
	s := &testStrat{
		onTick: func(c Context) {
			onTick++
			moments = append(moments, moment{now: c.Now(), ts: int64(c.Tick().Ts)})
			if c.Position().IsZero() {
				_, _ = c.Enter(1, 95, 500)
			}
		},
		fn: func(i int, c Context) {},
	}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v）", res.Rejected, res.Warnings)
	}
	tr := res.Trades[0]
	if tr.Reason != ExitStop {
		t.Fatalf("空窗 tick 上的止损必须触发，得 %v（旧行为会漏掉空窗行情直到结束强平）", tr.Reason)
	}
	if math.Abs(tr.ExitPx-90) > 1e-9 {
		t.Errorf("止损应成交在空窗 tick 的买一价 90，得 %.2f", tr.ExitPx)
	}
	if tr.ExitTs != b0+61 {
		t.Errorf("出场时刻应是空窗 tick 的时刻 %d，得 %d", b0+61, tr.ExitTs)
	}
	if onTick != 4 {
		t.Errorf("空窗 tick 也必须回调 OnTick：应 4 次（2 根 bar 各 1 + 空窗 1 + bar1 1），得 %d", onTick)
	}
	// ★ Now() 必须不晚于当前行情：空窗 tick 的 Now 是它所属空窗窗口的起点
	// （10:01），不能是下一根 bar 的起点（10:03）——那在行情时间之后。
	for _, m := range moments {
		if m.now > m.ts {
			t.Errorf("Now()=%d 晚于行情时刻 %d：策略用 Now 判时段会拿到未来时间", m.now, m.ts)
		}
	}
	gapNow, ok := int64(0), false
	for _, m := range moments {
		if m.ts == b0+61 {
			gapNow, ok = m.now, true
		}
	}
	if !ok {
		t.Fatal("没找到空窗 tick 的回调")
	}
	if gapNow != b0+60 {
		t.Errorf("空窗 tick 的 Now 应是其所属窗口起点 %d，得 %d", b0+60, gapNow)
	}
}

// TestHeadGapTicksConsumed 区间起点到首根 bar 之间的行情也要进入引擎：
// tick 策略应能看到首根 bar 之前的盘口更新，而不是从首根 bar 的窗口才开始。
func TestHeadGapTicksConsumed(t *testing.T) {
	bars := []Bar{
		{Start: ts("2026-12-09 10:03"), Open: 100, High: 100, Low: 100, Close: 100},
		{Start: ts("2026-12-09 10:04"), Open: 100, High: 100, Low: 100, Close: 100},
	}
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) - 30, Last: 99, Bids: lv(98.9, 500), Asks: lv(99.1, 500)}, // 头部空窗 10:02:30
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
	}}
	type moment struct{ now, ts int64 }
	var moments []moment
	s := &testStrat{
		onTick: func(c Context) { moments = append(moments, moment{now: c.Now(), ts: int64(c.Tick().Ts)}) },
		fn:     func(i int, c Context) {},
	}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.From = b0 - 180 // 10:00:00
	if _, err := Run(s, cfg); err != nil {
		t.Fatal(err)
	}
	if len(moments) != 3 {
		t.Fatalf("头部空窗 tick 也必须回调 OnTick：应 3 次，得 %d（%v）", len(moments), moments)
	}
	if moments[0].ts != b0-30 {
		t.Errorf("第一笔行情应是头部空窗 tick %d，得 %d", b0-30, moments[0].ts)
	}
	if moments[0].now != b0-60 {
		t.Errorf("头部空窗 tick 的 Now 应是其窗口起点 %d，得 %d", b0-60, moments[0].now)
	}
	for _, m := range moments {
		if m.now > m.ts {
			t.Errorf("Now()=%d 晚于行情时刻 %d", m.now, m.ts)
		}
	}
}

// TestTailGapTicksConsumed 末根 bar 窗口结束到区间终点之间的行情也要进入引擎：
// 持仓应强平在区间末尾的行情价，而不是较早的末根 bar 收盘价。
func TestTailGapTicksConsumed(t *testing.T) {
	bars := []Bar{
		{Start: ts("2026-12-09 10:00"), Open: 100, High: 100, Low: 100, Close: 100},
		{Start: ts("2026-12-09 10:01"), Open: 100, High: 100, Low: 100, Close: 100},
	}
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b0) + 15, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 30, Last: 97, Bids: lv(96.9, 500), Asks: lv(97.1, 500)}, // bar1 窗口内 10:01:30
		{Ts: float64(b1) + 90, Last: 95, Bids: lv(94.9, 500), Asks: lv(95.1, 500)}, // 尾段空窗 10:02:30
	}}
	onTick := 0
	s := &testStrat{
		onTick: func(c Context) {
			onTick++
			if c.Position().IsZero() {
				_, _ = c.Enter(1, 90, 500)
			}
		},
		fn: func(i int, c Context) {},
	}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.To = b0 + 360 // 10:06:00
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v）", res.Rejected, res.Warnings)
	}
	tr := res.Trades[0]
	if tr.Reason != ExitEnd {
		t.Fatalf("应由结束强平，得 %v", tr.Reason)
	}
	// 强平按尾段 tick 的盘口成交（卖出吃买一 94.9），而不是末根收盘 100，
	// 也不是只按最新价 95 兜底。
	if math.Abs(tr.ExitPx-94.9) > 1e-9 {
		t.Errorf("结束强平应按区间最后一笔行情的盘口价 94.9，而不是末根收盘 100，得 %.2f", tr.ExitPx)
	}
	if tr.ExitTs != cfg.To {
		t.Errorf("结束强平时刻应是区间终点 %d，得 %d", cfg.To, tr.ExitTs)
	}
	if onTick != 5 {
		t.Errorf("尾段 tick 也必须回调 OnTick：应 5 次（bar0 2 + bar1 2 + 尾段 1），得 %d", onTick)
	}
}

// TestTickQueriesClampedToInterval 区间边界落在 bar 中间时，bar 的 tick 查询
// 必须裁剪到 [From, To)：首根 bar 不得处理 From 之前的行情、末根 bar 不得
// 处理 To 之后的行情，否则回测会用到区间外数据。
func TestTickQueriesClampedToInterval(t *testing.T) {
	bars := []Bar{
		{Start: ts("2026-12-09 10:00"), Open: 100, High: 100, Low: 100, Close: 100},
		{Start: ts("2026-12-09 10:01"), Open: 100, High: 100, Low: 100, Close: 100},
	}
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 10, Last: 90, Bids: lv(89.9, 500), Asks: lv(90.1, 500)},   // 10:00:10，From 之前
		{Ts: float64(b0) + 30, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)}, // 10:00:30，区间内
		{Ts: float64(b1) + 10, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)}, // 10:01:10，区间内
		{Ts: float64(b1) + 45, Last: 95, Bids: lv(94.9, 500), Asks: lv(95.1, 500)},   // 10:01:45，To 之后
	}}
	var seen []int64
	s := &testStrat{
		onTick: func(c Context) { seen = append(seen, int64(c.Tick().Ts)) },
		fn:     func(i int, c Context) {},
	}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.From = b0 + 20 // 10:00:20，落在首根 bar 窗口中间
	cfg.To = b1 + 30   // 10:01:30，落在末根 bar 窗口中间
	if _, err := Run(s, cfg); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Fatalf("区间外的行情不得进入引擎：应只看到 2 笔（10:00:30、10:01:10），得 %d 笔 %v", len(seen), seen)
	}
	if seen[0] != b0+30 || seen[1] != b1+10 {
		t.Errorf("可见行情应是 10:00:30 与 10:01:10，得 %v", seen)
	}
}

// TestExitEndUsesTailTradingDay 尾段行情跨入下一交易日后，结束强平应按
// 尾段 tick 的交易日判平今/平昨：持仓隔夜就是平昨，不能回落末根 bar 的
// 交易日按平今收费。
func TestExitEndUsesTailTradingDay(t *testing.T) {
	bars := []Bar{
		{Start: ts("2026-12-09 10:00"), Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
		{Start: ts("2026-12-09 10:01"), Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
	}
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		{Ts: float64(b0) + 15, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		// 尾段：夜盘行情，交易所交易日已切到 20261210
		{Ts: float64(b1) + 36000, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261210"},
	}}
	s := &testStrat{
		onTick: func(c Context) {
			if c.Position().IsZero() {
				_, _ = c.Enter(1, 90, 500)
			}
		},
		fn: func(i int, c Context) {},
	}
	// 平今 100 元/手、平昨 1 元/手：分类错一次就差 99 元
	spec := Spec{Code: "zz", Exchange: "DCE", Mult: 10, MarginRate: 14,
		FeeOpen: 1, FeeClose: 1, FeeToday: 100, NightEnd: 2300}
	cfg := baseCfg(bars)
	cfg.Spec = spec
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MaxLots = 1
	cfg.To = b1 + 72000 // 10:01 + 20h，覆盖夜盘尾段 tick
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v）", res.Rejected, res.Warnings)
	}
	tr := res.Trades[0]
	if tr.Reason != ExitEnd {
		t.Fatalf("应由结束强平，得 %v", tr.Reason)
	}
	// 隔夜平仓：平昨 1 元 + 开仓 1 元 = 2 元；若回落末根交易日按平今 100 元，总费用会变 101
	if math.Abs(res.Fees-2) > 1e-9 {
		t.Errorf("隔夜强平应计平昨：总费用 2 元，得 %.2f", res.Fees)
	}
}

// TestExitEndUsesLastTickBook 结束强平必须用最后一笔完整行情的盘口成交：
// 只按最新价兜底会低估点差与盘口冲击（大手数吃穿档位时尤其明显）。
func TestExitEndUsesLastTickBook(t *testing.T) {
	bars := []Bar{
		{Start: ts("2026-12-09 10:00"), Open: 100, High: 100, Low: 100, Close: 100},
		{Start: ts("2026-12-09 10:01"), Open: 100, High: 100, Low: 100, Close: 100},
	}
	b0, b1 := bars[0].Start, bars[1].Start
	var bids [5]Level
	bids[0] = Level{Px: 96, Vol: 1}
	bids[1] = Level{Px: 95, Vol: 5}
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b0) + 15, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		// 尾段：买盘只有 96×1、95×5，最新价 97 比实际可成交价高
		{Ts: float64(b1) + 90, Last: 97, Bids: bids, Asks: lv(97.1, 500)},
	}}
	s := &testStrat{
		onTick: func(c Context) {
			if c.Position().IsZero() {
				_, _ = c.Enter(1, 90, 500)
			}
		},
		fn: func(i int, c Context) {},
	}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MaxLots = 3
	cfg.To = b0 + 360
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v）", res.Rejected, res.Warnings)
	}
	tr := res.Trades[0]
	if tr.Reason != ExitEnd {
		t.Fatalf("应由结束强平，得 %v", tr.Reason)
	}
	// 3 手按尾段盘口逐档吃：1 手 96 + 2 手 95，均价 286/3；只按 Last=97 兜底会高估成交价。
	want := (96.0*1 + 95.0*2) / 3
	if math.Abs(tr.ExitPx-want) > 1e-6 {
		t.Errorf("结束强平应按尾段盘口成交 %f，得 %f（说明丢掉了最后一笔行情的盘口）", want, tr.ExitPx)
	}
}

// TestTailCrossDaySplitInDailyReturns 尾段行情跨入新交易日后，日收益必须切开：
// 新交易日的止损亏损记到新的一天，不能并入末根 bar 所属日的收益。
func TestTailCrossDaySplitInDailyReturns(t *testing.T) {
	bars := []Bar{
		{Start: ts("2026-12-09 10:00"), Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
		{Start: ts("2026-12-09 10:01"), Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
	}
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		{Ts: float64(b0) + 15, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		// 尾段：15:01 收盘残留（同日），21:01 夜盘（新交易日 20261210）跌穿止损 95
		{Ts: float64(b1) + 18000, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		{Ts: float64(b1) + 39600, Last: 90, Bids: lv(90, 500), Asks: lv(90.1, 500), TradingDay: "20261210"},
	}}
	s := &testStrat{
		onTick: func(c Context) {
			if c.Position().IsZero() {
				_, _ = c.Enter(1, 95, 500)
			}
		},
		fn: func(i int, c Context) {},
	}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MaxLots = 1
	cfg.To = b1 + 72000 // 次日 06:01，覆盖夜盘尾段
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v）", res.Rejected, res.Warnings)
	}
	if res.Trades[0].Reason != ExitStop {
		t.Fatalf("夜盘尾段应触发止损，得 %v", res.Trades[0].Reason)
	}
	// 日收益必须拆成两天：20261209（到跨日采样为止）与 20261210（含止损亏损）。
	// 旧行为会把止损亏损并入 20261209，日数少一天、收益被污染。
	if res.Risk.Days != 2 {
		t.Fatalf("尾段跨日后应有 2 个交易日收益，得 %d（旧行为会把亏损并入末根 bar 所属日）", res.Risk.Days)
	}
}

// TestTailMultiDayCrossInDailyReturns 尾段连续跨过两个交易日：日收益必须逐日
// 切开，中间交易日的收益不能丢（旧实现只留最后一次跨日采样，会把中间日并掉）。
func TestTailMultiDayCrossInDailyReturns(t *testing.T) {
	bars := []Bar{
		{Start: ts("2026-12-09 10:00"), Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
		{Start: ts("2026-12-09 10:01"), Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
	}
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		{Ts: float64(b0) + 15, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		// 尾段：周三 15:01 残留（同日）；周四 09:01（20261210，第一次跨日）；
		// 周四夜盘 21:01（20261211，第二次跨日）跌穿止损 95
		{Ts: float64(b1) + 18000, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261209"},
		{Ts: float64(b1) + 82800, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500), TradingDay: "20261210"},
		{Ts: float64(b1) + 126000, Last: 90, Bids: lv(90, 500), Asks: lv(90.1, 500), TradingDay: "20261211"},
	}}
	s := &testStrat{
		onTick: func(c Context) {
			if c.Position().IsZero() {
				_, _ = c.Enter(1, 95, 500)
			}
		},
		fn: func(i int, c Context) {},
	}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MaxLots = 1
	cfg.To = b1 + 200000 // 周五清晨，覆盖两段尾段行情
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v）", res.Rejected, res.Warnings)
	}
	if res.Trades[0].Reason != ExitStop {
		t.Fatalf("第二次跨日后的夜盘应触发止损，得 %v", res.Trades[0].Reason)
	}
	// 尾段连续跨两个交易日：20261209、20261210、20261211 各一天。
	if res.Risk.Days != 3 {
		t.Fatalf("尾段连续跨两个交易日后应有 3 个交易日收益，得 %d（中间交易日的收益被并掉了）", res.Risk.Days)
	}
}
