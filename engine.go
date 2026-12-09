package moon

import (
	"fmt"
	"math"
)

// Config 一次回测的配置。
type Config struct {
	Spec       Spec
	Bars       []Bar
	InitEquity float64

	// RiskMoney 单笔风险预算（元）。手数 = floor(RiskMoney / |入场价-止损价|)。
	RiskMoney float64
	// MaxLots 手数上限，0 表示不限。
	MaxLots float64
	// MarginCapPct 保证金占用上限（占当前权益的百分比），默认 40。
	MarginCapPct float64
	// FeeMult 费率倍数，用于把滑点并进成本（1=仅手续费）。
	FeeMult float64
	// FlatBefore 时段结束前多少分钟强制平仓，0 表示不强制。
	FlatBefore int
	// TargetFrac 命中止盈时平掉的比例（默认 1 = 全平；0.5 = 半仓止盈）。
	// 止损永远全平。
	TargetFrac float64
	// Feed 是 tick 数据源，**必须提供**：本框架就是 tick 级的，
	// 没有行情就无法判断成交与出场。Run 会校验非空。
	Feed TickFeed
	// BarSeconds 一根 bar 覆盖的秒数，tick 模式下用于界定 [Start, Start+BarSeconds)。
	BarSeconds int64
	// Verbose 打印策略日志。
	Verbose bool
	// Tag 写进 Trade 便于多臂合并。
	Tag string
	// Contract 具体合约代码（如 "fu2607"）。给定时 Spec.Rules 里按合约/月份
	// 分化的费率与保证金才会生效；用主力连续回测时留空，只用品种默认值。
	Contract string
}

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
	StopPx  float64
	Risk    float64 // |入场价-止损价|，价格单位；per-lot 口径下 1 单位 = 1 元/手
	R       float64
	Fees    float64
	Reason  ExitReason
}

// Result 回测结果。
type Result struct {
	Trades []Trade
	// Equity 逐 bar 权益曲线。runner 目前不消费（只打印起止与回撤），
	// 但它是结果本身的一部分：画资金曲线、算其它风险指标都从这里来。
	Equity     []float64
	InitEquity float64
	EndEquity  float64
	Fees       float64
	Bars       int
	Rejected   int       // 被拒的开仓次数（保证金或手数不足）
	MaxDD      float64   // 权益最大回撤（百分比）
	Risk       RiskStats // 由日收益序列推导的风险调整指标
	Warnings   []string
}

// engine 回测引擎。零值不可用，必须用 Run 创建。
type engine struct {
	cfg Config
	str Strategy

	cur int
	// 持仓簿是唯一事实源；pos 是它的聚合视图，供策略查询。
	book book
	pos  Position
	cash float64
	// tick 迭代器：tbuf 是当前 bar 的行情，ti 指向下一笔，
	// tk 是当前 bar 的索引（-1 表示尚未开始）。
	tbuf []Tick
	ti   int
	tk   int
	// 待成交委托队列（FIFO）。不管策略在 OnTick 还是 OnBar 里下单，
	// 都进这一个队列；每个 tick 遍历整个队列，价格穿越的委托全部成交。
	pend []*order
	// nextOrdID 委托 ID 计数器。
	nextOrdID int64

	trades   []Trade
	seq      int
	fees     float64
	rejected int
	equity   []float64
	warns    []string

	// 按 bar 缓存行情：同一根 bar 的 tick 只向数据源要一次。
	tickBar    int
	tickLoaded bool
	tickCache  []Tick
	// spec 是 cfg.Spec.Effective(cfg.Contract) 的结果，启动时算一次，
	// 之后所有计算都用它，避免每笔都重新匹配规则。
	spec Spec
	// curTs 当前成交时刻（秒）；0 表示未在处理某笔行情，回落到 bar 起点。
	curTs int64
}

// Run 跑一次回测。
func Run(s Strategy, cfg Config) (*Result, error) {
	if s == nil {
		return nil, fmt.Errorf("moon: nil strategy")
	}
	if len(cfg.Bars) == 0 {
		return nil, fmt.Errorf("moon: empty bars")
	}
	if cfg.InitEquity <= 0 {
		return nil, fmt.Errorf("moon: InitEquity must be > 0")
	}
	if cfg.RiskMoney <= 0 && cfg.MaxLots <= 0 {
		return nil, fmt.Errorf("moon: need RiskMoney or MaxLots")
	}
	if cfg.MarginCapPct <= 0 {
		cfg.MarginCapPct = 40
	}
	if cfg.FeeMult <= 0 {
		cfg.FeeMult = 1
	}
	if cfg.Spec.Code == "" {
		return nil, fmt.Errorf("moon: Spec.Code required")
	}
	if cfg.Feed == nil {
		return nil, fmt.Errorf("moon: 必须提供 tick 数据源（本框架是 tick 级框架）")
	}
	if err := cfg.Spec.ValidateRules(); err != nil {
		return nil, fmt.Errorf("moon: %w", err)
	}
	// 按合约/月份折叠规则，之后所有计算都用这一份，避免每笔重复匹配。
	// Contract 为空时只用品种默认值（主力连续回测的常态），按月份分化的费率不生效。
	e := &engine{cfg: cfg, str: s, cash: cfg.InitEquity, spec: cfg.Spec.Effective(cfg.Contract), tk: -1}
	e.equity = make([]float64, len(cfg.Bars))
	// ★ 主循环就是 tick 循环：不断取下一条行情，bar 边界在 tick 事件里处理。
	// 没有「遍历 bar、内部再遍历 tick」的两层结构。
	for {
		t, k, ok := e.nextTick()
		if !ok {
			break
		}
		e.handleTick(t, k)
	}
	// 回测结束：按最后一根收盘强平，保证统计完整
	if !e.book.empty() {
		e.closeAll(e.cur, Tick{Last: cfg.Bars[e.cur].Close}, ExitEnd)
	}
	e.equity[len(e.equity)-1] = e.markEquity(e.cur)
	mdd := MaxDrawdown(cfg.InitEquity, e.equity)
	daily := DailyReturns(cfg.Bars, e.equity, cfg.InitEquity)
	return &Result{
		Trades: e.trades, Equity: e.equity, InitEquity: cfg.InitEquity,
		EndEquity: e.markEquity(len(cfg.Bars) - 1),
		Fees:      e.fees, Bars: len(cfg.Bars), Rejected: e.rejected, Warnings: e.warns,
		MaxDD: mdd, Risk: CalcRisk(daily, mdd),
	}, nil
}

// nextTick 取下一条行情。当前 bar 的行情用完后，先收这根 bar（采样权益 + 回调 OnBar），
// 再装下一根 bar 的行情。空 bar（该时段没有 tick）会被跳过但仍然收 bar。
//
// 这是主循环的唯一数据来源——外层不再有「遍历 bar」这一层。
func (e *engine) nextTick() (Tick, int, bool) {
	for {
		if e.ti < len(e.tbuf) {
			t := e.tbuf[e.ti]
			e.ti++
			return t, e.tk, true
		}
		if e.tk >= 0 && e.tk < len(e.cfg.Bars) {
			e.closeBar(e.tk)
		}
		e.tk++
		if e.tk >= len(e.cfg.Bars) {
			return Tick{}, 0, false
		}
		e.tbuf = e.ticksOf(e.tk)
		e.ti = 0
	}
}

// handleTick 处理一笔行情：执行上一笔留下的委托 → 出场判定 → 回调 OnTick。
func (e *engine) handleTick(t Tick, k int) {
	e.cur = k
	e.curTs = int64(t.Ts)
	// 委托在这一笔成交；成交了就跳过本笔的出场判定，
	// 不允许「同一笔行情既开仓又平仓」。
	if entered := e.execOrders(k, t); !entered {
		e.checkExitTick(k, t)
	}
	e.str.OnTick(&ctxImpl{e: e, k: k, tick: &t})
	e.curTs = 0
}

// closeBar 一根 bar 的行情全部处理完：采样权益、回调 OnBar。
func (e *engine) closeBar(k int) {
	e.curTs = 0
	e.equity[k] = e.markEquity(k)
	e.str.OnBar(&ctxImpl{e: e, k: k})
}

// execOrders 每个 tick 遍历整个委托队列：**一笔行情可以成交多张**。
//
// 限价单只要是「价格穿越」就成交——当前价 1000 时挂 9999 和 9998 两张买单，
// 下一笔跳到 9990，两张都满足条件，必须同时成交；若按「每 tick 只推进一张」，
// 第二张就要等下一笔行情，价格弹回去它反而错过，与真实交易所的行为不符。
//
// 市价单按队列顺序逐张吃对手方挂单量，吃不到足够量就按能吃的量成交。
// 未成交的限价单留在队列里继续等，直到成交或策略撤销（Context.CancelAll）。
func (e *engine) execOrders(k int, t Tick) (entered bool) {
	keep := e.pend[:0]
	for _, o := range e.pend {
		switch e.fillOrder(k, t, o) {
		case fillDone:
			if o.kind == ordOpen {
				entered = true
			}
		case fillWait:
			keep = append(keep, o) // 限价单没到价：继续挂着
		case fillDrop:
			// 被拒（持仓冲突 / 禁开窗口 / 手数不足）：作废
		}
	}
	e.pend = keep
	return entered
}

// cancel 撤销一张未成交的委托。
func (e *engine) cancel(id int64) bool {
	for i, o := range e.pend {
		if o.id == id {
			e.pend = append(e.pend[:i], e.pend[i+1:]...)
			return true
		}
	}
	return false
}

// fillOrder 尝试成交一张委托。
func (e *engine) fillOrder(k int, t Tick, o *order) fillResult {
	// 引擎不判断「已有持仓能不能再开」——加仓、锁仓都是策略的自由。
	if o.kind == ordOpen {
		if OpenBlackout(int64(t.Ts)) || (e.cfg.FlatBefore > 0 && FlatWindow(int64(t.Ts), e.spec, e.cfg.FlatBefore)) {
			return fillDrop
		}
	} else if e.book.empty() {
		return fillDrop // 无仓可平
	}

	if o.kind == ordClose {
		// 平仓：多空两边各按 frac 平一份（通常只有一边有仓）。
		// 成交价按各自方向的对手价，所以不走 fillPrice 的单一路径。
		done := false
		for _, dir := range []int{1, -1} {
			if n := e.partLots(dir, o.frac); n >= 1 {
				e.closeLots(k, t, dir, n, ExitSignal)
				done = true
			}
		}
		if !done {
			return fillDrop
		}
		return fillDone
	}

	// 开仓：手数必须先定，市价单要按量逐档吃。
	lots := e.calcLots(k, t.Last, o.stop)
	if lots < 1 {
		e.rejected++
		return fillDrop
	}
	px, ok := fillPrice(o, t, lots)
	if !ok || px <= 0 {
		return fillWait // 限价单没到价：留着等下一笔
	}
	e.doEnter(k, px, o.dir, o.stop, o.target, lots)
	return fillDone
}

// calcLots 计算可开手数：风险预算与保证金占用上限取小。算不出 ≥1 手返回 0。
func (e *engine) calcLots(k int, px, stop float64) float64 {
	risk := math.Abs(px - stop)
	if risk <= 0 {
		return 0
	}
	lots := math.Inf(1)
	if e.cfg.RiskMoney > 0 {
		lots = math.Floor(e.cfg.RiskMoney / risk)
	}
	if e.cfg.MaxLots > 0 {
		lots = math.Min(lots, e.cfg.MaxLots)
	}
	if mpl := e.spec.MarginPerLot(px); mpl > 0 {
		lots = math.Min(lots, math.Floor(e.markEquity(k)*e.cfg.MarginCapPct/100.0/mpl))
	}
	if lots < 1 || math.IsInf(lots, 1) {
		return 0
	}
	return lots
}

// doEnter 建一笔新仓，加进账簿。允许多笔共存（加仓、锁仓），
// 是否只持一仓是策略自己的风控选择，引擎不替它判断。
func (e *engine) doEnter(k int, px float64, dir Dir, stop, target, lots float64) {
	risk := math.Abs(px - stop)
	if risk <= 0 || lots < 1 {
		e.rejected++
		return
	}
	fee := e.fee(px, lots, false)
	e.cash -= fee
	e.fees += fee
	e.book.add(lot{
		dir: int(dir), lots: lots, entryPx: px, entryTs: e.nowTs(k),
		stop: stop, target: target, risk: risk, feeOpen: fee,
		openedDay: TradingDay(e.nowTs(k)),
	})
	e.refreshPos()
}

// nowTs 当前成交时刻：tick 命中时为该 tick 时间，否则回落到当前 bar 起点。
func (e *engine) nowTs(k int) int64 {
	if e.curTs > 0 {
		return e.curTs
	}
	return e.cfg.Bars[k].Start
}

// ticksOf 返回 bar k 覆盖时段 [Start, Start+BarSeconds) 内的 tick。
// 同一根 bar 内只查一次数据源。
func (e *engine) ticksOf(k int) []Tick {
	if e.tickLoaded && e.tickBar == k {
		return e.tickCache
	}
	from := e.cfg.Bars[k].Start
	to := from + e.cfg.BarSeconds
	if e.cfg.BarSeconds <= 0 {
		to = from + 60
	}
	ts, err := e.cfg.Feed.Ticks(from, to)
	if err != nil {
		e.warns = append(e.warns, fmt.Sprintf("tick feed @%d: %v", from, err))
		ts = nil
	}
	if ts == nil {
		ts = []Tick{}
	}
	e.tickBar, e.tickLoaded, e.tickCache = k, true, ts
	return ts
}

// ---- 出场判定与平仓记账 ----
//
// 所有判定都**逐笔**进行：账簿里每一笔持仓有自己的止损、止盈、风险额。
// 引擎不假设「一个品种只有一个仓位」——那是策略的风控选择。

// stopHitFor 该笔是否触及止损：多头跌破、空头涨破。
func stopHitFor(l *lot, px float64) bool {
	if l.stop <= 0 {
		return false
	}
	if l.dir > 0 {
		return px <= l.stop
	}
	return px >= l.stop
}

// targetHitFor 该笔是否触及止盈（与止损方向相反）。
func targetHitFor(l *lot, px float64) bool {
	if l.target <= 0 {
		return false
	}
	if l.dir > 0 {
		return px >= l.target
	}
	return px <= l.target
}

// fillDir 按方向吃对手方挂单量：多头平仓卖出（买一），空头平仓买入（卖一）。
func (e *engine) fillDir(t Tick, dir int, lots float64) float64 {
	if dir > 0 {
		return t.FillSell(lots)
	}
	return t.FillBuy(lots)
}

// checkExitTick 出场判定：强平 / 止损 / 止盈。悲观优先，先止损后止盈。
func (e *engine) checkExitTick(k int, t Tick) {
	if e.book.empty() {
		return
	}
	if e.cfg.FlatBefore > 0 && FlatWindow(e.curTs, e.spec, e.cfg.FlatBefore) {
		e.closeAll(k, t, ExitFlat)
		return
	}
	e.exitStops(k, t)
	e.exitTargets(k, t)
}

// exitStops 把所有触及止损的笔平掉。
func (e *engine) exitStops(k int, t Tick) {
	n := 0
	for _, dir := range []int{1, -1} {
		s := e.book.slice(dir)
		kept := (*s)[:0]
		for _, l := range *s {
			if stopHitFor(&l, t.Last) {
				e.bookTrade(k, t, l, e.fillDir(t, dir, l.lots), ExitStop)
				n++
				continue
			}
			kept = append(kept, l)
		}
		*s = kept
	}
	if n > 0 {
		e.refreshPos()
	}
}

// exitTargets 处理触及止盈的笔。TargetFrac<1 时只平一部分并把 target 清掉。
//
// 止盈成交价用**委托价**而不是盘口：止盈是挂着的限价单，价格冲到 110
// 时挂 108 的卖单只能成交在 108，按盘口记等于白送两个点。
func (e *engine) exitTargets(k int, t Tick) {
	n := 0
	for _, dir := range []int{1, -1} {
		s := e.book.slice(dir)
		for i := 0; i < len(*s); i++ {
			l := &(*s)[i]
			if !targetHitFor(l, t.Last) {
				continue
			}
			want := e.targetLotsOf(l)
			if want >= l.lots-1e-9 {
				e.bookTrade(k, t, *l, l.target, ExitTarget)
				*s = append((*s)[:i], (*s)[i+1:]...)
				i--
				n++
				continue
			}
			part := *l
			part.lots = want
			part.feeOpen = l.feeOpen * (want / l.lots)
			e.bookTrade(k, t, part, l.target, ExitTarget)
			l.lots -= want
			l.feeOpen -= part.feeOpen
			l.target = 0 // 只止盈一次
			n++
		}
	}
	if n > 0 {
		e.refreshPos()
	}
}

// targetLotsOf 该笔止盈要平的手数。
//
// ★ 期货手数必须是整数：1 手仓做「半仓止盈」在实盘做不到，只能全平。
func (e *engine) targetLotsOf(l *lot) float64 {
	frac := e.cfg.TargetFrac
	if frac <= 0 || frac >= 1-1e-9 {
		return l.lots
	}
	n := math.Floor(l.lots*frac + 1e-9)
	if n < 1 || n > l.lots {
		return l.lots
	}
	return n
}

// closeAll 平掉所有持仓（强平 / 策略全平）。
func (e *engine) closeAll(k int, t Tick, reason ExitReason) {
	for _, dir := range []int{1, -1} {
		e.closeLots(k, t, dir, e.book.lots(dir), reason)
	}
}

// closeLots 按方向 FIFO 平掉指定手数并记账。
func (e *engine) closeLots(k int, t Tick, dir int, lots float64, reason ExitReason) {
	lots = math.Floor(lots + 1e-9)
	if lots < 1 {
		return
	}
	for _, l := range e.book.take(dir, lots) {
		e.bookTrade(k, t, l, e.fillDir(t, dir, l.lots), reason)
	}
	e.refreshPos()
}

// partLots 某方向按比例要平的手数（手数取整，不足 1 手按 1 手）。
func (e *engine) partLots(dir int, frac float64) float64 {
	total := e.book.lots(dir)
	if frac >= 1-1e-9 {
		return total
	}
	if frac <= 0 || total < 1 {
		return 0
	}
	n := math.Floor(total*frac + 1e-9)
	if n < 1 {
		n = 1
	}
	if n > total {
		n = total
	}
	return n
}

// bookTrade 记一笔平仓：现金、手续费、Trade 记录。
//
// 开仓费按手数比例分摊到这一腿，使 Trade.Fees = 这笔交易的完整成本。
func (e *engine) bookTrade(k int, t Tick, l lot, px float64, reason ExitReason) {
	legFee := e.fee(px, l.lots, TradingDay(e.nowTs(k)) == l.openedDay)
	e.cash += (px-l.entryPx)*float64(l.dir)*l.lots - legFee
	e.fees += legFee
	e.seq++
	r := 0.0
	if l.risk > 1e-12 {
		r = (px - l.entryPx) / l.risk * float64(l.dir)
	}
	e.trades = append(e.trades, Trade{
		Tag: e.cfg.Tag, Symbol: e.spec.Code, Seq: e.seq, Dir: Dir(l.dir),
		EntryTs: l.entryTs, ExitTs: e.nowTs(k),
		EntryPx: l.entryPx, ExitPx: px, Lots: l.lots,
		StopPx: l.stop, Risk: l.risk, R: r, Fees: legFee + l.feeOpen, Reason: reason,
	})
}

// refreshPos 刷新聚合持仓（策略查询用）。
func (e *engine) refreshPos() { e.pos = e.book.pos() }

// fee 计算手续费。
func (e *engine) fee(px, lots float64, isCloseToday bool) float64 {
	s := e.spec
	// ★ 0 表示**免费**，不是「未配置」。三个费率字段必须全部填写。
	// 之前写成 `if FeeToday > 0` 回落 FeeClose，把「平今免费」的品种（bu/fu）
	// 按平昨费率多收了钱——而日内策略几乎全是平今，偏差直接进结论。
	rate := s.FeeOpen
	if isCloseToday {
		rate = s.FeeToday
	} else {
		rate = s.FeeClose
	}
	var f float64
	if s.FeeByMoney {
		f = px * lots * rate / 10000.0
	} else {
		f = lots * rate
	}
	return f * e.cfg.FeeMult
}

// markEquity 用收盘价给当前权益估值（逐笔算浮盈，不净额化）。
func (e *engine) markEquity(k int) float64 {
	if k < 0 || k >= len(e.cfg.Bars) {
		return e.cash
	}
	return e.cash + e.book.unrealized(e.cfg.Bars[k].Close)
}
