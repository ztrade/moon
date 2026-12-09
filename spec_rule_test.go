package moon

import "testing"

// 合约代码解析：主力连续之外的常见写法。
func TestContractYM(t *testing.T) {
	cases := []struct {
		in      string
		y, m    int
		ok      bool
		comment string
	}{
		{"fu2607", 2026, 7, true, "SHFE/DCE 四位"},
		{"MA607", 2026, 7, true, "CZCE 三位，单数字月份"},
		{"ru2601", 2026, 1, true, ""},
		{"", 0, 0, false, "空合约"},
		{"fu", 0, 0, false, "无数字"},
		{"fu2613", 2026, 13, false, "非法月份"},
	}
	for _, c := range cases {
		y, m, ok := contractYM(c.in)
		if ok != c.ok || (ok && (y != c.y || m != c.m)) {
			t.Errorf("%q: 得 (%d,%d,%v)，期望 (%d,%d,%v) %s", c.in, y, m, ok, c.y, c.m, c.ok, c.comment)
		}
	}
}

// 规则匹配优先级：具体合约 > 按月份 > 无条件。
func TestSpecEffectivePriority(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	base := Spec{
		Code: "fu", Mult: 10, MarginRate: 22,
		FeeOpen: 0.1, FeeClose: 0.1, FeeToday: 0, FeeByMoney: true,
		Rules: []SpecRule{
			{Months: []int{1, 5, 9}, FeeOpen: f(0.5), FeeClose: f(0.5), FeeToday: f(0)},
			{Contracts: []string{"fu2607"}, FeeOpen: f(1), FeeClose: f(1), FeeToday: f(3)},
		},
	}

	// 具体合约：取 2607 规则，即使它的月份 7 不在一月/五月/九月里
	if got := base.Effective("fu2607"); got.FeeOpen != 1 || got.FeeToday != 3 {
		t.Errorf("fu2607 应命中具体合约规则，得 %+v", got)
	}
	// 月份匹配：fu2601 落 1 月
	if got := base.Effective("fu2601"); got.FeeOpen != 0.5 || got.FeeToday != 0 {
		t.Errorf("fu2601 应命中月份规则，得 %+v", got)
	}
	// 都不匹配：回落默认档
	if got := base.Effective("fu2603"); got.FeeOpen != 0.1 || got.FeeToday != 0 {
		t.Errorf("fu2603 应用默认档，得 %+v", got)
	}
	// 空合约（主力连续）：只用默认档
	if got := base.Effective(""); got.FeeOpen != 0.1 {
		t.Errorf("空合约应用默认档，得 %+v", got)
	}
	// Rules 应被折叠掉，避免下游重复匹配
	if got := base.Effective("fu2607"); len(got.Rules) != 0 {
		t.Errorf("Effective 结果不应保留 Rules，得 %d 条", len(got.Rules))
	}
}

// 指针 nil 表示沿用默认，0 表示真的免费——两者不能混淆。
func TestSpecRuleZeroVsNil(t *testing.T) {
	zero := 0.0
	base := Spec{
		Code: "bu", Mult: 10, MarginRate: 18,
		FeeOpen: 0.5, FeeClose: 0.5, FeeToday: 0.5, FeeByMoney: true,
		Rules: []SpecRule{{Months: []int{1}, FeeToday: &zero}},
	}
	// 命中规则：FeeToday 显式置 0（免费），其它沿用默认
	got := base.Effective("bu2601")
	if got.FeeToday != 0 {
		t.Errorf("应显式置 0，得 %.4f", got.FeeToday)
	}
	if got.FeeOpen != 0.5 {
		t.Errorf("未覆盖的字段应沿用默认 0.5，得 %.4f", got.FeeOpen)
	}
	// 未命中：保持默认 0.5
	if got := base.Effective("bu2605"); got.FeeToday != 0.5 {
		t.Errorf("未命中规则应保持默认，得 %.4f", got.FeeToday)
	}
}

// 规则表自检：重复合约、非法月份、无条件规则不在最后。
func TestValidateRules(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	bad := []Spec{
		{Code: "a", Rules: []SpecRule{{Contracts: []string{"x2601"}}, {Contracts: []string{"X2601"}}}},
		{Code: "b", Rules: []SpecRule{{Months: []int{13}}}},
		{Code: "c", Rules: []SpecRule{{FeeOpen: f(1)}, {Months: []int{1}}}},
		{Code: "d", Rules: []SpecRule{{Contracts: []string{"nope"}}}},
	}
	for i := range bad {
		if err := bad[i].ValidateRules(); err == nil {
			t.Errorf("第 %d 例应报错，但没有", i)
		}
	}
	good := Spec{Code: "ok", Rules: []SpecRule{
		{Contracts: []string{"fu2607"}, FeeOpen: f(1)},
		{Months: []int{1, 5, 9}, FeeOpen: f(0.5)},
		{FeeOpen: f(0.1)},
	}}
	if err := good.ValidateRules(); err != nil {
		t.Errorf("合法规则表被误判：%v", err)
	}
}
