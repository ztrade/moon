package backtest

import (
	"math"

	"github.com/ztrade/moon/core"
)

type bookUse struct {
	ask [5]float64
	bid [5]float64
}

func eatBookUse(levels []Level, lots float64, fallback float64, used *[5]float64) float64 {
	remain := lots
	sum := 0.0
	lastPx := 0.0
	for i, lv := range levels {
		if lv.Px <= 0 || lv.Vol <= 0 {
			continue
		}
		lastPx = lv.Px
		avail := lv.Vol
		if used != nil && i < len(used) {
			avail -= used[i]
			if avail <= 0 {
				continue
			}
		}
		take := math.Min(remain, avail)
		if used != nil && i < len(used) {
			used[i] += take
		}
		sum += take * lv.Px
		remain -= take
		if remain <= 1e-9 {
			return sum / lots
		}
	}
	if lastPx <= 0 {
		return fallback
	}
	sum += remain * lastPx
	return sum / lots
}

func eatLimitBook(o *order, t Tick, lots float64, use *bookUse) (px, filled float64, ok bool) {
	levels := t.Asks[:]
	used := &use.ask
	if o.dir == Short {
		levels = t.Bids[:]
		used = &use.bid
	}
	remain := lots
	sum := 0.0
	for i, lv := range levels {
		if lv.Px <= 0 || lv.Vol <= 0 {
			continue
		}
		if o.dir == Long && lv.Px > o.limit {
			break
		}
		if o.dir == Short && lv.Px < o.limit {
			break
		}
		avail := lv.Vol - used[i]
		if avail <= 0 {
			continue
		}
		take := math.Min(remain, avail)
		used[i] += take
		sum += take * lv.Px
		remain -= take
		if remain <= 1e-9 {
			break
		}
	}
	filled = lots - remain
	if filled < 1e-9 {
		return 0, 0, false
	}
	return sum / filled, filled, true
}

func validOHLC(b Bar) bool {
	return core.ValidOHLC(b)
}
