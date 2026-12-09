package moon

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
