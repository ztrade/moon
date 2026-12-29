#include <fcntl.h>
#include <unistd.h>

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <iostream>
#include <map>
#include <sstream>
#include <string>
#include <utility>
#include <vector>

#include "moon/json.hpp"
#include "moon/runner.hpp"
#include "test_util.hpp"

namespace {

using namespace moon;
using namespace moon_test;

std::string temp_file(const std::string& stem) {
  static int counter = 0;
  ++counter;
  return "/tmp/opencode/" + stem + "_" + std::to_string(static_cast<long>(::getpid())) +
         "_" + std::to_string(counter) + ".tmp";
}

void write_text(const std::string& path, const std::string& text) {
  std::ofstream out(path, std::ios::binary | std::ios::trunc);
  REQUIRE(out.good());
  out << text;
  out.flush();
  REQUIRE(out.good());
}

std::string read_text(const std::string& path) {
  std::ifstream in(path, std::ios::binary);
  REQUIRE(in.good());
  std::ostringstream ss;
  ss << in.rdbuf();
  return ss.str();
}

struct CliResult {
  int code = 0;
  std::string out;
  std::string err;
};

CliResult run_cli(const std::vector<std::string>& args) {
  const std::string out_path = temp_file("cli_out");
  const std::string err_path = temp_file("cli_err");

  std::fflush(stdout);
  std::fflush(stderr);
  std::cout.flush();
  std::cerr.flush();

  const int saved_out = ::dup(STDOUT_FILENO);
  const int saved_err = ::dup(STDERR_FILENO);
  REQUIRE(saved_out >= 0);
  REQUIRE(saved_err >= 0);
  const int fd_out = ::open(out_path.c_str(), O_WRONLY | O_CREAT | O_TRUNC, 0600);
  const int fd_err = ::open(err_path.c_str(), O_WRONLY | O_CREAT | O_TRUNC, 0600);
  if (fd_out < 0 || fd_err < 0) {
    if (fd_out >= 0) ::close(fd_out);
    if (fd_err >= 0) ::close(fd_err);
    ::close(saved_out);
    ::close(saved_err);
    REQUIRE(false);
  }
  ::dup2(fd_out, STDOUT_FILENO);
  ::dup2(fd_err, STDERR_FILENO);
  ::close(fd_out);
  ::close(fd_err);

  std::vector<std::string> owned;
  owned.reserve(args.size() + 1);
  owned.push_back("moon_runner");
  for (const auto& a : args) owned.push_back(a);
  std::vector<char*> argv;
  argv.reserve(owned.size() + 1);
  for (auto& s : owned) argv.push_back(s.data());
  argv.push_back(nullptr);

  const int code = runner_main(static_cast<int>(owned.size()), argv.data());

  std::fflush(stdout);
  std::fflush(stderr);
  std::cout.flush();
  std::cerr.flush();
  ::dup2(saved_out, STDOUT_FILENO);
  ::dup2(saved_err, STDERR_FILENO);
  ::close(saved_out);
  ::close(saved_err);

  CliResult r;
  r.code = code;
  r.out = read_text(out_path);
  r.err = read_text(err_path);
  std::remove(out_path.c_str());
  std::remove(err_path.c_str());
  return r;
}

Json parse_json(const std::string& text) {
  Json j;
  std::string err;
  if (!Json::parse(text, j, err)) {
    ::moon_test::fail(__FILE__, __LINE__, "JSON parse failed: " + err + "\n" + text);
  }
  return j;
}

const std::string kCsvHeader =
    "ts,last,symbol,trading_day,volume,bid1,bid1_vol,ask1,ask1_vol\n";

std::string make_csv_eb() {
  return kCsvHeader +
         "2026-12-09 10:00:00,100,eb,20261209,1,99.9,50,100.1,50\n"
         "2026-12-09 10:00:30,100.2,eb,20261209,2,100.0,50,100.2,50\n"
         "2026-12-09 10:01:00,101,eb,20261209,3,100.9,50,101.1,50\n"
         "2026-12-09 10:01:30,101.2,eb,20261209,4,101.0,50,101.2,50\n"
         "2026-12-09 10:02:00,101.5,eb,20261209,5,101.4,50,101.6,50\n"
         "2026-12-09 10:02:30,101.8,eb,20261209,6,101.7,50,101.9,50\n";
}

std::string make_csv_ap() {
  return kCsvHeader +
         "2026-12-09 10:00:00,5000,ap,20261209,1,4999,50,5001,50\n"
         "2026-12-09 10:00:30,5002,ap,20261209,2,5000,50,5002,50\n"
         "2026-12-09 10:01:00,5010,ap,20261209,3,5009,50,5011,50\n"
         "2026-12-09 10:01:30,5012,ap,20261209,4,5010,50,5012,50\n"
         "2026-12-09 10:02:00,5020,ap,20261209,5,5019,50,5021,50\n"
         "2026-12-09 10:02:30,5022,ap,20261209,6,5021,50,5023,50\n";
}

std::vector<std::string> split_csv_row(const std::string& line) {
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
    } else if (c == ',') {
      out.push_back(cur);
      cur.clear();
    } else {
      cur.push_back(c);
    }
  }
  out.push_back(cur);
  return out;
}

std::vector<std::string> split_lines(const std::string& text) {
  std::vector<std::string> lines;
  size_t pos = 0;
  while (pos < text.size()) {
    const size_t nl = text.find('\n', pos);
    if (nl == std::string::npos) {
      lines.push_back(text.substr(pos));
      break;
    }
    lines.push_back(text.substr(pos, nl - pos));
    pos = nl + 1;
  }
  return lines;
}

}  // namespace

// ---------------------------------------------------------------------------
// Runner report helpers (mirrors runner/runner_test.go)
// ---------------------------------------------------------------------------

MOON_TEST(TestParseSymbols) {
  const auto got = parse_symbols(" EB, ap ,eb,,pp,Ap ");
  const std::vector<std::string> want = {"ap", "eb", "pp"};
  REQUIRE(got == want);
  REQUIRE(parse_symbols("").empty());
  REQUIRE(parse_symbols(" , ,, ").empty());
  REQUIRE(parse_symbols("EB").size() == 1);
}

MOON_TEST(TestBuildSymbolOuts) {
  std::vector<Trade> trades;
  {
    Trade t;
    t.symbol = "bb";
    t.dir = Dir::Long;
    t.entry_px = 100;
    t.exit_px = 101;
    t.lots = 2;
    t.risk = 1;
    t.r = 1;
    t.fees = 2;
    t.reason = ExitReason::Target;
    trades.push_back(t);
  }
  {
    Trade t;
    t.symbol = "aa";
    t.dir = Dir::Long;
    t.entry_px = 100;
    t.exit_px = 99;
    t.lots = 1;
    t.risk = 1;
    t.r = -1;
    t.fees = 1;
    t.reason = ExitReason::Stop;
    trades.push_back(t);
  }
  {
    Trade t;
    t.symbol = "aa";
    t.dir = Dir::Short;
    t.entry_px = 100;
    t.exit_px = 99;
    t.lots = 1;
    t.risk = 1;
    t.r = 1;
    t.fees = 1;
    t.reason = ExitReason::Target;
    trades.push_back(t);
  }
  const auto outs = build_symbol_outs(trades, {"aa", "bb", "cc"});
  REQUIRE_EQ(outs.size(), size_t{3});
  REQUIRE_EQ(outs[0].symbol, std::string("aa"));
  REQUIRE_EQ(outs[1].symbol, std::string("bb"));
  REQUIRE_EQ(outs[2].symbol, std::string("cc"));
  REQUIRE_EQ(outs[0].legs, 2);
  REQUIRE_EQ(outs[0].rounds, 2);
  REQUIRE_NEAR(outs[0].gross_pnl, 0.0, 1e-9);
  REQUIRE_NEAR(outs[0].fees, 2.0, 1e-9);
  REQUIRE_EQ(outs[0].exits.at("stop"), 1);
  REQUIRE_EQ(outs[0].exits.at("target"), 1);
  REQUIRE_EQ(outs[1].legs, 1);
  REQUIRE_EQ(outs[1].rounds, 1);
  REQUIRE_NEAR(outs[1].gross_pnl, 2.0, 1e-9);
  REQUIRE_NEAR(outs[1].fees, 2.0, 1e-9);
  REQUIRE_EQ(outs[2].legs, 0);
  REQUIRE_EQ(outs[2].rounds, 0);
  REQUIRE_NEAR(outs[2].net_per_risk, 0.0, 1e-12);
  REQUIRE(outs[2].exits.empty());
}

MOON_TEST(TestBuildReportPortfolio) {
  Result res;
  {
    Trade t;
    t.symbol = "aa";
    t.dir = Dir::Long;
    t.entry_px = 100;
    t.exit_px = 101;
    t.lots = 1;
    t.risk = 1;
    t.r = 1;
    t.fees = 1;
    t.reason = ExitReason::Target;
    t.open_id = 1;
    res.trades.push_back(t);
  }
  {
    Trade t;
    t.symbol = "bb";
    t.dir = Dir::Long;
    t.entry_px = 100;
    t.exit_px = 99;
    t.lots = 1;
    t.risk = 1;
    t.r = -1;
    t.fees = 1;
    t.reason = ExitReason::Stop;
    t.open_id = 2;
    res.trades.push_back(t);
  }
  res.init_equity = 100000;
  res.end_equity = 100000;
  res.bars = 2;
  res.fees = 2.0;
  const std::map<std::string, bool> cache = {{"aa", true}, {"bb", false}};
  const Report rep = build_report("s", {"aa", "bb"}, "a", "b", 30, 1.0, true, cache, res);
  REQUIRE_EQ(rep.symbol, std::string("aa,bb"));
  REQUIRE(rep.symbols.has_value());
  REQUIRE(*rep.symbols == std::vector<std::string>({"aa", "bb"}));
  REQUIRE(!rep.bar_from_cache);
  REQUIRE(rep.bar_cache_by_symbol.has_value());
  REQUIRE_EQ((*rep.bar_cache_by_symbol).at("aa"), true);
  REQUIRE_EQ((*rep.bar_cache_by_symbol).at("bb"), false);
  REQUIRE(rep.per_symbol.has_value());
  REQUIRE_EQ(rep.per_symbol->size(), size_t{2});
  REQUIRE_EQ(rep.cost.fees, 2.0);
  REQUIRE_EQ(rep.cost.gross_pnl, 0.0);
  REQUIRE_EQ(rep.cost.fee_over_gross_pct, 0.0);
  REQUIRE_EQ(rep.legs, 2);
  REQUIRE_EQ(rep.rounds, 2);
  REQUIRE_EQ(rep.r.n, 2);
  REQUIRE_NEAR(rep.r.win, 50.0, 1e-9);
  REQUIRE_EQ(rep.half.first_n, 1);
  REQUIRE_EQ(rep.half.second_n, 1);
  REQUIRE(!rep.half.same_sign);
}

MOON_TEST(TestBuildReportSingleCompatibility) {
  Result res;
  {
    Trade t;
    t.symbol = "ap";
    t.dir = Dir::Long;
    t.entry_px = 100;
    t.exit_px = 101;
    t.lots = 1;
    t.risk = 1;
    t.r = 1;
    t.fees = 1;
    t.reason = ExitReason::Target;
    res.trades.push_back(t);
  }
  res.init_equity = 100000;
  res.end_equity = 110000;
  res.bars = 1;
  const std::map<std::string, bool> cache = {{"ap", true}};
  const Report rep = build_report("s", {"ap"}, "a", "b", 30, 1.0, false, cache, res);
  REQUIRE_EQ(rep.symbol, std::string("ap"));
  REQUIRE(rep.bar_from_cache);
  REQUIRE(!rep.symbols.has_value());
  REQUIRE(!rep.bar_cache_by_symbol.has_value());
  REQUIRE(!rep.per_symbol.has_value());
  REQUIRE_NEAR(rep.equity.return_pct, 10.0, 1e-9);
}

// -symbols 只给一个品种时仍走组合入口，JSON 必须保持组合报告的形状。
MOON_TEST(TestBuildReportPortfolioSingleSymbol) {
  Result res;
  {
    Trade t;
    t.symbol = "ap";
    t.dir = Dir::Long;
    t.entry_px = 100;
    t.exit_px = 101;
    t.lots = 1;
    t.risk = 1;
    t.r = 1;
    t.fees = 1;
    t.reason = ExitReason::Target;
    res.trades.push_back(t);
  }
  res.init_equity = 100000;
  res.end_equity = 100000;
  res.bars = 1;
  const std::map<std::string, bool> cache = {{"ap", true}};
  const Report rep = build_report("s", {"ap"}, "a", "b", 30, 1.0, true, cache, res);
  REQUIRE(rep.symbols.has_value());
  REQUIRE(*rep.symbols == std::vector<std::string>({"ap"}));
  REQUIRE(rep.bar_cache_by_symbol.has_value());
  REQUIRE_EQ(rep.bar_cache_by_symbol->at("ap"), true);
  REQUIRE(rep.per_symbol.has_value());
  REQUIRE_EQ(rep.per_symbol->size(), size_t{1});
  REQUIRE_EQ((*rep.per_symbol)[0].symbol, std::string("ap"));
  REQUIRE(rep.bar_from_cache);

  const Json j = parse_json(report_json_string(rep));
  REQUIRE(j.contains("symbols"));
  REQUIRE_EQ(j.at("symbols").array().size(), size_t{1});
  REQUIRE(j.contains("bar_cache_by_symbol"));
  REQUIRE(j.at("bar_cache_by_symbol").at("ap").as_bool());
  REQUIRE(j.contains("per_symbol"));
  REQUIRE_EQ(j.at("per_symbol").array().size(), size_t{1});
  REQUIRE_EQ(j.at("per_symbol").array()[0].at("symbol").as_string(), std::string("ap"));
}

MOON_TEST(TestReportJsonShapeAndOmitEmpty) {
  Result res;
  {
    Trade t;
    t.symbol = "aa";
    t.dir = Dir::Long;
    t.entry_px = 100;
    t.exit_px = 101;
    t.lots = 2;
    t.risk = 1;
    t.r = 1;
    t.fees = 3;
    t.reason = ExitReason::Target;
    res.trades.push_back(t);
  }
  res.init_equity = 100000;
  res.end_equity = 100005;
  res.bars = 7;
  res.rejected = 2;
  const std::map<std::string, bool> cache = {{"aa", true}, {"bb", false}};
  const Report rep = build_report("s", {"aa", "bb"}, "2026-01-01", "2026-02-01", 30, 1.5,
                                  true, cache, res);
  const Json j = parse_json(report_json_string(rep));

  REQUIRE_EQ(j.at("strategy").as_string(), std::string("s"));
  REQUIRE_EQ(j.at("symbol").as_string(), std::string("aa,bb"));
  REQUIRE_EQ(j.at("start").as_string(), std::string("2026-01-01"));
  REQUIRE_EQ(j.at("end").as_string(), std::string("2026-02-01"));
  REQUIRE_EQ(j.at("tf").as_int(), 30);
  REQUIRE_NEAR(j.at("fee_mult").as_number(), 1.5, 1e-12);
  REQUIRE_EQ(j.at("bar_from_cache").as_bool(), false);
  REQUIRE(j.contains("symbols"));
  REQUIRE(j.contains("bar_cache_by_symbol"));
  REQUIRE_EQ(j.at("bars").as_int(), 7);
  REQUIRE_EQ(j.at("legs").as_int(), 1);
  REQUIRE_EQ(j.at("rounds").as_int(), 1);
  REQUIRE_EQ(j.at("rejected").as_int(), 2);

  // RStats uses win_pct (Go json tag), not win.
  REQUIRE(j.at("r").contains("win_pct"));
  REQUIRE(!j.at("r").contains("win"));
  REQUIRE_EQ(j.at("r").at("n").as_int(), 1);
  REQUIRE_NEAR(j.at("r").at("win_pct").as_number(), 100.0, 1e-9);
  REQUIRE(j.at("r").contains("sum"));
  REQUIRE(j.at("r").contains("median"));
  REQUIRE(j.at("r").contains("t"));

  REQUIRE(j.contains("net_per_risk"));
  REQUIRE(j.contains("half"));
  REQUIRE(j.at("half").contains("first_mean"));
  REQUIRE(j.at("half").contains("first_n"));
  REQUIRE(j.at("half").contains("second_mean"));
  REQUIRE(j.at("half").contains("second_n"));
  REQUIRE(j.at("half").contains("same_sign"));
  REQUIRE(j.contains("equity"));
  REQUIRE(j.at("equity").contains("init"));
  REQUIRE(j.at("equity").contains("end"));
  REQUIRE(j.at("equity").contains("return_pct"));
  REQUIRE(j.at("equity").contains("max_dd_pct"));
  REQUIRE(j.contains("risk"));
  for (const char* k : {"days", "active_days", "win_days_pct", "annual_return_pct",
                        "annual_vol_pct", "sharpe", "sortino", "calmar"}) {
    REQUIRE(j.at("risk").contains(k));
  }
  REQUIRE(j.contains("cost"));
  REQUIRE(j.at("cost").contains("fees"));
  REQUIRE(j.at("cost").contains("fee_pct_equity"));
  REQUIRE(j.at("cost").contains("gross_pnl"));
  REQUIRE(j.at("cost").contains("fee_over_gross_pct"));
  REQUIRE(j.contains("exits"));
  REQUIRE_EQ(j.at("exits").at("target").as_int(), 1);

  // Top-level fees is json:"-" and warnings is omitempty.
  REQUIRE(!j.contains("fees"));
  REQUIRE(!j.contains("warnings"));

  // per_symbol: traded symbol has exits, untraded symbol omits exits.
  const auto& ps = j.at("per_symbol").array();
  REQUIRE_EQ(ps.size(), size_t{2});
  REQUIRE_EQ(ps[0].at("symbol").as_string(), std::string("aa"));
  REQUIRE(ps[0].contains("exits"));
  REQUIRE(ps[0].at("r").contains("win_pct"));
  REQUIRE_EQ(ps[0].at("legs").as_int(), 1);
  REQUIRE_EQ(ps[1].at("symbol").as_string(), std::string("bb"));
  REQUIRE(!ps[1].contains("exits"));
  REQUIRE_EQ(ps[1].at("legs").as_int(), 0);
  REQUIRE_NEAR(ps[1].at("net_per_risk").as_number(), 0.0, 1e-12);
}

MOON_TEST(TestReportJsonWarningsAndEmpty) {
  Result res;
  res.init_equity = 100000;
  res.end_equity = 100000;
  res.bars = 3;
  res.warnings.push_back("w1");
  res.warnings.push_back("w2");
  const std::map<std::string, bool> cache = {{"ap", true}};
  const Report single = build_report("s", {"ap"}, "a", "b", 30, 1.0, false, cache, res);
  const Json sj = parse_json(report_json_string(single));
  REQUIRE(sj.contains("warnings"));
  REQUIRE_EQ(sj.at("warnings").array().size(), size_t{2});
  REQUIRE_EQ(sj.at("warnings").array()[0].as_string(), std::string("w1"));
  REQUIRE(!sj.contains("symbols"));
  REQUIRE(sj.at("exits").is_object());
  REQUIRE(sj.at("exits").object().empty());
  REQUIRE_EQ(sj.at("r").at("n").as_int(), 0);
  REQUIRE_EQ(sj.at("cost").at("fee_over_gross_pct").as_number(), 0.0);
  REQUIRE(single.bar_from_cache);

  const Report port = build_report("s", {"ap", "eb"}, "a", "b", 30, 1.0, true, cache, res);
  const Json pj = parse_json(report_json_string(port));
  REQUIRE(pj.contains("symbols"));
  REQUIRE_EQ(pj.at("symbols").array().size(), size_t{2});
  REQUIRE_EQ(pj.at("bar_cache_by_symbol").at("ap").as_bool(), true);
  REQUIRE_EQ(pj.at("bar_cache_by_symbol").at("eb").as_bool(), false);
  REQUIRE_EQ(pj.at("per_symbol").array().size(), size_t{2});
  for (const auto& row : pj.at("per_symbol").array()) {
    REQUIRE(!row.contains("exits"));
    REQUIRE(row.at("r").contains("win_pct"));
  }
}

MOON_TEST(TestWriteReportJson) {
  Result res;
  {
    Trade t;
    t.symbol = "eb";
    t.dir = Dir::Long;
    t.entry_px = 100;
    t.exit_px = 101;
    t.lots = 1;
    t.risk = 1;
    t.r = 1;
    t.fees = 1;
    t.reason = ExitReason::Target;
    res.trades.push_back(t);
  }
  res.init_equity = 100000;
  res.end_equity = 100001;
  res.bars = 1;
  const Report rep = build_report("s", {"eb"}, "a", "b", 30, 1.0, false, {}, res);
  const std::string path = temp_file("report_json");
  std::string err;
  REQUIRE(write_report_json(path, rep, err));
  REQUIRE(err.empty());
  const std::string text = read_text(path);
  const Json j = parse_json(text);
  REQUIRE_EQ(j.at("strategy").as_string(), std::string("s"));
  REQUIRE_EQ(j.at("symbol").as_string(), std::string("eb"));
  REQUIRE_EQ(j.at("r").at("win_pct").as_number(), 100.0);
  REQUIRE(!text.empty() && text.back() == '\n');
  std::remove(path.c_str());

  // Missing directory -> explicit error.
  REQUIRE(!write_report_json("/tmp/opencode/does-not-exist-dir/report.json", rep, err));
  REQUIRE(!err.empty());
}

MOON_TEST(TestWriteTradesCsv) {
  std::vector<Trade> trades;
  {
    Trade t;
    t.tag = "tag,\"q\"";
    t.symbol = "eb";
    t.open_id = 7;
    t.seq = 2;
    t.dir = Dir::Short;
    t.entry_ts = 1000;
    t.exit_ts = 2000;
    t.entry_px = 100.123456;
    t.exit_px = 99.5;
    t.lots = 2.5;
    t.stop_px = 101.0;
    t.risk = 0.876544;
    t.r = -1.23455;
    t.fees = 3.456;
    t.reason = ExitReason::Stop;
    trades.push_back(t);
  }
  const std::string path = temp_file("trades_csv");
  std::string err;
  REQUIRE(write_trades_csv(path, trades, err));
  REQUIRE(err.empty());
  const std::string text = read_text(path);
  const auto lines = split_lines(text);
  REQUIRE_EQ(lines.size(), size_t{2});
  REQUIRE_EQ(lines[0],
             std::string("tag,openId,symbol,seq,dir,entryTs,exitTs,entryPx,exitPx,lots,"
                         "stopPx,risk,r,fees,reason"));
  REQUIRE_EQ(lines[1],
             std::string("\"tag,\"\"q\"\"\",7,eb,2,-1,1000,2000,100.1235,99.5000,"
                         "2.5000,101.0000,0.8765,-1.2346,3.46,stop"));
  std::remove(path.c_str());

  REQUIRE(!write_trades_csv("/tmp/opencode/does-not-exist-dir/trades.csv", trades, err));
  REQUIRE(!err.empty());
}

// ---------------------------------------------------------------------------
// CLI integration (file tick data source, report/CSV outputs, error paths)
// ---------------------------------------------------------------------------

MOON_TEST(TestCliListAndDumpSpec) {
  const CliResult list = run_cli({"-list"});
  REQUIRE_EQ(list.code, 0);
  REQUIRE(list.out.find("已注册策略") != std::string::npos);
  REQUIRE(list.out.find("buy_hold") != std::string::npos);
  REQUIRE(list.out.find("ma_cross") != std::string::npos);
  REQUIRE(list.out.find("tick_breakout") != std::string::npos);

  const CliResult dump = run_cli({"-dump-spec"});
  REQUIRE_EQ(dump.code, 0);
  const Json j = parse_json(dump.out);
  REQUIRE(j.at("note").is_string());
  REQUIRE(j.at("note").as_string().find("导出快照") != std::string::npos);
  const auto& specs = j.at("specs").array();
  // Other tests may have registered extra specs; all builtins must be present.
  REQUIRE(specs.size() >= size_t{93});
  bool saw_eb = false, saw_ad = false;
  for (const auto& s : specs) {
    REQUIRE(s.contains("code"));
    REQUIRE(s.contains("exchange"));
    REQUIRE(s.contains("mult"));
    REQUIRE(s.contains("marginRate"));
    REQUIRE(s.contains("feeOpen"));
    REQUIRE(s.contains("feeClose"));
    REQUIRE(s.contains("feeToday"));
    if (s.at("code").as_string() == "eb") {
      saw_eb = true;
      REQUIRE_NEAR(s.at("feeOpen").as_number(), 1.0, 1e-9);
      REQUIRE_NEAR(s.at("marginRate").as_number(), 14.0, 1e-9);
      REQUIRE(!s.contains("feeByMoney"));
      REQUIRE(!s.contains("rules"));
    }
    if (s.at("code").as_string() == "ad") {
      saw_ad = true;
      REQUIRE(s.at("feeByMoney").as_bool());
      REQUIRE_NEAR(s.at("feeToday").as_number(), 0.0, 1e-9);
    }
    if (s.contains("rules")) {
      REQUIRE(!s.at("rules").array().empty());
    }
  }
  REQUIRE(saw_eb);
  REQUIRE(saw_ad);
}

MOON_TEST(TestCliSingleCsvReportAndCsvOut) {
  const std::string csv_path = temp_file("single_ticks");
  const std::string out_csv = temp_file("out_trades");
  const std::string report_path = temp_file("report");
  write_text(csv_path, make_csv_eb());

  const CliResult r = run_cli({
      "-strategy", "buy_hold",
      "-symbol", "EB",
      "-data", csv_path,
      "-start", "2026-12-09",
      "-end", "2026-12-10",
      "-tf", "1",
      "-flat-before", "0",
      "-param", "{\"stopPct\":50}",
      "-out", out_csv,
      "-report-json", report_path,
  });
  REQUIRE_MSG(r.code == 0, r.err);
  REQUIRE(r.out.find("== buy_hold / eb") != std::string::npos);
  REQUIRE(r.out.find("bars=3") != std::string::npos);
  REQUIRE(r.out.find("腿=1  回合=1") != std::string::npos);
  REQUIRE(r.out.find("出场原因  end=1") != std::string::npos);
  REQUIRE(r.err.find("逐笔已写入") != std::string::npos);
  REQUIRE(r.err.find("1 条腿") != std::string::npos);

  const Json rep = parse_json(read_text(report_path));
  REQUIRE_EQ(rep.at("strategy").as_string(), std::string("buy_hold"));
  REQUIRE_EQ(rep.at("symbol").as_string(), std::string("eb"));
  REQUIRE_EQ(rep.at("start").as_string(), std::string("2026-12-09"));
  REQUIRE_EQ(rep.at("end").as_string(), std::string("2026-12-10"));
  REQUIRE_EQ(rep.at("tf").as_int(), 1);
  REQUIRE_NEAR(rep.at("fee_mult").as_number(), 1.0, 1e-12);
  REQUIRE_EQ(rep.at("bar_from_cache").as_bool(), false);
  REQUIRE_EQ(rep.at("bars").as_int(), 3);
  REQUIRE_EQ(rep.at("legs").as_int(), 1);
  REQUIRE_EQ(rep.at("rounds").as_int(), 1);
  REQUIRE_EQ(rep.at("rejected").as_int(), 0);
  REQUIRE_EQ(rep.at("exits").at("end").as_int(), 1);
  REQUIRE_NEAR(rep.at("equity").at("init").as_number(), 100000.0, 1e-9);
  REQUIRE(!rep.contains("symbols"));
  REQUIRE(!rep.contains("per_symbol"));
  REQUIRE(!rep.contains("bar_cache_by_symbol"));
  REQUIRE(!rep.contains("warnings"));

  const auto lines = split_lines(read_text(out_csv));
  REQUIRE_EQ(lines.size(), size_t{2});
  REQUIRE_EQ(lines[0],
             std::string("tag,openId,symbol,seq,dir,entryTs,exitTs,entryPx,exitPx,lots,"
                         "stopPx,risk,r,fees,reason"));
  const auto row = split_csv_row(lines[1]);
  REQUIRE_EQ(row.size(), size_t{15});
  REQUIRE(row[0].rfind("buy_hold:", 0) == 0);
  REQUIRE(std::stoll(row[1]) > 0);
  REQUIRE_EQ(row[2], std::string("eb"));
  REQUIRE_EQ(std::stoi(row[3]), 1);
  REQUIRE_EQ(std::stoi(row[4]), 1);
  REQUIRE(std::stoll(row[5]) > 0);
  REQUIRE(std::stoll(row[6]) > std::stoll(row[5]));
  REQUIRE_NEAR(std::stod(row[7]), 101.1, 1e-9);
  REQUIRE_NEAR(std::stod(row[8]), 101.7, 1e-9);
  REQUIRE_NEAR(std::stod(row[9]), 19.0, 1e-9);
  REQUIRE_NEAR(std::stod(row[10]), 50.1, 1e-9);
  REQUIRE_NEAR(std::stod(row[11]), 51.0, 1e-9);
  REQUIRE_NEAR(std::stod(row[13]), 38.0, 1e-9);
  REQUIRE_EQ(row[14], std::string("end"));

  std::remove(csv_path.c_str());
  std::remove(out_csv.c_str());
  std::remove(report_path.c_str());
}

MOON_TEST(TestCliJsonTicksAndStdoutJson) {
  const std::string json_path = temp_file("ticks_json");
  const std::string report_path = temp_file("report_same");
  write_text(json_path, R"({"ticks":[
    {"ts":"2026-12-09 10:00:00","last":100,"symbol":"eb","bids":[{"px":99.5,"vol":10}],"asks":[{"px":100.5,"vol":10}]},
    {"ts":"2026-12-09 10:00:30","last":100.5,"symbol":"eb","bids":[{"px":100,"vol":10}],"asks":[{"px":100.5,"vol":10}]},
    {"ts":"2026-12-09 10:01:00","last":101,"symbol":"eb","bids":[{"px":100.8,"vol":10}],"asks":[{"px":101.1,"vol":10}]},
    {"ts":"2026-12-09 10:01:30","last":101.2,"symbol":"eb","bids":[{"px":101,"vol":10}],"asks":[{"px":101.2,"vol":10}]}
  ]})");

  const CliResult r = run_cli({
      "-strategy", "buy_hold",
      "-symbol", "eb",
      "-data", json_path,
      "-start", "2026-12-09",
      "-end", "2026-12-10",
      "-tf", "1",
      "-flat-before", "0",
      "-param", "{\"stopPct\":1}",
      "-td-url", "ws://127.0.0.1:6041",
      "-td-user", "root",
      "-td-pass", "taosdata",
      "-cache", "",
      "-json",
      "-report-json", report_path,
  });
  REQUIRE_MSG(r.code == 0, r.err);
  REQUIRE(r.err.find("volume") != std::string::npos);
  const Json out_json = parse_json(r.out);
  const Json file_json = parse_json(read_text(report_path));
  REQUIRE_EQ(out_json.dump(2), file_json.dump(2));
  REQUIRE_EQ(out_json.at("bars").as_int(), 2);
  REQUIRE_EQ(out_json.at("legs").as_int(), 1);
  REQUIRE_EQ(out_json.at("rejected").as_int(), 0);
  REQUIRE_EQ(out_json.at("exits").at("end").as_int(), 1);
  REQUIRE(out_json.at("r").contains("win_pct"));

  std::remove(json_path.c_str());
  std::remove(report_path.c_str());
}

MOON_TEST(TestCliAnonymousCsvWithSymbolOverride) {
  const std::string csv_path = temp_file("anon_ticks");
  // No header, no symbol, no volume: default schema is ts,last and volume is
  // synthesized so bar aggregation still sees volume increments.
  write_text(csv_path,
             "2026-12-09 10:00:00,100\n"
             "2026-12-09 10:00:30,100.5\n"
             "2026-12-09 10:01:00,101\n"
             "2026-12-09 10:01:30,101.5\n");
  const CliResult r = run_cli({
      "-strategy", "buy_hold",
      "-symbol", "eb",
      "-data", "eb=" + csv_path,
      "-start", "2026-12-09",
      "-end", "2026-12-10",
      "-tf", "1",
      "-flat-before", "0",
      "-param", "{\"stopPct\":1}",
      "-json",
  });
  REQUIRE_MSG(r.code == 0, r.err);
  REQUIRE(r.err.find("volume") != std::string::npos);
  const Json j = parse_json(r.out);
  REQUIRE_EQ(j.at("bars").as_int(), 2);
  REQUIRE_EQ(j.at("legs").as_int(), 1);
  REQUIRE_EQ(j.at("rejected").as_int(), 0);
  std::remove(csv_path.c_str());
}

MOON_TEST(TestCliPortfolioMultiSymbol) {
  const std::string ap_path = temp_file("ap_ticks");
  const std::string eb_path = temp_file("eb_ticks");
  const std::string out_csv = temp_file("portfolio_csv");
  write_text(ap_path, make_csv_ap());
  write_text(eb_path, make_csv_eb());

  const CliResult r = run_cli({
      "-strategy", "buy_hold",
      "-symbols", " EB, ap ,eb",
      "-data", "ap=" + ap_path,
      "-data", "eb=" + eb_path,
      "-start", "2026-12-09",
      "-end", "2026-12-10",
      "-tf", "1",
      "-flat-before", "0",
      "-param", "{\"stopPct\":1}",
      "-out", out_csv,
      "-json",
  });
  REQUIRE_MSG(r.code == 0, r.err);
  const Json j = parse_json(r.out);
  REQUIRE_EQ(j.at("symbol").as_string(), std::string("ap,eb"));
  REQUIRE(j.contains("symbols"));
  const auto& syms = j.at("symbols").array();
  REQUIRE_EQ(syms.size(), size_t{2});
  REQUIRE_EQ(syms[0].as_string(), std::string("ap"));
  REQUIRE_EQ(syms[1].as_string(), std::string("eb"));
  REQUIRE(j.contains("bar_cache_by_symbol"));
  REQUIRE_EQ(j.at("bar_cache_by_symbol").at("ap").as_bool(), false);
  REQUIRE_EQ(j.at("bar_cache_by_symbol").at("eb").as_bool(), false);
  REQUIRE(j.contains("per_symbol"));
  const auto& ps = j.at("per_symbol").array();
  REQUIRE_EQ(ps.size(), size_t{2});
  REQUIRE_EQ(ps[0].at("symbol").as_string(), std::string("ap"));
  REQUIRE_EQ(ps[1].at("symbol").as_string(), std::string("eb"));
  REQUIRE_EQ(ps[0].at("legs").as_int(), 1);
  REQUIRE_EQ(ps[1].at("legs").as_int(), 1);
  REQUIRE_EQ(ps[0].at("exits").at("end").as_int(), 1);
  REQUIRE_EQ(ps[1].at("exits").at("end").as_int(), 1);
  REQUIRE_EQ(j.at("legs").as_int(), 2);
  REQUIRE_EQ(j.at("rounds").as_int(), 2);
  REQUIRE_EQ(j.at("rejected").as_int(), 0);

  const auto lines = split_lines(read_text(out_csv));
  REQUIRE_EQ(lines.size(), size_t{3});
  for (size_t i = 1; i < lines.size(); ++i) {
    const auto row = split_csv_row(lines[i]);
    REQUIRE_EQ(row.size(), size_t{15});
    REQUIRE(row[0].rfind("buy_hold:", 0) == 0);
    REQUIRE((row[2] == "ap" || row[2] == "eb"));
    REQUIRE_EQ(row[14], std::string("end"));
  }
  std::remove(ap_path.c_str());
  std::remove(eb_path.c_str());
  std::remove(out_csv.c_str());
}

MOON_TEST(TestCliPortfolioSingleSymbolShape) {
  const std::string ap_path = temp_file("ap_single_port");
  write_text(ap_path, make_csv_ap());
  const CliResult r = run_cli({
      "-strategy", "buy_hold",
      "-symbols", "ap",
      "-data", "ap=" + ap_path,
      "-start", "2026-12-09",
      "-end", "2026-12-10",
      "-tf", "1",
      "-flat-before", "0",
      "-param", "{\"stopPct\":1}",
      "-json",
  });
  REQUIRE_MSG(r.code == 0, r.err);
  const Json j = parse_json(r.out);
  REQUIRE(j.contains("symbols"));
  REQUIRE_EQ(j.at("symbols").array().size(), size_t{1});
  REQUIRE_EQ(j.at("symbols").array()[0].as_string(), std::string("ap"));
  REQUIRE(j.contains("bar_cache_by_symbol"));
  REQUIRE_EQ(j.at("bar_cache_by_symbol").at("ap").as_bool(), false);
  REQUIRE(j.contains("per_symbol"));
  REQUIRE_EQ(j.at("per_symbol").array().size(), size_t{1});
  REQUIRE_EQ(j.at("per_symbol").array()[0].at("symbol").as_string(), std::string("ap"));
  std::remove(ap_path.c_str());
}

MOON_TEST(TestCliSpecFileOverride) {
  const std::string spec_path = temp_file("spec_override");
  const std::string csv_path = temp_file("ztest_ticks");
  write_text(spec_path,
             R"({"note":"test","specs":[{"code":"ztest","exchange":"DCE","mult":10,)"
             R"("marginRate":10,"feeOpen":1,"feeClose":1,"feeToday":1,)"
             R"("rules":[{"contracts":["ztest2607"],"months":[7],"mult":20,)"
             R"("marginRate":15,"feeOpen":2,"feeClose":2,"feeToday":0,)"
             R"("feeByMoney":false}]}]})");
  write_text(csv_path, make_csv_eb());
  const CliResult r = run_cli({
      "-spec", spec_path,
      "-strategy", "buy_hold",
      "-symbol", "ztest",
      "-data", "ztest=" + csv_path,
      "-start", "2026-12-09",
      "-end", "2026-12-10",
      "-tf", "1",
      "-flat-before", "0",
      "-param", "{\"stopPct\":1}",
      "-json",
  });
  REQUIRE_MSG(r.code == 0, r.err);
  REQUIRE(r.err.find("品种参数") != std::string::npos);
  REQUIRE(r.err.find("载入 1 个") != std::string::npos);
  REQUIRE(r.err.find("ztest") != std::string::npos);
  const Json j = parse_json(r.out);
  REQUIRE_EQ(j.at("symbol").as_string(), std::string("ztest"));
  REQUIRE_EQ(j.at("legs").as_int(), 1);
  REQUIRE_EQ(j.at("rejected").as_int(), 0);
  // fees: ztest is per-lot (feeOpen=1, feeClose=1) -> 2 per lot.
  const double lots = j.at("cost").at("fees").as_number() / 2.0;
  REQUIRE(lots > 0.0);

  // The loaded spec's rules must round-trip through -dump-spec.
  const CliResult dump = run_cli({"-dump-spec"});
  REQUIRE_EQ(dump.code, 0);
  const Json dj = parse_json(dump.out);
  bool saw_ztest = false;
  for (const auto& s : dj.at("specs").array()) {
    if (s.at("code").as_string() != "ztest") continue;
    saw_ztest = true;
    REQUIRE_EQ(s.at("exchange").as_string(), std::string("DCE"));
    REQUIRE_NEAR(s.at("mult").as_number(), 10.0, 1e-9);
    REQUIRE_EQ(s.at("rules").array().size(), size_t{1});
    const auto& rule = s.at("rules").array()[0];
    REQUIRE_EQ(rule.at("contracts").array().size(), size_t{1});
    REQUIRE_EQ(rule.at("contracts").array()[0].as_string(), std::string("ztest2607"));
    REQUIRE(rule.contains("months"));
    REQUIRE_EQ(rule.at("months").array().size(), size_t{1});
    REQUIRE_EQ(rule.at("months").array()[0].as_int(), 7);
    REQUIRE_NEAR(rule.at("mult").as_number(), 20.0, 1e-9);
    REQUIRE_NEAR(rule.at("marginRate").as_number(), 15.0, 1e-9);
    REQUIRE_NEAR(rule.at("feeOpen").as_number(), 2.0, 1e-9);
    REQUIRE_NEAR(rule.at("feeClose").as_number(), 2.0, 1e-9);
    REQUIRE(rule.contains("feeToday"));
    REQUIRE_NEAR(rule.at("feeToday").as_number(), 0.0, 1e-9);
    REQUIRE(rule.contains("feeByMoney"));
    REQUIRE_EQ(rule.at("feeByMoney").as_bool(), false);
  }
  REQUIRE(saw_ztest);

  std::remove(spec_path.c_str());
  std::remove(csv_path.c_str());
}

MOON_TEST(TestCliErrorPaths) {
  const std::string csv_path = temp_file("err_ticks");
  write_text(csv_path, make_csv_eb());
  const std::string base_args_data = "-data";

  {
    const CliResult r = run_cli({"-symbol", "eb", base_args_data, csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("必须给 -strategy") != std::string::npos);
  }
  {
    const CliResult r = run_cli(
        {"-strategy", "nope", "-symbol", "eb", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("unknown strategy") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-symbol", "eb",
                                 "-symbols", "eb", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("只能给一个") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("必须给 -symbol 或 -symbols") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-symbols", " , ",
                                 "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("-symbols 为空") != std::string::npos);
  }
  {
    const CliResult r = run_cli(
        {"-strategy", "buy_hold", "-symbol", "eb", "-start", "2026-13-01",
         "-end", "2026-12-10", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("start") != std::string::npos);
  }
  {
    const CliResult r = run_cli(
        {"-strategy", "buy_hold", "-symbol", "eb", "-start", "2026-12-10",
         "-end", "2026-12-09", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("end 必须晚于 start") != std::string::npos);
  }
  {
    const CliResult r = run_cli(
        {"-strategy", "buy_hold", "-symbol", "eb", "-tf", "0", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("tf 必须 > 0") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-symbol", "eb"});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("必须给 -data") != std::string::npos);
    REQUIRE(r.err.find("-td-url") != std::string::npos);
  }
  {
    const CliResult r = run_cli(
        {"-strategy", "buy_hold", "-symbol", "eb", "-td-url", "taos://"});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("td-url") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-symbol", "eb",
                                 "-data", "/tmp/opencode/no-such-ticks.csv"});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("数据文件加载失败") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-symbol", "nope",
                                 "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("未知品种") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-symbol", "eb",
                                 "-param", "{bad json", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("param JSON") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-symbol", "eb",
                                 "-param", "{\"stopPct\":\"x\"}", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("param JSON") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "ma_cross", "-symbol", "eb",
                                 "-param", "{\"fast\":20,\"slow\":5}", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("Init 失败") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-symbol", "eb",
                                 "-data", csv_path, "-bogus", "1"});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("未知选项") != std::string::npos);
  }
  {
    const CliResult r = run_cli({"-strategy", "buy_hold", "-symbol", "eb",
                                 "-data", csv_path, "-start", "2027-01-01",
                                 "-end", "2027-01-02"});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("区间内没有 tick") != std::string::npos);
  }
  {
    const std::string bad_spec = temp_file("bad_spec");
    write_text(bad_spec,
               R"({"specs":[{"code":"badx","exchange":"DCE","mult":10,)"
               R"("marginRate":10,"feeOpen":-1,"feeClose":1,"feeToday":1}]})");
    const CliResult r = run_cli({"-spec", bad_spec, "-strategy", "buy_hold",
                                 "-symbol", "eb", "-data", csv_path});
    REQUIRE_EQ(r.code, 1);
    REQUIRE(r.err.find("加载品种参数失败") != std::string::npos);
    std::remove(bad_spec.c_str());
  }
  std::remove(csv_path.c_str());
}
