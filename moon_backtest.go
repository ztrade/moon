package moon

import "github.com/ztrade/moon/backtest"

type Config = backtest.Config
type Result = backtest.Result
type SymbolConfig = backtest.SymbolConfig
type PortfolioConfig = backtest.PortfolioConfig
type TDFeed = backtest.TDFeed
type RollDay = backtest.RollDay
type RollSnapshot = backtest.RollSnapshot
type RollGenOptions = backtest.RollGenOptions

func Run(s Strategy, cfg Config) (*Result, error) { return backtest.Run(s, cfg) }
func RunPortfolio(s Strategy, cfg PortfolioConfig) (*Result, error) {
	return backtest.RunPortfolio(s, cfg)
}
func NewTDFeed(baseURL, user, pass, symbol string, mult float64) (*TDFeed, error) {
	return backtest.NewTDFeed(baseURL, user, pass, symbol, mult)
}
func NewTDFeedWithRoll(baseURL, user, pass, symbol string, mult float64,
	schedule *RollSchedule, multFor func(contract string) float64) (*TDFeed, error) {
	return backtest.NewTDFeedWithRoll(baseURL, user, pass, symbol, mult, schedule, multFor)
}
func ParseRollRule(rule string) (metric string, leadDays int, canonical string, err error) {
	return backtest.ParseRollRule(rule)
}
func GenerateRollSchedule(symbol string, days []RollDay, opt RollGenOptions) (*RollSchedule, error) {
	return backtest.GenerateRollSchedule(symbol, days, opt)
}
func QueryTDengineRollDays(baseURL, user, pass, symbol string, from, to int64) ([]RollDay, error) {
	return backtest.QueryTDengineRollDays(baseURL, user, pass, symbol, from, to)
}
func FetchRollScheduleFromCtpMonitor(baseURL, symbol string, from, to int64, opt RollGenOptions) (*RollSchedule, error) {
	return backtest.FetchRollScheduleFromCtpMonitor(baseURL, symbol, from, to, opt)
}
