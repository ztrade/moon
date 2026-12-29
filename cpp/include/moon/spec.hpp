#pragma once

#include <cstdint>
#include <optional>
#include <string>
#include <string_view>
#include <vector>

#include "moon/types.hpp"

namespace moon {

struct SpecRule {
  std::vector<std::string> contracts;
  std::vector<int> months;

  std::optional<double> mult;
  std::optional<double> margin_rate;
  std::optional<double> fee_open;
  std::optional<double> fee_close;
  std::optional<double> fee_today;
  std::optional<bool> fee_by_money;
};

struct Spec {
  std::string code;
  std::string exchange;
  double mult = 1.0;
  double margin_rate = 0.0;  // percent, e.g. 14 = 14%
  double fee_open = 0.0;
  double fee_close = 0.0;
  double fee_today = 0.0;
  bool fee_by_money = false;  // true: fee is 0.0001 * turnover
  int night_end = 0;          // HHMM, 0 = no night session
  int day_end = 0;            // HHMM, 0 = default (1500 / 1515 for treasury)
  std::vector<SpecRule> rules;

  [[nodiscard]] double margin_per_lot(double price) const noexcept {
    return price * margin_rate / 100.0;
  }

  // Default values with the best matching rule folded in.
  [[nodiscard]] Spec effective(std::string_view contract) const;

  [[nodiscard]] Status validate() const;
  [[nodiscard]] Status validate_rules() const;
};

// Registry (thread-safe). External registrations override built-ins.
void register_spec(Spec spec);
[[nodiscard]] std::optional<Spec> lookup_spec(std::string_view code);
[[nodiscard]] std::optional<Spec> builtin_spec(std::string_view code);
std::vector<std::string> builtin_codes();

struct SpecFile {
  std::string note;
  std::vector<Spec> specs;
};

// Loads a JSON spec file atomically: validate everything before registering.
Expected<std::vector<std::string>> load_spec_file(const std::string& path);
SpecFile dump_specs();

}  // namespace moon
