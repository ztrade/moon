use crate::types::{Bar, Order, Position, Tick};
use crate::MoonResult;

pub trait Context {
    fn history(&self, n: i32) -> Vec<Bar>;
    fn history_of(&self, symbol: &str, n: i32) -> Vec<Bar>;
    fn tick(&self) -> Option<&Tick>;
    fn symbol(&self) -> String;
    fn symbols(&self) -> Vec<String>;
    fn now(&self) -> i64;
    fn position(&self) -> Position;
    fn position_of(&self, symbol: &str) -> Position;
    fn working_orders(&self) -> Vec<Order>;
    fn equity(&self) -> f64;
    fn enter(&mut self, dir: i32, stop: f64, target: f64) -> MoonResult<i64>;
    fn enter_limit(
        &mut self,
        dir: i32,
        limit_px: f64,
        stop: f64,
        target: f64,
    ) -> MoonResult<i64>;
    fn exit_part(&mut self, frac: f64) -> MoonResult<i64>;
    fn exit_all(&mut self) -> MoonResult<i64>;
    fn exit_qty(&mut self, dir: i32, qty: i32) -> MoonResult<i64>;
    fn cancel(&mut self, id: i64) -> MoonResult<()>;
    fn cancel_all(&mut self) -> i32;
    fn set_stops(&mut self, stop: f64, target: f64);
    fn signal(&mut self, message: &str);
    fn log(&mut self, message: &str);
    fn tick_size(&self) -> f64 {
        0.0
    }
}
