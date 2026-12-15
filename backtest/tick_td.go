package backtest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ztrade/moon/core"
)

// TDFeed 从 TDengine（ctp 库，stable `market`）读 CTP tick 快照。
//
// 表名规则：主连 tick 子表为 t_<code>_____<16位hex>，
// 例如 AP 主连 = t_ap_____7f716a7fa417a2e9。构造时自动解析，不必手填。
//
// 缓存策略：一次载入一整天（约 1.8 万条），命中即复用。
// 引擎按 bar 顺序推进，所以缓存命中率接近 100%。
type TDFeed struct {
	base  string
	auth  string
	table string
	hc    *http.Client
	// mult 合约乘数。★ 关键口径：
	//   ctp.market 存的是**原始报价**（元/吨、元/桶），
	//   而本库内部统一用**每手名义价**（原始价 × mult）。
	//   所以 tick 读进来必须乘 mult，否则止损价与成交价量纲不一致
	//   （实测 AP 差 10 倍、EB 差 5 倍）。
	mult float64

	// 预取窗口：请求第 D 天时，后台并发加载 D+1..D+(prefetchDays)。
	// 引擎按天顺序推进，所以串行调用也能吃满并发——外面看到的语义仍是
	// 「按需返回某一天的 tick」，没有把并发暴露给引擎。
	// 之前是单天缓存（cDay/cTs），950 天的 REST+JSON 完全串行：
	// 单品种 3.8 年 user 171s（JSON 解析占大头），24 核只用到 1 核。
	//
	// 组合回测里每个品种各有一份 TDFeed，窗口内存按品种数放大；
	// 用 SetCacheWindow 给组合回测调小预取/保留天数。
	wmu          sync.Mutex
	win          map[int64]*dayLoad
	prefetchDays int64
	keepDays     int64
}

// 预取并发天数。8 天在途、每天约 4MB 解析后内存，约 35MB 峰值；
// TDengine REST 实测单天查询 14ms，8 并发不会打满。
const (
	tdPrefetchDays = 8
	tdKeepDays     = 16 // 窗口保留最近天数，防 950 天全驻留（约 70MB）
)

// dayLoad 是一天的加载状态：done 关闭后可安全读 ts/err（close 给出 happens-before）。
type dayLoad struct {
	done chan struct{}
	ts   []Tick
	err  error
}

// NewTDFeed 构造一个 TDengine tick 源。symbol 为小写品种码（如 "ap"）。
// NewTDFeed 连上 TDengine 并解析品种对应的主连子表。
//
// 本函数不做任何数据清洗：读到的 tick 什么样就什么样。
// 数据质量（缺口、补数、异常快照）属于采集入库侧的职责，
// 框架在这里再做一遍过滤只会把数据问题藏进回测逻辑里。
func NewTDFeed(baseURL, user, pass, symbol string, mult float64) (*TDFeed, error) {
	if baseURL == "" {
		baseURL = "http://127.0.0.1:6041/rest/sql"
	}
	if user == "" {
		user = "root"
	}
	if pass == "" {
		pass = "taosdata"
	}
	if mult <= 0 {
		mult = 1
	}
	f := &TDFeed{
		base:         baseURL,
		auth:         "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass)),
		hc:           &http.Client{Timeout: 120 * time.Second},
		mult:         mult,
		win:          map[int64]*dayLoad{},
		prefetchDays: tdPrefetchDays,
		keepDays:     tdKeepDays,
	}
	tbl, err := f.resolve(strings.ToLower(symbol))
	if err != nil {
		return nil, err
	}
	f.table = tbl
	return f, nil
}

// Table 返回解析到的主连子表名（便于核对）。
func (f *TDFeed) Table() string { return f.table }

// SetCacheWindow 调整日缓存的预取/保留天数（0 表示不预取/不保留历史）。
//
// 单品种回测用默认值即可（8 天预取、16 天保留，约几十 MB）。
// 组合回测里每个品种一份 TDFeed，窗口内存按品种数叠加；撮合按时间单调推进，
// 只需要当前日附近的数据，所以 runner 会给组合里的 feed 调小这两个值。
// 应在开始取数前调用。
func (f *TDFeed) SetCacheWindow(prefetchDays, keepDays int) {
	if prefetchDays < 0 {
		prefetchDays = 0
	}
	if keepDays < 0 {
		keepDays = 0
	}
	f.wmu.Lock()
	f.prefetchDays = int64(prefetchDays)
	f.keepDays = int64(keepDays)
	f.wmu.Unlock()
}

// Reset 清空已加载的日缓存。
//
// 批量合成 bar（BarsFromTicks / BarsCached）按天顺序推进，结束时窗口里留下的是
// **区间末尾**的若干天；随后从区间起点逐 bar 撮合时，这些「未来」的日数据既不会
// 再被顺序命中，又会在多品种组合里按品种数成倍占用内存（每品种十余天 tick）。
// 所以在批量合成结束后主动释放，把内存换成一两次多余的按天查询。
func (f *TDFeed) Reset() {
	f.wmu.Lock()
	f.win = map[int64]*dayLoad{}
	f.wmu.Unlock()
}

// resolve 在 information_schema 里找出该品种的主连子表。
func (f *TDFeed) resolve(symbol string) (string, error) {
	rows, err := f.query("select table_name from information_schema.ins_tables where db_name='ctp'")
	if err != nil {
		return "", err
	}
	re := regexp.MustCompile(`^t_` + regexp.QuoteMeta(symbol) + `_+[0-9a-f]{16}$`)
	for _, r := range rows {
		if len(r) == 0 {
			continue
		}
		s, _ := r[0].(string)
		if re.MatchString(s) {
			return s, nil
		}
	}
	return "", fmt.Errorf("TDengine 里找不到 %s 的主连 tick 表（t_%s_*_<hash>）", symbol, symbol)
}

func utcISO(sec int64) string {
	return time.Unix(sec, 0).UTC().Format("2006-01-02T15:04:05.000Z")
}

// Ticks 实现 TickFeed。
//
// 引擎**逐 bar**调用 Ticks，同一天会被连续调几十次（1m bar 一天 48 次）。
// 当天行情是升序切片，逐次全量扫描等于每根 bar 都翻一遍整天缓存，
// 白白多做几十倍比较；这里用二分定位区间起点，只拷贝真正落在 [from, to) 的行情。
func (f *TDFeed) Ticks(from, to int64) ([]Tick, error) {
	if to <= from {
		return nil, nil
	}
	var out []Tick
	for day := from - from%86400; day < to; day += 86400 {
		ts, err := f.loadDay(day)
		if err != nil {
			return nil, err
		}
		out = append(out, tickRange(ts, from, to)...)
	}
	return out, nil
}

// tickRange 从按时间升序的 tick 切片里取出 [from, to) 的行情。
// 时间比较用 int64 截断（Ts 是含毫秒的秒数），与历史上全量过滤的口径一致。
func tickRange(ts []Tick, from, to int64) []Tick {
	lo := sort.Search(len(ts), func(i int) bool { return int64(ts[i].Ts) >= from })
	out := make([]Tick, 0, 8)
	for i := lo; i < len(ts); i++ {
		if int64(ts[i].Ts) >= to {
			break
		}
		out = append(out, ts[i])
	}
	return out
}

// loadDay 返回某一天的 tick。窗口里已有就等它加载完；没有则现发起，
// 同时把后面 prefetchDays 天也丢给后台并发加载——引擎按天顺序推进，
// 等它走到下一天时数据通常已就绪，串行调用因此能吃满多核。
func (f *TDFeed) loadDay(day int64) ([]Tick, error) {
	f.wmu.Lock()
	e := f.ensureLocked(day)
	f.prefetchLocked(day)
	f.evictLocked(day)
	f.wmu.Unlock()
	<-e.done
	return e.ts, e.err
}

// ensureLocked 取或建某天的加载任务（调用方必须持有 wmu）。
func (f *TDFeed) ensureLocked(day int64) *dayLoad {
	if e, ok := f.win[day]; ok {
		return e
	}
	e := &dayLoad{done: make(chan struct{})}
	f.win[day] = e
	go func() {
		e.ts, e.err = f.loadDayDirect(day)
		close(e.done)
	}()
	return e
}

// prefetchLocked 并发预取 day 之后的若干天（调用方必须持有 wmu）。
func (f *TDFeed) prefetchLocked(day int64) {
	for i := int64(1); i <= f.prefetchDays; i++ {
		f.ensureLocked(day + i*86400)
	}
}

// evictLocked 丢弃 day 之前 keepDays 天以外、且已加载完成的任务（调用方必须持有 wmu）。
// 仍在加载的不删：删了会让已经拿到 *dayLoad 的调用方等不到 done。
func (f *TDFeed) evictLocked(day int64) {
	cut := day - f.keepDays*86400
	for d, e := range f.win {
		if d >= cut {
			continue
		}
		select {
		case <-e.done:
			delete(f.win, d)
		default:
		}
	}
}

// loadDayDirect 直接向 TDengine 拉一天（不碰窗口，可被多个 goroutine 并发调用）。
func (f *TDFeed) loadDayDirect(day int64) ([]Tick, error) {
	// 取 5 档价 + 量：成交必须按对手方挂单量逐档吃，只取一档价会低估成本
	// （实测 AP 一档量中位仅 11 手、p10 仅 2 手，而手数可达 10 手）。
	sql := fmt.Sprintf(
		"select to_unixtimestamp(ts),last_price,volume,trading_day,"+
			"bid_price1,bid_volume1,bid_price2,bid_volume2,bid_price3,bid_volume3,bid_price4,bid_volume4,bid_price5,bid_volume5,"+
			"ask_price1,ask_volume1,ask_price2,ask_volume2,ask_price3,ask_volume3,ask_price4,ask_volume4,ask_price5,ask_volume5 "+
			"from ctp.%s where ts >= '%s' and ts < '%s' order by ts",
		f.table, utcISO(day), utcISO(day+86400))
	rows, err := f.query(sql)
	if err != nil {
		return nil, err
	}
	out := make([]Tick, 0, len(rows))
	for _, r := range rows {
		if len(r) < 24 {
			continue
		}
		// ★ to_unixtimestamp 在 TDengine 里返回的是**毫秒**（实测 1795053480000），
		// 除以 1000 得秒；保留小数以区分同秒两笔快照。
		t := Tick{
			Ts:     num(r[0]) / 1000.0,
			Last:   num(r[1]) * f.mult,
			Volume: num(r[2]),
		}
		if sd, ok := r[3].(string); ok {
			t.TradingDay = sd
		}
		for i := 0; i < 5; i++ {
			t.Bids[i] = Level{Px: num(r[4+i*2]) * f.mult, Vol: num(r[5+i*2])}
			t.Asks[i] = Level{Px: num(r[14+i*2]) * f.mult, Vol: num(r[15+i*2])}
		}
		if t.Last <= 0 {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}

// BarsFromTicks 拉取 [from,to) 的 tick 并合成为 period 秒的 bar。
//
// 这是「bar 与 tick 同源」的入口：bar 不是外部表，而是用撮合同一批 tick 现合成。
//
// 分段拉取：单品种四年约 1800 万条 tick，一次全载入内存不现实。
// 分段边界对齐到 30 天整数倍（必为 UTC 零点，即北京 08:00，处于盘前死区），
// 所以不会把任何一根 bar 劈开，也不会丢成交。
func (f *TDFeed) BarsFromTicks(from, to int64, period int64) ([]Bar, error) {
	a := core.NewTickAgg(period)
	err := f.forEachDay(from, to, func(day int64, ts []Tick) error {
		seg := ts
		// 首天/末天按 [from,to) 裁剪；完整的天直接复用切片，不做拷贝
		if from > day || to < day+86400 {
			seg = make([]Tick, 0, len(ts))
			for _, t := range ts {
				if int64(t.Ts) >= from && int64(t.Ts) < to {
					seg = append(seg, t)
				}
			}
		}
		a.Add(seg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a.Result(), nil
}

// forEachDay 逐天拉取 tick 并立即回调，不让所有天的数据同时驻留内存。
//
// 关键点：TDengine 查询本来就是逐天发的（loadDay），之前只是把每天的结果
// 拼成了一个大切片再返回。改成回调后查询次数不变、性能不变，
// 而内存峰值从「30 天合计」降到「单天」。
func (f *TDFeed) forEachDay(from, to int64, fn func(day int64, ts []Tick) error) error {
	for day := from - from%86400; day < to; day += 86400 {
		ts, err := f.loadDay(day)
		if err != nil {
			return err
		}
		if err := fn(day, ts); err != nil {
			return err
		}
	}
	return nil
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	case string:
		var f float64
		fmt.Sscanf(x, "%g", &f)
		return f
	}
	return 0
}

// query 执行一条 SQL，返回原始行。
func (f *TDFeed) query(sql string) ([][]any, error) {
	req, err := http.NewRequest("POST", f.base, strings.NewReader(sql))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", f.auth)
	resp, err := f.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var out struct {
		Code int     `json:"code"`
		Desc string  `json:"desc"`
		Data [][]any `json:"data"`
		Cols [][]any `json:"column_meta"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("TDengine 返回无法解析：%s", truncate(string(body), 200))
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("TDengine 错误 %d: %s", out.Code, out.Desc)
	}
	return out.Data, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
