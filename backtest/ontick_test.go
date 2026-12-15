package backtest

import (
	"math"
	"testing"
)

// tickStrat 只在 OnTick 里决策，用来验证 tick 级策略能力。
type tickStrat struct {
	ticks   int
	ordered bool
	badTick bool
}

func (s *tickStrat) Name() string          { return "tickstrat" }
func (s *tickStrat) ParamSpec() []ParamDef { return nil }
func (s *tickStrat) Init(p Params) error   { return nil }
func (s *tickStrat) OnBar(c Context)       {}

func (s *tickStrat) OnTick(c Context) {
	s.ticks++
	t := c.Tick()
	if t == nil {
		s.badTick = true
		return
	}
	// OnTick 里的 History 不应包含正在形成的那根 bar 之后的数据
	if c.Position().IsZero() && !s.ordered {
		s.ordered = true
		// 在第一条 tick 下单，应由第二条 tick 成交
		_, _ = c.Enter(1, t.Last-10, 0)
	}
}

// 验证 1：OnTick 被逐 tick 调用；2：tick 级下单由**下一个** tick 成交（不是当笔）。
func TestOnTickOrderFillsOnNextTick(t *testing.T) {
	bars := []Bar{
		{Start: ts("2026-12-09 10:00"), Open: 100, High: 100, Low: 100, Close: 100},
		{Start: ts("2026-12-09 10:01"), Open: 100, High: 100, Low: 100, Close: 100},
	}
	b0 := ts("2026-12-09 10:00")
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0), Last: 100, Bids: lv(99.5, 50), Asks: lv(100.5, 50)},
		{Ts: float64(b0 + 1), Last: 101, Bids: lv(100.5, 50), Asks: lv(101.5, 50)},
		{Ts: float64(b0 + 2), Last: 102, Bids: lv(101.5, 50), Asks: lv(102.5, 50)},
	}}
	s := &tickStrat{}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MaxLots = 1
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if s.badTick {
		t.Error("OnTick 里 c.Tick() 返回了 nil")
	}
	if s.ticks == 0 {
		t.Fatal("OnTick 从未被调用")
	}
	if len(res.Trades) == 0 {
		t.Fatal("tick 级下单没有成交")
	}
	// 第一条 tick 下单 → 第二条 tick 的卖一(101.5)成交
	if got := res.Trades[0].EntryPx; math.Abs(got-101.5) > 1e-9 {
		t.Errorf("应在下一 tick 按卖一 101.5 成交，得 %.4f", got)
	}
}

// 验证：bar 策略（不实现 TickAware）的行为与之前完全一致。
func TestBarOnlyStrategyUnaffected(t *testing.T) {
	bars := tickBars()
	b1 := ts("2026-12-09 10:01")
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b1), Last: 100.5, Bids: lv(100.0, 50), Asks: lv(101.0, 50)},
		{Ts: float64(b1 + 30), Last: 95.0, Bids: lv(94.5, 50), Asks: lv(95.0, 50)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 97, 0)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	cfg.MaxLots = 1
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 1 || res.Trades[0].Reason != ExitStop {
		t.Fatalf("bar 策略应正常止损，得 %+v", res.Trades)
	}
	if got := res.Trades[0].EntryPx; math.Abs(got-101.0) > 1e-9 {
		t.Errorf("入场仍应按次根首笔卖一 101.0，得 %.4f", got)
	}
}
