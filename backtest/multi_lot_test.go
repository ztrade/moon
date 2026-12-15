package backtest

import (
	"math"
	"testing"
)

// 引擎不限制持仓笔数：同方向的多张开仓单各自成交、各自带止损。
//
// 「一品种一仓位」是一条**风控规则**，属于策略；引擎若硬编码「已有持仓
// 就拒绝开仓」，分批建仓、金字塔加仓这类策略根本没法表达。
func TestMultipleEntriesEachWithOwnStop(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1}, // i=0：第一张（stop 95）
		{100, 101, 99, 100, 1}, // i=1：第二张（stop 98），加仓
		{96, 97, 95, 96, 1},    // 跌破 98 只触发第二张，第一张的 95 没碰到
		{96, 97, 95, 96, 1},    // 回测结束强平剩余那一笔
	})
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			_, _ = c.Enter(1, 95, 500)
		case 1:
			_, _ = c.Enter(1, 90, 500) // 同方向再开一笔，止损更宽
		}
	}}
	res, err := Run(s, baseCfg(bars))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 2 {
		t.Fatalf("两笔各自平仓，应有 2 条腿，得 %d: %+v", len(res.Trades), res.Trades)
	}
	// 第一笔（stop 95）在 bar2 的 Low 95 被止损
	if res.Trades[0].Reason != ExitStop || math.Abs(res.Trades[0].StopPx-95) > 1e-9 {
		t.Errorf("第一条腿应是 stop=95 的止损，得 reason=%v stop=%.2f", res.Trades[0].Reason, res.Trades[0].StopPx)
	}
	if math.Abs(res.Trades[0].ExitPx-95) > 1e-9 {
		t.Errorf("止损成交价应为 95，得 %.2f", res.Trades[0].ExitPx)
	}
	// 第二笔（stop 90）没被碰到，留到回测结束强平——这才是「每笔独立止损」
	if res.Trades[1].Reason != ExitEnd || math.Abs(res.Trades[1].StopPx-90) > 1e-9 {
		t.Errorf("第二条腿应是 stop=90 的结束强平，得 reason=%v stop=%.2f", res.Trades[1].Reason, res.Trades[1].StopPx)
	}
}

// 反向开仓不复位已有的仓：多空可以同时存在（锁仓），引擎不替策略判断。
func TestLockPosition(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			_, _ = c.Enter(1, 90, 500)
		case 1:
			_, _ = c.Enter(-1, 110, 10) // 反向：锁仓，不平掉多头
		}
	}}
	res, err := Run(s, baseCfg(bars))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 2 {
		t.Fatalf("锁仓后结束强平应产生 2 条腿（多、空各一），得 %d", len(res.Trades))
	}
	if res.Trades[0].Dir != 1 || res.Trades[1].Dir != -1 {
		t.Errorf("方向应为 +1 / -1，得 %d / %d", res.Trades[0].Dir, res.Trades[1].Dir)
	}
}
