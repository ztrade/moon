package backtest

import (
	"errors"
	"math"
	"testing"
)

// 这组测试锁死六条「会让回测结论不可信」的缺陷，防止以后改回去。

// ① OnTick 阶段 History 不能看到当前 bar 的最终 OHLC（未来函数）。
func TestHistoryAsOfInOnTick(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 110, 90, 105, 1}, // 当前的 bar：High/Low 是整根的结果
	})
	var seenInTick, seenInBar int
	s := &testStrat{fn: func(i int, c Context) {
		if i == 2 { // bar2 的 OnBar：已收盘，应该看得到这根
			seenInBar = len(c.History(10))
		}
	}}
	// OnTick 在 bar2 形成过程中检查
	feed := &mockFeed{all: []Tick{
		{Ts: float64(bars[0].Start) + 1, Last: 100},
		{Ts: float64(bars[1].Start) + 1, Last: 100},
		{Ts: float64(bars[2].Start) + 1, Last: 100},
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	s.fn = func(i int, c Context) {
		if i == 2 {
			seenInBar = len(c.History(10))
		}
	}
	s.onTick = func(c Context) {
		if c.Now() == bars[2].Start {
			// 正在形成 bar2：只能看到 bar0/bar1 两根
			seenInTick = len(c.History(10))
		}
	}
	if _, err := Run(s, cfg); err != nil {
		t.Fatal(err)
	}
	if seenInTick != 2 {
		t.Errorf("OnTick 里应只看到 2 根已收盘 bar，得 %d（多于 2 说明泄漏了未收盘 bar）", seenInTick)
	}
	if seenInBar != 3 {
		t.Errorf("OnBar 里应看到 3 根，得 %d", seenInBar)
	}
}

// ② 本笔行情有开仓成交，不能因此跳过已有持仓的止损判定。
func TestExistingStopNotSkippedByNewEntry(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 100, 88, 90, 1}, // 已有持仓的止损（95）在这里触发
	})
	b0, b1, b2 := bars[0].Start, bars[1].Start, bars[2].Start
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Bids: lv(99.9, 50), Asks: lv(100.1, 50)},
		{Ts: float64(b1) + 1, Last: 100, Bids: lv(99.9, 50), Asks: lv(100.1, 50)},
		// bar2 的第一笔同时是「新单成交」和「老仓跌破止损」
		{Ts: float64(b2) + 1, Last: 90, Bids: lv(89.9, 50), Asks: lv(90.1, 50)},
	}}
	var opened2 bool
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			_, _ = c.Enter(1, 95, 500)
		case 1:
			opened2 = true
			_, _ = c.Enter(1, 85, 500) // 第二笔：在 bar2 成交
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !opened2 {
		t.Fatal("第二笔没下成")
	}
	// 第一笔必须在 bar2 因止损离场，而不是被「本笔有开仓成交」挡掉
	var hit bool
	for _, tr := range res.Trades {
		if math.Abs(tr.StopPx-95) < 1e-9 && tr.Reason == ExitStop {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("已有持仓的止损被新开仓跳过了，trades=%+v", res.Trades)
	}
}

// ③ 保证金上限要扣掉已有持仓占用，否则加仓能顶穿上限。
func TestMarginCapAccountsForExistingPosition(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
	})
	feed := &mockFeed{all: []Tick{
		{Ts: float64(bars[0].Start) + 1, Last: 100, Bids: lv(99.9, 1e6), Asks: lv(100.1, 1e6)},
		{Ts: float64(bars[1].Start) + 1, Last: 100, Bids: lv(99.9, 1e6), Asks: lv(100.1, 1e6)},
		{Ts: float64(bars[2].Start) + 1, Last: 100, Bids: lv(99.9, 1e6), Asks: lv(100.1, 1e6)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 99.9, 500)
		}
		if i == 1 {
			_, _ = c.Enter(1, 99.9, 500) // 再加一笔
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MarginCapPct = 20 // 收紧到 20%，让上限真正起作用
	cfg.MaxLots = 1e6     // 排除 RiskMoney/MaxLots 的干扰，只测保证金
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatal("应有结束强平的一笔")
	}
	// 每手保证金 = 100 × 14% = 14 元（价格已是每手价）；额度 = 100000 × 20% = 20000
	// ⇒ 最多 1428 手。若不扣已有持仓，第二笔会再开 1428 手，总 2856 手（保证金翻倍超限）。
	got := res.Trades[0].Lots
	if got > 2000 {
		t.Errorf("持仓手数 %.0f 超出保证金上限（应约 1428 手），说明加仓没扣已有占用", got)
	}
	if got < 1000 {
		t.Errorf("持仓手数 %.0f 偏小，保证金截断可能算错", got)
	}
}

// ④ 数据源报错必须让回测失败，不能静默降级。
type errFeed struct{}

func (errFeed) Ticks(from, to int64) ([]Tick, error) {
	return nil, errors.New("feed down")
}

func TestFeedErrorFailsBacktest(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}})
	cfg := baseCfg(bars)
	cfg.Feed = errFeed{}
	cfg.BarSeconds = 60
	if _, err := Run(&testStrat{fn: func(int, Context) {}}, cfg); err == nil {
		t.Fatal("数据源报错时 Run 必须返回错误，不能继续跑出结果")
	}
}

// ⑤ 手数要按盘口（实际能成交的价）算，不能只按 Last。
func TestLotsSizedFromExecutablePrice(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
	})
	// 卖一远高于 Last：按 Last 算会多开手数
	feed := &mockFeed{all: []Tick{
		{Ts: float64(bars[0].Start) + 1, Last: 100, Bids: lv(99.9, 1e6), Asks: lv(110, 1e6)},
		{Ts: float64(bars[1].Start) + 1, Last: 100, Bids: lv(99.9, 1e6), Asks: lv(110, 1e6)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 99, 500) // 风险距离按成交价算 = 110-99 = 11
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.RiskMoney = 1100 // 期望 1100/11/mult
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) == 0 {
		t.Fatal("应成交一笔")
	}
	got := res.Trades[0]
	// 按 Last=100 算会得 1100/(100-99)=1100 手 → 保证金上限截断；
	// 按可成交价 110 算则风险距离 11，手数应是 1100/(11*mult)。
	if got.Risk < 10 {
		t.Errorf("每手风险应接近 11（按成交价 110 与止损 99 算），得 %.2f", got.Risk)
	}
	if got.EntryPx < 109 {
		t.Errorf("成交价应是卖一 110 附近，得 %.2f", got.EntryPx)
	}
}

// ⑥ 限价单只看 Last 穿越会造出不存在的成交：卖一还在限价外时不能成交。
func TestLimitWaitsWhenAskAboveLimit(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 100, 100, 100, 1},
		{100, 100, 100, 100, 1},
	})
	feed := &mockFeed{all: []Tick{
		{Ts: float64(bars[0].Start) + 1, Last: 100, Bids: lv(99.9, 50), Asks: lv(100.1, 50)},
		// Last 跌到 98（穿过限价 99），但卖一还挂在 100 —— 买不到
		{Ts: float64(bars[1].Start) + 1, Last: 98, Bids: lv(97.9, 50), Asks: lv(100, 50)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.EnterLimit(1, 99, 90, 500)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 0 {
		t.Fatalf("卖一 100 高于买限价 99 时不该成交，得 %+v", res.Trades)
	}
}
