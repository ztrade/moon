#pragma once

#include <functional>
#include <map>
#include <memory>
#include <string>
#include <vector>

#include "moon/context.hpp"
#include "moon/types.hpp"

namespace moon {

struct ParamDef {
  std::string name;
  std::string desc;
  double default_value = 0.0;
  std::map<std::string, std::string> attr;
};

using Params = std::map<std::string, double>;

class Strategy {
 public:
  virtual ~Strategy() = default;

  virtual std::string name() const = 0;
  virtual std::vector<ParamDef> param_spec() const { return {}; }
  virtual Status init(const Params& params) = 0;
  virtual void on_tick(Context& ctx) = 0;
  virtual void on_bar(Context& ctx) = 0;
};

// Fill defaults from param_spec() into a copy of params.
Params fill_defaults(const Strategy& strategy, Params params = {});

// Strategy registry for the CLI runner / hosts.
using StrategyFactory = std::function<std::unique_ptr<Strategy>()>;
void register_strategy(const std::string& name, StrategyFactory factory);
Expected<std::unique_ptr<Strategy>> new_strategy(const std::string& name);
std::vector<std::string> strategy_names();

}  // namespace moon
