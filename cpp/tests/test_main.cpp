#include <exception>
#include <iostream>
#include <string>
#include <vector>

#include "test_util.hpp"

namespace moon_test {

namespace {

struct Entry {
  std::string name;
  TestFn fn;
};

std::vector<Entry>& entries() {
  static std::vector<Entry> all;
  return all;
}

}  // namespace

void register_test(const char* name, TestFn fn) { entries().push_back({name, fn}); }

}  // namespace moon_test

int main(int argc, char** argv) {
  std::string filter;
  if (argc > 1) filter = argv[1];

  int passed = 0;
  int failed = 0;
  for (const auto& entry : moon_test::entries()) {
    if (!filter.empty() && entry.name.find(filter) == std::string::npos) continue;
    try {
      entry.fn();
      ++passed;
      std::cout << "[PASS] " << entry.name << '\n';
    } catch (const std::exception& e) {
      ++failed;
      std::cout << "[FAIL] " << entry.name << "\n  " << e.what() << '\n';
    } catch (...) {
      ++failed;
      std::cout << "[FAIL] " << entry.name << "\n  unknown exception\n";
    }
  }
  std::cout << "\n" << passed << " passed, " << failed << " failed\n";
  return failed == 0 ? 0 : 1;
}
