package backtest

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/ztrade/moon/core"
)

func TestReviewSavedBacktestPosition(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {101, 101, 101, 101, 1}})
	var saved Context
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			saved = c
			if _, err := c.Enter(1, 90, 0); err != nil {
				t.Fatal(err)
			}
		} else if saved.Position().Lots != 0 {
			t.Errorf("saved pre-fill bar reports %+v", saved.Position())
		}
	}}
	if _, err := Run(s, baseCfg(bars)); err != nil {
		t.Fatal(err)
	}
}

func TestReviewViewAppend(t *testing.T) {
	done := make(chan struct{})
	close(done)
	f := &TDFeed{win: map[dayKey]*dayLoad{{day: 0}: {done: done, ts: []Tick{{Ts: 60, Last: 100}, {Ts: 70, Last: 101}}}}}
	view, err := f.TicksView(60, 70)
	if err != nil {
		t.Fatal(err)
	}
	extended := append(view, Tick{Ts: 70, Last: 888})
	if len(extended) != 2 {
		t.Fatal("append failed")
	}
	next, err := f.Ticks(70, 71)
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || next[0].Last != 101 {
		t.Fatalf("appending to returned window changed subsequent cached quote to %v", next)
	}
}

func TestReviewRollCausality(t *testing.T) {
	day := RollDay{TradingDay: 20261215, SessionStart: ts("2026-12-15 09:00"), Contracts: []RollSnapshot{{Contract: "ap2701", OpenInterest: 10}, {Contract: "ap2705", OpenInterest: 20}}}
	first, err := GenerateRollSchedule("ap", []RollDay{day}, RollGenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	day.Contracts[0].OpenInterest = 30
	second, err := GenerateRollSchedule("ap", []RollDay{day}, RollGenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := first.ContractAt(day.SessionStart)
	b, _ := second.ContractAt(day.SessionStart)
	if a != b {
		t.Fatalf("changing closing OI changed morning contract from %s to %s", a, b)
	}
}

func TestReviewRollCacheMultiplier(t *testing.T) {
	schedule := &RollSchedule{Version: 1, Symbol: "ap", Initial: "ap2701"}
	dir := t.TempDir()
	feed := func(mult float64) *TDFeed {
		done := make(chan struct{})
		close(done)
		return &TDFeed{schedule: schedule, mult: 10, multFor: func(string) float64 { return mult },
			win: map[dayKey]*dayLoad{{day: 0, contract: "ap2701"}: {done: done, ts: []Tick{
				{Contract: "ap2701", Ts: 60, Last: 100 * mult, Volume: 1}, {Contract: "ap2701", Ts: 61, Last: 101 * mult, Volume: 2},
			}}}}
	}
	first, _, err := feed(10).BarsCached(dir, "ap", 60, 120, 60)
	if err != nil || len(first) != 1 {
		t.Fatalf("first bars=%v err=%v", first, err)
	}
	fresh, _, err := feed(20).BarsCached("", "ap", 60, 120, 60)
	if err != nil || len(fresh) != 1 {
		t.Fatalf("uncached bars=%v err=%v", fresh, err)
	}
	actual, hit, err := feed(20).BarsCached(dir, "ap", 60, 120, 60)
	if err != nil || len(actual) != 1 {
		t.Fatalf("second bars=%v err=%v", actual, err)
	}
	if actual[0].Close != fresh[0].Close {
		t.Fatalf("cached=%v close=%.0f fresh=%.0f", hit, actual[0].Close, fresh[0].Close)
	}
}

func TestReviewZeroEquityReturn(t *testing.T) {
	bars := []Bar{{Start: 60, TradingDay: 20261215}, {Start: 86460, TradingDay: 20261216}}
	returns := core.DailyReturns(bars, []float64{110, 0}, 100, core.DailyReturnsEnd{})
	p := dailyReturnsSamples([]eqSample{{day: 20261215, eq: 110}, {day: 20261216, eq: 0}}, 100)
	for name, values := range map[string][]float64{"single": returns, "portfolio": p} {
		if len(values) != 2 || values[1] != -1 {
			t.Errorf("%s: got %v, missing final -100%%", name, values)
		}
	}
}

func TestReviewBarOutsideRange(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {101, 101, 101, 101, 1}, {100, 100, 1, 1, 1}})
	cfg := baseCfg(bars)
	cfg.To = bars[2].Start
	cfg.MaxLots = 1
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			if _, err := c.Enter(1, 50, 0); err != nil {
				t.Fatal(err)
			}
		}
	}}
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 1 || res.Trades[0].Reason != ExitEnd {
		t.Fatalf("bar entirely after To caused exit: %+v", res.Trades)
	}
}

func TestReviewConcurrentCacheWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bars.csv")
	bars := make([]Bar, 4096)
	start := make(chan struct{})
	out := make(chan error, 12)
	for range cap(out) {
		go func() {
			<-start
			out <- saveBarsFile(path, bars)
		}()
	}
	close(start)
	var failures int
	var first error
	for range cap(out) {
		if err := <-out; err != nil {
			failures++
			if first == nil {
				first = err
			}
		}
	}
	if failures > 0 {
		t.Fatalf("%d concurrent saves failed; first error: %v", failures, first)
	}
}

func TestReviewConcurrentScheduleValidation(t *testing.T) {
	// The race detector reports concurrent reads/writes to the shared schedule.
	schedule := &RollSchedule{Symbol: "ap", Initial: "ap2701"}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			if err := schedule.Validate(); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
}
