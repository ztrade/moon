package live

// lot 一笔独立持仓：自己的入场价、止损、止盈、风险额。
//
// 为什么不是「一个品种一个仓位」：那是**风控规则**，该由策略决定
// （不下第二张单，或者自己判断 Position().Lots）。引擎硬编码
// 「已有持仓就拒绝开仓」，等于把策略的决策搬进了撮合层——
// 同一个引擎就没法跑「分批建仓」「金字塔加仓」这类再正常不过的策略。
type lot struct {
	dir       int     // 1 多 / -1 空
	lots      float64 // 手数
	entryPx   float64 // 成交均价
	entryTs   int64   // 入场时刻
	id        int64   // 持仓笔 ID：回合统计按它归组，避免同秒同向的独立开仓被合并
	born      int64   // 建仓时的行情序号：本笔行情内不判出场（避免「刚成交就止损」）
	stop      float64 // 止损位
	target    float64 // 止盈位（0 = 不设）
	risk      float64 // 每手风险 = |entryPx - stop|
	feeOpen   float64 // 开仓手续费（部分平仓时按比例分摊）
	openedDay int     // 开仓交易日（判平今/平昨）
	orderID   string  // 实盘：产生该笔仓位的开仓委托 ID（部分成交合并用）
	tag       string  // 归属标签（不透明，调用方定义）
}

// book 持仓簿：多笔持仓按开仓顺序存放，平仓走 FIFO。
//
// 多空分开存而不是合成净头寸——同一品种同时持多空（锁仓）在真实
// 交易里是存在的，引擎不该替策略判断这合不合理。
type book struct {
	long  []lot
	short []lot
}

func (b *book) add(l lot) {
	if l.dir > 0 {
		b.long = append(b.long, l)
	} else {
		b.short = append(b.short, l)
	}
}

func (b *book) slice(dir int) *[]lot {
	if dir > 0 {
		return &b.long
	}
	return &b.short
}

// lots 某方向的总持仓手数。
func (b *book) lots(dir int) float64 {
	s := b.slice(dir)
	var n float64
	for _, l := range *s {
		n += l.lots
	}
	return n
}

// empty 是否完全空仓。
func (b *book) empty() bool { return len(b.long) == 0 && len(b.short) == 0 }

// pos 聚合持仓（净头寸口径，用于策略查询）。
func (b *book) pos() Position {
	return b.netPos(b.lots(1), b.lots(-1))
}

// posTag 某个归属标签的净头寸。策略 Context.Position 只暴露默认标签的
// 仓位，手动/外部仓位不会混进策略看到的持仓。
func (b *book) posTag(tag string) Position {
	if tag == tagAll {
		return b.pos()
	}
	return b.netPos(b.lotsByTag(1, tag), b.lotsByTag(-1, tag))
}

func (b *book) netPos(lg, st float64) Position {
	switch {
	case lg > 0 && st > 0:
		if lg >= st {
			return Position{Dir: 1, Lots: lg - st}
		}
		return Position{Dir: -1, Lots: st - lg}
	case lg > 0:
		return Position{Dir: 1, Lots: lg}
	case st > 0:
		return Position{Dir: -1, Lots: st}
	}
	return Position{}
}

// avgPx 某方向的持仓均价（按手数加权）。
func (b *book) avgPx(dir int) float64 {
	s := b.slice(dir)
	var n, sum float64
	for _, l := range *s {
		n += l.lots
		sum += l.entryPx * l.lots
	}
	if n <= 0 {
		return 0
	}
	return sum / n
}

func (b *book) avgPxByTag(dir int, tag string) float64 {
	if tag == tagAll {
		return b.avgPx(dir)
	}
	s := b.slice(dir)
	var n, sum float64
	for _, l := range *s {
		if l.tag != tag {
			continue
		}
		n += l.lots
		sum += l.entryPx * l.lots
	}
	if n <= 0 {
		return 0
	}
	return sum / n
}

// take 从某方向按 FIFO 取走 want 手，返回被取出的笔。
// 最后一笔可能只取走一部分——剩余的手数留在簿上。
func (b *book) take(dir int, want float64) []lot {
	return b.takeTag(dir, want, tagAll)
}

func (b *book) lotsByTag(dir int, tag string) float64 {
	if tag == tagAll {
		return b.lots(dir)
	}
	s := b.slice(dir)
	var n float64
	for _, l := range *s {
		if l.tag == tag {
			n += l.lots
		}
	}
	return n
}

// takeTag 按归属标签 FIFO 扣减。标签化平仓不能把数量不足的部分扣到
// 其他标签上，否则策略平仓会误扣手动/外部仓位。
func (b *book) takeTag(dir int, want float64, tag string) []lot {
	return b.takeTagFiltered(dir, want, tag, false, nil)
}

// removeSelected applies a reduction selected on a projected book. A single
// opening lot may have been split into two dates during reconciliation.
func (b *book) removeSelected(dir int, taken []lot) {
	type lotKey struct {
		id  int64
		day int
	}
	byLot := make(map[lotKey]float64, len(taken))
	for _, l := range taken {
		byLot[lotKey{l.id, l.openedDay}] += l.lots
	}
	s := b.slice(dir)
	kept := (*s)[:0]
	for _, l := range *s {
		key := lotKey{l.id, l.openedDay}
		qty := min(byLot[key], l.lots)
		byLot[key] -= qty
		if qty >= l.lots {
			continue
		}
		l.feeOpen *= (l.lots - qty) / l.lots
		l.lots -= qty
		kept = append(kept, l)
	}
	*s = kept
}

// takeTagFiltered consumes lots preferring the given tag, optionally falling
// back to other tags (manual/external closes), and always honoring the
// allow predicate (for example CloseToday/CloseYesterday date matching).
func (b *book) takeTagFiltered(dir int, want float64, tag string, fallback bool, allow func(lot) bool) []lot {
	if allow == nil {
		allow = func(lot) bool { return true }
	}
	if tag == tagAll {
		s := b.slice(dir)
		out, _ := takeMatchingLots(s, nil, want, allow)
		return out
	}
	s := b.slice(dir)
	out, want := takeMatchingLots(s, nil, want, func(l lot) bool {
		return l.tag == tag && allow(l)
	})
	if fallback && want > 1e-9 {
		out, _ = takeMatchingLots(s, out, want, func(l lot) bool {
			return l.tag != tag && allow(l)
		})
	}
	return out
}

func takeMatchingLots(s *[]lot, out []lot, want float64, match func(lot) bool) ([]lot, float64) {
	if want <= 1e-9 || len(*s) == 0 {
		return out, want
	}
	kept := make([]lot, 0, len(*s))
	for _, l := range *s {
		if want <= 1e-9 || !match(l) {
			kept = append(kept, l)
			continue
		}
		if l.lots <= want+1e-9 {
			out = append(out, l)
			want -= l.lots
			continue
		}
		part := l
		part.lots = want
		part.feeOpen = l.feeOpen * (want / l.lots)
		out = append(out, part)
		l.lots -= want
		l.feeOpen -= part.feeOpen
		kept = append(kept, l)
		want = 0
	}
	*s = kept
	return out, want
}

// unrealized 浮盈（按当前价逐笔算，不净额化）。
func (b *book) unrealized(price float64) float64 {
	var v float64
	for _, l := range b.long {
		v += (price - l.entryPx) * l.lots
	}
	for _, l := range b.short {
		v += (l.entryPx - price) * l.lots
	}
	return v
}
