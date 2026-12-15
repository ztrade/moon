// Package ctp 把 github.com/ztrade/ctp 的 CTP MD/TD 绑定适配成 moon 的
// QuoteFeed / Broker。价格在适配器边界按合约乘数（Symbol.Multiplier）在
// CTP 原始报价与 moon 每手名义价之间转换。
package ctp

import (
	"path/filepath"
	"strings"
)

// Symbol 一个需要交易/订阅的合约。
type Symbol struct {
	ID         string  `json:"id"` // 柜台合约代码，如 AP2701
	Name       string  `json:"name,omitempty"`
	Key        string  `json:"key,omitempty"`
	Exchange   string  `json:"exchange"`
	Multiplier float64 `json:"multiplier"`
	TickSize   float64 `json:"tick_size"`
	MarginRate float64 `json:"margin_rate"`
}

// Config CTP 登录配置（MD/TD 共用账号）。
type Config struct {
	MDFront              string   `json:"md_front"`
	TDFront              string   `json:"td_front"`
	BrokerID             string   `json:"broker_id"`
	UserID               string   `json:"user_id"`
	Password             string   `json:"password"`
	AppID                string   `json:"app_id"`
	AuthCode             string   `json:"auth_code"`
	UserProductInfo      string   `json:"user_product_info"`
	InterfaceProductInfo string   `json:"interface_product_info"`
	FlowPath             string   `json:"flow_path"`
	Symbols              []string `json:"symbols"`
	UseUDP               bool     `json:"use_udp"`
	Multicast            bool     `json:"multicast"`
	Production           bool     `json:"production"`
}

// MDFlowPath 返回 CTP MD 流文件前缀。
func (c Config) MDFlowPath() string {
	base := strings.TrimSpace(c.FlowPath)
	if base == "" {
		base = "./ctp-flow"
	}
	return filepath.Join(base, "md")
}

// TDFlowPath 返回 CTP TD 流文件前缀。
func (c Config) TDFlowPath() string {
	base := strings.TrimSpace(c.FlowPath)
	if base == "" {
		base = "./ctp-flow"
	}
	return filepath.Join(base, "td")
}
