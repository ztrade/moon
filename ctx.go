package moon

// Context 是策略**唯一**能看到世界的窗口。
//
// ★ as-of 是靠类型系统保证的，不靠自律：
//   - 没有 AllBars()、没有 BarsAfter(t)、不暴露底层切片。
//   - History(n) 只会返回「已收盘且不超过当前 bar」的数据，n 超界自动截断。
//   - 策略即使想偷看未来，也得现有 API 才能做到。
//
// 同一套规则在能一次拿到全历史的研究脚本上算出 +0.15~0.23R，换成严格 as-of
// 推进后是 0.000 —— 差别不在规则，在能不能偷看未来。这条接口就是为了让那种错误无法重演。
type Context interface {
	// History 返回最近 n 根已收盘 K 线（含当前根），不足则返回全部。
	// 返回的是副本，调用方修改不会影响引擎。
	// 在 OnTick 里调用时**不含**正在形成的那根 bar——它还没收盘。
	History(n int) []Bar

	// Tick 返回当前 tick，仅在 OnTick 回调内非 nil；OnBar 里为 nil。
	// 盘口是 5 档（Bids/Asks），可以直接用来判断「这笔单吃不吃得下」。
	Tick() *Tick

	// Now 当前 bar 的开始时间（unix 秒）。
	// 空窗 tick（稀疏 bar 之间没有合成出 bar 的行情）没有对应的 bar，
	// 返回该 tick 所属空窗窗口的起点——恒不晚于当前行情时刻。
	Now() int64

	// Position 当前持仓（聚合净头寸）。
	//
	// ★ 引擎**不限制**持仓笔数：同方向再下单就是加仓，反方向下单就是锁仓。
	// 「一个品种只持一仓」是策略的风控规则，必须自己判断：
	//     if !c.Position().IsZero() { return }
	// 早期版本把这条件写死在引擎里，导致分批建仓类策略根本没法表达。
	Position() Position

	// Equity 当前权益（已实现 + 未实现，扣过手续费）。
	Equity() float64

	// 各下单方法都返回**委托 ID**（撤单时用）。委托进 FIFO 队列，
	// 在下一笔行情上撮合；限价单没到价会一直挂着，直到成交或 Cancel/CancelAll。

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

	// ExitPart 平掉当前仓位的一部分，frac ∈ (0,1]，按方向 FIFO 成交。
	// 平仓由本库自记账（开仓时一次性算保证金，不冻结订单资金），
	// 所以反复部分平仓不会耗尽可用资金，也不会中止回测。
	ExitPart(frac float64) (int64, error)

	// ExitAll 全部平仓（多空都平）。
	ExitAll() (int64, error)

	// Cancel 撤销一张还没成交的委托。已成交或已作废的返回错误。
	Cancel(id int64) error

	// CancelAll 撤销全部未成交委托，返回撤销张数。
	CancelAll() int

	// SetStops 修改当前持仓的止损/止盈（0 表示取消该项）。
	SetStops(stop, target float64)

	// Log 写一行日志（受 Verbose 控制）。
	Log(format string, args ...any)
}
