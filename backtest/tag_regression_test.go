package backtest

import (
	"math"
	"testing"
)

type reuseTickFeed struct {
	buf    []Tick
	b0, b1 int64
}

func (f *reuseTickFeed) Ticks(from, to int64) ([]Tick, error) {
	if len(f.buf) == 0 {
		f.buf = make([]Tick, 1)
	}
	switch {
	case from == f.b0 && to == f.b0+60:
		f.buf[0] = Tick{
			Ts: float64(from) + 1, Last: 100, Volume: 100,
			Bids: lv(99, 500), Asks: lv(101, 500), TradingDay: "20261209",
		}
		return f.buf, nil
	case from == f.b1 && to == f.b1+60:
		f.buf[0] = Tick{
			Ts: float64(from) + 1, Last: 100, Volume: 100,
			Bids: lv(99, 500), Asks: lv(101, 500), TradingDay: "20261209",
		}
		return f.buf, nil
	default:
		// Simulate a data source that reuses its tick buffer even for an empty
		// later query: the previously returned slice now holds garbage.
		f.buf[0].Last = 24
		f.buf[0].Bids[0].Px = 24
		f.buf[0].Asks[0].Px = 24
		return nil, nil
	}
}

func TestExitEndUsesOwnedLastTickWhenFeedReusesBuffer(t *testing.T) {
	b0 := ts("2026-12-09 10:00")
	b1 := b0 + 60
	bars := []Bar{
		{Start: b0, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
		{Start: b1, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
	}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 50, 0)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Feed = &reuseTickFeed{b0: b0, b1: b1}
	cfg.BarSeconds = 60
	cfg.MaxLots = 1
	cfg.To = b1 + 120
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 1 {
		t.Fatalf("trades = %+v", res.Trades)
	}
	if got := res.Trades[0].ExitPx; math.Abs(got-99) > 1e-9 {
		t.Fatalf("end close price = %v, want original bid 99 (lastTick buffer was overwritten)", got)
	}
}

func TestBarWindowSurvivesGapQueryOnReusedTickFeed(t *testing.T) {
	b0 := ts("2026-12-09 10:00")
	b1 := b0 + 120
	bars := []Bar{
		{Start: b0, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
		{Start: b1, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
	}
	for _, mode := range []string{"single", "portfolio"} {
		t.Run(mode, func(t *testing.T) {
			feed := &reuseTickFeed{b0: b0, b1: b1}
			var last []float64
			strategy := &testStrat{
				fn: func(int, Context) {},
				onTick: func(c Context) {
					last = append(last, c.Tick().Last)
				},
			}
			var err error
			if mode == "portfolio" {
				cfg := pfCfg(SymbolConfig{Spec: pfSpec("rb", 0.1), Bars: bars, Feed: feed})
				_, err = RunPortfolio(strategy, cfg)
			} else {
				cfg := baseCfg(bars)
				cfg.Feed = feed
				cfg.BarSeconds = 60
				_, err = Run(strategy, cfg)
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(last) != 2 || last[0] != 100 || last[1] != 100 {
				t.Fatalf("tick prices = %v, want [100 100]", last)
			}
		})
	}
}

func TestTickTradingDayFallsBackForInvalidString(t *testing.T) {
	e := &engine{}
	t1 := &Tick{Ts: float64(ts("2026-12-09 10:00")), TradingDay: "bad-day"}
	if got, want := e.tickTradingDay(t1), TradingDay(int64(t1.Ts)); got != want || got == 0 {
		t.Fatalf("invalid trading day fallback = %d, want %d", got, want)
	}
	t2 := &Tick{Ts: float64(ts("2026-12-10 10:00")), TradingDay: "bad-day"}
	if got, want := e.tickTradingDay(t2), TradingDay(int64(t2.Ts)); got != want || got == 0 {
		t.Fatalf("second invalid trading day fallback = %d, want %d", got, want)
	}
}

type sharedSliceFeed struct {
	ticks []Tick
}

func (f *sharedSliceFeed) Ticks(from, to int64) ([]Tick, error) {
	for i := range f.ticks {
		if int64(f.ticks[i].Ts) >= from && int64(f.ticks[i].Ts) < to {
			return f.ticks[i : i+1], nil
		}
	}
	return nil, nil
}

func TestContextTickDoesNotMutateSharedFeed(t *testing.T) {
	b0 := ts("2026-12-09 10:00")
	b1 := b0 + 60
	bars := []Bar{
		{Start: b0, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
		{Start: b1, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
	}
	feed := &sharedSliceFeed{ticks: []Tick{{
		Ts: float64(b1) + 1, Last: 100, Volume: 100,
		Bids: lv(99, 500), Asks: lv(101, 500), TradingDay: "20261209",
	}}}
	strat := func() *testStrat {
		return &testStrat{
			fn: func(i int, c Context) {
				if i == 0 {
					_, _ = c.Enter(1, 50, 0)
				}
			},
			onTick: func(c Context) {
				// A strategy may write through the returned *Tick; it must not
				// corrupt the reusable feed buffer for the next backtest.
				t := c.Tick()
				t.Asks[0].Px = 150
				t.Bids[0].Px = 150
				t.Last = 150
			},
		}
	}
	run := func() float64 {
		cfg := baseCfg(bars)
		cfg.Feed = feed
		cfg.BarSeconds = 60
		cfg.MaxLots = 1
		res, err := Run(strat(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Trades) == 0 {
			t.Fatal("no trade")
		}
		return res.Trades[0].EntryPx
	}
	if got := run(); math.Abs(got-101) > 1e-9 {
		t.Fatalf("first entry = %v, want 101", got)
	}
	if got := run(); math.Abs(got-101) > 1e-9 {
		t.Fatalf("second entry = %v, want 101 (shared feed tick was mutated)", got)
	}
}

func TestContextTickSavedPointerNotOverwrittenByNextTick(t *testing.T) {
	b0 := ts("2026-12-09 10:00")
	bars := []Bar{
		{Start: b0, Open: 100, High: 110, Low: 100, Close: 110, TradingDay: 20261209},
	}
	feed := &mockFeed{all: []Tick{
		{Ts: float64(b0) + 1, Last: 100, Volume: 100, Bids: lv(99, 500), Asks: lv(101, 500), TradingDay: "20261209"},
		{Ts: float64(b0) + 2, Last: 110, Volume: 100, Bids: lv(109, 500), Asks: lv(111, 500), TradingDay: "20261209"},
	}}
	var saved []*Tick
	strat := &testStrat{
		fn: func(int, Context) {},
		onTick: func(c Context) {
			saved = append(saved, c.Tick())
		},
	}
	cfg := baseCfg(bars)
	cfg.Feed = feed
	cfg.BarSeconds = 60
	if _, err := Run(strat, cfg); err != nil {
		t.Fatal(err)
	}
	if len(saved) < 2 {
		t.Fatalf("saved ticks = %d, want >= 2", len(saved))
	}
	if saved[0] == saved[1] {
		t.Fatal("Context.Tick() reused pointer across callbacks")
	}
	if saved[0].Last != 100 || saved[1].Last != 110 {
		t.Fatalf("saved last prices = %v, %v; want 100, 110", saved[0].Last, saved[1].Last)
	}
}

func TestContextBarSavedViewStableAcrossCallbacks(t *testing.T) {
	b0 := ts("2026-12-09 10:00")
	b1 := b0 + 60
	bars := []Bar{
		{Start: b0, Open: 100, High: 100, Low: 100, Close: 100, TradingDay: 20261209},
		{Start: b1, Open: 110, High: 110, Low: 110, Close: 110, TradingDay: 20261209},
	}
	var saved Context
	checked := false
	strat := &testStrat{
		fn: func(i int, c Context) {
			if i == 0 {
				saved = c
				return
			}
			if i != 1 {
				return
			}
			if saved == nil {
				t.Fatal("missing saved Context")
			}
			if got := saved.Now(); got != b0 {
				t.Fatalf("saved.Now() = %d, want first bar start %d", got, b0)
			}
			hist := saved.History(1)
			if len(hist) != 1 || hist[0].Start != b0 {
				t.Fatalf("saved.History(1) = %+v, want first bar only", hist)
			}
			if got := c.Now(); got != b1 {
				t.Fatalf("current.Now() = %d, want second bar start %d", got, b1)
			}
			checked = true
		},
	}
	cfg := baseCfg(bars)
	cfg.BarSeconds = 60
	cfg.MaxLots = 1
	if _, err := Run(strat, cfg); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("second OnBar callback did not run")
	}
}
