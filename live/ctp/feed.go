//go:build cgo

package ctp

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	zctp "github.com/ztrade/ctp"

	"github.com/ztrade/moon/core"
	live "github.com/ztrade/moon/live"
)

const subscribeBatchSize = 100

// Feed 是 CTP 行情适配器（MD）。一个 Feed 拥有一个 MdApi 实例。
type Feed struct {
	cfg    Config
	byID   map[string]Symbol
	subs   []string
	api    *zctp.CThostFtdcMdApi
	spi    *mdSpi
	out    chan<- live.Tick
	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	subMu      sync.Mutex
	connected  bool
	loggedIn   bool
	closed     bool
	started    bool
	seen       map[string]bool
	subscribed map[string]bool
	desired    map[string]bool
	subFailed  map[string]bool
	feedEvents chan live.FeedEvent
	loginCh    chan error
}

func (f *Feed) RegisterLiveSymbol(ls live.LiveSymbol) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := strings.TrimSpace(ls.Symbol)
	if id == "" {
		id = ls.Contract
	}
	if id != "" {
		f.byID[ctpSymbolKey(id)] = Symbol{ID: id, Multiplier: ls.Spec.Effective(ls.Contract).Mult}
	}
}

func (f *Feed) lookupSymbol(symbol string) (Symbol, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	symbol = strings.TrimSpace(symbol)
	if s, ok := f.byID[ctpSymbolKey(symbol)]; ok {
		return s, true
	}
	for k, s := range f.byID {
		if strings.EqualFold(k, symbol) {
			return s, true
		}
	}
	code := strings.TrimRight(symbol, "0123456789")
	if spec, ok := core.LookupSpec(code); ok {
		return Symbol{ID: symbol, Multiplier: spec.Effective(symbol).Mult}, true
	}
	return Symbol{}, false
}

// NewFeed 创建 CTP 行情源。价格在推送前按合约乘数转换为每手名义价。
func NewFeed(cfg Config, symbols []Symbol) *Feed {
	f := &Feed{
		cfg:        cfg,
		byID:       make(map[string]Symbol, len(symbols)),
		seen:       make(map[string]bool, len(symbols)),
		subscribed: make(map[string]bool),
		desired:    make(map[string]bool),
		subFailed:  make(map[string]bool),
		feedEvents: make(chan live.FeedEvent, 4096),
		subs:       make([]string, 0, len(cfg.Symbols)+len(symbols)),
	}
	for _, s := range symbols {
		f.byID[ctpSymbolKey(s.ID)] = s
	}
	if len(cfg.Symbols) > 0 {
		for _, s := range cfg.Symbols {
			if s = strings.TrimSpace(s); s != "" {
				f.subs = append(f.subs, s)
				f.subscribed[s] = true
				f.desired[s] = true
			}
		}
	} else {
		for _, s := range symbols {
			if s.ID == "" {
				continue
			}
			f.subs = append(f.subs, s.ID)
			f.subscribed[s.ID] = true
			f.desired[s.ID] = true
		}
	}
	return f
}

func (f *Feed) Name() string { return "CTP 行情" }

// FeedEvents 实现 live.FeedEventSource，报告异步订阅失败/恢复。
func (f *Feed) FeedEvents() <-chan live.FeedEvent { return f.feedEvents }

func (f *Feed) emitFeedEvent(ev live.FeedEvent) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	select {
	case f.feedEvents <- ev:
	default:
		log.Printf("ctp md: feed event channel full, dropped: %+v", ev)
	}
}

// Status 实现 live.StatusFeed。
func (f *Feed) Status() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false, "已关闭"
	}
	if f.connected && f.loggedIn {
		return true, "已登录"
	}
	if f.connected {
		return false, "已连接，等待登录"
	}
	return false, "未连接"
}

// Subscribe 实现 live.FeedSubscriber。对已订阅合约幂等；同步订阅失败或柜台
// 异步拒绝会从 subscribed 中回滚，调用方重试 Subscribe 即可重新发起（desired
// 集合保留，连接重建时仍会全量重订阅）。
func (f *Feed) Subscribe(symbols []string) error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return fmt.Errorf("ctp md: feed is closed")
	}
	send := make([]string, 0, len(symbols))
	seen := make(map[string]bool, len(symbols))
	for _, symbol := range symbols {
		symbol = strings.TrimSpace(symbol)
		if symbol == "" || seen[symbol] {
			continue
		}
		seen[symbol] = true
		if f.subscribed[symbol] {
			continue
		}
		f.subscribed[symbol] = true
		if !f.desired[symbol] {
			f.desired[symbol] = true
			f.subs = append(f.subs, symbol)
		}
		send = append(send, symbol)
	}
	api := f.api
	loggedIn := f.loggedIn
	f.mu.Unlock()
	if len(send) == 0 || api == nil || !loggedIn {
		return nil
	}

	f.subMu.Lock()
	var err error
	for start := 0; start < len(send); start += subscribeBatchSize {
		end := min(start+subscribeBatchSize, len(send))
		if ret := api.SubscribeMarketData(send[start:end]); ret != 0 {
			err = fmt.Errorf("SubscribeMarketData returned %d for %d instruments", ret, end-start)
			failed := append([]string(nil), send[start:]...)
			f.mu.Lock()
			for _, symbol := range failed {
				delete(f.subscribed, symbol)
				f.subFailed[symbol] = true
			}
			f.mu.Unlock()
			for _, symbol := range failed {
				f.emitFeedEvent(live.FeedEvent{Symbol: symbol, OK: false, Message: err.Error()})
			}
			break
		}
		if end < len(send) {
			time.Sleep(20 * time.Millisecond)
		}
	}
	f.subMu.Unlock()
	if err != nil {
		log.Printf("ctp md: subscribe %v failed: %v", send, err)
		return err
	}
	log.Printf("ctp md: subscribe requested: %v", send)
	return nil
}

// Start 连接行情前置、登录并订阅合约。CTP API 内部负责断线重连。
// 启动失败会清理本次尝试的 API 并复位 started，允许同一 Feed 重试。
func (f *Feed) Start(ctx context.Context, out chan<- live.Tick) error {
	f.mu.Lock()
	if f.started {
		if !f.closed && f.ctx != nil && f.ctx.Err() == nil {
			f.mu.Unlock()
			return nil
		}
		oldAPI := f.api
		oldCancel := f.cancel
		f.api = nil
		f.spi = nil
		f.started = false
		f.mu.Unlock()
		if oldCancel != nil {
			oldCancel()
		}
		if oldAPI != nil {
			oldAPI.Release()
		}
		f.mu.Lock()
	}
	if f.closed {
		f.mu.Unlock()
		return fmt.Errorf("ctp md: feed is closed")
	}
	engCtx, cancel := context.WithCancel(ctx)
	loginCh := make(chan error, 1)
	f.started = true
	f.ctx, f.cancel = engCtx, cancel
	f.out = out
	f.loginCh = loginCh
	f.connected = false
	f.loggedIn = false
	f.mu.Unlock()

	fail := func(err error) error {
		f.mu.Lock()
		api := f.api
		f.api = nil
		f.spi = nil
		f.out = nil
		f.ctx = nil
		f.loginCh = nil
		cancelFn := f.cancel
		f.cancel = nil
		f.started = false
		f.closed = false
		f.connected = false
		f.loggedIn = false
		f.mu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
		if api != nil {
			api.Release()
		}
		return err
	}

	flowPath := f.cfg.MDFlowPath()
	if dir := filepath.Dir(flowPath); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fail(fmt.Errorf("ctp: create flow dir %s: %w", dir, err))
		}
	}

	api := zctp.MdCreateFtdcMdApi(flowPath, f.cfg.UseUDP, f.cfg.Multicast, f.cfg.Production)
	spi := &mdSpi{CThostFtdcMdSpiBase: &zctp.CThostFtdcMdSpiBase{}, f: f}
	api.RegisterSpi(spi)
	for _, front := range splitFronts(f.cfg.MDFront) {
		api.RegisterFront(front)
	}
	f.mu.Lock()
	f.api = api
	f.spi = spi
	f.mu.Unlock()
	go api.Init()

	log.Printf("ctp md: connecting to %s, broker=%s user=%s production=%v", f.cfg.MDFront, f.cfg.BrokerID, f.cfg.UserID, f.cfg.Production)
	select {
	case err := <-loginCh:
		if err != nil {
			return fail(err)
		}
		return nil
	case <-time.After(15 * time.Second):
		return fail(fmt.Errorf("ctp md: login timeout after 15s (check md_front, broker_id, user_id, password and network)"))
	case <-ctx.Done():
		return fail(ctx.Err())
	}
}

func (f *Feed) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	f.started = false
	api := f.api
	f.api = nil
	f.spi = nil
	f.out = nil
	cancelFn := f.cancel
	f.cancel = nil
	f.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	if api != nil {
		api.Release()
	}
	return nil
}

func (f *Feed) subscribe() {
	f.mu.Lock()
	api := f.api
	subs := append([]string(nil), f.subs...)
	f.mu.Unlock()
	if api == nil || len(subs) == 0 {
		return
	}
	go func() {
		f.subMu.Lock()
		var err error
		for start := 0; start < len(subs); start += subscribeBatchSize {
			end := min(start+subscribeBatchSize, len(subs))
			if ret := api.SubscribeMarketData(subs[start:end]); ret != 0 {
				err = fmt.Errorf("SubscribeMarketData returned %d for %d instruments", ret, end-start)
				failed := append([]string(nil), subs[start:]...)
				f.mu.Lock()
				for _, symbol := range failed {
					delete(f.subscribed, symbol)
					f.subFailed[symbol] = true
				}
				f.mu.Unlock()
				for _, symbol := range failed {
					f.emitFeedEvent(live.FeedEvent{Symbol: symbol, OK: false, Message: err.Error()})
				}
				break
			}
			if end < len(subs) {
				time.Sleep(20 * time.Millisecond)
			}
		}
		f.subMu.Unlock()
		if err != nil {
			log.Printf("ctp md: subscribe failed: %v", err)
			return
		}
		log.Printf("ctp md: subscribed %d instruments", len(subs))
	}()
}

func (f *Feed) signalLogin(err error) {
	f.mu.Lock()
	ch := f.loginCh
	f.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- err:
	default:
	}
}

func (f *Feed) emit(t live.Tick) {
	f.mu.Lock()
	out := f.out
	closed := f.closed
	f.mu.Unlock()
	if closed || out == nil {
		return
	}
	// 不阻塞 CTP 回调线程：通道满时丢弃快照比卡死行情更安全。
	select {
	case out <- t:
	default:
	}
}

type mdSpi struct {
	*zctp.CThostFtdcMdSpiBase
	f *Feed
}

func (s *mdSpi) OnFrontConnected() {
	s.f.mu.Lock()
	s.f.connected = true
	s.f.loggedIn = false
	api := s.f.api
	s.f.mu.Unlock()
	log.Printf("ctp md: front connected")
	if api == nil {
		return
	}
	req := &zctp.CThostFtdcReqUserLoginField{
		BrokerID:             s.f.cfg.BrokerID,
		UserID:               s.f.cfg.UserID,
		Password:             s.f.cfg.Password,
		UserProductInfo:      s.f.cfg.UserProductInfo,
		InterfaceProductInfo: s.f.cfg.InterfaceProductInfo,
	}
	if ret := api.ReqUserLogin(req, 0); ret != 0 {
		err := fmt.Errorf("ctp md: ReqUserLogin returned %d", ret)
		log.Printf("%v", err)
		s.f.signalLogin(err)
	}
}

func (s *mdSpi) OnFrontDisconnected(reason int) {
	s.f.mu.Lock()
	s.f.connected = false
	s.f.loggedIn = false
	s.f.mu.Unlock()
	log.Printf("ctp md: front disconnected, reason=%d (the CTP API will try to reconnect)", reason)
}

func (s *mdSpi) OnHeartBeatWarning(lapse int) {
	log.Printf("ctp md: heartbeat warning, lapse=%d", lapse)
}

func (s *mdSpi) OnRspUserLogin(p *zctp.CThostFtdcRspUserLoginField, info *zctp.CThostFtdcRspInfoField, _ int, _ bool) {
	if info != nil && info.ErrorID != 0 {
		err := fmt.Errorf("ctp md: login rejected: %d %s", info.ErrorID, info.ErrorMsg)
		log.Printf("%v", err)
		s.f.signalLogin(err)
		return
	}
	s.f.mu.Lock()
	s.f.loggedIn = true
	s.f.mu.Unlock()
	log.Printf("ctp md: login ok")
	s.f.signalLogin(nil)
	s.f.subscribe()
}

func (s *mdSpi) OnRspError(info *zctp.CThostFtdcRspInfoField, _ int, _ bool) {
	if info != nil {
		log.Printf("ctp md: error %d %s", info.ErrorID, info.ErrorMsg)
	}
}

func (s *mdSpi) OnRspSubMarketData(p *zctp.CThostFtdcSpecificInstrumentField, info *zctp.CThostFtdcRspInfoField, _ int, _ bool) {
	symbol := ""
	if p != nil {
		symbol = strings.TrimSpace(p.InstrumentID)
	}
	if info != nil && info.ErrorID != 0 {
		if symbol != "" {
			// 异步拒绝也回滚 subscribed（desired 保留），交给引擎重试/监控。
			s.f.mu.Lock()
			delete(s.f.subscribed, symbol)
			s.f.subFailed[symbol] = true
			s.f.mu.Unlock()
			s.f.emitFeedEvent(live.FeedEvent{
				Symbol: symbol, OK: false,
				Message: fmt.Sprintf("%d %s", info.ErrorID, info.ErrorMsg),
			})
		}
		log.Printf("ctp md: subscribe %s failed: %d %s", symbol, info.ErrorID, info.ErrorMsg)
		return
	}
	if symbol == "" {
		return
	}
	s.f.mu.Lock()
	wasFailed := s.f.subFailed[symbol]
	if wasFailed {
		delete(s.f.subFailed, symbol)
		s.f.subscribed[symbol] = true
	}
	s.f.mu.Unlock()
	if wasFailed {
		s.f.emitFeedEvent(live.FeedEvent{Symbol: symbol, OK: true})
	}
}

func (s *mdSpi) OnRtnDepthMarketData(d *zctp.CThostFtdcDepthMarketDataField) {
	if d == nil {
		return
	}
	rawSymbol := strings.TrimSpace(d.InstrumentID)
	if rawSymbol == "" {
		return
	}
	meta, ok := s.f.lookupSymbol(rawSymbol)
	symbol := rawSymbol
	if ok && strings.TrimSpace(meta.ID) != "" {
		symbol = strings.TrimSpace(meta.ID)
	}
	if !ok || meta.Multiplier <= 0 {
		s.f.emitFeedEvent(live.FeedEvent{Symbol: symbol, OK: false, Message: "missing contract multiplier"})
		return
	}
	mult := meta.Multiplier
	last := d.LastPrice
	if !validPrice(last) {
		last = d.PreClosePrice
	}
	if !validPrice(last) {
		return
	}
	tradingDay := strings.TrimSpace(d.TradingDay)

	now := time.Now()
	tickTime := ctpTimeAt(now, d.UpdateTime, d.UpdateMillisec)
	// 过滤非交易时段的静态快照/旧夜盘回放，避免误触止损或造出假 bar。
	if !freshTickTime(now, tickTime) || globalNoTradeTime(tickTime) {
		return
	}
	upper, lower := 0.0, 0.0
	if validPrice(d.UpperLimitPrice) {
		upper = d.UpperLimitPrice * mult
	}
	if validPrice(d.LowerLimitPrice) {
		lower = d.LowerLimitPrice * mult
	}
	tick := live.Tick{
		Symbol:     symbol,
		Ts:         float64(tickTime.UnixNano()) / 1e9,
		Last:       last * mult,
		Volume:     float64(d.Volume),
		TradingDay: tradingDay,
		UpperLimit: upper,
		LowerLimit: lower,
	}
	bidPx := []float64{d.BidPrice1, d.BidPrice2, d.BidPrice3, d.BidPrice4, d.BidPrice5}
	bidVol := []int{d.BidVolume1, d.BidVolume2, d.BidVolume3, d.BidVolume4, d.BidVolume5}
	askPx := []float64{d.AskPrice1, d.AskPrice2, d.AskPrice3, d.AskPrice4, d.AskPrice5}
	askVol := []int{d.AskVolume1, d.AskVolume2, d.AskVolume3, d.AskVolume4, d.AskVolume5}
	for i := 0; i < 5; i++ {
		if validPrice(bidPx[i]) {
			tick.Bids[i] = live.Level{Px: bidPx[i] * mult, Vol: float64(bidVol[i])}
		}
		if validPrice(askPx[i]) {
			tick.Asks[i] = live.Level{Px: askPx[i] * mult, Vol: float64(askVol[i])}
		}
	}
	if tick.Bids[0].Px <= 0 {
		tick.Bids[0] = live.Level{Px: tick.Last, Vol: float64(d.BidVolume1)}
	}
	if tick.Asks[0].Px <= 0 {
		tick.Asks[0] = live.Level{Px: tick.Last, Vol: float64(d.AskVolume1)}
	}

	s.f.mu.Lock()
	first := !s.f.seen[symbol]
	s.f.seen[symbol] = true
	s.f.mu.Unlock()
	if first {
		log.Printf("ctp md: first tick %s last=%.2f bid=%.2f ask=%.2f volume=%d time=%s",
			symbol, tick.Last, tick.Bids[0].Px, tick.Asks[0].Px, d.Volume, tickTime.Format("15:04:05"))
	}
	s.f.emit(tick)
}

// freshTickTime 过滤过期/来自未来时钟的快照。
func freshTickTime(now, tick time.Time) bool {
	if tick.IsZero() {
		return false
	}
	age := now.Sub(tick)
	return age <= 10*time.Minute && age >= -5*time.Minute
}

// globalNoTradeTime 所有 CTP 期货品种都不交易的时段：凌晨收盘后、午休、
// 下午收盘后到夜盘开盘前。无真实交易所时间的静态快照不能造出 live bar。
func globalNoTradeTime(t time.Time) bool {
	hm := t.Hour()*60 + t.Minute()
	return (hm >= 2*60+31 && hm < 8*60+55) ||
		(hm >= 11*60+31 && hm < 13*60) ||
		(hm >= 15*60+16 && hm < 20*60+55)
}

// ctpTimeAt 用交易所时间的时分秒搭配当前本地日期，选离现在最近的一次，
// 避免跨午夜/交易所 ActionDay 差异导致时间戳跳日。
func ctpTimeAt(now time.Time, update string, millis int) time.Time {
	now = now.In(cst)
	update = strings.TrimSpace(update)
	if update == "24:00:00" {
		update = "00:00:00"
	}
	if update == "" {
		return time.Time{}
	}
	if millis < 0 || millis > 999 {
		millis = 0
	}
	tod, err := time.ParseInLocation("15:04:05", update, cst)
	if err != nil {
		return time.Time{}
	}
	t := time.Date(now.Year(), now.Month(), now.Day(),
		tod.Hour(), tod.Minute(), tod.Second(), millis*int(time.Millisecond), cst)
	if t.Sub(now) > 12*time.Hour {
		t = t.AddDate(0, 0, -1)
	} else if now.Sub(t) > 12*time.Hour {
		t = t.AddDate(0, 0, 1)
	}
	return t
}
