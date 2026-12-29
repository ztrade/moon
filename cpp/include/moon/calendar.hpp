#pragma once

#include <cstdint>
#include <optional>
#include <string>
#include <string_view>

#include "moon/types.hpp"

namespace moon {

struct Spec;

// Parse CTP "YYYYMMDD" into YYYYMMDD integer. Returns 0 when invalid.
int parse_trading_day(std::string_view s) noexcept;

// Exchange trading day (YYYYMMDD) for a unix timestamp in CST.
// >= 18:00 belongs to the next natural day, then weekends are skipped.
int trading_day(int64_t unix_ts) noexcept;

// Parse "YYYY-MM-DD HH:MM" (or with :SS) in CST (UTC+8).
std::optional<int64_t> parse_cst_datetime(std::string_view text);
// Format unix timestamp as "YYYY-MM-DD HH:MM:SS" in CST.
std::string format_cst_datetime(int64_t unix_ts);

// True inside the forced-flat window before a session end.
bool flat_window(int64_t unix_ts, const Spec& spec, int flat_before);

// Return the start (unix seconds) of the trading session containing ts.
// ok = false means the timestamp is outside configured trading sessions.
std::pair<int64_t, bool> trading_session_start(int64_t unix_ts, const Spec& spec);
bool in_trading_session(int64_t unix_ts, const Spec& spec);

}  // namespace moon
