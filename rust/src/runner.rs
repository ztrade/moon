use std::collections::{BTreeMap, BTreeSet};
use std::fmt::Write as FmtWrite;
use std::fs;
use std::io::Write as IoWrite;
use std::os::raw::{c_char, c_int};

use crate::aggregate::aggregate_ticks;
use crate::calendar::{format_cst_datetime, parse_cst_datetime};
use crate::json::Json;
use crate::spec::{builtin_codes, dump_specs, load_spec_file, lookup_spec, Spec};
use crate::stats::{calc_stats, net_per_risk, rs, split_half, Stats};
use crate::strategy::{fill_defaults, new_strategy, strategy_names, Params};
use crate::tdengine::{parse_td_endpoint, td_set_config_dir, TDFeed};
use crate::types::{
    Bar, ExitReason, Level, Tick, TickFeed, Trade, VectorTickFeed, BOOK_LEVELS,
};

extern "C" {
    fn snprintf(s: *mut c_char, n: usize, format: *const c_char, ...) -> c_int;
}

// ---------------------------------------------------------------------------
// Small string / number helpers
// ---------------------------------------------------------------------------

fn is_c_space(c: char) -> bool {
    matches!(c, ' ' | '\t' | '\n' | '\r' | '\u{000b}' | '\u{000c}')
}

fn is_c_space_byte(b: u8) -> bool {
    matches!(b, b' ' | b'\t' | b'\n' | b'\r' | 0x0b | 0x0c)
}

fn trim(s: &str) -> String {
    s.trim_matches(is_c_space).to_string()
}

fn lower_trim(s: &str) -> String {
    trim(s)
        .chars()
        .map(|c| if c.is_ascii() { c.to_ascii_lowercase() } else { c })
        .collect()
}

fn default_cache_dir() -> String {
    if let Ok(xdg) = std::env::var("XDG_CACHE_HOME") {
        if !xdg.is_empty() {
            return format!("{}/moon", xdg);
        }
    }
    if let Ok(home) = std::env::var("HOME") {
        if !home.is_empty() {
            return format!("{}/.cache/moon", home);
        }
    }
    String::new()
}

fn split_char(sv: &str, delim: char) -> Vec<String> {
    sv.split(delim).map(|s| s.to_string()).collect()
}

fn join(items: &[String], sep: &str) -> String {
    items.join(sep)
}

fn parse_double_strict(raw: &str, out: &mut f64) -> bool {
    let s = trim(raw);
    if s.is_empty() {
        return false;
    }
    match s.parse::<f64>() {
        Ok(v) if v.is_finite() => {
            *out = v;
            true
        }
        _ => false,
    }
}

fn parse_int_strict(raw: &str, out: &mut i32) -> bool {
    let s = trim(raw);
    if s.is_empty() {
        return false;
    }
    match s.parse::<i64>() {
        Ok(v) if v >= i32::MIN as i64 && v <= i32::MAX as i64 => {
            *out = v as i32;
            true
        }
        _ => false,
    }
}

fn parse_bool_value(raw: &str, out: &mut bool) -> bool {
    let s = lower_trim(raw);
    if s == "1" || s == "true" || s == "t" || s == "yes" || s == "on" {
        *out = true;
        return true;
    }
    if s == "0" || s == "false" || s == "f" || s == "no" || s == "off" {
        *out = false;
        return true;
    }
    false
}

fn normalize_epoch(v: f64) -> f64 {
    // Accept milliseconds as a convenience.
    if v.abs() > 1e11 && v.abs() < 1e14 {
        v / 1000.0
    } else {
        v
    }
}

fn parse_ts_string(raw: &str) -> Option<f64> {
    let s = trim(raw);
    if s.is_empty() {
        return None;
    }
    let mut numeric = 0.0;
    if parse_double_strict(&s, &mut numeric) {
        return Some(normalize_epoch(numeric));
    }

    let mut text = s;
    // Drop a trailing timezone marker only when it is the plain UTC suffix.
    if text.ends_with('Z') || text.ends_with('z') {
        text.pop();
    }
    // Drop fractional seconds; parse_cst_datetime handles whole seconds.
    if let Some(dot) = text.find('.') {
        text.truncate(dot);
    }
    if text.len() == 10 && text.as_bytes()[4] == b'-' && text.as_bytes()[7] == b'-' {
        if let Some(parsed) = parse_cst_datetime(&format!("{} 00:00", text)) {
            return Some(parsed as f64);
        }
    }
    if let Some(parsed) = parse_cst_datetime(&text) {
        return Some(parsed as f64);
    }
    None
}

fn parse_day(raw: &str) -> Option<i64> {
    let s = trim(raw);
    let parsed = parse_cst_datetime(&format!("{} 00:00", s))?;
    let formatted = format_cst_datetime(parsed);
    if formatted.get(0..10) != Some(s.as_str()) {
        return None;
    }
    Some(parsed)
}

fn normalize_trading_day_string(raw: &str) -> String {
    let raw = trim(raw);
    let mut digits = String::new();
    for c in raw.chars() {
        if c.is_ascii_digit() {
            digits.push(c);
        }
    }
    if digits.len() == 8 {
        digits
    } else {
        String::new()
    }
}

fn trading_day_from_number(v: f64) -> String {
    if !v.is_finite() {
        return String::new();
    }
    let n = v.round() as i64;
    if n <= 0 {
        return String::new();
    }
    format!("{:08}", n)
}

// ---------------------------------------------------------------------------
// Tick file loading (CSV / JSON)
// ---------------------------------------------------------------------------

#[derive(Clone, Copy, Debug)]
struct CsvLevelCols {
    px: i32,
    vol: i32,
}

impl Default for CsvLevelCols {
    fn default() -> Self {
        Self { px: -1, vol: -1 }
    }
}

#[derive(Clone, Debug)]
struct CsvSchema {
    ts: i32,
    last: i32,
    symbol: i32,
    trading_day: i32,
    volume: i32,
    open: i32,
    high: i32,
    low: i32,
    pre_close: i32,
    open_interest: i32,
    upper_limit: i32,
    lower_limit: i32,
    bids: i32,
    asks: i32,
    bid_cols: [CsvLevelCols; BOOK_LEVELS],
    ask_cols: [CsvLevelCols; BOOK_LEVELS],
}

impl Default for CsvSchema {
    fn default() -> Self {
        Self {
            ts: -1,
            last: -1,
            symbol: -1,
            trading_day: -1,
            volume: -1,
            open: -1,
            high: -1,
            low: -1,
            pre_close: -1,
            open_interest: -1,
            upper_limit: -1,
            lower_limit: -1,
            bids: -1,
            asks: -1,
            bid_cols: [CsvLevelCols::default(); BOOK_LEVELS],
            ask_cols: [CsvLevelCols::default(); BOOK_LEVELS],
        }
    }
}

fn normalize_col_name(raw: &str) -> String {
    let mut out = String::new();
    for b in raw.bytes() {
        if b.is_ascii_alphanumeric() {
            out.push(b.to_ascii_lowercase() as char);
        }
    }
    out
}

fn is_known_col_name(norm: &str) -> bool {
    matches!(
        norm,
        "ts" | "timestamp"
            | "time"
            | "datetime"
            | "date"
            | "last"
            | "price"
            | "px"
            | "symbol"
            | "code"
            | "instrument"
            | "tradingday"
            | "day"
            | "volume"
            | "vol"
            | "open"
            | "high"
            | "low"
            | "preclose"
            | "openinterest"
            | "oi"
            | "upperlimit"
            | "lowerlimit"
            | "bids"
            | "asks"
    ) || norm.starts_with("bid")
        || norm.starts_with("ask")
}

fn level_column_target(
    schema: &mut CsvSchema,
    side: char,
    idx: i32,
    is_vol: bool,
) -> Option<&mut i32> {
    if idx < 0 || idx >= BOOK_LEVELS as i32 {
        return None;
    }
    let idx = idx as usize;
    let level = if side == 'b' {
        &mut schema.bid_cols[idx]
    } else {
        &mut schema.ask_cols[idx]
    };
    Some(if is_vol { &mut level.vol } else { &mut level.px })
}

fn parse_levels_json(
    value: &Json,
    out: &mut [Level; BOOK_LEVELS],
    error: &mut String,
) -> bool {
    if !value.is_array() {
        *error = "盘口字段应为数组".to_string();
        return false;
    }
    let arr = value.array();
    for (i, item) in arr.iter().enumerate().take(BOOK_LEVELS) {
        let (px, vol);
        if item.is_object() {
            let get = |keys: &[&str]| -> Option<&Json> {
                for &k in keys {
                    if item.contains(k) {
                        return Some(item.at(k));
                    }
                }
                None
            };
            let p = get(&["px", "price"]);
            let v = get(&["vol", "volume", "qty"]);
            let (p, v) = match (p, v) {
                (Some(p), Some(v)) if p.is_number() && v.is_number() => (p, v),
                _ => {
                    *error = "盘口档位对象缺少 px/vol 数值".to_string();
                    return false;
                }
            };
            px = p.as_number();
            vol = v.as_number();
        } else if item.is_array() {
            let pair = item.array();
            if pair.len() < 2 || !pair[0].is_number() || !pair[1].is_number() {
                *error = "盘口档位数组应为 [px, vol]".to_string();
                return false;
            }
            px = pair[0].as_number();
            vol = pair[1].as_number();
        } else {
            *error = "盘口档位形态非法".to_string();
            return false;
        }
        out[i] = Level { px, vol };
    }
    true
}

fn parse_csv_line(line: &str, delim: char) -> Vec<String> {
    let mut out = Vec::new();
    let mut cur = String::new();
    let mut quoted = false;
    let mut chars = line.chars().peekable();
    while let Some(c) = chars.next() {
        if quoted {
            if c == '"' {
                if chars.peek() == Some(&'"') {
                    cur.push('"');
                    chars.next();
                } else {
                    quoted = false;
                }
            } else {
                cur.push(c);
            }
        } else if c == '"' {
            quoted = true;
        } else if c == delim {
            out.push(trim(&cur));
            cur.clear();
        } else {
            cur.push(c);
        }
    }
    out.push(trim(&cur));
    out
}

fn detect_delimiter(line: &str) -> char {
    let mut best = ',';
    let mut best_count = 0;
    for d in [',', '\t', ';'] {
        let mut count = 0;
        let mut quoted = false;
        for c in line.chars() {
            if c == '"' {
                quoted = !quoted;
            }
            if !quoted && c == d {
                count += 1;
            }
        }
        if count > best_count {
            best_count = count;
            best = d;
        }
    }
    best
}

fn apply_csv_header(tokens: &[String], schema: &mut CsvSchema) {
    for (i, tok) in tokens.iter().enumerate() {
        let name = normalize_col_name(tok);
        if name.is_empty() {
            continue;
        }
        if name == "ts"
            || name == "timestamp"
            || name == "time"
            || name == "datetime"
            || name == "date"
        {
            schema.ts = i as i32;
        } else if name == "last" || name == "price" || name == "px" {
            schema.last = i as i32;
        } else if name == "symbol" || name == "code" || name == "instrument" {
            schema.symbol = i as i32;
        } else if name == "tradingday" || name == "day" {
            schema.trading_day = i as i32;
        } else if name == "volume" || name == "vol" {
            schema.volume = i as i32;
        } else if name == "open" {
            schema.open = i as i32;
        } else if name == "high" {
            schema.high = i as i32;
        } else if name == "low" {
            schema.low = i as i32;
        } else if name == "preclose" {
            schema.pre_close = i as i32;
        } else if name == "openinterest" || name == "oi" {
            schema.open_interest = i as i32;
        } else if name == "upperlimit" {
            schema.upper_limit = i as i32;
        } else if name == "lowerlimit" {
            schema.lower_limit = i as i32;
        } else if name == "bids" {
            schema.bids = i as i32;
        } else if name == "asks" {
            schema.asks = i as i32;
        } else if name.starts_with("bid") || name.starts_with("ask") {
            let side = if name.as_bytes()[0] == b'b' { 'b' } else { 'a' };
            let rest = &name[3..];
            let bytes = rest.as_bytes();
            let mut pos = 0usize;
            let mut idx = 0i32;
            let mut have_idx = false;
            while pos < bytes.len() && bytes[pos].is_ascii_digit() {
                idx = idx * 10 + (bytes[pos] - b'0') as i32;
                pos += 1;
                have_idx = true;
            }
            if !have_idx {
                continue;
            }
            let tail = &rest[pos..];
            let is_vol = tail == "vol" || tail == "volume" || tail == "qty" || tail == "size";
            if !tail.is_empty() && !is_vol && tail != "px" && tail != "price" {
                continue;
            }
            // Header indices are 1..5; internally levels are 0..4.
            if let Some(target) = level_column_target(schema, side, idx - 1, is_vol) {
                *target = i as i32;
            }
        }
    }
}

fn apply_csv_default_schema(ncols: usize, schema: &mut CsvSchema) {
    schema.ts = 0;
    schema.last = 1;
    if ncols == 3 {
        schema.volume = 2;
        return;
    }
    if ncols >= 6 {
        schema.bid_cols[0].px = 2;
        schema.bid_cols[0].vol = 3;
        schema.ask_cols[0].px = 4;
        schema.ask_cols[0].vol = 5;
    }
    if ncols >= 7 {
        schema.volume = 6;
    }
    if ncols >= 8 {
        schema.symbol = 7;
    }
    if ncols >= 9 {
        schema.trading_day = 8;
    }
}

fn csv_cell(cells: &[String], idx: i32) -> &str {
    if idx < 0 || idx as usize >= cells.len() {
        ""
    } else {
        cells[idx as usize].as_str()
    }
}

#[allow(clippy::too_many_arguments)]
fn csv_optional_double(
    cells: &[String],
    idx: i32,
    line_no: usize,
    name: &str,
    dst: &mut f64,
    present: &mut bool,
    error: &mut String,
) -> bool {
    let raw = csv_cell(cells, idx);
    if raw.is_empty() {
        *present = false;
        return true;
    }
    let mut v = 0.0;
    if !parse_double_strict(raw, &mut v) {
        *error = format!("CSV 第 {} 行 {} 不是数值: {}", line_no, name, raw);
        return false;
    }
    *dst = v;
    *present = true;
    true
}

fn parse_csv_ticks(text: &str, out: &mut Vec<Tick>, error: &mut String) -> bool {
    let mut lines: Vec<String> = text
        .split('\n')
        .map(|line| line.strip_suffix('\r').unwrap_or(line).to_string())
        .collect();
    let mut li = 0usize;
    if !lines.is_empty()
        && lines[0].len() >= 3
        && lines[0].as_bytes()[0] == 0xEF
        && lines[0].as_bytes()[1] == 0xBB
        && lines[0].as_bytes()[2] == 0xBF
    {
        lines[0].replace_range(0..3, "");
    }
    while li < lines.len() {
        let t = trim(&lines[li]);
        if t.is_empty() || t.starts_with('#') {
            li += 1;
            continue;
        }
        break;
    }
    if li >= lines.len() {
        *error = "CSV 为空".to_string();
        return false;
    }

    let delim = detect_delimiter(&lines[li]);
    let first_tokens = parse_csv_line(&lines[li], delim);
    let mut is_header = false;
    for tok in &first_tokens {
        if is_known_col_name(&normalize_col_name(tok)) {
            is_header = true;
            break;
        }
    }
    let mut schema = CsvSchema::default();
    if is_header {
        apply_csv_header(&first_tokens, &mut schema);
        li += 1;
    }
    if schema.ts < 0 || schema.last < 0 {
        if is_header {
            *error = "CSV 表头缺少 ts/last 列".to_string();
            return false;
        }
        apply_csv_default_schema(first_tokens.len(), &mut schema);
    }

    while li < lines.len() {
        let raw_line = &lines[li];
        let trimmed_line = trim(raw_line);
        if trimmed_line.is_empty() || trimmed_line.starts_with('#') {
            li += 1;
            continue;
        }
        let cells = parse_csv_line(raw_line, delim);

        let mut t = Tick::default();
        let ts_raw = csv_cell(&cells, schema.ts);
        if ts_raw.is_empty() {
            *error = format!("CSV 第 {} 行缺少 ts", li + 1);
            return false;
        }
        let parsed_ts = match parse_ts_string(ts_raw) {
            Some(v) => v,
            None => {
                *error = format!("CSV 第 {} 行 ts 无法解析: {}", li + 1, ts_raw);
                return false;
            }
        };
        t.ts = parsed_ts;
        let last_raw = csv_cell(&cells, schema.last);
        let mut last_px = 0.0;
        if last_raw.is_empty()
            || !parse_double_strict(last_raw, &mut last_px)
            || last_px <= 0.0
        {
            *error = format!("CSV 第 {} 行 last 必须为正数: {}", li + 1, last_raw);
            return false;
        }
        t.last = last_px;
        t.symbol = csv_cell(&cells, schema.symbol).to_string();
        if schema.trading_day >= 0 {
            let td = csv_cell(&cells, schema.trading_day);
            if !td.is_empty() {
                // Accept both "20261209" and "2026-12-09".
                let mut normalized = normalize_trading_day_string(td);
                if normalized.is_empty() {
                    let mut v = 0.0;
                    if parse_double_strict(td, &mut v) {
                        normalized = trading_day_from_number(v);
                    }
                }
                t.trading_day = normalized;
            }
        }
        let mut present = false;
        if !csv_optional_double(
            &cells,
            schema.volume,
            li + 1,
            "volume",
            &mut t.volume,
            &mut present,
            error,
        ) {
            return false;
        }
        if !csv_optional_double(
            &cells,
            schema.open,
            li + 1,
            "open",
            &mut t.open,
            &mut present,
            error,
        ) {
            return false;
        }
        if !csv_optional_double(
            &cells,
            schema.high,
            li + 1,
            "high",
            &mut t.high,
            &mut present,
            error,
        ) {
            return false;
        }
        if !csv_optional_double(
            &cells,
            schema.low,
            li + 1,
            "low",
            &mut t.low,
            &mut present,
            error,
        ) {
            return false;
        }
        if !csv_optional_double(
            &cells,
            schema.pre_close,
            li + 1,
            "pre_close",
            &mut t.pre_close,
            &mut present,
            error,
        ) {
            return false;
        }
        if !csv_optional_double(
            &cells,
            schema.open_interest,
            li + 1,
            "open_interest",
            &mut t.open_interest,
            &mut present,
            error,
        ) {
            return false;
        }
        if !csv_optional_double(
            &cells,
            schema.upper_limit,
            li + 1,
            "upper_limit",
            &mut t.upper_limit,
            &mut present,
            error,
        ) {
            return false;
        }
        if !csv_optional_double(
            &cells,
            schema.lower_limit,
            li + 1,
            "lower_limit",
            &mut t.lower_limit,
            &mut present,
            error,
        ) {
            return false;
        }
        for side in 0..2 {
            let cols = if side == 0 {
                schema.bid_cols
            } else {
                schema.ask_cols
            };
            let dst = if side == 0 {
                &mut t.bids
            } else {
                &mut t.asks
            };
            for i in 0..BOOK_LEVELS {
                let c = cols[i];
                if c.px < 0 {
                    continue;
                }
                let mut px = 0.0;
                let mut vol = 0.0;
                let mut has_px = false;
                let mut has_vol = false;
                if !csv_optional_double(
                    &cells,
                    c.px,
                    li + 1,
                    if side == 0 { "bid_px" } else { "ask_px" },
                    &mut px,
                    &mut has_px,
                    error,
                ) {
                    return false;
                }
                if !csv_optional_double(
                    &cells,
                    c.vol,
                    li + 1,
                    if side == 0 { "bid_vol" } else { "ask_vol" },
                    &mut vol,
                    &mut has_vol,
                    error,
                ) {
                    return false;
                }
                if has_px {
                    dst[i] = Level {
                        px,
                        vol: if has_vol { vol } else { 1e9 },
                    };
                }
            }
            let json_col = if side == 0 { schema.bids } else { schema.asks };
            let raw_json = csv_cell(&cells, json_col);
            if !raw_json.is_empty() {
                let parsed = match Json::parse(raw_json) {
                    Ok(v) => v,
                    Err(jerr) => {
                        *error = format!(
                            "CSV 第 {} 行盘口 JSON 无效: {}",
                            li + 1,
                            jerr
                        );
                        return false;
                    }
                };
                let mut lerr = String::new();
                if !parse_levels_json(&parsed, dst, &mut lerr) {
                    *error = format!("CSV 第 {} 行盘口无效: {}", li + 1, lerr);
                    return false;
                }
            }
        }
        out.push(t);
        li += 1;
    }
    true
}

fn json_get<'a>(item: &'a Json, keys: &[&str]) -> Option<&'a Json> {
    for &k in keys {
        if item.contains(k) {
            return Some(item.at(k));
        }
    }
    None
}

#[allow(clippy::too_many_arguments)]
fn json_num(
    item: &Json,
    keys: &[&str],
    def: f64,
    required: bool,
    name: &str,
    index: usize,
    error: &mut String,
    dst: &mut f64,
) -> bool {
    let v = match json_get(item, keys) {
        Some(v) => v,
        None => {
            if required {
                *error = format!("JSON tick #{} 缺少 {}", index, name);
                return false;
            }
            *dst = def;
            return true;
        }
    };
    if !v.is_number() {
        *error = format!("JSON tick #{} 的 {} 不是数值", index, name);
        return false;
    }
    *dst = v.as_number();
    true
}

fn parse_json_ticks(text: &str, out: &mut Vec<Tick>, error: &mut String) -> bool {
    let root = match Json::parse(text) {
        Ok(v) => v,
        Err(jerr) => {
            *error = jerr;
            return false;
        }
    };
    let mut items: Vec<&Json> = Vec::new();
    if root.is_array() {
        items.extend(root.array().iter());
    } else if root.is_object() {
        if root.at("ticks").is_array() {
            items.extend(root.at("ticks").array().iter());
        } else if root.at("data").is_array() {
            items.extend(root.at("data").array().iter());
        } else if root.contains("ts") || root.contains("last") || root.contains("price") {
            items.push(&root);
        } else {
            *error = "JSON 根应为 tick 数组、{ticks:[...]} 或单个 tick 对象".to_string();
            return false;
        }
    } else {
        *error = "JSON 根类型非法".to_string();
        return false;
    }

    for (idx, item) in items.iter().enumerate() {
        let index = idx + 1;
        if !item.is_object() {
            *error = format!("JSON tick #{} 不是对象", index);
            return false;
        }

        let mut t = Tick::default();
        let tsv = match json_get(item, &["ts", "timestamp", "time", "datetime"]) {
            Some(v) => v,
            None => {
                *error = format!("JSON tick #{} 缺少 ts", index);
                return false;
            }
        };
        if tsv.is_number() {
            t.ts = normalize_epoch(tsv.as_number());
        } else if tsv.is_string() {
            match parse_ts_string(tsv.as_string()) {
                Some(v) => t.ts = v,
                None => {
                    *error = format!("JSON tick #{} 的 ts 无法解析", index);
                    return false;
                }
            }
        } else {
            *error = format!("JSON tick #{} 的 ts 类型非法", index);
            return false;
        }

        let mut last = 0.0;
        if !json_num(
            item,
            &["last", "price", "px"],
            0.0,
            true,
            "last",
            index,
            error,
            &mut last,
        ) {
            return false;
        }
        if last <= 0.0 {
            *error = format!("JSON tick #{} 的 last 必须为正数", index);
            return false;
        }
        t.last = last;
        if !json_num(item, &["open"], 0.0, false, "open", index, error, &mut t.open) {
            return false;
        }
        if !json_num(item, &["high"], 0.0, false, "high", index, error, &mut t.high) {
            return false;
        }
        if !json_num(item, &["low"], 0.0, false, "low", index, error, &mut t.low) {
            return false;
        }
        if !json_num(
            item,
            &["pre_close", "preClose"],
            0.0,
            false,
            "pre_close",
            index,
            error,
            &mut t.pre_close,
        ) {
            return false;
        }
        if !json_num(
            item,
            &["volume", "vol"],
            0.0,
            false,
            "volume",
            index,
            error,
            &mut t.volume,
        ) {
            return false;
        }
        if !json_num(
            item,
            &["open_interest", "openInterest", "oi"],
            0.0,
            false,
            "open_interest",
            index,
            error,
            &mut t.open_interest,
        ) {
            return false;
        }
        if !json_num(
            item,
            &["upper_limit", "upperLimit"],
            0.0,
            false,
            "upper_limit",
            index,
            error,
            &mut t.upper_limit,
        ) {
            return false;
        }
        if !json_num(
            item,
            &["lower_limit", "lowerLimit"],
            0.0,
            false,
            "lower_limit",
            index,
            error,
            &mut t.lower_limit,
        ) {
            return false;
        }

        if let Some(sym) = json_get(item, &["symbol", "code", "instrument"]) {
            if sym.is_string() {
                t.symbol = sym.as_string().to_string();
            } else if sym.is_number() {
                t.symbol = format!("{}", sym.as_number() as i64);
            } else {
                *error = format!("JSON tick #{} 的 symbol 类型非法", index);
                return false;
            }
        }
        if let Some(td) = json_get(item, &["trading_day", "tradingDay", "day"]) {
            if td.is_string() {
                t.trading_day = normalize_trading_day_string(td.as_string());
            } else if td.is_number() {
                t.trading_day = trading_day_from_number(td.as_number());
            } else {
                *error = format!("JSON tick #{} 的 trading_day 类型非法", index);
                return false;
            }
        }
        for side in 0..2 {
            let key = if side == 0 { "bids" } else { "asks" };
            if let Some(book) = json_get(item, &[key]) {
                let mut lerr = String::new();
                let ok = if side == 0 {
                    parse_levels_json(book, &mut t.bids, &mut lerr)
                } else {
                    parse_levels_json(book, &mut t.asks, &mut lerr)
                };
                if !ok {
                    *error = format!("JSON tick #{} 盘口无效: {}", index, lerr);
                    return false;
                }
            }
        }
        out.push(t);
    }
    true
}

fn read_text_file(path: &str, out: &mut String, error: &mut String) -> bool {
    let bytes = match fs::read(path) {
        Ok(b) => b,
        Err(_) => {
            *error = format!("{}: 无法读取文件", path);
            return false;
        }
    };
    match String::from_utf8(bytes) {
        Ok(text) => {
            *out = text;
            true
        }
        Err(_) => {
            *error = format!("{}: 读取失败", path);
            false
        }
    }
}

fn load_ticks_file(path: &str, out: &mut Vec<Tick>, error: &mut String) -> bool {
    let mut text = String::new();
    if !read_text_file(path, &mut text, error) {
        return false;
    }
    let mut i = 0usize;
    let bom = text.as_bytes().len() >= 3
        && text.as_bytes()[0] == 0xEF
        && text.as_bytes()[1] == 0xBB
        && text.as_bytes()[2] == 0xBF;
    if bom {
        i = 3;
    }
    while i < text.len() && is_c_space_byte(text.as_bytes()[i]) {
        i += 1;
    }
    if i >= text.len() {
        *error = format!("{}: 文件为空", path);
        return false;
    }
    if bom {
        text.replace_range(0..3, "");
        i -= 3;
    }
    if i >= text.len() {
        *error = format!("{}: 文件为空", path);
        return false;
    }
    let mut load_error = String::new();
    let b = text.as_bytes()[i];
    let ok = if b == b'[' || b == b'{' {
        parse_json_ticks(&text, out, &mut load_error)
    } else {
        parse_csv_ticks(&text, out, &mut load_error)
    };
    if !ok {
        *error = format!("{}: {}", path, load_error);
        return false;
    }
    true
}

// ---------------------------------------------------------------------------
// Report building / serialization
// ---------------------------------------------------------------------------

#[derive(Clone, Debug, Default)]
pub struct RStatsOut {
    pub n: i32,
    pub mean: f64,
    pub median: f64,
    pub win: f64, // percent
    pub t: f64,
    pub sum: f64,
}

#[derive(Clone, Debug, Default)]
pub struct HalfROut {
    pub first_mean: f64,
    pub first_n: i32,
    pub second_mean: f64,
    pub second_n: i32,
    pub same_sign: bool,
}

#[derive(Clone, Debug, Default)]
pub struct EqStatsOut {
    pub init: f64,
    pub end: f64,
    pub return_pct: f64,
    pub max_dd_pct: f64,
}

#[derive(Clone, Debug, Default)]
pub struct RiskOut {
    pub days: i32,
    pub active_days: i32,
    pub win_days_pct: f64,
    pub annual_return_pct: f64,
    pub annual_vol_pct: f64,
    pub sharpe: f64,
    pub sortino: f64,
    pub calmar: f64,
}

#[derive(Clone, Debug, Default)]
pub struct CostOut {
    pub fees: f64,
    pub fee_pct_equity: f64,
    pub gross_pnl: f64,
    pub fee_over_gross_pct: f64,
}

#[derive(Clone, Debug, Default)]
pub struct SymbolOut {
    pub symbol: String,
    pub legs: i32,
    pub rounds: i32,
    pub r: RStatsOut,
    pub net_per_risk: f64,
    pub gross_pnl: f64,
    pub fees: f64,
    pub exits: BTreeMap<String, i32>,
}

#[derive(Clone, Debug, Default)]
pub struct Report {
    pub strategy: String,
    pub symbol: String,
    pub start: String,
    pub end: String,
    pub tf: i32,
    pub fee_mult: f64,
    pub bar_from_cache: bool,

    // Portfolio fields: present iff this run used the portfolio entry point.
    pub symbols: Option<Vec<String>>,
    pub bar_cache_by_symbol: Option<BTreeMap<String, bool>>,
    pub per_symbol: Option<Vec<SymbolOut>>,

    pub bars: i32,
    pub legs: i32,
    pub rounds: i32,
    pub rejected: i32,

    pub r: RStatsOut,
    pub net_per_risk: f64,
    pub half: HalfROut,
    pub equity: EqStatsOut,
    pub risk: RiskOut,
    pub cost: CostOut,
    pub exits: BTreeMap<String, i32>,
    pub warnings: Vec<String>,
}

fn finite_or_zero(v: f64) -> f64 {
    if v.is_finite() {
        v
    } else {
        0.0
    }
}

fn number_json(v: f64) -> Json {
    Json::Number(finite_or_zero(v))
}

fn make_rstats(st: &Stats) -> RStatsOut {
    RStatsOut {
        n: st.n,
        mean: st.mean_r,
        median: st.median_r,
        win: st.win_rate,
        t: st.t_stat,
        sum: st.sum_r,
    }
}

fn rstats_json(st: &RStatsOut) -> Json {
    let mut o: BTreeMap<String, Json> = BTreeMap::new();
    o.insert("n".to_string(), Json::from(st.n));
    o.insert("mean".to_string(), number_json(st.mean));
    o.insert("median".to_string(), number_json(st.median));
    o.insert("win_pct".to_string(), number_json(st.win));
    o.insert("t".to_string(), number_json(st.t));
    o.insert("sum".to_string(), number_json(st.sum));
    Json::Object(o)
}

fn symbol_out_json(x: &SymbolOut) -> Json {
    let mut o: BTreeMap<String, Json> = BTreeMap::new();
    o.insert("symbol".to_string(), Json::String(x.symbol.clone()));
    o.insert("legs".to_string(), Json::from(x.legs));
    o.insert("rounds".to_string(), Json::from(x.rounds));
    o.insert("r".to_string(), rstats_json(&x.r));
    o.insert("net_per_risk".to_string(), number_json(x.net_per_risk));
    o.insert("gross_pnl".to_string(), number_json(x.gross_pnl));
    o.insert("fees".to_string(), number_json(x.fees));
    if !x.exits.is_empty() {
        let mut exits: BTreeMap<String, Json> = BTreeMap::new();
        for (reason, count) in &x.exits {
            exits.insert(reason.clone(), Json::from(*count));
        }
        o.insert("exits".to_string(), Json::Object(exits));
    }
    Json::Object(o)
}

fn csv_escape(field: &str) -> String {
    let mut need_quote = false;
    for c in field.chars() {
        if c == ',' || c == '"' || c == '\n' || c == '\r' {
            need_quote = true;
            break;
        }
    }
    if !need_quote {
        return field.to_string();
    }
    let mut out = String::from("\"");
    for c in field.chars() {
        if c == '"' {
            out.push_str("\"\"");
        } else {
            out.push(c);
        }
    }
    out.push('"');
    out
}

fn c_format_double(fmt: &str, v: f64) -> String {
    let mut cfmt = Vec::with_capacity(fmt.len() + 1);
    cfmt.extend_from_slice(fmt.as_bytes());
    cfmt.push(0);
    let mut buf = [0u8; 64];
    let n = unsafe {
        snprintf(
            buf.as_mut_ptr() as *mut c_char,
            buf.len(),
            cfmt.as_ptr() as *const c_char,
            v,
        )
    };
    if n <= 0 {
        return String::new();
    }
    let len = (n as usize).min(buf.len() - 1);
    String::from_utf8_lossy(&buf[..len]).into_owned()
}

fn format_double(v: f64, precision: i32) -> String {
    c_format_double(&format!("%.{}f", precision), v)
}

// ---------------------------------------------------------------------------
// CLI / runner implementation
// ---------------------------------------------------------------------------

#[derive(Clone, Debug)]
pub struct CliOptions {
    pub symbol: String,
    pub symbols_spec: String,
    pub strategy: String,
    pub param: String,
    pub start: String,
    pub end: String,
    pub equity: f64,
    pub risk: f64,
    pub max_lots: f64,
    pub margin_cap: f64,
    pub tag: String,
    pub flat_before: i32,
    pub tf: i32,
    pub fee_mult: f64,
    pub out_csv: String,
    pub json: bool,
    pub report_json: String,
    pub verbose: bool,
    pub contract: String,
    pub spec_file: String,
    pub dump_spec: bool,
    pub list: bool,
    pub help: bool,
    pub data_files: Vec<String>,
    pub td_url: String,
    pub td_user: String,
    pub td_pass: String,
    pub td_config: String,
    pub cache_dir: String,
}

impl Default for CliOptions {
    fn default() -> Self {
        Self {
            symbol: String::new(),
            symbols_spec: String::new(),
            strategy: String::new(),
            param: "{}".to_string(),
            start: "2023-01-01".to_string(),
            end: "2026-11-01".to_string(),
            equity: 100000.0,
            risk: 1000.0,
            max_lots: 0.0,
            margin_cap: 40.0,
            tag: String::new(),
            flat_before: 30,
            tf: 30,
            fee_mult: 1.0,
            out_csv: String::new(),
            json: false,
            report_json: String::new(),
            verbose: false,
            contract: String::new(),
            spec_file: String::new(),
            dump_spec: false,
            list: false,
            help: false,
            data_files: Vec::new(),
            td_url: String::new(),
            td_user: "root".to_string(),
            td_pass: "taosdata".to_string(),
            td_config: String::new(),
            cache_dir: default_cache_dir(),
        }
    }
}

fn print_usage() {
    println!(concat!(
        "用法: moon_runner -strategy NAME (-symbol CODE | -symbols CODE,CODE) [-data FILE | -td-url HOST[:PORT]] [选项]\n",
        "\n",
        "数据源（二选一；同时给 -data 时优先本地文件）：\n",
        "  -data PATH             tick 文件（CSV 或 JSON），可重复；也可写 SYMBOL=PATH\n",
        "                         CSV 表头支持 ts,last,symbol,trading_day,volume,bid1,bid1_vol,ask1,ask1_vol...\n",
        "                         JSON 支持 tick 对象数组或 {{ticks:[{{ts,last,bids:[{{px,vol}}],asks:[...]}}]}}\n",
        "  -td-url HOST[:PORT]    TDengine C 接口（libtaos）直连 ctp.market 主连表；默认端口 6030\n",
        "                         需要原生 taosd 地址（不支持 ws:// / http:// 的 6041 适配器地址）\n",
        "  -td-user USER          TDengine 用户名（默认 root）\n",
        "  -td-pass PASS          TDengine 密码（默认 taosdata）\n",
        "  -td-config DIR         可选 TDengine 客户端配置目录（含 taos.cfg；同 TAOS_CONFIG_DIR）\n",
        "  -cache DIR             合成 bar 本地缓存目录（默认 ~/.cache/moon；空=不缓存，TDengine 模式用）\n",
        "\n",
        "常用选项：\n",
        "  -symbol CODE           单品种回测（详细报告）\n",
        "  -symbols A,B           组合回测（共享账户/保证金；按代码排序）\n",
        "  -strategy NAME         策略名（-list 查看已注册策略）\n",
        "  -param JSON            策略参数 JSON（如 '{{\"fast\":5,\"slow\":20}}'）\n",
        "  -start YYYY-MM-DD      开始日期（CST，默认 2023-01-01）\n",
        "  -end YYYY-MM-DD        结束日期，不含当日（默认 2026-11-01）\n",
        "  -equity N              初始权益（默认 100000）\n",
        "  -risk N                单笔风险预算（元，默认 1000）\n",
        "  -maxlots N             手数上限（默认 0=不限）\n",
        "  -margin-cap PCT        保证金占用上限，占权益百分比（默认 40）\n",
        "  -flat-before MIN       时段结束前多少分钟强平（默认 30，0=关闭）\n",
        "  -tf MIN                合成周期（分钟，默认 30）\n",
        "  -fee-mult N            费率倍数（默认 1）\n",
        "  -tag TAG               多臂统计标签；空=按策略名+输入指纹自动生成\n",
        "  -contract CODE         具体合约（启用按合约/月份分化的规则）\n",
        "  -spec FILE             品种参数 JSON（原子校验后覆盖内置表）\n",
        "  -out FILE              逐笔明细 CSV 输出路径\n",
        "  -json                  以 JSON 报告输出到 stdout（替代文本报告）\n",
        "  -report-json FILE      另存 JSON 报告文件\n",
        "  -verbose               打印策略 signal/log\n",
        "  -list                  列出已注册策略\n",
        "  -dump-spec             导出当前品种规格为 JSON\n",
        "  -h, -help              显示本帮助"
    ));
}

fn cli_need_value(args: &[String], i: &mut usize, inline: &Option<String>) -> Option<String> {
    if let Some(v) = inline {
        return Some(v.clone());
    }
    if *i + 1 < args.len() {
        *i += 1;
        return Some(args[*i].clone());
    }
    None
}

fn cli_take_string(
    args: &[String],
    i: &mut usize,
    inline: &Option<String>,
    flag: &str,
    dst: &mut String,
    error: &mut String,
) -> bool {
    match cli_need_value(args, i, inline) {
        Some(v) => {
            *dst = v;
            true
        }
        None => {
            *error = format!("选项 -{} 缺少参数", flag);
            false
        }
    }
}

fn cli_take_double(
    args: &[String],
    i: &mut usize,
    inline: &Option<String>,
    flag: &str,
    dst: &mut f64,
    error: &mut String,
) -> bool {
    match cli_need_value(args, i, inline) {
        Some(v) => {
            let mut parsed = 0.0;
            if !parse_double_strict(&v, &mut parsed) {
                *error = format!("选项 -{} 不是有效数值: {}", flag, v);
                return false;
            }
            *dst = parsed;
            true
        }
        None => {
            *error = format!("选项 -{} 缺少参数", flag);
            false
        }
    }
}

fn cli_take_int(
    args: &[String],
    i: &mut usize,
    inline: &Option<String>,
    flag: &str,
    dst: &mut i32,
    error: &mut String,
) -> bool {
    match cli_need_value(args, i, inline) {
        Some(v) => {
            let mut parsed = 0;
            if !parse_int_strict(&v, &mut parsed) {
                *error = format!("选项 -{} 不是有效整数: {}", flag, v);
                return false;
            }
            *dst = parsed;
            true
        }
        None => {
            *error = format!("选项 -{} 缺少参数", flag);
            false
        }
    }
}

fn cli_get_bool(
    inline: &Option<String>,
    flag: &str,
    dst: &mut bool,
    error: &mut String,
) -> bool {
    match inline {
        None => {
            *dst = true;
            true
        }
        Some(v) => {
            let mut parsed = false;
            if !parse_bool_value(v, &mut parsed) {
                *error = format!("选项 -{} 需要布尔值", flag);
                return false;
            }
            *dst = parsed;
            true
        }
    }
}

fn parse_cli(args: &[String], o: &mut CliOptions, error: &mut String) -> bool {
    let mut i = 0usize;
    while i < args.len() {
        let arg = args[i].clone();
        if arg == "--" {
            if i + 1 < args.len() {
                *error = format!("不支持位置参数: {}", args[i + 1]);
                return false;
            }
            break;
        }
        if arg.len() < 2 || !arg.starts_with('-') {
            *error = format!("不支持位置参数: {}", arg);
            return false;
        }
        let lead = if arg.as_bytes()[1] == b'-' { 2 } else { 1 };
        let body = &arg[lead..];
        if body.is_empty() {
            *error = "空选项".to_string();
            return false;
        }
        let mut name = body.to_string();
        let mut inline_value: Option<String> = None;
        if let Some(eq) = body.find('=') {
            name = body[..eq].to_string();
            inline_value = Some(body[eq + 1..].to_string());
        }
        name = name
            .chars()
            .map(|c| {
                if c == '_' {
                    '-'
                } else if c.is_ascii() {
                    c.to_ascii_lowercase()
                } else {
                    c
                }
            })
            .collect();

        if name == "symbol" {
            if !cli_take_string(args, &mut i, &inline_value, "symbol", &mut o.symbol, error) {
                return false;
            }
        } else if name == "symbols" {
            if !cli_take_string(
                args,
                &mut i,
                &inline_value,
                "symbols",
                &mut o.symbols_spec,
                error,
            ) {
                return false;
            }
        } else if name == "strategy" {
            if !cli_take_string(
                args,
                &mut i,
                &inline_value,
                "strategy",
                &mut o.strategy,
                error,
            ) {
                return false;
            }
        } else if name == "param" {
            if !cli_take_string(args, &mut i, &inline_value, "param", &mut o.param, error) {
                return false;
            }
        } else if name == "start" {
            if !cli_take_string(args, &mut i, &inline_value, "start", &mut o.start, error) {
                return false;
            }
        } else if name == "end" {
            if !cli_take_string(args, &mut i, &inline_value, "end", &mut o.end, error) {
                return false;
            }
        } else if name == "equity" {
            if !cli_take_double(args, &mut i, &inline_value, "equity", &mut o.equity, error) {
                return false;
            }
        } else if name == "risk" {
            if !cli_take_double(args, &mut i, &inline_value, "risk", &mut o.risk, error) {
                return false;
            }
        } else if name == "maxlots" || name == "max-lots" {
            if !cli_take_double(
                args,
                &mut i,
                &inline_value,
                "maxlots",
                &mut o.max_lots,
                error,
            ) {
                return false;
            }
        } else if name == "margin-cap" {
            if !cli_take_double(
                args,
                &mut i,
                &inline_value,
                "margin-cap",
                &mut o.margin_cap,
                error,
            ) {
                return false;
            }
        } else if name == "tag" {
            if !cli_take_string(args, &mut i, &inline_value, "tag", &mut o.tag, error) {
                return false;
            }
        } else if name == "flat-before" {
            if !cli_take_int(
                args,
                &mut i,
                &inline_value,
                "flat-before",
                &mut o.flat_before,
                error,
            ) {
                return false;
            }
        } else if name == "tf" {
            if !cli_take_int(args, &mut i, &inline_value, "tf", &mut o.tf, error) {
                return false;
            }
        } else if name == "fee-mult" {
            if !cli_take_double(
                args,
                &mut i,
                &inline_value,
                "fee-mult",
                &mut o.fee_mult,
                error,
            ) {
                return false;
            }
        } else if name == "out" {
            if !cli_take_string(args, &mut i, &inline_value, "out", &mut o.out_csv, error) {
                return false;
            }
        } else if name == "json" {
            if !cli_get_bool(&inline_value, "json", &mut o.json, error) {
                return false;
            }
        } else if name == "report-json" {
            if !cli_take_string(
                args,
                &mut i,
                &inline_value,
                "report-json",
                &mut o.report_json,
                error,
            ) {
                return false;
            }
        } else if name == "verbose" {
            if !cli_get_bool(&inline_value, "verbose", &mut o.verbose, error) {
                return false;
            }
        } else if name == "contract" {
            if !cli_take_string(
                args,
                &mut i,
                &inline_value,
                "contract",
                &mut o.contract,
                error,
            ) {
                return false;
            }
        } else if name == "spec" {
            if !cli_take_string(
                args,
                &mut i,
                &inline_value,
                "spec",
                &mut o.spec_file,
                error,
            ) {
                return false;
            }
        } else if name == "dump-spec" {
            if !cli_get_bool(&inline_value, "dump-spec", &mut o.dump_spec, error) {
                return false;
            }
        } else if name == "list" {
            if !cli_get_bool(&inline_value, "list", &mut o.list, error) {
                return false;
            }
        } else if name == "data" {
            let mut path = String::new();
            if !cli_take_string(args, &mut i, &inline_value, "data", &mut path, error) {
                return false;
            }
            o.data_files.push(path);
        } else if name == "help" || name == "h" {
            o.help = true;
        } else if name == "td-url" {
            if !cli_take_string(args, &mut i, &inline_value, "td-url", &mut o.td_url, error) {
                return false;
            }
        } else if name == "td-user" {
            if !cli_take_string(args, &mut i, &inline_value, "td-user", &mut o.td_user, error) {
                return false;
            }
        } else if name == "td-pass" {
            if !cli_take_string(args, &mut i, &inline_value, "td-pass", &mut o.td_pass, error) {
                return false;
            }
        } else if name == "td-config" {
            if !cli_take_string(
                args,
                &mut i,
                &inline_value,
                "td-config",
                &mut o.td_config,
                error,
            ) {
                return false;
            }
        } else if name == "cache" {
            if !cli_take_string(args, &mut i, &inline_value, "cache", &mut o.cache_dir, error) {
                return false;
            }
        } else {
            *error = format!("未知选项: {}", arg);
            return false;
        }
        i += 1;
    }
    true
}

fn spec_to_json(s: &Spec) -> Json {
    let mut o: BTreeMap<String, Json> = BTreeMap::new();
    o.insert("code".to_string(), Json::String(s.code.clone()));
    o.insert("exchange".to_string(), Json::String(s.exchange.clone()));
    o.insert("mult".to_string(), number_json(s.mult));
    o.insert("marginRate".to_string(), number_json(s.margin_rate));
    o.insert("feeOpen".to_string(), number_json(s.fee_open));
    o.insert("feeClose".to_string(), number_json(s.fee_close));
    o.insert("feeToday".to_string(), number_json(s.fee_today));
    if s.fee_by_money {
        o.insert("feeByMoney".to_string(), Json::Bool(true));
    }
    if s.night_end != 0 {
        o.insert("nightEnd".to_string(), Json::from(s.night_end));
    }
    if s.day_end != 0 {
        o.insert("dayEnd".to_string(), Json::from(s.day_end));
    }
    if !s.rules.is_empty() {
        let mut rules: Vec<Json> = Vec::new();
        for r in &s.rules {
            let mut ro: BTreeMap<String, Json> = BTreeMap::new();
            if !r.contracts.is_empty() {
                let cs: Vec<Json> = r
                    .contracts
                    .iter()
                    .map(|c| Json::String(c.clone()))
                    .collect();
                ro.insert("contracts".to_string(), Json::Array(cs));
            }
            if !r.months.is_empty() {
                let ms: Vec<Json> = r.months.iter().map(|m| Json::from(*m)).collect();
                ro.insert("months".to_string(), Json::Array(ms));
            }
            if let Some(v) = r.mult {
                ro.insert("mult".to_string(), number_json(v));
            }
            if let Some(v) = r.margin_rate {
                ro.insert("marginRate".to_string(), number_json(v));
            }
            if let Some(v) = r.fee_open {
                ro.insert("feeOpen".to_string(), number_json(v));
            }
            if let Some(v) = r.fee_close {
                ro.insert("feeClose".to_string(), number_json(v));
            }
            if let Some(v) = r.fee_today {
                ro.insert("feeToday".to_string(), number_json(v));
            }
            if let Some(v) = r.fee_by_money {
                ro.insert("feeByMoney".to_string(), Json::Bool(v));
            }
            rules.push(Json::Object(ro));
        }
        o.insert("rules".to_string(), Json::Array(rules));
    }
    Json::Object(o)
}

fn print_dump_specs() {
    let sf = dump_specs();
    let mut root: BTreeMap<String, Json> = BTreeMap::new();
    if !sf.note.is_empty() {
        root.insert("note".to_string(), Json::String(sf.note));
    }
    let specs: Vec<Json> = sf.specs.iter().map(spec_to_json).collect();
    root.insert("specs".to_string(), Json::Array(specs));
    println!("{}", Json::Object(root).dump(2));
}

fn fnv_hex(payload: &str) -> String {
    let mut h: u64 = 1469598103934665603;
    for c in payload.bytes() {
        h ^= c as u64;
        h = h.wrapping_mul(1099511628211);
    }
    format!("{:016x}", h)
}

fn fmt_g(v: f64) -> String {
    c_format_double("%.12g", v)
}

fn bool_str(v: bool) -> &'static str {
    if v {
        "true"
    } else {
        "false"
    }
}

fn hash_params(ss: &mut String, strategy: &str, params: &Params) {
    ss.push_str(strategy);
    ss.push('|');
    for (k, v) in params {
        let _ = write!(ss, "{}={};", k, fmt_g(*v));
    }
}

#[allow(clippy::too_many_arguments)]
pub fn resolve_single_tag(
    explicit_tag: &str,
    strategy: &str,
    params: &Params,
    o: &CliOptions,
    symbol: &str,
    base: &Spec,
    eff: &Spec,
    start_ts: i64,
    end_ts: i64,
) -> String {
    if !explicit_tag.is_empty() {
        return explicit_tag.to_string();
    }
    let mut ss = String::new();
    hash_params(&mut ss, strategy, params);
    let _ = write!(
        ss,
        "|risk={}|maxlots={}|margincap={}|feemult={}|flat={}|equity={}|sym={}|tf={}|from={}|to={}|contract={}|spec={}|mult={}|margin={}|feeOpen={}|feeClose={}|feeToday={}|feeByMoney={}|nightEnd={}|dayEnd={}|rules={}",
        fmt_g(o.risk),
        fmt_g(o.max_lots),
        fmt_g(o.margin_cap),
        fmt_g(o.fee_mult),
        o.flat_before,
        fmt_g(o.equity),
        symbol,
        o.tf,
        start_ts,
        end_ts,
        o.contract,
        o.spec_file,
        fmt_g(eff.mult),
        fmt_g(eff.margin_rate),
        fmt_g(eff.fee_open),
        fmt_g(eff.fee_close),
        fmt_g(eff.fee_today),
        bool_str(eff.fee_by_money),
        eff.night_end,
        eff.day_end,
        base.rules.len()
    );
    format!("{}:{}", strategy, fnv_hex(&ss))
}

#[allow(clippy::too_many_arguments)]
pub fn resolve_portfolio_tag(
    explicit_tag: &str,
    strategy: &str,
    params: &Params,
    o: &CliOptions,
    symbols: &[String],
    base_specs: &[Spec],
    eff_specs: &[Spec],
    start_ts: i64,
    end_ts: i64,
) -> String {
    if !explicit_tag.is_empty() {
        return explicit_tag.to_string();
    }
    let mut ss = String::new();
    hash_params(&mut ss, strategy, params);
    let _ = write!(
        ss,
        "|risk={}|maxlots={}|margincap={}|feemult={}|flat={}|equity={}|tf={}|from={}|to={}|spec={}",
        fmt_g(o.risk),
        fmt_g(o.max_lots),
        fmt_g(o.margin_cap),
        fmt_g(o.fee_mult),
        o.flat_before,
        fmt_g(o.equity),
        o.tf,
        start_ts,
        end_ts,
        o.spec_file
    );
    for i in 0..symbols.len() {
        let eff = &eff_specs[i];
        let _ = write!(
            ss,
            "|sym={};mult={};margin={};feeOpen={};feeClose={};feeToday={};feeByMoney={};nightEnd={};dayEnd={};contract={}",
            symbols[i],
            fmt_g(eff.mult),
            fmt_g(eff.margin_rate),
            fmt_g(eff.fee_open),
            fmt_g(eff.fee_close),
            fmt_g(eff.fee_today),
            bool_str(eff.fee_by_money),
            eff.night_end,
            eff.day_end,
            o.contract
        );
    }
    let _ = base_specs;
    format!("{}:{}", strategy, fnv_hex(&ss))
}

fn print_result_stats(res: &crate::backtest::Result) {
    let st = calc_stats(&rs(&res.trades));
    println!(
        "\n单笔总R   n={}  均值={:+.4}  中位={:+.4}  胜率={:.1}%  t={:+.2}  合计={:+.1}",
        st.n, st.mean_r, st.median_r, st.win_rate, st.t_stat, st.sum_r
    );
    println!(
        "扣费后    净利/总风险额 = {:+.4}  ← 与权益同号，可直接对照毛R",
        net_per_risk(&res.trades)
    );
    let (a, b) = split_half(&res.trades);
    println!(
        "前后半    前半={:+.4}（n={}）  后半={:+.4}（n={}）  同号={}",
        a.mean_r,
        a.n,
        b.mean_r,
        b.n,
        if (a.mean_r >= 0.0) == (b.mean_r >= 0.0) {
            "true"
        } else {
            "false"
        }
    );

    let mut gross = 0.0;
    for t in &res.trades {
        gross += (t.exit_px - t.entry_px) * (t.dir.to_int() as f64) * t.lots;
    }
    let ret_pct = if res.init_equity > 0.0 {
        100.0 * (res.end_equity / res.init_equity - 1.0)
    } else {
        0.0
    };
    println!(
        "\n权益      {:.2} → {:.2}  （{:+.2}%，{:.1} 元）",
        res.init_equity,
        res.end_equity,
        ret_pct,
        res.end_equity - res.init_equity
    );
    println!("最大回撤   {:.2}%", res.max_dd);
    let rk = &res.risk;
    println!(
        "风险指标   年化={:+.1}%  波动={:.1}%  夏普={:+.2}  索提诺={:+.2}  Calmar={:+.2}",
        rk.annual_return, rk.annual_vol, rk.sharpe, rk.sortino, rk.calmar
    );
    println!(
        "           交易日 {} 天（其中活跃 {} 天，盈利占比 {:.1}%）；夏普按全部交易日算，含无交易的零收益日",
        rk.days, rk.active_days, rk.win_days
    );
    if gross > 0.0 {
        println!(
            "成本       手续费 {:.2} 元 = 毛利的 {:.1}%（毛利 {:.2} 元）",
            res.fees,
            100.0 * res.fees / gross,
            gross
        );
    } else {
        println!(
            "成本       手续费 {:.2} 元（毛利为负 {:.2} 元，无从谈占比）",
            res.fees, gross
        );
    }

    let mut cnt: BTreeMap<&'static str, i32> = BTreeMap::new();
    for t in &res.trades {
        *cnt.entry(t.reason.as_str()).or_insert(0) += 1;
    }
    let mut exits_line = String::from("出场原因  ");
    for r in [
        ExitReason::Stop,
        ExitReason::Target,
        ExitReason::Flat,
        ExitReason::Signal,
        ExitReason::End,
    ] {
        if let Some(&c) = cnt.get(r.as_str()) {
            if c > 0 {
                let _ = write!(exits_line, "{}={} ", r.as_str(), c);
            }
        }
    }
    println!("{}", exits_line);
    if !res.warnings.is_empty() {
        println!(
            "警告 {} 条，首条：{}",
            res.warnings.len(),
            res.warnings[0]
        );
    }
}

fn print_report_single(
    o: &CliOptions,
    symbol: &str,
    from_cache: bool,
    res: &crate::backtest::Result,
) {
    println!(
        "== {} / {}  {} → {}  tf={}m  fee×{:.2}  成交=次根首笔tick盘口 ==",
        o.strategy, symbol, o.start, o.end, o.tf, o.fee_mult
    );
    println!(
        "bar 数据   {}（缓存目录：{}）",
        if from_cache {
            "本地缓存命中"
        } else {
            "tick 现合成"
        },
        o.cache_dir
    );
    println!(
        "bars={}  腿={}  回合={}  被拒开仓={}",
        res.bars,
        res.trades.len(),
        rs(&res.trades).len(),
        res.rejected
    );
    print_result_stats(res);
}

fn print_report_portfolio(
    o: &CliOptions,
    symbols: &[String],
    bar_cache: &BTreeMap<String, bool>,
    res: &crate::backtest::Result,
) {
    println!(
        "== {} / {}（组合，共享账户）  {} → {}  tf={}m  fee×{:.2}  成交=次根首笔tick盘口 ==",
        o.strategy,
        join(symbols, ","),
        o.start,
        o.end,
        o.tf,
        o.fee_mult
    );
    let mut all_cached = !symbols.is_empty();
    for s in symbols {
        let hit = bar_cache.get(s).copied().unwrap_or(false);
        all_cached = all_cached && hit;
    }
    println!(
        "bar 数据   {}（缓存目录：{}）",
        if all_cached {
            "本地缓存命中"
        } else {
            "tick 现合成"
        },
        o.cache_dir
    );
    for s in symbols {
        let hit = bar_cache.get(s).copied().unwrap_or(false);
        println!(
            "           {}: {}",
            s,
            if hit { "缓存命中" } else { "tick 现合成" }
        );
    }
    println!(
        "bars={}（各品种合计）  腿={}  回合={}  被拒开仓={}",
        res.bars,
        res.trades.len(),
        rs(&res.trades).len(),
        res.rejected
    );
    print_result_stats(res);

    let outs = build_symbol_outs(&res.trades, symbols);
    if !outs.is_empty() {
        println!("\n分品种");
        for x in &outs {
            println!(
                "  {:<6} n={:<4} 均值={:+.4} 胜率={:5.1}% 净/风险={:+.4} 毛利={:+.2} 手续费={:.2}",
                x.symbol, x.r.n, x.r.mean, x.r.win, x.net_per_risk, x.gross_pnl, x.fees
            );
        }
    }
}

fn split_data_arg(raw: &str, symbol: &mut String, path: &mut String) -> bool {
    let eq = match raw.find('=') {
        Some(eq) if eq != 0 && eq + 1 < raw.len() => eq,
        _ => {
            *path = raw.to_string();
            return true;
        }
    };
    let candidate = &raw[..eq];
    let ident = candidate
        .bytes()
        .all(|c| c.is_ascii_alphanumeric() || c == b'_' || c == b'-');
    if !ident {
        *path = raw.to_string();
        return true;
    }
    *symbol = lower_trim(candidate);
    *path = raw[eq + 1..].to_string();
    true
}

fn format_codes(codes: &[String]) -> String {
    let mut out = String::from("[");
    for (i, c) in codes.iter().enumerate() {
        if i > 0 {
            out.push_str(", ");
        }
        out.push_str(c);
    }
    out.push(']');
    out
}

fn fail_cli(message: &str) -> i32 {
    eprintln!("bt: {}", message);
    1
}

// ---------------------------------------------------------------------------
// Public runner helpers
// ---------------------------------------------------------------------------

/// Parse comma-separated symbols: trim, lowercase, drop empties, dedupe, sort.
pub fn parse_symbols(text: &str) -> Vec<String> {
    let mut seen: BTreeSet<String> = BTreeSet::new();
    for part in split_char(text, ',') {
        let s = lower_trim(&part);
        if s.is_empty() {
            continue;
        }
        seen.insert(s);
    }
    seen.into_iter().collect()
}

pub fn build_symbol_outs(trades: &[Trade], symbols: &[String]) -> Vec<SymbolOut> {
    let mut groups: BTreeMap<String, Vec<Trade>> = BTreeMap::new();
    for t in trades {
        groups.entry(t.symbol.clone()).or_default().push(t.clone());
    }
    let mut codes: BTreeSet<String> = BTreeSet::new();
    for code in symbols {
        codes.insert(code.clone());
    }
    for code in groups.keys() {
        codes.insert(code.clone());
    }
    let empty: Vec<Trade> = Vec::new();
    let mut out: Vec<SymbolOut> = Vec::with_capacity(codes.len());
    for code in codes {
        let ts = groups.get(&code).unwrap_or(&empty);
        let st = calc_stats(&rs(ts));
        let mut gross = 0.0;
        let mut fees = 0.0;
        let mut exits: BTreeMap<String, i32> = BTreeMap::new();
        for t in ts {
            gross += (t.exit_px - t.entry_px) * (t.dir.to_int() as f64) * t.lots;
            fees += t.fees;
            *exits.entry(t.reason.as_str().to_string()).or_insert(0) += 1;
        }
        out.push(SymbolOut {
            symbol: code,
            legs: ts.len() as i32,
            rounds: st.n,
            r: make_rstats(&st),
            net_per_risk: net_per_risk(ts),
            gross_pnl: gross,
            fees,
            exits,
        });
    }
    out
}

#[allow(clippy::too_many_arguments)]
pub fn build_report(
    strategy: &str,
    symbols: &[String],
    start: &str,
    end: &str,
    tf: i32,
    fee_mult: f64,
    portfolio: bool,
    bar_cache: &BTreeMap<String, bool>,
    res: &crate::backtest::Result,
) -> Report {
    let mut rep = Report::default();
    rep.strategy = strategy.to_string();
    rep.symbol = join(symbols, ",");
    rep.start = start.to_string();
    rep.end = end.to_string();
    rep.tf = tf;
    rep.fee_mult = fee_mult;

    let mut all_cached = !symbols.is_empty();
    for s in symbols {
        if bar_cache.get(s).copied() != Some(true) {
            all_cached = false;
        }
    }
    rep.bar_from_cache = all_cached;

    let st = calc_stats(&rs(&res.trades));
    let half = split_half(&res.trades);
    let mut gross = 0.0;
    for t in &res.trades {
        gross += (t.exit_px - t.entry_px) * (t.dir.to_int() as f64) * t.lots;
    }
    let fee_over_gross = if gross > 0.0 {
        100.0 * res.fees / gross
    } else {
        0.0
    };

    rep.bars = res.bars;
    rep.legs = res.trades.len() as i32;
    rep.rounds = st.n;
    rep.rejected = res.rejected;
    rep.r = make_rstats(&st);
    rep.net_per_risk = net_per_risk(&res.trades);
    rep.half.first_mean = half.0.mean_r;
    rep.half.first_n = half.0.n;
    rep.half.second_mean = half.1.mean_r;
    rep.half.second_n = half.1.n;
    rep.half.same_sign = (half.0.mean_r >= 0.0) == (half.1.mean_r >= 0.0);
    rep.equity.init = res.init_equity;
    rep.equity.end = res.end_equity;
    rep.equity.return_pct = if res.init_equity > 0.0 {
        100.0 * (res.end_equity / res.init_equity - 1.0)
    } else {
        0.0
    };
    rep.equity.max_dd_pct = res.max_dd;
    rep.risk.days = res.risk.days;
    rep.risk.active_days = res.risk.active_days;
    rep.risk.win_days_pct = res.risk.win_days;
    rep.risk.annual_return_pct = res.risk.annual_return;
    rep.risk.annual_vol_pct = res.risk.annual_vol;
    rep.risk.sharpe = res.risk.sharpe;
    rep.risk.sortino = res.risk.sortino;
    rep.risk.calmar = res.risk.calmar;
    rep.cost.fees = res.fees;
    rep.cost.fee_pct_equity = if res.init_equity > 0.0 {
        100.0 * res.fees / res.init_equity
    } else {
        0.0
    };
    rep.cost.gross_pnl = gross;
    rep.cost.fee_over_gross_pct = fee_over_gross;
    for t in &res.trades {
        *rep.exits
            .entry(t.reason.as_str().to_string())
            .or_insert(0) += 1;
    }
    rep.warnings = res.warnings.clone();

    if portfolio {
        rep.symbols = Some(symbols.to_vec());
        let mut by_sym: BTreeMap<String, bool> = BTreeMap::new();
        for s in symbols {
            let hit = bar_cache.get(s).copied().unwrap_or(false);
            by_sym.insert(s.clone(), hit);
        }
        rep.bar_cache_by_symbol = Some(by_sym);
        rep.per_symbol = Some(build_symbol_outs(&res.trades, symbols));
    }
    rep
}

pub fn report_to_json(rep: &Report) -> Json {
    let mut o: BTreeMap<String, Json> = BTreeMap::new();
    o.insert("strategy".to_string(), Json::String(rep.strategy.clone()));
    o.insert("symbol".to_string(), Json::String(rep.symbol.clone()));
    o.insert("start".to_string(), Json::String(rep.start.clone()));
    o.insert("end".to_string(), Json::String(rep.end.clone()));
    o.insert("tf".to_string(), Json::from(rep.tf));
    o.insert("fee_mult".to_string(), number_json(rep.fee_mult));
    o.insert("bar_from_cache".to_string(), Json::Bool(rep.bar_from_cache));
    if let Some(symbols) = &rep.symbols {
        let arr: Vec<Json> = symbols.iter().map(|s| Json::String(s.clone())).collect();
        o.insert("symbols".to_string(), Json::Array(arr));
    }
    if let Some(by_sym) = &rep.bar_cache_by_symbol {
        let mut obj: BTreeMap<String, Json> = BTreeMap::new();
        for (s, hit) in by_sym {
            obj.insert(s.clone(), Json::Bool(*hit));
        }
        o.insert("bar_cache_by_symbol".to_string(), Json::Object(obj));
    }
    if let Some(per_symbol) = &rep.per_symbol {
        let arr: Vec<Json> = per_symbol.iter().map(symbol_out_json).collect();
        o.insert("per_symbol".to_string(), Json::Array(arr));
    }
    o.insert("bars".to_string(), Json::from(rep.bars));
    o.insert("legs".to_string(), Json::from(rep.legs));
    o.insert("rounds".to_string(), Json::from(rep.rounds));
    o.insert("rejected".to_string(), Json::from(rep.rejected));
    o.insert("r".to_string(), rstats_json(&rep.r));
    o.insert("net_per_risk".to_string(), number_json(rep.net_per_risk));
    {
        let mut h: BTreeMap<String, Json> = BTreeMap::new();
        h.insert("first_mean".to_string(), number_json(rep.half.first_mean));
        h.insert("first_n".to_string(), Json::from(rep.half.first_n));
        h.insert("second_mean".to_string(), number_json(rep.half.second_mean));
        h.insert("second_n".to_string(), Json::from(rep.half.second_n));
        h.insert("same_sign".to_string(), Json::Bool(rep.half.same_sign));
        o.insert("half".to_string(), Json::Object(h));
    }
    {
        let mut eq: BTreeMap<String, Json> = BTreeMap::new();
        eq.insert("init".to_string(), number_json(rep.equity.init));
        eq.insert("end".to_string(), number_json(rep.equity.end));
        eq.insert("return_pct".to_string(), number_json(rep.equity.return_pct));
        eq.insert("max_dd_pct".to_string(), number_json(rep.equity.max_dd_pct));
        o.insert("equity".to_string(), Json::Object(eq));
    }
    {
        let mut rk: BTreeMap<String, Json> = BTreeMap::new();
        rk.insert("days".to_string(), Json::from(rep.risk.days));
        rk.insert("active_days".to_string(), Json::from(rep.risk.active_days));
        rk.insert(
            "win_days_pct".to_string(),
            number_json(rep.risk.win_days_pct),
        );
        rk.insert(
            "annual_return_pct".to_string(),
            number_json(rep.risk.annual_return_pct),
        );
        rk.insert(
            "annual_vol_pct".to_string(),
            number_json(rep.risk.annual_vol_pct),
        );
        rk.insert("sharpe".to_string(), number_json(rep.risk.sharpe));
        rk.insert("sortino".to_string(), number_json(rep.risk.sortino));
        rk.insert("calmar".to_string(), number_json(rep.risk.calmar));
        o.insert("risk".to_string(), Json::Object(rk));
    }
    {
        let mut cost: BTreeMap<String, Json> = BTreeMap::new();
        cost.insert("fees".to_string(), number_json(rep.cost.fees));
        cost.insert(
            "fee_pct_equity".to_string(),
            number_json(rep.cost.fee_pct_equity),
        );
        cost.insert("gross_pnl".to_string(), number_json(rep.cost.gross_pnl));
        cost.insert(
            "fee_over_gross_pct".to_string(),
            number_json(rep.cost.fee_over_gross_pct),
        );
        o.insert("cost".to_string(), Json::Object(cost));
    }
    {
        let mut exits: BTreeMap<String, Json> = BTreeMap::new();
        for (reason, count) in &rep.exits {
            exits.insert(reason.clone(), Json::from(*count));
        }
        o.insert("exits".to_string(), Json::Object(exits));
    }
    if !rep.warnings.is_empty() {
        let arr: Vec<Json> = rep
            .warnings
            .iter()
            .map(|w| Json::String(w.clone()))
            .collect();
        o.insert("warnings".to_string(), Json::Array(arr));
    }
    Json::Object(o)
}

pub fn report_json_string(report: &Report) -> String {
    report_to_json(report).dump(2)
}

pub fn write_report_json(path: &str, report: &Report, error: &mut String) -> bool {
    let mut file = match fs::File::create(path) {
        Ok(f) => f,
        Err(_) => {
            *error = format!("{}: 无法创建文件", path);
            return false;
        }
    };
    let result = file
        .write_all(report_json_string(report).as_bytes())
        .and_then(|_| file.write_all(b"\n"))
        .and_then(|_| file.flush());
    if result.is_err() {
        *error = format!("{}: 写入失败", path);
        return false;
    }
    true
}

pub fn write_trades_csv(path: &str, trades: &[Trade], error: &mut String) -> bool {
    let mut file = match fs::File::create(path) {
        Ok(f) => f,
        Err(_) => {
            *error = format!("{}: 无法创建文件", path);
            return false;
        }
    };
    let mut text = String::new();
    text.push_str(
        "tag,openId,symbol,seq,dir,entryTs,exitTs,entryPx,exitPx,lots,stopPx,risk,r,fees,reason\n",
    );
    for t in trades {
        let _ = write!(
            text,
            "{},{},{},{},{},{},{},{},{},{},{},{},{},{},{}\n",
            csv_escape(&t.tag),
            t.open_id,
            csv_escape(&t.symbol),
            t.seq,
            t.dir.to_int(),
            t.entry_ts,
            t.exit_ts,
            format_double(t.entry_px, 4),
            format_double(t.exit_px, 4),
            format_double(t.lots, 4),
            format_double(t.stop_px, 4),
            format_double(t.risk, 4),
            format_double(t.r, 4),
            format_double(t.fees, 2),
            csv_escape(t.reason.as_str())
        );
    }
    let result = file.write_all(text.as_bytes()).and_then(|_| file.flush());
    if result.is_err() {
        *error = format!("{}: 写入失败", path);
        return false;
    }
    true
}

pub fn runner_main(args: &[String]) -> i32 {
    let mut o = CliOptions::default();
    let mut parse_error = String::new();
    if !parse_cli(args, &mut o, &mut parse_error) {
        return fail_cli(&parse_error);
    }
    if o.help {
        print_usage();
        return 0;
    }
    if o.list {
        println!("已注册策略：{}", format_codes(&strategy_names()));
        return 0;
    }
    if o.dump_spec {
        print_dump_specs();
        return 0;
    }

    if o.strategy.is_empty() {
        return fail_cli("必须给 -strategy（-list 查看）");
    }
    if !o.symbol.is_empty() && !o.symbols_spec.is_empty() {
        return fail_cli("-symbol 与 -symbols 只能给一个");
    }
    let portfolio_mode = !o.symbols_spec.is_empty();
    let symbols: Vec<String>;
    if portfolio_mode {
        symbols = parse_symbols(&o.symbols_spec);
        if symbols.is_empty() {
            return fail_cli("-symbols 为空");
        }
    } else {
        let sym = lower_trim(&o.symbol);
        if sym.is_empty() {
            return fail_cli("必须给 -symbol 或 -symbols");
        }
        symbols = vec![sym];
    }

    if !o.spec_file.is_empty() {
        match load_spec_file(&o.spec_file) {
            Ok(loaded) => {
                eprintln!(
                    "品种参数：{} 载入 {} 个（{}）",
                    o.spec_file,
                    loaded.len(),
                    format_codes(&loaded)
                );
            }
            Err(e) => return fail_cli(&format!("加载品种参数失败：{}", e)),
        }
    }
    if !portfolio_mode && symbols.len() > 1 {
        // defensive; parse of single symbol always yields one
        return fail_cli("内部错误：单品种模式解析出多个代码");
    }
    if portfolio_mode && !o.contract.is_empty() && symbols.len() > 1 {
        eprintln!(
            "注意：-contract {} 会作用到组合里所有品种，只有代码匹配的规则会命中",
            o.contract
        );
    }

    let start_opt = match parse_day(&o.start) {
        Some(v) => v,
        None => return fail_cli("start: 日期格式应为 YYYY-MM-DD"),
    };
    let end_opt = match parse_day(&o.end) {
        Some(v) => v,
        None => return fail_cli("end: 日期格式应为 YYYY-MM-DD"),
    };
    let start_ts = start_opt;
    let end_ts = end_opt;
    if end_ts <= start_ts {
        return fail_cli("end 必须晚于 start");
    }
    if o.tf <= 0 {
        return fail_cli("tf 必须 > 0");
    }
    let file_mode = !o.data_files.is_empty();
    if !file_mode && o.td_url.is_empty() {
        return fail_cli("必须给 -data <tick CSV/JSON 文件> 或 -td-url <TDengine 地址>");
    }
    if !file_mode {
        if let Err(e) = parse_td_endpoint(&o.td_url) {
            // parse_td_endpoint's Rust error already carries the "td-url: " prefix
            // that C++ runner_main prepends.
            return fail_cli(&e);
        }
        if !TDFeed::available() {
            return fail_cli(
                "当前构建未启用 TDengine C 接口；请安装 libtaos 头文件/库后重新配置（-DTAOS_INCLUDE_DIR=... -DTAOS_LIBRARY=...）",
            );
        }
        if !o.td_config.is_empty() {
            td_set_config_dir(&o.td_config);
        }
    }

    // Strategy creation + param handling.
    let mut strategy = match new_strategy(&o.strategy) {
        Ok(s) => s,
        Err(e) => return fail_cli(&e),
    };

    let mut params: Params = Params::new();
    {
        let pj = match Json::parse(&o.param) {
            Ok(v) => v,
            Err(jerr) => {
                let msg = if jerr.is_empty() {
                    "根必须为对象".to_string()
                } else {
                    jerr
                };
                return fail_cli(&format!("param JSON 解析失败：{}", msg));
            }
        };
        if !pj.is_object() {
            return fail_cli("param JSON 解析失败：根必须为对象");
        }
        for (k, v) in pj.object() {
            if !v.is_number() {
                return fail_cli(&format!(
                    "param JSON 解析失败：参数 \"{}\" 必须为数值",
                    k
                ));
            }
            params.insert(k.clone(), v.as_number());
        }
    }
    params = fill_defaults(strategy.as_ref(), params);
    if let Err(msg) = strategy.init(&params) {
        return fail_cli(&format!("策略 Init 失败：{}", msg));
    }

    let mut tp_frac = 1.0;
    if let Some(v) = params.get("tpFrac") {
        tp_frac = *v;
    }
    if tp_frac <= 0.0 {
        tp_frac = 1.0;
    }

    // Resolve specs for requested symbols.
    let mut base_specs: Vec<Spec> = Vec::new();
    let mut eff_specs: Vec<Spec> = Vec::new();
    let mut pool: BTreeMap<String, Vec<Tick>> = BTreeMap::new();
    let mut anonymous: Vec<Tick> = Vec::new();
    for sym in &symbols {
        let sp = match lookup_spec(sym) {
            Some(s) => s,
            None => {
                return fail_cli(&format!(
                    "未知品种 \"{}\"（内置：{}）",
                    sym,
                    join(&builtin_codes(), ", ")
                ));
            }
        };
        if let Err(st) = sp.validate() {
            return fail_cli(&format!("moon: {}", st));
        }
        base_specs.push(sp.clone());
        eff_specs.push(sp.effective(&o.contract));
    }

    if file_mode {
        // Load tick files.
        for raw in &o.data_files {
            let mut override_symbol = String::new();
            let mut path = String::new();
            split_data_arg(raw, &mut override_symbol, &mut path);
            let mut ticks: Vec<Tick> = Vec::new();
            let mut lerr = String::new();
            if !load_ticks_file(&path, &mut ticks, &mut lerr) {
                return fail_cli(&format!("数据文件加载失败：{}", lerr));
            }
            for mut t in ticks {
                if !override_symbol.is_empty() {
                    t.symbol = override_symbol.clone();
                }
                let sym = lower_trim(&t.symbol);
                if sym.is_empty() {
                    anonymous.push(t);
                } else {
                    t.symbol = sym.clone();
                    pool.entry(sym).or_default().push(t);
                }
            }
        }
        if !anonymous.is_empty() {
            if !portfolio_mode || symbols.len() == 1 {
                let first = symbols[0].clone();
                {
                    let dst = pool.entry(first.clone()).or_default();
                    for mut t in anonymous.drain(..) {
                        t.symbol = first.clone();
                        dst.push(t);
                    }
                }
            } else {
                return fail_cli(
                    "组合回测的 tick 必须标明品种：文件内加 symbol 列/字段，或用 -data SYMBOL=PATH",
                );
            }
        }
    }

    let mut bar_cache: BTreeMap<String, bool> = BTreeMap::new();
    for sym in &symbols {
        bar_cache.insert(sym.clone(), false);
    }

    let bar_seconds: i64 = (o.tf as i64) * 60;
    let mut feeds: Vec<Box<dyn TickFeed>> = Vec::new();
    let mut symbol_bars: Vec<Vec<Bar>> = Vec::new();
    feeds.reserve(symbols.len());
    symbol_bars.reserve(symbols.len());

    let mut pool_codes: Vec<String> = Vec::new();
    if file_mode {
        for k in pool.keys() {
            pool_codes.push(k.clone());
        }
    }

    for si in 0..symbols.len() {
        let sym = &symbols[si];
        if file_mode {
            let mut ticks: Vec<Tick> = pool.remove(sym).unwrap_or_default();
            if ticks.is_empty() {
                let suffix = if pool_codes.is_empty() {
                    String::new()
                } else {
                    format!("（文件里有的品种：{}）", join(&pool_codes, ", "))
                };
                return fail_cli(&format!(
                    "品种 \"{}\" 在数据文件中没有 tick{}",
                    sym, suffix
                ));
            }
            ticks.sort_by(|a, b| {
                a.ts.partial_cmp(&b.ts)
                    .unwrap_or(std::cmp::Ordering::Equal)
            });
            let has_vol = ticks.iter().any(|t| t.volume > 0.0);
            if !has_vol {
                for (i, t) in ticks.iter_mut().enumerate() {
                    t.volume = (i + 1) as f64;
                }
                eprintln!(
                    "注意：{} 的 tick volume 为空/全 0，已按序号合成 volume 以合成 bar",
                    sym
                );
            }
            let mut window: Vec<Tick> = Vec::with_capacity(ticks.len());
            for t in &ticks {
                let ti = t.ts as i64;
                if ti >= start_ts && ti < end_ts {
                    window.push(t.clone());
                }
            }
            if window.is_empty() {
                return fail_cli(&format!("{}: 区间内没有 tick", sym));
            }
            let bars = aggregate_ticks(&window, bar_seconds);
            let mut kept: Vec<Bar> = Vec::new();
            for b in bars {
                if b.start >= start_ts && b.start < end_ts {
                    kept.push(b);
                }
            }
            if kept.is_empty() {
                return fail_cli(&format!("{}: 区间内 tick 合成不出 bar", sym));
            }
            let feed = VectorTickFeed::new(ticks);
            feeds.push(Box::new(feed));
            symbol_bars.push(kept);
        } else {
            let feed = match TDFeed::create(
                &o.td_url,
                &o.td_user,
                &o.td_pass,
                sym.as_str(),
                eff_specs[si].mult,
            ) {
                Ok(f) => f,
                Err(e) => {
                    return fail_cli(&format!("{}: tick 源不可用：{}", sym, e));
                }
            };
            if portfolio_mode {
                feed.set_cache_window(2, 2);
            }
            let mut from_cache = false;
            let bars_exp = feed.bars_cached(
                &o.cache_dir,
                sym.as_str(),
                start_ts,
                end_ts,
                bar_seconds,
                &mut from_cache,
            );
            feed.reset();
            let bars = match bars_exp {
                Ok(b) => b,
                Err(e) => {
                    return fail_cli(&format!("{}: tick 合成 bar 失败：{}", sym, e));
                }
            };
            if bars.is_empty() {
                return fail_cli(&format!("{}: 区间内 tick 合成不出 bar", sym));
            }
            bar_cache.insert(sym.clone(), from_cache);
            feeds.push(Box::new(feed));
            symbol_bars.push(bars);
        }
    }

    let result: crate::backtest::Result;
    if !portfolio_mode {
        let mut cfg = crate::backtest::Config::new(
            eff_specs[0].clone(),
            std::mem::take(&mut symbol_bars[0]),
            feeds[0].as_ref(),
        );
        cfg.init_equity = o.equity;
        cfg.risk_money = o.risk;
        cfg.max_lots = o.max_lots;
        cfg.margin_cap_pct = o.margin_cap;
        cfg.fee_mult = o.fee_mult;
        cfg.flat_before = o.flat_before;
        cfg.target_frac = tp_frac;
        cfg.bar_seconds = bar_seconds;
        cfg.from = start_ts;
        cfg.to = end_ts;
        cfg.verbose = o.verbose;
        cfg.contract = o.contract.clone();
        cfg.tag = resolve_single_tag(
            &o.tag,
            &o.strategy,
            &params,
            &o,
            &symbols[0],
            &base_specs[0],
            &eff_specs[0],
            start_ts,
            end_ts,
        );
        let out = crate::backtest::run(&mut *strategy, cfg);
        result = match out {
            Ok(r) => r,
            Err(e) => return fail_cli(&format!("回测失败：{}", e)),
        };
    } else {
        let mut syms_cfg = Vec::new();
        syms_cfg.reserve(symbols.len());
        for si in 0..symbols.len() {
            let mut sc = crate::portfolio::SymbolConfig::new(
                eff_specs[si].clone(),
                std::mem::take(&mut symbol_bars[si]),
                feeds[si].as_ref(),
            );
            sc.contract = o.contract.clone();
            syms_cfg.push(sc);
        }
        let mut pcfg = crate::portfolio::PortfolioConfig::new(syms_cfg);
        pcfg.init_equity = o.equity;
        pcfg.risk_money = o.risk;
        pcfg.max_lots = o.max_lots;
        pcfg.margin_cap_pct = o.margin_cap;
        pcfg.fee_mult = o.fee_mult;
        pcfg.flat_before = o.flat_before;
        pcfg.target_frac = tp_frac;
        pcfg.bar_seconds = bar_seconds;
        pcfg.from = start_ts;
        pcfg.to = end_ts;
        pcfg.verbose = o.verbose;
        pcfg.tag = resolve_portfolio_tag(
            &o.tag,
            &o.strategy,
            &params,
            &o,
            &symbols,
            &base_specs,
            &eff_specs,
            start_ts,
            end_ts,
        );
        let out = crate::portfolio::run_portfolio(&mut *strategy, pcfg);
        result = match out {
            Ok(r) => r,
            Err(e) => return fail_cli(&format!("回测失败：{}", e)),
        };
    }

    let rep = build_report(
        &o.strategy,
        &symbols,
        &o.start,
        &o.end,
        o.tf,
        o.fee_mult,
        portfolio_mode,
        &bar_cache,
        &result,
    );
    if o.json {
        println!("{}", report_json_string(&rep));
    } else if portfolio_mode {
        print_report_portfolio(&o, &symbols, &bar_cache, &result);
    } else {
        let from_cache = bar_cache.get(&symbols[0]).copied().unwrap_or(false);
        print_report_single(&o, &symbols[0], from_cache, &result);
    }
    if !o.report_json.is_empty() {
        let mut werr = String::new();
        if !write_report_json(&o.report_json, &rep, &mut werr) {
            return fail_cli(&format!("写 JSON 报告失败：{}", werr));
        }
        if !o.json {
            println!("\nJSON 报告已写入 {}", o.report_json);
        }
    }
    if !o.out_csv.is_empty() {
        let mut werr = String::new();
        if !write_trades_csv(&o.out_csv, &result.trades, &mut werr) {
            return fail_cli(&format!("写 CSV 失败：{}", werr));
        }
        eprintln!(
            "逐笔已写入 {}（{} 条腿）",
            o.out_csv,
            result.trades.len()
        );
    }
    0
}
