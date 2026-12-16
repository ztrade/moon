package live

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
)

const liveStateVersion = 1

type livePersistedState struct {
	Version int                            `json:"version"`
	Symbols map[string]livePersistedSymbol `json:"symbols"`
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

// loadStateLocked 在启动前读取持久化的保护性止损/止盈与持仓簿。数据只在
// 第一次柜台持仓快照到达时消费：若停机期间持仓已被平掉，旧止损状态会被丢弃，
// 不会错误地套到之后的新仓位上。
func (e *LiveEngine) loadStateLocked() {
	path := strings.TrimSpace(e.cfg.StatePath)
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			e.logLocked("warn", "读取本地保护状态失败 %s：%v", path, err)
		}
		return
	}
	var st livePersistedState
	if err := json.Unmarshal(b, &st); err != nil {
		e.logLocked("warn", "本地保护状态文件无效 %s：%v", path, err)
		return
	}
	if len(st.Symbols) == 0 {
		return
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

// saveStateLocked 原子写入当前持仓簿与保护性止损/止盈。内容未变化时跳过写盘。
func (e *LiveEngine) saveStateLocked() {
	path := strings.TrimSpace(e.cfg.StatePath)
	if path == "" || !e.stateDirty {
		return
	}
	if len(e.restored) > 0 && !e.seenPositions {
		return // 还没消费重启前状态，不能用尚未对账的本地变动覆盖它
	}
	st := livePersistedState{
		Version: liveStateVersion,
		Symbols: make(map[string]livePersistedSymbol, len(e.codes)+len(e.restored)),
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
