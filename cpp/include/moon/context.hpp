#pragma once

#include <cstdint>
#include <map>
#include <string>
#include <string_view>
#include <vector>

#include "moon/types.hpp"

namespace moon {

class Context {
 public:
  virtual ~Context() = default;

  // Recent n closed bars, right edge = last closed bar visible as of this event.
  // During OnTick the currently forming bar is not included.
  virtual std::vector<Bar> history(int n) const = 0;
  virtual std::vector<Bar> history_of(std::string_view symbol, int n) const = 0;

  // Current tick, non-null only inside OnTick.
  virtual const Tick* tick() const = 0;

  virtual std::string symbol() const = 0;
  virtual std::vector<std::string> symbols() const = 0;

  // Bar start time in unix seconds; gap ticks return their gap-window start.
  virtual int64_t now() const = 0;

  virtual Position position() const = 0;
  virtual Position position_of(std::string_view symbol) const = 0;
  virtual std::vector<Order> working_orders() const = 0;

  // Account equity (shared across portfolio symbols).
  virtual double equity() const = 0;

  virtual Expected<int64_t> enter(int dir, double stop, double target = 0.0) = 0;
  virtual Expected<int64_t> enter_limit(int dir, double limit_px, double stop,
                                        double target = 0.0) = 0;
  virtual Expected<int64_t> exit_part(double frac) = 0;
  virtual Expected<int64_t> exit_all() = 0;
  virtual Expected<int64_t> exit_qty(int dir, int qty) = 0;

  virtual Status cancel(int64_t id) = 0;
  virtual int cancel_all() = 0;
  virtual void set_stops(double stop, double target) = 0;

  virtual void signal(std::string_view message) = 0;
  virtual void log(std::string_view message) = 0;

  // Optional contract tick size in per-lot notional price units.
  virtual double tick_size() const { return 0.0; }
};

}  // namespace moon
