package backtest

import (
	"fmt"
	"math"
	"slices"
	"strings"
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
	// From 回测区间起点（unix 秒）。bar 只由「有成交量」的 tick 合成，首根 bar
	// 之前的行情不会出现在 Bars 里；给了 From 后，[From, Bars[0].Start) 的行情
	// 也会进入引擎（OnTick / 挂单撮合 / 出场判定）。0 = 从首根 bar 开始。
	From int64
	// To 回测区间终点（unix 秒）。末根 bar 窗口结束之后的行情同样不会出现在
	// Bars 里；给了 To 后，[末根 bar 窗口结束, To) 的行情也会进入引擎，
	// 结束强平按区间内最后一笔行情价成交（不再用较早的末根收盘），
	// 成交时刻记 To。0 = 到末根 bar 窗口结束为止。
	To int64
	// Verbose 打印策略日志。
	Verbose bool
	// Tag 写进 Trade 便于多臂合并。
	Tag string
	// Contract 具体合约代码（如 "fu2607"）。给定时 Spec.Rules 里按合约/月份
	// 分化的费率与保证金才会生效；用主力连续回测时留空，只用品种默认值。
	Contract string
	// RollSchedule 本地加载的主力连续换月表。为 nil 时保持旧的单合约/主连行为。
	// 启用后每个真实合约的费率、保证金按 Spec.Effective(contract) 分别计算。
	RollSchedule *RollSchedule
	// RollMode 换月处理方式：flat（默认，换月前强平）或 transfer（自动移仓）。
	// 给 RollSchedule 但留空时按 RollFlat 处理；RollNone 表示忽略换月表。
	RollMode RollMode
	// AdjustMode 策略 History/HistoryOf 的连续复权口径（diff 默认 / ratio / none）。
	// 成交与权益始终用真实合约原始价，不受它影响。
	AdjustMode AdjustMode
	// TickSize 可选最小变动价位（每手名义价口径），供策略通过 TickSizer 使用。
	TickSize float64
}

// Result 回测结果。
type Result struct {
	Trades []Trade
	// Equity 权益曲线。单品种按 bar 对齐；组合回测按各品种 bar 收盘事件
	// 采样（与 EquityTs 一一对应）。runner 目前不消费（只打印起止与回撤），
	// 但它是结果本身的一部分：画资金曲线、算其它风险指标都从这里来。
	Equity []float64
	// EquityTs 与 Equity 一一对应的采样时刻（unix 秒）。
	// 单品种回测按 bar 对齐，该字段为 nil；组合回测用它定位采样时间。
	EquityTs   []int64
	InitEquity float64
	EndEquity  float64
	Fees       float64
	Bars       int
	Rejected   int       // 被拒的开仓次数（保证金或手数不足）
	MaxDD      float64   // 权益最大回撤（百分比）
	Risk       RiskStats // 由日收益序列推导的风险调整指标
	Warnings   []string
	// Symbols 本次回测涉及的品种（有序）。单品种为 []string{Spec.Code}，
	// 组合回测为全部品种；逐笔记录里的 Trade.Symbol 仍是各自品种。
	Symbols []string
	// Rolls 实际触发的换月记录（按发生顺序；含平仓/移仓动作与成本）。
	Rolls []RollRecord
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
	// gbuf/gi：空窗行情——AggregateTicks 只在有成交量时产 bar，首根 bar 之前、
	// 两根 bar 之间、末根 bar 窗口之后都可能存在没有合成出 bar 的时段，
	// 那些时段的行情仍在走，必须逐笔撮合与回调。空窗行情与 bar 自身的行情
	// 在时间上交错，要分开存放、按时间先消费空窗再消费 bar 窗口。
	gbuf []Tick
	gi   int
	// gapOrigin 当前空窗行情所属窗口网格的原点，tickNow 用它把 tick 对齐到
	// 窗口起点：中段空窗 = 上一根 bar 窗口结束；首段 = bars[0].Start（向前对齐）；
	// 尾段 = 末根 bar 窗口结束（向后对齐）。
	gapOrigin int64
	// tailDone 尾段空窗只拉一次。
	tailDone bool
	// lastTickTs 最后一笔已处理行情的时刻（结束强平的时间戳用它兜底）。
	lastTickTs int64
	// lastTick 最后一笔已处理的完整行情（含盘口）：结束强平用它成交。
	// 只按最新价兜底会让 fillDir 无从吃盘口，点差与盘口冲击被系统性低估。
	// 必须保存值拷贝：数据源可能复用底层 tick 缓冲区（lastTick 不能指向切片元素）。
	lastTick     *Tick
	lastTickCopy Tick
	// 每次回调分配独立上下文与行情副本，策略保存 Context/Tick 指针后
	// 在后续回调里读取旧视图不会被新数据覆盖。
	// skipTick 为真时策略显式声明 OnTick 为空操作，逐 tick 省掉回调与上下文构造。
	skipTick bool
	// 最近一次解析过的交易日，避免逐 tick 重复解析同一个 "YYYYMMDD"。
	dayCacheStr string
	dayCacheVal int
	// tailCross 尾段行情逐次跨入新交易日的采样（时间顺序）：Day = 跨入前的交易日，
	// Eq = 切换那一刻的权益。尾段连续跨过多个交易日时每条都要留——
	// 只留最后一次会把中间交易日的收益并掉，日数与风险指标失真。
	// 只有尾段（k >= len(Bars)）的跨日才记录；bar 与空窗内的跨日由 bar 的
	// TradingDay 处理，与旧口径一致。
	tailCross []DailyCross
	// inGap 当前这笔行情属于空窗：不能算作相邻 bar「收到过行情」，
	// 否则 bar 自身没有 tick 时缺口兜底会被错误跳过。
	inGap bool
	// 待成交委托队列（FIFO）。不管策略在 OnTick 还是 OnBar 里下单，
	// 都进这一个队列；每个 tick 遍历整个队列，价格穿越的委托全部成交。
	pend []*order
	// fatal 数据源等致命错误：一旦置位，Run 直接失败退出。
	fatal error
	// tickSeq 已处理的行情笔数，用于区分「本笔刚建仓」的持仓。
	tickSeq   int64
	nextLotID int64
	// curPx 当前行情价：tick 阶段是该笔成交价，bar 收盘后是收盘价。
	// 权益与保证金一律用它估值——绝不能用「尚未收盘的 bar 的 Close」。
	curPx float64
	// curDay 当前行情所属的交易所交易日（来自 tick / bar）。
	curDay int
	// tickUse 本笔行情上各档盘口的已消耗量。
	tickUse bookUse
	// barHadTick 当前 bar 是否收到过行情：没收到时要用 bar 的 High/Low 兜底判出场。
	barHadTick bool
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
	// baseSpec 是未折叠规则的品种规格；spec 是当前合约生效规格。
	// 换月时随着合同切换重新 Effective，费率/保证金/乘数口径都跟真实合约走。
	baseSpec Spec
	spec     Spec
	// contract 当前正在交易的真实合约；无换月表时等于 cfg.Contract。
	contract string
	// adjust 策略 History 的连续复权参数（只影响返回值副本）。
	adjust *rollAdjust
	// rolls 实际触发的换月记录。
	rolls []RollRecord
	// curTs 当前成交时刻（秒）；0 表示未在处理某笔行情，回落到 bar 起点。
	curTs int64
}

// Run 跑一次回测。
func Run(s Strategy, cfg Config) (*Result, error) {
	if s == nil {
		return nil, fmt.Errorf("moon: nil strategy")
	}
	// Keep overlapping windows for tick execution, including partial boundary bars.
	span := cfg.BarSeconds
	if span <= 0 {
		span = 60
	}
	for len(cfg.Bars) > 0 && cfg.From > 0 && cfg.Bars[0].Start+span <= cfg.From {
		cfg.Bars = cfg.Bars[1:]
	}
	for len(cfg.Bars) > 0 && cfg.To > 0 && cfg.Bars[len(cfg.Bars)-1].Start >= cfg.To {
		cfg.Bars = cfg.Bars[:len(cfg.Bars)-1]
	}
	if len(cfg.Bars) == 0 {
		return nil, fmt.Errorf("moon: empty bars")
	}
	if (cfg.From > cfg.Bars[0].Start) || (cfg.To > 0 && cfg.To < cfg.Bars[len(cfg.Bars)-1].Start+span) {
		cfg.Bars = slices.Clone(cfg.Bars)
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
	if err := cfg.Spec.Validate(); err != nil {
		return nil, fmt.Errorf("moon: %w", err)
	}
	// 换月配置校验：换月表必须自洽且与品种匹配；非法映射直接失败，不能带病回测。
	if cfg.RollSchedule != nil {
		if err := cfg.RollSchedule.Validate(); err != nil {
			return nil, err
		}
		if !strings.EqualFold(cfg.RollSchedule.Symbol, cfg.Spec.Code) {
			return nil, fmt.Errorf("moon: 换月表品种 %q 与 Spec.Code %q 不一致",
				cfg.RollSchedule.Symbol, cfg.Spec.Code)
		}
		if cfg.RollMode == "" {
			cfg.RollMode = RollFlat
		}
		if cfg.RollMode == RollNone {
			cfg.RollSchedule = nil // 显式关闭换月：退回旧的主连行为
		}
	} else {
		if cfg.RollMode != "" && cfg.RollMode != RollNone {
			return nil, fmt.Errorf("moon: 启用换月模式 %q 但未提供 RollSchedule", cfg.RollMode)
		}
		cfg.RollMode = RollNone
	}
	if cfg.RollMode != "" && cfg.RollMode != RollNone && cfg.RollMode != RollFlat && cfg.RollMode != RollTransfer {
		return nil, fmt.Errorf("moon: 未知换月模式 %q", cfg.RollMode)
	}
	if cfg.AdjustMode != "" && cfg.AdjustMode != AdjustNone && cfg.AdjustMode != AdjustDiff && cfg.AdjustMode != AdjustRatio {
		return nil, fmt.Errorf("moon: 未知复权口径 %q", cfg.AdjustMode)
	}
	if cfg.RollSchedule != nil && cfg.AdjustMode == "" {
		cfg.AdjustMode = AdjustDiff
	}
	if cfg.AdjustMode == "" {
		cfg.AdjustMode = AdjustNone
	}
	if err := checkRollCoverage(cfg.RollSchedule, cfg.From, cfg.To, cfg.Bars, cfg.BarSeconds); err != nil {
		return nil, err
	}
	// 初始合约：有换月表时按回测起点从表里取；没有时沿用 Contract。
	contract := cfg.Contract
	if cfg.RollSchedule != nil {
		startTs := cfg.Bars[0].Start
		if cfg.From > 0 {
			startTs = cfg.From
		}
		c, err := cfg.RollSchedule.ContractAt(startTs)
		if err != nil {
			return nil, fmt.Errorf("moon: 换月表无法确定起点合约: %w", err)
		}
		contract = c
	}
	// 按合约/月份折叠规则，之后所有计算都用这一份，避免每笔重复匹配。
	// Contract 为空时只用品种默认值（主力连续回测的常态），按月份分化的费率不生效。
	e := &engine{cfg: cfg, str: s, cash: cfg.InitEquity, tk: -1,
		baseSpec: cfg.Spec, contract: contract, spec: cfg.Spec.Effective(contract)}
	if x, ok := s.(interface{ SkipOnTick() bool }); ok {
		e.skipTick = x.SkipOnTick()
	}
	e.spec = e.specFor(contract)
	e.adjust = newRollAdjust(cfg.AdjustMode, contract)
	e.equity = make([]float64, len(cfg.Bars))
	if cfg.BarSeconds <= 0 {
		e.warns = append(e.warns, "BarSeconds<=0：tick 窗口按 60s 回落；若 bar 周期不是 1m，行情窗口与 bar 错位，结果不可信")
	}
	// ★ 主循环就是 tick 循环：不断取下一条行情，bar 边界在 tick 事件里处理。
	// 没有「遍历 bar、内部再遍历 tick」的两层结构。
	for {
		t, k, ok := e.nextTick()
		if e.fatal != nil {
			return nil, e.fatal
		}
		if !ok {
			break
		}
		e.handleTick(t, k)
	}
	// 回测结束：按区间内**最后一笔行情价**强平（尾段行情已把 curPx 推到区间末尾），
	// 没有尾段行情时回落到末根 bar 的收盘价。
	// e.cur 只在处理 tick 时更新，末几根没有行情时会停在旧 bar 上——
	// 那会让强平价与逐笔时间都用错。
	last := len(cfg.Bars) - 1
	e.cur = last
	// ★ 保留尾段行情的交易日：持仓若在区间末尾被尾段 tick 带入下一交易日
	// （handleTick 更新了 curDay），结束强平就是隔夜平仓，应计平昨而不是平今。
	// 没有尾段行情时 curDay 已被 closeBar 归零，dayOf 回落末根 bar 的 TradingDay。
	// 成交时刻 = 区间终点（给了 To）——行情查询已裁剪到 [From, To)，成交时间
	// 不会再早于/晚于实际处理过的行情；否则取末根 bar 窗口结束。
	e.curTs = cfg.Bars[last].Start + e.barSpan()
	if cfg.To > 0 {
		e.curTs = cfg.To
	} else if e.lastTickTs > e.curTs {
		e.curTs = e.lastTickTs
	}
	if e.curPx <= 0 {
		e.curPx = cfg.Bars[last].Close
	}
	// 结束强平用最后一笔**完整行情**（含盘口）成交：只给 Last 会让 fillDir
	// 无从吃盘口、按最新价兜底，点差与盘口冲击被系统性低估（对流动性差的
	// 品种或大手数尤其明显）。条件是最后一笔行情不早于末根 bar 的起点——
	// 更早的 tick 属于数据源与 bar 不一致的情形，仍按末根收盘兜底。
	closeTick := Tick{Last: e.curPx}
	if e.lastTick != nil && e.lastTick.Last > 0 && e.lastTickTs >= cfg.Bars[last].Start {
		closeTick = *e.lastTick
	}
	if !e.book.empty() {
		e.closeAll(last, closeTick, ExitEnd)
	}
	// 末根 bar 的收盘采样（马上会被最终权益覆盖）：尾段跨日且没有跨日采样时，
	// 用它结算末根 bar 交易日的日收益。
	lastBarEq := e.equity[len(e.equity)-1]
	e.equity[len(e.equity)-1] = e.markEquity(e.cur)
	mdd := MaxDrawdown(cfg.InitEquity, e.equity)
	// 尾段行情的交易日（curDay 由 handleTick 更新；无尾段行情时 closeBar 已把它
	// 归零，回落末根 bar 的交易日）。跨入新交易日后，结束强平的盈亏要记到新的一天，
	// 不能并入末根 bar 所属日——否则日收益与风险指标失真；连续跨多日时按
	// tailCross 逐日结算。
	end := DailyReturnsEnd{Crosses: e.tailCross, LastBarEq: lastBarEq}
	if e.curDay != 0 {
		end.Day = e.curDay
	}
	daily := DailyReturns(cfg.Bars, e.equity, cfg.InitEquity, end)
	if e.cfg.Verbose {
		fmt.Printf("DBG run: bars=%d ticks=%d rejected=%d trades=%d pend=%d warns=%v\n",
			len(cfg.Bars), e.tickSeq, e.rejected, len(e.trades), len(e.pend), e.warns)
	}
	return &Result{
		Trades: e.trades, Equity: e.equity, InitEquity: cfg.InitEquity,
		EndEquity: e.markEquity(len(cfg.Bars) - 1),
		Fees:      e.fees, Bars: len(cfg.Bars), Rejected: e.rejected, Warnings: e.warns,
		MaxDD: mdd, Risk: CalcRisk(daily, mdd),
		Symbols: []string{cfg.Spec.Code},
		Rolls:   e.rolls,
	}, nil
}

// nextTick 取下一条行情。当前 bar 的行情用完后，先收这根 bar（采样权益 + 回调 OnBar），
// 再装下一根 bar 的行情。空 bar（该时段没有 tick）会被跳过但仍然收 bar。
//
// 这是主循环的唯一数据来源——外层不再有「遍历 bar」这一层。
func (e *engine) nextTick() (*Tick, int, bool) {
	for {
		// 数据源已失败：立刻中止。不能继续把剩余 bar 走完——
		// 那会以「无 tick」的姿态触发缺口兜底平仓、并继续回调 OnBar，
		// 策略拿着根本没撮合过的行情做决策、产生副作用，最后结果又被丢弃。
		if e.fatal != nil {
			return nil, 0, false
		}
		// 空窗行情先于相邻 bar 窗口的行情消费：时间上它更早，
		// 限价单撮合、止损止盈、OnTick 都必须先看到它。
		if e.gi < len(e.gbuf) {
			t := &e.gbuf[e.gi]
			e.gi++
			e.inGap = true
			return t, e.tk, true
		}
		e.inGap = false
		if e.ti < len(e.tbuf) {
			t := &e.tbuf[e.ti]
			e.ti++
			return t, e.tk, true
		}
		if e.tk >= 0 && e.tk < len(e.cfg.Bars) {
			e.closeBar(e.tk)
		}
		e.tk++
		if e.tk >= len(e.cfg.Bars) {
			// 尾段空窗：末根 bar 窗口结束到区间终点之间的行情。持仓若拖到
			// 这里，结束强平应发生在区间末尾的行情之后，而不是更早的末根收盘。
			if !e.tailDone {
				e.tailDone = true
				if e.fatal == nil && e.cfg.To > 0 {
					origin := e.cfg.Bars[len(e.cfg.Bars)-1].Start + e.barSpan()
					from, to := e.clampRange(origin, e.cfg.To)
					if to > from {
						e.gbuf = e.ticksOfRange(from, to)
						e.gi = 0
						e.gapOrigin = origin
						continue
					}
				}
			}
			return nil, 0, false
		}
		e.tbuf = e.ticksOf(e.tk)
		bar := &e.cfg.Bars[e.tk]
		if bar.Start < e.cfg.From || (e.cfg.To > 0 && bar.Start+e.barSpan() > e.cfg.To) {
			// Replace the input full-window OHLC before exposing a clipped window.
			clipped := AggregateTicks(e.tbuf, e.barSpan())
			if len(clipped) > 0 {
				b := clipped[len(clipped)-1]
				bar.Open, bar.High, bar.Low, bar.Close, bar.Volume = b.Open, b.High, b.Low, b.Close, b.Volume
			} else {
				px := e.curPx
				if len(e.tbuf) > 0 {
					px = e.tbuf[len(e.tbuf)-1].Last
				}
				bar.Open, bar.High, bar.Low, bar.Close, bar.Volume = px, px, px, px, 0
			}
		}
		e.ti = 0
		// 拉空窗行情（数据源已失败时不再多调，fatal 已置位、循环顶部会中止）：
		//   中段：上一根 bar 窗口结束到这一根起点之间
		//   首段：区间起点到首根 bar 之间
		// 这些时段的 tick 不参与 OHLC（无成交量），但仍可能推动价格穿越
		// 限价/止损/止盈——跳过它们等于凭空多活一段。取数范围同样裁剪到区间内。
		e.gbuf, e.gi = nil, 0
		if e.fatal == nil && (e.tk > 0 || e.cfg.From > 0) {
			origin := e.cfg.Bars[e.tk].Start
			gapStart := e.cfg.From
			if e.tk > 0 {
				origin = e.cfg.Bars[e.tk-1].Start + e.barSpan()
				gapStart = origin
			}
			from, to := e.clampRange(gapStart, e.cfg.Bars[e.tk].Start)
			if to > from {
				// The next query may reuse the feed's bar tick buffer.
				e.tbuf = slices.Clone(e.tbuf)
				e.gbuf = e.ticksOfRange(from, to)
				e.gapOrigin = origin
			}
		}
	}
}

// handleTick 处理一笔行情：执行上一笔留下的委托 → 出场判定 → 回调 OnTick。
func (e *engine) tickTradingDay(t *Tick) int {
	if s := t.TradingDay; s != "" {
		if s == e.dayCacheStr && e.dayCacheVal != 0 {
			return e.dayCacheVal
		}
		d := parseTradingDay(s)
		if d != 0 {
			e.dayCacheStr, e.dayCacheVal = s, d
			return d
		}
		// 非空但无法解析的交易日（如脏数据）不能缓存 0 并直接返回；
		// 继续用 tick 时间戳兜底，否则尾段跨日采样会失去交易日。
		if e.dayCacheStr == s {
			e.dayCacheStr, e.dayCacheVal = "", 0
		}
	}
	return TradingDay(int64(t.Ts))
}

func (e *engine) handleTick(t *Tick, k int) {
	// 交易日切换检测必须在 curPx/curDay 更新之前：切换前的权益按**上一笔行情**
	// 估值（curPx 还没被本笔覆盖），归入上一交易日。尾段行情跨日但不产生新 bar
	// 时，这些采样就是逐日切开收益的唯一依据。
	day := e.tickTradingDay(t)
	if e.curDay != 0 && day != e.curDay && e.curPx > 0 {
		if k >= len(e.cfg.Bars) {
			e.tailCross = append(e.tailCross, DailyCross{Day: e.curDay, Eq: e.equityAt(e.curPx)})
		}
	}
	// 换月：在更新到新合约行情之前，先用旧合约最后一笔行情处理旧持仓与挂单。
	// 这样旧仓不会被新合约的价格撮合，也不会把基差跳空算成盈亏。
	rollPlan := e.closeForRoll(k, t)
	e.cur = k
	e.curTs = int64(t.Ts)
	e.curPx = t.Last
	e.curDay = day
	if !e.inGap {
		// 空窗行情不属于下一根 bar 的窗口，不能算作它「收到过行情」：
		// bar 自身仍可能没有 tick，缺口兜底（High/Low 判出场）要照常生效。
		e.barHadTick = true
	}
	e.tickUse = bookUse{}
	e.tickSeq++
	if rollPlan != nil {
		e.reopenRollLots(k, t, rollPlan)
	}
	// 先撮合，再判出场。**不能**因为本笔有开仓成交就跳过整段出场判定——
	// 那样已有的其它笔会漏掉止损/止盈。刚建仓的那一笔由 lot.born 单独排除。
	if len(e.pend) > 0 {
		e.execOrders(k, *t)
	}
	if !e.book.empty() {
		e.checkExitTick(k, *t)
	}
	e.lastTickTs = int64(t.Ts)
	e.lastTickCopy = *t
	e.lastTick = &e.lastTickCopy
	if !e.skipTick {
		tickCopy := *t
		ctx := ctxImpl{e: e, position: e.pos, k: k, tick: &tickCopy, now: e.tickNow(int64(t.Ts)), contract: e.contract, adjust: e.adjust}
		e.str.OnTick(&ctx)
	}
	e.curTs = 0
}

// tickNow 回调里 Now() 的取值：正常 bar 的 tick 返回 0（回落 bars[k].Start）；
// 空窗 tick 没有对应的 bar，返回该 tick 所属空窗窗口的起点——窗口网格锚定在
// gapOrigin，起点恒不晚于行情时刻。首段空窗的 tick 在 bars[0].Start 之前，
// 偏移为负，取模要按向下取整处理（Go 的 % 向零截断会把窗口起点算到 tick 之后）。
func (e *engine) tickNow(ts int64) int64 {
	if !e.inGap {
		return 0
	}
	d := ts - e.gapOrigin
	m := d % e.barSpan()
	if m < 0 {
		m += e.barSpan()
	}
	return ts - m
}

// closeBar 一根 bar 的行情全部处理完：采样权益、回调 OnBar。
func (e *engine) closeBar(k int) {
	e.curTs = 0
	e.curDay = 0 // 跨 bar 不沿用上一根的交易日
	e.curPx = e.cfg.Bars[k].Close
	// 这根 bar 一笔行情都没有（数据缺口）：用 High/Low 兜底判一次出场。
	// 实盘中止损单挂在交易所，缺行情也照样会成交——静默漏掉等于凭空多活一段。
	b := e.cfg.Bars[k]
	partialStart := e.cfg.From > b.Start
	partialEnd := e.cfg.To > 0 && e.cfg.To < b.Start+e.barSpan()
	if !partialStart && !partialEnd && !e.barHadTick && !e.book.empty() {
		e.exitOnBarGap(k)
	}
	e.barHadTick = false
	e.equity[k] = e.markEquity(k)
	if partialEnd || (partialStart && b.Volume <= 0) {
		return
	}
	barCtx := ctxImpl{e: e, position: e.pos, k: k, bar: true, contract: e.contract, adjust: e.adjust}
	e.str.OnBar(&barCtx)
}

// execOrders 每个 tick 遍历整个委托队列：**一笔行情可以成交多张**。
//
// 限价单只要是「价格穿越」就成交——当前价 1000 时挂 9999 和 9998 两张买单，
// 下一笔跳到 9990，两张都满足条件，必须同时成交；若按「每 tick 只推进一张」，
// 第二张就要等下一笔行情，价格弹回去它反而错过，与真实交易所的行为不符。
//
// 市价单按队列顺序逐张吃对手方挂单量，吃不到足够量就按能吃的量成交。
// 未成交的限价单留在队列里继续等，直到成交或策略撤销（Context.CancelAll）。
func (e *engine) execOrders(k int, t Tick) {
	keep := e.pend[:0]
	for _, o := range e.pend {
		switch e.fillOrder(k, t, o) {
		case fillDone:
		case fillWait:
			keep = append(keep, o) // 限价单没到价：继续挂着
		case fillDrop:
			// 被拒（持仓冲突 / 强平窗口 / 手数不足）：作废
		}
	}
	e.pend = keep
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
		if e.cfg.FlatBefore > 0 && FlatWindow(int64(t.Ts), e.spec, e.cfg.FlatBefore) {
			e.warns = append(e.warns, fmt.Sprintf(
				"order %d dropped: open blocked by flat window @%d", o.id, int64(t.Ts)))
			return fillDrop
		}
	} else if e.book.empty() {
		return fillDrop // 无仓可平
	}

	if o.kind == ordClose {
		if o.qty > 0 {
			dir := int(o.dir)
			if dir != 1 && dir != -1 {
				return fillDrop
			}
			n := math.Floor(math.Min(o.qty, e.book.lots(dir)) + 1e-9)
			if n < 1 {
				return fillDrop
			}
			e.closeLots(k, t, dir, n, ExitSignal)
			return fillDone
		}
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

	// 限价单先判「到价了没有」，再谈手数。
	// 顺序反了会把「还没到价」误判成「算不出一手」直接丢掉委托——
	// 那样挂单永远等不到它该成交的那一刻。
	if o.typ == ordLimit && !limitTouchable(o, t) {
		return fillWait
	}

	if o.total <= 0 && o.kind == ordOpen && o.typ == ordLimit {
		// 限价单锁定计划手数：之后部分成交时按剩余手数继续吃，
		// 不能在下一笔行情重新按当时价格算（那样手数会漂移）。
		// ★ 风险按**限价**算，不按卖一/买一：限价单可能跨档成交、也可能部分成交在
		// 更差的价上，限价才是成交价的上界（多单）／下界（空单）。按卖一估会让
		// 实际入场价与止损的距离变大，实际风险超过 RiskMoney。
		mkt := t.Last
		if o.dir == Long && t.Asks[0].Px > 0 {
			mkt = t.Asks[0].Px
		} else if o.dir == Short && t.Bids[0].Px > 0 {
			mkt = t.Bids[0].Px
		}
		// 风险与保证金都按限价算（最坏成交价），估值仍用市价
		o.total = e.calcLots(k, o.limit, mkt, o.limit, o.stop)
		if o.total < 1 {
			e.rejected++
			return fillDrop
		}
	}

	// 手数怎么定，分两类：
	//
	//   限价单：首次撮合时已按**限价**锁定 o.total（最坏成交价），之后一律用它，
	//           不再重算——限价单的成交价上界是限价，价格变了手数也不该变。
	//   市价单：手数按价格算、价格又按手数吃档，两轮收敛。只用 t.Last 估算会让
	//           「按 Last 定的手数」配上「按五档吃的成交价」，风险与保证金都偏。
	var lots, px, filled float64
	var savedUse bookUse
	ok := false
	if o.typ == ordLimit {
		if o.total < 1 {
			e.rejected++
			return fillDrop
		}
		lots = o.total
		// ★ 部分成交可能跨多笔行情：期间权益下跌或已有持仓占用增加，
		// 锁定的 o.total 就不再符合当时的保证金上限，成交前必须复核。
		//
		// 复核用的价格取**所有可能成交价的上界**（保证金随价格单调增加）：
		//   多头限价：成交价 ≤ 限价 ⇒ 上界是 limit
		//   空头限价：吃买盘，成交价 ≤ 买一 ⇒ 上界是买一
		// 只取 max(Last, limit) 会漏掉空头在买一（可能高于两者）成交的情形：
		// Last=104、限价=100、买一=105 时成交在 105，复核却按 104 算。
		mplPx := t.Last
		if o.limit > mplPx {
			mplPx = o.limit
		}
		if o.dir == Short && t.Bids[0].Px > mplPx {
			mplPx = t.Bids[0].Px
		}
		if cap := e.maxLotsByMargin(mplPx); lots > cap {
			if cap < 1 {
				return fillWait // 暂时开不了：把委托留着，等资金恢复
			}
			lots = cap
		}
		// 撮合前先存盘口快照：建仓被拒时要回退，否则同一 tick 前面委托
		// 已消耗的量会被这张单白白吃掉、后面的委托只能吃更深的档。
		savedUse = e.tickUse
		px, filled, ok = e.fillPrice(o, t, lots, &e.tickUse)
		if !ok || px <= 0 || filled < 1 {
			return fillWait
		}
	} else {
		estPx := t.Last
		if o.dir == Long && t.Asks[0].Px > 0 {
			estPx = t.Asks[0].Px
		} else if o.dir == Short && t.Bids[0].Px > 0 {
			estPx = t.Bids[0].Px
		}
		// 探针轮用的是 e.tickUse 的副本，不会碰真实消耗；
		// 真实撮合前（下方）才存盘口快照，建仓被拒时回退。
		for iter := 0; iter < 2; iter++ {
			probe := e.tickUse // 每轮从真实消耗重新复制
			lots = e.calcLots(k, estPx, estPx, estPx, o.stop)
			if lots < 1 {
				e.rejected++
				return fillDrop
			}
			px, filled, ok = e.fillPrice(o, t, lots, &probe)
			if !ok || px <= 0 {
				return fillWait
			}
			if math.Abs(px-estPx) < 1e-9 {
				break
			}
			estPx = px
		}
		// 按定格手数真正成交一次（提交盘口消耗）
		savedUse = e.tickUse // 先存一份：建仓被拒时要回退盘口消耗
		px, filled, ok = e.fillPrice(o, t, lots, &e.tickUse)
		if !ok || px <= 0 || filled < 1 {
			return fillWait
		}
	}
	lots = filled

	// ★ 建仓可能被拒（止损/止盈方向相对实际成交价不合理）。
	// 那样盘口已经被这次撮合吃掉了，必须回退——否则「没有持仓、没有成交记录，
	// 但盘口少了一块」，后续委托按错误的剩余量成交。
	if !e.doEnter(k, px, o.dir, o.stop, o.target, lots) {
		e.tickUse = savedUse
		return fillDrop
	}
	// 部分成交（限价单在限价范围内吃不完全部手数）：只出队已成交部分对应的
	// 委托，剩余手数留到下一笔行情继续吃。
	if lots+1e-9 < o.total {
		o.total -= lots
		return fillWait
	}
	return fillDone
}

// calcLots 计算可开手数：风险预算与保证金占用上限取小。算不出 ≥1 手返回 0。
// calcLots 计算手数。riskPx 用于算风险距离、mktPx 用于估值与保证金——
// 两者分开是因为限价单的最坏成交价是限价（风险上界），而保证金要看市价。
func (e *engine) calcLots(k int, riskPx, mktPx, mplPx, stop float64) float64 {
	risk := math.Abs(riskPx - stop)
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
	if mpl := e.spec.MarginPerLot(mplPx); mpl > 0 {
		// 额度必须扣掉**已有持仓**占用的保证金，否则加仓会把总保证金顶穿上限。
		// 每手保证金按 mplPx 算：限价单传限价（最坏成交价），否则跨档成交后
		// 实际占用会超过 MarginCapPct。
		avail := e.equityAt(mktPx)*e.cfg.MarginCapPct/100.0 - e.usedMargin(mktPx)
		if avail < mpl {
			return 0
		}
		lots = math.Min(lots, math.Floor(avail/mpl))
	}
	// ★ 期货手数必须是整数。风险预算与保证金两条路各自 floor 过，
	// 但 MaxLots 是直接取 min、没取整——MaxLots=1.5 会算出 1.5 手，
	// 后续止盈/部分平仓都按整数假设，会得出半个仓位。
	lots = math.Floor(lots)
	if lots < 1 || math.IsInf(lots, 1) {
		return 0
	}
	return lots
}

// usedMargin 当前所有持仓占用的保证金。
//
// ★ 按**当前市价**而不是入场价算：保证金是逐日盯市的，
// 多仓在价格上涨后占用更多，用入场价会低估占用、把额度算大。
func (e *engine) usedMargin(px float64) float64 {
	if px <= 0 {
		px = e.curPx
	}
	if px <= 0 {
		return 0
	}
	var total float64
	for _, dir := range []int{1, -1} {
		s := e.book.slice(dir)
		for _, l := range *s {
			total += e.specFor(l.contract).MarginPerLot(px) * l.lots
		}
	}
	return total
}

// doEnter 建一笔新仓，加进账簿。允许多笔共存（加仓、锁仓），
// 是否只持一仓是策略自己的风控选择，引擎不替它判断。
func (e *engine) doEnter(k int, px float64, dir Dir, stop, target, lots float64) bool {
	risk := math.Abs(px - stop)
	if risk <= 0 || lots < 1 {
		e.rejected++
		return false
	}
	// 成交价可能远离下单时的参考价（限价单尤其），止损方向要按**实际成交价**再验一次：
	// 多头止损必须低于成交价、空头必须高于。否则会得到一个「反向止损」的仓。
	if (dir > 0 && stop >= px) || (dir < 0 && stop <= px) {
		e.rejected++
		e.warns = append(e.warns, fmt.Sprintf("enter rejected: stop %.4f on wrong side of fill %.4f", stop, px))
		return false
	}
	// 止盈方向同样要按成交价校验：多头止盈必须高于成交价、空头必须低于。
	// 写反了会在下一笔行情立刻"命中止盈"，按一个错误的价格平仓。
	if target > 0 && ((dir > 0 && target <= px) || (dir < 0 && target >= px)) {
		e.rejected++
		e.warns = append(e.warns, fmt.Sprintf("enter rejected: target %.4f on wrong side of fill %.4f", target, px))
		return false
	}
	fee := e.fee(px, lots, true, false)
	e.cash -= fee
	e.fees += fee
	e.nextLotID++
	e.book.add(lot{
		id:  e.nextLotID,
		dir: int(dir), lots: lots, entryPx: px, entryTs: e.nowTs(k), born: e.tickSeq,
		stop: stop, target: target, risk: risk, feeOpen: fee,
		openedDay: e.dayOf(k), contract: e.contract,
	})
	e.refreshPos()
	return true
}

// dayOf 第 k 根 bar 上的交易所交易日：优先用行情带的 TradingDay，
// 其次 bar 自己的，最后才回退到自然日推算（无 tick 来源时）。
func (e *engine) dayOf(k int) int {
	if e.curDay != 0 {
		return e.curDay
	}
	if k >= 0 && k < len(e.cfg.Bars) && e.cfg.Bars[k].TradingDay != 0 {
		return e.cfg.Bars[k].TradingDay
	}
	return TradingDay(e.nowTs(k))
}

// nowTs 当前成交时刻：tick 命中时为该 tick 时间，否则回落到当前 bar 起点。
func (e *engine) nowTs(k int) int64 {
	if e.curTs > 0 {
		return e.curTs
	}
	return e.cfg.Bars[k].Start
}

// barSpan 一根 bar 覆盖的秒数。BarSeconds<=0 时回落 60s（Run 会记一条警告，
// 因为回落值可能与 bar 的真实周期错位，tick 窗口随之错配）。
func (e *engine) barSpan() int64 {
	if e.cfg.BarSeconds > 0 {
		return e.cfg.BarSeconds
	}
	return 60
}

// clampRange 把 [from, to) 裁剪到回测区间 [cfg.From, cfg.To) 内（0 = 不限）。
// 区间边界可能落在某根 bar 的窗口中间，不裁剪会拿到区间外的行情，
// 让成交时间与「区间到此为止」的记录互相矛盾。
func (e *engine) clampRange(from, to int64) (int64, int64) {
	if e.cfg.From > 0 && from < e.cfg.From {
		from = e.cfg.From
	}
	if e.cfg.To > 0 && to > e.cfg.To {
		to = e.cfg.To
	}
	return from, to
}

// ticksOf 返回 bar k 覆盖时段 [Start, Start+barSpan) 内的 tick，裁剪到回测区间。
// 同一根 bar 内只查一次数据源。
func (e *engine) ticksOf(k int) []Tick {
	if e.tickLoaded && e.tickBar == k {
		return e.tickCache
	}
	from, to := e.clampRange(e.cfg.Bars[k].Start, e.cfg.Bars[k].Start+e.barSpan())
	if to <= from {
		// 整根 bar 的窗口都在区间外：没有行情，但 bar 本身仍要收（权益采样/OnBar）。
		e.tickBar, e.tickLoaded, e.tickCache = k, true, []Tick{}
		return e.tickCache
	}
	ts := e.ticksOfRange(from, to)
	e.tickBar, e.tickLoaded, e.tickCache = k, true, ts
	return ts
}

// ticksOfRange 直接向数据源拉取 [from, to) 的行情（空窗行情没有对应的 bar，
// 不走按 bar 缓存）。失败即置位 fatal——数据源错误**不能**当成「这段没行情」继续跑：
// 那会静默降级成更粗糙的撮合，把结论污染成看起来正常的样子。
func (e *engine) ticksOfRange(from, to int64) []Tick {
	ts, err := e.cfg.Feed.Ticks(from, to)
	if err != nil {
		if e.fatal == nil {
			e.fatal = fmt.Errorf("moon: tick feed @%d: %w", from, err)
		}
		return nil
	}
	if ts == nil {
		ts = []Tick{}
	}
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
		return eatBookUse(t.Bids[:], lots, t.Last, &e.tickUse.bid)
	}
	return eatBookUse(t.Asks[:], lots, t.Last, &e.tickUse.ask)
}

// fillPrice 算**开仓**成交价与可成交手数，带 tick 级量扣减。
//
// use 由调用方传入：估算阶段传副本（不污染真实消耗），成交阶段传 e.tickUse。
// 返回的 filled 可能小于 lots——限价单只能吃到该档剩余量，不能凭空多成交。
//
// 注意方向：买家吃卖盘、卖家吃买盘。fillDir 是平仓语义（多头平仓=卖出=吃买盘），
// 两者方向相反，不能互相复用。
func (e *engine) fillPrice(o *order, t Tick, lots float64, use *bookUse) (px, filled float64, ok bool) {
	if o.typ == ordLimit {
		if !limitTouchable(o, t) {
			return 0, 0, false
		}
		// 限价单**逐档吃**，只吃价格还在限价内的档位。
		// 买限价 102、卖一 100(1手)、卖二 101(有量) ⇒ 两档都要吃；
		// 早期只撮合最优一档，5 手的单只成交 1 手，剩下 4 手凭空消失。
		return eatLimitBook(o, t, lots, use)
	}

	// 市价单：吃掉对手方盘口。量不够时按最后一档价继续吃（等价于更深的档）。
	if lots <= 0 {
		return t.Last, 0, true
	}
	if o.dir == Long {
		return eatBookUse(t.Asks[:], lots, t.Last, &use.ask), lots, true
	}
	return eatBookUse(t.Bids[:], lots, t.Last, &use.bid), lots, true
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
			if l.born == e.tickSeq {
				kept = append(kept, l) // 本笔行情刚建仓，止损从下一笔起生效
				continue
			}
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
			if l.born == e.tickSeq || !targetHitFor(l, t.Last) {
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

// exitOnBarGap 无 tick 的 bar 上用 High/Low 兜底判出场（数据缺口）。
//
// 三道判定都要做，顺序与正常 tick 路径一致：
//
//	① 强平窗口（按时间判，缺口里跨过强平时段也必须平）
//	② 止损（跳空时按**更差的开盘价**成交，不能假设恰好停在止损价）
//	③ 止盈（按 TargetFrac 部分平仓，与 tick 路径口径一致）
func (e *engine) exitOnBarGap(k int) {
	b := e.cfg.Bars[k]
	// bar 价格非法时兜底判定没有意义：以 0 价平仓会把巨亏写进现金、污染整个账户；
	// 只看开收价还不够——高低价异常的损坏 bar 会让止损/止盈误判（Low=0 会把
	// 所有多头止损判成触发，High=0 会让所有空头止盈触发）。合成路径保证 OHLC
	// 合法，这里防的是缓存文件被改/数据损坏；跳过并记警告。
	if !validOHLC(b) {
		e.warns = append(e.warns, fmt.Sprintf(
			"bar %d 无 tick 且 OHLC 非法（o=%.4f h=%.4f l=%.4f c=%.4f），跳过缺口兜底出场",
			b.Start, b.Open, b.High, b.Low, b.Close))
		return
	}
	e.curTs = b.Start + e.barSpan()
	e.curPx = b.Close

	// ① 强平窗口：判**整根 bar 覆盖的时间区间**，不能只看 b.Start。
	// 一根 14:00 起、60 分钟的 bar 覆盖 14:30 起的强平窗口，但 14:00 本身不在窗口里——
	// 只看起点会整根漏判。
	if e.cfg.FlatBefore > 0 && e.barTouchesFlat(k) {
		e.closeAll(k, Tick{Last: b.Close}, ExitFlat)
		e.warns = append(e.warns, fmt.Sprintf("bar %d 无 tick，强平回退到 bar 收盘价", b.Start))
		return
	}

	// ② 止损：跳空开盘已越过止损位时，按开盘价成交（更差），
	//    否则按止损价。与 bar 级止损口径一致：min/max(open, stop)。
	for _, dir := range []int{1, -1} {
		s := e.book.slice(dir)
		kept := (*s)[:0]
		for _, l := range *s {
			hit := (dir > 0 && l.stop > 0 && b.Low <= l.stop) ||
				(dir < 0 && l.stop > 0 && b.High >= l.stop)
			if !hit {
				kept = append(kept, l)
				continue
			}
			px := l.stop
			if dir > 0 {
				px = math.Min(b.Open, l.stop) // 开盘 85 < 止损 95 ⇒ 成交在 85
			} else {
				px = math.Max(b.Open, l.stop)
			}
			e.bookTrade(k, Tick{Last: px}, l, px, ExitStop)
		}
		*s = kept
	}
	e.refreshPos()

	// ③ 止盈：按 TargetFrac 部分平仓（与 exitTargets 同口径），不是整笔扫掉
	for _, dir := range []int{1, -1} {
		s := e.book.slice(dir)
		for i := 0; i < len(*s); i++ {
			l := &(*s)[i]
			if l.target <= 0 {
				continue
			}
			hit := (dir > 0 && b.High >= l.target) || (dir < 0 && b.Low <= l.target)
			if !hit {
				continue
			}
			want := e.targetLotsOf(l)
			if want >= l.lots-1e-9 {
				e.bookTrade(k, Tick{Last: l.target}, *l, l.target, ExitTarget)
				*s = append((*s)[:i], (*s)[i+1:]...)
				i--
				continue
			}
			part := *l
			part.lots = want
			part.feeOpen = l.feeOpen * (want / l.lots)
			e.bookTrade(k, Tick{Last: l.target}, part, l.target, ExitTarget)
			l.lots -= want
			l.feeOpen -= part.feeOpen
			l.target = 0
		}
	}
	e.refreshPos()
	e.warns = append(e.warns, fmt.Sprintf("bar %d 无 tick，出场判定回退到 bar 高低价", b.Start))
}

// barTouchesFlat 第 k 根 bar 覆盖的时间区间是否与强平窗口有交集。
//
// 按分钟逐点检查（bar 最长一天也只有 1440 次），比只判起点可靠：
// 长周期 bar 的起点可能在窗口之前，收盘却在窗口之内。
func (e *engine) barTouchesFlat(k int) bool {
	b := e.cfg.Bars[k]
	span := e.barSpan()
	for t := b.Start; t < b.Start+span; t += 60 {
		if FlatWindow(t, e.spec, e.cfg.FlatBefore) {
			return true
		}
	}
	return false
}

// maxLotsByMargin 当前可用于新开仓的手数上限（按市价估值、扣已占用）。
func (e *engine) maxLotsByMargin(px float64) float64 {
	mpl := e.spec.MarginPerLot(px)
	if mpl <= 0 {
		return math.Inf(1)
	}
	avail := e.equityAt(e.curPx)*e.cfg.MarginCapPct/100.0 - e.usedMargin(e.curPx)
	if avail < mpl {
		return 0
	}
	return math.Floor(avail / mpl)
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
	legFee := e.feeFor(l.contract, px, l.lots, false, e.dayOf(k) == l.openedDay)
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
		OpenID:  l.id,
		EntryPx: l.entryPx, ExitPx: px, Lots: l.lots,
		Contract: l.contract, ExitContract: l.contract,
		StopPx: l.stop, Risk: l.risk, R: r, Fees: legFee + l.feeOpen, Reason: reason,
	})
}

// refreshPos 刷新聚合持仓（策略查询用）。
func (e *engine) refreshPos() { e.pos = e.book.pos() }

// fee 计算手续费。isOpen 与 isCloseToday 必须分开：
// 开仓用 FeeOpen，平昨用 FeeClose，平今用 FeeToday。
//
// 早期实现只有一个 isCloseToday，开仓走 else 分支用了 FeeClose——
// FeeOpen 与 FeeClose 不同的品种（如某些按月份分化的费率）开仓成本会错。
func (e *engine) fee(px, lots float64, isOpen, isCloseToday bool) float64 {
	return e.feeFor(e.contract, px, lots, isOpen, isCloseToday)
}

func (e *engine) feeFor(contract string, px, lots float64, isOpen, isCloseToday bool) float64 {
	s := e.specFor(contract)
	// ★ 0 表示**免费**，不是「未配置」。三个费率字段必须全部填写。
	// 之前写成 `if FeeToday > 0` 回落 FeeClose，把「平今免费」的品种（bu/fu）
	// 按平昨费率多收了钱——而日内策略几乎全是平今，偏差直接进结论。
	rate := s.FeeOpen
	if !isOpen {
		rate = s.FeeClose
		if isCloseToday {
			rate = s.FeeToday
		}
	}
	var f float64
	if s.FeeByMoney {
		f = px * lots * rate / 10000.0
	} else {
		f = lots * rate
	}
	return f * e.cfg.FeeMult
}

// equityAt 用指定价格给权益估值（逐笔算浮盈，不净额化）。
func (e *engine) equityAt(px float64) float64 {
	return e.cash + e.book.unrealized(px)
}

// markEquity 用第 k 根 bar 的收盘价估值。只用于收 bar 之后——
// tick 阶段必须用 equityAt(t.Last)，否则等于把未收盘的 Close 泄漏出去。
func (e *engine) markEquity(k int) float64 {
	if k < 0 || k >= len(e.cfg.Bars) {
		return e.cash
	}
	return e.equityAt(e.cfg.Bars[k].Close)
}
