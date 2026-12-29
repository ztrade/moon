#include "strategy_ag.hpp"

#include <algorithm>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <map>
#include <memory>
#include <string>
#include <unordered_map>
#include <utility>
#include <vector>

#include "moon/context.hpp"
#include "moon/strategy.hpp"
#include "moon/types.hpp"

namespace moon {
namespace {

constexpr int64_t kCstOffset = 8 * 3600;

double param_or(const Params& params, const std::string& key, double fallback) {
  auto it = params.find(key);
  return it == params.end() ? fallback : it->second;
}

int param_int(const Params& params, const std::string& key, double fallback) {
  return static_cast<int>(param_or(params, key, fallback));
}

double ema_step(double prev, double x, int period) {
  const double k = 2.0 / static_cast<double>(period + 1);
  return x * k + prev * (1.0 - k);
}

int cst_minute_of_day(int64_t unix_sec) {
  int64_t sec = (unix_sec + kCstOffset) % 86400;
  if (sec < 0) sec += 86400;
  return static_cast<int>(sec / 60);
}

// 过滤 AG 15m 研究口径的有效 K 线：夜盘 21:00-02:30、日盘
// 09:00-10:15 / 10:30-11:30 / 13:30-15:00，并排除边界残留 bar。
bool valid_ag_bar(int64_t start) {
  const int m = cst_minute_of_day(start);
  if (m >= 21 * 60 || m < 2 * 60 + 30) return true;
  if (m >= 9 * 60 && m < 10 * 60 + 15) return true;
  if (m >= 10 * 60 + 30 && m < 11 * 60 + 30) return true;
  if (m >= 13 * 60 + 30 && m < 15 * 60) return true;
  return false;
}

struct AgTrendState {
  int64_t bars = 0;
  double prev_close = 0.0;
  double ema_fast = 0.0;
  double ema_slow = 0.0;
  double ema_trend = 0.0;
  std::vector<double> trs;
  double atr = 0.0;
  double last_stop = 0.0;
  bool has_last = false;
  std::vector<double> vols;
  std::vector<double> ema_trend_hist;
  double macd_fast_e = 0.0;
  double macd_slow_e = 0.0;
  double macd_dif = 0.0;
  double macd_dea = 0.0;
  std::vector<double> closes;
  double rsi = 0.0;
  double bb_pos = 0.0;
  std::string mtf_key;
  int mtf_chunk_bars = 0;
  bool mtf_has_ema = false;
  double mtf_ema = 0.0;
  std::vector<double> mtf_ema_hist;
  bool pending = false;
  double pending_stop = 0.0;
};

// AgTrendMTFRisk 是 ctp-strategy/go/ag_trend.go 中同名策略的 C++ 移植：
// 15m EMA9/21 + MACD 入场，EMA400 大周期方向/斜率过滤，成交量过滤，
// 做空加 30m EMA5 斜率 + RSI14/布林带过滤；5×ATR 初始止损 / 5.5×ATR
// 移动止损；按权益风险百分比动态定手数（合成止损请求手数，成交当 tick
// 在 OnTick 中恢复真实止损）。
class AgTrendMTFRisk final : public Strategy {
 public:
  std::string name() const override { return "ag_trend_mtf_risk"; }

  std::vector<ParamDef> param_spec() const override {
    return {
        {"fast", "快 EMA 周期", 9.0, {}},
        {"slow", "慢 EMA 周期", 21.0, {}},
        {"trend", "大趋势过滤 EMA 周期", 400.0, {}},
        {"atrPeriod", "ATR 周期", 14.0, {}},
        {"stopATR", "初始止损 ATR 倍数", 5.0, {}},
        {"trailATR", "移动止损 ATR 倍数", 5.5, {}},
        {"warmupBars", "预热有效 bar 数（0=自动 max(trend, slow+2)）", 0.0, {}},
        {"allowLong", "允许做多", 1.0, {}},
        {"allowShort", "允许做空", 1.0, {}},
        {"useFilters", "启用斜率/量能过滤", 1.0, {}},
        {"maxVolRatio", "成交量上限/均量", 1.5, {}},
        {"volAvgBars", "成交量均值窗口", 20.0, {}},
        {"slopeBars", "EMA400 斜率回看 bar 数", 20.0, {}},
        {"minSlopeATR", "做多 EMA400 斜率下限", 0.10, {}},
        {"shortSlopeMax", "做空 EMA400 斜率上限", -0.10, {}},
        {"useMACD", "使用 MACD DIF/DEA 方向确认", 1.0, {}},
        {"macdFast", "MACD 快 EMA", 12.0, {}},
        {"macdSlow", "MACD 慢 EMA", 26.0, {}},
        {"macdSignal", "MACD 信号线 EMA", 9.0, {}},
        {"shortMinRSI", "做空时 RSI14 下限", 35.0, {}},
        {"shortBBPosMin", "做空时布林带位置下限（-1=下轨）", -1.0, {}},
        {"bollPeriod", "布林带周期", 20.0, {}},
        {"bollK", "布林带标准差倍数", 2.0, {}},
        {"useMTFShortFilter", "做空时启用 30m EMA5 斜率过滤", 1.0, {}},
        {"mtfBars", "中期周期由多少根 15m bar 合成（2=30m）", 2.0, {}},
        {"mtfEmaPeriod", "中期 EMA 周期", 5.0, {}},
        {"mtfSlopeBars", "中期 EMA 斜率回看中期 bar 数", 5.0, {}},
        {"riskPct", "单笔目标风险占权益比例（0.008=0.8%）", 0.008, {}},
        {"sizeRiskBase", "风险定手数合成止损基准（需与 -risk 参数一致）", 50000.0, {}},
        {"tpFrac", "止盈平仓比例（保留参数约定）", 1.0, {}},
    };
  }

  Status init(const Params& params) override {
    fast_ = param_int(params, "fast", 9.0);
    slow_ = param_int(params, "slow", 21.0);
    trend_ = param_int(params, "trend", 400.0);
    atr_period_ = param_int(params, "atrPeriod", 14.0);
    stop_atr_ = param_or(params, "stopATR", 5.0);
    trail_atr_ = param_or(params, "trailATR", 5.5);
    warmup_bars_ = param_int(params, "warmupBars", 0.0);
    allow_long_ = param_int(params, "allowLong", 1.0) != 0;
    allow_short_ = param_int(params, "allowShort", 1.0) != 0;
    use_filters_ = param_int(params, "useFilters", 1.0) != 0;
    max_vol_ratio_ = param_or(params, "maxVolRatio", 1.5);
    vol_avg_bars_ = param_int(params, "volAvgBars", 20.0);
    slope_bars_ = param_int(params, "slopeBars", 20.0);
    min_slope_atr_ = param_or(params, "minSlopeATR", 0.10);
    short_slope_max_ = param_or(params, "shortSlopeMax", -0.10);
    use_macd_ = param_int(params, "useMACD", 1.0) != 0;
    macd_fast_ = param_int(params, "macdFast", 12.0);
    macd_slow_ = param_int(params, "macdSlow", 26.0);
    macd_signal_ = param_int(params, "macdSignal", 9.0);
    short_min_rsi_ = param_or(params, "shortMinRSI", 35.0);
    short_bb_pos_min_ = param_or(params, "shortBBPosMin", -1.0);
    boll_period_ = param_int(params, "bollPeriod", 20.0);
    boll_k_ = param_or(params, "bollK", 2.0);
    use_mtf_short_filter_ = param_int(params, "useMTFShortFilter", 1.0) != 0;
    mtf_bars_ = param_int(params, "mtfBars", 2.0);
    mtf_ema_period_ = param_int(params, "mtfEmaPeriod", 5.0);
    mtf_slope_bars_ = param_int(params, "mtfSlopeBars", 5.0);
    risk_pct_ = param_or(params, "riskPct", 0.008);
    size_risk_base_ = param_or(params, "sizeRiskBase", 50000.0);

    if (fast_ < 1 || slow_ < 1 || atr_period_ < 1) {
      return Status::error("fast/slow/atrPeriod must be positive");
    }
    if (fast_ >= slow_) {
      return Status::error("fast (" + std::to_string(fast_) +
                           ") must be less than slow (" + std::to_string(slow_) + ")");
    }
    if (trend_ < 0) return Status::error("trend must be non-negative");
    if (stop_atr_ <= 0.0) return Status::error("stopATR must be positive");
    if (trail_atr_ < 0.0) return Status::error("trailATR must be non-negative");
    if (vol_avg_bars_ < 2) vol_avg_bars_ = 20;
    if (slope_bars_ < 1) slope_bars_ = 20;
    if (macd_fast_ < 1) macd_fast_ = 12;
    if (macd_slow_ <= macd_fast_) macd_slow_ = 26;
    if (macd_signal_ < 1) macd_signal_ = 9;
    if (boll_period_ < 2) boll_period_ = 20;
    if (boll_k_ <= 0.0) boll_k_ = 2.0;
    if (mtf_bars_ < 2) mtf_bars_ = 2;
    if (mtf_ema_period_ < 1) mtf_ema_period_ = 5;
    if (mtf_slope_bars_ < 1) mtf_slope_bars_ = 5;
    if (risk_pct_ < 0.0) return Status::error("riskPct must be non-negative");
    if (size_risk_base_ <= 0.0) size_risk_base_ = 50000.0;
    if (max_vol_ratio_ < 0.0) return Status::error("maxVolRatio must be non-negative");
    if (warmup_bars_ <= 0) warmup_bars_ = std::max(slow_ + 2, trend_);
    states_.clear();
    return Status::ok();
  }

  void on_tick(Context& ctx) override {
    auto it = states_.find(ctx.symbol());
    if (it == states_.end() || !it->second.pending) return;
    AgTrendState& st = it->second;
    if (!ctx.position().is_zero()) {
      ctx.set_stops(st.pending_stop, 0.0);
      st.last_stop = st.pending_stop;
      st.has_last = true;
      st.pending = false;
    }
  }

  void on_bar(Context& ctx) override {
    auto bars = ctx.history(1);
    if (bars.empty()) return;
    const Bar& b = bars.back();
    if (!valid_ag_bar(b.start)) return;

    AgTrendState& st = states_[ctx.symbol()];
    const int64_t idx = st.bars;
    ++st.bars;

    const double prev_fast = st.ema_fast;
    const double prev_slow = st.ema_slow;
    if (idx == 0) {
      st.ema_fast = b.close;
      st.ema_slow = b.close;
      st.ema_trend = b.close;
      st.macd_fast_e = b.close;
      st.macd_slow_e = b.close;
      st.macd_dif = 0.0;
      st.macd_dea = 0.0;
    } else {
      st.ema_fast = ema_step(st.ema_fast, b.close, fast_);
      st.ema_slow = ema_step(st.ema_slow, b.close, slow_);
      if (trend_ > 0) st.ema_trend = ema_step(st.ema_trend, b.close, trend_);
      st.macd_fast_e = ema_step(st.macd_fast_e, b.close, macd_fast_);
      st.macd_slow_e = ema_step(st.macd_slow_e, b.close, macd_slow_);
      st.macd_dif = st.macd_fast_e - st.macd_slow_e;
      st.macd_dea = ema_step(st.macd_dea, st.macd_dif, macd_signal_);
    }

    const size_t keep = static_cast<size_t>(std::max(20, boll_period_));
    st.closes.push_back(b.close);
    if (st.closes.size() > keep) {
      st.closes.erase(st.closes.begin(),
                      st.closes.begin() + static_cast<std::ptrdiff_t>(st.closes.size() - keep));
    }

    if (st.closes.size() >= 15) {
      double gains = 0.0, losses = 0.0;
      const size_t n = st.closes.size();
      for (size_t j = n - 14; j < n; ++j) {
        const double dif = st.closes[j] - st.closes[j - 1];
        if (dif > 0.0)
          gains += dif;
        else
          losses -= dif;
      }
      if (losses <= 0.0) {
        st.rsi = 100.0;
      } else if (gains <= 0.0) {
        st.rsi = 0.0;
      } else {
        const double rs = gains / losses;
        st.rsi = 100.0 - 100.0 / (1.0 + rs);
      }
    } else {
      st.rsi = 50.0;
    }

    if (static_cast<int>(st.closes.size()) >= boll_period_) {
      const int n = boll_period_;
      double sum = 0.0;
      for (int j = static_cast<int>(st.closes.size()) - n;
           j < static_cast<int>(st.closes.size()); ++j) {
        sum += st.closes[static_cast<size_t>(j)];
      }
      const double mid = sum / static_cast<double>(n);
      double sum_sq = 0.0;
      for (int j = static_cast<int>(st.closes.size()) - n;
           j < static_cast<int>(st.closes.size()); ++j) {
        const double d = st.closes[static_cast<size_t>(j)] - mid;
        sum_sq += d * d;
      }
      const double sd = std::sqrt(sum_sq / static_cast<double>(n));
      const double upper = mid + boll_k_ * sd;
      if (upper > mid) {
        st.bb_pos = (b.close - mid) / (upper - mid);
      } else {
        st.bb_pos = 0.0;
      }
    } else {
      st.bb_pos = 0.0;
    }

    double pc = st.prev_close;
    if (idx == 0 || pc <= 0.0) pc = b.open;
    const double tr = std::max(b.high - b.low,
                               std::max(std::fabs(b.high - pc), std::fabs(b.low - pc)));
    st.trs.push_back(tr);
    if (static_cast<int>(st.trs.size()) > atr_period_) {
      st.trs.erase(st.trs.begin(),
                   st.trs.begin() +
                       static_cast<std::ptrdiff_t>(st.trs.size() -
                                                   static_cast<size_t>(atr_period_)));
    }
    double sum = 0.0;
    for (double v : st.trs) sum += v;
    st.atr = sum / static_cast<double>(st.trs.size());
    st.prev_close = b.close;

    if (use_mtf_short_filter_) {
      const int m = cst_minute_of_day(b.start);
      int sess = 4;
      bool last_of_sess = false;
      if (m >= 21 * 60 || m < 2 * 60 + 30) {
        sess = 1;
        last_of_sess = (m == 2 * 60 + 15);
      } else if (m < 10 * 60 + 15) {
        sess = 2;
        last_of_sess = (m == 10 * 60);
      } else if (m < 11 * 60 + 30) {
        sess = 3;
        last_of_sess = (m == 11 * 60 + 15);
      } else {
        sess = 4;
        last_of_sess = (m == 14 * 60 + 45);
      }
      const std::string key = std::to_string(b.trading_day) + "-" + std::to_string(sess);
      if (key != st.mtf_key) {
        st.mtf_key = key;
        st.mtf_chunk_bars = 0;
      }
      ++st.mtf_chunk_bars;
      if (st.mtf_chunk_bars >= mtf_bars_ || last_of_sess) {
        if (!st.mtf_has_ema) {
          st.mtf_ema = b.close;
          st.mtf_has_ema = true;
        } else {
          st.mtf_ema = ema_step(st.mtf_ema, b.close, mtf_ema_period_);
        }
        st.mtf_ema_hist.push_back(st.mtf_ema);
        if (static_cast<int>(st.mtf_ema_hist.size()) > mtf_slope_bars_ + 1) {
          st.mtf_ema_hist.erase(
              st.mtf_ema_hist.begin(),
              st.mtf_ema_hist.begin() +
                  static_cast<std::ptrdiff_t>(st.mtf_ema_hist.size() -
                                              static_cast<size_t>(mtf_slope_bars_ + 1)));
        }
        st.mtf_chunk_bars = 0;
      }
    }

    if (vol_avg_bars_ >= 2) {
      st.vols.push_back(b.volume);
      if (static_cast<int>(st.vols.size()) > vol_avg_bars_) {
        st.vols.erase(st.vols.begin(),
                      st.vols.begin() +
                          static_cast<std::ptrdiff_t>(st.vols.size() -
                                                      static_cast<size_t>(vol_avg_bars_)));
      }
    }
    if (trend_ > 0) {
      st.ema_trend_hist.push_back(st.ema_trend);
      if (static_cast<int>(st.ema_trend_hist.size()) > slope_bars_ + 1) {
        st.ema_trend_hist.erase(
            st.ema_trend_hist.begin(),
            st.ema_trend_hist.begin() +
                static_cast<std::ptrdiff_t>(st.ema_trend_hist.size() -
                                            static_cast<size_t>(slope_bars_ + 1)));
      }
    }

    const Position pos = ctx.position();
    if (!pos.is_zero()) {
      if (st.pending) {
        ctx.set_stops(st.pending_stop, 0.0);
        st.last_stop = st.pending_stop;
        st.has_last = true;
        st.pending = false;
      }
      if (trail_atr_ > 0.0 && st.atr > 0.0) {
        const int dir = dir_to_int(pos.dir);
        if (dir > 0) {
          const double cand = b.close - trail_atr_ * st.atr;
          if (!st.has_last || cand > st.last_stop) {
            st.last_stop = cand;
            st.has_last = true;
            ctx.set_stops(cand, 0.0);
          }
        } else {
          const double cand = b.close + trail_atr_ * st.atr;
          if (!st.has_last || cand < st.last_stop) {
            st.last_stop = cand;
            st.has_last = true;
            ctx.set_stops(cand, 0.0);
          }
        }
      }
      return;
    }
    st.has_last = false;
    st.last_stop = 0.0;
    st.pending = false;

    if (static_cast<int64_t>(warmup_bars_) > idx ||
        static_cast<int64_t>(slow_ + 2) > idx) {
      return;
    }
    if (idx == 0) return;

    const bool cross_up = st.ema_fast > st.ema_slow && prev_fast <= prev_slow;
    const bool cross_dn = st.ema_fast < st.ema_slow && prev_fast >= prev_slow;
    int dir = 0;
    if (cross_up) {
      dir = 1;
    } else if (cross_dn) {
      dir = -1;
    }
    if (dir == 0) return;
    if (dir > 0 && !allow_long_) return;
    if (dir < 0 && !allow_short_) return;

    if (trend_ > 0) {
      if (dir > 0 && b.close <= st.ema_trend) return;
      if (dir < 0 && b.close >= st.ema_trend) return;
    }
    if (st.atr <= 0.0) return;

    if (use_filters_) {
      if (max_vol_ratio_ > 0.0 &&
          static_cast<int>(st.vols.size()) >= vol_avg_bars_) {
        double vsum = 0.0;
        for (double v : st.vols) vsum += v;
        const double avg_vol = vsum / static_cast<double>(st.vols.size());
        if (avg_vol > 0.0 && b.volume > max_vol_ratio_ * avg_vol) return;
      }
      if (trend_ > 0 &&
          static_cast<int>(st.ema_trend_hist.size()) >= slope_bars_ + 1) {
        const size_t n = st.ema_trend_hist.size();
        const double sl =
            (st.ema_trend_hist[n - 1] -
             st.ema_trend_hist[n - 1 - static_cast<size_t>(slope_bars_)]) /
            st.atr;
        if (dir > 0) {
          if (sl < min_slope_atr_) return;
        } else if (sl > short_slope_max_) {
          return;
        }
      }
    }

    if (use_macd_) {
      if (dir > 0 && st.macd_dif <= st.macd_dea) return;
      if (dir < 0 && st.macd_dif >= st.macd_dea) return;
    }

    if (dir < 0) {
      if (short_min_rsi_ > 0.0 && st.rsi < short_min_rsi_) return;
      if (short_bb_pos_min_ > -1e8 && st.bb_pos < short_bb_pos_min_) return;
    }

    if (dir < 0 && use_mtf_short_filter_ &&
        static_cast<int>(st.mtf_ema_hist.size()) >= mtf_slope_bars_ + 1) {
      const size_t n = st.mtf_ema_hist.size();
      if (st.mtf_ema_hist[n - 1] >=
          st.mtf_ema_hist[n - 1 - static_cast<size_t>(mtf_slope_bars_)]) {
        return;
      }
    }

    const double stop = b.close - static_cast<double>(dir) * stop_atr_ * st.atr;
    if (dir > 0 && stop >= b.close) return;
    if (dir < 0 && stop <= b.close) return;

    if (risk_pct_ > 0.0) {
      const double risk_per_lot = stop_atr_ * st.atr;
      if (risk_per_lot <= 0.0) return;
      const double desired = std::floor(ctx.equity() * risk_pct_ / risk_per_lot);
      if (desired < 1.0) return;
      const double synthetic_risk = size_risk_base_ / (desired + 0.5);
      if (synthetic_risk <= 0.0) return;
      const double synth_stop =
          b.close - static_cast<double>(dir) * synthetic_risk;
      auto id = ctx.enter(dir, synth_stop, 0.0);
      if (!id) {
        ctx.log("ag_trend risk enter rejected: " + id.error());
        return;
      }
      st.pending = true;
      st.pending_stop = stop;
      st.last_stop = stop;
      st.has_last = true;
      return;
    }

    auto id = ctx.enter(dir, stop, 0.0);
    if (!id) {
      ctx.log("ag_trend enter rejected: " + id.error());
      return;
    }
    st.last_stop = stop;
    st.has_last = true;
  }

 private:
  int fast_ = 9;
  int slow_ = 21;
  int trend_ = 400;
  int atr_period_ = 14;
  double stop_atr_ = 5.0;
  double trail_atr_ = 5.5;
  int warmup_bars_ = 0;
  bool allow_long_ = true;
  bool allow_short_ = true;
  bool use_filters_ = true;
  double max_vol_ratio_ = 1.5;
  int vol_avg_bars_ = 20;
  int slope_bars_ = 20;
  double min_slope_atr_ = 0.10;
  double short_slope_max_ = -0.10;
  bool use_macd_ = true;
  int macd_fast_ = 12;
  int macd_slow_ = 26;
  int macd_signal_ = 9;
  double short_min_rsi_ = 35.0;
  double short_bb_pos_min_ = -1.0;
  int boll_period_ = 20;
  double boll_k_ = 2.0;
  bool use_mtf_short_filter_ = true;
  int mtf_bars_ = 2;
  int mtf_ema_period_ = 5;
  int mtf_slope_bars_ = 5;
  double risk_pct_ = 0.008;
  double size_risk_base_ = 50000.0;

  std::unordered_map<std::string, AgTrendState> states_;
};

}  // namespace

void register_ag_strategies() {
  register_strategy("ag_trend_mtf_risk",
                    [] { return std::make_unique<AgTrendMTFRisk>(); });
}

}  // namespace moon
