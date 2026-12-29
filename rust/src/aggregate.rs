use crate::calendar::parse_trading_day;
use crate::types::{Bar, Tick};

pub struct TickAgg {
    period: i64,
    bars: Vec<Bar>,
    cur: Bar,
    has: bool,
    last_vol: f64,
    last_day: String,
    first: bool,
}

impl TickAgg {
    pub fn new(period_seconds: i64) -> Self {
        Self {
            period: if period_seconds <= 0 { 60 } else { period_seconds },
            bars: Vec::new(),
            cur: Bar::default(),
            has: false,
            last_vol: 0.0,
            last_day: String::new(),
            first: true,
        }
    }

    pub fn add(&mut self, t: &Tick) {
        let mut inc = t.volume - self.last_vol;
        if self.first {
            inc = 0.0;
            self.first = false;
        } else if !t.trading_day.is_empty()
            && !self.last_day.is_empty()
            && t.trading_day != self.last_day
        {
            inc = 0.0;
        } else if inc < 0.0 {
            inc = 0.0;
        }
        self.last_vol = t.volume;
        if !t.trading_day.is_empty() {
            self.last_day = t.trading_day.clone();
        }
        if inc <= 0.0 {
            return;
        }
        let ts = t.ts as i64;
        let b = ts / self.period * self.period;
        if !self.has || b != self.cur.start {
            self.flush();
            self.cur = Bar::default();
            self.cur.start = b;
            self.cur.trading_day = parse_trading_day(&t.trading_day);
            self.cur.open = t.last;
            self.cur.high = t.last;
            self.cur.low = t.last;
            self.cur.close = t.last;
            self.has = true;
        }
        if t.last > self.cur.high {
            self.cur.high = t.last;
        }
        if t.last < self.cur.low {
            self.cur.low = t.last;
        }
        self.cur.close = t.last;
        self.cur.volume += inc;
    }

    pub fn add_ticks(&mut self, ticks: &[Tick]) {
        for t in ticks {
            self.add(t);
        }
    }

    fn flush(&mut self) {
        if self.has {
            self.bars.push(self.cur.clone());
            self.has = false;
        }
    }

    pub fn result(mut self) -> Vec<Bar> {
        self.flush();
        self.bars
    }
}

pub fn aggregate_ticks(ticks: &[Tick], period_seconds: i64) -> Vec<Bar> {
    let mut a = TickAgg::new(period_seconds);
    a.add_ticks(ticks);
    a.result()
}
