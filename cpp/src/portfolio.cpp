#include "moon/portfolio.hpp"

#include <algorithm>
#include <cctype>
#include <cmath>
#include <iostream>
#include <limits>
#include <map>
#include <memory>
#include <optional>
#include <sstream>
#include <tuple>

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
    double n = 0.0;
    for (const auto& l : slice(dir)) n += l.lots;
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
    const double avail = lv.vol - used[static_cast<size_t>(i)];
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

std::string lower_trim(std::string_view s) {
  size_t b = 0, e = s.size();
  while (b < e && std::isspace(static_cast<unsigned char>(s[b]))) ++b;
  while (e > b && std::isspace(static_cast<unsigned char>(s[e - 1]))) --e;
  std::string out;
  out.reserve(e - b);
  for (size_t i = b; i < e; ++i) {
    out.push_back(static_cast<char>(std::tolower(static_cast<unsigned char>(s[i]))));
  }
  return out;
}

int tick_day(const Tick& t) {
  if (!t.trading_day.empty()) {
    int d = parse_trading_day(t.trading_day);
    if (d != 0) return d;
  }
  return trading_day(static_cast<int64_t>(t.ts));
}

int bar_day(const Bar& b) {
  if (b.trading_day != 0) return b.trading_day;
  return trading_day(b.start);
}

struct PEvent {
  double ts = 0.0;
  bool is_close = false;
  int bar_k = 0;
  Tick tick;
  bool gap = false;
};

struct EqSample {
  int64_t ts = 0;
  int day = 0;
  double eq = 0.0;
};

struct PSym;
class PortfolioEngine;

class PortfolioCtx final : public Context {
 public:
  PortfolioCtx(PortfolioEngine& e, PSym& sym, int k, const Tick* tick, bool bar, int64_t now)
      : e_(e), sym_(sym), k_(k), tick_(tick), bar_(bar), now_(now) {}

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
  Expected<int64_t> submit(PSym& s, PendingOrder o);

  PortfolioEngine& e_;
  PSym& sym_;
  int k_;
  const Tick* tick_;
  bool bar_;
  int64_t now_;
};

struct PSym {
  std::string code;
  Spec spec;
  std::vector<Bar> bars;
  TickFeed* feed = nullptr;
  double tick_size = 0.0;

  int k = -1;
  bool bar_closed = false;
  int closed_k = -1;
  std::vector<Tick> tbuf;
  int ti = 0;
  std::vector<Tick> gbuf;
  int gi = 0;
  int64_t gap_origin = 0;
  bool tail_done = false;
  std::optional<PEvent> pending;

  Book book;
  Position pos{};
  std::vector<PendingOrder> pend;

  double cur_px = 0.0;
  Tick last_tick{};
  int64_t last_tick_ts = 0;
  BookUse tick_use{};
  bool bar_had_tick = false;
  int64_t tick_seq = 0;
  int day = 0;

  void refresh_pos() { pos = book.pos(); }
};

class PortfolioEngine {
 public:
  explicit PortfolioEngine(PortfolioConfig cfg) : cfg_(std::move(cfg)) {}

  Expected<Result> run(Strategy& str);
  friend class PortfolioCtx;

  PortfolioConfig cfg_;
  Strategy* str_ = nullptr;
  int64_t span_ = 60;
  std::vector<std::unique_ptr<PSym>> syms_;
  std::vector<std::string> codes_;
  std::map<std::string, PSym*> index_;

  double cash_ = 0.0;
  double fees_ = 0.0;
  std::vector<Trade> trades_;
  int seq_ = 0;
  int rejected_ = 0;
  std::vector<EqSample> samples_;
  std::vector<std::string> warns_;
  int64_t next_lot_id_ = 0;
  int64_t next_ord_id_ = 0;
  std::string fatal_;
  int64_t cur_ts_ = 0;
  int axis_day_ = 0;

  PSym* lookup(std::string_view code) {
    auto it = index_.find(lower_trim(code));
    return it == index_.end() ? nullptr : it->second;
  }

  std::pair<int64_t, int64_t> clamp_range(int64_t from, int64_t to) const {
    if (cfg_.from > 0 && from < cfg_.from) from = cfg_.from;
    if (cfg_.to > 0 && to > cfg_.to) to = cfg_.to;
    return {from, to};
  }

  std::vector<Tick> ticks_of_range(PSym& s, int64_t from, int64_t to) {
    auto res = s.feed->ticks(from, to);
    if (!res) {
      if (fatal_.empty()) {
        std::ostringstream ss;
        ss << "moon: " << s.code << " tick feed @" << from << ": " << res.error();
        fatal_ = ss.str();
      }
      return {};
    }
    return res.value();
  }

  std::vector<Tick> ticks_of(PSym& s, int k) {
    auto [from, to] = clamp_range(s.bars[static_cast<size_t>(k)].start,
                                  s.bars[static_cast<size_t>(k)].start + span_);
    if (to <= from) return {};
    return ticks_of_range(s, from, to);
  }

  void sample(int day, double ts, double eq) {
    int d = day;
    if (d <= 0) d = trading_day(static_cast<int64_t>(ts));
    samples_.push_back(EqSample{static_cast<int64_t>(ts), d, eq});
  }

  double mark_equity_for(PSym* cur, double px) const {
    double total = cash_;
    for (const auto& sp : syms_) {
      const PSym& x = *sp;
      double q = x.cur_px;
      if (&x == cur && px > 0.0) q = px;
      if (q <= 0.0) continue;
      total += x.book.unrealized(q);
    }
    return total;
  }

  double mark_equity() const { return mark_equity_for(nullptr, 0.0); }

  double used_margin_for(PSym* cur, double px) const {
    double total = 0.0;
    for (const auto& sp : syms_) {
      const PSym& x = *sp;
      double q = x.cur_px;
      if (&x == cur && px > 0.0) q = px;
      if (q <= 0.0) continue;
      total += x.spec.margin_per_lot(q) * (x.book.lots(1) + x.book.lots(-1));
    }
    return total;
  }

  double used_margin() const { return used_margin_for(nullptr, 0.0); }

  void advance_axis_day(int d, double ts) {
    if (d <= 0) d = trading_day(static_cast<int64_t>(ts));
    if (axis_day_ == 0) {
      axis_day_ = d;
      return;
    }
    if (d > axis_day_) {
      sample(axis_day_, ts, mark_equity());
      axis_day_ = d;
    }
  }

  double fee(const Spec& spec, double px, double lots, bool is_open, bool is_close_today) const {
    double rate = spec.fee_open;
    if (!is_open) {
      rate = spec.fee_close;
      if (is_close_today) rate = spec.fee_today;
    }
    double f = spec.fee_by_money ? px * lots * rate / 10000.0 : lots * rate;
    return f * cfg_.fee_mult;
  }

  double calc_lots(PSym& s, double risk_px, double mkt_px, double mpl_px, double stop) const {
    const double risk = std::fabs(risk_px - stop);
    if (risk <= 0.0) return 0.0;
    double lots = std::numeric_limits<double>::infinity();
    if (cfg_.risk_money > 0.0) lots = std::floor(cfg_.risk_money / risk);
    if (cfg_.max_lots > 0.0) lots = std::min(lots, cfg_.max_lots);
    const double mpl = s.spec.margin_per_lot(mpl_px);
    if (mpl > 0.0) {
      const double avail =
          mark_equity_for(&s, mkt_px) * cfg_.margin_cap_pct / 100.0 - used_margin_for(&s, mkt_px);
      if (avail < mpl) return 0.0;
      lots = std::min(lots, std::floor(avail / mpl));
    }
    lots = std::floor(lots);
    if (lots < 1.0 || std::isinf(lots)) return 0.0;
    return lots;
  }

  double max_lots_by_margin(PSym& s, double px) const {
    const double mpl = s.spec.margin_per_lot(px);
    if (mpl <= 0.0) return std::numeric_limits<double>::infinity();
    const double avail = mark_equity() * cfg_.margin_cap_pct / 100.0 - used_margin();
    if (avail < mpl) return 0.0;
    return std::floor(avail / mpl);
  }

  int64_t now_ts(PSym& s) const {
    if (cur_ts_ > 0) return cur_ts_;
    if (s.k >= 0 && s.k < static_cast<int>(s.bars.size())) {
      return s.bars[static_cast<size_t>(s.k)].start;
    }
    if (!s.bars.empty()) return s.bars.back().start;
    return 0;
  }

  int day_now(PSym& s) const {
    if (s.day != 0) return s.day;
    if (s.k >= 0 && s.k < static_cast<int>(s.bars.size()) &&
        s.bars[static_cast<size_t>(s.k)].trading_day != 0) {
      return s.bars[static_cast<size_t>(s.k)].trading_day;
    }
    return trading_day(now_ts(s));
  }

  double fill_dir(PSym& s, const Tick& t, int dir, double lots) {
    if (dir > 0) return eat_book_use(t.bids, lots, t.last, &s.tick_use.bid);
    return eat_book_use(t.asks, lots, t.last, &s.tick_use.ask);
  }

  std::tuple<double, double, bool> fill_price(PSym& /*s*/, const PendingOrder& o, const Tick& t,
                                              double lots, BookUse* use) {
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

  double target_lots_of(const Lot& l) const {
    const double frac = cfg_.target_frac;
    if (frac <= 0.0 || frac >= 1.0 - 1e-9) return l.lots;
    const double n = std::floor(l.lots * frac + 1e-9);
    if (n < 1.0 || n > l.lots) return l.lots;
    return n;
  }

  double part_lots(PSym& s, int dir, double frac) const {
    const double total = s.book.lots(dir);
    if (frac >= 1.0 - 1e-9) return total;
    if (frac <= 0.0 || total < 1.0) return 0.0;
    double n = std::floor(total * frac + 1e-9);
    if (n < 1.0) n = 1.0;
    if (n > total) n = total;
    return n;
  }

  bool do_enter(PSym& s, double px, Dir dir, double stop, double target, double lots) {
    const double risk = std::fabs(px - stop);
    if (risk <= 0.0 || lots < 1.0) {
      ++rejected_;
      return false;
    }
    if ((dir == Dir::Long && stop >= px) || (dir == Dir::Short && stop <= px)) {
      ++rejected_;
      warns_.push_back(s.code + ": enter rejected: stop on wrong side of fill");
      return false;
    }
    if (target > 0.0 &&
        ((dir == Dir::Long && target <= px) || (dir == Dir::Short && target >= px))) {
      ++rejected_;
      warns_.push_back(s.code + ": enter rejected: target on wrong side of fill");
      return false;
    }
    const double f = fee(s.spec, px, lots, true, false);
    cash_ -= f;
    fees_ += f;
    ++next_lot_id_;
    Lot l;
    l.id = next_lot_id_;
    l.dir = dir_to_int(dir);
    l.lots = lots;
    l.entry_px = px;
    l.entry_ts = now_ts(s);
    l.born = s.tick_seq;
    l.stop = stop;
    l.target = target;
    l.risk = risk;
    l.fee_open = f;
    l.opened_day = day_now(s);
    s.book.add(l);
    s.refresh_pos();
    return true;
  }

  void exec_orders(PSym& s, const Tick& t) {
    std::vector<PendingOrder> keep;
    keep.reserve(s.pend.size());
    for (auto& o : s.pend) {
      FillResult r = fill_order(s, t, o);
      if (r == FillResult::Wait) keep.push_back(o);
    }
    s.pend = std::move(keep);
  }

  FillResult fill_order(PSym& s, const Tick& t, PendingOrder& o) {
    if (o.kind == OrderKind::Open) {
      if (cfg_.flat_before > 0 &&
          flat_window(static_cast<int64_t>(t.ts), s.spec, cfg_.flat_before)) {
        warns_.push_back(s.code + ": order " + std::to_string(o.id) +
                         " dropped: open blocked by flat window");
        return FillResult::Drop;
      }
    } else if (s.book.empty()) {
      return FillResult::Drop;
    }

    if (o.kind == OrderKind::Close) {
      if (o.qty > 0.0) {
        const int dir = dir_to_int(o.dir);
        if (dir != 1 && dir != -1) return FillResult::Drop;
        const double n = std::floor(std::min(o.qty, s.book.lots(dir)) + 1e-9);
        if (n < 1.0) return FillResult::Drop;
        close_lots(s, t, dir, n, ExitReason::Signal);
        return FillResult::Done;
      }
      bool done = false;
      for (int dir : {1, -1}) {
        const double n = part_lots(s, dir, o.frac);
        if (n >= 1.0) {
          close_lots(s, t, dir, n, ExitReason::Signal);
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
      o.total = calc_lots(s, o.limit, mkt, o.limit, o.stop);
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
      const double cap = max_lots_by_margin(s, mpl_px);
      if (lots > cap) {
        if (cap < 1.0) return FillResult::Wait;
        lots = cap;
      }
      saved_use = s.tick_use;
      auto [p, f, good] = fill_price(s, o, t, lots, &s.tick_use);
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
        BookUse probe = s.tick_use;
        lots = calc_lots(s, est_px, est_px, est_px, o.stop);
        if (lots < 1.0) {
          ++rejected_;
          return FillResult::Drop;
        }
        auto [p, f, good] = fill_price(s, o, t, lots, &probe);
        px = p;
        filled = f;
        ok = good;
        if (!ok || px <= 0.0) return FillResult::Wait;
        if (std::fabs(px - est_px) < 1e-9) break;
        est_px = px;
      }
      saved_use = s.tick_use;
      auto [p, f, good] = fill_price(s, o, t, lots, &s.tick_use);
      px = p;
      filled = f;
      ok = good;
      if (!ok || px <= 0.0 || filled < 1.0) return FillResult::Wait;
    }
    lots = filled;

    if (!do_enter(s, px, o.dir, o.stop, o.target, lots)) {
      s.tick_use = saved_use;
      return FillResult::Drop;
    }
    if (lots + 1e-9 < o.total) {
      o.total -= lots;
      return FillResult::Wait;
    }
    return FillResult::Done;
  }

  void check_exit_tick(PSym& s, const Tick& t) {
    if (s.book.empty()) return;
    if (cfg_.flat_before > 0 && flat_window(cur_ts_, s.spec, cfg_.flat_before)) {
      close_all(s, t, ExitReason::Flat);
      return;
    }
    exit_stops(s, t);
    exit_targets(s, t);
  }

  void exit_stops(PSym& s, const Tick& t) {
    int n = 0;
    for (int dir : {1, -1}) {
      auto& sl = s.book.slice(dir);
      std::vector<Lot> kept;
      kept.reserve(sl.size());
      for (const Lot& l : sl) {
        if (l.born == s.tick_seq) {
          kept.push_back(l);
          continue;
        }
        if (stop_hit_for(l, t.last)) {
          book_trade(s, t, l, fill_dir(s, t, dir, l.lots), ExitReason::Stop);
          ++n;
          continue;
        }
        kept.push_back(l);
      }
      sl = std::move(kept);
    }
    if (n > 0) s.refresh_pos();
  }

  void exit_targets(PSym& s, const Tick& t) {
    int n = 0;
    for (int dir : {1, -1}) {
      auto& sl = s.book.slice(dir);
      for (size_t i = 0; i < sl.size(); ++i) {
        Lot& l = sl[i];
        if (l.born == s.tick_seq || !target_hit_for(l, t.last)) continue;
        const double want = target_lots_of(l);
        if (want >= l.lots - 1e-9) {
          book_trade(s, t, l, l.target, ExitReason::Target);
          sl.erase(sl.begin() + static_cast<std::ptrdiff_t>(i));
          --i;
          ++n;
          continue;
        }
        Lot part = l;
        part.lots = want;
        part.fee_open = l.fee_open * (want / l.lots);
        book_trade(s, t, part, l.target, ExitReason::Target);
        l.lots -= want;
        l.fee_open -= part.fee_open;
        l.target = 0.0;
        ++n;
      }
    }
    if (n > 0) s.refresh_pos();
  }

  bool bar_touches_flat(PSym& s, int k) const {
    const Bar& b = s.bars[static_cast<size_t>(k)];
    for (int64_t t = b.start; t < b.start + span_; t += 60) {
      if (flat_window(t, s.spec, cfg_.flat_before)) return true;
    }
    return false;
  }

  void exit_on_bar_gap(PSym& s, int k) {
    const Bar& b = s.bars[static_cast<size_t>(k)];
    if (!valid_ohlc(b)) {
      std::ostringstream ss;
      ss << s.code << ": bar " << b.start << " 无 tick 且 OHLC 非法，跳过缺口兜底出场";
      warns_.push_back(ss.str());
      return;
    }
    cur_ts_ = b.start + span_;
    s.cur_px = b.close;

    if (cfg_.flat_before > 0 && bar_touches_flat(s, k)) {
      Tick tk;
      tk.last = b.close;
      close_all(s, tk, ExitReason::Flat);
      warns_.push_back(s.code + ": bar " + std::to_string(b.start) +
                       " 无 tick，强平回退到 bar 收盘价");
      return;
    }

    for (int dir : {1, -1}) {
      auto& sl = s.book.slice(dir);
      std::vector<Lot> kept;
      kept.reserve(sl.size());
      for (const Lot& l : sl) {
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
        book_trade(s, tk, l, px, ExitReason::Stop);
      }
      sl = std::move(kept);
    }
    s.refresh_pos();

    for (int dir : {1, -1}) {
      auto& sl = s.book.slice(dir);
      for (size_t i = 0; i < sl.size(); ++i) {
        Lot& l = sl[i];
        if (l.target <= 0.0) continue;
        const bool hit = (dir > 0 && b.high >= l.target) || (dir < 0 && b.low <= l.target);
        if (!hit) continue;
        const double want = target_lots_of(l);
        Tick tk;
        tk.last = l.target;
        if (want >= l.lots - 1e-9) {
          book_trade(s, tk, l, l.target, ExitReason::Target);
          sl.erase(sl.begin() + static_cast<std::ptrdiff_t>(i));
          --i;
          continue;
        }
        Lot part = l;
        part.lots = want;
        part.fee_open = l.fee_open * (want / l.lots);
        book_trade(s, tk, part, l.target, ExitReason::Target);
        l.lots -= want;
        l.fee_open -= part.fee_open;
        l.target = 0.0;
      }
    }
    s.refresh_pos();
    warns_.push_back(s.code + ": bar " + std::to_string(b.start) +
                     " 无 tick，出场判定回退到 bar 高低价");
  }

  void close_all(PSym& s, const Tick& t, ExitReason reason) {
    for (int dir : {1, -1}) close_lots(s, t, dir, s.book.lots(dir), reason);
  }

  void close_lots(PSym& s, const Tick& t, int dir, double lots, ExitReason reason) {
    lots = std::floor(lots + 1e-9);
    if (lots < 1.0) return;
    for (const Lot& l : s.book.take(dir, lots)) {
      book_trade(s, t, l, fill_dir(s, t, dir, l.lots), reason);
    }
    s.refresh_pos();
  }

  void book_trade(PSym& s, [[maybe_unused]] const Tick& t, const Lot& l, double px, ExitReason reason) {
    const double leg_fee = fee(s.spec, px, l.lots, false, day_now(s) == l.opened_day);
    cash_ += (px - l.entry_px) * static_cast<double>(l.dir) * l.lots - leg_fee;
    fees_ += leg_fee;
    ++seq_;
    double r = 0.0;
    if (l.risk > 1e-12) r = (px - l.entry_px) / l.risk * static_cast<double>(l.dir);
    Trade tr;
    tr.tag = cfg_.tag;
    tr.symbol = s.code;
    tr.seq = seq_;
    tr.dir = static_cast<Dir>(l.dir);
    tr.entry_ts = l.entry_ts;
    tr.exit_ts = now_ts(s);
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

  bool ensure_event(PSym& s) {
    if (s.pending) return true;
    for (;;) {
      if (!fatal_.empty()) return false;
      if (s.gi < static_cast<int>(s.gbuf.size())) {
        const Tick& t = s.gbuf[static_cast<size_t>(s.gi++)];
        PEvent ev;
        ev.ts = t.ts;
        ev.bar_k = s.k;
        ev.tick = t;
        ev.gap = true;
        s.pending = std::move(ev);
        return true;
      }
      if (s.ti < static_cast<int>(s.tbuf.size())) {
        const Tick& t = s.tbuf[static_cast<size_t>(s.ti++)];
        PEvent ev;
        ev.ts = t.ts;
        ev.bar_k = s.k;
        ev.tick = t;
        s.pending = std::move(ev);
        return true;
      }
      if (s.k >= 0 && s.k < static_cast<int>(s.bars.size()) && !s.bar_closed) {
        PEvent ev;
        ev.ts = static_cast<double>(s.bars[static_cast<size_t>(s.k)].start + span_);
        ev.bar_k = s.k;
        ev.is_close = true;
        s.bar_closed = true;
        s.pending = std::move(ev);
        return true;
      }
      if (!advance(s)) return false;
    }
  }

  std::pair<PEvent*, PSym*> peek_event() {
    PEvent* best = nullptr;
    PSym* best_sym = nullptr;
    for (auto& sp : syms_) {
      PSym& s = *sp;
      if (!ensure_event(s)) continue;
      PEvent* ev = &*s.pending;
      if (best == nullptr || ev->ts < best->ts ||
          (ev->ts == best->ts && ev->is_close && !best->is_close)) {
        best = ev;
        best_sym = &s;
      }
    }
    return {best, best_sym};
  }

  PEvent take_event(PSym& s) {
    PEvent ev = *s.pending;
    s.pending.reset();
    return ev;
  }

  bool advance(PSym& s) {
    if (s.k == -1) {
      s.k = 0;
      s.bar_closed = false;
      s.tbuf = ticks_of(s, 0);
      s.ti = 0;
      s.gbuf.clear();
      s.gi = 0;
      if (cfg_.from > 0) {
        auto [from, to] = clamp_range(cfg_.from, s.bars[0].start);
        if (to > from) {
          s.gbuf = ticks_of_range(s, from, to);
          s.gap_origin = s.bars[0].start;
        }
      }
      return true;
    }
    if (s.k < static_cast<int>(s.bars.size())) {
      if (s.k + 1 < static_cast<int>(s.bars.size())) {
        const int64_t prev_end = s.bars[static_cast<size_t>(s.k)].start + span_;
        ++s.k;
        s.bar_closed = false;
        s.tbuf = ticks_of(s, s.k);
        s.ti = 0;
        s.gbuf.clear();
        s.gi = 0;
        auto [from, to] = clamp_range(prev_end, s.bars[static_cast<size_t>(s.k)].start);
        if (to > from) {
          s.gbuf = ticks_of_range(s, from, to);
          s.gap_origin = prev_end;
        }
        return true;
      }
      s.k = static_cast<int>(s.bars.size());
      s.tbuf.clear();
      s.ti = 0;
      s.gbuf.clear();
      s.gi = 0;
      if (!s.tail_done) {
        s.tail_done = true;
        if (cfg_.to > 0) {
          const int64_t origin = s.bars.back().start + span_;
          auto [from, to] = clamp_range(origin, cfg_.to);
          if (to > from) {
            s.gbuf = ticks_of_range(s, from, to);
            s.gap_origin = origin;
          }
        }
      }
      return !s.gbuf.empty();
    }
    return false;
  }

  void handle_tick(PSym& s, const PEvent& ev) {
    const Tick& t = ev.tick;
    const int d = tick_day(t);
    s.day = d;
    advance_axis_day(d, t.ts);
    cur_ts_ = static_cast<int64_t>(t.ts);
    s.cur_px = t.last;
    if (!ev.gap) s.bar_had_tick = true;
    s.tick_use = BookUse{};
    ++s.tick_seq;
    exec_orders(s, t);
    check_exit_tick(s, t);
    const int64_t cb_now = tick_now(s, static_cast<int64_t>(t.ts), ev.gap);
    PortfolioCtx ctx(*this, s, ev.bar_k, &t, false, cb_now);
    str_->on_tick(ctx);
    s.last_tick_ts = static_cast<int64_t>(t.ts);
    s.last_tick = t;
    cur_ts_ = 0;
  }

  void finish_bar(PSym& s, int k) {
    const Bar& b = s.bars[static_cast<size_t>(k)];
    const int d = bar_day(b);
    s.day = d;
    advance_axis_day(d, static_cast<double>(b.start + span_));
    cur_ts_ = 0;
    s.cur_px = b.close;
    if (!s.bar_had_tick && !s.book.empty()) exit_on_bar_gap(s, k);
    s.bar_had_tick = false;
    s.closed_k = k;
  }

  int64_t tick_now(PSym& s, int64_t ts, bool gap) const {
    if (!gap) return 0;
    const int64_t d = ts - s.gap_origin;
    int64_t m = d % span_;
    if (m < 0) m += span_;
    return ts - m;
  }

  void finish() {
    int64_t end_ts = 0;
    for (auto& sp : syms_) {
      PSym& s = *sp;
      if (s.cur_px <= 0.0 && !s.bars.empty()) s.cur_px = s.bars.back().close;
      if (s.last_tick_ts > end_ts) end_ts = s.last_tick_ts;
      if (!s.bars.empty()) {
        const int64_t e = s.bars.back().start + span_;
        if (e > end_ts) end_ts = e;
      }
    }
    if (cfg_.to > 0) end_ts = cfg_.to;
    cur_ts_ = end_ts;
    if (axis_day_ == 0) {
      for (auto& sp : syms_) {
        if (sp->day > axis_day_) axis_day_ = sp->day;
      }
    }
    if (axis_day_ == 0) {
      for (auto& sp : syms_) {
        if (!sp->bars.empty()) {
          axis_day_ = bar_day(sp->bars.back());
          break;
        }
      }
    }
    for (auto& sp : syms_) {
      PSym& s = *sp;
      if (s.book.empty()) continue;
      Tick close_tick;
      close_tick.last = s.cur_px;
      if (s.last_tick.last > 0.0 && !s.bars.empty() &&
          s.last_tick_ts >= s.bars.back().start) {
        close_tick = s.last_tick;
      }
      close_all(s, close_tick, ExitReason::End);
    }
    sample(axis_day_, static_cast<double>(end_ts), mark_equity());
  }

  std::vector<double> daily_returns_samples() const {
    if (samples_.empty() || cfg_.init_equity <= 0.0) return {};
    std::map<int, double> last;
    for (const auto& sm : samples_) last[sm.day] = sm.eq;
    std::vector<double> out;
    double prev = cfg_.init_equity;
    for (const auto& [day, eq] : last) {
      (void)day;
      if (prev > 0.0 && eq > 0.0) {
        out.push_back(eq / prev - 1.0);
        prev = eq;
      }
    }
    return out;
  }

  Result result() const {
    Result res;
    res.trades = trades_;
    res.equity.reserve(samples_.size());
    res.equity_ts.reserve(samples_.size());
    for (const auto& sm : samples_) {
      res.equity.push_back(sm.eq);
      res.equity_ts.push_back(sm.ts);
    }
    int bars = 0;
    for (const auto& sp : syms_) bars += static_cast<int>(sp->bars.size());
    const double mdd = max_drawdown(cfg_.init_equity, res.equity);
    const auto daily = daily_returns_samples();
    res.init_equity = cfg_.init_equity;
    res.end_equity = mark_equity();
    res.fees = fees_;
    res.bars = bars;
    res.rejected = rejected_;
    res.max_dd = mdd;
    res.risk = calc_risk(daily, mdd);
    res.warnings = warns_;
    res.symbols = codes_;
    return res;
  }
};

// ------------------------- PortfolioCtx -------------------------

std::vector<Bar> PortfolioCtx::history(int n) const { return history_of(sym_.code, n); }

std::vector<Bar> PortfolioCtx::history_of(std::string_view symbol, int n) const {
  if (n <= 0) return {};
  PSym* s = e_.lookup(symbol);
  if (s == nullptr || s->closed_k < 0 || s->closed_k >= static_cast<int>(s->bars.size())) {
    return {};
  }
  const int hi = s->closed_k;
  int lo = hi - n + 1;
  if (lo < 0) lo = 0;
  return std::vector<Bar>(s->bars.begin() + lo, s->bars.begin() + hi + 1);
}

std::string PortfolioCtx::symbol() const { return sym_.code; }

std::vector<std::string> PortfolioCtx::symbols() const { return e_.codes_; }

int64_t PortfolioCtx::now() const {
  if (now_ > 0) return now_;
  if (k_ >= 0 && k_ < static_cast<int>(sym_.bars.size())) {
    return sym_.bars[static_cast<size_t>(k_)].start;
  }
  if (!sym_.bars.empty()) return sym_.bars.back().start;
  return e_.cur_ts_;
}

Position PortfolioCtx::position() const { return sym_.pos; }

Position PortfolioCtx::position_of(std::string_view symbol) const {
  PSym* s = e_.lookup(symbol);
  return s == nullptr ? Position{} : s->pos;
}

std::vector<Order> PortfolioCtx::working_orders() const {
  std::vector<Order> out;
  out.reserve(sym_.pend.size());
  for (const auto& o : sym_.pend) {
    Order view;
    view.id = o.id;
    view.symbol = sym_.code;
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

double PortfolioCtx::equity() const { return e_.mark_equity(); }

Expected<int64_t> PortfolioCtx::submit(PSym& s, PendingOrder o) {
  if (o.kind == OrderKind::Open) {
    if (o.stop <= 0.0) {
      return Expected<int64_t>::failure("moon: stop required (need it to size the position)");
    }
    double px = 0.0;
    if (tick_ != nullptr) {
      px = tick_->last;
    } else if (k_ >= 0 && k_ < static_cast<int>(s.bars.size())) {
      px = s.bars[static_cast<size_t>(k_)].close;
    } else if (!s.bars.empty()) {
      px = s.bars.back().close;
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
  if (static_cast<int>(s.pend.size()) >= kMaxPendingOrders) {
    return Expected<int64_t>::failure("moon: " + s.code + " 待成交委托超过 " +
                                      std::to_string(kMaxPendingOrders) + " 张");
  }
  ++e_.next_ord_id_;
  o.id = e_.next_ord_id_;
  s.pend.push_back(o);
  return o.id;
}

Expected<int64_t> PortfolioCtx::enter(int dir, double stop, double target) {
  if (dir != 1 && dir != -1) {
    return Expected<int64_t>::failure("moon: bad dir " + std::to_string(dir));
  }
  PendingOrder o;
  o.kind = OrderKind::Open;
  o.dir = static_cast<Dir>(dir);
  o.typ = OrderType::Market;
  o.stop = stop;
  o.target = target;
  return submit(sym_, o);
}

Expected<int64_t> PortfolioCtx::enter_limit(int dir, double limit_px, double stop, double target) {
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
  return submit(sym_, o);
}

Expected<int64_t> PortfolioCtx::exit_part(double frac) {
  if (frac <= 0.0 || frac > 1.0) {
    return Expected<int64_t>::failure("moon: frac must be in (0,1]");
  }
  PendingOrder o;
  o.kind = OrderKind::Close;
  o.typ = OrderType::Market;
  o.frac = frac;
  return submit(sym_, o);
}

Expected<int64_t> PortfolioCtx::exit_all() {
  PendingOrder o;
  o.kind = OrderKind::Close;
  o.typ = OrderType::Market;
  o.frac = 1.0;
  return submit(sym_, o);
}

Expected<int64_t> PortfolioCtx::exit_qty(int dir, int qty) {
  if (dir != 1 && dir != -1) {
    return Expected<int64_t>::failure("moon: bad dir " + std::to_string(dir));
  }
  if (qty <= 0) return Expected<int64_t>::failure("moon: qty must be > 0");
  PendingOrder o;
  o.kind = OrderKind::Close;
  o.dir = static_cast<Dir>(dir);
  o.typ = OrderType::Market;
  o.qty = static_cast<double>(qty);
  return submit(sym_, o);
}

Status PortfolioCtx::cancel(int64_t id) {
  for (auto& sp : e_.syms_) {
    auto& p = sp->pend;
    for (auto it = p.begin(); it != p.end(); ++it) {
      if (it->id == id) {
        p.erase(it);
        return Status::ok();
      }
    }
  }
  return Status::error("moon: order " + std::to_string(id) + " not pending");
}

int PortfolioCtx::cancel_all() {
  const int n = static_cast<int>(sym_.pend.size());
  sym_.pend.clear();
  return n;
}

void PortfolioCtx::set_stops(double stop, double target) {
  for (int dir : {1, -1}) {
    auto& s = sym_.book.slice(dir);
    for (auto& l : s) {
      l.stop = stop;
      l.target = target;
    }
  }
}

void PortfolioCtx::signal(std::string_view message) {
  if (!e_.cfg_.verbose) return;
  std::cout << "[signal] " << message << "\n";
}

void PortfolioCtx::log(std::string_view message) {
  if (!e_.cfg_.verbose) return;
  std::cout << message << "\n";
}

double PortfolioCtx::tick_size() const { return sym_.tick_size; }

// ------------------------- PortfolioEngine::run -------------------------

Expected<Result> PortfolioEngine::run(Strategy& strategy) {
  str_ = &strategy;
  if (cfg_.symbols.empty()) return Expected<Result>::failure("moon: empty symbols");
  if (cfg_.init_equity <= 0.0) {
    return Expected<Result>::failure("moon: InitEquity must be > 0");
  }
  if (cfg_.risk_money <= 0.0 && cfg_.max_lots <= 0.0) {
    return Expected<Result>::failure("moon: need RiskMoney or MaxLots");
  }
  if (cfg_.margin_cap_pct <= 0.0) cfg_.margin_cap_pct = 40.0;
  if (cfg_.fee_mult <= 0.0) cfg_.fee_mult = 1.0;

  for (size_t i = 0; i < cfg_.symbols.size(); ++i) {
    auto& sc = cfg_.symbols[i];
    sc.spec.code = lower_trim(sc.spec.code);
    if (sc.spec.code.empty()) {
      return Expected<Result>::failure("moon: symbol " + std::to_string(i) +
                                       ": Spec.Code required");
    }
    if (sc.bars.empty()) {
      return Expected<Result>::failure("moon: " + sc.spec.code + ": empty bars");
    }
    if (sc.feed == nullptr) {
      return Expected<Result>::failure("moon: " + sc.spec.code + ": 必须提供 tick 数据源");
    }
    Status st = sc.spec.validate();
    if (!st.is_ok()) return Expected<Result>::failure("moon: " + st.message);
  }
  std::sort(cfg_.symbols.begin(), cfg_.symbols.end(),
            [](const SymbolConfig& a, const SymbolConfig& b) { return a.spec.code < b.spec.code; });
  for (size_t i = 1; i < cfg_.symbols.size(); ++i) {
    if (cfg_.symbols[i].spec.code == cfg_.symbols[i - 1].spec.code) {
      return Expected<Result>::failure("moon: 品种 \"" + cfg_.symbols[i].spec.code + "\" 重复");
    }
  }

  cash_ = cfg_.init_equity;
  span_ = cfg_.bar_seconds;
  if (span_ <= 0) {
    span_ = 60;
    warns_.push_back(
        "BarSeconds<=0：tick 窗口按 60s 回落；若 bar 周期不是 1m，行情窗口与 bar 错位，结果不可信");
  }
  for (const auto& sc : cfg_.symbols) {
    auto ps = std::make_unique<PSym>();
    ps->code = sc.spec.code;
    ps->spec = sc.spec.effective(sc.contract);
    ps->bars = sc.bars;
    ps->feed = sc.feed;
    ps->tick_size = sc.tick_size;
    ps->k = -1;
    ps->closed_k = -1;
    index_[ps->code] = ps.get();
    codes_.push_back(ps->code);
    syms_.push_back(std::move(ps));
  }

  for (;;) {
    auto [ev, sym] = peek_event();
    if (!fatal_.empty()) return Expected<Result>::failure(fatal_);
    if (ev == nullptr) break;
    const double ts = ev->ts;
    struct EventRef {
      PEvent ev;
      PSym* sym;
    };
    std::vector<EventRef> closes;
    std::vector<EventRef> ticks;
    for (;;) {
      auto [ev2, sym2] = peek_event();
      if (!fatal_.empty()) return Expected<Result>::failure(fatal_);
      if (ev2 == nullptr || ev2->ts != ts) break;
      PEvent copy = take_event(*sym2);
      if (copy.is_close)
        closes.push_back(EventRef{std::move(copy), sym2});
      else
        ticks.push_back(EventRef{std::move(copy), sym2});
    }
    for (auto& c : closes) finish_bar(*c.sym, c.ev.bar_k);
    if (!closes.empty()) sample(axis_day_, ts, mark_equity());
    for (auto& c : closes) {
      PortfolioCtx ctx(*this, *c.sym, c.ev.bar_k, nullptr, true, 0);
      str_->on_bar(ctx);
    }
    for (auto& t : ticks) {
      if (!fatal_.empty()) return Expected<Result>::failure(fatal_);
      handle_tick(*t.sym, t.ev);
    }
  }
  finish();
  return result();
}

}  // namespace

Expected<Result> run_portfolio(Strategy& strategy, PortfolioConfig cfg) {
  PortfolioEngine engine(std::move(cfg));
  return engine.run(strategy);
}

}  // namespace moon
