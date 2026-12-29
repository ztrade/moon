//go:build cgo

// broker.go 实现 CTP 交易（TD）适配器。
package ctp

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	zctp "github.com/ztrade/ctp"

	live "github.com/ztrade/moon/live"
)

// traderAPI is the subset of CThostFtdcTraderApi used by Broker. It lets
// tests replace the C++ API with a deterministic fake.
type traderAPI interface {
	Init()
	Release()
	RegisterSpi(spi zctp.CThostFtdcTraderSpi)
	SubscribePrivateTopic(nResumeType zctp.THOST_TE_RESUME_TYPE, nSeqNo int)
	SubscribePublicTopic(nResumeType zctp.THOST_TE_RESUME_TYPE)
	RegisterFront(front string)
	ReqAuthenticate(*zctp.CThostFtdcReqAuthenticateField, int) int
	ReqUserLogin(*zctp.CThostFtdcReqUserLoginField, int) int
	ReqSettlementInfoConfirm(*zctp.CThostFtdcSettlementInfoConfirmField, int) int
	ReqOrderInsert(*zctp.CThostFtdcInputOrderField, int) int
	ReqOrderAction(*zctp.CThostFtdcInputOrderActionField, int) int
	ReqQryInvestorPosition(*zctp.CThostFtdcQryInvestorPositionField, int) int
	ReqQryTradingAccount(*zctp.CThostFtdcQryTradingAccountField, int) int
	ReqQryOrder(*zctp.CThostFtdcQryOrderField, int) int
	ReqQryTrade(*zctp.CThostFtdcQryTradeField, int) int
	ReqQryInstrument(*zctp.CThostFtdcQryInstrumentField, int) int
}

type retryAction int

const (
	retryNone retryAction = iota
	retryAuthenticate
	retryLogin
	retrySettlement
)

const (
	defaultLoginRetryInitial = 2 * time.Second
	defaultLoginRetryMax     = 30 * time.Second
)

// Broker 是 CTP 交易适配器，拥有一个 TdApi 实例。
type Broker struct {
	cfg                   Config
	symbols               map[string]Symbol
	api                   traderAPI
	spi                   *tdSpi
	events                chan live.BrokerEvent
	ctx                   context.Context
	cancel                context.CancelFunc
	startCh               chan error
	refreshCh             chan struct{}
	queryStarted          bool
	queryMu               sync.Mutex
	queryAfter            time.Time
	orderQueryMu          sync.Mutex
	mu                    sync.Mutex
	closed                bool
	ready                 bool
	started               bool
	connected             bool
	frontLost             bool
	authPending           bool
	loginPending          bool
	settlePending         bool
	everReady             bool
	retryAction           retryAction
	retryTimer            *time.Timer
	retrySeq              uint64
	retryDelay            time.Duration
	retryInitial          time.Duration
	retryMax              time.Duration
	statusDetail          string
	frontID               int
	sessionID             int
	tradingDay            string
	orderRef              atomic.Uint64
	reservedRefs          map[uint64]bool
	requestID             atomic.Int32
	byClient              map[string]*orderState
	byRef                 map[orderKey]*orderState
	bySys                 map[string]*orderState
	posAccum              []live.BrokerPosition
	posQueryID            int
	posQueryAt            time.Time
	posDone               chan struct{}
	posReady              bool
	accountReady          bool
	syncCh                chan struct{}
	syncClosed            bool
	accountQueryID        int
	accountDone           chan struct{}
	orderQueryID          int
	orderQueryAt          time.Time
	orderSeen             map[string]bool
	orderDone             chan struct{}
	tradeQueryID          int
	tradeDone             chan struct{}
	tradeAccum            []live.Fill
	cancelStates          map[int]*cancelState
	instrumentAccum       []live.Instrument
	instrumentSeen        map[string]bool
	instrumentEmitted     int
	instrumentDone        chan struct{}
	instrumentReqID       int
	instrumentReqExchange map[int]string
	instrumentComplete    map[string]bool
	instrumentRows        map[string]int
}

type cancelState struct {
	clientID string
	attempt  int
}

type orderState struct {
	clientID   string
	orderRef   string
	sysID      string
	sysIDRaw   string
	exchangeID string
	symbol     string
	side       live.Side
	offset     live.Offset
	price      float64
	qty        int
	reason     string
	strategyID string
	frontID    int
	sessionID  int
}

// orderKey identifies one CTP order. OrderRef is only unique within a
// front/session pair: after a reconnect or app restart the counter starts
// again, so ref "1" from an earlier session can collide with today's ref "1".
// Matching on OrderRef alone made a periodic order query apply an old filled
// order to a new working order.
type orderKey struct {
	frontID   int
	sessionID int
	orderRef  string
}

const maxOrderRefValue uint64 = 999_999_999_999

// NewBroker 创建 CTP 交易适配器。
func NewBroker(cfg Config, symbols []Symbol) *Broker {
	b := &Broker{
		cfg:          cfg,
		symbols:      make(map[string]Symbol, len(symbols)),
		events:       make(chan live.BrokerEvent, 4096),
		startCh:      make(chan error, 1),
		refreshCh:    make(chan struct{}, 1),
		byClient:     make(map[string]*orderState),
		byRef:        make(map[orderKey]*orderState),
		bySys:        make(map[string]*orderState),
		reservedRefs: make(map[uint64]bool),
		cancelStates: make(map[int]*cancelState),
		syncCh:       make(chan struct{}),
	}
	for _, s := range symbols {
		b.symbols[ctpSymbolKey(s.ID)] = s
	}
	return b
}

func (b *Broker) Name() string { return "CTP 交易" }

func (b *Broker) multiplier(symbol string) float64 {
	b.mu.Lock()
	_, info := b.findSymbolLocked(symbol)
	m := info.Multiplier
	b.mu.Unlock()
	if m <= 0 {
		return 1
	}
	return m
}

func (b *Broker) symbolInfo(symbol string) Symbol {
	b.mu.Lock()
	_, s := b.findSymbolLocked(symbol)
	b.mu.Unlock()
	return s
}

// OrderRef returns the CTP order reference assigned to clientID, if known.
func (b *Broker) OrderRef(clientID string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st := b.byClient[clientID]; st != nil {
		return st.orderRef
	}
	return ""
}

func (b *Broker) Events() <-chan live.BrokerEvent { return b.events }

// Ready reports whether the TD session is logged in and settlement-confirmed.
func (b *Broker) Ready() bool {
	ready, _ := b.Status()
	return ready
}

// Status reports trader readiness and a short human-readable reason. It is
// used by the API/UI to show when the TD session is waiting to re-login.
func (b *Broker) Status() (bool, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ready := b.ready && !b.closed && b.api != nil
	detail := b.statusDetail
	if ready && detail == "" {
		detail = "ready"
	}
	return ready, detail
}

// Synced 实现 live.SyncBroker：初始持仓与资金查询都成功返回后关闭。
func (b *Broker) Synced() <-chan struct{} {
	b.mu.Lock()
	ch := b.syncCh
	b.mu.Unlock()
	return ch
}

func (b *Broker) markPositionsReady() {
	b.mu.Lock()
	b.posReady = true
	if b.posReady && b.accountReady && !b.syncClosed {
		b.syncClosed = true
		close(b.syncCh)
	}
	b.mu.Unlock()
}

func (b *Broker) markAccountReady() {
	b.mu.Lock()
	b.accountReady = true
	if b.posReady && b.accountReady && !b.syncClosed {
		b.syncClosed = true
		close(b.syncCh)
	}
	b.mu.Unlock()
}

// Start logs in, confirms settlement and waits until the trader is ready.
// 启动失败会释放本次尝试的 API 并复位 started/ready，允许同一 Broker 重试。
func (b *Broker) Start(ctx context.Context) error {
	b.mu.Lock()
	if b.started {
		if !b.closed && b.ctx != nil && b.ctx.Err() == nil {
			b.mu.Unlock()
			return nil
		}
		oldAPI := b.api
		oldCancel := b.cancel
		b.api = nil
		b.spi = nil
		b.started = false
		b.mu.Unlock()
		if oldCancel != nil {
			oldCancel()
		}
		if oldAPI != nil {
			oldAPI.Release()
		}
		b.mu.Lock()
	}
	if b.closed {
		b.mu.Unlock()
		return fmt.Errorf("ctp td: broker is closed")
	}
	engCtx, cancel := context.WithCancel(ctx)
	b.cancelRetryLocked()
	b.started = true
	b.ready = false
	b.connected = false
	b.frontLost = false
	b.authPending, b.loginPending, b.settlePending = false, false, false
	b.everReady = false
	b.retryDelay = 0
	b.statusDetail = "connecting"
	b.ctx, b.cancel = engCtx, cancel
	b.startCh = make(chan error, 1)
	b.refreshCh = make(chan struct{}, 1)
	b.frontID, b.sessionID = 0, 0
	b.tradingDay = ""
	b.orderRef.Store(0)
	b.reservedRefs = make(map[uint64]bool)
	b.requestID.Store(0)
	b.posReady, b.accountReady = false, false
	b.syncCh = make(chan struct{})
	b.syncClosed = false
	b.queryStarted = false
	b.byClient = make(map[string]*orderState)
	b.byRef = make(map[orderKey]*orderState)
	b.bySys = make(map[string]*orderState)
	b.cancelStates = make(map[int]*cancelState)
	b.posAccum = nil
	b.tradeAccum = nil
	b.instrumentAccum = nil
	b.mu.Unlock()

	fail := func(err error) error {
		b.cleanupStart()
		return err
	}
	flowPath := b.cfg.TDFlowPath()
	if dir := filepath.Dir(flowPath); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fail(fmt.Errorf("ctp td: create flow dir: %w", err))
		}
	}
	api := zctp.TdCreateFtdcTraderApi(flowPath, b.cfg.Production)
	spi := &tdSpi{CThostFtdcTraderSpiBase: &zctp.CThostFtdcTraderSpiBase{}, b: b}
	api.RegisterSpi(spi)
	api.SubscribePrivateTopic(zctp.THOST_TERT_QUICK, 1)
	api.SubscribePublicTopic(zctp.THOST_TERT_QUICK)
	for _, front := range splitFronts(b.cfg.TDFront) {
		api.RegisterFront(front)
	}
	b.mu.Lock()
	b.api = api
	b.spi = spi
	startCh := b.startCh
	b.mu.Unlock()
	go api.Init()
	log.Printf("ctp td: connecting to %s broker=%s user=%s production=%v", b.cfg.TDFront, b.cfg.BrokerID, b.cfg.UserID, b.cfg.Production)

	select {
	case err := <-startCh:
		if err != nil {
			return fail(err)
		}
		return nil
	case <-time.After(25 * time.Second):
		return fail(fmt.Errorf("ctp td: login/settlement timeout after 25s"))
	case <-ctx.Done():
		return fail(ctx.Err())
	}
}

func (b *Broker) cleanupStart() {
	b.mu.Lock()
	api := b.api
	b.api = nil
	b.spi = nil
	cancelFn := b.cancel
	b.cancel = nil
	b.ctx = nil
	b.cancelRetryLocked()
	b.started = false
	b.ready = false
	b.connected = false
	b.frontLost = true
	b.authPending, b.loginPending, b.settlePending = false, false, false
	b.everReady = false
	b.retryDelay = 0
	b.statusDetail = ""
	b.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	if api != nil {
		api.Release()
	}
}

func (b *Broker) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.started = false
	b.ready = false
	b.connected = false
	b.frontLost = true
	b.authPending, b.loginPending, b.settlePending = false, false, false
	b.cancelRetryLocked()
	b.statusDetail = "closed"
	api := b.api
	b.api = nil
	b.spi = nil
	cancelFn := b.cancel
	b.cancel = nil
	b.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	if api != nil {
		api.Release()
	}
	return nil
}

// ReserveOrderRefs reserves count consecutive CTP OrderRefs and returns the
// first one. The broker counter is advanced immediately so concurrent auto
// orders stay above the reserved range.
func (b *Broker) ReserveOrderRefs(count uint64) (uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || !b.ready || b.api == nil {
		return 0, fmt.Errorf("ctp td: trader is not ready")
	}
	if count == 0 {
		count = 1
	}
	cur := b.orderRef.Load()
	if cur+count > maxOrderRefValue {
		return 0, fmt.Errorf("ctp td: order ref exhausted")
	}
	base := cur + 1
	b.orderRef.Store(cur + count)
	b.reservedRefs = make(map[uint64]bool, count)
	for n := uint64(0); n < count; n++ {
		b.reservedRefs[base+n] = true
	}
	return base, nil
}

// PlaceOrder sends a limit order at req.Price.
func (b *Broker) PlaceOrder(req live.OrderRequest) error {
	if (req.Offset != live.OffsetOpen && !req.Offset.IsClose()) || !(req.Price > 0) || math.IsInf(req.Price, 0) {
		return fmt.Errorf("ctp td: invalid offset or price")
	}
	b.mu.Lock()
	if b.closed || !b.ready || b.api == nil {
		b.mu.Unlock()
		return fmt.Errorf("ctp td: trader is not ready")
	}
	ref := strings.TrimSpace(req.OrderRef)
	if ref == "" {
		ref = strconv.FormatUint(b.orderRef.Add(1), 10)
	} else if n, err := strconv.ParseUint(ref, 10, 64); err == nil {
		cur := b.orderRef.Load()
		switch {
		case n > cur:
			b.orderRef.Store(n)
		case b.reservedRefs[n]:
			delete(b.reservedRefs, n)
		default:
			b.mu.Unlock()
			return fmt.Errorf("ctp td: order ref %d is not greater than current %d", n, cur)
		}
	}
	_, info := b.findSymbolLocked(req.Symbol)
	orderSymbol := strings.TrimSpace(info.ID)
	if orderSymbol == "" {
		orderSymbol = strings.TrimSpace(req.Symbol)
	}
	exchangeID := info.Exchange
	if exchangeID == "" {
		exchangeID = req.Exchange
	}
	mult := info.Multiplier
	if mult <= 0 {
		mult = 1
	}
	frontID, sessionID := b.frontID, b.sessionID
	st := &orderState{
		clientID: req.ClientID, orderRef: ref, symbol: orderSymbol,
		exchangeID: exchangeID,
		side:       req.Side, offset: req.Offset, price: req.Price, qty: req.Qty,
		reason: req.Reason, strategyID: req.StrategyID,
		frontID: frontID, sessionID: sessionID,
	}
	key := orderKey{frontID: frontID, sessionID: sessionID, orderRef: ref}
	b.byClient[req.ClientID] = st
	b.byRef[key] = st
	api := b.api
	brokerID, userID := b.cfg.BrokerID, b.cfg.UserID
	b.mu.Unlock()

	order := &zctp.CThostFtdcInputOrderField{
		BrokerID: brokerID, InvestorID: userID, UserID: userID,
		InstrumentID: orderSymbol, ExchangeID: exchangeID, OrderRef: ref,
		OrderPriceType:      '2', // limit
		Direction:           directionByte(req.Side),
		CombOffsetFlag:      offsetFlag(req.Offset),
		CombHedgeFlag:       "1",
		LimitPrice:          req.Price / mult,
		VolumeTotalOriginal: req.Qty,
		TimeCondition:       '3', // GFD
		VolumeCondition:     '1', // AV
		MinVolume:           0,   // only used by MV/FAK
		ContingentCondition: '1', // immediately
		StopPrice:           0,
		ForceCloseReason:    '0',
		IsAutoSuspend:       0,
		RequestID:           0,
		UserForceClose:      0,
	}
	if ret := api.ReqOrderInsert(order, int(b.requestID.Add(1))); ret != 0 {
		b.mu.Lock()
		delete(b.byClient, req.ClientID)
		delete(b.byRef, key)
		b.mu.Unlock()
		return fmt.Errorf("ctp td: ReqOrderInsert returned %d", ret)
	}
	b.logInfo("报单已发送 %s %s %s %d@%.3f ref=%s",
		req.ClientID, orderSymbol, req.Side, req.Qty, req.Price, ref)
	return nil
}

// CancelOrder cancels a working order by its local client ID.
func (b *Broker) CancelOrder(clientID string) error {
	return b.sendCancel(clientID, 0)
}

// sendCancel tries a cancel request. CTP fronts differ in how they match a
// cancel after a reconnect: some accept OrderSysID alone, others also need
// FrontID/SessionID or OrderRef. If the front answers -25 (order not found),
// handleCancelResult retries the next variant.
func (b *Broker) sendCancel(clientID string, attempt int) error {
	b.mu.Lock()
	st := b.byClient[clientID]
	if st == nil {
		for _, candidate := range b.bySys {
			if candidate.sysID == strings.TrimSpace(clientID) {
				if st != nil && st != candidate {
					b.mu.Unlock()
					return fmt.Errorf("ctp td: ambiguous order system ID %q", clientID)
				}
				st = candidate
			}
		}
	}
	if st == nil {
		st = b.byRef[orderKey{frontID: b.frontID, sessionID: b.sessionID, orderRef: strings.TrimSpace(clientID)}]
	}
	if st == nil || (st.sysID == "" && st.orderRef == "") || b.api == nil {
		b.mu.Unlock()
		return fmt.Errorf("ctp td: order %s is not cancelable", clientID)
	}
	api := b.api
	frontID, sessionID := b.frontID, b.sessionID
	exchangeID := st.exchangeID
	if exchangeID == "" {
		_, info := b.findSymbolLocked(st.symbol)
		exchangeID = info.Exchange
	}
	// Use the fixed-width OrderSysID returned by CTP when available. Some
	// fronts compare this field verbatim, including its padding.
	sysID := st.sysID
	if st.sysIDRaw != "" {
		sysID = st.sysIDRaw
	}
	action := &zctp.CThostFtdcInputOrderActionField{
		BrokerID: b.cfg.BrokerID, InvestorID: b.cfg.UserID, UserID: b.cfg.UserID,
		OrderSysID: sysID, ExchangeID: exchangeID,
		InstrumentID: st.symbol, ActionFlag: '0',
	}
	switch attempt {
	case 0:
		// Standard: current session + order ref + exchange order id.
		action.OrderRef = st.orderRef
		action.FrontID = frontID
		action.SessionID = sessionID
	case 1:
		// Exchange order id only.
	case 2:
		// Best-effort: the session the order was originally placed in.
		action.OrderRef = st.orderRef
		action.FrontID = st.frontID
		action.SessionID = st.sessionID
	case 3:
		// Current session + exchange order id, without OrderRef.
		action.FrontID = frontID
		action.SessionID = sessionID
	case 4:
		// Some fronts compare the fixed-width OrderSysID field, not a
		// trimmed C string.
	case 5:
		// Fixed-width order id without ExchangeID.
		action.ExchangeID = ""
	case 6:
		// Fixed-width order id, current session/ref and no ExchangeID.
		action.ExchangeID = ""
		action.OrderRef = st.orderRef
		action.FrontID = frontID
		action.SessionID = sessionID
	case 7:
		// Fixed-width order id with current session/ref, matching the
		// layout used by the CTP order callbacks.
		action.OrderRef = st.orderRef
		action.FrontID = frontID
		action.SessionID = sessionID
	case 8:
		// Fixed-width order id with current session, no OrderRef.
		action.FrontID = frontID
		action.SessionID = sessionID
	}
	reqID := int(b.requestID.Add(1))
	b.cancelStates[reqID] = &cancelState{clientID: clientID, attempt: attempt}
	log.Printf("ctp td: cancel %s variant=%d sys=%q exchange=%q ref=%q front=%d session=%d",
		clientID, attempt, action.OrderSysID, action.ExchangeID, action.OrderRef, action.FrontID, action.SessionID)
	b.mu.Unlock()
	if ret := api.ReqOrderAction(action, reqID); ret != 0 {
		b.mu.Lock()
		delete(b.cancelStates, reqID)
		b.mu.Unlock()
		return fmt.Errorf("ctp td: ReqOrderAction returned %d", ret)
	}
	return nil
}

// cancelFinishedError reports whether a cancel rejection means the order is
// already fully filled or canceled. Some CTP fronts use error 25 for this;
// others use 26, so the message is checked as well.
func cancelFinishedError(errID int, errMsg string) bool {
	if errID == 26 {
		return true
	}
	msg := strings.TrimSpace(errMsg)
	return strings.Contains(msg, "已全成交") ||
		strings.Contains(msg, "已撤销") ||
		strings.Contains(msg, "不能再撤")
}

func (b *Broker) handleCancelResult(reqID, errID int, errMsg string) {
	b.mu.Lock()
	state := b.cancelStates[reqID]
	delete(b.cancelStates, reqID)
	b.mu.Unlock()
	if state == nil {
		return
	}
	if errID == 0 {
		return
	}
	finished := cancelFinishedError(errID, errMsg)
	// Error 25 is also used for "order not found" after a reconnect; try the
	// other cancel variants in that case. An order that is already finished
	// cannot be matched by any variant, so do not retry it.
	if errID == 25 && !finished && state.attempt < 8 {
		log.Printf("ctp td: cancel %s retry variant %d after: %d %s",
			state.clientID, state.attempt+1, errID, errMsg)
		go func() {
			if err := b.sendCancel(state.clientID, state.attempt+1); err != nil {
				b.emit(live.BrokerEvent{Type: live.EventCancelRejected, ClientID: state.clientID, Message: err.Error()})
			}
		}()
		return
	}
	msg := fmt.Sprintf("%d %s", errID, errMsg)
	if finished {
		log.Printf("ctp td: cancel %s ignored, order already finished: %s", state.clientID, msg)
	} else {
		b.logError("ctp td: cancel rejected: %s", msg)
	}
	b.emit(live.BrokerEvent{
		Type: live.EventCancelRejected, ClientID: state.clientID,
		ErrorID: errID, Message: msg, CancelFinished: finished,
	})
}

func (b *Broker) logInfo(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Print(msg)
	select {
	case b.events <- live.BrokerEvent{Type: live.EventLog, Message: msg}:
	default:
	}
}

func (b *Broker) logError(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Print(msg)
	select {
	case b.events <- live.BrokerEvent{Type: live.EventError, Message: msg}:
	default:
	}
}

func (b *Broker) emit(ev live.BrokerEvent) {
	b.mu.Lock()
	ctx := b.ctx
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return
	}
	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}
	select {
	case b.events <- ev:
	case <-done:
	}
}

func (b *Broker) signalStart(err error) {
	select {
	case b.startCh <- err:
	default:
	}
}

// failActiveQuery releases the single in-flight query when CTP reports a
// query-level error (notably "查询未就绪" from the front's query flow control).
// Without this the caller waits for its timeout and then holds the query slot
// for up to two minutes, stalling positions/account/order reconciliation.
func (b *Broker) failActiveQuery() {
	b.mu.Lock()
	chans := []chan struct{}{b.posDone, b.accountDone, b.orderDone, b.tradeDone, b.instrumentDone}
	b.posDone, b.accountDone, b.orderDone, b.tradeDone, b.instrumentDone = nil, nil, nil, nil, nil
	b.mu.Unlock()
	for _, ch := range chans {
		if ch == nil {
			continue
		}
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (b *Broker) readyLocked() bool { return b.ready && !b.closed && b.api != nil }

// acceptTradingDay reports whether a query row belongs to the current or a
// newer trading day. CTP switches to the next trading day when the night
// session opens. A process that logged in during the day otherwise discards
// every night-session order row, and the engine concludes that all active
// orders disappeared from the counter.
func (b *Broker) acceptTradingDay(day string) bool {
	day = strings.TrimSpace(day)
	if day == "" {
		return true
	}
	b.mu.Lock()
	old := b.tradingDay
	if old != "" && day < old {
		b.mu.Unlock()
		return false
	}
	if day > old {
		b.tradingDay = day
	}
	b.mu.Unlock()
	if day > old {
		b.logInfo("ctp td: trading day updated %s -> %s from a query row", old, day)
	}
	return true
}

// beginQuery reserves the single CTP query slot. CTP allows only one query
// to be outstanding at a time: while an earlier response is still streaming
// it rejects new queries with -2 (未处理请求超过许可数) instead of queueing
// them. Spacing requests alone is not enough because a slow instrument list
// can take much longer than the 1.1s per-second rate limit.
//
// The caller must release the slot with endQuery after the final callback
// arrives. If it stops waiting early it must hand the slot to holdQuerySlot,
// because the front still considers the request unprocessed.
func (b *Broker) beginQuery() bool {
	b.queryMu.Lock()
	if wait := time.Until(b.queryAfter); wait > 0 {
		if !b.sleep(wait) {
			b.queryMu.Unlock()
			return false
		}
	}
	return true
}

// endQuery releases the query slot and keeps it closed until the next
// request is allowed. cooldown is used after a timeout or a -2/-3 return so
// the front has time to finish the request it is still holding.
func (b *Broker) endQuery(cooldown time.Duration) {
	ready := time.Now().Add(1100 * time.Millisecond)
	if cooldown > 0 {
		if next := time.Now().Add(cooldown); next.After(ready) {
			ready = next
		}
	}
	b.queryAfter = ready
	b.queryMu.Unlock()
}

// queryCooldown maps a CTP ReqQry* return code to the pause before the next
// query. -2 means the front still has an unprocessed query; -3 means the
// per-second request quota was exceeded.
func queryCooldown(ret int) time.Duration {
	switch ret {
	case -2:
		return 2 * time.Second
	case -3:
		return time.Second
	default:
		return 0
	}
}

// queryReturnLabel explains the CTP API-level query return codes, which are
// otherwise just opaque negative numbers in the log.
func queryReturnLabel(ret int) string {
	switch ret {
	case -1:
		return "-1 (网络连接失败)"
	case -2:
		return "-2 (未处理查询数超过许可)"
	case -3:
		return "-3 (每秒查询次数超限)"
	default:
		return strconv.Itoa(ret)
	}
}

// queryHardTimeout bounds how long a timed-out query may keep the CTP query
// slot reserved. The front has no query-cancel API, so after a local timeout
// the only safe behaviour is to wait for the real final callback. This cap
// exists solely so a completely lost response cannot freeze every query
// forever.
const queryHardTimeout = 2 * time.Minute

// holdQuerySlot keeps the query slot reserved after the caller stopped
// waiting. CTP does not cancel a request when the client stops listening;
// sending the next query while the old one is still streaming is exactly
// what produces -2. The slot opens when the final callback arrives, or after
// the hard cap so the app can still recover from a lost response.
func (b *Broker) holdQuerySlot(done <-chan struct{}, label string) {
	timer := time.NewTimer(queryHardTimeout)
	defer timer.Stop()
	select {
	case <-done:
		b.logInfo("ctp td: %s finished after the local wait ended; query slot released", label)
		b.endQuery(0)
	case <-timer.C:
		b.logError("ctp td: %s still has no final response after %s; opening the query slot", label, queryHardTimeout)
		b.endQuery(5 * time.Second)
	case <-b.ctxDone():
		b.endQuery(0)
	}
}

// orderStateByRefLocked finds an order from a callback that carries only
// OrderRef (trade callbacks have no FrontID/SessionID). Ref alone is not
// globally unique, so an ambiguous match is rejected rather than applying a
// fill to the wrong order.
func (b *Broker) orderStateByRefLocked(ref, symbol string) *orderState {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	var found *orderState
	for key, st := range b.byRef {
		if key.orderRef != ref {
			continue
		}
		if symbol != "" && !strings.EqualFold(st.symbol, symbol) {
			continue
		}
		if found != nil && found != st {
			return nil
		}
		found = st
	}
	return found
}

// sleep waits for d unless the broker is shutting down. It reports whether
// the full wait elapsed.
func (b *Broker) sleep(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	if b.ctx == nil {
		time.Sleep(d)
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-b.ctx.Done():
		return false
	}
}

// ctxDone returns the shutdown channel, or nil when the broker was created
// without Start (unit tests). A nil channel blocks forever in a select.
func (b *Broker) ctxDone() <-chan struct{} {
	if b.ctx == nil {
		return nil
	}
	return b.ctx.Done()
}

func (b *Broker) queryLoop() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-b.ctxDone():
			return
		case <-ticker.C:
		case <-b.refreshCh:
		}
		b.queryPositions()
		b.queryAccount()
	}
}

// orderQueryLoop reconciles order status changed by another client. CTP
// pushes callbacks for this session's orders, but a cancel issued from the
// broker's mobile app may not reach this session otherwise.
func (b *Broker) orderQueryLoop() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	// Trade events can be lost if the engine's event channel is full or the
	// session reconnects. Re-querying the current day's fills lets the engine
	// dedupe them by trade ID and recover the missing rows.
	tradeTicker := time.NewTicker(30 * time.Second)
	defer tradeTicker.Stop()
	for {
		select {
		case <-b.ctxDone():
			return
		case <-ticker.C:
			b.queryOrders()
		case <-tradeTicker.C:
			b.queryTrades()
		}
	}
}

func (b *Broker) queryPositions() {
	if !b.beginQuery() {
		return
	}
	done := make(chan struct{}, 1)
	b.mu.Lock()
	if !b.readyLocked() {
		b.mu.Unlock()
		b.endQuery(0)
		return
	}
	b.posQueryID++
	id := b.posQueryID
	b.posQueryAt = time.Now()
	b.posAccum = b.posAccum[:0]
	b.posDone = done
	api := b.api
	req := &zctp.CThostFtdcQryInvestorPositionField{
		BrokerID: b.cfg.BrokerID, InvestorID: b.cfg.UserID,
	}
	b.mu.Unlock()
	if ret := api.ReqQryInvestorPosition(req, id); ret != 0 {
		b.logError("ctp td: query positions returned %s", queryReturnLabel(ret))
		b.endQuery(queryCooldown(ret))
		return
	}
	select {
	case <-done:
		b.endQuery(0)
	case <-time.After(5 * time.Second):
		b.logInfo("ctp td: query positions has no final response after 5s; keeping the query slot until the front responds")
		go b.holdQuerySlot(done, "query positions")
	case <-b.ctxDone():
		b.endQuery(2 * time.Second)
	}
}

func (b *Broker) queryAccount() {
	if !b.beginQuery() {
		return
	}
	done := make(chan struct{}, 1)
	b.mu.Lock()
	if !b.readyLocked() {
		b.mu.Unlock()
		b.endQuery(0)
		return
	}
	b.accountQueryID++
	id := b.accountQueryID
	b.accountDone = done
	api := b.api
	req := &zctp.CThostFtdcQryTradingAccountField{
		BrokerID: b.cfg.BrokerID, InvestorID: b.cfg.UserID, CurrencyID: "CNY", BizType: '1',
	}
	b.mu.Unlock()
	if ret := api.ReqQryTradingAccount(req, id); ret != 0 {
		b.logError("ctp td: query account returned %s", queryReturnLabel(ret))
		b.endQuery(queryCooldown(ret))
		return
	}
	select {
	case <-done:
		b.endQuery(0)
	case <-time.After(5 * time.Second):
		b.logInfo("ctp td: query account has no final response after 5s; keeping the query slot until the front responds")
		go b.holdQuerySlot(done, "query account")
	case <-b.ctxDone():
		b.endQuery(2 * time.Second)
	}
}

// queryOrders restores working orders for the current trading day and
// refreshes their status. CTP keeps them on the front; the local engine
// otherwise starts with an empty order list and can retain a working order
// that another client already canceled.
func (b *Broker) queryOrders() {
	b.orderQueryMu.Lock()
	defer b.orderQueryMu.Unlock()
	if !b.beginQuery() {
		return
	}
	done := make(chan struct{}, 1)
	b.mu.Lock()
	if !b.readyLocked() {
		b.mu.Unlock()
		b.endQuery(0)
		return
	}
	b.orderQueryID++
	id := b.orderQueryID
	b.orderDone = done
	b.orderQueryAt = time.Now()
	b.orderSeen = make(map[string]bool)
	api := b.api
	req := &zctp.CThostFtdcQryOrderField{
		BrokerID: b.cfg.BrokerID, InvestorID: b.cfg.UserID,
	}
	b.mu.Unlock()
	if ret := api.ReqQryOrder(req, id); ret != 0 {
		b.logError("ctp td: query orders returned %s", queryReturnLabel(ret))
		b.endQuery(queryCooldown(ret))
		return
	}
	select {
	case <-done:
		b.endQuery(0)
	case <-time.After(5 * time.Second):
		b.logInfo("ctp td: query orders has no final response after 5s; keeping the query slot until the front responds")
		go b.holdQuerySlot(done, "query orders")
	case <-b.ctxDone():
		b.endQuery(2 * time.Second)
	}
}

// queryTrades loads the current trading day's fills so the local trade table
// can be reconciled after a restart.
func (b *Broker) queryTrades() {
	if !b.beginQuery() {
		return
	}
	done := make(chan struct{}, 1)
	b.mu.Lock()
	if !b.readyLocked() {
		b.mu.Unlock()
		b.endQuery(0)
		return
	}
	b.tradeQueryID++
	id := b.tradeQueryID
	b.tradeAccum = b.tradeAccum[:0]
	b.tradeDone = done
	api := b.api
	req := &zctp.CThostFtdcQryTradeField{
		BrokerID: b.cfg.BrokerID, InvestorID: b.cfg.UserID,
	}
	b.mu.Unlock()
	if ret := api.ReqQryTrade(req, id); ret != 0 {
		b.logError("ctp td: query trades returned %s", queryReturnLabel(ret))
		b.endQuery(queryCooldown(ret))
		return
	}
	select {
	case <-done:
		b.endQuery(0)
	case <-time.After(5 * time.Second):
		b.logInfo("ctp td: query trades has no final response after 5s; keeping the query slot until the front responds")
		go b.holdQuerySlot(done, "query trades")
	case <-b.ctxDone():
		b.endQuery(2 * time.Second)
	}
}

func (b *Broker) signalTradeDone(reqID int) {
	b.mu.Lock()
	ch := b.tradeDone
	current := b.tradeQueryID
	b.mu.Unlock()
	if ch == nil || reqID != current {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (b *Broker) signalOrderDone(reqID int) {
	b.mu.Lock()
	ch := b.orderDone
	current := b.orderQueryID
	b.mu.Unlock()
	if ch == nil || reqID != current {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (b *Broker) signalPosDone(reqID int) {
	b.mu.Lock()
	ch := b.posDone
	current := b.posQueryID
	b.mu.Unlock()
	if ch == nil || reqID != current {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (b *Broker) signalAccountDone(reqID int) {
	b.mu.Lock()
	ch := b.accountDone
	current := b.accountQueryID
	b.mu.Unlock()
	if ch == nil || reqID != current {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// instrumentExchanges is the set of Chinese futures exchanges queried for
// the "all contracts" list. A single empty query works on some brokers but
// others cap or reject it; querying by exchange is the reliable path.
var instrumentExchanges = []string{"CFFEX", "SHFE", "DCE", "CZCE", "INE", "GFEX"}

const (
	// An exchange catalog can contain hundreds of rows and the front streams
	// them in batches. The caller stops waiting after this long, but the
	// query slot remains reserved until the final callback actually arrives.
	instrumentQueryTimeout = 30 * time.Second
)

// Delays between passes over exchanges that did not finish. The first pass
// runs right after login; these retries let a slow front recover without
// requiring another login.
var instrumentRetryDelays = []time.Duration{10 * time.Second, 20 * time.Second, 30 * time.Second}

// queryInstruments loads the broker's tradable instrument catalog. Results
// are published progressively through EventInstruments: the UI fills the
// list as each exchange answers. Exchanges that fail are retried in the
// background so a single slow response no longer leaves a permanent hole in
// the catalog.
func (b *Broker) queryInstruments() {
	// Give the front a moment after settlement confirmation; some brokers
	// reject queries that arrive immediately after login.
	time.Sleep(time.Second)
	b.mu.Lock()
	if !b.readyLocked() {
		b.mu.Unlock()
		return
	}
	b.instrumentAccum = b.instrumentAccum[:0]
	b.instrumentSeen = make(map[string]bool)
	b.instrumentEmitted = 0
	b.instrumentComplete = make(map[string]bool)
	b.instrumentReqExchange = make(map[int]string)
	b.instrumentRows = make(map[string]int)
	b.mu.Unlock()

	for i, exchange := range instrumentExchanges {
		b.queryInstrumentExchange(exchange, 910001+i)
	}

	b.mu.Lock()
	empty := len(b.instrumentAccum) == 0
	b.mu.Unlock()
	if empty {
		// Some brokers only implement the unrestricted query.
		b.queryInstrumentExchange("", 920001)
	}
	b.publishInstruments()
	go b.retryMissingInstruments()
}

func (b *Broker) retryMissingInstruments() {
	for round := 0; round < len(instrumentRetryDelays); round++ {
		missing := b.missingInstrumentExchanges()
		if len(missing) == 0 {
			b.logInfo("ctp td: instrument catalog complete")
			return
		}
		b.logInfo("ctp td: instruments incomplete (%s), retry %d/%d in %s",
			strings.Join(missing, ","), round+1, len(instrumentRetryDelays), instrumentRetryDelays[round])
		if !b.sleep(instrumentRetryDelays[round]) {
			return
		}
		for i, exchange := range missing {
			b.queryInstrumentExchange(exchange, 930001+round*100+i)
		}
		b.publishInstruments()
	}
	if missing := b.missingInstrumentExchanges(); len(missing) > 0 {
		b.logError("ctp td: instruments still missing after retries: %s", strings.Join(missing, ","))
	}
}

// queryInstrumentExchange sends one instrument query and waits for its final
// response. It returns true when the front delivered the complete list for
// that exchange. If the response stalls, the query slot is kept reserved
// until the front actually sends its final callback; only then may another
// query use the slot.
func (b *Broker) queryInstrumentExchange(exchange string, reqID int) bool {
	if !b.beginQuery() {
		return false
	}
	done := make(chan struct{}, 1)
	b.mu.Lock()
	if !b.readyLocked() {
		b.mu.Unlock()
		b.endQuery(0)
		return false
	}
	if b.instrumentComplete[exchange] {
		// A late response from an earlier attempt may have finished the
		// exchange while this retry was waiting for the query slot.
		b.mu.Unlock()
		b.endQuery(0)
		return true
	}
	if b.instrumentComplete == nil {
		b.instrumentComplete = make(map[string]bool)
	}
	if b.instrumentReqExchange == nil {
		b.instrumentReqExchange = make(map[int]string)
	}
	if b.instrumentRows == nil {
		b.instrumentRows = make(map[string]int)
	}
	b.instrumentDone = done
	b.instrumentReqID = reqID
	b.instrumentReqExchange[reqID] = exchange
	api := b.api
	b.mu.Unlock()

	req := &zctp.CThostFtdcQryInstrumentField{ExchangeID: exchange}
	if ret := api.ReqQryInstrument(req, reqID); ret != 0 {
		b.logError("ctp td: query instruments %s returned %s", instrumentExchangeLabel(exchange), queryReturnLabel(ret))
		b.endQuery(queryCooldown(ret))
		return false
	}

	timer := time.NewTimer(instrumentQueryTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return b.finishInstrumentQuery(exchange)
	case <-timer.C:
		// Do not release the slot: the front has no query-cancel API and may
		// still be streaming this response. Sending the next query now is
		// exactly what produces the -2 cascade.
		label := instrumentExchangeLabel(exchange)
		b.logInfo("ctp td: query instruments %s has no final response after %s; keeping the query slot until the front finishes", label, instrumentQueryTimeout)
		go b.holdQuerySlot(done, "query instruments "+label)
		return false
	case <-b.ctxDone():
		b.endQuery(2 * time.Second)
		return false
	}
}

func (b *Broker) finishInstrumentQuery(exchange string) bool {
	b.mu.Lock()
	ok := b.instrumentComplete[exchange]
	b.mu.Unlock()
	if ok {
		b.endQuery(0)
	} else {
		// The front answered with an error, often -2 because an earlier
		// query is still unprocessed. Keep the slot closed briefly.
		b.endQuery(2 * time.Second)
	}
	return ok
}

func instrumentExchangeLabel(exchange string) string {
	if exchange == "" {
		return "ALL"
	}
	return exchange
}

func (b *Broker) missingInstrumentExchanges() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	missing := make([]string, 0, len(instrumentExchanges))
	for _, exchange := range instrumentExchanges {
		if !b.instrumentComplete[exchange] {
			missing = append(missing, exchange)
		}
	}
	return missing
}

func (b *Broker) signalInstrumentDone(reqID int) {
	b.mu.Lock()
	ch := b.instrumentDone
	current := b.instrumentReqID
	b.mu.Unlock()
	if ch == nil || reqID != current {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// publishInstruments copies and emits the accumulated catalog. It is called
// after each exchange query and once more after the loop.
func (b *Broker) publishInstruments() {
	b.mu.Lock()
	out := append([]live.Instrument(nil), b.instrumentAccum...)
	if len(out) == b.instrumentEmitted {
		b.mu.Unlock()
		return
	}
	b.instrumentEmitted = len(out)
	for _, in := range out {
		canonical := ctpSymbolKey(in.Symbol)
		key, cur := b.findSymbolLocked(in.Symbol)
		if rawID := strings.TrimSpace(in.Symbol); rawID != "" {
			// Keep the exchange/counter's exact InstrumentID spelling for
			// order placement; canonical keys are only for lookup.
			cur.ID = rawID
		}
		if cur.Name == "" {
			cur.Name = in.Name
		}
		// Contract multiplier and tick size are exchange specifications.
		// Prefer the catalog over a hand-written config value: a missing or
		// wrong multiplier makes PositionCost/Position look 10x too high.
		if in.Exchange != "" {
			cur.Exchange = in.Exchange
		}
		if in.Multiplier > 0 {
			cur.Multiplier = in.Multiplier
		}
		if in.TickSize > 0 {
			cur.TickSize = in.TickSize
		}
		if key != canonical {
			delete(b.symbols, key)
		}
		b.symbols[canonical] = cur
	}
	b.mu.Unlock()
	if len(out) == 0 {
		return
	}

	log.Printf("ctp td: instrument list loaded: %d instruments", len(out))
	b.emit(live.BrokerEvent{Type: live.EventInstruments, Instruments: out})
}

func (b *Broker) refresh() {
	select {
	case b.refreshCh <- struct{}{}:
	default:
	}
}

func (b *Broker) retryBounds() (time.Duration, time.Duration) {
	initial := b.retryInitial
	if initial <= 0 {
		initial = defaultLoginRetryInitial
	}
	maximum := b.retryMax
	if maximum <= 0 {
		maximum = defaultLoginRetryMax
	}
	if maximum < initial {
		maximum = initial
	}
	return initial, maximum
}

// cancelRetryLocked invalidates any outstanding retry timer. The caller must
// hold b.mu.
func (b *Broker) cancelRetryLocked() {
	b.retrySeq++
	if b.retryTimer != nil {
		b.retryTimer.Stop()
		b.retryTimer = nil
	}
	b.retryAction = retryNone
}

// scheduleRetryLocked arms one retry timer with capped exponential backoff.
// The caller must hold b.mu.
func (b *Broker) scheduleRetryLocked(action retryAction, reason string) {
	if b.closed || b.api == nil || b.frontLost || b.ready {
		return
	}
	b.cancelRetryLocked()
	initial, maximum := b.retryBounds()
	delay := b.retryDelay
	if delay <= 0 {
		delay = initial
	} else {
		delay *= 2
		if delay > maximum {
			delay = maximum
		}
	}
	b.retryDelay = delay
	b.retryAction = action
	b.statusDetail = fmt.Sprintf("%s (retry in %s)", reason, delay)
	seq := b.retrySeq
	b.retryTimer = time.AfterFunc(delay, func() {
		b.runSessionRetry(seq, action, reason)
	})
}

func (b *Broker) runSessionRetry(seq uint64, action retryAction, reason string) {
	b.mu.Lock()
	if seq != b.retrySeq || b.closed || b.api == nil || b.frontLost || b.ready {
		b.mu.Unlock()
		return
	}
	if b.authPending || b.loginPending || b.settlePending {
		// A request from the previous callback is still in flight. Do not
		// send a duplicate login; check again after another backoff.
		b.scheduleRetryLocked(action, reason)
		b.mu.Unlock()
		return
	}
	b.retryTimer = nil
	b.retryAction = retryNone
	b.mu.Unlock()
	log.Printf("ctp td: %s; retrying session setup", reason)
	s := &tdSpi{b: b}
	switch action {
	case retryAuthenticate:
		s.startSession()
	case retryLogin:
		s.login()
	case retrySettlement:
		s.confirmSettlement()
	}
}

func (s *tdSpi) sessionFailure(err error, action retryAction) {
	b := s.b
	if action == retryLogin {
		msg := err.Error()
		if strings.Contains(msg, "未认证") || strings.Contains(msg, "认证失效") || strings.Contains(msg, "重新认证") {
			action = retryAuthenticate
		}
	}
	b.mu.Lock()
	b.statusDetail = err.Error()
	everReady := b.everReady
	if everReady && !b.frontLost && !b.closed && b.api != nil && !b.ready {
		b.scheduleRetryLocked(action, err.Error())
		b.mu.Unlock()
		// Log each retry to the file, but avoid flooding the UI event channel
		// for hours while the market is closed.
		log.Printf("ctp td: %v (retry scheduled)", err)
		return
	}
	b.mu.Unlock()
	if everReady {
		log.Printf("ctp td: %v", err)
		return
	}
	b.logError("%v", err)
	b.signalStart(err)
}

func (b *Broker) markSessionLost(reason string) {
	b.mu.Lock()
	if b.closed || b.api == nil {
		b.mu.Unlock()
		return
	}
	wasReady := b.ready
	b.ready = false
	b.authPending, b.loginPending, b.settlePending = false, false, false
	b.statusDetail = reason
	action := retryLogin
	if !b.frontLost && b.everReady {
		if b.retryTimer == nil || b.retryAction == retryNone {
			b.retryDelay = 0
			b.scheduleRetryLocked(action, reason)
		}
	} else {
		b.cancelRetryLocked()
	}
	b.mu.Unlock()
	if wasReady {
		b.logError("ctp td: 交易会话失效：%s，准备重新登录", reason)
	}
}

func sessionLostInfo(info *zctp.CThostFtdcRspInfoField) bool {
	if info == nil || info.ErrorID == 0 {
		return false
	}
	msg := strings.TrimSpace(info.ErrorMsg)
	if msg == "" {
		return false
	}
	for _, key := range []string{
		"未登录", "登录失效", "登录超时", "会话失效", "会话已失效",
		"重新登录", "未认证", "认证失效",
	} {
		if strings.Contains(msg, key) {
			return true
		}
	}
	return false
}

type tdSpi struct {
	*zctp.CThostFtdcTraderSpiBase
	b *Broker
}

func (s *tdSpi) OnFrontConnected() {
	log.Printf("ctp td: front connected")
	b := s.b
	b.mu.Lock()
	if b.closed || b.api == nil {
		b.mu.Unlock()
		return
	}
	b.connected = true
	b.frontLost = false
	b.ready = false
	b.authPending, b.loginPending, b.settlePending = false, false, false
	b.cancelRetryLocked()
	b.retryDelay = 0
	b.statusDetail = "front connected, logging in"
	b.mu.Unlock()
	s.startSession()
}

func (s *tdSpi) OnFrontDisconnected(reason int) {
	b := s.b
	b.mu.Lock()
	wasReady := b.ready
	b.connected = false
	b.frontLost = true
	b.ready = false
	b.authPending, b.loginPending, b.settlePending = false, false, false
	b.cancelRetryLocked()
	b.retryDelay = 0
	b.statusDetail = fmt.Sprintf("front disconnected, reason=%d", reason)
	b.mu.Unlock()
	log.Printf("ctp td: front disconnected, reason=%d", reason)
	if wasReady {
		b.logError("ctp td: 交易前置断开（原因码 %d），暂不可下单，等待自动重连", reason)
	}
}

func (s *tdSpi) OnHeartBeatWarning(lapse int) {
	log.Printf("ctp td: heartbeat warning, lapse=%d", lapse)
}

func (s *tdSpi) startSession() {
	s.b.mu.Lock()
	cfg := s.b.cfg
	s.b.mu.Unlock()
	if cfg.AppID != "" || cfg.AuthCode != "" {
		s.authenticate()
		return
	}
	s.login()
}

func (s *tdSpi) authenticate() {
	b := s.b
	b.mu.Lock()
	if b.closed || b.api == nil || b.frontLost || b.ready ||
		b.authPending || b.loginPending || b.settlePending {
		b.mu.Unlock()
		return
	}
	b.cancelRetryLocked()
	b.authPending = true
	b.statusDetail = "authenticating"
	api := b.api
	cfg := b.cfg
	b.mu.Unlock()
	req := &zctp.CThostFtdcReqAuthenticateField{
		BrokerID: cfg.BrokerID, UserID: cfg.UserID,
		AppID: cfg.AppID, AuthCode: cfg.AuthCode,
	}
	if ret := api.ReqAuthenticate(req, 0); ret != 0 {
		err := fmt.Errorf("ctp td: ReqAuthenticate returned %d", ret)
		b.mu.Lock()
		b.authPending = false
		b.mu.Unlock()
		s.sessionFailure(err, retryAuthenticate)
	}
}

func (s *tdSpi) login() {
	b := s.b
	b.mu.Lock()
	if b.closed || b.api == nil || b.frontLost || b.ready ||
		b.authPending || b.loginPending || b.settlePending {
		b.mu.Unlock()
		return
	}
	b.cancelRetryLocked()
	b.loginPending = true
	b.statusDetail = "logging in"
	api := b.api
	cfg := b.cfg
	b.mu.Unlock()
	req := &zctp.CThostFtdcReqUserLoginField{
		BrokerID: cfg.BrokerID, UserID: cfg.UserID, Password: cfg.Password,
		UserProductInfo: cfg.UserProductInfo, InterfaceProductInfo: cfg.InterfaceProductInfo,
	}
	if ret := api.ReqUserLogin(req, 0); ret != 0 {
		err := fmt.Errorf("ctp td: ReqUserLogin returned %d", ret)
		b.mu.Lock()
		b.loginPending = false
		b.mu.Unlock()
		s.sessionFailure(err, retryLogin)
	}
}

func (s *tdSpi) OnRspAuthenticate(p *zctp.CThostFtdcRspAuthenticateField, info *zctp.CThostFtdcRspInfoField, _ int, _ bool) {
	s.b.mu.Lock()
	s.b.authPending = false
	s.b.mu.Unlock()
	if info != nil && info.ErrorID != 0 {
		err := fmt.Errorf("ctp td: authenticate failed: %d %s", info.ErrorID, info.ErrorMsg)
		s.sessionFailure(err, retryAuthenticate)
		return
	}
	log.Printf("ctp td: authenticate ok")
	s.login()
}

func (s *tdSpi) OnRspUserLogin(p *zctp.CThostFtdcRspUserLoginField, info *zctp.CThostFtdcRspInfoField, _ int, _ bool) {
	s.b.mu.Lock()
	s.b.loginPending = false
	s.b.mu.Unlock()
	if info != nil && info.ErrorID != 0 {
		err := fmt.Errorf("ctp td: login failed: %d %s", info.ErrorID, info.ErrorMsg)
		s.sessionFailure(err, retryLogin)
		return
	}
	if p != nil {
		s.b.mu.Lock()
		s.b.frontID = p.FrontID
		s.b.sessionID = p.SessionID
		s.b.tradingDay = strings.TrimSpace(p.TradingDay)
		if n, err := strconv.ParseUint(strings.TrimSpace(p.MaxOrderRef), 10, 64); err == nil && n > s.b.orderRef.Load() {
			s.b.orderRef.Store(n)
		}
		s.b.mu.Unlock()
	}
	log.Printf("ctp td: login ok")
	s.confirmSettlement()
}

func (s *tdSpi) confirmSettlement() {
	b := s.b
	b.mu.Lock()
	if b.closed || b.api == nil || b.frontLost || b.ready ||
		b.authPending || b.loginPending || b.settlePending {
		b.mu.Unlock()
		return
	}
	b.cancelRetryLocked()
	b.settlePending = true
	b.statusDetail = "confirming settlement"
	api := b.api
	cfg := b.cfg
	b.mu.Unlock()
	req := &zctp.CThostFtdcSettlementInfoConfirmField{
		BrokerID: cfg.BrokerID, InvestorID: cfg.UserID,
	}
	if ret := api.ReqSettlementInfoConfirm(req, 0); ret != 0 {
		err := fmt.Errorf("ctp td: ReqSettlementInfoConfirm returned %d", ret)
		b.mu.Lock()
		b.settlePending = false
		b.mu.Unlock()
		s.sessionFailure(err, retrySettlement)
	}
}

func (s *tdSpi) OnRspSettlementInfoConfirm(p *zctp.CThostFtdcSettlementInfoConfirmField, info *zctp.CThostFtdcRspInfoField, _ int, _ bool) {
	b := s.b
	b.mu.Lock()
	b.settlePending = false
	if info != nil && info.ErrorID != 0 {
		b.mu.Unlock()
		err := fmt.Errorf("ctp td: settlement confirm failed: %d %s", info.ErrorID, info.ErrorMsg)
		s.sessionFailure(err, retrySettlement)
		return
	}
	if b.closed || b.api == nil || b.frontLost {
		b.mu.Unlock()
		return
	}
	recovered := b.everReady && !b.ready
	b.ready = true
	b.everReady = true
	b.cancelRetryLocked()
	b.retryDelay = 0
	b.statusDetail = "ready"
	firstQuery := !b.queryStarted
	if firstQuery {
		b.queryStarted = true
	}
	b.mu.Unlock()
	if recovered {
		log.Printf("ctp td: settlement confirmed, trader ready again")
		b.logInfo("ctp td: 交易通道已恢复就绪")
	} else {
		log.Printf("ctp td: settlement confirmed, trader ready")
	}
	b.signalStart(nil)
	if firstQuery {
		// Positions and account are the most important state after login;
		// load them before the potentially slow full instrument catalog.
		// The query slot still serializes every ReqQry call.
		go b.queryLoop()
		go b.orderQueryLoop()
		go func() {
			time.Sleep(500 * time.Millisecond)
			b.queryOrders()
			b.queryTrades()
			b.queryPositions()
			b.queryAccount()
			b.queryInstruments()
		}()
	}
	b.refresh()
}

func (s *tdSpi) OnRspUserLogout(p *zctp.CThostFtdcUserLogoutField, info *zctp.CThostFtdcRspInfoField, _ int, _ bool) {
	if info != nil && info.ErrorID != 0 {
		log.Printf("ctp td: logout failed: %d %s", info.ErrorID, info.ErrorMsg)
		return
	}
	log.Printf("ctp td: session logged out")
	s.b.markSessionLost("交易前置已登出")
}

func (s *tdSpi) checkSessionLost(info *zctp.CThostFtdcRspInfoField) bool {
	if !sessionLostInfo(info) {
		return false
	}
	s.b.markSessionLost(fmt.Sprintf("trading session lost: %d %s", info.ErrorID, info.ErrorMsg))
	return true
}

func (s *tdSpi) OnRspOrderInsert(p *zctp.CThostFtdcInputOrderField, info *zctp.CThostFtdcRspInfoField, _ int, _ bool) {
	if info == nil || info.ErrorID == 0 {
		return
	}
	s.checkSessionLost(info)
	s.rejectOrder(p, info)
}

func (s *tdSpi) OnErrRtnOrderInsert(p *zctp.CThostFtdcInputOrderField, info *zctp.CThostFtdcRspInfoField) {
	if info != nil && info.ErrorID != 0 {
		s.checkSessionLost(info)
		s.rejectOrder(p, info)
	}
}

func (s *tdSpi) rejectOrder(p *zctp.CThostFtdcInputOrderField, info *zctp.CThostFtdcRspInfoField) {
	if p == nil {
		return
	}
	s.b.mu.Lock()
	st := s.b.byRef[orderKey{
		frontID: s.b.frontID, sessionID: s.b.sessionID,
		orderRef: strings.TrimSpace(p.OrderRef),
	}]
	if st != nil {
		cp := *st
		st = &cp
	}
	s.b.mu.Unlock()
	if st == nil {
		s.b.logError("ctp td: order insert rejected ref=%s: %d %s", p.OrderRef, info.ErrorID, info.ErrorMsg)
		return
	}
	msg := fmt.Sprintf("%d %s", info.ErrorID, info.ErrorMsg)
	reason := st.reason
	if reason == "" {
		reason = "报单被拒：" + msg
	}
	now := time.Now()
	mult := s.b.multiplier(p.InstrumentID)
	s.b.emit(live.BrokerEvent{Type: live.EventOrder, Order: &live.Order{
		ID: st.clientID, Symbol: p.InstrumentID, Side: st.side,
		Price: p.LimitPrice * mult, Qty: p.VolumeTotalOriginal, Status: live.OrderRejected,
		Time: now, Reason: reason, StrategyID: st.strategyID, Offset: st.offset,
		Exchange: st.exchangeID,
	}})
	s.b.logError("ctp td: %s 报单被拒：%s", st.clientID, msg)
}

func (s *tdSpi) OnRspOrderAction(p *zctp.CThostFtdcInputOrderActionField, info *zctp.CThostFtdcRspInfoField, reqID int, _ bool) {
	errID, errMsg := 0, ""
	if info != nil {
		errID, errMsg = info.ErrorID, info.ErrorMsg
		s.checkSessionLost(info)
	}
	s.b.handleCancelResult(reqID, errID, errMsg)
}

func (s *tdSpi) OnErrRtnOrderAction(p *zctp.CThostFtdcOrderActionField, info *zctp.CThostFtdcRspInfoField) {
	if p == nil || info == nil || info.ErrorID == 0 {
		return
	}
	s.checkSessionLost(info)
	s.b.handleCancelResult(p.RequestID, info.ErrorID, info.ErrorMsg)
}

func (s *tdSpi) OnRspError(info *zctp.CThostFtdcRspInfoField, _ int, _ bool) {
	if info == nil {
		return
	}
	s.b.logError("ctp td: error %d %s", info.ErrorID, info.ErrorMsg)
	if s.checkSessionLost(info) {
		s.b.failActiveQuery()
		return
	}
	if strings.Contains(info.ErrorMsg, "查询") || strings.Contains(info.ErrorMsg, "未就绪") {
		s.b.failActiveQuery()
	}
}

func systemOrderKey(exchange, id string) string {
	return strings.ToUpper(strings.TrimSpace(exchange)) + ":" + strings.TrimSpace(id)
}

func (s *tdSpi) OnRtnOrder(p *zctp.CThostFtdcOrderField) {
	if p == nil {
		return
	}
	ref := strings.TrimSpace(p.OrderRef)
	key := orderKey{frontID: p.FrontID, sessionID: p.SessionID, orderRef: ref}
	s.b.mu.Lock()
	st := s.b.byRef[key]
	if st == nil && p.OrderSysID != "" {
		st = s.b.bySys[systemOrderKey(p.ExchangeID, p.OrderSysID)]
	}
	if st == nil && (p.FrontID == 0 || p.SessionID == 0) {
		// A few fronts omit the session fields on order callbacks.
		st = s.b.byRef[orderKey{frontID: s.b.frontID, sessionID: s.b.sessionID, orderRef: ref}]
		if st == nil {
			st = s.b.orderStateByRefLocked(ref, p.InstrumentID)
		}
	}
	if st == nil && (ref != "" || strings.TrimSpace(p.OrderSysID) != "") {
		id := "Q-" + systemOrderKey(p.ExchangeID, p.OrderSysID)
		if strings.TrimSpace(p.OrderSysID) == "" {
			id = fmt.Sprintf("Q-%s:%d-%d-%s", p.ExchangeID, p.FrontID, p.SessionID, ref)
		}
		st = &orderState{clientID: id, orderRef: ref, symbol: p.InstrumentID, exchangeID: p.ExchangeID, side: sideFromByte(p.Direction), frontID: p.FrontID, sessionID: p.SessionID}
		s.b.byClient[id] = st
	}
	if st != nil {
		if st.frontID == 0 && st.sessionID == 0 {
			st.frontID, st.sessionID = p.FrontID, p.SessionID
		}
		if p.OrderSysID != "" {
			st.sysID = strings.TrimSpace(p.OrderSysID)
			st.sysIDRaw = p.OrderSysID
			s.b.bySys[systemOrderKey(p.ExchangeID, st.sysID)] = st
		}
		if p.ExchangeID != "" {
			st.exchangeID = strings.TrimSpace(p.ExchangeID)
		}
		s.b.byRef[key] = st
		copyState := *st
		st = &copyState
	}
	s.b.mu.Unlock()
	if st == nil {
		return
	}
	status := orderStatusWithSubmit(p.OrderStatus, p.OrderSubmitStatus)
	reason := st.reason
	if reason == "" {
		reason = p.StatusMsg
	}
	if p.StatusMsg != "" && p.StatusMsg != "CTP:已接受" && status == live.OrderRejected {
		s.b.logError("ctp td: %s 委托被拒：%s", st.clientID, p.StatusMsg)
	}
	offset := st.offset
	if len(p.CombOffsetFlag) > 0 {
		offset = offsetFromByte(p.CombOffsetFlag[0])
	}
	mult := s.b.multiplier(p.InstrumentID)
	s.b.emit(live.BrokerEvent{Type: live.EventOrder, Order: &live.Order{
		ID: st.clientID, OrderRef: st.orderRef, OrderSysID: st.sysID,
		Exchange: st.exchangeID, Symbol: p.InstrumentID, Side: st.side,
		Price: p.LimitPrice * mult, Qty: p.VolumeTotalOriginal, Filled: p.VolumeTraded,
		Status: status, Time: parseTradeTime(p.InsertDate, p.InsertTime), Reason: reason,
		StrategyID: st.strategyID, Offset: offset,
	}})
	if status == live.OrderFilled || status == live.OrderCanceled || status == live.OrderRejected {
		s.b.refresh()
	}
}

func (s *tdSpi) OnRtnTrade(p *zctp.CThostFtdcTradeField) {
	if p == nil {
		return
	}
	ref := strings.TrimSpace(p.OrderRef)
	s.b.mu.Lock()
	st := s.b.bySys[systemOrderKey(p.ExchangeID, p.OrderSysID)]
	if st == nil {
		st = s.b.orderStateByRefLocked(ref, p.InstrumentID)
	}
	clientID := ""
	reason, strategyID := "", ""
	offset := offsetFromByte(p.OffsetFlag)
	if st != nil {
		clientID = st.clientID
		reason, strategyID = st.reason, st.strategyID
	}
	s.b.mu.Unlock()
	if clientID == "" {
		clientID = "Q-" + systemOrderKey(p.ExchangeID, p.OrderSysID)
		if strings.TrimSpace(p.OrderSysID) == "" {
			clientID = "EXT-" + systemOrderKey(p.ExchangeID, ref)
		}
	}
	tradeID := makeTradeID(p.TradingDay, p.TradeDate, p.ExchangeID, p.TradeID, p.Direction,
		ref, p.TradeTime, p.SequenceNo, p.Volume)
	mult := s.b.multiplier(p.InstrumentID)
	t := &live.Fill{
		ID: tradeID, OrderID: clientID, Symbol: p.InstrumentID,
		Exchange: strings.TrimSpace(p.ExchangeID),
		Side:     sideFromByte(p.Direction), Price: p.Price * mult, Qty: p.Volume,
		Time: parseTradeTime(p.TradeDate, p.TradeTime), Reason: reason,
		StrategyID: strategyID, Offset: offset,
	}
	s.b.emit(live.BrokerEvent{Type: live.EventFill, Fill: t})
	s.b.refresh()
}

func (s *tdSpi) OnRspQryInstrument(p *zctp.CThostFtdcInstrumentField, info *zctp.CThostFtdcRspInfoField, reqID int, last bool) {
	if info != nil && info.ErrorID != 0 {
		s.b.mu.Lock()
		exchange := s.b.instrumentReqExchange[reqID]
		s.b.mu.Unlock()
		s.b.logError("ctp td: query instruments %s: %d %s", instrumentExchangeLabel(exchange), info.ErrorID, info.ErrorMsg)
		s.checkSessionLost(info)
		s.b.signalInstrumentDone(reqID)
		return
	}
	if p != nil {
		inst := instrumentFromCTP(p)
		if inst.Symbol != "" && inst.ProductClass != '3' {
			s.b.mu.Lock()
			if s.b.instrumentSeen == nil {
				s.b.instrumentSeen = make(map[string]bool)
			}
			if !s.b.instrumentSeen[inst.Symbol] {
				s.b.instrumentSeen[inst.Symbol] = true
				s.b.instrumentAccum = append(s.b.instrumentAccum, inst)
				if s.b.instrumentRows != nil {
					exchange := strings.TrimSpace(inst.Exchange)
					if exchange == "" {
						exchange = s.b.instrumentReqExchange[reqID]
					}
					if exchange != "" {
						s.b.instrumentRows[exchange]++
					}
				}
			}
			s.b.mu.Unlock()
		}
	}
	if last {
		s.b.mu.Lock()
		if s.b.instrumentComplete == nil {
			s.b.instrumentComplete = make(map[string]bool)
		}
		exchange := s.b.instrumentReqExchange[reqID]
		if exchange == "" {
			// The unrestricted query covers every exchange. Only mark the
			// ones that actually produced rows: a front that caps the
			// response can still leave some exchanges empty.
			s.b.instrumentComplete[""] = true
			for _, ex := range instrumentExchanges {
				if s.b.instrumentRows[ex] > 0 {
					s.b.instrumentComplete[ex] = true
				}
			}
		} else if s.b.instrumentRows[exchange] > 0 {
			// Every CTP exchange has listed futures. An empty successful
			// answer usually means the front dropped the request rather than
			// that the exchange has no contracts, so keep it for a retry.
			s.b.instrumentComplete[exchange] = true
		}
		s.b.mu.Unlock()
		s.b.publishInstruments()
		s.b.signalInstrumentDone(reqID)
	}
}

func ctpSymbolKey(symbol string) string {
	return strings.ToUpper(strings.TrimSpace(symbol))
}

func (b *Broker) findSymbolLocked(symbol string) (string, Symbol) {
	key := ctpSymbolKey(symbol)
	if s, ok := b.symbols[key]; ok {
		return key, s
	}
	raw := strings.TrimSpace(symbol)
	if s, ok := b.symbols[raw]; ok {
		return raw, s
	}
	for k, s := range b.symbols {
		if strings.EqualFold(k, key) {
			return k, s
		}
	}
	return key, Symbol{}
}

// ctpText guards against a field that arrived as raw GBK instead of the
// wrapper's usual UTF-8 conversion. Invalid UTF-8 is decoded as GBK once.
func ctpText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || utf8.ValidString(s) {
		return s
	}
	if fixed, err := zctp.GbkToUtf8(s); err == nil {
		return strings.TrimSpace(fixed)
	}
	return s
}

func instrumentFromCTP(p *zctp.CThostFtdcInstrumentField) live.Instrument {
	tickSize := p.PriceTick
	if !validPositive(tickSize) {
		tickSize = 0
	}
	longRate := p.LongMarginRatio
	if !validNum(longRate) {
		longRate = 0
	}
	shortRate := p.ShortMarginRatio
	if !validNum(shortRate) {
		shortRate = 0
	}
	return live.Instrument{
		Symbol:          strings.TrimSpace(p.InstrumentID),
		Name:            ctpText(p.InstrumentName),
		Exchange:        strings.TrimSpace(p.ExchangeID),
		ProductID:       strings.TrimSpace(p.ProductID),
		ProductClass:    p.ProductClass,
		Multiplier:      float64(p.VolumeMultiple),
		TickSize:        tickSize,
		LongMarginRate:  longRate,
		ShortMarginRate: shortRate,
		IsTrading:       p.IsTrading != 0,
	}
}

func (s *tdSpi) OnRspQryOrder(p *zctp.CThostFtdcOrderField, info *zctp.CThostFtdcRspInfoField, reqID int, last bool) {
	if info != nil && info.ErrorID != 0 {
		s.b.logError("ctp td: query orders: %d %s", info.ErrorID, info.ErrorMsg)
		s.checkSessionLost(info)
		s.b.signalOrderDone(reqID)
		return
	}
	if p != nil {
		symbol := strings.TrimSpace(p.InstrumentID)
		sysID := strings.TrimSpace(p.OrderSysID)
		orderRef := strings.TrimSpace(p.OrderRef)
		orderDay := strings.TrimSpace(p.TradingDay)
		if !s.b.acceptTradingDay(orderDay) {
			// CTP may retain previous-day rows; only merge today's.
			if last {
				s.emitOrderSync(reqID)
			}
			return
		}
		id := sysID
		if id == "" {
			// OrderRef alone is not unique across sessions; include the
			// front/session so two reboots cannot merge two different orders.
			id = fmt.Sprintf("%d-%d-%s", p.FrontID, p.SessionID, orderRef)
		}
		if symbol != "" && id != "" {
			side := sideFromByte(p.Direction)
			offset := live.OffsetOpen
			if len(p.CombOffsetFlag) > 0 {
				offset = offsetFromByte(p.CombOffsetFlag[0])
			}
			reason := strings.TrimSpace(p.StatusMsg)
			if reason == "" {
				reason = "查询"
			}
			exchange := strings.TrimSpace(p.ExchangeID)
			strategyID := ""
			s.b.mu.Lock()
			_, info := s.b.findSymbolLocked(symbol)
			if exchange == "" {
				exchange = info.Exchange
			}
			mult := info.Multiplier
			if mult <= 0 {
				mult = 1
			}
			key := orderKey{frontID: p.FrontID, sessionID: p.SessionID, orderRef: orderRef}
			st := s.b.byRef[key]
			if st == nil {
				st = s.b.bySys[systemOrderKey(exchange, sysID)]
			}
			if st != nil {
				id = st.clientID
				strategyID = st.strategyID
				if p.FrontID != 0 || p.SessionID != 0 {
					st.frontID, st.sessionID = p.FrontID, p.SessionID
				}
				st.offset, st.price, st.qty = offset, p.LimitPrice, p.VolumeTotalOriginal
				// Keep the local strategy/manual reason; a periodic query
				// otherwise overwrites it with the generic "查询" label.
				if st.reason != "" {
					reason = st.reason
				} else {
					st.reason = reason
				}
				if sysID != "" {
					st.sysID = sysID
				}
				st.exchangeID = exchange
			} else {
				id = "Q-" + systemOrderKey(exchange, id)
				st = &orderState{
					clientID: id, orderRef: orderRef, sysID: sysID,
					sysIDRaw: p.OrderSysID, exchangeID: exchange, symbol: symbol,
					side: side, offset: offset, price: p.LimitPrice,
					qty: p.VolumeTotalOriginal, reason: reason,
					frontID: p.FrontID, sessionID: p.SessionID,
				}
				s.b.byClient[id] = st
			}
			if orderRef != "" {
				s.b.byRef[key] = st
			}
			if sysID != "" {
				s.b.bySys[systemOrderKey(exchange, sysID)] = st
			}
			s.b.orderSeen[id] = true
			s.b.mu.Unlock()
			s.b.emit(live.BrokerEvent{Type: live.EventOrder, Order: &live.Order{
				ID: id, OrderRef: orderRef, OrderSysID: sysID, Exchange: exchange,
				Symbol: symbol, Side: side, Price: p.LimitPrice * mult,
				Qty: p.VolumeTotalOriginal, Filled: p.VolumeTraded,
				Status: orderStatusWithSubmit(p.OrderStatus, p.OrderSubmitStatus), Offset: offset,
				Time: tradeTime(p.InsertDate, p.InsertTime), Reason: reason,
				StrategyID: strategyID,
			}})
		}
	}
	if last {
		s.emitOrderSync(reqID)
	}
}

func (s *tdSpi) emitOrderSync(reqID int) {
	s.b.mu.Lock()
	if reqID != s.b.orderQueryID {
		s.b.mu.Unlock()
		return
	}
	keys := make([]string, 0, len(s.b.orderSeen))
	for key := range s.b.orderSeen {
		keys = append(keys, key)
	}
	at := s.b.orderQueryAt
	s.b.mu.Unlock()
	s.b.emit(live.BrokerEvent{Type: live.EventOrdersSynced, OrderKeys: keys, SyncedAt: at})
	s.b.signalOrderDone(reqID)
}

func (s *tdSpi) OnRspQryTrade(p *zctp.CThostFtdcTradeField, info *zctp.CThostFtdcRspInfoField, reqID int, last bool) {
	if info != nil && info.ErrorID != 0 {
		s.b.logError("ctp td: query trades: %d %s", info.ErrorID, info.ErrorMsg)
		s.checkSessionLost(info)
		s.b.signalTradeDone(reqID)
		return
	}
	s.b.mu.Lock()
	current := s.b.tradeQueryID
	s.b.mu.Unlock()
	if reqID != current {
		return
	}
	if p != nil {
		symbol := strings.TrimSpace(p.InstrumentID)
		tradingDay := strings.TrimSpace(p.TradingDay)
		if !s.b.acceptTradingDay(tradingDay) {
			if last {
				s.b.signalTradeDone(reqID)
			}
			return
		}
		ref := strings.TrimSpace(p.OrderRef)
		clientID := ""
		strategyID := ""
		reason := "查询成交"
		s.b.mu.Lock()
		st := s.b.bySys[systemOrderKey(p.ExchangeID, p.OrderSysID)]
		if st == nil {
			st = s.b.orderStateByRefLocked(ref, symbol)
		}
		if st != nil {
			clientID, strategyID = st.clientID, st.strategyID
			if st.reason != "" {
				reason = st.reason
			}
		}
		s.b.mu.Unlock()
		if clientID == "" {
			clientID = "Q-" + systemOrderKey(p.ExchangeID, p.OrderSysID)
			if strings.TrimSpace(p.OrderSysID) == "" {
				clientID = "EXT-" + systemOrderKey(p.ExchangeID, ref)
			}
		}
		tradeID := makeTradeID(p.TradingDay, p.TradeDate, p.ExchangeID, p.TradeID, p.Direction,
			ref, p.TradeTime, p.SequenceNo, p.Volume)
		mult := s.b.multiplier(symbol)
		t := live.Fill{
			ID: tradeID, OrderID: clientID, Symbol: symbol,
			Exchange: strings.TrimSpace(p.ExchangeID),
			Side:     sideFromByte(p.Direction), Price: p.Price * mult, Qty: p.Volume,
			Time:   parseTradeTime(p.TradeDate, p.TradeTime),
			Reason: reason, StrategyID: strategyID,
			Offset: offsetFromByte(p.OffsetFlag),
		}
		s.b.mu.Lock()
		s.b.tradeAccum = append(s.b.tradeAccum, t)
		s.b.mu.Unlock()
	}
	if last {
		s.b.mu.Lock()
		out := append([]live.Fill(nil), s.b.tradeAccum...)
		s.b.tradeAccum = s.b.tradeAccum[:0]
		s.b.mu.Unlock()
		s.b.emit(live.BrokerEvent{Type: live.EventFills, Fills: out})
		s.b.signalTradeDone(reqID)
	}
}

func (s *tdSpi) OnRspQryInvestorPosition(p *zctp.CThostFtdcInvestorPositionField, info *zctp.CThostFtdcRspInfoField, reqID int, last bool) {
	if info != nil && info.ErrorID != 0 {
		s.b.logError("ctp td: query position: %d %s", info.ErrorID, info.ErrorMsg)
		s.checkSessionLost(info)
		s.b.signalPosDone(reqID)
		return
	}
	var pos live.BrokerPosition
	var ok bool
	if p != nil {
		pos, ok = s.positionFromCTP(p)
	}
	s.b.mu.Lock()
	if reqID != s.b.posQueryID {
		s.b.mu.Unlock()
		return
	}
	if ok {
		s.b.posAccum = append(s.b.posAccum, pos)
	}
	if !last {
		s.b.mu.Unlock()
		return
	}
	out := append([]live.BrokerPosition(nil), s.b.posAccum...)
	s.b.posAccum = s.b.posAccum[:0]
	at := s.b.posQueryAt
	day, _ := strconv.Atoi(s.b.tradingDay)
	responseAt := time.Now()
	s.b.mu.Unlock()
	s.b.emit(live.BrokerEvent{
		Type: live.EventPositions, Positions: out, SyncedAt: at, PositionResponseAt: responseAt, PositionDay: day,
	})
	s.b.signalPosDone(reqID)
	s.b.markPositionsReady()
}

// inferMultiplier recovers the contract multiplier from PositionCost when
// the instrument catalog has not loaded yet. Common Chinese futures
// multipliers are small integers; a 5% tolerance covers a position opened
// near settlement while still rejecting implausible ratios.
func inferMultiplier(cost float64, position int, preSettlement float64) float64 {
	if cost <= 0 || position <= 0 || preSettlement <= 0 {
		return 0
	}
	raw := cost / (float64(position) * preSettlement)
	for _, candidate := range []float64{1, 5, 10, 15, 20, 25, 50, 100, 200, 300, 1000, 10000} {
		if math.Abs(raw-candidate) <= candidate*0.05 {
			return candidate
		}
	}
	return 0
}

func (s *tdSpi) positionFromCTP(p *zctp.CThostFtdcInvestorPositionField) (live.BrokerPosition, bool) {
	symbol := strings.TrimSpace(p.InstrumentID)
	if symbol == "" || p.Position <= 0 {
		return live.BrokerPosition{}, false
	}
	// Exchanges may return an extra combination-position row after the close,
	// in addition to the single-leg rows. Counting both would double the
	// position; the single-leg rows are the ones that can be closed.
	if p.CombPosition > 0 {
		return live.BrokerPosition{}, false
	}
	cfg := s.b.symbolInfo(symbol)
	positionCost := p.PositionCost
	if !validPositive(positionCost) {
		positionCost = 0
	}
	openCost := p.OpenCost
	if !validPositive(openCost) {
		openCost = 0
	}
	preSettlement := p.PreSettlementPrice
	if !validPositive(preSettlement) {
		preSettlement = 0
	}
	costForMultiplier := positionCost
	if costForMultiplier <= 0 {
		costForMultiplier = openCost
	}
	knownMultiplier := cfg.Multiplier > 0
	mult := cfg.Multiplier
	if inferred := inferMultiplier(costForMultiplier, p.Position, preSettlement); inferred > 0 &&
		(!knownMultiplier || math.Abs(mult-inferred) > 0.01) {
		mult = inferred
		knownMultiplier = true
	}
	if mult <= 0 {
		mult = 1
	}
	// PositionCost uses the previous settlement for yesterday positions;
	// OpenCost keeps the real entry price. The chart's average, default
	// stop distance and local PnL should use the entry price.
	avgCost := openCost
	if avgCost <= 0 {
		avgCost = positionCost
	}
	avg := 0.0
	if avgCost > 0 && p.Position > 0 {
		// PositionCost/OpenCost 是整笔持仓的金额（已含乘数）；除以手数就是
		// moon 的每手名义价（原始价 × 乘数）。
		avg = avgCost / float64(p.Position)
	}
	if avg <= 0 || !validPositive(avg) {
		avg = preSettlement * mult
	}
	realized := 0.0
	if v, ok := finiteNum(p.CloseProfit); ok {
		realized = v
	}
	unrealized := 0.0
	if v, ok := finiteNum(p.PositionProfit); ok {
		unrealized = v
	}
	pos := live.BrokerPosition{
		Symbol: symbol, Multiplier: mult,
		LongFrozen: p.LongFrozen, ShortFrozen: p.ShortFrozen,
		Realized: realized, Unrealized: unrealized,
	}
	// YdPosition is static: it is the position at the start of the trading
	// day and does not decrease when yesterday positions are closed. The
	// actual remaining yesterday leg is Position - TodayPosition.
	switch p.PosiDirection {
	case '2': // long
		pos.LongQty = p.Position
		pos.LongToday = p.TodayPosition
		pos.LongYd = p.Position - p.TodayPosition
		if pos.LongYd < 0 {
			pos.LongYd = 0
		}
		pos.LongAvg = avg
	case '3': // short
		pos.ShortQty = p.Position
		pos.ShortToday = p.TodayPosition
		pos.ShortYd = p.Position - p.TodayPosition
		if pos.ShortYd < 0 {
			pos.ShortYd = 0
		}
		pos.ShortAvg = avg
	default:
		return live.BrokerPosition{}, false
	}
	return pos, true
}

// accountFromCTP converts the CTP account row. DayPnL must exclude deposits
// and withdrawals; otherwise a cash transfer can look like a trading loss and
// trip the daily-loss risk limit.
func accountFromCTP(p *zctp.CThostFtdcTradingAccountField) *live.Account {
	dayStart := p.PreBalance
	if !validPositive(dayStart) {
		dayStart = p.Balance
	}
	if !validPositive(dayStart) {
		dayStart = 0
	}
	balance := p.Balance
	if !validNum(balance) {
		balance = dayStart
	}
	available := p.Available
	if !validNum(available) {
		available = 0
	}
	margin := p.CurrMargin
	if !validNum(margin) {
		margin = 0
	}
	commission := p.Commission
	if !validNum(commission) {
		commission = 0
	}
	realized := 0.0
	if v, ok := finiteNum(p.CloseProfit); ok {
		realized = v
	}
	unrealized := 0.0
	if v, ok := finiteNum(p.PositionProfit); ok {
		unrealized = v
	}
	deposit, withdraw := p.Deposit, p.Withdraw
	if !validNum(deposit) {
		deposit = 0
	}
	if !validNum(withdraw) {
		withdraw = 0
	}
	return &live.Account{
		InitialBalance: dayStart,
		Balance:        balance,
		Equity:         balance,
		Available:      available,
		Margin:         margin,
		Realized:       realized,
		Unrealized:     unrealized,
		Commission:     commission,
		DayStartEquity: dayStart,
		DayPnL:         balance - dayStart - deposit + withdraw,
	}
}

func (s *tdSpi) OnRspQryTradingAccount(p *zctp.CThostFtdcTradingAccountField, info *zctp.CThostFtdcRspInfoField, reqID int, last bool) {
	if info != nil && info.ErrorID != 0 {
		s.b.logError("ctp td: query account: %d %s", info.ErrorID, info.ErrorMsg)
		s.checkSessionLost(info)
		s.b.signalAccountDone(reqID)
		return
	}
	s.b.mu.Lock()
	current := s.b.accountQueryID
	s.b.mu.Unlock()
	if reqID != current {
		return
	}
	if p == nil {
		if last {
			s.b.signalAccountDone(reqID)
		}
		return
	}
	acct := accountFromCTP(p)
	s.b.emit(live.BrokerEvent{Type: live.EventAccount, Account: acct})
	s.b.markAccountReady()
	if last {
		s.b.signalAccountDone(reqID)
	}
}

func directionByte(side live.Side) byte {
	if side == live.Sell {
		return '1'
	}
	return '0'
}

func sideFromByte(b byte) live.Side {
	if b == '1' {
		return live.Sell
	}
	return live.Buy
}

func offsetFlag(o live.Offset) string {
	switch o {
	case live.OffsetCloseToday:
		return "3"
	case live.OffsetCloseYesterday:
		return "4"
	case live.OffsetClose:
		return "1"
	default:
		return "0"
	}
}

func offsetFromByte(b byte) live.Offset {
	switch b {
	case '1', '2', '5', '6':
		return live.OffsetClose
	case '3':
		return live.OffsetCloseToday
	case '4':
		return live.OffsetCloseYesterday
	default:
		return live.OffsetOpen
	}
}

func orderStatus(b byte) string {
	switch b {
	case '0':
		return live.OrderFilled
	case '1':
		// Partially filled and still in the queue.
		return live.OrderPartial
	case '2':
		// Partially filled but no longer in the queue; the remainder will
		// not fill unless it is re-submitted.
		return live.OrderCanceled
	case '3':
		return live.OrderWorking
	case '4':
		// No trade and not in the queue.
		return live.OrderRejected
	case '5':
		return live.OrderCanceled
	default:
		return live.OrderWorking
	}
}

// orderStatusWithSubmit distinguishes an exchange rejection (Canceled status
// plus InsertRejected submit status) from a user/exchange cancellation.
func orderStatusWithSubmit(status, submit byte) string {
	if status == '5' && submit == '4' {
		return live.OrderRejected
	}
	return orderStatus(status)
}

// makeTradeID builds the local trade key. CTP's TradeID alone is not enough:
// exchanges can use the same number for the two sides of a trade, and the
// direction is part of the trade's identity. ExchangeID is included when
// available, matching the official recommendation.
func makeTradeID(day, date, exchange, tradeID string, direction byte, ref, tm string, seq, volume int) string {
	tradeID = strings.TrimSpace(tradeID)
	if tradeID == "" {
		tradeID = fmt.Sprintf("%s-%s-%d-%d", ref, strings.TrimSpace(tm), seq, volume)
	}
	if day = strings.TrimSpace(day); day == "" {
		day = strings.TrimSpace(date)
	}
	dir := string(direction)
	exchange = strings.TrimSpace(exchange)
	id := tradeID + "-" + dir
	if exchange != "" {
		id = exchange + "-" + tradeID + "-" + dir
	}
	if day != "" {
		return day + "-" + id
	}
	return id
}

func tradeTime(date, tm string) time.Time {
	if t := parseTradeTime(date, tm); !t.IsZero() {
		return t
	}
	return time.Now()
}

// Leave an unknown execution time unset so position reconciliation can
// distinguish it from a fill known to have occurred after a snapshot.
func parseTradeTime(date, tm string) time.Time {
	date = strings.TrimSpace(date)
	tm = strings.TrimSpace(tm)
	if date == "" || tm == "" {
		return time.Time{}
	}
	loc := time.FixedZone("CST", 8*3600)
	if t, err := time.ParseInLocation("20060102 15:04:05", date+" "+tm, loc); err == nil {
		return t
	}
	return time.Time{}
}
