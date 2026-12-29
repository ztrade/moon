use std::collections::BTreeMap;
use moon::*;

fn ts(s: &str) -> i64 {
    parse_cst_datetime(s).unwrap()
}

fn tick(ts: f64, last: f64, bid: f64, ask: f64, vol: f64, day: &str) -> Tick {
    let mut t = Tick::default();
    t.ts = ts;
    t.last = last;
    t.volume = vol;
    t.trading_day = day.into();
    t.bids[0] = Level { px: bid, vol: 10.0 };
    t.asks[0] = Level { px: ask, vol: 10.0 };
    t
}

#[test]
fn test_trading_day_and_sessions() {
    assert_eq!(trading_day(ts("2026-12-09 10:00")), 20261209);
    assert_eq!(trading_day(ts("2026-12-09 18:30")), 20261210);
    // Friday night belongs to next Monday.
    assert_eq!(trading_day(ts("2026-12-11 21:30")), 20261214);
    assert_eq!(parse_trading_day("20261209"), 20261209);
    assert_eq!(parse_trading_day("bad"), 0);
    assert_eq!(ts("2026-12-09 10:00"), ts("2026-12-09T10:00:00"));
    assert_eq!(format_cst_datetime(ts("2026-12-09 10:00")), "2026-12-09 10:00:00");
}

#[test]
fn test_flat_windows() {
    let mut spec = Spec::default();
    spec.code = "eb".into();
    spec.exchange = "DCE".into();
    spec.mult = 5.0;
    spec.margin_rate = 14.0;
    spec.fee_open = 1.0;
    spec.fee_close = 1.0;
    spec.fee_today = 1.0;
    spec.night_end = 2300;
    assert!(flat_window(ts("2026-12-09 14:40"), &spec, 30));
    assert!(!flat_window(ts("2026-12-09 14:20"), &spec, 30));
    assert!(flat_window(ts("2026-12-09 22:40"), &spec, 30));
    assert!(!flat_window(ts("2026-12-09 21:00"), &spec, 30));
    assert!(flat_window(ts("2026-12-10 15:00"), &spec, 30));
    assert!(!flat_window(ts("2026-12-10 15:01"), &spec, 30));
    assert!(in_trading_session(ts("2026-12-09 10:00"), &spec));
    assert!(!in_trading_session(ts("2026-12-09 12:00"), &spec));
    assert!(in_trading_session(ts("2026-12-09 21:30"), &spec));
}

#[test]
fn test_tick_agg_semantics() {
    let mut ticks = vec![
        tick(ts("2026-12-09 10:00:00") as f64, 100.0, 99.9, 100.1, 1.0, "20261209"),
        tick(ts("2026-12-09 10:00:30") as f64, 101.0, 100.9, 101.1, 3.0, "20261209"),
        tick(ts("2026-12-09 10:00:40") as f64, 99.0, 98.9, 99.1, 2.0, "20261209"), // neg inc -> 0
        tick(ts("2026-12-09 10:01:00") as f64, 102.0, 101.9, 102.1, 5.0, "20261209"),
        tick(ts("2026-12-09 10:01:30") as f64, 103.0, 102.9, 103.1, 8.0, "20261210"), // day switch baseline
        tick(ts("2026-12-09 10:01:40") as f64, 104.0, 103.9, 104.1, 9.0, "20261210"),
    ];
    let bars = aggregate_ticks(&ticks, 60);
    assert_eq!(bars.len(), 2);
    assert_eq!(bars[0].start, ts("2026-12-09 10:00"));
    assert_eq!(bars[0].open, 101.0);
    assert_eq!(bars[0].close, 101.0);
    assert_eq!(bars[0].volume, 2.0);
    assert_eq!(bars[1].start, ts("2026-12-09 10:01"));
    assert_eq!(bars[1].open, 102.0);
    // day switch tick 10:01:30 is baseline (inc 0, last_vol=8); 10:01:40 adds 9-8=1.
    assert_eq!(bars[1].close, 104.0);
    assert_eq!(bars[1].volume, 4.0); // 5-2=3, then 1
    ticks[4].trading_day = "20261209".into();
    let bars = aggregate_ticks(&ticks, 60);
    // tick 10:01:30 now contributes 8-5=3 (close 103); 10:01:40 day switch is baseline.
    assert_eq!(bars[1].close, 103.0);
    assert_eq!(bars[1].volume, 6.0); // 5-2=3, 8-5=3
}

#[test]
fn test_spec_and_rules() {
    assert_eq!(builtin_codes().len(), 93);
    let eb = lookup_spec("eb").unwrap();
    assert_eq!(eb.mult, 5.0);
    assert_eq!(eb.margin_rate, 14.0);
    assert!(!eb.fee_by_money);
    let ap = lookup_spec("AP").unwrap();
    assert_eq!(ap.fee_today, 10.0);
    assert!(ap.fee_today > ap.fee_close);

    let f = |v: f64| Some(v);
    let mut s = Spec {
        code: "fu".into(),
        exchange: "SHFE".into(),
        mult: 10.0,
        margin_rate: 10.0,
        fee_open: 1.0,
        fee_close: 1.0,
        fee_today: 1.0,
        ..Spec::default()
    };
    s.rules = vec![
        SpecRule { contracts: vec!["fu2601".into(), "fu2605".into(), "fu2609".into()], fee_open: f(2.0), ..Default::default() },
        SpecRule { contracts: vec!["fu2605".into()], months: vec![5], fee_open: f(9.0), ..Default::default() },
    ];
    assert!(s.validate().is_ok());
    assert_eq!(s.effective("fu2605").fee_open, 9.0);
    assert_eq!(s.effective("fu2609").fee_open, 2.0);
    assert!(s.effective("fu2605").rules.is_empty());

    // Conjunction must satisfy both contracts and months.
    let s2 = Spec {
        code: "zz".into(),
        exchange: "DCE".into(),
        mult: 1.0,
        margin_rate: 10.0,
        fee_open: 1.0,
        fee_close: 1.0,
        fee_today: 1.0,
        rules: vec![SpecRule { contracts: vec!["zz2601".into(), "zz2605".into()], months: vec![5], fee_open: f(9.0), ..Default::default() }],
        ..Default::default()
    };
    assert!(s2.validate().is_ok());
    assert_eq!(s2.effective("zz2601").fee_open, 1.0);
    assert_eq!(s2.effective("zz2605").fee_open, 9.0);

    // Same-priority overlapping months rejected; disjoint allowed.
    let mut bad = s2.clone();
    bad.rules = vec![
        SpecRule { months: vec![1, 5], fee_open: f(2.0), ..Default::default() },
        SpecRule { months: vec![5, 9], fee_open: f(3.0), ..Default::default() },
    ];
    assert!(bad.validate().is_err());
    bad.rules[1].months = vec![9];
    assert!(bad.validate().is_ok());

    // Dead config rejected.
    let mut dead = s2.clone();
    dead.rules = vec![SpecRule { contracts: vec!["zz2601".into()], months: vec![5], fee_open: f(9.0), ..Default::default() }];
    assert!(dead.validate().is_err());

    // Zero explicitly overrides; nil inherits.
    let zero = Spec {
        code: "bu".into(),
        exchange: "SHFE".into(),
        mult: 10.0,
        margin_rate: 18.0,
        fee_open: 0.5,
        fee_close: 0.5,
        fee_today: 0.5,
        fee_by_money: true,
        rules: vec![SpecRule { months: vec![1], fee_today: Some(0.0), ..Default::default() }],
        ..Default::default()
    };
    assert_eq!(zero.effective("bu2601").fee_today, 0.0);
    assert_eq!(zero.effective("bu2601").fee_open, 0.5);
    assert_eq!(zero.effective("bu2605").fee_today, 0.5);
}

#[test]
fn test_stats_and_split_half() {
    let st = calc_stats(&[1.0, -1.0, 2.0]);
    assert_eq!(st.n, 3);
    assert!((st.mean_r - 2.0 / 3.0).abs() < 1e-9);
    assert!((st.median_r - 1.0).abs() < 1e-9);
    assert!((st.win_rate - 200.0 / 3.0).abs() < 1e-9);
    assert!((st.sum_r - 2.0).abs() < 1e-9);

    let tr = |id: i64, ts: i64, lots: f64, r: f64| Trade {
        tag: "x".into(),
        open_id: id,
        entry_ts: ts,
        dir: Dir::Long,
        lots,
        r,
        risk: 1.0,
        ..Trade::default()
    };
    let (a, b) = split_half(&[tr(1, 100, 2.0, 2.0), tr(1, 100, 1.0, -1.0), tr(2, 200, 1.0, 1.0)]);
    assert_eq!(a.n, 1);
    assert_eq!(b.n, 1);
    assert!((a.mean_r - (2.0 * 2.0 - 1.0) / 3.0).abs() < 1e-9);
    assert!((b.mean_r - 1.0).abs() < 1e-9);
    let legacy = |t: i64, r: f64| Trade {
        tag: "legacy".into(),
        open_id: 0,
        entry_ts: t,
        dir: Dir::Long,
        lots: 1.0,
        r,
        risk: 1.0,
        ..Trade::default()
    };
    let (a, b) = split_half(&[legacy(1000, 1.0), legacy(2000, 2.0)]);
    assert_eq!((a.n, b.n), (1, 1));
    let dd = max_drawdown(100.0, &[110.0, 99.0, 105.0]);
    assert!((dd - 10.0).abs() < 1e-9);
    let risk = calc_risk(&[0.01, -0.005], 5.0);
    assert_eq!(risk.days, 2);
    assert_eq!(risk.active_days, 2);
    assert!(risk.sharpe > 0.0);
    assert!(risk.calmar > 0.0);
}

#[test]
fn test_json_and_registry() {
    let j = Json::parse(r#"{"a":1,"b":[true,null,"x\n"],"c":{"d":2.5}}"#).unwrap();
    assert_eq!(j.at("a").as_int(), 1);
    assert_eq!(j.at("b").array().len(), 3);
    assert_eq!(j.at("b").array()[2].as_string(), "x\n");
    assert_eq!(j.at("c").at("d").as_f64(), 2.5);
    let dumped = j.dump(2);
    let back = Json::parse(&dumped).unwrap();
    assert_eq!(back, j);
    assert!(Json::parse(r#"{"a":}"#).is_err());

    let names = strategy_names();
    assert!(names.contains(&"buy_hold".to_string()));
    assert!(names.contains(&"ma_cross".to_string()));
    assert!(names.contains(&"tick_breakout".to_string()));
    let mut st = new_strategy("buy_hold").unwrap();
    let params = fill_defaults(st.as_ref(), BTreeMap::new());
    assert_eq!(params.get("stopPct"), Some(&8.0));
    assert!(st.init(&params).is_ok());
    assert!(new_strategy("nope").is_err());
}

#[test]
fn test_tdengine_helpers() {
    let ep = parse_td_endpoint("tdengine:6030").unwrap();
    assert_eq!(ep.host, "tdengine");
    assert_eq!(ep.port, 6030);
    assert_eq!(parse_td_endpoint("192.168.0.2").unwrap().port, 6030);
    assert_eq!(parse_td_endpoint("taos://192.168.0.2:16030/").unwrap().port, 16030);
    assert_eq!(parse_td_endpoint("taos://[::1]:6030").unwrap().host, "::1");
    assert!(parse_td_endpoint("").is_err());
    assert!(parse_td_endpoint("ws://127.0.0.1:6041").is_err());
    assert!(parse_td_endpoint("127.0.0.1:0").is_err());
    assert!(td_table_matches("ap", "t_ap_____7f716a7fa417a2e9"));
    assert!(td_table_matches("AP", "t_ap_0123456789abcdef"));
    assert!(!td_table_matches("ap", "t_ap____123")); // wrong hex count
    assert!(!td_table_matches("ap", "t_apx_0123456789abcdef"));
    assert!(!td_table_matches("ap", "t_ap_0123456789ABCDEF"));

    let dir = format!("/tmp/opencode/rust_td_cache_{}", std::process::id());
    let _ = std::fs::remove_dir_all(&dir);
    let path = td_bars_cache_path(&dir, "EB", 1800, 100, 200, 5.0);
    assert!(path.ends_with("/eb_1800_100_200_5_v4.csv"));
    let bars = vec![
        Bar { start: 100, trading_day: 20261209, open: 100.25, high: 101.5, low: 99.75, close: 101.0, volume: 12345.0 },
        Bar { start: 2800, trading_day: 20261209, open: 101.0, high: 102.0, low: 100.0, close: 100.5, volume: 6789.0 },
    ];
    td_save_bars_cache(&path, &bars).unwrap();
    let loaded = td_load_bars_cache(&path).unwrap();
    assert_eq!(loaded.len(), 2);
    assert_eq!(loaded[0].start, 100);
    assert_eq!(loaded[0].trading_day, 20261209);
    assert!((loaded[0].close - 101.0).abs() < 1e-12);
    assert!((loaded[1].volume - 6789.0).abs() < 1e-12);
    assert!(td_load_bars_cache(&format!("{}.missing", path)).is_err());
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn test_load_spec_file_atomic() {
    let path = format!("/tmp/opencode/rust_spec_atomic_{}.json", std::process::id());
    std::fs::write(&path, r#"{"specs":[
      {"code":"zz_atomic_rust_good","mult":10,"marginRate":10,"feeOpen":1,"feeClose":1,"feeToday":1},
      {"code":"zz_atomic_rust_bad","mult":1,"marginRate":10,"feeOpen":0,"feeClose":0,"feeToday":0}
    ]}"#).unwrap();
    assert!(load_spec_file(&path).is_err());
    assert!(lookup_spec("zz_atomic_rust_good").is_none());
    std::fs::write(&path, r#"{"specs":[
      {"code":"zz_atomic_rust_good","mult":10,"marginRate":10,"feeOpen":1,"feeClose":1,"feeToday":1,
       "rules":[{"contracts":["zz2609"],"feeOpen":2,"feeClose":2,"feeToday":0}]}
    ]}"#).unwrap();
    let codes = load_spec_file(&path).unwrap();
    assert_eq!(codes, vec!["zz_atomic_rust_good"]);
    let s = lookup_spec("zz_atomic_rust_good").unwrap();
    let e = s.effective("zz2609");
    assert_eq!(e.fee_open, 2.0);
    assert_eq!(e.fee_today, 0.0);
    let dump = dump_specs();
    let z = dump.specs.iter().find(|x| x.code == "zz_atomic_rust_good").unwrap();
    assert_eq!(z.rules.len(), 1);
    let _ = std::fs::remove_file(&path);
}
