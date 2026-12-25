package runner

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ztrade/moon"
)

func testSchedule() *moon.RollSchedule {
	return &moon.RollSchedule{
		Version: 1, Symbol: "ap", Initial: "AP2601",
		Coverage: moon.RollCoverage{From: "2026-01-01", To: "2026-07-01"},
		Rolls: []moon.Roll{{
			TradingDay: 20260401, SwitchTs: 1775041200,
			Old: "AP2601", New: "AP2605",
		}},
	}
}

func TestLoadRollSchedulesCoverageAndSymbol(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ap.json")
	if err := moon.SaveRollSchedule(p, testSchedule()); err != nil {
		t.Fatal(err)
	}
	start, _ := parseDay("2026-02-01")
	end, _ := parseDay("2026-06-01")
	o := &opts{
		startS: "2026-02-01", endS: "2026-06-01",
		startTs: start, endTs: end,
		rollFile: p, rollMode: moon.RollFlat, rollAdjust: moon.AdjustDiff,
		rollSchedules: map[string]*moon.RollSchedule{},
	}
	if err := o.loadRollSchedules([]string{"ap"}); err != nil {
		t.Fatal(err)
	}
	if rs := o.rollSchedule("ap"); rs == nil || rs.Initial != "AP2601" {
		t.Fatalf("换月表未加载：%+v", rs)
	}
	if o.rollSchedule("eb") != nil {
		t.Fatal("未配置文件换月表的品种不应有 schedule")
	}

	// 回测区间超出 coverage 必须报错，不能拿过期映射继续跑
	o.endS = "2026-08-01"
	o.endTs, _ = parseDay("2026-08-01")
	err := o.loadRollSchedules([]string{"ap"})
	if err == nil || !strings.Contains(err.Error(), "覆盖") {
		t.Fatalf("覆盖不足应报错，得 %v", err)
	}

	// 品种不匹配
	eb := filepath.Join(dir, "eb.json")
	bad := testSchedule()
	bad.Symbol = "eb"
	if err := moon.SaveRollSchedule(eb, bad); err != nil {
		t.Fatal(err)
	}
	o.rollFile, o.endS, o.endTs = eb, "2026-06-01", end
	if err := o.loadRollSchedules([]string{"ap"}); err == nil || !strings.Contains(err.Error(), "symbol") {
		t.Fatalf("品种不匹配应报错，得 %v", err)
	}

	// 多品种不能用单个 -roll-file
	o.rollFile = p
	if err := o.loadRollSchedules([]string{"ap", "eb"}); err == nil {
		t.Fatal("多品种使用单个 -roll-file 应报错")
	}

	// roll-mode=none 时忽略换月文件
	o.rollFile = p
	o.rollMode = moon.RollNone
	o.endS, o.endTs = "2026-06-01", end
	if err := o.loadRollSchedules([]string{"ap"}); err != nil {
		t.Fatalf("roll-mode=none 不应加载/校验换月表：%v", err)
	}
}

func TestRollDirLoadsPerSymbol(t *testing.T) {
	dir := t.TempDir()
	for _, sym := range []string{"ap", "eb"} {
		s := testSchedule()
		s.Symbol = sym
		if err := moon.SaveRollSchedule(filepath.Join(dir, sym+".json"), s); err != nil {
			t.Fatal(err)
		}
	}
	start, _ := parseDay("2026-02-01")
	end, _ := parseDay("2026-06-01")
	o := &opts{
		startS: "2026-02-01", endS: "2026-06-01", startTs: start, endTs: end,
		rollDir: dir, rollMode: moon.RollFlat, rollAdjust: moon.AdjustDiff,
		rollSchedules: map[string]*moon.RollSchedule{},
	}
	if err := o.loadRollSchedules([]string{"ap", "eb"}); err != nil {
		t.Fatal(err)
	}
	if len(o.rollSchedules) != 2 || o.rollSchedules["ap"].Symbol != "ap" || o.rollSchedules["eb"].Symbol != "eb" {
		t.Fatalf("-roll-dir 应逐品种加载：%+v", o.rollSchedules)
	}
}

func TestRollSyncRequiresOutput(t *testing.T) {
	err := runRollSync([]string{"ap"}, "", "", "", "", "", "oi_lead_2d", "2026-01-01", "2026-02-01", "", "auto")
	if err == nil || !strings.Contains(err.Error(), "roll-file") {
		t.Fatalf("缺少输出路径应报错，得 %v", err)
	}
	err = runRollSync([]string{"ap"}, "", "", "", "x.json", "", "bad_rule", "2026-01-01", "2026-02-01", "", "auto")
	if err == nil {
		t.Fatal("非法规则应报错")
	}
}

func TestBuildReportRollFields(t *testing.T) {
	start, _ := parseDay("2026-02-01")
	end, _ := parseDay("2026-06-01")
	sched := testSchedule()
	o := &opts{
		strategy: "s", startS: "2026-02-01", endS: "2026-06-01", tf: 30, feeMult: 1,
		barCache: map[string]bool{"ap": true}, startTs: start, endTs: end,
		rollMode: moon.RollFlat, rollAdjust: moon.AdjustDiff,
		rollSchedules: map[string]*moon.RollSchedule{"ap": sched},
	}
	res := &moon.Result{
		Trades: []moon.Trade{{Symbol: "ap", Dir: 1, EntryPx: 100, ExitPx: 100, Lots: 1, Risk: 5, R: 0, Fees: 1, Reason: moon.ExitRoll, Contract: "AP2601"}},
		Equity: []float64{100000}, InitEquity: 100000, EndEquity: 100000, Bars: 1,
		Rolls: []moon.RollRecord{{Symbol: "ap", Old: "AP2601", New: "AP2605", Ts: 1775041200, Lots: 1, Action: "flat"}},
	}
	rep := buildReport(o, []string{"ap"}, false, res)
	if rep.RollMode != "flat" || rep.RollAdjust != "diff" {
		t.Fatalf("换月报告字段缺失：%+v", rep)
	}
	if rep.RollSchedules["ap"] != sched.Hash() {
		t.Fatalf("换月表 hash 错误：%v", rep.RollSchedules)
	}
	if len(rep.Rolls) != 1 || rep.Rolls[0].New != "AP2605" {
		t.Fatalf("换月记录未输出：%+v", rep.Rolls)
	}
	if rep.Exits["roll"] != 1 {
		t.Fatalf("roll 出场计数错误：%v", rep.Exits)
	}
}

func TestRunRollSyncFromCtpMonitor(t *testing.T) {
	sw := time.Date(2026, 12, 2, 9, 0, 0, 0, cst).UnixMilli()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rolls" || r.URL.Query().Get("symbol") != "ap" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"data":[{"product":"ap","day":"20261202","prevDay":"20261201","prevContract":"AP2601","contract":"AP2605","switchTs":"%d"}],"initial":"AP2601"}`, sw)
	}))
	defer server.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "ap.json")
	err := runRollSync([]string{"ap"}, "", "", "", path, "", "oi_lead_2d",
		"2026-12-01", "2026-12-03", server.URL, "ctpmonitor")
	if err != nil {
		t.Fatal(err)
	}
	sched, err := moon.LoadRollSchedule(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(sched.Rolls) != 1 || sched.Rolls[0].Old != "AP2601" || sched.Rolls[0].New != "AP2605" ||
		sched.Rolls[0].SwitchTs != sw/1000 {
		t.Fatalf("换月表内容错误：%+v", sched)
	}
	if sched.Rule != "ctpmonitor:juejin_main@v1" || !strings.Contains(sched.Source, "ctpmonitor:") {
		t.Fatalf("来源字段错误：rule=%q source=%q", sched.Rule, sched.Source)
	}
	if sched.Coverage.From != "2026-12-01" || sched.Coverage.To != "2026-12-03" {
		t.Fatalf("coverage=%+v", sched.Coverage)
	}
}
