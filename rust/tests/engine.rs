use std::cell::{Cell, RefCell};
use std::rc::Rc;

use moon::backtest;
use moon::portfolio;
use moon::*;

fn ts(text: &str) -> i64 {
    parse_cst_datetime(text).unwrap()
}

fn lv(px: f64, vol: f64) -> [Level; BOOK_LEVELS] {
    let mut out = [Level::default(); BOOK_LEVELS];
    out[0] = Level { px, vol };
    out
}

fn mk_tick(ts_sec: f64, last: f64, bids: [Level; BOOK_LEVELS], asks: [Level; BOOK_LEVELS], day: &str) -> Tick {
    let mut t = Tick::default();
    t.ts = ts_sec;
    t.last = last;
    t.bids = bids;
    t.asks = asks;
    t.trading_day = day.into();
    t
}

fn mk_bars(rows: &[(f64, f64, f64, f64, f64)]) -> Vec<Bar> {
    let base = ts("2026-12-09 10:00");
    rows.iter()
        .enumerate()
        .map(|(i, r)| Bar {
            start: base + i as i64 * 60,
            trading_day: 0,
            open: r.0,
            high: r.1,
            low: r.2,
            close: r.3,
            volume: r.4,
        })
        .collect()
}

fn tick_bars() -> Vec<Bar> {
    vec![
        Bar { start: ts("2026-12-09 10:00"), trading_day: 0, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
        Bar { start: ts("2026-12-09 10:01"), trading_day: 0, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
        Bar { start: ts("2026-12-09 10:02"), trading_day: 0, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
    ]
}

struct MockFeed {
    all: Vec<Tick>,
    calls: Cell<i32>,
}

impl MockFeed {
    fn new(all: Vec<Tick>) -> Self {
        Self { all, calls: Cell::new(0) }
    }
}

impl TickFeed for MockFeed {
    fn ticks(&self, from: i64, to: i64) -> MoonResult<Vec<Tick>> {
        self.calls.set(self.calls.get() + 1);
        let mut out: Vec<Tick> = self
            .all
            .iter()
            .filter(|t| {
                let ti = t.ts as i64;
                ti >= from && ti < to
            })
            .cloned()
            .collect();
        out.sort_by(|a, b| a.ts.partial_cmp(&b.ts).unwrap());
        Ok(out)
    }
}

struct FailFeed;
impl TickFeed for FailFeed {
    fn ticks(&self, _from: i64, _to: i64) -> MoonResult<Vec<Tick>> {
        Err("feed down".into())
    }
}

fn auto_feed(bars: &[Bar]) -> MockFeed {
    let mut all = Vec::new();
    for b in bars {
        let pxs = [b.open, b.low, b.high, b.close];
        for (i, px) in pxs.iter().enumerate() {
            let day = if b.trading_day != 0 { b.trading_day.to_string() } else { String::new() };
            all.push(mk_tick(
                b.start as f64 + i as f64 * 15.0,
                *px,
                lv(*px, 1e6),
                lv(*px, 1e6),
                &day,
            ));
        }
    }
    MockFeed::new(all)
}

fn base_cfg<'a>(bars: Vec<Bar>, feed: &'a dyn TickFeed) -> backtest::Config<'a> {
    let spec = lookup_spec("eb").unwrap();
    let mut cfg = backtest::Config::new(spec, bars, feed);
    cfg.init_equity = 100000.0;
    cfg.risk_money = 1000.0;
    cfg.margin_cap_pct = 90.0;
    cfg.fee_mult = 1.0;
    cfg.target_frac = 1.0;
    cfg.bar_seconds = 60;
    cfg
}

struct TestStrategy {
    bar_fn: Box<dyn FnMut(i32, &mut dyn Context)>,
    tick_fn: Option<Box<dyn FnMut(&mut dyn Context)>>,
    n: i32,
}

impl TestStrategy {
    fn new<F: FnMut(i32, &mut dyn Context) + 'static>(f: F) -> Self {
        Self { bar_fn: Box::new(f), tick_fn: None, n: 0 }
    }
    #[allow(dead_code)]
    fn with_tick<F: FnMut(i32, &mut dyn Context) + 'static, G: FnMut(&mut dyn Context) + 'static>(f: F, tf: G) -> Self {
        Self { bar_fn: Box::new(f), tick_fn: Some(Box::new(tf)), n: 0 }
    }
}

impl Strategy for TestStrategy {
    fn name(&self) -> String { "test".into() }
    fn init(&mut self, _p: &Params) -> MoonResult<()> { Ok(()) }
    fn on_tick(&mut self, ctx: &mut dyn Context) {
        if let Some(f) = self.tick_fn.as_mut() {
            f(ctx);
        }
    }
    fn on_bar(&mut self, ctx: &mut dyn Context) {
        (self.bar_fn)(self.n, ctx);
        self.n += 1;
    }
}

fn run_or_fail(strategy: &mut dyn Strategy, cfg: backtest::Config) -> backtest::Result {
    backtest::run(strategy, cfg).expect("run failed")
}

fn run_portfolio_or_fail(strategy: &mut dyn Strategy, cfg: portfolio::PortfolioConfig) -> backtest::Result {
    portfolio::run_portfolio(strategy, cfg).expect("run_portfolio failed")
}

fn approx(a: f64, b: f64, eps: f64) -> bool {
    (a - b).abs() <= eps
}

#[test]
fn test_enter_at_next_open_stop_target() {
    let bars = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (102.0, 103.0, 101.0, 102.0, 1.0),
        (103.0, 104.0, 102.0, 103.0, 1.0),
        (103.0, 104.0, 102.0, 103.0, 1.0),
    ]);
    let feed = auto_feed(&bars);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            assert!(c.enter(1, 95.0, 0.0).is_ok());
        }
    });
    let cfg = base_cfg(bars.clone(), &feed);
    let res = run_or_fail(&mut s, cfg);
    assert_eq!(res.trades.len(), 1);
    assert!(approx(res.trades[0].entry_px, 102.0, 1e-9));
    assert_eq!(res.trades[0].entry_ts, bars[1].start);
    assert_eq!(res.trades[0].reason, ExitReason::End);

    // stop long gap through
    let bars = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (102.0, 103.0, 101.0, 102.0, 1.0),
        (96.0, 97.0, 95.0, 96.0, 1.0),
        (96.0, 97.0, 95.0, 96.0, 1.0),
    ]);
    let feed = auto_feed(&bars);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 98.0, 0.0);
        }
    });
    let res = run_or_fail(&mut s, base_cfg(bars, &feed));
    assert_eq!(res.trades.len(), 1);
    assert_eq!(res.trades[0].reason, ExitReason::Stop);
    assert!(approx(res.trades[0].exit_px, 96.0, 1e-9));
    assert!(res.trades[0].r < 0.0);

    // stop wins over target on same bar
    let bars = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 110.0, 90.0, 100.0, 1.0),
        (100.0, 101.0, 99.0, 100.0, 1.0),
    ]);
    let feed = auto_feed(&bars);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 95.0, 108.0);
        }
    });
    let res = run_or_fail(&mut s, base_cfg(bars, &feed));
    assert_eq!(res.trades.len(), 1);
    assert_eq!(res.trades[0].reason, ExitReason::Stop);

    // target full close
    let bars = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 110.0, 99.0, 105.0, 1.0),
        (105.0, 106.0, 104.0, 105.0, 1.0),
    ]);
    let feed = auto_feed(&bars);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 95.0, 108.0);
        }
    });
    let res = run_or_fail(&mut s, base_cfg(bars, &feed));
    assert_eq!(res.trades.len(), 1);
    assert_eq!(res.trades[0].reason, ExitReason::Target);
    assert!(approx(res.trades[0].r, 1.6, 1e-6));
}

#[test]
fn test_target_fraction_and_margin_cap() {
    let bars = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 110.0, 99.0, 105.0, 1.0),
        (105.0, 106.0, 95.0, 95.0, 1.0),
        (91.0, 92.0, 90.0, 91.0, 1.0),
    ]);
    let feed = auto_feed(&bars);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 95.0, 108.0);
        }
    });
    let mut cfg = base_cfg(bars, &feed);
    cfg.target_frac = 0.5;
    let res = run_or_fail(&mut s, cfg);
    assert_eq!(res.trades.len(), 2);
    let r = rs(&res.trades);
    assert_eq!(r.len(), 1);
    assert!(approx(r[0], 0.3, 1e-6));

    // margin cap limits lots
    let bars = mk_bars(&[
        (100000.0, 100001.0, 99999.0, 100000.0, 1.0),
        (100000.0, 100001.0, 99999.0, 100000.0, 1.0),
        (100000.0, 100001.0, 99999.0, 100000.0, 1.0),
    ]);
    let feed = auto_feed(&bars);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 90000.0, 0.0);
        }
    });
    let mut cfg = base_cfg(bars, &feed);
    cfg.risk_money = 1e9;
    cfg.margin_cap_pct = 40.0;
    let res = run_or_fail(&mut s, cfg);
    assert_eq!(res.trades.len(), 1);
    assert!(approx(res.trades[0].lots, 2.0, 1e-9));
}

#[test]
fn test_limit_order_mechanics_and_cancel() {
    let bars = tick_bars();
    let b1 = ts("2026-12-09 10:01");

    // misses
    let miss = MockFeed::new(vec![
        mk_tick(b1 as f64, 100.5, lv(100.0, 50.0), lv(101.0, 50.0), ""),
        mk_tick((b1 + 30) as f64, 100.2, lv(100.0, 50.0), lv(100.5, 50.0), ""),
    ]);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter_limit(1, 99.0, 95.0, 0.0);
        }
    });
    let mut cfg = base_cfg(bars.clone(), &miss);
    cfg.max_lots = 1.0;
    let res = run_or_fail(&mut s, cfg);
    assert!(res.trades.is_empty());

    // fills better at ask
    let hit = MockFeed::new(vec![
        mk_tick(b1 as f64, 98.0, lv(97.5, 50.0), lv(98.5, 50.0), ""),
        mk_tick((b1 + 30) as f64, 98.0, lv(97.5, 50.0), lv(98.5, 50.0), ""),
    ]);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter_limit(1, 99.0, 95.0, 0.0);
        }
    });
    let mut cfg = base_cfg(bars.clone(), &hit);
    cfg.max_lots = 1.0;
    let res = run_or_fail(&mut s, cfg);
    assert!(!res.trades.is_empty());
    assert!(approx(res.trades[0].entry_px, 98.5, 1e-9));

    // market always fills at ask
    let market = MockFeed::new(vec![
        mk_tick(b1 as f64, 100.5, lv(100.0, 50.0), lv(101.0, 50.0), ""),
        mk_tick((b1 + 30) as f64, 100.5, lv(100.0, 50.0), lv(101.0, 50.0), ""),
    ]);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 95.0, 0.0);
        }
    });
    let mut cfg = base_cfg(bars.clone(), &market);
    cfg.max_lots = 1.0;
    let res = run_or_fail(&mut s, cfg);
    assert!(!res.trades.is_empty());
    assert!(approx(res.trades[0].entry_px, 101.0, 1e-9));

    // cancel limit and unknown, cancel all
    let bars3 = mk_bars(&[
        (1000.0, 1005.0, 998.0, 1000.0, 1.0),
        (1000.0, 1005.0, 998.0, 1000.0, 1.0),
        (995.0, 996.0, 988.0, 990.0, 1.0),
    ]);
    let feed = auto_feed(&bars3);
    let id_store = Rc::new(RefCell::new(0i64));
    let cancel_err = Rc::new(RefCell::new(None::<String>));
    let id_clone = Rc::clone(&id_store);
    let err_clone = Rc::clone(&cancel_err);
    let mut s = TestStrategy::new(move |i, c| match i {
        0 => {
            *id_clone.borrow_mut() = c.enter_limit(1, 990.0, 900.0, 1200.0).unwrap();
        }
        1 => {
            assert!(c.cancel(*id_clone.borrow()).is_ok());
            *err_clone.borrow_mut() = Some(c.cancel(999999).unwrap_err());
        }
        _ => {}
    });
    let res = run_or_fail(&mut s, base_cfg(bars3, &feed));
    assert!(res.trades.is_empty());
    assert!(cancel_err.borrow().is_some());
}

#[test]
fn test_tick_entry_and_stops_use_book() {
    let bars = tick_bars();
    let b1 = ts("2026-12-09 10:01");
    let feed = MockFeed::new(vec![
        mk_tick(b1 as f64, 100.5, lv(100.0, 50.0), lv(101.0, 50.0), ""),
        mk_tick((b1 + 30) as f64, 95.0, lv(94.5, 50.0), lv(95.0, 50.0), ""),
    ]);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 97.0, 0.0);
        }
    });
    let mut cfg = base_cfg(bars.clone(), &feed);
    cfg.max_lots = 1.0;
    let res = run_or_fail(&mut s, cfg);
    assert_eq!(res.trades.len(), 1);
    assert_eq!(res.trades[0].reason, ExitReason::Stop);
    assert!(approx(res.trades[0].entry_px, 101.0, 1e-9));
    assert!(approx(res.trades[0].exit_px, 94.5, 1e-9));

    // short stop uses ask
    let short_feed = MockFeed::new(vec![
        mk_tick(b1 as f64, 100.0, lv(99.0, 50.0), lv(99.5, 50.0), ""),
        mk_tick((b1 + 30) as f64, 104.0, lv(103.5, 50.0), lv(104.5, 50.0), ""),
    ]);
    let mut s2 = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(-1, 103.0, 0.0);
        }
    });
    let mut cfg2 = base_cfg(bars, &short_feed);
    cfg2.max_lots = 1.0;
    let res2 = run_or_fail(&mut s2, cfg2);
    assert_eq!(res2.trades.len(), 1);
    assert_eq!(res2.trades[0].reason, ExitReason::Stop);
    assert!(approx(res2.trades[0].exit_px, 104.5, 1e-9));
}

#[test]
fn test_pending_queue_limit_and_feed_error() {
    let bars = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 101.0, 99.0, 100.0, 1.0),
    ]);
    let feed = auto_feed(&bars);
    let accepted = Rc::new(Cell::new(0));
    let last_err = Rc::new(RefCell::new(String::new()));
    let acc = Rc::clone(&accepted);
    let le = Rc::clone(&last_err);
    let mut s = TestStrategy::new(move |i, c| {
        if i != 0 {
            return;
        }
        for _ in 0..17 {
            match c.enter(1, 95.0, 108.0) {
                Ok(_) => acc.set(acc.get() + 1),
                Err(e) => *le.borrow_mut() = e,
            }
        }
    });
    let _ = run_or_fail(&mut s, base_cfg(bars.clone(), &feed));
    assert_eq!(accepted.get(), 16);
    assert!(last_err.borrow().contains("待成交委托超过 16 张"));

    let mut s2 = TestStrategy::new(|_, _| {});
    let err = backtest::run(&mut s2, base_cfg(bars, &FailFeed)).unwrap_err();
    assert!(err.contains("feed down"));
    let _ = tick_bars();
}

#[test]
fn test_multiple_entries_and_reversal() {
    let bars = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (96.0, 97.0, 95.0, 96.0, 1.0),
        (96.0, 97.0, 95.0, 96.0, 1.0),
    ]);
    let feed = auto_feed(&bars);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 95.0, 500.0);
        }
        if i == 1 {
            let _ = c.enter(1, 90.0, 500.0);
        }
    });
    let res = run_or_fail(&mut s, base_cfg(bars, &feed));
    assert_eq!(res.trades.len(), 2);
    assert_eq!(res.trades[0].reason, ExitReason::Stop);
    assert!(approx(res.trades[0].stop_px, 95.0, 1e-9));
    assert!(approx(res.trades[0].exit_px, 95.0, 1e-9));
    assert_eq!(res.trades[1].reason, ExitReason::End);
    assert!(approx(res.trades[1].stop_px, 90.0, 1e-9));

    // reversal: exit long + enter short in same tick
    let bars2 = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 105.0, 99.0, 104.0, 1.0),
        (104.0, 105.0, 95.0, 96.0, 1.0),
        (96.0, 97.0, 94.0, 95.0, 1.0),
    ]);
    let feed2 = auto_feed(&bars2);
    let mut s2 = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 95.0, 108.0);
        }
        if i == 1 && c.position().dir == Dir::Long {
            let _ = c.exit_all();
            let _ = c.enter(-1, 110.0, 90.0);
        }
    });
    let res2 = run_or_fail(&mut s2, base_cfg(bars2, &feed2));
    assert_eq!(res2.trades.len(), 2);
    assert_eq!(res2.trades[0].dir, Dir::Long);
    assert_eq!(res2.trades[1].dir, Dir::Short);
}

#[test]
fn test_bar_gap_fallback_and_portfolio() {
    let bars = mk_bars(&[
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 85.0, 90.0, 1.0),
        (90.0, 90.0, 90.0, 90.0, 1.0),
    ]);
    let b0 = bars[0].start;
    let b1 = bars[1].start;
    let b3 = bars[3].start;
    let feed = MockFeed::new(vec![
        mk_tick(b0 as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), ""),
        mk_tick(b1 as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), ""),
        mk_tick(b3 as f64 + 1.0, 90.0, lv(89.9, 500.0), lv(90.1, 500.0), ""),
    ]);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 95.0, 500.0);
        }
    });
    let mut cfg = base_cfg(bars, &feed);
    cfg.bar_seconds = 60;
    let res = run_or_fail(&mut s, cfg);
    assert!(!res.trades.is_empty());
    assert_eq!(res.trades[0].reason, ExitReason::Stop);
    assert!(approx(res.trades[0].exit_px, 95.0, 1e-9));

    // Portfolio shared account + end close all symbols.
    let bars_ap = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (102.0, 103.0, 101.0, 102.0, 1.0),
        (103.0, 104.0, 102.0, 103.0, 1.0),
    ]);
    let bars_eb = bars_ap.clone();
    let feed_ap = auto_feed(&bars_ap);
    let feed_eb = auto_feed(&bars_eb);
    let mut sp = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 90.0, 0.0);
        }
    });
    let spec_ap = lookup_spec("ap").unwrap();
    let spec_eb = lookup_spec("eb").unwrap();
    let sc1 = portfolio::SymbolConfig::new(spec_ap, bars_ap, &feed_ap);
    let sc2 = portfolio::SymbolConfig::new(spec_eb, bars_eb, &feed_eb);
    let mut pcfg = portfolio::PortfolioConfig::new(vec![sc1, sc2]);
    pcfg.init_equity = 100000.0;
    pcfg.risk_money = 1000.0;
    pcfg.margin_cap_pct = 90.0;
    pcfg.fee_mult = 1.0;
    pcfg.target_frac = 1.0;
    pcfg.bar_seconds = 60;
    let res = run_portfolio_or_fail(&mut sp, pcfg);
    assert!(res.symbols.len() == 2);
    assert!(!res.trades.is_empty());
    for tr in &res.trades {
        assert!(tr.reason == ExitReason::End || tr.reason == ExitReason::Signal || tr.reason == ExitReason::Stop);
    }
}

fn pf_spec(code: &str, margin: f64) -> Spec {
    let mut s = Spec::default();
    s.code = code.into();
    s.exchange = "DCE".into();
    s.mult = 10.0;
    s.margin_rate = margin;
    s.fee_open = 1.0;
    s.fee_close = 1.0;
    s.fee_today = 1.0;
    s
}

#[test]
fn test_fee_semantics_open_vs_close_today_and_close_yesterday() {
    let mut bars = mk_bars(&[
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 100.0, 100.0, 1.0),
    ]);
    for b in &mut bars {
        b.trading_day = 20261209;
    }
    let feed = auto_feed(&bars);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 90.0, 0.0);
        }
        if i == 1 {
            let _ = c.exit_all();
        }
    });
    let mut cfg = base_cfg(bars.clone(), &feed);
    let mut spec = Spec::default();
    spec.code = "zz".into();
    spec.exchange = "DCE".into();
    spec.mult = 10.0;
    spec.margin_rate = 10.0;
    spec.fee_open = 3.0;
    spec.fee_close = 2.0;
    spec.fee_today = 5.0;
    cfg.spec = spec.clone();
    let res = run_or_fail(&mut s, cfg);
    assert_eq!(res.trades.len(), 1);
    let lots = res.trades[0].lots;
    assert!(approx(res.fees, lots * 8.0, 1e-9));
    assert!(approx(res.trades[0].fees, lots * 8.0, 1e-6));

    // Next trading day close uses fee_close (2), not fee_today.
    bars[2].trading_day = 20261210;
    let feed2 = auto_feed(&bars);
    let mut s2 = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 90.0, 0.0);
        }
        if i == 1 {
            let _ = c.exit_all();
        }
    });
    let mut cfg2 = base_cfg(bars.clone(), &feed2);
    cfg2.spec = spec;
    let res2 = run_or_fail(&mut s2, cfg2);
    let lots2 = res2.trades[0].lots;
    assert!(approx(res2.fees, lots2 * 5.0, 1e-9));
}

#[test]
fn test_friday_night_session_fee_today() {
    let fri_night = ts("2026-12-11 21:06");
    let mon_day = ts("2026-12-14 09:00");
    let bars = vec![
        Bar { start: fri_night, trading_day: 20261214, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
        Bar { start: fri_night + 60, trading_day: 20261214, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
        Bar { start: mon_day, trading_day: 20261214, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
        Bar { start: mon_day + 60, trading_day: 20261214, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
    ];
    let feed = MockFeed::new(vec![
        mk_tick(fri_night as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), "20261214"),
        mk_tick(fri_night as f64 + 61.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), "20261214"),
        mk_tick(mon_day as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), "20261214"),
        mk_tick(mon_day as f64 + 61.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), "20261214"),
    ]);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 99.0, 500.0);
        }
        if i == 2 {
            let _ = c.exit_all();
        }
    });
    let mut cfg = base_cfg(bars, &feed);
    cfg.spec = lookup_spec("eb").unwrap();
    cfg.spec.fee_close = 1.0;
    cfg.spec.fee_today = 10.0;
    let res = run_or_fail(&mut s, cfg);
    assert!(!res.trades.is_empty());
    let per = res.trades[0].fees / res.trades[0].lots;
    assert!(per >= 5.0);
}

#[test]
fn test_history_and_equity_asof_views() {
    let bars = mk_bars(&[
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 120.0, 100.0, 118.0, 1.0),
    ]);
    let feed = MockFeed::new(vec![
        mk_tick(bars[0].start as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), ""),
        mk_tick(bars[1].start as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), ""),
        mk_tick(bars[2].start as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), ""),
    ]);
    let seen_tick = Rc::new(Cell::new(0));
    let seen_bar = Rc::new(Cell::new(0));
    let eq_tick = Rc::new(RefCell::new(0.0f64));
    let eq_bar = Rc::new(RefCell::new(0.0f64));
    let st = Rc::clone(&seen_tick);
    let sb = Rc::clone(&seen_bar);
    let et = Rc::clone(&eq_tick);
    let eb = Rc::clone(&eq_bar);
    let b2 = bars[2].start;
    let mut s = TestStrategy::with_tick(
        move |i, c| {
            if i == 0 {
                let _ = c.enter(1, 99.0, 500.0);
            }
            if i == 2 {
                sb.set(c.history(10).len() as i32);
                *eb.borrow_mut() = c.equity();
            }
        },
        move |c| {
            if c.now() == b2 {
                st.set(c.history(10).len() as i32);
                *et.borrow_mut() = c.equity();
            }
        },
    );
    let cfg = base_cfg(bars, &feed);
    let _ = run_or_fail(&mut s, cfg);
    assert_eq!(seen_tick.get(), 2);
    assert_eq!(seen_bar.get(), 3);
    assert!(*eq_tick.borrow() <= 105000.0);
    assert!(*eq_bar.borrow() > *eq_tick.borrow());
}

#[test]
fn test_limit_partial_fill_and_reject_restores_book() {
    let bars = mk_bars(&[
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 100.0, 100.0, 1.0),
    ]);
    let mut one = [Level::default(); BOOK_LEVELS];
    one[0] = Level { px: 99.0, vol: 1.0 };
    let feed = MockFeed::new(vec![
        mk_tick(bars[0].start as f64 + 1.0, 100.0, lv(99.9, 500.0), one, ""),
        mk_tick(bars[1].start as f64 + 1.0, 100.0, lv(99.9, 500.0), one, ""),
        mk_tick(bars[2].start as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(99.0, 100.0), ""),
        mk_tick(bars[3].start as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(99.0, 100.0), ""),
    ]);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter_limit(1, 99.5, 90.0, 500.0);
        }
    });
    let mut cfg = base_cfg(bars.clone(), &feed);
    cfg.max_lots = 3.0;
    cfg.margin_cap_pct = 1000.0;
    let res = run_or_fail(&mut s, cfg);
    let total: f64 = res.trades.iter().map(|t| t.lots).sum();
    assert!(approx(total, 3.0, 1e-9));

    // reject restores book consumption
    let bars2 = mk_bars(&[(100.0, 100.0, 100.0, 100.0, 1.0), (98.0, 98.0, 98.0, 98.0, 1.0)]);
    let b0 = bars2[0].start;
    let b1 = bars2[1].start;
    let mut asks = [Level::default(); BOOK_LEVELS];
    asks[0] = Level { px: 98.0, vol: 1.0 };
    asks[1] = Level { px: 99.0, vol: 100.0 };
    let feed2 = MockFeed::new(vec![
        mk_tick(b0 as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.0, 500.0), ""),
        mk_tick(b1 as f64 + 1.0, 98.0, lv(97.9, 500.0), asks, ""),
    ]);
    let mut s2 = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter_limit(1, 105.0, 90.0, 500.0);
            let _ = c.enter_limit(1, 105.0, 99.0, 500.0);
            let _ = c.enter_limit(1, 105.0, 90.0, 500.0);
        }
    });
    let mut cfg2 = base_cfg(bars2, &feed2);
    cfg2.max_lots = 1.0;
    cfg2.risk_money = 1e6;
    cfg2.margin_cap_pct = 1000.0;
    let res2 = run_or_fail(&mut s2, cfg2);
    assert!(res2.trades.len() >= 2);
    assert!(approx(res2.trades[0].entry_px, 98.0, 1e-9));
    assert!(approx(res2.trades[1].entry_px, 99.0, 1e-9));
}

#[test]
fn test_set_stops_and_target_wrong_side_and_validation() {
    let bars = mk_bars(&[
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 100.0, 100.0, 1.0),
        (100.0, 100.0, 90.0, 90.0, 1.0),
        (100.0, 100.0, 90.0, 90.0, 1.0),
    ]);
    let feed = auto_feed(&bars);
    let mut s = TestStrategy::new(|i, c| {
        if i == 0 {
            let _ = c.enter(1, 95.0, 500.0);
        }
        if i == 1 {
            c.set_stops(0.0, 0.0);
        }
    });
    let res = run_or_fail(&mut s, base_cfg(bars, &feed));
    assert!(!res.trades.is_empty());
    assert_ne!(res.trades[0].reason, ExitReason::Stop);
    assert_eq!(res.trades[0].reason, ExitReason::End);

    let bars2 = mk_bars(&[(100.0, 100.0, 100.0, 100.0, 1.0), (100.0, 100.0, 100.0, 100.0, 1.0)]);
    let errs = Rc::new(RefCell::new(Vec::<String>::new()));
    let e = Rc::clone(&errs);
    let mut s2 = TestStrategy::new(move |i, c| {
        if i == 0 {
            if let Err(x) = c.enter(1, 90.0, 95.0) {
                e.borrow_mut().push(x);
            }
            if let Err(x) = c.enter(-1, 110.0, 105.0) {
                e.borrow_mut().push(x);
            }
        }
    });
    let feed2 = MockFeed::new(vec![mk_tick(bars2[0].start as f64 + 1.0, 100.0, [Level::default(); BOOK_LEVELS], [Level::default(); BOOK_LEVELS], "")]);
    let _ = run_or_fail(&mut s2, base_cfg(bars2, &feed2));
    assert_eq!(errs.borrow().len(), 2);

    let bars3 = mk_bars(&[(100.0, 100.0, 100.0, 100.0, 1.0), (100.0, 100.0, 100.0, 100.0, 1.0)]);
    let feed3 = auto_feed(&bars3);
    let mut s3 = TestStrategy::new(|_, _| {});
    let mut cfg = base_cfg(bars3.clone(), &feed3);
    cfg.spec.margin_rate = -5.0;
    assert!(backtest::run(&mut s3, cfg).is_err());
    let mut cfg2 = base_cfg(bars3, &feed3);
    cfg2.spec.fee_open = -3.0;
    assert!(backtest::run(&mut s3, cfg2).is_err());
}

#[test]
fn test_exit_end_tail_day_and_last_tick_book() {
    let bars = vec![
        Bar { start: ts("2026-12-09 10:00"), trading_day: 20261209, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
        Bar { start: ts("2026-12-09 10:01"), trading_day: 20261209, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
    ];
    let b0 = bars[0].start;
    let b1 = bars[1].start;
    let feed = MockFeed::new(vec![
        mk_tick(b0 as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), "20261209"),
        mk_tick(b0 as f64 + 15.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), "20261209"),
        mk_tick(b1 as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), "20261209"),
        mk_tick(b1 as f64 + 36000.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), "20261210"),
    ]);
    let mut spec = Spec::default();
    spec.code = "zz".into();
    spec.exchange = "DCE".into();
    spec.mult = 10.0;
    spec.margin_rate = 14.0;
    spec.fee_open = 1.0;
    spec.fee_close = 1.0;
    spec.fee_today = 100.0;
    spec.night_end = 2300;
    let mut s = TestStrategy::with_tick(
        |_, _| {},
        |c| {
            if c.position().is_zero() {
                let _ = c.enter(1, 90.0, 500.0);
            }
        },
    );
    let mut cfg = base_cfg(bars.clone(), &feed);
    cfg.spec = spec;
    cfg.max_lots = 1.0;
    cfg.to = b1 + 72000;
    let res = run_or_fail(&mut s, cfg);
    assert!(!res.trades.is_empty());
    assert_eq!(res.trades[0].reason, ExitReason::End);
    assert!(approx(res.fees, 2.0, 1e-9));

    // End uses last tick book (weighted average)
    let mut bids = [Level::default(); BOOK_LEVELS];
    bids[0] = Level { px: 96.0, vol: 1.0 };
    bids[1] = Level { px: 95.0, vol: 5.0 };
    let feed2 = MockFeed::new(vec![
        mk_tick(b0 as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), ""),
        mk_tick(b0 as f64 + 15.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), ""),
        mk_tick(b1 as f64 + 1.0, 100.0, lv(99.9, 500.0), lv(100.1, 500.0), ""),
        mk_tick(b1 as f64 + 90.0, 97.0, bids, lv(97.1, 500.0), ""),
    ]);
    let mut s2 = TestStrategy::with_tick(
        |_, _| {},
        |c| {
            if c.position().is_zero() {
                let _ = c.enter(1, 90.0, 500.0);
            }
        },
    );
    let mut cfg2 = base_cfg(bars, &feed2);
    cfg2.max_lots = 3.0;
    cfg2.to = b0 + 360;
    let res2 = run_or_fail(&mut s2, cfg2);
    assert!(!res2.trades.is_empty());
    assert_eq!(res2.trades[0].reason, ExitReason::End);
    let want = (96.0 * 1.0 + 95.0 * 2.0) / 3.0;
    assert!(approx(res2.trades[0].exit_px, want, 1e-6));
}

#[test]
fn test_portfolio_shared_margin_and_fee_own_day() {
    let bars = mk_bars(&[
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 101.0, 99.0, 100.0, 1.0),
        (100.0, 101.0, 99.0, 100.0, 1.0),
    ]);
    let feed_a = auto_feed(&bars);
    let feed_b = auto_feed(&bars);
    let mut s = TestStrategy::new(|_, c| {
        if c.history(5).len() == 1 && (c.symbol() == "aa" || c.symbol() == "bb") {
            let _ = c.enter(1, 90.0, 0.0);
        }
    });
    let sc1 = portfolio::SymbolConfig::new(pf_spec("aa", 100.0), bars.clone(), &feed_a);
    let sc2 = portfolio::SymbolConfig::new(pf_spec("bb", 100.0), bars.clone(), &feed_b);
    let mut cfg = portfolio::PortfolioConfig::new(vec![sc1, sc2]);
    cfg.init_equity = 10000.0;
    cfg.risk_money = 1e9;
    cfg.margin_cap_pct = 40.0;
    cfg.bar_seconds = 60;
    let res = run_portfolio_or_fail(&mut s, cfg);
    assert_eq!(res.rejected, 1);
    assert_eq!(res.trades.len(), 1);
    assert_eq!(res.trades[0].symbol, "aa");
    assert!(approx(res.trades[0].lots, 40.0, 1e-9));
    assert_eq!(res.trades[0].reason, ExitReason::End);

    // Fees use each symbol's own TradingDay.
    let b0 = ts("2026-12-09 10:00");
    let mk = |day: i32| {
        vec![
            Bar { start: b0, trading_day: day, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
            Bar { start: b0 + 60, trading_day: day, open: 100.0, high: 100.0, low: 100.0, close: 100.0, volume: 0.0 },
        ]
    };
    let aa_bars = mk(20261209);
    let bb_bars = mk(20261210);
    let aa_feed = MockFeed::new(vec![mk_tick((b0 + 60) as f64, 100.0, lv(100.0, 50.0), lv(100.0, 50.0), "20261209")]);
    let bb_feed = MockFeed::new(vec![mk_tick((b0 + 61) as f64, 100.0, lv(100.0, 50.0), lv(100.0, 50.0), "20261210")]);
    let sp = |code: &str| {
        let mut x = pf_spec(code, 14.0);
        x.fee_open = 1.0;
        x.fee_close = 2.0;
        x.fee_today = 5.0;
        x
    };
    let mut s2 = TestStrategy::new(|_, c| {
        if c.history(5).len() == 1 {
            let _ = c.enter(1, 50.0, 0.0);
        }
    });
    let sa = portfolio::SymbolConfig::new(sp("aa"), aa_bars, &aa_feed);
    let sb = portfolio::SymbolConfig::new(sp("bb"), bb_bars, &bb_feed);
    let mut cfg2 = portfolio::PortfolioConfig::new(vec![sa, sb]);
    cfg2.init_equity = 100000.0;
    cfg2.risk_money = 1000.0;
    cfg2.bar_seconds = 60;
    let res2 = run_portfolio_or_fail(&mut s2, cfg2);
    assert_eq!(res2.trades.len(), 2);
    for tr in &res2.trades {
        assert_eq!(tr.reason, ExitReason::End);
        assert!(approx(tr.lots, 20.0, 1e-9));
        assert!(approx(tr.fees, 120.0, 1e-6));
    }
}
