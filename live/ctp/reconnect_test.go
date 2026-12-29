//go:build cgo

package ctp

import (
	"strings"
	"sync"
	"testing"
	"time"

	zctp "github.com/ztrade/ctp"

	live "github.com/ztrade/moon/live"
)

type fakeTraderAPI struct {
	mu          sync.Mutex
	spi         zctp.CThostFtdcTraderSpi
	authCalls   int
	loginCalls  int
	settleCalls int
	orderCalls  int
	lastOrder   *zctp.CThostFtdcInputOrderField
	released    int
}

func (f *fakeTraderAPI) Init()    {}
func (f *fakeTraderAPI) Release() { f.mu.Lock(); f.released++; f.mu.Unlock() }
func (f *fakeTraderAPI) RegisterSpi(spi zctp.CThostFtdcTraderSpi) {
	f.mu.Lock()
	f.spi = spi
	f.mu.Unlock()
}
func (f *fakeTraderAPI) SubscribePrivateTopic(zctp.THOST_TE_RESUME_TYPE, int) {}
func (f *fakeTraderAPI) SubscribePublicTopic(zctp.THOST_TE_RESUME_TYPE)       {}
func (f *fakeTraderAPI) RegisterFront(string)                                 {}

func (f *fakeTraderAPI) ReqAuthenticate(*zctp.CThostFtdcReqAuthenticateField, int) int {
	f.mu.Lock()
	f.authCalls++
	f.mu.Unlock()
	return 0
}
func (f *fakeTraderAPI) ReqUserLogin(*zctp.CThostFtdcReqUserLoginField, int) int {
	f.mu.Lock()
	f.loginCalls++
	f.mu.Unlock()
	return 0
}
func (f *fakeTraderAPI) ReqSettlementInfoConfirm(*zctp.CThostFtdcSettlementInfoConfirmField, int) int {
	f.mu.Lock()
	f.settleCalls++
	f.mu.Unlock()
	return 0
}
func (f *fakeTraderAPI) ReqOrderInsert(o *zctp.CThostFtdcInputOrderField, _ int) int {
	f.mu.Lock()
	f.orderCalls++
	f.lastOrder = o
	f.mu.Unlock()
	return 0
}
func (f *fakeTraderAPI) ReqOrderAction(*zctp.CThostFtdcInputOrderActionField, int) int { return 0 }
func (f *fakeTraderAPI) ReqQryInvestorPosition(*zctp.CThostFtdcQryInvestorPositionField, int) int {
	return 0
}
func (f *fakeTraderAPI) ReqQryTradingAccount(*zctp.CThostFtdcQryTradingAccountField, int) int {
	return 0
}
func (f *fakeTraderAPI) ReqQryOrder(*zctp.CThostFtdcQryOrderField, int) int           { return 0 }
func (f *fakeTraderAPI) ReqQryTrade(*zctp.CThostFtdcQryTradeField, int) int           { return 0 }
func (f *fakeTraderAPI) ReqQryInstrument(*zctp.CThostFtdcQryInstrumentField, int) int { return 0 }

func (f *fakeTraderAPI) counts() (login, settle, order int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loginCalls, f.settleCalls, f.orderCalls
}

func newSessionTestBroker(t *testing.T) (*Broker, *fakeTraderAPI, *tdSpi) {
	t.Helper()
	cfg := Config{
		BrokerID: "9999", UserID: "user", Password: "password",
		TDFront: "tcp://127.0.0.1:1",
	}
	b := NewBroker(cfg, []Symbol{{
		ID: "rb2701", Exchange: "SHFE", Multiplier: 10, TickSize: 1,
	}})
	api := &fakeTraderAPI{}
	b.mu.Lock()
	b.api = api
	b.started = true
	b.retryInitial = 5 * time.Millisecond
	b.retryMax = 10 * time.Millisecond
	b.mu.Unlock()
	spi := &tdSpi{CThostFtdcTraderSpiBase: &zctp.CThostFtdcTraderSpiBase{}, b: b}
	t.Cleanup(func() { _ = b.Close() })
	return b, api, spi
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func orderReq(clientID string) live.OrderRequest {
	return live.OrderRequest{
		ClientID: clientID, Symbol: "rb2701", Exchange: "SHFE",
		Side: live.Buy, Offset: live.OffsetOpen, Price: 3000, Qty: 1,
	}
}

func TestTDSessionRecoversAcrossAfternoonToNight(t *testing.T) {
	b, api, spi := newSessionTestBroker(t)

	// Afternoon session: connect, login, confirm settlement.
	spi.OnFrontConnected()
	if login, _, _ := api.counts(); login != 1 {
		t.Fatalf("login calls after connect = %d, want 1", login)
	}
	if err := b.PlaceOrder(orderReq("before-ready")); err == nil || !strings.Contains(err.Error(), "trader is not ready") {
		t.Fatalf("PlaceOrder before ready = %v, want trader is not ready", err)
	}
	spi.OnRspUserLogin(&zctp.CThostFtdcRspUserLoginField{
		FrontID: 1, SessionID: 10, TradingDay: "20261208", MaxOrderRef: "100",
	}, nil, 0, true)
	if _, settle, _ := api.counts(); settle != 1 {
		t.Fatalf("settlement confirm calls = %d, want 1", settle)
	}
	spi.OnRspSettlementInfoConfirm(nil, nil, 0, true)
	if ready, detail := b.Status(); !ready || detail != "ready" {
		t.Fatalf("status after settlement = %v %q, want ready", ready, detail)
	}
	if err := b.PlaceOrder(orderReq("afternoon")); err != nil {
		t.Fatalf("afternoon PlaceOrder: %v", err)
	}
	if _, _, orders := api.counts(); orders != 1 {
		t.Fatalf("order calls = %d, want 1", orders)
	}

	// Afternoon close: front disconnects and reconnects, but login is
	// rejected because the market is closed. The broker must retry on its
	// own instead of waiting forever for another OnFrontConnected.
	spi.OnFrontDisconnected(4097)
	if ready, _ := b.Status(); ready {
		t.Fatal("broker stayed ready after front disconnect")
	}
	if err := b.PlaceOrder(orderReq("closed")); err == nil || !strings.Contains(err.Error(), "trader is not ready") {
		t.Fatalf("PlaceOrder while disconnected = %v, want trader is not ready", err)
	}
	spi.OnFrontConnected()
	if login, _, _ := api.counts(); login != 2 {
		t.Fatalf("login calls after reconnect = %d, want 2", login)
	}
	spi.OnRspUserLogin(nil, &zctp.CThostFtdcRspInfoField{
		ErrorID: 3, ErrorMsg: "非交易时间不允许登录",
	}, 0, true)
	if ready, detail := b.Status(); ready || !strings.Contains(detail, "login failed") {
		t.Fatalf("status after rejected login = %v %q", ready, detail)
	}
	waitFor(t, time.Second, func() bool {
		login, _, _ := api.counts()
		return login >= 3
	})
	// A pending login must not be duplicated while waiting for the front's
	// response, even if the retry timer period has elapsed several times.
	loginBefore, _, _ := api.counts()
	time.Sleep(30 * time.Millisecond)
	if loginAfter, _, _ := api.counts(); loginAfter != loginBefore {
		t.Fatalf("duplicate login sent while a login is pending: %d -> %d", loginBefore, loginAfter)
	}

	// Night session opens: the pending retry's login succeeds.
	spi.OnRspUserLogin(&zctp.CThostFtdcRspUserLoginField{
		FrontID: 2, SessionID: 20, TradingDay: "20261209", MaxOrderRef: "100",
	}, nil, 0, true)
	spi.OnRspSettlementInfoConfirm(nil, nil, 0, true)
	if ready, detail := b.Status(); !ready || detail != "ready" {
		t.Fatalf("night status = %v %q, want ready", ready, detail)
	}
	if err := b.PlaceOrder(orderReq("night")); err != nil {
		t.Fatalf("night PlaceOrder: %v", err)
	}
	if _, _, orders := api.counts(); orders != 2 {
		t.Fatalf("order calls = %d, want 2", orders)
	}
}

func TestTDSessionRetryStopsOnCloseAndHandlesForcedLogout(t *testing.T) {
	b, api, spi := newSessionTestBroker(t)
	spi.OnFrontConnected()
	spi.OnRspUserLogin(&zctp.CThostFtdcRspUserLoginField{
		FrontID: 1, SessionID: 10, TradingDay: "20261208", MaxOrderRef: "1",
	}, nil, 0, true)
	spi.OnRspSettlementInfoConfirm(nil, nil, 0, true)

	// A server-side forced logout without a TCP disconnect must mark the
	// trader not ready and schedule a fresh login.
	spi.OnRspUserLogout(&zctp.CThostFtdcUserLogoutField{}, nil, 0, true)
	if ready, _ := b.Status(); ready {
		t.Fatal("broker stayed ready after forced logout")
	}
	waitFor(t, time.Second, func() bool {
		login, _, _ := api.counts()
		return login >= 2
	})
	spi.OnRspUserLogin(&zctp.CThostFtdcRspUserLoginField{
		FrontID: 2, SessionID: 20, TradingDay: "20261208", MaxOrderRef: "1",
	}, nil, 0, true)
	spi.OnRspSettlementInfoConfirm(nil, nil, 0, true)
	if ready, _ := b.Status(); !ready {
		t.Fatal("broker not ready after forced-logout relogin")
	}

	// Session-lost errors on callbacks also trigger recovery.
	spi.OnRspError(&zctp.CThostFtdcRspInfoField{ErrorID: 3, ErrorMsg: "CTP:未登录"}, 0, false)
	if ready, _ := b.Status(); ready {
		t.Fatal("broker stayed ready after session-lost error")
	}

	// Closing must stop the retry timer; no further login requests.
	_ = b.Close()
	loginBefore, _, _ := api.counts()
	time.Sleep(40 * time.Millisecond)
	if loginAfter, _, _ := api.counts(); loginAfter != loginBefore {
		t.Fatalf("retry ran after Close: %d -> %d", loginBefore, loginAfter)
	}
}
