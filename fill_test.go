package moon

import (
	"math"
	"testing"
)

// 按对手方挂单量逐档吃单——这是「能不能成交、成交在什么价」的核心。
//
// 只按一档价成交会低估成本：实测 AP 一档挂单量中位仅 11 手、p10 仅 2 手，
// 而手数在宽止损时能到 10 手，必须吃穿到第二、第三档。
func TestFillByVolume(t *testing.T) {
	book := Tick{
		Last: 100,
		Asks: [5]Level{{100, 1}, {101, 2}, {102, 5}, {103, 4}, {104, 3}},
		Bids: [5]Level{{99, 1}, {98, 2}, {97, 5}, {96, 4}, {95, 3}},
	}

	cases := []struct {
		name string
		got  float64
		want float64
	}{
		// 买 1 手：只吃卖一
		{"买1手", book.FillBuy(1), 100},
		// 买 3 手：1@100 + 2@101
		{"买3手", book.FillBuy(3), (1*100 + 2*101) / 3.0},
		// 买 8 手：正好吃完前三档 1+2+5
		{"买8手", book.FillBuy(8), (1*100 + 2*101 + 5*102) / 8.0},
		// 买 20 手：五档共 15 手，剩 5 手按最后一档 104 计
		{"买20手穿档", book.FillBuy(20), (1*100 + 2*101 + 5*102 + 4*103 + 3*104 + 5*104) / 20.0},
		// 卖 3 手：1@99 + 2@98
		{"卖3手", book.FillSell(3), (1*99 + 2*98) / 3.0},
		// 卖 1 手
		{"卖1手", book.FillSell(1), 99},
	}
	for _, c := range cases {
		if math.Abs(c.got-c.want) > 1e-9 {
			t.Errorf("%s: 得 %.6f，期望 %.6f", c.name, c.got, c.want)
		}
	}

	// 单调性：买得越多，均价越高（越差）
	if book.FillBuy(10) <= book.FillBuy(1) {
		t.Errorf("买入均价应随手数上升：1手=%.4f 10手=%.4f", book.FillBuy(1), book.FillBuy(10))
	}
}

// 盘口缺失时退回最新价，不能返回 0。
func TestFillEmptyBook(t *testing.T) {
	tk := Tick{Last: 123.5}
	if got := tk.FillBuy(5); got != 123.5 {
		t.Errorf("空盘口买入应退回 last 123.5，得 %.4f", got)
	}
	if got := tk.FillSell(5); got != 123.5 {
		t.Errorf("空盘口卖出应退回 last 123.5，得 %.4f", got)
	}
	// 挂单量为 0 但价格有值：也应退回 last（无量等于不可成交）
	tk2 := Tick{Last: 50, Asks: [5]Level{{Px: 51}}}
	if got := tk2.FillBuy(1); got != 50 {
		t.Errorf("挂单量为 0 应退回 last 50，得 %.4f", got)
	}
}
