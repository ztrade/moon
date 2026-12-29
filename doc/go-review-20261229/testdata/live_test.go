package live

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func reviewEngine(t *testing.T, modify func(*LiveConfig)) (*LiveEngine, *liveFakeBroker) {
	t.Helper()
	e, b := newLiveTestEngine(t, &liveTestStrat{name: "test"}, modify)
	e.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	return e, b
}

func TestReviewProtectiveOpen(t *testing.T) {
	e, b := reviewEngine(t, func(c *LiveConfig) { c.Risk.ReduceOnly = true })
	_, err := e.PlaceProtectiveOrder("ap", Buy, OffsetOpen, 101, 1, "protection", 0)
	if err == nil || len(b.requests()) != 0 {
		t.Errorf("reduce-only protective request sent: %+v", b.requests())
	}
}

func TestReviewInvalidOrder(t *testing.T) {
	for _, test := range []struct {
		name   string
		offset Offset
		price  float64
	}{{"unknown offset", Offset(99), 101}, {"NaN price", OffsetOpen, math.NaN()}} {
		t.Run(test.name, func(t *testing.T) {
			e, b := reviewEngine(t, func(c *LiveConfig) {
				c.Risk.ReduceOnly = test.offset == Offset(99)
			})
			err := e.PlaceManualOrder("ap", Buy, test.offset, test.price, 1, "manual")
			if err == nil || len(b.requests()) != 0 {
				t.Fatalf("invalid request accepted: %+v", b.requests())
			}
		})
	}
}

func TestReviewFilledOpenLimit(t *testing.T) {
	e, b := reviewEngine(t, func(c *LiveConfig) { c.Risk.MaxPosition = 1 })
	if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "open"); err != nil {
		t.Fatal(err)
	}
	o := closeTestOrderStatus(b.requests()[0], OrderFilled, 1)
	e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &o})
	if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "again"); err == nil {
		t.Fatalf("two opens against 1-lot cap: %v", b.requests())
	}
}

func TestReviewMarginReservation(t *testing.T) {
	e, b := reviewEngine(t, func(c *LiveConfig) { c.InitEquity = 101; c.MarginCapPct = 10; c.MaxLots = 1 })
	sym := e.symbols["ap"]
	for range 2 {
		e.applyOpenActionLocked(sym, liveAction{dir: 1, limit: true, px: 100, stop: 90})
	}
	if n := len(b.requests()); n != 1 {
		t.Fatalf("available margin 10.1, each open requires 10, placed %d", n)
	}
}

func TestReviewReadOnlyCancels(t *testing.T) {
	e, b := reviewEngine(t, func(c *LiveConfig) { c.ReadOnly = true })
	o := Order{ID: "existing", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Status: OrderWorking}
	e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &o})
	e.TriggerRiskStop()
	if len(b.cancelIDs()) != 0 {
		t.Fatalf("read-only sent cancels %v", b.cancelIDs())
	}
}

func TestReviewRiskStoppedLateOpen(t *testing.T) {
	e, b := reviewEngine(t, nil)
	if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "open"); err != nil {
		t.Fatal(err)
	}
	req := b.requests()[0]
	e.TriggerRiskStop()
	if len(b.cancelIDs()) != 1 {
		t.Fatal("cancel should have been requested")
	}
	e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "late", OrderID: req.ClientID, Symbol: req.Symbol, Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101}})
	e.handleTick(liveTestTick(101, 100, 102, 120, liveTs(10, 0, 2)))
	e.chasePendingExitsLocked(time.Now())
	if len(b.requests()) < 2 {
		t.Fatalf("risk triggered=%t; long=%d; closing requests=0", e.Snapshot().Risk.Triggered, e.Snapshot().Positions[0].LongQty)
	}
}

func TestReviewFlattenActiveClose(t *testing.T) {
	e, b := reviewEngine(t, nil)
	publishCloseTestPosition(e, 1, 0)
	if err := e.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "close"); err != nil {
		t.Fatal(err)
	}
	e.FlattenAll()
	if len(b.requests()) != 1 {
		t.Fatalf("1 long, first close cancel unconfirmed, requests=%v", b.requests())
	}
}

func TestReviewTerminalOrderReopened(t *testing.T) {
	e, b := reviewEngine(t, nil)
	publishCloseTestPosition(e, 1, 0)
	if err := e.PlaceManualOrder("ap", Sell, OffsetClose, 105, 1, "close"); err != nil {
		t.Fatal(err)
	}
	req := b.requests()[0]
	old := closeTestOrderStatus(req, OrderWorking, 0)
	canceled := closeTestOrderStatus(req, OrderCanceled, 0)
	e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &canceled})
	e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &old})
	if err := e.PlaceManualOrder("ap", Sell, OffsetClose, 99, 1, "replacement"); err != nil {
		t.Fatalf("stale working status reserves already canceled lot: %v", err)
	}
}

func TestReviewOrderIDsAcrossExchanges(t *testing.T) {
	e, _ := reviewEngine(t, nil)
	first := Order{ID: "client-a", OrderSysID: "000001", Symbol: "AP2701", Exchange: "CZCE", Side: Buy, Offset: OffsetOpen, Qty: 1, Status: OrderWorking}
	second := Order{ID: "client-b", OrderSysID: "000001", Symbol: "rb2701", Exchange: "SHFE", Side: Sell, Offset: OffsetOpen, Qty: 2, Status: OrderWorking}
	for _, o := range []Order{first, second} {
		e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &o})
	}
	if rows := e.Snapshot().Orders; len(rows) != 2 {
		t.Fatalf("2 exchanges, 2 orders, retained %+v", rows)
	}
}

func TestReviewExpiredActiveOrder(t *testing.T) {
	e, _ := reviewEngine(t, nil)
	if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 95, 1, "resting"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxLiveOrders; i++ {
		order := Order{ID: fmt.Sprintf("closed-%d", i), Symbol: "AP2701", Qty: 1, Filled: 1, Status: OrderFilled}
		e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &order})
	}
	if err := e.CancelOrder("ORD-000001"); err != nil {
		t.Fatalf("active order disappeared: %v", err)
	}
}

func TestReviewScopedStopCooldown(t *testing.T) {
	e, b := reviewEngine(t, func(c *LiveConfig) {
		c.DefaultTag = "strategy"
		c.ExternalTag = "manual"
		c.Risk.StrategyMaxDailyStops = 1
	})
	e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "m", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101}})
	if err := e.SetStopsForTag("ap", "manual", 95, 0); err != nil {
		t.Fatal(err)
	}
	e.handleTick(liveTestTick(93, 92, 94, 111, liveTs(10, 0, 2)))
	rs := b.requests()
	if len(rs) != 1 {
		t.Fatalf("expected manual-tag stop, got %v", rs)
	}
	r := rs[0]
	e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "s", OrderID: r.ClientID, Symbol: r.Symbol, Side: Sell, Offset: r.Offset, Qty: 1, Price: 92}})
	if halted := e.Snapshot().Risk.Halted; len(halted) > 0 {
		t.Fatalf("manual stop halted strategy %v", halted)
	}
}

func TestReviewCloseAfterBrokerStreamEnded(t *testing.T) {
	e, b := newLiveTestEngine(t, &liveTestStrat{name: "test"}, nil)
	b.onStart = func() {
		b.events <- BrokerEvent{Type: EventAccount, Account: &Account{Equity: 100000}}
		b.events <- BrokerEvent{Type: EventPositions}
		close(b.events)
	}
	if err := e.Start(context.Background()); err == nil {
		e.Stop()
		t.Fatal("reported ready with the trading event channel already closed")
	}
}

func TestReviewBarCloseOnIdleQuote(t *testing.T) {
	var bars int
	strat := &liveTestStrat{name: "test", onBar: func(Context) { bars++ }}
	e, _ := newLiveTestEngine(t, strat, nil)
	ts := liveTs(10, 0, 1)
	for _, tick := range []Tick{liveTestTick(100, 99, 101, 100, ts), liveTestTick(101, 100, 102, 101, ts+1), liveTestTick(101, 100, 102, 101, ts+60)} {
		e.handleTick(tick)
	}
	if bars != 1 {
		t.Fatalf("completed minute had a trade; OnBar callbacks at next-minute quote=%d", bars)
	}
}

func TestReviewOlderTickRewindsQuote(t *testing.T) {
	e, _ := reviewEngine(t, nil)
	ts := liveTs(10, 3, 1)
	e.handleTick(liveTestTick(101, 100, 102, 120, ts))
	e.handleTick(liveTestTick(80, 79, 81, 110, ts-60))
	if q := e.Snapshot().Quotes[0]; q.Tick.Ts != ts {
		t.Fatalf("latest quote regressed to %v, price %v", q.Tick.Ts, q.Tick.Last)
	}
}

func TestReviewSavedPosition(t *testing.T) {
	var first Context
	e, _ := newLiveTestEngine(t, &liveTestStrat{name: "test", onTick: func(c Context) {
		if first == nil {
			first = c
		}
	}}, nil)
	e.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "f", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101}})
	if p := first.Position(); p.Lots != 0 {
		t.Fatalf("saved flat callback sees subsequent position %+v", p)
	}
}

func TestReviewLocalQueryPermutations(t *testing.T) {
	// Each query returns the position at completion. All three reports are then delivered
	// in every possible order, including queries that finish before the execution.
	for _, offset := range []Offset{OffsetOpen, OffsetClose} {
		for _, timing := range []string{"before", "during", "after"} {
			for _, order := range []string{"PSF", "PFS", "SPF", "SFP", "FSP", "FPS"} {
				t.Run(fmt.Sprintf("%s/%s/%s", offset, timing, order), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						e, b := reviewEngine(t, nil)
						initial, side := 0, Buy
						if offset == OffsetClose {
							initial, side = 1, Sell
						}
						position := func(n int) []BrokerPosition {
							return []BrokerPosition{{Symbol: "AP2701", LongQty: n, LongToday: n, LongAvg: 101}}
						}
						e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: position(initial)})
						if err := e.PlaceManualOrder("ap", side, offset, 101, 1, "manual"); err != nil {
							t.Fatal(err)
						}
						req := b.requests()[0]
						time.Sleep(time.Second)
						before := time.Now()
						time.Sleep(time.Second)
						start := time.Now()
						time.Sleep(time.Second)
						during := time.Now()
						time.Sleep(time.Second)
						end := time.Now()
						time.Sleep(time.Second)
						after := time.Now()
						execution := map[string]time.Time{"before": before, "during": during, "after": after}[timing]
						final := 1 - initial
						snapshotQty := final
						if timing == "after" {
							snapshotQty = initial
						}
						status := closeTestOrderStatus(req, OrderFilled, 1)
						fill := Fill{ID: "fill", OrderID: req.ClientID, Symbol: req.Symbol, Side: side, Offset: offset, Price: 101, Qty: 1, Time: execution}
						events := map[rune]BrokerEvent{
							'F': {Type: EventFill, Fill: &fill}, 'S': {Type: EventOrder, Order: &status},
							'P': {Type: EventPositions, SyncedAt: start, PositionResponseAt: end, Positions: position(snapshotQty)},
						}
						for _, letter := range order {
							e.handleBrokerEvent(events[letter])
						}
						snap := e.Snapshot()
						brokerQty, tagQty := 0, 0
						for _, p := range snap.Positions {
							brokerQty += p.LongQty
						}
						for _, p := range snap.PositionTags {
							tagQty += p.LongQty
						}
						if brokerQty != final || tagQty != final {
							t.Fatalf("broker view=%d, book=%d, want %d", brokerQty, tagQty, final)
						}
					})
				})
			}
		}
	}
}

func TestReviewSyntheticPartial(t *testing.T) {
	e, _ := reviewEngine(t, nil)
	e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "part", OrderID: "external-4", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101}})
	e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{ID: "external-4", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 4, Filled: 1, Price: 101, Status: OrderPartial}})
	o, _ := e.findOrderLocked("external-4")
	if o.Status != OrderPartial || e.pendingOpenQtyLocked(e.symbols["ap"]) != 3 {
		t.Fatalf("actual order 1/4 but row=%+v, reserved=%d", o, e.pendingOpenQtyLocked(e.symbols["ap"]))
	}
}

func TestReviewReconcileRealizedDates(t *testing.T) {
	e, _ := reviewEngine(t, nil)
	e.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{Symbol: "AP2701", LongQty: 2, LongToday: 1, LongYd: 1, LongAvg: 101}}})
	e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "remote-close", Symbol: "AP2701", Side: Sell, Offset: OffsetClose, Qty: 1, Price: 102}})
	sym := e.symbols["ap"]
	today, yd, _ := e.bookDateQtyLocked(sym, Sell, "", true)
	if today != sym.pos.LongToday || yd != sym.pos.LongYd {
		t.Fatalf("after one generic close, book today/yd=%d/%d, broker view=%d/%d", today, yd, sym.pos.LongToday, sym.pos.LongYd)
	}
}

func TestReviewReservedStrategyNameCancelsManual(t *testing.T) {
	cancel := false
	e, b := newLiveTestEngine(t, &liveTestStrat{name: "manual", onTick: func(c Context) {
		if cancel {
			c.CancelAll()
		}
	}}, func(c *LiveConfig) { c.DefaultTag = "strategy"; c.ExternalTag = "external" })
	ts := liveTs(10, 0, 1)
	e.handleTick(liveTestTick(101, 100, 102, 100, ts))
	if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 90, 1, "manual"); err != nil {
		t.Fatal(err)
	}
	cancel = true
	e.handleTick(liveTestTick(101, 100, 102, 110, ts+1))
	if ids := b.cancelIDs(); len(ids) > 0 {
		t.Fatalf("strategy CancelAll canceled GUI manual order: %v", ids)
	}
}

func TestReviewGenericCloseScope(t *testing.T) {
	var doExit bool
	e, b := newLiveTestEngine(t, &liveTestStrat{name: "test", onTick: func(c Context) {
		if doExit {
			_, _ = c.ExitAll()
			doExit = false
		}
	}}, func(c *LiveConfig) { c.DefaultTag = "strategy"; c.ExternalTag = "manual" })
	ts := liveTs(10, 0, 1)
	e.handleTick(liveTestTick(101, 100, 102, 100, ts))
	for _, f := range []Fill{
		{ID: "strategy-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 3, Price: 101, StrategyID: "test"},
		{ID: "manual-open", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Qty: 2, Price: 101},
	} {
		e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
	}
	if err := e.PlaceManualOrder("ap", Sell, OffsetClose, 110, 3, "manual"); err != nil {
		t.Fatal(err)
	}
	doExit = true
	e.handleTick(liveTestTick(101, 100, 102, 111, ts+1))
	if orders := b.requests(); len(orders) != 2 || orders[1].Qty != 2 {
		t.Fatalf("5 long, 3 reserved (2 manual + 1 strategy); expected strategy exit for remaining 2, got %v", orders)
	}
}

type reviewBlockingFeed struct {
	liveFakeFeed
	subscribing   chan struct{}
	resume        chan struct{}
	subscriptions []string
}

func (f *reviewBlockingFeed) Subscribe(symbols []string) error {
	if len(f.subscriptions) == 0 {
		close(f.subscribing)
		<-f.resume
	}
	f.subscriptions = append(f.subscriptions, symbols...)
	return nil
}
func TestReviewAddSymbolDuringStart(t *testing.T) {
	f := &reviewBlockingFeed{subscribing: make(chan struct{}), resume: make(chan struct{})}
	e, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(c *LiveConfig) { c.Feed = f; c.Broker = nil })
	done := make(chan error, 1)
	go func() { done <- e.Start(context.Background()) }()
	<-f.subscribing
	sp := liveTestSpec("SHFE")
	sp.Code = "rb"
	err := e.AddSymbols([]LiveSymbol{{Key: "rb", Symbol: "rb2701", Spec: sp}})
	close(f.resume)
	if startErr := <-done; startErr != nil {
		t.Fatal(startErr)
	}
	defer e.Stop()
	if err != nil {
		t.Fatal(err)
	}
	for _, symbol := range f.subscriptions {
		if symbol == "rb2701" {
			return
		}
	}
	t.Fatalf("engine registered rb2701, feed subscribed to %v", f.subscriptions)
}

func TestReviewStateStopsBeforeStartupClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := []byte(`{"version":3,"symbols":{"ap":{"lots":[{"id":1,"dir":1,"lots":1,"entry_px":101,"opened_day":20261215,"stop":88,"tag":"strategy"},{"id":2,"dir":1,"lots":1,"entry_px":111,"opened_day":20261215,"stop":97,"tag":"manual"}]}}}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	e, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(c *LiveConfig) { c.StatePath = path; c.DefaultTag = "strategy"; c.ExternalTag = "manual" })
	e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "startup-sell", Symbol: "AP2701", StrategyID: "test", Price: 105, Qty: 1, Side: Sell, Offset: OffsetClose}})
	e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: []BrokerPosition{{Symbol: "AP2701", LongQty: 1, LongToday: 1, LongAvg: 111}}})
	s := e.Snapshot()
	if len(s.Trades) != 1 || s.Trades[0].EntryPx != 101 || len(s.PositionTags) != 1 || s.PositionTags[0].Tag != "manual" {
		t.Fatalf("pre-baseline close permanently booked without its round; trades=%v tags=%v", s.Trades, s.PositionTags)
	}
}

func TestReviewRiskStateSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	cfg := func(c *LiveConfig) {
		c.DefaultTag = "strategy"
		c.ExternalTag = "manual"
		c.Risk.StrategyMaxDailyStops = 1
		c.StatePath = path
	}
	e, _ := reviewEngine(t, cfg)
	for _, f := range []Fill{
		{ID: "open", OrderID: "enter", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Price: 101, Qty: 1, StrategyID: "test"},
		{ID: "stop", OrderID: "exit", Symbol: "AP2701", Side: Sell, Offset: OffsetClose, Price: 95, Qty: 1, StrategyID: "test", Reason: "止损"},
	} {
		e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &f})
	}
	if !e.Snapshot().Risk.Halted["test|ap"] {
		t.Fatal("fixture should have halted")
	}
	restored, _ := reviewEngine(t, cfg)
	if !restored.Snapshot().Risk.Halted["test|ap"] {
		t.Fatal("restart during same trading day cleared daily halt")
	}
}

func TestReviewGapThroughStop(t *testing.T) {
	placed := false
	strat := &liveTestStrat{name: "test", onTick: func(c Context) {
		if !placed {
			placed = true
			if _, err := c.EnterLimit(1, 101, 95, 0); err != nil {
				t.Fatal(err)
			}
		}
	}}
	e, broker := newLiveTestEngine(t, strat, func(c *LiveConfig) { c.MaxLots = 1 })
	ts := liveTs(10, 0, 1)
	e.handleTick(liveTestTick(101, 100, 102, 100, ts))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("expected strategy open, got %v", reqs)
	}
	e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "gap", OrderID: reqs[0].ClientID, Symbol: reqs[0].Symbol, Side: Buy, Offset: OffsetOpen, Price: 90, Qty: 1}})
	e.handleTick(liveTestTick(89, 88, 90, 110, ts+1))
	if len(broker.requests()) == 1 && len(e.Snapshot().Positions) == 1 && e.Snapshot().Positions[0].StopPrice == 0 {
		t.Fatal("long filled at 90 through its stop 95, still long at 89 with stop cleared and no close order")
	}
}

type reviewFailingFeed struct {
	liveFakeFeed
	entered chan struct{}
	resume  chan struct{}
}

func (f *reviewFailingFeed) Start(context.Context, chan<- Tick) error {
	close(f.entered)
	<-f.resume
	return fmt.Errorf("feed failed to start")
}

func TestReviewConcurrentStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &reviewFailingFeed{entered: make(chan struct{}), resume: make(chan struct{})}
		e, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(c *LiveConfig) { c.Feed = f; c.Broker = nil })
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { first <- e.Start(context.Background()) }()
		<-f.entered
		go func() { second <- e.Start(context.Background()) }()
		synctest.Wait()
		close(f.resume)
		if err := <-first; err == nil {
			t.Fatal("first start should have failed")
		}
		if err := <-second; err == nil {
			t.Fatal("concurrent Start reported success for an engine whose feed failed to start")
		}
	})
}

func TestReviewDistinctFillsInQueryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, broker := reviewEngine(t, nil)
		e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
		if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "local"); err != nil {
			t.Fatal(err)
		}
		req := broker.requests()[0]
		working := closeTestOrderStatus(req, OrderWorking, 0)
		e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &working})
		time.Sleep(time.Second)
		query := time.Now()
		// The position query captured one separately executed external buy.
		// A local order traded after that capture, before the response arrived.
		time.Sleep(time.Second)
		localExecution := time.Now()
		time.Sleep(time.Second)
		e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: query, PositionAsOf: query, PositionResponseAt: time.Now(),
			Positions: []BrokerPosition{{Symbol: req.Symbol, LongQty: 1, LongToday: 1, LongAvg: 101}}})
		e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "local-buy", OrderID: req.ClientID, Side: Buy, Offset: OffsetOpen,
			Qty: 1, Price: 101, Symbol: req.Symbol, Time: localExecution}})
		if p := e.Snapshot().Positions; len(p) != 1 || p[0].LongQty != 2 {
			t.Fatalf("external buy included in snapshot, separate identical local buy after data capture; expected 2 until next reconciliation, got %v", p)
		}
	})
}

func TestReviewUnknownPositionSamplingTime(t *testing.T) {
	for _, actual := range []int{1, 2} {
		t.Run(fmt.Sprint(actual), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, b := reviewEngine(t, nil)
				e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
				if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "local"); err != nil {
					t.Fatal(err)
				}
				req := b.requests()[0]
				working := closeTestOrderStatus(req, OrderWorking, 0)
				e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &working})
				time.Sleep(time.Second)
				query := time.Now()
				time.Sleep(time.Second)
				execution := time.Now()
				time.Sleep(time.Second)
				position := func(n int) []BrokerPosition {
					return []BrokerPosition{{Symbol: req.Symbol, LongQty: n, LongToday: n, LongAvg: 101}}
				}
				e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: query, PositionResponseAt: time.Now(), Positions: position(1)})
				e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{ID: "local-buy", OrderID: req.ClientID, Symbol: req.Symbol, Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101, Time: execution}})
				p := e.Snapshot().Positions[0]
				if p.LongQty != 1 || p.UnconfirmedLong != 1 || e.totalPositionLocked(e.symbols["ap"]) != 2 {
					t.Fatalf("overlap should expose the range 1..2 and reserve 2, got %+v", p)
				}
				if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "another"); err == nil {
					t.Fatal("new open passed before reconciliation")
				}
				time.Sleep(time.Second)
				e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now(), Positions: position(actual)})
				p = e.Snapshot().Positions[0]
				if p.LongQty != actual || p.UnconfirmedLong != 0 {
					t.Fatalf("fresh snapshot should resolve exposure to %d, got %+v", actual, p)
				}
				if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "after reconciliation"); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestReviewOrderTrackingRetention(t *testing.T) {
	e, _ := reviewEngine(t, nil)
	for i := range maxLiveOrders + 100 {
		id := fmt.Sprintf("done-%d", i)
		intent := int64(i + 1)
		e.intentClients[intent] = []string{id}
		e.orderMeta[id] = &liveOrderMeta{intentID: intent}
		e.recordOrderWorkingLocked(id)
		e.handleOrderLocked(Order{ID: id, Symbol: "AP2701", Qty: 1, Status: OrderCanceled})
	}
	if len(e.orders) != maxLiveOrders || len(e.orderMeta) != maxLiveOrders ||
		len(e.orderWorking) != maxLiveOrders || len(e.intentClients) != maxLiveOrders {
		t.Fatalf("retention: rows=%d meta=%d working=%d intents=%d", len(e.orders), len(e.orderMeta), len(e.orderWorking), len(e.intentClients))
	}
	fill := Fill{ID: "day1", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen, Price: 101, Qty: 1, Time: time.Unix(int64(liveTs(10, 0, 1)), 0)}
	e.applyBrokerFillLocked(fill)
	e.rollDayLocked(20261216)
	e.applyBrokerFillLocked(fill)
	e.rollDayLocked(20261217)
	e.applyBrokerFillLocked(fill)
	if e.appliedFills[fill.ID] || e.previousFills[fill.ID] || e.symbols["ap"].pos.LongQty != 1 {
		t.Fatal("old fill must leave dedup storage without reopening the position on replay")
	}
}

type reviewBlockingHistory struct {
	started chan struct{}
	resume  chan struct{}
	keys    []string
}

func (h *reviewBlockingHistory) Bars(_ context.Context, s LiveSymbol, _ int64, _ int) ([]Bar, error) {
	if len(h.keys) == 0 {
		close(h.started)
		<-h.resume
	}
	h.keys = append(h.keys, s.Key)
	return nil, nil
}

func TestReviewAddSymbolDuringHistoryWarmup(t *testing.T) {
	h := &reviewBlockingHistory{started: make(chan struct{}), resume: make(chan struct{})}
	symbol := func(key string) LiveSymbol {
		spec := liveTestSpec("SHFE")
		spec.Code = key
		return LiveSymbol{Key: key, Symbol: key + "2701", Spec: spec}
	}
	e, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(c *LiveConfig) {
		c.History, c.Broker = h, nil
		c.Symbols = append(c.Symbols, symbol("rb"))
	})
	// Ensure that an in-place sort can change the unread element of the original slice.
	e.codes = slices.Grow(e.codes, 1)
	done := make(chan error, 1)
	go func() { done <- e.Start(context.Background()) }()
	<-h.started
	err := e.AddSymbols([]LiveSymbol{symbol("au")})
	close(h.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	defer e.Stop()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.keys, []string{"ap", "rb"}) {
		t.Fatalf("warmup visited %v after concurrent registration", h.keys)
	}
}

func TestReviewStopWhileWorkingCloseReservesPosition(t *testing.T) {
	e, b := reviewEngine(t, nil)
	publishCloseTestPosition(e, 1, 0)
	if err := e.SetStops("ap", 95, 0); err != nil {
		t.Fatal(err)
	}
	if err := e.PlaceManualOrder("ap", Sell, OffsetClose, 110, 1, "limit"); err != nil {
		t.Fatal(err)
	}
	ts := liveTs(10, 0, 1)
	e.handleTick(liveTestTick(94, 93, 95, 110, ts+1))
	if len(b.requests()) != 1 {
		t.Fatal("stop duplicated the working close")
	}
	canceled := closeTestOrderStatus(b.requests()[0], OrderCanceled, 0)
	e.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &canceled})
	e.handleTick(liveTestTick(101, 100, 102, 120, ts+2))
	e.chasePendingExitsLocked(time.Now())
	if orders := b.requests(); len(orders) != 2 || orders[1].Reason != "止损" || orders[1].Qty != 1 {
		t.Fatalf("latched stop should close the released position once, got %+v", orders)
	}
}

func TestReviewFillArrivesBeforeOverlappingSnapshot(t *testing.T) {
	for _, known := range []bool{false, true} {
		t.Run(fmt.Sprintf("known_sampling_time_%t", known), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, b := reviewEngine(t, nil)
				e.handleBrokerEvent(BrokerEvent{Type: EventPositions, SyncedAt: time.Now()})
				if err := e.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "local"); err != nil {
					t.Fatal(err)
				}
				req := b.requests()[0]
				time.Sleep(time.Second)
				query := time.Now()
				time.Sleep(time.Second)
				fill := Fill{ID: "local", OrderID: req.ClientID, Symbol: req.Symbol, Side: Buy, Offset: OffsetOpen, Qty: 1, Price: 101, Time: time.Now()}
				e.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &fill})
				time.Sleep(time.Second)
				ev := BrokerEvent{Type: EventPositions, SyncedAt: query, PositionResponseAt: time.Now(),
					Positions: []BrokerPosition{{Symbol: req.Symbol, LongQty: 1, LongToday: 1, LongAvg: 101}}}
				if known {
					ev.PositionAsOf = query
				}
				e.handleBrokerEvent(ev)
				p := e.Snapshot().Positions[0]
				if known && (p.LongQty != 2 || p.UnconfirmedLong != 0) {
					t.Fatalf("known cut-off should give two confirmed lots, got %+v", p)
				}
				if !known && (p.LongQty != 1 || p.UnconfirmedLong != 1) {
					t.Fatalf("unknown cut-off should reserve up to two lots, got %+v", p)
				}
			})
		})
	}
}
