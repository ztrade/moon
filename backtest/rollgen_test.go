package backtest

import "testing"

func TestParseRollRule(t *testing.T) {
	metric, lead, canonical, err := ParseRollRule("OI_lead_2d")
	if err != nil || metric != "oi" || lead != 2 || canonical != "oi_lead_2d" {
		t.Fatalf("解析错误：%s %d %s %v", metric, lead, canonical, err)
	}
	metric, lead, canonical, err = ParseRollRule("volume_lead_3d")
	if err != nil || metric != "volume" || lead != 3 || canonical != "volume_lead_3d" {
		t.Fatalf("解析错误：%s %d %s %v", metric, lead, canonical, err)
	}
	for _, bad := range []string{"foo", "price_lead_2d", "oi_lead_0d", "oi_lead_xd"} {
		if _, _, _, err := ParseRollRule(bad); err == nil {
			t.Errorf("非法规则 %q 应报错", bad)
		}
	}
}

func genDay(day int, session int64, oldOI, newOI, oldVol, newVol float64) RollDay {
	return RollDay{
		TradingDay: day, SessionStart: session,
		Contracts: []RollSnapshot{
			{Contract: "AP601", OpenInterest: oldOI, Volume: oldVol, LastPrice: 100},
			{Contract: "AP605", OpenInterest: newOI, Volume: newVol, LastPrice: 110},
			// 合成主连/无效序列必须被过滤
			{Contract: "AP主力连续", OpenInterest: 999999, Volume: 999999},
		},
	}
}

func TestGenerateRollScheduleLeadDays(t *testing.T) {
	// 第 1 天 OLD 领先；第 2、3 天 NEW 连续领先 2 日 → 第 4 个交易日切换。
	days := []RollDay{
		genDay(20260115, 1000, 100, 90, 100, 90),
		genDay(20260116, 2000, 90, 110, 90, 120),
		genDay(20260119, 3000, 90, 120, 90, 130),
		genDay(20260120, 4000, 80, 130, 80, 140),
	}
	s, err := GenerateRollSchedule("ap", days, RollGenOptions{Rule: "oi_lead_2d"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Initial != "AP601" {
		t.Fatalf("初始合约应为 AP601，得 %s", s.Initial)
	}
	if len(s.Rolls) != 1 {
		t.Fatalf("应产生 1 次换月，得 %+v", s.Rolls)
	}
	r := s.Rolls[0]
	if r.Old != "AP601" || r.New != "AP605" || r.TradingDay != 20260120 || r.SwitchTs != 4000 {
		t.Fatalf("换月记录错误：%+v", r)
	}
	if s.Rule != "oi_lead_2d" || s.Coverage.From != "2026-01-15" || s.Coverage.To != "2026-01-21" {
		t.Fatalf("元数据错误：%+v", s)
	}

	// 只领先 1 天：lead=2 不切换
	daysNo := []RollDay{
		genDay(20260115, 1000, 100, 90, 100, 90),
		genDay(20260116, 2000, 90, 110, 90, 120),
		genDay(20260119, 3000, 120, 100, 120, 100),
	}
	s2, err := GenerateRollSchedule("ap", daysNo, RollGenOptions{Rule: "oi_lead_2d"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s2.Rolls) != 0 {
		t.Fatalf("未满足连续 2 日领先不应换月：%+v", s2.Rolls)
	}
}

func TestGenerateRollScheduleVolumeRule(t *testing.T) {
	days := []RollDay{
		genDay(20260115, 1000, 1000, 1000, 100, 90),
		genDay(20260116, 2000, 1000, 1000, 90, 110),
		genDay(20260119, 3000, 1000, 1000, 90, 120),
		genDay(20260120, 4000, 1000, 1000, 80, 130),
	}
	s, err := GenerateRollSchedule("ap", days, RollGenOptions{Rule: "volume_lead_2d"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Rolls) != 1 || s.Rolls[0].Old != "AP601" || s.Rolls[0].New != "AP605" {
		t.Fatalf("成交量规则换月错误：%+v", s.Rolls)
	}
	if s.Rolls[0].TradingDay != 20260120 || s.Rolls[0].SwitchTs != 4000 {
		t.Fatalf("切换点错误：%+v", s.Rolls[0])
	}
}

func TestGenerateRollScheduleRejectsNonProductOnly(t *testing.T) {
	days := []RollDay{{
		TradingDay: 20260115, SessionStart: 1000,
		Contracts: []RollSnapshot{{Contract: "AP主力连续", OpenInterest: 1}},
	}}
	if _, err := GenerateRollSchedule("ap", days, RollGenOptions{}); err == nil {
		t.Fatal("只有合成主连时应报错，不能把它当真实合约")
	}
}
