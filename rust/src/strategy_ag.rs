use std::collections::BTreeMap;

use crate::context::Context;
use crate::strategy::{ParamDef, Params, Strategy, StrategyFactory};
use crate::MoonResult;

const CST_OFFSET: i64 = 8 * 3600;

fn param_or(params: &Params, key: &str, fallback: f64) -> f64 {
    *params.get(key).unwrap_or(&fallback)
}

fn param_int(params: &Params, key: &str, fallback: f64) -> i32 {
    param_or(params, key, fallback) as i32
}

fn ema_step(prev: f64, x: f64, period: i32) -> f64 {
    let k = 2.0 / (period as f64 + 1.0);
    x * k + prev * (1.0 - k)
}

fn cst_minute_of_day(unix_sec: i64) -> i32 {
    let sec = (unix_sec + CST_OFFSET).rem_euclid(86400);
    (sec / 60) as i32
}

/// 过滤 AG 15m 研究口径的有效 K 线：夜盘 21:00-02:30、日盘
/// 09:00-10:15 / 10:30-11:30 / 13:30-15:00，并排除边界残留 bar。
fn valid_ag_bar(start: i64) -> bool {
    let m = cst_minute_of_day(start);
    if m >= 21 * 60 || m < 2 * 60 + 30 {
        return true;
    }
    if m >= 9 * 60 && m < 10 * 60 + 15 {
        return true;
    }
    if m >= 10 * 60 + 30 && m < 11 * 60 + 30 {
        return true;
    }
    if m >= 13 * 60 + 30 && m < 15 * 60 {
        return true;
    }
    false
}

#[derive(Default)]
struct AgTrendState {
    bars: i64,
    prev_close: f64,
    ema_fast: f64,
    ema_slow: f64,
    ema_trend: f64,
    trs: Vec<f64>,
    atr: f64,
    last_stop: f64,
    has_last: bool,
    vols: Vec<f64>,
    ema_trend_hist: Vec<f64>,
    macd_fast_e: f64,
    macd_slow_e: f64,
    macd_dif: f64,
    macd_dea: f64,
    closes: Vec<f64>,
    rsi: f64,
    bb_pos: f64,
    mtf_key: String,
    mtf_chunk_bars: i32,
    mtf_has_ema: bool,
    mtf_ema: f64,
    mtf_ema_hist: Vec<f64>,
    pending: bool,
    pending_stop: f64,
}

/// ag_trend_mtf_risk 是 ctp-strategy/go/ag_trend.go 中同名策略的 Rust 移植。
struct AgTrendMTFRisk {
    fast: i32,
    slow: i32,
    trend: i32,
    atr_period: i32,
    stop_atr: f64,
    trail_atr: f64,
    warmup_bars: i32,
    allow_long: bool,
    allow_short: bool,
    use_filters: bool,
    max_vol_ratio: f64,
    vol_avg_bars: i32,
    slope_bars: i32,
    min_slope_atr: f64,
    short_slope_max: f64,
    use_macd: bool,
    macd_fast: i32,
    macd_slow: i32,
    macd_signal: i32,
    short_min_rsi: f64,
    short_bb_pos_min: f64,
    boll_period: i32,
    boll_k: f64,
    use_mtf_short_filter: bool,
    mtf_bars: i32,
    mtf_ema_period: i32,
    mtf_slope_bars: i32,
    risk_pct: f64,
    size_risk_base: f64,
    states: BTreeMap<String, AgTrendState>,
    pending_count: usize,
}

impl AgTrendMTFRisk {
    fn new() -> Self {
        Self {
            fast: 9,
            slow: 21,
            trend: 400,
            atr_period: 14,
            stop_atr: 5.0,
            trail_atr: 5.5,
            warmup_bars: 0,
            allow_long: true,
            allow_short: true,
            use_filters: true,
            max_vol_ratio: 1.5,
            vol_avg_bars: 20,
            slope_bars: 20,
            min_slope_atr: 0.10,
            short_slope_max: -0.10,
            use_macd: true,
            macd_fast: 12,
            macd_slow: 26,
            macd_signal: 9,
            short_min_rsi: 35.0,
            short_bb_pos_min: -1.0,
            boll_period: 20,
            boll_k: 2.0,
            use_mtf_short_filter: true,
            mtf_bars: 2,
            mtf_ema_period: 5,
            mtf_slope_bars: 5,
            risk_pct: 0.008,
            size_risk_base: 50000.0,
            states: BTreeMap::new(),
            pending_count: 0,
        }
    }
}

impl Strategy for AgTrendMTFRisk {
    fn name(&self) -> String {
        "ag_trend_mtf_risk".into()
    }

    fn param_spec(&self) -> Vec<ParamDef> {
        let mk = |name: &str, desc: &str, v: f64| ParamDef {
            name: name.into(),
            desc: desc.into(),
            default_value: v,
            attr: BTreeMap::new(),
        };
        vec![
            mk("fast", "快 EMA 周期", 9.0),
            mk("slow", "慢 EMA 周期", 21.0),
            mk("trend", "大趋势过滤 EMA 周期", 400.0),
            mk("atrPeriod", "ATR 周期", 14.0),
            mk("stopATR", "初始止损 ATR 倍数", 5.0),
            mk("trailATR", "移动止损 ATR 倍数", 5.5),
            mk("warmupBars", "预热有效 bar 数（0=自动 max(trend, slow+2)）", 0.0),
            mk("allowLong", "允许做多", 1.0),
            mk("allowShort", "允许做空", 1.0),
            mk("useFilters", "启用斜率/量能过滤", 1.0),
            mk("maxVolRatio", "成交量上限/均量", 1.5),
            mk("volAvgBars", "成交量均值窗口", 20.0),
            mk("slopeBars", "EMA400 斜率回看 bar 数", 20.0),
            mk("minSlopeATR", "做多 EMA400 斜率下限", 0.10),
            mk("shortSlopeMax", "做空 EMA400 斜率上限", -0.10),
            mk("useMACD", "使用 MACD DIF/DEA 方向确认", 1.0),
            mk("macdFast", "MACD 快 EMA", 12.0),
            mk("macdSlow", "MACD 慢 EMA", 26.0),
            mk("macdSignal", "MACD 信号线 EMA", 9.0),
            mk("shortMinRSI", "做空时 RSI14 下限", 35.0),
            mk("shortBBPosMin", "做空时布林带位置下限（-1=下轨）", -1.0),
            mk("bollPeriod", "布林带周期", 20.0),
            mk("bollK", "布林带标准差倍数", 2.0),
            mk("useMTFShortFilter", "做空时启用 30m EMA5 斜率过滤", 1.0),
            mk("mtfBars", "中期周期由多少根 15m bar 合成（2=30m）", 2.0),
            mk("mtfEmaPeriod", "中期 EMA 周期", 5.0),
            mk("mtfSlopeBars", "中期 EMA 斜率回看中期 bar 数", 5.0),
            mk("riskPct", "单笔目标风险占权益比例（0.008=0.8%）", 0.008),
            mk("sizeRiskBase", "风险定手数合成止损基准（需与 -risk 参数一致）", 50000.0),
            mk("tpFrac", "止盈平仓比例（保留参数约定）", 1.0),
        ]
    }

    fn init(&mut self, params: &Params) -> MoonResult<()> {
        self.fast = param_int(params, "fast", 9.0);
        self.slow = param_int(params, "slow", 21.0);
        self.trend = param_int(params, "trend", 400.0);
        self.atr_period = param_int(params, "atrPeriod", 14.0);
        self.stop_atr = param_or(params, "stopATR", 5.0);
        self.trail_atr = param_or(params, "trailATR", 5.5);
        self.warmup_bars = param_int(params, "warmupBars", 0.0);
        self.allow_long = param_int(params, "allowLong", 1.0) != 0;
        self.allow_short = param_int(params, "allowShort", 1.0) != 0;
        self.use_filters = param_int(params, "useFilters", 1.0) != 0;
        self.max_vol_ratio = param_or(params, "maxVolRatio", 1.5);
        self.vol_avg_bars = param_int(params, "volAvgBars", 20.0);
        self.slope_bars = param_int(params, "slopeBars", 20.0);
        self.min_slope_atr = param_or(params, "minSlopeATR", 0.10);
        self.short_slope_max = param_or(params, "shortSlopeMax", -0.10);
        self.use_macd = param_int(params, "useMACD", 1.0) != 0;
        self.macd_fast = param_int(params, "macdFast", 12.0);
        self.macd_slow = param_int(params, "macdSlow", 26.0);
        self.macd_signal = param_int(params, "macdSignal", 9.0);
        self.short_min_rsi = param_or(params, "shortMinRSI", 35.0);
        self.short_bb_pos_min = param_or(params, "shortBBPosMin", -1.0);
        self.boll_period = param_int(params, "bollPeriod", 20.0);
        self.boll_k = param_or(params, "bollK", 2.0);
        self.use_mtf_short_filter = param_int(params, "useMTFShortFilter", 1.0) != 0;
        self.mtf_bars = param_int(params, "mtfBars", 2.0);
        self.mtf_ema_period = param_int(params, "mtfEmaPeriod", 5.0);
        self.mtf_slope_bars = param_int(params, "mtfSlopeBars", 5.0);
        self.risk_pct = param_or(params, "riskPct", 0.008);
        self.size_risk_base = param_or(params, "sizeRiskBase", 50000.0);

        if self.fast < 1 || self.slow < 1 || self.atr_period < 1 {
            return Err("fast/slow/atrPeriod must be positive".into());
        }
        if self.fast >= self.slow {
            return Err(format!(
                "fast ({}) must be less than slow ({})",
                self.fast, self.slow
            ));
        }
        if self.trend < 0 {
            return Err("trend must be non-negative".into());
        }
        if self.stop_atr <= 0.0 {
            return Err("stopATR must be positive".into());
        }
        if self.trail_atr < 0.0 {
            return Err("trailATR must be non-negative".into());
        }
        if self.vol_avg_bars < 2 {
            self.vol_avg_bars = 20;
        }
        if self.slope_bars < 1 {
            self.slope_bars = 20;
        }
        if self.macd_fast < 1 {
            self.macd_fast = 12;
        }
        if self.macd_slow <= self.macd_fast {
            self.macd_slow = 26;
        }
        if self.macd_signal < 1 {
            self.macd_signal = 9;
        }
        if self.boll_period < 2 {
            self.boll_period = 20;
        }
        if self.boll_k <= 0.0 {
            self.boll_k = 2.0;
        }
        if self.mtf_bars < 2 {
            self.mtf_bars = 2;
        }
        if self.mtf_ema_period < 1 {
            self.mtf_ema_period = 5;
        }
        if self.mtf_slope_bars < 1 {
            self.mtf_slope_bars = 5;
        }
        if self.risk_pct < 0.0 {
            return Err("riskPct must be non-negative".into());
        }
        if self.size_risk_base <= 0.0 {
            self.size_risk_base = 50000.0;
        }
        if self.max_vol_ratio < 0.0 {
            return Err("maxVolRatio must be non-negative".into());
        }
        if self.warmup_bars <= 0 {
            self.warmup_bars = (self.slow + 2).max(self.trend);
        }
        self.states.clear();
        self.pending_count = 0;
        Ok(())
    }

    fn on_tick(&mut self, ctx: &mut dyn Context) {
        if self.pending_count == 0 {
            return;
        }
        let sym = ctx.symbol();
        let Some(st) = self.states.get_mut(&sym) else {
            return;
        };
        if !st.pending {
            return;
        }
        if !ctx.position().is_zero() {
            ctx.set_stops(st.pending_stop, 0.0);
            st.last_stop = st.pending_stop;
            st.has_last = true;
            st.pending = false;
            self.pending_count = self.pending_count.saturating_sub(1);
        }
    }

    fn on_bar(&mut self, ctx: &mut dyn Context) {
        let bars = ctx.history(1);
        let Some(b) = bars.last().cloned() else {
            return;
        };
        if !valid_ag_bar(b.start) {
            return;
        }

        let sym = ctx.symbol();
        let st = self.states.entry(sym).or_default();
        let idx = st.bars;
        st.bars += 1;

        let prev_fast = st.ema_fast;
        let prev_slow = st.ema_slow;
        if idx == 0 {
            st.ema_fast = b.close;
            st.ema_slow = b.close;
            st.ema_trend = b.close;
            st.macd_fast_e = b.close;
            st.macd_slow_e = b.close;
            st.macd_dif = 0.0;
            st.macd_dea = 0.0;
        } else {
            st.ema_fast = ema_step(st.ema_fast, b.close, self.fast);
            st.ema_slow = ema_step(st.ema_slow, b.close, self.slow);
            if self.trend > 0 {
                st.ema_trend = ema_step(st.ema_trend, b.close, self.trend);
            }
            st.macd_fast_e = ema_step(st.macd_fast_e, b.close, self.macd_fast);
            st.macd_slow_e = ema_step(st.macd_slow_e, b.close, self.macd_slow);
            st.macd_dif = st.macd_fast_e - st.macd_slow_e;
            st.macd_dea = ema_step(st.macd_dea, st.macd_dif, self.macd_signal);
        }

        let keep = 20usize.max(self.boll_period as usize);
        st.closes.push(b.close);
        if st.closes.len() > keep {
            let excess = st.closes.len() - keep;
            st.closes.drain(..excess);
        }

        if st.closes.len() >= 15 {
            let mut gains = 0.0;
            let mut losses = 0.0;
            let n = st.closes.len();
            for j in (n - 14)..n {
                let dif = st.closes[j] - st.closes[j - 1];
                if dif > 0.0 {
                    gains += dif;
                } else {
                    losses -= dif;
                }
            }
            if losses <= 0.0 {
                st.rsi = 100.0;
            } else if gains <= 0.0 {
                st.rsi = 0.0;
            } else {
                let rs = gains / losses;
                st.rsi = 100.0 - 100.0 / (1.0 + rs);
            }
        } else {
            st.rsi = 50.0;
        }

        if st.closes.len() >= self.boll_period as usize {
            let n = self.boll_period as usize;
            let start = st.closes.len() - n;
            let sum: f64 = st.closes[start..].iter().sum();
            let mid = sum / n as f64;
            let sum_sq: f64 = st.closes[start..]
                .iter()
                .map(|v| {
                    let d = v - mid;
                    d * d
                })
                .sum();
            let sd = (sum_sq / n as f64).sqrt();
            let upper = mid + self.boll_k * sd;
            if upper > mid {
                st.bb_pos = (b.close - mid) / (upper - mid);
            } else {
                st.bb_pos = 0.0;
            }
        } else {
            st.bb_pos = 0.0;
        }

        let mut pc = st.prev_close;
        if idx == 0 || pc <= 0.0 {
            pc = b.open;
        }
        let tr = (b.high - b.low)
            .max((b.high - pc).abs())
            .max((b.low - pc).abs());
        st.trs.push(tr);
        if st.trs.len() > self.atr_period as usize {
            let excess = st.trs.len() - self.atr_period as usize;
            st.trs.drain(..excess);
        }
        let sum: f64 = st.trs.iter().sum();
        st.atr = sum / st.trs.len() as f64;
        st.prev_close = b.close;

        if self.use_mtf_short_filter {
            let m = cst_minute_of_day(b.start);
            let (sess, last_of_sess) = if m >= 21 * 60 || m < 2 * 60 + 30 {
                (1, m == 2 * 60 + 15)
            } else if m < 10 * 60 + 15 {
                (2, m == 10 * 60)
            } else if m < 11 * 60 + 30 {
                (3, m == 11 * 60 + 15)
            } else {
                (4, m == 14 * 60 + 45)
            };
            let key = format!("{}-{}", b.trading_day, sess);
            if key != st.mtf_key {
                st.mtf_key = key;
                st.mtf_chunk_bars = 0;
            }
            st.mtf_chunk_bars += 1;
            if st.mtf_chunk_bars >= self.mtf_bars || last_of_sess {
                if !st.mtf_has_ema {
                    st.mtf_ema = b.close;
                    st.mtf_has_ema = true;
                } else {
                    st.mtf_ema = ema_step(st.mtf_ema, b.close, self.mtf_ema_period);
                }
                st.mtf_ema_hist.push(st.mtf_ema);
                let keep = self.mtf_slope_bars as usize + 1;
                if st.mtf_ema_hist.len() > keep {
                    let excess = st.mtf_ema_hist.len() - keep;
                    st.mtf_ema_hist.drain(..excess);
                }
                st.mtf_chunk_bars = 0;
            }
        }

        if self.vol_avg_bars >= 2 {
            st.vols.push(b.volume);
            let keep = self.vol_avg_bars as usize;
            if st.vols.len() > keep {
                let excess = st.vols.len() - keep;
                st.vols.drain(..excess);
            }
        }
        if self.trend > 0 {
            st.ema_trend_hist.push(st.ema_trend);
            let keep = self.slope_bars as usize + 1;
            if st.ema_trend_hist.len() > keep {
                let excess = st.ema_trend_hist.len() - keep;
                st.ema_trend_hist.drain(..excess);
            }
        }

        let pos = ctx.position();
        if !pos.is_zero() {
            if st.pending {
                let pending_stop = st.pending_stop;
                ctx.set_stops(pending_stop, 0.0);
                st.last_stop = pending_stop;
                st.has_last = true;
                st.pending = false;
                self.pending_count = self.pending_count.saturating_sub(1);
            }
            if self.trail_atr > 0.0 && st.atr > 0.0 {
                let dir = pos.dir.to_int();
                if dir > 0 {
                    let cand = b.close - self.trail_atr * st.atr;
                    if !st.has_last || cand > st.last_stop {
                        st.last_stop = cand;
                        st.has_last = true;
                        ctx.set_stops(cand, 0.0);
                    }
                } else {
                    let cand = b.close + self.trail_atr * st.atr;
                    if !st.has_last || cand < st.last_stop {
                        st.last_stop = cand;
                        st.has_last = true;
                        ctx.set_stops(cand, 0.0);
                    }
                }
            }
            return;
        }
        st.has_last = false;
        st.last_stop = 0.0;
        if st.pending {
            st.pending = false;
            self.pending_count = self.pending_count.saturating_sub(1);
        }

        if self.warmup_bars as i64 > idx || (self.slow + 2) as i64 > idx {
            return;
        }
        if idx == 0 {
            return;
        }

        let cross_up = st.ema_fast > st.ema_slow && prev_fast <= prev_slow;
        let cross_dn = st.ema_fast < st.ema_slow && prev_fast >= prev_slow;
        let dir = if cross_up {
            1
        } else if cross_dn {
            -1
        } else {
            0
        };
        if dir == 0 {
            return;
        }
        if dir > 0 && !self.allow_long {
            return;
        }
        if dir < 0 && !self.allow_short {
            return;
        }
        if self.trend > 0 {
            if dir > 0 && b.close <= st.ema_trend {
                return;
            }
            if dir < 0 && b.close >= st.ema_trend {
                return;
            }
        }
        if st.atr <= 0.0 {
            return;
        }
        if self.use_filters {
            if self.max_vol_ratio > 0.0 && st.vols.len() >= self.vol_avg_bars as usize {
                let vsum: f64 = st.vols.iter().sum();
                let avg_vol = vsum / st.vols.len() as f64;
                if avg_vol > 0.0 && b.volume > self.max_vol_ratio * avg_vol {
                    return;
                }
            }
            if self.trend > 0
                && st.ema_trend_hist.len() >= self.slope_bars as usize + 1
            {
                let n = st.ema_trend_hist.len();
                let sl = (st.ema_trend_hist[n - 1]
                    - st.ema_trend_hist[n - 1 - self.slope_bars as usize])
                    / st.atr;
                if dir > 0 {
                    if sl < self.min_slope_atr {
                        return;
                    }
                } else if sl > self.short_slope_max {
                    return;
                }
            }
        }
        if self.use_macd {
            if dir > 0 && st.macd_dif <= st.macd_dea {
                return;
            }
            if dir < 0 && st.macd_dif >= st.macd_dea {
                return;
            }
        }
        if dir < 0 {
            if self.short_min_rsi > 0.0 && st.rsi < self.short_min_rsi {
                return;
            }
            if self.short_bb_pos_min > -1e8 && st.bb_pos < self.short_bb_pos_min {
                return;
            }
        }
        if dir < 0
            && self.use_mtf_short_filter
            && st.mtf_ema_hist.len() >= self.mtf_slope_bars as usize + 1
        {
            let n = st.mtf_ema_hist.len();
            if st.mtf_ema_hist[n - 1]
                >= st.mtf_ema_hist[n - 1 - self.mtf_slope_bars as usize]
            {
                return;
            }
        }

        let stop = b.close - dir as f64 * self.stop_atr * st.atr;
        if dir > 0 && stop >= b.close {
            return;
        }
        if dir < 0 && stop <= b.close {
            return;
        }

        if self.risk_pct > 0.0 {
            let risk_per_lot = self.stop_atr * st.atr;
            if risk_per_lot <= 0.0 {
                return;
            }
            let desired = (ctx.equity() * self.risk_pct / risk_per_lot).floor();
            if desired < 1.0 {
                return;
            }
            let synthetic_risk = self.size_risk_base / (desired + 0.5);
            if synthetic_risk <= 0.0 {
                return;
            }
            let synth_stop = b.close - dir as f64 * synthetic_risk;
            if let Err(e) = ctx.enter(dir, synth_stop, 0.0) {
                ctx.log(&format!("ag_trend risk enter rejected: {}", e));
                return;
            }
            st.pending = true;
            st.pending_stop = stop;
            st.last_stop = stop;
            st.has_last = true;
            self.pending_count += 1;
            return;
        }

        if let Err(e) = ctx.enter(dir, stop, 0.0) {
            ctx.log(&format!("ag_trend enter rejected: {}", e));
            return;
        }
        st.last_stop = stop;
        st.has_last = true;
    }
}

pub(crate) fn register_ag_strategies(
    registry: &mut BTreeMap<String, StrategyFactory>,
) {
    registry.insert(
        "ag_trend_mtf_risk".into(),
        std::sync::Arc::new(|| Box::new(AgTrendMTFRisk::new()) as Box<dyn Strategy>),
    );
}
