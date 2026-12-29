#include "moon/strategy.hpp"

#include <algorithm>
#include <cmath>
#include <limits>
#include <mutex>
#include <set>
#include <unordered_map>

#include "strategy_ag.hpp"

namespace moon {
namespace {

std::mutex registry_mu;
std::unordered_map<std::string, StrategyFactory> registry;

double param_or(const Params& params, const std::string& key, double fallback) {
  auto it = params.find(key);
  return it == params.end() ? fallback : it->second;
}

class BuyHold final : public Strategy {
 public:
  std::string name() const override { return "buy_hold"; }

  std::vector<ParamDef> param_spec() const override {
    return {
        {"stopPct", "初始止损百分比（%）", 8.0, {}},
        {"tpFrac", "止盈平仓比例（0/<=0 视为 1）", 1.0, {}},
    };
  }

  Status init(const Params& params) override {
    stop_pct_ = param_or(params, "stopPct", 8.0);
    if (!(stop_pct_ > 0.0 && stop_pct_ < 100.0)) {
      return Status::error("buy_hold: stopPct must be in (0, 100)");
    }
    entered_.clear();
    return Status::ok();
  }

  void on_tick(Context&) override {}

  void on_bar(Context& ctx) override {
    const std::string sym = ctx.symbol();
    if (entered_.count(sym) != 0) return;
    if (!ctx.position().is_zero() || !ctx.working_orders().empty()) return;
    auto bars = ctx.history(1);
    if (bars.empty()) return;
    const double px = bars.back().close;
    if (!(px > 0.0)) return;
    const double stop = px * (1.0 - stop_pct_ / 100.0);
    auto id = ctx.enter(dir_to_int(Dir::Long), stop, 0.0);
    if (id) entered_.insert(sym);
  }

 private:
  double stop_pct_ = 8.0;
  std::set<std::string> entered_;
};

class MaCross final : public Strategy {
 public:
  std::string name() const override { return "ma_cross"; }

  std::vector<ParamDef> param_spec() const override {
    return {
        {"fast", "快均线周期（bar 数）", 5.0, {}},
        {"slow", "慢均线周期（bar 数）", 20.0, {}},
        {"stopLookback", "前低/前高止损回看 bar 数", 10.0, {}},
        {"tpFrac", "止盈平仓比例（0/<=0 视为 1）", 1.0, {}},
    };
  }

  Status init(const Params& params) override {
    fast_ = static_cast<int>(std::llround(param_or(params, "fast", 5.0)));
    slow_ = static_cast<int>(std::llround(param_or(params, "slow", 20.0)));
    lookback_ =
        static_cast<int>(std::llround(param_or(params, "stopLookback", 10.0)));
    if (fast_ < 1 || slow_ < 2 || fast_ >= slow_) {
      return Status::error("ma_cross: need 1 <= fast < slow");
    }
    if (lookback_ < 1) lookback_ = 1;
    return Status::ok();
  }

  void on_tick(Context&) override {}

  void on_bar(Context& ctx) override {
    const int need = slow_ + 1;
    auto bars = ctx.history(need);
    if (static_cast<int>(bars.size()) < need) return;

    auto mean = [&](int end_exclusive, int n) {
      double sum = 0.0;
      for (int i = end_exclusive - n; i < end_exclusive; ++i) {
        sum += bars[static_cast<size_t>(i)].close;
      }
      return sum / static_cast<double>(n);
    };
    const int n = static_cast<int>(bars.size());
    const double fast_now = mean(n, fast_);
    const double slow_now = mean(n, slow_);
    const double fast_prev = mean(n - 1, fast_);
    const double slow_prev = mean(n - 1, slow_);

    int signal = 0;
    if (fast_now > slow_now && fast_prev <= slow_prev) signal = 1;
    if (fast_now < slow_now && fast_prev >= slow_prev) signal = -1;

    const Bar& last = bars.back();
    const Position pos = ctx.position();
    const bool has_work = !ctx.working_orders().empty();

    if (!pos.is_zero() && signal != 0 && dir_to_int(pos.dir) != signal && !has_work) {
      (void)ctx.exit_all();
      return;
    }
    if (!pos.is_zero() || has_work) return;

    // Trend-following continuation when flat: enter in the prevailing trend.
    int want = signal;
    if (want == 0) {
      if (fast_now > slow_now) want = 1;
      else if (fast_now < slow_now) want = -1;
    }
    if (want == 0) return;

    const int lb = std::min(lookback_, n);
    if (want > 0) {
      double low = std::numeric_limits<double>::max();
      for (int i = n - lb; i < n; ++i) {
        low = std::min(low, bars[static_cast<size_t>(i)].low);
      }
      double stop = std::min(low, last.close * 0.999);
      if (stop > 0.0) (void)ctx.enter(1, stop, 0.0);
    } else {
      double high = 0.0;
      for (int i = n - lb; i < n; ++i) {
        high = std::max(high, bars[static_cast<size_t>(i)].high);
      }
      double stop = std::max(high, last.close * 1.001);
      (void)ctx.enter(-1, stop, 0.0);
    }
  }

 private:
  int fast_ = 5;
  int slow_ = 20;
  int lookback_ = 10;
};

class TickBreakout final : public Strategy {
 public:
  std::string name() const override { return "tick_breakout"; }

  std::vector<ParamDef> param_spec() const override {
    return {
        {"thresholdPct", "相邻 tick 触发涨跌幅（%）", 0.05, {}},
        {"stopPct", "止损百分比（%）", 0.2, {}},
        {"tpFrac", "止盈平仓比例（0/<=0 视为 1）", 1.0, {}},
    };
  }

  Status init(const Params& params) override {
    threshold_pct_ = param_or(params, "thresholdPct", 0.05);
    stop_pct_ = param_or(params, "stopPct", 0.2);
    if (!(threshold_pct_ > 0.0)) {
      return Status::error("tick_breakout: thresholdPct must be > 0");
    }
    if (!(stop_pct_ > 0.0 && stop_pct_ < 100.0)) {
      return Status::error("tick_breakout: stopPct must be in (0, 100)");
    }
    last_px_.clear();
    return Status::ok();
  }

  void on_bar(Context&) override {}

  void on_tick(Context& ctx) override {
    const Tick* tick = ctx.tick();
    if (tick == nullptr || !(tick->last > 0.0)) return;
    const std::string sym = ctx.symbol();
    auto it = last_px_.find(sym);
    if (it == last_px_.end() || !(it->second > 0.0)) {
      last_px_[sym] = tick->last;
      return;
    }
    const double prev = it->second;
    const double move_pct = (tick->last - prev) / prev * 100.0;
    it->second = tick->last;
    if (std::fabs(move_pct) < threshold_pct_) return;

    const int signal = move_pct > 0.0 ? 1 : -1;
    const Position pos = ctx.position();
    if (!pos.is_zero() && dir_to_int(pos.dir) != signal && ctx.working_orders().empty()) {
      (void)ctx.exit_all();
      return;
    }
    if (!pos.is_zero() || !ctx.working_orders().empty()) return;
    const double stop = signal > 0 ? tick->last * (1.0 - stop_pct_ / 100.0)
                                   : tick->last * (1.0 + stop_pct_ / 100.0);
    (void)ctx.enter(signal, stop, 0.0);
  }

 private:
  double threshold_pct_ = 0.05;
  double stop_pct_ = 0.2;
  std::map<std::string, double> last_px_;
};

void register_builtin_strategies() {
  auto add = [](const char* n, StrategyFactory f) {
    registry.emplace(n, std::move(f));
  };
  add("ma_cross", [] { return std::make_unique<MaCross>(); });
  add("buy_hold", [] { return std::make_unique<BuyHold>(); });
  add("tick_breakout", [] { return std::make_unique<TickBreakout>(); });
  register_ag_strategies();
}

const bool kBuiltinsRegistered = [] {
  register_builtin_strategies();
  return true;
}();

}  // namespace

Params fill_defaults(const Strategy& strategy, Params params) {
  Params out;
  for (const auto& def : strategy.param_spec()) out[def.name] = def.default_value;
  for (auto& [k, v] : params) out[k] = v;
  return out;
}

void register_strategy(const std::string& name, StrategyFactory factory) {
  std::lock_guard lock(registry_mu);
  registry[name] = std::move(factory);
}

Expected<std::unique_ptr<Strategy>> new_strategy(const std::string& name) {
  StrategyFactory factory;
  {
    std::lock_guard lock(registry_mu);
    auto it = registry.find(name);
    if (it == registry.end()) {
      std::string have;
      for (const auto& [k, v] : registry) {
        if (!have.empty()) have += ", ";
        have += k;
      }
      return Expected<std::unique_ptr<Strategy>>::failure("moon: unknown strategy \"" +
                                                          name + "\" (have: " + have + ")");
    }
    factory = it->second;
  }
  return Expected<std::unique_ptr<Strategy>>(factory());
}

std::vector<std::string> strategy_names() {
  std::lock_guard lock(registry_mu);
  std::vector<std::string> out;
  out.reserve(registry.size());
  for (const auto& [k, v] : registry) out.push_back(k);
  std::sort(out.begin(), out.end());
  return out;
}

}  // namespace moon
