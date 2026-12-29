#include "test_util.hpp"

#include <cmath>
#include <cstdio>
#include <cstring>
#include <string>
#include <vector>

#include "moon/calendar.hpp"
#include "moon/json.hpp"
#include "moon/spec.hpp"
#include "moon/stats.hpp"

using namespace moon;
using namespace moon_test;

MOON_TEST(TestAggregateTicksBasic) {
  const double base = static_cast<double>(ts("2026-11-19 09:00"));
  std::vector<Tick> ticks = {
      Tick{.ts = base, .last = 100, .volume = 10, .trading_day = "20261119"},
      Tick{.ts = base + 20, .last = 103, .volume = 12, .trading_day = "20261119"},
      Tick{.ts = base + 40, .last = 99, .volume = 15, .trading_day = "20261119"},
  };
  auto bars = aggregate_ticks(ticks, 60);
  REQUIRE_EQ(bars.size(), size_t{1});
  auto& b = bars[0];
  REQUIRE_NEAR(b.high, 103, 1e-9);
  REQUIRE_NEAR(b.low, 99, 1e-9);
  REQUIRE_NEAR(b.close, 99, 1e-9);
  REQUIRE_NEAR(b.open, 103, 1e-9);
  REQUIRE_NEAR(b.volume, 5, 1e-9);
}

MOON_TEST(TestAggregateTicksNoTradeSnapshots) {
  const double base = static_cast<double>(ts("2026-11-19 09:00"));
  std::vector<Tick> ticks = {
      Tick{.ts = base, .last = 100, .volume = 10, .trading_day = "20261119"},
      Tick{.ts = base + 10, .last = 200, .volume = 10, .trading_day = "20261119"},
      Tick{.ts = base + 20, .last = 101, .volume = 11, .trading_day = "20261119"},
  };
  auto bars = aggregate_ticks(ticks, 60);
  REQUIRE_EQ(bars.size(), size_t{1});
 REQUIRE(bars[0].high <= 101.0);
}

MOON_TEST(TestAggregateTicksFirstVolumeBaseline) {
  const double base = static_cast<double>(ts("2026-11-19 09:00"));
  std::vector<Tick> ticks = {
      Tick{.ts = base + 5400, .last = 100, .volume = 50000, .trading_day = "20261119"},
      Tick{.ts = base + 5410, .last = 101, .volume = 50003, .trading_day = "20261119"},
  };
  auto bars = aggregate_ticks(ticks, 60);
  REQUIRE_EQ(bars.size(), size_t{1});
  REQUIRE_NEAR(bars[0].volume, 3, 1e-9);
}

MOON_TEST(TestAggregateTicksTradingDayReset) {
  const double base = static_cast<double>(ts("2026-11-19 09:00"));
  std::vector<Tick> ticks = {
      Tick{.ts = base, .last = 100, .volume = 100, .trading_day = "20261119"},
      Tick{.ts = base + 10, .last = 101, .volume = 110, .trading_day = "20261119"},
      Tick{.ts = base + 70, .last = 102, .volume = 5, .trading_day = "20261120"},
      Tick{.ts = base + 80, .last = 103, .volume = 8, .trading_day = "20261120"},
  };
  auto bars = aggregate_ticks(ticks, 60);
  REQUIRE_EQ(bars.size(), size_t{2});
  REQUIRE_NEAR(bars[1].volume, 3, 1e-9);
  REQUIRE_EQ(bars[1].trading_day, 20261120);
}

MOON_TEST(TestAggregateTicksNegativeIncrement) {
  const double base = static_cast<double>(ts("2026-11-19 09:00"));
  std::vector<Tick> ticks = {
      Tick{.ts = base, .last = 100, .volume = 1000, .trading_day = "20261119"},
      Tick{.ts = base + 10, .last = 101, .volume = 3, .trading_day = "20261119"},
      Tick{.ts = base + 20, .last = 102, .volume = 6, .trading_day = "20261119"},
  };
  auto bars = aggregate_ticks(ticks, 60);
  REQUIRE_EQ(bars.size(), size_t{1});
  REQUIRE(bars[0].volume <= 6.0);
}

MOON_TEST(TestAggregateTicksSkipsEmptyMinutes) {
  const double base = static_cast<double>(ts("2026-11-19 09:00"));
  std::vector<Tick> ticks = {
      Tick{.ts = base, .last = 100, .volume = 10, .trading_day = "20261119"},
      Tick{.ts = base + 5, .last = 101, .volume = 11, .trading_day = "20261119"},
      Tick{.ts = base + 130, .last = 102, .volume = 12, .trading_day = "20261119"},
  };
  auto bars = aggregate_ticks(ticks, 60);
  REQUIRE_EQ(bars.size(), size_t{2});
  REQUIRE(bars[1].start - bars[0].start >= 120);
}

MOON_TEST(TestAggregateTicksPeriodAlignment) {
  const double base = static_cast<double>(ts("2026-11-19 09:00"));
  std::vector<Tick> ticks = {
      Tick{.ts = base, .last = 100, .volume = 10, .trading_day = "20261119"},
      Tick{.ts = base + 60, .last = 101, .volume = 11, .trading_day = "20261119"},
      Tick{.ts = base + 1860, .last = 102, .volume = 12, .trading_day = "20261119"},
      Tick{.ts = base + 1920, .last = 103, .volume = 13, .trading_day = "20261119"},
  };
  auto bars = aggregate_ticks(ticks, 1800);
  REQUIRE_EQ(bars.size(), size_t{2});
  REQUIRE_EQ(bars[0].start % 1800, int64_t{0});
  REQUIRE_EQ(bars[1].start % 1800, int64_t{0});
}

MOON_TEST(TestTradingDay) {
  struct Case {
    const char* in;
    int want;
  };
  std::vector<Case> cases = {
      {"2026-12-09 14:00", 20261209}, {"2026-12-09 15:00", 20261209},
      {"2026-12-09 20:59", 20261210}, {"2026-12-09 21:00", 20261210},
      {"2026-12-09 23:00", 20261210}, {"2026-12-10 00:30", 20261210},
      {"2026-12-10 01:00", 20261210}, {"2026-01-31 21:00", 20260202},
      {"2026-12-31 21:00", 20270101}, {"2026-12-11 21:00", 20261214},
      {"2026-12-11 23:30", 20261214}, {"2026-12-12 19:00", 20261214},
      {"2026-12-13 20:00", 20261214},
  };
  for (const auto& c : cases) {
    REQUIRE_EQ(trading_day(ts(c.in)), c.want);
  }
}

MOON_TEST(TestFlatWindowDay) {
  Spec s;
  s.night_end = 2300;
  REQUIRE(!flat_window(ts("2026-12-09 14:29"), s, 30));
  REQUIRE(flat_window(ts("2026-12-09 14:30"), s, 30));
  REQUIRE(flat_window(ts("2026-12-09 14:59"), s, 30));
  REQUIRE(flat_window(ts("2026-12-09 15:00"), s, 30));
  REQUIRE(!flat_window(ts("2026-12-09 15:01"), s, 30));
  REQUIRE(!flat_window(ts("2026-12-09 10:00"), s, 30));
}

MOON_TEST(TestFlatWindowNight) {
  Spec s;
  s.night_end = 2300;
  REQUIRE(!flat_window(ts("2026-12-09 22:29"), s, 30));
  REQUIRE(flat_window(ts("2026-12-09 22:30"), s, 30));
  REQUIRE(flat_window(ts("2026-12-09 23:00"), s, 30));

  Spec s2;
  s2.night_end = 100;
  REQUIRE(flat_window(ts("2026-12-10 00:30"), s2, 30));
  REQUIRE(!flat_window(ts("2026-12-10 00:29"), s2, 30));

  Spec s3;
  REQUIRE(!flat_window(ts("2026-12-09 22:30"), s3, 30));
}

MOON_TEST(TestFillByVolume) {
  Tick book;
  book.last = 100;
  book.asks = {Level{100, 1}, Level{101, 2}, Level{102, 5}, Level{103, 4}, Level{104, 3}};
  book.bids = {Level{99, 1}, Level{98, 2}, Level{97, 5}, Level{96, 4}, Level{95, 3}};

  REQUIRE_NEAR(book.fill_buy(1), 100, 1e-9);
  REQUIRE_NEAR(book.fill_buy(3), (1 * 100 + 2 * 101) / 3.0, 1e-9);
  REQUIRE_NEAR(book.fill_buy(8), (1 * 100 + 2 * 101 + 5 * 102) / 8.0, 1e-9);
  REQUIRE_NEAR(book.fill_buy(20),
               (1 * 100 + 2 * 101 + 5 * 102 + 4 * 103 + 3 * 104 + 5 * 104) / 20.0, 1e-9);
  REQUIRE_NEAR(book.fill_sell(3), (1 * 99 + 2 * 98) / 3.0, 1e-9);
  REQUIRE_NEAR(book.fill_sell(1), 99, 1e-9);
  REQUIRE(book.fill_buy(10) > book.fill_buy(1));
}

MOON_TEST(TestFillEmptyBook) {
  Tick tk;
  tk.last = 123.5;
  REQUIRE_NEAR(tk.fill_buy(5), 123.5, 1e-9);
  REQUIRE_NEAR(tk.fill_sell(5), 123.5, 1e-9);

  Tick tk2;
  tk2.last = 50;
  tk2.asks[0] = Level{51, 0};
  REQUIRE_NEAR(tk2.fill_buy(1), 50, 1e-9);
}

MOON_TEST(TestSpecEffectivePriority) {
  auto f = [](double v) { return std::optional<double>(v); };
  Spec base;
  base.code = "fu";
  base.mult = 10;
  base.margin_rate = 22;
  base.fee_open = 0.1;
  base.fee_close = 0.1;
  base.fee_today = 0;
  base.fee_by_money = true;
  SpecRule months;
  months.months = {1, 5, 9};
  months.fee_open = f(0.5);
  months.fee_close = f(0.5);
  months.fee_today = f(0);
  SpecRule contract;
  contract.contracts = {"fu2607"};
  contract.fee_open = f(1);
  contract.fee_close = f(1);
  contract.fee_today = f(3);
  base.rules = {months, contract};

  auto c2607 = base.effective("fu2607");
  REQUIRE_NEAR(c2607.fee_open, 1, 1e-9);
  REQUIRE_NEAR(c2607.fee_today, 3, 1e-9);
  REQUIRE(c2607.rules.empty());

  auto c2601 = base.effective("fu2601");
  REQUIRE_NEAR(c2601.fee_open, 0.5, 1e-9);
  REQUIRE_NEAR(c2601.fee_today, 0, 1e-9);

  auto c2603 = base.effective("fu2603");
  REQUIRE_NEAR(c2603.fee_open, 0.1, 1e-9);
  REQUIRE_NEAR(c2603.fee_today, 0, 1e-9);

  auto continuous = base.effective("");
  REQUIRE_NEAR(continuous.fee_open, 0.1, 1e-9);
}

MOON_TEST(TestSpecRuleZeroVsNil) {
  Spec base;
  base.code = "bu";
  base.mult = 10;
  base.margin_rate = 18;
  base.fee_open = 0.5;
  base.fee_close = 0.5;
  base.fee_today = 0.5;
  base.fee_by_money = true;
  SpecRule r;
  r.months = {1};
  r.fee_today = 0.0;
  base.rules = {r};

  auto hit = base.effective("bu2601");
  REQUIRE_NEAR(hit.fee_today, 0, 1e-9);
  REQUIRE_NEAR(hit.fee_open, 0.5, 1e-9);
  REQUIRE_NEAR(base.effective("bu2605").fee_today, 0.5, 1e-9);
}

MOON_TEST(TestSpecRuleContractYM) {
  auto f = [](double v) { return std::optional<double>(v); };
  Spec base;
  base.code = "fu";
  base.mult = 10;
  base.margin_rate = 10;
  base.fee_open = 1;
  base.fee_close = 1;
  base.fee_today = 1;
  SpecRule by_month;
  by_month.months = {7};
  by_month.fee_open = f(8);
  SpecRule by_contract;
  by_contract.contracts = {"ma607"};
  by_contract.fee_open = f(11);
  base.rules = {by_month, by_contract};
  REQUIRE(base.validate_rules().is_ok());

  // 4-digit contract: 2026-07 matches the month rule.
  const Spec fu2607 = base.effective("fu2607");
  REQUIRE_NEAR(fu2607.fee_open, 8, 1e-9);
  // 3-digit CZCE contract MA607 -> (2026, 7): exact contract rule wins.
  const Spec ma607 = base.effective("MA607");
  REQUIRE_NEAR(ma607.fee_open, 11, 1e-9);
  // Rule contract matching is case-insensitive.
  const Spec lower = base.effective("mA607");
  REQUIRE_NEAR(lower.fee_open, 11, 1e-9);
  // Invalid month 13 -> no year/month detected, only unconditional rules apply.
  const Spec bad = base.effective("fu2613");
  REQUIRE_NEAR(bad.fee_open, 1, 1e-9);
  // No digits / empty contract fall back to defaults.
  REQUIRE_NEAR(base.effective("").fee_open, 1, 1e-9);
  REQUIRE_NEAR(base.effective("fu").fee_open, 1, 1e-9);
}

MOON_TEST(TestValidateRules) {
  auto f = [](double v) { return std::optional<double>(v); };
  std::vector<Spec> bad(4);
  bad[0].code = "a";
  bad[0].rules = {SpecRule{.contracts = {"x2601"}},
                  SpecRule{.contracts = {"X2601"}}};
  bad[1].code = "b";
  bad[1].rules = {SpecRule{.months = {13}}};
  bad[2].code = "c";
  bad[2].rules = {SpecRule{.fee_open = f(1)}, SpecRule{.months = {1}}};
  bad[3].code = "d";
  bad[3].rules = {SpecRule{.contracts = {"nope"}}};
  for (auto& s : bad) {
    REQUIRE(!s.validate_rules().is_ok());
  }

  Spec good;
  good.code = "ok";
  good.rules = {SpecRule{.contracts = {"fu2607"}, .fee_open = f(1)},
                SpecRule{.months = {1, 5, 9}, .fee_open = f(0.5)},
                SpecRule{.fee_open = f(0.1)}};
  REQUIRE(good.validate_rules().is_ok());
}

MOON_TEST(TestSpecRuleContractSpecificOverridesGeneral) {
  auto f = [](double v) { return std::optional<double>(v); };
  Spec s;
  s.code = "fu";
  s.mult = 10;
  s.margin_rate = 10;
  s.fee_open = 1;
  s.fee_close = 1;
  s.fee_today = 1;
  s.rules = {SpecRule{.contracts = {"fu2601", "fu2605", "fu2609"}, .fee_open = f(2)},
             SpecRule{.contracts = {"fu2605"}, .months = {5}, .fee_open = f(9)}};
  REQUIRE(s.validate().is_ok());
  REQUIRE_NEAR(s.effective("fu2605").fee_open, 9, 1e-9);
  REQUIRE_NEAR(s.effective("fu2609").fee_open, 2, 1e-9);
}

MOON_TEST(TestSpecRuleSamePriorityDisjointMonthsAllowed) {
  auto f = [](double v) { return std::optional<double>(v); };
  Spec s;
  s.code = "fu";
  s.mult = 10;
  s.margin_rate = 10;
  s.fee_open = 1;
  s.fee_close = 1;
  s.fee_today = 1;
  s.rules = {SpecRule{.months = {1}, .fee_open = f(2)},
             SpecRule{.months = {5}, .fee_open = f(3)}};
  REQUIRE(s.validate_rules().is_ok());
  REQUIRE_NEAR(s.effective("fu2601").fee_open, 2, 1e-9);
  REQUIRE_NEAR(s.effective("fu2605").fee_open, 3, 1e-9);
}

MOON_TEST(TestSpecRuleSamePriorityOverlapRejected) {
  auto f = [](double v) { return std::optional<double>(v); };
  Spec s;
  s.code = "fu";
  s.rules = {SpecRule{.months = {1, 5}, .fee_open = f(2)},
             SpecRule{.months = {5, 9}, .fee_open = f(3)}};
  REQUIRE(!s.validate_rules().is_ok());
}

MOON_TEST(TestSpecNegativeFeeRejected) {
  Spec s;
  s.code = "zz";
  s.fee_open = -1;
  s.fee_close = 1;
  s.fee_today = 1;
  REQUIRE(!s.validate().is_ok());

  Spec ok;
  ok.code = "zz";
  ok.margin_rate = 10;
  ok.fee_open = 1;
  ok.fee_close = 1;
  ok.fee_today = 0;
  REQUIRE(ok.validate().is_ok());
}

MOON_TEST(TestBuiltinSpecsPresent) {
  REQUIRE_EQ(builtin_codes().size(), size_t{93});
  auto eb = lookup_spec("eb");
  REQUIRE(eb.has_value());
  REQUIRE_NEAR(eb->fee_open, 1, 1e-9);
  REQUIRE_NEAR(eb->margin_rate, 14, 1e-9);
  REQUIRE(!eb->fee_by_money);

  auto bu = lookup_spec("bu");
  REQUIRE(bu.has_value());
  REQUIRE(bu->fee_by_money);
  REQUIRE_NEAR(bu->fee_today, 0, 1e-9);

  auto ap = lookup_spec("AP");
  REQUIRE(ap.has_value());
  REQUIRE(!ap->fee_by_money);
  REQUIRE(ap->fee_today > ap->fee_close);
}

MOON_TEST(TestLoadSpecFileAtomic) {
  const std::string bad_path = "/tmp/opencode/moon_bad_specs.json";
  {
    FILE* f = std::fopen(bad_path.c_str(), "wb");
    REQUIRE(f != nullptr);
    const char* text =
        "{\"specs\":[{\"code\":\"newx\",\"exchange\":\"DCE\",\"mult\":10,"
        "\"marginRate\":10,\"feeOpen\":1,\"feeClose\":1,\"feeToday\":1},"
        "{\"code\":\"badx\",\"exchange\":\"DCE\",\"mult\":10,"
        "\"marginRate\":10,\"feeOpen\":-1,\"feeClose\":1,\"feeToday\":1}]}";
    std::fwrite(text, 1, std::strlen(text), f);
    std::fclose(f);
  }
  auto loaded = load_spec_file(bad_path);
  REQUIRE(!loaded.has_value());
  REQUIRE(!lookup_spec("newx").has_value());

  const std::string good_path = "/tmp/opencode/moon_good_specs.json";
  {
    FILE* f = std::fopen(good_path.c_str(), "wb");
    REQUIRE(f != nullptr);
    const char* text =
        "{\"note\":\"test\",\"specs\":[{\"code\":\"newx\",\"exchange\":\"DCE\","
        "\"mult\":10,\"marginRate\":10,\"feeOpen\":1,\"feeClose\":1,"
        "\"feeToday\":0,\"feeByMoney\":false}]}";
    std::fwrite(text, 1, std::strlen(text), f);
    std::fclose(f);
  }
  auto good = load_spec_file(good_path);
  REQUIRE(good.has_value());
  REQUIRE_EQ(good->size(), size_t{1});
  auto nx = lookup_spec("newx");
  REQUIRE(nx.has_value());
  REQUIRE_NEAR(nx->fee_today, 0, 1e-9);
}

MOON_TEST(TestJsonRoundTrip) {
  Json obj(Json::Object{
      {"a", Json(1.5)},
      {"b", Json("hi")},
      {"c", Json(true)},
      {"d", Json(nullptr)},
  });
  const std::string dumped = obj.dump();
  Json parsed;
  std::string err;
  REQUIRE(Json::parse(dumped, parsed, err));
  REQUIRE(parsed.contains("a"));
  REQUIRE_NEAR(parsed.at("a").as_number(), 1.5, 1e-12);
  REQUIRE_EQ(parsed.at("b").as_string(), std::string("hi"));
  REQUIRE(parsed.at("c").as_bool());

  Json bad;
  REQUIRE(!Json::parse("{oops", bad, err));
}

MOON_TEST(TestStatsAndRisk) {
  auto stats = calc_stats({1.0, -1.0, 2.0, 3.0});
  REQUIRE_EQ(stats.n, 4);
  REQUIRE_NEAR(stats.mean_r, 1.25, 1e-9);
  REQUIRE_NEAR(stats.median_r, 1.5, 1e-9);
  REQUIRE_NEAR(stats.win_rate, 75.0, 1e-9);
  REQUIRE_NEAR(stats.sum_r, 5.0, 1e-9);

  REQUIRE_NEAR(max_drawdown(100.0, {110.0, 99.0, 120.0, 90.0}), 25.0, 1e-9);
  auto risk = calc_risk({0.01, -0.02, 0.0}, 10.0);
  REQUIRE_EQ(risk.days, 3);
  REQUIRE_EQ(risk.active_days, 2);
  REQUIRE_NEAR(risk.win_days, 50.0, 1e-9);
  REQUIRE_NEAR(risk.annual_return, -0.01 / 3.0 * 252.0 * 100.0, 1e-9);
  REQUIRE_NEAR(risk.max_dd, 10.0, 1e-9);
  REQUIRE(risk.sharpe != 0.0);
  REQUIRE(risk.sortino != 0.0);
  REQUIRE(risk.calmar != 0.0);
}

MOON_TEST(TestDailyReturnsUsesTradingDay) {
  std::vector<Bar> bars = {
      Bar{.start = ts("2026-12-09 10:00"), .trading_day = 20261209, .close = 100},
      Bar{.start = ts("2026-12-09 10:01"), .trading_day = 20261209, .close = 100},
      Bar{.start = ts("2026-12-09 10:02"), .trading_day = 20261210, .close = 100},
      Bar{.start = ts("2026-12-09 10:03"), .trading_day = 20261210, .close = 100},
  };
  auto daily = daily_returns(bars, {100, 105, 110, 115}, 100, {});
  REQUIRE_EQ(daily.size(), size_t{2});
  REQUIRE_NEAR(daily[0], 0.05, 1e-9);
  REQUIRE_NEAR(daily[1], 115.0 / 105.0 - 1.0, 1e-9);
}

MOON_TEST(TestDailyReturnsTailCrossesMultipleDays) {
  std::vector<Bar> bars = {
      Bar{.start = 1, .trading_day = 101, .close = 100},
      Bar{.start = 2, .trading_day = 102, .close = 101},
  };
  std::vector<double> eq = {1000.0, 970.0};
  DailyReturnsEnd end;
  end.day = 104;
  end.crosses = {DailyCross{102, 1005.0}, DailyCross{103, 990.0}};
  end.last_bar_equity = 1000.0;
  auto daily = daily_returns(bars, eq, 1000.0, end);
  REQUIRE_EQ(daily.size(), size_t{4});
  REQUIRE_NEAR(daily[0], 0.0, 1e-12);
  REQUIRE_NEAR(daily[1], 1005.0 / 1000.0 - 1.0, 1e-12);
  REQUIRE_NEAR(daily[2], 990.0 / 1005.0 - 1.0, 1e-12);
  REQUIRE_NEAR(daily[3], 970.0 / 990.0 - 1.0, 1e-12);
}

MOON_TEST(TestDailyReturnsTailCrossDay) {
  std::vector<Bar> bars = {
      Bar{.start = 1, .trading_day = 101, .close = 100},
      Bar{.start = 2, .trading_day = 101, .close = 101},
      Bar{.start = 3, .trading_day = 102, .close = 102},
  };
  std::vector<double> eq = {1000.0, 1010.0, 1020.0};
  DailyReturnsEnd end;
  end.day = 103;
  end.crosses = {DailyCross{102, 1015.0}};
  end.last_bar_equity = 1020.0;
  auto daily = daily_returns(bars, eq, 1000.0, end);
  REQUIRE_EQ(daily.size(), size_t{3});
  REQUIRE_NEAR(daily[0], 1010.0 / 1000.0 - 1.0, 1e-12);
  REQUIRE_NEAR(daily[1], 1015.0 / 1010.0 - 1.0, 1e-12);
  REQUIRE_NEAR(daily[2], 1020.0 / 1015.0 - 1.0, 1e-12);
}

MOON_TEST(TestDailyReturnsTailCrossNoSample) {
  std::vector<Bar> bars = {
      Bar{.start = 1, .trading_day = 101, .close = 100},
      Bar{.start = 2, .trading_day = 102, .close = 101},
  };
  std::vector<double> eq = {1005.0, 990.0};
  DailyReturnsEnd end;
  end.day = 103;
  end.last_bar_equity = 1005.0;
  auto daily = daily_returns(bars, eq, 1000.0, end);
  REQUIRE_EQ(daily.size(), size_t{3});
  REQUIRE_NEAR(daily[0], 1005.0 / 1000.0 - 1.0, 1e-12);
  REQUIRE_NEAR(daily[1], 0.0, 1e-12);
  REQUIRE_NEAR(daily[2], 990.0 / 1005.0 - 1.0, 1e-12);
}

MOON_TEST(TestDailyReturnsTailCrossWithFallback) {
  std::vector<Bar> bars = {Bar{.start = 1, .trading_day = 101, .close = 100}};
  std::vector<double> eq = {1000.0};
  DailyReturnsEnd end;
  end.day = 103;
  end.crosses = {DailyCross{102, 995.0}};
  end.last_bar_equity = 1005.0;
  auto daily = daily_returns(bars, eq, 1000.0, end);
  REQUIRE_EQ(daily.size(), size_t{3});
  REQUIRE_NEAR(daily[0], 1005.0 / 1000.0 - 1.0, 1e-12);
  REQUIRE_NEAR(daily[1], 995.0 / 1005.0 - 1.0, 1e-12);
  REQUIRE_NEAR(daily[2], 1000.0 / 995.0 - 1.0, 1e-12);
}

MOON_TEST(TestSplitHalfGroupsRounds) {
  std::vector<Trade> trades;
  Trade t;
  t.tag = "x";
  t.open_id = 1;
  t.entry_ts = 100;
  t.dir = Dir::Long;
  t.lots = 2;
  t.r = 2;
  Trade t2 = t;
  t2.lots = 1;
  t2.r = -1;
  trades.push_back(t);
  trades.push_back(t2);
  Trade t3;
  t3.tag = "x";
  t3.open_id = 2;
  t3.entry_ts = 200;
  t3.dir = Dir::Long;
  t3.lots = 1;
  t3.r = 1;
  trades.push_back(t3);
  auto [a, b] = split_half(trades);
  REQUIRE_EQ(a.n, 1);
  REQUIRE_EQ(b.n, 1);
  REQUIRE_NEAR(a.mean_r, 2.0 * 2.0 / 3.0 + (-1.0) * 1.0 / 3.0, 1e-9);
  REQUIRE_NEAR(b.mean_r, 1.0, 1e-9);
}
