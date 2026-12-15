package backtest

import (
	"math"
	"sort"
	"testing"
)

// lv 构造只有一档的盘口，简化测试写法。
func lv(px, vol float64) [5]Level {
	var l [5]Level
	l[0] = Level{Px: px, Vol: vol}
	return l
}

// mockFeed 用固定 tick 序列喂引擎，验证 tick 级撮合路径。
// 之前 engine_test 全部走 bar 模式，tick 路径（tickLoop/盘口成交）没有覆盖。
type mockFeed struct{ all []Tick }

func (m *mockFeed) Ticks(from, to int64) ([]Tick, error) {
	var out []Tick
	for _, t := range m.all {
		if int64(t.Ts) >= from && int64(t.Ts) < to {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ts < out[j].Ts })
	return out, nil
}

func tickBars() []Bar {
	return []Bar{
		{Start: ts("2026-12-09 10:00"), Open: 100, High: 100, Low: 100, Close: 100},
		{Start: ts("2026-12-09 10:01"), Open: 100, High: 100, Low: 100, Close: 100},
		{Start: ts("2026-12-09 10:02"), Open: 100, High: 100, Low: 100, Close: 100},
	}
}

// TestTickEntryUsesAsk 验证入场用「卖一」成交，而不是 bar 开盘价。
func TestTickEntryUsesAsk(t *testing.T) {
	bars := tickBars()
	b1 := ts("2026-12-09 10:01")
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b1), Last: 100.5, Bids: lv(100.0, 50), Asks: lv(101.0, 50)},
		{Ts: float64(b1 + 30), Last: 100.5, Bids: lv(100.0, 50), Asks: lv(101.0, 50)},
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
	// 三根 bar 结束仍未触及止损，持仓被强制平掉；入场价应是卖一 101
	if len(res.Trades) == 0 {
		t.Fatal("应产生一笔交易")
	}
	if got := res.Trades[0].EntryPx; math.Abs(got-101.0) > 1e-9 {
		t.Errorf("入场应按卖一 101 成交，得 %.4f", got)
	}
}

// TestTickStopUsesBid 验证多头止损按「买一」成交（比 bar 级 min(open,stop) 更差）。
func TestTickStopUsesBid(t *testing.T) {
	bars := tickBars()
	b1 := ts("2026-12-09 10:01")
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b1), Last: 100.5, Bids: lv(100.0, 50), Asks: lv(101.0, 50)},
		{Ts: float64(b1 + 30), Last: 95.0, Bids: lv(94.5, 50), Asks: lv(95.0, 50)}, // 跌破止损 97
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
	if len(res.Trades) != 1 {
		t.Fatalf("应 1 笔，得 %d", len(res.Trades))
	}
	tr := res.Trades[0]
	if tr.Reason != ExitStop {
		t.Errorf("应为止损出场，得 %v", tr.Reason)
	}
	if math.Abs(tr.ExitPx-94.5) > 1e-9 {
		t.Errorf("多头止损应按买一 94.5 成交，得 %.4f", tr.ExitPx)
	}
}

// TestTickShortStopUsesAsk 空头止损按「卖一」成交。
func TestTickShortStopUsesAsk(t *testing.T) {
	bars := tickBars()
	b1 := ts("2026-12-09 10:01")
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b1), Last: 100.0, Bids: lv(99.0, 50), Asks: lv(99.5, 50)},
		{Ts: float64(b1 + 30), Last: 104.0, Bids: lv(103.5, 50), Asks: lv(104.5, 50)}, // 涨破止损 103
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(-1, 103, 0)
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
	if len(res.Trades) != 1 {
		t.Fatalf("应 1 笔，得 %d", len(res.Trades))
	}
	tr := res.Trades[0]
	if tr.Reason != ExitStop {
		t.Errorf("应为止损出场，得 %v", tr.Reason)
	}
	if math.Abs(tr.ExitPx-104.5) > 1e-9 {
		t.Errorf("空头止损应按卖一 104.5 成交，得 %.4f", tr.ExitPx)
	}
}
