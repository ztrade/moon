package backtest

import (
	"time"

	"github.com/ztrade/moon/core"
)

type Bar = core.Bar
type Spec = core.Spec
type SpecRule = core.SpecRule
type SpecFile = core.SpecFile
type Level = core.Level
type Tick = core.Tick
type TickFeed = core.TickFeed
type Dir = core.Dir
type ExitReason = core.ExitReason
type Position = core.Position
type Trade = core.Trade
type Context = core.Context
type ContractContext = core.ContractContext
type Strategy = core.Strategy
type Order = core.Order
type ParamDef = core.ParamDef
type Params = core.Params
type RiskStats = core.RiskStats
type Stats = core.Stats
type DailyCross = core.DailyCross
type DailyReturnsEnd = core.DailyReturnsEnd
type RollSchedule = core.RollSchedule
type Roll = core.Roll
type RollCoverage = core.RollCoverage
type RollRecord = core.RollRecord
type RollMode = core.RollMode
type AdjustMode = core.AdjustMode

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

	OrderPending  = core.OrderPending
	OrderWorking  = core.OrderWorking
	OrderPartial  = core.OrderPartial
	OrderFilled   = core.OrderFilled
	OrderRejected = core.OrderRejected
	OrderCanceled = core.OrderCanceled
)

var cst = time.FixedZone("CST", 8*3600)

func AggregateTicks(ticks []Tick, period int64) []Bar { return core.AggregateTicks(ticks, period) }
func TradingDay(ts int64) int                         { return core.TradingDay(ts) }
func FlatWindow(ts int64, spec Spec, flatBefore int) bool {
	return core.FlatWindow(ts, spec, flatBefore)
}
func parseTradingDay(s string) int                   { return core.ParseTradingDay(s) }
func MaxDrawdown(init float64, eq []float64) float64 { return core.MaxDrawdown(init, eq) }
func DailyReturns(bars []Bar, equity []float64, init float64, end DailyReturnsEnd) []float64 {
	return core.DailyReturns(bars, equity, init, end)
}
func CalcRisk(daily []float64, maxDD float64) RiskStats { return core.CalcRisk(daily, maxDD) }

func RegisterSpec(s Spec)                        { core.RegisterSpec(s) }
func LookupSpec(code string) (Spec, bool)        { return core.LookupSpec(code) }
func BuiltinSpec(code string) (Spec, bool)       { return core.BuiltinSpec(code) }
func BuiltinCodes() []string                     { return core.BuiltinCodes() }
func LoadSpecFile(path string) ([]string, error) { return core.LoadSpecFile(path) }
func DumpSpecs() SpecFile                        { return core.DumpSpecs() }
func CalcStats(rs []float64) Stats               { return core.CalcStats(rs) }
func RS(trades []Trade) []float64                { return core.RS(trades) }
func NetPerRisk(trades []Trade) float64          { return core.NetPerRisk(trades) }
func SplitHalf(trades []Trade) (Stats, Stats)    { return core.SplitHalf(trades) }
func TradingSessionStart(ts int64, spec Spec) (int64, bool) {
	return core.TradingSessionStart(ts, spec)
}
func InTradingSession(ts int64, spec Spec) bool { return core.InTradingSession(ts, spec) }
