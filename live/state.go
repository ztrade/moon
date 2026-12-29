package live

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const liveStateVersion = 3

type persistedStopRisk struct {
	Day                              int
	ManualCooldown, StrategyCooldown map[string]time.Time
	Stops                            map[string]int
	Halted, SeenFills                map[string]bool
	LastEvent                        map[string]time.Time
}
type livePersistedState struct {
	StopRisk      *persistedStopRisk             `json:"stop_risk,omitempty"`
	Version       int                            `json:"version"`
	Strategy      string                         `json:"strategy,omitempty"`
	StrategyState json.RawMessage                `json:"strategy_state,omitempty"`
	Symbols       map[string]livePersistedSymbol `json:"symbols"`
}

type livePersistedSymbol struct {
	Levels    liveLevels            `json:"levels,omitempty"`
	TagLevels map[string]liveLevels `json:"tag_levels,omitempty"`
	Lots      []livePersistedLot    `json:"lots,omitempty"`
}

type livePersistedLot struct {
	ID        int64   `json:"id,omitempty"`
	Dir       int     `json:"dir"`
	Lots      float64 `json:"lots"`
	EntryPx   float64 `json:"entry_px"`
	EntryTs   int64   `json:"entry_ts"`
	Stop      float64 `json:"stop,omitempty"`
	Target    float64 `json:"target,omitempty"`
	Risk      float64 `json:"risk,omitempty"`
	FeeOpen   float64 `json:"fee_open,omitempty"`
	OpenedDay int     `json:"opened_day,omitempty"`
	// Tag uses a pointer so an explicitly persisted empty tag ("") stays
	// distinguishable from a legacy state file that had no tag field.
	Tag *string `json:"tag,omitempty"`
}

func (e *LiveEngine) legacyRestoredTag() string {
	// An empty DefaultTag or ExternalTag is itself a valid bucket. Legacy
	// files without a tag belongs to whichever configured bucket is empty.
	if e.externalOrderTag() == "" || e.defaultOrderTag() == "" {
		return ""
	}
	return e.defaultOrderTag()
}

// loadStateLocked 在启动前读取持久化的保护性止损/止盈、持仓簿与策略状态。
// 持仓数据只在第一次柜台持仓快照到达时消费：若停机期间持仓已被平掉，旧止损
// 状态会被丢弃，不会错误地套到之后的新仓位上。策略状态在 Init 之后立即恢复；
// 恢复失败时返回错误，避免带着不一致的策略状态开始交易。
func (e *LiveEngine) loadStateLocked() error {
	path := strings.TrimSpace(e.cfg.StatePath)
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			e.logLocked("warn", "读取本地保护状态失败 %s：%v", path, err)
		}
		return nil
	}
	var st livePersistedState
	if err := json.Unmarshal(b, &st); err != nil {
		e.logLocked("warn", "本地保护状态文件无效 %s：%v", path, err)
		return nil
	}
	if st.Version > liveStateVersion {
		e.logLocked("warn", "本地保护状态版本 %d 高于当前支持 %d，将按兼容方式加载", st.Version, liveStateVersion)
	}
	if err := e.restoreStrategyStateLocked(st); err != nil {
		return err
	}
	if r := st.StopRisk; r != nil && st.Strategy == e.strategyID {
		e.tradingDayNum = r.Day
		risk := newLiveStopRisk(r.Day)
		maps.Copy(risk.manualCooldown, r.ManualCooldown)
		maps.Copy(risk.strategyCooldown, r.StrategyCooldown)
		maps.Copy(risk.strategyStops, r.Stops)
		maps.Copy(risk.halted, r.Halted)
		maps.Copy(risk.seenFills, r.SeenFills)
		maps.Copy(risk.lastEvent, r.LastEvent)
		e.stopRisk = risk
	}
	if len(st.Symbols) == 0 {
		return nil
	}
	e.restored = make(map[string]livePersistedSymbol, len(st.Symbols))
	for key, ps := range st.Symbols {
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" {
			continue
		}
		e.restored[key] = ps
		for _, l := range ps.Lots {
			if l.ID > e.nextLot {
				e.nextLot = l.ID
			}
		}
	}
	if len(e.restored) > 0 {
		e.logLocked("info", "已加载本地保护状态：%s（%d 个合约）", path, len(e.restored))
	}
	return nil
}

// restoreStrategyStateLocked 只恢复与当前策略同名的状态。状态文件里没有
// 策略状态、或当前策略未实现 StatefulStrategy 时静默跳过；策略名不匹配时
// 告警并忽略，避免把别的策略的状态灌进来。
func (e *LiveEngine) restoreStrategyStateLocked(st livePersistedState) error {
	if len(st.StrategyState) == 0 {
		return nil
	}
	ss, ok := e.str.(StatefulStrategy)
	if !ok {
		e.logLocked("warn", "状态文件包含策略状态（%s），但当前策略未实现 StatefulStrategy，已忽略", st.Strategy)
		return nil
	}
	if st.Strategy != e.strategyID {
		e.logLocked("warn", "状态文件中的策略状态属于 %q，当前策略为 %q，已忽略", st.Strategy, e.strategyID)
		return nil
	}
	if err := ss.LoadState(st.StrategyState); err != nil {
		e.logLocked("error", "恢复策略状态失败：%v", err)
		return fmt.Errorf("moon: 恢复策略状态失败：%w", err)
	}
	e.logLocked("info", "已恢复策略状态：%s", e.strategyID)
	return nil
}

// consumeRestoredLocked 在首次拿到某合约的柜台持仓快照后恢复该合约的
// 保护价与持仓笔。只按柜台实际持仓手数恢复，多出的持久化笔会被截断，
// 不足部分由 reconcileBookLocked 补齐。
func (e *LiveEngine) consumeRestoredLocked(sym *liveSymbol) {
	if sym.stateRestored {
		return
	}
	sym.stateRestored = true
	ps, ok := e.restored[sym.key]
	if !ok {
		return
	}
	delete(e.restored, sym.key)
	e.stateDirty = true
	if sym.pos.TotalQty() <= 0 {
		// 停机期间持仓已平：丢弃旧保护状态，避免以后新开仓误用旧止损。
		return
	}
	// Fills can arrive before the first usable position response. Restore
	// older lots ahead of them in FIFO order, up to the unaccounted balance.
	remaining := map[int]int{
		1:  sym.pos.LongQty - int(sym.book.lots(1)),
		-1: sym.pos.ShortQty - int(sym.book.lots(-1)),
	}
	day := max(e.tradingDayNum, sym.lastDay)
	// Legacy snapshots without a trading day can still identify the surviving
	// day when their today lot has a unique matching saved entry price.
	if day == 0 {
		for _, pl := range ps.Lots {
			if (pl.Dir == 1 && sym.pos.LongToday == 1 && sym.pos.LongQty == 1 && pl.EntryPx == sym.pos.LongAvg) || (pl.Dir == -1 && sym.pos.ShortToday == 1 && sym.pos.ShortQty == 1 && pl.EntryPx == sym.pos.ShortAvg) {
				day = max(day, pl.OpenedDay)
			}
		}
	}
	type bucket struct {
		dir   int
		today bool
	}
	budgets := map[bucket]int{{1, true}: sym.pos.LongToday, {1, false}: sym.pos.LongYd, {-1, true}: sym.pos.ShortToday, {-1, false}: sym.pos.ShortYd}
	for _, dir := range []int{1, -1} {
		for _, l := range *sym.book.slice(dir) {
			budgets[bucket{dir, l.openedDay == 0 || l.openedDay == day}] -= int(l.lots)
		}
	}
	var restored book
	for _, pl := range ps.Lots {
		if pl.Dir != 1 && pl.Dir != -1 || pl.Lots <= 0 {
			continue
		}
		remain := remaining[pl.Dir]
		if remain <= 0 {
			continue
		}
		qty := int(math.Floor(pl.Lots + 1e-9))
		qty = min(qty, remain)
		classified := (pl.Dir == 1 && sym.pos.LongToday+sym.pos.LongYd == sym.pos.LongQty) || (pl.Dir == -1 && sym.pos.ShortToday+sym.pos.ShortYd == sym.pos.ShortQty)
		if classified && day > 0 && pl.OpenedDay > 0 {
			key := bucket{pl.Dir, pl.OpenedDay == day}
			qty = min(qty, max(0, budgets[key]))
			budgets[key] -= qty
		}
		if qty <= 0 {
			continue
		}
		remaining[pl.Dir] -= qty
		entry := pl.EntryPx
		if entry <= 0 {
			if pl.Dir > 0 {
				entry = sym.pos.LongAvg
			} else {
				entry = sym.pos.ShortAvg
			}
		}
		stop, take, risk := pl.Stop, pl.Target, pl.Risk
		if stop > 0 && risk <= 0 && entry > 0 {
			risk = math.Abs(entry - stop)
		}
		id := pl.ID
		if id <= 0 {
			e.nextLot++
			id = e.nextLot
		} else if id > e.nextLot {
			e.nextLot = id
		}
		feeOpen := pl.FeeOpen
		if pl.Lots > 0 {
			feeOpen = pl.FeeOpen * float64(qty) / pl.Lots
		}
		var tag string
		if pl.Tag != nil {
			tag = strings.TrimSpace(*pl.Tag)
		} else {
			tag = e.legacyRestoredTag()
		}
		restored.add(lot{
			id: id, dir: pl.Dir, lots: float64(qty), entryPx: entry,
			entryTs: pl.EntryTs, stop: stop, target: take, risk: risk,
			feeOpen: feeOpen, openedDay: pl.OpenedDay, tag: tag,
		})
	}
	sym.book.long = append(restored.long, sym.book.long...)
	sym.book.short = append(restored.short, sym.book.short...)

	restoreLevels := func(tag string, levels liveLevels) {
		if levels.Stop <= 0 && levels.Take <= 0 {
			return
		}
		if _, ok := sym.tagLevels[tag]; ok {
			return
		}
		if len(ps.Lots) > 0 {
			if restored.lotsByTag(1, tag)+restored.lotsByTag(-1, tag) <= 0 {
				return // The tag's saved positions did not survive reconciliation.
			}
		} else if tag != e.externalOrderTag() || (remaining[1] <= 0 && remaining[-1] <= 0) {
			return // Level-only state applies to positions seeded from the broker.
		}
		e.setTagLevelsLocked(sym, tag, levels)
	}
	for tag, levels := range ps.TagLevels {
		restoreLevels(tag, levels)
	}
	if len(ps.TagLevels) == 0 {
		tag := e.externalOrderTag()
		if len(ps.Lots) > 0 {
			tag = e.legacyRestoredTag()
		}
		restoreLevels(tag, ps.Levels)
	}
}

// saveStateLocked 原子写入当前持仓簿、保护性止损/止盈与策略状态。
// 内容未变化时跳过写盘；策略状态序列化失败时放弃本次写盘，保留旧文件。
func (e *LiveEngine) saveStateLocked() {
	path := strings.TrimSpace(e.cfg.StatePath)
	if path == "" || !e.stateDirty {
		return
	}
	if (len(e.restored) > 0 || e.awaitRestoreBaseline) && !e.seenPositions {
		return // 还没消费重启前状态，不能用尚未对账的本地变动覆盖它
	}
	st := livePersistedState{
		Version:  liveStateVersion,
		StopRisk: &persistedStopRisk{Day: e.stopRisk.day, ManualCooldown: e.stopRisk.manualCooldown, StrategyCooldown: e.stopRisk.strategyCooldown, Stops: e.stopRisk.strategyStops, Halted: e.stopRisk.halted, SeenFills: e.stopRisk.seenFills, LastEvent: e.stopRisk.lastEvent},
		Strategy: e.strategyID,
		Symbols:  make(map[string]livePersistedSymbol, len(e.codes)+len(e.restored)),
	}
	if ss, ok := e.str.(StatefulStrategy); ok {
		data, err := ss.SaveState()
		if err != nil {
			e.logLocked("warn", "序列化策略状态失败：%v", err)
			return
		}
		if len(data) > 0 {
			if !json.Valid(data) {
				e.logLocked("warn", "策略状态不是合法 JSON，跳过本次状态保存")
				return
			}
			st.StrategyState = json.RawMessage(data)
		}
	}
	for key, ps := range e.restored {
		if _, known := e.symbols[key]; known {
			continue
		}
		if ps.Levels.Stop > 0 || ps.Levels.Take > 0 || len(ps.TagLevels) > 0 || len(ps.Lots) > 0 {
			st.Symbols[key] = ps
		}
	}
	for _, code := range e.codes {
		sym := e.symbols[code]
		ps := livePersistedSymbol{Levels: sym.levels}
		if len(sym.tagLevels) > 0 {
			ps.TagLevels = make(map[string]liveLevels, len(sym.tagLevels))
			for tag, lv := range sym.tagLevels {
				ps.TagLevels[tag] = lv
			}
		}
		for _, dir := range []int{1, -1} {
			s := sym.book.slice(dir)
			for _, l := range *s {
				if l.lots <= 1e-9 {
					continue
				}
				tag := l.tag
				ps.Lots = append(ps.Lots, livePersistedLot{
					ID: l.id, Dir: l.dir, Lots: l.lots, EntryPx: l.entryPx,
					EntryTs: l.entryTs, Stop: l.stop, Target: l.target,
					Risk: l.risk, FeeOpen: l.feeOpen, OpenedDay: l.openedDay,
					Tag: &tag,
				})
			}
		}
		if ps.Levels.Stop > 0 || ps.Levels.Take > 0 || len(ps.TagLevels) > 0 || len(ps.Lots) > 0 {
			st.Symbols[code] = ps
		}
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		e.logLocked("warn", "序列化本地保护状态失败：%v", err)
		return
	}
	b = append(b, '\n')
	if bytes.Equal(b, e.lastState) {
		return
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			e.logLocked("warn", "创建本地保护状态目录失败：%v", err)
			return
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		e.logLocked("warn", "写入本地保护状态失败 %s：%v", tmp, err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		e.logLocked("warn", "替换本地保护状态失败 %s：%v", path, err)
		return
	}
	e.lastState = b
	e.stateDirty = false
}
