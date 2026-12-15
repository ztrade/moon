package history

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	live "github.com/ztrade/moon/live"
)

func TestHTTPBarsScalesAndFiltersCurrentBar(t *testing.T) {
	now := time.Now()
	closed := now.Add(-2 * time.Minute).Truncate(time.Minute)
	forming := now.Truncate(time.Minute)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("symbol"); got != "AP2701" {
			t.Errorf("symbol = %q", got)
		}
		if got := r.URL.Query().Get("period"); got != "1m" {
			t.Errorf("period = %q", got)
		}
		body := map[string]any{"data": []map[string]any{
			{"start": closed.Unix(), "open": 100, "high": 103, "low": 99, "close": 102, "volume": "123"},
			{"start": forming.Unix(), "open": 102, "high": 104, "low": 101, "close": 104, "volume": 10},
		}}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	h := NewHTTP(srv.URL)
	sym := live.LiveSymbol{
		Key: "ap", Symbol: "AP2701",
		Spec: live.Spec{Code: "ap", Exchange: "CZCE", Mult: 10, MarginRate: 10, FeeOpen: 1, FeeClose: 1, FeeToday: 1},
	}
	bars, err := h.Bars(context.Background(), sym, 60, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(bars) != 1 {
		t.Fatalf("bars = %+v", bars)
	}
	b := bars[0]
	if b.Start != closed.Unix() || b.Open != 1000 || b.High != 1030 || b.Low != 990 || b.Close != 1020 || b.Volume != 123 {
		t.Fatalf("bar = %+v", b)
	}
	if b.TradingDay == 0 {
		t.Fatal("TradingDay not filled")
	}
}
