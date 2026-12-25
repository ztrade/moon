// Package core 是 moon 的共享交易内核类型与工具。
//
// 定位：同一套策略 / 撮合 / 账户 / 风控代码，**回测与实盘（CTP）共用**，
// 两者只在「数据源」与「执行端」分流。详见 doc/design.md §10。
//
// 三条硬约束：
//  1. as-of：策略只能通过 Context 拿到「已收盘」的数据，库里不存在任何能
//     取到未来数据的 API。
//  2. 逐笔可核：每一笔进出都落 Trade 记录，含成交价、止损位、R、出场原因。
//  3. 无隐藏状态：撮合与记账都由本库显式完成，不依赖任何外部引擎的
//     订单队列/冻结保证金机制。
package core

// Bar 一根**已收盘**的 K 线。Start 是 bar 开始时间（unix 秒，CST）。
type Bar struct {
	Start int64
	// Contract 该 bar 所属的真实合约（如 AP2701）。换月回测里由 TDFeed
	// 按 tick 的 Contract 打标；为空表示未启用合约映射。
	Contract string
	// TradingDay 该 bar 所属的**交易所交易日**（YYYYMMDD），来自 tick 的 CTP 字段。
	// 0 表示未知（无 tick 来源），调用方回退到 TradingDay(Start) 的自然日推算。
	//
	// ★ 必须用交易所交易日而不是自然日：周五夜盘属于下周一，节前夜盘属于节后
	// 第一个交易日。按自然日 +1 天会把周五夜盘算成周六，既判错平今/平昨手续费，
	// 也把「周五夜盘 + 周一日盘」拆成两个统计日，污染日收益与夏普。
	TradingDay int
	Open       float64
	High       float64
	Low        float64
	Close      float64
	Volume     float64
}

// Spec 品种静态元数据。
//
// ★ 价格量纲：本库内所有价格一律是**每手名义价**（per-lot notional），
// 即 PnL = Δprice × 手数，不再乘乘数。tick 源（TDFeed）读入时已乘合约乘数，
// 所以库内全程一致；若在别处再乘一次乘数就会差 N 倍（实测 EB 5 倍、AP 10 倍）。
type Spec struct {
	Code       string  `json:"code"`       // 品种代码，小写，如 "eb"
	Exchange   string  `json:"exchange"`   // DCE / SHFE / CZCE / INE / GFEX
	Mult       float64 `json:"mult"`       // 合约乘数（仅用于「每吨价→每手价」换算）
	MarginRate float64 `json:"marginRate"` // 公司保证金 D1，百分数（14 表示 14%）
	FeeOpen    float64 `json:"feeOpen"`    // 开仓手续费
	FeeClose   float64 `json:"feeClose"`   // 平昨手续费
	FeeToday   float64 `json:"feeToday"`   // 平今手续费
	// FeeByMoney 为 true 时上面三个费率是「成交额万分之 X」，否则是「元/手」。
	FeeByMoney bool `json:"feeByMoney,omitempty"`
	NightEnd   int  `json:"nightEnd,omitempty"` // 夜盘结束 HHMM（2300/100/230），0 表示无夜盘
	DayEnd     int  `json:"dayEnd,omitempty"`   // 日盘结束 HHMM，默认 1500
	// Rules 按合约/月份覆盖上述参数（费率的分化主要在手续费与保证金）。
	// 见 spec_rule.go；用 Effective(contract) 取最终值。
	Rules []SpecRule `json:"rules,omitempty"`
}

// MarginPerLot 一手占用的保证金（元）。
//
// ★ 这里**不乘 Mult**：引擎内部的价格一律是「每手名义价」——TDFeed 读库时
// 已经把 CTP 的每吨报价乘过 Mult（`tick_td.go`），合成 bar 与成交价都沿用这个
// 口径。再乘一次就是乘两遍，保证金会虚高 Mult 倍（ap 直接 10 倍，一手都开不出来）。
func (s Spec) MarginPerLot(price float64) float64 {
	return price * s.MarginRate / 100.0
}
