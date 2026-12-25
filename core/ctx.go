package core

// Context 是策略**唯一**能看到世界的窗口。
//
// ★ as-of 是靠类型系统保证的，不靠自律：
//   - 没有 AllBars()、没有 BarsAfter(t)、不暴露底层切片。
//   - History(n) 只会返回「已收盘且不超过当前 bar」的数据，n 超界自动截断。
//   - 策略即使想偷看未来，也得现有 API 才能做到。
//
// 同一套规则在能一次拿到全历史的研究脚本上算出 +0.15~0.23R，换成严格 as-of
// 推进后是 0.000 —— 差别不在规则，在能不能偷看未来。这条接口就是为了让那种错误无法重演。
// TickSizer is an optional Context extension exposing the contract tick size
// in moon's per-lot notional price units. Strategies that think in ticks can
// type-assert it without changing the required Context interface.
type TickSizer interface {
	TickSize() float64
}

// ContractContext 是可选扩展：换月回测里返回当前正在交易的真实合约。
// 策略可 type-assert 使用，不影响既有 Context 实现。
type ContractContext interface {
	Contract() string
}

type Context interface {
	// History 返回当前品种最近 n 根已收盘 K 线（含当前根），不足则返回全部。
	// 返回的是副本，调用方修改不会影响引擎。
	// 在 OnTick 里调用时**不含**正在形成的那根 bar——它还没收盘。
	History(n int) []Bar

	// HistoryOf 返回指定品种最近 n 根**已收盘** bar，口径与 History 相同：
	// 右端是截至当前事件时刻该品种最后一根已收盘 bar，不会暴露未来数据。
	// 单品种回测里只有当前品种有数据；组合回测用它做跨品种比较。
	HistoryOf(symbol string, n int) []Bar

	// Tick 返回当前 tick，仅在 OnTick 回调内非 nil；OnBar 里为 nil。
	// 盘口是 5 档（Bids/Asks），可以直接用来判断「这笔单吃不吃得下」。
	Tick() *Tick

	// Symbol 当前回调所属的品种代码（与 Spec.Code 一致，内置品种为小写）。
	// 单品种恒为 Spec.Code；组合回测里每个 OnTick/OnBar 只属于一个品种。
	Symbol() string

	// Symbols 本次回测的品种全集（有序，返回副本）。单品种只含当前品种。
	Symbols() []string

	// Now 当前 bar 的开始时间（unix 秒）。
	// 空窗 tick（稀疏 bar 之间没有合成出 bar 的行情）没有对应的 bar，
	// 返回该 tick 所属空窗窗口的起点——恒不晚于当前行情时刻。
	Now() int64

	// Position 当前品种的持仓（聚合净头寸）。
	//
	// ★ 引擎**不限制**持仓笔数：同方向再下单就是加仓，反方向下单就是锁仓。
	// 「一个品种只持一仓」是策略的风控规则，必须自己判断：
	//     if !c.Position().IsZero() { return }
	// 早期版本把这条件写死在引擎里，导致分批建仓类策略根本没法表达。
	Position() Position

	// PositionOf 指定品种的聚合净头寸。单品种下只有当前品种有仓；
	// 组合回测用它查看其它品种的持仓。
	PositionOf(symbol string) Position

	// WorkingOrders 返回当前策略/品种仍在挂着的未成交委托快照。
	// 回测与实盘都按同一口径提供；策略可用它撤单、重试或防止重复下单。
	WorkingOrders() []Order

	// Equity 当前权益（已实现 + 未实现，扣过手续费）。
	// 组合回测是**共享账户**的总权益，包含所有品种的浮盈与保证金占用。
	Equity() float64

	// 各下单方法都返回**委托 ID**（撤单时用）。委托进 FIFO 队列，
	// 在下一笔行情上撮合；限价单没到价会一直挂着，直到成交或 Cancel/CancelAll。
	// 组合回测里，下单/平仓/撤单都只作用于**当前品种**（c.Symbol()）。

	// Enter 用市价建仓。dir 取 1 / -1。
	// 市价单吃掉对手方挂单（按量逐档），只要盘口有量就一定成交。
	// stop / target 为价格，0 表示不设 target。
	// 已有持仓时不会自动反手——是加仓还是先平，由策略自己决定。
	Enter(dir int, stop, target float64) (int64, error)

	// EnterLimit 用**限价单**建仓：挂在 limitPx，只有价格到达才成交。
	// 判定用每一笔行情的成交价 last：买单要求 last ≤ limit、卖单要求 last ≥ limit，
	// 成交价取 limit 与 last 中更优的一方（买以更低者成交）。
	// 没到价就**留在队列里继续等**（不是作废），直到成交或撤销。
	EnterLimit(dir int, limitPx, stop, target float64) (int64, error)

	// ExitPart 平掉当前品种仓位的一部分，frac ∈ (0,1]，按方向 FIFO 成交。
	// 平仓由本库自记账（开仓时一次性算保证金，不冻结订单资金），
	// 所以反复部分平仓不会耗尽可用资金，也不会中止回测。
	ExitPart(frac float64) (int64, error)

	// ExitAll 当前品种全部平仓（多空都平）。
	ExitAll() (int64, error)

	// ExitQty 平掉当前品种指定方向 qty 手：dir=1 平多、dir=-1 平空。
	// 与 ExitPart/ExitAll 不同，它只减少指定方向，不会动另一方向。
	ExitQty(dir int, qty int) (int64, error)

	// Cancel 按委托 ID 撤销一张还没成交的委托。ID 全组合唯一，
	// 组合回测里可以撤销其它品种的挂单。已成交或已作废的返回错误。
	Cancel(id int64) error

	// CancelAll 撤销当前品种全部未成交委托，返回撤销张数。
	CancelAll() int

	// SetStops 修改当前品种持仓的止损/止盈（0 表示取消该项）。
	SetStops(stop, target float64)

	// Signal 产生一条盯盘信号：回测在 Verbose 下打印，实盘会写入
	// 事件流与监控快照，供界面/告警消费，不直接下单。
	Signal(format string, args ...any)

	// Log 写一行日志（回测受 Verbose 控制；实盘写入日志/事件流）。
	Log(format string, args ...any)
}
