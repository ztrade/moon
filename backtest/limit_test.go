package backtest

import (
	"math"
	"testing"
)

// 限价单的核心语义：**价格没到就不成交**，到了则以更优的价格成交。
//
// 这是与市价单的根本区别：市价单赌「能不能立刻成交」（看盘口量），
// 限价单赌「价格会不会来」（看价）。回测里混为一谈，就无法回答
// 「挂限价单能不能改善成交价、会不会错过机会」。
func TestLimitOrderMissesPrice(t *testing.T) {
	bars := tickBars()
	b1 := ts("2026-12-09 10:01")
	// 全程 last ≥ 100，买单挂在 99 → 永远不成交
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b1), Last: 100.5, Bids: lv(100.0, 50), Asks: lv(101.0, 50)},
		{Ts: float64(b1 + 30), Last: 100.2, Bids: lv(100.0, 50), Asks: lv(100.5, 50)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.EnterLimit(1, 99, 95, 0)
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
	if len(res.Trades) != 0 {
		t.Fatalf("价格没到 99，限价买单不应成交，却成交了：%+v", res.Trades)
	}
}

// 价格到了，且比限价更优：成交价取更优的一方（买以更低者成交）。
func TestLimitOrderFillsAtBetterPrice(t *testing.T) {
	bars := tickBars()
	b1 := ts("2026-12-09 10:01")
	// 第一条 tick last=98 ≤ 限价 99 → 以 98 成交（比 99 更优）
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b1), Last: 98, Bids: lv(97.5, 50), Asks: lv(98.5, 50)},
		{Ts: float64(b1 + 30), Last: 98, Bids: lv(97.5, 50), Asks: lv(98.5, 50)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.EnterLimit(1, 99, 95, 0)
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
	if len(res.Trades) == 0 {
		t.Fatal("价格已到 98，限价买单应成交")
	}
	if got := res.Trades[0].EntryPx; math.Abs(got-98.5) > 1e-9 {
		t.Errorf("应吃卖一 98.5 成交（不是最新价 98：卖一挂在 98.5 时按 98 成交是不存在的），得 %.4f", got)
	}
}

// 市价单在同样行情下必然成交，且吃对手方盘口（与限价单形成对照）。
func TestMarketOrderAlwaysFills(t *testing.T) {
	bars := tickBars()
	b1 := ts("2026-12-09 10:01")
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b1), Last: 100.5, Bids: lv(100.0, 50), Asks: lv(101.0, 50)},
		{Ts: float64(b1 + 30), Last: 100.5, Bids: lv(100.0, 50), Asks: lv(101.0, 50)},
	}}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 95, 0) // 市价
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
	if len(res.Trades) == 0 {
		t.Fatal("市价单应成交")
	}
	if got := res.Trades[0].EntryPx; math.Abs(got-101.0) > 1e-9 {
		t.Errorf("市价买应按卖一 101.0 成交，得 %.4f", got)
	}
}
