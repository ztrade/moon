#include "moon/backtest.hpp"

#include <algorithm>
#include <cctype>
#include <cmath>
#include <cstdio>
#include <iostream>
#include <limits>
#include <sstream>
#include <utility>

#include "moon/calendar.hpp"
#include "moon/context.hpp"

namespace moon {
namespace {

constexpr int kMaxPendingOrders = 16;

enum class OrderKind { None, Open, Close };
enum class OrderType { Market, Limit };
enum class FillResult { Done, Wait, Drop };

struct PendingOrder {
  int64_t id = 0;
  double total = 0.0;
  OrderKind kind = OrderKind::None;
  Dir dir = Dir::Flat;
  OrderType typ = OrderType::Market;
  double limit = 0.0;
  double stop = 0.0;
  double target = 0.0;
  double frac = 0.0;
  double qty = 0.0;
};

struct Lot {
  int dir = 0;
  double lots = 0.0;
  double entry_px = 0.0;
  int64_t entry_ts = 0;
  int64_t id = 0;
  int64_t born = 0;
  double stop = 0.0;
  double target = 0.0;
  double risk = 0.0;
  double fee_open = 0.0;
  int opened_day = 0;
};

struct Book {
  std::vector<Lot> longs;
  std::vector<Lot> shorts;

  void add(const Lot& l) {
    if (l.dir > 0)
      longs.push_back(l);
    else
      shorts.push_back(l);
  }

  std::vector<Lot>& slice(int dir) { return dir > 0 ? longs : shorts; }
  const std::vector<Lot>& slice(int dir) const { return dir > 0 ? longs : shorts; }

  double lots(int dir) const {
    const auto& s = slice(dir);
    double n = 0.0;
    for (const auto& l : s) n += l.lots;
    return n;
  }

  bool empty() const { return longs.empty() && shorts.empty(); }

  Position pos() const {
    const double lg = lots(1);
    const double st = lots(-1);
    if (lg > 0.0 && st > 0.0) {
      if (lg >= st) return Position{Dir::Long, lg - st};
      return Position{Dir::Short, st - lg};
    }
    if (lg > 0.0) return Position{Dir::Long, lg};
    if (st > 0.0) return Position{Dir::Short, st};
    return Position{};
  }

  double unrealized(double price) const {
    double v = 0.0;
    for (const auto& l : longs) v += (price - l.entry_px) * l.lots;
    for (const auto& l : shorts) v += (l.entry_px - price) * l.lots;
    return v;
  }

  std::vector<Lot> take(int dir, double want) {
    auto& s = slice(dir);
    std::vector<Lot> out;
    while (want > 1e-9 && !s.empty()) {
      Lot l = s.front();
      if (l.lots <= want + 1e-9) {
        out.push_back(l);
        want -= l.lots;
        s.erase(s.begin());
        continue;
      }
      Lot part = l;
      part.lots = want;
      part.fee_open = l.fee_open * (want / l.lots);
      out.push_back(part);
      s.front().lots -= want;
      s.front().fee_open -= part.fee_open;
      want = 0.0;
    }
    return out;
  }
};

struct BookUse {
  std::array<double, kBookLevels> ask{};
  std::array<double, kBookLevels> bid{};
};

bool limit_touchable(const PendingOrder& o, const Tick& t) {
  if (o.dir == Dir::Long) {
    if (t.asks[0].px > 0.0) return t.asks[0].px <= o.limit;
    return t.last <= o.limit;
  }
  if (t.bids[0].px > 0.0) return t.bids[0].px >= o.limit;
  return t.last >= o.limit;
}

std::tuple<double, double, bool> eat_limit_book(const PendingOrder& o, const Tick& t, double lots,
                                                BookUse* use) {
  const auto& levels = o.dir == Dir::Short ? t.bids : t.asks;
  auto& used = o.dir == Dir::Short ? use->bid : use->ask;
  double remain = lots;
  double sum = 0.0;
  for (int i = 0; i < kBookLevels; ++i) {
    const Level& lv = levels[static_cast<size_t>(i)];
    if (lv.px <= 0.0 || lv.vol <= 0.0) continue;
    if (o.dir == Dir::Long && lv.px > o.limit) break;
    if (o.dir == Dir::Short && lv.px < o.limit) break;
    double avail = lv.vol - used[static_cast<size_t>(i)];
    if (avail <= 0.0) continue;
    const double take = std::min(remain, avail);
    used[static_cast<size_t>(i)] += take;
    sum += take * lv.px;
    remain -= take;
    if (remain <= 1e-9) break;
  }
  const double filled = lots - remain;
  if (filled < 1e-9) return {0.0, 0.0, false};
  return {sum / filled, filled, true};
}

bool stop_hit_for(const Lot& l, double px) {
  if (l.stop <= 0.0) return false;
  if (l.dir > 0) return px <= l.stop;
  return px >= l.stop;
}

bool target_hit_for(const Lot& l, double px) {
  if (l.target <= 0.0) return false;
  if (l.dir > 0) return px >= l.target;
  return px <= l.target;
}

bool equal_fold_trim(std::string_view a, std::string_view b) {
  auto trim = [](std::string_view s) {
    size_t i = 0, j = s.size();
    while (i < j && std::isspace(static_cast<unsigned char>(s[i]))) ++i;
    while (j > i && std::isspace(static_cast<unsigned char>(s[j - 1]))) --j;
    return s.substr(i, j - i);
  };
  a = trim(a);
  b = trim(b);
  if (a.size() != b.size()) return false;
  for (size_t i = 0; i < a.size(); ++i) {
    if (std::tolower(static_cast<unsigned char>(a[i])) !=
        std::tolower(static_cast<unsigned char>(b[i]))) {
      return false;
    }
  }
  return true;
}

class Engine;

class CtxImpl final : public Context {
 public:
  CtxImpl(Engine& e, int k, const Tick* tick, bool bar, int64_t now)
      : e_(e), k_(k), tick_(tick), bar_(bar), now_(now) {}

  std::vector<Bar> history(int n) const override;
  std::vector<Bar> history_of(std::string_view symbol, int n) const override;
  const Tick* tick() const override { return tick_; }
  std::string symbol() const override;
  std::vector<std::string> symbols() const override;
  int64_t now() const override;
  Position position() const override;
  Position position_of(std::string_view symbol) const override;
  std::vector<Order> working_orders() const override;
  double equity() const override;
  Expected<int64_t> enter(int dir, double stop, double target) override;
  Expected<int64_t> enter_limit(int dir, double limit_px, double stop, double target) override;
  Expected<int64_t> exit_part(double frac) override;
  Expected<int64_t> exit_all() override;
  Expected<int64_t> exit_qty(int dir, int qty) override;
  Status cancel(int64_t id) override;
  int cancel_all() override;
  void set_stops(double stop, double target) override;
  void signal(std::string_view message) override;
  void log(std::string_view message) override;
  double tick_size() const override;

 private:
  Expected<int64_t> submit(PendingOrder o);

  Engine& e_;
  int k_;
  const Tick* tick_;
  bool bar_;
  int64_t now_;
};

class Engine {
 public:
  Engine(Strategy& str, Config cfg) : cfg_(std::move(cfg)), str_(str), cash_(cfg_.init_equity) {
    spec_ = cfg_.spec.effective(cfg_.contract);
  }

  Expected<Result> run();
  void handle_tick(const Tick& t, int k);

  friend class CtxImpl;

  Config cfg_;
  Strategy& str_;
  Book book_;
  Position pos_{};
  double cash_ = 0.0;
  std::vector<Tick> tbuf_;
  int ti_ = 0;
  int tk_ = -1;
  std::vector<Tick> gbuf_;
  int gi_ = 0;
  int64_t gap_origin_ = 0;
  bool tail_done_ = false;
  int64_t last_tick_ts_ = 0;
  Tick last_tick_{};
  std::vector<DailyCross> tail_cross_;
  bool in_gap_ = false;
  std::vector<PendingOrder> pend_;
  std::string fatal_;
  int64_t tick_seq_ = 0;
  int64_t next_lot_id_ = 0;
  double cur_px_ = 0.0;
  int cur_day_ = 0;
  BookUse tick_use_{};
  bool bar_had_tick_ = false;
  int64_t next_ord_id_ = 0;

  std::vector<Trade> trades_;
  int seq_ = 0;
  double fees_ = 0.0;
  int rejected_ = 0;
  std::vector<double> equity_;
  std::vector<std::string> warns_;

  int tick_bar_ = 0;
  bool tick_loaded_ = false;
  std::vector<Tick> tick_cache_;
  Spec spec_;
  int64_t cur_ts_ = 0;

  int64_t bar_span() const { return cfg_.bar_seconds > 0 ? cfg_.bar_seconds : 60; }

  std::pair<int64_t, int64_t> clamp_range(int64_t from, int64_t to) const {
    if (cfg_.from > 0 && from < cfg_.from) from = cfg_.from;
    if (cfg_.to > 0 && to > cfg_.to) to = cfg_.to;
    return {from, to};
  }

  std::vector<Tick> ticks_of_range(int64_t from, int64_t to) {
    auto res = cfg_.feed->ticks(from, to);
    if (!res) {
      if (fatal_.empty()) {
        std::ostringstream ss;
        ss << "moon: tick feed @" << from << ": " << res.error();
        fatal_ = ss.str();
      }
      return {};
    }
    return res.value();
  }

  std::vector<Tick> ticks_of(int k) {
    if (tick_loaded_ && tick_bar_ == k) return tick_cache_;
    auto [from, to] = clamp_range(cfg_.bars[static_cast<size_t>(k)].start,
                                  cfg_.bars[static_cast<size_t>(k)].start + bar_span());
    std::vector<Tick> out;
    if (to > from) out = ticks_of_range(from, to);
    tick_bar_ = k;
    tick_loaded_ = true;
    tick_cache_ = out;
    return out;
  }

  bool next_tick(Tick& out, int& out_k);
  void close_bar(int k);
  int64_t tick_now(int64_t ts) const {
    if (!in_gap_) return 0;
    int64_t d = ts - gap_origin_;
    int64_t m = d % bar_span();
    if (m < 0) m += bar_span();
    return ts - m;
  }

  int64_t now_ts(int k) const {
    if (cur_ts_ > 0) return cur_ts_;
    if (k >= 0 && k < static_cast<int>(cfg_.bars.size())) return cfg_.bars[static_cast<size_t>(k)].start;
    return cfg_.bars.empty() ? 0 : cfg_.bars.back().start;
  }

  int day_of(int k) const {
    if (cur_day_ != 0) return cur_day_;
    if (k >= 0 && k < static_cast<int>(cfg_.bars.size()) &&
        cfg_.bars[static_cast<size_t>(k)].trading_day != 0) {
      return cfg_.bars[static_cast<size_t>(k)].trading_day;
    }
    return trading_day(now_ts(k));
  }

  double fee(double px, double lots, bool is_open, bool is_close_today) const {
    const Spec& s = spec_;
    double rate = s.fee_open;
    if (!is_open) {
      rate = s.fee_close;
      if (is_close_today) rate = s.fee_today;
    }
    double f = s.fee_by_money ? px * lots * rate / 10000.0 : lots * rate;
    return f * cfg_.fee_mult;
  }

  double equity_at(double px) const { return cash_ + book_.unrealized(px); }

  double mark_equity(int k) const {
    if (k < 0 || k >= static_cast<int>(cfg_.bars.size())) return cash_;
    return equity_at(cfg_.bars[static_cast<size_t>(k)].close);
  }

  double used_margin(double px) const {
    if (px <= 0.0) px = cur_px_;
    if (px <= 0.0) return 0.0;
    const double total = book_.lots(1) + book_.lots(-1);
    return spec_.margin_per_lot(px) * total;
  }

  double max_lots_by_margin(double px) const {
    const double mpl = spec_.margin_per_lot(px);
    if (mpl <= 0.0) return std::numeric_limits<double>::infinity();
    const double avail = equity_at(cur_px_) * cfg_.margin_cap_pct / 100.0 - used_margin(cur_px_);
    if (avail < mpl) return 0.0;
    return std::floor(avail / mpl);
  }

  double calc_lots(int /*k*/, double risk_px, double mkt_px, double mpl_px, double stop) const {
    const double risk = std::fabs(risk_px - stop);
    if (risk <= 0.0) return 0.0;
    double lots = std::numeric_limits<double>::infinity();
    if (cfg_.risk_money > 0.0) lots = std::floor(cfg_.risk_money / risk);
    if (cfg_.max_lots > 0.0) lots = std::min(lots, cfg_.max_lots);
    const double mpl = spec_.margin_per_lot(mpl_px);
    if (mpl > 0.0) {
      const double avail =
          equity_at(mkt_px) * cfg_.margin_cap_pct / 100.0 - used_margin(mkt_px);
      if (avail < mpl) return 0.0;
      lots = std::min(lots, std::floor(avail / mpl));
    }
    lots = std::floor(lots);
    if (lots < 1.0 || std::isinf(lots)) return 0.0;
    return lots;
  }

  void refresh_pos() { pos_ = book_.pos(); }

  double fill_dir(const Tick& t, int dir, double lots) {
    if (dir > 0) return eat_book_use(t.bids, lots, t.last, &tick_use_.bid);
    return eat_book_use(t.asks, lots, t.last, &tick_use_.ask);
  }

  std::tuple<double, double, bool> fill_price(const PendingOrder& o, const Tick& t, double lots,
                                              BookUse* use) {
    if (o.typ == OrderType::Limit) {
      if (!limit_touchable(o, t)) return {0.0, 0.0, false};
      return eat_limit_book(o, t, lots, use);
    }
    if (lots <= 0.0) return {t.last, 0.0, true};
    if (o.dir == Dir::Long) {
      return {eat_book_use(t.asks, lots, t.last, &use->ask), lots, true};
    }
    return {eat_book_use(t.bids, lots, t.last, &use->bid), lots, true};
  }

  bool do_enter(int k, double px, Dir dir, double stop, double target, double lots) {
    const double risk = std::fabs(px - stop);
    if (risk <= 0.0 || lots < 1.0) {
      ++rejected_;
      return false;
    }
    if ((dir == Dir::Long && stop >= px) || (dir == Dir::Short && stop <= px)) {
      ++rejected_;
      warns_.push_back("enter rejected: stop on wrong side of fill");
      return false;
    }
    if (target > 0.0 &&
        ((dir == Dir::Long && target <= px) || (dir == Dir::Short && target >= px))) {
      ++rejected_;
      warns_.push_back("enter rejected: target on wrong side of fill");
      return false;
    }
    const double fee_open = fee(px, lots, true, false);
    cash_ -= fee_open;
    fees_ += fee_open;
    ++next_lot_id_;
    Lot l;
    l.id = next_lot_id_;
    l.dir = dir_to_int(dir);
    l.lots = lots;
    l.entry_px = px;
    l.entry_ts = now_ts(k);
    l.born = tick_seq_;
    l.stop = stop;
    l.target = target;
    l.risk = risk;
    l.fee_open = fee_open;
    l.opened_day = day_of(k);
    book_.add(l);
    refresh_pos();
    return true;
  }

  void exec_orders(int k, const Tick& t) {
    std::vector<PendingOrder> keep;
    keep.reserve(pend_.size());
    for (auto& o : pend_) {
      FillResult r = fill_order(k, t, o);
      if (r == FillResult::Wait) keep.push_back(o);
    }
    pend_ = std::move(keep);
  }

  FillResult fill_order(int k, const Tick& t, PendingOrder& o) {
    if (o.kind == OrderKind::Open) {
      if (cfg_.flat_before > 0 && flat_window(static_cast<int64_t>(t.ts), spec_, cfg_.flat_before)) {
        warns_.push_back("order " + std::to_string(o.id) + " dropped: open blocked by flat window");
        return FillResult::Drop;
      }
    } else if (book_.empty()) {
      return FillResult::Drop;
    }

    if (o.kind == OrderKind::Close) {
      if (o.qty > 0.0) {
        const int dir = dir_to_int(o.dir);
        if (dir != 1 && dir != -1) return FillResult::Drop;
        const double n = std::floor(std::min(o.qty, book_.lots(dir)) + 1e-9);
        if (n < 1.0) return FillResult::Drop;
        close_lots(k, t, dir, n, ExitReason::Signal);
        return FillResult::Done;
      }
      bool done = false;
      for (int dir : {1, -1}) {
        const double n = part_lots(dir, o.frac);
        if (n >= 1.0) {
          close_lots(k, t, dir, n, ExitReason::Signal);
          done = true;
        }
      }
      if (!done) return FillResult::Drop;
      return FillResult::Done;
    }

    if (o.typ == OrderType::Limit && !limit_touchable(o, t)) return FillResult::Wait;

    if (o.total <= 0.0 && o.kind == OrderKind::Open && o.typ == OrderType::Limit) {
      double mkt = t.last;
      if (o.dir == Dir::Long && t.asks[0].px > 0.0)
        mkt = t.asks[0].px;
      else if (o.dir == Dir::Short && t.bids[0].px > 0.0)
        mkt = t.bids[0].px;
      o.total = calc_lots(k, o.limit, mkt, o.limit, o.stop);
      if (o.total < 1.0) {
        ++rejected_;
        return FillResult::Drop;
      }
    }

    double lots = 0.0, px = 0.0, filled = 0.0;
    BookUse saved_use{};
    bool ok = false;
    if (o.typ == OrderType::Limit) {
      if (o.total < 1.0) {
        ++rejected_;
        return FillResult::Drop;
      }
      lots = o.total;
      double mpl_px = t.last;
      if (o.limit > mpl_px) mpl_px = o.limit;
      if (o.dir == Dir::Short && t.bids[0].px > mpl_px) mpl_px = t.bids[0].px;
      const double cap = max_lots_by_margin(mpl_px);
      if (lots > cap) {
        if (cap < 1.0) return FillResult::Wait;
        lots = cap;
      }
      saved_use = tick_use_;
      auto [p, f, good] = fill_price(o, t, lots, &tick_use_);
      px = p;
      filled = f;
      ok = good;
      if (!ok || px <= 0.0 || filled < 1.0) return FillResult::Wait;
    } else {
      double est_px = t.last;
      if (o.dir == Dir::Long && t.asks[0].px > 0.0)
        est_px = t.asks[0].px;
      else if (o.dir == Dir::Short && t.bids[0].px > 0.0)
        est_px = t.bids[0].px;
      for (int iter = 0; iter < 2; ++iter) {
        BookUse probe = tick_use_;
        lots = calc_lots(k, est_px, est_px, est_px, o.stop);
        if (lots < 1.0) {
          ++rejected_;
          return FillResult::Drop;
        }
        auto [p, f, good] = fill_price(o, t, lots, &probe);
        px = p;
        filled = f;
        ok = good;
        if (!ok || px <= 0.0) return FillResult::Wait;
        if (std::fabs(px - est_px) < 1e-9) break;
        est_px = px;
      }
      saved_use = tick_use_;
      auto [p, f, good] = fill_price(o, t, lots, &tick_use_);
      px = p;
      filled = f;
      ok = good;
      if (!ok || px <= 0.0 || filled < 1.0) return FillResult::Wait;
    }
    lots = filled;

    if (!do_enter(k, px, o.dir, o.stop, o.target, lots)) {
      tick_use_ = saved_use;
      return FillResult::Drop;
    }
    if (lots + 1e-9 < o.total) {
      o.total -= lots;
      return FillResult::Wait;
    }
    return FillResult::Done;
  }

  void check_exit_tick(int k, const Tick& t) {
    if (book_.empty()) return;
    if (cfg_.flat_before > 0 && flat_window(cur_ts_, spec_, cfg_.flat_before)) {
      close_all(k, t, ExitReason::Flat);
      return;
    }
    exit_stops(k, t);
    exit_targets(k, t);
  }

  void exit_stops(int k, const Tick& t) {
    int n = 0;
    for (int dir : {1, -1}) {
      auto& s = book_.slice(dir);
      std::vector<Lot> kept;
      kept.reserve(s.size());
      for (const Lot& l : s) {
        if (l.born == tick_seq_) {
          kept.push_back(l);
          continue;
        }
        if (stop_hit_for(l, t.last)) {
          book_trade(k, t, l, fill_dir(t, dir, l.lots), ExitReason::Stop);
          ++n;
          continue;
        }
        kept.push_back(l);
      }
      s = std::move(kept);
    }
    if (n > 0) refresh_pos();
  }

  double target_lots_of(const Lot& l) const {
    const double frac = cfg_.target_frac;
    if (frac <= 0.0 || frac >= 1.0 - 1e-9) return l.lots;
    const double n = std::floor(l.lots * frac + 1e-9);
    if (n < 1.0 || n > l.lots) return l.lots;
    return n;
  }

  void exit_targets(int k, const Tick& t) {
    int n = 0;
    for (int dir : {1, -1}) {
      auto& s = book_.slice(dir);
      for (size_t i = 0; i < s.size(); ++i) {
        Lot& l = s[i];
        if (l.born == tick_seq_ || !target_hit_for(l, t.last)) continue;
        const double want = target_lots_of(l);
        if (want >= l.lots - 1e-9) {
          book_trade(k, t, l, l.target, ExitReason::Target);
          s.erase(s.begin() + static_cast<std::ptrdiff_t>(i));
          --i;
          ++n;
          continue;
        }
        Lot part = l;
        part.lots = want;
        part.fee_open = l.fee_open * (want / l.lots);
        book_trade(k, t, part, l.target, ExitReason::Target);
        l.lots -= want;
        l.fee_open -= part.fee_open;
        l.target = 0.0;
        ++n;
      }
    }
    if (n > 0) refresh_pos();
  }

  bool bar_touches_flat(int k) const {
    const Bar& b = cfg_.bars[static_cast<size_t>(k)];
    const int64_t span = bar_span();
    for (int64_t t = b.start; t < b.start + span; t += 60) {
      if (flat_window(t, spec_, cfg_.flat_before)) return true;
    }
    return false;
  }

  void exit_on_bar_gap(int k) {
    const Bar& b = cfg_.bars[static_cast<size_t>(k)];
    if (!valid_ohlc(b)) {
      std::ostringstream ss;
      ss << "bar " << b.start << " 无 tick 且 OHLC 非法，跳过缺口兜底出场";
      warns_.push_back(ss.str());
      return;
    }
    cur_ts_ = b.start + bar_span();
    cur_px_ = b.close;

    if (cfg_.flat_before > 0 && bar_touches_flat(k)) {
      Tick gap_close;
      gap_close.last = b.close;
      close_all(k, gap_close, ExitReason::Flat);
      warns_.push_back("bar " + std::to_string(b.start) + " 无 tick，强平回退到 bar 收盘价");
      return;
    }

    for (int dir : {1, -1}) {
      auto& s = book_.slice(dir);
      std::vector<Lot> kept;
      kept.reserve(s.size());
      for (const Lot& l : s) {
        const bool hit = (dir > 0 && l.stop > 0.0 && b.low <= l.stop) ||
                         (dir < 0 && l.stop > 0.0 && b.high >= l.stop);
        if (!hit) {
          kept.push_back(l);
          continue;
        }
        double px = l.stop;
        if (dir > 0)
          px = std::min(b.open, l.stop);
        else
          px = std::max(b.open, l.stop);
        Tick tk;
        tk.last = px;
        book_trade(k, tk, l, px, ExitReason::Stop);
      }
      s = std::move(kept);
    }
    refresh_pos();

    for (int dir : {1, -1}) {
      auto& s = book_.slice(dir);
      for (size_t i = 0; i < s.size(); ++i) {
        Lot& l = s[i];
        if (l.target <= 0.0) continue;
        const bool hit = (dir > 0 && b.high >= l.target) || (dir < 0 && b.low <= l.target);
        if (!hit) continue;
        const double want = target_lots_of(l);
        Tick tk;
        tk.last = l.target;
        if (want >= l.lots - 1e-9) {
          book_trade(k, tk, l, l.target, ExitReason::Target);
          s.erase(s.begin() + static_cast<std::ptrdiff_t>(i));
          --i;
          continue;
        }
        Lot part = l;
        part.lots = want;
        part.fee_open = l.fee_open * (want / l.lots);
        book_trade(k, tk, part, l.target, ExitReason::Target);
        l.lots -= want;
        l.fee_open -= part.fee_open;
        l.target = 0.0;
      }
    }
    refresh_pos();
    warns_.push_back("bar " + std::to_string(b.start) + " 无 tick，出场判定回退到 bar 高低价");
  }

  void close_all(int k, const Tick& t, ExitReason reason) {
    for (int dir : {1, -1}) close_lots(k, t, dir, book_.lots(dir), reason);
  }

  void close_lots(int k, const Tick& t, int dir, double lots, ExitReason reason) {
    lots = std::floor(lots + 1e-9);
    if (lots < 1.0) return;
    for (const Lot& l : book_.take(dir, lots)) {
      book_trade(k, t, l, fill_dir(t, dir, l.lots), reason);
    }
    refresh_pos();
  }

  double part_lots(int dir, double frac) const {
    const double total = book_.lots(dir);
    if (frac >= 1.0 - 1e-9) return total;
    if (frac <= 0.0 || total < 1.0) return 0.0;
    double n = std::floor(total * frac + 1e-9);
    if (n < 1.0) n = 1.0;
    if (n > total) n = total;
    return n;
  }

  void book_trade(int k, [[maybe_unused]] const Tick& t, const Lot& l, double px, ExitReason reason) {
    const double leg_fee = fee(px, l.lots, false, day_of(k) == l.opened_day);
    cash_ += (px - l.entry_px) * static_cast<double>(l.dir) * l.lots - leg_fee;
    fees_ += leg_fee;
    ++seq_;
    double r = 0.0;
    if (l.risk > 1e-12) r = (px - l.entry_px) / l.risk * static_cast<double>(l.dir);
    Trade tr;
    tr.tag = cfg_.tag;
    tr.symbol = spec_.code;
    tr.seq = seq_;
    tr.dir = static_cast<Dir>(l.dir);
    tr.entry_ts = l.entry_ts;
    tr.exit_ts = now_ts(k);
    tr.open_id = l.id;
    tr.entry_px = l.entry_px;
    tr.exit_px = px;
    tr.lots = l.lots;
    tr.stop_px = l.stop;
    tr.risk = l.risk;
    tr.r = r;
    tr.fees = leg_fee + l.fee_open;
    tr.reason = reason;
    trades_.push_back(std::move(tr));
  }

  int64_t tick_size() const { return 0; }
};

// ------------------------- CtxImpl -------------------------

std::vector<Bar> CtxImpl::history(int n) const {
  if (n <= 0) return {};
  int hi = k_;
  if (!bar_) hi = k_ - 1;
  if (hi < 0) return {};
  if (hi >= static_cast<int>(e_.cfg_.bars.size())) {
    hi = static_cast<int>(e_.cfg_.bars.size()) - 1;
  }
  if (hi < 0) return {};
  int lo = hi - n + 1;
  if (lo < 0) lo = 0;
  std::vector<Bar> out(e_.cfg_.bars.begin() + lo, e_.cfg_.bars.begin() + hi + 1);
  return out;
}

std::vector<Bar> CtxImpl::history_of(std::string_view symbol, int n) const {
  if (!equal_fold_trim(symbol, e_.spec_.code)) return {};
  return history(n);
}

std::string CtxImpl::symbol() const { return e_.spec_.code; }

std::vector<std::string> CtxImpl::symbols() const { return {e_.spec_.code}; }

int64_t CtxImpl::now() const {
  if (now_ > 0) return now_;
  if (k_ >= 0 && k_ < static_cast<int>(e_.cfg_.bars.size())) {
    return e_.cfg_.bars[static_cast<size_t>(k_)].start;
  }
  return e_.cur_ts_;
}

Position CtxImpl::position() const { return e_.pos_; }

Position CtxImpl::position_of(std::string_view symbol) const {
  if (!equal_fold_trim(symbol, e_.spec_.code)) return Position{};
  return e_.pos_;
}

std::vector<Order> CtxImpl::working_orders() const {
  std::vector<Order> out;
  out.reserve(e_.pend_.size());
  for (const auto& o : e_.pend_) {
    Order view;
    view.id = o.id;
    view.symbol = e_.spec_.code;
    view.dir = o.dir;
    view.close = o.kind == OrderKind::Close;
    view.price = o.typ == OrderType::Limit ? o.limit : 0.0;
    view.qty = static_cast<int>(o.qty);
    if (o.total > 0.0) view.qty = static_cast<int>(o.total);
    view.stop = o.stop;
    view.target = o.target;
    view.status = std::string(kOrderWorking);
    out.push_back(std::move(view));
  }
  return out;
}

double CtxImpl::equity() const {
  if (tick_ != nullptr) return e_.equity_at(tick_->last);
  return e_.mark_equity(k_);
}

Expected<int64_t> CtxImpl::submit(PendingOrder o) {
  if (o.kind == OrderKind::Open) {
    if (o.stop <= 0.0) {
      return Expected<int64_t>::failure("moon: stop required (need it to size the position)");
    }
    double px = 0.0;
    if (tick_ != nullptr) {
      px = tick_->last;
    } else if (k_ >= 0 && k_ < static_cast<int>(e_.cfg_.bars.size())) {
      px = e_.cfg_.bars[static_cast<size_t>(k_)].close;
    } else if (!e_.cfg_.bars.empty()) {
      px = e_.cfg_.bars.back().close;
    }
    if (o.typ == OrderType::Limit) px = o.limit;
    if (o.dir == Dir::Long && o.stop >= px) {
      std::ostringstream ss;
      ss << "moon: long stop " << o.stop << " must be below price " << px;
      return Expected<int64_t>::failure(ss.str());
    }
    if (o.dir == Dir::Short && o.stop <= px) {
      std::ostringstream ss;
      ss << "moon: short stop " << o.stop << " must be above price " << px;
      return Expected<int64_t>::failure(ss.str());
    }
    if (o.target > 0.0 &&
        ((o.dir == Dir::Long && o.target <= px) || (o.dir == Dir::Short && o.target >= px))) {
      std::ostringstream ss;
      ss << "moon: target " << o.target << " on wrong side of price " << px;
      return Expected<int64_t>::failure(ss.str());
    }
  }
  if (static_cast<int>(e_.pend_.size()) >= kMaxPendingOrders) {
    return Expected<int64_t>::failure("moon: 待成交委托超过 " +
                                      std::to_string(kMaxPendingOrders) + " 张");
  }
  ++e_.next_ord_id_;
  o.id = e_.next_ord_id_;
  e_.pend_.push_back(o);
  return o.id;
}

Expected<int64_t> CtxImpl::enter(int dir, double stop, double target) {
  if (dir != 1 && dir != -1) {
    return Expected<int64_t>::failure("moon: bad dir " + std::to_string(dir));
  }
  PendingOrder o;
  o.kind = OrderKind::Open;
  o.dir = static_cast<Dir>(dir);
  o.typ = OrderType::Market;
  o.stop = stop;
  o.target = target;
  return submit(o);
}

Expected<int64_t> CtxImpl::enter_limit(int dir, double limit_px, double stop, double target) {
  if (dir != 1 && dir != -1) {
    return Expected<int64_t>::failure("moon: bad dir " + std::to_string(dir));
  }
  if (limit_px <= 0.0) return Expected<int64_t>::failure("moon: limit price required");
  PendingOrder o;
  o.kind = OrderKind::Open;
  o.dir = static_cast<Dir>(dir);
  o.typ = OrderType::Limit;
  o.limit = limit_px;
  o.stop = stop;
  o.target = target;
  return submit(o);
}

Expected<int64_t> CtxImpl::exit_part(double frac) {
  if (frac <= 0.0 || frac > 1.0) {
    return Expected<int64_t>::failure("moon: frac must be in (0,1]");
  }
  PendingOrder o;
  o.kind = OrderKind::Close;
  o.typ = OrderType::Market;
  o.frac = frac;
  return submit(o);
}

Expected<int64_t> CtxImpl::exit_all() {
  PendingOrder o;
  o.kind = OrderKind::Close;
  o.typ = OrderType::Market;
  o.frac = 1.0;
  return submit(o);
}

Expected<int64_t> CtxImpl::exit_qty(int dir, int qty) {
  if (dir != 1 && dir != -1) {
    return Expected<int64_t>::failure("moon: bad dir " + std::to_string(dir));
  }
  if (qty <= 0) return Expected<int64_t>::failure("moon: qty must be > 0");
  PendingOrder o;
  o.kind = OrderKind::Close;
  o.dir = static_cast<Dir>(dir);
  o.typ = OrderType::Market;
  o.qty = static_cast<double>(qty);
  return submit(o);
}

Status CtxImpl::cancel(int64_t id) {
  auto& p = e_.pend_;
  for (auto it = p.begin(); it != p.end(); ++it) {
    if (it->id == id) {
      p.erase(it);
      return Status::ok();
    }
  }
  return Status::error("moon: order " + std::to_string(id) + " not pending");
}

int CtxImpl::cancel_all() {
  const int n = static_cast<int>(e_.pend_.size());
  e_.pend_.clear();
  return n;
}

void CtxImpl::set_stops(double stop, double target) {
  for (int dir : {1, -1}) {
    auto& s = e_.book_.slice(dir);
    for (auto& l : s) {
      l.stop = stop;
      l.target = target;
    }
  }
}

void CtxImpl::signal(std::string_view message) {
  if (!e_.cfg_.verbose) return;
  std::cout << "[signal] " << message << "\n";
}

void CtxImpl::log(std::string_view message) {
  if (!e_.cfg_.verbose) return;
  std::cout << message << "\n";
}

double CtxImpl::tick_size() const { return e_.cfg_.tick_size; }

// ------------------------- Engine core -------------------------

bool Engine::next_tick(Tick& out, int& out_k) {
  for (;;) {
    if (!fatal_.empty()) return false;
    if (gi_ < static_cast<int>(gbuf_.size())) {
      out = gbuf_[static_cast<size_t>(gi_++)];
      in_gap_ = true;
      out_k = tk_;
      return true;
    }
    in_gap_ = false;
    if (ti_ < static_cast<int>(tbuf_.size())) {
      out = tbuf_[static_cast<size_t>(ti_++)];
      out_k = tk_;
      return true;
    }
    if (tk_ >= 0 && tk_ < static_cast<int>(cfg_.bars.size())) close_bar(tk_);
    ++tk_;
    if (tk_ >= static_cast<int>(cfg_.bars.size())) {
      if (!tail_done_) {
        tail_done_ = true;
        if (fatal_.empty() && cfg_.to > 0) {
          const int64_t origin = cfg_.bars.back().start + bar_span();
          auto [from, to] = clamp_range(origin, cfg_.to);
          if (to > from) {
            gbuf_ = ticks_of_range(from, to);
            gi_ = 0;
            gap_origin_ = origin;
            continue;
          }
        }
      }
      return false;
    }
    tbuf_ = ticks_of(static_cast<int>(tk_));
    ti_ = 0;
    gbuf_.clear();
    gi_ = 0;
    if (fatal_.empty()) {
      if (tk_ > 0) {
        const int64_t origin = cfg_.bars[static_cast<size_t>(tk_ - 1)].start + bar_span();
        auto [from, to] = clamp_range(origin, cfg_.bars[static_cast<size_t>(tk_)].start);
        if (to > from) {
          gbuf_ = ticks_of_range(from, to);
          gap_origin_ = origin;
        }
      } else if (cfg_.from > 0) {
        auto [from, to] = clamp_range(cfg_.from, cfg_.bars[0].start);
        if (to > from) {
          gbuf_ = ticks_of_range(from, to);
          gap_origin_ = cfg_.bars[0].start;
        }
      }
    }
  }
}

void Engine::handle_tick(const Tick& t, int k) {
  if (cur_day_ != 0) {
    int d = 0;
    if (!t.trading_day.empty()) d = parse_trading_day(t.trading_day);
    if (d == 0) d = trading_day(static_cast<int64_t>(t.ts));
    if (d != cur_day_ && cur_px_ > 0.0) {
      if (k >= static_cast<int>(cfg_.bars.size())) {
        tail_cross_.push_back(DailyCross{cur_day_, equity_at(cur_px_)});
      }
    }
  }
  cur_ts_ = static_cast<int64_t>(t.ts);
  cur_px_ = t.last;
  if (!t.trading_day.empty()) cur_day_ = parse_trading_day(t.trading_day);
  if (cur_day_ == 0) cur_day_ = trading_day(static_cast<int64_t>(t.ts));
  if (!in_gap_) bar_had_tick_ = true;
  tick_use_ = BookUse{};
  ++tick_seq_;
  exec_orders(k, t);
  check_exit_tick(k, t);
  const int64_t cb_now = tick_now(static_cast<int64_t>(t.ts));
  CtxImpl ctx(*this, k, &t, false, cb_now);
  str_.on_tick(ctx);
  last_tick_ts_ = static_cast<int64_t>(t.ts);
  last_tick_ = t;
  cur_ts_ = 0;
}

void Engine::close_bar(int k) {
  cur_ts_ = 0;
  cur_day_ = 0;
  cur_px_ = cfg_.bars[static_cast<size_t>(k)].close;
  if (!bar_had_tick_ && !book_.empty()) exit_on_bar_gap(k);
  bar_had_tick_ = false;
  equity_[static_cast<size_t>(k)] = mark_equity(k);
  CtxImpl ctx(*this, k, nullptr, true, 0);
  str_.on_bar(ctx);
}

Expected<Result> Engine::run() {
  equity_.assign(cfg_.bars.size(), 0.0);
  if (cfg_.bar_seconds <= 0) {
    warns_.push_back(
        "BarSeconds<=0：tick 窗口按 60s 回落；若 bar 周期不是 1m，行情窗口与 bar 错位，结果不可信");
  }
  for (;;) {
    Tick t;
    int k = 0;
    const bool ok = next_tick(t, k);
    if (!fatal_.empty()) return Expected<Result>::failure(fatal_);
    if (!ok) break;
    handle_tick(t, k);
  }
  const int last = static_cast<int>(cfg_.bars.size()) - 1;
  cur_ts_ = cfg_.bars[static_cast<size_t>(last)].start + bar_span();
  if (cfg_.to > 0) {
    cur_ts_ = cfg_.to;
  } else if (last_tick_ts_ > cur_ts_) {
    cur_ts_ = last_tick_ts_;
  }
  if (cur_px_ <= 0.0) cur_px_ = cfg_.bars[static_cast<size_t>(last)].close;

  Tick close_tick;
  close_tick.last = cur_px_;
  if (last_tick_.last > 0.0 && last_tick_ts_ >= cfg_.bars[static_cast<size_t>(last)].start) {
    close_tick = last_tick_;
  }
  if (!book_.empty()) close_all(last, close_tick, ExitReason::End);

  const double last_bar_eq = equity_.back();
  equity_.back() = mark_equity(last);

  const double mdd = max_drawdown(cfg_.init_equity, equity_);
  DailyReturnsEnd end;
  end.crosses = tail_cross_;
  end.last_bar_equity = last_bar_eq;
  if (cur_day_ != 0) end.day = cur_day_;
  const std::vector<double> daily = daily_returns(cfg_.bars, equity_, cfg_.init_equity, end);

  if (cfg_.verbose) {
    std::cout << "DBG run: bars=" << cfg_.bars.size() << " ticks=" << tick_seq_
              << " rejected=" << rejected_ << " trades=" << trades_.size()
              << " pend=" << pend_.size() << "\n";
  }

  Result res;
  res.trades = std::move(trades_);
  res.equity = std::move(equity_);
  res.init_equity = cfg_.init_equity;
  res.end_equity = mark_equity(last);
  res.fees = fees_;
  res.bars = static_cast<int>(cfg_.bars.size());
  res.rejected = rejected_;
  res.max_dd = mdd;
  res.risk = calc_risk(daily, mdd);
  res.warnings = std::move(warns_);
  res.symbols = {spec_.code};
  return res;
}

}  // namespace

Expected<Result> run(Strategy& strategy, Config cfg) {
  if (cfg.bars.empty()) return Expected<Result>::failure("moon: empty bars");
  if (cfg.init_equity <= 0.0) return Expected<Result>::failure("moon: InitEquity must be > 0");
  if (cfg.risk_money <= 0.0 && cfg.max_lots <= 0.0) {
    return Expected<Result>::failure("moon: need RiskMoney or MaxLots");
  }
  if (cfg.margin_cap_pct <= 0.0) cfg.margin_cap_pct = 40.0;
  if (cfg.fee_mult <= 0.0) cfg.fee_mult = 1.0;
  if (cfg.spec.code.empty()) return Expected<Result>::failure("moon: Spec.Code required");
  if (cfg.feed == nullptr) {
    return Expected<Result>::failure("moon: 必须提供 tick 数据源（本框架是 tick 级框架）");
  }
  Status st = cfg.spec.validate();
  if (!st.is_ok()) return Expected<Result>::failure("moon: " + st.message);

  Engine engine(strategy, std::move(cfg));
  return engine.run();
}

}  // namespace moon
