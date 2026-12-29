#include "moon/tdengine.hpp"

#include <algorithm>
#include <cctype>
#include <cerrno>
#include <cmath>
#include <condition_variable>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <deque>
#include <filesystem>
#include <fstream>
#include <map>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <utility>
#include <vector>

#include "moon/aggregate.hpp"

#ifdef MOON_HAVE_TAOS
#include "taos.h"
#endif

namespace moon {
namespace {

std::string trim_copy(std::string_view s) {
  size_t b = 0, e = s.size();
  while (b < e && std::isspace(static_cast<unsigned char>(s[b]))) ++b;
  while (e > b && std::isspace(static_cast<unsigned char>(s[e - 1]))) --e;
  return std::string(s.substr(b, e - b));
}

std::string lower_copy(std::string_view s) {
  std::string out;
  out.reserve(s.size());
  for (unsigned char c : s) out.push_back(static_cast<char>(std::tolower(c)));
  return out;
}

bool parse_u16_port(std::string_view text, uint16_t& out) {
  if (text.empty()) return false;
  unsigned value = 0;
  for (char c : text) {
    if (c < '0' || c > '9') return false;
    value = value * 10 + static_cast<unsigned>(c - '0');
    if (value > 65535) return false;
  }
  if (value == 0) return false;
  out = static_cast<uint16_t>(value);
  return true;
}

std::string path_join(const std::string& dir, const std::string& file) {
  if (dir.empty()) return file;
  if (dir.back() == '/') return dir + file;
  return dir + "/" + file;
}

std::string format_full_number(double v) {
  char buf[64];
  std::snprintf(buf, sizeof(buf), "%.17g", v);
  return std::string(buf);
}

std::vector<std::string> split_csv_simple(const std::string& line) {
  std::vector<std::string> out;
  std::string cur;
  for (char c : line) {
    if (c == ',') {
      out.push_back(trim_copy(cur));
      cur.clear();
    } else if (c != '\r' && c != '\n') {
      cur.push_back(c);
    }
  }
  out.push_back(trim_copy(cur));
  return out;
}

bool parse_double_field(const std::string& raw, double& out) {
  const std::string s = trim_copy(raw);
  if (s.empty()) return false;
  char* end = nullptr;
  errno = 0;
  out = std::strtod(s.c_str(), &end);
  if (errno != 0 || end == s.c_str() || *end != '\0' || !std::isfinite(out)) {
    return false;
  }
  return true;
}

#ifdef MOON_HAVE_TAOS

int64_t floor_day(int64_t ts) {
  int64_t q = ts / 86400;
  if (ts % 86400 != 0 && ts < 0) --q;
  return q * 86400;
}

std::mutex g_td_config_mu;
bool g_td_config_done = false;
std::string g_td_config_storage;

// If the system TDengine client config (/etc/taos/taos.cfg) is absent (common
// for non-root users with a standalone libtaos), point the client at a
// writable fallback config with its own log/temp dirs.
void ensure_default_td_config() {
  std::lock_guard<std::mutex> lock(g_td_config_mu);
  if (g_td_config_done) return;
  g_td_config_done = true;
  std::error_code ec;
  if (std::filesystem::exists("/etc/taos/taos.cfg", ec)) return;
  const char* xdg = std::getenv("XDG_CACHE_HOME");
  std::string base;
  if (xdg != nullptr && *xdg != '\0') {
    base = xdg;
  } else {
    const char* home = std::getenv("HOME");
    if (home != nullptr && *home != '\0') {
      base = std::string(home) + "/.cache";
    } else {
      base = "/tmp";
    }
  }
  const std::string dir = base + "/moon/taos-client";
  const std::string log_dir = dir + "/log";
  const std::string tmp_dir = dir + "/tmp";
  std::filesystem::create_directories(log_dir, ec);
  std::filesystem::create_directories(tmp_dir, ec);
  const std::string cfg = dir + "/taos.cfg";
  if (!std::filesystem::exists(cfg, ec)) {
    std::ofstream out(cfg, std::ios::trunc);
    if (out) {
      out << "logDir " << log_dir << "\n";
      out << "tempDir " << tmp_dir << "\n";
    }
  }
  if (std::filesystem::exists(cfg, ec)) {
    g_td_config_storage = dir;
    taos_options(TSDB_OPTION_CONFIGDIR, g_td_config_storage.c_str());
  }
}

std::string taos_last_error(TAOS_RES* res) {
  const char* msg = res ? taos_errstr(res) : taos_errstr(nullptr);
  if (msg == nullptr || *msg == '\0') return "unknown error";
  return std::string(msg);
}

double field_to_double(TAOS_ROW row, const TAOS_FIELD& field, int idx) {
  void* p = row[idx];
  if (p == nullptr) return 0.0;
  switch (field.type) {
    case TSDB_DATA_TYPE_BOOL: {
      uint8_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return v ? 1.0 : 0.0;
    }
    case TSDB_DATA_TYPE_TINYINT: {
      int8_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<double>(v);
    }
    case TSDB_DATA_TYPE_UTINYINT: {
      uint8_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<double>(v);
    }
    case TSDB_DATA_TYPE_SMALLINT: {
      int16_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<double>(v);
    }
    case TSDB_DATA_TYPE_USMALLINT: {
      uint16_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<double>(v);
    }
    case TSDB_DATA_TYPE_INT: {
      int32_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<double>(v);
    }
    case TSDB_DATA_TYPE_UINT: {
      uint32_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<double>(v);
    }
    case TSDB_DATA_TYPE_BIGINT:
    case TSDB_DATA_TYPE_TIMESTAMP: {
      int64_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<double>(v);
    }
    case TSDB_DATA_TYPE_UBIGINT: {
      uint64_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<double>(v);
    }
    case TSDB_DATA_TYPE_FLOAT: {
      float v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<double>(v);
    }
    case TSDB_DATA_TYPE_DOUBLE: {
      double v = 0;
      std::memcpy(&v, p, sizeof(v));
      return v;
    }
    default:
      return 0.0;
  }
}

int64_t field_to_i64(TAOS_ROW row, const TAOS_FIELD& field, int idx) {
  void* p = row[idx];
  if (p == nullptr) return 0;
  switch (field.type) {
    case TSDB_DATA_TYPE_TINYINT: {
      int8_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return v;
    }
    case TSDB_DATA_TYPE_UTINYINT: {
      uint8_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return v;
    }
    case TSDB_DATA_TYPE_SMALLINT: {
      int16_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return v;
    }
    case TSDB_DATA_TYPE_USMALLINT: {
      uint16_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return v;
    }
    case TSDB_DATA_TYPE_INT: {
      int32_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return v;
    }
    case TSDB_DATA_TYPE_UINT: {
      uint32_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return v;
    }
    case TSDB_DATA_TYPE_BIGINT:
    case TSDB_DATA_TYPE_TIMESTAMP: {
      int64_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return v;
    }
    case TSDB_DATA_TYPE_UBIGINT: {
      uint64_t v = 0;
      std::memcpy(&v, p, sizeof(v));
      return static_cast<int64_t>(v);
    }
    case TSDB_DATA_TYPE_FLOAT:
    case TSDB_DATA_TYPE_DOUBLE:
      return static_cast<int64_t>(field_to_double(row, field, idx));
    default:
      return 0;
  }
}

std::string field_to_string(TAOS_ROW row, const TAOS_FIELD& field, int idx,
                            const int* lengths) {
  void* p = row[idx];
  if (p == nullptr) return {};
  if (field.type != TSDB_DATA_TYPE_VARCHAR && field.type != TSDB_DATA_TYPE_NCHAR &&
      field.type != TSDB_DATA_TYPE_VARBINARY) {
    return {};
  }
  int len = lengths ? lengths[idx] : 0;
  if (len <= 0) len = field.bytes > 0 ? field.bytes : 0;
  if (len > 1024) len = 1024;
  if (len <= 0) return {};
  return std::string(static_cast<const char*>(p), static_cast<size_t>(len));
}

std::string extract_trading_day(const std::string& raw) {
  std::string digits;
  digits.reserve(8);
  for (unsigned char c : raw) {
    if (c >= '0' && c <= '9') {
      digits.push_back(static_cast<char>(c));
      if (digits.size() > 8) break;
    }
  }
  if (digits.size() == 8) return digits;
  // Fallback for a plain string with NUL padding.
  size_t nul = raw.find('\0');
  std::string s = raw.substr(0, nul == std::string::npos ? raw.size() : nul);
  return trim_copy(s);
}

std::string utc_iso(int64_t unix_sec) {
  std::time_t t = static_cast<std::time_t>(unix_sec);
  std::tm gm{};
  gmtime_r(&t, &gm);
  char buf[96];
  std::snprintf(buf, sizeof(buf), "%04d-%02d-%02dT%02d:%02d:%02d.000Z",
                gm.tm_year + 1900, gm.tm_mon + 1, gm.tm_mday, gm.tm_hour,
                gm.tm_min, gm.tm_sec);
  return std::string(buf);
}

#endif  // MOON_HAVE_TAOS

}  // namespace

// ---------------------------------------------------------------------------
// Endpoint parsing and cache helpers (always available)
// ---------------------------------------------------------------------------

Expected<TdEndpoint> parse_td_endpoint(std::string_view url) {
  std::string input = trim_copy(url);
  if (input.empty()) {
    return Expected<TdEndpoint>::failure("TDengine 地址为空");
  }

  std::string rest = input;
  const size_t scheme_pos = rest.find("://");
  if (scheme_pos != std::string::npos) {
    const std::string scheme = lower_copy(rest.substr(0, scheme_pos));
    if (scheme == "ws" || scheme == "wss" || scheme == "http" || scheme == "https") {
      return Expected<TdEndpoint>::failure(
          "不支持 WebSocket/REST 地址（" + scheme +
          "://）；TDengine C 接口请填原生 host:port（如 tdengine:6030 或 127.0.0.1:16030）");
    }
    if (scheme != "taos" && scheme != "tcp" && scheme != "native") {
      return Expected<TdEndpoint>::failure("不支持的 URL scheme: " + scheme);
    }
    rest = rest.substr(scheme_pos + 3);
  }
  const size_t slash = rest.find('/');
  if (slash != std::string::npos) rest = rest.substr(0, slash);
  if (rest.empty()) {
    return Expected<TdEndpoint>::failure("缺少主机名");
  }

  std::string host;
  std::string port_text;
  bool has_port = false;
  if (rest.front() == '[') {
    const size_t close = rest.find(']');
    if (close == std::string::npos) {
      return Expected<TdEndpoint>::failure("IPv6 地址缺少 ']'");
    }
    host = rest.substr(1, close - 1);
    if (close + 1 < rest.size()) {
      if (rest[close + 1] != ':') {
        return Expected<TdEndpoint>::failure("地址格式非法");
      }
      port_text = rest.substr(close + 2);
      has_port = true;
    }
  } else {
    const size_t colon = rest.rfind(':');
    const size_t first_colon = rest.find(':');
    if (colon != std::string::npos && colon == first_colon) {
      host = rest.substr(0, colon);
      port_text = rest.substr(colon + 1);
      has_port = true;
    } else {
      host = rest;
    }
  }
  host = trim_copy(host);
  if (host.empty()) {
    return Expected<TdEndpoint>::failure("缺少主机名");
  }

  uint16_t port = 6030;  // native taosd port (C interface)
  if (has_port) {
    if (!parse_u16_port(port_text, port)) {
      return Expected<TdEndpoint>::failure("端口非法: " + port_text);
    }
  }
  TdEndpoint out;
  out.host = host;
  out.port = port;
  return out;
}

bool td_table_matches(std::string_view symbol, std::string_view table) {
  const std::string sym = lower_copy(trim_copy(symbol));
  if (sym.empty()) return false;
  const std::string prefix = "t_" + sym;
  if (table.size() <= prefix.size()) return false;
  if (table.substr(0, prefix.size()) != prefix) return false;
  size_t pos = prefix.size();
  if (table[pos] != '_') return false;
  while (pos < table.size() && table[pos] == '_') ++pos;
  if (table.size() - pos != 16) return false;
  for (size_t i = pos; i < table.size(); ++i) {
    const char c = table[i];
    if (!((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f'))) return false;
  }
  return true;
}

std::string td_bars_cache_path(const std::string& dir, const std::string& symbol,
                               int64_t period, int64_t from, int64_t to, double mult) {
  if (dir.empty()) return {};
  const std::string sym = lower_copy(trim_copy(symbol));
  char mult_buf[64];
  std::snprintf(mult_buf, sizeof(mult_buf), "%g", mult);
  const std::string name = sym + "_" + std::to_string(period) + "_" +
                           std::to_string(from) + "_" + std::to_string(to) + "_" +
                           std::string(mult_buf) + "_v4.csv";
  return path_join(dir, name);
}

Expected<std::vector<Bar>> td_load_bars_cache(const std::string& path) {
  std::ifstream in(path, std::ios::binary);
  if (!in) return Expected<std::vector<Bar>>::failure(path + ": 无法读取缓存");
  std::vector<Bar> bars;
  std::string line;
  size_t line_no = 0;
  bool saw_header = false;
  while (std::getline(in, line)) {
    ++line_no;
    if (trim_copy(line).empty()) continue;
    auto fields = split_csv_simple(line);
    if (!saw_header && line_no == 1 && !fields.empty() && fields[0] == "start") {
      saw_header = true;
      continue;
    }
    if (fields.size() != 7) {
      return Expected<std::vector<Bar>>::failure(path + ": 第 " + std::to_string(line_no) +
                                                 " 行应有 7 列");
    }
    double vals[7];
    for (int j = 0; j < 7; ++j) {
      if (!parse_double_field(fields[static_cast<size_t>(j)], vals[j])) {
        return Expected<std::vector<Bar>>::failure(
            path + ": 第 " + std::to_string(line_no) + " 行第 " + std::to_string(j + 1) +
            " 列不是有效数值: " + fields[static_cast<size_t>(j)]);
      }
    }
    Bar b;
    b.start = static_cast<int64_t>(vals[0]);
    b.open = vals[1];
    b.high = vals[2];
    b.low = vals[3];
    b.close = vals[4];
    b.volume = vals[5];
    b.trading_day = static_cast<int>(vals[6]);
    bars.push_back(b);
  }
  if (bars.empty()) {
    return Expected<std::vector<Bar>>::failure(path + ": 缓存无数据行");
  }
  return bars;
}

Status td_save_bars_cache(const std::string& path, const std::vector<Bar>& bars) {
  if (path.empty()) return Status::error("缓存路径为空");
  const std::filesystem::path p(path);
  std::error_code ec;
  if (p.has_parent_path()) {
    std::filesystem::create_directories(p.parent_path(), ec);
    if (ec) return Status::error(path + ": 创建缓存目录失败: " + ec.message());
  }
  const std::string tmp = path + ".tmp";
  std::ofstream out(tmp, std::ios::binary | std::ios::trunc);
  if (!out) return Status::error(tmp + ": 无法写入缓存");
  out << "start,open,high,low,close,volume,tradingDay\n";
  for (const Bar& b : bars) {
    out << b.start << ',' << format_full_number(b.open) << ','
        << format_full_number(b.high) << ',' << format_full_number(b.low) << ','
        << format_full_number(b.close) << ',' << format_full_number(b.volume) << ','
        << b.trading_day << '\n';
  }
  out.flush();
  if (!out.good()) {
    out.close();
    std::remove(tmp.c_str());
    return Status::error(tmp + ": 写入缓存失败");
  }
  out.close();
  std::filesystem::rename(tmp, p, ec);
  if (ec) {
    std::remove(tmp.c_str());
    return Status::error(path + ": 替换缓存失败: " + ec.message());
  }
  return Status::ok();
}

// ---------------------------------------------------------------------------
// TDengine C API feed
// ---------------------------------------------------------------------------

#ifdef MOON_HAVE_TAOS

struct TDFeed::Impl {
  struct Entry {
    bool done = false;
    std::vector<Tick> ticks;
    std::string error;
  };
  struct Job {
    int64_t day = 0;
    std::shared_ptr<Entry> entry;
  };

  std::string host;
  uint16_t port = 6030;
  std::string user;
  std::string pass;
  std::string symbol;
  std::string table;
  double mult = 1.0;

  mutable std::mutex mu;
  std::condition_variable cv;
  std::map<int64_t, std::shared_ptr<Entry>> cache;
  std::deque<Job> jobs;
  std::vector<std::thread> workers;
  bool workers_started = false;
  bool stopping = false;
  int prefetch_days = 8;
  int keep_days = 16;

  ~Impl() { shutdown(); }

  TAOS* connect_raw(std::string& error) const {
    TAOS* conn = taos_connect(host.c_str(), user.c_str(), pass.c_str(), nullptr, port);
    if (conn == nullptr) {
      const char* msg = taos_errstr(nullptr);
      error = "TDengine 连接失败（" + host + ":" + std::to_string(port) + "）：" +
              (msg && *msg ? std::string(msg) : std::string("unknown error")) +
              "；请确认 taosd 端点与本地 libtaos 版本，以及是否需要调整客户端配置";
      return nullptr;
    }
    return conn;
  }

  bool resolve_table(std::string& error) {
    TAOS* conn = connect_raw(error);
    if (conn == nullptr) return false;
    TAOS_RES* res =
        taos_query(conn, "select table_name from information_schema.ins_tables where db_name='ctp'");
    if (res == nullptr) {
      error = "TDengine 查询 information_schema 失败：" + taos_last_error(nullptr);
      taos_close(conn);
      return false;
    }
    if (taos_errno(res) != 0) {
      error = "TDengine 查询 information_schema 失败：" + taos_last_error(res);
      taos_free_result(res);
      taos_close(conn);
      return false;
    }
    const int nf = taos_field_count(res);
    TAOS_FIELD* fields = nf > 0 ? taos_fetch_fields(res) : nullptr;
    if (nf < 1 || fields == nullptr) {
      error = "TDengine information_schema 查询没有返回列";
      taos_free_result(res);
      taos_close(conn);
      return false;
    }
    bool found = false;
    for (TAOS_ROW row; (row = taos_fetch_row(res)) != nullptr;) {
      const int* lens = taos_fetch_lengths(res);
      const std::string name = field_to_string(row, fields[0], 0, lens);
      if (td_table_matches(symbol, name)) {
        table = name;
        found = true;
        break;
      }
    }
    const int fetch_err = taos_errno(res);
    std::string fetch_err_msg;
    if (!found && fetch_err != 0) fetch_err_msg = taos_last_error(res);
    taos_free_result(res);
    taos_close(conn);
    if (found) return true;
    if (!fetch_err_msg.empty()) {
      error = "TDengine 查询 information_schema 失败：" + fetch_err_msg;
      return false;
    }
    error = "TDengine 里找不到 " + symbol + " 的主连 tick 表（t_" + symbol +
            "_*_<hash>）";
    return false;
  }

  Expected<std::vector<Tick>> load_day_direct(TAOS* conn, int64_t day) const {
    const std::string sql =
        "select to_unixtimestamp(ts),last_price,volume,trading_day,"
        "bid_price1,bid_volume1,bid_price2,bid_volume2,bid_price3,bid_volume3,"
        "bid_price4,bid_volume4,bid_price5,bid_volume5,"
        "ask_price1,ask_volume1,ask_price2,ask_volume2,ask_price3,ask_volume3,"
        "ask_price4,ask_volume4,ask_price5,ask_volume5 "
        "from ctp." +
        table + " where ts >= '" + utc_iso(day) + "' and ts < '" +
        utc_iso(day + 86400) + "' order by ts";
    TAOS_RES* res = taos_query(conn, sql.c_str());
    if (res == nullptr) {
      return Expected<std::vector<Tick>>::failure("TDengine 查询失败（" + table +
                                                  "）：" + taos_last_error(nullptr));
    }
    if (taos_errno(res) != 0) {
      const std::string err = taos_last_error(res);
      taos_free_result(res);
      return Expected<std::vector<Tick>>::failure("TDengine 查询失败（" + table +
                                                  "）：" + err);
    }
    const int nf = taos_field_count(res);
    TAOS_FIELD* fields = nf > 0 ? taos_fetch_fields(res) : nullptr;
    if (nf < 24 || fields == nullptr) {
      taos_free_result(res);
      return Expected<std::vector<Tick>>::failure(
          "TDengine 查询列数不足（" + table + "，期望 24 列，实际 " +
          std::to_string(nf) + " 列）");
    }

    std::vector<Tick> out;
    for (TAOS_ROW row; (row = taos_fetch_row(res)) != nullptr;) {
      const int* lens = taos_fetch_lengths(res);
      const int64_t ts_raw = field_to_i64(row, fields[0], 0);
      const double last_raw = field_to_double(row, fields[1], 1);
      const double volume = field_to_double(row, fields[2], 2);
      const std::string trading_day =
          extract_trading_day(field_to_string(row, fields[3], 3, lens));

      double ts_sec = static_cast<double>(ts_raw);
      // to_unixtimestamp returns milliseconds in TDengine (as in Go TDFeed);
      // also tolerate seconds / microseconds defensively.
      const double abs_ts = std::fabs(ts_sec);
      if (abs_ts > 1e14) {
        ts_sec /= 1e6;
      } else if (abs_ts > 1e11) {
        ts_sec /= 1e3;
      }

      Tick t;
      t.symbol = symbol;
      t.ts = ts_sec;
      t.last = last_raw * mult;
      t.volume = volume;
      t.trading_day = trading_day;
      if (t.last <= 0.0) continue;

      for (int i = 0; i < 5; ++i) {
        const int bi = 4 + i * 2;
        const int ai = 14 + i * 2;
        t.bids[i].px = field_to_double(row, fields[bi], bi) * mult;
        t.bids[i].vol = field_to_double(row, fields[bi + 1], bi + 1);
        t.asks[i].px = field_to_double(row, fields[ai], ai) * mult;
        t.asks[i].vol = field_to_double(row, fields[ai + 1], ai + 1);
      }
      out.push_back(std::move(t));
    }
    const int fetch_err = taos_errno(res);
    if (fetch_err != 0) {
      const std::string err = taos_last_error(res);
      taos_free_result(res);
      return Expected<std::vector<Tick>>::failure("TDengine 拉取 tick 失败（" + table +
                                                  "）：" + err);
    }
    taos_free_result(res);
    return out;
  }

  void worker_loop() {
    TAOS* conn = nullptr;
    for (;;) {
      Job job;
      {
        std::unique_lock<std::mutex> lock(mu);
        cv.wait(lock, [&] { return stopping || !jobs.empty(); });
        if (stopping) break;
        job = std::move(jobs.front());
        jobs.pop_front();
      }
      if (conn == nullptr) {
        std::string cerr;
        conn = connect_raw(cerr);
        if (conn == nullptr) {
          std::lock_guard<std::mutex> lock(mu);
          job.entry->error = cerr;
          job.entry->done = true;
          cv.notify_all();
          continue;
        }
      }
      std::string err;
      auto ticks = load_day_direct(conn, job.day);
      {
        std::lock_guard<std::mutex> lock(mu);
        if (ticks) {
          job.entry->ticks = std::move(ticks.value());
        } else {
          job.entry->error = ticks.error();
        }
        job.entry->done = true;
      }
      cv.notify_all();
    }
    if (conn != nullptr) taos_close(conn);
  }

  void ensure_workers_locked() {
    if (workers_started) return;
    workers_started = true;
    const int n = std::clamp(prefetch_days + 1, 1, 8);
    workers.reserve(static_cast<size_t>(n));
    for (int i = 0; i < n; ++i) {
      workers.emplace_back([this] { worker_loop(); });
    }
  }

  std::shared_ptr<Entry> load_day(int64_t day, std::string& error) {
    std::shared_ptr<Entry> entry;
    {
      std::unique_lock<std::mutex> lock(mu);
      ensure_workers_locked();
      auto it = cache.find(day);
      if (it == cache.end()) {
        entry = std::make_shared<Entry>();
        cache.emplace(day, entry);
        jobs.push_back(Job{day, entry});
      } else {
        entry = it->second;
      }
      const int prefetch = prefetch_days;
      for (int i = 1; i <= prefetch; ++i) {
        const int64_t d = day + static_cast<int64_t>(i) * 86400;
        if (cache.find(d) == cache.end()) {
          auto e = std::make_shared<Entry>();
          cache.emplace(d, e);
          jobs.push_back(Job{d, e});
        }
      }
      const int keep = std::max(0, keep_days);
      const int64_t cut = day - static_cast<int64_t>(keep) * 86400;
      for (auto it2 = cache.begin(); it2 != cache.end();) {
        if (it2->first < cut && it2->second->done) {
          it2 = cache.erase(it2);
        } else {
          ++it2;
        }
      }
      cv.notify_all();
      cv.wait(lock, [&] { return entry->done; });
    }
    if (!entry->error.empty()) {
      error = entry->error;
      return nullptr;
    }
    return entry;
  }

  void shutdown() {
    {
      std::lock_guard<std::mutex> lock(mu);
      stopping = true;
      jobs.clear();
    }
    cv.notify_all();
    for (auto& t : workers) {
      if (t.joinable()) t.join();
    }
    workers.clear();
    workers_started = false;
  }
};

void td_set_config_dir(std::string_view dir) {
  const std::string d = trim_copy(dir);
  if (d.empty()) return;
  std::lock_guard<std::mutex> lock(g_td_config_mu);
  if (g_td_config_done) return;
  g_td_config_storage = d;
  taos_options(TSDB_OPTION_CONFIGDIR, g_td_config_storage.c_str());
  g_td_config_done = true;
}

TDFeed::TDFeed(std::unique_ptr<Impl> impl) : impl_(std::move(impl)) {}
TDFeed::~TDFeed() = default;

bool TDFeed::available() noexcept { return true; }

Expected<std::unique_ptr<TDFeed>> TDFeed::create(const std::string& url,
                                                 const std::string& user,
                                                 const std::string& password,
                                                 const std::string& symbol,
                                                 double mult) {
  const char* env_cfg = std::getenv("TAOS_CONFIG_DIR");
  if (env_cfg != nullptr && *env_cfg != '\0') td_set_config_dir(env_cfg);
  ensure_default_td_config();
  auto endpoint = parse_td_endpoint(url);
  if (!endpoint) {
    return Expected<std::unique_ptr<TDFeed>>::failure("td-url: " + endpoint.error());
  }
  const std::string sym = lower_copy(trim_copy(symbol));
  if (sym.empty()) {
    return Expected<std::unique_ptr<TDFeed>>::failure("TDengine feed: 品种代码为空");
  }
  auto impl = std::make_unique<Impl>();
  impl->host = endpoint->host;
  impl->port = endpoint->port;
  impl->user = user.empty() ? std::string("root") : user;
  impl->pass = password.empty() ? std::string("taosdata") : password;
  impl->symbol = sym;
  impl->mult = mult > 0.0 ? mult : 1.0;
  std::string err;
  if (!impl->resolve_table(err)) {
    return Expected<std::unique_ptr<TDFeed>>::failure(err);
  }
  return Expected<std::unique_ptr<TDFeed>>(
      std::unique_ptr<TDFeed>(new TDFeed(std::move(impl))));
}

Expected<std::vector<Tick>> TDFeed::ticks(int64_t from, int64_t to) {
  std::vector<Tick> out;
  if (to <= from) return out;
  for (int64_t day = floor_day(from); day < to; day += 86400) {
    std::string err;
    auto entry = impl_->load_day(day, err);
    if (!entry) return Expected<std::vector<Tick>>::failure(err);
    const auto& all = entry->ticks;
    auto it = std::lower_bound(
        all.begin(), all.end(), from,
        [](const Tick& t, int64_t boundary) {
          return static_cast<int64_t>(t.ts) < boundary;
        });
    for (; it != all.end(); ++it) {
      if (static_cast<int64_t>(it->ts) >= to) break;
      out.push_back(*it);
    }
  }
  return out;
}

Expected<std::vector<Bar>> TDFeed::bars_from_ticks(int64_t from, int64_t to,
                                                   int64_t period_seconds) {
  if (period_seconds <= 0) {
    return Expected<std::vector<Bar>>::failure("TDengine feed: bar 周期必须 > 0");
  }
  TickAgg agg(period_seconds);
  if (to <= from) return agg.result();
  for (int64_t day = floor_day(from); day < to; day += 86400) {
    std::string err;
    auto entry = impl_->load_day(day, err);
    if (!entry) return Expected<std::vector<Bar>>::failure(err);
    const auto& all = entry->ticks;
    if (from > day || to < day + 86400) {
      std::vector<Tick> seg;
      seg.reserve(all.size());
      for (const Tick& t : all) {
        const int64_t ti = static_cast<int64_t>(t.ts);
        if (ti >= from && ti < to) seg.push_back(t);
      }
      agg.add(seg);
    } else {
      agg.add(all);
    }
  }
  return agg.result();
}

Expected<std::vector<Bar>> TDFeed::bars_cached(const std::string& cache_dir,
                                               const std::string& symbol, int64_t from,
                                               int64_t to, int64_t period_seconds,
                                               bool* from_cache) {
  if (from_cache != nullptr) *from_cache = false;
  const std::string sym = lower_copy(trim_copy(symbol.empty() ? impl_->symbol : symbol));
  if (!cache_dir.empty()) {
    const std::string path =
        td_bars_cache_path(cache_dir, sym, period_seconds, from, to, impl_->mult);
    auto cached = td_load_bars_cache(path);
    if (cached && !cached->empty()) {
      if (from_cache != nullptr) *from_cache = true;
      return cached;
    }
  }
  auto bars = bars_from_ticks(from, to, period_seconds);
  if (!bars) return bars;
  if (!cache_dir.empty() && !bars->empty()) {
    const std::string path =
        td_bars_cache_path(cache_dir, sym, period_seconds, from, to, impl_->mult);
    // Cache write failure does not fail the backtest.
    (void)td_save_bars_cache(path, *bars);
  }
  return bars;
}

void TDFeed::set_cache_window(int prefetch_days, int keep_days) {
  std::lock_guard<std::mutex> lock(impl_->mu);
  impl_->prefetch_days = std::max(0, prefetch_days);
  impl_->keep_days = std::max(0, keep_days);
}

void TDFeed::reset() {
  std::lock_guard<std::mutex> lock(impl_->mu);
  impl_->cache.clear();
  impl_->jobs.clear();
  impl_->cv.notify_all();
}

const std::string& TDFeed::table() const { return impl_->table; }
double TDFeed::mult() const { return impl_->mult; }

#else  // !MOON_HAVE_TAOS

struct TDFeed::Impl {};

void td_set_config_dir(std::string_view) {}

TDFeed::TDFeed(std::unique_ptr<Impl> impl) : impl_(std::move(impl)) {}
TDFeed::~TDFeed() = default;

bool TDFeed::available() noexcept { return false; }

Expected<std::unique_ptr<TDFeed>> TDFeed::create(const std::string&, const std::string&,
                                                 const std::string&, const std::string&,
                                                 double) {
  return Expected<std::unique_ptr<TDFeed>>::failure(
      "当前构建未启用 TDengine C 接口（需要 libtaos 头文件与库，"
      "CMake 用 -DTAOS_INCLUDE_DIR=... -DTAOS_LIBRARY=... 或 -DMOON_WITH_TAOS=OFF 关闭）");
}

Expected<std::vector<Tick>> TDFeed::ticks(int64_t, int64_t) {
  return Expected<std::vector<Tick>>::failure("当前构建未启用 TDengine C 接口");
}

Expected<std::vector<Bar>> TDFeed::bars_from_ticks(int64_t, int64_t, int64_t) {
  return Expected<std::vector<Bar>>::failure("当前构建未启用 TDengine C 接口");
}

Expected<std::vector<Bar>> TDFeed::bars_cached(const std::string&, const std::string&,
                                               int64_t, int64_t, int64_t, bool* from_cache) {
  if (from_cache != nullptr) *from_cache = false;
  return Expected<std::vector<Bar>>::failure("当前构建未启用 TDengine C 接口");
}

void TDFeed::set_cache_window(int, int) {}
void TDFeed::reset() {}
const std::string& TDFeed::table() const {
  static const std::string empty;
  return empty;
}
double TDFeed::mult() const { return 0.0; }

#endif  // MOON_HAVE_TAOS

}  // namespace moon
