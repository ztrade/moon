pub mod aggregate;
pub mod backtest;
pub mod calendar;
pub mod context;
pub mod json;
pub mod portfolio;
pub mod runner;
pub mod spec;
pub mod spec_data;
pub mod stats;
pub mod strategy;
pub mod strategy_ag;
pub mod tdengine;
pub mod types;

pub type MoonResult<T> = Result<T, String>;

pub use aggregate::{aggregate_ticks, TickAgg};
pub use calendar::*;
pub use context::Context;
pub use json::Json;
pub use spec::*;
pub use stats::*;
pub use strategy::*;
pub use tdengine::*;
pub use types::*;
