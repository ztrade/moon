package backtest

import (
	"testing"
	"time"
)

// TestTDFeedProbe 诊断：确认能连上 TDengine、能取到 tick、且时间口径与 Bar.Start 对齐。
// 无 TDengine 时自动跳过。
func TestTDFeedProbe(t *testing.T) {
	f, err := NewTDFeed("", "", "", "ap", 10)
	if err != nil {
		t.Skipf("TDengine 不可用：%v", err)
	}
	defer f.Close()
	t.Logf("主连表 = %s  mult=%.0f", f.Table(), f.mult)

	// 取 2026-08-03（周一）日盘某一小时
	day := time.Date(2026, 8, 3, 10, 0, 0, 0, cst).Unix()
	ts, err := f.Ticks(day, day+1800)
	if err != nil {
		t.Fatalf("Ticks 失败：%v", err)
	}
	t.Logf("区间 [%s, +30m) 取到 %d 条 tick", time.Unix(day, 0).In(cst).Format("2006-01-02 15:04"), len(ts))
	if len(ts) == 0 {
		t.Fatalf("取不到 tick，时间口径可能不匹配（Bar.Start 是 CST epoch？）")
	}
	for i, x := range ts[:min(3, len(ts))] {
		t.Logf("  [%d] ts=%d(%s) last=%.1f 买一=%.1f×%.0f 卖一=%.1f×%.0f",
			i, int64(x.Ts), time.Unix(int64(x.Ts), 0).In(cst).Format("15:04:05"),
			x.Last, x.Bids[0].Px, x.Bids[0].Vol, x.Asks[0].Px, x.Asks[0].Vol)
	}
	// 盘口必须有效（含挂单量），否则成交会退回 last 且无法按量吃单
	bad, zeroVol := 0, 0
	for _, x := range ts {
		if x.Bids[0].Px <= 0 || x.Asks[0].Px <= 0 {
			bad++
		}
		if x.Bids[0].Vol <= 0 || x.Asks[0].Vol <= 0 {
			zeroVol++
		}
	}
	t.Logf("盘口缺失 %d/%d 条，挂单量为 0 %d/%d 条", bad, len(ts), zeroVol, len(ts))
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestTickRange 二分区间提取必须与旧的全量过滤口径逐位一致，
// 否则逐 bar 优化会把边界上的 tick 多取/漏取。
func TestTickRange(t *testing.T) {
	mk := func(sec float64) Tick { return Tick{Ts: sec} }
	all := []Tick{mk(100), mk(100.5), mk(101), mk(200), mk(200.5), mk(300)}

	cases := []struct {
		name     string
		from, to int64
		want     []float64
	}{
		{"中间区间", 101, 200, []float64{101}},
		{"整段", 100, 301, []float64{100, 100.5, 101, 200, 200.5, 300}},
		{"左开", 90, 200, []float64{100, 100.5, 101}},
		{"右开", 200, 400, []float64{200, 200.5, 300}},
		{"空区间", 400, 500, nil},
		{"毫秒截断边界", 100, 101, []float64{100, 100.5}},
	}
	for _, c := range cases {
		got := tickRange(all, c.from, c.to)
		if len(got) != len(c.want) {
			t.Errorf("%s: len=%d want %d (%v)", c.name, len(got), len(c.want), c.want)
			continue
		}
		for i, w := range c.want {
			if got[i].Ts != w {
				t.Errorf("%s: got[%d]=%v want %v", c.name, i, got[i].Ts, w)
			}
		}
	}

	// 与旧的全量过滤逐一对照
	old := func(ts []Tick, from, to int64) []Tick {
		var out []Tick
		for _, x := range ts {
			if int64(x.Ts) >= from && int64(x.Ts) < to {
				out = append(out, x)
			}
		}
		return out
	}
	for f := int64(90); f <= 310; f += 7 {
		for to := f; to <= 310; to += 11 {
			a, b := tickRange(all, f, to), old(all, f, to)
			if len(a) != len(b) {
				t.Fatalf("[%d,%d): binary=%d 条 old=%d 条", f, to, len(a), len(b))
			}
			for i := range a {
				if a[i].Ts != b[i].Ts {
					t.Fatalf("[%d,%d) 第 %d 条不一致：%v vs %v", f, to, i, a[i].Ts, b[i].Ts)
				}
			}
		}
	}
}

// 组合回测会给每个品种调小缓存窗口，并在批量合成后 Reset。
func TestTDFeedCacheWindowAndReset(t *testing.T) {
	f := &TDFeed{win: map[dayKey]*dayLoad{{day: 1}: {}}}
	f.SetCacheWindow(2, 3)
	if f.prefetchDays != 2 || f.keepDays != 3 {
		t.Fatalf("窗口设置错误：prefetch=%d keep=%d", f.prefetchDays, f.keepDays)
	}
	f.Reset()
	if len(f.win) != 0 {
		t.Fatalf("Reset 后窗口应为空，得 %d", len(f.win))
	}
}
