package backtest

import "testing"

// Cancel 撤掉还挂着的限价单：之后价格再到也不成交。
func TestCancelLimitOrder(t *testing.T) {
	bars := mkBars([][5]float64{
		{1000, 1005, 998, 1000, 1}, // i=0：挂限价买 990（不到价）
		{1000, 1005, 998, 1000, 1}, // i=1：撤单
		{995, 996, 988, 990, 1},    // 价格穿过 990，但单子已经撤了
	})
	var id int64
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			var err error
			id, err = c.EnterLimit(1, 990, 900, 1200)
			if err != nil {
				t.Fatalf("EnterLimit: %v", err)
			}
			if id <= 0 {
				t.Fatalf("委托 ID 应 > 0，得 %d", id)
			}
		case 1:
			if err := c.Cancel(id); err != nil {
				t.Fatalf("Cancel: %v", err)
			}
		}
	}}
	res, err := Run(s, baseCfg(bars))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 0 {
		t.Fatalf("撤单后不应成交，得 %d 条腿: %+v", len(res.Trades), res.Trades)
	}
}

// 撤一张不存在的委托要明确报错，不能静默成功。
func TestCancelUnknownOrder(t *testing.T) {
	bars := mkBars([][5]float64{{1000, 1005, 998, 1000, 1}, {1000, 1005, 998, 1000, 1}})
	var cancelErr error
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			cancelErr = c.Cancel(999999)
		}
	}}
	if _, err := Run(s, baseCfg(bars)); err != nil {
		t.Fatal(err)
	}
	if cancelErr == nil {
		t.Fatal("撤销不存在的委托应返回错误")
	}
}

// CancelAll 把队列清空，返回张数。
func TestCancelAllPending(t *testing.T) {
	bars := mkBars([][5]float64{
		{1000, 1005, 998, 1000, 1},
		{1000, 1005, 998, 1000, 1},
		{995, 996, 988, 990, 1}, // 价格穿过所有限价买单，但都已撤销
	})
	var n int
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			_, _ = c.EnterLimit(1, 990, 900, 1200)
			_, _ = c.EnterLimit(1, 985, 900, 1200)
		case 1:
			if got := c.CancelAll(); got != 2 {
				t.Fatalf("应撤销 2 张，得 %d", got)
			}
			n = 1
		}
	}}
	res, err := Run(s, baseCfg(bars))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("CancelAll 分支没跑到")
	}
	if len(res.Trades) != 0 {
		t.Fatalf("全部撤销后不应成交，得 %d 条腿", len(res.Trades))
	}
}
