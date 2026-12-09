package moon

import (
	"testing"
	"time"
)

func ts(s string) int64 {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, cst)
	if err != nil {
		panic(err)
	}
	return t.Unix()
}

func TestTradingDay(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"2026-12-09 14:00", 20261209}, // 日盘归当日
		{"2026-12-09 15:00", 20261209}, // 收盘那一刻仍当日
		// 分界取 18:00（技能约定）。18:00–21:00 无成交，归属不影响结果，
		// 但取 18:00 可保证任何「傍晚」的脏数据都落在下一交易日侧。
		{"2026-12-09 20:59", 20261210},
		{"2026-12-09 21:00", 20261210}, // 夜盘归下一交易日
		{"2026-12-09 23:00", 20261210},
		{"2026-12-10 00:30", 20261210}, // 跨零点后仍属同一夜盘的那个交易日
		{"2026-12-10 01:00", 20261210},
		// 跨月 + 周末同时出现：2026-01-31 是周六，+1 天是周日，必须再顺延到周一；
		// 不能靠整数 +100（20260131+100=20260231 不存在），也不能停在周日。
		{"2026-01-31 21:00", 20260202},
		{"2026-12-31 21:00", 20270101}, // 跨年
		// ★ 周末顺延：tick 缺 TradingDay 时走自然日回退，周五夜盘必须归下周一，
		// 归到周六会拆散交易日、判错平今/平昨（2026-12-11 是周五）。
		{"2026-12-11 21:00", 20261214},
		{"2026-12-11 23:30", 20261214},
		{"2026-12-12 19:00", 20261214}, // 周六傍晚脏数据 → 跳过周日顺延到周一
		{"2026-12-13 20:00", 20261214}, // 周日 → 周一
	}
	for _, c := range cases {
		if got := TradingDay(ts(c.in)); got != c.want {
			t.Errorf("TradingDay(%s)=%d want %d", c.in, got, c.want)
		}
	}
}

func TestFlatWindowDay(t *testing.T) {
	s := Spec{NightEnd: 2300}
	cases := []struct {
		in   string
		want bool
	}{
		{"2026-12-09 14:29", false},
		{"2026-12-09 14:30", true}, // 14:30 起平
		{"2026-12-09 14:59", true},
		{"2026-12-09 15:00", true}, // 收市那一刻仍算窗口内（防收市根开仓）
		{"2026-12-09 15:01", false},
		{"2026-12-09 10:00", false},
	}
	for _, c := range cases {
		if got := FlatWindow(ts(c.in), s, 30); got != c.want {
			t.Errorf("FlatWindow(%s)=%v want %v", c.in, got, c.want)
		}
	}
}

func TestFlatWindowNight(t *testing.T) {
	s := Spec{NightEnd: 2300}
	if FlatWindow(ts("2026-12-09 22:29"), s, 30) {
		t.Error("22:29 不该在平仓窗口")
	}
	if !FlatWindow(ts("2026-12-09 22:30"), s, 30) {
		t.Error("22:30 应在平仓窗口")
	}
	if !FlatWindow(ts("2026-12-09 23:00"), s, 30) {
		t.Error("23:00 应在平仓窗口")
	}
	// 夜盘到 01:00 的品种
	s2 := Spec{NightEnd: 100}
	if !FlatWindow(ts("2026-12-10 00:30"), s2, 30) {
		t.Error("00:30 应在外盘 01:00 品种的平仓窗口")
	}
	if FlatWindow(ts("2026-12-10 00:29"), s2, 30) {
		t.Error("00:29 不该在窗口内")
	}
	// 无夜盘品种
	s3 := Spec{NightEnd: 0}
	if FlatWindow(ts("2026-12-09 22:30"), s3, 30) {
		t.Error("无夜盘品种不该有夜盘平仓窗口")
	}
}

func TestOpenBlackout(t *testing.T) {
	yes := []string{"2026-12-09 09:00", "2026-12-09 09:04", "2026-12-09 13:30", "2026-12-09 21:00", "2026-12-09 21:04"}
	no := []string{"2026-12-09 09:05", "2026-12-09 09:30", "2026-12-09 13:35", "2026-12-09 21:05", "2026-12-09 14:00"}
	for _, s := range yes {
		if !OpenBlackout(ts(s)) {
			t.Errorf("%s 应在禁开窗口", s)
		}
	}
	for _, s := range no {
		if OpenBlackout(ts(s)) {
			t.Errorf("%s 不该在禁开窗口", s)
		}
	}
}
