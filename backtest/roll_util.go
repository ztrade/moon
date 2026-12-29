package backtest

import (
	"fmt"
	"maps"
	"time"
)

// rollAdjust 维护“历史合约价 → 当前合约价”的复权参数。
//
// 只作用于 Context.History/HistoryOf 返回的副本；引擎内部撮合、止损、权益
// 与手续费一律用真实合约原始价。复权锚点是当前正在交易的合约（最新 bar
// 与真实盘口同价），因此策略算出的价位可以直接用于当前合约下单。
type rollAdjust struct {
	mode    AdjustMode
	offset  map[string]float64 // 价差复权累加值
	factor  map[string]float64 // 比例复权累乘值
	current string
}

func (a *rollAdjust) clone() *rollAdjust {
	b := *a
	b.offset = maps.Clone(a.offset)
	b.factor = maps.Clone(a.factor)
	return &b
}

func newRollAdjust(mode AdjustMode, current string) *rollAdjust {
	a := &rollAdjust{mode: mode, offset: map[string]float64{}, factor: map[string]float64{}}
	a.ensure(current)
	return a
}

func (a *rollAdjust) ensure(contract string) {
	if a == nil || contract == "" {
		return
	}
	if _, ok := a.offset[contract]; !ok {
		a.offset[contract] = 0
	}
	if _, ok := a.factor[contract]; !ok {
		a.factor[contract] = 1
	}
}

// onRoll 记录一次 old→new 换月。oldPx/newPx 是换月边界两侧的参考价
// （旧合约最后价、新合约第一笔价，用于复权，不用于成交）。
func (a *rollAdjust) onRoll(oldContract, newContract string, oldPx, newPx float64) {
	if a == nil {
		return
	}
	a.ensure(oldContract)
	a.ensure(newContract)
	a.current = newContract
	if oldPx <= 0 || newPx <= 0 {
		return
	}
	switch a.mode {
	case AdjustDiff:
		delta := newPx - oldPx
		for c := range a.offset {
			a.offset[c] += delta
		}
		a.offset[newContract] = 0
	case AdjustRatio:
		f := newPx / oldPx
		for c := range a.factor {
			a.factor[c] *= f
		}
		a.factor[newContract] = 1
	}
}

func (a *rollAdjust) apply(b *Bar, schedule *RollSchedule) {
	if a == nil || a.mode == "" || a.mode == AdjustNone {
		return
	}
	contract := b.Contract
	if contract == "" && schedule != nil {
		if c, err := schedule.ContractAt(b.Start); err == nil {
			contract = c
		}
	}
	if contract == "" {
		return
	}
	switch a.mode {
	case AdjustDiff:
		d := a.offset[contract]
		b.Open += d
		b.High += d
		b.Low += d
		b.Close += d
	case AdjustRatio:
		f := a.factor[contract]
		if f == 0 || f == 1 {
			return
		}
		b.Open *= f
		b.High *= f
		b.Low *= f
		b.Close *= f
	}
}

// checkRollCoverage 检查换月表是否覆盖回测区间；未配置 coverage 时直接通过。
func checkRollCoverage(s *RollSchedule, from, to int64, bars []Bar, span int64) error {
	if s == nil {
		return nil
	}
	if span <= 0 {
		span = 60
	}
	if from <= 0 && len(bars) > 0 {
		from = bars[0].Start
	}
	if to <= 0 && len(bars) > 0 {
		to = bars[len(bars)-1].Start + span
	}
	if from <= 0 || to <= 0 {
		return nil
	}
	ok, err := s.Covers(from, to)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("moon: 换月表覆盖 [%s, %s) 不足（表覆盖 [%s, %s)），请更新换月表",
			rollTsDate(from), rollTsDate(to), s.Coverage.From, s.Coverage.To)
	}
	return nil
}

func rollTsDate(ts int64) string {
	return time.Unix(ts, 0).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
}
