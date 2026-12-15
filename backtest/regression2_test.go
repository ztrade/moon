package backtest

import (
	"math"
	"os"
	"testing"
)

// ① OnTick 阶段 Equity 不能用未收盘 bar 的 Close 估值。
func TestEquityAsOfInOnTick(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 120, 100, 118, 1}, // Close 远高于 tick 价：泄漏就等于送分
	})
	b0, b1, b2 := bars[0].Start, bars[1].Start, bars[2].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b2) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
	}}
	var equityInTick, equityInBar float64
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 99, 500)
		}
		if i == 2 {
			equityInBar = c.Equity() // bar2 已收盘：可以含 Close
		}
	}}
	s.onTick = func(c Context) {
		if c.Now() == b2 {
			equityInTick = c.Equity() // bar2 形成中：只能用 tick 价
		}
	}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	if _, err := Run(s, cfg); err != nil {
		t.Fatal(err)
	}
	// tick 价 100、入场 100.1（卖一）⇒ 只有手续费和一点浮亏，权益略低于 100000。
	// 若泄漏了 bar2 的 Close=118，浮盈会把权益顶到 11 万以上——这才是要挡的。
	if equityInTick > 105000 {
		t.Errorf("OnTick 权益 %.2f 高得不正常，说明用了 bar2 尚未收盘的 Close", equityInTick)
	}
	if equityInTick > 100000 {
		t.Errorf("OnTick 权益 %.2f 不应高于初始权益（手续费 + 买价高于 tick 价）", equityInTick)
	}
	// 收盘价 118 ⇒ bar 阶段权益应变高
	if equityInBar <= equityInTick {
		t.Errorf("OnBar 里权益应体现收盘价 118（高于 tick 价 100），得 %.2f", equityInBar)
	}
}

// ③ 限价单的止损方向要相对**委托价**校验：买限价 90、止损 95 是反向止损，必须拒。
func TestLimitStopValidatedAgainstLimitPrice(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}})
	var err error
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			// 当前价 100、买限价 90、止损 95：相对现价看着没问题，成交后却高于入场价
			_, err = c.EnterLimit(1, 90, 95, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = &mockFeed{all: []Tick{{Ts: float64(bars[0].Start) + 1, Last: 100}}}
	cfg.BarSeconds = 60
	if _, e2 := Run(s, cfg); e2 != nil {
		t.Fatal(e2)
	}
	if err == nil {
		t.Fatal("买限价 90 配止损 95 是反向止损，应在提交时被拒")
	}
}

// ④ 同一 tick 的两张市价买单不能重复用同一份卖盘量。
func TestTwoMarketBuysConsumeBookOnce(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
	})
	b0, b1 := bars[0].Start, bars[1].Start
	// 卖一 100 只有 2 手，卖二 101 有 100 手
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500),
			Asks: [5]Level{{Px: 100, Vol: 2}, {Px: 101, Vol: 100}}},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500),
			Asks: [5]Level{{Px: 100, Vol: 2}, {Px: 101, Vol: 100}}},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			// 同一根 bar 内下两张各 2 手的买单，下一笔行情依次成交
			_, _ = c.Enter(1, 99, 500)
			_, _ = c.Enter(1, 99, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.RiskMoney = 2       // risk=1 → 每张 2 手
	cfg.MarginCapPct = 1000 // 放开保证金，只看盘口量
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatal("应成交")
	}
	// 第一张吃掉卖一 2 手 @100；第二张只能吃卖二 @101。
	// 若不扣减盘口量，两张都会记 100。
	var got101 bool
	for _, tr := range res.Trades {
		if tr.EntryPx > 100.5 {
			got101 = true
		}
	}
	if !got101 {
		t.Fatalf("第二张买单应吃到卖二 101（卖一 2 手已被前一张吃完），trades=%+v", res.Trades)
	}
}

// ⑤ 保证金占用按市价：价格上涨后加仓，额度要按新价重估。
func TestUsedMarginMarkedToMarket(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{150, 150, 150, 150, 1},
		{150, 150, 150, 150, 1},
	})
	b0, b1, b2, b3 := bars[0].Start, bars[1].Start, bars[2].Start, bars[3].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 1e6), Asks: lv(100.1, 1e6)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 1e6), Asks: lv(100.1, 1e6)},
		{Ts: float64(b2) + 1, Last: 150, Bids: lv(149.9, 1e6), Asks: lv(150.1, 1e6)},
		{Ts: float64(b3) + 1, Last: 150, Bids: lv(149.9, 1e6), Asks: lv(150.1, 1e6)},
	}}
	var firstLots, secondLots float64
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			_, _ = c.Enter(1, 99.9, 500)
		case 2:
			before := c.Position().Lots
			_, _ = c.Enter(1, 149.9, 500) // 价格 150 时加仓
			_ = before
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MarginCapPct = 40
	cfg.RiskMoney = 1e9 // 保证金是唯一约束
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) < 2 {
		t.Fatalf("应有两次开仓各自的平仓腿，得 %d: %+v", len(res.Trades), res.Trades)
	}
	firstLots = res.Trades[0].Lots
	secondLots = res.Trades[1].Lots
	// 100 元时额度 40000 → 2857 手；价格 150 后占用按新价重估，第二笔应明显更少。
	if secondLots >= firstLots {
		t.Errorf("第二笔手数 %.0f 不应 >= 第一笔 %.0f（占用按市价重估后额度应变小）", secondLots, firstLots)
	}
	if secondLots > 2000 {
		t.Errorf("第二笔 %.0f 手偏大：若按入场价而非市价扣占用，额度会被高估", secondLots)
	}
}

// ⑥ 限价单要逐档吃：限价内的更深档也必须成交，不能只撮合最优一档。
func TestLimitEatsMultipleLevelsWithinLimit(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
	})
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500),
			Asks: [5]Level{{Px: 100, Vol: 1}, {Px: 101, Vol: 10}}},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500),
			Asks: [5]Level{{Px: 100, Vol: 1}, {Px: 101, Vol: 10}}},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.EnterLimit(1, 102, 90, 500) // 限价 102 覆盖 100 和 101 两档
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.RiskMoney = 1e6 // 手数由 MaxLots 控制
	cfg.MaxLots = 5
	cfg.MarginCapPct = 1000
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatal("应在限价内成交")
	}
	if got := res.Trades[0].Lots; got != 5 {
		t.Fatalf("限价 102 覆盖卖一 100(1手) 与卖二 101，5 手应全部成交，得 %.0f 手", got)
	}
	// 均价 = (1×100 + 4×101)/5 = 100.8
	if px := res.Trades[0].EntryPx; math.Abs(px-100.8) > 1e-6 {
		t.Errorf("成交均价应为 100.8（1 手@100 + 4 手@101），得 %.4f", px)
	}
}

// ⑦ 限价内吃不完的手数要留在队列，下一笔行情继续成交，而不是凭空消失。
func TestLimitPartialFillKeepsRemainder(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
	})
	b0, b1, b2, b3 := bars[0].Start, bars[1].Start, bars[2].Start, bars[3].Start
	// 订单在 bar0 收盘后下、bar1 起才有行情可吃，所以需要 3 笔行情喂满 3 手
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: [5]Level{{Px: 99, Vol: 1}}},
		// 第一笔只有 1 手 → 部分成交，剩余 2 手
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: [5]Level{{Px: 99, Vol: 1}}},
		// 之后盘口量充足：若剩余手数没被当作上限，这里会按 calcLots=3 手再成交，累计 4 手
		{Ts: float64(b2) + 1, Last: 100, Bids: lv(99.9, 500), Asks: [5]Level{{Px: 99, Vol: 100}}},
		{Ts: float64(b3) + 1, Last: 100, Bids: lv(99.9, 500), Asks: [5]Level{{Px: 99, Vol: 100}}},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.EnterLimit(1, 99.5, 90, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MaxLots = 3
	cfg.MarginCapPct = 1000
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatal("应成交")
	}
	// 计划 3 手，每笔行情只能吃 1 手 ⇒ 逐笔成交、累计 3 手。
	// 每次部分成交记为一笔独立持仓（多笔账簿），所以要按腿求和。
	// 若部分成交后剩余被丢弃，总量只会是 1 手。
	var total float64
	for _, tr := range res.Trades {
		total += tr.Lots
	}
	// 计划 3 手是硬上限：部分成交后剩余 2 手必须卡住，
	// 不能因为后面盘口变厚就按 calcLots 重算出 3 手（累计会变成 4）。
	if total != 3 {
		t.Errorf("累计成交应恰为计划的 3 手，得 %.0f 手（>3 说明剩余手数没被当作上限）", total)
	}
}

// ⑧ SetStops(0, 0) 必须真的把止损/止盈清掉，而不是被当成「不修改」。
func TestSetStopsZeroCancels(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 100, 90, 90, 1}, // 跌破原止损 95：若止损还在，这里会出场
		{100, 100, 90, 90, 1},
	})
	b0, b1, b2, b3 := bars[0].Start, bars[1].Start, bars[2].Start, bars[3].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b2) + 1, Last: 90, Bids: lv(89.9, 500), Asks: lv(90.1, 500)},
		{Ts: float64(b3) + 1, Last: 90, Bids: lv(89.9, 500), Asks: lv(90.1, 500)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			_, _ = c.Enter(1, 95, 500)
		case 1:
			c.SetStops(0, 0) // 移除止损与止盈
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatal("应成交")
	}
	if res.Trades[0].Reason == ExitStop {
		t.Errorf("SetStops(0,0) 后不该再按旧止损 95 出场，实际出事原因=%v", res.Trades[0].Reason)
	}
	if res.Trades[0].Reason != ExitEnd {
		t.Errorf("应由回测结束强平，得 %v", res.Trades[0].Reason)
	}
}

// ⑨ 限价单的手数要按**限价**（最坏成交价）算风险，不能按卖一。
func TestLimitLotsSizedFromLimitPrice(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 103, 99, 102, 1},
	})
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100, 500)},
		// 限价 102 触发：卖一 100（1 手）+ 卖二 101（大量）→ 实际均价接近 101
		{Ts: float64(b1) + 1, Last: 101, Bids: lv(100.9, 500),
			Asks: [5]Level{{Px: 100, Vol: 1}, {Px: 101, Vol: 500}}},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.EnterLimit(1, 102, 99, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.RiskMoney = 1000 // 按限价 102 算：risk=3 ⇒ 333 手；按卖一 100 算：risk=1 ⇒ 1000 手
	cfg.MarginCapPct = 1000
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatal("应成交")
	}
	// 实际每手风险 = |成交均价 - 99| ≈ 2；333 手 ≈ 666 元 < 1000 ✓
	// 若按卖一算成 1000 手，实际风险 ≈ 2000 元，超预算一倍。
	tr := res.Trades[0]
	if tr.Lots > 500 {
		t.Errorf("手数 %.0f 超过按限价估算的 333 手，实际风险会突破 RiskMoney", tr.Lots)
	}
	if risk := tr.Lots * tr.Risk; risk > cfg.RiskMoney*1.5 {
		t.Errorf("实际风险 %.0f 元远超 RiskMoney %.0f", risk, cfg.RiskMoney)
	}
}

// ⑩ 没有 tick 的 bar 要用 High/Low 兜底判出场，不能静默漏掉止损。
func TestBarGapFallsBackToHighLow(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 100, 85, 90, 1}, // 这根 bar 没有任何 tick，但 Low 跌穿止损 95
		{90, 90, 90, 90, 1},
	})
	b0, b1, b3 := bars[0].Start, bars[1].Start, bars[3].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		// bar2 故意不给 tick
		{Ts: float64(b3) + 1, Last: 90, Bids: lv(89.9, 500), Asks: lv(90.1, 500)},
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
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v bars=%d）", res.Rejected, res.Warnings, len(res.Trades))
	}
	tr := res.Trades[0]
	if tr.Reason != ExitStop {
		t.Fatalf("bar2 缺 tick 时应按 High/Low 兜底止损，得 reason=%v", tr.Reason)
	}
	if math.Abs(tr.ExitPx-95) > 1e-9 {
		t.Errorf("缺口兜底的止损成交价应用止损价 95（不用 Low 极值），得 %.2f", tr.ExitPx)
	}
}

// ⑪ 回测结束强平必须用最后一根 bar，而不是最后一根有行情的 bar。
func TestExitEndUsesLastBar(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1}, // 后面两根都没有 tick
		{120, 120, 120, 120, 1},
	})
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 90, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v bars=%d）", res.Rejected, res.Warnings, len(res.Trades))
	}
	tr := res.Trades[0]
	if tr.Reason != ExitEnd {
		t.Fatalf("应由结束强平，得 %v", tr.Reason)
	}
	if math.Abs(tr.ExitPx-120) > 1e-9 {
		t.Errorf("强平价应用最后一根 bar 的收盘 120，得 %.2f（用了更早的 bar 说明 e.cur 没更新）", tr.ExitPx)
	}
	// ExitTs 记最后一根 bar 的**结束**时刻：回测到此为止，不是到 bar 起点为止。
	if tr.ExitTs != bars[3].Start+60 {
		t.Errorf("强平时间应用最后一根 bar 的结束时刻 %d，得 %d", bars[3].Start+60, tr.ExitTs)
	}
}

// ⑫ 缺口 bar 上的跳空止损要按更差的开盘价成交，不能假设恰好在止损价。
func TestBarGapGapThroughStopUsesOpen(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{85, 86, 80, 82, 1}, // 无 tick：开盘就 85，远低于止损 95
		{82, 82, 82, 82, 1},
	})
	b0, b1, b3 := bars[0].Start, bars[1].Start, bars[3].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b3) + 1, Last: 82, Bids: lv(81.9, 500), Asks: lv(82.1, 500)},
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
	tr := res.Trades[0]
	if tr.Reason != ExitStop {
		t.Fatalf("应止损出场，得 %v", tr.Reason)
	}
	if math.Abs(tr.ExitPx-85) > 1e-9 {
		t.Errorf("跳空开盘 85 已跌破止损 95，成交价应为 85（更差），得 %.2f", tr.ExitPx)
	}
}

// ⑬ 缺口 bar 上的止盈要按 TargetFrac 部分平仓，不能整笔扫掉。
func TestBarGapTargetRespectsFrac(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{105, 130, 105, 128, 1}, // 无 tick：High 130 穿过止盈 120
		{128, 128, 128, 128, 1},
	})
	b0, b1, b3 := bars[0].Start, bars[1].Start, bars[3].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b3) + 1, Last: 128, Bids: lv(127.9, 500), Asks: lv(128.1, 500)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 90, 120)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MaxLots = 4
	cfg.RiskMoney = 1e6
	cfg.MarginCapPct = 1000
	cfg.TargetFrac = 0.5 // 半仓止盈
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatal("应成交")
	}
	// 4 手 × 0.5 = 2 手止盈，剩 2 手留到结束强平
	var targetLots float64
	for _, tr := range res.Trades {
		if tr.Reason == ExitTarget {
			targetLots += tr.Lots
		}
	}
	if targetLots != 2 {
		t.Errorf("TargetFrac=0.5、4 手仓应止盈 2 手，得 %.0f 手（整笔扫掉会记 4 手）", targetLots)
	}
	if len(res.Trades) < 2 {
		t.Errorf("应有止盈腿 + 剩余仓的强平腿，得 %d 条", len(res.Trades))
	}
}

// ⑭ 缺口 bar 落在强平窗口内时必须强平，不能因为没行情就不管。
func TestBarGapFlatBefore(t *testing.T) {
	// 时间轴：14:28 下单 → 14:29 成交（都有 tick）→ 14:30 无 tick 且进入强平窗口
	b0, b1, b2 := ts("2026-12-09 14:28"), ts("2026-12-09 14:29"), ts("2026-12-09 14:30")
	bars := []Bar{
		{Start: b0, Open: 100, High: 100, Low: 100, Close: 100},
		{Start: b1, Open: 100, High: 100, Low: 100, Close: 100},
		{Start: b2, Open: 100, High: 100, Low: 100, Close: 100},
	}
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		// b2 故意没有 tick
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			if _, err := c.Enter(1, 90, 500); err != nil {
				t.Fatalf("Enter: %v", err)
			}
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.FlatBefore = 30
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v）", res.Rejected, res.Warnings)
	}
	if res.Trades[0].Reason != ExitFlat {
		t.Errorf("14:30 起的缺口 bar 应触发强平，得 reason=%v（说明缺口没判 FlatBefore）", res.Trades[0].Reason)
	}
}

// ⑮ 长周期缺口 bar 即便起点在强平窗口之前，只要区间覆盖窗口就必须强平。
func TestBarGapLongBarCoversFlatWindow(t *testing.T) {
	b0, b1, b2 := ts("2026-12-09 10:00"), ts("2026-12-09 11:00"), ts("2026-12-09 14:00")
	bars := []Bar{
		{Start: b0, Open: 100, High: 100, Low: 100, Close: 100},
		{Start: b1, Open: 100, High: 100, Low: 100, Close: 100},
		// 14:00 起、60 分钟的 bar：起点不在强平窗口，但覆盖 14:30-15:00
		{Start: b2, Open: 100, High: 100, Low: 100, Close: 100},
	}
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		// b2 整段无 tick
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 90, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 3600 // 60 分钟一根
	cfg.FlatBefore = 30
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatal("应成交")
	}
	if res.Trades[0].Reason != ExitFlat {
		t.Errorf("14:00 起的 60 分钟缺口 bar 覆盖 14:30 强平窗口，应强平，得 %v", res.Trades[0].Reason)
	}
}

// ⑯ 同一秒、同方向的两笔独立开仓必须是两个回合，不能被合并成一个。
func TestRoundGroupingUsesLotIdentity(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
	})
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		// bar1 只有一笔行情：两张单在**同一秒**成交，方向相同
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 99, 500)
			_, _ = c.Enter(1, 99, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.RiskMoney = 1e6
	cfg.MaxLots = 2
	cfg.MarginCapPct = 1000
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 2 {
		t.Fatalf("两笔独立开仓应产生 2 条腿，得 %d", len(res.Trades))
	}
	if res.Trades[0].EntryTs != res.Trades[1].EntryTs {
		t.Fatalf("前提不成立：两笔应同秒成交，得 %d / %d", res.Trades[0].EntryTs, res.Trades[1].EntryTs)
	}
	if res.Trades[0].OpenID == res.Trades[1].OpenID {
		t.Fatalf("同秒同向的两笔开仓应有不同的 OpenID，得相同 %d", res.Trades[0].OpenID)
	}
	if rs := RS(res.Trades); len(rs) != 2 {
		t.Errorf("回合数应为 2，得 %d（同秒同向被合并成一个回合）", len(rs))
	}
}

// ⑰ bar 缓存键必须包含合约乘数：改乘数后旧缓存不能命中。
func TestBarsCachePathIncludesMult(t *testing.T) {
	a := barsCachePath("/tmp", "ap", 1800, 100, 200, 10)
	b := barsCachePath("/tmp", "ap", 1800, 100, 200, 5)
	if a == b {
		t.Fatalf("乘数 10 与 5 应产生不同的缓存路径，得相同: %s", a)
	}
	if barsCachePath("/tmp", "ap", 1800, 100, 200, 10) != a {
		t.Error("同参数的路径应稳定")
	}
}

// ⑱ 相同输入必须可重复：两次 Run 的 Trade 记录逐字段一致（含 Tag/OpenID）。
//
//	不同臂靠 Tag 区分，合并时同号仓不会互相合并。
func TestRoundGroupingDeterministicAndTagged(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}})
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
	}}
	runWithTag := func(tag string) []Trade {
		s := &testStrat{fn: func(i int, c Context) {
			if i == 0 {
				_, _ = c.Enter(1, 99, 500)
			}
		}}
		cfg := baseCfg(bars)
		cfg.Tag = tag
		cfg.Feed = feed
		cfg.BarSeconds = 60
		res, err := Run(s, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return res.Trades
	}

	// ① 可重复：相同输入两次跑，记录完全一致（不能含时间戳之类的运行标识）
	a := runWithTag("arm-a")
	b := runWithTag("arm-a")
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("每次 Run 各应 1 笔，得 %d / %d", len(a), len(b))
	}
	if a[0].OpenID != b[0].OpenID || a[0].Tag != b[0].Tag || a[0].EntryTs != b[0].EntryTs {
		t.Errorf("相同输入的两次 Run 应产生一致记录：%+v vs %+v", a[0], b[0])
	}

	// ② 不同 Tag 的两个臂：合并后仍是 2 个回合
	c := runWithTag("arm-b")
	if c[0].OpenID != a[0].OpenID {
		t.Logf("两个臂的 OpenID 恰巧不同（%d/%d），本测试主要验证 Tag 参与归组", a[0].OpenID, c[0].OpenID)
	}
	merged := append(append([]Trade{}, a...), c...)
	if rs := RS(merged); len(rs) != 2 {
		t.Errorf("两个不同 Tag 的臂合并后回合数应为 2，得 %d（Tag 没参与归组）", len(rs))
	}
}

// ⑲ 旧数据（OpenID=0）回退到 (EntryTs, Dir) 归组，不能全部塌成一个回合。
func TestRoundGroupingLegacyTrades(t *testing.T) {
	old := func(ts int64, dir Dir) Trade {
		return Trade{EntryTs: ts, Dir: dir, R: 1, Lots: 1}
	}
	// 两条不同时刻的旧数据 ⇒ 两个回合
	got := RS([]Trade{old(1000, 1), old(2000, 1)})
	if len(got) != 2 {
		t.Errorf("不同 EntryTs 的旧数据应为 2 个回合，得 %d", len(got))
	}
	// 同一秒同方向的旧数据 ⇒ 仍然合并（旧口径如此，无法区分）
	got = RS([]Trade{old(1000, 1), old(1000, 1)})
	if len(got) != 1 {
		t.Errorf("同秒同向的旧数据只能合并成 1 个回合，得 %d", len(got))
	}
}

// ⑳ MaxLots 是小数时，成交手数仍必须是整数。
func TestMaxLotsFractionStillInteger(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}})
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 1e6), Asks: lv(100.1, 1e6)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 1e6), Asks: lv(100.1, 1e6)},
	}}
	var seen []float64
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 99, 500)
		}
		if p := c.Position().Lots; p > 0 {
			seen = append(seen, p) // 直接看持仓手数：平仓时的 floor 会掩盖非整数仓
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.RiskMoney = 1e9 // 风险预算不设限，让 MaxLots 成为唯一约束
	cfg.MarginCapPct = 1000
	cfg.MaxLots = 1.5
	if _, err := Run(s, cfg); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 {
		t.Fatal("应建立持仓")
	}
	for _, p := range seen {
		if p != math.Trunc(p) {
			t.Errorf("MaxLots=1.5 时持仓手数应取整，实际持仓 %v 手", p)
		}
	}
}

// ㉑ 两条月份规则命中同一月份时必须报错，不能静默按顺序取第一条。
func TestSpecRuleMonthOverlapRejected(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "zz", Mult: 1, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			{Months: []int{1, 5}, FeeOpen: f(2)},
			{Months: []int{5, 9}, FeeOpen: f(3)}, // 月份 5 与上一条重叠
		},
	}
	if err := s.Validate(); err == nil {
		t.Fatal("月份 5 被两条规则同时覆盖，应报错")
	}
	// 不重叠时应通过
	s.Rules[1].Months = []int{9}
	if err := s.Validate(); err != nil {
		t.Fatalf("月份不重叠时不应报错：%v", err)
	}
}

// ㉒ 规格文件里后面的品种无效时，前面的品种不能已经被注册进全局表。
func TestLoadSpecFileAtomic(t *testing.T) {
	const good = "zz_atomic_good"
	body := `{"specs":[
		{"code":"` + good + `","mult":1,"marginRate":10,"feeOpen":1,"feeClose":1,"feeToday":1},
		{"code":"zz_atomic_bad","mult":1,"marginRate":10,"feeOpen":0,"feeClose":0,"feeToday":0}
	]}`
	p := t.TempDir() + "/spec.json"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSpecFile(p); err == nil {
		t.Fatal("第二个品种三个费率全 0，应报错")
	}
	if _, ok := LookupSpec(good); ok {
		t.Errorf("文件校验失败时不应留下已注册的规格 %q", good)
	}
}

// ㉓ 同时写 Contracts 与 Months 的规则，必须两个条件都满足才生效。
func TestSpecRuleConjunction(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "zz", Mult: 1, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			// 合约集合含 2601 与 2605，但只对 5 月生效：
			// zz2605 两条件都满足（有效规则），zz2601 合约命中的是「1 月」这条——
			// 旧实现命中合约就 return 100、跳过月份，会让 zz2601 也错误地吃到 9。
			{Contracts: []string{"zz2601", "zz2605"}, Months: []int{5}, FeeOpen: f(9)},
		},
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("该规则对 zz2605 有效，不应是死配置：%v", err)
	}
	if got := s.Effective("zz2601").FeeOpen; got != 1 {
		t.Errorf("zz2601 月份是 1、规则只认 5，应保持 feeOpen=1，得 %v", got)
	}
	if got := s.Effective("zz2605").FeeOpen; got != 9 {
		t.Errorf("zz2605 月份是 5，两条件都满足，应得 9，得 %v", got)
	}
}

// ㉔ 规则覆盖的乘数必须真的生效（否则行情换算与引擎量纲不一致）。
func TestSpecRuleMultOverride(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "zz", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{{Contracts: []string{"zz2601"}, Mult: f(3)}},
	}
	if got := s.Effective("zz2601").Mult; got != 3 {
		t.Errorf("zz2601 的乘数应被规则覆盖为 3，得 %v", got)
	}
	if got := s.Effective("zz2605").Mult; got != 10 {
		t.Errorf("未匹配规则的合约应保持 10，得 %v", got)
	}
}

// ㉕ Run 必须拒绝基础规格非法的配置（负保证金率会让保证金上限分支失效）。
func TestRunRejectsInvalidSpec(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}})
	cfg := baseCfg(bars)
	cfg.Spec.MarginRate = -5
	cfg.Feed = &mockFeed{}
	if _, err := Run(&testStrat{fn: func(int, Context) {}}, cfg); err == nil {
		t.Fatal("负保证金率应被 Run 拒绝")
	}
}

// ㉖ 规则覆盖值非法时校验要报错（负数乘数/保证金率、负费率）。
func TestSpecRuleInvalidOverrideRejected(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	base := Spec{Code: "zz", Mult: 1, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1}

	s1 := base
	s1.Rules = []SpecRule{{Contracts: []string{"zz2601"}, Mult: f(-1)}}
	if err := s1.Validate(); err == nil {
		t.Error("负的 mult 覆盖值应报错")
	}
	s2 := base
	s2.Rules = []SpecRule{{Contracts: []string{"zz2601"}, MarginRate: f(0)}}
	if err := s2.Validate(); err == nil {
		t.Error("为 0 的 marginRate 覆盖值应报错")
	}
	s3 := base
	s3.Rules = []SpecRule{{Contracts: []string{"zz2601"}, FeeOpen: f(-0.5)}}
	if err := s3.Validate(); err == nil {
		t.Error("负费率应报错")
	}
}

// ㉗ 合约专属规则与通用月份规则重叠是合法的（前者优先级更高），不能拒绝。
func TestSpecRuleContractOverridesMonthAllowed(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "zz", Mult: 1, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			{Months: []int{1, 5, 7, 9}, FeeOpen: f(2)},                       // 通用月份档
			{Contracts: []string{"zz2607"}, Months: []int{7}, FeeOpen: f(9)}, // 合约专属，覆盖 7 月
		},
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("合约专属规则覆盖月份规则应被允许，却报错：%v", err)
	}
	if got := s.Effective("zz2607").FeeOpen; got != 9 {
		t.Errorf("zz2607 应命中合约专属规则得 9，得 %v", got)
	}
	if got := s.Effective("zz2609").FeeOpen; got != 2 {
		t.Errorf("zz2609 应命中通用月份档得 2，得 %v", got)
	}
}

// ㉘ 两条**纯月份**规则重叠仍然必须拒绝（同优先级，顺序决定结果）。
func TestSpecRuleMonthOverlapStillRejected(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "zz", Mult: 1, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			{Months: []int{1, 7}, FeeOpen: f(2)},
			{Months: []int{7, 9}, FeeOpen: f(3)},
		},
	}
	if err := s.Validate(); err == nil {
		t.Fatal("两条纯月份规则都覆盖 7 月，应报错")
	}
}

// ㉙ 基础规格的单项负费率必须被拒绝（负费率等于手续费返还）。
func TestSpecNegativeFeeRejected(t *testing.T) {
	base := Spec{Code: "zz", Mult: 1, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1}
	for _, c := range []struct {
		name string
		mut  func(*Spec)
	}{
		{"feeOpen", func(s *Spec) { s.FeeOpen = -1 }},
		{"feeClose", func(s *Spec) { s.FeeClose = -0.5 }},
		{"feeToday", func(s *Spec) { s.FeeToday = -2 }},
	} {
		s := base
		c.mut(&s)
		if err := s.Validate(); err == nil {
			t.Errorf("负 %s 应被 Validate 拒绝", c.name)
		}
	}
	// 单项为 0（免费）仍然合法
	s := base
	s.FeeToday = 0
	if err := s.Validate(); err != nil {
		t.Errorf("feeToday=0 表示平今免费，应合法：%v", err)
	}
}

// ㉚ Run 也要拦住负费率的基础规格。
func TestRunRejectsNegativeFee(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}})
	cfg := baseCfg(bars)
	cfg.Spec.FeeOpen = -3
	cfg.Feed = &mockFeed{}
	if _, err := Run(&testStrat{fn: func(int, Context) {}}, cfg); err == nil {
		t.Fatal("负开仓费率应被 Run 拒绝")
	}
}

// ㉛ 更具体的「合约+月份」规则可以覆盖同一合约的通用合约规则（优先级 150 > 100）。
func TestSpecRuleContractSpecificOverridesGeneral(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "fu", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			{Contracts: []string{"fu2601", "fu2605", "fu2609"}, FeeOpen: f(2)}, // 100 分
			{Contracts: []string{"fu2605"}, Months: []int{5}, FeeOpen: f(9)},   // 150 分
		},
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("更具体的规则覆盖同一合约的通用规则应被允许，却报错：%v", err)
	}
	if got := s.Effective("fu2605").FeeOpen; got != 9 {
		t.Errorf("fu2605 应命中更具体的规则得 9，得 %v", got)
	}
	if got := s.Effective("fu2609").FeeOpen; got != 2 {
		t.Errorf("fu2609 应命中通用合约规则得 2，得 %v", got)
	}
}

// ㉜ 同优先级的重复合约仍然必须拒绝（顺序决定结果）。
func TestSpecRuleSamePriorityDuplicateRejected(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "fu", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			{Contracts: []string{"fu2605"}, FeeOpen: f(2)},
			{Contracts: []string{"fu2605"}, FeeOpen: f(3)},
		},
	}
	if err := s.Validate(); err == nil {
		t.Fatal("两条同优先级的合约规则都写 fu2605，应报错")
	}
}

// ㉝ 规格文件里同一品种代码出现两次必须报错，不能静默后者覆盖前者。
func TestLoadSpecFileDuplicateCode(t *testing.T) {
	body := `{"specs":[
		{"code":"zz_dup","mult":1,"marginRate":10,"feeOpen":1,"feeClose":1,"feeToday":1},
		{"code":"zz_dup","mult":2,"marginRate":10,"feeOpen":1,"feeClose":1,"feeToday":1}
	]}`
	p := t.TempDir() + "/spec.json"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSpecFile(p); err == nil {
		t.Fatal("品种代码重复应报错")
	}
}

// ㉞ 「通用合约组 → 其中某个合约的月份规则 → 再次声明通用合约组」必须报错。
//
//	第三条与第一条同档（100），对不满足月份条件的合约谁生效取决于顺序。
func TestSpecRuleInterleavedPriorityConflict(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "fu", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			// 关键：中间那条必须覆盖**全部**被通用规则碰过的合约，
			// 只存「最高档」的实现才会在这时候看不到之前的 100 档。
			{Contracts: []string{"fu2601"}, FeeOpen: f(2)},                   // 100
			{Contracts: []string{"fu2601"}, Months: []int{5}, FeeOpen: f(9)}, // 150
			{Contracts: []string{"fu2601"}, FeeOpen: f(3)},                   // 100，与第一条冲突
		},
	}
	if err := s.Validate(); err == nil {
		t.Fatal("第三条与第一条同为通用合约规则，应报错（否则月份不为 5 时走哪条取决于摆放顺序）")
	}
}

// ㉟ 同合约、同档位，但月份条件不相交 → 不会同时匹配，是合法配置。
func TestSpecRuleSamePriorityDisjointMonthsAllowed(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "fu", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			// 两条都真实有效：前者对 fu2601 生效、后者对 fu2605 生效，
			// 且不会同时匹配同一合约（fu2601 月份 1、fu2605 月份 5）。
			{Contracts: []string{"fu2601", "fu2605"}, Months: []int{1}, FeeOpen: f(2)},
			{Contracts: []string{"fu2601", "fu2605"}, Months: []int{5}, FeeOpen: f(3)},
		},
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("同档但月份不相交（1 月档 vs 5 月档）应被允许，却报错：%v", err)
	}
	if got := s.Effective("fu2601").FeeOpen; got != 2 {
		t.Errorf("fu2601 应命中 1 月档得 2，得 %v", got)
	}
	if got := s.Effective("fu2605").FeeOpen; got != 3 {
		t.Errorf("fu2605 应命中 5 月档得 3，得 %v", got)
	}
}

// ㊱ 同合约、同档位、月份相交 → 必须报错。
func TestSpecRuleSamePriorityOverlappingMonthsRejected(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "fu", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			{Contracts: []string{"fu2601"}, Months: []int{1, 5}, FeeOpen: f(2)},
			{Contracts: []string{"fu2601"}, Months: []int{5, 9}, FeeOpen: f(3)},
		},
	}
	if err := s.Validate(); err == nil {
		t.Fatal("月份 5 相交且同档，应报错")
	}
}

// ㊲ 合约与月份永不匹配的规则是死配置，必须拒绝。
func TestSpecRuleDeadConfigRejected(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "fu", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			// fu2601 的合约月份是 1，永远不满足 months=[5]
			{Contracts: []string{"fu2601"}, Months: []int{5}, FeeOpen: f(9)},
		},
	}
	if err := s.Validate(); err == nil {
		t.Fatal("合约 fu2601 与月份 5 永不匹配，应报错（死配置）")
	}
}

// ㊳ 声明了同一合约、但该合约的月份不满足规则条件时，不算实际生效对象。
//
//	两条都写 fu2601，却分别只作用于 fu2605 / fu2609 —— 不冲突。
func TestSpecRuleDeclaredButNotEffectiveNoConflict(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "fu", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			// 两条都声明 fu2601（月份 1，不满足 months=5，对它都不生效），
			// 但各自实际覆盖 fu2605 / fu2505，不会同时作用于任何合约。
			{Contracts: []string{"fu2601", "fu2605"}, Months: []int{5}, FeeOpen: f(2)},
			{Contracts: []string{"fu2601", "fu2505"}, Months: []int{5}, FeeOpen: f(3)},
		},
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("两条规则实际只作用于 fu2605 / fu2505，不应冲突：%v", err)
	}
	if got := s.Effective("fu2605").FeeOpen; got != 2 {
		t.Errorf("fu2605 应得 2，得 %v", got)
	}
	if got := s.Effective("fu2505").FeeOpen; got != 3 {
		t.Errorf("fu2505 应得 3，得 %v", got)
	}
	if got := s.Effective("fu2601").FeeOpen; got != 1 {
		t.Errorf("fu2601 月份是 1、两条规则都要求 5 月，应保持默认 1，得 %v", got)
	}
}

// ㊴ 实际作用于同一合约的同档规则仍然必须拒绝。
func TestSpecRuleActuallyOverlappingRejected(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{
		Code: "fu", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1,
		Rules: []SpecRule{
			{Contracts: []string{"fu2601", "fu2605"}, Months: []int{5}, FeeOpen: f(2)},
			{Contracts: []string{"fu2605", "fu2609"}, Months: []int{5}, FeeOpen: f(3)},
		},
	}
	if err := s.Validate(); err == nil {
		t.Fatal("两条规则都实际作用于 fu2605，应报错")
	}
}

// ㊵ 周五夜盘与下周日盘属**同一交易日**：平仓应算平今，而不是平昨。
func TestFridayNightSessionIsSameTradingDay(t *testing.T) {
	// 2026-12-11 是周五。夜盘 21:00 的 CTP TradingDay 是下周一 2026-12-14
	friNight := ts("2026-12-11 21:06") // 避开 21:00-21:05 禁开窗口
	monDay := ts("2026-12-14 09:00")
	bars := []Bar{
		{Start: friNight, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261214},
		{Start: friNight + 60, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261214},
		{Start: monDay, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261214},
		{Start: monDay + 60, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261214},
	}
	feed := &mockFeed{all: []Tick{
		{Ts: float64(friNight) + 1, Last: 100, TradingDay: "20261214", Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(friNight) + 61, Last: 100, TradingDay: "20261214", Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(monDay) + 1, Last: 100, TradingDay: "20261214", Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
		{Ts: float64(monDay) + 61, Last: 100, TradingDay: "20261214", Bids: lv(99.9, 500), Asks: lv(100.1, 500)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			_, _ = c.Enter(1, 99, 500) // 周五夜盘开仓
		case 2:
			_, _ = c.ExitAll() // 周一日盘平仓
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	spec, _ := BuiltinSpec("eb")
	spec.FeeClose = 1
	spec.FeeToday = 10 // 平今明显更贵，便于区分
	cfg.Spec = spec
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatalf("应成交（rejected=%d warns=%v bars=%d）", res.Rejected, res.Warnings, len(res.Trades))
	}
	tr := res.Trades[0]
	// 1 手：平今 10 元 vs 平昨 1 元。开仓费也按 1 计。
	// 每手费用：开仓 1 + 平今 10 = 11。若按自然日算成平昨，则只有 1 + 1 = 2。
	if per := tr.Fees / tr.Lots; per < 5 {
		t.Errorf("每手费用 %.2f 偏低（平今应为 11），说明周五夜盘被算成周六、平仓按平昨计费", per)
	}
}

// ㊶ 日收益分组要用交易所交易日：周五夜盘与周一日盘属同一天。
func TestDailyReturnsUsesTradingDay(t *testing.T) {
	friNight := ts("2026-12-11 21:06") // 避开 21:00-21:05 禁开窗口
	monDay := ts("2026-12-14 09:00")
	bars := []Bar{
		{Start: friNight, TradingDay: 20261214},
		{Start: friNight + 60, TradingDay: 20261214},
		{Start: monDay, TradingDay: 20261214},
		{Start: monDay + 60, TradingDay: 20261214},
		{Start: monDay + 120, TradingDay: 20261215},
	}
	eq := []float64{100, 101, 102, 103, 104}
	ret := DailyReturns(bars, eq, 100, DailyReturnsEnd{})
	// 前四根同属 20261214，只有跨到 20261215 时结算一次日收益
	if len(ret) != 2 {
		t.Fatalf("应产生 2 个日收益（20261214 一天 + 收尾 20261215），得 %d", len(ret))
	}
}

// ㊶b 尾段行情跨入新交易日时，结束强平的盈亏要记到新的一天，
// 不能并入末根 bar 所属日。
func TestDailyReturnsTailCrossesDay(t *testing.T) {
	bars := []Bar{
		{Start: 1, TradingDay: 101, Close: 100},
		{Start: 2, TradingDay: 101, Close: 101},
		{Start: 3, TradingDay: 102, Close: 102},
	}
	eq := []float64{1000, 1010, 1020} // 末项 = 结束强平后的最终权益（跨入 day 103）
	init := 1000.0
	end := DailyReturnsEnd{Day: 103, Crosses: []DailyCross{{Day: 102, Eq: 1015}}, LastBarEq: 1020}
	ret := DailyReturns(bars, eq, init, end)
	// 期望 3 天：day101 = 1010/1000-1；day102 结算在跨日采样 1015；
	// day103 = 最终权益 1020 / 1015 - 1。
	want := []float64{1010.0/1000 - 1, 1015.0/1010 - 1, 1020.0/1015 - 1}
	if len(ret) != len(want) {
		t.Fatalf("应产生 %d 个日收益，得 %d（%v）", len(want), len(ret), ret)
	}
	for i := range want {
		if math.Abs(ret[i]-want[i]) > 1e-12 {
			t.Errorf("第 %d 个日收益应 %.8f，得 %.8f", i, want[i], ret[i])
		}
	}
}

// ㊶c 尾段跨日但首笔尾段行情就已在新交易日（无跨日采样）：末根 bar 的日
// 用末根收盘采样结算，尾段盈亏全部记到新的一天。
func TestDailyReturnsTailCrossNoSample(t *testing.T) {
	bars := []Bar{
		{Start: 1, TradingDay: 101, Close: 100},
		{Start: 2, TradingDay: 102, Close: 101},
	}
	// equity[0] = day101 的收盘采样；equity[1] 被最终权益覆盖（尾段亏 15）
	eq := []float64{1005, 990}
	end := DailyReturnsEnd{Day: 103, LastBarEq: 1005}
	ret := DailyReturns(bars, eq, 1000, end)
	// day101 = 1005/1000-1；day102 无 bar 外变化 = 0；day103 尾段盈亏 = 990/1005-1
	want := []float64{1005.0/1000 - 1, 0.0, 990.0/1005 - 1}
	if len(ret) != len(want) {
		t.Fatalf("应产生 %d 个日收益，得 %d（%v）", len(want), len(ret), ret)
	}
	for i := range want {
		if math.Abs(ret[i]-want[i]) > 1e-12 {
			t.Errorf("第 %d 个日收益应 %.8f，得 %.8f", i, want[i], ret[i])
		}
	}
}

// ㊶d 尾段连续跨过多个交易日：每次跨日采样都要逐日结算，不能只留最后一次。
func TestDailyReturnsTailMultipleCrosses(t *testing.T) {
	bars := []Bar{
		{Start: 1, TradingDay: 101, Close: 100},
		{Start: 2, TradingDay: 102, Close: 101},
	}
	eq := []float64{1000, 970} // 末项 = 最终权益
	end := DailyReturnsEnd{
		Day: 104,
		Crosses: []DailyCross{
			{Day: 102, Eq: 1005}, // 尾段第一次跨日（102 → 103）
			{Day: 103, Eq: 990},  // 尾段第二次跨日（103 → 104）
		},
		LastBarEq: 1000,
	}
	ret := DailyReturns(bars, eq, 1000, end)
	// day101 = 1000/1000-1；day102 结算在 1005；day103 在 990；day104 = 970/990-1
	want := []float64{0.0, 1005.0/1000 - 1, 990.0/1005 - 1, 970.0/990 - 1}
	if len(ret) != len(want) {
		t.Fatalf("应产生 %d 个日收益，得 %d（%v）", len(want), len(ret), ret)
	}
	for i := range want {
		if math.Abs(ret[i]-want[i]) > 1e-12 {
			t.Errorf("第 %d 个日收益应 %.8f，得 %.8f", i, want[i], ret[i])
		}
	}
}

// ㊶e 尾段首笔行情就已在新交易日、之后又跨一天：末根 bar 的日用末根收盘
// 采样兜底，中间交易日用跨日采样结算。
func TestDailyReturnsTailCrossWithFallback(t *testing.T) {
	bars := []Bar{
		{Start: 1, TradingDay: 101, Close: 100},
	}
	eq := []float64{1000} // 被最终权益覆盖
	end := DailyReturnsEnd{
		Day: 103,
		Crosses: []DailyCross{
			{Day: 102, Eq: 995}, // 首笔尾段就在 102，跨到 103 时采样
		},
		LastBarEq: 1005,
	}
	ret := DailyReturns(bars, eq, 1000, end)
	// day101 = 1005/1000-1；day102 = 995/1005-1；day103 = 1000/995-1
	want := []float64{1005.0/1000 - 1, 995.0/1005 - 1, 1000.0/995 - 1}
	if len(ret) != len(want) {
		t.Fatalf("应产生 %d 个日收益，得 %d（%v）", len(want), len(ret), ret)
	}
	for i := range want {
		if math.Abs(ret[i]-want[i]) > 1e-12 {
			t.Errorf("第 %d 个日收益应 %.8f，得 %.8f", i, want[i], ret[i])
		}
	}
}

// ㊷ 止盈方向写反必须在下单时就被拒绝，不能等成交后立刻"命中止盈"。
func TestTargetOnWrongSideRejected(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}})
	var errLong, errShort error
	s := &testStrat{fn: func(i int, c Context) {
		if i != 0 {
			return
		}
		_, errLong = c.Enter(1, 90, 95)     // 多头止盈 95 低于现价 100
		_, errShort = c.Enter(-1, 110, 105) // 空头止盈 105 高于现价 100
	}}
	cfg := baseCfg(bars)
	cfg.Feed = &mockFeed{all: []Tick{{Ts: float64(bars[0].Start) + 1, Last: 100}}}
	cfg.BarSeconds = 60
	if _, err := Run(s, cfg); err != nil {
		t.Fatal(err)
	}
	if errLong == nil {
		t.Error("多头止盈 95 < 现价 100，应被拒绝")
	}
	if errShort == nil {
		t.Error("空头止盈 105 > 现价 100，应被拒绝")
	}
}

// ㊸ 缓存往返必须保留 TradingDay，否则命中缓存后日收益又退回自然日推算。
func TestCacheRoundTripKeepsTradingDay(t *testing.T) {
	dir := t.TempDir()
	in := []Bar{
		{Start: 1000, Open: 1, High: 2, Low: 0.5, Close: 1.5, Volume: 10, TradingDay: 20261214},
		{Start: 1060, Open: 1.5, High: 3, Low: 1, Close: 2, Volume: 20, TradingDay: 20261214},
	}
	p := dir + "/x.csv"
	if err := saveBarsFile(p, in); err != nil {
		t.Fatal(err)
	}
	out, err := loadBarsFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("应读回 2 根，得 %d", len(out))
	}
	for i := range out {
		if out[i].TradingDay != in[i].TradingDay {
			t.Errorf("第 %d 根 TradingDay 丢了：%d != %d", i, out[i].TradingDay, in[i].TradingDay)
		}
	}
}

// ㊹ SplitHalf 遇到同秒开仓也要能均分，不能把同秒的全塞进前半。
func TestSplitHalfWithSameEntryTs(t *testing.T) {
	tr := func(id int64, r float64) Trade {
		return Trade{EntryTs: 1000, Dir: 1, R: r, Lots: 1, Risk: 1, OpenID: id} // 同秒、不同开仓笔
	}
	trades := []Trade{tr(1, 1), tr(2, 2), tr(3, 3), tr(4, 4)}
	a, b := SplitHalf(trades)
	if a.N == 0 || b.N == 0 {
		t.Fatalf("同秒的 4 笔应均分成 2/2，得前半 %d / 后半 %d", a.N, b.N)
	}
	if a.N != 2 || b.N != 2 {
		t.Errorf("应各 2 笔，得 %d / %d", a.N, b.N)
	}
}

// ㊺ SplitHalf 不能把一个回合的多条腿拆到前后两半。
func TestSplitHalfKeepsRoundsIntact(t *testing.T) {
	trades := []Trade{
		{OpenID: 1, EntryTs: 100, Dir: 1, R: 1, Lots: 1, Risk: 1}, // 回合1 腿1
		{OpenID: 1, EntryTs: 100, Dir: 1, R: 2, Lots: 1, Risk: 1}, // 回合1 腿2（同一笔的部分平仓）
		{OpenID: 2, EntryTs: 200, Dir: 1, R: 3, Lots: 1, Risk: 1}, // 回合2
	}
	a, b := SplitHalf(trades)
	if a.N+b.N != 2 {
		t.Errorf("两个回合切半后总数应守恒为 2，得 %d（回合被拆开了）", a.N+b.N)
	}
	if a.N != 1 || b.N != 1 {
		t.Errorf("应各 1 个回合，得 %d / %d", a.N, b.N)
	}
}

// ㊻ 限价单建仓被拒时必须回退盘口消耗，否则同一 tick 后面的委托只能吃更深的档。
func TestLimitRejectRestoresBook(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{98, 98, 98, 98, 1},
	})
	b0, b1 := bars[0].Start, bars[1].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 500), Asks: lv(100, 500)},
		// 卖一 98 只有 1 手，卖二 99 有 100 手
		{Ts: float64(b1) + 1, Last: 98, Bids: lv(97.9, 500),
			Asks: [5]Level{{Px: 98, Vol: 1}, {Px: 99, Vol: 100}}},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			// A：正常成交，吃掉卖一那 1 手
			_, _ = c.EnterLimit(1, 105, 90, 500)
			// B：止损 99，成交价 98 时 99 > 98 → doEnter 拒；此时盘口应回退到
			//    「A 已吃光卖一」的状态，而不是被清空
			_, _ = c.EnterLimit(1, 105, 99, 500)
			// C：应吃到卖二 99（卖一已被 A 吃掉、B 没有真的成交）
			_, _ = c.EnterLimit(1, 105, 90, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MaxLots = 1
	cfg.RiskMoney = 1e6
	cfg.MarginCapPct = 1000
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) < 2 {
		t.Fatalf("A 与 C 两张应成交，得 %d 条腿", len(res.Trades))
	}
	if got := res.Trades[0].EntryPx; math.Abs(got-98) > 1e-9 {
		t.Errorf("A 应吃卖一 98，得 %.2f", got)
	}
	// C 必须吃到卖二 99：卖一被 A 吃掉是真实的，B 被拒后不能把这份消耗也清掉。
	// 若回退值被错误地置零，C 会重复使用卖一、成交在 98。
	if got := res.Trades[1].EntryPx; math.Abs(got-99) > 1e-9 {
		t.Errorf("C 应吃卖二 99（卖一已被 A 消耗、B 未成交），得 %.2f；说明被拒时盘口消耗被清空了", got)
	}
}

// ㊼ SplitHalf 对旧数据（OpenID=0）要按 (Tag, EntryTs, Dir) 归组，
//
//	否则同标签同方向的旧记录会全并成一个回合。
func TestSplitHalfLegacyGroupingUsesEntryTs(t *testing.T) {
	old := func(ts int64, r float64) Trade {
		return Trade{Tag: "legacy", EntryTs: ts, Dir: 1, R: r, Lots: 1, Risk: 1} // OpenID=0
	}
	trades := []Trade{old(1000, 1), old(2000, 2)}
	a, b := SplitHalf(trades)
	if a.N+b.N != 2 {
		t.Errorf("两条不同时刻的旧记录应是 2 个回合，得 %d（缺 EntryTs 会并成 1 个）", a.N+b.N)
	}
	if a.N != 1 || b.N != 1 {
		t.Errorf("应各 1 个回合，得 %d / %d", a.N, b.N)
	}
}
