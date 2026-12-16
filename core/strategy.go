package core

import (
	"fmt"
	"sort"
)

// ParamDef 一个参数的定义。参数一律用 float64 承载，取整时显式 Int()。
type ParamDef struct {
	Name    string
	Desc    string
	Default float64
	// Attr carries optional UI/runner metadata such as label, unit, kind,
	// min, max and step. It is intentionally generic so core stays free of
	// presentation dependencies.
	Attr map[string]string
}

// DescribedStrategy is an optional interface for strategies that expose a
// human-readable description to hosts and UIs.
type DescribedStrategy interface {
	Description() string
}

// Params 参数集合。未给出的键回落到 Default（由 Engine 在 Init 前补齐）。
type Params map[string]float64

// F 取浮点参数，缺失返回 0。
func (p Params) F(k string) float64 { return p[k] }

// I 取整型参数，缺失返回 0。
func (p Params) I(k string) int { return int(p[k]) }

// StatefulStrategy 可选接口：策略内部状态需要跨进程重启恢复时实现。
//
// SaveState 返回的字节由调用方（如实盘引擎）持久化；LoadState 在策略
// Init 之后、开始接收行情之前调用。实盘引擎要求返回值是合法 JSON，并会
// 把它原样嵌入状态文件。不要在状态里保存无法重建的指针/函数；SaveState
// 与 LoadState 在引擎锁内调用，不能回调引擎方法。
type StatefulStrategy interface {
	Strategy
	SaveState() ([]byte, error)
	LoadState(data []byte) error
}

// Strategy 策略接口。
//
// 两个回调，对应两种决策粒度：
//
//	OnTick —— 每个 tick 调用一次（tick 级决策：盘口、逐笔、瞬时突破）
//	OnBar  —— 每根 bar 收盘后调用一次（bar 级决策：分型、中枢、均线）
//
// 同一根 bar 内先逐 tick 调 OnTick，bar 收盘再调 OnBar。
//
// 组合回测（RunPortfolio）复用同一个接口：每个品种分别回调，策略用
// c.Symbol() 区分；HistoryOf / PositionOf 用于跨品种比较。
//
// 两者都是一等公民，不放可选接口：数据源和撮合都是 tick，把 tick 视图藏进
// 「额外接口」等于告诉使用者「这是补丁」。只用 bar 的策略把 OnTick 写成空方法即可——
type Strategy interface {
	// Name 策略名，需与 Register 的键一致。
	Name() string
	// ParamSpec 参数定义，用于补齐默认值与命令行校验。
	ParamSpec() []ParamDef
	// Init 在回测开始前调用一次。
	Init(p Params) error
	// OnTick 每个 tick 调用一次。c.Tick() 是当前这笔行情（含 5 档盘口）。
	// 在这里下的单由**下一个 tick** 的盘口成交——不允许当笔成交。
	OnTick(c Context)
	// OnBar 每根 bar 收盘后调用。c.Tick() 为 nil，c.History(n) 含刚收盘的这根。
	OnBar(c Context)
}

var registry = map[string]func() Strategy{}

// Register 注册策略构造器。策略包在 init() 里调用它。
func Register(name string, ctor func() Strategy) {
	if _, ok := registry[name]; ok {
		panic(fmt.Sprintf("moon: strategy %q registered twice", name))
	}
	registry[name] = ctor
}

// New 按名字创建策略。
func New(name string) (Strategy, error) {
	ctor, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("moon: unknown strategy %q (have %v)", name, Names())
	}
	return ctor(), nil
}

// Names 返回已注册的策略名（有序）。
func Names() []string {
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// FillDefaults 用 ParamSpec 补齐未给出的参数。
func FillDefaults(s Strategy, p Params) Params {
	out := make(Params, len(p)+8)
	for _, d := range s.ParamSpec() {
		out[d.Name] = d.Default
	}
	for k, v := range p {
		out[k] = v
	}
	return out
}
