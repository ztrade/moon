use std::collections::{BTreeMap, BTreeSet};
use std::sync::{Arc, Mutex, OnceLock};

use crate::context::Context;
use crate::types::{Bar, Dir, Position};
use crate::MoonResult;

#[derive(Clone, Debug)]
pub struct ParamDef {
    pub name: String,
    pub desc: String,
    pub default_value: f64,
    pub attr: BTreeMap<String, String>,
}

pub type Params = BTreeMap<String, f64>;

pub trait Strategy {
    fn name(&self) -> String;
    fn param_spec(&self) -> Vec<ParamDef> {
        Vec::new()
    }
    fn init(&mut self, params: &Params) -> MoonResult<()>;
    fn on_tick(&mut self, ctx: &mut dyn Context);
    fn on_bar(&mut self, ctx: &mut dyn Context);
}

pub type StrategyFactory = Arc<dyn Fn() -> Box<dyn Strategy> + Send + Sync>;

fn param_or(params: &Params, key: &str, fallback: f64) -> f64 {
    *params.get(key).unwrap_or(&fallback)
}

struct BuyHold {
    stop_pct: f64,
    entered: BTreeSet<String>,
}

impl BuyHold {
    fn new() -> Self {
        Self {
            stop_pct: 8.0,
            entered: BTreeSet::new(),
        }
    }
}

impl Strategy for BuyHold {
    fn name(&self) -> String {
        "buy_hold".into()
    }
    fn param_spec(&self) -> Vec<ParamDef> {
        vec![
            ParamDef {
                name: "stopPct".into(),
                desc: "初始止损百分比（%）".into(),
                default_value: 8.0,
                attr: BTreeMap::new(),
            },
            ParamDef {
                name: "tpFrac".into(),
                desc: "止盈平仓比例（0/<=0 视为 1）".into(),
                default_value: 1.0,
                attr: BTreeMap::new(),
            },
        ]
    }
    fn init(&mut self, params: &Params) -> MoonResult<()> {
        self.stop_pct = param_or(params, "stopPct", 8.0);
        if !(self.stop_pct > 0.0 && self.stop_pct < 100.0) {
            return Err("buy_hold: stopPct must be in (0, 100)".into());
        }
        self.entered.clear();
        Ok(())
    }
    fn on_tick(&mut self, _ctx: &mut dyn Context) {}
    fn on_bar(&mut self, ctx: &mut dyn Context) {
        let sym = ctx.symbol();
        if self.entered.contains(&sym) {
            return;
        }
        if !ctx.position().is_zero() || !ctx.working_orders().is_empty() {
            return;
        }
        let bars = ctx.history(1);
        if bars.is_empty() {
            return;
        }
        let px = bars.last().unwrap().close;
        if !(px > 0.0) {
            return;
        }
        let stop = px * (1.0 - self.stop_pct / 100.0);
        if ctx.enter(1, stop, 0.0).is_ok() {
            self.entered.insert(sym);
        }
    }
}

struct MaCross {
    fast: i32,
    slow: i32,
    lookback: i32,
}

impl MaCross {
    fn new() -> Self {
        Self {
            fast: 5,
            slow: 20,
            lookback: 10,
        }
    }
}

impl Strategy for MaCross {
    fn name(&self) -> String {
        "ma_cross".into()
    }
    fn param_spec(&self) -> Vec<ParamDef> {
        let mk = |name: &str, desc: &str, v: f64| ParamDef {
            name: name.into(),
            desc: desc.into(),
            default_value: v,
            attr: BTreeMap::new(),
        };
        vec![
            mk("fast", "快均线周期（bar 数）", 5.0),
            mk("slow", "慢均线周期（bar 数）", 20.0),
            mk("stopLookback", "前低/前高止损回看 bar 数", 10.0),
            mk("tpFrac", "止盈平仓比例（0/<=0 视为 1）", 1.0),
        ]
    }
    fn init(&mut self, params: &Params) -> MoonResult<()> {
        self.fast = param_or(params, "fast", 5.0).round() as i32;
        self.slow = param_or(params, "slow", 20.0).round() as i32;
        self.lookback = param_or(params, "stopLookback", 10.0).round() as i32;
        if self.fast < 1 || self.slow < 2 || self.fast >= self.slow {
            return Err("ma_cross: need 1 <= fast < slow".into());
        }
        if self.lookback < 1 {
            self.lookback = 1;
        }
        Ok(())
    }
    fn on_tick(&mut self, _ctx: &mut dyn Context) {}
    fn on_bar(&mut self, ctx: &mut dyn Context) {
        let need = (self.slow + 1) as usize;
        let bars: Vec<Bar> = ctx.history(need as i32);
        if bars.len() < need {
            return;
        }
        let n = bars.len();
        let mean = |end_exclusive: usize, period: usize| -> f64 {
            let mut sum = 0.0;
            for i in (end_exclusive - period)..end_exclusive {
                sum += bars[i].close;
            }
            sum / period as f64
        };
        let fast = self.fast as usize;
        let slow = self.slow as usize;
        let fast_now = mean(n, fast);
        let slow_now = mean(n, slow);
        let fast_prev = mean(n - 1, fast);
        let slow_prev = mean(n - 1, slow);
        let mut signal = 0;
        if fast_now > slow_now && fast_prev <= slow_prev {
            signal = 1;
        }
        if fast_now < slow_now && fast_prev >= slow_prev {
            signal = -1;
        }
        let last = bars.last().unwrap().clone();
        let pos = ctx.position();
        let has_work = !ctx.working_orders().is_empty();
        if !pos.is_zero() && signal != 0 && pos.dir.to_int() != signal && !has_work {
            let _ = ctx.exit_all();
            return;
        }
        if !pos.is_zero() || has_work {
            return;
        }
        let mut want = signal;
        if want == 0 {
            if fast_now > slow_now {
                want = 1;
            } else if fast_now < slow_now {
                want = -1;
            }
        }
        if want == 0 {
            return;
        }
        let lb = (self.lookback as usize).min(n);
        if want > 0 {
            let mut low = f64::MAX;
            for b in &bars[(n - lb)..] {
                low = low.min(b.low);
            }
            let stop = low.min(last.close * 0.999);
            if stop > 0.0 {
                let _ = ctx.enter(1, stop, 0.0);
            }
        } else {
            let mut high = 0.0f64;
            for b in &bars[(n - lb)..] {
                high = high.max(b.high);
            }
            let stop = high.max(last.close * 1.001);
            let _ = ctx.enter(-1, stop, 0.0);
        }
    }
}

struct TickBreakout {
    threshold_pct: f64,
    stop_pct: f64,
    last_px: BTreeMap<String, f64>,
}

impl TickBreakout {
    fn new() -> Self {
        Self {
            threshold_pct: 0.05,
            stop_pct: 0.2,
            last_px: BTreeMap::new(),
        }
    }
}

impl Strategy for TickBreakout {
    fn name(&self) -> String {
        "tick_breakout".into()
    }
    fn param_spec(&self) -> Vec<ParamDef> {
        let mk = |name: &str, desc: &str, v: f64| ParamDef {
            name: name.into(),
            desc: desc.into(),
            default_value: v,
            attr: BTreeMap::new(),
        };
        vec![
            mk("thresholdPct", "相邻 tick 触发涨跌幅（%）", 0.05),
            mk("stopPct", "止损百分比（%）", 0.2),
            mk("tpFrac", "止盈平仓比例（0/<=0 视为 1）", 1.0),
        ]
    }
    fn init(&mut self, params: &Params) -> MoonResult<()> {
        self.threshold_pct = param_or(params, "thresholdPct", 0.05);
        self.stop_pct = param_or(params, "stopPct", 0.2);
        if !(self.threshold_pct > 0.0) {
            return Err("tick_breakout: thresholdPct must be > 0".into());
        }
        if !(self.stop_pct > 0.0 && self.stop_pct < 100.0) {
            return Err("tick_breakout: stopPct must be in (0, 100)".into());
        }
        self.last_px.clear();
        Ok(())
    }
    fn on_bar(&mut self, _ctx: &mut dyn Context) {}
    fn on_tick(&mut self, ctx: &mut dyn Context) {
        let tick_last = match ctx.tick() {
            Some(t) if t.last > 0.0 => t.last,
            _ => return,
        };
        let sym = ctx.symbol();
        let prev = match self.last_px.get(&sym).copied() {
            Some(v) if v > 0.0 => v,
            _ => {
                self.last_px.insert(sym, tick_last);
                return;
            }
        };
        let move_pct = (tick_last - prev) / prev * 100.0;
        self.last_px.insert(sym, tick_last);
        if move_pct.abs() < self.threshold_pct {
            return;
        }
        let signal = if move_pct > 0.0 { 1 } else { -1 };
        let pos: Position = ctx.position();
        if !pos.is_zero() && pos.dir.to_int() != signal && ctx.working_orders().is_empty() {
            let _ = ctx.exit_all();
            return;
        }
        if !pos.is_zero() || !ctx.working_orders().is_empty() {
            return;
        }
        let stop = if signal > 0 {
            tick_last * (1.0 - self.stop_pct / 100.0)
        } else {
            tick_last * (1.0 + self.stop_pct / 100.0)
        };
        let _ = ctx.enter(signal, stop, 0.0);
    }
}

fn strategy_registry() -> &'static Mutex<BTreeMap<String, StrategyFactory>> {
    static REG: OnceLock<Mutex<BTreeMap<String, StrategyFactory>>> = OnceLock::new();
    REG.get_or_init(|| {
        let mut m: BTreeMap<String, StrategyFactory> = BTreeMap::new();
        m.insert(
            "buy_hold".into(),
            Arc::new(|| Box::new(BuyHold::new()) as Box<dyn Strategy>),
        );
        m.insert(
            "ma_cross".into(),
            Arc::new(|| Box::new(MaCross::new()) as Box<dyn Strategy>),
        );
        m.insert(
            "tick_breakout".into(),
            Arc::new(|| Box::new(TickBreakout::new()) as Box<dyn Strategy>),
        );
        crate::strategy_ag::register_ag_strategies(&mut m);
        Mutex::new(m)
    })
}

pub fn register_strategy(name: &str, factory: StrategyFactory) {
    strategy_registry()
        .lock()
        .unwrap()
        .insert(name.to_string(), factory);
}

pub fn fill_defaults(strategy: &dyn Strategy, params: Params) -> Params {
    let mut out = Params::new();
    for def in strategy.param_spec() {
        out.insert(def.name, def.default_value);
    }
    for (k, v) in params {
        out.insert(k, v);
    }
    out
}

pub fn new_strategy(name: &str) -> MoonResult<Box<dyn Strategy>> {
    let factory = {
        let reg = strategy_registry().lock().unwrap();
        reg.get(name).cloned()
    };
    match factory {
        Some(f) => Ok(f()),
        None => {
            let reg = strategy_registry().lock().unwrap();
            let have: Vec<String> = reg.keys().cloned().collect();
            Err(format!(
                "moon: unknown strategy \"{}\" (have: {})",
                name,
                have.join(", ")
            ))
        }
    }
}

pub fn strategy_names() -> Vec<String> {
    let reg = strategy_registry().lock().unwrap();
    reg.keys().cloned().collect()
}

#[allow(dead_code)]
fn _unused(_d: Dir) {}
