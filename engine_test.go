package moon

import (
	"math"
	"testing"
)

// testStrat 用脚本驱动，避免测试依赖任何真实策略。
type testStrat struct {
	n  int
	fn func(i int, c Context)
}

func (s *testStrat) Name() string          { return "test" }
func (s *testStrat) ParamSpec() []ParamDef { return nil }
func (s *testStrat) Init(p Params) error   { return nil }
func (s *testStrat) OnTick(c Context)      {}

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
	// 每手保证金 = 100000 × 14% = 14000；权益 100000 × 40% = 40000 → 最多 2 手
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
