#pragma once

#include <cstddef>
#include <map>
#include <optional>
#include <string>
#include <string_view>
#include <vector>

#include "moon/backtest.hpp"
#include "moon/json.hpp"
#include "moon/types.hpp"

namespace moon {

// ---------------------------------------------------------------------------
// Machine-readable report (mirrors runner/report_json.go)
// ---------------------------------------------------------------------------

struct RStatsOut {
  int n = 0;
  double mean = 0.0;
  double median = 0.0;
  double win = 0.0;  // percent
  double t = 0.0;
  double sum = 0.0;
};

struct HalfROut {
  double first_mean = 0.0;
  int first_n = 0;
  double second_mean = 0.0;
  int second_n = 0;
  bool same_sign = false;
};

struct EqStatsOut {
  double init = 0.0;
  double end = 0.0;
  double return_pct = 0.0;
  double max_dd_pct = 0.0;
};

struct RiskOut {
  int days = 0;
  int active_days = 0;
  double win_days_pct = 0.0;
  double annual_return_pct = 0.0;
  double annual_vol_pct = 0.0;
  double sharpe = 0.0;
  double sortino = 0.0;
  double calmar = 0.0;
};

struct CostOut {
  double fees = 0.0;
  double fee_pct_equity = 0.0;
  double gross_pnl = 0.0;
  double fee_over_gross_pct = 0.0;
};

struct SymbolOut {
  std::string symbol;
  int legs = 0;
  int rounds = 0;
  RStatsOut r;
  double net_per_risk = 0.0;
  double gross_pnl = 0.0;
  double fees = 0.0;
  std::map<std::string, int> exits;
};

struct Report {
  std::string strategy;
  std::string symbol;
  std::string start;
  std::string end;
  int tf = 0;
  double fee_mult = 0.0;
  bool bar_from_cache = false;

  // Portfolio fields: present iff this run used the portfolio entry point.
  std::optional<std::vector<std::string>> symbols;
  std::optional<std::map<std::string, bool>> bar_cache_by_symbol;
  std::optional<std::vector<SymbolOut>> per_symbol;

  int bars = 0;
  int legs = 0;
  int rounds = 0;
  int rejected = 0;

  RStatsOut r;
  double net_per_risk = 0.0;
  HalfROut half;
  EqStatsOut equity;
  RiskOut risk;
  CostOut cost;
  std::map<std::string, int> exits;
  std::vector<std::string> warnings;
};

// Parse comma-separated symbols: trim, lowercase, drop empties, dedupe, sort.
std::vector<std::string> parse_symbols(std::string_view text);

std::vector<SymbolOut> build_symbol_outs(const std::vector<Trade>& trades,
                                         const std::vector<std::string>& symbols);

Report build_report(const std::string& strategy, const std::vector<std::string>& symbols,
                    const std::string& start, const std::string& end, int tf, double fee_mult,
                    bool portfolio, const std::map<std::string, bool>& bar_cache,
                    const Result& res);

Json report_to_json(const Report& report);
std::string report_json_string(const Report& report);
bool write_report_json(const std::string& path, const Report& report, std::string& error);
bool write_trades_csv(const std::string& path, const std::vector<Trade>& trades, std::string& error);

// CLI entry point; returns process exit code.
int runner_main(int argc, char** argv);

}  // namespace moon
