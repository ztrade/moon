package live

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestLiveStopLatchesBehindPartialWorkingClose(t *testing.T) {
	var exitOnce bool
	strat := &liveTestStrat{name: "test", onTick: func(c Context) {
		if exitOnce {
			exitOnce = false
			_, _ = c.ExitQty(1, 1)
		}
	}}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Price: 101, Qty: 2, StrategyID: "test",
	}})
	if err := eng.SetStopsForTag("ap", "strategy", 95, 0); err != nil {
		t.Fatal(err)
	}
	exitOnce = true
	eng.handleTick(liveTestTick(101, 100, 102, 110, ts+1))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 1 || !reqs[0].Offset.IsClose() {
		t.Fatalf("setup close reqs = %+v", reqs)
	}
	// The stop triggers while a partial strategy close is still working.
	eng.handleTick(liveTestTick(94, 93, 94, 120, ts+2))
	if len(broker.requests()) != 1 {
		t.Fatalf("stop duplicated working close: %+v", broker.requests())
	}
	canceled := closeTestOrderStatus(reqs[0], OrderCanceled, 0)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &canceled})
	eng.chasePendingExitsLocked(time.Now())
	reqs = broker.requests()
	if len(reqs) != 2 || reqs[1].Reason != "止损" || reqs[1].Qty != 2 {
		t.Fatalf("latched stop not submitted: %+v", reqs)
	}
}

func TestLiveLateOpenAlreadyRemovedBySnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
			cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
		})
		pos := func(n int) {
			eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{
				Symbol: "AP2701", LongQty: n, LongToday: n, LongAvg: 101,
			}}})
		}
		eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
		pos(0)
		time.Sleep(time.Second)
		opened := time.Now()
		time.Sleep(time.Second)
		pos(1)
		time.Sleep(time.Second)
		closed := time.Now()
		time.Sleep(time.Second)
		pos(0)
		time.Sleep(time.Second)
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
			ID: "close", OrderID: "remote-close", Symbol: "AP2701", Side: Sell,
			Offset: OffsetClose, Price: 110, Qty: 1, Time: closed,
		}})
		eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
			ID: "open", OrderID: "remote-open", Symbol: "AP2701", Side: Buy,
			Offset: OffsetOpen, Price: 101, Qty: 1, Time: opened,
		}})
		snap := eng.Snapshot()
		if len(snap.Positions) != 0 || len(snap.NetPositions) != 0 {
			t.Fatalf("late open resurrected closed position: positions=%+v net=%+v",
				snap.Positions, snap.NetPositions)
		}
		if len(snap.Trades) != 1 || snap.Trades[0].EntryPx != 101 || snap.Trades[0].ExitPx != 110 {
			t.Fatalf("trades = %+v, want one complete trade", snap.Trades)
		}
	})
}

func TestLiveGlobalExitNotBlockedByTagPendingStop(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
		cfg.MaxLots = 2
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "strategy-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, StrategyID: "test",
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "manual-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, StrategyID: "manual",
	}})
	if err := eng.SetStopsForTag("ap", "strategy", 95, 0); err != nil {
		t.Fatal(err)
	}
	eng.handleTick(liveTestTick(94, 93, 94, 110, ts+1))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 1 || reqs[0].Reason != "止损" {
		t.Fatalf("strategy stop requests = %+v", reqs)
	}
	sym := eng.symbols["ap"]
	if !eng.triggerPositionExitLocked(sym, Sell, 2, "强平", 0) {
		t.Fatal("global exit was suppressed by a tag-specific pending stop")
	}
	if eng.pendingExitForSideTagLocked(sym, Sell, tagAll) == nil {
		t.Fatalf("global pending exit missing: %+v", eng.pendingExits)
	}
	stopReq := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "strategy-stop-fill", OrderID: stopReq.ClientID, Symbol: "AP2701",
		Side: Sell, Offset: OffsetClose, Price: 94, Qty: 1,
		Time: time.Now(), Reason: "止损",
	}})
	eng.chasePendingExitsLocked(time.Now())
	reqs = broker.requests()
	if len(reqs) != 2 || reqs[1].Reason != "强平" || reqs[1].Qty != 1 {
		t.Fatalf("global exit did not continue after tag close: %+v", reqs)
	}
}

func TestLivePositionTagAveragesAreIsolated(t *testing.T) {
	eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
	})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "strategy-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 1, StrategyID: "test",
	}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "manual-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 111, Qty: 1, StrategyID: "manual",
	}})
	tags := map[string]PositionTag{}
	for _, tp := range eng.PositionTags("ap") {
		tags[tp.Tag] = tp
	}
	if tp := tags["strategy"]; tp.LongQty != 1 || tp.LongAvg != 101 {
		t.Fatalf("strategy tag = %+v", tp)
	}
	if tp := tags["manual"]; tp.LongQty != 1 || tp.LongAvg != 111 {
		t.Fatalf("manual tag = %+v", tp)
	}
}

func TestLiveOrdersSyncedMatchesScopedQueryID(t *testing.T) {
	eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: "ORD-000001", OrderSysID: "12345", Exchange: "CZCE", Symbol: "AP2701", Side: Buy,
		Offset: OffsetOpen, Price: 101, Qty: 1, Status: OrderWorking,
		Time: time.Now().Add(-5 * time.Minute),
	}})
	ev := BrokerEvent{Type: EventOrdersSynced, OrderKeys: []string{"Q-CZCE:12345"},
		SyncedAt: time.Now()}
	for i := 0; i < 5; i++ {
		eng.handleBrokerEvent(ev)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	o, ok := eng.findOrderLocked("ORD-000001")
	if !ok || o.Status != OrderWorking {
		t.Fatalf("scoped query ID did not preserve active order: %+v", o)
	}
}

func TestLiveRetiredRiskOrderTriggersPendingExitAction(t *testing.T) {
	for _, chase := range []bool{false, true} {
		t.Run("chase="+func() string {
			if chase {
				return "on"
			}
			return "off"
		}(), func(t *testing.T) {
			eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
				cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
				if chase {
					cfg.Risk.StopChaseMs = 50
					cfg.Risk.StopChaseMax = 2
				}
			})
			ts := liveTs(10, 0, 1)
			eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
				Price: 101, Qty: 1, StrategyID: "test",
			}})
			if err := eng.SetStopsForTag("ap", "strategy", 95, 0); err != nil {
				t.Fatal(err)
			}
			eng.handleTick(liveTestTick(94, 93, 94, 110, ts+1))
			if len(broker.requests()) != 1 {
				t.Fatalf("setup requests = %+v", broker.requests())
			}
			ev := BrokerEvent{Type: EventOrdersSynced, OrderKeys: nil, SyncedAt: time.Now().Add(2 * time.Minute)}
			for i := 0; i < 3; i++ {
				eng.handleBrokerEvent(ev)
			}
			if chase {
				eng.chasePendingExitsLocked(time.Now())
				if len(broker.requests()) != 2 {
					t.Fatalf("retired risk order did not retry with chase: %+v", broker.requests())
				}
				return
			}
			sym := eng.symbols["ap"]
			p := eng.pendingExitForSideTagLocked(sym, Sell, "strategy")
			if p == nil || !p.Failed {
				t.Fatalf("retired risk order should fail pending exit without chase: %+v", p)
			}
		})
	}
}

func TestLiveReservedStrategyNameUsesStrategyRiskScope(t *testing.T) {
	for _, name := range []string{"manual", "risk", ""} {
		t.Run("name="+name, func(t *testing.T) {
			eng, broker := newLiveTestEngine(t, &liveTestStrat{name: name}, func(cfg *LiveConfig) {
				cfg.DefaultTag, cfg.ExternalTag = "strategy", "manual"
				cfg.Risk.ManualStopCooldownMin = 5
				cfg.Risk.StrategyStopCooldownMin = 5
				cfg.Risk.StrategyMaxDailyStops = 1
				cfg.MaxLots = 1
			})
			ts := liveTs(10, 0, 1)
			eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
			sym := eng.symbols["ap"]
			// A working manual open order must not be canceled by a strategy stop.
			if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 90, 1, "manual"); err != nil {
				t.Fatal(err)
			}
			manualReq := broker.requests()[0]
			// Strategy opens one lot through its default tag.
			eng.applyOpenActionLocked(sym, liveAction{dir: 1, limit: true, px: 101, stop: 95})
			reqs := broker.requests()
			if len(reqs) != 2 {
				t.Fatalf("requests = %+v", reqs)
			}
			stratOpen := reqs[1]
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "strat-open", OrderID: stratOpen.ClientID, Symbol: stratOpen.Symbol,
				Side: Buy, Offset: OffsetOpen, Price: 101, Qty: 1, Time: time.Now(),
			}})
			// Stop the strategy lot.
			eng.handleTick(liveTestTick(94, 93, 94, 110, ts+1))
			reqs = broker.requests()
			if len(reqs) != 3 || !strings.Contains(reqs[2].Reason, "止损") || reqs[2].Qty != 1 {
				t.Fatalf("stop requests = %+v", reqs)
			}
			stopReq := reqs[2]
			eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
				ID: "strat-stop", OrderID: stopReq.ClientID, Symbol: stopReq.Symbol,
				Side: Sell, Offset: stopReq.Offset, Price: stopReq.Price, Qty: 1,
				Time: time.Now(), Reason: stopReq.Reason, StrategyID: stopReq.StrategyID,
			}})
			key := name + "|ap"
			if !eng.stopRisk.halted[key] || len(eng.stopRisk.manualCooldown) != 0 {
				t.Fatalf("reserved name %q risk state halted=%v manual=%v",
					name, eng.stopRisk.halted, eng.stopRisk.manualCooldown)
			}
			if ids := broker.cancelIDs(); len(ids) != 0 {
				t.Fatalf("strategy stop canceled manual order %s: %v", manualReq.ClientID, ids)
			}
			// Halted strategy cannot reopen, even when its name collides with a role.
			before := len(broker.requests())
			eng.applyOpenActionLocked(sym, liveAction{dir: 1, limit: true, px: 101, stop: 95})
			if len(broker.requests()) != before {
				t.Fatalf("halted reserved-name strategy reopened: %+v", broker.requests())
			}
			// Manual opening is governed by the manual cooldown bucket only.
			if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "manual-open"); err != nil {
				t.Fatalf("manual open blocked by strategy risk: %v", err)
			}
		})
	}
}
