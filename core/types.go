package core

// Dir 方向。
type Dir int

const (
	Flat  Dir = 0
	Long  Dir = 1
	Short Dir = -1
)

// ExitReason 平仓原因。逐笔记录里必须有它，否则无法做归因。
type ExitReason string

const (
	ExitStop   ExitReason = "stop"   // 止损（穿价成交）
	ExitTarget ExitReason = "target" // 止盈
	ExitFlat   ExitReason = "flat"   // 时段强平
	ExitSignal ExitReason = "signal" // 策略主动平仓
	ExitEnd    ExitReason = "end"    // 回测结束强制平
	ExitRoll   ExitReason = "roll"   // 换月强平/移仓平旧合约
)

// Position 当前持仓。
type Position struct {
	Dir  Dir
	Lots float64
}

// IsZero 报告是否空仓。
func (p Position) IsZero() bool { return p.Dir == Flat || p.Lots <= 0 }

// Trade 一笔完整回合（或一条腿）。部分平仓会产生多条腿，Lots 为平掉的手数。
type Trade struct {
	Tag     string
	Symbol  string
	Seq     int
	Dir     Dir
	EntryTs int64
	ExitTs  int64
	EntryPx float64
	ExitPx  float64
	Lots    float64
	// Contract 入场时的真实合约；ExitContract 出场时的真实合约。
	// 正常交易两者相同；换月平旧仓时 ExitContract 仍是旧合约。
	Contract     string
	ExitContract string
	// OpenID 开仓笔的唯一标识（同一笔的部分平仓共享它）。
	// 回合统计按它归组：同一秒、同方向的两笔独立开仓必须是两个回合。
	OpenID int64
	StopPx float64
	Risk   float64 // |入场价-止损价|，价格单位；per-lot 口径下 1 单位 = 1 元/手
	R      float64
	Fees   float64
	Reason ExitReason
}
