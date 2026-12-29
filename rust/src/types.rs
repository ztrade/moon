use crate::MoonResult;

pub const BOOK_LEVELS: usize = 5;
pub const ORDER_PENDING: &str = "待报";
pub const ORDER_WORKING: &str = "已报";
pub const ORDER_PARTIAL: &str = "部分成交";
pub const ORDER_FILLED: &str = "全部成交";
pub const ORDER_REJECTED: &str = "拒单";
pub const ORDER_CANCELED: &str = "已撤销";

#[derive(Clone, Copy, Debug, PartialEq, Eq, Default)]
pub enum Dir {
    #[default]
    Flat,
    Long,
    Short,
}

impl Dir {
    pub fn from_int(v: i32) -> Dir {
        match v {
            1 => Dir::Long,
            -1 => Dir::Short,
            _ => Dir::Flat,
        }
    }
    pub fn to_int(self) -> i32 {
        match self {
            Dir::Flat => 0,
            Dir::Long => 1,
            Dir::Short => -1,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Default)]
pub enum ExitReason {
    Stop,
    Target,
    Flat,
    #[default]
    Signal,
    End,
}

impl ExitReason {
    pub fn as_str(self) -> &'static str {
        match self {
            ExitReason::Stop => "stop",
            ExitReason::Target => "target",
            ExitReason::Flat => "flat",
            ExitReason::Signal => "signal",
            ExitReason::End => "end",
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub struct Position {
    pub dir: Dir,
    pub lots: f64,
}

impl Position {
    pub fn is_zero(&self) -> bool {
        self.dir == Dir::Flat || self.lots <= 0.0
    }
}

#[derive(Clone, Debug, Default)]
pub struct Trade {
    pub tag: String,
    pub symbol: String,
    pub seq: i32,
    pub dir: Dir,
    pub entry_ts: i64,
    pub exit_ts: i64,
    pub entry_px: f64,
    pub exit_px: f64,
    pub lots: f64,
    pub open_id: i64,
    pub stop_px: f64,
    pub risk: f64,
    pub r: f64,
    pub fees: f64,
    pub reason: ExitReason,
}

#[derive(Clone, Copy, Debug, Default)]
pub struct Level {
    pub px: f64,
    pub vol: f64,
}

#[derive(Clone, Debug, Default)]
pub struct Tick {
    pub symbol: String,
    pub ts: f64,
    pub last: f64,
    pub open: f64,
    pub high: f64,
    pub low: f64,
    pub pre_close: f64,
    pub volume: f64,
    pub open_interest: f64,
    pub trading_day: String,
    pub upper_limit: f64,
    pub lower_limit: f64,
    pub bids: [Level; BOOK_LEVELS],
    pub asks: [Level; BOOK_LEVELS],
}

impl Tick {
    pub fn fill_buy(&self, lots: f64) -> f64 {
        if lots <= 0.0 {
            return self.last;
        }
        eat_book_use(&self.asks, lots, self.last, None)
    }

    pub fn fill_sell(&self, lots: f64) -> f64 {
        if lots <= 0.0 {
            return self.last;
        }
        eat_book_use(&self.bids, lots, self.last, None)
    }
}

pub fn eat_book_use(
    levels: &[Level; BOOK_LEVELS],
    lots: f64,
    fallback: f64,
    mut used: Option<&mut [f64; BOOK_LEVELS]>,
) -> f64 {
    let mut remain = lots;
    let mut sum = 0.0;
    let mut last_px = 0.0;
    for i in 0..BOOK_LEVELS {
        let lv = levels[i];
        if lv.px <= 0.0 || lv.vol <= 0.0 {
            continue;
        }
        last_px = lv.px;
        let mut avail = lv.vol;
        if let Some(u) = used.as_deref() {
            avail -= u[i];
        }
        if avail <= 0.0 {
            continue;
        }
        let take = remain.min(avail);
        if let Some(u) = used.as_deref_mut() {
            u[i] += take;
        }
        sum += take * lv.px;
        remain -= take;
        if remain <= 1e-9 {
            return if lots > 0.0 { sum / lots } else { fallback };
        }
    }
    if last_px <= 0.0 {
        return fallback;
    }
    sum += remain * last_px;
    if lots > 0.0 {
        sum / lots
    } else {
        fallback
    }
}

#[derive(Clone, Debug, Default)]
pub struct Bar {
    pub start: i64,
    pub trading_day: i32,
    pub open: f64,
    pub high: f64,
    pub low: f64,
    pub close: f64,
    pub volume: f64,
}

pub fn valid_ohlc(b: &Bar) -> bool {
    for v in [b.open, b.high, b.low, b.close] {
        if !v.is_finite() || v <= 0.0 {
            return false;
        }
    }
    b.high >= b.open
        && b.high >= b.close
        && b.high >= b.low
        && b.low <= b.open
        && b.low <= b.close
}

#[derive(Clone, Debug, Default)]
pub struct Order {
    pub id: i64,
    pub symbol: String,
    pub dir: Dir,
    pub close: bool,
    pub price: f64,
    pub qty: i32,
    pub filled: i32,
    pub stop: f64,
    pub target: f64,
    pub status: String,
}

pub trait TickFeed {
    fn ticks(&self, from: i64, to: i64) -> MoonResult<Vec<Tick>>;
}

/// Simple in-memory feed for tests and local data.
pub struct VectorTickFeed {
    pub all: Vec<Tick>,
}

impl VectorTickFeed {
    pub fn new(all: Vec<Tick>) -> Self {
        Self { all }
    }
}

impl TickFeed for VectorTickFeed {
    fn ticks(&self, from: i64, to: i64) -> MoonResult<Vec<Tick>> {
        let mut out: Vec<Tick> = self
            .all
            .iter()
            .filter(|t| {
                let ti = t.ts as i64;
                ti >= from && ti < to
            })
            .cloned()
            .collect();
        out.sort_by(|a, b| a.ts.partial_cmp(&b.ts).unwrap_or(std::cmp::Ordering::Equal));
        Ok(out)
    }
}
