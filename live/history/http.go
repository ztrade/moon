// Package history 提供 HTTP 历史 K 线源，供实盘启动前预热策略 History。
// 返回价格按品种乘数换算为 moon 的每手名义价。
package history

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	live "github.com/ztrade/moon/live"
)

// HTTP 从可配置 JSON 接口加载历史 bar。URL 支持 {symbol}/{period}/{start}/
// {end}/{start_ms}/{end_ms}/{limit} 占位符；没有占位符时以 query 参数追加。
// 返回体可为 bar 数组或 {data:[...]} / {bars:[...]} / {klines:[...]}。
type HTTP struct {
	URL    string
	Client *http.Client
}

func NewHTTP(rawURL string) *HTTP {
	return &HTTP{URL: rawURL, Client: &http.Client{Timeout: 10 * time.Second}}
}

func (h *HTTP) Name() string { return "HTTP 历史数据" }

// Bars 实现 live.HistorySource。请求时间窗口按 limit 估算并覆盖非交易时段；
// HTTP 返回的原始报价按 sym.Spec.Effective(sym.Contract).Mult 转为每手名义价。
func (h *HTTP) Bars(ctx context.Context, sym live.LiveSymbol, period int64, limit int) ([]live.Bar, error) {
	if strings.TrimSpace(h.URL) == "" {
		return nil, fmt.Errorf("history: empty url")
	}
	if period <= 0 {
		period = 60
	}
	if limit <= 0 {
		limit = 5000
	}
	end := time.Now().Add(time.Minute)
	lookback := time.Duration(limit) * time.Duration(period) * time.Second * 6
	if lookback < 30*24*time.Hour {
		lookback = 30 * 24 * time.Hour
	}
	if lookback > 180*24*time.Hour {
		lookback = 180 * 24 * time.Hour
	}
	start := end.Add(-lookback)
	symbol := sym.Symbol
	if symbol == "" {
		symbol = sym.Key
	}
	mult := sym.Spec.Effective(sym.Contract).Mult
	if mult <= 0 {
		mult = 1
	}

	bars, err := h.fetchOnce(ctx, symbol, period, start, end, limit, false)
	if err == nil && len(bars) > 0 && barsOverlap(bars, start, end) {
		return scaleBars(bars, mult, period, limit), nil
	}
	firstErr := err
	msBars, msErr := h.fetchOnce(ctx, symbol, period, start, end, limit, true)
	if msErr == nil && len(msBars) > 0 && barsOverlap(msBars, start, end) {
		return scaleBars(msBars, mult, period, limit), nil
	}
	if firstErr != nil {
		return nil, firstErr
	}
	if msErr != nil && len(bars) == 0 {
		return nil, msErr
	}
	if len(bars) == 0 && len(msBars) == 0 {
		return nil, fmt.Errorf("history: no bars in requested range")
	}
	if len(bars) > 0 {
		return scaleBars(bars, mult, period, limit), nil
	}
	return scaleBars(msBars, mult, period, limit), nil
}

func scaleBars(bars []live.Bar, mult float64, period int64, limit int) []live.Bar {
	out := make([]live.Bar, 0, len(bars))
	for _, b := range bars {
		b.Open *= mult
		b.High *= mult
		b.Low *= mult
		b.Close *= mult
		if b.TradingDay == 0 {
			b.TradingDay = live.TradingDay(b.Start)
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	dedup := out[:0]
	for _, b := range out {
		if n := len(dedup); n > 0 && dedup[n-1].Start == b.Start {
			dedup[n-1] = b
			continue
		}
		dedup = append(dedup, b)
	}
	_ = period
	if limit > 0 && len(dedup) > limit {
		dedup = dedup[len(dedup)-limit:]
	}
	return dedup
}

func (h *HTTP) fetchOnce(ctx context.Context, symbol string, period int64, start, end time.Time, limit int, millis bool) ([]live.Bar, error) {
	periodLabel := periodString(period)
	reqURL, err := expandURL(h.URL, symbol, periodLabel, start, end, limit, millis)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("history: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("history: request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("history: read: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("history: %s: %s", resp.Status, truncate(string(body), 200))
	}
	dtos, err := decodeBars(body)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	periodDur := time.Duration(period) * time.Second
	bars := make([]live.Bar, 0, len(dtos))
	for _, d := range dtos {
		tm, ok := d.openTime()
		if !ok {
			continue
		}
		if tm.Truncate(periodDur).Add(periodDur).After(now) {
			continue // 正在形成的当前 bar 不算已收盘
		}
		open, high, low, close := float64(d.Open), float64(d.High), float64(d.Low), float64(d.Close)
		if open <= 0 || high <= 0 || low <= 0 || close <= 0 {
			continue
		}
		high = max(high, max(open, close))
		low = min(low, min(open, close))
		bars = append(bars, live.Bar{
			Start:  tm.Truncate(periodDur).Unix(),
			Open:   open,
			High:   high,
			Low:    low,
			Close:  close,
			Volume: float64(d.Volume),
		})
	}
	if len(bars) == 0 {
		return nil, fmt.Errorf("history: no usable bars in response")
	}
	sort.Slice(bars, func(i, j int) bool { return bars[i].Start < bars[j].Start })
	out := bars[:0]
	for _, b := range bars {
		if n := len(out); n > 0 && out[n-1].Start == b.Start {
			out[n-1] = b
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

func barsOverlap(bars []live.Bar, start, end time.Time) bool {
	if len(bars) == 0 {
		return false
	}
	lo, hi := start.Add(-24*time.Hour).Unix(), end.Add(24*time.Hour).Unix()
	for _, b := range bars {
		if b.Start >= lo && b.Start <= hi {
			return true
		}
	}
	return false
}

func periodString(sec int64) string {
	switch {
	case sec%3600 == 0 && sec >= 3600:
		return fmt.Sprintf("%dh", sec/3600)
	case sec%60 == 0 && sec >= 60:
		return fmt.Sprintf("%dm", sec/60)
	default:
		return fmt.Sprintf("%ds", sec)
	}
}

func expandURL(raw, symbol, period string, start, end time.Time, limit int, millis bool) (string, error) {
	startValue, endValue := start.Unix(), end.Unix()
	if millis {
		startValue, endValue = start.UnixMilli(), end.UnixMilli()
	}
	repl := strings.NewReplacer(
		"{symbol}", symbol,
		"{period}", period,
		"{start}", strconv.FormatInt(startValue, 10),
		"{end}", strconv.FormatInt(endValue, 10),
		"{start_ms}", strconv.FormatInt(start.UnixMilli(), 10),
		"{end_ms}", strconv.FormatInt(end.UnixMilli(), 10),
		"{limit}", strconv.Itoa(limit),
	)
	if strings.Contains(raw, "{") {
		return repl.Replace(raw), nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("history: parse url: %w", err)
	}
	q := u.Query()
	q.Set("symbol", symbol)
	q.Set("period", period)
	q.Set("bin", period)
	q.Set("start", strconv.FormatInt(startValue, 10))
	q.Set("end", strconv.FormatInt(endValue, 10))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		s = strings.TrimSpace(str)
	}
	if s == "" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	*f = flexFloat(v)
	return nil
}

type barDTO struct {
	Time         any       `json:"time"`
	Timestamp    any       `json:"timestamp"`
	Start        any       `json:"start"`
	OpenTime     any       `json:"open_time"`
	Datetime     string    `json:"datetime"`
	Open         flexFloat `json:"open"`
	High         flexFloat `json:"high"`
	Low          flexFloat `json:"low"`
	Close        flexFloat `json:"close"`
	Volume       flexFloat `json:"volume"`
	Turnover     flexFloat `json:"turnover"`
	OpenInterest flexFloat `json:"open_interest"`
}

func (d barDTO) openTime() (time.Time, bool) {
	if t, ok := parseTime(d.Time); ok {
		return t, true
	}
	if t, ok := parseTime(d.Timestamp); ok {
		return t, true
	}
	if t, ok := parseTime(d.Start); ok {
		return t, true
	}
	if t, ok := parseTime(d.OpenTime); ok {
		return t, true
	}
	if d.Datetime != "" {
		return parseTimeString(d.Datetime)
	}
	return time.Time{}, false
}

func decodeBars(body []byte) ([]barDTO, error) {
	var arr []barDTO
	if err := json.Unmarshal(body, &arr); err == nil {
		return arr, nil
	}
	var obj struct {
		Data   []barDTO `json:"data"`
		Bars   []barDTO `json:"bars"`
		Klines []barDTO `json:"klines"`
	}
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, fmt.Errorf("history: decode response: %w", err)
	}
	switch {
	case len(obj.Data) > 0:
		return obj.Data, nil
	case len(obj.Bars) > 0:
		return obj.Bars, nil
	case len(obj.Klines) > 0:
		return obj.Klines, nil
	default:
		return nil, fmt.Errorf("history: response contains no bars")
	}
}

func parseTime(v any) (time.Time, bool) {
	switch x := v.(type) {
	case nil:
		return time.Time{}, false
	case float64:
		return unixTime(int64(x)), true
	case int64:
		return unixTime(x), true
	case json.Number:
		n, err := x.Int64()
		if err != nil {
			return time.Time{}, false
		}
		return unixTime(n), true
	case string:
		return parseTimeString(x)
	default:
		return time.Time{}, false
	}
}

func unixTime(n int64) time.Time {
	if n <= 0 {
		return time.Time{}
	}
	if n > 1e12 {
		return time.UnixMilli(n).In(time.Local)
	}
	return time.Unix(n, 0).In(time.Local)
}

func parseTimeString(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return unixTime(n), true
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return unixTime(int64(f)), true
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
