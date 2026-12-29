#include "moon/runner.hpp"

#include <algorithm>
#include <array>
#include <cctype>
#include <cerrno>
#include <climits>
#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <fstream>
#include <iomanip>
#include <iostream>
#include <limits>
#include <map>
#include <memory>
#include <optional>
#include <set>
#include <sstream>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

#include "moon/aggregate.hpp"
#include "moon/calendar.hpp"
#include "moon/context.hpp"
#include "moon/portfolio.hpp"
#include "moon/spec.hpp"
#include "moon/stats.hpp"
#include "moon/strategy.hpp"
#include "moon/tdengine.hpp"

namespace moon {
namespace {

// ---------------------------------------------------------------------------
// Small string / number helpers
// ---------------------------------------------------------------------------

std::string trim(std::string_view sv) {
  size_t b = 0, e = sv.size();
  while (b < e && std::isspace(static_cast<unsigned char>(sv[b]))) ++b;
  while (e > b && std::isspace(static_cast<unsigned char>(sv[e - 1]))) --e;
  return std::string(sv.substr(b, e - b));
}

std::string lower_trim(std::string_view sv) {
  std::string out = trim(sv);
  for (char& c : out) c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
  return out;
}

std::string default_cache_dir() {
  const char* xdg = std::getenv("XDG_CACHE_HOME");
  if (xdg != nullptr && *xdg != '\0') return std::string(xdg) + "/moon";
  const char* home = std::getenv("HOME");
  if (home != nullptr && *home != '\0') return std::string(home) + "/.cache/moon";
  return {};
}

std::vector<std::string> split_char(std::string_view sv, char delim) {
  std::vector<std::string> out;
  size_t start = 0;
  while (true) {
    const size_t pos = sv.find(delim, start);
    if (pos == std::string_view::npos) {
      out.push_back(std::string(sv.substr(start)));
      break;
    }
    out.push_back(std::string(sv.substr(start, pos - start)));
    start = pos + 1;
  }
  return out;
}

std::string join(const std::vector<std::string>& items, std::string_view sep) {
  std::string out;
  for (size_t i = 0; i < items.size(); ++i) {
    if (i > 0) out += sep;
    out += items[i];
  }
  return out;
}

bool parse_double_strict(const std::string& raw, double& out) {
  const std::string s = trim(raw);
  if (s.empty()) return false;
  char* end = nullptr;
  errno = 0;
  const double v = std::strtod(s.c_str(), &end);
  if (end == s.c_str() || *end != '\0' || errno == ERANGE || !std::isfinite(v)) return false;
  out = v;
  return true;
}

bool parse_int_strict(const std::string& raw, int& out) {
  const std::string s = trim(raw);
  if (s.empty()) return false;
  char* end = nullptr;
  errno = 0;
  const long v = std::strtol(s.c_str(), &end, 10);
  if (end == s.c_str() || *end != '\0' || errno == ERANGE || v < INT_MIN || v > INT_MAX) {
    return false;
  }
  out = static_cast<int>(v);
  return true;
}

bool parse_bool_value(const std::string& raw, bool& out) {
  const std::string s = lower_trim(raw);
  if (s == "1" || s == "true" || s == "t" || s == "yes" || s == "on") {
    out = true;
    return true;
  }
  if (s == "0" || s == "false" || s == "f" || s == "no" || s == "off") {
    out = false;
    return true;
  }
  return false;
}

double normalize_epoch(double v) {
  // Accept milliseconds as a convenience.
  if (std::fabs(v) > 1e11 && std::fabs(v) < 1e14) return v / 1000.0;
  return v;
}

std::optional<double> parse_ts_string(std::string_view raw) {
  const std::string s = trim(raw);
  if (s.empty()) return std::nullopt;
  double numeric = 0.0;
  if (parse_double_strict(s, numeric)) return normalize_epoch(numeric);

  std::string text = s;
  // Drop a trailing timezone marker only when it is the plain UTC suffix.
  if (!text.empty() && (text.back() == 'Z' || text.back() == 'z')) text.pop_back();
  // Drop fractional seconds; parse_cst_datetime handles whole seconds.
  const size_t dot = text.find('.');
  if (dot != std::string::npos) text = text.substr(0, dot);
  if (text.size() == 10 && text[4] == '-' && text[7] == '-') {
    auto parsed = parse_cst_datetime(text + " 00:00");
    if (parsed) return static_cast<double>(*parsed);
  }
  if (auto parsed = parse_cst_datetime(text)) return static_cast<double>(*parsed);
  return std::nullopt;
}

std::optional<int64_t> parse_day(const std::string& raw) {
  const std::string s = trim(raw);
  auto parsed = parse_cst_datetime(s + " 00:00");
  if (!parsed) return std::nullopt;
  const std::string formatted = format_cst_datetime(*parsed);
  if (formatted.substr(0, 10) != s) return std::nullopt;
  return *parsed;
}

std::string normalize_trading_day_string(std::string raw) {
  raw = trim(raw);
  std::string digits;
  for (char c : raw) {
    if (c >= '0' && c <= '9') digits.push_back(c);
  }
  if (digits.size() == 8) return digits;
  return {};
}

std::string trading_day_from_number(double v) {
  if (!std::isfinite(v)) return {};
  const long long n = static_cast<long long>(std::llround(v));
  if (n <= 0) return {};
  char buf[32];
  std::snprintf(buf, sizeof(buf), "%08lld", n);
  return std::string(buf);
}

// ---------------------------------------------------------------------------
// Tick file loading (CSV / JSON)
// ---------------------------------------------------------------------------

struct CsvLevelCols {
  int px = -1;
  int vol = -1;
};

struct CsvSchema {
  int ts = -1;
  int last = -1;
  int symbol = -1;
  int trading_day = -1;
  int volume = -1;
  int open = -1;
  int high = -1;
  int low = -1;
  int pre_close = -1;
  int open_interest = -1;
  int upper_limit = -1;
  int lower_limit = -1;
  int bids = -1;
  int asks = -1;
  std::array<CsvLevelCols, kBookLevels> bid_cols{};
  std::array<CsvLevelCols, kBookLevels> ask_cols{};
};

std::string normalize_col_name(std::string_view raw) {
  std::string out;
  for (unsigned char c : raw) {
    if (std::isalnum(c)) out.push_back(static_cast<char>(std::tolower(c)));
  }
  return out;
}

bool is_known_col_name(const std::string& norm) {
  static const std::set<std::string> known = {
      "ts",       "timestamp", "time",     "datetime",   "date",       "last",
      "price",    "px",        "symbol",   "code",       "instrument", "tradingday",
      "day",      "volume",    "vol",      "open",       "high",       "low",
      "preclose", "openinterest", "oi",   "upperlimit", "lowerlimit", "bids",
      "asks"};
  if (known.find(norm) != known.end()) return true;
  if (norm.rfind("bid", 0) == 0 || norm.rfind("ask", 0) == 0) return true;
  return false;
}

// Returns the target slot for a level column, or nullptr.
int* level_column_target(CsvSchema& schema, char side, int idx, bool is_vol) {
  if (idx < 0 || idx >= kBookLevels) return nullptr;
  auto& level = side == 'b' ? schema.bid_cols[static_cast<size_t>(idx)]
                            : schema.ask_cols[static_cast<size_t>(idx)];
  return is_vol ? &level.vol : &level.px;
}

bool parse_levels_json(const Json& value, std::array<Level, kBookLevels>& out,
                       std::string& error) {
  if (!value.is_array()) {
    error = "盘口字段应为数组";
    return false;
  }
  const auto& arr = value.array();
  for (size_t i = 0; i < arr.size() && i < static_cast<size_t>(kBookLevels); ++i) {
    const Json& item = arr[i];
    double px = 0.0, vol = 0.0;
    if (item.is_object()) {
      auto get = [&](std::initializer_list<const char*> keys) -> const Json* {
        for (const char* k : keys) {
          if (item.contains(k)) return &item.at(k);
        }
        return nullptr;
      };
      const Json* p = get({"px", "price"});
      const Json* v = get({"vol", "volume", "qty"});
      if (p == nullptr || v == nullptr || !p->is_number() || !v->is_number()) {
        error = "盘口档位对象缺少 px/vol 数值";
        return false;
      }
      px = p->as_number();
      vol = v->as_number();
    } else if (item.is_array()) {
      const auto& pair = item.array();
      if (pair.size() < 2 || !pair[0].is_number() || !pair[1].is_number()) {
        error = "盘口档位数组应为 [px, vol]";
        return false;
      }
      px = pair[0].as_number();
      vol = pair[1].as_number();
    } else {
      error = "盘口档位形态非法";
      return false;
    }
    out[i] = Level{px, vol};
  }
  return true;
}

std::vector<std::string> parse_csv_line(const std::string& line, char delim) {
  std::vector<std::string> out;
  std::string cur;
  bool quoted = false;
  for (size_t i = 0; i < line.size(); ++i) {
    const char c = line[i];
    if (quoted) {
      if (c == '"') {
        if (i + 1 < line.size() && line[i + 1] == '"') {
          cur.push_back('"');
          ++i;
        } else {
          quoted = false;
        }
      } else {
        cur.push_back(c);
      }
    } else if (c == '"') {
      quoted = true;
    } else if (c == delim) {
      out.push_back(trim(cur));
      cur.clear();
    } else {
      cur.push_back(c);
    }
  }
  out.push_back(trim(cur));
  return out;
}

char detect_delimiter(const std::string& line) {
  char best = ',';
  int best_count = 0;
  for (char d : {',', '\t', ';'}) {
    int count = 0;
    bool quoted = false;
    for (char c : line) {
      if (c == '"') quoted = !quoted;
      if (!quoted && c == d) ++count;
    }
    if (count > best_count) {
      best_count = count;
      best = d;
    }
  }
  return best;
}

void apply_csv_header(const std::vector<std::string>& tokens, CsvSchema& schema) {
  for (size_t i = 0; i < tokens.size(); ++i) {
    const std::string name = normalize_col_name(tokens[i]);
    if (name.empty()) continue;
    if (name == "ts" || name == "timestamp" || name == "time" || name == "datetime" ||
        name == "date") {
      schema.ts = static_cast<int>(i);
    } else if (name == "last" || name == "price" || name == "px") {
      schema.last = static_cast<int>(i);
    } else if (name == "symbol" || name == "code" || name == "instrument") {
      schema.symbol = static_cast<int>(i);
    } else if (name == "tradingday" || name == "day") {
      schema.trading_day = static_cast<int>(i);
    } else if (name == "volume" || name == "vol") {
      schema.volume = static_cast<int>(i);
    } else if (name == "open") {
      schema.open = static_cast<int>(i);
    } else if (name == "high") {
      schema.high = static_cast<int>(i);
    } else if (name == "low") {
      schema.low = static_cast<int>(i);
    } else if (name == "preclose") {
      schema.pre_close = static_cast<int>(i);
    } else if (name == "openinterest" || name == "oi") {
      schema.open_interest = static_cast<int>(i);
    } else if (name == "upperlimit") {
      schema.upper_limit = static_cast<int>(i);
    } else if (name == "lowerlimit") {
      schema.lower_limit = static_cast<int>(i);
    } else if (name == "bids") {
      schema.bids = static_cast<int>(i);
    } else if (name == "asks") {
      schema.asks = static_cast<int>(i);
    } else if (name.rfind("bid", 0) == 0 || name.rfind("ask", 0) == 0) {
      const char side = name[0] == 'b' ? 'b' : 'a';
      std::string rest = name.substr(3);
      if (rest.empty()) continue;
      int idx = 0;
      bool have_idx = false;
      while (!rest.empty() && std::isdigit(static_cast<unsigned char>(rest[0]))) {
        idx = idx * 10 + (rest[0] - '0');
        rest.erase(rest.begin());
        have_idx = true;
      }
      if (!have_idx) continue;
      bool is_vol = (rest == "vol" || rest == "volume" || rest == "qty" || rest == "size");
      if (!rest.empty() && !is_vol && rest != "px" && rest != "price") continue;
      // Header indices are 1..5; internally levels are 0..4.
      int* target = level_column_target(schema, side, idx - 1, is_vol);
      if (target != nullptr) *target = static_cast<int>(i);
    }
  }
}

void apply_csv_default_schema(size_t ncols, CsvSchema& schema) {
  schema.ts = 0;
  schema.last = 1;
  if (ncols == 3) {
    schema.volume = 2;
    return;
  }
  if (ncols >= 6) {
    schema.bid_cols[0].px = 2;
    schema.bid_cols[0].vol = 3;
    schema.ask_cols[0].px = 4;
    schema.ask_cols[0].vol = 5;
  }
  if (ncols >= 7) schema.volume = 6;
  if (ncols >= 8) schema.symbol = 7;
  if (ncols >= 9) schema.trading_day = 8;
}

bool parse_csv_ticks(const std::string& text, std::vector<Tick>& out, std::string& error) {
  std::vector<std::string> lines;
  {
    size_t pos = 0;
    while (pos <= text.size()) {
      const size_t nl = text.find('\n', pos);
      std::string line = nl == std::string::npos ? text.substr(pos) : text.substr(pos, nl - pos);
      if (!line.empty() && line.back() == '\r') line.pop_back();
      lines.push_back(std::move(line));
      if (nl == std::string::npos) break;
      pos = nl + 1;
    }
  }
  size_t li = 0;
  if (!lines.empty() && lines[0].size() >= 3 &&
      static_cast<unsigned char>(lines[0][0]) == 0xEF &&
      static_cast<unsigned char>(lines[0][1]) == 0xBB &&
      static_cast<unsigned char>(lines[0][2]) == 0xBF) {
    lines[0].erase(0, 3);
  }
  while (li < lines.size()) {
    const std::string t = trim(lines[li]);
    if (t.empty() || t[0] == '#') {
      ++li;
      continue;
    }
    break;
  }
  if (li >= lines.size()) {
    error = "CSV 为空";
    return false;
  }

  const char delim = detect_delimiter(lines[li]);
  auto first_tokens = parse_csv_line(lines[li], delim);
  bool is_header = false;
  for (const auto& tok : first_tokens) {
    if (is_known_col_name(normalize_col_name(tok))) {
      is_header = true;
      break;
    }
  }
  CsvSchema schema;
  if (is_header) {
    apply_csv_header(first_tokens, schema);
    ++li;
  }
  if (schema.ts < 0 || schema.last < 0) {
    if (is_header) {
      error = "CSV 表头缺少 ts/last 列";
      return false;
    }
    apply_csv_default_schema(first_tokens.size(), schema);
  }

  for (; li < lines.size(); ++li) {
    const std::string raw_line = lines[li];
    const std::string trimmed_line = trim(raw_line);
    if (trimmed_line.empty() || trimmed_line[0] == '#') continue;
    const auto cells = parse_csv_line(raw_line, delim);
    auto cell = [&](int idx) -> std::string {
      if (idx < 0 || static_cast<size_t>(idx) >= cells.size()) return {};
      return cells[static_cast<size_t>(idx)];
    };
    auto optional_double = [&](int idx, double& dst, bool& present, const char* name) -> bool {
      const std::string raw = cell(idx);
      if (raw.empty()) {
        present = false;
        return true;
      }
      double v = 0.0;
      if (!parse_double_strict(raw, v)) {
        error = "CSV 第 " + std::to_string(li + 1) + " 行 " + name + " 不是数值: " + raw;
        return false;
      }
      dst = v;
      present = true;
      return true;
    };

    Tick t;
    const std::string ts_raw = cell(schema.ts);
    if (ts_raw.empty()) {
      error = "CSV 第 " + std::to_string(li + 1) + " 行缺少 ts";
      return false;
    }
    auto parsed_ts = parse_ts_string(ts_raw);
    if (!parsed_ts) {
      error = "CSV 第 " + std::to_string(li + 1) + " 行 ts 无法解析: " + ts_raw;
      return false;
    }
    t.ts = *parsed_ts;
    const std::string last_raw = cell(schema.last);
    double last_px = 0.0;
    if (last_raw.empty() || !parse_double_strict(last_raw, last_px) || last_px <= 0.0) {
      error = "CSV 第 " + std::to_string(li + 1) + " 行 last 必须为正数: " + last_raw;
      return false;
    }
    t.last = last_px;
    t.symbol = cell(schema.symbol);
    if (schema.trading_day >= 0) {
      const std::string td = cell(schema.trading_day);
      if (!td.empty()) {
        // Accept both "20261209" and "2026-12-09".
        std::string normalized = normalize_trading_day_string(td);
        if (normalized.empty()) {
          double v = 0.0;
          if (parse_double_strict(td, v)) normalized = trading_day_from_number(v);
        }
        t.trading_day = normalized;
      }
    }
    bool present = false;
    if (!optional_double(schema.volume, t.volume, present, "volume")) return false;
    if (!optional_double(schema.open, t.open, present, "open")) return false;
    if (!optional_double(schema.high, t.high, present, "high")) return false;
    if (!optional_double(schema.low, t.low, present, "low")) return false;
    if (!optional_double(schema.pre_close, t.pre_close, present, "pre_close")) return false;
    if (!optional_double(schema.open_interest, t.open_interest, present, "open_interest")) {
      return false;
    }
    if (!optional_double(schema.upper_limit, t.upper_limit, present, "upper_limit")) {
      return false;
    }
    if (!optional_double(schema.lower_limit, t.lower_limit, present, "lower_limit")) {
      return false;
    }
    for (int side = 0; side < 2; ++side) {
      const auto& cols = side == 0 ? schema.bid_cols : schema.ask_cols;
      auto& dst = side == 0 ? t.bids : t.asks;
      for (int i = 0; i < kBookLevels; ++i) {
        const auto& c = cols[static_cast<size_t>(i)];
        if (c.px < 0) continue;
        double px = 0.0, vol = 0.0;
        bool has_px = false, has_vol = false;
        if (!optional_double(c.px, px, has_px, side == 0 ? "bid_px" : "ask_px")) return false;
        if (!optional_double(c.vol, vol, has_vol, side == 0 ? "bid_vol" : "ask_vol")) {
          return false;
        }
        if (has_px) dst[static_cast<size_t>(i)] = Level{px, has_vol ? vol : 1e9};
      }
      const int json_col = side == 0 ? schema.bids : schema.asks;
      const std::string raw_json = cell(json_col);
      if (!raw_json.empty()) {
        Json parsed;
        std::string jerr;
        if (!Json::parse(raw_json, parsed, jerr)) {
          error = "CSV 第 " + std::to_string(li + 1) + " 行盘口 JSON 无效: " + jerr;
          return false;
        }
        std::string lerr;
        if (!parse_levels_json(parsed, dst, lerr)) {
          error = "CSV 第 " + std::to_string(li + 1) + " 行盘口无效: " + lerr;
          return false;
        }
      }
    }
    out.push_back(std::move(t));
  }
  return true;
}

bool parse_json_ticks(const std::string& text, std::vector<Tick>& out, std::string& error) {
  Json root;
  std::string jerr;
  if (!Json::parse(text, root, jerr)) {
    error = jerr;
    return false;
  }
  const Json::Array* arr = nullptr;
  Json single_holder;
  Json::Array singleton;
  if (root.is_array()) {
    arr = &root.array();
  } else if (root.is_object()) {
    if (root.at("ticks").is_array()) {
      arr = &root.at("ticks").array();
    } else if (root.at("data").is_array()) {
      arr = &root.at("data").array();
    } else if (root.contains("ts") || root.contains("last") || root.contains("price")) {
      single_holder = root;
      singleton.push_back(single_holder);
      arr = &singleton;
    } else {
      error = "JSON 根应为 tick 数组、{ticks:[...]} 或单个 tick 对象";
      return false;
    }
  } else {
    error = "JSON 根类型非法";
    return false;
  }

  size_t index = 0;
  for (const Json& item : *arr) {
    ++index;
    if (!item.is_object()) {
      error = "JSON tick #" + std::to_string(index) + " 不是对象";
      return false;
    }
    auto get = [&](std::initializer_list<const char*> keys) -> const Json* {
      for (const char* k : keys) {
        if (item.contains(k)) return &item.at(k);
      }
      return nullptr;
    };
    auto num = [&](std::initializer_list<const char*> keys, double def, bool required,
                   const char* name, double& dst) -> bool {
      const Json* v = get(keys);
      if (v == nullptr) {
        if (required) {
          error = "JSON tick #" + std::to_string(index) + " 缺少 " + name;
          return false;
        }
        dst = def;
        return true;
      }
      if (!v->is_number()) {
        error = "JSON tick #" + std::to_string(index) + " 的 " + name + " 不是数值";
        return false;
      }
      dst = v->as_number();
      return true;
    };

    Tick t;
    const Json* tsv = get({"ts", "timestamp", "time", "datetime"});
    if (tsv == nullptr) {
      error = "JSON tick #" + std::to_string(index) + " 缺少 ts";
      return false;
    }
    if (tsv->is_number()) {
      t.ts = normalize_epoch(tsv->as_number());
    } else if (tsv->is_string()) {
      auto parsed = parse_ts_string(tsv->as_string());
      if (!parsed) {
        error = "JSON tick #" + std::to_string(index) + " 的 ts 无法解析";
        return false;
      }
      t.ts = *parsed;
    } else {
      error = "JSON tick #" + std::to_string(index) + " 的 ts 类型非法";
      return false;
    }

    double last = 0.0;
    if (!num({"last", "price", "px"}, 0.0, true, "last", last)) return false;
    if (last <= 0.0) {
      error = "JSON tick #" + std::to_string(index) + " 的 last 必须为正数";
      return false;
    }
    t.last = last;
    if (!num({"open"}, 0.0, false, "open", t.open)) return false;
    if (!num({"high"}, 0.0, false, "high", t.high)) return false;
    if (!num({"low"}, 0.0, false, "low", t.low)) return false;
    if (!num({"pre_close", "preClose"}, 0.0, false, "pre_close", t.pre_close)) return false;
    if (!num({"volume", "vol"}, 0.0, false, "volume", t.volume)) return false;
    if (!num({"open_interest", "openInterest", "oi"}, 0.0, false, "open_interest",
             t.open_interest)) {
      return false;
    }
    if (!num({"upper_limit", "upperLimit"}, 0.0, false, "upper_limit", t.upper_limit)) {
      return false;
    }
    if (!num({"lower_limit", "lowerLimit"}, 0.0, false, "lower_limit", t.lower_limit)) {
      return false;
    }

    const Json* sym = get({"symbol", "code", "instrument"});
    if (sym != nullptr) {
      if (sym->is_string()) t.symbol = sym->as_string();
      else if (sym->is_number()) t.symbol = std::to_string(static_cast<long long>(sym->as_number()));
      else {
        error = "JSON tick #" + std::to_string(index) + " 的 symbol 类型非法";
        return false;
      }
    }
    const Json* td = get({"trading_day", "tradingDay", "day"});
    if (td != nullptr) {
      if (td->is_string()) {
        t.trading_day = normalize_trading_day_string(td->as_string());
      } else if (td->is_number()) {
        t.trading_day = trading_day_from_number(td->as_number());
      } else {
        error = "JSON tick #" + std::to_string(index) + " 的 trading_day 类型非法";
        return false;
      }
    }
    for (int side = 0; side < 2; ++side) {
      const Json* book = side == 0 ? get({"bids"}) : get({"asks"});
      if (book == nullptr) continue;
      std::string lerr;
      if (!parse_levels_json(*book, side == 0 ? t.bids : t.asks, lerr)) {
        error = "JSON tick #" + std::to_string(index) + " 盘口无效: " + lerr;
        return false;
      }
    }
    out.push_back(std::move(t));
  }
  return true;
}

bool read_text_file(const std::string& path, std::string& out, std::string& error) {
  std::ifstream in(path, std::ios::binary);
  if (!in) {
    error = path + ": 无法读取文件";
    return false;
  }
  std::ostringstream ss;
  ss << in.rdbuf();
  if (!in.good() && !in.eof()) {
    error = path + ": 读取失败";
    return false;
  }
  out = ss.str();
  return true;
}

bool load_ticks_file(const std::string& path, std::vector<Tick>& out, std::string& error) {
  std::string text;
  if (!read_text_file(path, text, error)) return false;
  size_t i = 0;
  if (text.size() >= 3 && static_cast<unsigned char>(text[0]) == 0xEF &&
      static_cast<unsigned char>(text[1]) == 0xBB &&
      static_cast<unsigned char>(text[2]) == 0xBF) {
    i = 3;
  }
  while (i < text.size() && std::isspace(static_cast<unsigned char>(text[i]))) ++i;
  if (i >= text.size()) {
    error = path + ": 文件为空";
    return false;
  }
  std::string load_error;
  bool ok = false;
  if (text.size() >= 3 && static_cast<unsigned char>(text[0]) == 0xEF &&
      static_cast<unsigned char>(text[1]) == 0xBB &&
      static_cast<unsigned char>(text[2]) == 0xBF) {
    text.erase(0, 3);
    i -= 3;
  }
  if (i >= text.size()) {
    error = path + ": 文件为空";
    return false;
  }
  if (text[i] == '[' || text[i] == '{') {
    ok = parse_json_ticks(text, out, load_error);
  } else {
    ok = parse_csv_ticks(text, out, load_error);
  }
  if (!ok) {
    error = path + ": " + load_error;
    return false;
  }
  return true;
}

// ---------------------------------------------------------------------------
// Tick feed backed by a sorted in-memory vector
// ---------------------------------------------------------------------------

class VectorTickFeed final : public TickFeed {
 public:
  explicit VectorTickFeed(std::vector<Tick> ticks) : all_(std::move(ticks)) {
    std::stable_sort(all_.begin(), all_.end(),
                     [](const Tick& a, const Tick& b) { return a.ts < b.ts; });
  }

  Expected<std::vector<Tick>> ticks(int64_t from, int64_t to) override {
    std::vector<Tick> out;
    for (const auto& t : all_) {
      const int64_t ti = static_cast<int64_t>(t.ts);
      if (ti >= from && ti < to) out.push_back(t);
    }
    return out;
  }

 private:
  std::vector<Tick> all_;
};

// ---------------------------------------------------------------------------
// Report building / serialization
// ---------------------------------------------------------------------------

double finite_or_zero(double v) { return std::isfinite(v) ? v : 0.0; }

Json number_json(double v) { return Json(finite_or_zero(v)); }

RStatsOut make_rstats(const Stats& st) {
  RStatsOut out;
  out.n = st.n;
  out.mean = st.mean_r;
  out.median = st.median_r;
  out.win = st.win_rate;
  out.t = st.t_stat;
  out.sum = st.sum_r;
  return out;
}

Json rstats_json(const RStatsOut& st) {
  Json::Object o;
  o["n"] = Json(st.n);
  o["mean"] = number_json(st.mean);
  o["median"] = number_json(st.median);
  o["win_pct"] = number_json(st.win);
  o["t"] = number_json(st.t);
  o["sum"] = number_json(st.sum);
  return Json(std::move(o));
}

Json symbol_out_json(const SymbolOut& x) {
  Json::Object o;
  o["symbol"] = Json(x.symbol);
  o["legs"] = Json(x.legs);
  o["rounds"] = Json(x.rounds);
  o["r"] = rstats_json(x.r);
  o["net_per_risk"] = number_json(x.net_per_risk);
  o["gross_pnl"] = number_json(x.gross_pnl);
  o["fees"] = number_json(x.fees);
  if (!x.exits.empty()) {
    Json::Object exits;
    for (const auto& [reason, count] : x.exits) exits[reason] = Json(count);
    o["exits"] = Json(std::move(exits));
  }
  return Json(std::move(o));
}

std::string csv_escape(const std::string& field) {
  bool need_quote = false;
  for (char c : field) {
    if (c == ',' || c == '"' || c == '\n' || c == '\r') {
      need_quote = true;
      break;
    }
  }
  if (!need_quote) return field;
  std::string out = "\"";
  for (char c : field) {
    if (c == '"') out += "\"\"";
    else out.push_back(c);
  }
  out.push_back('"');
  return out;
}

std::string format_double(double v, int precision) {
  char buf[64];
  std::snprintf(buf, sizeof(buf), "%.*f", precision, v);
  return std::string(buf);
}

// ---------------------------------------------------------------------------
// CLI / runner implementation
// ---------------------------------------------------------------------------

struct CliOptions {
  std::string symbol;
  std::string symbols_spec;
  std::string strategy;
  std::string param = "{}";
  std::string start = "2023-01-01";
  std::string end = "2026-11-01";
  double equity = 100000.0;
  double risk = 1000.0;
  double max_lots = 0.0;
  double margin_cap = 40.0;
  std::string tag;
  int flat_before = 30;
  int tf = 30;
  double fee_mult = 1.0;
  std::string out_csv;
  bool json = false;
  std::string report_json;
  bool verbose = false;
  std::string contract;
  std::string spec_file;
  bool dump_spec = false;
  bool list = false;
  bool help = false;
  std::vector<std::string> data_files;
  std::string td_url;
  std::string td_user = "root";
  std::string td_pass = "taosdata";
  std::string td_config;
  std::string cache_dir = default_cache_dir();
};

void print_usage() {
  std::printf(
      "用法: moon_runner -strategy NAME (-symbol CODE | -symbols CODE,CODE) [-data FILE | -td-url HOST[:PORT]] [选项]\n"
      "\n"
      "数据源（二选一；同时给 -data 时优先本地文件）：\n"
      "  -data PATH             tick 文件（CSV 或 JSON），可重复；也可写 SYMBOL=PATH\n"
      "                         CSV 表头支持 ts,last,symbol,trading_day,volume,bid1,bid1_vol,ask1,ask1_vol...\n"
      "                         JSON 支持 tick 对象数组或 {ticks:[{ts,last,bids:[{px,vol}],asks:[...]}]}\n"
      "  -td-url HOST[:PORT]    TDengine C 接口（libtaos）直连 ctp.market 主连表；默认端口 6030\n"
      "                         需要原生 taosd 地址（不支持 ws:// / http:// 的 6041 适配器地址）\n"
      "  -td-user USER          TDengine 用户名（默认 root）\n"
      "  -td-pass PASS          TDengine 密码（默认 taosdata）\n"
      "  -td-config DIR         可选 TDengine 客户端配置目录（含 taos.cfg；同 TAOS_CONFIG_DIR）\n"
      "  -cache DIR             合成 bar 本地缓存目录（默认 ~/.cache/moon；空=不缓存，TDengine 模式用）\n"
      "\n"
      "常用选项：\n"
      "  -symbol CODE           单品种回测（详细报告）\n"
      "  -symbols A,B           组合回测（共享账户/保证金；按代码排序）\n"
      "  -strategy NAME         策略名（-list 查看已注册策略）\n"
      "  -param JSON            策略参数 JSON（如 '{\"fast\":5,\"slow\":20}'）\n"
      "  -start YYYY-MM-DD      开始日期（CST，默认 2023-01-01）\n"
      "  -end YYYY-MM-DD        结束日期，不含当日（默认 2026-11-01）\n"
      "  -equity N              初始权益（默认 100000）\n"
      "  -risk N                单笔风险预算（元，默认 1000）\n"
      "  -maxlots N             手数上限（默认 0=不限）\n"
      "  -margin-cap PCT        保证金占用上限，占权益百分比（默认 40）\n"
      "  -flat-before MIN       时段结束前多少分钟强平（默认 30，0=关闭）\n"
      "  -tf MIN                合成周期（分钟，默认 30）\n"
      "  -fee-mult N            费率倍数（默认 1）\n"
      "  -tag TAG               多臂统计标签；空=按策略名+输入指纹自动生成\n"
      "  -contract CODE         具体合约（启用按合约/月份分化的规则）\n"
      "  -spec FILE             品种参数 JSON（原子校验后覆盖内置表）\n"
      "  -out FILE              逐笔明细 CSV 输出路径\n"
      "  -json                  以 JSON 报告输出到 stdout（替代文本报告）\n"
      "  -report-json FILE      另存 JSON 报告文件\n"
      "  -verbose               打印策略 signal/log\n"
      "  -list                  列出已注册策略\n"
      "  -dump-spec             导出当前品种规格为 JSON\n"
      "  -h, -help              显示本帮助\n");
}

bool parse_cli(int argc, char** argv, CliOptions& o, std::string& error) {
  auto fail = [&](const std::string& msg) {
    error = msg;
    return false;
  };
  for (int i = 1; i < argc; ++i) {
    std::string arg = argv[i];
    if (arg == "--") {
      if (i + 1 < argc) return fail("不支持位置参数: " + std::string(argv[i + 1]));
      break;
    }
    if (arg.size() < 2 || arg[0] != '-') return fail("不支持位置参数: " + arg);
    size_t lead = 1;
    if (arg.size() >= 2 && arg[1] == '-') lead = 2;
    std::string body = arg.substr(lead);
    if (body.empty()) return fail("空选项");
    std::string name = body;
    std::optional<std::string> inline_value;
    const size_t eq = body.find('=');
    if (eq != std::string::npos) {
      name = body.substr(0, eq);
      inline_value = body.substr(eq + 1);
    }
    for (char& c : name) {
      if (c == '_') c = '-';
      c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
    }
    auto need_value = [&]() -> std::optional<std::string> {
      if (inline_value) return inline_value;
      if (i + 1 < argc) return std::string(argv[++i]);
      return std::nullopt;
    };
    auto get_bool = [&](const char* flag, bool& dst) -> bool {
      if (!inline_value) {
        dst = true;
        return true;
      }
      bool parsed = false;
      if (!parse_bool_value(*inline_value, parsed)) {
        return fail(std::string("选项 -") + flag + " 需要布尔值");
      }
      dst = parsed;
      return true;
    };
    auto take_string = [&](const char* flag, std::string& dst) -> bool {
      auto v = need_value();
      if (!v) return fail(std::string("选项 -") + flag + " 缺少参数");
      dst = *v;
      return true;
    };
    auto take_double = [&](const char* flag, double& dst) -> bool {
      auto v = need_value();
      if (!v) return fail(std::string("选项 -") + flag + " 缺少参数");
      if (!parse_double_strict(*v, dst)) {
        return fail(std::string("选项 -") + flag + " 不是有效数值: " + *v);
      }
      return true;
    };
    auto take_int = [&](const char* flag, int& dst) -> bool {
      auto v = need_value();
      if (!v) return fail(std::string("选项 -") + flag + " 缺少参数");
      if (!parse_int_strict(*v, dst)) {
        return fail(std::string("选项 -") + flag + " 不是有效整数: " + *v);
      }
      return true;
    };

    if (name == "symbol") {
      if (!take_string("symbol", o.symbol)) return false;
    } else if (name == "symbols") {
      if (!take_string("symbols", o.symbols_spec)) return false;
    } else if (name == "strategy") {
      if (!take_string("strategy", o.strategy)) return false;
    } else if (name == "param") {
      if (!take_string("param", o.param)) return false;
    } else if (name == "start") {
      if (!take_string("start", o.start)) return false;
    } else if (name == "end") {
      if (!take_string("end", o.end)) return false;
    } else if (name == "equity") {
      if (!take_double("equity", o.equity)) return false;
    } else if (name == "risk") {
      if (!take_double("risk", o.risk)) return false;
    } else if (name == "maxlots" || name == "max-lots") {
      if (!take_double("maxlots", o.max_lots)) return false;
    } else if (name == "margin-cap") {
      if (!take_double("margin-cap", o.margin_cap)) return false;
    } else if (name == "tag") {
      if (!take_string("tag", o.tag)) return false;
    } else if (name == "flat-before") {
      if (!take_int("flat-before", o.flat_before)) return false;
    } else if (name == "tf") {
      if (!take_int("tf", o.tf)) return false;
    } else if (name == "fee-mult") {
      if (!take_double("fee-mult", o.fee_mult)) return false;
    } else if (name == "out") {
      if (!take_string("out", o.out_csv)) return false;
    } else if (name == "json") {
      if (!get_bool("json", o.json)) return false;
    } else if (name == "report-json") {
      if (!take_string("report-json", o.report_json)) return false;
    } else if (name == "verbose") {
      if (!get_bool("verbose", o.verbose)) return false;
    } else if (name == "contract") {
      if (!take_string("contract", o.contract)) return false;
    } else if (name == "spec") {
      if (!take_string("spec", o.spec_file)) return false;
    } else if (name == "dump-spec") {
      if (!get_bool("dump-spec", o.dump_spec)) return false;
    } else if (name == "list") {
      if (!get_bool("list", o.list)) return false;
    } else if (name == "data") {
      std::string path;
      if (!take_string("data", path)) return false;
      o.data_files.push_back(std::move(path));
    } else if (name == "help" || name == "h") {
      o.help = true;
    } else if (name == "td-url") {
      if (!take_string("td-url", o.td_url)) return false;
    } else if (name == "td-user") {
      if (!take_string("td-user", o.td_user)) return false;
    } else if (name == "td-pass") {
      if (!take_string("td-pass", o.td_pass)) return false;
    } else if (name == "td-config") {
      if (!take_string("td-config", o.td_config)) return false;
    } else if (name == "cache") {
      if (!take_string("cache", o.cache_dir)) return false;
    } else {
      return fail("未知选项: " + arg);
    }
  }
  return true;
}

Json spec_to_json(const Spec& s) {
  Json::Object o;
  o["code"] = Json(s.code);
  o["exchange"] = Json(s.exchange);
  o["mult"] = number_json(s.mult);
  o["marginRate"] = number_json(s.margin_rate);
  o["feeOpen"] = number_json(s.fee_open);
  o["feeClose"] = number_json(s.fee_close);
  o["feeToday"] = number_json(s.fee_today);
  if (s.fee_by_money) o["feeByMoney"] = Json(true);
  if (s.night_end != 0) o["nightEnd"] = Json(s.night_end);
  if (s.day_end != 0) o["dayEnd"] = Json(s.day_end);
  if (!s.rules.empty()) {
    Json::Array rules;
    for (const auto& r : s.rules) {
      Json::Object ro;
      if (!r.contracts.empty()) {
        Json::Array cs;
        for (const auto& c : r.contracts) cs.push_back(Json(c));
        ro["contracts"] = Json(std::move(cs));
      }
      if (!r.months.empty()) {
        Json::Array ms;
        for (int m : r.months) ms.push_back(Json(m));
        ro["months"] = Json(std::move(ms));
      }
      if (r.mult) ro["mult"] = number_json(*r.mult);
      if (r.margin_rate) ro["marginRate"] = number_json(*r.margin_rate);
      if (r.fee_open) ro["feeOpen"] = number_json(*r.fee_open);
      if (r.fee_close) ro["feeClose"] = number_json(*r.fee_close);
      if (r.fee_today) ro["feeToday"] = number_json(*r.fee_today);
      if (r.fee_by_money) ro["feeByMoney"] = Json(*r.fee_by_money);
      rules.push_back(Json(std::move(ro)));
    }
    o["rules"] = Json(std::move(rules));
  }
  return Json(std::move(o));
}

void print_dump_specs() {
  const SpecFile sf = dump_specs();
  Json::Object root;
  if (!sf.note.empty()) root["note"] = Json(sf.note);
  Json::Array specs;
  specs.reserve(sf.specs.size());
  for (const auto& s : sf.specs) specs.push_back(spec_to_json(s));
  root["specs"] = Json(std::move(specs));
  std::cout << Json(std::move(root)).dump(2) << "\n";
}

std::string fnv_hex(const std::string& payload) {
  uint64_t h = 1469598103934665603ULL;
  for (unsigned char c : payload) {
    h ^= static_cast<uint64_t>(c);
    h *= 1099511628211ULL;
  }
  char buf[32];
  std::snprintf(buf, sizeof(buf), "%016llx", static_cast<unsigned long long>(h));
  return std::string(buf);
}

std::string fmt_g(double v) {
  char buf[64];
  std::snprintf(buf, sizeof(buf), "%.12g", v);
  return std::string(buf);
}

std::string bool_str(bool v) { return v ? "true" : "false"; }

void hash_params(std::ostringstream& ss, const std::string& strategy, const Params& params) {
  ss << strategy << "|";
  for (const auto& [k, v] : params) ss << k << "=" << fmt_g(v) << ";";
}

std::string resolve_single_tag(const std::string& explicit_tag, const std::string& strategy,
                               const Params& params, const CliOptions& o,
                               const std::string& symbol, const Spec& base,
                               const Spec& eff, int64_t start_ts, int64_t end_ts) {
  if (!explicit_tag.empty()) return explicit_tag;
  std::ostringstream ss;
  hash_params(ss, strategy, params);
  ss << "|risk=" << fmt_g(o.risk) << "|maxlots=" << fmt_g(o.max_lots)
     << "|margincap=" << fmt_g(o.margin_cap) << "|feemult=" << fmt_g(o.fee_mult)
     << "|flat=" << o.flat_before << "|equity=" << fmt_g(o.equity) << "|sym=" << symbol
     << "|tf=" << o.tf << "|from=" << start_ts << "|to=" << end_ts
     << "|contract=" << o.contract << "|spec=" << o.spec_file << "|mult=" << fmt_g(eff.mult)
     << "|margin=" << fmt_g(eff.margin_rate) << "|feeOpen=" << fmt_g(eff.fee_open)
     << "|feeClose=" << fmt_g(eff.fee_close) << "|feeToday=" << fmt_g(eff.fee_today)
     << "|feeByMoney=" << bool_str(eff.fee_by_money) << "|nightEnd=" << eff.night_end
     << "|dayEnd=" << eff.day_end << "|rules=" << base.rules.size();
  return strategy + ":" + fnv_hex(ss.str());
}

std::string resolve_portfolio_tag(const std::string& explicit_tag,
                                  const std::string& strategy, const Params& params,
                                  const CliOptions& o,
                                  const std::vector<std::string>& symbols,
                                  const std::vector<Spec>& base_specs,
                                  const std::vector<Spec>& eff_specs, int64_t start_ts,
                                  int64_t end_ts) {
  if (!explicit_tag.empty()) return explicit_tag;
  std::ostringstream ss;
  hash_params(ss, strategy, params);
  ss << "|risk=" << fmt_g(o.risk) << "|maxlots=" << fmt_g(o.max_lots)
     << "|margincap=" << fmt_g(o.margin_cap) << "|feemult=" << fmt_g(o.fee_mult)
     << "|flat=" << o.flat_before << "|equity=" << fmt_g(o.equity) << "|tf=" << o.tf
     << "|from=" << start_ts << "|to=" << end_ts << "|spec=" << o.spec_file;
  for (size_t i = 0; i < symbols.size(); ++i) {
    const Spec& eff = eff_specs[i];
    ss << "|sym=" << symbols[i] << ";mult=" << fmt_g(eff.mult)
       << ";margin=" << fmt_g(eff.margin_rate) << ";feeOpen=" << fmt_g(eff.fee_open)
       << ";feeClose=" << fmt_g(eff.fee_close) << ";feeToday=" << fmt_g(eff.fee_today)
       << ";feeByMoney=" << bool_str(eff.fee_by_money) << ";nightEnd=" << eff.night_end
       << ";dayEnd=" << eff.day_end << ";contract=" << o.contract;
  }
  (void)base_specs;
  return strategy + ":" + fnv_hex(ss.str());
}

void print_result_stats(const Result& res) {
  const Stats st = calc_stats(rs(res.trades));
  std::printf("\n单笔总R   n=%d  均值=%+.4f  中位=%+.4f  胜率=%.1f%%  t=%+.2f  合计=%+.1f\n",
              st.n, st.mean_r, st.median_r, st.win_rate, st.t_stat, st.sum_r);
  std::printf("扣费后    净利/总风险额 = %+.4f  ← 与权益同号，可直接对照毛R\n",
              net_per_risk(res.trades));
  auto [a, b] = split_half(res.trades);
  std::printf("前后半    前半=%+.4f（n=%d）  后半=%+.4f（n=%d）  同号=%s\n", a.mean_r, a.n,
              b.mean_r, b.n, ((a.mean_r >= 0.0) == (b.mean_r >= 0.0)) ? "true" : "false");

  double gross = 0.0;
  for (const auto& t : res.trades) {
    gross += (t.exit_px - t.entry_px) * static_cast<double>(dir_to_int(t.dir)) * t.lots;
  }
  const double ret_pct =
      res.init_equity > 0.0 ? 100.0 * (res.end_equity / res.init_equity - 1.0) : 0.0;
  std::printf("\n权益      %.2f → %.2f  （%+.2f%%，%.1f 元）\n", res.init_equity,
              res.end_equity, ret_pct, res.end_equity - res.init_equity);
  std::printf("最大回撤   %.2f%%\n", res.max_dd);
  const RiskStats& rk = res.risk;
  std::printf(
      "风险指标   年化=%+.1f%%  波动=%.1f%%  夏普=%+.2f  索提诺=%+.2f  Calmar=%+.2f\n",
      rk.annual_return, rk.annual_vol, rk.sharpe, rk.sortino, rk.calmar);
  std::printf(
      "           交易日 %d 天（其中活跃 %d 天，盈利占比 %.1f%%）；夏普按全部交易日算，含无交易的零收益日\n",
      rk.days, rk.active_days, rk.win_days);
  if (gross > 0.0) {
    std::printf("成本       手续费 %.2f 元 = 毛利的 %.1f%%（毛利 %.2f 元）\n", res.fees,
                100.0 * res.fees / gross, gross);
  } else {
    std::printf("成本       手续费 %.2f 元（毛利为负 %.2f 元，无从谈占比）\n", res.fees, gross);
  }

  std::map<ExitReason, int> cnt;
  for (const auto& t : res.trades) ++cnt[t.reason];
  std::printf("出场原因  ");
  for (ExitReason r : {ExitReason::Stop, ExitReason::Target, ExitReason::Flat,
                       ExitReason::Signal, ExitReason::End}) {
    auto it = cnt.find(r);
    if (it != cnt.end() && it->second > 0) {
      std::printf("%s=%d ", std::string(to_string(r)).c_str(), it->second);
    }
  }
  std::printf("\n");
  if (!res.warnings.empty()) {
    std::printf("警告 %zu 条，首条：%s\n", res.warnings.size(), res.warnings[0].c_str());
  }
}

void print_report_single(const CliOptions& o, const std::string& symbol, bool from_cache,
                         const Result& res) {
  std::printf("== %s / %s  %s → %s  tf=%dm  fee×%.2f  成交=次根首笔tick盘口 ==\n",
              o.strategy.c_str(), symbol.c_str(), o.start.c_str(), o.end.c_str(), o.tf,
              o.fee_mult);
  std::printf("bar 数据   %s（缓存目录：%s）\n",
              from_cache ? "本地缓存命中" : "tick 现合成", o.cache_dir.c_str());
  std::printf("bars=%d  腿=%d  回合=%d  被拒开仓=%d\n", res.bars,
              static_cast<int>(res.trades.size()),
              static_cast<int>(rs(res.trades).size()), res.rejected);
  print_result_stats(res);
}

void print_report_portfolio(const CliOptions& o, const std::vector<std::string>& symbols,
                            const std::map<std::string, bool>& bar_cache,
                            const Result& res) {
  std::printf("== %s / %s（组合，共享账户）  %s → %s  tf=%dm  fee×%.2f  成交=次根首笔tick盘口 ==\n",
              o.strategy.c_str(), join(symbols, ",").c_str(), o.start.c_str(), o.end.c_str(),
              o.tf, o.fee_mult);
  bool all_cached = !symbols.empty();
  for (const auto& s : symbols) {
    auto it = bar_cache.find(s);
    const bool hit = it != bar_cache.end() && it->second;
    all_cached = all_cached && hit;
  }
  std::printf("bar 数据   %s（缓存目录：%s）\n",
              all_cached ? "本地缓存命中" : "tick 现合成", o.cache_dir.c_str());
  for (const auto& s : symbols) {
    auto it = bar_cache.find(s);
    const bool hit = it != bar_cache.end() && it->second;
    std::printf("           %s: %s\n", s.c_str(), hit ? "缓存命中" : "tick 现合成");
  }
  std::printf("bars=%d（各品种合计）  腿=%d  回合=%d  被拒开仓=%d\n", res.bars,
              static_cast<int>(res.trades.size()),
              static_cast<int>(rs(res.trades).size()), res.rejected);
  print_result_stats(res);

  const auto outs = build_symbol_outs(res.trades, symbols);
  if (!outs.empty()) {
    std::printf("\n分品种\n");
    for (const auto& x : outs) {
      std::printf("  %-6s n=%-4d 均值=%+.4f 胜率=%5.1f%% 净/风险=%+.4f 毛利=%+.2f 手续费=%.2f\n",
                  x.symbol.c_str(), x.r.n, x.r.mean, x.r.win, x.net_per_risk, x.gross_pnl,
                  x.fees);
    }
  }
}

struct LoadedFile {
  std::string path;
  std::string symbol_override;
  std::vector<Tick> ticks;
};

bool split_data_arg(const std::string& raw, std::string& symbol, std::string& path) {
  const size_t eq = raw.find('=');
  if (eq == std::string::npos || eq == 0 || eq + 1 >= raw.size()) {
    path = raw;
    return true;
  }
  std::string candidate = raw.substr(0, eq);
  bool ident = true;
  for (unsigned char c : candidate) {
    if (!std::isalnum(c) && c != '_' && c != '-') {
      ident = false;
      break;
    }
  }
  if (!ident) {
    path = raw;
    return true;
  }
  symbol = lower_trim(candidate);
  path = raw.substr(eq + 1);
  return true;
}

std::string format_codes(const std::vector<std::string>& codes) {
  std::string out = "[";
  for (size_t i = 0; i < codes.size(); ++i) {
    if (i > 0) out += ", ";
    out += codes[i];
  }
  out += "]";
  return out;
}

int fail_cli(const std::string& message) {
  std::fprintf(stderr, "bt: %s\n", message.c_str());
  return 1;
}

}  // namespace

// ---------------------------------------------------------------------------
// Public runner helpers
// ---------------------------------------------------------------------------

std::vector<std::string> parse_symbols(std::string_view text) {
  std::set<std::string> seen;
  for (const auto& part : split_char(text, ',')) {
    const std::string s = lower_trim(part);
    if (s.empty()) continue;
    seen.insert(s);
  }
  return std::vector<std::string>(seen.begin(), seen.end());
}

std::vector<SymbolOut> build_symbol_outs(const std::vector<Trade>& trades,
                                         const std::vector<std::string>& symbols) {
  std::map<std::string, std::vector<Trade>> groups;
  for (const auto& t : trades) groups[t.symbol].push_back(t);
  std::set<std::string> codes;
  for (const auto& code : symbols) codes.insert(code);
  for (const auto& [code, ts] : groups) codes.insert(code);
  (void)groups;
  std::vector<SymbolOut> out;
  out.reserve(codes.size());
  for (const auto& code : codes) {
    auto it = groups.find(code);
    const std::vector<Trade> empty;
    const auto& ts = it == groups.end() ? empty : it->second;
    const Stats st = calc_stats(rs(ts));
    double gross = 0.0, fees = 0.0;
    std::map<std::string, int> exits;
    for (const auto& t : ts) {
      gross += (t.exit_px - t.entry_px) * static_cast<double>(dir_to_int(t.dir)) * t.lots;
      fees += t.fees;
      ++exits[std::string(to_string(t.reason))];
    }
    SymbolOut x;
    x.symbol = code;
    x.legs = static_cast<int>(ts.size());
    x.rounds = st.n;
    x.r = make_rstats(st);
    x.net_per_risk = net_per_risk(ts);
    x.gross_pnl = gross;
    x.fees = fees;
    x.exits = std::move(exits);
    out.push_back(std::move(x));
  }
  return out;
}

Report build_report(const std::string& strategy, const std::vector<std::string>& symbols,
                    const std::string& start, const std::string& end, int tf, double fee_mult,
                    bool portfolio, const std::map<std::string, bool>& bar_cache,
                    const Result& res) {
  Report rep;
  rep.strategy = strategy;
  rep.symbol = join(symbols, ",");
  rep.start = start;
  rep.end = end;
  rep.tf = tf;
  rep.fee_mult = fee_mult;

  bool all_cached = !symbols.empty();
  for (const auto& s : symbols) {
    auto it = bar_cache.find(s);
    if (it == bar_cache.end() || !it->second) all_cached = false;
  }
  rep.bar_from_cache = all_cached;

  const Stats st = calc_stats(rs(res.trades));
  const auto half = split_half(res.trades);
  double gross = 0.0;
  for (const auto& t : res.trades) {
    gross += (t.exit_px - t.entry_px) * static_cast<double>(dir_to_int(t.dir)) * t.lots;
  }
  const double fee_over_gross = gross > 0.0 ? 100.0 * res.fees / gross : 0.0;

  rep.bars = res.bars;
  rep.legs = static_cast<int>(res.trades.size());
  rep.rounds = st.n;
  rep.rejected = res.rejected;
  rep.r = make_rstats(st);
  rep.net_per_risk = net_per_risk(res.trades);
  rep.half.first_mean = half.first.mean_r;
  rep.half.first_n = half.first.n;
  rep.half.second_mean = half.second.mean_r;
  rep.half.second_n = half.second.n;
  rep.half.same_sign = (half.first.mean_r >= 0.0) == (half.second.mean_r >= 0.0);
  rep.equity.init = res.init_equity;
  rep.equity.end = res.end_equity;
  rep.equity.return_pct =
      res.init_equity > 0.0 ? 100.0 * (res.end_equity / res.init_equity - 1.0) : 0.0;
  rep.equity.max_dd_pct = res.max_dd;
  rep.risk.days = res.risk.days;
  rep.risk.active_days = res.risk.active_days;
  rep.risk.win_days_pct = res.risk.win_days;
  rep.risk.annual_return_pct = res.risk.annual_return;
  rep.risk.annual_vol_pct = res.risk.annual_vol;
  rep.risk.sharpe = res.risk.sharpe;
  rep.risk.sortino = res.risk.sortino;
  rep.risk.calmar = res.risk.calmar;
  rep.cost.fees = res.fees;
  rep.cost.fee_pct_equity =
      res.init_equity > 0.0 ? 100.0 * res.fees / res.init_equity : 0.0;
  rep.cost.gross_pnl = gross;
  rep.cost.fee_over_gross_pct = fee_over_gross;
  for (const auto& t : res.trades) ++rep.exits[std::string(to_string(t.reason))];
  rep.warnings = res.warnings;

  if (portfolio) {
    rep.symbols = symbols;
    std::map<std::string, bool> by_sym;
    for (const auto& s : symbols) {
      auto it = bar_cache.find(s);
      by_sym[s] = it != bar_cache.end() && it->second;
    }
    rep.bar_cache_by_symbol = std::move(by_sym);
    rep.per_symbol = build_symbol_outs(res.trades, symbols);
  }
  return rep;
}

Json report_to_json(const Report& rep) {
  Json::Object o;
  o["strategy"] = Json(rep.strategy);
  o["symbol"] = Json(rep.symbol);
  o["start"] = Json(rep.start);
  o["end"] = Json(rep.end);
  o["tf"] = Json(rep.tf);
  o["fee_mult"] = number_json(rep.fee_mult);
  o["bar_from_cache"] = Json(rep.bar_from_cache);
  if (rep.symbols) {
    Json::Array arr;
    for (const auto& s : *rep.symbols) arr.push_back(Json(s));
    o["symbols"] = Json(std::move(arr));
  }
  if (rep.bar_cache_by_symbol) {
    Json::Object by_sym;
    for (const auto& [s, hit] : *rep.bar_cache_by_symbol) by_sym[s] = Json(hit);
    o["bar_cache_by_symbol"] = Json(std::move(by_sym));
  }
  if (rep.per_symbol) {
    Json::Array arr;
    for (const auto& x : *rep.per_symbol) arr.push_back(symbol_out_json(x));
    o["per_symbol"] = Json(std::move(arr));
  }
  o["bars"] = Json(rep.bars);
  o["legs"] = Json(rep.legs);
  o["rounds"] = Json(rep.rounds);
  o["rejected"] = Json(rep.rejected);
  o["r"] = rstats_json(rep.r);
  o["net_per_risk"] = number_json(rep.net_per_risk);
  {
    Json::Object h;
    h["first_mean"] = number_json(rep.half.first_mean);
    h["first_n"] = Json(rep.half.first_n);
    h["second_mean"] = number_json(rep.half.second_mean);
    h["second_n"] = Json(rep.half.second_n);
    h["same_sign"] = Json(rep.half.same_sign);
    o["half"] = Json(std::move(h));
  }
  {
    Json::Object eq;
    eq["init"] = number_json(rep.equity.init);
    eq["end"] = number_json(rep.equity.end);
    eq["return_pct"] = number_json(rep.equity.return_pct);
    eq["max_dd_pct"] = number_json(rep.equity.max_dd_pct);
    o["equity"] = Json(std::move(eq));
  }
  {
    Json::Object rk;
    rk["days"] = Json(rep.risk.days);
    rk["active_days"] = Json(rep.risk.active_days);
    rk["win_days_pct"] = number_json(rep.risk.win_days_pct);
    rk["annual_return_pct"] = number_json(rep.risk.annual_return_pct);
    rk["annual_vol_pct"] = number_json(rep.risk.annual_vol_pct);
    rk["sharpe"] = number_json(rep.risk.sharpe);
    rk["sortino"] = number_json(rep.risk.sortino);
    rk["calmar"] = number_json(rep.risk.calmar);
    o["risk"] = Json(std::move(rk));
  }
  {
    Json::Object cost;
    cost["fees"] = number_json(rep.cost.fees);
    cost["fee_pct_equity"] = number_json(rep.cost.fee_pct_equity);
    cost["gross_pnl"] = number_json(rep.cost.gross_pnl);
    cost["fee_over_gross_pct"] = number_json(rep.cost.fee_over_gross_pct);
    o["cost"] = Json(std::move(cost));
  }
  {
    Json::Object exits;
    for (const auto& [reason, count] : rep.exits) exits[reason] = Json(count);
    o["exits"] = Json(std::move(exits));
  }
  if (!rep.warnings.empty()) {
    Json::Array arr;
    for (const auto& w : rep.warnings) arr.push_back(Json(w));
    o["warnings"] = Json(std::move(arr));
  }
  return Json(std::move(o));
}

std::string report_json_string(const Report& report) {
  return report_to_json(report).dump(2);
}

bool write_report_json(const std::string& path, const Report& report, std::string& error) {
  std::ofstream out(path, std::ios::binary | std::ios::trunc);
  if (!out) {
    error = path + ": 无法创建文件";
    return false;
  }
  out << report_json_string(report) << '\n';
  out.flush();
  if (!out) {
    error = path + ": 写入失败";
    return false;
  }
  return true;
}

bool write_trades_csv(const std::string& path, const std::vector<Trade>& trades,
                      std::string& error) {
  std::ofstream out(path, std::ios::binary | std::ios::trunc);
  if (!out) {
    error = path + ": 无法创建文件";
    return false;
  }
  out << "tag,openId,symbol,seq,dir,entryTs,exitTs,entryPx,exitPx,lots,stopPx,risk,r,fees,reason\n";
  for (const auto& t : trades) {
    out << csv_escape(t.tag) << ',' << t.open_id << ',' << csv_escape(t.symbol) << ',' << t.seq
        << ',' << dir_to_int(t.dir) << ',' << t.entry_ts << ',' << t.exit_ts << ','
        << format_double(t.entry_px, 4) << ',' << format_double(t.exit_px, 4) << ','
        << format_double(t.lots, 4) << ',' << format_double(t.stop_px, 4) << ','
        << format_double(t.risk, 4) << ',' << format_double(t.r, 4) << ','
        << format_double(t.fees, 2) << ',' << csv_escape(std::string(to_string(t.reason)))
        << '\n';
  }
  out.flush();
  if (!out) {
    error = path + ": 写入失败";
    return false;
  }
  return true;
}

int runner_main(int argc, char** argv) {
  CliOptions o;
  std::string parse_error;
  if (!parse_cli(argc, argv, o, parse_error)) return fail_cli(parse_error);
  if (o.help) {
    print_usage();
    return 0;
  }
  if (o.list) {
    std::printf("已注册策略：%s\n", format_codes(strategy_names()).c_str());
    return 0;
  }
  if (o.dump_spec) {
    print_dump_specs();
    return 0;
  }

  if (o.strategy.empty()) return fail_cli("必须给 -strategy（-list 查看）");
  if (!o.symbol.empty() && !o.symbols_spec.empty()) {
    return fail_cli("-symbol 与 -symbols 只能给一个");
  }
  const bool portfolio_mode = !o.symbols_spec.empty();
  std::vector<std::string> symbols;
  if (portfolio_mode) {
    symbols = parse_symbols(o.symbols_spec);
    if (symbols.empty()) return fail_cli("-symbols 为空");
  } else {
    const std::string sym = lower_trim(o.symbol);
    if (sym.empty()) return fail_cli("必须给 -symbol 或 -symbols");
    symbols.push_back(sym);
  }

  if (!o.spec_file.empty()) {
    auto loaded = load_spec_file(o.spec_file);
    if (!loaded) return fail_cli("加载品种参数失败：" + loaded.error());
    std::fprintf(stderr, "品种参数：%s 载入 %zu 个（%s）\n", o.spec_file.c_str(),
                 loaded->size(), format_codes(*loaded).c_str());
  }
  if (!portfolio_mode && symbols.size() > 1) {
    // defensive; parse of single symbol always yields one
    return fail_cli("内部错误：单品种模式解析出多个代码");
  }
  if (portfolio_mode && !o.contract.empty() && symbols.size() > 1) {
    std::fprintf(stderr,
                 "注意：-contract %s 会作用到组合里所有品种，只有代码匹配的规则会命中\n",
                 o.contract.c_str());
  }

  auto start_opt = parse_day(o.start);
  if (!start_opt) return fail_cli("start: 日期格式应为 YYYY-MM-DD");
  auto end_opt = parse_day(o.end);
  if (!end_opt) return fail_cli("end: 日期格式应为 YYYY-MM-DD");
  const int64_t start_ts = *start_opt;
  const int64_t end_ts = *end_opt;
  if (end_ts <= start_ts) return fail_cli("end 必须晚于 start");
  if (o.tf <= 0) return fail_cli("tf 必须 > 0");
  const bool file_mode = !o.data_files.empty();
  if (!file_mode && o.td_url.empty()) {
    return fail_cli("必须给 -data <tick CSV/JSON 文件> 或 -td-url <TDengine 地址>");
  }
  if (!file_mode) {
    auto endpoint = parse_td_endpoint(o.td_url);
    if (!endpoint) return fail_cli("td-url: " + endpoint.error());
    if (!TDFeed::available()) {
      return fail_cli(
          "当前构建未启用 TDengine C 接口；请安装 libtaos 头文件/库后重新配置"
          "（-DTAOS_INCLUDE_DIR=... -DTAOS_LIBRARY=...）");
    }
    if (!o.td_config.empty()) td_set_config_dir(o.td_config);
  }

  // Strategy creation + param handling.
  auto strat_exp = new_strategy(o.strategy);
  if (!strat_exp) return fail_cli(strat_exp.error());
  auto strategy = std::move(strat_exp.value());

  Params params;
  {
    Json pj;
    std::string jerr;
    if (!Json::parse(o.param, pj, jerr) || !pj.is_object()) {
      return fail_cli("param JSON 解析失败：" + (jerr.empty() ? "根必须为对象" : jerr));
    }
    for (const auto& [k, v] : pj.object()) {
      if (!v.is_number()) {
        return fail_cli("param JSON 解析失败：参数 \"" + k + "\" 必须为数值");
      }
      params[k] = v.as_number();
    }
  }
  params = fill_defaults(*strategy, params);
  const Status init_st = strategy->init(params);
  if (!init_st.is_ok()) return fail_cli("策略 Init 失败：" + init_st.message);

  double tp_frac = 1.0;
  {
    auto it = params.find("tpFrac");
    if (it != params.end()) tp_frac = it->second;
  }
  if (tp_frac <= 0.0) tp_frac = 1.0;

  // Resolve specs for requested symbols.
  std::vector<Spec> base_specs;
  std::vector<Spec> eff_specs;
  std::map<std::string, std::vector<Tick>> pool;
  std::vector<Tick> anonymous;
  for (const auto& sym : symbols) {
    auto sp = lookup_spec(sym);
    if (!sp) {
      return fail_cli("未知品种 \"" + sym + "\"（内置：" + join(builtin_codes(), ", ") + "）");
    }
    Status st = sp->validate();
    if (!st.is_ok()) return fail_cli("moon: " + st.message);
    base_specs.push_back(*sp);
    eff_specs.push_back(sp->effective(o.contract));
  }

  if (file_mode) {
    // Load tick files.
    for (const auto& raw : o.data_files) {
      std::string override_symbol;
      std::string path;
      split_data_arg(raw, override_symbol, path);
      std::vector<Tick> ticks;
      std::string lerr;
      if (!load_ticks_file(path, ticks, lerr)) return fail_cli("数据文件加载失败：" + lerr);
      for (auto& t : ticks) {
        if (!override_symbol.empty()) t.symbol = override_symbol;
        const std::string sym = lower_trim(t.symbol);
        if (sym.empty()) {
          anonymous.push_back(std::move(t));
        } else {
          t.symbol = sym;
          pool[sym].push_back(std::move(t));
        }
      }
    }
    if (!anonymous.empty()) {
      if (!portfolio_mode || symbols.size() == 1) {
        auto& dst = pool[symbols[0]];
        for (auto& t : anonymous) {
          t.symbol = symbols[0];
          dst.push_back(std::move(t));
        }
        anonymous.clear();
      } else {
        return fail_cli(
            "组合回测的 tick 必须标明品种：文件内加 symbol 列/字段，或用 -data SYMBOL=PATH");
      }
    }
  }

  std::map<std::string, bool> bar_cache;
  for (const auto& sym : symbols) bar_cache[sym] = false;

  const int64_t bar_seconds = static_cast<int64_t>(o.tf) * 60;
  std::vector<std::unique_ptr<TickFeed>> feeds;
  std::vector<TickFeed*> feed_ptrs;
  std::vector<std::vector<Bar>> symbol_bars;
  feeds.reserve(symbols.size());
  feed_ptrs.reserve(symbols.size());
  symbol_bars.reserve(symbols.size());

  std::vector<std::string> pool_codes;
  if (file_mode) {
    for (const auto& [k, v] : pool) pool_codes.push_back(k);
  }

  for (size_t si = 0; si < symbols.size(); ++si) {
    const std::string& sym = symbols[si];
    if (file_mode) {
      std::vector<Tick> ticks;
      auto it = pool.find(sym);
      if (it != pool.end()) ticks = std::move(it->second);
      if (ticks.empty()) {
        return fail_cli(
            "品种 \"" + sym + "\" 在数据文件中没有 tick" +
            (pool_codes.empty() ? std::string()
                                : "（文件里有的品种：" + join(pool_codes, ", ") + "）"));
      }
      std::stable_sort(ticks.begin(), ticks.end(),
                       [](const Tick& a, const Tick& b) { return a.ts < b.ts; });
      bool has_vol = false;
      for (const auto& t : ticks) {
        if (t.volume > 0.0) {
          has_vol = true;
          break;
        }
      }
      if (!has_vol) {
        for (size_t i = 0; i < ticks.size(); ++i) {
          ticks[i].volume = static_cast<double>(i + 1);
        }
        std::fprintf(stderr,
                     "注意：%s 的 tick volume 为空/全 0，已按序号合成 volume 以合成 bar\n",
                     sym.c_str());
      }
      std::vector<Tick> window;
      window.reserve(ticks.size());
      for (const auto& t : ticks) {
        const int64_t ti = static_cast<int64_t>(t.ts);
        if (ti >= start_ts && ti < end_ts) window.push_back(t);
      }
      if (window.empty()) return fail_cli(sym + ": 区间内没有 tick");
      std::vector<Bar> bars = aggregate_ticks(window, bar_seconds);
      std::vector<Bar> kept;
      for (auto& b : bars) {
        if (b.start >= start_ts && b.start < end_ts) kept.push_back(std::move(b));
      }
      if (kept.empty()) return fail_cli(sym + ": 区间内 tick 合成不出 bar");
      auto feed = std::make_unique<VectorTickFeed>(std::move(ticks));
      feed_ptrs.push_back(feed.get());
      feeds.push_back(std::move(feed));
      symbol_bars.push_back(std::move(kept));
    } else {
      auto feed_exp = TDFeed::create(o.td_url, o.td_user, o.td_pass, sym, eff_specs[si].mult);
      if (!feed_exp) return fail_cli(sym + ": tick 源不可用：" + feed_exp.error());
      auto feed = std::move(feed_exp.value());
      if (portfolio_mode) feed->set_cache_window(2, 2);
      bool from_cache = false;
      auto bars_exp =
          feed->bars_cached(o.cache_dir, sym, start_ts, end_ts, bar_seconds, &from_cache);
      feed->reset();
      if (!bars_exp) return fail_cli(sym + ": tick 合成 bar 失败：" + bars_exp.error());
      if (bars_exp->empty()) return fail_cli(sym + ": 区间内 tick 合成不出 bar");
      bar_cache[sym] = from_cache;
      TickFeed* feed_ptr = feed.get();
      feeds.push_back(std::move(feed));
      feed_ptrs.push_back(feed_ptr);
      symbol_bars.push_back(std::move(bars_exp.value()));
    }
  }

  Result result;
  if (!portfolio_mode) {
    Config cfg;
    cfg.spec = eff_specs[0];
    cfg.bars = std::move(symbol_bars[0]);
    cfg.init_equity = o.equity;
    cfg.risk_money = o.risk;
    cfg.max_lots = o.max_lots;
    cfg.margin_cap_pct = o.margin_cap;
    cfg.fee_mult = o.fee_mult;
    cfg.flat_before = o.flat_before;
    cfg.target_frac = tp_frac;
    cfg.feed = feed_ptrs[0];
    cfg.bar_seconds = bar_seconds;
    cfg.from = start_ts;
    cfg.to = end_ts;
    cfg.verbose = o.verbose;
    cfg.contract = o.contract;
    cfg.tag = resolve_single_tag(o.tag, o.strategy, params, o, symbols[0], base_specs[0],
                                 eff_specs[0], start_ts, end_ts);
    auto out = run(*strategy, std::move(cfg));
    if (!out) return fail_cli("回测失败：" + out.error());
    result = std::move(out).value();
  } else {
    std::vector<SymbolConfig> syms_cfg;
    syms_cfg.reserve(symbols.size());
    for (size_t si = 0; si < symbols.size(); ++si) {
      SymbolConfig sc;
      sc.spec = eff_specs[si];
      sc.bars = std::move(symbol_bars[si]);
      sc.feed = feed_ptrs[si];
      sc.contract = o.contract;
      syms_cfg.push_back(std::move(sc));
    }
    PortfolioConfig pcfg;
    pcfg.symbols = std::move(syms_cfg);
    pcfg.init_equity = o.equity;
    pcfg.risk_money = o.risk;
    pcfg.max_lots = o.max_lots;
    pcfg.margin_cap_pct = o.margin_cap;
    pcfg.fee_mult = o.fee_mult;
    pcfg.flat_before = o.flat_before;
    pcfg.target_frac = tp_frac;
    pcfg.bar_seconds = bar_seconds;
    pcfg.from = start_ts;
    pcfg.to = end_ts;
    pcfg.verbose = o.verbose;
    pcfg.tag = resolve_portfolio_tag(o.tag, o.strategy, params, o, symbols, base_specs,
                                     eff_specs, start_ts, end_ts);
    auto out = run_portfolio(*strategy, std::move(pcfg));
    if (!out) return fail_cli("回测失败：" + out.error());
    result = std::move(out).value();
  }

  const Report rep = build_report(o.strategy, symbols, o.start, o.end, o.tf, o.fee_mult,
                                  portfolio_mode, bar_cache, result);
  if (o.json) {
    std::cout << report_json_string(rep) << "\n";
  } else if (portfolio_mode) {
    print_report_portfolio(o, symbols, bar_cache, result);
  } else {
    print_report_single(o, symbols[0], bar_cache[symbols[0]], result);
  }
  if (!o.report_json.empty()) {
    std::string werr;
    if (!write_report_json(o.report_json, rep, werr)) {
      return fail_cli("写 JSON 报告失败：" + werr);
    }
    if (!o.json) std::printf("\nJSON 报告已写入 %s\n", o.report_json.c_str());
  }
  if (!o.out_csv.empty()) {
    std::string werr;
    if (!write_trades_csv(o.out_csv, result.trades, werr)) {
      return fail_cli("写 CSV 失败：" + werr);
    }
    std::fprintf(stderr, "逐笔已写入 %s（%zu 条腿）\n", o.out_csv.c_str(),
                 result.trades.size());
  }
  return 0;
}

}  // namespace moon
