//go:build cgo

package ctp

import (
	"testing"
	"testing/synctest"
	"time"

	zctp "github.com/ztrade/ctp"
	"github.com/ztrade/moon/live"
)

func TestReviewCTPForcedClose(t *testing.T) {
	for _, flag := range []byte{'2', '5', '6'} {
		if got := offsetFromByte(flag); !got.IsClose() {
			t.Errorf("CTP flag %c mapped to %s", flag, got)
		}
	}
}

func TestReviewCTPTradingDayIDs(t *testing.T) {
	b := NewBroker(Config{}, nil)
	s := &tdSpi{b: b}
	var fills []live.Fill
	for _, day := range []string{"20261215", "20261216"} {
		s.OnRtnTrade(&zctp.CThostFtdcTradeField{InstrumentID: "AP2701", ExchangeID: "CZCE", TradeID: "99", TradingDay: day, TradeDate: day, TradeTime: "10:00:00", Direction: '0', OffsetFlag: '0', Price: 100, Volume: 1})
		event := <-b.Events()
		if event.Fill == nil {
			t.Fatalf("expected fill, got %v", event.Type)
		}
		fills = append(fills, *event.Fill)
	}
	if fills[0].ID == fills[1].ID {
		t.Fatalf("two trading days got identical fill ID %q", fills[0].ID)
	}
}

func TestReviewCTPExternalWorking(t *testing.T) {
	b := NewBroker(Config{}, nil)
	s := &tdSpi{b: b}
	s.OnRtnOrder(&zctp.CThostFtdcOrderField{FrontID: 10, SessionID: 20, InstrumentID: "AP2701", ExchangeID: "CZCE", OrderRef: "7", OrderSysID: "9", CombOffsetFlag: "1", Direction: '1', VolumeTotalOriginal: 1, LimitPrice: 105, OrderStatus: '3'})
	select {
	case ev := <-b.Events():
		if ev.Order == nil {
			t.Errorf("expected order, got %v", ev.Type)
		}
	default:
		t.Fatal("untracked external working order produced no event")
	}
}

func TestReviewCTPQuoteDayFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		friday := time.Date(2026, 12, 18, 21, 15, 0, 0, cst)
		time.Sleep(friday.Sub(time.Now()))
		f := NewFeed(Config{}, []Symbol{{ID: "rb2701", Multiplier: 10}})
		ticks := make(chan live.Tick, 1)
		f.out = ticks
		s := mdSpi{f: f}
		s.OnRtnDepthMarketData(&zctp.CThostFtdcDepthMarketDataField{InstrumentID: "rb2701", ActionDay: "20261218", UpdateTime: "21:15:00", LastPrice: 101, Volume: 100})
		select {
		case tick := <-ticks:
			if tick.TradingDay != "" && tick.TradingDay != "20261221" {
				t.Fatalf("Friday night fallback gave %s; want Monday or engine fallback", tick.TradingDay)
			}
		default:
			t.Fatal("missing night tick")
		}
	})
}

func TestReviewCTPDynamicMultiplier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		day := time.Date(2026, 12, 18, 10, 0, 0, 0, cst)
		time.Sleep(day.Sub(time.Now()))
		quote := func(f *Feed) float64 {
			if err := f.Subscribe([]string{"rb2701"}); err != nil {
				t.Fatal(err)
			}
			ticks := make(chan live.Tick, 1)
			f.out = ticks
			spi := mdSpi{f: f}
			spi.OnRtnDepthMarketData(&zctp.CThostFtdcDepthMarketDataField{InstrumentID: "rb2701", TradingDay: "20261218", UpdateTime: "10:00:00", LastPrice: 101, Volume: 100})
			select {
			case tick := <-ticks:
				return tick.Last
			default:
				t.Fatal("missing tick")
				return 0
			}
		}
		configured := quote(NewFeed(Config{}, []Symbol{{ID: "rb2701", Multiplier: 10}}))
		dynamic := quote(NewFeed(Config{}, nil))
		if configured != dynamic {
			t.Fatalf("same contract and quote: startup last=%g, dynamically subscribed last=%g", configured, dynamic)
		}
	})
}

func TestReviewCTPEventBacklog(t *testing.T) {
	b := NewBroker(Config{}, nil)
	for range cap(b.events) {
		b.events <- live.BrokerEvent{Type: live.EventLog}
	}
	finished := make(chan struct{})
	go func() {
		b.emit(live.BrokerEvent{Type: live.EventFill, Fill: &live.Fill{ID: "real-fill"}})
		close(finished)
	}()
	// A producer that blocks until the consumer is able to process the fill is valid.
	// A producer that returns with the full buffer intact has dropped the fill.
	select {
	case <-finished:
		for len(b.events) > 0 {
			if ev := <-b.events; ev.Fill != nil {
				return
			}
		}
		t.Fatal("fill lost when broker queue filled with log events")
	case <-time.After(time.Second):
		for range cap(b.events) {
			<-b.events
		}
		<-finished
		if ev := <-b.events; ev.Fill == nil {
			t.Fatalf("expected fill, got %v", ev.Type)
		}
	}
}
