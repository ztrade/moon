#include "moon/aggregate.hpp"

#include <algorithm>

#include "moon/calendar.hpp"

namespace moon {

TickAgg::TickAgg(int64_t period_seconds) {
  if (period_seconds <= 0) period_seconds = 60;
  period_ = period_seconds;
}

void TickAgg::add(const Tick& t) {
  double inc = t.volume - last_vol_;
  if (first_) {
    inc = 0.0;
    first_ = false;
  } else if (!t.trading_day.empty() && !last_day_.empty() && t.trading_day != last_day_) {
    inc = 0.0;
  } else if (inc < 0.0) {
    inc = 0.0;
  }
  last_vol_ = t.volume;
  if (!t.trading_day.empty()) last_day_ = t.trading_day;
  if (inc <= 0.0) return;

  const int64_t b = static_cast<int64_t>(t.ts) / period_ * period_;
  if (!has_ || b != cur_.start) {
    flush();
    cur_ = Bar{};
    cur_.start = b;
    cur_.trading_day = parse_trading_day(t.trading_day);
    cur_.open = t.last;
    cur_.high = t.last;
    cur_.low = t.last;
    cur_.close = t.last;
    has_ = true;
  }
  if (t.last > cur_.high) cur_.high = t.last;
  if (t.last < cur_.low) cur_.low = t.last;
  cur_.close = t.last;
  cur_.volume += inc;
}

void TickAgg::add(const std::vector<Tick>& ticks) {
  for (const auto& t : ticks) add(t);
}

void TickAgg::flush() {
  if (has_) {
    bars_.push_back(cur_);
    has_ = false;
  }
}

std::vector<Bar> TickAgg::result() {
  flush();
  return bars_;
}

std::vector<Bar> aggregate_ticks(const std::vector<Tick>& ticks, int64_t period_seconds) {
  TickAgg a(period_seconds);
  a.add(ticks);
  return a.result();
}

}  // namespace moon
