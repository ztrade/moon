package backtest

import (
	"math"
	"testing"
)

// 一个 tick 内可以下多张单：委托进同一个 FIFO 队列，每个 tick 推进队头一张。
//
// 最典型的就是反手——平多和开空在策略眼里是两件事、两张单，
// 如果引擎只允许一个挂单槽位，这种写法根本表达不出来。
func TestReversalTwoOrdersInOneTick(t *testing.T) {
	bars := mkBars([][5]float64{
		{100, 101, 99, 100, 1},
		{100, 101, 99, 100, 1},
		{100, 105, 99, 104, 1}, // 这里反手：平多 + 开空
		{104, 105, 95, 96, 1},
		{96, 97, 94, 95, 1},
	})
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			_, _ = c.Enter(1, 95, 108)
		case 1:
			if c.Position().Dir == 1 {
				// 同一 tick 内连下两张单：先平多，再开空。
				// 提交时不能因为「已有持仓」就把第二张顶回去——
				// 第一张成交后持仓就变了。
				_, _ = c.ExitAll()
				_, _ = c.Enter(-1, 110, 90)
			}
		}
	}}
	res, err := Run(s, baseCfg(bars))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 2 {
		t.Fatalf("反手应产生 2 条腿（平多 + 开空各一条），得 %d: %+v", len(res.Trades), res.Trades)
	}
	if res.Trades[0].Dir != 1 {
		t.Errorf("第一条腿应是平多(detail dir=1)，得 %d", res.Trades[0].Dir)
	}
	if res.Trades[1].Dir != -1 {
		t.Errorf("第二条腿应是开空(detail dir=-1)，得 %d", res.Trades[1].Dir)
	}
	// 平仓按盘口（bar2 第一笔 100，多头卖出用买一 100）
	if math.Abs(res.Trades[0].ExitPx-100) > 1e-9 {
		t.Errorf("平多成交价应为 100，得 %.2f", res.Trades[0].ExitPx)
	}
	// 两张单在**同一笔行情**上依次成交：平多先走，持仓清空后开空跟着成交
	if math.Abs(res.Trades[1].EntryPx-100) > 1e-9 {
		t.Errorf("开空成交价应为 100（与平仓同一笔行情），得 %.2f", res.Trades[1].EntryPx)
	}
}

// 队列满时明确报错，而不是无限吃内存。
func TestPendingQueueLimit(t *testing.T) {
	bars := mkBars([][5]float64{{100, 101, 99, 100, 1}, {100, 101, 99, 100, 1}})
	var lastErr error
	s := &testStrat{fn: func(i int, c Context) {
		if i != 0 {
			return
		}
		for j := 0; j < maxPendingOrders+1; j++ {
			_, lastErr = c.Enter(1, 95, 108)
		}
	}}
	if _, err := Run(s, baseCfg(bars)); err != nil {
		t.Fatal(err)
	}
	if lastErr == nil {
		t.Fatalf("第 %d 张单应被拒绝", maxPendingOrders+1)
	}
}

// 限价单没到价时**留在队列里继续等**，而不是当笔作废。
//
// 这条与「一笔行情成交多张」是同一件事的两面：委托只要还有效，
// 每一笔行情都要重新判定，不能因为「这一笔没到价」就丢掉。
func TestLimitWaitsAcrossTicks(t *testing.T) {
	bars := mkBars([][5]float64{
		{1000, 1005, 998, 1000, 1}, // i=0：挂限价买单 990，远低于市价
		{1000, 1005, 998, 1000, 1}, // 没到价，继续等
		{995, 996, 988, 990, 1},    // 跌到 988，穿过 990 → 成交
	})
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			if _, err := c.EnterLimit(1, 990, 900, 1200); err != nil {
				t.Fatalf("EnterLimit: %v", err)
			}
		}
	}}
	res, err := Run(s, baseCfg(bars))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 1 {
		t.Fatalf("限价单应最终成交一次，得 %d 条腿", len(res.Trades))
	}
	// 限价买 990、行情到 988：按更优价成交（988，买方占优）
	if got := res.Trades[0].EntryPx; math.Abs(got-988) > 1e-9 {
		t.Errorf("成交价应为 988（低于限价的更优价），得 %.2f", got)
	}
}
