package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RollMode 主连换月时引擎的处理方式。
type RollMode string

const (
	// RollNone 不处理换月（兼容旧行为；传入 schedule 时默认用 RollFlat）。
	RollNone RollMode = "none"
	// RollFlat 换月前强平旧合约：撤掉旧合约挂单，按旧合约最后一笔行情平仓，
	// 不把持仓带过换月跳空。最保守，也不会把基差跳空当成盈亏。
	RollFlat RollMode = "flat"
	// RollTransfer 自动移仓：旧合约平仓、新合约等量反向开仓，两边都计手续费和
	// 盘口冲击，止损/止盈按换月价差平移。结果里的逐笔会记录真实换月成本。
	RollTransfer RollMode = "transfer"
)

// ParseRollMode 解析命令行/配置里的换月模式。
func ParseRollMode(s string) (RollMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "flat":
		return RollFlat, nil
	case "none", "off":
		return RollNone, nil
	case "transfer", "roll":
		return RollTransfer, nil
	}
	return "", fmt.Errorf("未知换月模式 %q（可选 flat / transfer / none）", s)
}

// AdjustMode 策略 History 里连续价格的复权口径。成交、止损、权益与保证金
// 始终使用真实合约原始价，只有 History/HistoryOf 返回的副本按它转换。
type AdjustMode string

const (
	AdjustNone  AdjustMode = "none"
	AdjustDiff  AdjustMode = "diff"  // 价差复权：旧价 + (新合约换月价 - 旧合约换月价)
	AdjustRatio AdjustMode = "ratio" // 比例复权：旧价 * (新合约换月价 / 旧合约换月价)
)

// ParseAdjustMode 解析复权口径。
func ParseAdjustMode(s string) (AdjustMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "diff":
		return AdjustDiff, nil
	case "none", "off":
		return AdjustNone, nil
	case "ratio":
		return AdjustRatio, nil
	}
	return "", fmt.Errorf("未知复权口径 %q（可选 diff / ratio / none）", s)
}

// RollCoverage 换月表覆盖的日期范围 [From, To)，格式 YYYY-MM-DD（CST）。
// 回测区间超出覆盖时必须报错或重新生成，不能拿过期映射静默跑。
type RollCoverage struct {
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// Roll 一次换月事件：从 SwitchTs（unix 秒）起使用 New，之前使用 Old。
// SwitchTs 对应新交易日的起始行情时刻（夜盘品种是 21:00 前一自然日）。
type Roll struct {
	TradingDay int    `json:"trading_day,omitempty"` // 新合约生效的交易日 YYYYMMDD
	SwitchTs   int64  `json:"switch_ts"`             // 切换时刻：ts >= SwitchTs 用 New
	Old        string `json:"old"`
	New        string `json:"new"`
	Reason     string `json:"reason,omitempty"`
}

// RollSchedule 本地 JSON 保存的主力连续换月映射。
type RollSchedule struct {
	Version     int          `json:"version"`
	Symbol      string       `json:"symbol"`
	Initial     string       `json:"initial,omitempty"` // 首个换月之前使用的合约（可省略，默认首个 Roll.Old）
	Rule        string       `json:"rule,omitempty"`
	Source      string       `json:"source,omitempty"`
	GeneratedAt string       `json:"generated_at,omitempty"`
	Coverage    RollCoverage `json:"coverage,omitempty"`
	Rolls       []Roll       `json:"rolls"`
}

// RollSegment 连续行情按合约切分后的一个时间段 [From, To)。
type RollSegment struct {
	Contract string
	From     int64
	To       int64
}

// RollRecord 回测中实际触发的换月记录，用于报告与核对。
type RollRecord struct {
	Symbol     string  `json:"symbol,omitempty"`
	Old        string  `json:"old"`
	New        string  `json:"new"`
	Ts         int64   `json:"ts"`
	TradingDay int     `json:"trading_day,omitempty"`
	OldPx      float64 `json:"old_px,omitempty"`
	NewPx      float64 `json:"new_px,omitempty"`
	Lots       float64 `json:"lots,omitempty"`
	Fees       float64 `json:"fees,omitempty"`
	Action     string  `json:"action,omitempty"` // flat / transfer
	Reason     string  `json:"reason,omitempty"`
}

var rollCST = time.FixedZone("CST", 8*3600)

func cloneRollSchedule(s *RollSchedule) *RollSchedule {
	if s == nil {
		return nil
	}
	c := *s
	c.Rolls = append([]Roll(nil), s.Rolls...)
	return &c
}

// normalizeRollSchedule 做加载后的规范化（只改持久化无关的大小写/空白）。
func normalizeRollSchedule(s *RollSchedule) {
	if s.Version == 0 {
		s.Version = 1
	}
	s.Symbol = strings.ToLower(strings.TrimSpace(s.Symbol))
	s.Initial = strings.TrimSpace(s.Initial)
	s.Rule = strings.TrimSpace(s.Rule)
	s.Source = strings.TrimSpace(s.Source)
	s.GeneratedAt = strings.TrimSpace(s.GeneratedAt)
	s.Coverage.From = strings.TrimSpace(s.Coverage.From)
	s.Coverage.To = strings.TrimSpace(s.Coverage.To)
	for i := range s.Rolls {
		s.Rolls[i].Old = strings.TrimSpace(s.Rolls[i].Old)
		s.Rolls[i].New = strings.TrimSpace(s.Rolls[i].New)
		s.Rolls[i].Reason = strings.TrimSpace(s.Rolls[i].Reason)
	}
}

// Validate 校验换月表的字段与时间顺序。错误必须让回测直接失败：
// 坏映射会让引擎在错误的时间切到错误合约，比没有换月表更危险。
func (s *RollSchedule) Validate() error {
	if s == nil {
		return fmt.Errorf("moon: nil roll schedule")
	}
	if s.Version != 0 && s.Version != 1 {
		return fmt.Errorf("moon: roll schedule version %d 不支持（当前只支持 1）", s.Version)
	}
	if s.Symbol == "" {
		return fmt.Errorf("moon: roll schedule 缺少 symbol")
	}
	if s.Coverage.From != "" || s.Coverage.To != "" {
		if s.Coverage.From == "" || s.Coverage.To == "" {
			return fmt.Errorf("moon: roll schedule coverage 的 from/to 必须同时提供")
		}
		f, err := parseRollDate(s.Coverage.From)
		if err != nil {
			return fmt.Errorf("moon: roll schedule coverage.from: %w", err)
		}
		t, err := parseRollDate(s.Coverage.To)
		if err != nil {
			return fmt.Errorf("moon: roll schedule coverage.to: %w", err)
		}
		if t <= f {
			return fmt.Errorf("moon: roll schedule coverage.to 必须晚于 coverage.from")
		}
	}
	if s.Initial != "" && len(s.Rolls) > 0 && s.Initial != s.Rolls[0].Old {
		return fmt.Errorf("moon: roll schedule initial=%q 与首个换月 old=%q 不一致", s.Initial, s.Rolls[0].Old)
	}
	if len(s.Rolls) == 0 && s.Initial == "" {
		return fmt.Errorf("moon: roll schedule 没有 rolls 时必须配置 initial 合约")
	}
	for i, r := range s.Rolls {
		if r.SwitchTs <= 0 {
			return fmt.Errorf("moon: roll schedule rolls[%d].switch_ts 必须 > 0", i)
		}
		if r.Old == "" || r.New == "" {
			return fmt.Errorf("moon: roll schedule rolls[%d] old/new 不能为空", i)
		}
		if strings.EqualFold(r.Old, r.New) {
			return fmt.Errorf("moon: roll schedule rolls[%d] old 与 new 相同（%s）", i, r.Old)
		}
		if i > 0 {
			prev := s.Rolls[i-1]
			if r.SwitchTs <= prev.SwitchTs {
				return fmt.Errorf("moon: roll schedule rolls[%d].switch_ts 必须严格递增", i)
			}
			if r.Old != prev.New {
				return fmt.Errorf("moon: roll schedule 不连续：rolls[%d].old=%q != rolls[%d].new=%q",
					i, r.Old, i-1, prev.New)
			}
		}
	}
	return nil
}

func parseRollDate(s string) (int64, error) {
	t, err := time.ParseInLocation("2006-01-02", s, rollCST)
	if err != nil {
		return 0, fmt.Errorf("日期 %q 需为 YYYY-MM-DD: %w", s, err)
	}
	return t.Unix(), nil
}

// ParseRollSchedule 解析 JSON 并校验。
func ParseRollSchedule(data []byte) (*RollSchedule, error) {
	var s RollSchedule
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("moon: 解析换月表失败: %w", err)
	}
	normalizeRollSchedule(&s)
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// LoadRollSchedule 从本地 JSON 读取换月表。
func LoadRollSchedule(path string) (*RollSchedule, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("moon: 读取换月表 %s: %w", path, err)
	}
	s, err := ParseRollSchedule(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// SaveRollSchedule 原子写入换月表 JSON（临时文件 + rename），避免中断留下半截文件。
func SaveRollSchedule(path string, s *RollSchedule) error {
	if s == nil {
		return fmt.Errorf("moon: nil roll schedule")
	}
	copyS := cloneRollSchedule(s)
	normalizeRollSchedule(copyS)
	if err := copyS.Validate(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(copyS, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Hash 返回换月表规范内容的 SHA-256（用于报告、缓存 key 与 Tag 指纹）。
func (s *RollSchedule) Hash() string {
	if s == nil {
		return ""
	}
	copyS := cloneRollSchedule(s)
	normalizeRollSchedule(copyS)
	// 用固定字段顺序的编码：encoding/json 对 slice/struct 顺序稳定。
	b, _ := json.Marshal(copyS)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ID 返回换月表哈希的前 16 位，便于放进缓存文件名与报告。
func (s *RollSchedule) ID() string {
	h := s.Hash()
	if len(h) > 16 {
		return h[:16]
	}
	return h
}

// CoverageRange 返回覆盖区间 [from, to) 的 unix 秒；未配置覆盖时 ok=false。
func (s *RollSchedule) CoverageRange() (from, to int64, ok bool, err error) {
	if s == nil || (s.Coverage.From == "" && s.Coverage.To == "") {
		return 0, 0, false, nil
	}
	if cerr := s.Validate(); cerr != nil {
		return 0, 0, false, cerr
	}
	f, err := parseRollDate(s.Coverage.From)
	if err != nil {
		return 0, 0, false, err
	}
	t, err := parseRollDate(s.Coverage.To)
	if err != nil {
		return 0, 0, false, err
	}
	return f, t, true, nil
}

// Covers 检查回测区间 [from, to) 是否被换月表覆盖。未配置 coverage 时视为通过。
func (s *RollSchedule) Covers(from, to int64) (bool, error) {
	cf, ct, ok, err := s.CoverageRange()
	if err != nil || !ok {
		return true, err
	}
	return from >= cf && to <= ct, nil
}

// ContractAt 返回 ts 时刻应使用的合约。ts 早于首个换月用 Initial/首个 Old，
// 晚于最后换月用最后 New。schedule 没有任何换月时只能返回 Initial。
func (s *RollSchedule) ContractAt(ts int64) (string, error) {
	if s == nil {
		return "", fmt.Errorf("moon: nil roll schedule")
	}
	if len(s.Rolls) == 0 {
		if s.Initial != "" {
			return s.Initial, nil
		}
		return "", fmt.Errorf("moon: 换月表没有 rolls/initial")
	}
	// 二分找最后一个 SwitchTs <= ts
	lo, hi := 0, len(s.Rolls)
	for lo < hi {
		mid := (lo + hi) / 2
		if s.Rolls[mid].SwitchTs <= ts {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		if s.Initial != "" {
			return s.Initial, nil
		}
		return s.Rolls[0].Old, nil
	}
	return s.Rolls[lo-1].New, nil
}

// RollAt 返回 ts 时刻生效的换月（如果 ts 正好位于某次换月之后且尚未再换月）。
// 没有命中时 ok=false。
func (s *RollSchedule) RollAt(ts int64) (Roll, bool) {
	if s == nil || len(s.Rolls) == 0 {
		return Roll{}, false
	}
	lo, hi := 0, len(s.Rolls)
	for lo < hi {
		mid := (lo + hi) / 2
		if s.Rolls[mid].SwitchTs <= ts {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return Roll{}, false
	}
	return s.Rolls[lo-1], true
}

// NextRoll 返回严格晚于 ts 的下一次换月。
func (s *RollSchedule) NextRoll(ts int64) (Roll, bool) {
	if s == nil {
		return Roll{}, false
	}
	for _, r := range s.Rolls {
		if r.SwitchTs > ts {
			return r, true
		}
	}
	return Roll{}, false
}

// Segments 把 [from, to) 按换月点切成连续合约段，每段内合约唯一。
// 边界语义：SwitchTs 所在时刻起归新合约（闭左开右）。
func (s *RollSchedule) Segments(from, to int64) ([]RollSegment, error) {
	if from >= to {
		return nil, nil
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	cur, err := s.ContractAt(from)
	if err != nil {
		return nil, err
	}
	out := make([]RollSegment, 0, 4)
	segFrom := from
	for _, r := range s.Rolls {
		if r.SwitchTs <= from {
			continue
		}
		if r.SwitchTs >= to {
			break
		}
		if r.SwitchTs > segFrom {
			out = append(out, RollSegment{Contract: cur, From: segFrom, To: r.SwitchTs})
		}
		cur = r.New
		segFrom = r.SwitchTs
	}
	out = append(out, RollSegment{Contract: cur, From: segFrom, To: to})
	return out, nil
}
