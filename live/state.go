package live

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
)

const liveStateVersion = 2

type livePersistedState struct {
	Version       int                            `json:"version"`
	Strategy      string                         `json:"strategy,omitempty"`
	StrategyState json.RawMessage                `json:"strategy_state,omitempty"`
	Symbols       map[string]livePersistedSymbol `json:"symbols"`
}

type livePersistedSymbol struct {
	Levels liveLevels         `json:"levels,omitempty"`
	Lots   []livePersistedLot `json:"lots,omitempty"`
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
// 不足部分由 reconcileBookLocked 用 恢复的 symbol-level 止损补齐。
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
	if ps.Levels.Stop > 0 || ps.Levels.Take > 0 {
		if sym.levels.Stop == 0 && sym.levels.Take == 0 {
			sym.levels = ps.Levels
		}
	}
	if !sym.book.empty() || len(ps.Lots) == 0 {
		return
	}
	remaining := map[int]int{1: sym.pos.LongQty, -1: sym.pos.ShortQty}
	for _, pl := range ps.Lots {
		if pl.Dir != 1 && pl.Dir != -1 || pl.Lots <= 0 {
			continue
		}
		remain := remaining[pl.Dir]
		if remain <= 0 {
			continue
		}
		qty := int(math.Floor(pl.Lots + 1e-9))
		if qty > remain {
			qty = remain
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
		sym.book.add(lot{
			id: id, dir: pl.Dir, lots: float64(qty), entryPx: entry,
			entryTs: pl.EntryTs, stop: stop, target: take, risk: risk,
			feeOpen: feeOpen, openedDay: pl.OpenedDay,
		})
	}
}

// saveStateLocked 原子写入当前持仓簿、保护性止损/止盈与策略状态。
// 内容未变化时跳过写盘；策略状态序列化失败时放弃本次写盘，保留旧文件。
func (e *LiveEngine) saveStateLocked() {
	path := strings.TrimSpace(e.cfg.StatePath)
	if path == "" || !e.stateDirty {
		return
	}
	if len(e.restored) > 0 && !e.seenPositions {
		return // 还没消费重启前状态，不能用尚未对账的本地变动覆盖它
	}
	st := livePersistedState{
		Version:  liveStateVersion,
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
		if ps.Levels.Stop > 0 || ps.Levels.Take > 0 || len(ps.Lots) > 0 {
			st.Symbols[key] = ps
		}
	}
	for _, code := range e.codes {
		sym := e.symbols[code]
		ps := livePersistedSymbol{Levels: sym.levels}
		for _, dir := range []int{1, -1} {
			s := sym.book.slice(dir)
			for _, l := range *s {
				if l.lots <= 1e-9 {
					continue
				}
				ps.Lots = append(ps.Lots, livePersistedLot{
					ID: l.id, Dir: l.dir, Lots: l.lots, EntryPx: l.entryPx,
					EntryTs: l.entryTs, Stop: l.stop, Target: l.target,
					Risk: l.risk, FeeOpen: l.feeOpen, OpenedDay: l.openedDay,
				})
			}
		}
		if ps.Levels.Stop > 0 || ps.Levels.Take > 0 || len(ps.Lots) > 0 {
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
