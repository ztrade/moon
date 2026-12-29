package backtest

import (
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// RollSnapshot 某个交易日收盘后一个真实合约的活跃度快照。
type RollSnapshot struct {
	Contract     string
	FirstTick    int64 // earliest observed quote; zero means the caller supplied the opening contract universe
	OpenInterest float64
	Volume       float64
	LastPrice    float64
}

// RollDay 一个交易日的逐合约快照与交易日首个行情时刻。
type RollDay struct {
	TradingDay   int // YYYYMMDD
	SessionStart int64
	Contracts    []RollSnapshot
}

// RollGenOptions 生成换月表的规则参数。
type RollGenOptions struct {
	Rule         string // 默认 oi_lead_2d；支持 oi/volume 与 lead_Nd
	CoverageFrom string // YYYY-MM-DD；空则取首日
	CoverageTo   string // YYYY-MM-DD（不含）；空则取末日次日
	Source       string
	GeneratedAt  string
}

// ParseRollRule 解析 "oi_lead_2d" / "volume_lead_3d" 这类规则。
func ParseRollRule(rule string) (metric string, leadDays int, canonical string, err error) {
	rule = strings.ToLower(strings.TrimSpace(rule))
	if rule == "" {
		rule = "oi_lead_2d"
	}
	parts := strings.Split(rule, "_lead_")
	if len(parts) != 2 {
		return "", 0, "", fmt.Errorf("换月规则 %q 格式应为 <oi|volume>_lead_<N>d", rule)
	}
	metric = parts[0]
	if metric != "oi" && metric != "volume" {
		return "", 0, "", fmt.Errorf("换月规则 %q 的指标只支持 oi 或 volume", rule)
	}
	d := strings.TrimSuffix(parts[1], "d")
	n, e := strconv.Atoi(d)
	if e != nil || n < 1 {
		return "", 0, "", fmt.Errorf("换月规则 %q 的领先天数非法", rule)
	}
	leadDays = n
	canonical = fmt.Sprintf("%s_lead_%dd", metric, n)
	return metric, leadDays, canonical, nil
}

func isProductContract(symbol, contract string) bool {
	symbol = strings.ToLower(strings.TrimSpace(symbol))
	contract = strings.ToLower(strings.TrimSpace(contract))
	if symbol == "" || !strings.HasPrefix(contract, symbol) {
		return false
	}
	suffix := contract[len(symbol):]
	if len(suffix) < 3 {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	return true
}

func rollMetric(s RollSnapshot, metric string) float64 {
	if metric == "volume" {
		return s.Volume
	}
	return s.OpenInterest
}

func rollDateOfDay(day int) (time.Time, error) {
	y, m, d := day/10000, (day/100)%100, day%100
	if y < 1990 || m < 1 || m > 12 || d < 1 || d > 31 {
		return time.Time{}, fmt.Errorf("非法交易日 %d", day)
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, cst)
	if t.Year() != y || int(t.Month()) != m || t.Day() != d {
		return time.Time{}, fmt.Errorf("非法交易日 %d", day)
	}
	return t, nil
}

// GenerateRollSchedule 根据逐日逐合约快照与确定规则生成换月表（纯函数，可离线测试）。
//
// 规则：每个交易日收盘后取指标最高的合约为候选；候选连续 leadDays 个交易日
// 高于当前主力后，在下一个交易日的第一笔行情时刻切换。换月决定只使用当时
// 已经知道的日度快照，不会用全区间最大值反推历史主力。
func GenerateRollSchedule(symbol string, days []RollDay, opt RollGenOptions) (*RollSchedule, error) {
	symbol = strings.ToLower(strings.TrimSpace(symbol))
	if symbol == "" {
		return nil, fmt.Errorf("moon: rollgen 需要 symbol")
	}
	metric, leadDays, canonical, err := ParseRollRule(opt.Rule)
	if err != nil {
		return nil, err
	}
	if len(days) == 0 {
		return nil, fmt.Errorf("moon: rollgen 没有可用交易日数据")
	}
	ds := append([]RollDay(nil), days...)
	sort.Slice(ds, func(i, j int) bool { return ds[i].TradingDay < ds[j].TradingDay })
	for i := 1; i < len(ds); i++ {
		if ds[i].TradingDay == ds[i-1].TradingDay {
			return nil, fmt.Errorf("moon: rollgen 交易日 %d 重复", ds[i].TradingDay)
		}
	}
	// 过滤非本品种的合成序列/其它品种，并选出每日指标最高的合约。
	leaderByDay := make([]string, len(ds))
	for i, d := range ds {
		var best RollSnapshot
		ok := false
		for _, c := range d.Contracts {
			if !isProductContract(symbol, c.Contract) {
				continue
			}
			v := rollMetric(c, metric)
			if !ok || v > rollMetric(best, metric) ||
				(v == rollMetric(best, metric) && c.Contract < best.Contract) {
				best = c
				ok = true
			}
		}
		if !ok {
			return nil, fmt.Errorf("moon: rollgen 交易日 %d 没有 %s 的真实合约快照", d.TradingDay, symbol)
		}
		if d.SessionStart <= 0 {
			return nil, fmt.Errorf("moon: rollgen 交易日 %d 缺少 session_start", d.TradingDay)
		}
		leaderByDay[i] = best.Contract
	}

	// Bootstrap from the listed contracts without using first-day closing metrics.
	initial := ""
	for _, c := range ds[0].Contracts {
		if (c.FirstTick == 0 || c.FirstTick <= ds[0].SessionStart) && isProductContract(symbol, c.Contract) && (initial == "" || c.Contract < initial) {
			initial = c.Contract
		}
	}
	if initial == "" {
		return nil, fmt.Errorf("moon: no contracts observed at initial session start")
	}
	current := initial
	challenger := ""
	streak := 0
	var rolls []Roll
	for i := 0; i < len(ds); i++ {
		leader := leaderByDay[i]
		if leader == current {
			challenger, streak = "", 0
			continue
		}
		if leader == challenger {
			streak++
		} else {
			challenger, streak = leader, 1
		}
		if streak < leadDays {
			continue
		}
		// 需要下一个交易日的起始时刻作为切换点；最后一个交易日没有下一天，
		// 不生成悬空换月。
		if i+1 >= len(ds) {
			continue
		}
		next := ds[i+1]
		rolls = append(rolls, Roll{
			TradingDay: next.TradingDay,
			SwitchTs:   next.SessionStart,
			Old:        current,
			New:        leader,
			Reason:     canonical,
		})
		current = leader
		challenger, streak = "", 0
	}

	covFrom := strings.TrimSpace(opt.CoverageFrom)
	covTo := strings.TrimSpace(opt.CoverageTo)
	if covFrom == "" {
		t, err := rollDateOfDay(ds[0].TradingDay)
		if err != nil {
			return nil, err
		}
		covFrom = t.Format("2006-01-02")
	}
	if covTo == "" {
		t, err := rollDateOfDay(ds[len(ds)-1].TradingDay)
		if err != nil {
			return nil, err
		}
		covTo = t.AddDate(0, 0, 1).Format("2006-01-02")
	}
	s := &RollSchedule{
		Version: 1, Symbol: symbol, Initial: initial, Rule: canonical,
		Source: opt.Source, GeneratedAt: opt.GeneratedAt,
		Coverage: RollCoverage{From: covFrom, To: covTo},
		Rolls:    rolls,
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s, nil
}

// QueryTDengineRollDays 从 TDengine ctp.market 读取区间内逐交易日、逐合约的
// 收盘 OI/成交量快照与交易日首个行情时刻，供 GenerateRollSchedule 使用。
//
// 该函数只做数据读取；规则与落盘由调用方决定（runner -roll-sync 会调它）。
func QueryTDengineRollDays(baseURL, user, pass, symbol string, from, to int64) ([]RollDay, error) {
	if user == "" {
		user = "root"
	}
	if pass == "" {
		pass = "taosdata"
	}
	db, err := sql.Open("taosWS", tdWSDSN(baseURL, user, pass))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	symbol = strings.ToLower(strings.TrimSpace(symbol))
	// 换月数据按交易日查询；前后各放宽一天，覆盖夜盘跨自然日。
	rows, err := db.Query(
		"select distinct trading_day from ctp.market where ts >= ? and ts < ? order by trading_day",
		time.Unix(from-86400, 0), time.Unix(to+86400, 0))
	if err != nil {
		return nil, fmt.Errorf("查询交易日失败: %w", err)
	}
	var dayStrs []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return nil, err
		}
		if len(s) == 8 {
			dayStrs = append(dayStrs, s)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	var out []RollDay
	for _, dayStr := range dayStrs {
		td, err := strconv.Atoi(dayStr)
		if err != nil {
			continue
		}
		_, err = rollDateOfDay(td)
		if err != nil {
			continue
		}
		r2, err := db.Query(
			"select instrument_id, last(open_interest), last(volume), last(last_price), to_unixtimestamp(first(ts)) "+
				"from ctp.market where trading_day = ? group by instrument_id",
			dayStr)
		if err != nil {
			return nil, fmt.Errorf("查询交易日 %s 合约快照失败: %w", dayStr, err)
		}
		day := RollDay{TradingDay: td}
		for r2.Next() {
			var (
				id          string
				oi, vol, px float64
				firstMs     int64
			)
			if err := r2.Scan(&id, &oi, &vol, &px, &firstMs); err != nil {
				r2.Close()
				return nil, err
			}
			if !isProductContract(symbol, id) {
				continue
			}
			day.Contracts = append(day.Contracts, RollSnapshot{
				Contract: id, FirstTick: firstMs / 1000, OpenInterest: oi, Volume: vol, LastPrice: px,
			})
			if firstMs > 0 {
				ts := firstMs / 1000
				if day.SessionStart == 0 || ts < day.SessionStart {
					day.SessionStart = ts
				}
			}
		}
		if err := r2.Err(); err != nil {
			r2.Close()
			return nil, err
		}
		r2.Close()
		if len(day.Contracts) > 0 {
			out = append(out, day)
		}
	}
	return out, nil
}
