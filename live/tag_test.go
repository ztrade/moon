package live

import (
	"strings"
	"testing"
	"time"
)

func TestLiveTaggedStopsAndExitsAreIsolated(t *testing.T) {
	placed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if placed {
				return
			}
			placed = true
			_, _ = c.Enter(1, 95, 105)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("strategy open requests = %+v", reqs)
	}
	stratOpen := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: stratOpen.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})

	if err := eng.SetStopsForTag("ap", "manual", 90, 110); err != nil {
		t.Fatal(err)
	}
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "manual"); err != nil {
		t.Fatal(err)
	}
	reqs = broker.requests()
	manualOpen := reqs[len(reqs)-1]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: manualOpen.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})

	tags := map[string]PositionTag{}
	for _, tp := range eng.PositionTags("ap") {
		tags[tp.Tag] = tp
	}
	if tp := tags["strategy"]; tp.LongQty != 1 || tp.StopPrice != 95 || tp.TakePrice != 105 {
		t.Fatalf("strategy tag = %+v", tp)
	}
	if tp := tags["manual"]; tp.LongQty != 1 || tp.StopPrice != 90 || tp.TakePrice != 110 {
		t.Fatalf("manual tag = %+v", tp)
	}

	// Updating one tag's stops must not touch the other tag's levels or lots.
	if err := eng.SetStopsForTag("ap", "strategy", 96, 104); err != nil {
		t.Fatal(err)
	}
	tags = map[string]PositionTag{}
	for _, tp := range eng.PositionTags("ap") {
		tags[tp.Tag] = tp
	}
	if tp := tags["strategy"]; tp.StopPrice != 96 || tp.TakePrice != 104 {
		t.Fatalf("updated strategy tag = %+v", tp)
	}
	if tp := tags["manual"]; tp.StopPrice != 90 || tp.TakePrice != 110 {
		t.Fatalf("manual tag changed by strategy stops: %+v", tp)
	}

	// Strategy stop triggers only the strategy lot (1 lot), not manual.
	eng.handleTick(liveTestTick(94, 93, 94, 110, ts+0.5))
	reqs = broker.requests()
	stratStop := reqs[len(reqs)-1]
	if stratStop.Side != Sell || !stratStop.Offset.IsClose() || stratStop.Qty != 1 ||
		!strings.Contains(stratStop.Reason, "止损") {
		t.Fatalf("strategy stop request = %+v", stratStop)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F3", OrderID: stratStop.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: stratStop.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Dir != Long || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("after strategy stop net positions = %+v", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("after strategy stop tags = %+v", snap.PositionTags)
	}

	// Manual stop later closes only the manual lot.
	eng.handleTick(liveTestTick(89, 88, 89, 120, ts+1))
	reqs = broker.requests()
	manualStop := reqs[len(reqs)-1]
	if manualStop.Side != Sell || !manualStop.Offset.IsClose() || manualStop.Qty != 1 ||
		!strings.Contains(manualStop.Reason, "止损") {
		t.Fatalf("manual stop request = %+v", manualStop)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F4", OrderID: manualStop.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: manualStop.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})
	snap = eng.Snapshot()
	if len(snap.NetPositions) != 0 {
		t.Fatalf("after manual stop positions = %+v", snap.NetPositions)
	}
}

func TestLiveManualStopDoesNotCloseStrategyLot(t *testing.T) {
	placed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if placed {
				return
			}
			placed = true
			_, _ = c.Enter(1, 80, 130)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	reqs := broker.requests()
	stratOpen := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: stratOpen.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})
	if err := eng.SetStopsForTag("ap", "manual", 90, 110); err != nil {
		t.Fatal(err)
	}
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "manual"); err != nil {
		t.Fatal(err)
	}
	reqs = broker.requests()
	manualOpen := reqs[len(reqs)-1]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: manualOpen.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})

	// Manual stop 90 hits: only the manual lot is closed; the strategy lot
	// (stop 80) must remain open.
	eng.handleTick(liveTestTick(89, 88, 89, 110, ts+0.5))
	reqs = broker.requests()
	manualStop := reqs[len(reqs)-1]
	if manualStop.Qty != 1 || !strings.Contains(manualStop.Reason, "止损") {
		t.Fatalf("manual stop request = %+v", manualStop)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F3", OrderID: manualStop.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: manualStop.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Dir != Long || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("strategy lot should remain after manual stop: %+v", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" {
		t.Fatalf("remaining tags = %+v", snap.PositionTags)
	}
}

func TestLiveStrategyExitAllClosesOnlyStrategyTag(t *testing.T) {
	placed, exit := false, false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if exit {
				exit = false
				_, _ = c.ExitAll()
				return
			}
			if !placed {
				placed = true
				_, _ = c.Enter(1, 80, 130)
			}
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	reqs := broker.requests()
	stratOpen := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: stratOpen.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "manual"); err != nil {
		t.Fatal(err)
	}
	reqs = broker.requests()
	manualOpen := reqs[len(reqs)-1]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: manualOpen.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})
	before := len(broker.requests())
	exit = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs = broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("exit all requests = %+v", reqs)
	}
	closeReq := reqs[len(reqs)-1]
	if closeReq.Side != Sell || !closeReq.Offset.IsClose() || closeReq.Qty != 1 ||
		!strings.Contains(closeReq.Reason, "策略平仓") {
		t.Fatalf("exit all request = %+v, want only 1 strategy lot", closeReq)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F3", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: closeReq.Qty, Time: time.Unix(int64(ts), 0),
	}})
	snap := eng.Snapshot()
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" ||
		snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("remaining tags after strategy ExitAll = %+v", snap.PositionTags)
	}
}

func TestLiveTagStopRespectsGlobalProtectiveOrder(t *testing.T) {
	placed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if placed {
				return
			}
			placed = true
			_, _ = c.Enter(1, 95, 105)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	reqs := broker.requests()
	stratOpen := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: stratOpen.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})
	if _, err := eng.PlaceProtectiveOrder("ap", Sell, OffsetClose, 94, 1, "保护单", 0); err != nil {
		t.Fatal(err)
	}
	before := len(broker.requests())
	eng.handleTick(liveTestTick(94, 93, 94, 110, ts+0.5))
	if got := len(broker.requests()); got != before {
		t.Fatalf("tag stop duplicated protective order: before=%d after=%d reqs=%+v",
			before, got, broker.requests())
	}
}

func TestLiveTagStopUsesTagCloseDate(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	placed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if placed {
				return
			}
			placed = true
			_, _ = c.Enter(1, 95, 105)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1,
			Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	tick := func(last, bid, ask float64, ts float64, day string) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: last, Volume: 100, TradingDay: day,
			Bids: [5]Level{{Px: bid, Vol: 10}}, Asks: [5]Level{{Px: ask, Vol: 10}},
		}
	}
	day1 := float64(time.Date(2026, 12, 15, 10, 0, 1, 0, cst).Unix())
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	eng.handleTick(tick(101, 100, 102, day1, "20261215"))
	reqs := broker.requests()
	stratOpen := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: stratOpen.ClientID, Symbol: "RB2605", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(day1), 0),
	}})
	// Carry the strategy lot into the next trading day, then open a manual
	// today lot on the same contract.
	eng.handleTick(tick(101, 100, 102, day2, "20261216"))
	if err := eng.SetStopsForTag("rb", "manual", 80, 120); err != nil {
		t.Fatal(err)
	}
	if err := eng.PlaceManualOrder("rb", Buy, OffsetOpen, 101, 1, "manual"); err != nil {
		t.Fatal(err)
	}
	reqs = broker.requests()
	manualOpen := reqs[len(reqs)-1]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: manualOpen.ClientID, Symbol: "RB2605", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(day2), 0),
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1,
		LongAvg: 101, Multiplier: 10,
	}}})
	before := len(broker.requests())
	eng.handleTick(tick(94, 93, 94, day2+1, "20261216"))
	reqs = broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("strategy stop requests = %+v", reqs)
	}
	stopReq := reqs[len(reqs)-1]
	if stopReq.Side != Sell || stopReq.Offset != OffsetCloseYesterday || stopReq.Qty != 1 ||
		!strings.Contains(stopReq.Reason, "止损") {
		t.Fatalf("SHFE tag stop request = %+v, want sell CloseYesterday qty 1", stopReq)
	}
}

func TestLiveTagStopFillBeforeOrderStatusDoesNotCancel(t *testing.T) {
	placed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if placed {
				return
			}
			placed = true
			_, _ = c.Enter(1, 95, 105)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	reqs := broker.requests()
	stratOpen := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: stratOpen.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(ts), 0),
	}})
	eng.handleTick(liveTestTick(94, 93, 94, 110, ts+0.5))
	reqs = broker.requests()
	stopReq := reqs[len(reqs)-1]
	// Fill arrives before the order status callback; the completed risk order
	// must not be canceled by cleanup.
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: stopReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: stopReq.Price, Qty: stopReq.Qty, Time: time.Unix(int64(ts), 0), Reason: "止损",
	}})
	if got := broker.cancelIDs(); len(got) != 0 {
		t.Fatalf("filled stop order was canceled: %v", got)
	}
}
