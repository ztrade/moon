use crate::calendar::{flat_window, parse_trading_day, trading_day};
use crate::context::Context;
use crate::spec::Spec;
use crate::stats::{
    calc_risk, daily_returns, max_drawdown, DailyCross, DailyReturnsEnd, RiskStats,
};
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

#[derive(Clone, Copy, PartialEq, Eq)]
enum OrderType {
    Market,
    Limit,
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

impl Default for OrderKind {
    fn default() -> Self {
        OrderKind::None
    }
}

impl Default for OrderType {
    fn default() -> Self {
        OrderType::Market
    }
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

fn equal_fold_trim(a: &str, b: &str) -> bool {
    let ta = a.trim();
    let tb = b.trim();
    ta.len() == tb.len() && ta.eq_ignore_ascii_case(tb)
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

pub struct Config<'a> {
    pub spec: Spec,
    pub bars: Vec<Bar>,
    pub init_equity: f64,
    pub risk_money: f64,
    pub max_lots: f64,
    pub margin_cap_pct: f64,
    pub fee_mult: f64,
    pub flat_before: i32,
    pub target_frac: f64,
    pub feed: &'a dyn TickFeed,
    pub bar_seconds: i64,
    pub from: i64,
    pub to: i64,
    pub verbose: bool,
    pub tag: String,
    pub contract: String,
    pub tick_size: f64,
}

impl<'a> Config<'a> {
    pub fn new(spec: Spec, bars: Vec<Bar>, feed: &'a dyn TickFeed) -> Self {
        Config {
            spec,
            bars,
            init_equity: 0.0,
            risk_money: 0.0,
            max_lots: 0.0,
            margin_cap_pct: 0.0,
            fee_mult: 0.0,
            flat_before: 0,
            target_frac: 0.0,
            feed,
            bar_seconds: 0,
            from: 0,
            to: 0,
            verbose: false,
            tag: String::new(),
            contract: String::new(),
            tick_size: 0.0,
        }
    }
}

#[derive(Clone, Debug, Default)]
pub struct Result {
    pub trades: Vec<Trade>,
    pub equity: Vec<f64>,
    pub equity_ts: Vec<i64>,
    pub init_equity: f64,
    pub end_equity: f64,
    pub fees: f64,
    pub bars: i32,
    pub rejected: i32,
    pub max_dd: f64,
    pub risk: RiskStats,
    pub warnings: Vec<String>,
    pub symbols: Vec<String>,
}

struct Engine<'a> {
    cfg: Config<'a>,
    spec: Spec,
    book: Book,
    pos: Position,
    cash: f64,
    tbuf: Vec<Tick>,
    ti: usize,
    tk: i32,
    gbuf: Vec<Tick>,
    gi: usize,
    gap_origin: i64,
    tail_done: bool,
    last_tick_ts: i64,
    last_tick: Tick,
    tail_cross: Vec<DailyCross>,
    in_gap: bool,
    pend: Vec<PendingOrder>,
    fatal: String,
    tick_seq: i64,
    next_lot_id: i64,
    cur_px: f64,
    cur_day: i32,
    tick_use: BookUse,
    bar_had_tick: bool,
    next_ord_id: i64,

    trades: Vec<Trade>,
    seq: i32,
    fees: f64,
    rejected: i32,
    equity: Vec<f64>,
    warns: Vec<String>,

    tick_bar: i32,
    tick_loaded: bool,
    tick_cache: Vec<Tick>,
    cur_ts: i64,
}

struct EngineCtx<'e, 't, 'a> {
    e: &'e mut Engine<'a>,
    k: i32,
    tick: Option<&'t Tick>,
    bar: bool,
    now: i64,
}

impl<'a> Engine<'a> {
    fn new(cfg: Config<'a>) -> Self {
        let spec = cfg.spec.effective(&cfg.contract);
        let cash = cfg.init_equity;
        Engine {
            cfg,
            spec,
            book: Book::default(),
            pos: Position::default(),
            cash,
            tbuf: Vec::new(),
            ti: 0,
            tk: -1,
            gbuf: Vec::new(),
            gi: 0,
            gap_origin: 0,
            tail_done: false,
            last_tick_ts: 0,
            last_tick: Tick::default(),
            tail_cross: Vec::new(),
            in_gap: false,
            pend: Vec::new(),
            fatal: String::new(),
            tick_seq: 0,
            next_lot_id: 0,
            cur_px: 0.0,
            cur_day: 0,
            tick_use: BookUse::default(),
            bar_had_tick: false,
            next_ord_id: 0,
            trades: Vec::new(),
            seq: 0,
            fees: 0.0,
            rejected: 0,
            equity: Vec::new(),
            warns: Vec::new(),
            tick_bar: 0,
            tick_loaded: false,
            tick_cache: Vec::new(),
            cur_ts: 0,
        }
    }

    fn bar_span(&self) -> i64 {
        if self.cfg.bar_seconds > 0 {
            self.cfg.bar_seconds
        } else {
            60
        }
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

    fn ticks_of_range(&mut self, from: i64, to: i64) -> Vec<Tick> {
        let res = self.cfg.feed.ticks(from, to);
        match res {
            Ok(v) => v,
            Err(e) => {
                if self.fatal.is_empty() {
                    self.fatal = format!("moon: tick feed @{}: {}", from, e);
                }
                Vec::new()
            }
        }
    }

    fn ticks_of(&mut self, k: i32) -> Vec<Tick> {
        if self.tick_loaded && self.tick_bar == k {
            return self.tick_cache.clone();
        }
        let start = self.cfg.bars[k as usize].start;
        let (from, to) = self.clamp_range(start, start + self.bar_span());
        let mut out = Vec::new();
        if to > from {
            out = self.ticks_of_range(from, to);
        }
        self.tick_bar = k;
        self.tick_loaded = true;
        self.tick_cache = out.clone();
        out
    }

    fn tick_now(&self, ts: i64) -> i64 {
        if !self.in_gap {
            return 0;
        }
        let d = ts - self.gap_origin;
        let m = d.rem_euclid(self.bar_span());
        ts - m
    }

    fn now_ts(&self, k: i32) -> i64 {
        if self.cur_ts > 0 {
            return self.cur_ts;
        }
        if k >= 0 && k < self.cfg.bars.len() as i32 {
            return self.cfg.bars[k as usize].start;
        }
        if self.cfg.bars.is_empty() {
            0
        } else {
            self.cfg.bars.last().unwrap().start
        }
    }

    fn day_of(&self, k: i32) -> i32 {
        if self.cur_day != 0 {
            return self.cur_day;
        }
        if k >= 0
            && k < self.cfg.bars.len() as i32
            && self.cfg.bars[k as usize].trading_day != 0
        {
            return self.cfg.bars[k as usize].trading_day;
        }
        trading_day(self.now_ts(k))
    }

    fn fee(&self, px: f64, lots: f64, is_open: bool, is_close_today: bool) -> f64 {
        let s = &self.spec;
        let mut rate = s.fee_open;
        if !is_open {
            rate = s.fee_close;
            if is_close_today {
                rate = s.fee_today;
            }
        }
        let f = if s.fee_by_money {
            px * lots * rate / 10000.0
        } else {
            lots * rate
        };
        f * self.cfg.fee_mult
    }

    fn equity_at(&self, px: f64) -> f64 {
        self.cash + self.book.unrealized(px)
    }

    fn mark_equity(&self, k: i32) -> f64 {
        if k < 0 || k >= self.cfg.bars.len() as i32 {
            return self.cash;
        }
        self.equity_at(self.cfg.bars[k as usize].close)
    }

    fn used_margin(&self, px: f64) -> f64 {
        let mut px = px;
        if px <= 0.0 {
            px = self.cur_px;
        }
        if px <= 0.0 {
            return 0.0;
        }
        let total = self.book.lots(1) + self.book.lots(-1);
        self.spec.margin_per_lot(px) * total
    }

    fn max_lots_by_margin(&self, px: f64) -> f64 {
        let mpl = self.spec.margin_per_lot(px);
        if mpl <= 0.0 {
            return f64::INFINITY;
        }
        let avail = self.equity_at(self.cur_px) * self.cfg.margin_cap_pct / 100.0
            - self.used_margin(self.cur_px);
        if avail < mpl {
            return 0.0;
        }
        (avail / mpl).floor()
    }

    fn calc_lots(
        &self,
        _k: i32,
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
        let mpl = self.spec.margin_per_lot(mpl_px);
        if mpl > 0.0 {
            let avail = self.equity_at(mkt_px) * self.cfg.margin_cap_pct / 100.0
                - self.used_margin(mkt_px);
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

    fn refresh_pos(&mut self) {
        self.pos = self.book.pos();
    }

    fn fill_dir(&mut self, t: &Tick, dir: i32, lots: f64) -> f64 {
        if dir > 0 {
            eat_book_use(&t.bids, lots, t.last, Some(&mut self.tick_use.bid))
        } else {
            eat_book_use(&t.asks, lots, t.last, Some(&mut self.tick_use.ask))
        }
    }

    fn do_enter(
        &mut self,
        k: i32,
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
        if (dir == Dir::Long && stop >= px) || (dir == Dir::Short && stop <= px) {
            self.rejected += 1;
            self.warns
                .push("enter rejected: stop on wrong side of fill".to_string());
            return false;
        }
        if target > 0.0
            && ((dir == Dir::Long && target <= px) || (dir == Dir::Short && target >= px))
        {
            self.rejected += 1;
            self.warns
                .push("enter rejected: target on wrong side of fill".to_string());
            return false;
        }
        let fee_open = self.fee(px, lots, true, false);
        self.cash -= fee_open;
        self.fees += fee_open;
        self.next_lot_id += 1;
        let l = Lot {
            id: self.next_lot_id,
            dir: dir.to_int(),
            lots,
            entry_px: px,
            entry_ts: self.now_ts(k),
            born: self.tick_seq,
            stop,
            target,
            risk,
            fee_open,
            opened_day: self.day_of(k),
        };
        self.book.add(l);
        self.refresh_pos();
        true
    }

    fn exec_orders(&mut self, k: i32, t: &Tick) {
        let pend = std::mem::take(&mut self.pend);
        let mut keep = Vec::with_capacity(pend.len());
        for mut o in pend {
            let r = self.fill_order(k, t, &mut o);
            if r == FillResult::Wait {
                keep.push(o);
            }
        }
        self.pend = keep;
    }

    fn fill_order(&mut self, k: i32, t: &Tick, o: &mut PendingOrder) -> FillResult {
        if o.kind == OrderKind::Open {
            if self.cfg.flat_before > 0
                && flat_window(t.ts as i64, &self.spec, self.cfg.flat_before)
            {
                self.warns.push(format!(
                    "order {} dropped: open blocked by flat window",
                    o.id
                ));
                return FillResult::Drop;
            }
        } else if self.book.empty() {
            return FillResult::Drop;
        }

        if o.kind == OrderKind::Close {
            if o.qty > 0.0 {
                let dir = o.dir.to_int();
                if dir != 1 && dir != -1 {
                    return FillResult::Drop;
                }
                let n = (o.qty.min(self.book.lots(dir)) + 1e-9).floor();
                if n < 1.0 {
                    return FillResult::Drop;
                }
                self.close_lots(k, t, dir, n, ExitReason::Signal);
                return FillResult::Done;
            }
            let mut done = false;
            for dir in [1, -1] {
                let n = self.part_lots(dir, o.frac);
                if n >= 1.0 {
                    self.close_lots(k, t, dir, n, ExitReason::Signal);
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
            o.total = self.calc_lots(k, o.limit, mkt, o.limit, o.stop);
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
            let cap = self.max_lots_by_margin(mpl_px);
            if lots > cap {
                if cap < 1.0 {
                    return FillResult::Wait;
                }
                lots = cap;
            }
            saved_use = self.tick_use;
            let (p, f, good) = fill_price(o, t, lots, &mut self.tick_use);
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
                let mut probe = self.tick_use;
                lots = self.calc_lots(k, est_px, est_px, est_px, o.stop);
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
            saved_use = self.tick_use;
            let (p, f, good) = fill_price(o, t, lots, &mut self.tick_use);
            px = p;
            filled = f;
            ok = good;
            if !ok || px <= 0.0 || filled < 1.0 {
                return FillResult::Wait;
            }
        }
        lots = filled;

        if !self.do_enter(k, px, o.dir, o.stop, o.target, lots) {
            self.tick_use = saved_use;
            return FillResult::Drop;
        }
        if lots + 1e-9 < o.total {
            o.total -= lots;
            return FillResult::Wait;
        }
        FillResult::Done
    }

    fn check_exit_tick(&mut self, k: i32, t: &Tick) {
        if self.book.empty() {
            return;
        }
        if self.cfg.flat_before > 0
            && flat_window(self.cur_ts, &self.spec, self.cfg.flat_before)
        {
            self.close_all(k, t, ExitReason::Flat);
            return;
        }
        self.exit_stops(k, t);
        self.exit_targets(k, t);
    }

    fn exit_stops(&mut self, k: i32, t: &Tick) {
        let mut n = 0;
        for dir in [1, -1] {
            let sl = std::mem::take(self.book.slice_mut(dir));
            let tick_seq = self.tick_seq;
            let mut kept = Vec::with_capacity(sl.len());
            for l in sl {
                if l.born == tick_seq {
                    kept.push(l);
                    continue;
                }
                if stop_hit_for(&l, t.last) {
                    let px = self.fill_dir(t, dir, l.lots);
                    self.book_trade(k, t, &l, px, ExitReason::Stop);
                    n += 1;
                    continue;
                }
                kept.push(l);
            }
            *self.book.slice_mut(dir) = kept;
        }
        if n > 0 {
            self.refresh_pos();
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

    fn exit_targets(&mut self, k: i32, t: &Tick) {
        let mut n = 0;
        for dir in [1, -1] {
            let mut sl = std::mem::take(self.book.slice_mut(dir));
            let tick_seq = self.tick_seq;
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
                    self.book_trade(k, t, &l, target, ExitReason::Target);
                    n += 1;
                    continue;
                }
                let mut part = sl[i].clone();
                part.lots = want;
                part.fee_open = sl[i].fee_open * (want / sl[i].lots);
                let target = sl[i].target;
                self.book_trade(k, t, &part, target, ExitReason::Target);
                sl[i].lots -= want;
                sl[i].fee_open -= part.fee_open;
                sl[i].target = 0.0;
                n += 1;
                i += 1;
            }
            *self.book.slice_mut(dir) = sl;
        }
        if n > 0 {
            self.refresh_pos();
        }
    }

    fn bar_touches_flat(&self, k: i32) -> bool {
        let b = &self.cfg.bars[k as usize];
        let span = self.bar_span();
        let mut t = b.start;
        while t < b.start + span {
            if flat_window(t, &self.spec, self.cfg.flat_before) {
                return true;
            }
            t += 60;
        }
        false
    }

    fn exit_on_bar_gap(&mut self, k: i32) {
        let b = self.cfg.bars[k as usize].clone();
        if !valid_ohlc(&b) {
            self.warns.push(format!(
                "bar {} 无 tick 且 OHLC 非法，跳过缺口兜底出场",
                b.start
            ));
            return;
        }
        self.cur_ts = b.start + self.bar_span();
        self.cur_px = b.close;

        if self.cfg.flat_before > 0 && self.bar_touches_flat(k) {
            let mut gap_close = Tick::default();
            gap_close.last = b.close;
            self.close_all(k, &gap_close, ExitReason::Flat);
            self.warns.push(format!(
                "bar {} 无 tick，强平回退到 bar 收盘价",
                b.start
            ));
            return;
        }

        for dir in [1, -1] {
            let sl = std::mem::take(self.book.slice_mut(dir));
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
                self.book_trade(k, &tk, &l, px, ExitReason::Stop);
            }
            *self.book.slice_mut(dir) = kept;
        }
        self.refresh_pos();

        for dir in [1, -1] {
            let mut sl = std::mem::take(self.book.slice_mut(dir));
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
                    self.book_trade(k, &tk, &l, target, ExitReason::Target);
                    continue;
                }
                let mut part = sl[i].clone();
                part.lots = want;
                part.fee_open = sl[i].fee_open * (want / sl[i].lots);
                self.book_trade(k, &tk, &part, target, ExitReason::Target);
                sl[i].lots -= want;
                sl[i].fee_open -= part.fee_open;
                sl[i].target = 0.0;
                i += 1;
            }
            *self.book.slice_mut(dir) = sl;
        }
        self.refresh_pos();
        self.warns.push(format!(
            "bar {} 无 tick，出场判定回退到 bar 高低价",
            b.start
        ));
    }

    fn close_all(&mut self, k: i32, t: &Tick, reason: ExitReason) {
        for dir in [1, -1] {
            let lots = self.book.lots(dir);
            self.close_lots(k, t, dir, lots, reason);
        }
    }

    fn close_lots(&mut self, k: i32, t: &Tick, dir: i32, lots: f64, reason: ExitReason) {
        let lots = (lots + 1e-9).floor();
        if lots < 1.0 {
            return;
        }
        let taken = self.book.take(dir, lots);
        for l in taken {
            let px = self.fill_dir(t, dir, l.lots);
            self.book_trade(k, t, &l, px, reason);
        }
        self.refresh_pos();
    }

    fn part_lots(&self, dir: i32, frac: f64) -> f64 {
        let total = self.book.lots(dir);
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

    fn book_trade(
        &mut self,
        k: i32,
        _t: &Tick,
        l: &Lot,
        px: f64,
        reason: ExitReason,
    ) {
        let leg_fee = self.fee(px, l.lots, false, self.day_of(k) == l.opened_day);
        self.cash += (px - l.entry_px) * l.dir as f64 * l.lots - leg_fee;
        self.fees += leg_fee;
        self.seq += 1;
        let mut r = 0.0;
        if l.risk > 1e-12 {
            r = (px - l.entry_px) / l.risk * l.dir as f64;
        }
        let tr = Trade {
            tag: self.cfg.tag.clone(),
            symbol: self.spec.code.clone(),
            seq: self.seq,
            dir: Dir::from_int(l.dir),
            entry_ts: l.entry_ts,
            exit_ts: self.now_ts(k),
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

    fn next_tick(&mut self, strategy: &mut dyn Strategy) -> Option<(Tick, i32)> {
        loop {
            if !self.fatal.is_empty() {
                return None;
            }
            if self.gi < self.gbuf.len() {
                let t = self.gbuf[self.gi].clone();
                self.gi += 1;
                self.in_gap = true;
                return Some((t, self.tk));
            }
            self.in_gap = false;
            if self.ti < self.tbuf.len() {
                let t = self.tbuf[self.ti].clone();
                self.ti += 1;
                return Some((t, self.tk));
            }
            if self.tk >= 0 && self.tk < self.cfg.bars.len() as i32 {
                let tk = self.tk;
                self.close_bar(tk, strategy);
            }
            self.tk += 1;
            if self.tk >= self.cfg.bars.len() as i32 {
                if !self.tail_done {
                    self.tail_done = true;
                    if self.fatal.is_empty() && self.cfg.to > 0 {
                        let origin = self.cfg.bars.last().unwrap().start + self.bar_span();
                        let (from, to) = self.clamp_range(origin, self.cfg.to);
                        if to > from {
                            self.gbuf = self.ticks_of_range(from, to);
                            self.gi = 0;
                            self.gap_origin = origin;
                            continue;
                        }
                    }
                }
                return None;
            }
            let tk = self.tk;
            self.tbuf = self.ticks_of(tk);
            self.ti = 0;
            self.gbuf.clear();
            self.gi = 0;
            if self.fatal.is_empty() {
                if self.tk > 0 {
                    let origin =
                        self.cfg.bars[(self.tk - 1) as usize].start + self.bar_span();
                    let start = self.cfg.bars[self.tk as usize].start;
                    let (from, to) = self.clamp_range(origin, start);
                    if to > from {
                        self.gbuf = self.ticks_of_range(from, to);
                        self.gap_origin = origin;
                    }
                } else if self.cfg.from > 0 {
                    let start0 = self.cfg.bars[0].start;
                    let (from, to) = self.clamp_range(self.cfg.from, start0);
                    if to > from {
                        self.gbuf = self.ticks_of_range(from, to);
                        self.gap_origin = start0;
                    }
                }
            }
        }
    }

    fn handle_tick(&mut self, t: &Tick, k: i32, strategy: &mut dyn Strategy) {
        if self.cur_day != 0 {
            let mut d = 0;
            if !t.trading_day.is_empty() {
                d = parse_trading_day(&t.trading_day);
            }
            if d == 0 {
                d = trading_day(t.ts as i64);
            }
            if d != self.cur_day && self.cur_px > 0.0 {
                if k >= self.cfg.bars.len() as i32 {
                    let eq = self.equity_at(self.cur_px);
                    self.tail_cross.push(DailyCross {
                        day: self.cur_day,
                        equity: eq,
                    });
                }
            }
        }
        self.cur_ts = t.ts as i64;
        self.cur_px = t.last;
        if !t.trading_day.is_empty() {
            self.cur_day = parse_trading_day(&t.trading_day);
        }
        if self.cur_day == 0 {
            self.cur_day = trading_day(t.ts as i64);
        }
        if !self.in_gap {
            self.bar_had_tick = true;
        }
        self.tick_use = BookUse::default();
        self.tick_seq += 1;
        self.exec_orders(k, t);
        self.check_exit_tick(k, t);
        let cb_now = self.tick_now(t.ts as i64);
        {
            let mut ctx = EngineCtx {
                e: self,
                k,
                tick: Some(t),
                bar: false,
                now: cb_now,
            };
            strategy.on_tick(&mut ctx);
        }
        self.last_tick_ts = t.ts as i64;
        self.last_tick = t.clone();
        self.cur_ts = 0;
    }

    fn close_bar(&mut self, k: i32, strategy: &mut dyn Strategy) {
        self.cur_ts = 0;
        self.cur_day = 0;
        self.cur_px = self.cfg.bars[k as usize].close;
        if !self.bar_had_tick && !self.book.empty() {
            self.exit_on_bar_gap(k);
        }
        self.bar_had_tick = false;
        let eq = self.mark_equity(k);
        self.equity[k as usize] = eq;
        {
            let mut ctx = EngineCtx {
                e: self,
                k,
                tick: None,
                bar: true,
                now: 0,
            };
            strategy.on_bar(&mut ctx);
        }
    }

    fn run(&mut self, strategy: &mut dyn Strategy) -> MoonResult<Result> {
        let nb = self.cfg.bars.len();
        self.equity = vec![0.0; nb];
        if self.cfg.bar_seconds <= 0 {
            self.warns.push(
                "BarSeconds<=0：tick 窗口按 60s 回落；若 bar 周期不是 1m，行情窗口与 bar 错位，结果不可信"
                    .to_string(),
            );
        }
        loop {
            let next = self.next_tick(strategy);
            if !self.fatal.is_empty() {
                return Err(self.fatal.clone());
            }
            let (t, k) = match next {
                Some(v) => v,
                None => break,
            };
            self.handle_tick(&t, k, strategy);
        }
        let last = nb as i32 - 1;
        let b_last = self.cfg.bars[last as usize].clone();
        self.cur_ts = b_last.start + self.bar_span();
        if self.cfg.to > 0 {
            self.cur_ts = self.cfg.to;
        } else if self.last_tick_ts > self.cur_ts {
            self.cur_ts = self.last_tick_ts;
        }
        if self.cur_px <= 0.0 {
            self.cur_px = self.cfg.bars[last as usize].close;
        }

        let mut close_tick = Tick::default();
        close_tick.last = self.cur_px;
        if self.last_tick.last > 0.0 && self.last_tick_ts >= b_last.start {
            close_tick = self.last_tick.clone();
        }
        if !self.book.empty() {
            self.close_all(last, &close_tick, ExitReason::End);
        }

        let last_bar_eq = *self.equity.last().unwrap_or(&0.0);
        let eq_last = self.mark_equity(last);
        if let Some(v) = self.equity.last_mut() {
            *v = eq_last;
        }

        let mdd = max_drawdown(self.cfg.init_equity, &self.equity);
        let mut end = DailyReturnsEnd::default();
        end.crosses = self.tail_cross.clone();
        end.last_bar_equity = last_bar_eq;
        if self.cur_day != 0 {
            end.day = self.cur_day;
        }
        let daily = daily_returns(&self.cfg.bars, &self.equity, self.cfg.init_equity, &end);

        if self.cfg.verbose {
            println!(
                "DBG run: bars={} ticks={} rejected={} trades={} pend={}",
                self.cfg.bars.len(),
                self.tick_seq,
                self.rejected,
                self.trades.len(),
                self.pend.len()
            );
        }

        let res = Result {
            trades: std::mem::take(&mut self.trades),
            equity: std::mem::take(&mut self.equity),
            equity_ts: Vec::new(),
            init_equity: self.cfg.init_equity,
            end_equity: self.mark_equity(last),
            fees: self.fees,
            bars: nb as i32,
            rejected: self.rejected,
            max_dd: mdd,
            risk: calc_risk(&daily, mdd),
            warnings: std::mem::take(&mut self.warns),
            symbols: vec![self.spec.code.clone()],
        };
        Ok(res)
    }
}

impl<'e, 't, 'a> Context for EngineCtx<'e, 't, 'a> {
    fn history(&self, n: i32) -> Vec<Bar> {
        if n <= 0 {
            return Vec::new();
        }
        let mut hi = self.k;
        if !self.bar {
            hi = self.k - 1;
        }
        if hi < 0 {
            return Vec::new();
        }
        let nbars = self.e.cfg.bars.len() as i32;
        if hi >= nbars {
            hi = nbars - 1;
        }
        if hi < 0 {
            return Vec::new();
        }
        let lo = (hi as i64 - n as i64 + 1).max(0) as usize;
        self.e.cfg.bars[lo..=hi as usize].to_vec()
    }

    fn history_of(&self, symbol: &str, n: i32) -> Vec<Bar> {
        if !equal_fold_trim(symbol, &self.e.spec.code) {
            return Vec::new();
        }
        self.history(n)
    }

    fn tick(&self) -> Option<&Tick> {
        self.tick
    }

    fn symbol(&self) -> String {
        self.e.spec.code.clone()
    }

    fn symbols(&self) -> Vec<String> {
        vec![self.e.spec.code.clone()]
    }

    fn now(&self) -> i64 {
        if self.now > 0 {
            return self.now;
        }
        if self.k >= 0 && self.k < self.e.cfg.bars.len() as i32 {
            return self.e.cfg.bars[self.k as usize].start;
        }
        self.e.cur_ts
    }

    fn position(&self) -> Position {
        self.e.pos
    }

    fn position_of(&self, symbol: &str) -> Position {
        if !equal_fold_trim(symbol, &self.e.spec.code) {
            return Position::default();
        }
        self.e.pos
    }

    fn working_orders(&self) -> Vec<Order> {
        let mut out = Vec::with_capacity(self.e.pend.len());
        for o in &self.e.pend {
            let mut qty = o.qty as i32;
            if o.total > 0.0 {
                qty = o.total as i32;
            }
            out.push(Order {
                id: o.id,
                symbol: self.e.spec.code.clone(),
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
        if let Some(t) = self.tick {
            return self.e.equity_at(t.last);
        }
        self.e.mark_equity(self.k)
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
        if let Some(pos) = self.e.pend.iter().position(|o| o.id == id) {
            self.e.pend.remove(pos);
            return Ok(());
        }
        Err(format!("moon: order {} not pending", id))
    }

    fn cancel_all(&mut self) -> i32 {
        let n = self.e.pend.len() as i32;
        self.e.pend.clear();
        n
    }

    fn set_stops(&mut self, stop: f64, target: f64) {
        for dir in [1, -1] {
            for l in self.e.book.slice_mut(dir) {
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
        self.e.cfg.tick_size
    }
}

impl<'e, 't, 'a> EngineCtx<'e, 't, 'a> {
    fn submit(&mut self, mut o: PendingOrder) -> MoonResult<i64> {
        if o.kind == OrderKind::Open {
            if o.stop <= 0.0 {
                return Err("moon: stop required (need it to size the position)".to_string());
            }
            let mut px = 0.0;
            if let Some(t) = self.tick {
                px = t.last;
            } else if self.k >= 0 && self.k < self.e.cfg.bars.len() as i32 {
                px = self.e.cfg.bars[self.k as usize].close;
            } else if !self.e.cfg.bars.is_empty() {
                px = self.e.cfg.bars.last().unwrap().close;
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
        if self.e.pend.len() >= MAX_PENDING_ORDERS {
            return Err(format!(
                "moon: 待成交委托超过 {} 张",
                MAX_PENDING_ORDERS
            ));
        }
        self.e.next_ord_id += 1;
        let id = self.e.next_ord_id;
        o.id = id;
        self.e.pend.push(o);
        Ok(id)
    }
}

pub fn run(strategy: &mut dyn Strategy, mut cfg: Config) -> MoonResult<Result> {
    if cfg.bars.is_empty() {
        return Err("moon: empty bars".to_string());
    }
    if cfg.init_equity <= 0.0 {
        return Err("moon: InitEquity must be > 0".to_string());
    }
    if cfg.risk_money <= 0.0 && cfg.max_lots <= 0.0 {
        return Err("moon: need RiskMoney or MaxLots".to_string());
    }
    if cfg.margin_cap_pct <= 0.0 {
        cfg.margin_cap_pct = 40.0;
    }
    if cfg.fee_mult <= 0.0 {
        cfg.fee_mult = 1.0;
    }
    if cfg.spec.code.is_empty() {
        return Err("moon: Spec.Code required".to_string());
    }
    cfg.spec.validate().map_err(|e| format!("moon: {}", e))?;

    let mut engine = Engine::new(cfg);
    engine.run(strategy)
}
