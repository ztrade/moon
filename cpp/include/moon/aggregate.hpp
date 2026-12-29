#pragma once

#include <cstdint>
#include <vector>

#include "moon/types.hpp"

namespace moon {

// Stateful tick -> bar aggregator matching the reference moon semantics:
//  - only ticks whose cumulative Volume increased contribute to OHLC;
//  - the first tick and the first tick of a new TradingDay are baselines;
//  - negative increments are treated as zero;
//  - empty periods produce no bar;
//  - bars are aligned to floor(ts / period) * period.
class TickAgg {
 public:
  explicit TickAgg(int64_t period_seconds = 60);

  void add(const Tick& tick);
  void add(const std::vector<Tick>& ticks);

  // Flushes the in-progress bar and returns all bars. Do not add afterwards.
  std::vector<Bar> result();

 private:
  void flush();

  int64_t period_;
  std::vector<Bar> bars_;
  Bar cur_{};
  bool has_ = false;
  double last_vol_ = 0.0;
  std::string last_day_;
  bool first_ = true;
};

std::vector<Bar> aggregate_ticks(const std::vector<Tick>& ticks, int64_t period_seconds = 60);

}  // namespace moon
