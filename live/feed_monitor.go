package live

import (
	"fmt"
	"sort"
	"time"
)

// handleFeedEvent 接收行情源运行期事件（订阅拒绝/恢复）。由事件循环调用。
func (e *LiveEngine) handleFeedEvent(ev FeedEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handleFeedEventLocked(ev)
}

func (e *LiveEngine) handleFeedEventLocked(ev FeedEvent) {
	sym := e.lookupSymbolLocked(ev.Symbol)
	if sym == nil {
		return
	}
	if ev.OK {
		if _, ok := e.feedIssues[sym.key]; ok {
			delete(e.feedIssues, sym.key)
			e.logLocked("info", "%s 行情订阅已恢复", sym.key)
			e.emitLocked(LiveEvent{Type: LiveEventFeedResolved, Key: sym.key, Symbol: sym.contract})
		}
		return
	}
	at := ev.Time
	if at.IsZero() {
		at = time.Now()
	}
	issue := e.recordFeedFailureLocked(sym, ev.Message, at)
	e.logLocked("error", "%s 行情订阅失败：%s（第 %d 次，将在 %s 后重试）",
		sym.key, issue.Message, issue.Attempts, time.Until(issue.NextRetry).Round(time.Millisecond))
	e.emitLocked(LiveEvent{
		Type: LiveEventFeedIssue, Key: sym.key, Symbol: sym.contract,
		Message: issue.Message, Level: "error",
	})
}

func (e *LiveEngine) recordFeedFailureLocked(sym *liveSymbol, msg string, at time.Time) *FeedIssue {
	if at.IsZero() {
		at = time.Now()
	}
	if msg == "" {
		msg = "行情订阅失败"
	}
	issue := e.feedIssues[sym.key]
	if issue == nil {
		issue = &FeedIssue{
			Key: sym.key, Symbol: sym.contract, Kind: "subscribe", Message: msg,
			Since: at, Attempts: 1,
		}
		e.feedIssues[sym.key] = issue
	} else {
		issue.Symbol = sym.contract
		issue.Message = msg
		issue.Attempts++
	}
	issue.NextRetry = at.Add(e.feedRetryDelayFor(issue.Attempts))
	return issue
}

func (e *LiveEngine) feedRetryDelayFor(attempts int) time.Duration {
	base := e.cfg.FeedRetryDelay
	if base <= 0 {
		base = time.Second
	}
	if attempts < 1 {
		attempts = 1
	}
	d := base
	for i := 1; i < attempts; i++ {
		if d >= 30*time.Second {
			return 30 * time.Second
		}
		d *= 2
	}
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

// retryFeedIssuesLocked 自动重试订阅失败合约，并在异常持续且该合约有持仓时
// 触发全局风控（停止策略、撤单并尝试平仓）。由 housekeeping 周期调用。
func (e *LiveEngine) retryFeedIssuesLocked(now time.Time) {
	if len(e.feedIssues) == 0 && e.feedOutage == nil {
		return
	}
	if e.feedOutage != nil && !e.feedOutage.RiskStopped && e.outageTimeoutReachedLocked(e.feedOutage, now) {
		e.feedOutage.RiskStopped = true
		msg := fmt.Sprintf("行情连接中断超过 %s，停止交易并平仓", e.cfg.FeedFailureTimeout)
		e.logLocked("error", "%s", msg)
		e.emitLocked(LiveEvent{Type: LiveEventFeedIssue, Message: msg, Level: "error"})
		e.triggerRiskLocked(msg)
	}
	if len(e.feedIssues) == 0 {
		return
	}
	keys := make([]string, 0, len(e.feedIssues))
	for key := range e.feedIssues {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	sub, hasSub := e.cfg.Feed.(FeedSubscriber)
	_, hasEvents := e.cfg.Feed.(FeedEventSource)
	for _, key := range keys {
		issue := e.feedIssues[key]
		if issue == nil {
			continue
		}
		sym := e.symbols[key]
		if sym == nil {
			delete(e.feedIssues, key)
			continue
		}
		if issue.Kind == "stale" && !InTradingSession(now.Unix(), sym.spec) {
			delete(e.feedIssues, key)
			e.logLocked("info", "%s 进入休市时段，清除行情超时状态", sym.key)
			e.emitLocked(LiveEvent{Type: LiveEventFeedResolved, Key: sym.key, Symbol: sym.contract})
			continue
		}
		if !issue.RiskStopped &&
			(e.positionQtyLocked(sym, 1) > 0 || e.positionQtyLocked(sym, -1) > 0) &&
			e.symbolIssueTimeoutReachedLocked(issue, now, sym) {
			issue.RiskStopped = true
			label := "行情订阅异常"
			if issue.Kind == "stale" {
				label = "行情长时间未更新"
			}
			msg := fmt.Sprintf("%s超过 %s：%s 无法触发本地止损，停止交易并平仓",
				label, e.cfg.FeedFailureTimeout, sym.key)
			e.logLocked("error", "%s", msg)
			e.emitLocked(LiveEvent{
				Type: LiveEventFeedIssue, Key: sym.key, Symbol: sym.contract,
				Message: msg, Level: "error",
			})
			e.triggerRiskLocked(msg)
		}
		if issue.Kind == "stale" || !hasSub || e.feedOutage != nil || now.Before(issue.NextRetry) {
			continue
		}
		err := sub.Subscribe([]string{issue.Symbol})
		if err != nil {
			issue.Message = err.Error()
			issue.Attempts++
			issue.NextRetry = now.Add(e.feedRetryDelayFor(issue.Attempts))
			e.logLocked("warn", "%s 行情订阅重试失败（第 %d 次）：%v", sym.key, issue.Attempts, err)
			if !hasEvents {
				e.emitLocked(LiveEvent{
					Type: LiveEventFeedIssue, Key: sym.key, Symbol: sym.contract,
					Message: issue.Message, Level: "warn",
				})
			}
			continue
		}
		issue.Attempts++
		issue.NextRetry = now.Add(e.feedRetryDelayFor(issue.Attempts))
		if !hasEvents {
			delete(e.feedIssues, key)
			e.logLocked("info", "%s 行情订阅重试请求已发送（无事件源，视为恢复）", sym.key)
			e.emitLocked(LiveEvent{Type: LiveEventFeedResolved, Key: sym.key, Symbol: sym.contract})
			continue
		}
		e.logLocked("info", "%s 已重新请求订阅行情（第 %d 次）", sym.key, issue.Attempts)
	}
}

// setFeedConnectionLocked 更新行情连接状态并把断线纳入行情故障状态：
// 断线期间暂停策略、禁止开仓，持续超时且有持仓时触发风控。恢复时清除故障。
func (e *LiveEngine) setFeedConnectionLocked(connected bool, detail string, now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	prev := e.connected
	e.connected = connected
	if connected {
		if !prev || e.feedOutage != nil {
			e.feedHealthySince = now
		}
		if e.feedOutage != nil {
			e.feedOutage = nil
			e.logLocked("info", "行情连接恢复：%s", e.cfg.Feed.Name())
			e.emitLocked(LiveEvent{Type: LiveEventFeedResolved, Message: "行情连接恢复"})
		}
		return
	}
	if e.feedOutage != nil {
		return
	}
	msg := "行情连接断开"
	if detail != "" {
		msg += "：" + detail
	}
	e.feedOutage = &FeedIssue{Kind: "connection", Message: msg, Since: now, Attempts: 1}
	e.logLocked("error", "%s，暂停策略并禁止开仓", msg)
	e.emitLocked(LiveEvent{Type: LiveEventFeedIssue, Message: msg, Level: "error"})
}

func (e *LiveEngine) hasAnyPositionLocked() bool {
	for _, sym := range e.symbols {
		if e.positionQtyLocked(sym, 1) > 0 || e.positionQtyLocked(sym, -1) > 0 {
			return true
		}
	}
	return false
}

// checkStaleSymbolsLocked 监视每个合约的 lastTickAt：仅在品种自己的交易时段内
// 检查（排除午休、收盘后、夜盘结束/无夜盘、周末），连接正常但行情停止更新超过
// MaxTickAge 时生成 stale 故障（进入 FeedIssues、禁止开仓；有持仓且持续超过
// FeedFailureTimeout 时触发风控）。新 tick 到达或进入休市时段自动清除该故障。
func (e *LiveEngine) checkStaleSymbolsLocked(now time.Time) {
	if !e.ready || e.feedOutage != nil || (e.hasStatus && !e.connected) {
		return
	}
	maxAge := e.cfg.MaxTickAge
	if maxAge <= 0 {
		maxAge = 5 * time.Second
	}
	healthy := e.feedHealthySince
	nowTs := now.Unix()
	for _, sym := range e.symbols {
		// Symbols in the catalog that have never produced a tick and hold no
		// position are not active subscriptions (the UI/catalog can carry
		// hundreds of contracts). Do not spam stale-feed errors for them.
		if !sym.hasTick && sym.lastTickAt.IsZero() && sym.pos.TotalQty() == 0 && sym.book.empty() {
			continue
		}
		startTs, inSession := TradingSessionStart(nowTs, sym.spec)
		if issue := e.feedIssues[sym.key]; issue != nil {
			if issue.Kind == "stale" {
				if !inSession {
					delete(e.feedIssues, sym.key)
					e.logLocked("info", "%s 进入休市时段，清除行情超时状态", sym.key)
					e.emitLocked(LiveEvent{Type: LiveEventFeedResolved, Key: sym.key, Symbol: sym.contract})
				}
			}
			continue
		}
		if !inSession {
			continue
		}
		base := time.Unix(startTs, 0)
		if sym.lastTickAt.After(base) {
			base = sym.lastTickAt
		}
		if healthy.After(base) {
			base = healthy
		}
		if sym.addedAt.After(base) {
			base = sym.addedAt
		}
		if now.Sub(base) <= maxAge {
			continue
		}
		since := base.Add(maxAge)
		issue := &FeedIssue{
			Key: sym.key, Symbol: sym.contract, Kind: "stale",
			Message: fmt.Sprintf("%s 超过 %s 未更新行情", sym.key, maxAge),
			Since:   since, Attempts: 1,
		}
		e.feedIssues[sym.key] = issue
		hasPos := e.positionQtyLocked(sym, 1) > 0 || e.positionQtyLocked(sym, -1) > 0
		suffix := ""
		if hasPos {
			suffix = "（有持仓将启动行情中断风控）"
		}
		e.logLocked("error", "%s 超过 %s 未收到新行情，禁止开仓%s", sym.key, maxAge, suffix)
		e.emitLocked(LiveEvent{
			Type: LiveEventFeedIssue, Key: sym.key, Symbol: sym.contract,
			Message: issue.Message, Level: "error",
		})
	}
}

// effectiveIssueSince 把故障计时裁剪到当前交易时段起点：休市时段不累计超时，
// 重新开盘后获得完整 FeedFailureTimeout 的恢复宽限。
func effectiveIssueSince(issue *FeedIssue, now time.Time, spec Spec) (time.Time, bool) {
	startTs, inSession := TradingSessionStart(now.Unix(), spec)
	if !inSession {
		return time.Time{}, false
	}
	sessionStart := time.Unix(startTs, 0)
	since := issue.Since
	if sessionStart.After(since) {
		since = sessionStart
	}
	return since, true
}

func (e *LiveEngine) outageTimeoutReachedLocked(issue *FeedIssue, now time.Time) bool {
	if issue == nil || e.cfg.FeedFailureTimeout <= 0 {
		return false
	}
	for _, sym := range e.symbols {
		if e.positionQtyLocked(sym, 1) == 0 && e.positionQtyLocked(sym, -1) == 0 {
			continue
		}
		since, ok := effectiveIssueSince(issue, now, sym.spec)
		if !ok || now.Sub(since) < e.cfg.FeedFailureTimeout {
			continue
		}
		return true
	}
	return false
}

func (e *LiveEngine) symbolIssueTimeoutReachedLocked(issue *FeedIssue, now time.Time, sym *liveSymbol) bool {
	if issue == nil || e.cfg.FeedFailureTimeout <= 0 {
		return false
	}
	since, ok := effectiveIssueSince(issue, now, sym.spec)
	if !ok {
		return false
	}
	return now.Sub(since) >= e.cfg.FeedFailureTimeout
}
