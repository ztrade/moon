#pragma once

#include <cstdint>
#include <string>
#include <vector>

#include "moon/spec.hpp"
#include "moon/stats.hpp"
#include "moon/strategy.hpp"
#include "moon/types.hpp"

namespace moon {

struct Config {
  Spec spec;
  std::vector<Bar> bars;
  double init_equity = 0.0;

  double risk_money = 0.0;
  double max_lots = 0.0;       // 0 = unlimited
  double margin_cap_pct = 0.0; // <=0 defaults to 40
  double fee_mult = 0.0;       // <=0 defaults to 1
  int flat_before = 0;         // minutes before session end; 0 = disabled
  double target_frac = 0.0;    // <=0 or >=1 = full target close
  TickFeed* feed = nullptr;    // required
  int64_t bar_seconds = 0;     // <=0 falls back to 60 with a warning
  int64_t from = 0;            // unix seconds, 0 = from first bar start
  int64_t to = 0;              // unix seconds, 0 = end of last bar window
  bool verbose = false;
  std::string tag;
  std::string contract;
  double tick_size = 0.0;
};

struct Result {
  std::vector<Trade> trades;
  std::vector<double> equity;
  std::vector<int64_t> equity_ts;
  double init_equity = 0.0;
  double end_equity = 0.0;
  double fees = 0.0;
  int bars = 0;
  int rejected = 0;
  double max_dd = 0.0;
  RiskStats risk;
  std::vector<std::string> warnings;
  std::vector<std::string> symbols;
};

Expected<Result> run(Strategy& strategy, Config cfg);

}  // namespace moon
