#include "moon/types.hpp"

#include <algorithm>
#include <cmath>

namespace moon {

double eat_book_use(const std::array<Level, kBookLevels>& levels, double lots,
                    double fallback, std::array<double, kBookLevels>* used) {
  double remain = lots;
  double sum = 0.0;
  double last_px = 0.0;
  for (int i = 0; i < kBookLevels; ++i) {
    const Level& lv = levels[static_cast<std::size_t>(i)];
    if (lv.px <= 0.0 || lv.vol <= 0.0) continue;
    last_px = lv.px;
    double avail = lv.vol;
    if (used != nullptr) {
      avail -= (*used)[static_cast<std::size_t>(i)];
      if (avail <= 0.0) continue;
    }
    const double take = std::min(remain, avail);
    if (used != nullptr) (*used)[static_cast<std::size_t>(i)] += take;
    sum += take * lv.px;
    remain -= take;
    if (remain <= 1e-9) return sum / lots;
  }
  if (last_px <= 0.0) return fallback;
  sum += remain * last_px;
  return sum / lots;
}

bool valid_ohlc(const Bar& b) noexcept {
  for (double v : {b.open, b.high, b.low, b.close}) {
    if (std::isnan(v) || std::isinf(v) || v <= 0.0) return false;
  }
  return b.high >= b.open && b.high >= b.close && b.high >= b.low &&
         b.low <= b.open && b.low <= b.close;
}

}  // namespace moon
