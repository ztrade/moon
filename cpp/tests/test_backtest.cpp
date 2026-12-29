#include "test_util.hpp"

#include <cmath>
#include <string>
#include <vector>

#include "moon/calendar.hpp"
#include "moon/stats.hpp"

using namespace moon;
using namespace moon_test;

namespace {

bool close_to(double a, double b, double eps = 1e-6) { return std::fabs(a - b) <= eps; }

}  // namespace

MOON_TEST(TestEnterAtNextOpen) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {102, 103, 101, 102, 1},
      {103, 104, 102, 103, 1},
      {103, 104, 102, 103, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) {
      auto r = c.enter(1, 95, 0);
      REQUIRE(r.has_value());
    }
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(res.trades.size(), size_t{1});
  REQUIRE_NEAR(res.trades[0].entry_px, 102.0, 1e-9);
  REQUIRE_EQ(res.trades[0].entry_ts, bars[1].start);
}

MOON_TEST(TestStopLongGapThrough) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {102, 103, 101, 102, 1},
      {96, 97, 95, 96, 1},
      {96, 97, 95, 96, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 98, 0);
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(res.trades.size(), size_t{1});
  const auto& tr = res.trades[0];
  REQUIRE(tr.reason == ExitReason::Stop);
  REQUIRE_NEAR(tr.exit_px, 96.0, 1e-9);
  REQUIRE(tr.r < 0.0);
}

MOON_TEST(TestStopShortGapThrough) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {98, 99, 97, 98, 1},
      {104, 105, 103, 104, 1},
      {104, 105, 103, 104, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(-1, 102, 0);
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(res.trades.size(), size_t{1});
  REQUIRE(res.trades[0].reason == ExitReason::Stop);
  REQUIRE_NEAR(res.trades[0].exit_px, 104.0, 1e-9);
}

MOON_TEST(TestStopWinsOverTargetSameBar) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 110, 90, 100, 1},
      {100, 101, 99, 100, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 108);
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(res.trades.size(), size_t{1});
  REQUIRE(res.trades[0].reason == ExitReason::Stop);
}

MOON_TEST(TestTargetFullClose) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 110, 99, 105, 1},
      {105, 106, 104, 105, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 108);
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(res.trades.size(), size_t{1});
  REQUIRE(res.trades[0].reason == ExitReason::Target);
  REQUIRE_NEAR(res.trades[0].r, 1.6, 1e-6);
}

MOON_TEST(TestTargetFraction) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 110, 99, 105, 1},
      {105, 106, 95, 95, 1},
      {91, 92, 90, 91, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 108);
  };
  Config cfg = base_cfg(bars);
  cfg.target_frac = 0.5;
  auto res = run_or_fail(s, cfg);
  REQUIRE_EQ(res.trades.size(), size_t{2});
  auto rr = rs(res.trades);
  REQUIRE_EQ(rr.size(), size_t{1});
  REQUIRE_NEAR(rr[0], 0.3, 1e-6);
}

MOON_TEST(TestMarginCapLimitsLots) {
  const auto bars = mk_bars({
      {100000, 100001, 99999, 100000, 1},
      {100000, 100001, 99999, 100000, 1},
      {100000, 100001, 99999, 100000, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 90000, 0);
  };
  Config cfg = base_cfg(bars);
  cfg.risk_money = 1e9;
  cfg.margin_cap_pct = 40;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE_NEAR(res.trades[0].lots, 2.0, 1e-9);
}

MOON_TEST(TestFeePerLotAndToday) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 90, 0);
    if (i == 1) (void)c.exit_all();
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE(!res.trades.empty());
  const double lots = res.trades[0].lots;
  REQUIRE_NEAR(res.fees, lots * 2.0, 1e-9);
}

MOON_TEST(TestFeeSemanticsByMoneyAndToday) {
  auto bu = lookup_spec("bu");
  REQUIRE(bu.has_value());
  auto ap = lookup_spec("ap");
  REQUIRE(ap.has_value());

  const auto bars = mk_bars({
      {35000, 35000, 35000, 35000, 1},
      {35000, 35000, 35000, 35000, 1},
      {35000, 35000, 35000, 35000, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 30000, 0);
    if (i == 1) (void)c.exit_all();
  };
  Config cfg = base_cfg(bars);
  cfg.spec = *bu;
  cfg.risk_money = 1e9;
  cfg.max_lots = 2;
  cfg.margin_cap_pct = 1000;
  auto res = run_or_fail(s, cfg);
  REQUIRE_EQ(res.trades.size(), size_t{1});
  const double lots = res.trades[0].lots;
  const double px = res.trades[0].entry_px;
  const double open_fee = px * lots * bu->fee_open / 10000.0;
  const double close_fee = px * lots * bu->fee_today / 10000.0;
  REQUIRE_NEAR(res.fees, open_fee + close_fee, 1e-6);
  REQUIRE_NEAR(res.trades[0].fees, open_fee + close_fee, 1e-6);

  // AP: per-lot, close-today differs from close-yesterday.
  Config cfg2 = base_cfg(bars);
  cfg2.spec = *ap;
  cfg2.risk_money = 1e9;
  cfg2.max_lots = 2;
  cfg2.margin_cap_pct = 1000;
  TestStrategy s2;
  s2.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 30000, 0);
    if (i == 1) (void)c.exit_all();
  };
  auto res2 = run_or_fail(s2, cfg2);
  REQUIRE_EQ(res2.trades.size(), size_t{1});
  const double lots2 = res2.trades[0].lots;
  REQUIRE_NEAR(res2.trades[0].fees, lots2 * (ap->fee_open + ap->fee_today), 1e-6);
}

MOON_TEST(TestAsofTruncationInvariance) {
  const size_t n = 400;
  std::vector<Bar> full(n);
  const int64_t base = ts("2026-12-09 10:00");
  double p = 100.0;
  for (size_t i = 0; i < n; ++i) {
    const double o = p;
    const double c = p + std::sin(static_cast<double>(i) / 7.0) * 2.0;
    full[i] = Bar{base + static_cast<int64_t>(i) * 1800, 0, o, std::max(o, c) + 0.5,
                  std::min(o, c) - 0.5, c, 0};
    p = c;
  }
  auto run_with = [](const std::vector<Bar>& bars) {
    TestStrategy s;
    s.fn = [](int, Context& c) {
      if (!c.position().is_zero()) return;
      auto h = c.history(5);
      if (h.size() < 5) return;
      const auto& last = h[h.size() - 1];
      const auto& prev = h[h.size() - 2];
      const double rng = last.high - last.low;
      if (rng <= 0) return;
      if (last.close >= prev.close) {
        (void)c.enter(1, last.close - 0.3 * rng, 0);
      } else {
        (void)c.enter(-1, last.close + 0.3 * rng, 0);
      }
    };
    Config cfg = base_cfg(bars);
    cfg.flat_before = 0;
    return run_or_fail(s, cfg);
  };
  const size_t half = n / 2;
  const int64_t cut = full[half - 1].start;
  auto a = run_with(std::vector<Bar>(full.begin(), full.begin() + half));
  auto b = run_with(full);

  auto keep = [cut](const std::vector<Trade>& trades) {
    std::vector<double> out;
    for (const auto& tr : trades) {
      if (tr.reason == ExitReason::End) continue;
      if (tr.entry_ts <= cut && tr.exit_ts <= cut) out.push_back(tr.r);
    }
    std::sort(out.begin(), out.end());
    return out;
  };
  auto ra = keep(a.trades);
  auto rb = keep(b.trades);
  REQUIRE(ra.size() >= 5);
  REQUIRE_EQ(ra.size(), rb.size());
  for (size_t i = 0; i < ra.size(); ++i) REQUIRE_NEAR(ra[i], rb[i], 1e-9);
}

MOON_TEST(TestFeedErrorStopsImmediately) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
  });
  FailFeed feed;
  int on_bar = 0;
  TestStrategy s;
  s.fn = [&](int, Context&) { ++on_bar; };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  auto out = run(s, cfg);
  REQUIRE(!out.has_value());
  REQUIRE_EQ(feed.calls, 1);
  REQUIRE_EQ(on_bar, 0);
}

MOON_TEST(TestBarGapInvalidPriceSkipped) {
  auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {0, 90, 80, 0, 1},
      {100, 100, 100, 100, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start, b3 = bars[3].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b3) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto res = run_or_fail(s, cfg);
  for (const auto& tr : res.trades) REQUIRE(tr.exit_px > 0);
  bool found = false;
  for (const auto& w : res.warnings) {
    if (w.find("OHLC 非法") != std::string::npos) found = true;
  }
  REQUIRE(found);
}

MOON_TEST(TestBarGapInvalidHighLowSkipped) {
  auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 0, 0, 100, 1},
      {100, 100, 100, 100, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start, b3 = bars[3].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b3) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  for (const auto& tr : res.trades) REQUIRE(tr.reason != ExitReason::Stop);
  bool found = false;
  for (const auto& w : res.warnings) {
    if (w.find("OHLC 非法") != std::string::npos) found = true;
  }
  REQUIRE(found);
}

MOON_TEST(TestSparseBarGapTicksAreConsumed) {
  std::vector<Bar> bars = {
      Bar{ts("2026-12-09 10:00"), 0, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:03"), 0, 100, 100, 100, 100, 0},
  };
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b0) + 15, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b0) + 61, 90, lv(90, 500), lv(90.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  int on_tick = 0;
  struct Moment { int64_t now, ts; };
  std::vector<Moment> moments;
  TestStrategy s;
  s.on_tick_fn = [&](Context& c) {
    ++on_tick;
    moments.push_back({c.now(), static_cast<int64_t>(c.tick()->ts)});
    if (c.position().is_zero()) (void)c.enter(1, 95, 500);
  };
  s.fn = [](int, Context&) {};
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  const auto& tr = res.trades[0];
  REQUIRE(tr.reason == ExitReason::Stop);
  REQUIRE_NEAR(tr.exit_px, 90.0, 1e-9);
  REQUIRE_EQ(tr.exit_ts, b0 + 61);
  REQUIRE_EQ(on_tick, 4);
  for (const auto& m : moments) REQUIRE(m.now <= m.ts);
  bool found = false;
  for (const auto& m : moments) {
    if (m.ts == b0 + 61) {
      found = true;
      REQUIRE_EQ(m.now, b0 + 60);
    }
  }
  REQUIRE(found);
}

MOON_TEST(TestHeadGapTicksConsumed) {
  std::vector<Bar> bars = {
      Bar{ts("2026-12-09 10:03"), 0, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:04"), 0, 100, 100, 100, 100, 0},
  };
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) - 30, 99, lv(98.9, 500), lv(99.1, 500)),
                 mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  struct Moment { int64_t now, ts; };
  std::vector<Moment> moments;
  TestStrategy s;
  s.on_tick_fn = [&](Context& c) {
    moments.push_back({c.now(), static_cast<int64_t>(c.tick()->ts)});
  };
  s.fn = [](int, Context&) {};
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.from = b0 - 180;
  (void)run_or_fail(s, cfg);
  REQUIRE_EQ(moments.size(), size_t{3});
  REQUIRE_EQ(moments[0].ts, b0 - 30);
  REQUIRE_EQ(moments[0].now, b0 - 60);
  for (const auto& m : moments) REQUIRE(m.now <= m.ts);
}

MOON_TEST(TestTailGapTicksConsumed) {
  std::vector<Bar> bars = {
      Bar{ts("2026-12-09 10:00"), 0, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:01"), 0, 100, 100, 100, 100, 0},
  };
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b0) + 15, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 30, 97, lv(96.9, 500), lv(97.1, 500)),
                 mk_tick(double(b1) + 90, 95, lv(94.9, 500), lv(95.1, 500))});
  int on_tick = 0;
  TestStrategy s;
  s.on_tick_fn = [&](Context& c) {
    ++on_tick;
    if (c.position().is_zero()) (void)c.enter(1, 90, 500);
  };
  s.fn = [](int, Context&) {};
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.to = b0 + 360;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  const auto& tr = res.trades[0];
  REQUIRE(tr.reason == ExitReason::End);
  REQUIRE_NEAR(tr.exit_px, 94.9, 1e-9);
  REQUIRE_EQ(tr.exit_ts, cfg.to);
  REQUIRE_EQ(on_tick, 5);
}

MOON_TEST(TestTickQueriesClampedToInterval) {
  std::vector<Bar> bars = {
      Bar{ts("2026-12-09 10:00"), 0, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:01"), 0, 100, 100, 100, 100, 0},
  };
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) + 10, 90, lv(89.9, 500), lv(90.1, 500)),
                 mk_tick(double(b0) + 30, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 10, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 45, 95, lv(94.9, 500), lv(95.1, 500))});
  std::vector<int64_t> seen;
  TestStrategy s;
  s.on_tick_fn = [&](Context& c) { seen.push_back(static_cast<int64_t>(c.tick()->ts)); };
  s.fn = [](int, Context&) {};
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.from = b0 + 20;
  cfg.to = b1 + 30;
  (void)run_or_fail(s, cfg);
  REQUIRE_EQ(seen.size(), size_t{2});
  REQUIRE_EQ(seen[0], b0 + 30);
  REQUIRE_EQ(seen[1], b1 + 10);
}

MOON_TEST(TestExitEndUsesTailTradingDay) {
  std::vector<Bar> bars = {
      Bar{ts("2026-12-09 10:00"), 20261209, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:01"), 20261209, 100, 100, 100, 100, 0},
  };
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b0) + 15, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b1) + 36000, 100, lv(99.9, 500), lv(100.1, 500), "20261210")});
  TestStrategy s;
  s.on_tick_fn = [](Context& c) {
    if (c.position().is_zero()) (void)c.enter(1, 90, 500);
  };
  s.fn = [](int, Context&) {};
  Spec spec;
  spec.code = "zz";
  spec.exchange = "DCE";
  spec.mult = 10;
  spec.margin_rate = 14;
  spec.fee_open = 1;
  spec.fee_close = 1;
  spec.fee_today = 100;
  spec.night_end = 2300;
  Config cfg = base_cfg(bars);
  cfg.spec = spec;
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 1;
  cfg.to = b1 + 72000;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].reason == ExitReason::End);
  REQUIRE_NEAR(res.fees, 2.0, 1e-9);
}

MOON_TEST(TestExitEndUsesLastTickBook) {
  std::vector<Bar> bars = {
      Bar{ts("2026-12-09 10:00"), 0, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:01"), 0, 100, 100, 100, 100, 0},
  };
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  std::array<Level, kBookLevels> bids{};
  bids[0] = Level{96, 1};
  bids[1] = Level{95, 5};
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b0) + 15, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 90, 97, bids, lv(97.1, 500))});
  TestStrategy s;
  s.on_tick_fn = [](Context& c) {
    if (c.position().is_zero()) (void)c.enter(1, 90, 500);
  };
  s.fn = [](int, Context&) {};
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 3;
  cfg.to = b0 + 360;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].reason == ExitReason::End);
  const double want = (96.0 * 1 + 95.0 * 2) / 3.0;
  REQUIRE_NEAR(res.trades[0].exit_px, want, 1e-6);
}

MOON_TEST(TestTailCrossDaySplitInDailyReturns) {
  std::vector<Bar> bars = {
      Bar{ts("2026-12-09 10:00"), 20261209, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:01"), 20261209, 100, 100, 100, 100, 0},
  };
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b0) + 15, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b1) + 18000, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b1) + 39600, 90, lv(90, 500), lv(90.1, 500), "20261210")});
  TestStrategy s;
  s.on_tick_fn = [](Context& c) {
    if (c.position().is_zero()) (void)c.enter(1, 95, 500);
  };
  s.fn = [](int, Context&) {};
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 1;
  cfg.to = b1 + 72000;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].reason == ExitReason::Stop);
  REQUIRE_EQ(res.risk.days, 2);
}

MOON_TEST(TestTailMultiDayCrossInDailyReturns) {
  std::vector<Bar> bars = {
      Bar{ts("2026-12-09 10:00"), 20261209, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:01"), 20261209, 100, 100, 100, 100, 0},
  };
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b0) + 15, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b1) + 18000, 100, lv(99.9, 500), lv(100.1, 500), "20261209"),
                 mk_tick(double(b1) + 82800, 100, lv(99.9, 500), lv(100.1, 500), "20261210"),
                 mk_tick(double(b1) + 126000, 90, lv(90, 500), lv(90.1, 500), "20261211")});
  TestStrategy s;
  s.on_tick_fn = [](Context& c) {
    if (c.position().is_zero()) (void)c.enter(1, 95, 500);
  };
  s.fn = [](int, Context&) {};
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 1;
  cfg.to = b1 + 200000;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].reason == ExitReason::Stop);
  REQUIRE_EQ(res.risk.days, 3);
}

MOON_TEST(TestHistoryAsOfInOnTick) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 110, 90, 105, 1},
  });
  int seen_in_tick = 0, seen_in_bar = 0;
  MockFeed feed({mk_tick(double(bars[0].start) + 1, 100),
                 mk_tick(double(bars[1].start) + 1, 100),
                 mk_tick(double(bars[2].start) + 1, 100)});
  TestStrategy s;
  s.fn = [&](int i, Context& c) {
    if (i == 2) seen_in_bar = static_cast<int>(c.history(10).size());
  };
  s.on_tick_fn = [&](Context& c) {
    if (c.now() == bars[2].start) seen_in_tick = static_cast<int>(c.history(10).size());
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  (void)run_or_fail(s, cfg);
  REQUIRE_EQ(seen_in_tick, 2);
  REQUIRE_EQ(seen_in_bar, 3);
}

MOON_TEST(TestEquityAsOfInOnTick) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 120, 100, 118, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start, b2 = bars[2].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b2) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  double equity_in_tick = 0, equity_in_bar = 0;
  TestStrategy s;
  s.fn = [&](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 99, 500);
    if (i == 2) equity_in_bar = c.equity();
  };
  s.on_tick_fn = [&](Context& c) {
    if (c.now() == b2) equity_in_tick = c.equity();
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  (void)run_or_fail(s, cfg);
  REQUIRE(equity_in_tick <= 105000.0);
  REQUIRE(equity_in_bar > equity_in_tick);
}

MOON_TEST(TestExistingStopNotSkippedByNewEntry) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 100, 88, 90, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start, b2 = bars[2].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 50), lv(100.1, 50)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 50), lv(100.1, 50)),
                 mk_tick(double(b2) + 1, 90, lv(89.9, 50), lv(90.1, 50))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 500);
    if (i == 1) (void)c.enter(1, 85, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto res = run_or_fail(s, cfg);
  bool hit = false;
  for (const auto& tr : res.trades) {
    if (close_to(tr.stop_px, 95.0) && tr.reason == ExitReason::Stop) hit = true;
  }
  REQUIRE(hit);
}

MOON_TEST(TestMarginCapAccountsForExistingPosition) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
  });
  MockFeed feed({mk_tick(double(bars[0].start) + 1, 100, lv(99.9, 1e6), lv(100.1, 1e6)),
                 mk_tick(double(bars[1].start) + 1, 100, lv(99.9, 1e6), lv(100.1, 1e6)),
                 mk_tick(double(bars[2].start) + 1, 100, lv(99.9, 1e6), lv(100.1, 1e6))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 99.9, 500);
    if (i == 1) (void)c.enter(1, 99.9, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.margin_cap_pct = 20;
  cfg.max_lots = 1e6;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  const double total = res.trades[0].lots;
  REQUIRE(total <= 2000.0);
  REQUIRE(total >= 1000.0);
}

MOON_TEST(TestLotsSizedFromExecutablePrice) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
  });
  MockFeed feed({mk_tick(double(bars[0].start) + 1, 100, lv(99.9, 1e6), lv(110, 1e6)),
                 mk_tick(double(bars[1].start) + 1, 100, lv(99.9, 1e6), lv(110, 1e6))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 99, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.risk_money = 1100;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].risk >= 10.0);
  REQUIRE(res.trades[0].entry_px >= 109.0);
}

MOON_TEST(TestLimitWaitsWhenAskAboveLimit) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
  });
  MockFeed feed({mk_tick(double(bars[0].start) + 1, 100, lv(99.9, 50), lv(100.1, 50)),
                 mk_tick(double(bars[1].start) + 1, 98, lv(97.9, 50), lv(100, 50))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter_limit(1, 99, 90, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto res = run_or_fail(s, cfg);
  REQUIRE(res.trades.empty());
}

MOON_TEST(TestLimitStopValidatedAgainstLimitPrice) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
  });
  MockFeed feed({mk_tick(double(bars[0].start) + 1, 100)});
  Status err = Status::ok();
  TestStrategy s;
  s.fn = [&](int i, Context& c) {
    if (i == 0) {
      auto r = c.enter_limit(1, 90, 95, 500);
      if (!r) err = Status::error(r.error());
    }
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  (void)run_or_fail(s, cfg);
  REQUIRE(!err.is_ok());
}

MOON_TEST(TestTwoMarketBuysConsumeBookOnce) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  std::array<Level, kBookLevels> asks{};
  asks[0] = Level{100, 2};
  asks[1] = Level{101, 100};
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), asks),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), asks)});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) {
      (void)c.enter(1, 99, 500);
      (void)c.enter(1, 99, 500);
    }
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.risk_money = 2;
  cfg.margin_cap_pct = 1000;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  bool got101 = false;
  for (const auto& tr : res.trades) {
    if (tr.entry_px > 100.5) got101 = true;
  }
  REQUIRE(got101);
}

MOON_TEST(TestUsedMarginMarkedToMarket) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {150, 150, 150, 150, 1},
      {150, 150, 150, 150, 1},
  });
  MockFeed feed({mk_tick(double(bars[0].start) + 1, 100, lv(99.9, 1e6), lv(100.1, 1e6)),
                 mk_tick(double(bars[1].start) + 1, 100, lv(99.9, 1e6), lv(100.1, 1e6)),
                 mk_tick(double(bars[2].start) + 1, 150, lv(149.9, 1e6), lv(150.1, 1e6)),
                 mk_tick(double(bars[3].start) + 1, 150, lv(149.9, 1e6), lv(150.1, 1e6))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 99.9, 500);
    if (i == 2) (void)c.enter(1, 149.9, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.margin_cap_pct = 40;
  cfg.risk_money = 1e9;
  auto res = run_or_fail(s, cfg);
  REQUIRE(res.trades.size() >= 2);
  const double first = res.trades[0].lots;
  const double second = res.trades[1].lots;
  REQUIRE(second < first);
  REQUIRE(second <= 2000.0);
}

MOON_TEST(TestLimitEatsMultipleLevelsWithinLimit) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  std::array<Level, kBookLevels> asks{};
  asks[0] = Level{100, 1};
  asks[1] = Level{101, 10};
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), asks),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), asks)});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter_limit(1, 102, 90, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.risk_money = 1e6;
  cfg.max_lots = 5;
  cfg.margin_cap_pct = 1000;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE_NEAR(res.trades[0].lots, 5.0, 1e-9);
  REQUIRE_NEAR(res.trades[0].entry_px, 100.8, 1e-6);
}

MOON_TEST(TestLimitPartialFillKeepsRemainder) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start, b2 = bars[2].start,
                b3 = bars[3].start;
  std::array<Level, kBookLevels> one{};
  one[0] = Level{99, 1};
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), one),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), one),
                 mk_tick(double(b2) + 1, 100, lv(99.9, 500), lv(99, 100)),
                 mk_tick(double(b3) + 1, 100, lv(99.9, 500), lv(99, 100))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter_limit(1, 99.5, 90, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 3;
  cfg.margin_cap_pct = 1000;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  double total = 0;
  for (const auto& tr : res.trades) total += tr.lots;
  REQUIRE_NEAR(total, 3.0, 1e-9);
}

MOON_TEST(TestSetStopsZeroCancels) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 100, 90, 90, 1},
      {100, 100, 90, 90, 1},
  });
  MockFeed feed({mk_tick(double(bars[0].start) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(bars[1].start) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(bars[2].start) + 1, 90, lv(89.9, 500), lv(90.1, 500)),
                 mk_tick(double(bars[3].start) + 1, 90, lv(89.9, 500), lv(90.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 500);
    if (i == 1) c.set_stops(0, 0);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].reason != ExitReason::Stop);
  REQUIRE(res.trades[0].reason == ExitReason::End);
}

MOON_TEST(TestLimitLotsSizedFromLimitPrice) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 103, 99, 102, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  std::array<Level, kBookLevels> asks{};
  asks[0] = Level{100, 1};
  asks[1] = Level{101, 500};
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100, 500)),
                 mk_tick(double(b1) + 1, 101, lv(100.9, 500), asks)});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter_limit(1, 102, 99, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.risk_money = 1000;
  cfg.margin_cap_pct = 1000;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  const auto& tr = res.trades[0];
  REQUIRE(tr.lots <= 500.0);
  REQUIRE(tr.lots * tr.risk <= cfg.risk_money * 1.5);
}

MOON_TEST(TestBarGapFallsBackToHighLow) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 100, 85, 90, 1},
      {90, 90, 90, 90, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start, b3 = bars[3].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b3) + 1, 90, lv(89.9, 500), lv(90.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].reason == ExitReason::Stop);
  REQUIRE_NEAR(res.trades[0].exit_px, 95.0, 1e-9);
}

MOON_TEST(TestExitEndUsesLastBar) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {120, 120, 120, 120, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 90, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  const auto& tr = res.trades[0];
  REQUIRE(tr.reason == ExitReason::End);
  REQUIRE_NEAR(tr.exit_px, 120.0, 1e-9);
  REQUIRE_EQ(tr.exit_ts, bars[3].start + 60);
}

MOON_TEST(TestBarGapGapThroughStopUsesOpen) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {85, 86, 80, 82, 1},
      {82, 82, 82, 82, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start, b3 = bars[3].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b3) + 1, 82, lv(81.9, 500), lv(82.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].reason == ExitReason::Stop);
  REQUIRE_NEAR(res.trades[0].exit_px, 85.0, 1e-9);
}

MOON_TEST(TestBarGapTargetRespectsFrac) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {105, 130, 105, 128, 1},
      {128, 128, 128, 128, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start, b3 = bars[3].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b3) + 1, 128, lv(127.9, 500), lv(128.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 90, 120);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 4;
  cfg.risk_money = 1e6;
  cfg.margin_cap_pct = 1000;
  cfg.target_frac = 0.5;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  double target_lots = 0;
  for (const auto& tr : res.trades) {
    if (tr.reason == ExitReason::Target) target_lots += tr.lots;
  }
  REQUIRE_NEAR(target_lots, 2.0, 1e-9);
  REQUIRE(res.trades.size() >= 2);
}

MOON_TEST(TestBarGapFlatBefore) {
  const int64_t b0 = ts("2026-12-09 14:28");
  const int64_t b1 = ts("2026-12-09 14:29");
  const int64_t b2 = ts("2026-12-09 14:30");
  std::vector<Bar> bars = {
      Bar{b0, 0, 100, 100, 100, 100, 0},
      Bar{b1, 0, 100, 100, 100, 100, 0},
      Bar{b2, 0, 100, 100, 100, 100, 0},
  };
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 90, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.flat_before = 30;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].reason == ExitReason::Flat);
}

MOON_TEST(TestBarGapLongBarCoversFlatWindow) {
  const int64_t b0 = ts("2026-12-09 10:00");
  const int64_t b1 = ts("2026-12-09 11:00");
  const int64_t b2 = ts("2026-12-09 14:00");
  std::vector<Bar> bars = {
      Bar{b0, 0, 100, 100, 100, 100, 0},
      Bar{b1, 0, 100, 100, 100, 100, 0},
      Bar{b2, 0, 100, 100, 100, 100, 0},
  };
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 90, 500);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 3600;
  cfg.flat_before = 30;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  REQUIRE(res.trades[0].reason == ExitReason::Flat);
}

MOON_TEST(TestRoundGroupingUsesLotIdentity) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
      {100, 100, 100, 100, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) {
      (void)c.enter(1, 99, 500);
      (void)c.enter(1, 99, 500);
    }
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.risk_money = 1e6;
  cfg.max_lots = 2;
  cfg.margin_cap_pct = 1000;
  auto res = run_or_fail(s, cfg);
  REQUIRE_EQ(res.trades.size(), size_t{2});
  REQUIRE_EQ(res.trades[0].entry_ts, res.trades[1].entry_ts);
  REQUIRE(res.trades[0].open_id != res.trades[1].open_id);
  REQUIRE_EQ(rs(res.trades).size(), size_t{2});
}

MOON_TEST(TestRoundGroupingDeterministicAndTagged) {
  const auto bars = mk_bars({{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}});
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100.1, 500)),
                 mk_tick(double(b1) + 1, 100, lv(99.9, 500), lv(100.1, 500))});
  auto run_with_tag = [&](const std::string& tag) {
    TestStrategy s;
    s.fn = [](int i, Context& c) {
      if (i == 0) (void)c.enter(1, 99, 500);
    };
    Config cfg = base_cfg(bars);
    cfg.tag = tag;
    cfg.feed = &feed;
    cfg.bar_seconds = 60;
    return run_or_fail(s, cfg).trades;
  };
  auto a = run_with_tag("arm-a");
  auto b = run_with_tag("arm-a");
  REQUIRE_EQ(a.size(), size_t{1});
  REQUIRE_EQ(b.size(), size_t{1});
  REQUIRE_EQ(a[0].open_id, b[0].open_id);
  REQUIRE_EQ(a[0].tag, b[0].tag);
  REQUIRE_EQ(a[0].entry_ts, b[0].entry_ts);
  auto c = run_with_tag("arm-b");
  auto merged = a;
  merged.insert(merged.end(), c.begin(), c.end());
  REQUIRE_EQ(rs(merged).size(), size_t{2});
}

MOON_TEST(TestRoundGroupingLegacyTrades) {
  auto old = [](int64_t t, Dir d) {
    Trade tr;
    tr.entry_ts = t;
    tr.dir = d;
    tr.r = 1;
    tr.lots = 1;
    return tr;
  };
  REQUIRE_EQ(rs({old(1000, Dir::Long), old(2000, Dir::Long)}).size(), size_t{2});
  REQUIRE_EQ(rs({old(1000, Dir::Long), old(1000, Dir::Long)}).size(), size_t{1});
}

MOON_TEST(TestMaxLotsFractionStillInteger) {
  const auto bars = mk_bars({{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}});
  MockFeed feed({mk_tick(double(bars[0].start) + 1, 100, lv(99.9, 1e6), lv(100.1, 1e6)),
                 mk_tick(double(bars[1].start) + 1, 100, lv(99.9, 1e6), lv(100.1, 1e6))});
  std::vector<double> seen;
  TestStrategy s;
  s.fn = [&](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 99, 500);
    const double p = c.position().lots;
    if (p > 0) seen.push_back(p);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.risk_money = 1e9;
  cfg.margin_cap_pct = 1000;
  cfg.max_lots = 1.5;
  (void)run_or_fail(s, cfg);
  REQUIRE(!seen.empty());
  for (double p : seen) REQUIRE(p == std::trunc(p));
}

MOON_TEST(TestOnTickOrderFillsOnNextTick) {
  std::vector<Bar> bars = {
      Bar{ts("2026-12-09 10:00"), 0, 100, 100, 100, 100, 0},
      Bar{ts("2026-12-09 10:01"), 0, 100, 100, 100, 100, 0},
  };
  const int64_t b0 = ts("2026-12-09 10:00");
  MockFeed feed({mk_tick(double(b0), 100, lv(99.5, 50), lv(100.5, 50)),
                 mk_tick(double(b0 + 1), 101, lv(100.5, 50), lv(101.5, 50)),
                 mk_tick(double(b0 + 2), 102, lv(101.5, 50), lv(102.5, 50))});
  int ticks = 0;
  bool bad_tick = false;
  bool ordered = false;
  TestStrategy s;
  s.on_tick_fn = [&](Context& c) {
    ++ticks;
    const Tick* t = c.tick();
    if (!t) {
      bad_tick = true;
      return;
    }
    if (c.position().is_zero() && !ordered) {
      ordered = true;
      (void)c.enter(1, t->last - 10, 0);
    }
  };
  s.fn = [](int, Context&) {};
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 1;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!bad_tick);
  REQUIRE(ticks > 0);
  REQUIRE(!res.trades.empty());
  REQUIRE_NEAR(res.trades[0].entry_px, 101.5, 1e-9);
}

MOON_TEST(TestBarOnlyStrategyUnaffected) {
  const auto bars = tick_bars();
  const int64_t b1 = ts("2026-12-09 10:01");
  MockFeed feed({mk_tick(double(b1), 100.5, lv(100.0, 50), lv(101.0, 50)),
                 mk_tick(double(b1 + 30), 95.0, lv(94.5, 50), lv(95.0, 50))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 97, 0);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 1;
  auto res = run_or_fail(s, cfg);
  REQUIRE_EQ(res.trades.size(), size_t{1});
  REQUIRE(res.trades[0].reason == ExitReason::Stop);
  REQUIRE_NEAR(res.trades[0].entry_px, 101.0, 1e-9);
}

MOON_TEST(TestReversalTwoOrdersInOneTick) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 105, 99, 104, 1},
      {104, 105, 95, 96, 1},
      {96, 97, 94, 95, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 108);
    if (i == 1 && c.position().dir == Dir::Long) {
      (void)c.exit_all();
      (void)c.enter(-1, 110, 90);
    }
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(res.trades.size(), size_t{2});
  REQUIRE(res.trades[0].dir == Dir::Long);
  REQUIRE(res.trades[1].dir == Dir::Short);
  REQUIRE_NEAR(res.trades[0].exit_px, 100.0, 1e-9);
  REQUIRE_NEAR(res.trades[1].entry_px, 100.0, 1e-9);
}

MOON_TEST(TestLimitWaitsAcrossTicks) {
  const auto bars = mk_bars({
      {1000, 1005, 998, 1000, 1},
      {1000, 1005, 998, 1000, 1},
      {995, 996, 988, 990, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter_limit(1, 990, 900, 1200);
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(res.trades.size(), size_t{1});
  REQUIRE_NEAR(res.trades[0].entry_px, 988.0, 1e-9);
}

MOON_TEST(TestCancelLimitAndUnknownAndAll) {
  const auto bars = mk_bars({
      {1000, 1005, 998, 1000, 1},
      {1000, 1005, 998, 1000, 1},
      {995, 996, 988, 990, 1},
  });
  int64_t id = 0;
  Status cancel_unknown = Status::ok();
  TestStrategy s;
  s.fn = [&](int i, Context& c) {
    if (i == 0) {
      auto r = c.enter_limit(1, 990, 900, 1200);
      REQUIRE(r.has_value());
      id = *r;
      REQUIRE(id > 0);
    }
    if (i == 1) {
      REQUIRE(c.cancel(id).is_ok());
      cancel_unknown = c.cancel(999999);
      (void)c.enter_limit(1, 985, 900, 1200);
      REQUIRE_EQ(c.cancel_all(), 1);
    }
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(res.trades.size(), size_t{0});
  REQUIRE(!cancel_unknown.is_ok());
}

MOON_TEST(TestLimitOrderMechanics) {
  const auto bars = tick_bars();
  const int64_t b1 = ts("2026-12-09 10:01");

  // misses and fills better
  MockFeed miss({mk_tick(double(b1), 100.5, lv(100.0, 50), lv(101.0, 50)),
                 mk_tick(double(b1 + 30), 100.2, lv(100.0, 50), lv(100.5, 50))});
  TestStrategy s1;
  s1.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter_limit(1, 99, 95, 0);
  };
  Config c1 = base_cfg(bars);
  c1.feed = &miss;
  c1.bar_seconds = 60;
  c1.max_lots = 1;
  auto r1 = run_or_fail(s1, c1);
  REQUIRE(r1.trades.empty());

  MockFeed hit({mk_tick(double(b1), 98, lv(97.5, 50), lv(98.5, 50)),
                mk_tick(double(b1 + 30), 98, lv(97.5, 50), lv(98.5, 50))});
  TestStrategy s2;
  s2.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter_limit(1, 99, 95, 0);
  };
  Config c2 = base_cfg(bars);
  c2.feed = &hit;
  c2.bar_seconds = 60;
  c2.max_lots = 1;
  auto r2 = run_or_fail(s2, c2);
  REQUIRE(!r2.trades.empty());
  REQUIRE_NEAR(r2.trades[0].entry_px, 98.5, 1e-9);

  MockFeed market({mk_tick(double(b1), 100.5, lv(100.0, 50), lv(101.0, 50)),
                   mk_tick(double(b1 + 30), 100.5, lv(100.0, 50), lv(101.0, 50))});
  TestStrategy s3;
  s3.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 0);
  };
  Config c3 = base_cfg(bars);
  c3.feed = &market;
  c3.bar_seconds = 60;
  c3.max_lots = 1;
  auto r3 = run_or_fail(s3, c3);
  REQUIRE(!r3.trades.empty());
  REQUIRE_NEAR(r3.trades[0].entry_px, 101.0, 1e-9);
}

MOON_TEST(TestMultipleEntriesEachWithOwnStopAndLock) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {96, 97, 95, 96, 1},
      {96, 97, 95, 96, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 95, 500);
    if (i == 1) (void)c.enter(1, 90, 500);
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(res.trades.size(), size_t{2});
  REQUIRE(res.trades[0].reason == ExitReason::Stop);
  REQUIRE_NEAR(res.trades[0].stop_px, 95.0, 1e-9);
  REQUIRE_NEAR(res.trades[0].exit_px, 95.0, 1e-9);
  REQUIRE(res.trades[1].reason == ExitReason::End);
  REQUIRE_NEAR(res.trades[1].stop_px, 90.0, 1e-9);

  const auto bars2 = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
  });
  TestStrategy s2;
  s2.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 90, 500);
    if (i == 1) (void)c.enter(-1, 110, 10);
  };
  auto res2 = run_or_fail(s2, base_cfg(bars2));
  REQUIRE_EQ(res2.trades.size(), size_t{2});
  REQUIRE(res2.trades[0].dir == Dir::Long);
  REQUIRE(res2.trades[1].dir == Dir::Short);
}

MOON_TEST(TestLimitRejectRestoresBook) {
  const auto bars = mk_bars({
      {100, 100, 100, 100, 1},
      {98, 98, 98, 98, 1},
  });
  const int64_t b0 = bars[0].start, b1 = bars[1].start;
  std::array<Level, kBookLevels> asks{};
  asks[0] = Level{98, 1};
  asks[1] = Level{99, 100};
  MockFeed feed({mk_tick(double(b0) + 1, 100, lv(99.9, 500), lv(100, 500)),
                 mk_tick(double(b1) + 1, 98, lv(97.9, 500), asks)});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) {
      (void)c.enter_limit(1, 105, 90, 500);
      (void)c.enter_limit(1, 105, 99, 500);
      (void)c.enter_limit(1, 105, 90, 500);
    }
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 1;
  cfg.risk_money = 1e6;
  cfg.margin_cap_pct = 1000;
  auto res = run_or_fail(s, cfg);
  REQUIRE(res.trades.size() >= 2);
  REQUIRE_NEAR(res.trades[0].entry_px, 98.0, 1e-9);
  REQUIRE_NEAR(res.trades[1].entry_px, 99.0, 1e-9);
}

MOON_TEST(TestTargetOnWrongSideRejected) {
  const auto bars = mk_bars({{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}});
  MockFeed feed({mk_tick(double(bars[0].start) + 1, 100)});
  Status err_long = Status::ok(), err_short = Status::ok();
  TestStrategy s;
  s.fn = [&](int i, Context& c) {
    if (i != 0) return;
    auto a = c.enter(1, 90, 95);
    if (!a) err_long = Status::error(a.error());
    auto b = c.enter(-1, 110, 105);
    if (!b) err_short = Status::error(b.error());
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  (void)run_or_fail(s, cfg);
  REQUIRE(!err_long.is_ok());
  REQUIRE(!err_short.is_ok());
}

MOON_TEST(TestFridayNightSessionIsSameTradingDay) {
  const int64_t fri_night = ts("2026-12-11 21:06");
  const int64_t mon_day = ts("2026-12-14 09:00");
  std::vector<Bar> bars = {
      Bar{fri_night, 20261214, 100, 100, 100, 100, 0},
      Bar{fri_night + 60, 20261214, 100, 100, 100, 100, 0},
      Bar{mon_day, 20261214, 100, 100, 100, 100, 0},
      Bar{mon_day + 60, 20261214, 100, 100, 100, 100, 0},
  };
  MockFeed feed({
      mk_tick(double(fri_night) + 1, 100, lv(99.9, 500), lv(100.1, 500), "20261214"),
      mk_tick(double(fri_night) + 61, 100, lv(99.9, 500), lv(100.1, 500), "20261214"),
      mk_tick(double(mon_day) + 1, 100, lv(99.9, 500), lv(100.1, 500), "20261214"),
      mk_tick(double(mon_day) + 61, 100, lv(99.9, 500), lv(100.1, 500), "20261214"),
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 99, 500);
    if (i == 2) (void)c.exit_all();
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  auto eb = lookup_spec("eb");
  REQUIRE(eb.has_value());
  cfg.spec = *eb;
  cfg.spec.fee_close = 1;
  cfg.spec.fee_today = 10;
  auto res = run_or_fail(s, cfg);
  REQUIRE(!res.trades.empty());
  const double per = res.trades[0].fees / res.trades[0].lots;
  REQUIRE(per >= 5.0);
}

MOON_TEST(TestRunRejectsInvalidSpecAndNegativeFee) {
  const auto bars = mk_bars({{100, 100, 100, 100, 1}, {100, 100, 100, 100, 1}});
  TestStrategy s;
  s.fn = [](int, Context&) {};
  {
    Config cfg = base_cfg(bars);
    cfg.spec.margin_rate = -5;
    auto r = run(s, cfg);
    REQUIRE(!r.has_value());
  }
  {
    Config cfg = base_cfg(bars);
    cfg.spec.fee_open = -3;
    auto r = run(s, cfg);
    REQUIRE(!r.has_value());
  }
}

MOON_TEST(TestSplitHalfGroupingCases) {
  auto tr = [](int64_t id, double r) {
    Trade t;
    t.entry_ts = 1000;
    t.dir = Dir::Long;
    t.r = r;
    t.lots = 1;
    t.risk = 1;
    t.open_id = id;
    return t;
  };
  auto [a, b] = split_half({tr(1, 1), tr(2, 2), tr(3, 3), tr(4, 4)});
  REQUIRE_EQ(a.n, 2);
  REQUIRE_EQ(b.n, 2);

  Trade t1 = tr(1, 1);
  Trade t2 = tr(1, 2);
  Trade t3 = tr(2, 3);
  auto [a2, b2] = split_half({t1, t2, t3});
  REQUIRE_EQ(a2.n + b2.n, 2);
  REQUIRE_EQ(a2.n, 1);
  REQUIRE_EQ(b2.n, 1);

  auto old = [](int64_t t, double r) {
    Trade x;
    x.tag = "legacy";
    x.entry_ts = t;
    x.dir = Dir::Long;
    x.r = r;
    x.lots = 1;
    x.risk = 1;
    return x;
  };
  auto [a3, b3] = split_half({old(1000, 1), old(2000, 2)});
  REQUIRE_EQ(a3.n + b3.n, 2);
  REQUIRE_EQ(a3.n, 1);
  REQUIRE_EQ(b3.n, 1);
}

MOON_TEST(TestTickEntryAndStopsUseBook) {
  const auto bars = tick_bars();
  const int64_t b1 = ts("2026-12-09 10:01");
  MockFeed feed({mk_tick(double(b1), 100.5, lv(100.0, 50), lv(101.0, 50)),
                 mk_tick(double(b1 + 30), 95.0, lv(94.5, 50), lv(95.0, 50))});
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 97, 0);
  };
  Config cfg = base_cfg(bars);
  cfg.feed = &feed;
  cfg.bar_seconds = 60;
  cfg.max_lots = 1;
  auto res = run_or_fail(s, cfg);
  REQUIRE_EQ(res.trades.size(), size_t{1});
  REQUIRE(res.trades[0].reason == ExitReason::Stop);
  REQUIRE_NEAR(res.trades[0].entry_px, 101.0, 1e-9);
  REQUIRE_NEAR(res.trades[0].exit_px, 94.5, 1e-9);

  MockFeed short_feed({mk_tick(double(b1), 100.0, lv(99.0, 50), lv(99.5, 50)),
                       mk_tick(double(b1 + 30), 104.0, lv(103.5, 50), lv(104.5, 50))});
  TestStrategy s2;
  s2.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(-1, 103, 0);
  };
  Config c2 = base_cfg(bars);
  c2.feed = &short_feed;
  c2.bar_seconds = 60;
  c2.max_lots = 1;
  auto r2 = run_or_fail(s2, c2);
  REQUIRE_EQ(r2.trades.size(), size_t{1});
  REQUIRE(r2.trades[0].reason == ExitReason::Stop);
  REQUIRE_NEAR(r2.trades[0].exit_px, 104.5, 1e-9);
}

MOON_TEST(TestEndEquityAndRiskStats) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {102, 103, 101, 102, 1},
      {102, 104, 100, 103, 1},
      {103, 105, 101, 104, 1},
  });
  TestStrategy s;
  s.fn = [](int i, Context& c) {
    if (i == 0) (void)c.enter(1, 90, 120);
  };
  auto res = run_or_fail(s, base_cfg(bars));
  REQUIRE(!res.trades.empty());
  REQUIRE(res.end_equity > 0.0);
  REQUIRE(res.init_equity == 100000.0);
  REQUIRE(res.bars == 4);
  REQUIRE(res.risk.max_dd >= 0.0);
}

MOON_TEST(TestPendingQueueLimit) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
  });
  int accepted = 0;
  std::string last_error;
  TestStrategy s;
  s.fn = [&](int i, Context& c) {
    if (i != 0) return;
    for (int j = 0; j < 17; ++j) {
      auto r = c.enter(1, 95, 108);
      if (r) {
        ++accepted;
      } else {
        last_error = r.error();
      }
    }
  };
  (void)run_or_fail(s, base_cfg(bars));
  REQUIRE_EQ(accepted, 16);
  REQUIRE(!last_error.empty());
  REQUIRE(last_error.find("待成交委托超过 16 张") != std::string::npos);
}

MOON_TEST(TestOpenFeeUsesFeeOpen) {
  Spec spec;
  spec.code = "zz";
  spec.exchange = "DCE";
  spec.mult = 10;
  spec.margin_rate = 10;
  spec.fee_open = 3;
  spec.fee_close = 2;
  spec.fee_today = 5;

  // Same trading day: open uses FeeOpen (3), close uses FeeToday (5).
  {
    auto bars = mk_bars({{100, 100, 100, 100, 1},
                         {100, 100, 100, 100, 1},
                         {100, 100, 100, 100, 1}});
    for (auto& b : bars) b.trading_day = 20261209;
    TestStrategy s;
    s.fn = [](int i, Context& c) {
      if (i == 0) (void)c.enter(1, 90, 0);
      if (i == 1) (void)c.exit_all();
    };
    Config cfg = base_cfg(bars);
    cfg.spec = spec;
    auto res = run_or_fail(s, cfg);
    REQUIRE_EQ(res.trades.size(), size_t{1});
    const double lots = res.trades[0].lots;
    REQUIRE_NEAR(res.fees, lots * (3.0 + 5.0), 1e-9);
    REQUIRE_NEAR(res.trades[0].fees, lots * (3.0 + 5.0), 1e-9);
  }

  // Close on the next trading day: open uses FeeOpen (3), close uses FeeClose (2).
  {
    auto bars = mk_bars({{100, 100, 100, 100, 1},
                         {100, 100, 100, 100, 1},
                         {100, 100, 100, 100, 1}});
    bars[0].trading_day = 20261209;
    bars[1].trading_day = 20261209;
    bars[2].trading_day = 20261210;
    TestStrategy s;
    s.fn = [](int i, Context& c) {
      if (i == 0) (void)c.enter(1, 90, 0);
      if (i == 1) (void)c.exit_all();
    };
    Config cfg = base_cfg(bars);
    cfg.spec = spec;
    auto res = run_or_fail(s, cfg);
    REQUIRE_EQ(res.trades.size(), size_t{1});
    const double lots = res.trades[0].lots;
    REQUIRE_NEAR(res.fees, lots * (3.0 + 2.0), 1e-9);
  }
}
