package backtest

import "sort"

// tickRangeView 返回 ts 中 [from, to) 的子切片，不复制元素。
// 仅用于只读撮合路径；日缓存里的 tick 切片在生成后不再修改。
func tickRangeView(ts []Tick, from, to int64) []Tick {
	lo := sort.Search(len(ts), func(i int) bool { return int64(ts[i].Ts) >= from })
	if lo >= len(ts) || int64(ts[lo].Ts) >= to {
		return nil
	}
	hi := lo + sort.Search(len(ts)-lo, func(i int) bool { return int64(ts[lo+i].Ts) >= to })
	return ts[lo:hi:hi]
}

// TicksView 与 Ticks 语义相同，但只读场景下返回日缓存切片的视图，避免每次
// 请求都复制一遍 tick。供多策略共享同一 TDFeed 的批量回测使用。
func (f *TDFeed) TicksView(from, to int64) ([]Tick, error) {
	if to <= from {
		return nil, nil
	}
	if f.schedule == nil {
		day0 := from - from%86400
		if to <= day0+86400 {
			ts, err := f.loadDay("", day0)
			if err != nil {
				return nil, err
			}
			return tickRangeView(ts, from, to), nil
		}
		var out []Tick
		for day := day0; day < to; day += 86400 {
			ts, err := f.loadDay("", day)
			if err != nil {
				return nil, err
			}
			out = append(out, tickRangeView(ts, from, to)...)
		}
		return out, nil
	}
	segs, err := f.schedule.Segments(from, to)
	if err != nil {
		return nil, err
	}
	if len(segs) == 1 {
		seg := segs[0]
		if seg.To <= seg.From {
			return nil, nil
		}
		day0 := seg.From - seg.From%86400
		if seg.To <= day0+86400 {
			ts, err := f.loadDay(seg.Contract, day0)
			if err != nil {
				return nil, err
			}
			return tickRangeView(ts, seg.From, seg.To), nil
		}
	}
	var out []Tick
	for _, seg := range segs {
		if seg.To <= seg.From {
			continue
		}
		for day := seg.From - seg.From%86400; day < seg.To; day += 86400 {
			ts, err := f.loadDay(seg.Contract, day)
			if err != nil {
				return nil, err
			}
			a, b := seg.From, seg.To
			if day > a {
				a = day
			}
			if day+86400 < b {
				b = day + 86400
			}
			out = append(out, tickRangeView(ts, a, b)...)
		}
	}
	return out, nil
}
