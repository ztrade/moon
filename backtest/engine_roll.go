package backtest

import (
	"fmt"
	"math"
	"strings"
)

// specFor 返回某个真实合约生效的规格。没有换月时 contract 为空，
// 保持旧口径（cfg.Contract 或品种默认档）。
func (e *engine) specFor(contract string) Spec {
	if e.baseSpec.Code == "" {
		return e.spec
	}
	if contract == "" {
		contract = e.cfg.Contract
	}
	return e.baseSpec.Effective(contract)
}

// rollPlan 一次待完成的换月动作：旧仓已在 closeForRoll 里平掉，
// transfer 模式下还需要在新 tick 上等量重开。
type rollPlan struct {
	old          string
	newContract  string
	oldTick      Tick
	oldPx        float64
	oldLots      float64
	feesBefore   float64
	tradesBefore int
	transfer     []lot
	meta         Roll
	mode         RollMode
}

// closeForRoll 在遇到新合约第一笔行情时触发换月：
//   - 撤销旧合约全部未成交委托；
//   - 按旧合约最后一笔行情（而不是新合约行情）平掉旧仓，记 ExitRoll；
//   - transfer 模式保存旧仓，由 reopenRollLots 在新 tick 上等量开回。
func (e *engine) closeForRoll(k int, t *Tick) *rollPlan {
	if e.cfg.RollSchedule == nil || e.cfg.RollMode == RollNone {
		return nil
	}
	newContract := t.Contract
	if newContract == "" {
		if c, err := e.cfg.RollSchedule.ContractAt(int64(t.Ts)); err == nil {
			newContract = c
		}
	}
	if newContract == "" {
		return nil
	}
	if e.contract == "" {
		e.contract = newContract
		e.spec = e.specFor(newContract)
		e.adjust = e.adjust.clone()
		e.adjust.ensure(newContract)
		return nil
	}
	if newContract == e.contract || strings.EqualFold(newContract, e.contract) {
		return nil
	}

	old := e.contract
	meta := Roll{Old: old, New: newContract, SwitchTs: int64(t.Ts)}
	if r, ok := e.cfg.RollSchedule.RollAt(int64(t.Ts)); ok && strings.EqualFold(r.New, newContract) {
		meta = r
	}
	var oldTick Tick
	if e.lastTick != nil {
		oldTick = *e.lastTick
	}
	if oldTick.Last <= 0 {
		// 旧合约最后一笔行情缺失（数据缺口）：只退化到最近一次估值价，
		// 并留下警告，绝不能用新合约价格去平旧仓。
		oldTick = Tick{Last: e.curPx, Ts: float64(e.lastTickTs)}
		if oldTick.Last <= 0 {
			oldTick.Last = t.Last
		}
		e.warns = append(e.warns, fmt.Sprintf(
			"roll %s->%s: 缺少旧合约最后盘口，旧仓按最近价 %.4f 平仓", old, newContract, oldTick.Last))
	}
	if oldTick.Contract == "" {
		oldTick.Contract = old
	}
	if oldTick.Ts <= 0 {
		if meta.SwitchTs > 0 {
			oldTick.Ts = float64(meta.SwitchTs - 1)
		} else {
			oldTick.Ts = t.Ts - 1
		}
	}

	if n := len(e.pend); n > 0 {
		e.warns = append(e.warns, fmt.Sprintf(
			"roll %s->%s: 撤销旧合约 %d 张未成交委托", old, newContract, n))
		e.pend = nil
	}

	var transfer []lot
	if e.cfg.RollMode == RollTransfer {
		for _, dir := range []int{1, -1} {
			sl := e.book.slice(dir)
			transfer = append(transfer, *sl...)
		}
	}
	oldLots := e.book.lots(1) + e.book.lots(-1)
	feesBefore := e.fees
	tradesBefore := len(e.trades)
	oldPx := oldTick.Last

	if oldLots >= 1 {
		e.cur = k
		if oldTick.Ts > 0 {
			e.curTs = int64(oldTick.Ts)
		} else if meta.SwitchTs > 0 {
			e.curTs = meta.SwitchTs - 1
		}
		if d := parseTradingDay(oldTick.TradingDay); d != 0 {
			e.curDay = d
		} else if e.curDay == 0 {
			e.curDay = TradingDay(int64(oldTick.Ts))
		}
		e.tickUse = bookUse{}
		e.closeAll(k, oldTick, ExitRoll)
		// 用实际成交均价记录换月参考价（更便于核对换月成本）。
		if len(e.trades) > tradesBefore {
			var sum float64
			for _, tr := range e.trades[tradesBefore:] {
				sum += tr.ExitPx * tr.Lots
			}
			if sum > 0 {
				oldPx = sum / oldLots
			}
		}
	}

	e.adjust = e.adjust.clone()
	e.adjust.onRoll(old, newContract, oldTick.Last, t.Last)
	e.contract = newContract
	e.spec = e.specFor(newContract)
	return &rollPlan{
		old: old, newContract: newContract, oldTick: oldTick, oldPx: oldPx,
		oldLots: oldLots, feesBefore: feesBefore, tradesBefore: tradesBefore,
		transfer: transfer, meta: meta, mode: e.cfg.RollMode,
	}
}

// reopenRollLots 在 transfer 模式下把旧仓在新合约上等量开回，并记录换月。
// 换月价差通过真实成交进入权益：旧仓按旧合约平仓、新仓按新合约开仓，
// 不是把主连价格跳空凭空当成盈亏。
func (e *engine) reopenRollLots(k int, t *Tick, p *rollPlan) {
	newLots := 0.0
	newNotional := 0.0
	if p.mode == RollTransfer && len(p.transfer) > 0 {
		refDelta := t.Last - p.oldTick.Last
		for _, oldLot := range p.transfer {
			dir := oldLot.dir
			lots := oldLot.lots
			var px float64
			if dir > 0 {
				px = eatBookUse(t.Asks[:], lots, t.Last, &e.tickUse.ask)
			} else {
				px = eatBookUse(t.Bids[:], lots, t.Last, &e.tickUse.bid)
			}
			stop, target := oldLot.stop, oldLot.target
			if stop > 0 {
				stop += refDelta
			}
			if target > 0 {
				target += refDelta
			}
			// 新合约开盘可能大幅偏离参考价；平移后的止损/止盈方向若不再成立，
			// 宁可平仓不重开，也不能背一个反向的保护单。
			if stop > 0 && ((dir > 0 && stop >= px) || (dir < 0 && stop <= px)) {
				e.warns = append(e.warns, fmt.Sprintf(
					"roll %s->%s: 移仓后止损 %.4f 在成交价 %.4f 反向，放弃重开", p.old, p.newContract, stop, px))
				continue
			}
			if target > 0 && ((dir > 0 && target <= px) || (dir < 0 && target >= px)) {
				e.warns = append(e.warns, fmt.Sprintf(
					"roll %s->%s: 移仓后止盈 %.4f 在成交价 %.4f 反向，放弃重开", p.old, p.newContract, target, px))
				continue
			}
			fee := e.fee(px, lots, true, false)
			e.cash -= fee
			e.fees += fee
			e.nextLotID++
			risk := 0.0
			if stop > 0 {
				risk = math.Abs(px - stop)
			}
			e.book.add(lot{
				id: e.nextLotID, dir: dir, lots: lots, entryPx: px, entryTs: e.nowTs(k),
				born: e.tickSeq, stop: stop, target: target, risk: risk, feeOpen: fee,
				openedDay: e.dayOf(k), contract: e.contract,
			})
			newLots += lots
			newNotional += px * lots
		}
		e.refreshPos()
	}
	newPx := t.Last
	if newLots > 0 {
		newPx = newNotional / newLots
	}
	tradingDay := p.meta.TradingDay
	if tradingDay == 0 {
		tradingDay = parseTradingDay(t.TradingDay)
	}
	if tradingDay == 0 {
		tradingDay = TradingDay(int64(t.Ts))
	}
	e.rolls = append(e.rolls, RollRecord{
		Symbol: e.cfg.Spec.Code, Old: p.old, New: p.newContract, Ts: int64(t.Ts),
		TradingDay: tradingDay, OldPx: p.oldPx, NewPx: newPx, Lots: p.oldLots,
		Fees: e.fees - p.feesBefore, Action: string(p.mode), Reason: p.meta.Reason,
	})
}
