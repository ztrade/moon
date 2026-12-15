package moon

import "github.com/ztrade/moon/backtest"

type Config = backtest.Config
type Result = backtest.Result
type SymbolConfig = backtest.SymbolConfig
type PortfolioConfig = backtest.PortfolioConfig
type TDFeed = backtest.TDFeed

func Run(s Strategy, cfg Config) (*Result, error) { return backtest.Run(s, cfg) }
func RunPortfolio(s Strategy, cfg PortfolioConfig) (*Result, error) {
	return backtest.RunPortfolio(s, cfg)
}
func NewTDFeed(baseURL, user, pass, symbol string, mult float64) (*TDFeed, error) {
	return backtest.NewTDFeed(baseURL, user, pass, symbol, mult)
}
