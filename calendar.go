package moon

import (
	"strings"
	"time"
)

// cst 是北京时间时区。国内期货的所有时段判断都以它为准。
var cst = time.FixedZone("CST", 8*3600)

// hhmm 把 unix 秒转成 HHMM 整数（如 1430）。
func hhmm(ts int64) int {
	t := time.Unix(ts, 0).In(cst)
	return t.Hour()*100 + t.Minute()
}

// toMin 把 HHMM 转成当日起始的分钟数。
func toMin(hhmm int) int { return (hhmm/100)*60 + hhmm%100 }

// TradingDay 返回 ts 所属的**交易日**，格式 YYYYMMDD。
//
// 规则：>= 18:00 的夜盘归入下一交易日。若下一自然日是周末，再顺延到周一——
// tick 缺 TradingDay 字段时（盘口缺失/第三方数据源）才走这条回退路径，
// 周五夜盘若归到周六，平今/平昨与日收益统计都会错。
// 节假日无法从时间本身推出，回退路径不处理（正常 CTP 数据带 TradingDay，不受影响）。
// 跨月用 time 加法而不是整数加 100，避免 20260131+100=20260231 这种错误。
func TradingDay(ts int64) int {
	t := time.Unix(ts, 0).In(cst)
	if t.Hour() >= 18 {
		t = t.AddDate(0, 0, 1)
	}
	for t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
		t = t.AddDate(0, 0, 1)
	}
	return t.Year()*10000 + int(t.Month())*100 + t.Day()
}

// inWindow 判断 ts 是否落在 [lo, hi) 的 HHMM 窗口内，支持跨零点（如 2230→2300 或 2330→0100）。
func inWindow(ts int64, lo, hi int) bool {
	m := toMin(hhmm(ts))
	a, b := toMin(lo), toMin(hi)
	if a <= b {
		return m >= a && m < b
	}
	return m >= a || m < b
}

// FlatWindow 判断 ts 是否处于「时段结束前必须平仓」的窗口。
//
// 日盘：结束前 flatBefore 分钟起，到 DayEnd（含端点，避免收市那一根还能开仓）。
// 夜盘：结束前 flatBefore 分钟起，到 NightEnd。
// 跨零点的夜盘（01:00 / 02:30）用分钟数补齐 1440 后再比较。
func FlatWindow(ts int64, spec Spec, flatBefore int) bool {
	if flatBefore <= 0 {
		flatBefore = 0
	}
	m := toMin(hhmm(ts))
	dayEnd := spec.DayEnd
	if dayEnd == 0 {
		dayEnd = 1500
	}
	// 日盘 08:00-16:00 之间
	if m >= 480 && m <= toMin(dayEnd)+1 {
		return m >= toMin(dayEnd)-flatBefore && m <= toMin(dayEnd)
	}
	if spec.NightEnd == 0 {
		return false
	}
	// 夜盘：20:00 起或凌晨
	if m >= 1200 || m < 400 {
		cur := m
		if cur < 480 {
			cur += 1440
		}
		end := toMin(spec.NightEnd)
		if end < 480 {
			end += 1440
		}
		return cur >= end-flatBefore && cur <= end
	}
	return false
}

// OpenBlackout 判断 ts 是否处于「开盘前 5 分钟不许开新仓」的窗口：
// 09:00–09:05 / 13:30–13:35 / 21:00–21:05。
func OpenBlackout(ts int64) bool {
	return inWindow(ts, 900, 905) || inWindow(ts, 1330, 1335) || inWindow(ts, 2100, 2105)
}

// TradingSessionStart 返回 ts 所在交易时段的起始 unix 秒（CST）；ok=false 表示
// 当前处于休市时段（午休、收盘后、周末、品种无夜盘/夜盘已结束等）。
//
// 时段口径（国内期货）：
//   - 商品（SHFE/DCE/CZCE/INE/GFEX）：日盘 09:00-10:15、10:30-11:30、
//     13:30-DayEnd；夜盘 21:00-NightEnd（NightEnd=230/100 跨零点）。
//   - CFFEX：日盘 09:30-11:30、13:00-DayEnd（国债期货默认 15:15，其余 15:00）。
//   - 夜盘仅在周一至周五晚上开市；跨零点部分顺延到周二至周六凌晨。
//
// 注意：没有节假日日历；法定节假日若无 tick，无法仅凭时间判断，调用方需
// 保证休市日不运行实盘或自行通过 Spec.DayEnd/NightEnd/停机机制处理。
func TradingSessionStart(ts int64, spec Spec) (int64, bool) {
	t := time.Unix(ts, 0).In(cst)
	wd := t.Weekday()
	tod := t.Hour()*60 + t.Minute()

	if wd != time.Saturday && wd != time.Sunday {
		for _, w := range daySessionWindows(spec) {
			if tod >= w[0] && tod < w[1] {
				return time.Date(t.Year(), t.Month(), t.Day(), w[0]/60, w[0]%60, 0, 0, cst).Unix(), true
			}
		}
	}
	if spec.NightEnd == 0 {
		return 0, false
	}
	nightEnd := toMin(spec.NightEnd)
	crosses := nightEnd < 720
	if tod >= 21*60 && (crosses || tod < nightEnd) &&
		wd != time.Saturday && wd != time.Sunday {
		return time.Date(t.Year(), t.Month(), t.Day(), 21, 0, 0, 0, cst).Unix(), true
	}
	if crosses && tod < nightEnd {
		prev := t.AddDate(0, 0, -1)
		if pwd := prev.Weekday(); pwd != time.Saturday && pwd != time.Sunday {
			return time.Date(prev.Year(), prev.Month(), prev.Day(), 21, 0, 0, 0, cst).Unix(), true
		}
	}
	return 0, false
}

// InTradingSession 报告 ts 是否处于该品种的交易时段内。
func InTradingSession(ts int64, spec Spec) bool {
	_, ok := TradingSessionStart(ts, spec)
	return ok
}

func daySessionWindows(spec Spec) [][2]int {
	dayEnd := spec.DayEnd
	if dayEnd == 0 {
		if spec.Exchange == "CFFEX" && isTreasuryCode(spec.Code) {
			dayEnd = 1515
		} else {
			dayEnd = 1500
		}
	}
	endMin := toMin(dayEnd)
	if strings.EqualFold(spec.Exchange, "CFFEX") {
		wins := [][2]int{{9*60 + 30, 11*60 + 30}}
		if endMin > 13*60 {
			wins = append(wins, [2]int{13 * 60, endMin})
		}
		return wins
	}
	wins := [][2]int{{9 * 60, 10*60 + 15}, {10*60 + 30, 11*60 + 30}}
	if endMin > 13*60+30 {
		wins = append(wins, [2]int{13*60 + 30, endMin})
	}
	return wins
}

func isTreasuryCode(code string) bool {
	switch strings.ToLower(code) {
	case "t", "tf", "tl", "ts":
		return true
	}
	return false
}
