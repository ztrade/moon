package live

// liveBarAgg 是 tickAgg 的流式版本：口径与 AggregateTicks 完全一致
// （只有累计成交量增加的 tick 参与 OHLC、交易日/负增量重置、首条只作基准、
// 整周期无成交不产 bar），但每次 Push 只保留当前 bar、返回刚收盘的 bar，
// 不在内存中累积全部历史。
type liveBarAgg struct {
	period  int64
	cur     Bar
	has     bool
	lastVol float64
	lastDay string
	first   bool
}

func newLiveBarAgg(period int64) *liveBarAgg {
	if period <= 0 {
		period = 60
	}
	return &liveBarAgg{period: period, first: true}
}

// Push 消费一笔行情，返回（刚收盘的上一根 bar，当前正在形成的 bar）。
// closed 非 nil 时上一根已收盘；cur 非 nil 表示当前有形成中的 bar。
func (a *liveBarAgg) Push(t Tick) (closed *Bar, cur *Bar) {
	inc := t.Volume - a.lastVol
	if a.first {
		inc = 0 // 首条只作基准
		a.first = false
	} else if t.TradingDay != "" && a.lastDay != "" && t.TradingDay != a.lastDay {
		inc = 0 // 新交易日：累计量归零，本条只作新基准
	} else if inc < 0 {
		inc = 0 // 重置/缺口：不伪造尖峰
	}
	a.lastVol = t.Volume
	if t.TradingDay != "" {
		a.lastDay = t.TradingDay
	}
	if inc <= 0 {
		if a.has && int64(t.Ts)/a.period*a.period > a.cur.Start {
			closed := a.cur
			a.has = false
			return &closed, nil
		}
		return nil, a.current()
	}

	b := int64(t.Ts) / a.period * a.period
	if !a.has || b != a.cur.Start {
		if a.has {
			c := a.cur
			closed = &c
		}
		a.cur = Bar{
			Start:      b,
			TradingDay: parseTradingDay(t.TradingDay),
			Open:       t.Last,
			High:       t.Last,
			Low:        t.Last,
			Close:      t.Last,
			Volume:     0,
		}
		a.has = true
	}
	if t.Last > a.cur.High {
		a.cur.High = t.Last
	}
	if t.Last < a.cur.Low {
		a.cur.Low = t.Last
	}
	a.cur.Close = t.Last
	a.cur.Volume += inc
	return closed, a.current()
}

func (a *liveBarAgg) current() *Bar {
	if !a.has {
		return nil
	}
	c := a.cur
	return &c
}
