#include "moon/calendar.hpp"

#include <array>
#include <cctype>
#include <cstdio>
#include <cstring>
#include <string>

#include "moon/spec.hpp"

namespace moon {
namespace {

constexpr int64_t kCstOffset = 8 * 3600;
constexpr int64_t kSecondsPerDay = 86400;

// Howard Hinnant's civil-from-days / days-from-civil algorithms.
int64_t days_from_civil(int y, unsigned m, unsigned d) noexcept {
  y -= m <= 2;
  const int era = (y >= 0 ? y : y - 399) / 400;
  const unsigned yoe = static_cast<unsigned>(y - era * 400);
  const unsigned doy = (153 * (m + (m > 2 ? -3 : 9)) + 2) / 5 + d - 1;
  const unsigned doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
  return static_cast<int64_t>(era) * 146097 + static_cast<int64_t>(doe) - 719468;
}

void civil_from_days(int64_t z, int& y, unsigned& m, unsigned& d) noexcept {
  z += 719468;
  const int64_t era = (z >= 0 ? z : z - 146096) / 146097;
  const unsigned doe = static_cast<unsigned>(z - era * 146097);
  const unsigned yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
  y = static_cast<int>(yoe) + static_cast<int>(era) * 400;
  const unsigned doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
  const unsigned mp = (5 * doy + 2) / 153;
  d = doy - (153 * mp + 2) / 5 + 1;
  m = mp + (mp < 10 ? 3 : -9);
  y += (m <= 2);
}

int weekday_from_days(int64_t z) noexcept {
  // 1970-01-01 was Thursday (=4). 0 = Sunday.
  int64_t w = (z + 4) % 7;
  if (w < 0) w += 7;
  return static_cast<int>(w);
}

int64_t floor_div(int64_t a, int64_t b) noexcept {
  int64_t q = a / b;
  int64_t r = a % b;
  if (r != 0 && ((r < 0) != (b < 0))) --q;
  return q;
}

int local_seconds(int64_t ts) noexcept {
  int64_t s = (ts + kCstOffset) % kSecondsPerDay;
  if (s < 0) s += kSecondsPerDay;
  return static_cast<int>(s);
}

int hhmm(int64_t ts) noexcept {
  const int s = local_seconds(ts);
  return (s / 3600) * 100 + (s % 3600) / 60;
}

int to_min(int h) noexcept { return (h / 100) * 60 + h % 100; }

int64_t make_unix(int64_t days, int minute_of_day) noexcept {
  return days * kSecondsPerDay + static_cast<int64_t>(minute_of_day) * 60 - kCstOffset;
}

bool is_treasury_code(const std::string& code) {
  std::string lowered;
  lowered.reserve(code.size());
  for (unsigned char c : code) lowered.push_back(static_cast<char>(std::tolower(c)));
  return lowered == "t" || lowered == "tf" || lowered == "tl" || lowered == "ts";
}

std::vector<std::pair<int, int>> day_session_windows(const Spec& spec) {
  int day_end = spec.day_end;
  if (day_end == 0) {
    bool cffex = false;
    {
      std::string ex;
      ex.reserve(spec.exchange.size());
      for (unsigned char c : spec.exchange) ex.push_back(static_cast<char>(std::tolower(c)));
      cffex = ex == "cffex";
    }
    day_end = (cffex && is_treasury_code(spec.code)) ? 1515 : 1500;
  }
  const int end_min = to_min(day_end);
  bool cffex = false;
  {
    std::string ex;
    ex.reserve(spec.exchange.size());
    for (unsigned char c : spec.exchange) ex.push_back(static_cast<char>(std::tolower(c)));
    cffex = ex == "cffex";
  }
  std::vector<std::pair<int, int>> wins;
  if (cffex) {
    wins.emplace_back(9 * 60 + 30, 11 * 60 + 30);
    if (end_min > 13 * 60) wins.emplace_back(13 * 60, end_min);
    return wins;
  }
  wins.emplace_back(9 * 60, 10 * 60 + 15);
  wins.emplace_back(10 * 60 + 30, 11 * 60 + 30);
  if (end_min > 13 * 60 + 30) wins.emplace_back(13 * 60 + 30, end_min);
  return wins;
}

}  // namespace

int parse_trading_day(std::string_view s) noexcept {
  if (s.size() != 8) return 0;
  int n = 0;
  for (char c : s) {
    if (c < '0' || c > '9') return 0;
    n = n * 10 + (c - '0');
  }
  return n;
}

int trading_day(int64_t unix_ts) noexcept {
  const int64_t local = unix_ts + kCstOffset;
  int64_t days = floor_div(local, kSecondsPerDay);
  const int sec_of_day = static_cast<int>(local - days * kSecondsPerDay);
  if (sec_of_day >= 18 * 3600) ++days;
  while (true) {
    int wd = weekday_from_days(days);
    if (wd == 0 || wd == 6) {
      ++days;
      continue;
    }
    break;
  }
  int y = 0;
  unsigned m = 0, d = 0;
  civil_from_days(days, y, m, d);
  return y * 10000 + static_cast<int>(m) * 100 + static_cast<int>(d);
}

std::optional<int64_t> parse_cst_datetime(std::string_view text) {
  int y = 0, mo = 0, d = 0, h = 0, mi = 0, se = 0;
  // Accept "YYYY-MM-DD HH:MM", "YYYY-MM-DD HH:MM:SS", and T separator.
  char sep = 0;
  std::string buf(text);
  int n = std::sscanf(buf.c_str(), "%d-%d-%d%c%d:%d:%d", &y, &mo, &d, &sep, &h, &mi, &se);
  if (n < 6) return std::nullopt;
  if (sep != ' ' && sep != 'T') return std::nullopt;
  if (mo < 1 || mo > 12 || d < 1 || d > 31 || h < 0 || h > 23 || mi < 0 || mi > 59 ||
      se < 0 || se > 59) {
    return std::nullopt;
  }
  const int64_t days = days_from_civil(y, static_cast<unsigned>(mo), static_cast<unsigned>(d));
  return days * kSecondsPerDay + h * 3600 + mi * 60 + se - kCstOffset;
}

std::string format_cst_datetime(int64_t unix_ts) {
  const int64_t local = unix_ts + kCstOffset;
  const int64_t days = floor_div(local, kSecondsPerDay);
  const int sec = static_cast<int>(local - days * kSecondsPerDay);
  int y = 0;
  unsigned m = 0, d = 0;
  civil_from_days(days, y, m, d);
  char buf[32];
  std::snprintf(buf, sizeof(buf), "%04d-%02u-%02u %02d:%02d:%02d", y, m, d, sec / 3600,
                (sec % 3600) / 60, sec % 60);
  return std::string(buf);
}

bool flat_window(int64_t unix_ts, const Spec& spec, int flat_before) {
  if (flat_before <= 0) flat_before = 0;
  const int m = to_min(hhmm(unix_ts));
  int day_end = spec.day_end;
  if (day_end == 0) day_end = 1500;
  if (m >= 480 && m <= to_min(day_end) + 1) {
    return m >= to_min(day_end) - flat_before && m <= to_min(day_end);
  }
  if (spec.night_end == 0) return false;
  if (m >= 1200 || m < 400) {
    int cur = m;
    if (cur < 480) cur += 1440;
    int end = to_min(spec.night_end);
    if (end < 480) end += 1440;
    return cur >= end - flat_before && cur <= end;
  }
  return false;
}

std::pair<int64_t, bool> trading_session_start(int64_t unix_ts, const Spec& spec) {
  const int64_t local = unix_ts + kCstOffset;
  const int64_t days = floor_div(local, kSecondsPerDay);
  const int sec = static_cast<int>(local - days * kSecondsPerDay);
  const int wd = weekday_from_days(days);
  const int tod = sec / 60;

  if (wd != 0 && wd != 6) {
    for (const auto& w : day_session_windows(spec)) {
      if (tod >= w.first && tod < w.second) {
        return {make_unix(days, w.first), true};
      }
    }
  }
  if (spec.night_end == 0) return {0, false};
  const int night_end = to_min(spec.night_end);
  const bool crosses = night_end < 720;
  if (tod >= 21 * 60 && (crosses || tod < night_end) && wd != 0 && wd != 6) {
    return {make_unix(days, 21 * 60), true};
  }
  if (crosses && tod < night_end) {
    const int64_t prev = days - 1;
    const int pwd = weekday_from_days(prev);
    if (pwd != 0 && pwd != 6) {
      return {make_unix(prev, 21 * 60), true};
    }
  }
  return {0, false};
}

bool in_trading_session(int64_t unix_ts, const Spec& spec) {
  return trading_session_start(unix_ts, spec).second;
}

}  // namespace moon
