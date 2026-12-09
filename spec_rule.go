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

// rulePriority 规则的优先级档位，与 matchScore 的打分保持一致。
// 用于校验「重复合约是否真的冲突」：不同档位的重复是合法的覆盖关系。
func rulePriority(r *SpecRule) int {
	hasC, hasM := len(r.Contracts) > 0, len(r.Months) > 0
	switch {
	case hasC && hasM:
		return 150
	case hasC:
		return 100
	case hasM:
		return 50
	}
	return 0
}

// matchScore 返回该规则对合约的匹配程度，-1 表示不匹配。
// 越具体分越高：具体合约 > 按月份 > 无条件。
func (r *SpecRule) matchScore(contract string, year, month int, haveYM bool) int {
	// ★ 多个条件同时给定时必须**全部满足**（结构体注释的约定）。
	// 早期写法是「命中合约就 return」，Months 直接被跳过——
	// 「特定合约且指定月份」的规则会在月份不符时照样生效。
	hasC, hasM := len(r.Contracts) > 0, len(r.Months) > 0
	if hasC {
		hit := false
		for _, c := range r.Contracts {
			if strings.EqualFold(c, contract) {
				hit = true
				break
			}
		}
		if !hit {
			return -1
		}
	}
	if hasM {
		if !haveYM {
			return -1
		}
		hit := false
		for _, m := range r.Months {
			if m == month {
				hit = true
				break
			}
		}
		if !hit {
			return -1
		}
	}
	// 打分：条件越多越具体，优先级越高
	switch {
	case hasC && hasM:
		return 150
	case hasC:
		return 100
	case hasM:
		return 50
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
	// 核心判据：两条规则冲突，当且仅当
	//   ① 它们**实际生效**于同一个合约（合约列在 Contracts 里，且该合约的月份
	//      满足 Months 条件；无 Months 则视为任何月份都满足）；
	//   ② 生效后 priority 相同——同档时谁胜出取决于摆放顺序。
	//
	// 只记「实际生效的 (合约, 档位)」是关键。声明了但该规则根本不覆盖的合约
	// 不能算进去：例如
	//   A: contracts=[fu2601,fu2605], months=[5]  → 实际只管 fu2605
	//   B: contracts=[fu2601,fu2609], months=[5]  → 实际只管 fu2609
	// 两条都写了 fu2601，却都不会作用于它（fu2601 的月份是 1）。
	type seenKey struct {
		contract string
		prio     int
	}
	seen := map[seenKey]bool{}
	monthSeen := map[int]int{} // 纯月份规则：月份 → 首次出现的规则下标

	for i, r := range s.Rules {
		prio := rulePriority(&r)

		for _, m := range r.Months {
			if m < 1 || m > 12 {
				return fmt.Errorf("%s: 规则 %d 的月份 %d 非法", s.Code, i, m)
			}
		}
		if r.Mult != nil && *r.Mult <= 0 {
			return fmt.Errorf("%s: 规则 %d 的 mult 覆盖值必须 > 0（当前 %.4f）", s.Code, i, *r.Mult)
		}
		if r.MarginRate != nil && *r.MarginRate <= 0 {
			return fmt.Errorf("%s: 规则 %d 的 marginRate 覆盖值必须 > 0（当前 %.4f）", s.Code, i, *r.MarginRate)
		}
		for _, fv := range []struct {
			name string
			v    *float64
		}{{"feeOpen", r.FeeOpen}, {"feeClose", r.FeeClose}, {"feeToday", r.FeeToday}} {
			if fv.v != nil && *fv.v < 0 {
				return fmt.Errorf("%s: 规则 %d 的 %s 覆盖值不能为负（当前 %.4f）", s.Code, i, fv.name, *fv.v)
			}
		}

		live := 0 // 这条规则实际覆盖的合约数
		for _, c := range r.Contracts {
			k := strings.ToLower(c)
			_, cm, have := contractYM(c)
			if !have {
				return fmt.Errorf("%s: 规则 %d 的合约 %q 解析不出年月", s.Code, i, c)
			}
			if len(r.Months) > 0 {
				hit := false
				for _, m := range r.Months {
					if m == cm {
						hit = true
						break
					}
				}
				if !hit {
					continue // 该合约的月份不满足条件，不受这条规则影响
				}
			}
			live++
			sk := seenKey{contract: k, prio: prio}
			if seen[sk] {
				return fmt.Errorf("%s: 规则 %d 的合约 %q 与前面的同档规则同时生效，谁胜出取决于摆放顺序", s.Code, i, c)
			}
			seen[sk] = true
		}
		if len(r.Contracts) > 0 && live == 0 {
			return fmt.Errorf("%s: 规则 %d 的合约与月份条件永不匹配（死配置，覆盖值不会生效）", s.Code, i)
		}

		// 纯月份规则之间才检查月份重叠：它们同档（50），顺序决定结果。
		// 带 Contracts 的规则档位更高，与月份规则重叠是合法的覆盖关系。
		if len(r.Contracts) == 0 {
			for _, m := range r.Months {
				if j, ok := monthSeen[m]; ok {
					return fmt.Errorf("%s: 月份 %d 同时出现在规则 %d 与 %d，两者同为月份规则，匹配顺序会决定哪条生效", s.Code, m, j, i)
				}
				monthSeen[m] = i
			}
		}

		// 无条件规则合法，但只能有一条且必须在最后
		if len(r.Contracts) == 0 && len(r.Months) == 0 && i != len(s.Rules)-1 {
			return fmt.Errorf("%s: 第 %d 条是无条件规则，必须放在规则表最后", s.Code, i)
		}
	}
	return nil
}
