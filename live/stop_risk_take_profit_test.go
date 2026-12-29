package live

import (
	"strings"
	"testing"
	"time"
)

// A losing fill whose reason is explicitly take-profit must not be reclassified
// as a stop-loss and start the manual stop cooldown.
func TestLosingTakeProfitFillDoesNotStartStopCooldown(t *testing.T) {
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Risk.ManualStopCooldownMin = 5
		cfg.Risk.StrategyStopCooldownMin = 5
		cfg.Risk.StrategyMaxDailyStops = 3
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(101, 100, 102, 100, ts))
	if err := eng.PlaceManualOrder("ap", Sell, OffsetOpen, 101, 1, "manual-short"); err != nil {
		t.Fatal(err)
	}
	openReq := broker.requests()[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-open", OrderID: openReq.ClientID, Symbol: "AP2701",
		Side: Sell, Offset: OffsetOpen, Price: 101, Qty: 1,
		Time: time.Unix(int64(ts), 0),
	}})
	// Simulate the abnormal short target collapsing to the entry price:
	// the target triggers a buy close above entry, realizing a loss.
	if err := eng.SetStopsForTag("ap", "", 105, 101); err != nil {
		t.Fatal(err)
	}
	eng.handleTick(liveTestTick(101, 100, 102, 110, ts+1))
	reqs := broker.requests()
	if len(reqs) != 2 || !strings.Contains(reqs[1].Reason, "止盈") || reqs[1].Side != Buy {
		t.Fatalf("expected take-profit close request, got %+v", reqs)
	}
	closeReq := reqs[1]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F-close", OrderID: closeReq.ClientID, Symbol: "AP2701",
		Side: Buy, Offset: OffsetClose, Price: 103, Qty: 1,
		Time: time.Unix(int64(ts)+1, 0), Reason: "止盈", StrategyID: "risk",
	}})

	eng.mu.Lock()
	manualUntil := eng.stopRisk.manualCooldown["ap"]
	strategyCooldowns := len(eng.stopRisk.strategyCooldown)
	strategyStops := len(eng.stopRisk.strategyStops)
	eng.mu.Unlock()
	if !manualUntil.IsZero() || strategyCooldowns != 0 || strategyStops != 0 {
		t.Fatalf("take-profit loss started stop cooldown: manual=%v strategyCooldowns=%d strategyStops=%d",
			manualUntil, strategyCooldowns, strategyStops)
	}
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "manual-reopen"); err != nil {
		t.Fatalf("manual reopen after take-profit loss: %v", err)
	}
}
