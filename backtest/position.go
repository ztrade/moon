package backtest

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
	contract  string  // 该笔持仓所属的真实合约（换月/按合约计费使用；空=旧行为）
	orderID   string  // 实盘：产生该笔仓位的开仓委托 ID（部分成交合并用）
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
	lg, st := b.lots(1), b.lots(-1)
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

// take 从某方向按 FIFO 取走 want 手，返回被取出的笔。
// 最后一笔可能只取走一部分——剩余的手数留在簿上。
func (b *book) take(dir int, want float64) []lot {
	s := b.slice(dir)
	var out []lot
	for want > 1e-9 && len(*s) > 0 {
		l := (*s)[0]
		if l.lots <= want+1e-9 {
			out = append(out, l)
			want -= l.lots
			*s = (*s)[1:]
			continue
		}
		// 部分平：拆出一笔
		part := l
		part.lots = want
		part.feeOpen = l.feeOpen * (want / l.lots)
		out = append(out, part)
		(*s)[0].lots -= want
		(*s)[0].feeOpen -= part.feeOpen
		want = 0
	}
	return out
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
