package live

import (
	"testing"
	"time"
)

func publishCloseTestPosition(eng *LiveEngine, qty, frozen int) {
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: qty, LongToday: qty, LongAvg: 101, ShortFrozen: frozen, Multiplier: 10,
	}}})
}

func closeTestOrderStatus(req OrderRequest, status string, filled int) Order {
	return Order{
		ID: req.ClientID, Symbol: req.Symbol, Side: req.Side, Offset: req.Offset,
		Price: req.Price, Qty: req.Qty, Filled: filled, Status: status, Time: time.Now(),
	}
}

func TestLiveStopClosesAvailableLotsBeforeFreezeClears(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	publishCloseTestPosition(eng, 5, 1)
	if err := eng.SetStops("ap", 95, 0); err != nil {
		t.Fatal(err)
	}
	eng.handleTick(liveTestTick(94, 93, 95, 110, ts+1))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 4 {
		t.Fatalf("orders = %+v, want immediate stop for four available lots", reqs)
	}
	req := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "stop-available", OrderID: req.ClientID, Symbol: req.Symbol, Side: req.Side,
		Offset: req.Offset, Price: req.Price, Qty: req.Qty,
	}})
	eng.chasePendingExitsLocked(time.Now())
	if got := len(broker.requests()); got != 1 {
		t.Fatalf("submitted %d orders with the last lot still frozen", got)
	}
	publishCloseTestPosition(eng, 1, 0)
	eng.handleTick(liveTestTick(101, 100, 102, 120, ts+2)) // price has recovered
	eng.chasePendingExitsLocked(time.Now())
	reqs = broker.requests()
	if len(reqs) != 2 || reqs[1].Qty != 1 || reqs[1].Reason != "止损" {
		t.Fatalf("orders = %+v, want a stop for the remaining lot after release", reqs)
	}
}

func TestLiveCancellationAlreadyReflectedBySnapshot(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	publishCloseTestPosition(eng, 2, 1) // External close freezes one lot.
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "local close"); err != nil {
		t.Fatal(err)
	}
	req := broker.requests()[0]
	working := closeTestOrderStatus(req, OrderWorking, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &working})
	publishCloseTestPosition(eng, 2, 2) // Both orders now frozen.
	if err := eng.CancelOrder(req.ClientID); err != nil {
		t.Fatal(err)
	}
	// The position query sees the cancellation before the terminal order report.
	publishCloseTestPosition(eng, 2, 1)
	canceled := closeTestOrderStatus(req, OrderCanceled, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &canceled})
	if pos := eng.Snapshot().Positions[0]; pos.LongQty != 2 || pos.ShortFrozen != 1 {
		t.Errorf("position qty=%d frozen=%d, want qty=2 frozen=1", pos.LongQty, pos.ShortFrozen)
	}
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 2, "over-close"); err == nil || len(broker.requests()) != 1 {
		t.Errorf("2-lot close reached the broker while only one lot was available: err=%v requests=%+v", err, broker.requests())
	}
}

func TestLiveNewLocalCloseDoesNotOverlapExternalFreeze(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	publishCloseTestPosition(eng, 2, 1)
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "local close"); err != nil {
		t.Fatal(err)
	}
	// The only broker freeze is from before the local close was sent. The
	// pending local close reserves the other lot.
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "second local close"); err == nil || len(broker.requests()) != 1 {
		t.Errorf("another close reached the broker with zero lots free: err=%v requests=%+v", err, broker.requests())
	}
}

func TestLivePartialAcknowledgementReleasesOwnFrozenRemainder(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	publishCloseTestPosition(eng, 2, 0)
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 2, "local close"); err != nil {
		t.Fatal(err)
	}
	req := broker.requests()[0]
	partial := closeTestOrderStatus(req, OrderPartial, 1)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &partial})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "partial-detail", OrderID: req.ClientID, Symbol: req.Symbol, Side: req.Side,
		Offset: req.Offset, Price: req.Price, Qty: 1, Time: partial.Time,
	}})
	publishCloseTestPosition(eng, 1, 1) // Outstanding lot belongs entirely to this order.
	if err := eng.CancelOrder(req.ClientID); err != nil {
		t.Fatal(err)
	}
	canceled := closeTestOrderStatus(req, OrderCanceled, 1)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &canceled})
	if got := eng.Snapshot().Positions[0].ShortFrozen; got != 0 {
		t.Errorf("snapshot frozen=%d after canceling its only order, want 0", got)
	}
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "close remaining"); err != nil {
		t.Errorf("remaining unreserved lot cannot be closed before the next refresh: %v", err)
	}
}

func TestLiveFilledSnapshotWithExternalFreezeDoesNotDoubleClose(t *testing.T) {
	for _, statusFirst := range []bool{false, true} {
		name := "fill first"
		if statusFirst {
			name = "status first"
		}
		t.Run(name, func(t *testing.T) {
			eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
			eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
			publishCloseTestPosition(eng, 3, 1)
			if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "local close"); err != nil {
				t.Fatal(err)
			}
			req := broker.requests()[0]
			working := closeTestOrderStatus(req, OrderWorking, 0)
			eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &working})
			publishCloseTestPosition(eng, 3, 2)
			publishCloseTestPosition(eng, 2, 1)
			if statusFirst {
				filled := closeTestOrderStatus(req, OrderFilled, 1)
				eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &filled})
			}
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "covered-fill", OrderID: req.ClientID, Symbol: req.Symbol, Side: req.Side,
				Offset: req.Offset, Price: req.Price, Qty: 1, Time: working.Time,
			}})
			snap := eng.Snapshot()
			pos := snap.Positions[0]
			if pos.LongQty != 2 || pos.ShortFrozen != 1 || len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
				t.Fatalf("broker=%+v, book=%+v, want long 2 frozen 1", pos, snap.NetPositions)
			}
		})
	}
}

func TestLiveBrokerCloseDoesNotDuplicateSnapshotFreeze(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", ShortQty: 2, ShortToday: 2, ShortAvg: 101, LongFrozen: 1, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: "external-close", Symbol: "AP2701", Side: Buy, Offset: OffsetClose,
		Price: 100, Qty: 1, Status: OrderWorking, Time: time.Now(),
	}})
	if err := eng.PlaceManualOrder("ap", Buy, OffsetClose, 100, 1, "close free lot"); err != nil {
		t.Fatal(err)
	}
	if err := eng.PlaceManualOrder("ap", Buy, OffsetClose, 100, 1, "close reserved lot"); err == nil || len(broker.requests()) != 1 {
		t.Fatalf("expected a single close request, got err=%v requests=%+v", err, broker.requests())
	}
}

func TestLiveRejectsWholeCloseSplitWhenTotalExceedsAvailability(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec}}
	})
	tick := liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1))
	tick.Symbol = "RB2605"
	eng.handleTick(tick)
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: tick.Symbol, LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101, ShortFrozen: 1, Multiplier: 10,
	}}})
	if err := eng.PlaceManualOrder("rb", Sell, OffsetClose, 105, 2, "over-close"); err == nil || len(broker.requests()) != 0 {
		t.Fatalf("close split exceeded availability: err=%v requests=%+v", err, broker.requests())
	}
}

func TestLiveAddSymbolsPreservesCurrentPositionsAndFrozenLots(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	publishCloseTestPosition(eng, 2, 0)
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "local close"); err != nil {
		t.Fatal(err)
	}
	req := broker.requests()[0]
	working := closeTestOrderStatus(req, OrderWorking, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &working})
	publishCloseTestPosition(eng, 2, 1)
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "close-before-adding-symbol", OrderID: req.ClientID, Symbol: req.Symbol, Side: req.Side,
		Offset: req.Offset, Price: req.Price, Qty: 1, Time: working.Time,
	}})
	if err := eng.AddSymbols([]LiveSymbol{{
		Key: "ap705", Symbol: "AP705", Exchange: "CZCE", TickSize: 1, Spec: liveTestSpec("CZCE"),
	}}); err != nil {
		t.Fatal(err)
	}
	snap := eng.Snapshot()
	if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 1 || snap.Positions[0].ShortFrozen != 0 {
		t.Fatalf("old snapshot reintroduced a closed lot or freeze: %+v", snap.Positions)
	}
}

func TestLiveRemoteCancelAlreadyInFreezeSnapshot(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	publishCloseTestPosition(eng, 2, 1)
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "local"); err != nil {
		t.Fatal(err)
	}
	req := broker.requests()[0]
	working := closeTestOrderStatus(req, OrderWorking, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &working})
	publishCloseTestPosition(eng, 2, 2)
	// The local order was canceled from another client, so cancelPending is false.
	publishCloseTestPosition(eng, 2, 1)
	publishCloseTestPosition(eng, 2, 1) // Repeated snapshots carry the same ambiguity.
	canceled := closeTestOrderStatus(req, OrderCanceled, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &canceled})
	err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 2, "close 2")
	if got := eng.Snapshot().Positions[0].ShortFrozen; got != 1 || err == nil {
		t.Fatalf("freeze %d, close err %v, broker submissions %+v; want freeze 1 and reject 2 lots", got, err, broker.requests())
	}
}
