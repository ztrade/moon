package backtest

import "testing"

// 费率语义的守门测试。
//
// 关键约定：FeeOpen / FeeClose / FeeToday 三字段必须全部填写，
// **0 表示免费**，不是「未配置」。
// 早期实现用 `if FeeToday > 0` 回落 FeeClose，把 bu/fu 的「平今免费」
// 按平昨费率收费——而日内策略几乎全是平今，偏差直接进结论。
func TestFeeSemantics(t *testing.T) {
	// 按成交额计费 + 平今免费（bu：开/平昨 万分之0.5，平今 0）
	bu, ok := LookupSpec("bu")
	if !ok {
		t.Fatal("bu 未注册")
	}
	if f := feeOf(bu, 35000, 1, true, 1); f != 0 {
		t.Errorf("bu 平今应免费，得 %.4f", f)
	}
	if f, want := feeOf(bu, 35000, 1, false, 1), 35000*0.5/10000; f != want {
		t.Errorf("bu 平昨应 %.4f，得 %.4f", want, f)
	}
	if f, want := feeOf(bu, 35000, 2, false, 1), 2*35000*0.5/10000; f != want {
		t.Errorf("bu 平昨 2 手应 %.4f，得 %.4f", want, f)
	}

	// 按手计费 + 平今加收（ap：开/平昨 5 元/手，平今 10 元/手）
	ap, ok := LookupSpec("ap")
	if !ok {
		t.Fatal("ap 未注册")
	}
	if f := feeOf(ap, 60000, 3, false, 1); f != 15 {
		t.Errorf("ap 平昨 3 手应 15 元，得 %.2f", f)
	}
	if f := feeOf(ap, 60000, 3, true, 1); f != 30 {
		t.Errorf("ap 平今 3 手应 30 元，得 %.2f", f)
	}

	// FeeMult 放大成本（作为滑点代理）
	if f := feeOf(ap, 60000, 1, false, 2); f != 10 {
		t.Errorf("ap FeeMult=2 应 10 元，得 %.2f", f)
	}
}

// feeOf 复算**平仓**费率（开仓口径见 TestOpenFeeUsesFeeOpen）。
func feeOf(s Spec, px, lots float64, isToday bool, mult float64) float64 {
	rate := s.FeeClose
	if isToday {
		rate = s.FeeToday
	}
	if s.FeeByMoney {
		return px * lots * rate / 10000.0 * mult
	}
	return lots * rate * mult
}

// 开仓必须用 FeeOpen，不能走平昨费率。FeeOpen/FeeClose 不同的品种
// （按月份分化的费率很常见）会因这个口径把开仓成本算错。
func TestOpenFeeUsesFeeOpen(t *testing.T) {
	e := &engine{
		cfg:  Config{FeeMult: 1},
		spec: Spec{Code: "zz", FeeOpen: 3, FeeClose: 2, FeeToday: 5},
	}
	if got := e.fee(100, 2, true, false); got != 6 {
		t.Errorf("开仓 2 手应按 FeeOpen=3 收 6 元，得 %.2f", got)
	}
	if got := e.fee(100, 2, false, false); got != 4 {
		t.Errorf("平昨 2 手应按 FeeClose=2 收 4 元，得 %.2f", got)
	}
	if got := e.fee(100, 2, false, true); got != 10 {
		t.Errorf("平今 2 手应按 FeeToday=5 收 10 元，得 %.2f", got)
	}
}
