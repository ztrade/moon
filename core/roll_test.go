package core

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func rollTs(s string) int64 {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, rollCST)
	if err != nil {
		panic(err)
	}
	return t.Unix()
}

func testRollSchedule() *RollSchedule {
	return &RollSchedule{
		Version: 1, Symbol: "AP", Initial: "AP601", Rule: "oi_lead_2d@v1",
		Coverage: RollCoverage{From: "2026-01-01", To: "2026-07-01"},
		Rolls: []Roll{
			{TradingDay: 20260115, SwitchTs: rollTs("2026-01-14 21:00"), Old: "AP601", New: "AP605"},
			{TradingDay: 20260515, SwitchTs: rollTs("2026-05-14 21:00"), Old: "AP605", New: "AP609"},
		},
	}
}

func TestRollScheduleParseSaveAndQueries(t *testing.T) {
	s := testRollSchedule()
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	// ContractAt 边界：切换时刻起归新合约
	cases := []struct {
		ts   int64
		want string
	}{
		{rollTs("2026-01-01 00:00"), "AP601"},
		{rollTs("2026-01-14 20:59"), "AP601"},
		{rollTs("2026-01-14 21:00"), "AP605"},
		{rollTs("2026-05-14 20:59"), "AP605"},
		{rollTs("2026-05-14 21:00"), "AP609"},
	}
	for _, c := range cases {
		got, err := s.ContractAt(c.ts)
		if err != nil || got != c.want {
			t.Fatalf("ContractAt(%d)=%q,%v want %q", c.ts, got, err, c.want)
		}
	}
	segs, err := s.Segments(rollTs("2026-01-01 00:00"), rollTs("2026-06-01 00:00"))
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 3 {
		t.Fatalf("应切成 3 段，得 %+v", segs)
	}
	if segs[0].Contract != "AP601" || segs[1].Contract != "AP605" || segs[2].Contract != "AP609" {
		t.Fatalf("分段合约错误：%+v", segs)
	}
	if segs[1].From != rollTs("2026-01-14 21:00") || segs[1].To != rollTs("2026-05-14 21:00") {
		t.Fatalf("分段边界错误：%+v", segs[1])
	}
	// 从切换时刻开始不要产生空段
	segs2, err := s.Segments(rollTs("2026-01-14 21:00"), rollTs("2026-05-14 21:00"))
	if err != nil {
		t.Fatal(err)
	}
	if len(segs2) != 1 || segs2[0].Contract != "AP605" {
		t.Fatalf("边界分段错误：%+v", segs2)
	}

	// Hash 对切换时刻敏感，稳定可复现
	h1 := s.Hash()
	s2 := testRollSchedule()
	if s2.Hash() != h1 {
		t.Fatal("相同换月表 hash 应一致")
	}
	s2.Rolls[0].SwitchTs++
	if s2.Hash() == h1 {
		t.Fatal("换月时间变化后 hash 应变化")
	}

	// JSON 往返（保存时规范化小写 symbol）
	p := filepath.Join(t.TempDir(), "rolls", "ap.json")
	if err := SaveRollSchedule(p, s); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadRollSchedule(p)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Symbol != "ap" || len(loaded.Rolls) != 2 || loaded.Hash() == "" {
		t.Fatalf("加载结果错误：%+v", loaded)
	}
	if b, err := os.ReadFile(p); err != nil || len(b) == 0 {
		t.Fatalf("换月表文件未写入：%v", err)
	}

	// Coverage [From, To)
	ok, err := s.Covers(rollTs("2026-01-01 00:00"), rollTs("2026-07-01 00:00"))
	if err != nil || !ok {
		t.Fatalf("完整区间应覆盖：ok=%v err=%v", ok, err)
	}
	ok, _ = s.Covers(rollTs("2025-12-31 00:00"), rollTs("2026-07-01 00:00"))
	if ok {
		t.Fatal("区间起点早于 coverage.from 不应通过")
	}
	ok, _ = s.Covers(rollTs("2026-01-01 00:00"), rollTs("2026-07-01 00:00")+1)
	if ok {
		t.Fatal("区间终点晚于 coverage.to 不应通过")
	}
}

func TestRollScheduleValidationErrors(t *testing.T) {
	bad := []*RollSchedule{
		{Version: 2, Symbol: "ap", Initial: "AP601"},
		{Version: 1, Symbol: "", Initial: "AP601"},
		{Version: 1, Symbol: "ap"}, // 无 rolls 无 initial
		{Version: 1, Symbol: "ap", Initial: "AP601", Rolls: []Roll{
			{SwitchTs: 10, Old: "AP601", New: "AP605"},
			{SwitchTs: 10, Old: "AP605", New: "AP609"}, // 不递增
		}},
		{Version: 1, Symbol: "ap", Initial: "AP601", Rolls: []Roll{
			{SwitchTs: 10, Old: "AP601", New: "AP605"},
			{SwitchTs: 20, Old: "AP609", New: "AP701"}, // 不连续
		}},
		{Version: 1, Symbol: "ap", Initial: "AP605", Rolls: []Roll{
			{SwitchTs: 10, Old: "AP601", New: "AP605"}, // initial 不一致
		}},
		{Version: 1, Symbol: "ap", Initial: "AP601", Coverage: RollCoverage{From: "2026-01-01"}},
	}
	for i, s := range bad {
		if err := s.Validate(); err == nil {
			t.Errorf("case %d 应校验失败：%+v", i, s)
		}
	}
	// 未知字段必须拒绝，避免拼写错误被静默忽略
	if _, err := ParseRollSchedule([]byte(`{"version":1,"symbol":"ap","initial":"AP601","rolls":[],"typo":1}`)); err == nil {
		t.Fatal("未知字段应报错")
	}
}
