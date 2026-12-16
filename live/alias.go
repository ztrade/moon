package live

import (
	"math"
	"time"

	"github.com/ztrade/moon/core"
)

type Bar = core.Bar
type Spec = core.Spec
type Level = core.Level
type Tick = core.Tick
type Dir = core.Dir
type ExitReason = core.ExitReason
type Position = core.Position
type Trade = core.Trade
type Context = core.Context
type Strategy = core.Strategy
type StatefulStrategy = core.StatefulStrategy
type ParamDef = core.ParamDef
type Params = core.Params

const (
	Flat  = core.Flat
	Long  = core.Long
	Short = core.Short

	ExitStop   = core.ExitStop
	ExitTarget = core.ExitTarget
	ExitFlat   = core.ExitFlat
	ExitSignal = core.ExitSignal
	ExitEnd    = core.ExitEnd
)

var cst = time.FixedZone("CST", 8*3600)

func LookupSpec(code string) (Spec, bool) { return core.LookupSpec(code) }
func TradingDay(ts int64) int             { return core.TradingDay(ts) }
func FlatWindow(ts int64, spec Spec, flatBefore int) bool {
	return core.FlatWindow(ts, spec, flatBefore)
}
func OpenBlackout(ts int64) bool { return core.OpenBlackout(ts) }
func TradingSessionStart(ts int64, spec Spec) (int64, bool) {
	return core.TradingSessionStart(ts, spec)
}
func InTradingSession(ts int64, spec Spec) bool { return core.InTradingSession(ts, spec) }
func parseTradingDay(s string) int              { return core.ParseTradingDay(s) }
func AggregateTicks(ticks []Tick, period int64) []Bar {
	return core.AggregateTicks(ticks, period)
}
func validOHLC(b Bar) bool { return core.ValidOHLC(b) }

func validPrice(v float64) bool {
	return v > 0 && v < 1e15 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func tickDay(t Tick) int {
	if t.TradingDay != "" {
		if d := parseTradingDay(t.TradingDay); d != 0 {
			return d
		}
	}
	return TradingDay(int64(t.Ts))
}

func barDay(b Bar) int {
	if b.TradingDay != 0 {
		return b.TradingDay
	}
	return TradingDay(b.Start)
}
