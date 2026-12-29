use std::fs;
use std::path::PathBuf;
use std::process::Command;

use moon::Json;

fn bin() -> &'static str {
    env!("CARGO_BIN_EXE_moon_runner")
}

fn example(name: &str) -> String {
    PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("examples")
        .join(name)
        .to_string_lossy()
        .into_owned()
}

fn temp(name: &str) -> String {
    format!("/tmp/opencode/rust_cli_{}_{}", std::process::id(), name)
}

fn run(args: &[&str]) -> std::process::Output {
    Command::new(bin()).args(args).output().expect("spawn moon_runner")
}

fn stderr(out: &std::process::Output) -> String {
    String::from_utf8_lossy(&out.stderr).into_owned()
}

fn stdout(out: &std::process::Output) -> String {
    String::from_utf8_lossy(&out.stdout).into_owned()
}

#[test]
fn cli_list_dump_and_errors() {
    let out = run(&["-list"]);
    assert!(out.status.success(), "{}", stderr(&out));
    let text = stdout(&out);
    assert!(text.contains("buy_hold"));
    assert!(text.contains("ma_cross"));
    assert!(text.contains("tick_breakout"));

    let out = run(&["-dump-spec"]);
    assert!(out.status.success(), "{}", stderr(&out));
    let j = Json::parse(&stdout(&out)).unwrap();
    let specs = j.at("specs").array();
    assert!(specs.len() >= 93);
    assert!(specs.iter().any(|s| s.at("code").as_string() == "eb"));
    assert!(specs.iter().any(|s| s.at("code").as_string() == "ap"));
    assert!(j.at("note").as_string().contains("导出快照"));

    let csv = example("ticks_eb.csv");
    let cases: Vec<Vec<String>> = vec![
        vec!["-symbol".into(), "eb".into()],
        vec!["-strategy".into(), "nope".into(), "-symbol".into(), "eb".into(), "-data".into(), "x".into()],
        vec!["-strategy".into(), "buy_hold".into(), "-data".into(), csv.clone()],
        vec!["-strategy".into(), "buy_hold".into(), "-symbol".into(), "eb".into()],
        vec!["-strategy".into(), "buy_hold".into(), "-symbol".into(), "eb".into(), "-td-url".into(), "ws://127.0.0.1:6041".into()],
        vec!["-strategy".into(), "buy_hold".into(), "-symbol".into(), "eb".into(), "-data".into(), csv.clone(), "-bogus".into(), "1".into()],
    ];
    for args in cases {
        let out = Command::new(bin())
            .args(&args)
            .output()
            .expect("spawn");
        assert_eq!(out.status.code(), Some(1), "args={:?} err={}", args, stderr(&out));
        assert!(stderr(&out).starts_with("bt: "), "err={}", stderr(&out));
    }
    let out = run(&[
        "-strategy",
        "buy_hold",
        "-symbol",
        "eb",
        "-td-url",
        "ws://127.0.0.1:6041",
    ]);
    assert!(stderr(&out).contains("WebSocket/REST"));
}

#[test]
fn cli_single_csv_report_and_outputs() {
    let out_csv = temp("trades.csv");
    let report = temp("report.json");
    let csv = example("ticks_eb.csv");
    let out = run(&[
        "-strategy", "buy_hold",
        "-symbol", "EB",
        "-data", &csv,
        "-start", "2026-08-03",
        "-end", "2026-08-04",
        "-tf", "1",
        "-flat-before", "0",
        "-param", r#"{"stopPct":10}"#,
        "-out", &out_csv,
        "-report-json", &report,
    ]);
    assert!(out.status.success(), "{}", stderr(&out));
    let text = stdout(&out);
    assert!(text.contains("== buy_hold / eb"), "{}", text);
    assert!(text.contains("bars=4"), "{}", text);
    assert!(text.contains("腿=1  回合=1"), "{}", text);
    assert!(text.contains("出场原因  end=1"), "{}", text);
    assert!(stderr(&out).contains("逐笔已写入"));

    let rep = Json::parse(&fs::read_to_string(&report).unwrap()).unwrap();
    assert_eq!(rep.at("strategy").as_string(), "buy_hold");
    assert_eq!(rep.at("symbol").as_string(), "eb");
    assert_eq!(rep.at("bars").as_int(), 4);
    assert_eq!(rep.at("legs").as_int(), 1);
    assert_eq!(rep.at("rejected").as_int(), 0);
    assert_eq!(rep.at("exits").at("end").as_int(), 1);
    assert!(rep.at("r").contains("win_pct"));
    assert!(!rep.contains("fees"));
    assert!(!rep.contains("symbols"));
    assert!(!rep.contains("per_symbol"));

    let trades = fs::read_to_string(&out_csv).unwrap();
    let lines: Vec<&str> = trades.lines().collect();
    assert_eq!(lines.len(), 2);
    assert_eq!(
        lines[0],
        "tag,openId,symbol,seq,dir,entryTs,exitTs,entryPx,exitPx,lots,stopPx,risk,r,fees,reason"
    );
    let row: Vec<&str> = lines[1].split(',').collect();
    assert_eq!(row.len(), 15);
    assert!(row[0].starts_with("buy_hold:"));
    assert_eq!(row[2], "eb");
    assert_eq!(row[14], "end");
    let _ = fs::remove_file(&out_csv);
    let _ = fs::remove_file(&report);
}

#[test]
fn cli_json_ticks_and_portfolio() {
    let json_path = example("ticks_eb.json");
    let no_vol_json = temp("ticks_no_vol.json");
    fs::write(
        &no_vol_json,
        r#"{"ticks":[
          {"ts":"2026-08-03 10:00:00","last":100,"symbol":"eb","bids":[{"px":99.5,"vol":10}],"asks":[{"px":100.5,"vol":10}]},
          {"ts":"2026-08-03 10:00:30","last":100.5,"symbol":"eb","bids":[{"px":100,"vol":10}],"asks":[{"px":100.5,"vol":10}]},
          {"ts":"2026-08-03 10:01:00","last":101,"symbol":"eb","bids":[{"px":100.8,"vol":10}],"asks":[{"px":101.1,"vol":10}]},
          {"ts":"2026-08-03 10:01:30","last":101.2,"symbol":"eb","bids":[{"px":101,"vol":10}],"asks":[{"px":101.2,"vol":10}]}
        ]}"#,
    )
    .unwrap();
    let out = run(&[
        "-strategy", "tick_breakout",
        "-symbol", "eb",
        "-data", &no_vol_json,
        "-start", "2026-08-03",
        "-end", "2026-08-04",
        "-tf", "1",
        "-flat-before", "0",
        "-json",
    ]);
    assert!(out.status.success(), "{}", stderr(&out));
    let j = Json::parse(&stdout(&out)).unwrap();
    assert_eq!(j.at("bars").as_int(), 2);
    assert!(!j.contains("warnings") || j.at("warnings").is_array());
    assert!(stderr(&out).contains("volume"));
    let _ = fs::remove_file(&no_vol_json);
    let _ = json_path;

    let ap = example("ticks_ap.csv");
    let eb = example("ticks_eb.csv");
    let ap_arg = format!("ap={}", ap);
    let eb_arg = format!("eb={}", eb);
    let out = run(&[
        "-strategy", "buy_hold",
        "-symbols", " EB, ap ,eb",
        "-data", &ap_arg,
        "-data", &eb_arg,
        "-start", "2026-08-03",
        "-end", "2026-08-04",
        "-tf", "1",
        "-flat-before", "0",
        "-param", r#"{"stopPct":10}"#,
        "-json",
    ]);
    assert!(out.status.success(), "{}", stderr(&out));
    let j = Json::parse(&stdout(&out)).unwrap();
    assert_eq!(j.at("symbol").as_string(), "ap,eb");
    assert_eq!(j.at("symbols").array().len(), 2);
    assert_eq!(j.at("per_symbol").array().len(), 2);
    assert_eq!(j.at("legs").as_int(), 2);
    assert_eq!(j.at("rounds").as_int(), 2);
    assert_eq!(j.at("rejected").as_int(), 0);
    assert_eq!(j.at("bar_cache_by_symbol").at("ap").as_bool(), false);
    assert_eq!(j.at("bar_cache_by_symbol").at("eb").as_bool(), false);
}

#[test]
fn cli_anonymous_ticks_and_spec_override() {
    let csv = temp("anon.csv");
    fs::write(
        &csv,
        "2026-08-03 10:00:00,100\n2026-08-03 10:00:30,100.5\n2026-08-03 10:01:00,101\n2026-08-03 10:01:30,101.5\n",
    )
    .unwrap();
    let data_arg = format!("eb={}", csv);
    let out = run(&[
        "-strategy", "buy_hold",
        "-symbol", "eb",
        "-data", &data_arg,
        "-start", "2026-08-03",
        "-end", "2026-08-04",
        "-tf", "1",
        "-flat-before", "0",
        "-param", r#"{"stopPct":1}"#,
        "-json",
    ]);
    assert!(out.status.success(), "{}", stderr(&out));
    let j = Json::parse(&stdout(&out)).unwrap();
    assert_eq!(j.at("bars").as_int(), 2);
    assert_eq!(j.at("legs").as_int(), 1);
    let _ = fs::remove_file(&csv);

    // Custom spec file adds a new symbol and rules round-trip via -dump-spec.
    let spec_path = temp("spec.json");
    fs::write(
        &spec_path,
        r#"{"specs":[{"code":"ztest","exchange":"DCE","mult":10,"marginRate":10,
        "feeOpen":1,"feeClose":1,"feeToday":1,
        "rules":[{"contracts":["ztest2609"],"feeOpen":2,"feeClose":2,"feeToday":0}]}]}"#,
    )
    .unwrap();
    let csv = example("ticks_eb.csv");
    let data_arg = format!("ztest={}", csv);
    let out = run(&[
        "-spec", &spec_path,
        "-contract", "ztest2609",
        "-strategy", "buy_hold",
        "-symbol", "ztest",
        "-data", &data_arg,
        "-start", "2026-08-03",
        "-end", "2026-08-04",
        "-tf", "1",
        "-flat-before", "0",
        "-param", r#"{"stopPct":10}"#,
        "-json",
    ]);
    assert!(out.status.success(), "{}", stderr(&out));
    let j = Json::parse(&stdout(&out)).unwrap();
    assert_eq!(j.at("symbol").as_string(), "ztest");
    assert_eq!(j.at("legs").as_int(), 1);
    assert_eq!(j.at("rejected").as_int(), 0);
    let _ = fs::remove_file(&spec_path);
}
