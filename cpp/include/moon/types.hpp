#pragma once

#include <array>
#include <cstdint>
#include <optional>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace moon {

// ---------------------------------------------------------------------------
// Error handling helpers
// ---------------------------------------------------------------------------

// Lightweight status used by Strategy::init and other non-value-returning API.
struct Status {
  std::string message;

  static Status ok() { return {}; }
  static Status error(std::string msg) { return Status{std::move(msg)}; }

  [[nodiscard]] bool is_ok() const noexcept { return message.empty(); }
  explicit operator bool() const noexcept { return is_ok(); }
};

// Minimal expected<T, string> so the public API stays C++20-compatible.
template <typename T>
class Expected {
 public:
  Expected(T value) : value_(std::move(value)) {}

  Expected(const Expected&) = default;
  Expected(Expected&&) noexcept = default;
  Expected& operator=(const Expected&) = default;
  Expected& operator=(Expected&&) noexcept = default;

  static Expected failure(std::string error) {
    Expected out;
    out.error_ = std::move(error);
    return out;
  }

  [[nodiscard]] bool has_value() const noexcept { return value_.has_value(); }
  explicit operator bool() const noexcept { return has_value(); }

  [[nodiscard]] const std::string& error() const noexcept { return error_; }

  T& value() & { return *value_; }
  const T& value() const& { return *value_; }
  T&& value() && { return std::move(*value_); }

  T& operator*() & { return *value_; }
  const T& operator*() const& { return *value_; }
  T&& operator*() && { return std::move(*value_); }
  T* operator->() { return &*value_; }
  const T* operator->() const { return &*value_; }

 private:
  Expected() = default;

  std::optional<T> value_;
  std::string error_;
};

// ---------------------------------------------------------------------------
// Shared trading types
// ---------------------------------------------------------------------------

enum class Dir : int {
  Flat = 0,
  Long = 1,
  Short = -1,
};

inline Dir dir_from_int(int v) noexcept { return static_cast<Dir>(v); }
inline int dir_to_int(Dir d) noexcept { return static_cast<int>(d); }

enum class ExitReason {
  Stop,
  Target,
  Flat,
  Signal,
  End,
};

inline std::string_view to_string(ExitReason reason) noexcept {
  switch (reason) {
    case ExitReason::Stop:
      return "stop";
    case ExitReason::Target:
      return "target";
    case ExitReason::Flat:
      return "flat";
    case ExitReason::Signal:
      return "signal";
    case ExitReason::End:
      return "end";
  }
  return "unknown";
}

struct Position {
  Dir dir = Dir::Flat;
  double lots = 0.0;

  [[nodiscard]] bool is_zero() const noexcept { return dir == Dir::Flat || lots <= 0.0; }
};

// One completed round, or one leg of a partially closed round.
struct Trade {
  std::string tag;
  std::string symbol;
  int seq = 0;
  Dir dir = Dir::Flat;
  int64_t entry_ts = 0;
  int64_t exit_ts = 0;
  double entry_px = 0.0;
  double exit_px = 0.0;
  double lots = 0.0;
  int64_t open_id = 0;
  double stop_px = 0.0;
  double risk = 0.0;  // |entry - stop|, per-lot notional price units
  double r = 0.0;
  double fees = 0.0;
  ExitReason reason = ExitReason::Signal;
};

struct Level {
  double px = 0.0;
  double vol = 0.0;
};

inline constexpr int kBookLevels = 5;

// CTP-like snapshot tick. All prices are per-lot notional prices.
struct Tick {
  std::string symbol;
  double ts = 0.0;  // seconds since epoch, may have fractional milliseconds
  double last = 0.0;
  double open = 0.0;
  double high = 0.0;
  double low = 0.0;
  double pre_close = 0.0;
  double volume = 0.0;
  double open_interest = 0.0;
  std::string trading_day;  // "YYYYMMDD"
  double upper_limit = 0.0;
  double lower_limit = 0.0;

  std::array<Level, kBookLevels> bids{};
  std::array<Level, kBookLevels> asks{};

  [[nodiscard]] double fill_buy(double lots) const;
  [[nodiscard]] double fill_sell(double lots) const;
};

// Fill weighted average price eating `lots` from the given book side.
// `used` optionally records volume already consumed by earlier orders on the
// same tick.
double eat_book_use(const std::array<Level, kBookLevels>& levels, double lots,
                    double fallback, std::array<double, kBookLevels>* used = nullptr);

inline double Tick::fill_buy(double lots) const {
  if (lots <= 0.0) return last;
  return eat_book_use(asks, lots, last);
}

inline double Tick::fill_sell(double lots) const {
  if (lots <= 0.0) return last;
  return eat_book_use(bids, lots, last);
}

// A closed bar. `start` is the bar window start in unix seconds (CST grid).
struct Bar {
  int64_t start = 0;
  int trading_day = 0;  // exchange trading day, YYYYMMDD; 0 = unknown
  double open = 0.0;
  double high = 0.0;
  double low = 0.0;
  double close = 0.0;
  double volume = 0.0;
};

[[nodiscard]] bool valid_ohlc(const Bar& b) noexcept;

struct Order {
  int64_t id = 0;
  std::string symbol;
  Dir dir = Dir::Flat;
  bool close = false;
  double price = 0.0;
  int qty = 0;
  int filled = 0;
  double stop = 0.0;
  double target = 0.0;
  std::string status;
};

inline constexpr std::string_view kOrderPending = "待报";
inline constexpr std::string_view kOrderWorking = "已报";
inline constexpr std::string_view kOrderPartial = "部分成交";
inline constexpr std::string_view kOrderFilled = "全部成交";
inline constexpr std::string_view kOrderRejected = "拒单";
inline constexpr std::string_view kOrderCanceled = "已撤销";

// Tick data source. Returns ticks in [from, to) sorted by ascending ts.
class TickFeed {
 public:
  virtual ~TickFeed() = default;
  virtual Expected<std::vector<Tick>> ticks(int64_t from, int64_t to) = 0;
};

}  // namespace moon
