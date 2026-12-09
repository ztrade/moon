package moon

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// SpecFile 是品种元数据的外部文件格式。
//
// 为什么要有它：乘数、保证金率、手续费都是**会变的业务数据**
// （交易所调费、换期货公司、保证金随时调整）。硬编码在框架源码里意味着
// 费率一变就要改框架、重编译，框架就永远冻结不了。
//
// 加载方式（runner）：
//
//	bt -spec ~/matters/交易/期货/品种参数.json -strategy ...
//
// 文件是纯 JSON，改费率不需要碰代码：
//
//	{
//	  "note": "交易所公布标准，不含期货公司加收",
//	  "specs": [
//	    {"code":"eb","exchange":"DCE","mult":5,"marginRate":14,
//	     "feeOpen":1,"feeClose":1,"feeToday":1,"nightEnd":2300}
//	  ]
//	}
//
// 语义要点（与 Spec 一致）：
//   - 三个费率字段**必须都写**，0 表示免费（如 bu/fu 平今为 0），不是「未配置」。
//   - feeByMoney=true 表示费率是「成交额万分之 X」，否则是「元/手」。
//   - 价格量纲是每手名义价，mult 只用于把 tick 的原始报价换算过来。
type SpecFile struct {
	// Note 记录这份数据的口径与来源，便于核对（不参与计算）。
	Note  string `json:"note,omitempty"`
	Specs []Spec `json:"specs"`
}

// LoadSpecFile 读取 JSON 并逐个注册（覆盖内置表）。
// 返回实际注册的品种代码，便于日志核对。
func LoadSpecFile(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f SpecFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(f.Specs) == 0 {
		return nil, fmt.Errorf("%s: specs 为空", path)
	}
	// 先全部校验，通过后再统一注册。
	// 边校验边 Register 会在中途失败时留下「半个配置文件生效」的全局状态——
	// 而全局规格表是进程级的，后面的回测会静默用上不该生效的规格。
	codes := make([]string, 0, len(f.Specs))
	codeSeen := map[string]bool{}
	for _, s := range f.Specs {
		if err := s.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		// 同一品种代码出现两次时，后者会静默覆盖前者——最终配置取决于文件顺序。
		k := strings.ToLower(s.Code)
		if codeSeen[k] {
			return nil, fmt.Errorf("%s: 品种代码 %q 重复出现", path, s.Code)
		}
		codeSeen[k] = true
	}
	for _, s := range f.Specs {
		RegisterSpec(s)
		codes = append(codes, s.Code)
	}
	return codes, nil
}

// Validate 拦住会让回测静默失真的配置错误。
//
// 已有教训：早期用「FeeToday > 0」判断是否配置平今，导致 bu/fu 的
// 「平今免费」被按平昨费率收费，而日内策略几乎全是平今——偏差直接进结论。
func (s Spec) Validate() error {
	if s.Code == "" {
		return fmt.Errorf("spec 缺少 code")
	}
	if s.Mult <= 0 {
		return fmt.Errorf("%s: mult 必须 > 0（当前 %.4f）", s.Code, s.Mult)
	}
	if s.MarginRate <= 0 {
		return fmt.Errorf("%s: marginRate 必须 > 0（当前 %.4f）", s.Code, s.MarginRate)
	}
	// 费率可以为 0（表示免费），但**不能为负**：负值在 fee() 里会变成
	// 手续费返还，反向增加现金，回测照样跑完、结果凭空变好。
	// 规则覆盖值（ValidateRules）早已拒绝负费率，基础规格这边漏了同样的检查。
	if s.FeeOpen < 0 || s.FeeClose < 0 || s.FeeToday < 0 {
		return fmt.Errorf("%s: 费率不能为负（open=%.4f close=%.4f today=%.4f）",
			s.Code, s.FeeOpen, s.FeeClose, s.FeeToday)
	}
	// 三个费率允许为 0（表示免费），但不能全为 0——大概率是漏填。
	if s.FeeOpen == 0 && s.FeeClose == 0 && s.FeeToday == 0 {
		return fmt.Errorf("%s: 三个费率全为 0，若是真免费请显式说明，否则是漏填", s.Code)
	}
	if s.NightEnd != 0 && (s.NightEnd < 100 || s.NightEnd > 2400) {
		return fmt.Errorf("%s: nightEnd 应为 HHMM（如 2300），当前 %d", s.Code, s.NightEnd)
	}
	return s.ValidateRules()
}

// DumpSpecs 把已注册的品种导出成 JSON（含内置表），用于生成初始配置文件。
func DumpSpecs() SpecFile {
	specMu.RLock()
	defer specMu.RUnlock()
	seen := map[string]bool{}
	out := SpecFile{Note: "导出快照；注意手续费为交易所公布标准，不含期货公司加收"}
	for _, s := range builtinSpecs {
		out.Specs = append(out.Specs, s)
		seen[s.Code] = true
	}
	for code, s := range extraSpecs {
		if !seen[code] {
			out.Specs = append(out.Specs, s)
		}
	}
	return out
}
