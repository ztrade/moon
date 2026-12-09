package moon

import (
	"fmt"
	"strconv"
	"strings"
)

// SpecRule 一条覆盖规则：对匹配的合约/月份改用不同的费率或保证金。
//
// 为什么需要它：真实费率表不是「一个品种一套费率」——
//   - 手续费按合约月份分化：fu 的 1/5/9 月合约万分之0.5、其他月万分之0.1、2607 万分之1；
//   - 保证金按合约调整：eb2612 板 7%、MA612-701 板 8% 保 9%。
//
// 字段一律用**指针**：nil 表示「沿用品种默认」，非 nil 才是覆盖值。
// 这避免了「0 到底是免费还是没配」的歧义——早期平今 bug 就是栽在这上面。
type SpecRule struct {
	// 匹配条件：多个条件同时给定时须全部满足；全为空表示无条件规则（优先级最低）。
	Contracts []string `json:"contracts,omitempty"` // 具体合约，如 ["fu2607"]
	Months    []int    `json:"months,omitempty"`    // 合约月份，如 [1,5,9]

	// 覆盖值，nil = 沿用默认。
	Mult       *float64 `json:"mult,omitempty"`
	MarginRate *float64 `json:"marginRate,omitempty"`
	FeeOpen    *float64 `json:"feeOpen,omitempty"`
	FeeClose   *float64 `json:"feeClose,omitempty"`
	FeeToday   *float64 `json:"feeToday,omitempty"`
	FeeByMoney *bool    `json:"feeByMoney,omitempty"`
}

// contractYM 从合约代码解析年月：fu2607 -> (2026, 7)。
// 支持 fu2607 / MA607 / ru2601 这几种常见写法。
func contractYM(contract string) (year, month int, ok bool) {
	if contract == "" {
		return 0, 0, false
	}
	digits := make([]byte, 0, 8)
	for i := 0; i < len(contract); i++ {
		if contract[i] >= '0' && contract[i] <= '9' {
			digits = append(digits, contract[i])
		}
	}
	switch len(digits) {
	case 3: // MA607 -> 2026 年 07 月（郑商所单数字月份）
		y, _ := strconv.Atoi(string(digits[0]))
		m, _ := strconv.Atoi(string(digits[1:]))
		return 2020 + y, m, m >= 1 && m <= 12
	case 4: // fu2607
		y, _ := strconv.Atoi(string(digits[:2]))
		m, _ := strconv.Atoi(string(digits[2:]))
		return 2000 + y, m, m >= 1 && m <= 12
	}
	return 0, 0, false
}

// matchScore 返回该规则对合约的匹配程度，-1 表示不匹配。
// 越具体分越高：具体合约 > 按月份 > 无条件。
func (r *SpecRule) matchScore(contract string, year, month int, haveYM bool) int {
	if len(r.Contracts) > 0 {
		for _, c := range r.Contracts {
			if strings.EqualFold(c, contract) {
				return 100
			}
		}
		return -1
	}
	if len(r.Months) > 0 {
		if !haveYM {
			return -1
		}
		for _, m := range r.Months {
			if m == month {
				return 50
			}
		}
		return -1
	}
	return 0
}

func (r *SpecRule) apply(dst *Spec) {
	if r.Mult != nil {
		dst.Mult = *r.Mult
	}
	if r.MarginRate != nil {
		dst.MarginRate = *r.MarginRate
	}
	if r.FeeOpen != nil {
		dst.FeeOpen = *r.FeeOpen
	}
	if r.FeeClose != nil {
		dst.FeeClose = *r.FeeClose
	}
	if r.FeeToday != nil {
		dst.FeeToday = *r.FeeToday
	}
	if r.FeeByMoney != nil {
		dst.FeeByMoney = *r.FeeByMoney
	}
}

// Effective 返回适用于指定合约的最终参数（默认值 + 最佳匹配规则）。
//
// contract 为空（用主力连续回测时的常态）表示不知道合约，只用品种默认值，
// 此时按月份分化的费率不会生效——这是已知偏差，须在报告里注明。
func (s Spec) Effective(contract string) Spec {
	out := s
	out.Rules = nil // 已折叠进字段，避免下游重复匹配
	if len(s.Rules) == 0 {
		return out
	}
	year, month, haveYM := contractYM(contract)
	best := -1
	bestIdx := -1
	for i := range s.Rules {
		sc := s.Rules[i].matchScore(contract, year, month, haveYM)
		if sc > best {
			best, bestIdx = sc, i
		}
	}
	if bestIdx >= 0 {
		s.Rules[bestIdx].apply(&out)
	}
	return out
}

// ValidateRules 校验规则表自身不自相矛盾（重复的具体合约、非法月份）。
func (s Spec) ValidateRules() error {
	seen := map[string]bool{}
	for i, r := range s.Rules {
		for _, c := range r.Contracts {
			k := strings.ToLower(c)
			if seen[k] {
				return fmt.Errorf("%s: 规则 %d 的合约 %q 与前面的规则重复", s.Code, i, c)
			}
			seen[k] = true
			if _, _, ok := contractYM(c); !ok {
				return fmt.Errorf("%s: 规则 %d 的合约 %q 解析不出年月", s.Code, i, c)
			}
		}
		for _, m := range r.Months {
			if m < 1 || m > 12 {
				return fmt.Errorf("%s: 规则 %d 的月份 %d 非法", s.Code, i, m)
			}
		}
		if len(r.Contracts) == 0 && len(r.Months) == 0 {
			// 无条件规则合法，但只能有一条，否则后者永远覆盖不到前者以外的情形
			if i != len(s.Rules)-1 {
				return fmt.Errorf("%s: 第 %d 条是无条件规则，必须放在规则表最后", s.Code, i)
			}
		}
	}
	return nil
}
