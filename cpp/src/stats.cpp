#include "moon/stats.hpp"

#include <algorithm>
#include <cmath>
#include <map>
#include <set>

#include "moon/calendar.hpp"

namespace moon {
namespace {

double pct(int a, int b) {
  if (b == 0) return 0.0;
  return 100.0 * static_cast<double>(a) / static_cast<double>(b);
}

struct RoundKey {
  std::string tag;
  int kind = 0;  // 1 = open_id, 0 = entry_ts+dir
  int64_t a = 0;
  int b = 0;
  bool operator<(const RoundKey& o) const {
    if (tag != o.tag) return tag < o.tag;
    if (kind != o.kind) return kind < o.kind;
    if (a != o.a) return a < o.a;
    return b < o.b;
  }
};

RoundKey round_key(const Trade& t) {
  if (t.open_id > 0) return RoundKey{t.tag, 1, t.open_id, 0};
  return RoundKey{t.tag, 0, t.entry_ts, dir_to_int(t.dir)};
}

std::vector<double> rs_with(const std::vector<Trade>& trades) {
  std::map<RoundKey, double> total;
  for (const auto& t : trades) total[round_key(t)] += t.lots;
  std::map<RoundKey, double> agg;
  for (const auto& t : trades) {
    RoundKey k = round_key(t);
    double w = 1.0;
    if (total[k] > 0.0) w = t.lots / total[k];
    agg[k] += t.r * w;
  }
  std::vector<double> out;
  out.reserve(agg.size());
  for (const auto& [k, v] : agg) out.push_back(v);
  std::sort(out.begin(), out.end());
  return out;
}

int day_of_bar(const Bar& b) {
  if (b.trading_day != 0) return b.trading_day;
  return trading_day(b.start);
}

}  // namespace

Stats calc_stats(const std::vector<double>& rs) {
  const int n = static_cast<int>(rs.size());
  if (n == 0) return Stats{};
  double sum = 0.0;
  for (double r : rs) sum += r;
  const double mean = sum / static_cast<double>(n);
  double sq = 0.0;
  for (double r : rs) sq += (r - mean) * (r - mean);
  const double stddev = std::sqrt(sq / static_cast<double>(n));
  double t = 0.0;
  if (stddev > 0.0 && n > 1) {
    t = mean / (stddev / std::sqrt(static_cast<double>(n)));
  }
  std::vector<double> s = rs;
  std::sort(s.begin(), s.end());
  double med = s[static_cast<size_t>(n / 2)];
  if (n % 2 == 0) {
    med = (s[static_cast<size_t>(n / 2 - 1)] + s[static_cast<size_t>(n / 2)]) / 2.0;
  }
  int win = 0;
  for (double r : rs) {
    if (r > 0.0) ++win;
  }
  Stats out;
  out.n = n;
  out.mean_r = mean;
  out.median_r = med;
  out.win_rate = pct(win, n);
  out.t_stat = t;
  out.sum_r = sum;
  return out;
}

double max_drawdown(double init_equity, const std::vector<double>& equity) {
  double peak = init_equity;
  double mdd = 0.0;
  for (double v : equity) {
    if (v > peak) peak = v;
    if (peak > 0.0) {
      const double dd = (peak - v) / peak * 100.0;
      if (dd > mdd) mdd = dd;
    }
  }
  return mdd;
}

std::vector<double> rs(const std::vector<Trade>& trades) { return rs_with(trades); }

double net_per_risk(const std::vector<Trade>& trades) {
  double gross = 0.0, fees = 0.0, risk_amt = 0.0;
  for (const auto& t : trades) {
    gross += (t.exit_px - t.entry_px) * static_cast<double>(dir_to_int(t.dir)) * t.lots;
    fees += t.fees;
    risk_amt += t.risk * t.lots;
  }
  if (risk_amt <= 1e-12) return 0.0;
  return (gross - fees) / risk_amt;
}

std::pair<Stats, Stats> split_half(const std::vector<Trade>& trades) {
  if (trades.empty()) return {Stats{}, Stats{}};
  struct Round {
    int64_t ts = 0;
    std::vector<Trade> legs;
  };
  std::vector<Round> rounds;
  std::map<std::string, size_t> idx;
  for (const auto& t : trades) {
    std::string k;
    if (t.open_id > 0) {
      k = t.tag + "|" + std::to_string(t.open_id);
    } else {
      k = t.tag + "|" + std::to_string(t.entry_ts) + "|" + std::to_string(dir_to_int(t.dir));
    }
    auto it = idx.find(k);
    size_t ri;
    if (it == idx.end()) {
      ri = rounds.size();
      idx.emplace(k, ri);
      Round r;
      r.ts = t.entry_ts;
      rounds.push_back(std::move(r));
    } else {
      ri = it->second;
    }
    if (t.entry_ts < rounds[ri].ts) rounds[ri].ts = t.entry_ts;
    rounds[ri].legs.push_back(t);
  }
  std::stable_sort(rounds.begin(), rounds.end(),
                   [](const Round& a, const Round& b) { return a.ts < b.ts; });
  const size_t mid = rounds.size() / 2;
  std::vector<Trade> a, b;
  for (size_t i = 0; i < rounds.size(); ++i) {
    auto& dst = i < mid ? a : b;
    dst.insert(dst.end(), rounds[i].legs.begin(), rounds[i].legs.end());
  }
  return {calc_stats(rs(a)), calc_stats(rs(b))};
}

std::vector<double> daily_returns(const std::vector<Bar>& bars, const std::vector<double>& equity,
                                  double init_equity, const DailyReturnsEnd& end) {
  if (bars.empty() || bars.size() != equity.size() || init_equity <= 0.0) return {};
  std::vector<double> out;
  double prev = init_equity;
  int cur_day = day_of_bar(bars[0]);
  for (size_t i = 1; i < bars.size(); ++i) {
    const int d = day_of_bar(bars[i]);
    if (d == cur_day) continue;
    const double day_end = equity[i - 1];
    if (prev > 0.0 && day_end > 0.0) {
      out.push_back(day_end / prev - 1.0);
      prev = day_end;
    }
    cur_day = d;
  }
  const double final_eq = equity.back();
  if (end.day > 0 && end.day != cur_day) {
    std::vector<double> chain;
    if (end.crosses.empty() || end.crosses.front().day != cur_day) {
      chain.push_back(end.last_bar_equity);
    }
    for (const auto& x : end.crosses) chain.push_back(x.equity);
    for (double eq : chain) {
      if (prev > 0.0 && eq > 0.0) {
        out.push_back(eq / prev - 1.0);
        prev = eq;
      }
    }
    if (prev > 0.0 && final_eq > 0.0) out.push_back(final_eq / prev - 1.0);
    return out;
  }
  if (prev > 0.0 && final_eq > 0.0) out.push_back(final_eq / prev - 1.0);
  return out;
}

RiskStats calc_risk(const std::vector<double>& daily, double max_dd) {
  const int n = static_cast<int>(daily.size());
  if (n == 0) return RiskStats{};
  double sum = 0.0;
  int win = 0;
  int active = 0;
  for (double r : daily) {
    sum += r;
    if (std::fabs(r) > 1e-12) {
      ++active;
      if (r > 0.0) ++win;
    }
  }
  const double mean = sum / static_cast<double>(n);
  double sq = 0.0, down_sq = 0.0;
  int down_n = 0;
  for (double r : daily) {
    sq += (r - mean) * (r - mean);
    if (r < 0.0) {
      down_sq += r * r;
      ++down_n;
    }
  }
  const double stddev = std::sqrt(sq / static_cast<double>(n));
  double down_std = 0.0;
  if (down_n > 0) down_std = std::sqrt(down_sq / static_cast<double>(down_n));

  RiskStats rs_out;
  rs_out.days = n;
  rs_out.active_days = active;
  rs_out.annual_return = mean * 252.0 * 100.0;
  rs_out.annual_vol = stddev * std::sqrt(252.0) * 100.0;
  rs_out.max_dd = max_dd;
  rs_out.win_days = pct(win, active);
  if (stddev > 0.0) rs_out.sharpe = mean / stddev * std::sqrt(252.0);
  if (down_std > 0.0) rs_out.sortino = mean / down_std * std::sqrt(252.0);
  if (max_dd > 0.0) rs_out.calmar = rs_out.annual_return / max_dd;
  return rs_out;
}

}  // namespace moon
