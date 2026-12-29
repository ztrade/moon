package live

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type liveFakeFeed struct {
	mu      sync.Mutex
	closed  bool
	out     chan<- Tick
	started bool
}

func (f *liveFakeFeed) Name() string { return "fake-feed" }
func (f *liveFakeFeed) Start(ctx context.Context, out chan<- Tick) error {
	f.mu.Lock()
	f.out = out
	f.started = true
	f.mu.Unlock()
	return nil
}
func (f *liveFakeFeed) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

type liveFakeBroker struct {
	mu       sync.Mutex
	reqs     []OrderRequest
	cancels  []string
	events   chan BrokerEvent
	closed   bool
	onStart  func()
	placeErr func(OrderRequest) error
}

func newLiveFakeBroker() *liveFakeBroker {
	return &liveFakeBroker{events: make(chan BrokerEvent, 128)}
}
func (b *liveFakeBroker) Name() string { return "fake-broker" }
func (b *liveFakeBroker) Start(ctx context.Context) error {
	b.mu.Lock()
	fn := b.onStart
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
	return nil
}
func (b *liveFakeBroker) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}
func (b *liveFakeBroker) PlaceOrder(req OrderRequest) error {
	if b.placeErr != nil {
		if err := b.placeErr(req); err != nil {
			return err
		}
	}
	b.mu.Lock()
	b.reqs = append(b.reqs, req)
	b.mu.Unlock()
	return nil
}
func (b *liveFakeBroker) CancelOrder(id string) error {
	b.mu.Lock()
	b.cancels = append(b.cancels, id)
	b.mu.Unlock()
	return nil
}
func (b *liveFakeBroker) Events() <-chan BrokerEvent { return b.events }
func (b *liveFakeBroker) requests() []OrderRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]OrderRequest, len(b.reqs))
	copy(out, b.reqs)
	return out
}
func (b *liveFakeBroker) cancelIDs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.cancels))
	copy(out, b.cancels)
	return out
}

type liveTestStrat struct {
	name   string
	onTick func(c Context)
	onBar  func(c Context)
}

func (s *liveTestStrat) Name() string          { return s.name }
func (s *liveTestStrat) ParamSpec() []ParamDef { return nil }
func (s *liveTestStrat) Init(p Params) error   { return nil }
func (s *liveTestStrat) OnTick(c Context) {
	if s.onTick != nil {
		s.onTick(c)
	}
}
func (s *liveTestStrat) OnBar(c Context) {
	if s.onBar != nil {
		s.onBar(c)
	}
}

type liveStatefulStrat struct {
	name    string
	counter int
	loaded  bool
	saveErr error
}

type liveStatefulState struct {
	Counter int `json:"counter"`
}

func (s *liveStatefulStrat) Name() string          { return s.name }
func (s *liveStatefulStrat) ParamSpec() []ParamDef { return nil }
func (s *liveStatefulStrat) Init(p Params) error   { return nil }
func (s *liveStatefulStrat) OnTick(c Context)      { s.counter++ }
func (s *liveStatefulStrat) OnBar(c Context)       { s.counter += 10 }
func (s *liveStatefulStrat) SaveState() ([]byte, error) {
	if s.saveErr != nil {
		return nil, s.saveErr
	}
	return json.Marshal(liveStatefulState{Counter: s.counter})
}
func (s *liveStatefulStrat) LoadState(data []byte) error {
	var st liveStatefulState
	if err := json.Unmarshal(data, &st); err != nil {
		return err
	}
	s.counter = st.Counter
	s.loaded = true
	return nil
}

func liveTestSpec(exchange string) Spec {
	return Spec{
		Code: "ap", Exchange: exchange, Mult: 10, MarginRate: 10,
		FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 0, DayEnd: 1500,
	}
}

func liveTs(hour, min, sec int) float64 {
	return float64(time.Date(2026, 12, 15, hour, min, sec, 0, cst).Unix())
}

func liveTestTick(last float64, bid, ask float64, vol float64, ts float64) Tick {
	return Tick{
		Symbol: "AP2701", Ts: ts, Last: last, Volume: vol, TradingDay: "20261215",
		Bids: [5]Level{{Px: bid, Vol: 10}}, Asks: [5]Level{{Px: ask, Vol: 10}},
	}
}

func newLiveTestEngine(t *testing.T, strat Strategy, modify func(*LiveConfig)) (*LiveEngine, *liveFakeBroker) {
	t.Helper()
	broker := newLiveFakeBroker()
	cfg := LiveConfig{
		Symbols: []LiveSymbol{{
			Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1,
			Spec: liveTestSpec("CZCE"),
		}},
		Feed:         &liveFakeFeed{},
		Broker:       broker,
		BarSeconds:   60,
		InitEquity:   100000,
		RiskMoney:    1000,
		MaxLots:      2,
		MarginCapPct: 40,
		FlatBefore:   0,
		TargetFrac:   1,
		Risk: LiveRisk{
			StopSlipTicks: 1,
		},
	}
	if modify != nil {
		modify(&cfg)
	}
	eng, err := NewLive(strat, cfg)
	if err != nil {
		t.Fatalf("NewLive: %v", err)
	}
	eng.mu.Lock()
	eng.ready = true
	eng.mu.Unlock()
	return eng, broker
}

func TestLiveOrderFlowAndStop(t *testing.T) {
	var placed bool
	var gotID int64
	var gotErr error
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if c.Position().IsZero() && !placed {
				placed = true
				gotID, gotErr = c.Enter(1, 95, 0)
			}
		},
	}
	eng, broker := newLiveTestEngine(t, strat, nil)
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(100, 99, 101, 100, ts))
	if gotErr != nil || gotID == 0 {
		t.Fatalf("Enter: id=%d err=%v", gotID, gotErr)
	}
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %+v", reqs)
	}
	open := reqs[0]
	if open.Symbol != "AP2701" || open.Side != Buy || open.Offset != OffsetOpen || open.Qty != 2 || open.Price != 101 {
		t.Fatalf("open request = %+v", open)
	}

	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: open.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 2, Time: time.Unix(int64(ts), 0),
	}})
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Dir != Long || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("net positions = %+v", snap.NetPositions)
	}
	if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 2 {
		t.Fatalf("positions = %+v", snap.Positions)
	}

	// 触发止损：价格跌到 94 < 95
	eng.handleTick(liveTestTick(94, 93, 94, 110, ts+0.5))
	reqs = broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("after stop requests = %+v", reqs)
	}
	closeReq := reqs[1]
	if closeReq.Side != Sell || closeReq.Offset != OffsetClose || closeReq.Qty != 2 || closeReq.Price != 92 ||
		!strings.Contains(closeReq.Reason, "止损") {
		t.Fatalf("stop request = %+v", closeReq)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: 92, Qty: 2, Time: time.Unix(int64(ts), 0),
	}})
	snap = eng.Snapshot()
	if len(snap.NetPositions) != 0 {
		t.Fatalf("net positions after close = %+v", snap.NetPositions)
	}
	if len(snap.Trades) != 1 {
		t.Fatalf("trades = %+v", snap.Trades)
	}
	tr := snap.Trades[0]
	if tr.Reason != ExitStop || tr.Dir != Long || tr.EntryPx != 101 || tr.ExitPx != 92 || tr.Lots != 2 {
		t.Fatalf("trade = %+v", tr)
	}
	if tr.R != -1.5 {
		t.Fatalf("R = %v, want -1.5", tr.R)
	}
	// 手续费 1 元/手：开 2 + 平 2 = 4
	if tr.Fees != 4 {
		t.Fatalf("fees = %v, want 4", tr.Fees)
	}
}

func TestLiveBarAggregationAndHistory(t *testing.T) {
	var bars []Bar
	var onTickHistoryLens []int
	var barHistoryLens []int
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			onTickHistoryLens = append(onTickHistoryLens, len(c.History(10)))
		},
		onBar: func(c Context) {
			if c.Tick() != nil {
				t.Fatalf("OnBar Tick() 应为 nil")
			}
			h := c.History(10)
			barHistoryLens = append(barHistoryLens, len(h))
			if len(h) > 0 {
				bars = append(bars, h[len(h)-1])
			}
		},
	}
	eng, _ := newLiveTestEngine(t, strat, nil)
	ticks := []Tick{
		liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)),
		liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)),
		liveTestTick(99, 98, 100, 120, liveTs(10, 0, 3)),
		liveTestTick(102, 101, 103, 130, liveTs(10, 1, 1)),
	}
	for _, tk := range ticks {
		eng.handleTick(tk)
	}
	if len(bars) != 1 {
		t.Fatalf("bars = %+v (hists=%v)", bars, barHistoryLens)
	}
	b := bars[0]
	if b.Start != int64(liveTs(10, 0, 0)) || b.Open != 101 || b.High != 101 || b.Low != 99 || b.Close != 99 || b.Volume != 20 {
		t.Fatalf("bar = %+v", b)
	}
	if len(onTickHistoryLens) != 4 {
		t.Fatalf("onTick calls = %v", onTickHistoryLens)
	}
	// 第一根 bar 收盘前（前 3 个 tick）History 为空；第 4 个 tick 之前 OnBar 先看到刚收盘的 bar，
	// 随后的 OnTick 也能看到这根已收盘 bar，但不含正在形成的 10:01。
	if onTickHistoryLens[0] != 0 || onTickHistoryLens[1] != 0 || onTickHistoryLens[2] != 0 || onTickHistoryLens[3] != 1 {
		t.Fatalf("onTick History lengths = %v", onTickHistoryLens)
	}
	if len(barHistoryLens) != 1 || barHistoryLens[0] != 1 {
		t.Fatalf("onBar History lengths = %v", barHistoryLens)
	}
	want := AggregateTicks(ticks[:3], 60)
	if len(want) != 1 || want[0].Start != b.Start {
		t.Fatalf("backtest aggregate = %+v", want)
	}
	// 在 10:01 收盘前，live 只存已收盘 bar；AggregateTicks 的当前 bar 还会包含 10:01。
	snap := eng.Snapshot()
	if len(snap.Bars["ap"]) != 1 || snap.Bars["ap"][0].Start != b.Start {
		t.Fatalf("snapshot bars = %+v", snap.Bars["ap"])
	}
}

func TestLiveShfeCloseSplitsTodayYesterday(t *testing.T) {
	spec := liveTestSpec("SHFE")
	spec.Code = "rb"
	strat := &liveTestStrat{name: "test"}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Symbols = []LiveSymbol{{Key: "rb", Symbol: "RB2605", Exchange: "SHFE", TickSize: 1, Spec: spec}}
		cfg.MaxLots = 0
	})
	eng.handleTick(Tick{Symbol: "RB2605", Ts: liveTs(10, 0, 1), Last: 100, Volume: 100, TradingDay: "20261215",
		Bids: [5]Level{{Px: 99, Vol: 10}}, Asks: [5]Level{{Px: 101, Vol: 10}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "RB2605", LongQty: 3, LongToday: 2, LongYd: 1, LongAvg: 100, Multiplier: 10,
	}}})
	if err := eng.SetStops("rb", 95, 0); err != nil {
		t.Fatal(err)
	}
	eng.handleTick(Tick{Symbol: "RB2605", Ts: liveTs(10, 0, 2), Last: 94, Volume: 110, TradingDay: "20261215",
		Bids: [5]Level{{Px: 93, Vol: 10}}, Asks: [5]Level{{Px: 94, Vol: 10}}})
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("split requests = %+v", reqs)
	}
	if reqs[0].Offset != OffsetCloseToday || reqs[0].Qty != 2 || reqs[1].Offset != OffsetCloseYesterday || reqs[1].Qty != 1 {
		t.Fatalf("split = %+v / %+v", reqs[0], reqs[1])
	}
	if reqs[0].Price != 92 || reqs[1].Price != 92 {
		t.Fatalf("prices = %+v / %+v", reqs[0], reqs[1])
	}
}

func TestLiveReadOnlyAndRiskRejectOpen(t *testing.T) {
	var errs []error
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			_, err := c.Enter(1, 95, 0)
			errs = append(errs, err)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.ReadOnly = true
	})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	if len(broker.requests()) != 0 {
		t.Fatalf("read-only must not place orders: %+v", broker.requests())
	}
	if len(errs) != 1 || errs[0] != nil {
		t.Fatalf("Context.Enter errors = %v", errs)
	}
	if snap := eng.Snapshot(); len(snap.Orders) != 0 {
		t.Fatalf("orders = %+v", snap.Orders)
	}

	errs = nil
	strat2 := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			_, err := c.Enter(1, 95, 0)
			errs = append(errs, err)
		},
	}
	eng2, broker2 := newLiveTestEngine(t, strat2, func(cfg *LiveConfig) {
		cfg.Risk.MaxOrderQty = 1
	})
	eng2.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	if len(broker2.requests()) != 0 {
		t.Fatalf("max order qty must reject: %+v", broker2.requests())
	}
	logs := eng2.Snapshot().Logs
	found := false
	for _, l := range logs {
		if strings.Contains(l.Message, "超过单笔上限") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected max order log, got %+v", logs)
	}
}

func TestLiveReconcilePositionAndLimits(t *testing.T) {
	var seen Position
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			seen = c.Position()
		},
	}
	eng, _ := newLiveTestEngine(t, strat, nil)
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	eng.handleTick(liveTestTick(101, 100, 102, 100, liveTs(10, 0, 1)))
	if seen.Dir != Long || seen.Lots != 2 {
		t.Fatalf("Position seen by strategy = %+v", seen)
	}
	if err := eng.PlaceManualOrder("ap", Sell, OffsetClose, 101, 3, "减仓"); err == nil {
		t.Fatal("close qty above position should be rejected")
	}
	if err := eng.SetStops("ap", 95, 105); err != nil {
		t.Fatal(err)
	}
	eng.handleTick(liveTestTick(106, 105, 107, 110, liveTs(10, 0, 2)))
	snap := eng.Snapshot()
	if len(snap.Positions) != 1 || snap.Positions[0].StopPrice != 95 || snap.Positions[0].TakePrice != 105 {
		t.Fatalf("position levels = %+v", snap.Positions)
	}
}

func TestLiveCancelOrder(t *testing.T) {
	phase := 0
	var id int64
	var err error
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			switch phase {
			case 0:
				id, err = c.EnterLimit(1, 99, 95, 0)
				phase = 1
			case 1:
				err = c.Cancel(id)
				phase = 2
			}
		},
	}
	eng, broker := newLiveTestEngine(t, strat, nil)
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	if err != nil {
		t.Fatalf("EnterLimit err=%v id=%d", err, id)
	}
	if reqs := broker.requests(); len(reqs) != 1 || reqs[0].Price != 99 || reqs[0].Offset != OffsetOpen {
		t.Fatalf("limit req = %+v", reqs)
	}
	eng.handleTick(liveTestTick(100, 99, 101, 110, liveTs(10, 0, 2)))
	if err != nil {
		t.Fatalf("Cancel err=%v", err)
	}
	cancels := broker.cancelIDs()
	if len(cancels) != 1 || cancels[0] == "" {
		t.Fatalf("cancels = %+v", cancels)
	}
	if err := eng.CancelOrder(cancels[0]); err != nil {
		t.Fatalf("engine CancelOrder: %v", err)
	}
	// 已取消的委托再次撤单是幂等的
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: broker.requests()[0].ClientID, Symbol: "AP2701", Side: Buy,
		Offset: OffsetOpen, Price: 99, Qty: 2, Status: OrderCanceled, Time: time.Now(),
	}})
	if err := eng.CancelOrder(broker.requests()[0].ClientID); err != nil {
		t.Fatalf("cancel already-canceled order: %v", err)
	}
}

func TestLiveStartAndStopWithEvents(t *testing.T) {
	feed := &liveFakeFeed{}
	broker := newLiveFakeBroker()
	broker.onStart = func() {
		broker.events <- BrokerEvent{Type: EventPositions, Positions: nil}
		broker.events <- BrokerEvent{Type: EventAccount, Account: &Account{
			InitialBalance: 100000, Balance: 100000, Equity: 100000,
			Available: 100000, DayStartEquity: 100000,
		}}
	}
	strat := &liveTestStrat{name: "test"}
	eng, err := NewLive(strat, LiveConfig{
		Symbols: []LiveSymbol{{Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1, Spec: liveTestSpec("CZCE")}},
		Feed:    feed, Broker: broker,
		BarSeconds: 60, InitEquity: 100000, RiskMoney: 1000, MaxLots: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	feed.mu.Lock()
	out := feed.out
	feed.mu.Unlock()
	if out == nil {
		t.Fatal("feed not started")
	}
	out <- liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1))
	deadline := time.Now().Add(2 * time.Second)
	for {
		if eng.Snapshot().TickCount == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tick not processed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	eng.Stop()
	if eng.Snapshot().Connected {
		// Stop 后不再保证 Connected 字段，但至少不应 panic
	}
	if !feed.closed || !broker.closed {
		t.Fatalf("resources not closed: feed=%v broker=%v", feed.closed, broker.closed)
	}
}

func TestLiveSignalAndPartialTarget(t *testing.T) {
	var placed bool
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			c.Signal("price %.2f", c.Tick().Last)
			if !placed && c.Position().IsZero() {
				placed = true
				_, _ = c.Enter(1, 95, 105)
			}
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.MaxLots = 2
		cfg.TargetFrac = 0.5
	})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	if snap := eng.Snapshot(); len(snap.Signals) == 0 || !strings.Contains(snap.Signals[0].Message, "100.00") {
		t.Fatalf("signals = %+v", snap.Signals)
	}
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Qty != 2 {
		t.Fatalf("open reqs = %+v", reqs)
	}
	open := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: open.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 2, Time: time.Unix(int64(liveTs(10, 0, 1)), 0),
	}})
	// 达到止盈 105：半仓止盈只平 1 手，且 target 清掉不会重复触发。
	eng.handleTick(liveTestTick(106, 105, 107, 110, liveTs(10, 0, 2)))
	eng.handleTick(liveTestTick(107, 106, 108, 120, liveTs(10, 0, 3)))
	reqs = broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("target reqs = %+v", reqs)
	}
	if reqs[1].Side != Sell || reqs[1].Qty != 1 || !strings.Contains(reqs[1].Reason, "止盈") {
		t.Fatalf("target req = %+v", reqs[1])
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: reqs[1].ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: reqs[1].Price, Qty: 1, Time: time.Unix(int64(liveTs(10, 0, 3)), 0),
	}})
	snap := eng.Snapshot()
	if len(snap.Trades) != 1 || snap.Trades[0].Reason != ExitTarget || snap.Trades[0].Lots != 1 {
		t.Fatalf("target trades = %+v", snap.Trades)
	}
	// 剩余 1 手仍在（FIFO 平掉 1 手）
	if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 1 {
		t.Fatalf("remaining position = %+v", snap.Positions)
	}
}

func TestLiveDailyLossRiskFlattens(t *testing.T) {
	strat := &liveTestStrat{name: "test"}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Risk.MaxDailyLossPct = 0.02
	})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventAccount, Account: &Account{
		InitialBalance: 100000, Balance: 97000, Equity: 97000, Available: 70000,
		DayStartEquity: 100000, DayPnL: -3000,
	}})
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Side != Sell || !reqs[0].Offset.IsClose() || reqs[0].Qty != 2 ||
		!strings.Contains(reqs[0].Reason, "风控") {
		t.Fatalf("risk flatten reqs = %+v", reqs)
	}
	snap := eng.Snapshot()
	if !snap.Risk.Triggered || snap.Risk.StrategyEnabled {
		t.Fatalf("risk state = %+v", snap.Risk)
	}
}

func TestLiveFlatWindowBlocksAndForces(t *testing.T) {
	strat := &liveTestStrat{name: "test"}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.FlatBefore = 30
	})
	ts := liveTs(14, 40, 0)
	eng.handleTick(liveTestTick(100, 99, 101, 100, ts))
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 101, 1, "test"); err == nil ||
		!strings.Contains(err.Error(), "强平窗口") {
		t.Fatalf("open in flat window err = %v", err)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	eng.handleTick(liveTestTick(100, 99, 101, 110, ts+1))
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Side != Sell || reqs[0].Qty != 2 || !strings.Contains(reqs[0].Reason, "强平") {
		t.Fatalf("flat reqs = %+v", reqs)
	}
}

func TestLiveStopCooldownBlocksReopen(t *testing.T) {
	attempts := 0
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if attempts >= 2 || !c.Position().IsZero() {
				return
			}
			attempts++
			_, _ = c.Enter(1, c.Tick().Last-5, 0)
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Risk.ManualStopCooldownMin = 5
		cfg.Risk.StrategyStopCooldownMin = 5
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(100, 99, 101, 100, ts))
	open := broker.requests()[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: open.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 2, Time: time.Now(),
	}})
	eng.handleTick(liveTestTick(94, 93, 94, 110, ts+1))
	closeReq := broker.requests()[1]
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: closeReq.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: 92, Qty: 2, Time: time.Now(), Reason: "止损", StrategyID: "risk",
	}})
	eng.handleTick(liveTestTick(93, 92, 94, 120, ts+2))
	if attempts != 2 {
		t.Fatalf("strategy attempts = %d", attempts)
	}
	if len(broker.requests()) != 2 {
		t.Fatalf("reopen should be blocked by cooldown: %+v", broker.requests())
	}
	found := false
	for _, l := range eng.Snapshot().Logs {
		if strings.Contains(l.Message, "止损冷却中") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected cooldown log, got %+v", eng.Snapshot().Logs)
	}
}

func TestLiveChasePendingExit(t *testing.T) {
	strat := &liveTestStrat{name: "test"}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Risk.StopChaseMs = 100
		cfg.Risk.StopChaseMax = 3
		cfg.Risk.StopSlipTicks = 1
	})
	ts := liveTs(10, 0, 1)
	eng.handleTick(liveTestTick(100, 99, 101, 100, ts))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	if err := eng.SetStops("ap", 95, 0); err != nil {
		t.Fatal(err)
	}
	eng.handleTick(liveTestTick(94, 93, 94, 110, ts+1))
	first := broker.requests()[0]
	// 报单进入活动状态
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: first.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: first.Price, Qty: first.Qty, Status: OrderWorking,
		Time: time.Now(), Reason: first.Reason, StrategyID: "risk",
	}})
	// 价格继续下跌；让追价定时器到期
	eng.handleTick(liveTestTick(92, 91, 92, 120, ts+2))
	eng.mu.Lock()
	p := eng.pendingExitForSideLocked(eng.symbols["ap"], Sell)
	if p == nil {
		eng.mu.Unlock()
		t.Fatal("pending exit missing")
	}
	p.NextChaseAt = time.Now().Add(-time.Second)
	eng.chasePendingExitsLocked(time.Now())
	eng.mu.Unlock()
	if got := broker.cancelIDs(); len(got) != 1 || got[0] != first.ClientID {
		t.Fatalf("chase cancel = %+v", got)
	}
	// 撤单确认后下一轮重新按新价报单
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: first.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: first.Price, Qty: first.Qty, Status: OrderCanceled,
		Time: time.Now(), Reason: first.Reason, StrategyID: "risk",
	}})
	eng.mu.Lock()
	p.NextChaseAt = time.Now().Add(-time.Second)
	eng.chasePendingExitsLocked(time.Now())
	eng.mu.Unlock()
	reqs := broker.requests()
	if len(reqs) != 2 || reqs[1].Price >= first.Price || reqs[1].Side != Sell {
		t.Fatalf("chase replacement = %+v (first=%+v)", reqs, first)
	}
}

type liveFakeHistory struct {
	bars   []Bar
	got    LiveSymbol
	period int64
	limit  int
}

func (h *liveFakeHistory) Bars(ctx context.Context, sym LiveSymbol, period int64, limit int) ([]Bar, error) {
	h.got = sym
	h.period = period
	h.limit = limit
	return h.bars, nil
}

func TestLiveHistoryPreload(t *testing.T) {
	strat := &liveTestStrat{name: "test"}
	hist := &liveFakeHistory{bars: []Bar{
		{Start: int64(liveTs(9, 30, 0)), Open: 100, High: 102, Low: 99, Close: 101, Volume: 10},
	}}
	eng, _ := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.History = hist
		cfg.HistoryLimit = 123
	})
	eng.loadHistory(context.Background())
	if hist.got.Symbol != "AP2701" || hist.got.Key != "ap" || hist.period != 60 || hist.limit != 123 {
		t.Fatalf("history request = %+v period=%d limit=%d", hist.got, hist.period, hist.limit)
	}
	snap := eng.Snapshot()
	bars := snap.Bars["ap"]
	if len(bars) != 1 || bars[0].Close != 101 || bars[0].TradingDay == 0 {
		t.Fatalf("preloaded bars = %+v", bars)
	}
	if h := eng.History("ap", 1); len(h) != 1 || h[0].Close != 101 {
		t.Fatalf("engine History = %+v", h)
	}
}

type liveSyncBroker struct {
	*liveFakeBroker
	syncCh chan struct{}
}

func newLiveSyncBroker() *liveSyncBroker {
	return &liveSyncBroker{liveFakeBroker: newLiveFakeBroker(), syncCh: make(chan struct{})}
}
func (b *liveSyncBroker) Synced() <-chan struct{} { return b.syncCh }

func TestLiveWaitsForInitialSyncBeforeTrading(t *testing.T) {
	feed := &liveFakeFeed{}
	broker := newLiveSyncBroker()
	var attempted bool
	var errs []error
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if attempted {
				return
			}
			attempted = true
			_, err := c.Enter(1, c.Tick().Last-5, 0)
			errs = append(errs, err)
		},
	}
	eng, err := NewLive(strat, LiveConfig{
		Symbols: []LiveSymbol{{Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1, Spec: liveTestSpec("CZCE")}},
		Feed:    feed, Broker: broker, BarSeconds: 60, InitEquity: 100000,
		RiskMoney: 1000, MaxLots: 2, MarginCapPct: 40, TargetFrac: 1,
		SyncTimeout: 2 * time.Second,
		Risk:        LiveRisk{MaxPosition: 2, StopSlipTicks: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- eng.Start(context.Background()) }()

	time.Sleep(30 * time.Millisecond)
	feed.mu.Lock()
	startedBeforeSync := feed.started
	feed.mu.Unlock()
	if startedBeforeSync {
		t.Fatal("feed started before initial position/account sync")
	}
	// 柜台初始回报先到（资金/持仓），随后 sync 通知完成。
	broker.events <- BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}}
	broker.events <- BrokerEvent{Type: EventAccount, Account: &Account{
		InitialBalance: 100000, Balance: 100000, Equity: 100000, Available: 70000,
		DayStartEquity: 100000, DayPnL: 0,
	}}
	close(broker.syncCh)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not finish after sync")
	}
	snap := eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 2 {
		t.Fatalf("initial positions not applied before start: %+v", snap.NetPositions)
	}
	if snap.Account.Equity != 100000 {
		t.Fatalf("initial account not applied: %+v", snap.Account)
	}
	feed.mu.Lock()
	out := feed.out
	feed.mu.Unlock()
	out <- liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1))
	deadline := time.Now().Add(2 * time.Second)
	for eng.Snapshot().TickCount < 1 {
		if time.Now().After(deadline) {
			t.Fatal("tick not processed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !attempted || len(errs) != 1 || errs[0] != nil {
		t.Fatalf("attempted=%v errs=%v", attempted, errs)
	}
	if reqs := broker.requests(); len(reqs) != 0 {
		t.Fatalf("risk cap bypassed before sync? requests=%+v", reqs)
	}
	found := false
	for _, l := range eng.Snapshot().Logs {
		if strings.Contains(l.Message, "超过最大持仓") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected max position rejection log, logs=%+v", eng.Snapshot().Logs)
	}
	eng.Stop()
}

func TestLiveSyncTimeoutFailsStart(t *testing.T) {
	feed := &liveFakeFeed{}
	broker := newLiveSyncBroker()
	eng, err := NewLive(&liveTestStrat{name: "test"}, LiveConfig{
		Symbols: []LiveSymbol{{Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1, Spec: liveTestSpec("CZCE")}},
		Feed:    feed, Broker: broker, InitEquity: 100000, RiskMoney: 1000,
		SyncTimeout: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "对账超时") {
		t.Fatalf("Start err = %v, want sync timeout", err)
	}
	feed.mu.Lock()
	started := feed.started
	feed.mu.Unlock()
	if started {
		t.Fatal("feed must not start when initial sync times out")
	}
}

func TestLiveRestoresStopsAfterRestart(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	var placed bool
	strat1 := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if !placed && c.Position().IsZero() {
				placed = true
				_, _ = c.Enter(1, 95, 105)
			}
		},
	}
	eng1, broker1 := newLiveTestEngine(t, strat1, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	ts := liveTs(10, 0, 1)
	eng1.handleTick(liveTestTick(100, 99, 101, 100, ts))
	open := broker1.requests()[0]
	eng1.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F1", OrderID: open.ClientID, Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 101, Qty: 2, Time: time.Unix(int64(ts), 0),
	}})
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state file not written: %v", err)
	}

	// 进程重启：新引擎从 StatePath 恢复保护价，柜台持仓快照到达后套用到持仓。
	strat2 := &liveTestStrat{name: "test"}
	eng2, broker2 := newLiveTestEngine(t, strat2, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	eng2.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 101, Multiplier: 10,
	}}})
	snap := eng2.Snapshot()
	if len(snap.Positions) != 1 || snap.Positions[0].StopPrice != 95 || snap.Positions[0].TakePrice != 105 {
		t.Fatalf("restored levels = %+v", snap.Positions)
	}
	// 未重新设置止损，价格触及止盈时应自动触发平仓。
	eng2.handleTick(liveTestTick(106, 105, 107, 100, liveTs(10, 0, 2)))
	reqs := broker2.requests()
	if len(reqs) != 1 || reqs[0].Side != Sell || !reqs[0].Offset.IsClose() ||
		reqs[0].Qty != 2 || !strings.Contains(reqs[0].Reason, "止盈") {
		t.Fatalf("restored target exit = %+v", reqs)
	}

	// 若停机期间持仓已在别处平掉，旧保护状态必须被丢弃，不能套到新仓位上。
	strat3 := &liveTestStrat{name: "test"}
	eng3, _ := newLiveTestEngine(t, strat3, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	eng3.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: nil})
	b, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"ap"`) {
		t.Fatalf("stale state not cleared after flat position: %s", string(b))
	}
}

func TestLiveRestoresStrategyStateAfterRestart(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	strat1 := &liveStatefulStrat{name: "stateful"}
	eng1, _ := newLiveTestEngine(t, strat1, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	eng1.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	if strat1.counter != 1 {
		t.Fatalf("counter after tick = %d", strat1.counter)
	}
	eng1.Stop()

	b, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("state file not written: %v", err)
	}
	if !strings.Contains(string(b), `"strategy": "stateful"`) ||
		!strings.Contains(string(b), `"counter": 1`) {
		t.Fatalf("strategy state missing from file: %s", string(b))
	}

	// 进程重启：新策略实例应在 NewLive 内通过 LoadState 恢复上次的内部状态。
	strat2 := &liveStatefulStrat{name: "stateful"}
	eng2, _ := newLiveTestEngine(t, strat2, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	if !strat2.loaded {
		t.Fatal("strategy state not loaded")
	}
	if strat2.counter != 1 {
		t.Fatalf("restored counter = %d, want 1", strat2.counter)
	}
	eng2.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 2)))
	if strat2.counter != 2 {
		t.Fatalf("counter after restore+tick = %d, want 2", strat2.counter)
	}
}

func TestLiveIgnoresStrategyStateForOtherStrategy(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	strat1 := &liveStatefulStrat{name: "alpha"}
	eng1, _ := newLiveTestEngine(t, strat1, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	eng1.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	eng1.Stop()

	// 换策略名后不能把旧策略的状态灌进新策略。
	strat2 := &liveStatefulStrat{name: "beta"}
	_, _ = newLiveTestEngine(t, strat2, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	if strat2.loaded || strat2.counter != 0 {
		t.Fatalf("other strategy state applied: loaded=%v counter=%d", strat2.loaded, strat2.counter)
	}
}

func TestLiveRejectsUnrestorableStrategyState(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	raw := `{"version":2,"strategy":"stateful","strategy_state":{"counter":"bad"}}`
	if err := os.WriteFile(statePath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := NewLive(&liveStatefulStrat{name: "stateful"}, LiveConfig{
		Symbols: []LiveSymbol{{
			Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1,
			Spec: liveTestSpec("CZCE"),
		}},
		Feed: &liveFakeFeed{}, Broker: newLiveFakeBroker(),
		BarSeconds: 60, InitEquity: 100000, RiskMoney: 1000,
		MaxLots: 2, MarginCapPct: 40,
		StatePath: statePath,
	})
	if err == nil || !strings.Contains(err.Error(), "恢复策略状态失败") {
		t.Fatalf("NewLive err = %v, want strategy restore error", err)
	}
}

func TestLiveKeepsOldStateWhenStrategySaveFails(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	strat1 := &liveStatefulStrat{name: "stateful"}
	eng1, _ := newLiveTestEngine(t, strat1, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	eng1.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	eng1.Stop()
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	strat2 := &liveStatefulStrat{name: "stateful", saveErr: fmt.Errorf("boom")}
	eng2, _ := newLiveTestEngine(t, strat2, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	eng2.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 2)))
	eng2.Stop()
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("state file overwritten after SaveState error:\nbefore=%s\nafter=%s", before, after)
	}
}

func TestLiveHistoricalFillsReplayDoesNotChangePosition(t *testing.T) {
	strat := &liveTestStrat{name: "test"}
	eng, _ := newLiveTestEngine(t, strat, nil)
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	eng.handleBrokerEvent(BrokerEvent{Type: EventFills, Fills: []Fill{{
		ID: "H1", OrderID: "HIST-1", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 100, Qty: 2, Time: time.Now(), Reason: "查询成交",
	}}})
	snap := eng.Snapshot()
	if len(snap.Positions) != 1 || snap.Positions[0].LongQty != 2 {
		t.Fatalf("replay changed position: %+v", snap.Positions)
	}
	if len(snap.Fills) != 1 || snap.Fills[0].ID != "H1" {
		t.Fatalf("historical fills not recorded: %+v", snap.Fills)
	}
	// 同一笔成交随后通过实时回报到达时仍应正常应用且不重复记录。
	eng.handleBrokerEvent(BrokerEvent{Type: EventFill, Fill: &Fill{
		ID: "F2", OrderID: "ORD-X", Symbol: "AP2701", Side: Buy, Offset: OffsetOpen,
		Price: 100, Qty: 2, Time: time.Now(), Reason: "策略开仓", StrategyID: "test",
	}})
	snap = eng.Snapshot()
	if len(snap.NetPositions) != 1 || snap.NetPositions[0].Lots != 4 {
		t.Fatalf("live fill after replay = %+v", snap.NetPositions)
	}
}

func TestLiveWaitsForInitialStateOnNonSyncBroker(t *testing.T) {
	feed := &liveFakeFeed{}
	broker := newLiveFakeBroker()
	eng, err := NewLive(&liveTestStrat{name: "test"}, LiveConfig{
		Symbols: []LiveSymbol{{Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1, Spec: liveTestSpec("CZCE")}},
		Feed:    feed, Broker: broker, InitEquity: 100000, RiskMoney: 1000,
		SyncTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- eng.Start(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	feed.mu.Lock()
	started := feed.started
	feed.mu.Unlock()
	if started {
		t.Fatal("feed started before positions/account")
	}
	broker.events <- BrokerEvent{Type: EventPositions, Positions: nil}
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Start finished before account snapshot: %v", err)
	default:
	}
	broker.events <- BrokerEvent{Type: EventAccount, Account: &Account{
		InitialBalance: 100000, Balance: 100000, Equity: 100000,
		DayStartEquity: 100000,
	}}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Start did not finish after initial state")
	}
	feed.mu.Lock()
	started = feed.started
	feed.mu.Unlock()
	if !started {
		t.Fatal("feed not started after initial state")
	}
	eng.Stop()
}

func TestLiveStartRetryAfterSyncTimeout(t *testing.T) {
	feed := &liveFakeFeed{}
	broker := newLiveSyncBroker()
	eng, err := NewLive(&liveTestStrat{name: "test"}, LiveConfig{
		Symbols: []LiveSymbol{{Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1, Spec: liveTestSpec("CZCE")}},
		Feed:    feed, Broker: broker, InitEquity: 100000, RiskMoney: 1000,
		SyncTimeout: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err == nil {
		t.Fatal("first Start should timeout")
	}
	broker.mu.Lock()
	closed := broker.closed
	broker.mu.Unlock()
	if closed {
		t.Fatal("sync timeout must not close broker connection")
	}
	// 重试时补齐初始回报并放行 sync。
	done := make(chan error, 1)
	go func() { done <- eng.Start(context.Background()) }()
	time.Sleep(10 * time.Millisecond)
	broker.events <- BrokerEvent{Type: EventPositions, Positions: nil}
	broker.events <- BrokerEvent{Type: EventAccount, Account: &Account{
		InitialBalance: 100000, Balance: 100000, Equity: 100000, DayStartEquity: 100000,
	}}
	close(broker.syncCh)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("retry Start: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("retry Start timed out")
	}
	feed.mu.Lock()
	started := feed.started
	feed.mu.Unlock()
	if !started {
		t.Fatal("feed not started after retry")
	}
	eng.Stop()
}

type liveRetryBroker struct {
	*liveFakeBroker
	failures int
	attempts int
}

func (b *liveRetryBroker) Start(ctx context.Context) error {
	b.mu.Lock()
	b.attempts++
	fail := b.attempts <= b.failures
	b.mu.Unlock()
	if fail {
		return fmt.Errorf("broker start failed")
	}
	return b.liveFakeBroker.Start(ctx)
}

func TestLiveStartRetryAfterBrokerOrFeedFailure(t *testing.T) {
	feed := &liveFakeFeed{}
	broker := &liveRetryBroker{liveFakeBroker: newLiveFakeBroker(), failures: 1}
	broker.onStart = func() {
		broker.events <- BrokerEvent{Type: EventPositions, Positions: nil}
		broker.events <- BrokerEvent{Type: EventAccount, Account: &Account{
			InitialBalance: 100000, Balance: 100000, Equity: 100000, DayStartEquity: 100000,
		}}
	}
	eng, err := NewLive(&liveTestStrat{name: "test"}, LiveConfig{
		Symbols: []LiveSymbol{{Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1, Spec: liveTestSpec("CZCE")}},
		Feed:    feed, Broker: broker, InitEquity: 100000, RiskMoney: 1000, SyncTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(context.Background()); err == nil {
		t.Fatal("first Start should fail at broker")
	}
	if err := eng.Start(context.Background()); err != nil {
		t.Fatalf("retry after broker failure: %v", err)
	}
	eng.Stop()

	// 行情启动失败后重试：柜台保持可用，再次 Start 应完成。
	feed2 := &liveFakeFeed{}
	broker2 := newLiveFakeBroker()
	broker2.onStart = func() {
		broker2.events <- BrokerEvent{Type: EventPositions, Positions: nil}
		broker2.events <- BrokerEvent{Type: EventAccount, Account: &Account{
			InitialBalance: 100000, Balance: 100000, Equity: 100000, DayStartEquity: 100000,
		}}
	}
	flaky := &liveFlakyFeed{liveFakeFeed: feed2, failures: 1}
	eng2, err := NewLive(&liveTestStrat{name: "test"}, LiveConfig{
		Symbols: []LiveSymbol{{Key: "ap", Symbol: "AP2701", Exchange: "CZCE", TickSize: 1, Spec: liveTestSpec("CZCE")}},
		Feed:    flaky, Broker: broker2, InitEquity: 100000, RiskMoney: 1000, SyncTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng2.Start(context.Background()); err == nil {
		t.Fatal("first Start should fail at feed")
	}
	if err := eng2.Start(context.Background()); err != nil {
		t.Fatalf("retry after feed failure: %v", err)
	}
	feed2.mu.Lock()
	started := feed2.started
	feed2.mu.Unlock()
	if !started {
		t.Fatal("feed not started after retry")
	}
	eng2.Stop()
}

type liveFlakyFeed struct {
	*liveFakeFeed
	failures int
	attempts int
}

func (f *liveFlakyFeed) Start(ctx context.Context, out chan<- Tick) error {
	f.mu.Lock()
	f.attempts++
	fail := f.attempts <= f.failures
	f.mu.Unlock()
	if fail {
		return fmt.Errorf("feed start failed")
	}
	return f.liveFakeFeed.Start(ctx, out)
}

type liveMonitorFeed struct {
	*liveFakeFeed
	monMu    sync.Mutex
	events   chan FeedEvent
	subCalls [][]string
	subErr   error
}

func (f *liveMonitorFeed) FeedEvents() <-chan FeedEvent { return f.events }
func (f *liveMonitorFeed) Subscribe(symbols []string) error {
	f.monMu.Lock()
	defer f.monMu.Unlock()
	cp := append([]string(nil), symbols...)
	f.subCalls = append(f.subCalls, cp)
	return f.subErr
}
func (f *liveMonitorFeed) calls() [][]string {
	f.monMu.Lock()
	defer f.monMu.Unlock()
	out := make([][]string, len(f.subCalls))
	copy(out, f.subCalls)
	return out
}

func drainLiveEvents(eng *LiveEngine) []LiveEvent {
	var out []LiveEvent
	for {
		select {
		case ev := <-eng.Events():
			out = append(out, ev)
		default:
			return out
		}
	}
}

func hasLiveEvent(events []LiveEvent, kind LiveEventKind) bool {
	for _, ev := range events {
		if ev.Type == kind {
			return true
		}
	}
	return false
}

func TestLiveFeedIssueBlocksOpenRetriesAndResolves(t *testing.T) {
	mf := &liveMonitorFeed{liveFakeFeed: &liveFakeFeed{}, events: make(chan FeedEvent, 8)}
	strat := &liveTestStrat{name: "test"}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Feed = mf
		cfg.FeedRetryDelay = 10 * time.Millisecond
		cfg.FeedFailureTimeout = time.Hour
	})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	drainLiveEvents(eng)

	eng.handleFeedEvent(FeedEvent{Symbol: "AP2701", OK: false, Message: "订阅被拒", Time: time.Now()})
	snap := eng.Snapshot()
	if len(snap.FeedIssues) != 1 || snap.FeedIssues[0].Key != "ap" || snap.FeedIssues[0].Attempts != 1 {
		t.Fatalf("feed issues = %+v", snap.FeedIssues)
	}
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 99, 1, "测试"); err == nil ||
		!strings.Contains(err.Error(), "行情订阅异常") {
		t.Fatalf("open with feed issue err = %v", err)
	}
	if reqs := broker.requests(); len(reqs) != 0 {
		t.Fatalf("orders with feed issue = %+v", reqs)
	}
	evs := drainLiveEvents(eng)
	if !hasLiveEvent(evs, LiveEventFeedIssue) {
		t.Fatalf("missing feed issue event: %+v", evs)
	}

	eng.mu.Lock()
	eng.retryFeedIssuesLocked(time.Now().Add(time.Second))
	eng.mu.Unlock()
	calls := mf.calls()
	if len(calls) != 1 || len(calls[0]) != 1 || calls[0][0] != "AP2701" {
		t.Fatalf("retry subscribe calls = %+v", calls)
	}
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 1 || snap.FeedIssues[0].Attempts != 2 {
		t.Fatalf("feed issue after retry = %+v", snap.FeedIssues)
	}

	eng.handleFeedEvent(FeedEvent{Symbol: "AP2701", OK: true, Time: time.Now()})
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 0 {
		t.Fatalf("feed issue not cleared: %+v", snap.FeedIssues)
	}
	evs = drainLiveEvents(eng)
	if !hasLiveEvent(evs, LiveEventFeedResolved) {
		t.Fatalf("missing feed resolved event: %+v", evs)
	}
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 99, 1, "测试"); err != nil {
		t.Fatalf("open after recovery: %v", err)
	}
	if reqs := broker.requests(); len(reqs) != 1 {
		t.Fatalf("order after recovery = %+v", reqs)
	}
}

func TestLiveFeedIssueTimeoutTriggersRiskWithPosition(t *testing.T) {
	mf := &liveMonitorFeed{liveFakeFeed: &liveFakeFeed{}, events: make(chan FeedEvent, 8)}
	strat := &liveTestStrat{name: "test"}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Feed = mf
		cfg.FeedRetryDelay = time.Hour
		cfg.FeedFailureTimeout = 20 * time.Millisecond
	})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	sessNow := time.Date(2026, 12, 15, 10, 0, 0, 0, cst)
	eng.handleFeedEvent(FeedEvent{Symbol: "AP2701", OK: false, Message: "订阅被拒", Time: sessNow})
	eng.mu.Lock()
	eng.retryFeedIssuesLocked(sessNow.Add(time.Second))
	eng.mu.Unlock()
	snap := eng.Snapshot()
	if !snap.Risk.Triggered {
		t.Fatalf("risk not triggered: %+v", snap.Risk)
	}
	if len(snap.FeedIssues) != 1 || !snap.FeedIssues[0].RiskStopped {
		t.Fatalf("feed issue risk state = %+v", snap.FeedIssues)
	}
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Side != Sell || !reqs[0].Offset.IsClose() || reqs[0].Qty != 2 ||
		!strings.Contains(reqs[0].Reason, "风控") {
		t.Fatalf("risk flatten after feed issue = %+v", reqs)
	}
}

type liveStatusFeed struct {
	*liveFakeFeed
	statusMu  sync.Mutex
	connected bool
	detail    string
}

func (f *liveStatusFeed) Status() (bool, string) {
	f.statusMu.Lock()
	defer f.statusMu.Unlock()
	return f.connected, f.detail
}
func (f *liveStatusFeed) set(connected bool, detail string) {
	f.statusMu.Lock()
	f.connected = connected
	f.detail = detail
	f.statusMu.Unlock()
}

func TestLiveDisconnectPausesStrategyBlocksOrdersAndStaleQuote(t *testing.T) {
	sf := &liveStatusFeed{liveFakeFeed: &liveFakeFeed{}, connected: true}
	ticks := 0
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			ticks++
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Feed = sf
		cfg.MaxTickAge = 50 * time.Millisecond
		cfg.FeedFailureTimeout = time.Hour
	})
	eng.mu.Lock()
	eng.hasStatus = true
	eng.setFeedConnectionLocked(true, "", time.Now())
	eng.mu.Unlock()
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	if ticks != 1 {
		t.Fatalf("strategy ticks=%d", ticks)
	}
	drainLiveEvents(eng)

	// 断线：进入行情故障状态、暂停策略、阻止下单。
	sf.set(false, "网络断开")
	eng.mu.Lock()
	eng.setFeedConnectionLocked(false, "网络断开", time.Now())
	eng.mu.Unlock()
	snap := eng.Snapshot()
	if snap.Connected || snap.FeedOutage == nil {
		t.Fatalf("outage state: connected=%v outage=%+v", snap.Connected, snap.FeedOutage)
	}
	eng.handleTick(liveTestTick(101, 100, 102, 110, liveTs(10, 0, 2)))
	if ticks != 1 {
		t.Fatalf("strategy must pause while feed outage, ticks=%d", ticks)
	}
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 100, 1, "测试"); err == nil ||
		!strings.Contains(err.Error(), "行情连接断开") {
		t.Fatalf("order during outage err = %v", err)
	}
	evs := drainLiveEvents(eng)
	if !hasLiveEvent(evs, LiveEventFeedIssue) {
		t.Fatalf("missing feed outage event: %+v", evs)
	}

	// 恢复：清除故障，策略继续。
	sf.set(true, "")
	eng.mu.Lock()
	eng.setFeedConnectionLocked(true, "", time.Now())
	eng.mu.Unlock()
	if snap := eng.Snapshot(); snap.FeedOutage != nil {
		t.Fatalf("outage not cleared: %+v", snap.FeedOutage)
	}
	eng.handleTick(liveTestTick(100, 99, 101, 120, liveTs(10, 0, 3)))
	if ticks != 2 {
		t.Fatalf("strategy not resumed, ticks=%d", ticks)
	}
	evs = drainLiveEvents(eng)
	if !hasLiveEvent(evs, LiveEventFeedResolved) {
		t.Fatalf("missing feed resolved event: %+v", evs)
	}

	// 报价过期：非风控下单必须拒绝使用缓存盘口。
	time.Sleep(70 * time.Millisecond)
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 99, 1, "测试"); err == nil ||
		!strings.Contains(err.Error(), "过期") {
		t.Fatalf("stale quote order err = %v", err)
	}
	if reqs := broker.requests(); len(reqs) != 0 {
		t.Fatalf("stale quote orders = %+v", reqs)
	}
	eng.handleTick(liveTestTick(100, 99, 101, 130, liveTs(10, 0, 4)))
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 99, 1, "测试"); err != nil {
		t.Fatalf("fresh quote order err = %v", err)
	}
	if reqs := broker.requests(); len(reqs) != 1 {
		t.Fatalf("fresh quote orders = %+v", reqs)
	}
}

func TestLiveDisconnectTimeoutTriggersRiskWithPosition(t *testing.T) {
	sf := &liveStatusFeed{liveFakeFeed: &liveFakeFeed{}, connected: true}
	strat := &liveTestStrat{name: "test"}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Feed = sf
		cfg.FeedRetryDelay = time.Hour
		cfg.FeedFailureTimeout = 20 * time.Millisecond
	})
	sessNow := time.Date(2026, 12, 15, 10, 0, 0, 0, cst)
	eng.mu.Lock()
	eng.hasStatus = true
	eng.setFeedConnectionLocked(true, "", sessNow)
	eng.mu.Unlock()
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	eng.mu.Lock()
	eng.setFeedConnectionLocked(false, "网络断开", sessNow.Add(-time.Second))
	eng.retryFeedIssuesLocked(sessNow)
	eng.mu.Unlock()
	snap := eng.Snapshot()
	if !snap.Risk.Triggered || snap.FeedOutage == nil || !snap.FeedOutage.RiskStopped {
		t.Fatalf("outage risk state: risk=%+v outage=%+v", snap.Risk, snap.FeedOutage)
	}
	// 断线/过期期间不得用缓存报价直接平仓，而是登记待追价平仓链。
	if reqs := broker.requests(); len(reqs) != 0 {
		t.Fatalf("risk flatten used cached quote during outage: %+v", reqs)
	}

	// 行情恢复并收到新 tick 后，追价链自动平仓。
	sf.set(true, "")
	eng.mu.Lock()
	eng.setFeedConnectionLocked(true, "", time.Now())
	eng.mu.Unlock()
	eng.handleTick(liveTestTick(99, 98, 99, 110, liveTs(10, 0, 2)))
	eng.mu.Lock()
	eng.chasePendingExitsLocked(time.Now())
	eng.mu.Unlock()
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Side != Sell || !reqs[0].Offset.IsClose() || reqs[0].Qty != 2 ||
		!strings.Contains(reqs[0].Reason, "风控") || reqs[0].Price != 97 {
		t.Fatalf("recovery risk flatten = %+v", reqs)
	}

	// 旧限价单未成交时，行情继续下跌应自动撤单重报。
	first := reqs[0]
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: first.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: first.Price, Qty: first.Qty, Status: OrderWorking,
		Time: time.Now(), Reason: first.Reason, StrategyID: "risk",
	}})
	eng.handleTick(liveTestTick(95, 94, 95, 120, liveTs(10, 0, 3)))
	eng.mu.Lock()
	p := eng.pendingExitForSideLocked(eng.symbols["ap"], Sell)
	if p == nil {
		eng.mu.Unlock()
		t.Fatal("pending risk exit missing")
	}
	p.NextChaseAt = time.Now().Add(-time.Second)
	eng.chasePendingExitsLocked(time.Now())
	eng.mu.Unlock()
	cancels := broker.cancelIDs()
	if len(cancels) != 1 || cancels[0] != first.ClientID {
		t.Fatalf("risk flatten chase cancel = %+v", cancels)
	}
	eng.handleBrokerEvent(BrokerEvent{Type: EventOrder, Order: &Order{
		ID: first.ClientID, Symbol: "AP2701", Side: Sell, Offset: OffsetClose,
		Price: first.Price, Qty: first.Qty, Status: OrderCanceled,
		Time: time.Now(), Reason: first.Reason, StrategyID: "risk",
	}})
	eng.mu.Lock()
	p.NextChaseAt = time.Now().Add(-time.Second)
	eng.chasePendingExitsLocked(time.Now())
	eng.mu.Unlock()
	reqs = broker.requests()
	if len(reqs) != 2 || reqs[1].Price >= first.Price || reqs[1].Side != Sell {
		t.Fatalf("risk flatten reprice = %+v", reqs)
	}
}

func TestLiveStaleSymbolDetectedAndRiskStopped(t *testing.T) {
	strat := &liveTestStrat{name: "test"}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.MaxTickAge = 20 * time.Millisecond
		cfg.FeedFailureTimeout = 20 * time.Millisecond
		cfg.FeedRetryDelay = time.Hour
	})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	sessNow := time.Date(2026, 12, 15, 10, 0, 0, 0, cst)
	eng.mu.Lock()
	eng.symbols["ap"].lastTickAt = sessNow.Add(-time.Second)
	eng.checkStaleSymbolsLocked(sessNow)
	eng.retryFeedIssuesLocked(sessNow)
	eng.mu.Unlock()
	snap := eng.Snapshot()
	if len(snap.FeedIssues) != 1 || snap.FeedIssues[0].Kind != "stale" || !snap.FeedIssues[0].RiskStopped {
		t.Fatalf("stale issue = %+v", snap.FeedIssues)
	}
	if !snap.Risk.Triggered {
		t.Fatalf("stale symbol with position should trigger risk: %+v", snap.Risk)
	}
	// 过期 tick 期间不直接用缓存价发平仓单。
	if reqs := broker.requests(); len(reqs) != 0 {
		t.Fatalf("stale risk flatten = %+v", reqs)
	}
	// 新 tick 到达：清除 stale 故障并触发追价平仓。
	eng.handleTick(liveTestTick(99, 98, 99, 110, liveTs(10, 0, 2)))
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 0 {
		t.Fatalf("stale issue not cleared by tick: %+v", snap.FeedIssues)
	}
	eng.mu.Lock()
	eng.chasePendingExitsLocked(time.Now())
	eng.mu.Unlock()
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Side != Sell || reqs[0].Qty != 2 || reqs[0].Price != 97 {
		t.Fatalf("stale recovery flatten = %+v", reqs)
	}
}

func TestLiveStaleSymbolIssueBlocksOpenAndClearsOnTick(t *testing.T) {
	strat := &liveTestStrat{name: "test"}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.MaxTickAge = 20 * time.Millisecond
		cfg.FeedFailureTimeout = time.Hour
	})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	sessNow := time.Date(2026, 12, 15, 10, 0, 0, 0, cst)
	eng.mu.Lock()
	eng.symbols["ap"].lastTickAt = sessNow.Add(-time.Second)
	eng.checkStaleSymbolsLocked(sessNow)
	eng.mu.Unlock()
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 1 || snap.FeedIssues[0].Kind != "stale" {
		t.Fatalf("stale issue = %+v", snap.FeedIssues)
	}
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 99, 1, "测试"); err == nil ||
		!strings.Contains(err.Error(), "行情") {
		t.Fatalf("open with stale issue err = %v", err)
	}
	eng.handleTick(liveTestTick(100, 99, 101, 110, liveTs(10, 0, 2)))
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 0 {
		t.Fatalf("stale issue not cleared: %+v", snap.FeedIssues)
	}
	if err := eng.PlaceManualOrder("ap", Buy, OffsetOpen, 99, 1, "测试"); err != nil {
		t.Fatalf("open after fresh tick: %v", err)
	}
	if reqs := broker.requests(); len(reqs) != 1 {
		t.Fatalf("orders = %+v", reqs)
	}
}

func TestLiveStaleMonitorRespectsTradingSessions(t *testing.T) {
	strat := &liveTestStrat{name: "test"}
	eng, _ := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.MaxTickAge = 5 * time.Second
		cfg.FeedFailureTimeout = 5 * time.Second
	})
	spec := liveTestSpec("CZCE")
	spec.NightEnd = 2300
	eng.symbols["ap"].spec = spec
	at := func(h, m, sec int) time.Time {
		return time.Date(2026, 12, 15, h, m, sec, 0, cst) // Tuesday
	}

	// 上午盘中最后 tick 后进入 10:15-10:30 休市：不产生 stale 故障。
	eng.mu.Lock()
	eng.symbols["ap"].lastTickAt = at(10, 14, 50)
	eng.checkStaleSymbolsLocked(at(10, 20, 0))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 0 {
		t.Fatalf("stale issue during morning break: %+v", snap.FeedIssues)
	}

	// 午休/收盘后同样不检查。
	eng.mu.Lock()
	eng.symbols["ap"].lastTickAt = at(10, 14, 50)
	eng.checkStaleSymbolsLocked(at(12, 0, 0))
	eng.checkStaleSymbolsLocked(at(15, 5, 0))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 0 {
		t.Fatalf("stale issue during lunch/close: %+v", snap.FeedIssues)
	}

	// 下午开盘从 13:30 重新计时，开盘 3 秒不应误判。
	eng.mu.Lock()
	eng.symbols["ap"].lastTickAt = at(10, 14, 50)
	eng.checkStaleSymbolsLocked(at(13, 30, 3))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 0 {
		t.Fatalf("stale issue right after afternoon open: %+v", snap.FeedIssues)
	}
	// 开盘超过 MaxTickAge 仍无 tick 才产生 stale。
	eng.mu.Lock()
	eng.checkStaleSymbolsLocked(at(13, 30, 6))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 1 || snap.FeedIssues[0].Kind != "stale" {
		t.Fatalf("expected stale after open timeout: %+v", snap.FeedIssues)
	}

	// 进入下一段休市（收盘）会清除 stale，且不触发风控。
	eng.mu.Lock()
	eng.retryFeedIssuesLocked(at(15, 1, 0))
	eng.mu.Unlock()
	snap := eng.Snapshot()
	if len(snap.FeedIssues) != 0 || snap.Risk.Triggered {
		t.Fatalf("stale issue not cleared at close: issues=%+v risk=%+v", snap.FeedIssues, snap.Risk)
	}

	// 夜盘开始从 21:00 重新计时；23:00 收盘后不再检查。
	eng.mu.Lock()
	eng.symbols["ap"].lastTickAt = at(14, 59, 59)
	eng.checkStaleSymbolsLocked(at(21, 0, 3))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 0 {
		t.Fatalf("stale issue right after night open: %+v", snap.FeedIssues)
	}
	eng.mu.Lock()
	eng.checkStaleSymbolsLocked(at(21, 0, 6))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 1 {
		t.Fatalf("expected stale after night open timeout: %+v", snap.FeedIssues)
	}
	eng.mu.Lock()
	eng.checkStaleSymbolsLocked(at(23, 5, 0))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); len(snap.FeedIssues) != 0 {
		t.Fatalf("stale issue after night close: %+v", snap.FeedIssues)
	}
}

func TestTradingSessionWindows(t *testing.T) {
	commodity := Spec{Code: "rb", Exchange: "SHFE", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300}
	night100 := commodity
	night100.Code = "au"
	night100.NightEnd = 100
	cffex := Spec{Code: "if", Exchange: "CFFEX", Mult: 300, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1}
	treasury := Spec{Code: "t", Exchange: "CFFEX", Mult: 10000, MarginRate: 3, FeeOpen: 3, FeeClose: 3, FeeToday: 0}
	ts := func(y int, m time.Month, d, h, min, s int) int64 {
		return time.Date(y, m, d, h, min, s, 0, cst).Unix()
	}
	cases := []struct {
		name string
		ts   int64
		spec Spec
		want bool
	}{
		{"商品上午盘", ts(2026, 12, 15, 10, 0, 0), commodity, true},
		{"商品上午休", ts(2026, 12, 15, 10, 20, 0), commodity, false},
		{"商品午休", ts(2026, 12, 15, 12, 0, 0), commodity, false},
		{"商品下午盘", ts(2026, 12, 15, 14, 0, 0), commodity, true},
		{"商品收盘后", ts(2026, 12, 15, 15, 5, 0), commodity, false},
		{"商品夜盘", ts(2026, 12, 15, 21, 30, 0), commodity, true},
		{"商品夜盘收盘后", ts(2026, 12, 15, 23, 5, 0), commodity, false},
		{"商品无夜盘", ts(2026, 12, 15, 21, 30, 0), Spec{Code: "ap", Exchange: "CZCE", NightEnd: 0}, false},
		{"跨零点夜盘内", ts(2026, 12, 16, 0, 30, 0), night100, true},
		{"跨零点夜盘后", ts(2026, 12, 16, 1, 5, 0), night100, false},
		{"周五夜盘周六凌晨", ts(2026, 12, 19, 0, 30, 0), night100, true},
		{"周日深夜无盘", ts(2026, 12, 21, 0, 30, 0), night100, false},
		{"周六日盘无盘", ts(2026, 12, 19, 10, 0, 0), commodity, false},
		{"CFFEX上午盘", ts(2026, 12, 15, 10, 0, 0), cffex, true},
		{"CFFEX无10:15休", ts(2026, 12, 15, 10, 20, 0), cffex, true},
		{"CFFEX下午盘", ts(2026, 12, 15, 13, 10, 0), cffex, true},
		{"CFFEX收盘后", ts(2026, 12, 15, 15, 5, 0), cffex, false},
		{"国债期货15:10", ts(2026, 12, 15, 15, 10, 0), treasury, true},
		{"国债期货收盘后", ts(2026, 12, 15, 15, 20, 0), treasury, false},
	}
	for _, c := range cases {
		if got := InTradingSession(c.ts, c.spec); got != c.want {
			t.Errorf("%s: InTradingSession = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLiveOutageTimeoutRespectsTradingSessions(t *testing.T) {
	sf := &liveStatusFeed{liveFakeFeed: &liveFakeFeed{}, connected: true}
	eng, broker := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Feed = sf
		cfg.FeedFailureTimeout = 5 * time.Second
		cfg.FeedRetryDelay = time.Hour
	})
	at := func(h, m, sec int) time.Time {
		return time.Date(2026, 12, 15, h, m, sec, 0, cst)
	}
	eng.mu.Lock()
	eng.hasStatus = true
	eng.setFeedConnectionLocked(true, "", at(10, 0, 0))
	eng.mu.Unlock()
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})

	// 午休断开超过 5 秒：不得触发风控/创建待平仓链。
	eng.mu.Lock()
	eng.setFeedConnectionLocked(false, "午休断线", at(12, 0, 0))
	eng.retryFeedIssuesLocked(at(12, 0, 10))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); snap.Risk.Triggered || snap.FeedOutage == nil || snap.FeedOutage.RiskStopped {
		t.Fatalf("outage during lunch triggered risk: risk=%+v outage=%+v", snap.Risk, snap.FeedOutage)
	}
	eng.mu.Lock()
	if len(eng.pendingExits) != 0 {
		eng.mu.Unlock()
		t.Fatal("pending flatten chain created during lunch outage")
	}
	eng.mu.Unlock()

	// 下午开盘后重新获得完整超时宽限，3 秒不触发，6 秒才触发。
	eng.mu.Lock()
	eng.retryFeedIssuesLocked(at(13, 30, 3))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); snap.Risk.Triggered {
		t.Fatalf("outage at session open should have grace: %+v", snap.Risk)
	}
	eng.mu.Lock()
	eng.retryFeedIssuesLocked(at(13, 30, 6))
	eng.mu.Unlock()
	snap := eng.Snapshot()
	if !snap.Risk.Triggered || snap.FeedOutage == nil || !snap.FeedOutage.RiskStopped {
		t.Fatalf("outage after market open should trigger risk: risk=%+v outage=%+v", snap.Risk, snap.FeedOutage)
	}
	if reqs := broker.requests(); len(reqs) != 0 {
		t.Fatalf("outage flatten used cached quote: %+v", reqs)
	}
}

func TestLiveSubscriptionIssueTimeoutRespectsTradingSessions(t *testing.T) {
	mf := &liveMonitorFeed{liveFakeFeed: &liveFakeFeed{}, events: make(chan FeedEvent, 8)}
	eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.Feed = mf
		cfg.FeedFailureTimeout = 5 * time.Second
		cfg.FeedRetryDelay = 24 * time.Hour
	})
	at := func(h, m, sec int) time.Time {
		return time.Date(2026, 12, 15, h, m, sec, 0, cst)
	}
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 2, LongToday: 2, LongAvg: 100, Multiplier: 10,
	}}})
	eng.handleFeedEvent(FeedEvent{Symbol: "AP2701", OK: false, Message: "订阅被拒", Time: at(12, 0, 0)})
	eng.mu.Lock()
	eng.retryFeedIssuesLocked(at(12, 0, 10))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); snap.Risk.Triggered || len(snap.FeedIssues) != 1 || snap.FeedIssues[0].RiskStopped {
		t.Fatalf("subscription issue during lunch triggered risk: risk=%+v issues=%+v", snap.Risk, snap.FeedIssues)
	}
	eng.mu.Lock()
	eng.retryFeedIssuesLocked(at(13, 30, 3))
	eng.mu.Unlock()
	if snap := eng.Snapshot(); snap.Risk.Triggered {
		t.Fatalf("subscription issue at session open should have grace: %+v", snap.Risk)
	}
	eng.mu.Lock()
	eng.retryFeedIssuesLocked(at(13, 30, 6))
	eng.mu.Unlock()
	snap := eng.Snapshot()
	if !snap.Risk.Triggered || len(snap.FeedIssues) != 1 || !snap.FeedIssues[0].RiskStopped {
		t.Fatalf("subscription issue after open should trigger risk: risk=%+v issues=%+v", snap.Risk, snap.FeedIssues)
	}
}

func TestLiveAddSymbolsLateContract(t *testing.T) {
	var syms []string
	var saw string
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			saw = c.Symbol()
			syms = c.Symbols()
			if saw == "ap705" {
				c.Log("late tick")
			}
		},
	}
	mf := &liveMonitorFeed{liveFakeFeed: &liveFakeFeed{}, events: make(chan FeedEvent, 4)}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.Feed = mf
	})
	if err := eng.PlaceManualOrder("ap705", Buy, OffsetOpen, 10010, 1, "manual"); err == nil ||
		!strings.Contains(err.Error(), "未知合约") {
		t.Fatalf("late contract before add err = %v", err)
	}
	ls := LiveSymbol{
		Key: "ap705", Symbol: "AP705", Contract: "AP705", Exchange: "CZCE",
		Spec: liveTestSpec("CZCE"), TickSize: 10,
		InitialBars: []Bar{{
			Start: int64(liveTs(9, 55, 0)), TradingDay: 20261215,
			Open: 10000, High: 10010, Low: 9990, Close: 10000, Volume: 1,
		}},
	}
	if err := eng.AddSymbols([]LiveSymbol{ls}); err != nil {
		t.Fatalf("AddSymbols: %v", err)
	}
	if err := eng.AddSymbols([]LiveSymbol{ls}); err != nil {
		t.Fatalf("idempotent AddSymbols: %v", err)
	}
	if sym := eng.lookupSymbolLocked("ap705"); sym == nil || sym.contract != "AP705" {
		t.Fatalf("added symbol missing: %+v", sym)
	}
	if calls := mf.calls(); len(calls) == 0 || len(calls[len(calls)-1]) != 1 || calls[len(calls)-1][0] != "AP705" {
		t.Fatalf("dynamic subscribe calls = %+v", calls)
	}
	eng.handleTick(Tick{
		Symbol: "AP705", Ts: liveTs(10, 0, 1), Last: 10000, Volume: 100,
		TradingDay: "20261215",
		Bids:       [5]Level{{Px: 9990, Vol: 10}},
		Asks:       [5]Level{{Px: 10010, Vol: 10}},
	})
	if saw != "ap705" {
		t.Fatalf("strategy symbol = %q, symbols = %v", saw, syms)
	}
	if len(syms) != 2 || syms[0] != "ap" || syms[1] != "ap705" {
		t.Fatalf("ctx.Symbols = %v", syms)
	}
	if err := eng.PlaceManualOrder("ap705", Buy, OffsetOpen, 10010, 1, "manual"); err != nil {
		t.Fatalf("manual order on late contract: %v", err)
	}
	reqs := broker.requests()
	if len(reqs) != 1 || reqs[0].Symbol != "AP705" || reqs[0].Price != 10010 {
		t.Fatalf("late order requests = %+v", reqs)
	}
	snap := eng.Snapshot()
	foundQuote := false
	for _, q := range snap.Quotes {
		if q.Key == "ap705" && q.Symbol == "AP705" && q.HasTick {
			foundQuote = true
		}
	}
	if !foundQuote {
		t.Fatalf("snapshot quotes = %+v", snap.Quotes)
	}

	// A bad entry must reject the whole batch and leave no partial registration.
	bad := LiveSymbol{Key: "bad999", Symbol: "BAD999", Spec: Spec{Code: "bad"}}
	if err := eng.AddSymbols([]LiveSymbol{{
		Key: "ap707", Symbol: "AP707", Exchange: "CZCE", Spec: liveTestSpec("CZCE"),
	}, bad}); err == nil {
		t.Fatal("invalid batch should fail")
	}
	if eng.lookupSymbolLocked("ap707") != nil {
		t.Fatal("partial symbol registered after invalid batch")
	}
	if err := eng.AddSymbols([]LiveSymbol{{
		Key: "ap705", Symbol: "AP707", Exchange: "CZCE", Spec: liveTestSpec("CZCE"),
	}}); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatalf("duplicate key err = %v", err)
	}
}

func TestLiveAddSymbolsReplaysPositionsAndRestoresState(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(statePath, []byte(`{"version":1,"symbols":{"ap705":{"levels":{"stop":9000}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, _ := newLiveTestEngine(t, &liveTestStrat{name: "test"}, func(cfg *LiveConfig) {
		cfg.StatePath = statePath
	})
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP705", LongQty: 2, LongToday: 2, LongAvg: 10000, Multiplier: 10,
	}}})
	if snap := eng.Snapshot(); len(snap.Positions) != 0 {
		t.Fatalf("unknown position should be ignored before registration: %+v", snap.Positions)
	}
	if err := eng.AddSymbols([]LiveSymbol{{
		Key: "ap705", Symbol: "AP705", Contract: "AP705", Exchange: "CZCE",
		Spec: liveTestSpec("CZCE"), TickSize: 10,
	}}); err != nil {
		t.Fatal(err)
	}
	snap := eng.Snapshot()
	if len(snap.Positions) != 1 || snap.Positions[0].Symbol != "AP705" ||
		snap.Positions[0].LongQty != 2 || snap.Positions[0].StopPrice != 9000 {
		t.Fatalf("restored late positions = %+v", snap.Positions)
	}
}

func TestLivePositionLimitCountsPendingOpenOrders(t *testing.T) {
	var sent bool
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if sent {
				return
			}
			sent = true
			for i := 0; i < 3; i++ {
				_, _ = c.Enter(1, 95, 0)
			}
		},
	}
	eng, broker := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.MaxLots = 1
		cfg.Risk.MaxPosition = 2
	})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	reqs := broker.requests()
	if len(reqs) != 2 {
		t.Fatalf("pending open orders exceeded position limit: requests=%+v", reqs)
	}
	for _, r := range reqs {
		if r.Offset != OffsetOpen || r.Qty != 1 {
			t.Fatalf("unexpected request = %+v", r)
		}
	}
	found := false
	for _, l := range eng.Snapshot().Logs {
		if strings.Contains(l.Message, "超过最大持仓") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected position limit rejection log, logs=%+v", eng.Snapshot().Logs)
	}
}

func TestLiveExitQtyClosesOnlyRequestedSide(t *testing.T) {
	var sent bool
	strat := &liveTestStrat{
		name: "test",
		onTick: func(c Context) {
			if sent {
				return
			}
			sent = true
			if _, err := c.ExitQty(1, 1); err != nil {
				t.Fatalf("ExitQty: %v", err)
			}
		},
	}
	eng, broker := newLiveTestEngine(t, strat, nil)
	eng.handleBrokerEvent(BrokerEvent{Type: EventPositions, Positions: []BrokerPosition{{
		Symbol: "AP2701", LongQty: 5, ShortQty: 4,
		LongToday: 5, ShortToday: 4, LongAvg: 100, ShortAvg: 101, Multiplier: 10,
	}}})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	reqs := broker.requests()
	if len(reqs) != 1 {
		t.Fatalf("hedged close requests = %+v", reqs)
	}
	if reqs[0].Side != Sell || reqs[0].Offset != OffsetClose || reqs[0].Qty != 1 {
		t.Fatalf("hedged close request = %+v, want sell close 1 lot only", reqs[0])
	}
}

func TestLiveStaleMonitorSkipsInactiveCatalogSymbols(t *testing.T) {
	strat := &liveTestStrat{name: "test"}
	eng, _ := newLiveTestEngine(t, strat, func(cfg *LiveConfig) {
		cfg.MaxTickAge = 20 * time.Millisecond
		cfg.FeedFailureTimeout = time.Hour
	})
	eng.handleTick(liveTestTick(100, 99, 101, 100, liveTs(10, 0, 1)))
	if err := eng.AddSymbols([]LiveSymbol{{
		Key: "ap705", Symbol: "AP705", Contract: "AP705", Exchange: "CZCE",
		Spec: liveTestSpec("CZCE"), TickSize: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	sessNow := time.Date(2026, 12, 15, 10, 0, 0, 0, cst)
	eng.mu.Lock()
	eng.symbols["ap"].lastTickAt = sessNow.Add(-time.Second)
	late := eng.symbols["ap705"]
	late.addedAt = time.Time{}
	eng.checkStaleSymbolsLocked(sessNow)
	eng.mu.Unlock()
	snap := eng.Snapshot()
	if len(snap.FeedIssues) != 1 || snap.FeedIssues[0].Key != "ap" {
		t.Fatalf("feed issues = %+v, want only active symbol ap", snap.FeedIssues)
	}
}
