#pragma once

#include <cstdint>
#include <string>
#include <vector>

#include "moon/backtest.hpp"
#include "moon/spec.hpp"
#include "moon/strategy.hpp"
#include "moon/types.hpp"

namespace moon {

struct SymbolConfig {
  Spec spec;
  std::vector<Bar> bars;
  TickFeed* feed = nullptr;
  std::string contract;
  double tick_size = 0.0;
};

struct PortfolioConfig {
  std::vector<SymbolConfig> symbols;
  double init_equity = 0.0;
  double risk_money = 0.0;
  double max_lots = 0.0;
  double margin_cap_pct = 0.0;  // <=0 defaults to 40
  double fee_mult = 0.0;        // <=0 defaults to 1
  int flat_before = 0;
  double target_frac = 0.0;
  int64_t bar_seconds = 0;
  int64_t from = 0;
  int64_t to = 0;
  bool verbose = false;
  std::string tag;
};

Expected<Result> run_portfolio(Strategy& strategy, PortfolioConfig cfg);

}  // namespace moon
