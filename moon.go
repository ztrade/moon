// Package moon 是面向国内商品期货的交易内核公共门面：共享类型来自 core，
// 回测入口来自 backtest，实盘引擎来自 live。策略仓库只依赖本包即可同时使用
// 回测与实盘。
package moon

import core "github.com/ztrade/moon/core"

type Bar = core.Bar
type Spec = core.Spec
type SpecRule = core.SpecRule
type SpecFile = core.SpecFile
type Level = core.Level
type Tick = core.Tick
type TickFeed = core.TickFeed
type TickAgg = core.TickAgg
type Dir = core.Dir
type ExitReason = core.ExitReason
type Position = core.Position
type Trade = core.Trade
type Context = core.Context
type Strategy = core.Strategy
type StatefulStrategy = core.StatefulStrategy
type ParamDef = core.ParamDef
type Params = core.Params
type RiskStats = core.RiskStats
type DailyCross = core.DailyCross
type DailyReturnsEnd = core.DailyReturnsEnd
type Stats = core.Stats
type RollSchedule = core.RollSchedule
type Roll = core.Roll
type RollCoverage = core.RollCoverage
type RollRecord = core.RollRecord
type RollMode = core.RollMode
type AdjustMode = core.AdjustMode
type ContractContext = core.ContractContext

const (
	Flat  = core.Flat
	Long  = core.Long
	Short = core.Short

	ExitStop   = core.ExitStop
	ExitTarget = core.ExitTarget
	ExitFlat   = core.ExitFlat
	ExitSignal = core.ExitSignal
	ExitEnd    = core.ExitEnd
	ExitRoll   = core.ExitRoll

	RollNone     = core.RollNone
	RollFlat     = core.RollFlat
	RollTransfer = core.RollTransfer

	AdjustNone  = core.AdjustNone
	AdjustDiff  = core.AdjustDiff
	AdjustRatio = core.AdjustRatio
)

func AggregateTicks(ticks []Tick, period int64) []Bar { return core.AggregateTicks(ticks, period) }
func NewTickAgg(period int64) *TickAgg                { return core.NewTickAgg(period) }
func TradingDay(ts int64) int                         { return core.TradingDay(ts) }
func FlatWindow(ts int64, spec Spec, flatBefore int) bool {
	return core.FlatWindow(ts, spec, flatBefore)
}
func TradingSessionStart(ts int64, spec Spec) (int64, bool) {
	return core.TradingSessionStart(ts, spec)
}
func InTradingSession(ts int64, spec Spec) bool            { return core.InTradingSession(ts, spec) }
func ParseTradingDay(s string) int                         { return core.ParseTradingDay(s) }
func LoadRollSchedule(path string) (*RollSchedule, error)  { return core.LoadRollSchedule(path) }
func ParseRollSchedule(data []byte) (*RollSchedule, error) { return core.ParseRollSchedule(data) }
func SaveRollSchedule(path string, s *RollSchedule) error  { return core.SaveRollSchedule(path, s) }
func ParseRollMode(s string) (RollMode, error)             { return core.ParseRollMode(s) }
func ParseAdjustMode(s string) (AdjustMode, error)         { return core.ParseAdjustMode(s) }
func ValidOHLC(b Bar) bool                                 { return core.ValidOHLC(b) }
func Register(name string, ctor func() Strategy)           { core.Register(name, ctor) }
func New(name string) (Strategy, error)                    { return core.New(name) }
func Names() []string                                      { return core.Names() }
func FillDefaults(s Strategy, p Params) Params             { return core.FillDefaults(s, p) }
func RegisterSpec(s Spec)                                  { core.RegisterSpec(s) }
func LookupSpec(code string) (Spec, bool)                  { return core.LookupSpec(code) }
func BuiltinSpec(code string) (Spec, bool)                 { return core.BuiltinSpec(code) }
func BuiltinCodes() []string                               { return core.BuiltinCodes() }
func LoadSpecFile(path string) ([]string, error)           { return core.LoadSpecFile(path) }
func DumpSpecs() SpecFile                                  { return core.DumpSpecs() }
func CalcStats(rs []float64) Stats                         { return core.CalcStats(rs) }
func MaxDrawdown(init float64, eq []float64) float64       { return core.MaxDrawdown(init, eq) }
func RS(trades []Trade) []float64                          { return core.RS(trades) }
func NetPerRisk(trades []Trade) float64                    { return core.NetPerRisk(trades) }
func SplitHalf(trades []Trade) (Stats, Stats)              { return core.SplitHalf(trades) }
func DailyReturns(bars []Bar, equity []float64, init float64, end DailyReturnsEnd) []float64 {
	return core.DailyReturns(bars, equity, init, end)
}
func CalcRisk(daily []float64, maxDD float64) RiskStats { return core.CalcRisk(daily, maxDD) }
