#pragma once

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <functional>
#include <sstream>
#include <stdexcept>
#include <string>
#include <vector>

#include "moon/aggregate.hpp"
#include "moon/backtest.hpp"
#include "moon/calendar.hpp"
#include "moon/context.hpp"
#include "moon/portfolio.hpp"
#include "moon/spec.hpp"
#include "moon/stats.hpp"
#include "moon/strategy.hpp"
#include "moon/types.hpp"

namespace moon_test {

struct TestFailure : std::runtime_error {
  using std::runtime_error::runtime_error;
};

using TestFn = void (*)();

void register_test(const char* name, TestFn fn);

struct TestRegistrar {
  TestRegistrar(const char* name, TestFn fn) { register_test(name, fn); }
};

[[noreturn]] inline void fail(const char* file, int line, const std::string& message) {
  std::ostringstream ss;
  ss << file << ':' << line << ": " << message;
  throw TestFailure(ss.str());
}

inline std::string describe(double v) {
  std::ostringstream ss;
  ss.precision(12);
  ss << v;
  return ss.str();
}

inline bool near(double a, double b, double eps = 1e-9) {
  return std::fabs(a - b) <= eps;
}

}  // namespace moon_test

#define MOON_TEST(name)                                                        \
  static void moon_test_fn_##name();                                           \
  static ::moon_test::TestRegistrar moon_test_reg_##name(#name,                \
                                                         moon_test_fn_##name); \
  static void moon_test_fn_##name()

#define REQUIRE(cond)                                                          \
  do {                                                                         \
    if (!(cond)) {                                                             \
      ::moon_test::fail(__FILE__, __LINE__, "REQUIRE failed: " #cond);         \
    }                                                                          \
  } while (0)

#define REQUIRE_MSG(cond, message)                                             \
  do {                                                                         \
    if (!(cond)) {                                                             \
      ::moon_test::fail(__FILE__, __LINE__, std::string("REQUIRE failed: " #cond " — ") + (message)); \
    }                                                                          \
  } while (0)

#define REQUIRE_NEAR(a, b, eps)                                                \
  do {                                                                         \
    const double moon_a_ = static_cast<double>(a);                             \
    const double moon_b_ = static_cast<double>(b);                             \
    const double moon_eps_ = static_cast<double>(eps);                         \
    if (!::moon_test::near(moon_a_, moon_b_, moon_eps_)) {                     \
      ::moon_test::fail(__FILE__, __LINE__,                                    \
                        std::string(#a " ≈ " #b " (got ") +                    \
                            ::moon_test::describe(moon_a_) + ", want " +       \
                            ::moon_test::describe(moon_b_) + ")");             \
    }                                                                          \
  } while (0)

#define REQUIRE_EQ(a, b)                                                       \
  do {                                                                         \
    const auto moon_a_ = (a);                                                  \
    const auto moon_b_ = (b);                                                  \
    if (!(moon_a_ == moon_b_)) {                                               \
      ::moon_test::fail(__FILE__, __LINE__,                                    \
                        std::string("REQUIRE_EQ failed: " #a " == " #b));     \
    }                                                                          \
  } while (0)

namespace moon_test {

using namespace moon;

inline int64_t ts(const char* text) {
  auto parsed = parse_cst_datetime(text);
  if (!parsed) {
    throw TestFailure(std::string("bad test timestamp: ") + text);
  }
  return *parsed;
}

inline std::array<Level, kBookLevels> lv(double px, double vol) {
  std::array<Level, kBookLevels> out{};
  out[0] = Level{px, vol};
  return out;
}

inline std::vector<Bar> mk_bars(const std::vector<std::array<double, 5>>& rows) {
  const int64_t base = ts("2026-12-09 10:00");
  std::vector<Bar> out;
  out.reserve(rows.size());
  for (size_t i = 0; i < rows.size(); ++i) {
    const auto& r = rows[i];
    Bar b;
    b.start = base + static_cast<int64_t>(i) * 60;
    b.open = r[0];
    b.high = r[1];
    b.low = r[2];
    b.close = r[3];
    b.volume = r[4];
    out.push_back(b);
  }
  return out;
}

inline std::vector<Bar> tick_bars() {
  return {
      Bar{ts("2026-12-09 10:00"), 0, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:01"), 0, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:02"), 0, 100, 100, 100, 100, 0},
  };
}

inline Tick mk_tick(double ts_sec, double last,
                    std::array<Level, kBookLevels> bids = {},
                    std::array<Level, kBookLevels> asks = {},
                    std::string trading_day = {}) {
  Tick t;
  t.ts = ts_sec;
  t.last = last;
  t.bids = bids;
  t.asks = asks;
  t.trading_day = std::move(trading_day);
  return t;
}

class MockFeed : public TickFeed {
 public:
  std::vector<Tick> all;

  MockFeed() = default;
  explicit MockFeed(std::vector<Tick> ticks) : all(std::move(ticks)) {}

  Expected<std::vector<Tick>> ticks(int64_t from, int64_t to) override {
    ++calls;
    std::vector<Tick> out;
    for (const auto& t : all) {
      const int64_t tsi = static_cast<int64_t>(t.ts);
      if (tsi >= from && tsi < to) out.push_back(t);
    }
    std::stable_sort(out.begin(), out.end(), [](const Tick& a, const Tick& b) {
      return a.ts < b.ts;
    });
    return out;
  }

  int calls = 0;
};

class FailFeed : public TickFeed {
 public:
  int calls = 0;
  Expected<std::vector<Tick>> ticks(int64_t, int64_t) override {
    ++calls;
    return Expected<std::vector<Tick>>::failure("feed down");
  }
};

inline MockFeed* auto_feed(const std::vector<Bar>& bars) {
  auto* feed = new MockFeed();
  for (const auto& b : bars) {
    const double pxs[4] = {b.open, b.low, b.high, b.close};
    for (int i = 0; i < 4; ++i) {
      Tick t;
      t.ts = static_cast<double>(b.start) + static_cast<double>(i) * 15.0;
      t.last = pxs[i];
      t.bids = lv(pxs[i], 1e6);
      t.asks = lv(pxs[i], 1e6);
      if (b.trading_day != 0) t.trading_day = std::to_string(b.trading_day);
      feed->all.push_back(t);
    }
  }
  return feed;
}

class TestStrategy : public Strategy {
 public:
  std::function<void(int, Context&)> fn;
  std::function<void(Context&)> on_tick_fn;
  std::string strategy_name = "test";
  int n = 0;

  std::string name() const override { return strategy_name; }
  Status init(const Params&) override { return Status::ok(); }
  void on_tick(Context& ctx) override {
    if (on_tick_fn) on_tick_fn(ctx);
  }
  void on_bar(Context& ctx) override {
    if (fn) fn(n, ctx);
    ++n;
  }
};

inline Result run_or_fail(Strategy& strategy, Config cfg) {
  auto result = run(strategy, std::move(cfg));
  if (!result) throw TestFailure("run failed: " + result.error());
  return std::move(result).value();
}

inline Result run_portfolio_or_fail(Strategy& strategy, PortfolioConfig cfg) {
  auto result = run_portfolio(strategy, std::move(cfg));
  if (!result) throw TestFailure("run_portfolio failed: " + result.error());
  return std::move(result).value();
}

inline Config base_cfg(const std::vector<Bar>& bars, MockFeed** feed_out = nullptr) {
  auto spec = lookup_spec("eb");
  if (!spec) throw TestFailure("eb spec not registered");
  Config cfg;
  cfg.spec = *spec;
  cfg.bars = bars;
  cfg.init_equity = 100000;
  cfg.risk_money = 1000;
  cfg.margin_cap_pct = 90;
  cfg.fee_mult = 1;
  cfg.target_frac = 1;
  cfg.feed = auto_feed(bars);
  if (feed_out) *feed_out = static_cast<MockFeed*>(cfg.feed);
  cfg.bar_seconds = 60;
  return cfg;
}

}  // namespace moon_test
