package backtest

import (
	"strings"
	"testing"
)

func TestMatchContractTable(t *testing.T) {
	names := []string{
		"t_AP_____7f716a7fa417a2e9",
		"t_AP2601_0123456789abcdef",
		"t_AP2605_fedcba9876543210",
		"t_EB2601_1111111111111111",
	}
	tbl, ok := matchContractTable("AP2601", names)
	if !ok || tbl != "t_AP2601_0123456789abcdef" {
		t.Fatalf("匹配 AP2601 错误：%q %v", tbl, ok)
	}
	tbl, ok = matchContractTable("ap2605", names)
	if !ok || tbl != "t_AP2605_fedcba9876543210" {
		t.Fatalf("大小写不敏感匹配错误：%q %v", tbl, ok)
	}
	if _, ok := matchContractTable("AP2609", names); ok {
		t.Fatal("不存在的合约不应匹配")
	}
	if _, ok := matchContractTable("AP2601", []string{"t_AP2601_zzzz"}); ok {
		t.Fatal("非法 hash 不应匹配")
	}
}

func TestBarsCachePathIncludesRollScheduleID(t *testing.T) {
	p0 := barsCachePathRoll("/tmp", "ap", 1800, 1, 2, 10, "")
	if p0 != barsCachePath("/tmp", "ap", 1800, 1, 2, 10) {
		t.Fatal("未启用换月时缓存文件名应保持不变")
	}
	p1 := barsCachePathRoll("/tmp", "ap", 1800, 1, 2, 10, "abcdef0123456789")
	p2 := barsCachePathRoll("/tmp", "ap", 1800, 1, 2, 10, "1111111111111111")
	if p1 == p0 || p1 == p2 {
		t.Fatalf("换月表不同应生成不同缓存路径：%q %q %q", p0, p1, p2)
	}
	if !strings.Contains(p1, "_rabcdef0123456789.csv") {
		t.Fatalf("缓存路径应包含换月表 hash：%q", p1)
	}
}

func TestNewTDFeedWithRollValidation(t *testing.T) {
	bad := &RollSchedule{Version: 1, Symbol: "ap", Initial: "AP2601"}
	bad.Rolls = []Roll{{SwitchTs: 10, Old: "AP2601", New: "AP2605"}}
	if _, err := NewTDFeedWithRoll("", "", "", "eb", 10, bad, nil); err == nil {
		t.Fatal("品种不匹配应报错")
	}
	if _, err := NewTDFeedWithRoll("", "", "", "ap", 10, nil, nil); err == nil {
		t.Fatal("nil 换月表应报错")
	}
}

func TestTickAggSplitsAtContractChange(t *testing.T) {
	ticks := []Tick{
		{Contract: "AP2601", Ts: 60, Last: 100, Volume: 100, TradingDay: "20261210"},
		{Contract: "AP2601", Ts: 70, Last: 101, Volume: 110, TradingDay: "20261210"},
		{Contract: "AP2605", Ts: 120, Last: 200, Volume: 50, TradingDay: "20261210"},
		{Contract: "AP2605", Ts: 130, Last: 202, Volume: 60, TradingDay: "20261210"},
	}
	bars := AggregateTicks(ticks, 60)
	if len(bars) != 2 {
		t.Fatalf("换合约应拆成两根 bar，得 %+v", bars)
	}
	if bars[0].Contract != "AP2601" || bars[0].Volume != 10 || bars[0].Start != 60 {
		t.Fatalf("旧合约 bar 错误：%+v", bars[0])
	}
	if bars[1].Contract != "AP2605" || bars[1].Volume != 10 || bars[1].Start != 120 {
		t.Fatalf("新合约应重置累计量基准：%+v", bars[1])
	}
	if bars[1].Close != 202 {
		t.Fatalf("新合约 close 错误：%+v", bars[1])
	}
}

func TestCacheRoundTripKeepsContract(t *testing.T) {
	dir := t.TempDir()
	p := dir + "/roll.csv"
	in := []Bar{
		{Start: 1000, Open: 1, High: 2, Low: 0.5, Close: 1.5, Volume: 10, TradingDay: 20261214, Contract: "AP2601"},
		{Start: 1060, Open: 1.5, High: 3, Low: 1, Close: 2, Volume: 20, TradingDay: 20261214, Contract: "AP2605"},
	}
	if err := saveBarsFile(p, in); err != nil {
		t.Fatal(err)
	}
	out, err := loadBarsFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].Contract != "AP2601" || out[1].Contract != "AP2605" {
		t.Fatalf("缓存往返丢 Contract：%+v", out)
	}
}
