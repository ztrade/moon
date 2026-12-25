package backtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ctpRollPayload 是 ctpmonitor GET /rolls 的响应。protojson 默认把 int64
// 序列化成字符串（"1680742740500"），这里同时兼容字符串和数字两种写法，
// 并兼容 snake_case 字段名，避免对端调整序列化风格时直接挂掉。
type ctpRollPayload struct {
	Data    []ctpRollItem `json:"data"`
	Initial string        `json:"initial"`
}

type ctpRollItem struct {
	Product      string          `json:"product"`
	Day          string          `json:"day"`
	PrevDay      string          `json:"prevDay"`
	PrevContract string          `json:"prevContract"`
	Contract     string          `json:"contract"`
	SwitchTs     json.RawMessage `json:"switchTs"`

	// snake_case 兼容（protojson UseProtoNames 时的字段名）。
	PrevDaySnake      string          `json:"prev_day"`
	PrevContractSnake string          `json:"prev_contract"`
	SwitchTsSnake     json.RawMessage `json:"switch_ts"`
}

func parseJSONInt64Flex(raw json.RawMessage) (int64, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0, fmt.Errorf("空数字")
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		unq, err := strconv.Unquote(s)
		if err != nil {
			return 0, err
		}
		s = strings.TrimSpace(unq)
	}
	if s == "" {
		return 0, fmt.Errorf("空数字")
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	return v, nil
}

func msToUnixSeconds(ms int64) int64 {
	// 正常接口返回 epoch 毫秒；小于 1e12 的值按已经是秒兼容。
	if ms >= 1_000_000_000_000 {
		return ms / 1000
	}
	if ms > 0 {
		return ms
	}
	return 0
}

// FetchRollScheduleFromCtpMonitor 调用 ctpmonitor 的 GET /rolls 接口并转换成
// moon 的本地换月表（不落盘，由调用方 SaveRollSchedule）。
//
// from/to 是回测区间 [from, to) 的 unix 秒；按 start/end 查询 ctpmonitor，
// 并本地再按 switchTs 裁剪到 [from, to)。ctpmonitor 的 initial 是“区间起点
// 当天的主力”，如果区间起点正好是换月日且换月点仍在区间内，首个 Roll.Old
// 才是区间起点使用的合约；这里以保留后的首个 Roll.Old 为准。
func FetchRollScheduleFromCtpMonitor(baseURL, symbol string, from, to int64, opt RollGenOptions) (*RollSchedule, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	symbol = strings.ToLower(strings.TrimSpace(symbol))
	if baseURL == "" {
		return nil, fmt.Errorf("moon: ctpmonitor URL 为空")
	}
	if symbol == "" {
		return nil, fmt.Errorf("moon: ctpmonitor rolls 需要 symbol")
	}
	u, err := url.Parse(baseURL + "/rolls")
	if err != nil {
		return nil, fmt.Errorf("moon: ctpmonitor URL 非法: %w", err)
	}
	q := u.Query()
	q.Set("symbol", symbol)
	if from > 0 {
		q.Set("start", strconv.FormatInt(from*1000, 10))
	}
	if to > 0 {
		// ctpmonitor 的 end 按换月日 inclusive 过滤；回测区间 [from, to)
		// 需要排除 to 当天，因此用 to-1ms。
		q.Set("end", strconv.FormatInt(to*1000-1, 10))
	}
	u.RawQuery = q.Encode()

	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("moon: 请求 ctpmonitor /rolls 失败: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("moon: 读取 ctpmonitor /rolls 失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("moon: ctpmonitor /rolls HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload ctpRollPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("moon: 解析 ctpmonitor /rolls 失败: %w", err)
	}
	var rolls []Roll
	for i, it := range payload.Data {
		product := it.Product
		day := it.Day
		prevContract := it.PrevContract
		contract := it.Contract
		switchRaw := it.SwitchTs
		// snake_case 回退
		if prevContract == "" {
			prevContract = it.PrevContractSnake
		}
		if len(switchRaw) == 0 || string(switchRaw) == "null" {
			switchRaw = it.SwitchTsSnake
		}
		if product == "" {
			product = symbol
		}
		if !strings.EqualFold(strings.TrimSpace(product), symbol) {
			return nil, fmt.Errorf("moon: ctpmonitor /rolls 第 %d 条 product=%q 与请求 %q 不一致", i, product, symbol)
		}
		tradingDay, err := strconv.Atoi(strings.TrimSpace(day))
		if err != nil || tradingDay < 19900101 {
			return nil, fmt.Errorf("moon: ctpmonitor /rolls 第 %d 条 day=%q 非法", i, day)
		}
		swMs, err := parseJSONInt64Flex(switchRaw)
		if err != nil {
			return nil, fmt.Errorf("moon: ctpmonitor /rolls 第 %d 条 switchTs 非法: %w", i, err)
		}
		sw := msToUnixSeconds(swMs)
		if sw <= 0 {
			return nil, fmt.Errorf("moon: ctpmonitor /rolls 第 %d 条 switchTs=%d 非法", i, swMs)
		}
		if prevContract == "" || contract == "" {
			return nil, fmt.Errorf("moon: ctpmonitor /rolls 第 %d 条缺少 prevContract/contract", i)
		}
		// 只保留真落在回测区间 [from, to) 内的换月点。
		if from > 0 && sw < from {
			continue
		}
		if to > 0 && sw >= to {
			continue
		}
		rolls = append(rolls, Roll{
			TradingDay: tradingDay,
			SwitchTs:   sw,
			Old:        strings.TrimSpace(prevContract),
			New:        strings.TrimSpace(contract),
			Reason:     "ctpmonitor:juejin_main",
		})
	}
	// ctpmonitor 返回已按 (day, product) 排序；这里仍按 switchTs 再校验一次。
	for i := 1; i < len(rolls); i++ {
		if rolls[i].SwitchTs <= rolls[i-1].SwitchTs {
			return nil, fmt.Errorf("moon: ctpmonitor /rolls 返回的换月顺序非递增（%d <= %d）",
				rolls[i].SwitchTs, rolls[i-1].SwitchTs)
		}
	}
	initial := strings.TrimSpace(payload.Initial)
	if len(rolls) > 0 {
		initial = rolls[0].Old
	}
	if initial == "" {
		return nil, fmt.Errorf("moon: ctpmonitor /rolls 缺少 initial，无法确定区间起点合约")
	}
	rule := strings.TrimSpace(opt.Rule)
	if rule == "" {
		rule = "ctpmonitor:juejin_main@v1"
	}
	source := strings.TrimSpace(opt.Source)
	if source == "" {
		source = "ctpmonitor:" + baseURL + "/rolls"
	}
	covFrom := strings.TrimSpace(opt.CoverageFrom)
	covTo := strings.TrimSpace(opt.CoverageTo)
	if covFrom == "" && covTo == "" && from > 0 && to > 0 {
		covFrom = rollTsDate(from)
		covTo = rollTsDate(to)
	}
	generated := strings.TrimSpace(opt.GeneratedAt)
	if generated == "" {
		generated = time.Now().Format(time.RFC3339)
	}
	sc := &RollSchedule{
		Version: 1, Symbol: symbol, Initial: initial, Rule: rule,
		Source: source, GeneratedAt: generated,
		Coverage: RollCoverage{From: covFrom, To: covTo},
		Rolls:    rolls,
	}
	if err := sc.Validate(); err != nil {
		return nil, err
	}
	return sc, nil
}
