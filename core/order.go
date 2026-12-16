package core

// Order status values shared by backtest and live Context implementations.
const (
	OrderPending  = "待报"
	OrderWorking  = "已报"
	OrderPartial  = "部分成交"
	OrderFilled   = "全部成交"
	OrderRejected = "拒单"
	OrderCanceled = "已撤销"
)

// Order is the strategy-facing view of a working order.
type Order struct {
	ID     int64   `json:"id"`
	Symbol string  `json:"symbol,omitempty"`
	Dir    Dir     `json:"dir"`
	Close  bool    `json:"close,omitempty"`
	Price  float64 `json:"price,omitempty"`
	Qty    int     `json:"qty,omitempty"`
	Filled int     `json:"filled,omitempty"`
	Stop   float64 `json:"stop,omitempty"`
	Target float64 `json:"target,omitempty"`
	Status string  `json:"status,omitempty"`
}
