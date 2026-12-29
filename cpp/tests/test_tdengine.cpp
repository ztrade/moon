#include <unistd.h>

#include <filesystem>
#include <fstream>
#include <string>
#include <vector>

#include "moon/tdengine.hpp"
#include "test_util.hpp"

namespace {

using namespace moon;
using namespace moon_test;

std::string temp_dir(const std::string& stem) {
  return "/tmp/opencode/" + stem + "_" + std::to_string(static_cast<long>(::getpid()));
}

}  // namespace

MOON_TEST(TestTdEndpointParsing) {
  {
    auto ep = parse_td_endpoint("127.0.0.1:6030");
    REQUIRE(ep.has_value());
    REQUIRE_EQ(ep->host, std::string("127.0.0.1"));
    REQUIRE_EQ(ep->port, static_cast<uint16_t>(6030));
  }
  {
    auto ep = parse_td_endpoint("192.168.0.2");
    REQUIRE(ep.has_value());
    REQUIRE_EQ(ep->host, std::string("192.168.0.2"));
    REQUIRE_EQ(ep->port, static_cast<uint16_t>(6030));
  }
  {
    auto ep = parse_td_endpoint(" taos://192.168.0.2:16030/ ");
    REQUIRE(ep.has_value());
    REQUIRE_EQ(ep->host, std::string("192.168.0.2"));
    REQUIRE_EQ(ep->port, static_cast<uint16_t>(16030));
  }
  {
    auto ep = parse_td_endpoint("taos://[::1]:6030");
    REQUIRE(ep.has_value());
    REQUIRE_EQ(ep->host, std::string("::1"));
    REQUIRE_EQ(ep->port, static_cast<uint16_t>(6030));
  }
  REQUIRE(!parse_td_endpoint("").has_value());
  REQUIRE(!parse_td_endpoint("taos://").has_value());
  REQUIRE(!parse_td_endpoint("127.0.0.1:0").has_value());
  REQUIRE(!parse_td_endpoint("127.0.0.1:70000").has_value());
  REQUIRE(!parse_td_endpoint("127.0.0.1:abc").has_value());
  REQUIRE(!parse_td_endpoint("ftp://127.0.0.1:6030").has_value());
  REQUIRE(!parse_td_endpoint("[::1").has_value());
  {
    // WebSocket/REST endpoints are explicitly rejected (no taosadapter/REST).
    auto ws = parse_td_endpoint("ws://127.0.0.1:6041");
    REQUIRE(!ws.has_value());
    REQUIRE(ws.error().find("WebSocket/REST") != std::string::npos);
    REQUIRE(!parse_td_endpoint("http://127.0.0.1:6041").has_value());
    REQUIRE(!parse_td_endpoint("wss://host:6041").has_value());
  }
}

MOON_TEST(TestTdTableMatches) {
  REQUIRE(td_table_matches("ap", "t_ap_____7f716a7fa417a2e9"));
  REQUIRE(td_table_matches("AP", "t_ap_____7f716a7fa417a2e9"));
  REQUIRE(td_table_matches("eb", "t_eb_0123456789abcdef"));
  REQUIRE(!td_table_matches("ap", "t_ap____7f716a7fa417a2e"));  // 15 hex digits
  REQUIRE(!td_table_matches("ap", "t_ap_____7f716a7fa417a2e90"));  // 17 hex digits
  REQUIRE(!td_table_matches("ap", "t_ap_____7F716A7FA417A2E9"));  // uppercase hex
  REQUIRE(td_table_matches("ap", "t_ap_7f716a7fa417a2e9"));        // one underscore ok
  REQUIRE(!td_table_matches("ap", "t_apx_____7f716a7fa417a2e9"));
  REQUIRE(!td_table_matches("ap", "t_ap_____7f716a7fa417a2e9x"));
  REQUIRE(!td_table_matches("", "t_____7f716a7fa417a2e9"));
}

MOON_TEST(TestTdBarsCacheRoundTripAndPath) {
  const std::string dir = temp_dir("td_cache");
  std::error_code ec;
  std::filesystem::remove_all(dir, ec);

  const std::string path = td_bars_cache_path(dir, "EB", 1800, 100, 200, 5);
  REQUIRE(path == dir + "/eb_1800_100_200_5_v4.csv");
  REQUIRE(td_bars_cache_path("", "eb", 1800, 100, 200, 5).empty());

  std::vector<Bar> bars;
  bars.push_back(Bar{100, 20261209, 100.25, 101.5, 99.75, 101.0, 12345.0});
  bars.push_back(Bar{2800, 20261209, 101.0, 102.0, 100.0, 100.5, 6789.0});
  const Status st = td_save_bars_cache(path, bars);
  REQUIRE_MSG(st.is_ok(), st.message);
  REQUIRE(std::filesystem::exists(path));
  REQUIRE(!std::filesystem::exists(path + ".tmp"));

  auto loaded = td_load_bars_cache(path);
  REQUIRE_MSG(loaded.has_value(), loaded.error());
  REQUIRE_EQ(loaded->size(), size_t{2});
  const Bar& a = (*loaded)[0];
  REQUIRE_EQ(a.start, int64_t{100});
  REQUIRE_EQ(a.trading_day, 20261209);
  REQUIRE_NEAR(a.open, 100.25, 1e-12);
  REQUIRE_NEAR(a.high, 101.5, 1e-12);
  REQUIRE_NEAR(a.low, 99.75, 1e-12);
  REQUIRE_NEAR(a.close, 101.0, 1e-12);
  REQUIRE_NEAR(a.volume, 12345.0, 1e-12);
  const Bar& b = (*loaded)[1];
  REQUIRE_EQ(b.start, int64_t{2800});
  REQUIRE_NEAR(b.close, 100.5, 1e-12);
  REQUIRE_NEAR(b.volume, 6789.0, 1e-12);

  // Missing file fails cleanly.
  auto missing = td_load_bars_cache(path + ".missing");
  REQUIRE(!missing.has_value());
  REQUIRE(!missing.error().empty());

  // Bad column count fails.
  {
    const std::string bad = dir + "/bad_cols.csv";
    {
      std::ofstream out(bad);
      out << "start,open,high,low,close,volume,tradingDay\n"
          << "100,1,2,3\n";
    }
    auto r = td_load_bars_cache(bad);
    REQUIRE(!r.has_value());
    REQUIRE(r.error().find("7 列") != std::string::npos);
  }
  // Bad number / header-only fails.
  {
    const std::string bad = dir + "/bad_num.csv";
    {
      std::ofstream out(bad);
      out << "start,open,high,low,close,volume,tradingDay\n"
          << "100,1,2,3,4,5,20261209\n"
          << "200,1,2,x,4,5,20261209\n";
    }
    auto r = td_load_bars_cache(bad);
    REQUIRE(!r.has_value());
  }
  {
    const std::string empty = dir + "/empty.csv";
    {
      std::ofstream out(empty);
      out << "start,open,high,low,close,volume,tradingDay\n";
    }
    auto r = td_load_bars_cache(empty);
    REQUIRE(!r.has_value());
  }

  // Cache path includes mult: a different mult must not hit the old file.
  const std::string path10 = td_bars_cache_path(dir, "eb", 1800, 100, 200, 10);
  REQUIRE(path10 != path);
  REQUIRE(path10.find("_10_v4.csv") != std::string::npos);

  // Save into nested nonexistent directory works.
  const std::string nested = dir + "/a/b/c/eb_1800_100_200_5_v4.csv";
  REQUIRE(td_save_bars_cache(nested, bars).is_ok());
  REQUIRE(std::filesystem::exists(nested));

  std::filesystem::remove_all(dir, ec);
}
