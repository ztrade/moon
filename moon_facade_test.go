package moon_test

import (
	"context"
	"testing"

	"github.com/ztrade/moon"
)

type facadeStrategy struct{}

func (facadeStrategy) Name() string               { return "facade" }
func (facadeStrategy) ParamSpec() []moon.ParamDef { return nil }
func (facadeStrategy) Init(p moon.Params) error   { return nil }
func (facadeStrategy) OnTick(c moon.Context)      {}
func (facadeStrategy) OnBar(c moon.Context)       {}

// 编译期确认根包门面保留旧公共 API 的类型别名/方法集合与入口函数。
func TestFacadeAPICompatibility(t *testing.T) {
	var _ moon.Strategy = facadeStrategy{}
	var _ interface {
		Start(context.Context) error
		Stop()
		Snapshot() moon.LiveSnapshot
		Events() <-chan moon.LiveEvent
	} = (*moon.LiveEngine)(nil)
	var _ interface {
		Ticks(from, to int64) ([]moon.Tick, error)
		BarsFromTicks(from, to int64, period int64) ([]moon.Bar, error)
	} = (*moon.TDFeed)(nil)
	var _ func(moon.Strategy, moon.Config) (*moon.Result, error) = moon.Run
	var _ func(moon.Strategy, moon.PortfolioConfig) (*moon.Result, error) = moon.RunPortfolio
	var _ func(moon.Strategy, moon.LiveConfig) (*moon.LiveEngine, error) = moon.NewLive
	_ = moon.AggregateTicks
	_ = moon.TradingSessionStart
	_ = moon.IsActiveOrderStatus
}
