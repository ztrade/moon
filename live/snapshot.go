package live

import (
	"sort"
	"time"
)

const liveSnapshotRecords = 1000
const liveSnapshotBars = 1000

func (e *LiveEngine) effectiveAccountLocked() Account {
	if e.hasAccount {
		a := e.account
		if a.InitialBalance <= 0 {
			a.InitialBalance = e.cfg.InitEquity
		}
		if a.DayStartEquity <= 0 {
			a.DayStartEquity = a.InitialBalance
		}
		return a
	}
	a := Account{
		InitialBalance: e.cfg.InitEquity,
		Balance:        e.cash,
		DayStartEquity: e.cfg.InitEquity,
	}
	for _, sym := range e.symbols {
		if !sym.hasTick || sym.latest.Last <= 0 {
			continue
		}
		a.Unrealized += sym.book.unrealized(sym.latest.Last)
	}
	a.Equity = e.cash + a.Unrealized
	a.Balance = a.Equity
	a.DayPnL = a.Equity - a.DayStartEquity
	a.Margin = e.usedMarginLocked(nil, 0)
	a.Available = a.Equity - a.Margin
	if a.Available < 0 {
		a.Available = 0
	}
	return a
}

// Snapshot 返回供盯盘界面/监控轮询的一致状态副本。交易与风控都在引擎内
// 完成，外部只读快照或消费 Events()，无需接触内部状态。
func (e *LiveEngine) Snapshot() LiveSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	snap := LiveSnapshot{
		Time:        time.Now(),
		Strategy:    e.str.Name(),
		FeedName:    e.cfg.Feed.Name(),
		BrokerName:  e.brokerNameLocked(),
		Connected:   e.connected,
		TradingDay:  e.tradingDayNum,
		TickCount:   e.tickCount,
		ReadOnly:    e.cfg.ReadOnly,
		Bars:        make(map[string][]Bar, len(e.codes)),
		CurrentBars: make(map[string]Bar),
		Account:     e.effectiveAccountLocked(),
	}
	for _, code := range e.codes {
		sym := e.symbols[code]
		snap.Quotes = append(snap.Quotes, LiveQuote{
			Key: sym.key, Symbol: sym.contract, Exchange: sym.exchange,
			Tick: sym.latest, HasTick: sym.hasTick,
		})
		snap.Bars[code] = copyTailBars(sym.bars, liveSnapshotBars)
		if cur := sym.agg.current(); cur != nil {
			snap.CurrentBars[code] = *cur
		}
		p := sym.pos
		p.Symbol = sym.contract
		if p.Multiplier <= 0 {
			p.Multiplier = sym.spec.Mult
		}
		lv := e.displayLevelsLocked(sym)
		p.StopPrice = lv.Stop
		p.TakePrice = lv.Take
		if p.UnconfirmedLong+p.UnconfirmedShort > 0 || p.TotalQty() > 0 || p.LongFrozen > 0 || p.ShortFrozen > 0 {
			snap.Positions = append(snap.Positions, p)
		}
		snap.PositionTags = append(snap.PositionTags, e.tagPositionSnapshotLocked(sym)...)
		if pos := sym.book.pos(); !pos.IsZero() {

			snap.NetPositions = append(snap.NetPositions, LiveNetPosition{
				Key: code, Symbol: sym.contract, Dir: pos.Dir, Lots: pos.Lots,
			})
		}
	}
	snap.Orders = copyTailOrders(e.orders, liveSnapshotRecords)
	snap.Fills = copyTailFills(e.fills, liveSnapshotRecords)
	snap.Trades = copyTailTrades(e.trades, liveSnapshotRecords)
	snap.Signals = copyTailSignals(e.signals, 200)
	snap.Logs = copyTailLogs(e.logs, 200)
	if e.feedOutage != nil {
		out := *e.feedOutage
		snap.FeedOutage = &out
	}
	if len(e.feedIssues) > 0 {
		keys := make([]string, 0, len(e.feedIssues))
		for key := range e.feedIssues {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if issue := e.feedIssues[key]; issue != nil {
				snap.FeedIssues = append(snap.FeedIssues, *issue)
			}
		}
	}

	risk := LiveRiskState{
		Triggered:         e.riskTriggered,
		TriggerTime:       e.riskTriggerTime,
		Reason:            e.riskReason,
		ReduceOnly:        e.reduceOnly,
		DayPnL:            snap.Account.DayPnL,
		StrategyEnabled:   e.strategyEnabled,
		ManualCooldowns:   cloneTimeMap(e.stopRisk.manualCooldown),
		StrategyCooldowns: cloneTimeMap(e.stopRisk.strategyCooldown),
		StrategyStops:     cloneIntMapLive(e.stopRisk.strategyStops),
		Halted:            cloneBoolMap(e.stopRisk.halted),
	}
	if e.cfg.Risk.MaxDailyLossPct > 0 && snap.Account.DayStartEquity > 0 {
		risk.MaxDailyLoss = snap.Account.DayStartEquity * e.cfg.Risk.MaxDailyLossPct
	}
	snap.Risk = risk
	return snap
}

// History 返回某合约最近 n 根已收盘 bar 的副本（供外部看图/分析）。
func (e *LiveEngine) History(key string, n int) []Bar {
	e.mu.Lock()
	defer e.mu.Unlock()
	sym := e.lookupSymbolLocked(key)
	if sym == nil {
		return nil
	}
	return copyTailBars(sym.bars, n)
}

func copyTailOrders(in []Order, n int) []Order {
	if len(in) > n {
		in = in[len(in)-n:]
	}
	out := make([]Order, len(in))
	copy(out, in)
	return out
}

func copyTailFills(in []Fill, n int) []Fill {
	if len(in) > n {
		in = in[len(in)-n:]
	}
	out := make([]Fill, len(in))
	copy(out, in)
	return out
}

func copyTailTrades(in []Trade, n int) []Trade {
	if len(in) > n {
		in = in[len(in)-n:]
	}
	out := make([]Trade, len(in))
	copy(out, in)
	return out
}

func copyTailSignals(in []LiveSignal, n int) []LiveSignal {
	if len(in) > n {
		in = in[len(in)-n:]
	}
	out := make([]LiveSignal, len(in))
	copy(out, in)
	return out
}

func copyTailLogs(in []LogEntry, n int) []LogEntry {
	if len(in) > n {
		in = in[len(in)-n:]
	}
	out := make([]LogEntry, len(in))
	copy(out, in)
	return out
}

func cloneTimeMap(src map[string]time.Time) map[string]time.Time {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]time.Time, len(src))
	for k, v := range src {
		if !v.IsZero() {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneIntMapLive(src map[string]int) map[string]int {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]int, len(src))
	for k, v := range src {
		if v > 0 {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneBoolMap(src map[string]bool) map[string]bool {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]bool, len(src))
	for k, v := range src {
		if v {
			out[k] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
