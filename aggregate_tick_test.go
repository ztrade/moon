package moon

import "testing"

// 合成口径的边界测试。每条都对应 ctpmonitor 真实踩过的坑。
func TestAggregateTicks(t *testing.T) {
	// 2026-11-19 09:00:00 CST
	base := float64(ts("2026-11-19 09:00"))

	t.Run("基本合成", func(t *testing.T) {
		ticks := []Tick{
			{Ts: base, Last: 100, Volume: 10, TradingDay: "20261119"},
			{Ts: base + 20, Last: 103, Volume: 12, TradingDay: "20261119"},
			{Ts: base + 40, Last: 99, Volume: 15, TradingDay: "20261119"},
		}
		bars := AggregateTicks(ticks, 60)
		if len(bars) != 1 {
			t.Fatalf("应得 1 根 bar，得 %d", len(bars))
		}
		b := bars[0]
		// 首条 inc=0 只作基准，所以 Open 从第二条(103)开始？不——Open 取第一条有成交的 tick
		if b.High != 103 || b.Low != 99 || b.Close != 99 {
			t.Errorf("OHLC 错：%+v", b)
		}
		// 成交量 = (12-10) + (15-12) = 5，首条不计
		if b.Volume != 5 {
			t.Errorf("Volume 应为 5（首条只作基准），得 %.1f", b.Volume)
		}
	})

	t.Run("无成交快照不参与OHLC", func(t *testing.T) {
		ticks := []Tick{
			{Ts: base, Last: 100, Volume: 10, TradingDay: "20261119"},
			{Ts: base + 10, Last: 200, Volume: 10, TradingDay: "20261119"}, // 快照：量未增
			{Ts: base + 20, Last: 101, Volume: 11, TradingDay: "20261119"},
		}
		bars := AggregateTicks(ticks, 60)
		if len(bars) != 1 {
			t.Fatalf("应得 1 根，得 %d", len(bars))
		}
		if bars[0].High > 101 {
			t.Errorf("无成交快照(200)污染了 High：%.1f", bars[0].High)
		}
	})

	t.Run("首条累计量不灌进bar", func(t *testing.T) {
		// 采集从 10:30 开始，首条 volume 已是整日累计 50000
		ticks := []Tick{
			{Ts: base + 5400, Last: 100, Volume: 50000, TradingDay: "20261119"},
			{Ts: base + 5410, Last: 101, Volume: 50003, TradingDay: "20261119"},
		}
		bars := AggregateTicks(ticks, 60)
		if len(bars) != 1 {
			t.Fatalf("应得 1 根，得 %d", len(bars))
		}
		if bars[0].Volume != 3 {
			t.Errorf("首条 50000 应只作基准，Volume 应为 3，得 %.1f", bars[0].Volume)
		}
	})

	t.Run("跨交易日重置", func(t *testing.T) {
		ticks := []Tick{
			{Ts: base, Last: 100, Volume: 100, TradingDay: "20261119"},
			{Ts: base + 10, Last: 101, Volume: 110, TradingDay: "20261119"},
			{Ts: base + 70, Last: 102, Volume: 5, TradingDay: "20261120"}, // 新交易日，累计归零
			{Ts: base + 80, Last: 103, Volume: 8, TradingDay: "20261120"},
		}
		bars := AggregateTicks(ticks, 60)
		if len(bars) != 2 {
			t.Fatalf("应得 2 根，得 %d", len(bars))
		}
		if bars[1].Volume != 3 {
			t.Errorf("新交易日首条只作基准，第二根 Volume 应为 3，得 %.1f", bars[1].Volume)
		}
	})

	t.Run("负增量不伪造尖峰", func(t *testing.T) {
		ticks := []Tick{
			{Ts: base, Last: 100, Volume: 1000, TradingDay: "20261119"},
			{Ts: base + 10, Last: 101, Volume: 3, TradingDay: "20261119"}, // 断采后重启
			{Ts: base + 20, Last: 102, Volume: 6, TradingDay: "20261119"},
		}
		bars := AggregateTicks(ticks, 60)
		if len(bars) != 1 {
			t.Fatalf("应得 1 根，得 %d", len(bars))
		}
		if bars[0].Volume > 6 {
			t.Errorf("负增量应记 0，不得用累计值填补；Volume=%.1f", bars[0].Volume)
		}
	})

	t.Run("整分钟无成交不产bar", func(t *testing.T) {
		ticks := []Tick{
			{Ts: base, Last: 100, Volume: 10, TradingDay: "20261119"},
			{Ts: base + 5, Last: 101, Volume: 11, TradingDay: "20261119"},
			// 下一笔在 2 分钟后，中间那一分钟完全没有 tick
			{Ts: base + 130, Last: 102, Volume: 12, TradingDay: "20261119"},
		}
		bars := AggregateTicks(ticks, 60)
		if len(bars) != 2 {
			t.Fatalf("应得 2 根（跳过空分钟），得 %d", len(bars))
		}
		gap := int64(bars[1].Start - bars[0].Start)
		if gap < 120 {
			t.Errorf("第二根应跳过空分钟，间隔应 >=120s，得 %d", gap)
		}
	})

	t.Run("周期对齐", func(t *testing.T) {
		// 30m 周期：09:00 与 09:31 应落不同桶
		ticks := []Tick{
			{Ts: base, Last: 100, Volume: 10, TradingDay: "20261119"},
			{Ts: base + 60, Last: 101, Volume: 11, TradingDay: "20261119"},
			{Ts: base + 1860, Last: 102, Volume: 12, TradingDay: "20261119"},
			{Ts: base + 1920, Last: 103, Volume: 13, TradingDay: "20261119"},
		}
		bars := AggregateTicks(ticks, 1800)
		if len(bars) != 2 {
			t.Fatalf("30m 应得 2 根，得 %d", len(bars))
		}
		if bars[0].Start%1800 != 0 || bars[1].Start%1800 != 0 {
			t.Errorf("Start 未对齐到 1800 边界：%d %d", bars[0].Start, bars[1].Start)
		}
	})
}
