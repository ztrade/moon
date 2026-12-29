#include "test_util.hpp"

#include <cmath>
#include <string>
#include <vector>

#include "moon/portfolio.hpp"
#include "moon/stats.hpp"

using namespace moon;
using namespace moon_test;

namespace {

Spec pf_spec(const std::string& code, double margin_rate) {
  Spec s;
  s.code = code;
  s.exchange = "TEST";
  s.mult = 1;
  s.margin_rate = margin_rate;
  s.fee_open = 1;
  s.fee_close = 1;
  s.fee_today = 1;
  return s;
}

SymbolConfig pf_sym(const std::string& code, double margin_rate,
                    const std::vector<Bar>& bars) {
  SymbolConfig sym;
  sym.spec = pf_spec(code, margin_rate);
  sym.bars = bars;
  sym.feed = auto_feed(bars);
  return sym;
}

PortfolioConfig pf_cfg(std::vector<SymbolConfig> syms) {
  PortfolioConfig cfg;
  cfg.symbols = std::move(syms);
  cfg.init_equity = 100000;
  cfg.risk_money = 1000;
  cfg.margin_cap_pct = 90;
  cfg.fee_mult = 1;
  cfg.target_frac = 1;
  cfg.bar_seconds = 60;
  return cfg;
}

}  // namespace

MOON_TEST(TestPortfolioSharedMarginAcrossSymbols) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
  });
  TestStrategy s;
  s.fn = [](int, Context& c) {
    const auto h = c.history(5);
    if (h.size() != 1) return;
    if (c.symbol() == "aa" || c.symbol() == "bb") {
      (void)c.enter(1, 90, 0);
    }
  };
  auto cfg = pf_cfg({pf_sym("aa", 100, bars), pf_sym("bb", 100, bars)});
  cfg.init_equity = 10000;
  cfg.risk_money = 1e9;
  cfg.margin_cap_pct = 40;
  auto res = run_portfolio_or_fail(s, cfg);
  REQUIRE_EQ(res.rejected, 1);
  REQUIRE_EQ(res.trades.size(), size_t{1});
  REQUIRE_EQ(res.trades[0].symbol, std::string("aa"));
  REQUIRE_EQ(res.trades[0].lots, 40.0);
  REQUIRE(res.trades[0].reason == ExitReason::End);
}

MOON_TEST(TestPortfolioBarCloseSynchronized) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {101, 102, 100, 101, 1},
      {102, 103, 101, 102, 1},
  });
  int checked = 0;
  TestStrategy s;
  s.fn = [&](int, Context& c) {
    if (c.symbol() != "aa") return;
    const auto h = c.history(5);
    if (h.size() != 2) return;
    const auto hb = c.history_of("bb", 5);
    REQUIRE_EQ(hb.size(), size_t{2});
    REQUIRE_EQ(hb[1].start, h[1].start);
    ++checked;
  };
  auto cfg = pf_cfg({pf_sym("aa", 14, bars), pf_sym("bb", 14, bars)});
  (void)run_portfolio_or_fail(s, cfg);
  REQUIRE(checked > 0);
}

MOON_TEST(TestPortfolioHistoryOfAsOf) {
  const int64_t b0 = ts("2026-12-09 10:00");
  std::vector<Bar> bars = {
      Bar{b0, 0, 100, 100, 100, 100, 0},
      Bar{b0 + 60, 0, 100, 100, 100, 100, 0},
      Bar{b0 + 120, 0, 100, 100, 100, 100, 0},
  };
  MockFeed aa_feed({mk_tick(double(b0), 100, lv(100, 50), lv(100, 50)),
                    mk_tick(double(b0 + 90), 100, lv(100, 50), lv(100, 50))});
  MockFeed bb_feed({mk_tick(double(b0 + 30), 100, lv(100, 50), lv(100, 50)),
                    mk_tick(double(b0 + 70), 100, lv(100, 50), lv(100, 50))});
  int checked = 0;
  TestStrategy s;
  s.on_tick_fn = [&](Context& c) {
    if (c.symbol() != "aa") return;
    const Tick* tk = c.tick();
    if (static_cast<int64_t>(tk->ts) != b0 + 90) return;
    const auto ha = c.history_of("aa", 5);
    REQUIRE_EQ(ha.size(), size_t{1});
    REQUIRE_EQ(ha[0].start, b0);
    const auto hb = c.history_of("bb", 5);
    REQUIRE_EQ(hb.size(), size_t{1});
    REQUIRE_EQ(hb[0].start, b0);
    REQUIRE_EQ(c.now(), b0 + 60);
    ++checked;
  };
  s.fn = [](int, Context&) {};
  SymbolConfig sym_a;
  sym_a.spec = pf_spec("aa", 14);
  sym_a.bars = bars;
  sym_a.feed = &aa_feed;
  SymbolConfig sym_b;
  sym_b.spec = pf_spec("bb", 14);
  sym_b.bars = bars;
  sym_b.feed = &bb_feed;
  (void)run_portfolio_or_fail(s, pf_cfg({sym_a, sym_b}));
  REQUIRE(checked > 0);
}

MOON_TEST(TestPortfolioEndCloseAllSymbols) {
  const auto aa_bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
  });
  const auto bb_bars = mk_bars({
      {200, 201, 199, 200, 1},
      {200, 201, 199, 200, 1},
      {200, 201, 199, 200, 1},
  });
  TestStrategy s;
  s.fn = [](int, Context& c) {
    if (c.history(5).size() != 1) return;
    if (c.symbol() == "aa") (void)c.enter(1, 90, 0);
    if (c.symbol() == "bb") (void)c.enter(1, 180, 0);
  };
  auto res = run_portfolio_or_fail(s, pf_cfg({pf_sym("aa", 14, aa_bars),
                                               pf_sym("bb", 14, bb_bars)}));
  REQUIRE_EQ(res.trades.size(), size_t{2});
  bool seen_aa = false, seen_bb = false;
  double gross = 0.0, lots_sum = 0.0;
  for (const auto& tr : res.trades) {
    if (tr.symbol == "aa") seen_aa = true;
    if (tr.symbol == "bb") seen_bb = true;
    REQUIRE(tr.reason == ExitReason::End);
    gross += (tr.exit_px - tr.entry_px) * static_cast<double>(dir_to_int(tr.dir)) * tr.lots;
    lots_sum += tr.lots;
  }
  REQUIRE(seen_aa);
  REQUIRE(seen_bb);
  REQUIRE_NEAR(res.fees, lots_sum * 2.0, 1e-9);
  REQUIRE_NEAR(res.end_equity, res.init_equity + gross - res.fees, 1e-6);
}

MOON_TEST(TestPortfolioFeedErrorStops) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {100, 101, 99, 100, 1},
  });
  FailFeed bad;
  SymbolConfig aa = pf_sym("aa", 14, bars);
  SymbolConfig bb;
  bb.spec = pf_spec("bb", 14);
  bb.bars = bars;
  bb.feed = &bad;
  TestStrategy s;
  s.fn = [](int, Context&) {};
  auto out = run_portfolio(s, pf_cfg({aa, bb}));
  REQUIRE(!out.has_value());
  REQUIRE(out.error().find("tick feed") != std::string::npos);
}

MOON_TEST(TestPortfolioAsofTruncationInvariance) {
  auto mk = [](double phase) {
    const size_t n = 400;
    std::vector<Bar> out(n);
    const int64_t base = ts("2026-12-09 10:00");
    double p = 100.0;
    for (size_t i = 0; i < n; ++i) {
      const double o = p;
      const double c = p + std::sin(static_cast<double>(i) / 7.0 + phase) * 2.0;
      out[i] = Bar{base + static_cast<int64_t>(i) * 1800, 0, o,
                   std::max(o, c) + 0.5, std::min(o, c) - 0.5, c, 0};
      p = c;
    }
    return out;
  };
  auto aa = mk(0);
  auto bb = mk(1.3);
  auto run_with = [](const std::vector<Bar>& aa_bars, const std::vector<Bar>& bb_bars) {
    TestStrategy s;
    s.fn = [](int, Context& c) {
      if (!c.position().is_zero()) return;
      const auto h = c.history(5);
      if (h.size() < 5) return;
      const auto& last = h[h.size() - 1];
      const auto& prev = h[h.size() - 2];
      const double rng = last.high - last.low;
      if (rng <= 0.0) return;
      if (last.close >= prev.close) {
        (void)c.enter(1, last.close - 0.3 * rng, 0);
      } else {
        (void)c.enter(-1, last.close + 0.3 * rng, 0);
      }
    };
    auto cfg = pf_cfg({pf_sym("aa", 14, aa_bars), pf_sym("bb", 14, bb_bars)});
    cfg.flat_before = 0;
    return run_portfolio_or_fail(s, cfg);
  };
  const size_t half = aa.size() / 2;
  const int64_t cut = aa[half - 1].start;
  auto a = run_with(std::vector<Bar>(aa.begin(), aa.begin() + half),
                    std::vector<Bar>(bb.begin(), bb.begin() + half));
  auto b = run_with(aa, bb);
  auto keep = [cut](const std::vector<Trade>& trades) {
    std::vector<Trade> out;
    for (const auto& tr : trades) {
      if (tr.reason == ExitReason::End) continue;
      if (tr.entry_ts <= cut && tr.exit_ts <= cut) out.push_back(tr);
    }
    return out;
  };
  auto ra = keep(a.trades);
  auto rb = keep(b.trades);
  REQUIRE(ra.size() >= 10);
  REQUIRE_EQ(ra.size(), rb.size());
  for (size_t i = 0; i < ra.size(); ++i) {
    const auto& x = ra[i];
    const auto& y = rb[i];
    REQUIRE_EQ(x.symbol, y.symbol);
    REQUIRE_EQ(x.entry_ts, y.entry_ts);
    REQUIRE_EQ(x.exit_ts, y.exit_ts);
    REQUIRE_NEAR(x.entry_px, y.entry_px, 1e-9);
    REQUIRE_NEAR(x.exit_px, y.exit_px, 1e-9);
    REQUIRE_NEAR(x.r, y.r, 1e-9);
  }
}

MOON_TEST(TestPortfolioDeterministic) {
  const auto bars = mk_bars({
      {100, 101, 99, 100, 1},
      {101, 102, 100, 101, 1},
      {102, 103, 101, 102, 1},
  });
  auto run_once = [&]() {
    TestStrategy s;
    s.fn = [](int, Context& c) {
      if (c.history(5).size() == 1) (void)c.enter(1, 95, 0);
    };
    return run_portfolio_or_fail(s, pf_cfg({pf_sym("aa", 14, bars),
                                             pf_sym("bb", 14, bars)}));
  };
  auto a = run_once();
  auto b = run_once();
  REQUIRE_EQ(a.trades.size(), b.trades.size());
  REQUIRE_NEAR(a.end_equity, b.end_equity, 1e-12);
  for (size_t i = 0; i < a.trades.size(); ++i) {
    const auto& x = a.trades[i];
    const auto& y = b.trades[i];
    REQUIRE_EQ(x.symbol, y.symbol);
    REQUIRE_EQ(x.seq, y.seq);
    REQUIRE_EQ(x.dir, y.dir);
    REQUIRE_EQ(x.entry_ts, y.entry_ts);
    REQUIRE_EQ(x.exit_ts, y.exit_ts);
    REQUIRE_NEAR(x.entry_px, y.entry_px, 1e-12);
    REQUIRE_NEAR(x.exit_px, y.exit_px, 1e-12);
    REQUIRE_NEAR(x.r, y.r, 1e-12);
  }
}

MOON_TEST(TestPortfolioFeeUsesOwnTradingDay) {
  const int64_t b0 = ts("2026-12-09 10:00");
  auto mk = [&](int day) {
    std::vector<Bar> out = {
        Bar{b0, day, 100, 100, 100, 100, 0},
        Bar{b0 + 60, day, 100, 100, 100, 100, 0},
    };
    return out;
  };
  auto aa_bars = mk(20261209);
  auto bb_bars = mk(20261210);
  MockFeed aa_feed({mk_tick(double(b0 + 60), 100, lv(100, 50), lv(100, 50), "20261209")});
  MockFeed bb_feed({mk_tick(double(b0 + 61), 100, lv(100, 50), lv(100, 50), "20261210")});
  TestStrategy s;
  s.fn = [](int, Context& c) {
    if (c.history(5).size() != 1) return;
    (void)c.enter(1, 50, 0);
  };
  auto spec = [](const std::string& code) {
    auto sp = pf_spec(code, 14);
    sp.fee_open = 1;
    sp.fee_close = 2;
    sp.fee_today = 5;
    return sp;
  };
  SymbolConfig aa;
  aa.spec = spec("aa");
  aa.bars = aa_bars;
  aa.feed = &aa_feed;
  SymbolConfig bb;
  bb.spec = spec("bb");
  bb.bars = bb_bars;
  bb.feed = &bb_feed;
  auto res = run_portfolio_or_fail(s, pf_cfg({aa, bb}));
  REQUIRE_EQ(res.trades.size(), size_t{2});
  for (const auto& tr : res.trades) {
    REQUIRE(tr.reason == ExitReason::End);
    REQUIRE_EQ(tr.lots, 20.0);
    REQUIRE_NEAR(tr.fees, 120.0, 1e-9);
  }
}

MOON_TEST(TestPortfolioDailyReturnsNoDuplicateDays) {
  const int64_t b0 = ts("2026-12-09 10:00");
  auto mk = [&](int day) {
    return std::vector<Bar>{
        Bar{b0, day, 100, 101, 99, 100, 0},
        Bar{b0 + 60, day, 100, 101, 99, 100, 0},
    };
  };
  auto aa_bars = mk(20261209);
  auto bb_bars = mk(20261210);
  auto* aa_feed = auto_feed(aa_bars);
  auto* bb_feed = auto_feed(bb_bars);
  for (auto& t : aa_feed->all) t.trading_day = "20261209";
  for (auto& t : bb_feed->all) t.trading_day = "20261210";
  SymbolConfig aa;
  aa.spec = pf_spec("aa", 14);
  aa.bars = aa_bars;
  aa.feed = aa_feed;
  SymbolConfig bb;
  bb.spec = pf_spec("bb", 14);
  bb.bars = bb_bars;
  bb.feed = bb_feed;
  TestStrategy s;
  s.fn = [](int, Context&) {};
  auto res = run_portfolio_or_fail(s, pf_cfg({aa, bb}));
  REQUIRE_EQ(res.risk.days, 2);
}
