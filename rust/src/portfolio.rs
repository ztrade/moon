use std::collections::BTreeMap;

use crate::backtest::Result;
use crate::calendar::{flat_window, parse_trading_day, trading_day};
use crate::context::Context;
use crate::spec::Spec;
use crate::stats::{calc_risk, max_drawdown};
use crate::strategy::Strategy;
use crate::types::{
    eat_book_use, valid_ohlc, Bar, Dir, ExitReason, Order, Position, Tick, TickFeed, Trade,
    BOOK_LEVELS, ORDER_WORKING,
};
use crate::MoonResult;

const MAX_PENDING_ORDERS: usize = 16;

#[derive(Clone, Copy, PartialEq, Eq)]
enum OrderKind {
    None,
    Open,
    Close,
}

impl Default for OrderKind {
    fn default() -> Self {
        OrderKind::None
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum OrderType {
    Market,
    Limit,
}

impl Default for OrderType {
    fn default() -> Self {
        OrderType::Market
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum FillResult {
    Done,
    Wait,
    Drop,
}

#[derive(Clone, Default)]
struct PendingOrder {
    id: i64,
    total: f64,
    kind: OrderKind,
    dir: Dir,
    typ: OrderType,
    limit: f64,
    stop: f64,
    target: f64,
    frac: f64,
    qty: f64,
}

#[derive(Clone, Default)]
struct Lot {
    dir: i32,
    lots: f64,
    entry_px: f64,
    entry_ts: i64,
    id: i64,
    born: i64,
    stop: f64,
    target: f64,
    risk: f64,
    fee_open: f64,
    opened_day: i32,
}

#[derive(Default)]
struct Book {
    longs: Vec<Lot>,
    shorts: Vec<Lot>,
}

impl Book {
    fn add(&mut self, l: Lot) {
        if l.dir > 0 {
            self.longs.push(l);
        } else {
            self.shorts.push(l);
        }
    }

    fn slice(&self, dir: i32) -> &Vec<Lot> {
        if dir > 0 {
            &self.longs
        } else {
            &self.shorts
        }
    }

    fn slice_mut(&mut self, dir: i32) -> &mut Vec<Lot> {
        if dir > 0 {
            &mut self.longs
        } else {
            &mut self.shorts
        }
    }

    fn lots(&self, dir: i32) -> f64 {
        let mut n = 0.0;
        for l in self.slice(dir) {
            n += l.lots;
        }
        n
    }

    fn empty(&self) -> bool {
        self.longs.is_empty() && self.shorts.is_empty()
    }

    fn pos(&self) -> Position {
        let lg = self.lots(1);
        let st = self.lots(-1);
        if lg > 0.0 && st > 0.0 {
            if lg >= st {
                return Position {
                    dir: Dir::Long,
                    lots: lg - st,
                };
            }
            return Position {
                dir: Dir::Short,
                lots: st - lg,
            };
        }
        if lg > 0.0 {
            return Position {
                dir: Dir::Long,
                lots: lg,
            };
        }
        if st > 0.0 {
            return Position {
                dir: Dir::Short,
                lots: st,
            };
        }
        Position::default()
    }

    fn unrealized(&self, price: f64) -> f64 {
        let mut v = 0.0;
        for l in &self.longs {
            v += (price - l.entry_px) * l.lots;
        }
        for l in &self.shorts {
            v += (l.entry_px - price) * l.lots;
        }
        v
    }

    fn take(&mut self, dir: i32, mut want: f64) -> Vec<Lot> {
        let s = self.slice_mut(dir);
        let mut out: Vec<Lot> = Vec::new();
        while want > 1e-9 && !s.is_empty() {
            let l = s[0].clone();
            if l.lots <= want + 1e-9 {
                out.push(l.clone());
                want -= l.lots;
                s.remove(0);
                continue;
            }
            let mut part = l.clone();
            part.lots = want;
            part.fee_open = l.fee_open * (want / l.lots);
            out.push(part.clone());
            s[0].lots -= want;
            s[0].fee_open -= part.fee_open;
            want = 0.0;
        }
        out
    }
}

#[derive(Clone, Copy, Default)]
struct BookUse {
    ask: [f64; BOOK_LEVELS],
    bid: [f64; BOOK_LEVELS],
}

fn limit_touchable(o: &PendingOrder, t: &Tick) -> bool {
    if o.dir == Dir::Long {
        if t.asks[0].px > 0.0 {
            return t.asks[0].px <= o.limit;
        }
        return t.last <= o.limit;
    }
    if t.bids[0].px > 0.0 {
        return t.bids[0].px >= o.limit;
    }
    t.last >= o.limit
}

fn eat_limit_book(
    o: &PendingOrder,
    t: &Tick,
    lots: f64,
    use_: &mut BookUse,
) -> (f64, f64, bool) {
    let levels = if o.dir == Dir::Short {
        &t.bids
    } else {
        &t.asks
    };
    let used = if o.dir == Dir::Short {
        &mut use_.bid
    } else {
        &mut use_.ask
    };
    let mut remain = lots;
    let mut sum = 0.0;
    for i in 0..BOOK_LEVELS {
        let lv = levels[i];
        if lv.px <= 0.0 || lv.vol <= 0.0 {
            continue;
        }
        if o.dir == Dir::Long && lv.px > o.limit {
            break;
        }
        if o.dir == Dir::Short && lv.px < o.limit {
            break;
        }
        let avail = lv.vol - used[i];
        if avail <= 0.0 {
            continue;
        }
        let take = remain.min(avail);
        used[i] += take;
        sum += take * lv.px;
        remain -= take;
        if remain <= 1e-9 {
            break;
        }
    }
    let filled = lots - remain;
    if filled < 1e-9 {
        return (0.0, 0.0, false);
    }
    (sum / filled, filled, true)
}

fn stop_hit_for(l: &Lot, px: f64) -> bool {
    if l.stop <= 0.0 {
        return false;
    }
    if l.dir > 0 {
        px <= l.stop
    } else {
        px >= l.stop
    }
}

fn target_hit_for(l: &Lot, px: f64) -> bool {
    if l.target <= 0.0 {
        return false;
    }
    if l.dir > 0 {
        px >= l.target
    } else {
        px <= l.target
    }
}

fn lower_trim(s: &str) -> String {
    s.trim().to_lowercase()
}

fn tick_day(t: &Tick) -> i32 {
    if !t.trading_day.is_empty() {
        let d = parse_trading_day(&t.trading_day);
        if d != 0 {
            return d;
        }
    }
    trading_day(t.ts as i64)
}

fn bar_day(b: &Bar) -> i32 {
    if b.trading_day != 0 {
        return b.trading_day;
    }
    trading_day(b.start)
}

fn fee_of(
    fee_mult: f64,
    spec: &Spec,
    px: f64,
    lots: f64,
    is_open: bool,
    is_close_today: bool,
) -> f64 {
    let mut rate = spec.fee_open;
    if !is_open {
        rate = spec.fee_close;
        if is_close_today {
            rate = spec.fee_today;
        }
    }
    let f = if spec.fee_by_money {
        px * lots * rate / 10000.0
    } else {
        lots * rate
    };
    f * fee_mult
}

fn fill_price(
    o: &PendingOrder,
    t: &Tick,
    lots: f64,
    use_: &mut BookUse,
) -> (f64, f64, bool) {
    if o.typ == OrderType::Limit {
        if !limit_touchable(o, t) {
            return (0.0, 0.0, false);
        }
        return eat_limit_book(o, t, lots, use_);
    }
    if lots <= 0.0 {
        return (t.last, 0.0, true);
    }
    if o.dir == Dir::Long {
        let px = eat_book_use(&t.asks, lots, t.last, Some(&mut use_.ask));
        return (px, lots, true);
    }
    let px = eat_book_use(&t.bids, lots, t.last, Some(&mut use_.bid));
    (px, lots, true)
}

#[derive(Clone)]
struct PEvent {
    ts: f64,
    is_close: bool,
    bar_k: i32,
    tick: Tick,
    gap: bool,
}

struct EqSample {
    ts: i64,
    day: i32,
    eq: f64,
}

struct PSym<'a> {
    code: String,
    spec: Spec,
    bars: Vec<Bar>,
    feed: &'a dyn TickFeed,
    tick_size: f64,

    k: i32,
    bar_closed: bool,
    closed_k: i32,
    tbuf: Vec<Tick>,
    ti: usize,
    gbuf: Vec<Tick>,
    gi: usize,
    gap_origin: i64,
    tail_done: bool,
    pending: Option<PEvent>,

    book: Book,
    pos: Position,
    pend: Vec<PendingOrder>,

    cur_px: f64,
    last_tick: Tick,
    last_tick_ts: i64,
    tick_use: BookUse,
    bar_had_tick: bool,
    tick_seq: i64,
    day: i32,
}

impl<'a> PSym<'a> {
    fn refresh_pos(&mut self) {
        self.pos = self.book.pos();
    }
}

pub struct SymbolConfig<'a> {
    pub spec: Spec,
    pub bars: Vec<Bar>,
    pub feed: &'a dyn TickFeed,
    pub contract: String,
    pub tick_size: f64,
}

impl<'a> SymbolConfig<'a> {
    pub fn new(spec: Spec, bars: Vec<Bar>, feed: &'a dyn TickFeed) -> Self {
        SymbolConfig {
            spec,
            bars,
            feed,
            contract: String::new(),
            tick_size: 0.0,
        }
    }
}

pub struct PortfolioConfig<'a> {
    pub symbols: Vec<SymbolConfig<'a>>,
    pub init_equity: f64,
    pub risk_money: f64,
    pub max_lots: f64,
    pub margin_cap_pct: f64,
    pub fee_mult: f64,
    pub flat_before: i32,
    pub target_frac: f64,
    pub bar_seconds: i64,
    pub from: i64,
    pub to: i64,
    pub verbose: bool,
    pub tag: String,
}

impl<'a> PortfolioConfig<'a> {
    pub fn new(symbols: Vec<SymbolConfig<'a>>) -> Self {
        PortfolioConfig {
            symbols,
            init_equity: 0.0,
            risk_money: 0.0,
            max_lots: 0.0,
            margin_cap_pct: 0.0,
            fee_mult: 0.0,
            flat_before: 0,
            target_frac: 0.0,
            bar_seconds: 0,
            from: 0,
            to: 0,
            verbose: false,
            tag: String::new(),
        }
    }
}

struct PortfolioEngine<'a> {
    cfg: PortfolioConfig<'a>,
    span: i64,
    syms: Vec<PSym<'a>>,
    codes: Vec<String>,
    index: BTreeMap<String, usize>,

    cash: f64,
    fees: f64,
    trades: Vec<Trade>,
    seq: i32,
    rejected: i32,
    samples: Vec<EqSample>,
    warns: Vec<String>,
    next_lot_id: i64,
    next_ord_id: i64,
    fatal: String,
    cur_ts: i64,
    axis_day: i32,
}

struct PortfolioCtx<'e, 't, 'a> {
    e: &'e mut PortfolioEngine<'a>,
    sym_idx: usize,
    k: i32,
    tick: Option<&'t Tick>,
    now: i64,
}

impl<'a> PortfolioEngine<'a> {
    fn new(cfg: PortfolioConfig<'a>) -> Self {
        PortfolioEngine {
            cfg,
            span: 60,
            syms: Vec::new(),
            codes: Vec::new(),
            index: BTreeMap::new(),
            cash: 0.0,
            fees: 0.0,
            trades: Vec::new(),
            seq: 0,
            rejected: 0,
            samples: Vec::new(),
            warns: Vec::new(),
            next_lot_id: 0,
            next_ord_id: 0,
            fatal: String::new(),
            cur_ts: 0,
            axis_day: 0,
        }
    }

    fn lookup_idx(&self, code: &str) -> Option<usize> {
        let key = lower_trim(code);
        self.index.get(&key).copied()
    }

    fn clamp_range(&self, mut from: i64, mut to: i64) -> (i64, i64) {
        if self.cfg.from > 0 && from < self.cfg.from {
            from = self.cfg.from;
        }
        if self.cfg.to > 0 && to > self.cfg.to {
            to = self.cfg.to;
        }
        (from, to)
    }

    fn ticks_of_range(&mut self, idx: usize, from: i64, to: i64) -> Vec<Tick> {
        let res = self.syms[idx].feed.ticks(from, to);
        match res {
            Ok(v) => v,
            Err(e) => {
                if self.fatal.is_empty() {
                    let code = self.syms[idx].code.clone();
                    self.fatal = format!("moon: {} tick feed @{}: {}", code, from, e);
                }
                Vec::new()
            }
        }
    }

    fn ticks_of(&mut self, idx: usize, k: i32) -> Vec<Tick> {
        let start = self.syms[idx].bars[k as usize].start;
        let (from, to) = self.clamp_range(start, start + self.span);
        if to <= from {
            return Vec::new();
        }
        self.ticks_of_range(idx, from, to)
    }

    fn sample(&mut self, mut day: i32, ts: f64, eq: f64) {
        if day <= 0 {
            day = trading_day(ts as i64);
        }
        self.samples.push(EqSample {
            ts: ts as i64,
            day,
            eq,
        });
    }

    fn mark_equity_for(&self, cur: Option<usize>, px: f64) -> f64 {
        let mut total = self.cash;
        for (i, x) in self.syms.iter().enumerate() {
            let mut q = x.cur_px;
            if cur == Some(i) && px > 0.0 {
                q = px;
            }
            if q <= 0.0 {
                continue;
            }
            total += x.book.unrealized(q);
        }
        total
    }

    fn mark_equity(&self) -> f64 {
        self.mark_equity_for(None, 0.0)
    }

    fn used_margin_for(&self, cur: Option<usize>, px: f64) -> f64 {
        let mut total = 0.0;
        for (i, x) in self.syms.iter().enumerate() {
            let mut q = x.cur_px;
            if cur == Some(i) && px > 0.0 {
                q = px;
            }
            if q <= 0.0 {
                continue;
            }
            total += x.spec.margin_per_lot(q) * (x.book.lots(1) + x.book.lots(-1));
        }
        total
    }

    fn used_margin(&self) -> f64 {
        self.used_margin_for(None, 0.0)
    }

    fn advance_axis_day(&mut self, mut d: i32, ts: f64) {
        if d <= 0 {
            d = trading_day(ts as i64);
        }
        if self.axis_day == 0 {
            self.axis_day = d;
            return;
        }
        if d > self.axis_day {
            let eq = self.mark_equity();
            let old_day = self.axis_day;
            self.sample(old_day, ts, eq);
            self.axis_day = d;
        }
    }

    fn calc_lots(
        &self,
        idx: usize,
        risk_px: f64,
        mkt_px: f64,
        mpl_px: f64,
        stop: f64,
    ) -> f64 {
        let risk = (risk_px - stop).abs();
        if risk <= 0.0 {
            return 0.0;
        }
        let mut lots = f64::INFINITY;
        if self.cfg.risk_money > 0.0 {
            lots = (self.cfg.risk_money / risk).floor();
        }
        if self.cfg.max_lots > 0.0 {
            lots = lots.min(self.cfg.max_lots);
        }
        let mpl = self.syms[idx].spec.margin_per_lot(mpl_px);
        if mpl > 0.0 {
            let avail = self.mark_equity_for(Some(idx), mkt_px) * self.cfg.margin_cap_pct / 100.0
                - self.used_margin_for(Some(idx), mkt_px);
            if avail < mpl {
                return 0.0;
            }
            lots = lots.min((avail / mpl).floor());
        }
        lots = lots.floor();
        if lots < 1.0 || lots.is_infinite() {
            return 0.0;
        }
        lots
    }

    fn max_lots_by_margin(&self, idx: usize, px: f64) -> f64 {
        let mpl = self.syms[idx].spec.margin_per_lot(px);
        if mpl <= 0.0 {
            return f64::INFINITY;
        }
        let avail =
            self.mark_equity() * self.cfg.margin_cap_pct / 100.0 - self.used_margin();
        if avail < mpl {
            return 0.0;
        }
        (avail / mpl).floor()
    }

    fn now_ts(&self, idx: usize) -> i64 {
        if self.cur_ts > 0 {
            return self.cur_ts;
        }
        let s = &self.syms[idx];
        if s.k >= 0 && s.k < s.bars.len() as i32 {
            return s.bars[s.k as usize].start;
        }
        if !s.bars.is_empty() {
            return s.bars.last().unwrap().start;
        }
        0
    }

    fn day_now(&self, idx: usize) -> i32 {
        let s = &self.syms[idx];
        if s.day != 0 {
            return s.day;
        }
        if s.k >= 0
            && s.k < s.bars.len() as i32
            && s.bars[s.k as usize].trading_day != 0
        {
            return s.bars[s.k as usize].trading_day;
        }
        trading_day(self.now_ts(idx))
    }

    fn fill_dir(&mut self, idx: usize, t: &Tick, dir: i32, lots: f64) -> f64 {
        if dir > 0 {
            eat_book_use(
                &t.bids,
                lots,
                t.last,
                Some(&mut self.syms[idx].tick_use.bid),
            )
        } else {
            eat_book_use(
                &t.asks,
                lots,
                t.last,
                Some(&mut self.syms[idx].tick_use.ask),
            )
        }
    }

    fn target_lots_of(&self, l: &Lot) -> f64 {
        let frac = self.cfg.target_frac;
        if frac <= 0.0 || frac >= 1.0 - 1e-9 {
            return l.lots;
        }
        let n = (l.lots * frac + 1e-9).floor();
        if n < 1.0 || n > l.lots {
            return l.lots;
        }
        n
    }

    fn part_lots(&self, idx: usize, dir: i32, frac: f64) -> f64 {
        let total = self.syms[idx].book.lots(dir);
        if frac >= 1.0 - 1e-9 {
            return total;
        }
        if frac <= 0.0 || total < 1.0 {
            return 0.0;
        }
        let mut n = (total * frac + 1e-9).floor();
        if n < 1.0 {
            n = 1.0;
        }
        if n > total {
            n = total;
        }
        n
    }

    fn do_enter(
        &mut self,
        idx: usize,
        px: f64,
        dir: Dir,
        stop: f64,
        target: f64,
        lots: f64,
    ) -> bool {
        let risk = (px - stop).abs();
        if risk <= 0.0 || lots < 1.0 {
            self.rejected += 1;
            return false;
        }
        let code = self.syms[idx].code.clone();
        if (dir == Dir::Long && stop >= px) || (dir == Dir::Short && stop <= px) {
            self.rejected += 1;
            self.warns.push(format!(
                "{}: enter rejected: stop on wrong side of fill",
                code
            ));
            return false;
        }
        if target > 0.0
            && ((dir == Dir::Long && target <= px) || (dir == Dir::Short && target >= px))
        {
            self.rejected += 1;
            self.warns.push(format!(
                "{}: enter rejected: target on wrong side of fill",
                code
            ));
            return false;
        }
        let f = fee_of(
            self.cfg.fee_mult,
            &self.syms[idx].spec,
            px,
            lots,
            true,
            false,
        );
        self.cash -= f;
        self.fees += f;
        self.next_lot_id += 1;
        let entry_ts = self.now_ts(idx);
        let born = self.syms[idx].tick_seq;
        let opened_day = self.day_now(idx);
        let l = Lot {
            id: self.next_lot_id,
            dir: dir.to_int(),
            lots,
            entry_px: px,
            entry_ts,
            born,
            stop,
            target,
            risk,
            fee_open: f,
            opened_day,
        };
        self.syms[idx].book.add(l);
        self.syms[idx].refresh_pos();
        true
    }

    fn exec_orders(&mut self, idx: usize, t: &Tick) {
        let pend = std::mem::take(&mut self.syms[idx].pend);
        let mut keep = Vec::with_capacity(pend.len());
        for mut o in pend {
            let r = self.fill_order(idx, t, &mut o);
            if r == FillResult::Wait {
                keep.push(o);
            }
        }
        self.syms[idx].pend = keep;
    }

    fn fill_order(&mut self, idx: usize, t: &Tick, o: &mut PendingOrder) -> FillResult {
        if o.kind == OrderKind::Open {
            if self.cfg.flat_before > 0
                && flat_window(t.ts as i64, &self.syms[idx].spec, self.cfg.flat_before)
            {
                let code = self.syms[idx].code.clone();
                self.warns.push(format!(
                    "{}: order {} dropped: open blocked by flat window",
                    code, o.id
                ));
                return FillResult::Drop;
            }
        } else if self.syms[idx].book.empty() {
            return FillResult::Drop;
        }

        if o.kind == OrderKind::Close {
            if o.qty > 0.0 {
                let dir = o.dir.to_int();
                if dir != 1 && dir != -1 {
                    return FillResult::Drop;
                }
                let n = (o.qty.min(self.syms[idx].book.lots(dir)) + 1e-9).floor();
                if n < 1.0 {
                    return FillResult::Drop;
                }
                self.close_lots(idx, t, dir, n, ExitReason::Signal);
                return FillResult::Done;
            }
            let mut done = false;
            for dir in [1, -1] {
                let n = self.part_lots(idx, dir, o.frac);
                if n >= 1.0 {
                    self.close_lots(idx, t, dir, n, ExitReason::Signal);
                    done = true;
                }
            }
            if !done {
                return FillResult::Drop;
            }
            return FillResult::Done;
        }

        if o.typ == OrderType::Limit && !limit_touchable(o, t) {
            return FillResult::Wait;
        }

        if o.total <= 0.0 && o.kind == OrderKind::Open && o.typ == OrderType::Limit {
            let mut mkt = t.last;
            if o.dir == Dir::Long && t.asks[0].px > 0.0 {
                mkt = t.asks[0].px;
            } else if o.dir == Dir::Short && t.bids[0].px > 0.0 {
                mkt = t.bids[0].px;
            }
            o.total = self.calc_lots(idx, o.limit, mkt, o.limit, o.stop);
            if o.total < 1.0 {
                self.rejected += 1;
                return FillResult::Drop;
            }
        }

        let mut lots: f64 = 0.0;
        let mut px: f64;
        let filled: f64;
        let saved_use: BookUse;
        let mut ok: bool;
        if o.typ == OrderType::Limit {
            if o.total < 1.0 {
                self.rejected += 1;
                return FillResult::Drop;
            }
            lots = o.total;
            let mut mpl_px = t.last;
            if o.limit > mpl_px {
                mpl_px = o.limit;
            }
            if o.dir == Dir::Short && t.bids[0].px > mpl_px {
                mpl_px = t.bids[0].px;
            }
            let cap = self.max_lots_by_margin(idx, mpl_px);
            if lots > cap {
                if cap < 1.0 {
                    return FillResult::Wait;
                }
                lots = cap;
            }
            saved_use = self.syms[idx].tick_use;
            let (p, f, good) = fill_price(o, t, lots, &mut self.syms[idx].tick_use);
            px = p;
            filled = f;
            ok = good;
            if !ok || px <= 0.0 || filled < 1.0 {
                return FillResult::Wait;
            }
        } else {
            let mut est_px = t.last;
            if o.dir == Dir::Long && t.asks[0].px > 0.0 {
                est_px = t.asks[0].px;
            } else if o.dir == Dir::Short && t.bids[0].px > 0.0 {
                est_px = t.bids[0].px;
            }
            for _ in 0..2 {
                let mut probe = self.syms[idx].tick_use;
                lots = self.calc_lots(idx, est_px, est_px, est_px, o.stop);
                if lots < 1.0 {
                    self.rejected += 1;
                    return FillResult::Drop;
                }
                let (p, _f, good) = fill_price(o, t, lots, &mut probe);
                px = p;
                ok = good;
                if !ok || px <= 0.0 {
                    return FillResult::Wait;
                }
                if (px - est_px).abs() < 1e-9 {
                    break;
                }
                est_px = px;
            }
            saved_use = self.syms[idx].tick_use;
            let (p, f, good) = fill_price(o, t, lots, &mut self.syms[idx].tick_use);
            px = p;
            filled = f;
            ok = good;
            if !ok || px <= 0.0 || filled < 1.0 {
                return FillResult::Wait;
            }
        }
        lots = filled;

        if !self.do_enter(idx, px, o.dir, o.stop, o.target, lots) {
            self.syms[idx].tick_use = saved_use;
            return FillResult::Drop;
        }
        if lots + 1e-9 < o.total {
            o.total -= lots;
            return FillResult::Wait;
        }
        FillResult::Done
    }

    fn check_exit_tick(&mut self, idx: usize, t: &Tick) {
        if self.syms[idx].book.empty() {
            return;
        }
        if self.cfg.flat_before > 0
            && flat_window(self.cur_ts, &self.syms[idx].spec, self.cfg.flat_before)
        {
            self.close_all(idx, t, ExitReason::Flat);
            return;
        }
        self.exit_stops(idx, t);
        self.exit_targets(idx, t);
    }

    fn exit_stops(&mut self, idx: usize, t: &Tick) {
        let mut n = 0;
        for dir in [1, -1] {
            let sl = std::mem::take(self.syms[idx].book.slice_mut(dir));
            let tick_seq = self.syms[idx].tick_seq;
            let mut kept = Vec::with_capacity(sl.len());
            for l in sl {
                if l.born == tick_seq {
                    kept.push(l);
                    continue;
                }
                if stop_hit_for(&l, t.last) {
                    let px = self.fill_dir(idx, t, dir, l.lots);
                    self.book_trade(idx, t, &l, px, ExitReason::Stop);
                    n += 1;
                    continue;
                }
                kept.push(l);
            }
            *self.syms[idx].book.slice_mut(dir) = kept;
        }
        if n > 0 {
            self.syms[idx].refresh_pos();
        }
    }

    fn exit_targets(&mut self, idx: usize, t: &Tick) {
        let mut n = 0;
        for dir in [1, -1] {
            let mut sl = std::mem::take(self.syms[idx].book.slice_mut(dir));
            let tick_seq = self.syms[idx].tick_seq;
            let mut i = 0usize;
            while i < sl.len() {
                if sl[i].born == tick_seq || !target_hit_for(&sl[i], t.last) {
                    i += 1;
                    continue;
                }
                let want = self.target_lots_of(&sl[i]);
                if want >= sl[i].lots - 1e-9 {
                    let l = sl.remove(i);
                    let target = l.target;
                    self.book_trade(idx, t, &l, target, ExitReason::Target);
                    n += 1;
                    continue;
                }
                let mut part = sl[i].clone();
                part.lots = want;
                part.fee_open = sl[i].fee_open * (want / sl[i].lots);
                let target = sl[i].target;
                self.book_trade(idx, t, &part, target, ExitReason::Target);
                sl[i].lots -= want;
                sl[i].fee_open -= part.fee_open;
                sl[i].target = 0.0;
                n += 1;
                i += 1;
            }
            *self.syms[idx].book.slice_mut(dir) = sl;
        }
        if n > 0 {
            self.syms[idx].refresh_pos();
        }
    }

    fn bar_touches_flat(&self, idx: usize, k: i32) -> bool {
        let b = &self.syms[idx].bars[k as usize];
        let mut t = b.start;
        while t < b.start + self.span {
            if flat_window(t, &self.syms[idx].spec, self.cfg.flat_before) {
                return true;
            }
            t += 60;
        }
        false
    }

    fn exit_on_bar_gap(&mut self, idx: usize, k: i32) {
        let b = self.syms[idx].bars[k as usize].clone();
        if !valid_ohlc(&b) {
            let code = self.syms[idx].code.clone();
            self.warns.push(format!(
                "{}: bar {} 无 tick 且 OHLC 非法，跳过缺口兜底出场",
                code, b.start
            ));
            return;
        }
        self.cur_ts = b.start + self.span;
        self.syms[idx].cur_px = b.close;

        if self.cfg.flat_before > 0 && self.bar_touches_flat(idx, k) {
            let mut tk = Tick::default();
            tk.last = b.close;
            self.close_all(idx, &tk, ExitReason::Flat);
            let code = self.syms[idx].code.clone();
            self.warns.push(format!(
                "{}: bar {} 无 tick，强平回退到 bar 收盘价",
                code, b.start
            ));
            return;
        }

        for dir in [1, -1] {
            let sl = std::mem::take(self.syms[idx].book.slice_mut(dir));
            let mut kept = Vec::with_capacity(sl.len());
            for l in sl {
                let hit = (dir > 0 && l.stop > 0.0 && b.low <= l.stop)
                    || (dir < 0 && l.stop > 0.0 && b.high >= l.stop);
                if !hit {
                    kept.push(l);
                    continue;
                }
                let px = if dir > 0 {
                    b.open.min(l.stop)
                } else {
                    b.open.max(l.stop)
                };
                let mut tk = Tick::default();
                tk.last = px;
                self.book_trade(idx, &tk, &l, px, ExitReason::Stop);
            }
            *self.syms[idx].book.slice_mut(dir) = kept;
        }
        self.syms[idx].refresh_pos();

        for dir in [1, -1] {
            let mut sl = std::mem::take(self.syms[idx].book.slice_mut(dir));
            let mut i = 0usize;
            while i < sl.len() {
                if sl[i].target <= 0.0 {
                    i += 1;
                    continue;
                }
                let hit = (dir > 0 && b.high >= sl[i].target)
                    || (dir < 0 && b.low <= sl[i].target);
                if !hit {
                    i += 1;
                    continue;
                }
                let want = self.target_lots_of(&sl[i]);
                let target = sl[i].target;
                let lots_i = sl[i].lots;
                let mut tk = Tick::default();
                tk.last = target;
                if want >= lots_i - 1e-9 {
                    let l = sl.remove(i);
                    self.book_trade(idx, &tk, &l, target, ExitReason::Target);
                    continue;
                }
                let mut part = sl[i].clone();
                part.lots = want;
                part.fee_open = sl[i].fee_open * (want / sl[i].lots);
                self.book_trade(idx, &tk, &part, target, ExitReason::Target);
                sl[i].lots -= want;
                sl[i].fee_open -= part.fee_open;
                sl[i].target = 0.0;
                i += 1;
            }
            *self.syms[idx].book.slice_mut(dir) = sl;
        }
        self.syms[idx].refresh_pos();
        let code = self.syms[idx].code.clone();
        self.warns.push(format!(
            "{}: bar {} 无 tick，出场判定回退到 bar 高低价",
            code, b.start
        ));
    }

    fn close_all(&mut self, idx: usize, t: &Tick, reason: ExitReason) {
        for dir in [1, -1] {
            let lots = self.syms[idx].book.lots(dir);
            self.close_lots(idx, t, dir, lots, reason);
        }
    }

    fn close_lots(&mut self, idx: usize, t: &Tick, dir: i32, lots: f64, reason: ExitReason) {
        let lots = (lots + 1e-9).floor();
        if lots < 1.0 {
            return;
        }
        let taken = self.syms[idx].book.take(dir, lots);
        for l in taken {
            let px = self.fill_dir(idx, t, dir, l.lots);
            self.book_trade(idx, t, &l, px, reason);
        }
        self.syms[idx].refresh_pos();
    }

    fn book_trade(
        &mut self,
        idx: usize,
        _t: &Tick,
        l: &Lot,
        px: f64,
        reason: ExitReason,
    ) {
        let close_today = self.day_now(idx) == l.opened_day;
        let leg_fee = fee_of(
            self.cfg.fee_mult,
            &self.syms[idx].spec,
            px,
            l.lots,
            false,
            close_today,
        );
        self.cash += (px - l.entry_px) * l.dir as f64 * l.lots - leg_fee;
        self.fees += leg_fee;
        self.seq += 1;
        let mut r = 0.0;
        if l.risk > 1e-12 {
            r = (px - l.entry_px) / l.risk * l.dir as f64;
        }
        let exit_ts = self.now_ts(idx);
        let tr = Trade {
            tag: self.cfg.tag.clone(),
            symbol: self.syms[idx].code.clone(),
            seq: self.seq,
            dir: Dir::from_int(l.dir),
            entry_ts: l.entry_ts,
            exit_ts,
            open_id: l.id,
            entry_px: l.entry_px,
            exit_px: px,
            lots: l.lots,
            stop_px: l.stop,
            risk: l.risk,
            r,
            fees: leg_fee + l.fee_open,
            reason,
        };
        self.trades.push(tr);
    }

    fn ensure_event(&mut self, idx: usize) -> bool {
        if self.syms[idx].pending.is_some() {
            return true;
        }
        loop {
            if !self.fatal.is_empty() {
                return false;
            }
            if self.syms[idx].gi < self.syms[idx].gbuf.len() {
                let gi = self.syms[idx].gi;
                let t = self.syms[idx].gbuf[gi].clone();
                self.syms[idx].gi = gi + 1;
                let bar_k = self.syms[idx].k;
                self.syms[idx].pending = Some(PEvent {
                    ts: t.ts,
                    is_close: false,
                    bar_k,
                    tick: t,
                    gap: true,
                });
                return true;
            }
            if self.syms[idx].ti < self.syms[idx].tbuf.len() {
                let ti = self.syms[idx].ti;
                let t = self.syms[idx].tbuf[ti].clone();
                self.syms[idx].ti = ti + 1;
                let bar_k = self.syms[idx].k;
                self.syms[idx].pending = Some(PEvent {
                    ts: t.ts,
                    is_close: false,
                    bar_k,
                    tick: t,
                    gap: false,
                });
                return true;
            }
            let k = self.syms[idx].k;
            if k >= 0
                && k < self.syms[idx].bars.len() as i32
                && !self.syms[idx].bar_closed
            {
                let start = self.syms[idx].bars[k as usize].start;
                self.syms[idx].bar_closed = true;
                self.syms[idx].pending = Some(PEvent {
                    ts: (start + self.span) as f64,
                    is_close: true,
                    bar_k: k,
                    tick: Tick::default(),
                    gap: false,
                });
                return true;
            }
            if !self.advance(idx) {
                return false;
            }
        }
    }

    fn peek_event(&mut self) -> Option<(usize, PEvent)> {
        let mut best_idx: Option<usize> = None;
        let mut best: Option<PEvent> = None;
        for idx in 0..self.syms.len() {
            if !self.ensure_event(idx) {
                continue;
            }
            let ev = self.syms[idx].pending.as_ref().unwrap();
            let better = match &best {
                None => true,
                Some(b) => ev.ts < b.ts || (ev.ts == b.ts && ev.is_close && !b.is_close),
            };
            if better {
                let evc = ev.clone();
                best = Some(evc);
                best_idx = Some(idx);
            }
        }
        match (best_idx, best) {
            (Some(i), Some(e)) => Some((i, e)),
            _ => None,
        }
    }

    fn take_event(&mut self, idx: usize) -> PEvent {
        self.syms[idx].pending.take().unwrap()
    }

    fn advance(&mut self, idx: usize) -> bool {
        if self.syms[idx].k == -1 {
            self.syms[idx].k = 0;
            self.syms[idx].bar_closed = false;
            let tbuf = self.ticks_of(idx, 0);
            self.syms[idx].tbuf = tbuf;
            self.syms[idx].ti = 0;
            self.syms[idx].gbuf.clear();
            self.syms[idx].gi = 0;
            if self.cfg.from > 0 {
                let start0 = self.syms[idx].bars[0].start;
                let (from, to) = self.clamp_range(self.cfg.from, start0);
                if to > from {
                    let gbuf = self.ticks_of_range(idx, from, to);
                    self.syms[idx].gbuf = gbuf;
                    self.syms[idx].gap_origin = start0;
                }
            }
            return true;
        }
        let k = self.syms[idx].k;
        let nbars = self.syms[idx].bars.len() as i32;
        if k < nbars {
            if k + 1 < nbars {
                let prev_end = self.syms[idx].bars[k as usize].start + self.span;
                let nk = k + 1;
                self.syms[idx].k = nk;
                self.syms[idx].bar_closed = false;
                let tbuf = self.ticks_of(idx, nk);
                self.syms[idx].tbuf = tbuf;
                self.syms[idx].ti = 0;
                self.syms[idx].gbuf.clear();
                self.syms[idx].gi = 0;
                let start = self.syms[idx].bars[nk as usize].start;
                let (from, to) = self.clamp_range(prev_end, start);
                if to > from {
                    let gbuf = self.ticks_of_range(idx, from, to);
                    self.syms[idx].gbuf = gbuf;
                    self.syms[idx].gap_origin = prev_end;
                }
                return true;
            }
            self.syms[idx].k = nbars;
            self.syms[idx].tbuf.clear();
            self.syms[idx].ti = 0;
            self.syms[idx].gbuf.clear();
            self.syms[idx].gi = 0;
            if !self.syms[idx].tail_done {
                self.syms[idx].tail_done = true;
                if self.cfg.to > 0 {
                    let origin =
                        self.syms[idx].bars.last().unwrap().start + self.span;
                    let (from, to) = self.clamp_range(origin, self.cfg.to);
                    if to > from {
                        let gbuf = self.ticks_of_range(idx, from, to);
                        self.syms[idx].gbuf = gbuf;
                        self.syms[idx].gap_origin = origin;
                    }
                }
            }
            return !self.syms[idx].gbuf.is_empty();
        }
        false
    }

    fn handle_tick(&mut self, idx: usize, ev: &PEvent, strategy: &mut dyn Strategy) {
        let t = &ev.tick;
        let d = tick_day(t);
        self.syms[idx].day = d;
        self.advance_axis_day(d, t.ts);
        self.cur_ts = t.ts as i64;
        self.syms[idx].cur_px = t.last;
        if !ev.gap {
            self.syms[idx].bar_had_tick = true;
        }
        self.syms[idx].tick_use = BookUse::default();
        self.syms[idx].tick_seq += 1;
        self.exec_orders(idx, t);
        self.check_exit_tick(idx, t);
        let cb_now = self.tick_now(idx, t.ts as i64, ev.gap);
        {
            let mut ctx = PortfolioCtx {
                e: self,
                sym_idx: idx,
                k: ev.bar_k,
                tick: Some(t),
                now: cb_now,
            };
            strategy.on_tick(&mut ctx);
        }
        self.syms[idx].last_tick_ts = t.ts as i64;
        self.syms[idx].last_tick = t.clone();
        self.cur_ts = 0;
    }

    fn finish_bar(&mut self, idx: usize, k: i32) {
        let b = self.syms[idx].bars[k as usize].clone();
        let d = bar_day(&b);
        self.syms[idx].day = d;
        self.advance_axis_day(d, (b.start + self.span) as f64);
        self.cur_ts = 0;
        self.syms[idx].cur_px = b.close;
        if !self.syms[idx].bar_had_tick && !self.syms[idx].book.empty() {
            self.exit_on_bar_gap(idx, k);
        }
        self.syms[idx].bar_had_tick = false;
        self.syms[idx].closed_k = k;
    }

    fn tick_now(&self, idx: usize, ts: i64, gap: bool) -> i64 {
        if !gap {
            return 0;
        }
        let d = ts - self.syms[idx].gap_origin;
        let m = d.rem_euclid(self.span);
        ts - m
    }

    fn finish(&mut self) {
        let span = self.span;
        let mut end_ts = 0i64;
        for idx in 0..self.syms.len() {
            if self.syms[idx].cur_px <= 0.0 && !self.syms[idx].bars.is_empty() {
                let close = self.syms[idx].bars.last().unwrap().close;
                self.syms[idx].cur_px = close;
            }
            if self.syms[idx].last_tick_ts > end_ts {
                end_ts = self.syms[idx].last_tick_ts;
            }
            if !self.syms[idx].bars.is_empty() {
                let e = self.syms[idx].bars.last().unwrap().start + span;
                if e > end_ts {
                    end_ts = e;
                }
            }
        }
        if self.cfg.to > 0 {
            end_ts = self.cfg.to;
        }
        self.cur_ts = end_ts;
        if self.axis_day == 0 {
            let mut best = 0;
            for s in &self.syms {
                if s.day > best {
                    best = s.day;
                }
            }
            self.axis_day = best;
        }
        if self.axis_day == 0 {
            let mut d = 0;
            for s in &self.syms {
                if !s.bars.is_empty() {
                    d = bar_day(s.bars.last().unwrap());
                    break;
                }
            }
            self.axis_day = d;
        }
        for idx in 0..self.syms.len() {
            if self.syms[idx].book.empty() {
                continue;
            }
            let cur_px = self.syms[idx].cur_px;
            let mut close_tick = Tick::default();
            close_tick.last = cur_px;
            let use_last = self.syms[idx].last_tick.last > 0.0
                && !self.syms[idx].bars.is_empty()
                && self.syms[idx].last_tick_ts
                    >= self.syms[idx].bars.last().unwrap().start;
            if use_last {
                close_tick = self.syms[idx].last_tick.clone();
            }
            self.close_all(idx, &close_tick, ExitReason::End);
        }
        let ad = self.axis_day;
        let eq = self.mark_equity();
        self.sample(ad, end_ts as f64, eq);
    }

    fn daily_returns_samples(&self) -> Vec<f64> {
        if self.samples.is_empty() || self.cfg.init_equity <= 0.0 {
            return Vec::new();
        }
        let mut last: BTreeMap<i32, f64> = BTreeMap::new();
        for sm in &self.samples {
            last.insert(sm.day, sm.eq);
        }
        let mut out = Vec::new();
        let mut prev = self.cfg.init_equity;
        for (_day, eq) in last {
            if prev > 0.0 && eq > 0.0 {
                out.push(eq / prev - 1.0);
                prev = eq;
            }
        }
        out
    }

    fn result(&self) -> Result {
        let mut res = Result::default();
        res.trades = self.trades.clone();
        res.equity.reserve(self.samples.len());
        res.equity_ts.reserve(self.samples.len());
        for sm in &self.samples {
            res.equity.push(sm.eq);
            res.equity_ts.push(sm.ts);
        }
        let mut bars = 0;
        for sp in &self.syms {
            bars += sp.bars.len() as i32;
        }
        let mdd = max_drawdown(self.cfg.init_equity, &res.equity);
        let daily = self.daily_returns_samples();
        res.init_equity = self.cfg.init_equity;
        res.end_equity = self.mark_equity();
        res.fees = self.fees;
        res.bars = bars;
        res.rejected = self.rejected;
        res.max_dd = mdd;
        res.risk = calc_risk(&daily, mdd);
        res.warnings = self.warns.clone();
        res.symbols = self.codes.clone();
        res
    }

    fn run(&mut self, strategy: &mut dyn Strategy) -> MoonResult<Result> {
        if self.cfg.symbols.is_empty() {
            return Err("moon: empty symbols".to_string());
        }
        if self.cfg.init_equity <= 0.0 {
            return Err("moon: InitEquity must be > 0".to_string());
        }
        if self.cfg.risk_money <= 0.0 && self.cfg.max_lots <= 0.0 {
            return Err("moon: need RiskMoney or MaxLots".to_string());
        }
        if self.cfg.margin_cap_pct <= 0.0 {
            self.cfg.margin_cap_pct = 40.0;
        }
        if self.cfg.fee_mult <= 0.0 {
            self.cfg.fee_mult = 1.0;
        }

        for i in 0..self.cfg.symbols.len() {
            let sc = &mut self.cfg.symbols[i];
            sc.spec.code = lower_trim(&sc.spec.code);
            if sc.spec.code.is_empty() {
                return Err(format!("moon: symbol {}: Spec.Code required", i));
            }
            if sc.bars.is_empty() {
                return Err(format!("moon: {}: empty bars", sc.spec.code));
            }
            if let Err(e) = sc.spec.validate() {
                return Err(format!("moon: {}", e));
            }
        }
        self.cfg
            .symbols
            .sort_by(|a, b| a.spec.code.cmp(&b.spec.code));
        for i in 1..self.cfg.symbols.len() {
            if self.cfg.symbols[i].spec.code == self.cfg.symbols[i - 1].spec.code {
                return Err(format!(
                    "moon: 品种 \"{}\" 重复",
                    self.cfg.symbols[i].spec.code
                ));
            }
        }

        self.cash = self.cfg.init_equity;
        self.span = self.cfg.bar_seconds;
        if self.span <= 0 {
            self.span = 60;
            self.warns.push(
                "BarSeconds<=0：tick 窗口按 60s 回落；若 bar 周期不是 1m，行情窗口与 bar 错位，结果不可信"
                    .to_string(),
            );
        }
        let scs = std::mem::take(&mut self.cfg.symbols);
        for sc in scs {
            let code = sc.spec.code.clone();
            let spec = sc.spec.effective(&sc.contract);
            let idx = self.syms.len();
            self.index.insert(code.clone(), idx);
            self.codes.push(code.clone());
            self.syms.push(PSym {
                code,
                spec,
                bars: sc.bars,
                feed: sc.feed,
                tick_size: sc.tick_size,
                k: -1,
                bar_closed: false,
                closed_k: -1,
                tbuf: Vec::new(),
                ti: 0,
                gbuf: Vec::new(),
                gi: 0,
                gap_origin: 0,
                tail_done: false,
                pending: None,
                book: Book::default(),
                pos: Position::default(),
                pend: Vec::new(),
                cur_px: 0.0,
                last_tick: Tick::default(),
                last_tick_ts: 0,
                tick_use: BookUse::default(),
                bar_had_tick: false,
                tick_seq: 0,
                day: 0,
            });
        }

        loop {
            let first = self.peek_event();
            if !self.fatal.is_empty() {
                return Err(self.fatal.clone());
            }
            let ts = match first {
                Some((_, ev)) => ev.ts,
                None => break,
            };
            let mut closes: Vec<(PEvent, usize)> = Vec::new();
            let mut ticks: Vec<(PEvent, usize)> = Vec::new();
            loop {
                let p = self.peek_event();
                if !self.fatal.is_empty() {
                    return Err(self.fatal.clone());
                }
                let (idx2, ev2) = match p {
                    Some(v) => v,
                    None => break,
                };
                if ev2.ts != ts {
                    break;
                }
                let copy = self.take_event(idx2);
                if copy.is_close {
                    closes.push((copy, idx2));
                } else {
                    ticks.push((copy, idx2));
                }
            }
            for (c, idx) in &closes {
                self.finish_bar(*idx, c.bar_k);
            }
            if !closes.is_empty() {
                let ad = self.axis_day;
                let eq = self.mark_equity();
                self.sample(ad, ts, eq);
            }
            for (c, idx) in &closes {
                let k = c.bar_k;
                let sym_idx = *idx;
                let mut ctx = PortfolioCtx {
                    e: self,
                    sym_idx,
                    k,
                    tick: None,
                    now: 0,
                };
                strategy.on_bar(&mut ctx);
            }
            for (t, idx) in &ticks {
                if !self.fatal.is_empty() {
                    return Err(self.fatal.clone());
                }
                self.handle_tick(*idx, t, strategy);
            }
        }
        self.finish();
        Ok(self.result())
    }
}

impl<'e, 't, 'a> Context for PortfolioCtx<'e, 't, 'a> {
    fn history(&self, n: i32) -> Vec<Bar> {
        let code = self.e.syms[self.sym_idx].code.clone();
        self.history_of(&code, n)
    }

    fn history_of(&self, symbol: &str, n: i32) -> Vec<Bar> {
        if n <= 0 {
            return Vec::new();
        }
        let idx = match self.e.lookup_idx(symbol) {
            Some(i) => i,
            None => return Vec::new(),
        };
        let s = &self.e.syms[idx];
        if s.closed_k < 0 || s.closed_k >= s.bars.len() as i32 {
            return Vec::new();
        }
        let hi = s.closed_k;
        let lo = (hi as i64 - n as i64 + 1).max(0) as usize;
        s.bars[lo..=hi as usize].to_vec()
    }

    fn tick(&self) -> Option<&Tick> {
        self.tick
    }

    fn symbol(&self) -> String {
        self.e.syms[self.sym_idx].code.clone()
    }

    fn symbols(&self) -> Vec<String> {
        self.e.codes.clone()
    }

    fn now(&self) -> i64 {
        if self.now > 0 {
            return self.now;
        }
        let s = &self.e.syms[self.sym_idx];
        if self.k >= 0 && self.k < s.bars.len() as i32 {
            return s.bars[self.k as usize].start;
        }
        if !s.bars.is_empty() {
            return s.bars.last().unwrap().start;
        }
        self.e.cur_ts
    }

    fn position(&self) -> Position {
        self.e.syms[self.sym_idx].pos
    }

    fn position_of(&self, symbol: &str) -> Position {
        match self.e.lookup_idx(symbol) {
            Some(i) => self.e.syms[i].pos,
            None => Position::default(),
        }
    }

    fn working_orders(&self) -> Vec<Order> {
        let s = &self.e.syms[self.sym_idx];
        let mut out = Vec::with_capacity(s.pend.len());
        for o in &s.pend {
            let mut qty = o.qty as i32;
            if o.total > 0.0 {
                qty = o.total as i32;
            }
            out.push(Order {
                id: o.id,
                symbol: s.code.clone(),
                dir: o.dir,
                close: o.kind == OrderKind::Close,
                price: if o.typ == OrderType::Limit {
                    o.limit
                } else {
                    0.0
                },
                qty,
                filled: 0,
                stop: o.stop,
                target: o.target,
                status: ORDER_WORKING.to_string(),
            });
        }
        out
    }

    fn equity(&self) -> f64 {
        self.e.mark_equity()
    }

    fn enter(&mut self, dir: i32, stop: f64, target: f64) -> MoonResult<i64> {
        if dir != 1 && dir != -1 {
            return Err(format!("moon: bad dir {}", dir));
        }
        let o = PendingOrder {
            kind: OrderKind::Open,
            dir: Dir::from_int(dir),
            typ: OrderType::Market,
            stop,
            target,
            ..Default::default()
        };
        self.submit(o)
    }

    fn enter_limit(
        &mut self,
        dir: i32,
        limit_px: f64,
        stop: f64,
        target: f64,
    ) -> MoonResult<i64> {
        if dir != 1 && dir != -1 {
            return Err(format!("moon: bad dir {}", dir));
        }
        if limit_px <= 0.0 {
            return Err("moon: limit price required".to_string());
        }
        let o = PendingOrder {
            kind: OrderKind::Open,
            dir: Dir::from_int(dir),
            typ: OrderType::Limit,
            limit: limit_px,
            stop,
            target,
            ..Default::default()
        };
        self.submit(o)
    }

    fn exit_part(&mut self, frac: f64) -> MoonResult<i64> {
        if frac <= 0.0 || frac > 1.0 {
            return Err("moon: frac must be in (0,1]".to_string());
        }
        let o = PendingOrder {
            kind: OrderKind::Close,
            typ: OrderType::Market,
            frac,
            ..Default::default()
        };
        self.submit(o)
    }

    fn exit_all(&mut self) -> MoonResult<i64> {
        let o = PendingOrder {
            kind: OrderKind::Close,
            typ: OrderType::Market,
            frac: 1.0,
            ..Default::default()
        };
        self.submit(o)
    }

    fn exit_qty(&mut self, dir: i32, qty: i32) -> MoonResult<i64> {
        if dir != 1 && dir != -1 {
            return Err(format!("moon: bad dir {}", dir));
        }
        if qty <= 0 {
            return Err("moon: qty must be > 0".to_string());
        }
        let o = PendingOrder {
            kind: OrderKind::Close,
            dir: Dir::from_int(dir),
            typ: OrderType::Market,
            qty: qty as f64,
            ..Default::default()
        };
        self.submit(o)
    }

    fn cancel(&mut self, id: i64) -> MoonResult<()> {
        for sp in &mut self.e.syms {
            if let Some(pos) = sp.pend.iter().position(|o| o.id == id) {
                sp.pend.remove(pos);
                return Ok(());
            }
        }
        Err(format!("moon: order {} not pending", id))
    }

    fn cancel_all(&mut self) -> i32 {
        let pend = &mut self.e.syms[self.sym_idx].pend;
        let n = pend.len() as i32;
        pend.clear();
        n
    }

    fn set_stops(&mut self, stop: f64, target: f64) {
        let s = &mut self.e.syms[self.sym_idx];
        for dir in [1, -1] {
            for l in s.book.slice_mut(dir) {
                l.stop = stop;
                l.target = target;
            }
        }
    }

    fn signal(&mut self, message: &str) {
        if !self.e.cfg.verbose {
            return;
        }
        println!("[signal] {}", message);
    }

    fn log(&mut self, message: &str) {
        if !self.e.cfg.verbose {
            return;
        }
        println!("{}", message);
    }

    fn tick_size(&self) -> f64 {
        self.e.syms[self.sym_idx].tick_size
    }
}

impl<'e, 't, 'a> PortfolioCtx<'e, 't, 'a> {
    fn submit(&mut self, mut o: PendingOrder) -> MoonResult<i64> {
        let idx = self.sym_idx;
        if o.kind == OrderKind::Open {
            if o.stop <= 0.0 {
                return Err("moon: stop required (need it to size the position)".to_string());
            }
            let mut px = 0.0;
            if let Some(t) = self.tick {
                px = t.last;
            } else if self.k >= 0 && self.k < self.e.syms[idx].bars.len() as i32 {
                px = self.e.syms[idx].bars[self.k as usize].close;
            } else if !self.e.syms[idx].bars.is_empty() {
                px = self.e.syms[idx].bars.last().unwrap().close;
            }
            if o.typ == OrderType::Limit {
                px = o.limit;
            }
            if o.dir == Dir::Long && o.stop >= px {
                return Err(format!(
                    "moon: long stop {} must be below price {}",
                    o.stop, px
                ));
            }
            if o.dir == Dir::Short && o.stop <= px {
                return Err(format!(
                    "moon: short stop {} must be above price {}",
                    o.stop, px
                ));
            }
            if o.target > 0.0
                && ((o.dir == Dir::Long && o.target <= px)
                    || (o.dir == Dir::Short && o.target >= px))
            {
                return Err(format!(
                    "moon: target {} on wrong side of price {}",
                    o.target, px
                ));
            }
        }
        if self.e.syms[idx].pend.len() >= MAX_PENDING_ORDERS {
            return Err(format!(
                "moon: {} 待成交委托超过 {} 张",
                self.e.syms[idx].code, MAX_PENDING_ORDERS
            ));
        }
        self.e.next_ord_id += 1;
        let id = self.e.next_ord_id;
        o.id = id;
        self.e.syms[idx].pend.push(o);
        Ok(id)
    }
}

pub fn run_portfolio(strategy: &mut dyn Strategy, cfg: PortfolioConfig) -> MoonResult<Result> {
    let mut engine = PortfolioEngine::new(cfg);
    engine.run(strategy)
}
