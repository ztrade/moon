package live

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestLiveOpenRiskAtSnapshotBoundary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		local  bool
		asOf   bool
		second bool
	}{
		{"remote_inside_query", false, false, false},
		{"remote_same_second", false, true, true},
		{"local_same_second", true, false, true},
		{"local_same_second_known_sampling", true, true, true},
	} {
		for _, fillFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fill_first_%t", tc.name, fillFirst), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					e, b := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
					e.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
					e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
					order := "remote"
					if tc.local {
						if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "open"); err != nil {
							t.Fatal(err)
						}
						order = b.requests()[0].ClientID
					}
					time.Sleep(time.Second + 200*time.Millisecond)
					query := time.Now()
					time.Sleep(100 * time.Millisecond)
					executed := time.Now()
					if tc.second {
						executed = executed.Truncate(time.Second)
					}
					fill := BrokerEvent{Type: EventFill, Fill: &Fill{ID: "buy", OrderID: order, Symbol: "AP2701",
						Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101, Time: executed}}
					time.Sleep(100 * time.Millisecond)
					snapshot := BrokerEvent{Type: EventPositions, SyncedAt: query, PositionResponseAt: time.Now(),
						Positions: []BrokerPosition{{Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101}}}
					if tc.asOf {
						snapshot.PositionAsOf = query
					}
					if fillFirst {
						e.handleBrokerEvent(fill)
						e.handleBrokerEvent(snapshot)
					} else {
						e.handleBrokerEvent(snapshot)
						e.handleBrokerEvent(fill)
					}
					p := e.Snapshot().Positions[0]
					if p.LongQty != 1 || p.UnconfirmedLong != 1 {
						t.Fatalf("two distinct buys are possible, got confirmed=%d unconfirmed=%d", p.LongQty, p.UnconfirmedLong)
					}
					if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "while unsettled"); err == nil {
						t.Fatal("accepted an open before reconciliation")
					}
					time.Sleep(time.Second)
					e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(),
						Positions: []BrokerPosition{{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101}}})
					if p := e.Snapshot().Positions[0]; p.LongQty != 2 || p.UnconfirmedLong != 0 {
						t.Fatalf("fresh snapshot did not resolve exposure: %+v", p)
					}
				})
			})
		}
	}
}

func TestLiveLocalOpenFillDuringExplicitPositionResponseWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		placed := false
		strat := &liveTestStrat{name: "test", onTick: func(c Context) {
			if placed {
				return
			}
			placed = true
			_, _ = c.EnterLimit(1, 101, 95, 0)
		}}
		eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
			cfg.DefaultTag, cfg.ExternalTag, cfg.MaxLots = "strategy", "manual", 1
		})
		eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
		eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
		req := broker.requests()[0]
		eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
			ID: req.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
			Price: 101, Qty: 1, Status: OrderWorking, Time: time.Now(),
			Reason: req.Reason, StrategyID: req.StrategyID,
		}})
		queryAt := time.Now()
		time.Sleep(time.Second)
		fillAt := time.Now()
		time.Sleep(time.Second)
		responseAt := time.Now()
		// The query response landed after the fill execution and includes it.
		eng.handleBrokerEvent(BrokerEvent{
			Type: EventPositions, SyncedAt: queryAt, PositionResponseAt: responseAt,
			Positions: []BrokerPosition{{Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101}},
		})
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
			ID: "F-OPEN-DURING", OrderID: req.ClientID, Symbol: "AP2701", Side: Buy,
			Offset: OffsetOpen, Price: 101, Qty: 1, Time: fillAt,
		}})
		snap := eng.Snapshot()
		if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 1 ||
			len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" ||
			snap.PositionTags[0].LongQty != 1 || len(snap.Fills) != 1 {
			t.Fatalf("positions=%+v tags=%+v fills=%+v",
				snap.Positions, snap.PositionTags, snap.Fills)
		}
	})
}

func TestLiveExternalFillWithoutTimestampAfterSnapshot(t *testing.T) {
	t.Run("open", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
				cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
			})
			eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
			time.Sleep(time.Second)
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
				Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101,
			}}})
			f := Fill{ID: "external-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Price: 101, Qty: 1}
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
			eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{f}})
			snap := eng.Snapshot()
			if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 1 ||
				len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" ||
				snap.PositionTags[0].LongQty != 1 || len(snap.Fills) != 1 {
				t.Fatalf("positions=%+v tags=%+v fills=%+v",
					snap.Positions, snap.PositionTags, snap.Fills)
			}
		})
	})
	t.Run("close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
				cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
			})
			eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
				Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101,
			}}})
			time.Sleep(time.Second)
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
			f := Fill{ID: "external-close", OrderID: "remote", Symbol: "AP2701", Side: Sell, Offset: OffsetClose, Price: 105, Qty: 1}
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
			eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{f}})
			snap := eng.Snapshot()
			if len(snap.Positions) != 0 || len(snap.PositionTags) != 0 ||
				len(snap.Trades) != 1 || snap.Trades[0].EntryPx != 101 ||
				snap.Trades[0].ExitPx != 105 || len(snap.Fills) != 1 {
				t.Fatalf("positions=%+v tags=%+v trades=%+v fills=%+v",
					snap.Positions, snap.PositionTags, snap.Trades, snap.Fills)
			}
		})
	})
}

func TestLiveCanceledOrderNotResurrectedByStaleWorkingStatus(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "open"); err != nil {
		t.Fatal(err)
	}
	req := broker.requests()[0]
	canceled := closeTestOrderStatus(req, OrderCanceled, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &canceled})
	stale := closeTestOrderStatus(req, OrderWorking, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &stale})
	o, ok := eng.findOrderLocked(req.ClientID)
	if !ok || o.Status != OrderCanceled {
		t.Fatalf("order after stale working update = %+v ok=%v, want canceled", o, ok)
	}
}

func TestLiveStrategyContextPositionScopedToDefaultTag(t *testing.T) {
	var seen Position
	strategy := &liveTestStrat{name: "test", onTick: func(c Context) {
		seen = c.Position()
	}}
	eng, _ := newLiveTestEngine(t, strategy, func(cfg *LiveConfig) {
		cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
	})
	sym := eng.symbols["ap"]
	sym.book.add(lot{id: 1, dir: 1, lots: 2, entryPx: 101, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 3, entryPx: 101, tag: "manual"})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	if seen.Dir != 1 || seen.Lots != 2 {
		t.Fatalf("strategy Position() = %+v, want long 2 strategy lots only", seen)
	}
}

func TestLiveStopCooldownScopedToStoppedTag(t *testing.T) {
	cases := []struct {
		name       string
		lotTag     string
		wantManual bool
		wantStrat  bool
	}{
		{"manual", "manual", true, false},
		{"strategy", "strategy", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
				cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
				cfg.Risk.ManualStopCooldownMin = 5
				cfg.Risk.StrategyStopCooldownMin = 5
				cfg.Risk.StrategyMaxDailyStops = 3
			})
			ts := liveTs(10, 0, 1)
			eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
			sym := eng.symbols["ap"]
			sym.lastDay = 20261215
			sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261215, tag: tc.lotTag})
			eng.handleTick(liveTestTick(94, 93, 94, 110, ts+1))
			reqs := broker.requests()
			if len(reqs) != 1 || !strings.Contains(reqs[0].Reason, "止损") {
				t.Fatalf("stop requests = %+v", reqs)
			}
			req := reqs[0]
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "stop-fill", OrderID: req.ClientID, Symbol: req.Symbol,
				Side: req.Side, Offset: req.Offset, Price: req.Price, Qty: req.Qty,
				Time: time.Now(), Reason: req.Reason, StrategyID: "risk",
			}})
			eng.mu.Lock()
			defer eng.mu.Unlock()
			manualUntil := eng.stopRisk.manualCooldown[sym.key]
			stratKey := eng.strategyID + "|" + sym.key
			stratUntil := eng.stopRisk.strategyCooldown[stratKey]
			if (manualUntil != time.Time{}) != tc.wantManual ||
				(stratUntil != time.Time{}) != tc.wantStrat ||
				(eng.stopRisk.strategyStops[stratKey] > 0) != tc.wantStrat {
				t.Fatalf("manual=%v strategy=%v stops=%d, want manual=%v strategy=%v",
					manualUntil, stratUntil, eng.stopRisk.strategyStops[stratKey],
					tc.wantManual, tc.wantStrat)
			}
		})
	}
}
