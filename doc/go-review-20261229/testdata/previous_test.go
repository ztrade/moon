package live

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestReviewFreezeAtStop(t *testing.T) {
	eng, b := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	publishCloseTestPosition(eng, 1, 1)
	if err := eng.SetStops("ap", 95, 0); err != nil {
		t.Fatal(err)
	}
	eng.handleTick(liveTestTick(94, 93, 95, 110, ts+1))
	publishCloseTestPosition(eng, 1, 0)
	eng.handleTick(liveTestTick(101, 100, 102, 120, ts+2))
	eng.chasePendingExitsLocked(time.Now())
	if len(b.requests()) != 1 {
		t.Fatalf("stop orders %d, want 1 after release", len(b.requests()))
	}
}

func TestReviewLateOpenAlreadyClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
		pos := func(n int) {
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{Symbol: "AP2701", LongQty: n, LongToday: n, LongAvg: 101}}})
		}
		pos(0)
		time.Sleep(time.Second)
		openedAt := time.Now()
		time.Sleep(time.Second)
		pos(1)
		time.Sleep(time.Second)
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "close1", OrderID: "remote-close", Symbol: "AP2701", Side: Sell, Offset: OffsetClose, Qty: 1, Price: 110, Time: time.Now()}})
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "open1", OrderID: "remote-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101, Time: openedAt}})
		if p := eng.Snapshot().Positions; len(p) != 0 {
			t.Fatalf("broker already flat; position = %+v", p)
		}
	})
}

func TestReviewRestoreDate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := []byte(`{"version":3,"symbols":{"ap":{"lots":[{"id":1,"dir":1,"lots":1,"entry_px":90,"opened_day":20261214,"stop":80,"tag":"manual"},{"id":2,"dir":1,"lots":1,"entry_px":105,"opened_day":20261215,"stop":98,"tag":"strategy"}],"tag_levels":{"manual":{"stop":80},"strategy":{"stop":98}}}}}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(c *LiveConfig) {
		c.StatePath = path
		c.DefaultTag = "strategy"
		c.ExternalTag = "manual"
		c.Symbols[0].Exchange = "SHFE"
	})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 105}}})
	eng.handleTick(liveTestTick(106, 105, 107, 100, liveTs(10, 0, 1)))
	if tags := eng.PositionTags("ap"); len(tags) != 1 || tags[0].Tag != "strategy" || tags[0].StopPrice != 98 {
		t.Fatalf("restored %+v", tags)
	}
}

func TestReviewOtherStrategyCloses(t *testing.T) {
	eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(c *LiveConfig) { c.DefaultTag = "strategy"; c.ExternalTag = "other" })
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "open", OrderID: "strat-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101, StrategyID: "test"}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "close", OrderID: "remote-close", Symbol: "AP2701", Side: Sell, Offset: OffsetClose, Qty: 1, Price: 105, StrategyID: "other-client"}})
	s := eng.Snapshot()
	if len(s.PositionTags) != 0 || len(s.Trades) != 1 {
		t.Fatalf("positions=%v tags=%v trades=%v", s.Positions, s.PositionTags, s.Trades)
	}
}

func TestReviewNewExternalFreeze(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, b := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
		eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
		eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), PositionResponseAt: time.Now(), Positions: []BrokerPosition{{Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, ShortFrozen: 1}}})
		time.Sleep(time.Second)
		eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{ID: "remote-new", Symbol: "AP2701", Side: Sell, Offset: OffsetClose, Price: 105, Qty: 1, Status: OrderWorking, Time: time.Now()}})
		err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "third")
		if err == nil {
			t.Fatalf("excess close accepted %+v", b.requests())
		}
	})
}

func TestReviewGlobalStops(t *testing.T) {
	eng, b := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(c *LiveConfig) { c.DefaultTag = "strategy"; c.ExternalTag = "manual" })
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	if err := eng.SetStops("ap", 95, 0); err != nil {
		t.Fatal(err)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101}})
	eng.handleTick(liveTestTick(94, 93, 95, 110, ts+1))
	if len(b.requests()) == 0 {
		t.Fatalf("broker received no stop; displayed position=%+v tags=%+v", eng.Snapshot().Positions, eng.PositionTags("ap"))
	}
}
