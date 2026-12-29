#pragma once

#include <cstdint>
#include <memory>
#include <string>
#include <string_view>
#include <vector>

#include "moon/types.hpp"

namespace moon {

// TDengine C API (libtaos) endpoint parsed from -td-url.
//
// Accepted forms:
//   host
//   host:port
//   taos://host:port
//   tcp://host:port
// WebSocket/REST URLs (ws://, wss://, http://, https://) are rejected: this
// feed talks to taosd natively through libtaos and does not use taosadapter.
struct TdEndpoint {
  std::string host = "127.0.0.1";
  uint16_t port = 6030;
};

Expected<TdEndpoint> parse_td_endpoint(std::string_view url);

// ctpmonitor main-continuous child table name:
//   t_<symbol>_+<16 lowercase hex digits>
// e.g. t_ap_____7f716a7fa417a2e9
bool td_table_matches(std::string_view symbol, std::string_view table);

// Local cache for synthesized bars (same layout/version as Go backtest/cache.go).
std::string td_bars_cache_path(const std::string& dir, const std::string& symbol,
                               int64_t period, int64_t from, int64_t to, double mult);
Expected<std::vector<Bar>> td_load_bars_cache(const std::string& path);
Status td_save_bars_cache(const std::string& path, const std::vector<Bar>& bars);

// Tick feed reading ctp.market child tables from TDengine through the native
// C interface (libtaos, default port 6030), NOT taosWS/REST.
//
// Behavior mirrors Go backtest.TDFeed:
//   - resolves main-continuous child table t_<symbol>_+_<16hex> at create;
//   - ctp stores raw quotes (yuan/ton); ticks are scaled by mult into per-lot
//     notional prices before being returned;
//   - one UTC day is loaded per query and cached in memory; the next
//     prefetch_days days are prefetched concurrently by worker threads, each
//     using its own libtaos connection;
//   - calls are thread-safe for reads/load_day.
// Optional TDengine C client config directory (containing taos.cfg). Must be
// called before the first connection; no-op when TDengine support is disabled.
void td_set_config_dir(std::string_view dir);

class TDFeed final : public TickFeed {
 public:
  static bool available() noexcept;

  static Expected<std::unique_ptr<TDFeed>> create(const std::string& url,
                                                  const std::string& user,
                                                  const std::string& password,
                                                  const std::string& symbol,
                                                  double mult);

  ~TDFeed() override;
  TDFeed(const TDFeed&) = delete;
  TDFeed& operator=(const TDFeed&) = delete;

  Expected<std::vector<Tick>> ticks(int64_t from, int64_t to) override;

  // Stream day by day into TickAgg without keeping all ticks in memory.
  Expected<std::vector<Bar>> bars_from_ticks(int64_t from, int64_t to,
                                              int64_t period_seconds);

  // Load bars from cache_dir if present; otherwise synthesize and best-effort
  // write the cache back. Sets *from_cache when the bars came from disk.
  Expected<std::vector<Bar>> bars_cached(const std::string& cache_dir,
                                         const std::string& symbol, int64_t from,
                                         int64_t to, int64_t period_seconds,
                                         bool* from_cache);

  // Must be called before the first fetch. Clamped to >= 0.
  void set_cache_window(int prefetch_days, int keep_days);

  // Drop in-memory day cache and queued prefetch jobs. Safe to call between
  // bar synthesis and tick matching.
  void reset();

  const std::string& table() const;
  double mult() const;

 private:
  struct Impl;
  explicit TDFeed(std::unique_ptr<Impl> impl);
  std::unique_ptr<Impl> impl_;
};

}  // namespace moon
