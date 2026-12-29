#pragma once

#include <cstdint>
#include <utility>
#include <vector>

#include "moon/types.hpp"

namespace moon {

struct Stats {
  int n = 0;
  double mean_r = 0.0;
  double median_r = 0.0;
  double win_rate = 0.0;  // percent
  double t_stat = 0.0;
  double sum_r = 0.0;
};

struct RiskStats {
  int days = 0;
  double annual_return = 0.0;  // percent, arithmetic annualization
  double annual_vol = 0.0;     // percent
  double sharpe = 0.0;
  double sortino = 0.0;
  double calmar = 0.0;
  double max_dd = 0.0;
  int active_days = 0;
  double win_days = 0.0;  // percent among active days
};

struct DailyCross {
  int day = 0;
  double equity = 0.0;
};

struct DailyReturnsEnd {
  int day = 0;
  std::vector<DailyCross> crosses;
  double last_bar_equity = 0.0;
};

Stats calc_stats(const std::vector<double>& rs);
double max_drawdown(double init_equity, const std::vector<double>& equity);
std::vector<double> rs(const std::vector<Trade>& trades);
double net_per_risk(const std::vector<Trade>& trades);
std::pair<Stats, Stats> split_half(const std::vector<Trade>& trades);

std::vector<double> daily_returns(const std::vector<Bar>& bars,
                                  const std::vector<double>& equity, double init_equity,
                                  const DailyReturnsEnd& end);
RiskStats calc_risk(const std::vector<double>& daily, double max_dd);

}  // namespace moon
