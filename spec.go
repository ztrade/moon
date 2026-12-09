package moon

import (
	"strings"
	"sync"
)

// builtinSpecs 内置的品种元数据（10 个可下单品种）。
//
// 来源：~/matters/交易/期货/保证金手续费标准-20261120-整理.csv（客户经理版）
//   - 乘数、公司保证金 D1 逐品种取自该表，**已含期货公司加收**，不要再乘系数。
//   - 手续费是**交易所公布标准**（表内「交易手续费（原文）」即交易所公告口径），
//     **不含期货公司加收**。实收通常更高，所以回测成本偏乐观，结论偏保守方向相反
//     —— 这一点必须写进报告，并用 -fee-mult 做敏感性对照。
//   - FeeOpen / FeeClose / FeeToday **三个都必须填**：0 表示免费（如 bu/fu 平今为 0），
//     不是「未配置」。引擎不会拿 0 去回落其它字段。
//   - 夜盘结束时间：能化 23:00；AP 无夜盘。
var builtinSpecs = map[string]Spec{
	"eb": {Code: "eb", Exchange: "DCE", Mult: 5, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300},
	"pp": {Code: "pp", Exchange: "DCE", Mult: 5, MarginRate: 13, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300},
	"l":  {Code: "l", Exchange: "DCE", Mult: 5, MarginRate: 13, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300},
	"eg": {Code: "eg", Exchange: "DCE", Mult: 10, MarginRate: 14, FeeOpen: 3, FeeClose: 3, FeeToday: 3, NightEnd: 2300},
	"jm": {Code: "jm", Exchange: "DCE", Mult: 60, MarginRate: 17, FeeOpen: 1, FeeClose: 1, FeeToday: 1, FeeByMoney: true, NightEnd: 2300},

	"bu": {Code: "bu", Exchange: "SHFE", Mult: 10, MarginRate: 18, FeeOpen: 0.5, FeeClose: 0.5, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},
	"fu": {Code: "fu", Exchange: "SHFE", Mult: 10, MarginRate: 22, FeeOpen: 0.1, FeeClose: 0.1, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},
	"br": {Code: "br", Exchange: "SHFE", Mult: 5, MarginRate: 17, FeeOpen: 0.2, FeeClose: 0.2, FeeToday: 0.2, FeeByMoney: true, NightEnd: 2300},

	"ap": {Code: "ap", Exchange: "CZCE", Mult: 10, MarginRate: 14, FeeOpen: 5, FeeClose: 5, FeeToday: 10, NightEnd: 0},
	"ma": {Code: "ma", Exchange: "CZCE", Mult: 10, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 1, FeeByMoney: true, NightEnd: 2300},
}

var (
	specMu sync.RWMutex
	// extraSpecs 由使用方通过 RegisterSpec 注入：新增品种，或覆盖内置表里会变的费率/保证金。
	extraSpecs = map[string]Spec{}
)

// RegisterSpec 注册（或覆盖）品种元数据。
//
// 为什么允许外部注入：乘数/保证金/手续费是**会变的业务数据**，
// 客户经理版表一改就要改框架，等于框架永远「稳定」不了。
// 所以框架只带一份初始表，业务侧可随时覆盖。
func RegisterSpec(s Spec) {
	code := strings.ToLower(strings.TrimSpace(s.Code))
	if code == "" {
		return
	}
	s.Code = code
	specMu.Lock()
	extraSpecs[code] = s
	specMu.Unlock()
}

// LookupSpec 查品种元数据：先查外部注册，再回落内置表。
func LookupSpec(code string) (Spec, bool) {
	code = strings.ToLower(strings.TrimSpace(code))
	specMu.RLock()
	s, ok := extraSpecs[code]
	specMu.RUnlock()
	if ok {
		return s, true
	}
	s, ok = builtinSpecs[code]
	return s, ok
}

// BuiltinSpec 取内置品种元数据（不含外部注册的）。保留给需要区分来源的调用方。
func BuiltinSpec(code string) (Spec, bool) {
	s, ok := builtinSpecs[code]
	return s, ok
}

// BuiltinCodes 返回内置品种代码（无序）。
func BuiltinCodes() []string {
	out := make([]string, 0, len(builtinSpecs))
	for k := range builtinSpecs {
		out = append(out, k)
	}
	return out
}
