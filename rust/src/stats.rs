use std::collections::BTreeMap;

use crate::calendar::trading_day;
use crate::types::{Bar, Dir, Trade};

#[derive(Clone, Debug, Default)]
pub struct Stats {
    pub n: i32,
    pub mean_r: f64,
    pub median_r: f64,
    pub win_rate: f64,
    pub t_stat: f64,
    pub sum_r: f64,
}

#[derive(Clone, Debug, Default)]
pub struct RiskStats {
    pub days: i32,
    pub annual_return: f64,
    pub annual_vol: f64,
    pub sharpe: f64,
    pub sortino: f64,
    pub calmar: f64,
    pub max_dd: f64,
    pub active_days: i32,
    pub win_days: f64,
}

#[derive(Clone, Debug, Default)]
pub struct DailyCross {
    pub day: i32,
    pub equity: f64,
}

#[derive(Clone, Debug, Default)]
pub struct DailyReturnsEnd {
    pub day: i32,
    pub crosses: Vec<DailyCross>,
    pub last_bar_equity: f64,
}

fn pct(a: i32, b: i32) -> f64 {
    if b == 0 {
        0.0
    } else {
        100.0 * a as f64 / b as f64
    }
}

#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord)]
struct RoundKey {
    tag: String,
    kind: i32,
    a: i64,
    b: i32,
}

fn round_key(t: &Trade) -> RoundKey {
    if t.open_id > 0 {
        RoundKey {
            tag: t.tag.clone(),
            kind: 1,
            a: t.open_id,
            b: 0,
        }
    } else {
        RoundKey {
            tag: t.tag.clone(),
            kind: 0,
            a: t.entry_ts,
            b: t.dir.to_int(),
        }
    }
}

fn rs_with(trades: &[Trade]) -> Vec<f64> {
    let mut total: BTreeMap<RoundKey, f64> = BTreeMap::new();
    for t in trades {
        *total.entry(round_key(t)).or_insert(0.0) += t.lots;
    }
    let mut agg: BTreeMap<RoundKey, f64> = BTreeMap::new();
    for t in trades {
        let k = round_key(t);
        let tot = *total.get(&k).unwrap_or(&0.0);
        let w = if tot > 0.0 { t.lots / tot } else { 1.0 };
        *agg.entry(k).or_insert(0.0) += t.r * w;
    }
    let mut out: Vec<f64> = agg.into_values().collect();
    out.sort_by(|a, b| a.partial_cmp(b).unwrap_or(std::cmp::Ordering::Equal));
    out
}

fn day_of_bar(b: &Bar) -> i32 {
    if b.trading_day != 0 {
        b.trading_day
    } else {
        trading_day(b.start)
    }
}

pub fn calc_stats(rs: &[f64]) -> Stats {
    let n = rs.len() as i32;
    if n == 0 {
        return Stats::default();
    }
    let sum: f64 = rs.iter().sum();
    let mean = sum / n as f64;
    let sq: f64 = rs.iter().map(|r| (r - mean) * (r - mean)).sum();
    let stddev = (sq / n as f64).sqrt();
    let t = if stddev > 0.0 && n > 1 {
        mean / (stddev / (n as f64).sqrt())
    } else {
        0.0
    };
    let mut s = rs.to_vec();
    s.sort_by(|a, b| a.partial_cmp(b).unwrap_or(std::cmp::Ordering::Equal));
    let n_usize = n as usize;
    let mut med = s[n_usize / 2];
    if n_usize % 2 == 0 {
        med = (s[n_usize / 2 - 1] + s[n_usize / 2]) / 2.0;
    }
    let win = rs.iter().filter(|r| **r > 0.0).count() as i32;
    Stats {
        n,
        mean_r: mean,
        median_r: med,
        win_rate: pct(win, n),
        t_stat: t,
        sum_r: sum,
    }
}

pub fn max_drawdown(init_equity: f64, equity: &[f64]) -> f64 {
    let mut peak = init_equity;
    let mut mdd = 0.0f64;
    for &v in equity {
        if v > peak {
            peak = v;
        }
        if peak > 0.0 {
            let dd = (peak - v) / peak * 100.0;
            if dd > mdd {
                mdd = dd;
            }
        }
    }
    mdd
}

pub fn rs(trades: &[Trade]) -> Vec<f64> {
    rs_with(trades)
}

pub fn net_per_risk(trades: &[Trade]) -> f64 {
    let mut gross = 0.0;
    let mut fees = 0.0;
    let mut risk_amt = 0.0;
    for t in trades {
        gross += (t.exit_px - t.entry_px) * t.dir.to_int() as f64 * t.lots;
        fees += t.fees;
        risk_amt += t.risk * t.lots;
    }
    if risk_amt <= 1e-12 {
        0.0
    } else {
        (gross - fees) / risk_amt
    }
}

pub fn split_half(trades: &[Trade]) -> (Stats, Stats) {
    if trades.is_empty() {
        return (Stats::default(), Stats::default());
    }
    struct Round {
        ts: i64,
        legs: Vec<Trade>,
    }
    let mut rounds: Vec<Round> = Vec::new();
    let mut idx: BTreeMap<String, usize> = BTreeMap::new();
    for t in trades {
        let k = if t.open_id > 0 {
            format!("{}|{}", t.tag, t.open_id)
        } else {
            format!("{}|{}|{}", t.tag, t.entry_ts, t.dir.to_int())
        };
        let ri = if let Some(&ri) = idx.get(&k) {
            ri
        } else {
            let ri = rounds.len();
            idx.insert(k, ri);
            rounds.push(Round {
                ts: t.entry_ts,
                legs: Vec::new(),
            });
            ri
        };
        if t.entry_ts < rounds[ri].ts {
            rounds[ri].ts = t.entry_ts;
        }
        rounds[ri].legs.push(t.clone());
    }
    rounds.sort_by(|a, b| a.ts.cmp(&b.ts));
    let mid = rounds.len() / 2;
    let mut a: Vec<Trade> = Vec::new();
    let mut b: Vec<Trade> = Vec::new();
    for (i, r) in rounds.into_iter().enumerate() {
        let dst = if i < mid { &mut a } else { &mut b };
        dst.extend(r.legs);
    }
    (calc_stats(&rs(&a)), calc_stats(&rs(&b)))
}

pub fn daily_returns(
    bars: &[Bar],
    equity: &[f64],
    init_equity: f64,
    end: &DailyReturnsEnd,
) -> Vec<f64> {
    if bars.is_empty() || bars.len() != equity.len() || init_equity <= 0.0 {
        return Vec::new();
    }
    let mut out = Vec::new();
    let mut prev = init_equity;
    let mut cur_day = day_of_bar(&bars[0]);
    for i in 1..bars.len() {
        let d = day_of_bar(&bars[i]);
        if d == cur_day {
            continue;
        }
        let day_end = equity[i - 1];
        if prev > 0.0 && day_end > 0.0 {
            out.push(day_end / prev - 1.0);
            prev = day_end;
        }
        cur_day = d;
    }
    let final_eq = *equity.last().unwrap_or(&0.0);
    if end.day > 0 && end.day != cur_day {
        let mut chain: Vec<f64> = Vec::new();
        if end.crosses.is_empty() || end.crosses[0].day != cur_day {
            chain.push(end.last_bar_equity);
        }
        for x in &end.crosses {
            chain.push(x.equity);
        }
        for eq in chain {
            if prev > 0.0 && eq > 0.0 {
                out.push(eq / prev - 1.0);
                prev = eq;
            }
        }
        if prev > 0.0 && final_eq > 0.0 {
            out.push(final_eq / prev - 1.0);
        }
        return out;
    }
    if prev > 0.0 && final_eq > 0.0 {
        out.push(final_eq / prev - 1.0);
    }
    out
}

pub fn calc_risk(daily: &[f64], max_dd: f64) -> RiskStats {
    let n = daily.len();
    if n == 0 {
        return RiskStats::default();
    }
    let sum: f64 = daily.iter().sum();
    let mut win = 0i32;
    let mut active = 0i32;
    for &r in daily {
        if r.abs() > 1e-12 {
            active += 1;
            if r > 0.0 {
                win += 1;
            }
        }
    }
    let mean = sum / n as f64;
    let mut sq = 0.0;
    let mut down_sq = 0.0;
    let mut down_n = 0i32;
    for &r in daily {
        sq += (r - mean) * (r - mean);
        if r < 0.0 {
            down_sq += r * r;
            down_n += 1;
        }
    }
    let stddev = (sq / n as f64).sqrt();
    let down_std = if down_n > 0 {
        (down_sq / down_n as f64).sqrt()
    } else {
        0.0
    };
    let mut out = RiskStats {
        days: n as i32,
        active_days: active,
        annual_return: mean * 252.0 * 100.0,
        annual_vol: stddev * 252.0f64.sqrt() * 100.0,
        max_dd,
        win_days: if active == 0 {
            0.0
        } else {
            100.0 * win as f64 / active as f64
        },
        ..RiskStats::default()
    };
    if stddev > 0.0 {
        out.sharpe = mean / stddev * 252.0f64.sqrt();
    }
    if down_std > 0.0 {
        out.sortino = mean / down_std * 252.0f64.sqrt();
    }
    if max_dd > 0.0 {
        out.calmar = out.annual_return / max_dd;
    }
    let _ = Dir::Flat;
    out
}

/// Group trades into rounds for report `rounds` count (matches rs() grouping).
pub fn round_count(trades: &[Trade]) -> usize {
    rs_with(trades).len()
}
