package live

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ztrade/moon/core"
)

func TestLiveOpenSnapshotBeforeExternalFill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
			cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
		})
		eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
		time.Sleep(time.Second)
		executionAt := time.Now()
		time.Sleep(time.Second)
		eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
			Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101,
		}}})
		for i, px := range []float64{100, 102} {
			f := Fill{
				ID: "external-" + string(rune('A'+i)), Symbol: "AP2701", Side: Buy,
				Offset: OffsetOpen, Price: px, Qty: 1, Time: executionAt,
			}
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
		}
		snap := eng.Snapshot()
		if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 2 || len(snap.PositionTags) != 1 ||
			snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 2 || len(snap.Fills) != 2 {
			t.Fatalf("snapshot: positions=%+v tags=%+v fills=%+v", snap.Positions, snap.PositionTags, snap.Fills)
		}
	})
}

func TestLiveOpenAfterPositionQueryKeepsExternalLot(t *testing.T) {
	for _, placeBeforeQuery := range []bool{false, true} {
		name := "order-after-query"
		if placeBeforeQuery {
			name = "order-before-query"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
					cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
					cfg.MaxLots = 1
				})
				eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
				eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
				place := func() {
					eng.applyOpenActionLocked(eng.symbols["ap"], liveAction{dir: 1, limit: true, px: 101, stop: 80})
				}
				if placeBeforeQuery {
					place()
				}
				time.Sleep(time.Second)
				queryAt := time.Now()
				time.Sleep(time.Second)
				if !placeBeforeQuery {
					place()
				}
				reqs := broker.requests()
				if len(reqs) != 1 {
					t.Fatalf("opening orders = %+v, want one", reqs)
				}
				executionAt := time.Now()
				if !placeBeforeQuery {
					executionAt = time.Time{} // the submission time alone excludes this fill
				}
				time.Sleep(time.Second)
				eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: queryAt, Positions: []BrokerPosition{{
					Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101,
				}}})
				eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
					ID: "local", OrderID: reqs[0].ClientID, Symbol: "AP2701", Side: Buy,
					Offset: OffsetOpen, Price: 101, Qty: 1, Time: executionAt,
				}})
				snap := eng.Snapshot()
				qty := make(map[string]int)
				for _, p := range snap.PositionTags {
					qty[p.Tag] = p.LongQty
				}
				if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 2 ||
					qty["manual"] != 1 || qty["strategy"] != 1 {
					t.Fatalf("positions=%+v tags=%+v, want one manual and one strategy lot", snap.Positions, snap.PositionTags)
				}
			})
		})
	}
}

func TestLiveExternalCloseInSameSecondAsPositionQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
		eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
			Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101,
		}}})
		time.Sleep(1100 * time.Millisecond)
		executionAt := time.Now().Truncate(time.Second)
		time.Sleep(100 * time.Millisecond)
		eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
			Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101,
		}}})
		time.Sleep(time.Second)
		f := Fill{
			ID: "external-close", OrderID: "remote", Symbol: "AP2701", Side: Sell,
			Offset: OffsetCloseToday, Price: 105, Qty: 1, Time: executionAt,
		}
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
		snap := eng.Snapshot()
		if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 1 ||
			len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 ||
			len(snap.Trades) != 1 || snap.Trades[0].EntryPx != 101 {
			t.Fatalf("positions=%+v net=%+v trades=%+v", snap.Positions, snap.NetPositions, snap.Trades)
		}
	})
}

func TestLiveExternalFillAroundPositionResponse(t *testing.T) {
	for _, tc := range []struct {
		name        string
		side        Side
		offset      Offset
		snapshotQty int
	}{
		{"open", Buy, OffsetOpen, 4},
		{"close", Sell, OffsetClose, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, timing := range []string{"during query", "during query without response time", "during query with fill reported first", "after response"} {
				t.Run(timing, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
						positions := func(qty int) []BrokerPosition {
							return []BrokerPosition{{Symbol: "AP2701", LongQty: qty, LongToday: qty, LongAvg: 101}}
						}
						eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: positions(3)})
						time.Sleep(time.Second)
						snapshot := BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: positions(tc.snapshotQty)}
						time.Sleep(time.Second)
						executionAt := time.Now()
						time.Sleep(time.Second)
						if timing != "during query without response time" {
							snapshot.PositionResponseAt = time.Now()
						}
						time.Sleep(time.Second)
						want := tc.snapshotQty
						if timing == "after response" {
							executionAt = time.Now()
							want += tc.snapshotQty - 3
						}
						// The engine can process the response after the next execution.
						time.Sleep(time.Second)
						fill := Fill{
							ID: "external", OrderID: "remote", Symbol: "AP2701", Side: tc.side,
							Offset: tc.offset, Price: 101, Qty: 1, Time: executionAt,
						}
						report := BrokerEvent{Type: EventFill, Fill: &fill}
						if timing == "during query with fill reported first" {
							eng.handleBrokerEvent(report)
							eng.handleBrokerEvent(snapshot)
						} else {
							eng.handleBrokerEvent(snapshot)
							eng.handleBrokerEvent(report)
						}
						eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{fill}})
						snap := eng.Snapshot()
						if len(snap.Positions) != 1 || snap.Positions[0].LongQty != want ||
							len(snap.PositionTags) != 1 || snap.PositionTags[0].LongQty != want || len(snap.Fills) != 1 {
							t.Fatalf("want %d lots and one fill, got positions=%+v tags=%+v fills=%+v", want, snap.Positions, snap.PositionTags, snap.Fills)
						}
					})
				})
			}
		})
	}
}

func TestLiveCloseSubmittedAfterPositionQueryKeepsSnapshotReduction(t *testing.T) {
	for _, status := range []string{OrderWorking, OrderFilled} {
		t.Run(status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
					cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
				})
				ts := liveTs(10, 0, 1)
				eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
				eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
					ID: "strategy-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Price: 101, Qty: 1, StrategyID: "test",
				}})
				time.Sleep(time.Second)
				eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
					Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 102,
				}}})
				time.Sleep(time.Second)
				externalAt := time.Now()
				snapshot := BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
					Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101,
				}}}
				time.Sleep(time.Second)
				eng.applyCloseActionLocked(eng.symbols["ap"], liveAction{dir: 1, qty: 1})
				reqs := broker.requests()
				if len(reqs) != 1 {
					t.Fatalf("expected one strategy close, got %+v", reqs)
				}
				req := reqs[0]
				filled := 0
				if status == OrderFilled {
					filled = 1
				}
				update := closeTestOrderStatus(req, status, filled)
				eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &update})
				eng.handleBrokerEvent(snapshot)
				if tags := eng.PositionTags("ap"); len(tags) != 1 || tags[0].Tag != "strategy" || tags[0].LongQty != 1 {
					t.Fatalf("expected only the strategy lot after the snapshot, got %+v", tags)
				}
				eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
					ID: "strategy-close", OrderID: req.ClientID, Symbol: req.Symbol,
					Side: Sell, Offset: req.Offset, Price: req.Price, Qty: 1, Time: time.Now(),
				}})
				eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
					ID: "manual-close", OrderID: "remote", Symbol: req.Symbol,
					Side: Sell, Offset: OffsetClose, Price: 105, Qty: 1, Time: externalAt,
				}})
				snap := eng.Snapshot()
				if len(snap.Positions) != 0 || len(snap.PositionTags) != 0 || len(snap.Trades) != 2 ||
					snap.Trades[0].EntryPx != 101 || snap.Trades[1].EntryPx != 103 {
					t.Fatalf("expected flat after both closes with separate costs, got positions=%+v tags=%+v trades=%+v",
						snap.Positions, snap.PositionTags, snap.Trades)
				}
			})
		})
	}
}

func TestLiveStrategyCanCancelAcceptedCloseAfterPartialSplit(t *testing.T) {
	for _, explicitQty := range []bool{false, true} {
		name := "ExitAll"
		if explicitQty {
			name = "ExitQty"
		}
		t.Run(name, func(t *testing.T) {
			var intent int64
			var working []core.Order
			var cancelErr error
			strategy := &liveTestStrat{name: "test", onTick: func(c Context) {
				if intent == 0 {
					if explicitQty {
						intent, _ = c.ExitQty(1, 2)
					} else {
						intent, _ = c.ExitAll()
					}
					return
				}
				working = c.WorkingOrders()
				cancelErr = c.Cancel(intent)
			}}
			eng, broker := newLiveTestEngine(t, strategy, func(cfg *LiveConfig) {
				cfg.Symbols[0].Exchange = "SHFE"
				cfg.Symbols[0].Spec = liveTestSpec("SHFE")
			})
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
				Symbol: "AP2701", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101,
			}}})
			broker.placeErr = func(req OrderRequest) error {
				if req.Offset == OffsetCloseYesterday {
					return errors.New("mock place failure")
				}
				return nil
			}
			ts := liveTs(10, 0, 1)
			eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
			reqs := broker.requests()
			if len(reqs) != 1 || reqs[0].Offset != OffsetCloseToday {
				t.Fatalf("orders = %+v, want the accepted close today", reqs)
			}
			eng.handleTick(liveTestTick(101, 100, 102, 110, ts+1))
			if len(working) != 1 || working[0].ID != intent || cancelErr != nil ||
				len(broker.cancels) != 1 || broker.cancels[0] != reqs[0].ClientID {
				t.Fatalf("intent=%d working=%+v cancels=%v cancel error=%v", intent, working, broker.cancels, cancelErr)
			}
		})
	}
}

func TestLiveSplitStopSubmitsFailedLegWithChaseDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
			cfg.Symbols[0].Exchange = "SHFE"
			cfg.Symbols[0].Spec = liveTestSpec("SHFE")
		})
		ts := liveTs(10, 0, 1)
		eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
		eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
			Symbol: "AP2701", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101,
		}}})
		if err := eng.SetStops("ap", 95, 0); err != nil {
			t.Fatal(err)
		}
		var rejected OrderRequest
		broker.placeErr = func(req OrderRequest) error {
			if req.Offset == OffsetCloseYesterday && rejected.ClientID == "" {
				rejected = req
				return errors.New("mock place failure")
			}
			return nil
		}
		eng.handleTick(liveTestTick(94, 93, 95, 110, ts+1))
		reqs := broker.requests()
		if rejected.ClientID == "" || len(reqs) != 1 || reqs[0].Offset != OffsetCloseToday {
			t.Fatalf("expected accepted close today and rejected close yesterday, got orders=%+v rejected=%+v", reqs, rejected)
		}
		rejection := closeTestOrderStatus(rejected, OrderRejected, 0)
		eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &rejection})
		fillOrder := func(req OrderRequest) {
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "fill-" + req.ClientID, OrderID: req.ClientID, Symbol: req.Symbol,
				Side: req.Side, Offset: req.Offset, Price: req.Price, Qty: req.Qty,
			}})
		}
		fillOrder(reqs[0])
		time.Sleep(2 * time.Second)
		eng.handleTick(liveTestTick(93, 92, 94, 120, ts+3))
		eng.chasePendingExitsLocked(time.Now())
		reqs = broker.requests()
		if len(reqs) != 2 || reqs[1].Offset != OffsetCloseYesterday || reqs[1].Qty != 1 || len(broker.cancelIDs()) != 0 {
			t.Fatalf("expected only the missing leg to be resubmitted, got orders=%+v cancels=%v", reqs, broker.cancelIDs())
		}
		fillOrder(reqs[1])
		if snap := eng.Snapshot(); len(snap.Positions) != 0 || len(snap.PositionTags) != 0 {
			t.Fatalf("expected both legs closed, got positions=%+v tags=%+v", snap.Positions, snap.PositionTags)
		}
	})
}

func TestLiveRestoredStopsRequireSurvivingTagLots(t *testing.T) {
	for _, manualTag := range []string{"manual", ""} {
		t.Run("external tag="+manualTag, func(t *testing.T) {
			statePath := filepath.Join(t.TempDir(), "state.json")
			configure := func(cfg *LiveConfig) {
				cfg.StatePath, cfg.DefaultTag, cfg.ExternalTag = statePath, "strategy", manualTag
			}
			strategy := &liveTestStrat{name: "test"}
			before, _ := newLiveTestEngine(t, strategy, configure)
			before.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "old-strategy", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101, StrategyID: "test",
			}})
			before.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "old-manual", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 110,
			}})
			if err := before.SetStopsForTag("ap", "strategy", 80, 0); err != nil {
				t.Fatal(err)
			}
			if err := before.SetStopsForTag("ap", manualTag, 95, 115); err != nil {
				t.Fatal(err)
			}

			after, broker := newLiveTestEngine(t, strategy, configure)
			after.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
				Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101,
			}}})
			if tags := after.PositionTags("ap"); len(tags) != 1 || tags[0].Tag != "strategy" || tags[0].StopPrice != 80 {
				t.Fatalf("expected only the surviving strategy lot and its stop, got %+v", tags)
			}
			ts := liveTs(10, 0, 1)
			after.handleTick(liveTestTick(101, 100, 102, 100, ts))
			after.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "new-manual", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101,
			}})
			after.handleTick(liveTestTick(94, 93, 95, 110, ts+1))
			after.handleTick(liveTestTick(116, 115, 117, 120, ts+2))
			if reqs := broker.requests(); len(reqs) != 0 {
				t.Fatalf("new manual lot inherited old protective levels: %+v", reqs)
			}
		})
	}
}

func TestLivePositionQueryStartedBeforeFillKeepsStrategyStop(t *testing.T) {
	placed := false
	strategy := &liveTestStrat{name: "test", onTick: func(c Context) {
		if !placed {
			placed = true
			_, _ = c.EnterLimit(1, 101, 95, 0)
		}
	}}
	eng, broker := newLiveTestEngine(t, strategy, func(cfg *LiveConfig) {
		cfg.DefaultTag, cfg.ExternalTag, cfg.MaxLots = "strategy", "manual", 1
	})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("opening orders = %+v, want one", reqs)
	}
	req := reqs[0]
	stale := BrokerEvent{Type: EventPositions, SyncedAt: time.Now()}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "strategy-open", OrderID: req.ClientID, Symbol: req.Symbol,
		Side: Buy, Offset: OffsetOpen, Price: 101, Qty: 1,
	}})
	eng.handleBrokerEvent(stale)
	if positions := eng.Snapshot().Positions; len(positions) != 1 || positions[0].LongQty != 1 {
		t.Fatalf("positions after stale query = %+v, want the filled lot", positions)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
		Symbol: req.Symbol, LongQty: 2, LongToday: 2, LongAvg: 101,
	}}})
	eng.handleBrokerEvent(stale)

	tags := make(map[string]PositionTag)
	for _, tag := range eng.PositionTags("ap") {
		tags[tag.Tag] = tag
	}
	if tags["strategy"].LongQty != 1 || tags["strategy"].StopPrice != 95 || tags["manual"].LongQty != 1 {
		t.Fatalf("position tags = %+v, want strategy with stop at 95 and one added manual lot", tags)
	}
	eng.handleTick(liveTestTick(94, 93, 95, 110, ts+1))
	reqs = broker.requests()
	if len(reqs) != 2 || !reqs[1].Offset.IsClose() || reqs[1].Side != Sell || reqs[1].Qty != 1 {
		t.Fatalf("orders after price crosses stop = %+v, want a one-lot close", reqs)
	}
}

func TestLiveSHFEManualCloseUsesOwnedYesterdayLotsBeforeStrategyTodayLots(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
		cfg.Symbols[0].Exchange = "SHFE"
		cfg.Symbols[0].Spec = liveTestSpec("SHFE")
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	sym := eng.symbols["ap"]
	sym.pos = BrokerPosition{Symbol: sym.contract, LongQty: 3, LongToday: 2, LongYd: 1, LongAvg: 101}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 2, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261214, tag: "manual"})

	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 100, 2, "manual"); err != nil {
		t.Fatal(err)
	}
	reqs := broker.requests()
	if len(reqs) != 2 || reqs[0].Offset != OffsetCloseToday || reqs[0].Qty != 1 ||
		reqs[1].Offset != OffsetCloseYesterday || reqs[1].Qty != 1 {
		t.Fatalf("manual close requests = %+v, want CloseToday 1 and CloseYesterday 1", reqs)
	}
	for _, req := range reqs {
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
			ID: req.ClientID, OrderID: req.ClientID, Symbol: req.Symbol,
			Side: Sell, Offset: req.Offset, Price: req.Price, Qty: req.Qty,
		}})
	}
	tags := eng.PositionTags("ap")
	if len(tags) != 1 || tags[0].Tag != "strategy" || tags[0].LongQty != 1 {
		t.Fatalf("remaining tags = %+v, want one strategy lot", tags)
	}
}

func TestLiveExplicitManualCloseReservesOnlyItsDateBucket(t *testing.T) {
	for _, offset := range []Offset{OffsetCloseToday, OffsetCloseYesterday} {
		t.Run(offset.String(), func(t *testing.T) {
			eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
				cfg.Symbols[0].Exchange = "SHFE"
				cfg.Symbols[0].Spec = liveTestSpec("SHFE")
			})
			eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
				Symbol: "AP2701", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101,
			}}})
			if err := eng.PlaceManualOrder("ap", Sell, offset, 100, 1, "first"); err != nil {
				t.Fatal(err)
			}
			if err := eng.PlaceManualOrder("ap", Sell, offset, 100, 1, "second"); err == nil {
				t.Fatalf("second %s accepted: %+v", offset, broker.requests())
			}
			other := OffsetCloseYesterday
			if offset == OffsetCloseYesterday {
				other = OffsetCloseToday
			}
			if err := eng.PlaceManualOrder("ap", Sell, other, 100, 1, "other date"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLivePositionQueryStartedBeforeAcknowledgementKeepsExternalFreeze(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	publishCloseTestPosition(eng, 2, 0)
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 1, "local"); err != nil {
		t.Fatal(err)
	}
	req := broker.requests()[0]
	queryAt := time.Now()
	working := closeTestOrderStatus(req, OrderWorking, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &working})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: queryAt, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, ShortFrozen: 1,
	}}})
	if err := eng.CancelOrder(req.ClientID); err != nil {
		t.Fatal(err)
	}
	canceled := closeTestOrderStatus(req, OrderCanceled, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &canceled})
	if got := eng.Snapshot().Positions[0].ShortFrozen; got != 1 {
		t.Fatalf("external frozen after local cancel = %d, want 1", got)
	}
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 2, "over-close"); err == nil {
		t.Fatalf("over-sized close reached the broker: %+v", broker.requests())
	}
}

func TestLiveSavedContextReadsHistoryAsOfItsCallback(t *testing.T) {
	var first Context
	checked := false
	strategy := &liveTestStrat{name: "test", onBar: func(c Context) {
		if first == nil {
			first = c
			return
		}
		checked = true
		for _, history := range [][]Bar{first.History(1), first.HistoryOf("ap", 1), first.HistoryOf("AP2701", 1)} {
			if len(history) != 1 || history[0].Start != first.Now() {
				t.Errorf("saved history = %+v, want bar at %d", history, first.Now())
			}
		}
	}}
	eng, _ := newLiveTestEngine(t, strategy, nil)
	ts := liveTs(10, 0, 1)
	for i := 0; i < 4; i++ {
		eng.handleTick(liveTestTick(101, 100, 102, float64(100+i*10), ts+float64(i*60)))
	}
	if !checked {
		t.Fatal("the strategy did not receive two closed bars")
	}
}

func TestLiveStartupWaitsForPositionBaselineAfterFill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.json")
	if err := os.WriteFile(path, []byte(`{"version":3,"symbols":{"ap":{"lots":[{"id":1,"dir":1,"lots":2,"entry_px":99,"stop":95,"tag":"strategy"}],"tag_levels":{"strategy":{"stop":95}}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.StatePath = path
		cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
		cfg.SyncTimeout = 25 * time.Millisecond
	})
	defer eng.Stop()
	broker.onStart = func() {
		at := time.Now()
		broker.events <- BrokerEvent{Type: EventFill, Fill: &Fill{
			ID: "remote-open", OrderID: "EXT-1", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Price: 102, Qty: 1,
		}}
		broker.events <- BrokerEvent{Type: EventPositions, SyncedAt: at, Positions: []BrokerPosition{{
			Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 99,
		}}}
		broker.events <- BrokerEvent{Type: EventAccount, Account: &Account{Balance: 100000}}
	}
	if err := eng.Start(context.Background()); err == nil || eng.bootstrapReady() {
		t.Fatal("engine started with only the fill and a stale position baseline")
	}
	broker.onStart = func() {
		broker.events <- BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
			Symbol: "AP2701", LongQty: 3, LongToday: 3, LongAvg: 100,
		}}}
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap := eng.Snapshot()
	if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 3 || len(snap.Fills) != 1 {
		t.Fatalf("after startup positions=%+v fills=%+v", snap.Positions, snap.Fills)
	}
	tags := eng.PositionTags("ap")
	if len(tags) != 2 || tags[0].Tag != "strategy" || tags[0].LongQty != 2 || tags[0].StopPrice != 95 ||
		tags[1].Tag != "manual" || tags[1].LongQty != 1 {
		t.Fatalf("expected the restored lots followed by the new fill, got %+v", tags)
	}
}

func TestLiveLateWorkingAfterOpenSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name         string
		laterFill    bool
		historyFirst bool
		want         int
	}{
		{name: "snapshot includes fill", want: 1},
		{name: "history arrives first without a timestamp", historyFirst: true, want: 1},
		{name: "same price fill after snapshot", laterFill: true, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
			eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
			if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "open"); err != nil {
				t.Fatal(err)
			}
			req := broker.requests()[0]
			publishCloseTestPosition(eng, 1, 0)
			working := closeTestOrderStatus(req, OrderWorking, 0)
			eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &working})
			f := Fill{ID: "open1", OrderID: req.ClientID, Symbol: req.Symbol, Side: Buy, Offset: OffsetOpen, Price: 101, Qty: 1}
			if tc.laterFill {
				f.Time = time.Now()
			}
			if tc.historyFirst {
				eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{f}})
			}
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
			eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{f}})
			snap := eng.Snapshot()
			if len(snap.Positions) != 1 || snap.Positions[0].LongQty != tc.want ||
				len(snap.PositionTags) != 1 || snap.PositionTags[0].LongQty != tc.want || len(snap.Fills) != 1 {
				t.Fatalf("positions=%+v tags=%+v fills=%+v; want %d lots", snap.Positions, snap.PositionTags, snap.Fills, tc.want)
			}
		})
	}
}

func TestLiveStrategyCloseUsesDefaultTagForReservedNames(t *testing.T) {
	for _, name := range []string{"risk", "manual", ""} {
		t.Run(name, func(t *testing.T) {
			exit := false
			strat := &liveTestStrat{name: name, onTick: func(c Context) {
				if exit {
					_, _ = c.ExitAll()
				}
			}}
			eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
				cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
				cfg.Symbols[0].Exchange = "SHFE"
				cfg.Symbols[0].Spec = liveTestSpec("SHFE")
			})
			eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
			sym := eng.symbols["ap"]
			sym.pos = BrokerPosition{Symbol: sym.contract, LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101}
			sym.hasPos = true
			sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261214, tag: "strategy"})
			sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
			exit = true
			eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
			reqs := broker.requests()
			if len(reqs) != 1 || reqs[0].Offset != OffsetCloseYesterday {
				t.Fatalf("requests %+v; want close yesterday to consume only the strategy lot", reqs)
			}
			req := reqs[0]
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "close", OrderID: req.ClientID, Symbol: req.Symbol, Side: Sell, Offset: req.Offset, Price: req.Price, Qty: 1,
			}})
			tags := eng.PositionTags("ap")
			if len(tags) != 1 || tags[0].Tag != "manual" || tags[0].LongQty != 1 {
				t.Fatalf("after strategy close: tags=%+v", tags)
			}
		})
	}
}

func TestLiveMixedClosePreservesReservedLot(t *testing.T) {
	ts := liveTs(10, 0, 1)
	exit := false
	entered := false
	strategy := &liveTestStrat{name: "test", onTick: func(c Context) {
		if !entered {
			_, _ = c.EnterLimit(1, 101, 95, 0)
			entered = true
		} else if exit {
			_, _ = c.ExitAll()
		}
	}}
	eng, broker := newLiveTestEngine(t, strategy, func(cfg *LiveConfig) {
		cfg.DefaultTag, cfg.ExternalTag, cfg.MaxLots = "strategy", "manual", 1
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	req := broker.requests()[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "stratopen", OrderID: req.ClientID, Symbol: req.Symbol, Side: Buy, Offset: OffsetOpen, Price: 101, Qty: 1,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
		Symbol: req.Symbol, LongQty: 3, LongToday: 3, LongAvg: 101,
	}}})
	exit = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, ts+1))
	req = broker.requests()[1]
	filled := closeTestOrderStatus(req, OrderFilled, 1)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &filled})
	externalAt := time.Now()
	// This query covers the confirmed strategy close plus a separate external close.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
		Symbol: req.Symbol, LongQty: 1, LongToday: 1, LongAvg: 101,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "stratclose", OrderID: req.ClientID, Symbol: req.Symbol, Side: Sell, Offset: OffsetClose, Price: 100, Qty: 1,
	}})
	snap := eng.Snapshot()
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 1 || len(snap.Trades) != 1 {
		t.Fatalf("positions %+v, tags %+v, trades %+v; want one external lot and one booked close", snap.Positions, snap.PositionTags, snap.Trades)
	}
	external := Fill{ID: "external-close", OrderID: "EXT-1", Symbol: req.Symbol,
		Side: Sell, Offset: OffsetClose, Price: 105, Qty: 1, Time: externalAt}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &external})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{external}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &external})
	snap = eng.Snapshot()
	if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 1 ||
		len(snap.PositionTags) != 1 || snap.PositionTags[0].LongQty != 1 ||
		len(snap.Trades) != 2 || snap.Trades[1].EntryPx != 101 || snap.Trades[1].ExitPx != 105 {
		t.Fatalf("delayed external close: positions=%+v tags=%+v trades=%+v", snap.Positions, snap.PositionTags, snap.Trades)
	}
}

func TestLiveExternalCloseAfterSnapshotKeepsItsOwnCost(t *testing.T) {
	for _, side := range []Side{Sell, Buy} {
		t.Run(side.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
				eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
				publish := func(today, yd int, avg float64) {
					p := BrokerPosition{Symbol: "AP2701"}
					if side == Sell {
						p.LongQty, p.LongToday, p.LongYd, p.LongAvg = today+yd, today, yd, avg
					} else {
						p.ShortQty, p.ShortToday, p.ShortYd, p.ShortAvg = today+yd, today, yd, avg
					}
					eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{p}, SyncedAt: time.Now()})
				}
				publish(0, 1, 90)
				time.Sleep(time.Second)
				publish(1, 1, 100) // adds today's lot at 110
				time.Sleep(time.Second)
				earlier := Fill{ID: "early", Symbol: "AP2701", Side: side, Offset: OffsetCloseYesterday, Price: 105, Qty: 1, Time: time.Now()}
				eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{earlier}})
				time.Sleep(time.Second)
				publish(1, 0, 110)
				time.Sleep(time.Second)
				publish(1, 0, 110)
				time.Sleep(time.Second)
				later := Fill{ID: "late", Symbol: "AP2701", Side: side, Offset: OffsetClose, Price: 106, Qty: 1, Time: time.Now()}
				eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &later})
				snap := eng.Snapshot()
				if len(snap.Positions) != 0 || len(snap.NetPositions) != 0 || len(snap.Trades) != 1 || snap.Trades[0].EntryPx != 110 {
					t.Fatalf("new close: positions=%+v trades=%+v; want flat, entry at 110", snap.Positions, snap.Trades)
				}
				eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{earlier}})
				snap = eng.Snapshot()
				if len(snap.Trades) != 2 || snap.Trades[1].EntryPx != 90 || snap.Trades[1].ExitPx != 105 {
					t.Fatalf("delayed close: trades=%+v; want the yesterday lot at 90", snap.Trades)
				}
				eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &earlier})
				snap = eng.Snapshot()
				if len(snap.Trades) != 2 || len(snap.Fills) != 2 || len(snap.PositionTags) != 0 {
					t.Fatalf("replay: trades=%+v fills=%+v tags=%+v", snap.Trades, snap.Fills, snap.PositionTags)
				}
			})
		})
	}
}

func TestLiveGenericCloseFillConsumesBothSnapshotDates(t *testing.T) {
	for _, side := range []Side{Sell, Buy} {
		t.Run(side.String(), func(t *testing.T) {
			eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
			eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
			publish := func(today, yd int) {
				p := BrokerPosition{Symbol: "AP2701"}
				if side == Sell {
					p.LongQty, p.LongToday, p.LongYd, p.LongAvg = today+yd, today, yd, 101
				} else {
					p.ShortQty, p.ShortToday, p.ShortYd, p.ShortAvg = today+yd, today, yd, 101
				}
				eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{p}})
			}
			publish(2, 1)
			if err := eng.PlaceManualOrder("ap", side, OffsetClose, 101, 2, "close"); err != nil {
				t.Fatal(err)
			}
			req := broker.requests()[0]
			publish(1, 0)
			publish(1, 0)
			f := Fill{ID: "two-lots", OrderID: req.ClientID, Symbol: req.Symbol, Side: side, Offset: OffsetClose, Price: 101, Qty: 2}
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
			eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{f}})
			snap := eng.Snapshot()
			if len(snap.Positions) != 1 || snap.Positions[0].TotalQty() != 1 || len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 || len(snap.Trades) != 2 {
				t.Fatalf("after closing 2 of 3 lots: positions=%+v net=%+v trades=%+v", snap.Positions, snap.NetPositions, snap.Trades)
			}
		})
	}
}

func TestLiveCorrectedFillAfterIncompleteReport(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "open"); err != nil {
		t.Fatal(err)
	}
	req := broker.requests()[0]
	f := Fill{ID: "corrected", OrderID: req.ClientID, Symbol: req.Symbol, Side: Buy, Offset: OffsetOpen, Qty: 1}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
	f.Price = 101
	eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{f}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
	snap := eng.Snapshot()
	if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 1 || len(snap.Fills) != 1 {
		t.Fatalf("corrected fill should be booked exactly once: positions=%+v fills=%+v", snap.Positions, snap.Fills)
	}
}
