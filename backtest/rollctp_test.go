package backtest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFetchRollScheduleFromCtpMonitor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rolls" {
			t.Errorf("path=%s", r.URL.Path)
		}
		if r.URL.Query().Get("symbol") != "rb" {
			t.Errorf("symbol=%q", r.URL.Query().Get("symbol"))
		}
		if r.URL.Query().Get("start") == "" || r.URL.Query().Get("end") == "" {
			t.Errorf("缺少 start/end: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		// 同时验证 protojson 的 switchTs 字符串、数字以及区间外裁剪。
		fmt.Fprint(w, `{
			"data": [
				{"product":"rb","day":"20261201","prevDay":"20261130","prevContract":"rb2699","contract":"rb2701","switchTs":"1796100000000"},
				{"product":"rb","day":"20261202","prevDay":"20261201","prevContract":"rb2701","contract":"rb2705","switchTs":"1796191200500"},
				{"product":"rb","day":"20261203","prevDay":"20261202","prevContract":"rb2705","contract":"rb2710","switchTs":1796300000000}
			],
			"initial":"rb2701"
		}`)
	}))
	defer server.Close()

	from := ts("2026-12-02 00:00")
	to := ts("2026-12-03 00:00")
	sc, err := FetchRollScheduleFromCtpMonitor(server.URL, "rb", from, to, RollGenOptions{
		CoverageFrom: "2026-12-02", CoverageTo: "2026-12-03",
		GeneratedAt: "2026-12-25T00:00:00+08:00",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 12-01 的换月 switchTs 早于 from 被裁掉，只剩 12-02 一条
	if len(sc.Rolls) != 1 {
		t.Fatalf("rolls=%+v", sc.Rolls)
	}
	r := sc.Rolls[0]
	if r.Old != "rb2701" || r.New != "rb2705" || r.TradingDay != 20261202 {
		t.Fatalf("roll=%+v", r)
	}
	wantSw := int64(1796191200) // 毫秒截断到秒
	if r.SwitchTs != wantSw {
		t.Fatalf("switchTs=%d want %d", r.SwitchTs, wantSw)
	}
	if sc.Initial != "rb2701" {
		t.Fatalf("initial=%q", sc.Initial)
	}
	if sc.Rule != "ctpmonitor:juejin_main@v1" || !strings.Contains(sc.Source, "ctpmonitor:") {
		t.Fatalf("来源信息错误：rule=%q source=%q", sc.Rule, sc.Source)
	}
	if sc.Coverage.From != "2026-12-02" || sc.Coverage.To != "2026-12-03" {
		t.Fatalf("coverage=%+v", sc.Coverage)
	}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestFetchRollScheduleFromCtpMonitorNoRollsUsesInitial(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[],"initial":"rb2705"}`)
	}))
	defer server.Close()
	from := ts("2026-12-20 00:00")
	to := ts("2026-12-25 00:00")
	sc, err := FetchRollScheduleFromCtpMonitor(server.URL, "rb", from, to, RollGenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sc.Initial != "rb2705" || len(sc.Rolls) != 0 {
		t.Fatalf("schedule=%+v", sc)
	}
	if sc.Coverage.From != "2026-12-20" || sc.Coverage.To != "2026-12-25" {
		t.Fatalf("未显式给 coverage 时应按 from/to 推导：%+v", sc.Coverage)
	}
}

func TestFetchRollScheduleFromCtpMonitorErrors(t *testing.T) {
	// 非 200
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unknown product", http.StatusInternalServerError)
	}))
	defer server.Close()
	if _, err := FetchRollScheduleFromCtpMonitor(server.URL, "rb", 0, 0, RollGenOptions{}); err == nil {
		t.Fatal("非 200 应报错")
	}
	// 缺 initial 且无 roll
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer server2.Close()
	if _, err := FetchRollScheduleFromCtpMonitor(server2.URL, "rb", 0, 0, RollGenOptions{}); err == nil {
		t.Fatal("缺 initial 应报错")
	}
	// 非法 switchTs
	server3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"product":"rb","day":"20261202","prevContract":"rb2701","contract":"rb2705","switchTs":"bad"}],"initial":"rb2701"}`)
	}))
	defer server3.Close()
	if _, err := FetchRollScheduleFromCtpMonitor(server3.URL, "rb", 0, 0, RollGenOptions{}); err == nil {
		t.Fatal("非法 switchTs 应报错")
	}
}
