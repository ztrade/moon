#include "moon/spec.hpp"

#include <algorithm>
#include <cctype>
#include <fstream>
#include <mutex>
#include <shared_mutex>
#include <sstream>
#include <unordered_map>

#include "moon/calendar.hpp"
#include "moon/json.hpp"

namespace moon {
namespace {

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

bool equal_fold(std::string_view a, std::string_view b) {
  if (a.size() != b.size()) return false;
  for (size_t i = 0; i < a.size(); ++i) {
    if (std::tolower(static_cast<unsigned char>(a[i])) !=
        std::tolower(static_cast<unsigned char>(b[i]))) {
      return false;
    }
  }
  return true;
}

const std::unordered_map<std::string, Spec>& builtin_table() {
  static const std::unordered_map<std::string, Spec> table = {
      // ---- SHFE ----
      {"ad", Spec{.code = "ad", .exchange = "SHFE", .mult = 10, .margin_rate = 13, .fee_open = 0.5, .fee_close = 0.5, .fee_today = 0, .fee_by_money = true, .night_end = 100, .rules = {}}},
      {"ag", Spec{.code = "ag", .exchange = "SHFE", .mult = 15, .margin_rate = 23, .fee_open = 0.1, .fee_close = 0.1, .fee_today = 0.1, .fee_by_money = true, .night_end = 230, .rules = {}}},
      {"al", Spec{.code = "al", .exchange = "SHFE", .mult = 5, .margin_rate = 14, .fee_open = 3, .fee_close = 3, .fee_today = 3, .night_end = 100, .rules = {}}},
      {"ao", Spec{.code = "ao", .exchange = "SHFE", .mult = 20, .margin_rate = 14, .fee_open = 1, .fee_close = 1, .fee_today = 1, .fee_by_money = true, .night_end = 100, .rules = {}}},
      {"au", Spec{.code = "au", .exchange = "SHFE", .mult = 1000, .margin_rate = 20, .fee_open = 10, .fee_close = 10, .fee_today = 0, .night_end = 230, .rules = {}}},
      {"br", Spec{.code = "br", .exchange = "SHFE", .mult = 5, .margin_rate = 17, .fee_open = 0.2, .fee_close = 0.2, .fee_today = 0.2, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"bu", Spec{.code = "bu", .exchange = "SHFE", .mult = 10, .margin_rate = 18, .fee_open = 0.5, .fee_close = 0.5, .fee_today = 0, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"cu", Spec{.code = "cu", .exchange = "SHFE", .mult = 5, .margin_rate = 14, .fee_open = 0.5, .fee_close = 0.5, .fee_today = 1, .fee_by_money = true, .night_end = 100, .rules = {}}},
      {"fu", Spec{.code = "fu", .exchange = "SHFE", .mult = 10, .margin_rate = 22, .fee_open = 0.1, .fee_close = 0.1, .fee_today = 0, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"hc", Spec{.code = "hc", .exchange = "SHFE", .mult = 10, .margin_rate = 13, .fee_open = 0.2, .fee_close = 0.2, .fee_today = 0.2, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"ni", Spec{.code = "ni", .exchange = "SHFE", .mult = 1, .margin_rate = 15, .fee_open = 3, .fee_close = 3, .fee_today = 3, .night_end = 100, .rules = {}}},
      {"op", Spec{.code = "op", .exchange = "SHFE", .mult = 40, .margin_rate = 13, .fee_open = 0.2, .fee_close = 0.2, .fee_today = 0, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"pb", Spec{.code = "pb", .exchange = "SHFE", .mult = 5, .margin_rate = 14, .fee_open = 0.4, .fee_close = 0.4, .fee_today = 0, .fee_by_money = true, .night_end = 100, .rules = {}}},
      {"rb", Spec{.code = "rb", .exchange = "SHFE", .mult = 10, .margin_rate = 13, .fee_open = 0.2, .fee_close = 0.2, .fee_today = 0.2, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"ru", Spec{.code = "ru", .exchange = "SHFE", .mult = 10, .margin_rate = 14, .fee_open = 3, .fee_close = 3, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"sn", Spec{.code = "sn", .exchange = "SHFE", .mult = 1, .margin_rate = 18, .fee_open = 3, .fee_close = 3, .fee_today = 3, .night_end = 100, .rules = {}}},
      {"sp", Spec{.code = "sp", .exchange = "SHFE", .mult = 10, .margin_rate = 13, .fee_open = 0.2, .fee_close = 0.2, .fee_today = 0, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"ss", Spec{.code = "ss", .exchange = "SHFE", .mult = 5, .margin_rate = 13, .fee_open = 2, .fee_close = 2, .fee_today = 0, .night_end = 100, .rules = {}}},
      {"wr", Spec{.code = "wr", .exchange = "SHFE", .mult = 10, .margin_rate = 17, .fee_open = 0.4, .fee_close = 0.4, .fee_today = 0, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"zn", Spec{.code = "zn", .exchange = "SHFE", .mult = 5, .margin_rate = 14, .fee_open = 3, .fee_close = 3, .fee_today = 0, .night_end = 100, .rules = {}}},
      // ---- INE ----
      {"bc", Spec{.code = "bc", .exchange = "INE", .mult = 5, .margin_rate = 14, .fee_open = 0.1, .fee_close = 0.1, .fee_today = 0, .fee_by_money = true, .night_end = 100, .rules = {}}},
      {"ec", Spec{.code = "ec", .exchange = "INE", .mult = 50, .margin_rate = 26, .fee_open = 6, .fee_close = 6, .fee_today = 12, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"lu", Spec{.code = "lu", .exchange = "INE", .mult = 10, .margin_rate = 22, .fee_open = 0.1, .fee_close = 0.1, .fee_today = 0.1, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"nr", Spec{.code = "nr", .exchange = "INE", .mult = 10, .margin_rate = 14, .fee_open = 0.2, .fee_close = 0.2, .fee_today = 0, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"sc", Spec{.code = "sc", .exchange = "INE", .mult = 1000, .margin_rate = 22, .fee_open = 20, .fee_close = 20, .fee_today = 0, .night_end = 230, .rules = {}}},
      // ---- DCE ----
      {"a", Spec{.code = "a", .exchange = "DCE", .mult = 10, .margin_rate = 12, .fee_open = 2, .fee_close = 2, .fee_today = 2, .night_end = 2300, .rules = {}}},
      {"b", Spec{.code = "b", .exchange = "DCE", .mult = 10, .margin_rate = 13, .fee_open = 1, .fee_close = 1, .fee_today = 1, .night_end = 2300, .rules = {}}},
      {"bb", Spec{.code = "bb", .exchange = "DCE", .mult = 500, .margin_rate = 30, .fee_open = 0.5, .fee_close = 0.5, .fee_today = 0.5, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"bz", Spec{.code = "bz", .exchange = "DCE", .mult = 30, .margin_rate = 14, .fee_open = 3, .fee_close = 3, .fee_today = 3, .night_end = 2300, .rules = {}}},
      {"c", Spec{.code = "c", .exchange = "DCE", .mult = 10, .margin_rate = 12, .fee_open = 1.2, .fee_close = 1.2, .fee_today = 1.2, .night_end = 2300, .rules = {}}},
      {"cs", Spec{.code = "cs", .exchange = "DCE", .mult = 10, .margin_rate = 11, .fee_open = 1.5, .fee_close = 1.5, .fee_today = 1.5, .night_end = 2300, .rules = {}}},
      {"eb", Spec{.code = "eb", .exchange = "DCE", .mult = 5, .margin_rate = 14, .fee_open = 1, .fee_close = 1, .fee_today = 1, .night_end = 2300, .rules = {}}},
      {"eg", Spec{.code = "eg", .exchange = "DCE", .mult = 10, .margin_rate = 14, .fee_open = 3, .fee_close = 3, .fee_today = 3, .night_end = 2300, .rules = {}}},
      {"fb", Spec{.code = "fb", .exchange = "DCE", .mult = 10, .margin_rate = 23, .fee_open = 0.5, .fee_close = 0.5, .fee_today = 0.5, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"i", Spec{.code = "i", .exchange = "DCE", .mult = 100, .margin_rate = 14, .fee_open = 1, .fee_close = 1, .fee_today = 1, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"j", Spec{.code = "j", .exchange = "DCE", .mult = 100, .margin_rate = 17, .fee_open = 1, .fee_close = 1, .fee_today = 1.4, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"jd", Spec{.code = "jd", .exchange = "DCE", .mult = 10, .margin_rate = 13, .fee_open = 1.5, .fee_close = 1.5, .fee_today = 1.5, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"jm", Spec{.code = "jm", .exchange = "DCE", .mult = 60, .margin_rate = 17, .fee_open = 1, .fee_close = 1, .fee_today = 1, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"l", Spec{.code = "l", .exchange = "DCE", .mult = 5, .margin_rate = 13, .fee_open = 1, .fee_close = 1, .fee_today = 1, .night_end = 2300, .rules = {}}},
      {"lg", Spec{.code = "lg", .exchange = "DCE", .mult = 90, .margin_rate = 11, .fee_open = 0.3, .fee_close = 0.3, .fee_today = 0.3, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"lh", Spec{.code = "lh", .exchange = "DCE", .mult = 16, .margin_rate = 14, .fee_open = 1, .fee_close = 1, .fee_today = 2, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"m", Spec{.code = "m", .exchange = "DCE", .mult = 10, .margin_rate = 13, .fee_open = 1.5, .fee_close = 1.5, .fee_today = 1.5, .night_end = 2300, .rules = {}}},
      {"p", Spec{.code = "p", .exchange = "DCE", .mult = 10, .margin_rate = 13, .fee_open = 2.5, .fee_close = 2.5, .fee_today = 2.5, .night_end = 2300, .rules = {}}},
      {"pg", Spec{.code = "pg", .exchange = "DCE", .mult = 20, .margin_rate = 14, .fee_open = 6, .fee_close = 6, .fee_today = 6, .night_end = 2300, .rules = {}}},
      {"pp", Spec{.code = "pp", .exchange = "DCE", .mult = 5, .margin_rate = 13, .fee_open = 1, .fee_close = 1, .fee_today = 1, .night_end = 2300, .rules = {}}},
      {"rr", Spec{.code = "rr", .exchange = "DCE", .mult = 10, .margin_rate = 11, .fee_open = 1, .fee_close = 1, .fee_today = 1, .night_end = 2300, .rules = {}}},
      {"v", Spec{.code = "v", .exchange = "DCE", .mult = 5, .margin_rate = 13, .fee_open = 1, .fee_close = 1, .fee_today = 1, .night_end = 2300, .rules = {}}},
      {"y", Spec{.code = "y", .exchange = "DCE", .mult = 10, .margin_rate = 13, .fee_open = 2.5, .fee_close = 2.5, .fee_today = 2.5, .night_end = 2300, .rules = {}}},
      // ---- CZCE ----
      {"ap", Spec{.code = "ap", .exchange = "CZCE", .mult = 10, .margin_rate = 14, .fee_open = 5, .fee_close = 5, .fee_today = 10, .night_end = 0, .rules = {}}},
      {"cf", Spec{.code = "cf", .exchange = "CZCE", .mult = 5, .margin_rate = 12, .fee_open = 4.3, .fee_close = 4.3, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"cj", Spec{.code = "cj", .exchange = "CZCE", .mult = 5, .margin_rate = 13, .fee_open = 3, .fee_close = 3, .fee_today = 3, .night_end = 0, .rules = {}}},
      {"cy", Spec{.code = "cy", .exchange = "CZCE", .mult = 5, .margin_rate = 15, .fee_open = 1, .fee_close = 1, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"fg", Spec{.code = "fg", .exchange = "CZCE", .mult = 20, .margin_rate = 15, .fee_open = 2, .fee_close = 2, .fee_today = 2, .night_end = 2300, .rules = {}}},
      {"jr", Spec{.code = "jr", .exchange = "CZCE", .mult = 20, .margin_rate = 25, .fee_open = 3, .fee_close = 3, .fee_today = 3, .night_end = 0, .rules = {}}},
      {"lr", Spec{.code = "lr", .exchange = "CZCE", .mult = 20, .margin_rate = 25, .fee_open = 3, .fee_close = 3, .fee_today = 3, .night_end = 0, .rules = {}}},
      {"ma", Spec{.code = "ma", .exchange = "CZCE", .mult = 10, .margin_rate = 14, .fee_open = 1, .fee_close = 1, .fee_today = 1, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"oi", Spec{.code = "oi", .exchange = "CZCE", .mult = 10, .margin_rate = 13, .fee_open = 2, .fee_close = 2, .fee_today = 2, .night_end = 2300, .rules = {}}},
      {"pf", Spec{.code = "pf", .exchange = "CZCE", .mult = 5, .margin_rate = 13, .fee_open = 2, .fee_close = 2, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"pk", Spec{.code = "pk", .exchange = "CZCE", .mult = 5, .margin_rate = 13, .fee_open = 2, .fee_close = 2, .fee_today = 2, .night_end = 0, .rules = {}}},
      {"pl", Spec{.code = "pl", .exchange = "CZCE", .mult = 20, .margin_rate = 14, .fee_open = 3, .fee_close = 3, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"pm", Spec{.code = "pm", .exchange = "CZCE", .mult = 50, .margin_rate = 40, .fee_open = 30, .fee_close = 30, .fee_today = 30, .night_end = 0, .rules = {}}},
      {"pr", Spec{.code = "pr", .exchange = "CZCE", .mult = 15, .margin_rate = 13, .fee_open = 0.5, .fee_close = 0.5, .fee_today = 0, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"px", Spec{.code = "px", .exchange = "CZCE", .mult = 5, .margin_rate = 14, .fee_open = 1, .fee_close = 1, .fee_today = 0, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"ri", Spec{.code = "ri", .exchange = "CZCE", .mult = 20, .margin_rate = 25, .fee_open = 2.5, .fee_close = 2.5, .fee_today = 2.5, .night_end = 0, .rules = {}}},
      {"rm", Spec{.code = "rm", .exchange = "CZCE", .mult = 10, .margin_rate = 13, .fee_open = 1.5, .fee_close = 1.5, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"rs", Spec{.code = "rs", .exchange = "CZCE", .mult = 10, .margin_rate = 25, .fee_open = 2, .fee_close = 2, .fee_today = 0, .night_end = 0, .rules = {}}},
      {"sa", Spec{.code = "sa", .exchange = "CZCE", .mult = 20, .margin_rate = 14, .fee_open = 1, .fee_close = 1, .fee_today = 1, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"sf", Spec{.code = "sf", .exchange = "CZCE", .mult = 5, .margin_rate = 13, .fee_open = 2, .fee_close = 2, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"sh", Spec{.code = "sh", .exchange = "CZCE", .mult = 30, .margin_rate = 14, .fee_open = 1, .fee_close = 1, .fee_today = 0, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"sm", Spec{.code = "sm", .exchange = "CZCE", .mult = 5, .margin_rate = 13, .fee_open = 2, .fee_close = 2, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"so", Spec{.code = "so", .exchange = "CZCE", .mult = 20, .margin_rate = 14, .fee_open = 1, .fee_close = 1, .fee_today = 1, .fee_by_money = true, .night_end = 2300, .rules = {}}},
      {"sr", Spec{.code = "sr", .exchange = "CZCE", .mult = 10, .margin_rate = 12, .fee_open = 2, .fee_close = 2, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"ta", Spec{.code = "ta", .exchange = "CZCE", .mult = 5, .margin_rate = 14, .fee_open = 3, .fee_close = 3, .fee_today = 0, .night_end = 2300, .rules = {}}},
      {"ur", Spec{.code = "ur", .exchange = "CZCE", .mult = 20, .margin_rate = 13, .fee_open = 1, .fee_close = 1, .fee_today = 1, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"wh", Spec{.code = "wh", .exchange = "CZCE", .mult = 20, .margin_rate = 40, .fee_open = 30, .fee_close = 30, .fee_today = 30, .night_end = 0, .rules = {}}},
      {"zc", Spec{.code = "zc", .exchange = "CZCE", .mult = 100, .margin_rate = 55, .fee_open = 150, .fee_close = 150, .fee_today = 150, .night_end = 0, .rules = {}}},
      // ---- GFEX ----
      {"lc", Spec{.code = "lc", .exchange = "GFEX", .mult = 1, .margin_rate = 22, .fee_open = 0.8, .fee_close = 0.8, .fee_today = 0.8, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"li", Spec{.code = "li", .exchange = "GFEX", .mult = 1, .margin_rate = 18, .fee_open = 1, .fee_close = 1, .fee_today = 0, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"pd", Spec{.code = "pd", .exchange = "GFEX", .mult = 1000, .margin_rate = 20, .fee_open = 1, .fee_close = 1, .fee_today = 0, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"ps", Spec{.code = "ps", .exchange = "GFEX", .mult = 3, .margin_rate = 20, .fee_open = 1, .fee_close = 1, .fee_today = 2.5, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"pt", Spec{.code = "pt", .exchange = "GFEX", .mult = 1000, .margin_rate = 20, .fee_open = 1, .fee_close = 1, .fee_today = 0, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"si", Spec{.code = "si", .exchange = "GFEX", .mult = 5, .margin_rate = 17, .fee_open = 1, .fee_close = 1, .fee_today = 0, .fee_by_money = true, .night_end = 0, .rules = {}}},
      // ---- CFFEX ----
      {"ic", Spec{.code = "ic", .exchange = "CFFEX", .mult = 200, .margin_rate = 15, .fee_open = 0.23, .fee_close = 0.23, .fee_today = 2.3, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"if", Spec{.code = "if", .exchange = "CFFEX", .mult = 300, .margin_rate = 15, .fee_open = 0.23, .fee_close = 0.23, .fee_today = 2.3, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"ih", Spec{.code = "ih", .exchange = "CFFEX", .mult = 300, .margin_rate = 15, .fee_open = 0.23, .fee_close = 0.23, .fee_today = 2.3, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"im", Spec{.code = "im", .exchange = "CFFEX", .mult = 200, .margin_rate = 15, .fee_open = 0.23, .fee_close = 0.23, .fee_today = 2.3, .fee_by_money = true, .night_end = 0, .rules = {}}},
      {"t", Spec{.code = "t", .exchange = "CFFEX", .mult = 10000, .margin_rate = 3, .fee_open = 3, .fee_close = 3, .fee_today = 0, .night_end = 0, .rules = {}}},
      {"tf", Spec{.code = "tf", .exchange = "CFFEX", .mult = 10000, .margin_rate = 2, .fee_open = 3, .fee_close = 3, .fee_today = 0, .night_end = 0, .rules = {}}},
      {"tl", Spec{.code = "tl", .exchange = "CFFEX", .mult = 10000, .margin_rate = 5, .fee_open = 3, .fee_close = 3, .fee_today = 0, .night_end = 0, .rules = {}}},
      {"ts", Spec{.code = "ts", .exchange = "CFFEX", .mult = 20000, .margin_rate = 1, .fee_open = 3, .fee_close = 3, .fee_today = 0, .night_end = 0, .rules = {}}},
      {"ho", Spec{.code = "ho", .exchange = "CFFEX", .mult = 100, .margin_rate = 15, .fee_open = 15, .fee_close = 15, .fee_today = 15, .night_end = 0, .rules = {}}},
      {"io", Spec{.code = "io", .exchange = "CFFEX", .mult = 100, .margin_rate = 15, .fee_open = 15, .fee_close = 15, .fee_today = 15, .night_end = 0, .rules = {}}},
      {"mo", Spec{.code = "mo", .exchange = "CFFEX", .mult = 100, .margin_rate = 15, .fee_open = 15, .fee_close = 15, .fee_today = 15, .night_end = 0, .rules = {}}},
  };
  return table;
}

std::shared_mutex spec_mu;
std::unordered_map<std::string, Spec> extra_specs;

bool contract_ym(std::string_view contract, int& year, int& month) {
  std::string digits;
  for (char c : contract) {
    if (c >= '0' && c <= '9') digits.push_back(c);
  }
  if (digits.size() == 3) {
    year = 2020 + (digits[0] - '0');
    month = (digits[1] - '0') * 10 + (digits[2] - '0');
    return month >= 1 && month <= 12;
  }
  if (digits.size() == 4) {
    year = 2000 + (digits[0] - '0') * 10 + (digits[1] - '0');
    month = (digits[2] - '0') * 10 + (digits[3] - '0');
    return month >= 1 && month <= 12;
  }
  return false;
}

int rule_priority(const SpecRule& r) {
  const bool has_c = !r.contracts.empty();
  const bool has_m = !r.months.empty();
  if (has_c && has_m) return 150;
  if (has_c) return 100;
  if (has_m) return 50;
  return 0;
}

int match_score(const SpecRule& r, std::string_view contract, [[maybe_unused]] int year, int month,
                bool have_ym) {
  const bool has_c = !r.contracts.empty();
  const bool has_m = !r.months.empty();
  if (has_c) {
    bool hit = false;
    for (const auto& c : r.contracts) {
      if (equal_fold(c, contract)) {
        hit = true;
        break;
      }
    }
    if (!hit) return -1;
  }
  if (has_m) {
    if (!have_ym) return -1;
    bool hit = false;
    for (int m : r.months) {
      if (m == month) {
        hit = true;
        break;
      }
    }
    if (!hit) return -1;
  }
  if (has_c && has_m) return 150;
  if (has_c) return 100;
  if (has_m) return 50;
  return 0;
}

void apply_rule(const SpecRule& r, Spec& dst) {
  if (r.mult) dst.mult = *r.mult;
  if (r.margin_rate) dst.margin_rate = *r.margin_rate;
  if (r.fee_open) dst.fee_open = *r.fee_open;
  if (r.fee_close) dst.fee_close = *r.fee_close;
  if (r.fee_today) dst.fee_today = *r.fee_today;
  if (r.fee_by_money) dst.fee_by_money = *r.fee_by_money;
}

std::optional<double> opt_number(const Json& obj, const std::string& key, bool& present) {
  present = obj.contains(key);
  if (!present) return std::nullopt;
  const Json& v = obj.at(key);
  if (!v.is_number()) {
    present = false;
    return std::nullopt;
  }
  return v.as_number();
}

}  // namespace

Spec Spec::effective(std::string_view contract) const {
  Spec out = *this;
  out.rules.clear();
  if (rules.empty()) return out;
  int year = 0, month = 0;
  const bool have_ym = contract_ym(contract, year, month);
  int best = -1;
  int best_idx = -1;
  for (size_t i = 0; i < rules.size(); ++i) {
    int sc = match_score(rules[i], contract, year, month, have_ym);
    if (sc > best) {
      best = sc;
      best_idx = static_cast<int>(i);
    }
  }
  if (best_idx >= 0) apply_rule(rules[static_cast<size_t>(best_idx)], out);
  return out;
}

Status Spec::validate_rules() const {
  struct SeenKey {
    std::string contract;
    int prio;
    bool operator==(const SeenKey& o) const { return contract == o.contract && prio == o.prio; }
  };
  struct SeenHash {
    size_t operator()(const SeenKey& k) const {
      return std::hash<std::string>{}(k.contract) ^ (static_cast<size_t>(k.prio) * 1315423911u);
    }
  };
  std::unordered_map<SeenKey, bool, SeenHash> seen;
  std::unordered_map<int, int> month_seen;

  for (size_t i = 0; i < rules.size(); ++i) {
    const SpecRule& r = rules[i];
    const int prio = rule_priority(r);

    for (int m : r.months) {
      if (m < 1 || m > 12) {
        return Status::error(code + ": 规则 " + std::to_string(i) + " 的月份 " +
                             std::to_string(m) + " 非法");
      }
    }
    if (r.mult && *r.mult <= 0) {
      return Status::error(code + ": 规则 " + std::to_string(i) + " 的 mult 覆盖值必须 > 0");
    }
    if (r.margin_rate && *r.margin_rate <= 0) {
      return Status::error(code + ": 规则 " + std::to_string(i) +
                           " 的 marginRate 覆盖值必须 > 0");
    }
    if (r.fee_open && *r.fee_open < 0) {
      return Status::error(code + ": 规则 " + std::to_string(i) + " 的 feeOpen 不能为负");
    }
    if (r.fee_close && *r.fee_close < 0) {
      return Status::error(code + ": 规则 " + std::to_string(i) + " 的 feeClose 不能为负");
    }
    if (r.fee_today && *r.fee_today < 0) {
      return Status::error(code + ": 规则 " + std::to_string(i) + " 的 feeToday 不能为负");
    }

    int live = 0;
    for (const auto& c : r.contracts) {
      const std::string k = lower_trim(c);
      int y = 0, cm = 0;
      const bool have = contract_ym(c, y, cm);
      if (!have) {
        return Status::error(code + ": 规则 " + std::to_string(i) + " 的合约 \"" + c +
                             "\" 解析不出年月");
      }
      if (!r.months.empty()) {
        bool hit = false;
        for (int m : r.months) {
          if (m == cm) {
            hit = true;
            break;
          }
        }
        if (!hit) continue;
      }
      ++live;
      SeenKey sk{k, prio};
      if (seen.find(sk) != seen.end()) {
        return Status::error(code + ": 规则 " + std::to_string(i) + " 的合约 \"" + c +
                             "\" 与前面的同档规则同时生效，谁胜出取决于摆放顺序");
      }
      seen.emplace(std::move(sk), true);
    }
    if (!r.contracts.empty() && live == 0) {
      return Status::error(code + ": 规则 " + std::to_string(i) +
                           " 的合约与月份条件永不匹配（死配置，覆盖值不会生效）");
    }

    if (r.contracts.empty()) {
      for (int m : r.months) {
        auto it = month_seen.find(m);
        if (it != month_seen.end()) {
          return Status::error(code + ": 月份 " + std::to_string(m) + " 同时出现在规则 " +
                               std::to_string(it->second) + " 与 " + std::to_string(i) +
                               "，两者同为月份规则，匹配顺序会决定哪条生效");
        }
        month_seen[m] = static_cast<int>(i);
      }
    }

    if (r.contracts.empty() && r.months.empty() && i != rules.size() - 1) {
      return Status::error(code + ": 第 " + std::to_string(i) +
                           " 条是无条件规则，必须放在规则表最后");
    }
  }
  return Status::ok();
}

Status Spec::validate() const {
  if (code.empty()) return Status::error("spec 缺少 code");
  if (mult <= 0) return Status::error(code + ": mult 必须 > 0");
  if (margin_rate <= 0) return Status::error(code + ": marginRate 必须 > 0");
  if (fee_open < 0 || fee_close < 0 || fee_today < 0) {
    return Status::error(code + ": 费率不能为负");
  }
  if (fee_open == 0 && fee_close == 0 && fee_today == 0) {
    return Status::error(code + ": 三个费率全为 0，若是真免费请显式说明，否则是漏填");
  }
  if (night_end != 0 && (night_end < 100 || night_end > 2400)) {
    return Status::error(code + ": nightEnd 应为 HHMM（如 2300）");
  }
  return validate_rules();
}

void register_spec(Spec spec) {
  const std::string code = lower_trim(spec.code);
  if (code.empty()) return;
  spec.code = code;
  std::unique_lock lock(spec_mu);
  extra_specs[code] = std::move(spec);
}

std::optional<Spec> lookup_spec(std::string_view code) {
  const std::string key = lower_trim(code);
  {
    std::shared_lock lock(spec_mu);
    auto it = extra_specs.find(key);
    if (it != extra_specs.end()) return it->second;
  }
  const auto& table = builtin_table();
  auto it = table.find(key);
  if (it != table.end()) return it->second;
  return std::nullopt;
}

std::optional<Spec> builtin_spec(std::string_view code) {
  const std::string key = lower_trim(code);
  const auto& table = builtin_table();
  auto it = table.find(key);
  if (it != table.end()) return it->second;
  return std::nullopt;
}

std::vector<std::string> builtin_codes() {
  std::vector<std::string> out;
  out.reserve(builtin_table().size());
  for (const auto& [k, v] : builtin_table()) out.push_back(k);
  return out;
}

Expected<std::vector<std::string>> load_spec_file(const std::string& path) {
  std::ifstream in(path, std::ios::binary);
  if (!in) return Expected<std::vector<std::string>>::failure(path + ": 无法读取文件");
  std::ostringstream ss;
  ss << in.rdbuf();
  Json root;
  std::string err;
  if (!Json::parse(ss.str(), root, err)) {
    return Expected<std::vector<std::string>>::failure(path + ": " + err);
  }
  if (!root.is_object()) {
    return Expected<std::vector<std::string>>::failure(path + ": 根必须为 JSON 对象");
  }
  const Json& specs_json = root.at("specs");
  if (!specs_json.is_array() || specs_json.array().empty()) {
    return Expected<std::vector<std::string>>::failure(path + ": specs 为空");
  }
  std::vector<Spec> specs;
  for (const Json& item : specs_json.array()) {
    if (!item.is_object()) {
      return Expected<std::vector<std::string>>::failure(path + ": specs 元素必须为对象");
    }
    Spec s;
    if (item.contains("code") && item.at("code").is_string()) s.code = item.at("code").as_string();
    if (item.contains("exchange") && item.at("exchange").is_string())
      s.exchange = item.at("exchange").as_string();
    if (item.contains("mult") && item.at("mult").is_number())
      s.mult = item.at("mult").as_number();
    if (item.contains("marginRate") && item.at("marginRate").is_number())
      s.margin_rate = item.at("marginRate").as_number();
    if (item.contains("feeOpen") && item.at("feeOpen").is_number())
      s.fee_open = item.at("feeOpen").as_number();
    if (item.contains("feeClose") && item.at("feeClose").is_number())
      s.fee_close = item.at("feeClose").as_number();
    if (item.contains("feeToday") && item.at("feeToday").is_number())
      s.fee_today = item.at("feeToday").as_number();
    if (item.contains("feeByMoney") && item.at("feeByMoney").is_bool())
      s.fee_by_money = item.at("feeByMoney").as_bool();
    if (item.contains("nightEnd") && item.at("nightEnd").is_number())
      s.night_end = item.at("nightEnd").as_int();
    if (item.contains("dayEnd") && item.at("dayEnd").is_number())
      s.day_end = item.at("dayEnd").as_int();
    if (item.contains("rules") && item.at("rules").is_array()) {
      for (const Json& rj : item.at("rules").array()) {
        if (!rj.is_object()) {
          return Expected<std::vector<std::string>>::failure(path + ": rules 元素必须为对象");
        }
        SpecRule r;
        if (rj.contains("contracts") && rj.at("contracts").is_array()) {
          for (const Json& c : rj.at("contracts").array()) {
            if (!c.is_string()) {
              return Expected<std::vector<std::string>>::failure(path + ": contracts 必须为字符串");
            }
            r.contracts.push_back(c.as_string());
          }
        }
        if (rj.contains("months") && rj.at("months").is_array()) {
          for (const Json& m : rj.at("months").array()) {
            if (!m.is_number()) {
              return Expected<std::vector<std::string>>::failure(path + ": months 必须为数字");
            }
            r.months.push_back(m.as_int());
          }
        }
        bool present = false;
        if (auto v = opt_number(rj, "mult", present)) r.mult = *v;
        if (auto v = opt_number(rj, "marginRate", present)) r.margin_rate = *v;
        if (auto v = opt_number(rj, "feeOpen", present)) r.fee_open = *v;
        if (auto v = opt_number(rj, "feeClose", present)) r.fee_close = *v;
        if (auto v = opt_number(rj, "feeToday", present)) r.fee_today = *v;
        if (rj.contains("feeByMoney")) {
          if (!rj.at("feeByMoney").is_bool()) {
            return Expected<std::vector<std::string>>::failure(path + ": feeByMoney 必须为布尔");
          }
          r.fee_by_money = rj.at("feeByMoney").as_bool();
        }
        s.rules.push_back(std::move(r));
      }
    }
    specs.push_back(std::move(s));
  }
  std::unordered_map<std::string, bool> code_seen;
  for (const auto& s : specs) {
    Status st = s.validate();
    if (!st.is_ok()) {
      return Expected<std::vector<std::string>>::failure(path + ": " + st.message);
    }
    const std::string k = lower_trim(s.code);
    if (code_seen.find(k) != code_seen.end()) {
      return Expected<std::vector<std::string>>::failure(path + ": 品种代码 \"" + s.code +
                                                         "\" 重复出现");
    }
    code_seen[k] = true;
  }
  std::vector<std::string> codes;
  codes.reserve(specs.size());
  for (const auto& s : specs) {
    register_spec(s);
    codes.push_back(s.code);
  }
  return codes;
}

SpecFile dump_specs() {
  SpecFile out;
  out.note = "导出快照；注意手续费为交易所公布标准，不含期货公司加收";
  std::unordered_map<std::string, bool> seen;
  const auto& table = builtin_table();
  out.specs.reserve(table.size() + 8);
  for (const auto& [code, s] : table) {
    out.specs.push_back(s);
    seen[code] = true;
  }
  {
    std::shared_lock lock(spec_mu);
    for (const auto& [code, s] : extra_specs) {
      if (seen.find(code) == seen.end()) out.specs.push_back(s);
    }
  }
  std::sort(out.specs.begin(), out.specs.end(),
            [](const Spec& a, const Spec& b) { return a.code < b.code; });
  return out;
}

}  // namespace moon
