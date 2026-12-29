package backtest

import (
	"fmt"
	"math"
	"strings"
)

func (s *pSym) specFor(contract string) Spec {
	if s.baseSpec.Code == "" {
		return s.spec
	}
	if contract == "" {
		contract = s.defaultContract
	}
	return s.baseSpec.Effective(contract)
}

type portfolioRollPlan struct {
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

func (pe *portfolioEngine) closeForRoll(s *pSym, k int, t Tick) *portfolioRollPlan {
	if s.roll == nil || s.rollMode == RollNone {
		return nil
	}
	newContract := t.Contract
	if newContract == "" {
		if c, err := s.roll.ContractAt(int64(t.Ts)); err == nil {
			newContract = c
		}
	}
	if newContract == "" {
		return nil
	}
	if s.contract == "" {
		s.contract = newContract
		s.spec = s.specFor(newContract)
		pe.history = nil
		s.adjust = s.adjust.clone()
		s.adjust.ensure(newContract)
		return nil
	}
	if strings.EqualFold(newContract, s.contract) {
		return nil
	}

	old := s.contract
	meta := Roll{Old: old, New: newContract, SwitchTs: int64(t.Ts)}
	if r, ok := s.roll.RollAt(int64(t.Ts)); ok && strings.EqualFold(r.New, newContract) {
		meta = r
	}
	oldTick := s.lastTick
	if oldTick.Last <= 0 {
		oldTick = Tick{Last: s.curPx, Ts: float64(s.lastTickTs)}
		if oldTick.Last <= 0 {
			oldTick.Last = t.Last
		}
		pe.warns = append(pe.warns, fmt.Sprintf(
			"%s roll %s->%s: 缺少旧合约最后盘口，旧仓按最近价 %.4f 平仓", s.code, old, newContract, oldTick.Last))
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
	if n := len(s.pend); n > 0 {
		pe.warns = append(pe.warns, fmt.Sprintf(
			"%s roll %s->%s: 撤销旧合约 %d 张未成交委托", s.code, old, newContract, n))
		s.pend = nil
	}
	var transfer []lot
	if s.rollMode == RollTransfer {
		for _, dir := range []int{1, -1} {
			sl := s.book.slice(dir)
			transfer = append(transfer, *sl...)
		}
	}
	oldLots := s.book.lots(1) + s.book.lots(-1)
	feesBefore := pe.fees
	tradesBefore := len(pe.trades)
	oldPx := oldTick.Last

	// 换月前先记住当前交易日（新 tick 所属日），平旧仓时切回旧 tick 所属日，
	// 保证平昨/平今费率按旧合约自己的交易日判断。
	newDay := s.day
	if oldLots >= 1 {
		pe.curTs = int64(oldTick.Ts)
		if oldTick.Ts <= 0 && meta.SwitchTs > 0 {
			pe.curTs = meta.SwitchTs - 1
		}
		if d := parseTradingDay(oldTick.TradingDay); d != 0 {
			s.day = d
		} else if s.day == 0 {
			s.day = TradingDay(int64(oldTick.Ts))
		}
		s.tickUse = bookUse{}
		pe.closeAll(s, oldTick, ExitRoll)
		if len(pe.trades) > tradesBefore {
			var sum float64
			for _, tr := range pe.trades[tradesBefore:] {
				sum += tr.ExitPx * tr.Lots
			}
			if sum > 0 {
				oldPx = sum / oldLots
			}
		}
	}
	s.day = newDay
	pe.history = nil
	s.adjust = s.adjust.clone()
	s.adjust.onRoll(old, newContract, oldTick.Last, t.Last)
	s.contract = newContract
	s.spec = s.specFor(newContract)
	return &portfolioRollPlan{
		old: old, newContract: newContract, oldTick: oldTick, oldPx: oldPx,
		oldLots: oldLots, feesBefore: feesBefore, tradesBefore: tradesBefore,
		transfer: transfer, meta: meta, mode: s.rollMode,
	}
}

func (pe *portfolioEngine) reopenRollLots(s *pSym, k int, t Tick, p *portfolioRollPlan) {
	newLots := 0.0
	newNotional := 0.0
	if p.mode == RollTransfer && len(p.transfer) > 0 {
		refDelta := t.Last - p.oldTick.Last
		for _, oldLot := range p.transfer {
			dir := oldLot.dir
			lots := oldLot.lots
			var px float64
			if dir > 0 {
				px = eatBookUse(t.Asks[:], lots, t.Last, &s.tickUse.ask)
			} else {
				px = eatBookUse(t.Bids[:], lots, t.Last, &s.tickUse.bid)
			}
			stop, target := oldLot.stop, oldLot.target
			if stop > 0 {
				stop += refDelta
			}
			if target > 0 {
				target += refDelta
			}
			if stop > 0 && ((dir > 0 && stop >= px) || (dir < 0 && stop <= px)) {
				pe.warns = append(pe.warns, fmt.Sprintf(
					"%s roll %s->%s: 移仓后止损 %.4f 在成交价 %.4f 反向，放弃重开", s.code, p.old, p.newContract, stop, px))
				continue
			}
			if target > 0 && ((dir > 0 && target <= px) || (dir < 0 && target >= px)) {
				pe.warns = append(pe.warns, fmt.Sprintf(
					"%s roll %s->%s: 移仓后止盈 %.4f 在成交价 %.4f 反向，放弃重开", s.code, p.old, p.newContract, target, px))
				continue
			}
			fee := pe.fee(s.spec, px, lots, true, false)
			pe.cash -= fee
			pe.fees += fee
			pe.nextLotID++
			risk := 0.0
			if stop > 0 {
				risk = math.Abs(px - stop)
			}
			s.book.add(lot{
				id: pe.nextLotID, dir: dir, lots: lots, entryPx: px, entryTs: pe.nowTs(s),
				born: s.tickSeq, stop: stop, target: target, risk: risk, feeOpen: fee,
				openedDay: pe.dayNow(s), contract: s.contract,
			})
			newLots += lots
			newNotional += px * lots
		}
		s.refreshPos()
		pe.history = nil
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
	pe.rolls = append(pe.rolls, RollRecord{
		Symbol: s.code, Old: p.old, New: p.newContract, Ts: int64(t.Ts),
		TradingDay: tradingDay, OldPx: p.oldPx, NewPx: newPx, Lots: p.oldLots,
		Fees: pe.fees - p.feesBefore, Action: string(p.mode), Reason: p.meta.Reason,
	})
}
