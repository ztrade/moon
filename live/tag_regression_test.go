package live

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLiveRepeatedExitAllDoesNotDuplicatePendingClose(t *testing.T) {
	placed := false
	var exitNext bool
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if exitNext {
				exitNext = false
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
	exitNext = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	if got := len(broker.requests()); got != before+1 {
		t.Fatalf("first ExitAll requests = %+v", broker.requests())
	}
	// The first strategy close order is still pending; a second ExitAll must
	// not submit another strategy close while manual lots remain untouched.
	exitNext = true
	eng.handleTick(liveTestTick(102, 101, 103, 120, ts+1))
	if got := len(broker.requests()); got != before+1 {
		t.Fatalf("second ExitAll duplicated close: before=%d after=%d reqs=%+v",
			before, got, broker.requests())
	}
}

func TestLiveManualCloseConsumesStrategyLotWhenNoManualLot(t *testing.T) {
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
	if err := eng.ManualTrade("ap", Sell, 1, "manual close"); err != nil {
		t.Fatal(err)
	}
	reqs = broker.requests()
	closeReq := reqs[len(reqs)-1]
	if closeReq.Side != Sell || !closeReq.Offset.IsClose() || closeReq.Qty != 1 {
		t.Fatalf("manual close request = %+v", closeReq)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: 101, Qty: 1, Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 0 || len(snap.PositionTags) != 0 {
		t.Fatalf("strategy position not cleared by manual close: net=%+v tags=%+v",
			snap.NetPositions, snap.PositionTags)
	}
}

func TestLiveFillCloseTodayMatchesTodayLotOnly(t *testing.T) {
	eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day1 := liveTs(10, 0, 1)
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	eng.handleTick(liveTestTick(101, 100, 102, 100, day1))
	eng.orderMeta["S1"] = &liveOrderMeta{open: true, tag: "strategy", stop: 50}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: "S1", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, Time: time.Unix(int64(day1), 0),
	}})
	day2Tick := liveTestTick(110, 109, 111, 110, day2)
	day2Tick.TradingDay = "20261216"
	eng.handleTick(day2Tick)
	eng.orderMeta["S2"] = &liveOrderMeta{open: true, tag: "strategy", stop: 50}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: "S2", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 110, Qty: 1, Time: time.Unix(int64(day2), 0),
	}})
	eng.orderMeta["C1"] = &liveOrderMeta{tag: "strategy"}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F3", OrderID: "C1", Symbol: "AP2701", Side: Sell, Offset: OffsetCloseToday,
		Price: 120, Qty: 1, Time: time.Unix(int64(day2), 0),
	}})
	sym := eng.symbols["ap"]
	if len(sym.book.long) != 1 {
		t.Fatalf("remaining lots = %+v", sym.book.long)
	}
	if got := sym.book.long[0].entryPx; math.Abs(got-101) > 1e-9 {
		t.Fatalf("remaining lot entryPx = %v, want yesterday lot 101 (today lot 110 should be closed)", got)
	}
}

func TestLivePartialTargetFillClearsPendingChase(t *testing.T) {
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
		cfg.MaxLots = 4
		cfg.TargetFrac = 0.5
		cfg.Risk.StopChaseMs = 100
		cfg.Risk.StopChaseMax = 3
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	reqs := broker.requests()
	open := reqs[0]
	if open.Qty != 4 {
		t.Fatalf("open request = %+v", open)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: open.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 4, Time: time.Unix(int64(ts), 0),
	}})
	eng.handleTick(liveTestTick(106, 105, 107, 110, ts+0.5))
	reqs = broker.requests()
	target := reqs[len(reqs)-1]
	if target.Qty != 2 || !strings.Contains(target.Reason, "止盈") {
		t.Fatalf("target request = %+v, want qty 2", target)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: target.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: target.Price, Qty: 2, Time: time.Unix(int64(ts), 0), Reason: target.Reason,
	}})
	before := len(broker.requests())
	eng.mu.Lock()
	eng.chasePendingExitsLocked(time.Now().Add(time.Second))
	eng.mu.Unlock()
	if got := len(broker.requests()); got != before {
		t.Fatalf("chase after partial target submitted another order: before=%d after=%d reqs=%+v",
			before, got, broker.requests())
	}
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("remaining position after partial target = %+v", snap.NetPositions)
	}
}

func TestLiveFillByOrderSysIDUsesOrderTagMeta(t *testing.T) {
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
	eng.handleTick(liveTestTick(94, 93, 94, 110, ts+0.5))
	reqs = broker.requests()
	stopReq := reqs[len(reqs)-1]
	if !strings.Contains(stopReq.Reason, "止损") {
		t.Fatalf("stop request = %+v", stopReq)
	}
	// Broker reports the stop order status with its exchange OrderSysID.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: stopReq.ClientID, OrderSysID: "SYS-STOP-1", Symbol: "AP2701", Side: Sell,
		Offset: OffsetClose, Price: stopReq.Price, Qty: stopReq.Qty, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: stopReq.Reason, StrategyID: "risk",
	}})
	// Fill reports the exchange OrderSysID rather than the local client ID.
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F3", OrderID: "SYS-STOP-1", Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: stopReq.Price, Qty: stopReq.Qty, Time: time.Unix(int64(ts), 0), Reason: "止损",
	}})
	snap := eng.Snapshot()
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" ||
		snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("remaining tags after SysID stop fill = %+v", snap.PositionTags)
	}
}

func TestLivePartialFillOrderUpdateReducesChaseQty(t *testing.T) {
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
		cfg.MaxLots = 4
		cfg.TargetFrac = 0.5
		cfg.Risk.StopChaseMs = 100
		cfg.Risk.StopChaseMax = 3
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	reqs := broker.requests()
	open := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: open.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 4, Time: time.Unix(int64(ts), 0),
	}})
	eng.handleTick(liveTestTick(106, 105, 107, 110, ts+0.5))
	reqs = broker.requests()
	target := reqs[len(reqs)-1]
	if target.Qty != 2 || !strings.Contains(target.Reason, "止盈") {
		t.Fatalf("target request = %+v", target)
	}
	// Cancel callback confirms 1 of 2 lots filled, before the per-fill callback.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: target.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: target.Price, Qty: 2, Filled: 1, Status: OrderCanceled,
		Time: time.Unix(int64(ts), 0), Reason: target.Reason, StrategyID: "risk",
	}})
	before := len(broker.requests())
	eng.mu.Lock()
	eng.chasePendingExitsLocked(time.Now().Add(time.Second))
	eng.mu.Unlock()
	reqs = broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("chase requests = %+v", reqs)
	}
	chase := reqs[len(reqs)-1]
	if chase.Qty != 1 {
		t.Fatalf("chase qty = %d, want remaining 1 (not 2)", chase.Qty)
	}
}

func TestLiveActiveCloseTodayReducesTodayAvailable(t *testing.T) {
	exitNext := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !exitNext {
				return
			}
			exitNext = false
			_, _ = c.ExitQty(1, 1)
		},
	}
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	tick := func(ts float64) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: 101, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
		}
	}
	eng.handleTick(tick(day2))
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261216, tag: "strategy"})
	eng.rollDayLocked(20261216)
	exitNext = true
	eng.handleTick(tick(day2 + 1))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Offset != OffsetCloseToday || reqs[0].Qty != 1 {
		t.Fatalf("first exit request = %+v", reqs)
	}
	exitNext = true
	eng.handleTick(tick(day2 + 2))
	reqs = broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("second exit requests = %+v", reqs)
	}
	if reqs[1].Offset != OffsetCloseYesterday || reqs[1].Qty != 1 {
		t.Fatalf("second exit request = %+v, want CloseYesterday qty 1", reqs[1])
	}
}

func TestLiveManualCrossTagCloseSplitsTodayYesterday(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	tick := Tick{
		Symbol: "RB2605", Ts: day2, Last: 101, Volume: 100, TradingDay: "20261216",
		Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
	}
	eng.handleTick(tick)
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261216, tag: "manual"})
	eng.rollDayLocked(20261216)
	if err := eng.PlaceManualOrder("rb", Sell, OffsetClose, 100, 2, "manual close"); err != nil {
		t.Fatal(err)
	}
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("manual cross-tag close requests = %+v, want 2 split orders", reqs)
	}
	if reqs[0].Offset != OffsetCloseToday || reqs[0].Qty != 1 ||
		reqs[1].Offset != OffsetCloseYesterday || reqs[1].Qty != 1 {
		t.Fatalf("manual close split = %+v / %+v", reqs[0], reqs[1])
	}
}

func TestLiveRestoreEmptyTagStaysDefaultTag(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	strat := &liveTestStrat{name: "test"}
	eng, _ := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = ""
		cfg.ExternalTag = "manual"
		cfg.StatePath = statePath
	})
	sym := eng.symbols["ap"]
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 90, openedDay: 20261215, tag: ""})
	eng.stateDirty = true
	eng.saveStateLocked()
	if _, err := os.Stat(statePath); err != nil {
		t.Fatal(err)
	}
	eng2, _ := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = ""
		cfg.ExternalTag = "manual"
		cfg.StatePath = statePath
	})
	eng2.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	sym2 := eng2.symbols["ap"]
	if len(sym2.book.long) != 1 || sym2.book.long[0].tag != "" {
		t.Fatalf("restored lots = %+v, want empty default tag preserved", sym2.book.long)
	}
}

func TestLiveSetStopsDoesNotClearRunningPendingExit(t *testing.T) {
	eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	sym := eng.symbols["ap"]
	eng.pendingExits[pendingExitKey(sym.key, Sell, "止损", "strategy")] = &livePendingExit{
		Key: sym.key, Symbol: sym.contract, Side: Sell, Reason: "止损", Tag: "strategy", Failed: true,
		Qty: 1, Initial: 1, Remaining: 1,
	}
	eng.pendingExits[pendingExitKey(sym.key, Sell, "止损", "manual")] = &livePendingExit{
		Key: sym.key, Symbol: sym.contract, Side: Sell, Reason: "止损", Tag: "manual", Failed: false,
		Qty: 1, Initial: 1, Remaining: 1,
	}
	if err := eng.SetStops("ap", 90, 110); err == nil {
		t.Fatal("SetStops succeeded while one pending exit was still running")
	}
	if len(eng.pendingExits) != 2 {
		t.Fatalf("SetStops cleared pending exits despite failure: %+v", eng.pendingExits)
	}
	if err := eng.SetStopsForTag("ap", "manual", 90, 110); err == nil {
		t.Fatal("SetStopsForTag succeeded while manual pending exit was running")
	}
	if len(eng.pendingExits) != 2 {
		t.Fatalf("SetStopsForTag cleared other tags: %+v", eng.pendingExits)
	}
	if err := eng.SetStopsForTag("ap", "strategy", 90, 110); err != nil {
		t.Fatal(err)
	}
	if len(eng.pendingExits) != 1 {
		t.Fatalf("SetStopsForTag should clear only failed strategy pending: %+v", eng.pendingExits)
	}
}

func TestLiveRestoreEmptyExternalTagStaysEmpty(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	exitNext := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if exitNext {
				exitNext = false
				_, _ = c.ExitAll()
			}
		},
	}
	eng, _ := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = ""
		cfg.StatePath = statePath
	})
	sym := eng.symbols["ap"]
	// A manual lot under ExternalTag == "" is saved with an explicit empty tag.
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 90, openedDay: 20261215, tag: ""})
	eng.stateDirty = true
	eng.saveStateLocked()
	eng2, broker2 := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = ""
		cfg.StatePath = statePath
	})
	eng2.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	sym2 := eng2.symbols["ap"]
	if len(sym2.book.long) != 1 || sym2.book.long[0].tag != "" {
		t.Fatalf("restored lots = %+v, want empty manual tag preserved", sym2.book.long)
	}
	// Strategy ExitAll must not treat the restored manual lot as its own.
	exitNext = true
	eng2.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	if got := len(broker2.requests()); got != 0 {
		t.Fatalf("strategy ExitAll submitted manual close: %+v", broker2.requests())
	}
}

func TestLiveManualCrossTagPendingTodayBlocksStrategyClose(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	exitNext := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if exitNext {
				exitNext = false
				_, _ = c.ExitQty(1, 1)
			}
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	tick := func(ts float64) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: 101, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
		}
	}
	eng.handleTick(tick(day2))
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261216, tag: "strategy"})
	eng.rollDayLocked(20261216)
	if err := eng.PlaceManualOrder("rb", Sell, OffsetCloseToday, 100, 1, "manual close"); err != nil {
		t.Fatal(err)
	}
	if reqs := broker.requests(); len(reqs) != 1 || reqs[0].Offset != OffsetCloseToday {
		t.Fatalf("manual close requests = %+v", reqs)
	}
	before := len(broker.requests())
	exitNext = true
	eng.handleTick(tick(day2 + 1))
	if got := len(broker.requests()); got != before {
		t.Fatalf("strategy close reused today position already frozen by manual order: %+v",
			broker.requests()[before:])
	}
}

func TestLiveChaseAfterOrderStatusFillUsesRemainingCloseDate(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.Risk.StopChaseMs = 100
		cfg.Risk.StopChaseMax = 3
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	mkTick := func(last, ts float64) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: last, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: last - 1, Vol: 10}}, Asks: [5]Level{{Px: last + 1, Vol: 10}},
		}
	}
	eng.handleTick(mkTick(101, day2))
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261216, tag: "strategy"})
	eng.rollDayLocked(20261216)
	eng.handleTick(mkTick(94, day2+1))
	reqs := broker.requests()
	if len(reqs) != 2 || reqs[0].Offset != OffsetCloseToday || reqs[1].Offset != OffsetCloseYesterday {
		t.Fatalf("initial split stop requests = %+v", reqs)
	}
	todayOrder, ydOrder := reqs[0], reqs[1]
	now := time.Now()
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: todayOrder.ClientID, Symbol: "RB2605", Side: Sell, Offset: OffsetCloseToday,
		Price: todayOrder.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: now, Reason: todayOrder.Reason, StrategyID: "risk",
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: ydOrder.ClientID, Symbol: "RB2605", Side: Sell, Offset: OffsetCloseYesterday,
		Price: ydOrder.Price, Qty: 1, Filled: 0, Status: OrderCanceled,
		Time: now, Reason: ydOrder.Reason, StrategyID: "risk",
	}})
	before := len(broker.requests())
	eng.mu.Lock()
	eng.chasePendingExitsLocked(time.Now().Add(2 * time.Second))
	eng.mu.Unlock()
	reqs = broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("chase requests = %+v, want one remaining order", reqs)
	}
	chase := reqs[len(reqs)-1]
	if chase.Offset != OffsetCloseYesterday || chase.Qty != 1 {
		t.Fatalf("chase request = %+v, want CloseYesterday qty 1", chase)
	}
}

func TestLiveStopSplitPartialPlaceErrorKeepsPendingAndRetries(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.Risk.StopChaseMs = 100
		cfg.Risk.StopChaseMax = 3
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	mkTick := func(last, ts float64) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: last, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: last - 1, Vol: 10}}, Asks: [5]Level{{Px: last + 1, Vol: 10}},
		}
	}
	eng.handleTick(mkTick(101, day2))
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261216, tag: "strategy"})
	eng.rollDayLocked(20261216)
	failedYd := false
	broker.placeErr = func(req OrderRequest) error {
		if req.Offset == OffsetCloseYesterday && !failedYd {
			failedYd = true
			return errors.New("mock place failure")
		}
		return nil
	}
	eng.handleTick(mkTick(94, day2+1))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Offset != OffsetCloseToday || reqs[0].Qty != 1 {
		t.Fatalf("partial split requests = %+v, want only CloseToday", reqs)
	}
	firstID := reqs[0].ClientID
	eng.mu.Lock()
	pending := eng.pendingExits[pendingExitKey("rb", Sell, "止损", "strategy")]
	var orderIDs []string
	if pending != nil {
		orderIDs = append(orderIDs, pending.OrderIDs...)
	}
	eng.mu.Unlock()
	if pending == nil {
		t.Fatal("partial split stop lost pending exit tracking")
	}
	if len(orderIDs) != 1 || orderIDs[0] != firstID {
		t.Fatalf("pending order ids = %v, want [%s]", orderIDs, firstID)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: firstID, Symbol: "RB2605", Side: Sell, Offset: OffsetCloseToday,
		Price: reqs[0].Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Now(), Reason: reqs[0].Reason, StrategyID: "risk",
	}})
	before := len(broker.requests())
	eng.mu.Lock()
	eng.chasePendingExitsLocked(time.Now().Add(2 * time.Second))
	eng.mu.Unlock()
	reqs = broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("retry requests = %+v, want one retry for failed leg", reqs)
	}
	retry := reqs[len(reqs)-1]
	if retry.Offset != OffsetCloseYesterday || retry.Qty != 1 {
		t.Fatalf("retry request = %+v, want CloseYesterday qty 1", retry)
	}
}

func TestLiveRepeatedExitQtyReservesScopeTodayDates(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitQty(1, 1)
			_, _ = c.ExitQty(1, 1)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	tick := func(ts float64) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: 101, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
		}
	}
	eng.handleTick(tick(day2))
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 3, LongToday: 2, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261216, tag: "strategy"})
	sym.book.add(lot{id: 3, dir: 1, lots: 1, entryPx: 101, openedDay: 20261216, tag: "manual"})
	eng.rollDayLocked(20261216)
	armed = true
	eng.handleTick(tick(day2 + 1))
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("exit requests = %+v, want 2", reqs)
	}
	if reqs[0].Offset != OffsetCloseToday || reqs[0].Qty != 1 ||
		reqs[1].Offset != OffsetCloseYesterday || reqs[1].Qty != 1 {
		t.Fatalf("exit split = %+v / %+v, want CloseToday then CloseYesterday", reqs[0], reqs[1])
	}
}

func TestLiveFilledCloseBeforeFillCallbackReservesAvailable(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 || !reqs[0].Offset.IsClose() || reqs[0].Qty != 1 {
		t.Fatalf("first exit request = %+v", reqs)
	}
	first := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: first.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: first.Price, Qty: first.Qty, Filled: first.Qty, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: first.Reason, StrategyID: first.StrategyID,
	}})
	before := len(broker.requests())
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 120, ts+1))
	if got := len(broker.requests()); got != before {
		t.Fatalf("second ExitAll submitted before fill callback: %+v", broker.requests()[before:])
	}
}

func TestLiveStartupPositionDateReconciledFromBrokerRoll(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	// Position snapshot arrives before the first tick; the seed lot has an
	// unknown openedDay because no trading day has been seen yet.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 1, LongToday: 1, LongYd: 0, LongAvg: 101, Multiplier: 10,
	}}})
	day1 := float64(time.Date(2026, 12, 15, 10, 0, 1, 0, cst).Unix())
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	mkTick := func(day, ts float64, td string) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: 101, Volume: 100, TradingDay: td,
			Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
		}
	}
	eng.handleTick(mkTick(day1, day1+1, "20261215"))
	// Next day the broker reports the same 1 lot as yesterday; total quantity
	// is unchanged, but the lot date must be corrected.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 1, LongToday: 0, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}}})
	sym := eng.symbols["rb"]
	if len(sym.book.long) != 1 || sym.book.long[0].openedDay == 20261215 || sym.book.long[0].openedDay == 0 {
		t.Fatalf("reconciled lot date = %+v, want yesterday (not 0/today)", sym.book.long)
	}
	eng.handleTick(mkTick(day2, day2+1, "20261216"))
	if err := eng.PlaceManualOrder("rb", Sell, OffsetClose, 100, 1, "manual close"); err != nil {
		t.Fatal(err)
	}
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Offset != OffsetCloseYesterday || reqs[0].Qty != 1 {
		t.Fatalf("close request = %+v, want CloseYesterday qty 1", reqs)
	}
}

func TestLiveOrderFilledPositionSnapshotThenFillDeductsOnce(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	// Manual lot first in FIFO, strategy lot second.
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("close request = %+v", reqs)
	}
	closeReq := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-CLOSE-1", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions after snapshot+fill = %+v, want 1 remaining", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("position tags = %+v, want manual 1", snap.PositionTags)
	}
	if sym.pos.LongQty != 1 || sym.book.lots(1) != 1 {
		t.Fatalf("local pos/book = %d/%v, want 1/1 (fill was double deducted)", sym.pos.LongQty, sym.book.lots(1))
	}
}

func TestLiveHistoricalFillReleasesOrderReservation(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("close request = %+v", reqs)
	}
	closeReq := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	// Real-time EventFill was lost; the broker historical query returns it.
	eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{{
		ID: "H-MISSED-FILL", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}}})
	snap := eng.Snapshot()
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags after historical fill = %+v, want manual 1", snap.PositionTags)
	}
	before := len(broker.requests())
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 1, "manual close"); err != nil {
		t.Fatalf("remaining 1 lot still blocked after historical fill: %v", err)
	}
	if got := len(broker.requests()); got != before+1 {
		t.Fatalf("manual close requests = %+v", broker.requests())
	}
}

func TestLiveSnapshotPartialClosePreservesTagAndDateSplit(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	tick := Tick{
		Symbol: "RB2605", Ts: day2, Last: 101, Volume: 100, TradingDay: "20261216",
		Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
	}
	eng.handleTick(tick)
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	// Strategy 1 yesterday lot + one manual lot of 2 today lots.
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 2, entryPx: 101, openedDay: 20261216, tag: "manual"})
	// Broker snapshot after closing 1 today lot: today 1 + yesterday 1.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}}})
	tags := map[string]PositionTag{}
	for _, tp := range eng.PositionTags("rb") {
		tags[tp.Tag] = tp
	}
	if tp := tags["strategy"]; tp.LongQty != 1 {
		t.Fatalf("strategy lot was wrongly reconciled away: %+v", eng.PositionTags("rb"))
	}
	if tp := tags["manual"]; tp.LongQty != 1 {
		t.Fatalf("manual lot qty after partial close = %+v, want 1", tp)
	}
	if err := eng.PlaceManualOrder("rb", Sell, OffsetClose, 100, 2, "manual close"); err != nil {
		t.Fatal(err)
	}
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("remaining 2-lot close requests = %+v, want split today+yesterday", reqs)
	}
	if reqs[0].Offset != OffsetCloseToday || reqs[0].Qty != 1 ||
		reqs[1].Offset != OffsetCloseYesterday || reqs[1].Qty != 1 {
		t.Fatalf("remaining close split = %+v / %+v", reqs[0], reqs[1])
	}
}

func TestLiveManualPendingCloseDoesNotBlockStrategyStop(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	mkTick := func(last, ts float64) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: last, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: last - 1, Vol: 10}}, Asks: [5]Level{{Px: last + 1, Vol: 10}},
		}
	}
	eng.handleTick(mkTick(101, day2))
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261216, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261216, tag: "manual"})
	eng.rollDayLocked(20261216)
	if err := eng.PlaceManualOrder("rb", Sell, OffsetCloseToday, 100, 1, "manual close"); err != nil {
		t.Fatal(err)
	}
	before := len(broker.requests())
	eng.handleTick(mkTick(94, day2+1))
	reqs := broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("strategy stop requests = %+v, want stop order despite manual own-lot close", reqs)
	}
	stopReq := reqs[len(reqs)-1]
	if stopReq.Side != Sell || stopReq.Offset != OffsetCloseToday || stopReq.Qty != 1 ||
		!strings.Contains(stopReq.Reason, "止损") {
		t.Fatalf("strategy stop request = %+v", stopReq)
	}
}

func TestLiveOldSnapshotAfterOrderFilledDoesNotDoubleBook(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("close request = %+v", reqs)
	}
	closeReq := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	// Stale snapshot captured before the fill arrives after OrderFilled.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-STALE-1", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags after stale snapshot + fill = %+v, want manual 1", snap.PositionTags)
	}
	if sym.pos.LongQty != 1 || sym.book.lots(1) != 1 {
		t.Fatalf("pos/book = %d/%v, want 1/1", sym.pos.LongQty, sym.book.lots(1))
	}
}

func TestLiveNewSnapshotBeforeOrderFilledKeepsManualLot(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("close request = %+v", reqs)
	}
	closeReq := reqs[0]
	// New snapshot reflecting the fill arrives before OrderFilled.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-NEW-1", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1 remaining", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags = %+v, want manual 1", snap.PositionTags)
	}
	if sym.pos.LongQty != 1 {
		t.Fatalf("pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveSnapshotCoveredFillDoesNotBlockManualStop(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, stop: 0, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("strategy close request = %+v", reqs)
	}
	closeReq := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	// Snapshot confirms only the 1 manual lot remains; EventFill not yet arrived.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	before := len(broker.requests())
	eng.handleTick(liveTestTick(94, 93, 94, 120, ts+1))
	reqs = broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("manual stop requests = %+v, want stop order", reqs)
	}
	stopReq := reqs[len(reqs)-1]
	if !strings.Contains(stopReq.Reason, "止损") || stopReq.Side != Sell || stopReq.Qty != 1 {
		t.Fatalf("manual stop request = %+v", stopReq)
	}
}

func TestLiveHistoricalPartialFillAppliedEvenWithStaleOrderStatus(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 2 {
		t.Fatalf("close request = %+v, want qty 2", reqs)
	}
	closeReq := reqs[0]
	// First 1 lot is applied live.
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-PART-1", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	// Order status still reports only 1 filled lot; historical query finds the
	// second fill first.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 2, Filled: 1, Status: OrderPartial,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{{
		ID: "H-PART-2", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 0 || len(snap.PositionTags) != 0 {
		t.Fatalf("after historical partial fill net=%+v tags=%+v, want flat",
			snap.NetPositions, snap.PositionTags)
	}
	// Order becomes fully filled and the same historical fill is queried again.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 2, Filled: 2, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{{
		ID: "H-PART-2", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}}})
	snap = eng.Snapshot()
	if len(snap.NetPositions) != 0 || sym.book.lots(1) != 0 || sym.pos.LongQty != 0 {
		t.Fatalf("after repeat query pos=%d book=%v net=%+v, want 0",
			sym.pos.LongQty, sym.book.lots(1), snap.NetPositions)
	}
}

func TestLiveGenericCloseFeeKeepsYesterdayDateWhenSnapshotEmpty(t *testing.T) {
	spec := liveTestSpec("CZCE")
	spec.Code = "ap"
	spec.FeeOpen = 1
	spec.FeeClose = 2
	spec.FeeToday = 20
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	tick := func(last, ts float64) Tick {
		return Tick{
			Symbol: "AP2701", Ts: ts, Last: last, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: last - 1, Vol: 10}}, Asks: [5]Level{{Px: last + 1, Vol: 10}},
		}
	}
	eng.handleTick(tick(101, day2))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 1, LongYd: 1, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{
		id: 1, dir: 1, lots: 1, entryPx: 101, feeOpen: 1,
		openedDay: 20261215, tag: "strategy",
	})
	armed = true
	eng.handleTick(tick(102, day2+1))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("close request = %+v", reqs)
	}
	closeReq := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(day2), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-FEE-1", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(day2), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.Trades) != 1 {
		t.Fatalf("trades = %+v, want 1", snap.Trades)
	}
	if got := snap.Trades[0].Fees; math.Abs(got-3) > 1e-9 {
		t.Fatalf("total fees = %v, want 3 (open 1 + close-yesterday 2, got close-today 20)", got)
	}
}

func TestLivePartialSnapshotCoverageOfSplitFills(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 3, LongToday: 3, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 2, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 2 {
		t.Fatalf("close request = %+v, want qty 2", reqs)
	}
	closeReq := reqs[0]
	// Order becomes fully filled, then a snapshot taken between the two fills
	// arrives (it reflects only one of the two closed lots).
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 2, Filled: 2, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10,
	}}})
	// Both fill details arrive after the snapshot.
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-SPLIT-1", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-SPLIT-2", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags after partial snapshot fills = %+v, want manual 1", snap.PositionTags)
	}
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1 manual lot remaining", snap.NetPositions)
	}
	if sym.pos.LongQty != 1 {
		t.Fatalf("pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveExternalReductionSnapshotNotAttributedToPendingOrder(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("strategy close request = %+v", reqs)
	}
	closeReq := reqs[0]
	// External client closes the manual lot while the local strategy order is
	// still working (position snapshot shows the local order's frozen qty).
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
	}}})
	// Now the local strategy order fills.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-EXT-LOCAL-1", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 0 || len(snap.PositionTags) != 0 || sym.book.lots(1) != 0 {
		t.Fatalf("after external reduction + local fill: net=%+v tags=%+v book=%v, want flat",
			snap.NetPositions, snap.PositionTags, sym.book.lots(1))
	}
	if sym.pos.LongQty != 0 {
		t.Fatalf("pos long = %d, want 0", sym.pos.LongQty)
	}
}

func TestLiveOpenSnapshotBeforeOrderFilledDoesNotDoubleAdd(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.Enter(1, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Offset != OffsetOpen || reqs[0].Qty != 1 {
		t.Fatalf("open request = %+v", reqs)
	}
	openReq := reqs[0]
	// Position snapshot arrives before OrderFilled/Fill.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 102, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-OPEN-1", OrderID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("position tags = %+v, want strategy 1", snap.PositionTags)
	}
	sym := eng.symbols["ap"]
	if sym.pos.LongQty != 1 {
		t.Fatalf("pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveEqualCloseYdAndOpenTodaySnapshotCoverage(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitQty(1, 1)
			_, _ = c.Enter(1, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	mkTick := func(ts float64) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: 101, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
		}
	}
	eng.handleTick(mkTick(day2))
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 1, LongToday: 0, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	eng.rollDayLocked(20261216)
	// Strategy closes yesterday 1 lot and opens today 1 lot.
	armed = true
	eng.handleTick(mkTick(day2 + 1))
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %+v, want close+open", reqs)
	}
	closeReq, openReq := reqs[0], reqs[1]
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "RB2605", Side: Sell, Offset: OffsetCloseYesterday,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(day2), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "RB2605", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(day2), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Snapshot already reflects closing the old yesterday lot and opening today.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 1, LongToday: 1, LongYd: 0, LongAvg: 102, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-CLOSE-YD", OrderID: closeReq.ClientID, Symbol: "RB2605", Side: Sell,
		Offset: OffsetCloseYesterday, Price: closeReq.Price, Qty: 1,
		Time: time.Unix(int64(day2), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-OPEN-TD", OrderID: openReq.ClientID, Symbol: "RB2605", Side: Buy,
		Offset: OffsetOpen, Price: openReq.Price, Qty: 1,
		Time: time.Unix(int64(day2), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags = %+v, want strategy 1 (old yd closed, new today open)", snap.PositionTags)
	}
	if sym.pos.LongQty != 1 {
		t.Fatalf("pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveExternalOpenSnapshotNotOverwrittenByStrategyFill(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.Enter(1, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Offset != OffsetOpen || reqs[0].Qty != 1 {
		t.Fatalf("open request = %+v", reqs)
	}
	openReq := reqs[0]
	// External client opens 1 lot before the broker acknowledges the local
	// order as working; snapshot seeds a manual lot.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Now the strategy's own 1 lot fills; broker holds 2 lots total.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-OPEN-STRAT-1", OrderID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("net positions = %+v, want 2 lots", snap.NetPositions)
	}
	tags := map[string]int{}
	for _, tp := range snap.PositionTags {
		tags[tp.Tag] = tp.LongQty
	}
	if tags["manual"] != 1 || tags["strategy"] != 1 {
		t.Fatalf("tags = %+v, want manual 1 + strategy 1", snap.PositionTags)
	}
	sym := eng.symbols["ap"]
	if sym.pos.LongQty != 2 {
		t.Fatalf("pos long = %d, want 2", sym.pos.LongQty)
	}
}

func TestLiveAckedWorkingOpenSnapshotAfterFillDoesNotDoubleAdd(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.Enter(1, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Offset != OffsetOpen || reqs[0].Qty != 1 {
		t.Fatalf("open request = %+v", reqs)
	}
	openReq := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// The order fills at the broker, and the snapshot reflecting that fill
	// arrives before the fill detail callback.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 102, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-ACKED-OPEN-1", OrderID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
		Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags = %+v, want strategy 1", snap.PositionTags)
	}
	sym := eng.symbols["ap"]
	if sym.pos.LongQty != 1 {
		t.Fatalf("pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveFrozenOtherOrderDoesNotSkipSnapshotRemovalJournal(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitQty(1, 1)
			_, _ = c.ExitQty(1, 1)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 3, LongToday: 3, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 2, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("close requests = %+v, want 2 orders", reqs)
	}
	// Snapshot includes the first fill; the second order is still frozen 1 lot.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
	}}})
	for i, req := range reqs {
		eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
			ID: req.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
			Price: req.Price, Qty: 1, Filled: 1, Status: OrderFilled,
			Time: time.Unix(int64(ts), 0), Reason: req.Reason, StrategyID: req.StrategyID,
		}})
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
			ID: "F-FROZEN-" + string(rune('A'+i)), OrderID: req.ClientID,
			Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
			Price: req.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
			Reason: req.Reason, StrategyID: req.StrategyID,
		}})
	}
	snap := eng.Snapshot()
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags after two closes = %+v, want manual 1", snap.PositionTags)
	}
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1 manual lot", snap.NetPositions)
	}
	if sym.pos.LongQty != 1 {
		t.Fatalf("pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveLimitOrderDoesNotClaimExternalHigherPriceOpen(t *testing.T) {
	for _, withWorking := range []bool{true, false} {
		name := "working"
		if !withWorking {
			name = "no_working"
		}
		t.Run(name, func(t *testing.T) {
			armed := false
			strat := &liveTestStrat{
				name: "test",
				onTick: func(c Context) {
					if !armed {
						return
					}
					armed = false
					_, _ = c.EnterLimit(1, 95, 90, 0)
				},
			}
			eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
				cfg.DefaultTag = "strategy"
				cfg.ExternalTag = "manual"
				cfg.MaxLots = 1
			})
			ts := liveTs(10, 0, 1)
			eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
			armed = true
			eng.handleTick(liveTestTick(101, 100, 102, 110, ts+0.5))
			reqs := broker.requests()
			if len(reqs) != 1 || reqs[0].Price != 95 ||
				reqs[0].Offset != OffsetOpen || reqs[0].Qty != 1 {
				t.Fatalf("limit open request = %+v", reqs)
			}
			openReq := reqs[0]
			if withWorking {
				eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
					ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
					Price: 95, Qty: 1, Status: OrderWorking,
					Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
				}})
			}
			// External opens 1 lot at 110 before the local limit order fills at 95.
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
				Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 110, Multiplier: 10,
			}}})
			eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
				ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
				Price: 95, Qty: 1, Filled: 1, Status: OrderFilled,
				Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
			}})
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "F-LIMIT-95-" + name, OrderID: openReq.ClientID, Symbol: "AP2701",
				Side: Buy, Offset: OffsetOpen, Price: 95, Qty: 1,
				Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
			}})
			snap := eng.Snapshot()
			if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
				t.Fatalf("net positions = %+v, want 2 lots", snap.NetPositions)
			}
			tags := map[string]int{}
			for _, tp := range snap.PositionTags {
				tags[tp.Tag] = tp.LongQty
			}
			if tags["manual"] != 1 || tags["strategy"] != 1 {
				t.Fatalf("tags = %+v, want manual 1 + strategy 1", snap.PositionTags)
			}
			sym := eng.symbols["ap"]
			if sym.pos.LongQty != 2 {
				t.Fatalf("pos long = %d, want 2", sym.pos.LongQty)
			}
		})
	}
}

func TestLiveSnapshotExternalClosePlusOneStrategyFillLeavesNoPhantom(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitQty(1, 1)
			_, _ = c.ExitQty(1, 1)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 3, LongToday: 3, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 2, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("close requests = %+v, want 2", reqs)
	}
	// Snapshot reflects external manual close (1) + first strategy close (1);
	// the second strategy close is still frozen.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
	}}})
	for i, req := range reqs {
		eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
			ID: req.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
			Price: req.Price, Qty: 1, Filled: 1, Status: OrderFilled,
			Time: time.Unix(int64(ts), 0), Reason: req.Reason, StrategyID: req.StrategyID,
		}})
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
			ID: "F-MIX-" + string(rune('A'+i)), OrderID: req.ClientID,
			Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
			Price: req.Price, Qty: 1, Time: time.Unix(int64(ts), 0),
			Reason: req.Reason, StrategyID: req.StrategyID,
		}})
	}
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 0 || len(snap.PositionTags) != 0 {
		t.Fatalf("after mixed snapshot + two closes net=%+v tags=%+v, want flat",
			snap.NetPositions, snap.PositionTags)
	}
	if sym.book.lots(1) != 0 || sym.pos.LongQty != 0 {
		t.Fatalf("book=%v pos=%d, want flat", sym.book.lots(1), sym.pos.LongQty)
	}
}

func TestLivePartialStatusAfterSnapshotKeepsWorkingTiming(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.Enter(1, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 2
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 2 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("open request = %+v, want qty 2", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 2, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Snapshot reflects the first filled lot before the fill detail arrives.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: openReq.Price, Multiplier: 10,
	}}})
	// Partial status arrives after snapshot; it must not overwrite the earlier
	// working acknowledgement sequence.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 2, Filled: 1, Status: OrderPartial,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-PARTIAL-OPEN-1", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: openReq.Price, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags = %+v, want strategy 1", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 1 {
		t.Fatalf("pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveLimitBetterPriceFillMatchesSnapshot(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 105, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Price != 105 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("limit request = %+v", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 105, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Snapshot reflects a fill at a better price (100 vs limit 105).
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 100, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 105, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-LIMIT-BETTER-1", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: 100, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags = %+v, want strategy 1", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 1 {
		t.Fatalf("pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveLaterSubmittedCloseFilledFirstDoesNotDoubleDeduct(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitQty(1, 1)
			_, _ = c.ExitQty(1, 1)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 3, LongToday: 3, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 2, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("close requests = %+v, want 2", reqs)
	}
	firstOrder, secondOrder := reqs[0], reqs[1]
	ts := liveTs(10, 0, 2)
	// The first order is known to be working when the broker reports the
	// freeze. The second order's terminal report still arrives later.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: firstOrder.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: firstOrder.Price, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: firstOrder.Reason, StrategyID: firstOrder.StrategyID,
	}})
	// Snapshot reflects the second (later-submitted) order's fill; the first
	// order is still frozen.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
	}}})
	// Real fill callback for the second order arrives first.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: secondOrder.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: secondOrder.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: secondOrder.Reason, StrategyID: secondOrder.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-SECOND-FIRST", OrderID: secondOrder.ClientID, Symbol: "AP2701",
		Side: Sell, Offset: OffsetClose, Price: secondOrder.Price, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: secondOrder.Reason, StrategyID: secondOrder.StrategyID,
	}})
	if sym.pos.LongQty != 2 {
		t.Fatalf("pos long after second-order fill = %d, want 2 (snapshot already included it)", sym.pos.LongQty)
	}
	eng.mu.Lock()
	avail := eng.availableCloseQtyLocked(sym, Sell)
	eng.mu.Unlock()
	if avail <= 0 {
		t.Fatalf("available close qty = %d, want > 0 (book still has a strategy lot)", avail)
	}
	tags := map[string]int{}
	for _, tp := range eng.PositionTags("ap") {
		tags[tp.Tag] = tp.LongQty
	}
	if tags["manual"] != 1 || tags["strategy"] != 1 {
		t.Fatalf("tags after second-order fill = %+v, want manual 1 + strategy 1", eng.PositionTags("ap"))
	}
	// Now the first order fills; final position is only the manual lot.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: firstOrder.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: firstOrder.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: firstOrder.Reason, StrategyID: firstOrder.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-FIRST-SECOND", OrderID: firstOrder.ClientID, Symbol: "AP2701",
		Side: Sell, Offset: OffsetClose, Price: firstOrder.Price, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: firstOrder.Reason, StrategyID: firstOrder.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1 manual lot", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "manual" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("final tags = %+v, want manual 1", snap.PositionTags)
	}
	if sym.pos.LongQty != 1 {
		t.Fatalf("final pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveFirstStatusPartialAfterSnapshotDoesNotDoubleOpen(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.Enter(1, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 2
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 2 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("open request = %+v, want qty 2", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	// Snapshot arrives first and reflects the first filled lot.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: openReq.Price, Multiplier: 10,
	}}})
	// The very first order status is OrderPartial; it must not be treated as
	// an acknowledgement that arrived after the snapshot.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 2, Filled: 1, Status: OrderPartial,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-FIRST-PARTIAL", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: openReq.Price, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" || snap.PositionTags[0].LongQty != 1 {
		t.Fatalf("tags = %+v, want strategy 1", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 1 {
		t.Fatalf("pos long = %d, want 1", sym.pos.LongQty)
	}
}

func TestLiveExternalSnapshotAtLimitPriceNotMatchedByDifferentFillPrice(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 105, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Price != 105 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("limit request = %+v", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 105, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Snapshot belongs to an external open at 100, within the 105 buy limit.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 100, Multiplier: 10,
	}}})
	// Strategy fill actually prints at 102, not 100.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 105, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-STRAT-102", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: 102, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("net positions = %+v, want 2 lots", snap.NetPositions)
	}
	tags := map[string]int{}
	for _, tp := range snap.PositionTags {
		tags[tp.Tag] = tp.LongQty
	}
	if tags["manual"] != 1 || tags["strategy"] != 1 {
		t.Fatalf("tags = %+v, want manual 1 + strategy 1", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 2 {
		t.Fatalf("pos long = %d, want 2", sym.pos.LongQty)
	}
}

func TestLiveShfeCloseYesterdayFirstKeepsTodayAndRecordsTrade(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitQty(1, 1)
			_, _ = c.ExitQty(1, 1)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	mkTick := func(ts float64) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: 101, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
		}
	}
	eng.handleTick(mkTick(day2))
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261216, tag: "strategy"})
	eng.rollDayLocked(20261216)
	armed = true
	eng.handleTick(mkTick(day2 + 1))
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("close requests = %+v, want 2", reqs)
	}
	todayOrder, ydOrder := reqs[0], reqs[1]
	if todayOrder.Offset != OffsetCloseToday || ydOrder.Offset != OffsetCloseYesterday {
		t.Fatalf("order offsets = %v / %v, want CloseToday then CloseYesterday", todayOrder.Offset, ydOrder.Offset)
	}
	// Later-submitted CloseYesterday fills first; CloseToday remains frozen.
	// Broker snapshot: today 1 + yesterday 0, with 1 frozen for CloseToday.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 1, LongToday: 1, LongYd: 0, LongAvg: 101,
		Multiplier: 10, ShortFrozen: 1,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: ydOrder.ClientID, Symbol: "RB2605", Side: Sell, Offset: OffsetCloseYesterday,
		Price: ydOrder.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(day2), 0), Reason: ydOrder.Reason, StrategyID: ydOrder.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-YD-FIRST", OrderID: ydOrder.ClientID, Symbol: "RB2605", Side: Sell,
		Offset: OffsetCloseYesterday, Price: ydOrder.Price, Qty: 1,
		Time: time.Unix(int64(day2), 0), Reason: ydOrder.Reason, StrategyID: ydOrder.StrategyID,
	}})
	snap := eng.Snapshot()
	if sym.pos.LongQty != 1 || sym.pos.LongToday != 1 || sym.pos.LongYd != 0 {
		t.Fatalf("pos after yd fill = %+v, want today 1 only", sym.pos)
	}
	if len(sym.book.long) != 1 || sym.book.long[0].openedDay != 20261216 {
		t.Fatalf("book long after yd fill = %+v, want today lot only", sym.book.long)
	}
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1 today lot", snap.NetPositions)
	}
	if len(snap.Trades) != 1 {
		t.Fatalf("trades = %+v, want yd close trade recorded", snap.Trades)
	}
}

func TestLiveMultiFillSameOrderDifferentPricesSingleSnapshot(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 110, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 2
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 2 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("open request = %+v, want qty 2", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 110, Qty: 2, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// One snapshot covers both fills at 100 and 105 (avg 102.5).
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 102.5, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 110, Qty: 2, Filled: 2, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	for i, px := range []float64{100, 105} {
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
			ID: "F-MULTI-ONE-" + string(rune('A'+i)), OrderID: openReq.ClientID,
			Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Price: px, Qty: 1,
			Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
		}})
	}
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("net positions = %+v, want 2", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" || snap.PositionTags[0].LongQty != 2 {
		t.Fatalf("tags = %+v, want strategy 2", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 2 {
		t.Fatalf("pos long = %d, want 2", sym.pos.LongQty)
	}
}

func TestLiveMultiFillSameOrderDifferentPricesTwoSnapshots(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 110, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 2
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 2 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("open request = %+v, want qty 2", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 110, Qty: 2, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// First snapshot covers fill 1 at 100.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 100, Multiplier: 10,
	}}})
	// Second snapshot covers fill 2 at 105 (overall avg 102.5).
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 102.5, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 110, Qty: 2, Filled: 2, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	for i, px := range []float64{100, 105} {
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
			ID: "F-MULTI-TWO-" + string(rune('A'+i)), OrderID: openReq.ClientID,
			Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Price: px, Qty: 1,
			Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
		}})
	}
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("net positions = %+v, want 2", snap.NetPositions)
	}
	if len(snap.PositionTags) != 1 || snap.PositionTags[0].Tag != "strategy" || snap.PositionTags[0].LongQty != 2 {
		t.Fatalf("tags = %+v, want strategy 2", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 2 {
		t.Fatalf("pos long = %d, want 2", sym.pos.LongQty)
	}
}

func TestLiveOldSnapshotAfterOrderFilledKeepsExternalPosition(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 105, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Price != 105 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("limit request = %+v", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 105, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Strategy fill occurs at 105, OrderFilled arrives before the stale
	// snapshot that only contains an external open at 100.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 105, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 100, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-STRAT-105", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: 105, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("net positions = %+v, want 2", snap.NetPositions)
	}
	tags := map[string]int{}
	for _, tp := range snap.PositionTags {
		tags[tp.Tag] = tp.LongQty
	}
	if tags["manual"] != 1 || tags["strategy"] != 1 {
		t.Fatalf("tags = %+v, want manual 1 + strategy 1", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 2 {
		t.Fatalf("pos long = %d, want 2", sym.pos.LongQty)
	}
}

func TestLiveSnapshotBeforeOrderStatusesEqualCloseYdOpenToday(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitQty(1, 1)
			_, _ = c.Enter(1, 95, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	mkTick := func(ts float64) Tick {
		return Tick{
			Symbol: "RB2605", Ts: ts, Last: 101, Volume: 100, TradingDay: "20261216",
			Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
		}
	}
	eng.handleTick(mkTick(day2))
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 1, LongToday: 0, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	eng.rollDayLocked(20261216)
	armed = true
	eng.handleTick(mkTick(day2 + 1))
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %+v, want close+open", reqs)
	}
	closeReq, openReq := reqs[0], reqs[1]
	// Snapshot reflects close-yesterday + open-today before either order status.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 1, LongToday: 1, LongYd: 0, LongAvg: 102, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "RB2605", Side: Sell, Offset: OffsetCloseYesterday,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(day2), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "RB2605", Side: Buy, Offset: OffsetOpen,
		Price: openReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(day2), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-CLOSEYD-BEFORE-STATUS", OrderID: closeReq.ClientID, Symbol: "RB2605",
		Side: Sell, Offset: OffsetCloseYesterday, Price: closeReq.Price, Qty: 1,
		Time: time.Unix(int64(day2), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-OPENTD-BEFORE-STATUS", OrderID: openReq.ClientID, Symbol: "RB2605",
		Side: Buy, Offset: OffsetOpen, Price: openReq.Price, Qty: 1,
		Time: time.Unix(int64(day2), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1", snap.NetPositions)
	}
	if len(sym.book.long) != 1 || sym.book.long[0].openedDay != 20261216 ||
		sym.book.long[0].tag != "strategy" {
		t.Fatalf("book long = %+v, want one strategy today lot", sym.book.long)
	}
	if sym.pos.LongQty != 1 || sym.pos.LongToday != 1 || sym.pos.LongYd != 0 {
		t.Fatalf("pos = %+v, want today 1 only", sym.pos)
	}
	if len(snap.Trades) != 1 {
		t.Fatalf("trades = %+v, want yesterday close trade recorded", snap.Trades)
	}
}

func TestLiveSnapshotCoveredStrategyCloseDoesNotBlockManualStop(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, stop: 0, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("strategy close request = %+v", reqs)
	}
	// Snapshot already reflects the strategy close, but OrderFilled has not
	// arrived yet. Broker shows only the 1 manual lot with zero frozen.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	before := len(broker.requests())
	eng.handleTick(liveTestTick(94, 93, 94, 120, ts+1))
	reqs = broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("manual stop requests = %+v, want stop order", reqs)
	}
	stopReq := reqs[len(reqs)-1]
	if !strings.Contains(stopReq.Reason, "止损") || stopReq.Side != Sell || stopReq.Qty != 1 {
		t.Fatalf("manual stop request = %+v", stopReq)
	}
}

func TestLiveMixedLocalAndExternalOpenSnapshotConsumesOnlyLocalFill(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 100, 90, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Price != 100 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("open request = %+v", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 100, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// One snapshot mixes local open at 100 and external open at 110 (avg 105).
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 105, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 100, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-MIXED-LOCAL-OPEN", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: 100, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("net positions = %+v, want 2", snap.NetPositions)
	}
	tags := map[string]int{}
	for _, tp := range snap.PositionTags {
		tags[tp.Tag] = tp.LongQty
	}
	if tags["manual"] != 1 || tags["strategy"] != 1 {
		t.Fatalf("tags = %+v, want manual 1 + strategy 1", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 2 {
		t.Fatalf("pos long = %d, want 2", sym.pos.LongQty)
	}
}

func TestLiveOutOfOrderCloseReportsKeepTodayDateView(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	tick := Tick{
		Symbol: "RB2605", Ts: day2, Last: 101, Volume: 100, TradingDay: "20261216",
		Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
	}
	eng.handleTick(tick)
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 3, LongToday: 2, LongYd: 1, LongAvg: 101, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 2, entryPx: 101, openedDay: 20261216, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	eng.rollDayLocked(20261216)
	eng.mu.Lock()
	todayID, err := eng.submitWithPriceLocked(sym, Sell, OffsetCloseToday, 100, 1, "close today",
		eng.strategyID, true, &liveOrderMeta{tag: "strategy"})
	if err != nil {
		eng.mu.Unlock()
		t.Fatal(err)
	}
	ydID, err := eng.submitWithPriceLocked(sym, Sell, OffsetCloseYesterday, 100, 1, "close yd",
		eng.strategyID, true, &liveOrderMeta{tag: "strategy"})
	eng.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if reqs := broker.requests(); len(reqs) != 2 {
		t.Fatalf("close requests = %+v", reqs)
	}
	// Snapshot already reflects the CloseToday fill (remaining today1 + yd1),
	// with CloseYesterday still frozen 1 lot.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101,
		Multiplier: 10, ShortFrozen: 1,
	}}})
	ts := time.Unix(int64(day2), 0)
	// The later CloseYesterday fill report arrives before CloseToday's report.
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-YD-REPORT-FIRST", OrderID: ydID, Symbol: "RB2605", Side: Sell,
		Offset: OffsetCloseYesterday, Price: 100, Qty: 1,
		Time: ts, Reason: "close yd", StrategyID: "test",
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-TODAY-REPORT-SECOND", OrderID: todayID, Symbol: "RB2605", Side: Sell,
		Offset: OffsetCloseToday, Price: 100, Qty: 1,
		Time: ts, Reason: "close today", StrategyID: "test",
	}})
	if sym.pos.LongQty != 1 || sym.pos.LongToday != 1 || sym.pos.LongYd != 0 {
		t.Fatalf("pos after out-of-order close reports = %+v, want one today lot", sym.pos)
	}
	if len(sym.book.long) != 1 || sym.book.long[0].openedDay != 20261216 {
		t.Fatalf("book long = %+v, want one today lot", sym.book.long)
	}
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 1 {
		t.Fatalf("net positions = %+v, want 1", snap.NetPositions)
	}
}

func TestLiveOrderFilledBeforeFillDetailStillAllowsManualStop(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, stop: 0, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("strategy close request = %+v", reqs)
	}
	closeReq := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	// OrderFilled arrives before fill detail and must not consume the
	// snapshot-covered reservation credit for the still-unbooked fill.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: closeReq.Price, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: time.Unix(int64(ts), 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	before := len(broker.requests())
	eng.handleTick(liveTestTick(94, 93, 94, 120, ts+1))
	reqs = broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("manual stop requests = %+v, want stop order", reqs)
	}
	stopReq := reqs[len(reqs)-1]
	if !strings.Contains(stopReq.Reason, "止损") || stopReq.Side != Sell || stopReq.Qty != 1 {
		t.Fatalf("manual stop request = %+v", stopReq)
	}
}

func TestLiveMixedSnapshotSubsequentFillKeepsExternalLot(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 110, 90, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 2
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 2 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("open request = %+v, want qty 2", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 110, Qty: 2, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Snapshot holds first strategy fill at 100 plus external open at 110.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 105, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-MIX-100", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: 100, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Second strategy fill at 105 must not consume the remaining external lot
	// (whose updated cost is now 110).
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-MIX-105", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: 105, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 3 {
		t.Fatalf("net positions = %+v, want 3", snap.NetPositions)
	}
	tags := map[string]int{}
	for _, tp := range snap.PositionTags {
		tags[tp.Tag] = tp.LongQty
	}
	if tags["manual"] != 1 || tags["strategy"] != 2 {
		t.Fatalf("tags = %+v, want manual 1 + strategy 2", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 3 {
		t.Fatalf("pos long = %d, want 3", sym.pos.LongQty)
	}
}

func TestLiveMixedSnapshotExternalCostUpdatedAfterPartialConsume(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 110, 90, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 1 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("open request = %+v", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 110, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 105, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-COST-100", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: 100, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	sym := eng.symbols["ap"]
	var manualCost float64
	for _, l := range sym.book.long {
		if l.tag == "manual" {
			manualCost = l.entryPx
		}
	}
	if math.Abs(manualCost-110) > 1e-9 {
		t.Fatalf("remaining external cost = %v, want 110", manualCost)
	}
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 110, 1, "manual close"); err != nil {
		t.Fatal(err)
	}
	reqs = broker.requests()
	closeReq := reqs[len(reqs)-1]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-COST-CLOSE", OrderID: closeReq.ClientID, Symbol: "AP2701",
		Side: Sell, Offset: OffsetClose, Price: 110, Qty: 1,
		Time: time.Unix(int64(ts)+1, 0), Reason: closeReq.Reason, StrategyID: closeReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.Trades) != 1 {
		t.Fatalf("trades = %+v, want 1", snap.Trades)
	}
	if math.Abs(snap.Trades[0].EntryPx-110) > 1e-9 || math.Abs(snap.Trades[0].ExitPx-110) > 1e-9 {
		t.Fatalf("trade entry/exit = %v/%v, want 110/110", snap.Trades[0].EntryPx, snap.Trades[0].ExitPx)
	}
}

func TestLiveTwoSnapshotCoveredClosesAfterFirstFillStillAllowManualStop(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitQty(1, 1)
			_, _ = c.ExitQty(1, 1)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 3, LongToday: 3, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 2, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("strategy close requests = %+v, want 2", reqs)
	}
	// Snapshot already reflects both strategy closes: only manual 1 remains,
	// zero frozen.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10,
	}}})
	// First fill detail arrives without a separate OrderFilled status event.
	first := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-TWO-CLOSES-1", OrderID: first.ClientID, Symbol: "AP2701",
		Side: Sell, Offset: OffsetClose, Price: first.Price, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: first.Reason, StrategyID: first.StrategyID,
	}})
	before := len(broker.requests())
	eng.handleTick(liveTestTick(94, 93, 94, 120, ts+1))
	reqs = broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("manual stop requests = %+v, want stop order", reqs)
	}
	stopReq := reqs[len(reqs)-1]
	if !strings.Contains(stopReq.Reason, "止损") || stopReq.Side != Sell || stopReq.Qty != 1 {
		t.Fatalf("manual stop request = %+v", stopReq)
	}
}

func TestLiveSnapshotTwoExternalAtUpperLimitNotConsumedByStrategyFill(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 105, 90, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	tk := liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1))
	tk.UpperLimit = 110
	eng.handleTick(tk)
	armed = true
	tk2 := liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2))
	tk2.UpperLimit = 110
	eng.handleTick(tk2)
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Offset != OffsetOpen || reqs[0].Qty != 1 {
		t.Fatalf("open request = %+v", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 105, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Two external opens at the 110 upper limit.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 110, Multiplier: 10,
	}}})
	// Strategy fills later at 100; implied remaining price 120 exceeds limit.
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-EXT-LIMIT-2", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: 100, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 3 {
		t.Fatalf("net positions = %+v, want 3", snap.NetPositions)
	}
	tags := map[string]int{}
	for _, tp := range snap.PositionTags {
		tags[tp.Tag] = tp.LongQty
	}
	if tags["manual"] != 2 || tags["strategy"] != 1 {
		t.Fatalf("tags = %+v, want manual 2 + strategy 1", snap.PositionTags)
	}
	if sym := eng.symbols["ap"]; sym.pos.LongQty != 3 {
		t.Fatalf("pos long = %d, want 3", sym.pos.LongQty)
	}
}

func TestLiveCancelUnfilledManualCloseDoesNotConsumeStrategyCredit(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.ExitAll()
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 101, stop: 95, openedDay: 20261215, tag: "manual"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 101, stop: 0, openedDay: 20261215, tag: "strategy"})
	armed = true
	eng.handleTick(liveTestTick(102, 101, 103, 110, ts+0.5))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("strategy close request = %+v", reqs)
	}
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 1, "manual close"); err != nil {
		t.Fatal(err)
	}
	reqs = broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("manual close request = %+v", reqs)
	}
	manualClose := reqs[1]
	// Broker acknowledged the manual close as working before the snapshot.
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: manualClose.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: manualClose.Price, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: manualClose.Reason, StrategyID: manualClose.StrategyID,
	}})
	// Snapshot reflects the strategy close, while the manual close order is
	// still frozen 1 lot.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
	}}})
	if err := eng.CancelOrder(manualClose.ClientID); err != nil {
		t.Fatal(err)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: manualClose.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: manualClose.Price, Qty: 1, Filled: 0, Status: OrderCanceled,
		Time: time.Unix(int64(ts), 0), Reason: manualClose.Reason, StrategyID: manualClose.StrategyID,
	}})
	before := len(broker.requests())
	eng.handleTick(liveTestTick(94, 93, 94, 120, ts+1))
	reqs = broker.requests()
	if len(reqs) != before+1 {
		eng.mu.Lock()
		l := append([]LogEntry(nil), eng.logs...)
		tags := eng.tagPositionSnapshotLocked(sym)
		credit := fmt.Sprint(sym.snapshotCloseReserveCredit)
		pool := fmt.Sprint(sym.snapshotCloseToday, sym.snapshotClosePool)
		availAll := eng.availableCloseQtyLocked(sym, Sell)
		availScope := eng.availableCloseQtyForScopeLocked(sym, Sell, "manual")
		lots := fmt.Sprintf("%+v", sym.book.long)
		eng.mu.Unlock()
		t.Fatalf("manual stop requests = %+v, want stop order; logs=%+v tags=%+v credit=%s pool=%s avail=%d/%d lots=%s", reqs, l, tags, credit, pool, availAll, availScope, lots)
	}
	stopReq := reqs[len(reqs)-1]
	if !strings.Contains(stopReq.Reason, "止损") || stopReq.Side != Sell || stopReq.Qty != 1 {
		t.Fatalf("manual stop request = %+v", stopReq)
	}
}

func TestLiveNewHigherCostExternalLotNotClaimedByStrategyFill(t *testing.T) {
	armed := false
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !armed {
				return
			}
			armed = false
			_, _ = c.EnterLimit(1, 100, 90, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
		cfg.MaxLots = 1
	})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 90, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 90, openedDay: 20261215, tag: "manual"})
	armed = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Price != 100 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("open request = %+v", reqs)
	}
	openReq := reqs[0]
	ts := liveTs(10, 0, 2)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openReq.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 100, Qty: 1, Status: OrderWorking,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	// Existing external 1@90 + new external 1@110 => total 2 avg 100.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-STRAT-AT-100", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetOpen, Price: 100, Qty: 1,
		Time: time.Unix(int64(ts), 0), Reason: openReq.Reason, StrategyID: openReq.StrategyID,
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 3 {
		t.Fatalf("net positions = %+v, want 3", snap.NetPositions)
	}
	tags := map[string]int{}
	for _, tp := range snap.PositionTags {
		tags[tp.Tag] = tp.LongQty
	}
	if tags["manual"] != 2 || tags["strategy"] != 1 {
		t.Fatalf("tags = %+v, want manual 2 + strategy 1", snap.PositionTags)
	}
	if sym.pos.LongQty != 3 {
		t.Fatalf("pos long = %d, want 3", sym.pos.LongQty)
	}
	// Verify new external lot cost was set to its marginal 110, not avg 100.
	var costs []float64
	for _, l := range sym.book.long {
		if l.tag == "manual" {
			costs = append(costs, l.entryPx)
		}
	}
	if len(costs) != 2 || math.Abs(costs[0]-90) > 1e-9 || math.Abs(costs[1]-110) > 1e-9 {
		t.Fatalf("manual lot costs = %v, want [90 110]", costs)
	}
}

func TestLiveCancelLocalOrderDoesNotReleaseExternalSnapshotFrozen(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 2, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	// Snapshot: 2 long lots, 1 frozen by an external order.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
	}}})
	// Local client places and cancels another 1-lot close order after snapshot.
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 1, "local close"); err != nil {
		t.Fatal(err)
	}
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("local close request = %+v", reqs)
	}
	localOrder := reqs[0]
	if err := eng.CancelOrder(localOrder.ClientID); err != nil {
		t.Fatal(err)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: localOrder.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: localOrder.Price, Qty: 1, Filled: 0, Status: OrderCanceled,
		Time: time.Unix(int64(ts), 0), Reason: localOrder.Reason, StrategyID: localOrder.StrategyID,
	}})
	eng.mu.Lock()
	avail := eng.availableCloseQtyLocked(sym, Sell)
	frozen := sym.pos.ShortFrozen
	eng.mu.Unlock()
	if avail != 1 || frozen != 1 {
		t.Fatalf("after cancel avail/frozen = %d/%d, want 1/1 (external frozen kept)", avail, frozen)
	}
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 2, "over close"); err == nil {
		t.Fatalf("engine allowed closing 2 lots despite external frozen 1 lot: %+v", broker.requests())
	}
}

func TestLiveSnapshotAddedExternalLotKeepsStopUsingMarginalPrice(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 90, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 90, openedDay: 20261215, tag: "manual"})
	if err := eng.SetStopsForTag("ap", "manual", 105, 0); err != nil {
		t.Fatal(err)
	}
	// Snapshot adds another external lot at 110 (overall avg 100).
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	foundStop := false
	for _, l := range sym.book.long {
		if l.tag == "manual" && math.Abs(l.entryPx-110) < 1e-9 && math.Abs(l.stop-105) < 1e-9 {
			foundStop = true
		}
	}
	if !foundStop {
		t.Fatalf("new external lot missing valid stop 105: %+v", sym.book.long)
	}
	before := len(broker.requests())
	eng.handleTick(liveTestTick(104, 103, 104, 120, ts+1))
	reqs := broker.requests()
	if len(reqs) != before+1 {
		t.Fatalf("stop requests = %+v, want external stop order", reqs)
	}
	stopReq := reqs[len(reqs)-1]
	if !strings.Contains(stopReq.Reason, "止损") || stopReq.Side != Sell {
		t.Fatalf("stop request = %+v", stopReq)
	}
}

func TestLiveRejectedLocalOrderDoesNotReleaseExternalFrozen(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	sym := eng.symbols["ap"]
	sym.lastDay = 20261215
	sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 2, entryPx: 101, openedDay: 20261215, tag: "strategy"})
	// Snapshot 1: one lot frozen by an external order.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
	}}})
	// Local close placed after snapshot 1.
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 1, "local close"); err != nil {
		t.Fatal(err)
	}
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("local close request = %+v", reqs)
	}
	localOrder := reqs[0]
	// Snapshot 2 arrives before broker accepts the local order; its frozen lot
	// still belongs to the external order.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: localOrder.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: localOrder.Price, Qty: 1, Filled: 0, Status: OrderRejected,
		Time: time.Unix(int64(ts), 0), Reason: "rejected", StrategyID: localOrder.StrategyID,
	}})
	eng.mu.Lock()
	avail := eng.availableCloseQtyLocked(sym, Sell)
	frozen := sym.pos.ShortFrozen
	eng.mu.Unlock()
	if avail != 1 || frozen != 1 {
		t.Fatalf("after rejection avail/frozen = %d/%d, want 1/1 (external frozen kept)", avail, frozen)
	}
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 2, "over close"); err == nil {
		t.Fatalf("engine allowed closing 2 lots despite external frozen 1 lot: %+v", broker.requests())
	}
}

func TestLiveSnapshotCloseYdOpenTodayUsesRemainingCost(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{
			Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec,
		}}
		cfg.DefaultTag = "strategy"
		cfg.ExternalTag = "manual"
	})
	day2 := float64(time.Date(2026, 12, 16, 10, 0, 1, 0, cst).Unix())
	tick := Tick{
		Symbol: "RB2605", Ts: day2, Last: 101, Volume: 100, TradingDay: "20261216",
		Bids: [5]Level{{Px: 100, Vol: 10}}, Asks: [5]Level{{Px: 102, Vol: 10}},
	}
	eng.handleTick(tick)
	sym := eng.symbols["rb"]
	sym.lastDay = 20261216
	sym.pos = BrokerPosition{
		Symbol: "RB2605", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 100, Multiplier: 10,
	}
	sym.hasPos = true
	sym.book.add(lot{id: 1, dir: 1, lots: 1, entryPx: 90, openedDay: 20261215, tag: "strategy"})
	sym.book.add(lot{id: 2, dir: 1, lots: 1, entryPx: 110, openedDay: 20261216, tag: "strategy"})
	eng.rollDayLocked(20261216)
	eng.mu.Lock()
	closeID, err := eng.submitWithPriceLocked(sym, Sell, OffsetCloseYesterday, 90, 1, "close yd",
		eng.strategyID, true, &liveOrderMeta{tag: "strategy"})
	if err != nil {
		eng.mu.Unlock()
		t.Fatal(err)
	}
	openID, err := eng.submitWithPriceLocked(sym, Buy, OffsetOpen, 102, 1, "open today",
		eng.strategyID, true, &liveOrderMeta{tag: "strategy"})
	eng.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if reqs := broker.requests(); len(reqs) != 2 {
		t.Fatalf("orders = %+v, want 2", reqs)
	}
	ts := time.Unix(int64(day2), 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: closeID, Symbol: "RB2605", Side: Sell, Offset: OffsetCloseYesterday,
		Price: 90, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: ts, Reason: "close yd", StrategyID: "test",
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: openID, Symbol: "RB2605", Side: Buy, Offset: OffsetOpen,
		Price: 102, Qty: 1, Filled: 1, Status: OrderFilled,
		Time: ts, Reason: "open today", StrategyID: "test",
	}})
	// Snapshot: old yd90 closed, today110 retained, new today opened at102
	// => today2, yd0, avg106.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 2, LongToday: 2, LongYd: 0, LongAvg: 106, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-CLOSE-YD-COST", OrderID: closeID, Symbol: "RB2605", Side: Sell,
		Offset: OffsetCloseYesterday, Price: 90, Qty: 1, Time: ts,
		Reason: "close yd", StrategyID: "test",
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-OPEN-TD-COST", OrderID: openID, Symbol: "RB2605", Side: Buy,
		Offset: OffsetOpen, Price: 102, Qty: 1, Time: ts,
		Reason: "open today", StrategyID: "test",
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("net positions = %+v, want 2", snap.NetPositions)
	}
	if len(sym.book.long) != 2 {
		t.Fatalf("book lots = %+v, want 2", sym.book.long)
	}
	costs := map[float64]bool{}
	for _, l := range sym.book.long {
		costs[l.entryPx] = true
	}
	if !costs[110] || !costs[102] {
		t.Fatalf("book costs = %+v, want 110 and 102 (not 112)", sym.book.long)
	}
	if sym.pos.LongQty != 2 {
		t.Fatalf("pos long = %d, want 2", sym.pos.LongQty)
	}
}

func TestLiveUnacceptedLocalOrderEventsDoNotReleaseExternalFrozen(t *testing.T) {
	for _, mode := range []string{"cancel", "order_filled", "fill"} {
		t.Run(mode, func(t *testing.T) {
			eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
				cfg.DefaultTag = "strategy"
				cfg.ExternalTag = "manual"
			})
			ts := liveTs(10, 0, 1)
			eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
			sym := eng.symbols["ap"]
			sym.lastDay = 20261215
			sym.pos = BrokerPosition{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10}
			sym.hasPos = true
			sym.book.add(lot{id: 1, dir: 1, lots: 2, entryPx: 101, openedDay: 20261215, tag: "manual"})
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
				Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
			}}})
			if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 1, "local close"); err != nil {
				t.Fatal(err)
			}
			reqs := broker.requests()
			if len(reqs) != 1 {
				t.Fatalf("local close request = %+v", reqs)
			}
			order := reqs[0]
			// Snapshot captured before the broker accepted the local order; its
			// 1 frozen lot still belongs to an external order.
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
				Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10, ShortFrozen: 1,
			}}})
			tsTime := time.Unix(int64(ts), 0)
			switch mode {
			case "cancel":
				eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
					ID: order.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
					Price: order.Price, Qty: 1, Filled: 0, Status: OrderCanceled,
					Time: tsTime, Reason: order.Reason, StrategyID: order.StrategyID,
				}})
			case "order_filled":
				eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
					ID: order.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
					Price: order.Price, Qty: 1, Filled: 1, Status: OrderFilled,
					Time: tsTime, Reason: order.Reason, StrategyID: order.StrategyID,
				}})
				eng.mu.Lock()
				frozen := sym.pos.ShortFrozen
				eng.mu.Unlock()
				if frozen != 1 {
					t.Fatalf("frozen after OrderFilled = %d, want 1 (external freeze kept)", frozen)
				}
				return
			case "fill":
				eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
					ID: "F-UNACCEPTED-LOCAL", OrderID: order.ClientID, Symbol: "AP2701",
					Side: Sell, Offset: OffsetClose, Price: order.Price, Qty: 1,
					Time: tsTime, Reason: order.Reason, StrategyID: order.StrategyID,
				}})
			}
			eng.mu.Lock()
			frozen := sym.pos.ShortFrozen
			eng.mu.Unlock()
			if frozen != 1 {
				t.Fatalf("frozen after %s = %d, want 1 (external freeze kept)", mode, frozen)
			}
		})
	}
}

func TestLiveExternalFreezeCancelKeepsLocalFreezeAttribution(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, ShortFrozen: 1, Multiplier: 10,
	}}})
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 1, "local close"); err != nil {
		t.Fatal(err)
	}
	req := broker.requests()[0]
	now := time.Now()
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: req.ClientID, Symbol: req.Symbol, Side: req.Side, Offset: req.Offset,
		Price: req.Price, Qty: req.Qty, Status: OrderWorking, Time: now,
	}})
	// Both the external close and our local close are frozen.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, ShortFrozen: 2, Multiplier: 10,
	}}})
	// External freeze disappears while the local freeze remains.
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, ShortFrozen: 1, Multiplier: 10,
	}}})
	sym := eng.symbols["ap"]
	eng.mu.Lock()
	avail := eng.availableCloseQtyLocked(sym, Sell)
	frozen := sym.pos.ShortFrozen
	eng.mu.Unlock()
	if frozen != 1 || avail != 1 {
		t.Fatalf("after external freeze canceled frozen=%d avail=%d, want 1/1", frozen, avail)
	}
}

func TestLiveCancelFinishedReleasesOwnSnapshotFrozen(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10,
	}}})
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 1, "local close"); err != nil {
		t.Fatal(err)
	}
	req := broker.requests()[0]
	now := time.Now()
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: req.ClientID, Symbol: req.Symbol, Side: req.Side, Offset: req.Offset,
		Price: req.Price, Qty: req.Qty, Status: OrderWorking, Time: now,
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, ShortFrozen: 1, Multiplier: 10,
	}}})
	if err := eng.CancelOrder(req.ClientID); err != nil {
		t.Fatal(err)
	}
	eng.handleBrokerEvent(BrokerEvent{
		Type: EventCancelRejected, ClientID: req.ClientID, CancelFinished: true,
	})
	sym := eng.symbols["ap"]
	eng.mu.Lock()
	avail := eng.availableCloseQtyLocked(sym, Sell)
	frozen := sym.pos.ShortFrozen
	eng.mu.Unlock()
	if frozen != 0 || avail != 2 {
		t.Fatalf("after cancel finished frozen=%d avail=%d, want 0/2", frozen, avail)
	}
}
