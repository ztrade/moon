use crate::spec::Spec;

const CST_OFFSET: i64 = 8 * 3600;
const SECONDS_PER_DAY: i64 = 86400;

fn days_from_civil(y: i32, m: u32, d: u32) -> i64 {
    let mut y = y as i64;
    y -= if m <= 2 { 1 } else { 0 };
    let era = if y >= 0 { y } else { y - 399 } / 400;
    let yoe = (y - era * 400) as u32;
    let mp = if m > 2 { m - 3 } else { m + 9 };
    let doy = (153 * mp + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146097 + doe as i64 - 719468
}

fn civil_from_days(z: i64) -> (i32, u32, u32) {
    let z = z + 719468;
    let era = if z >= 0 { z } else { z - 146096 } / 146097;
    let doe = (z - era * 146097) as u32;
    let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
    let y = yoe as i64 + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = doy - (153 * mp + 2) / 5 + 1;
    let m = if mp < 10 { mp + 3 } else { mp - 9 };
    ((y + if m <= 2 { 1 } else { 0 }) as i32, m, d)
}

fn weekday_from_days(z: i64) -> i32 {
    let mut w = (z + 4) % 7;
    if w < 0 {
        w += 7;
    }
    w as i32
}

fn floor_div(a: i64, b: i64) -> i64 {
    let q = a / b;
    let r = a % b;
    if r != 0 && ((r < 0) != (b < 0)) {
        q - 1
    } else {
        q
    }
}

fn local_seconds(ts: i64) -> i32 {
    let mut s = (ts + CST_OFFSET) % SECONDS_PER_DAY;
    if s < 0 {
        s += SECONDS_PER_DAY;
    }
    s as i32
}

fn hhmm(ts: i64) -> i32 {
    let s = local_seconds(ts);
    (s / 3600) * 100 + (s % 3600) / 60
}

fn to_min(h: i32) -> i32 {
    (h / 100) * 60 + h % 100
}

fn make_unix(days: i64, minute_of_day: i32) -> i64 {
    days * SECONDS_PER_DAY + minute_of_day as i64 * 60 - CST_OFFSET
}

fn is_treasury_code(code: &str) -> bool {
    matches!(code.to_ascii_lowercase().as_str(), "t" | "tf" | "tl" | "ts")
}

fn day_session_windows(spec: &Spec) -> Vec<(i32, i32)> {
    let cffex = spec.exchange.eq_ignore_ascii_case("cffex");
    let mut day_end = spec.day_end;
    if day_end == 0 {
        day_end = if cffex && is_treasury_code(&spec.code) { 1515 } else { 1500 };
    }
    let end_min = to_min(day_end);
    let mut wins = Vec::new();
    if cffex {
        wins.push((9 * 60 + 30, 11 * 60 + 30));
        if end_min > 13 * 60 {
            wins.push((13 * 60, end_min));
        }
        return wins;
    }
    wins.push((9 * 60, 10 * 60 + 15));
    wins.push((10 * 60 + 30, 11 * 60 + 30));
    if end_min > 13 * 60 + 30 {
        wins.push((13 * 60 + 30, end_min));
    }
    wins
}

pub fn parse_trading_day(s: &str) -> i32 {
    if s.len() != 8 {
        return 0;
    }
    let mut n = 0i32;
    for c in s.chars() {
        if !c.is_ascii_digit() {
            return 0;
        }
        n = n * 10 + (c as i32 - '0' as i32);
    }
    n
}

pub fn trading_day(unix_ts: i64) -> i32 {
    let local = unix_ts + CST_OFFSET;
    let mut days = floor_div(local, SECONDS_PER_DAY);
    let sec_of_day = local - days * SECONDS_PER_DAY;
    if sec_of_day >= 18 * 3600 {
        days += 1;
    }
    loop {
        let wd = weekday_from_days(days);
        if wd == 0 || wd == 6 {
            days += 1;
            continue;
        }
        break;
    }
    let (y, m, d) = civil_from_days(days);
    y * 10000 + m as i32 * 100 + d as i32
}

fn parse_i32(s: &str) -> Option<i32> {
    if s.is_empty() {
        return None;
    }
    let mut sign = 1i32;
    let mut chars = s.chars().peekable();
    if let Some(&c) = chars.peek() {
        if c == '-' {
            sign = -1;
            chars.next();
        } else if c == '+' {
            chars.next();
        }
    }
    let rest: String = chars.collect();
    if rest.is_empty() || !rest.chars().all(|c| c.is_ascii_digit()) {
        return None;
    }
    rest.parse::<i32>().ok().map(|v| v * sign)
}

/// Parse "YYYY-MM-DD HH:MM" (or with :SS, or T separator) in CST (UTC+8).
pub fn parse_cst_datetime(text: &str) -> Option<i64> {
    let trimmed = text.trim();
    let sep = trimmed.find(|c| c == ' ' || c == 'T')?;
    let date = &trimmed[..sep];
    let time = &trimmed[sep + 1..];
    let dp: Vec<&str> = date.split('-').collect();
    if dp.len() != 3 {
        return None;
    }
    let y = parse_i32(dp[0])?;
    let mo = parse_i32(dp[1])?;
    let d = parse_i32(dp[2])?;
    let tp: Vec<&str> = time.split(':').collect();
    if tp.len() < 2 || tp.len() > 3 {
        return None;
    }
    let h = parse_i32(tp[0])?;
    let mi = parse_i32(tp[1])?;
    let se = if tp.len() == 3 { parse_i32(tp[2])? } else { 0 };
    if !(1..=12).contains(&mo)
        || !(1..=31).contains(&d)
        || !(0..=23).contains(&h)
        || !(0..=59).contains(&mi)
        || !(0..=59).contains(&se)
    {
        return None;
    }
    let days = days_from_civil(y, mo as u32, d as u32);
    Some(days * SECONDS_PER_DAY + h as i64 * 3600 + mi as i64 * 60 + se as i64 - CST_OFFSET)
}

pub fn format_cst_datetime(unix_ts: i64) -> String {
    let local = unix_ts + CST_OFFSET;
    let days = floor_div(local, SECONDS_PER_DAY);
    let sec = (local - days * SECONDS_PER_DAY) as i32;
    let (y, m, d) = civil_from_days(days);
    format!(
        "{:04}-{:02}-{:02} {:02}:{:02}:{:02}",
        y,
        m,
        d,
        sec / 3600,
        (sec % 3600) / 60,
        sec % 60
    )
}

pub fn flat_window(unix_ts: i64, spec: &Spec, flat_before: i32) -> bool {
    let flat_before = flat_before.max(0);
    let m = to_min(hhmm(unix_ts));
    let mut day_end = spec.day_end;
    if day_end == 0 {
        day_end = 1500;
    }
    if m >= 480 && m <= to_min(day_end) + 1 {
        return m >= to_min(day_end) - flat_before && m <= to_min(day_end);
    }
    if spec.night_end == 0 {
        return false;
    }
    if m >= 1200 || m < 400 {
        let mut cur = m;
        if cur < 480 {
            cur += 1440;
        }
        let mut end = to_min(spec.night_end);
        if end < 480 {
            end += 1440;
        }
        return cur >= end - flat_before && cur <= end;
    }
    false
}

pub fn trading_session_start(unix_ts: i64, spec: &Spec) -> (i64, bool) {
    let local = unix_ts + CST_OFFSET;
    let days = floor_div(local, SECONDS_PER_DAY);
    let sec = local - days * SECONDS_PER_DAY;
    let wd = weekday_from_days(days);
    let tod = (sec / 60) as i32;

    if wd != 0 && wd != 6 {
        for w in day_session_windows(spec) {
            if tod >= w.0 && tod < w.1 {
                return (make_unix(days, w.0), true);
            }
        }
    }
    if spec.night_end == 0 {
        return (0, false);
    }
    let night_end = to_min(spec.night_end);
    let crosses = night_end < 720;
    if tod >= 21 * 60 && (crosses || tod < night_end) && wd != 0 && wd != 6 {
        return (make_unix(days, 21 * 60), true);
    }
    if crosses && tod < night_end {
        let prev = days - 1;
        let pwd = weekday_from_days(prev);
        if pwd != 0 && pwd != 6 {
            return (make_unix(prev, 21 * 60), true);
        }
    }
    (0, false)
}

pub fn in_trading_session(unix_ts: i64, spec: &Spec) -> bool {
    trading_session_start(unix_ts, spec).1
}
