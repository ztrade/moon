//go:build !cgo

package ctp

import (
	"context"
	"fmt"

	live "github.com/ztrade/moon/live"
)

const noCGO = "ctp: 当前二进制未启用 cgo，无法使用 CTP 适配器（需要 g++ 与 CTP Linux64 动态库）"

// Feed 是 !cgo 构建下的占位类型。
type Feed struct{ cfg Config }

// Broker 是 !cgo 构建下的占位类型。
type Broker struct {
	cfg    Config
	events chan live.BrokerEvent
}

func NewFeed(cfg Config, symbols []Symbol) *Feed { return &Feed{cfg: cfg} }

func (f *Feed) Name() string                                          { return "CTP 行情" }
func (f *Feed) Start(ctx context.Context, out chan<- live.Tick) error { return fmt.Errorf(noCGO) }
func (f *Feed) Close() error                                          { return nil }
func (f *Feed) Status() (bool, string)                                { return false, "未启用 cgo" }
func (f *Feed) Subscribe(symbols []string) error                      { return fmt.Errorf(noCGO) }

func NewBroker(cfg Config, symbols []Symbol) *Broker {
	return &Broker{cfg: cfg, events: make(chan live.BrokerEvent)}
}

func (b *Broker) Name() string                    { return "CTP 交易" }
func (b *Broker) Start(ctx context.Context) error { return fmt.Errorf(noCGO) }
func (b *Broker) Close() error                    { return nil }
func (b *Broker) PlaceOrder(req live.OrderRequest) error {
	return fmt.Errorf(noCGO)
}
func (b *Broker) CancelOrder(clientID string) error { return fmt.Errorf(noCGO) }
func (b *Broker) Events() <-chan live.BrokerEvent   { return b.events }
func (b *Broker) Ready() bool                       { return false }
func (b *Broker) Status() (bool, string)            { return false, "未启用 cgo" }
