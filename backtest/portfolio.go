package backtest

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

// 组合引擎与单品种 engine 的撮合/出场判定逐条对应（fillOrder、exitOnBarGap、
// closeLots、bookTrade 等），但账户与事件时钟是组合级的：单品种 engine 的
// cash/equity/usedMargin 都绑定在一个 Spec 与一个价格上，无法直接复用。
// 改其中一侧的成交/止损口径时，另一侧必须同步；本文件顶部与 engine.go 的
// 注释互相引用。

// SymbolConfig 组合回测中一个品种的行情与规格。
//
// 每个品种有自己的 Bars、tick 源与 Contract；引擎启动时对 Spec 做
// Effective(Contract) 折叠。账户（现金、保证金占用、权益）由所有品种**共享**。
type SymbolConfig struct {
	Spec Spec
	Bars []Bar
	// Feed 必须是**该品种**的 tick 源，区间语义与 Config.Feed 一致。
	Feed TickFeed
	// Contract 同 Config.Contract：给定时启用该品种 Spec.Rules 的
	// 按合约/月份覆盖，仅影响费率/保证金，不改变价格序列。
	Contract string
	// RollSchedule 该品种的换月表（nil 时保持旧行为）。
	RollSchedule *RollSchedule
	// RollMode/AdjustMode 未填时继承 PortfolioConfig 的同名字段。
	RollMode   RollMode
	AdjustMode AdjustMode
	// TickSize 可选最小变动价位（每手名义价口径）。
	TickSize float64
}

// PortfolioConfig 组合回测配置。
//
// 与 Config 的差别只有数据入口：Config 是单品种的 Spec/Bars/Feed，
// 这里换成 Symbols 列表。账户（现金/权益）、保证金占用上限、费率倍数、
// 强平窗口与回测区间是**全组合共享**的；RiskMoney/MaxLots 仍按单笔生效。
type PortfolioConfig struct {
	Symbols []SymbolConfig

	InitEquity   float64
	RiskMoney    float64
	MaxLots      float64
	MarginCapPct float64
	FeeMult      float64
	FlatBefore   int
	// TargetFrac 命中止盈时平掉的比例（默认 1=全平；止损永远全平）。
	TargetFrac float64
	// BarSeconds 一根 bar 覆盖的秒数，所有品种必须一致（同一回测周期）。
	BarSeconds int64
	From       int64
	To         int64
	Verbose    bool
	Tag        string
	// RollMode/AdjustMode 是组合内各品种的默认换月/复权口径；
	// SymbolConfig 自己给出时优先用品种级配置。
	RollMode   RollMode
	AdjustMode AdjustMode
}

// RunPortfolio 跑一次**组合回测**：一个账户、一份策略实例，同时推进多个品种。
//
// 语义要点：
//   - 现金、手续费、保证金占用、手数闸门是共享的。一个品种占用的保证金会
//     直接压缩其它品种的可开手数——这是组合与「脚本循环 N 次单品种」的本质区别。
//   - 每个品种有独立的持仓簿（可同时持多空、多笔），Trade.Symbol 标明来源。
//   - 事件按时间全局排序：同一时刻先收 bar（所有品种的 OnBar 都看得到彼此
//     刚收盘的 bar），再处理 tick，最后才是下一批事件。同一时刻的多个 bar
//     收盘会先全部更新状态、再依次回调 OnBar，保证跨品种的 as-of 视图一致。
//   - 策略通过 Context.Symbol() 识别当前品种；HistoryOf/PositionOf 可看
//     其它品种截至当前事件时刻的数据。
//   - 回测结束按每个品种最后一笔行情（无行情时回落末根收盘）强平。
func trimPortfolioBars(bars []Bar, from, to, span int64) []Bar {
	for len(bars) > 0 && from > 0 && bars[0].Start+span <= from {
		bars = bars[1:]
	}
	for len(bars) > 0 && to > 0 && bars[len(bars)-1].Start >= to {
		bars = bars[:len(bars)-1]
	}
	if len(bars) == 0 {
		return nil
	}
	partial := (from > 0 && from > bars[0].Start) ||
		(to > 0 && to < bars[len(bars)-1].Start+span)
	if partial {
		bars = slices.Clone(bars)
	}
	return bars
}

func RunPortfolio(s Strategy, cfg PortfolioConfig) (*Result, error) {
	if s == nil {
		return nil, fmt.Errorf("moon: nil strategy")
	}
	if len(cfg.Symbols) == 0 {
		return nil, fmt.Errorf("moon: empty symbols")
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

	// 复制并按品种代码排序：事件同秒时的先后、OnBar 回调顺序、警告顺序
	// 都依赖这个顺序。排序后结果可复现，不受调用方传参顺序影响。
	span := cfg.BarSeconds
	if span <= 0 {
		span = 60
	}
	syms := make([]SymbolConfig, len(cfg.Symbols))
	for i := range cfg.Symbols {
		syms[i] = cfg.Symbols[i]
		syms[i].Spec.Code = strings.ToLower(strings.TrimSpace(syms[i].Spec.Code))
		if syms[i].Spec.Code == "" {
			return nil, fmt.Errorf("moon: symbol %d: Spec.Code required", i)
		}
		if len(syms[i].Bars) == 0 {
			return nil, fmt.Errorf("moon: %s: empty bars", syms[i].Spec.Code)
		}
		syms[i].Bars = trimPortfolioBars(syms[i].Bars, cfg.From, cfg.To, span)
		if len(syms[i].Bars) == 0 {
			return nil, fmt.Errorf("moon: %s: empty bars in requested range", syms[i].Spec.Code)
		}
		if syms[i].Feed == nil {
			return nil, fmt.Errorf("moon: %s: 必须提供 tick 数据源", syms[i].Spec.Code)
		}
		if err := syms[i].Spec.Validate(); err != nil {
			return nil, fmt.Errorf("moon: %w", err)
		}
		if syms[i].RollSchedule != nil {
			if err := syms[i].RollSchedule.Validate(); err != nil {
				return nil, err
			}
			if !strings.EqualFold(syms[i].RollSchedule.Symbol, syms[i].Spec.Code) {
				return nil, fmt.Errorf("moon: 换月表品种 %q 与 Spec.Code %q 不一致",
					syms[i].RollSchedule.Symbol, syms[i].Spec.Code)
			}
		}
		if syms[i].RollMode == "" {
			syms[i].RollMode = cfg.RollMode
		}
		if syms[i].AdjustMode == "" {
			syms[i].AdjustMode = cfg.AdjustMode
		}
		if syms[i].RollSchedule != nil {
			if syms[i].RollMode == "" {
				syms[i].RollMode = RollFlat
			}
			if syms[i].RollMode == RollNone {
				syms[i].RollSchedule = nil
			}
		} else if syms[i].RollMode != "" && syms[i].RollMode != RollNone {
			return nil, fmt.Errorf("moon: %s 启用换月模式 %q 但未提供 RollSchedule", syms[i].Spec.Code, syms[i].RollMode)
		}
		if syms[i].RollSchedule != nil && syms[i].AdjustMode == "" {
			syms[i].AdjustMode = AdjustDiff
		}
		if syms[i].AdjustMode == "" {
			syms[i].AdjustMode = AdjustNone
		}
		if syms[i].RollMode != "" && syms[i].RollMode != RollNone && syms[i].RollMode != RollFlat && syms[i].RollMode != RollTransfer {
			return nil, fmt.Errorf("moon: %s 未知换月模式 %q", syms[i].Spec.Code, syms[i].RollMode)
		}
		if syms[i].AdjustMode != AdjustNone && syms[i].AdjustMode != AdjustDiff && syms[i].AdjustMode != AdjustRatio {
			return nil, fmt.Errorf("moon: %s 未知复权口径 %q", syms[i].Spec.Code, syms[i].AdjustMode)
		}
	}
	sort.Slice(syms, func(i, j int) bool { return syms[i].Spec.Code < syms[j].Spec.Code })
	for i := 1; i < len(syms); i++ {
		if syms[i].Spec.Code == syms[i-1].Spec.Code {
			return nil, fmt.Errorf("moon: 品种 %q 重复", syms[i].Spec.Code)
		}
	}
	cfg.Symbols = syms
	for i := range syms {
		sc := &syms[i]
		if sc.RollSchedule != nil {
			if err := checkRollCoverage(sc.RollSchedule, cfg.From, cfg.To, sc.Bars, cfg.BarSeconds); err != nil {
				return nil, fmt.Errorf("%s: %w", sc.Spec.Code, err)
			}
		}
	}

	pe := &portfolioEngine{
		cfg:   cfg,
		str:   s,
		cash:  cfg.InitEquity,
		span:  cfg.BarSeconds,
		index: make(map[string]*pSym, len(cfg.Symbols)),
	}
	if pe.span <= 0 {
		pe.span = 60
		pe.warns = append(pe.warns, "BarSeconds<=0：tick 窗口按 60s 回落；若 bar 周期不是 1m，行情窗口与 bar 错位，结果不可信")
	}
	codes := make([]string, 0, len(cfg.Symbols))
	for i := range cfg.Symbols {
		sc := &cfg.Symbols[i]
		contract := sc.Contract
		if sc.RollSchedule != nil {
			startTs := sc.Bars[0].Start
			if cfg.From > 0 {
				startTs = cfg.From
			}
			c, err := sc.RollSchedule.ContractAt(startTs)
			if err != nil {
				return nil, fmt.Errorf("moon: %s 换月表无法确定起点合约: %w", sc.Spec.Code, err)
			}
			contract = c
		}
		ps := &pSym{
			code:            sc.Spec.Code,
			spec:            sc.Spec.Effective(contract),
			baseSpec:        sc.Spec,
			defaultContract: sc.Contract,
			contract:        contract,
			rollMode:        sc.RollMode,
			adjustMode:      sc.AdjustMode,
			bars:            sc.Bars,
			feed:            sc.Feed,
			tickSize:        sc.TickSize,
			k:               -1,
			closedK:         -1,
		}
		if sc.RollSchedule != nil {
			ps.roll = sc.RollSchedule
		}
		ps.adjust = newRollAdjust(sc.AdjustMode, contract)
		pe.syms = append(pe.syms, ps)
		pe.index[ps.code] = ps
		codes = append(codes, ps.code)
	}
	pe.codes = codes

	// 主循环：所有品种的下一笔事件里取时间最早的一条。同一时间戳聚合处理：
	// 先收所有 bar，再处理所有 tick。bar 收盘时间取窗口终点（而不是像单品种
	// 那样在最后一笔 tick 后立刻收），这样其它品种在本窗口内的 tick 会先被
	// 消费，跨品种的「谁先看到」是确定的，也不会把未来数据提前暴露。
	for {
		ev, _ := pe.peekEvent()
		if pe.fatal != nil {
			return nil, pe.fatal
		}
		if ev == nil {
			break
		}
		ts := ev.ts
		var closes []eventRef
		var ticks []eventRef
		for {
			ev, sym := pe.peekEvent()
			if pe.fatal != nil {
				return nil, pe.fatal
			}
			if ev == nil || ev.ts != ts {
				break
			}
			pe.takeEvent(sym)
			if ev.isClose {
				closes = append(closes, eventRef{ev: *ev, sym: sym})
			} else {
				ticks = append(ticks, eventRef{ev: *ev, sym: sym})
			}
		}
		// 先把同一时刻所有 bar 的状态推进完（含缺口兜底出场），再统一采一次
		// 组合权益、统一回调 OnBar——否则先回调的品种看不到后收品种刚收盘的 bar。
		// 同一时刻只采一条，避免把「同秒的多个品种依次强平」造成的中途权益
		// 当成真实回撤点。
		for _, c := range closes {
			pe.finishBar(c.sym, c.ev.barK)
		}
		if len(closes) > 0 {
			pe.sample(pe.axisDay, ts, pe.markEquity())
		}
		for _, c := range closes {
			b := c.sym.bars[c.ev.barK]
			partialStart, partialEnd := pe.partialBar(c.sym, c.ev.barK)
			if partialEnd || (partialStart && b.Volume <= 0) {
				continue
			}
			pe.str.OnBar(&portfolioCtx{e: pe, sym: c.sym, k: c.ev.barK, history: pe.historyView()})
		}
		for _, t := range ticks {
			if pe.fatal != nil {
				return nil, pe.fatal
			}
			pe.handleTick(t.sym, &t.ev)
		}
	}
	pe.finish()
	return pe.result(), nil
}

// eventRef 一对事件与所属品种（用于同一时间戳的聚合处理）。
type eventRef struct {
	ev  pEvent
	sym *pSym
}

// pEvent 组合引擎里某个品种的下一个事件：要么一笔行情，要么一根 bar 收盘。
type pEvent struct {
	ts      float64
	isClose bool
	barK    int
	tick    Tick
	gap     bool
}

// pSym 组合回测中一个品种的全部状态：行情游标、持仓簿、委托队列与规格。
type pSym struct {
	code            string
	spec            Spec // 当前合约生效规格
	baseSpec        Spec
	defaultContract string
	contract        string
	rollMode        RollMode
	adjustMode      AdjustMode
	roll            *RollSchedule
	adjust          *rollAdjust
	bars            []Bar
	feed            TickFeed
	tickSize        float64

	// k 当前 bar（-1 未开始，len(Bars) 表示尾段）；barClosed 表示第 k 根
	// 的收盘事件已经生成；closedK 是截至当前事件时刻最后一根**已收盘** bar。
	k         int
	barClosed bool
	closedK   int
	tbuf      []Tick
	ti        int
	gbuf      []Tick
	gi        int
	gapOrigin int64
	tailDone  bool

	pending *pEvent

	book book
	pos  Position
	pend []*order

	curPx      float64
	lastTick   Tick
	lastTickTs int64
	tickUse    bookUse
	barHadTick bool
	tickSeq    int64
	// day 该品种自己的交易日（来自它自己的 tick/bar）：开仓归属与
	// 平今/平昨手续费都必须用它。不能读组合级日轴——组合里其它品种的
	// 事件会把那个值推到别的交易日（典型：股指与商品的节假日夜盘）。
	day int
}

// portfolioEngine 共享账户 + 多品种事件循环。
type portfolioEngine struct {
	cfg  PortfolioConfig
	str  Strategy
	span int64

	syms    []*pSym
	codes   []string
	index   map[string]*pSym
	history map[*pSym]portfolioHistory

	cash   float64
	fees   float64
	trades []Trade
	seq    int

	rejected int
	samples  []eqSample
	warns    []string

	nextLotID int64
	nextOrdID int64
	fatal     error
	rolls     []RollRecord

	curTs int64
	// axisDay 组合级**单调递增**的日轴，只用于按交易日切分权益/日收益。
	// 各品种自己的交易日可能不一致（如股指无夜盘 vs 商品夜盘归次日），
	// 所以这里取所有事件交易日的运行最大值；遇到低于轴的事件不回拨，
	// 否则同一个交易日会被拆成多段、日收益重复计数。
	axisDay int
}

// eqSample 一条权益采样。day 只用于日收益分组；ts 用于结果定位。
type eqSample struct {
	ts  int64
	day int
	eq  float64
}

func (pe *portfolioEngine) lookup(code string) *pSym {
	return pe.index[strings.ToLower(strings.TrimSpace(code))]
}

// ensureEvent 准备该品种的下一个事件。返回 false 表示流已结束。
//
// 顺序与单品种引擎一致：空窗行情 → bar 窗口行情 → bar 收盘 → 下一根。
// 唯一的差别是 bar 收盘不在这里执行，而是变成一个时间戳为窗口终点的事件，
// 交给全局循环排序。
func (pe *portfolioEngine) ensureEvent(s *pSym) bool {
	if s.pending != nil {
		return true
	}
	for {
		if pe.fatal != nil {
			return false
		}
		if s.gi < len(s.gbuf) {
			t := s.gbuf[s.gi]
			s.gi++
			s.pending = &pEvent{ts: t.Ts, barK: s.k, tick: t, gap: true}
			return true
		}
		if s.ti < len(s.tbuf) {
			t := s.tbuf[s.ti]
			s.ti++
			s.pending = &pEvent{ts: t.Ts, barK: s.k, tick: t}
			return true
		}
		if s.k >= 0 && s.k < len(s.bars) && !s.barClosed {
			s.pending = &pEvent{ts: float64(s.bars[s.k].Start + pe.span), barK: s.k, isClose: true}
			s.barClosed = true
			return true
		}
		if !pe.advance(s) {
			return false
		}
	}
}

// peekEvent 返回全局最早的事件（不消费）。同一时刻的排序规则：
// bar 收盘优先于 tick；同类事件按品种代码排序（syms 已排序）。
func (pe *portfolioEngine) peekEvent() (*pEvent, *pSym) {
	var best *pEvent
	var bestSym *pSym
	for _, s := range pe.syms {
		if !pe.ensureEvent(s) {
			continue
		}
		ev := s.pending
		if best == nil || ev.ts < best.ts || (ev.ts == best.ts && ev.isClose && !best.isClose) {
			best, bestSym = ev, s
		}
	}
	return best, bestSym
}

func (pe *portfolioEngine) takeEvent(s *pSym) *pEvent {
	ev := s.pending
	s.pending = nil
	return ev
}

// advance 把品种游标推进到下一根 bar 或尾段空窗。
func (pe *portfolioEngine) advance(s *pSym) bool {
	if s.k == -1 {
		s.k = 0
		s.barClosed = false
		s.tbuf = pe.ticksOf(s, 0)
		pe.clipPartialBar(s, 0)
		s.ti = 0
		s.gbuf, s.gi = nil, 0
		if pe.cfg.From > 0 {
			from, to := pe.clampRange(pe.cfg.From, s.bars[0].Start)
			if to > from {
				s.gbuf = pe.ticksOfRange(s, from, to)
				s.gapOrigin = s.bars[0].Start
			}
		}
		return true
	}
	if s.k < len(s.bars) {
		if s.k+1 < len(s.bars) {
			prevEnd := s.bars[s.k].Start + pe.span
			s.k++
			s.barClosed = false
			s.tbuf = pe.ticksOf(s, s.k)
			pe.clipPartialBar(s, s.k)
			s.ti = 0
			s.gbuf, s.gi = nil, 0
			from, to := pe.clampRange(prevEnd, s.bars[s.k].Start)
			if to > from {
				s.gbuf = pe.ticksOfRange(s, from, to)
				s.gapOrigin = prevEnd
			}
			return true
		}
		s.k = len(s.bars)
		s.tbuf, s.ti = nil, 0
		s.gbuf, s.gi = nil, 0
		if !s.tailDone {
			s.tailDone = true
			if pe.cfg.To > 0 {
				origin := s.bars[len(s.bars)-1].Start + pe.span
				from, to := pe.clampRange(origin, pe.cfg.To)
				if to > from {
					s.gbuf = pe.ticksOfRange(s, from, to)
					s.gapOrigin = origin
				}
			}
		}
		return len(s.gbuf) > 0
	}
	return false
}

// clipPartialBar replaces the input full-window OHLC of a bar clipped by the
// backtest [From, To) range with the OHLC of the ticks actually inside it.
func (pe *portfolioEngine) clipPartialBar(s *pSym, k int) {
	b := &s.bars[k]
	if !((pe.cfg.From > 0 && b.Start < pe.cfg.From) ||
		(pe.cfg.To > 0 && b.Start+pe.span > pe.cfg.To)) {
		return
	}
	clipped := AggregateTicks(s.tbuf, pe.span)
	if len(clipped) > 0 {
		last := clipped[len(clipped)-1]
		b.Open, b.High, b.Low, b.Close, b.Volume = last.Open, last.High, last.Low, last.Close, last.Volume
		return
	}
	px := s.curPx
	if len(s.tbuf) > 0 {
		px = s.tbuf[len(s.tbuf)-1].Last
	}
	b.Open, b.High, b.Low, b.Close, b.Volume = px, px, px, px, 0
}

func (pe *portfolioEngine) partialBar(s *pSym, k int) (start, end bool) {
	b := s.bars[k]
	start = pe.cfg.From > 0 && pe.cfg.From > b.Start
	end = pe.cfg.To > 0 && pe.cfg.To < b.Start+pe.span
	return start, end
}

// handleTick 处理一笔行情：跨日采样 → 撮合挂单 → 出场判定 → OnTick。
func (pe *portfolioEngine) handleTick(s *pSym, ev *pEvent) {
	t := ev.tick
	// 品种自己的交易日：开仓归属、平今/平昨都按它，不随其它品种漂移。
	d := tickDay(t)
	s.day = d
	// 组合日轴的跨日采样必须在更新本笔价格之前：上一交易日的最后权益
	// 按**上一笔行情**估值。
	pe.advanceAxisDay(d, t.Ts)
	// 换月在更新到新合约行情前完成：旧仓按旧合约最后一笔行情平掉。
	plan := pe.closeForRoll(s, ev.barK, t)
	s.day = d // closeForRoll 可能临时切回旧交易日，这里恢复本笔行情所属日
	pe.curTs = int64(t.Ts)
	s.curPx = t.Last
	if !ev.gap {
		s.barHadTick = true
	}
	s.tickUse = bookUse{}
	s.tickSeq++
	if plan != nil {
		pe.reopenRollLots(s, ev.barK, t, plan)
	}
	pe.execOrders(s, t)
	pe.checkExitTick(s, t)
	s.lastTickTs = int64(t.Ts)
	s.lastTick = t
	pe.str.OnTick(&portfolioCtx{
		e: pe, sym: s, k: ev.barK, tick: &t, history: pe.historyView(),
		now: pe.tickNow(s, int64(t.Ts), ev.gap),
	})
	pe.curTs = 0
}

// finishBar 收一根 bar：缺口兜底出场、权益采样、推进 closedK。
// OnBar 回调由调用方在同一时刻的**所有** bar 都 finish 完之后统一发出。
func (pe *portfolioEngine) finishBar(s *pSym, k int) {
	b := s.bars[k]
	d := barDay(b)
	s.day = d
	pe.advanceAxisDay(d, float64(b.Start+pe.span))
	pe.curTs = 0
	s.curPx = b.Close
	partialStart, partialEnd := pe.partialBar(s, k)
	if !partialStart && !partialEnd && !s.barHadTick && !s.book.empty() {
		pe.exitOnBarGap(s, k)
	}
	s.barHadTick = false
	s.closedK = k
	pe.history = nil
}

// tickNow 空窗 tick 的回调时点：所属空窗窗口的起点（恒不晚于行情时刻）。
func (pe *portfolioEngine) tickNow(s *pSym, ts int64, gap bool) int64 {
	if !gap {
		return 0
	}
	d := ts - s.gapOrigin
	m := d % pe.span
	if m < 0 {
		m += pe.span
	}
	return ts - m
}

// advanceAxisDay 推进**组合日轴**并结算上一交易日的权益采样。
//
// 日轴取所有事件交易日的运行最大值：股指与商品的 CTP TradingDay 不一致时
// （商品周五夜盘已归下周一，股指仍是周五），事件序列会出现 D→D+3→D 的
// 回拨；如果每次不等就切日，同一个交易日会被拆成多条日收益。所以：
//   - 事件日 > 轴：结算旧轴日、轴推进；
//   - 事件日 <= 轴：只影响该品种自己的开平仓口径（s.day），不动组合日轴。
//
// d 来自 tick/bar 自己的 TradingDay，缺失时按自然日推算。
func (pe *portfolioEngine) advanceAxisDay(d int, ts float64) {
	if d <= 0 {
		d = TradingDay(int64(ts))
	}
	if pe.axisDay == 0 {
		pe.axisDay = d
		return
	}
	if d > pe.axisDay {
		pe.sample(pe.axisDay, ts, pe.markEquity())
		pe.axisDay = d
	}
}

func (pe *portfolioEngine) sample(day int, ts float64, eq float64) {
	if day <= 0 {
		day = TradingDay(int64(ts))
	}
	pe.samples = append(pe.samples, eqSample{ts: int64(ts), day: day, eq: eq})
}

func tickDay(t Tick) int {
	if t.TradingDay != "" {
		if d := parseTradingDay(t.TradingDay); d != 0 {
			return d
		}
	}
	return TradingDay(int64(t.Ts))
}

func barDay(b Bar) int {
	if b.TradingDay != 0 {
		return b.TradingDay
	}
	return TradingDay(b.Start)
}

// ---- 数据加载 ----

func (pe *portfolioEngine) clampRange(from, to int64) (int64, int64) {
	if pe.cfg.From > 0 && from < pe.cfg.From {
		from = pe.cfg.From
	}
	if pe.cfg.To > 0 && to > pe.cfg.To {
		to = pe.cfg.To
	}
	return from, to
}

func (pe *portfolioEngine) ticksOf(s *pSym, k int) []Tick {
	from, to := pe.clampRange(s.bars[k].Start, s.bars[k].Start+pe.span)
	if to <= from {
		return nil
	}
	return pe.ticksOfRange(s, from, to)
}

func (pe *portfolioEngine) ticksOfRange(s *pSym, from, to int64) []Tick {
	ts, err := s.feed.Ticks(from, to)
	if err != nil {
		if pe.fatal == nil {
			pe.fatal = fmt.Errorf("moon: %s tick feed @%d: %w", s.code, from, err)
		}
		return nil
	}
	if ts == nil {
		return []Tick{}
	}
	if _, ok := s.feed.(*TDFeed); ok {
		return ts // TDFeed.Ticks already returns an owned slice.
	}
	// Other symbols can query a shared feed before this window is consumed.
	return slices.Clone(ts)
}

// ---- 撮合 ----

func (pe *portfolioEngine) execOrders(s *pSym, t Tick) {
	keep := s.pend[:0]
	for _, o := range s.pend {
		switch pe.fillOrder(s, t, o) {
		case fillDone:
		case fillWait:
			keep = append(keep, o)
		case fillDrop:
		}
	}
	s.pend = keep
}

func (pe *portfolioEngine) fillOrder(s *pSym, t Tick, o *order) fillResult {
	if o.kind == ordOpen {
		if pe.cfg.FlatBefore > 0 && FlatWindow(int64(t.Ts), s.spec, pe.cfg.FlatBefore) {
			pe.warns = append(pe.warns, fmt.Sprintf(
				"%s: order %d dropped: open blocked by flat window @%d", s.code, o.id, int64(t.Ts)))
			return fillDrop
		}
	} else if s.book.empty() {
		return fillDrop
	}

	if o.kind == ordClose {
		if o.qty > 0 {
			dir := int(o.dir)
			if dir != 1 && dir != -1 {
				return fillDrop
			}
			n := math.Floor(math.Min(o.qty, s.book.lots(dir)) + 1e-9)
			if n < 1 {
				return fillDrop
			}
			pe.closeLots(s, t, dir, n, ExitSignal)
			return fillDone
		}
		done := false
		for _, dir := range []int{1, -1} {
			if n := pe.partLots(s, dir, o.frac); n >= 1 {
				pe.closeLots(s, t, dir, n, ExitSignal)
				done = true
			}
		}
		if !done {
			return fillDrop
		}
		return fillDone
	}

	if o.typ == ordLimit && !limitTouchable(o, t) {
		return fillWait
	}

	if o.total <= 0 && o.kind == ordOpen && o.typ == ordLimit {
		mkt := t.Last
		if o.dir == Long && t.Asks[0].Px > 0 {
			mkt = t.Asks[0].Px
		} else if o.dir == Short && t.Bids[0].Px > 0 {
			mkt = t.Bids[0].Px
		}
		o.total = pe.calcLots(s, o.limit, mkt, o.limit, o.stop)
		if o.total < 1 {
			pe.rejected++
			return fillDrop
		}
	}

	var lots, px, filled float64
	var savedUse bookUse
	ok := false
	if o.typ == ordLimit {
		if o.total < 1 {
			pe.rejected++
			return fillDrop
		}
		lots = o.total
		mplPx := t.Last
		if o.limit > mplPx {
			mplPx = o.limit
		}
		if o.dir == Short && t.Bids[0].Px > mplPx {
			mplPx = t.Bids[0].Px
		}
		if cap := pe.maxLotsByMargin(s, mplPx); lots > cap {
			if cap < 1 {
				return fillWait
			}
			lots = cap
		}
		savedUse = s.tickUse
		px, filled, ok = pe.fillPrice(s, o, t, lots, &s.tickUse)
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
		for iter := 0; iter < 2; iter++ {
			probe := s.tickUse
			lots = pe.calcLots(s, estPx, estPx, estPx, o.stop)
			if lots < 1 {
				pe.rejected++
				return fillDrop
			}
			px, filled, ok = pe.fillPrice(s, o, t, lots, &probe)
			if !ok || px <= 0 {
				return fillWait
			}
			if math.Abs(px-estPx) < 1e-9 {
				break
			}
			estPx = px
		}
		savedUse = s.tickUse
		px, filled, ok = pe.fillPrice(s, o, t, lots, &s.tickUse)
		if !ok || px <= 0 || filled < 1 {
			return fillWait
		}
	}
	lots = filled

	if !pe.doEnter(s, px, o.dir, o.stop, o.target, lots) {
		s.tickUse = savedUse
		return fillDrop
	}
	if lots+1e-9 < o.total {
		o.total -= lots
		return fillWait
	}
	return fillDone
}

// calcLots 组合账户下的手数：风险预算、全局保证金上限、MaxLots 取小。
func (pe *portfolioEngine) calcLots(s *pSym, riskPx, mktPx, mplPx, stop float64) float64 {
	risk := math.Abs(riskPx - stop)
	if risk <= 0 {
		return 0
	}
	lots := math.Inf(1)
	if pe.cfg.RiskMoney > 0 {
		lots = math.Floor(pe.cfg.RiskMoney / risk)
	}
	if pe.cfg.MaxLots > 0 {
		lots = math.Min(lots, pe.cfg.MaxLots)
	}
	if mpl := s.spec.MarginPerLot(mplPx); mpl > 0 {
		avail := pe.markEquityFor(s, mktPx)*pe.cfg.MarginCapPct/100.0 - pe.usedMarginFor(s, mktPx)
		if avail < mpl {
			return 0
		}
		lots = math.Min(lots, math.Floor(avail/mpl))
	}
	lots = math.Floor(lots)
	if lots < 1 || math.IsInf(lots, 1) {
		return 0
	}
	return lots
}

// usedMargin 全组合当前占用的保证金：逐品种按各自最新价估值。
func (pe *portfolioEngine) usedMargin() float64 {
	return pe.usedMarginFor(nil, 0)
}

// usedMarginFor 同 usedMargin，但把当前品种的持仓按指定价格估值。
// 手数计算用拟成交价给已有持仓估值，与单品种引擎的口径一致。
func (pe *portfolioEngine) usedMarginFor(cur *pSym, px float64) float64 {
	var total float64
	for _, s := range pe.syms {
		q := s.curPx
		if s == cur && px > 0 {
			q = px
		}
		if q <= 0 {
			continue
		}
		for _, dir := range []int{1, -1} {
			sl := s.book.slice(dir)
			for _, l := range *sl {
				total += s.specFor(l.contract).MarginPerLot(q) * l.lots
			}
		}
	}
	return total
}

// maxLotsByMargin 当前品种还能开多少手（扣掉其它品种已占用的保证金）。
func (pe *portfolioEngine) maxLotsByMargin(s *pSym, px float64) float64 {
	mpl := s.spec.MarginPerLot(px)
	if mpl <= 0 {
		return math.Inf(1)
	}
	avail := pe.markEquity()*pe.cfg.MarginCapPct/100.0 - pe.usedMargin()
	if avail < mpl {
		return 0
	}
	return math.Floor(avail / mpl)
}

// markEquityFor 用「当前品种的指定价格 + 其它品种最新价」给全组合估值。
// 手数计算必须用它：单品种引擎也是按拟成交价给已有持仓估值的。
func (pe *portfolioEngine) markEquityFor(s *pSym, px float64) float64 {
	total := pe.cash
	for _, x := range pe.syms {
		q := x.curPx
		if x == s && px > 0 {
			q = px
		}
		if q <= 0 {
			continue
		}
		total += x.book.unrealized(q)
	}
	return total
}

// markEquity 用各品种最新价给全组合估值。
func (pe *portfolioEngine) markEquity() float64 {
	return pe.markEquityFor(nil, 0)
}

func (pe *portfolioEngine) doEnter(s *pSym, px float64, dir Dir, stop, target, lots float64) bool {
	risk := math.Abs(px - stop)
	if risk <= 0 || lots < 1 {
		pe.rejected++
		return false
	}
	if (dir > 0 && stop >= px) || (dir < 0 && stop <= px) {
		pe.rejected++
		pe.warns = append(pe.warns, fmt.Sprintf("%s: enter rejected: stop %.4f on wrong side of fill %.4f", s.code, stop, px))
		return false
	}
	if target > 0 && ((dir > 0 && target <= px) || (dir < 0 && target >= px)) {
		pe.rejected++
		pe.warns = append(pe.warns, fmt.Sprintf("%s: enter rejected: target %.4f on wrong side of fill %.4f", s.code, target, px))
		return false
	}
	fee := pe.fee(s.spec, px, lots, true, false)
	pe.cash -= fee
	pe.fees += fee
	pe.nextLotID++
	s.book.add(lot{
		id:  pe.nextLotID,
		dir: int(dir), lots: lots, entryPx: px, entryTs: pe.nowTs(s),
		born: s.tickSeq, stop: stop, target: target, risk: risk,
		feeOpen: fee, openedDay: pe.dayNow(s), contract: s.contract,
	})
	s.refreshPos()
	pe.history = nil
	return true
}

func (pe *portfolioEngine) nowTs(s *pSym) int64 {
	if pe.curTs > 0 {
		return pe.curTs
	}
	if s.k >= 0 && s.k < len(s.bars) {
		return s.bars[s.k].Start
	}
	if len(s.bars) > 0 {
		return s.bars[len(s.bars)-1].Start
	}
	return 0
}

// dayNow 该品种**自己**的交易日。不能用组合日轴：股指与商品事件交错时，
// 轴可能已是另一个品种的交易日，平今/平昨会按错日子收费。
func (pe *portfolioEngine) dayNow(s *pSym) int {
	if s.day != 0 {
		return s.day
	}
	if s.k >= 0 && s.k < len(s.bars) && s.bars[s.k].TradingDay != 0 {
		return s.bars[s.k].TradingDay
	}
	return TradingDay(pe.nowTs(s))
}

func (pe *portfolioEngine) fillDir(s *pSym, t Tick, dir int, lots float64) float64 {
	if dir > 0 {
		return eatBookUse(t.Bids[:], lots, t.Last, &s.tickUse.bid)
	}
	return eatBookUse(t.Asks[:], lots, t.Last, &s.tickUse.ask)
}

func (pe *portfolioEngine) fillPrice(s *pSym, o *order, t Tick, lots float64, use *bookUse) (px, filled float64, ok bool) {
	if o.typ == ordLimit {
		if !limitTouchable(o, t) {
			return 0, 0, false
		}
		return eatLimitBook(o, t, lots, use)
	}
	if lots <= 0 {
		return t.Last, 0, true
	}
	if o.dir == Long {
		return eatBookUse(t.Asks[:], lots, t.Last, &use.ask), lots, true
	}
	return eatBookUse(t.Bids[:], lots, t.Last, &use.bid), lots, true
}

// ---- 出场 ----

func (pe *portfolioEngine) checkExitTick(s *pSym, t Tick) {
	if s.book.empty() {
		return
	}
	if pe.cfg.FlatBefore > 0 && FlatWindow(pe.curTs, s.spec, pe.cfg.FlatBefore) {
		pe.closeAll(s, t, ExitFlat)
		return
	}
	pe.exitStops(s, t)
	pe.exitTargets(s, t)
}

func (pe *portfolioEngine) exitStops(s *pSym, t Tick) {
	n := 0
	for _, dir := range []int{1, -1} {
		sl := s.book.slice(dir)
		kept := (*sl)[:0]
		for _, l := range *sl {
			if l.born == s.tickSeq {
				kept = append(kept, l)
				continue
			}
			if stopHitFor(&l, t.Last) {
				pe.bookTrade(s, t, l, pe.fillDir(s, t, dir, l.lots), ExitStop)
				n++
				continue
			}
			kept = append(kept, l)
		}
		*sl = kept
	}
	if n > 0 {
		s.refreshPos()
		pe.history = nil
	}
}

func (pe *portfolioEngine) exitTargets(s *pSym, t Tick) {
	n := 0
	for _, dir := range []int{1, -1} {
		sl := s.book.slice(dir)
		for i := 0; i < len(*sl); i++ {
			l := &(*sl)[i]
			if l.born == s.tickSeq || !targetHitFor(l, t.Last) {
				continue
			}
			want := pe.targetLotsOf(l)
			if want >= l.lots-1e-9 {
				pe.bookTrade(s, t, *l, l.target, ExitTarget)
				*sl = append((*sl)[:i], (*sl)[i+1:]...)
				i--
				n++
				continue
			}
			part := *l
			part.lots = want
			part.feeOpen = l.feeOpen * (want / l.lots)
			pe.bookTrade(s, t, part, l.target, ExitTarget)
			l.lots -= want
			l.feeOpen -= part.feeOpen
			l.target = 0
			n++
		}
	}
	if n > 0 {
		s.refreshPos()
		pe.history = nil
	}
}

func (pe *portfolioEngine) targetLotsOf(l *lot) float64 {
	frac := pe.cfg.TargetFrac
	if frac <= 0 || frac >= 1-1e-9 {
		return l.lots
	}
	n := math.Floor(l.lots*frac + 1e-9)
	if n < 1 || n > l.lots {
		return l.lots
	}
	return n
}

// exitOnBarGap 无 tick 的 bar 用 High/Low 兜底判出场（与单品种引擎同口径）。
func (pe *portfolioEngine) exitOnBarGap(s *pSym, k int) {
	b := s.bars[k]
	if !validOHLC(b) {
		pe.warns = append(pe.warns, fmt.Sprintf(
			"%s: bar %d 无 tick 且 OHLC 非法（o=%.4f h=%.4f l=%.4f c=%.4f），跳过缺口兜底出场",
			s.code, b.Start, b.Open, b.High, b.Low, b.Close))
		return
	}
	pe.curTs = b.Start + pe.span
	s.curPx = b.Close

	if pe.cfg.FlatBefore > 0 && pe.barTouchesFlat(s, k) {
		pe.closeAll(s, Tick{Last: b.Close}, ExitFlat)
		pe.warns = append(pe.warns, fmt.Sprintf("%s: bar %d 无 tick，强平回退到 bar 收盘价", s.code, b.Start))
		return
	}

	for _, dir := range []int{1, -1} {
		sl := s.book.slice(dir)
		kept := (*sl)[:0]
		for _, l := range *sl {
			hit := (dir > 0 && l.stop > 0 && b.Low <= l.stop) ||
				(dir < 0 && l.stop > 0 && b.High >= l.stop)
			if !hit {
				kept = append(kept, l)
				continue
			}
			px := l.stop
			if dir > 0 {
				px = math.Min(b.Open, l.stop)
			} else {
				px = math.Max(b.Open, l.stop)
			}
			pe.bookTrade(s, Tick{Last: px}, l, px, ExitStop)
		}
		*sl = kept
	}
	s.refreshPos()
	pe.history = nil

	for _, dir := range []int{1, -1} {
		sl := s.book.slice(dir)
		for i := 0; i < len(*sl); i++ {
			l := &(*sl)[i]
			if l.target <= 0 {
				continue
			}
			hit := (dir > 0 && b.High >= l.target) || (dir < 0 && b.Low <= l.target)
			if !hit {
				continue
			}
			want := pe.targetLotsOf(l)
			if want >= l.lots-1e-9 {
				pe.bookTrade(s, Tick{Last: l.target}, *l, l.target, ExitTarget)
				*sl = append((*sl)[:i], (*sl)[i+1:]...)
				i--
				continue
			}
			part := *l
			part.lots = want
			part.feeOpen = l.feeOpen * (want / l.lots)
			pe.bookTrade(s, Tick{Last: l.target}, part, l.target, ExitTarget)
			l.lots -= want
			l.feeOpen -= part.feeOpen
			l.target = 0
		}
	}
	s.refreshPos()
	pe.history = nil
	pe.warns = append(pe.warns, fmt.Sprintf("%s: bar %d 无 tick，出场判定回退到 bar 高低价", s.code, b.Start))
}

func (pe *portfolioEngine) barTouchesFlat(s *pSym, k int) bool {
	b := s.bars[k]
	for t := b.Start; t < b.Start+pe.span; t += 60 {
		if FlatWindow(t, s.spec, pe.cfg.FlatBefore) {
			return true
		}
	}
	return false
}

func (pe *portfolioEngine) closeAll(s *pSym, t Tick, reason ExitReason) {
	for _, dir := range []int{1, -1} {
		pe.closeLots(s, t, dir, s.book.lots(dir), reason)
	}
}

func (pe *portfolioEngine) closeLots(s *pSym, t Tick, dir int, lots float64, reason ExitReason) {
	lots = math.Floor(lots + 1e-9)
	if lots < 1 {
		return
	}
	for _, l := range s.book.take(dir, lots) {
		pe.bookTrade(s, t, l, pe.fillDir(s, t, dir, l.lots), reason)
	}
	s.refreshPos()
	pe.history = nil
}

func (pe *portfolioEngine) partLots(s *pSym, dir int, frac float64) float64 {
	total := s.book.lots(dir)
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

func (pe *portfolioEngine) bookTrade(s *pSym, t Tick, l lot, px float64, reason ExitReason) {
	legFee := pe.fee(s.specFor(l.contract), px, l.lots, false, pe.dayNow(s) == l.openedDay)
	pe.cash += (px-l.entryPx)*float64(l.dir)*l.lots - legFee
	pe.fees += legFee
	pe.seq++
	r := 0.0
	if l.risk > 1e-12 {
		r = (px - l.entryPx) / l.risk * float64(l.dir)
	}
	pe.trades = append(pe.trades, Trade{
		Tag: pe.cfg.Tag, Symbol: s.code, Seq: pe.seq, Dir: Dir(l.dir),
		EntryTs: l.entryTs, ExitTs: pe.nowTs(s),
		OpenID:  l.id,
		EntryPx: l.entryPx, ExitPx: px, Lots: l.lots,
		Contract: l.contract, ExitContract: l.contract,
		StopPx: l.stop, Risk: l.risk, R: r, Fees: legFee + l.feeOpen, Reason: reason,
	})
}

// fee 与单品种 engine.fee 同一口径：开仓 FeeOpen、平昨 FeeClose、平今 FeeToday。
func (pe *portfolioEngine) fee(s Spec, px, lots float64, isOpen, isCloseToday bool) float64 {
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
	return f * pe.cfg.FeeMult
}

func (s *pSym) refreshPos() { s.pos = s.book.pos() }

// ---- 收尾 ----

func (pe *portfolioEngine) finish() {
	var endTs int64
	for _, s := range pe.syms {
		if s.curPx <= 0 && len(s.bars) > 0 {
			s.curPx = s.bars[len(s.bars)-1].Close
		}
		if s.lastTickTs > endTs {
			endTs = s.lastTickTs
		}
		if len(s.bars) > 0 {
			if e := s.bars[len(s.bars)-1].Start + pe.span; e > endTs {
				endTs = e
			}
		}
	}
	if pe.cfg.To > 0 {
		endTs = pe.cfg.To
	}
	pe.curTs = endTs
	if pe.axisDay == 0 {
		for _, s := range pe.syms {
			if s.day > pe.axisDay {
				pe.axisDay = s.day
			}
		}
	}
	if pe.axisDay == 0 {
		for _, s := range pe.syms {
			if len(s.bars) > 0 {
				pe.axisDay = barDay(s.bars[len(s.bars)-1])
				break
			}
		}
	}
	for _, s := range pe.syms {
		if s.book.empty() {
			continue
		}
		closeTick := Tick{Last: s.curPx}
		if s.lastTick.Last > 0 && len(s.bars) > 0 && s.lastTickTs >= s.bars[len(s.bars)-1].Start {
			closeTick = s.lastTick
		}
		pe.closeAll(s, closeTick, ExitEnd)
	}
	pe.sample(pe.axisDay, float64(endTs), pe.markEquity())
}

func (pe *portfolioEngine) result() *Result {
	equity := make([]float64, len(pe.samples))
	eqTs := make([]int64, len(pe.samples))
	for i, sm := range pe.samples {
		equity[i] = sm.eq
		eqTs[i] = sm.ts
	}
	bars := 0
	for _, s := range pe.syms {
		bars += len(s.bars)
	}
	mdd := MaxDrawdown(pe.cfg.InitEquity, equity)
	daily := dailyReturnsSamples(pe.samples, pe.cfg.InitEquity)
	return &Result{
		Trades: pe.trades, Equity: equity, EquityTs: eqTs, InitEquity: pe.cfg.InitEquity,
		EndEquity: pe.markEquity(), Fees: pe.fees, Bars: bars,
		Rejected: pe.rejected, MaxDD: mdd, Risk: CalcRisk(daily, mdd),
		Warnings: pe.warns, Symbols: pe.codes, Rolls: pe.rolls,
	}
}

// dailyReturnsSamples 从权益采样提取每个交易日的收益：同一交易日只取最后一条，
// 日收益 = 当日末权益 / 上一日末权益 - 1。首日以 init 为基准。
//
// ★ 必须按交易日**全局归并**，不能只合并连续段。组合里不同品种的 CTP
// TradingDay 可能不一致（商品夜盘已归下一交易日、股指没有夜盘），事件序列
// 会出现 D→D+3→D 的回拨；按连续段分组会把同一个 D 拆成多条日收益。
// 日轴本身已保证单调，这里再按 day 归并并排序，作为独立于事件顺序的兜底。
func dailyReturnsSamples(samples []eqSample, init float64) []float64 {
	if len(samples) == 0 || init <= 0 {
		return nil
	}
	last := make(map[int]float64, len(samples))
	days := make([]int, 0, len(samples))
	for _, sm := range samples {
		if _, ok := last[sm.day]; !ok {
			days = append(days, sm.day)
		}
		last[sm.day] = sm.eq
	}
	sort.Ints(days)
	var out []float64
	prev := init
	for _, d := range days {
		eq := last[d]
		if prev > 0 {
			out = append(out, eq/prev-1)
			prev = eq
		}
	}
	return out
}
