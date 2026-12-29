package backtest

import (
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	_ "github.com/taosdata/driver-go/v3/taosWS"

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
	db     *sql.DB
	symbol string
	table  string
	// schedule 非空时按换月表读取逐合约子表，并给 tick 打上 Contract。
	schedule *RollSchedule
	// multFor 按真实合约返回合约乘数；nil 时统一用 mult（旧行为）。
	multFor func(contract string) float64
	// tables 缓存 contract -> 子表名（换月模式懒解析）。
	tablesMu sync.Mutex
	tables   map[string]string
	// mult 合约乘数。★ 关键口径：
	//   ctp.market 存的是**原始报价**（元/吨、元/桶），
	//   而本库内部统一用**每手名义价**（原始价 × mult）。
	//   所以 tick 读进来必须乘 mult，否则止损价与成交价量纲不一致
	//   （实测 AP 差 10 倍、EB 差 5 倍）。
	mult float64

	// 预取窗口：请求第 D 天时，后台并发加载 D+1..D+(prefetchDays)。
	// 引擎按天顺序推进，所以串行调用也能吃满并发——外面看到的语义仍是
	// 「按需返回某一天的 tick」，没有把并发暴露给引擎。
	// 之前是单天缓存（cDay/cTs），950 天的查询完全串行：
	// 单品种 3.8 年 user 171s，24 核只用到 1 核。
	//
	// 组合回测里每个品种各有一份 TDFeed，窗口内存按品种数放大；
	// 用 SetCacheWindow 给组合回测调小预取/保留天数。
	wmu          sync.Mutex
	win          map[dayKey]*dayLoad
	prefetchDays int64
	keepDays     int64
}

// dayKey 日缓存键：按合约隔离，否则换月后同一天新旧合约会互相覆盖。
type dayKey struct {
	contract string
	day      int64
}

// 预取并发天数。8 天在途、每天约 4MB 解析后内存，约 35MB 峰值；
// TDengine taosWS 单天查询很快，8 并发不会打满。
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

// tdWSDSN 把 baseURL/user/pass 拼成 taosWS 的 DSN：
// user:pass@ws(host:port)/。
// baseURL 可写 ws://host:port、wss://host:port 或 host:port，端口默认 6041。
func tdWSDSN(baseURL, user, pass string) string {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = "127.0.0.1:6041"
	}
	netType, addr := "ws", baseURL
	if strings.Contains(baseURL, "://") {
		if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
			addr = u.Host
			switch strings.ToLower(u.Scheme) {
			case "wss", "https":
				netType = "wss"
			}
		}
	} else if i := strings.IndexByte(addr, '/'); i >= 0 {
		addr = addr[:i]
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		if host := strings.Trim(addr, "[]"); host != "" {
			addr = net.JoinHostPort(host, "6041")
		}
	}
	return fmt.Sprintf("%s:%s@%s(%s)/",
		url.QueryEscape(user), url.QueryEscape(pass), netType, addr)
}

// NewTDFeed 构造一个 TDengine tick 源。symbol 为小写品种码（如 "ap"）。
// NewTDFeed 通过 taosWS 连上 TDengine 并解析品种对应的主连子表。
//
// 本函数不做任何数据清洗：读到的 tick 什么样就什么样。
// 数据质量（缺口、补数、异常快照）属于采集入库侧的职责，
// 框架在这里再做一遍过滤只会把数据问题藏进回测逻辑里。
func NewTDFeed(baseURL, user, pass, symbol string, mult float64) (*TDFeed, error) {
	return newTDFeed(baseURL, user, pass, symbol, mult, nil, nil)
}

// NewTDFeedWithRoll 构造带换月表的 tick 源：按 schedule 在合约段内读取对应
// 真实合约子表（如 AP2701），给每笔 Tick.Contract 打标，并按 multFor(contract)
// 把原始报价换算成每手名义价（nil 时沿用 mult）。合约子表首次用到时才解析。
func NewTDFeedWithRoll(baseURL, user, pass, symbol string, mult float64,
	schedule *RollSchedule, multFor func(contract string) float64) (*TDFeed, error) {
	if schedule == nil {
		return nil, fmt.Errorf("moon: NewTDFeedWithRoll 需要换月表")
	}
	if err := schedule.Validate(); err != nil {
		return nil, err
	}
	symbol = strings.ToLower(strings.TrimSpace(symbol))
	if !strings.EqualFold(schedule.Symbol, symbol) {
		return nil, fmt.Errorf("moon: 换月表品种 %q 与 symbol %q 不一致", schedule.Symbol, symbol)
	}
	return newTDFeed(baseURL, user, pass, symbol, mult, schedule, multFor)
}

func newTDFeed(baseURL, user, pass, symbol string, mult float64,
	schedule *RollSchedule, multFor func(contract string) float64) (*TDFeed, error) {
	if user == "" {
		user = "root"
	}
	if pass == "" {
		pass = "taosdata"
	}
	if mult <= 0 {
		mult = 1
	}
	db, err := sql.Open("taosWS", tdWSDSN(baseURL, user, pass))
	if err != nil {
		return nil, err
	}
	// 批量共享回测时多个策略会同时拉不同交易日；限制连接数，避免把
	// taosadapter 的连接/查询并发打满后收到 connection reset。
	db.SetMaxOpenConns(32)
	f := &TDFeed{
		db:           db,
		symbol:       strings.ToLower(strings.TrimSpace(symbol)),
		mult:         mult,
		multFor:      multFor,
		schedule:     schedule,
		tables:       map[string]string{},
		win:          map[dayKey]*dayLoad{},
		prefetchDays: tdPrefetchDays,
		keepDays:     tdKeepDays,
	}
	if schedule == nil {
		tbl, err := f.resolve(strings.ToLower(symbol))
		if err != nil {
			db.Close()
			return nil, err
		}
		f.table = tbl
	}
	return f, nil
}

// Close 关闭底层 taosWS 连接池。
func (f *TDFeed) Close() error {
	if f == nil || f.db == nil {
		return nil
	}
	return f.db.Close()
}

// Table 返回解析到的主连子表名（便于核对）；换月模式下主连表未解析时为空。
func (f *TDFeed) Table() string { return f.table }

// RollScheduleID 返回当前换月表的 16 位哈希；未启用换月时为空。
func (f *TDFeed) RollScheduleID() string {
	if f.schedule == nil {
		return ""
	}
	return f.schedule.ID()
}

// multOf 返回某合约的乘数；未配置 resolver 时统一用基础乘数。
func (f *TDFeed) multOf(contract string) float64 {
	if f.multFor != nil && contract != "" {
		if m := f.multFor(contract); m > 0 {
			return m
		}
	}
	return f.mult
}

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
	f.win = map[dayKey]*dayLoad{}
	f.wmu.Unlock()
}

// matchContractTable 从 ins_tables 的表名里匹配某真实合约的子表。
// 与 ctpmonitor tableName 规则一致：t_<sanitized contract>_<16位hex>；
// 大小写不敏感，兼容历史上旧表名。
func matchContractTable(contract string, names []string) (string, bool) {
	contract = strings.TrimSpace(contract)
	if contract == "" {
		return "", false
	}
	sanitize := regexp.MustCompile(`[^0-9A-Za-z_]`).ReplaceAllString(contract, "_")
	re := regexp.MustCompile(`(?i)^t_` + regexp.QuoteMeta(sanitize) + `_[0-9a-f]{16}$`)
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	for _, n := range sorted {
		if re.MatchString(n) {
			return n, true
		}
	}
	return "", false
}

// resolveContract 在 information_schema 里找真实合约子表（带缓存）。
func (f *TDFeed) resolveContract(contract string) (string, error) {
	f.tablesMu.Lock()
	if tbl, ok := f.tables[contract]; ok {
		f.tablesMu.Unlock()
		return tbl, nil
	}
	f.tablesMu.Unlock()

	rows, err := f.db.Query("select table_name from information_schema.ins_tables where db_name='ctp'")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	tbl, ok := matchContractTable(contract, names)
	if !ok {
		return "", fmt.Errorf("TDengine 里找不到合约 %s 的 tick 表（t_%s_<16hex>）", contract, contract)
	}
	f.tablesMu.Lock()
	f.tables[contract] = tbl
	f.tablesMu.Unlock()
	return tbl, nil
}

// resolve 在 information_schema 里找出该品种的主连子表。
func (f *TDFeed) resolve(symbol string) (string, error) {
	rows, err := f.db.Query("select table_name from information_schema.ins_tables where db_name='ctp'")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	re := regexp.MustCompile(`^t_` + regexp.QuoteMeta(symbol) + `_+[0-9a-f]{16}$`)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		if re.MatchString(name) {
			return name, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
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
	if f.schedule == nil {
		var out []Tick
		for day := from - from%86400; day < to; day += 86400 {
			ts, err := f.loadDay("", day)
			if err != nil {
				return nil, err
			}
			out = append(out, tickRange(ts, from, to)...)
		}
		return out, nil
	}
	segs, err := f.schedule.Segments(from, to)
	if err != nil {
		return nil, err
	}
	var out []Tick
	for _, seg := range segs {
		if seg.To <= seg.From {
			continue
		}
		for day := seg.From - seg.From%86400; day < seg.To; day += 86400 {
			ts, err := f.loadDay(seg.Contract, day)
			if err != nil {
				return nil, err
			}
			a, b := seg.From, seg.To
			if day > a {
				a = day
			}
			if day+86400 < b {
				b = day + 86400
			}
			out = append(out, tickRange(ts, a, b)...)
		}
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
func (f *TDFeed) loadDay(contract string, day int64) ([]Tick, error) {
	k := dayKey{contract: contract, day: day}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		f.wmu.Lock()
		e := f.ensureLocked(contract, day)
		f.prefetchLocked(contract, day)
		f.evictLocked(day)
		f.wmu.Unlock()
		<-e.done
		if e.err == nil {
			return e.ts, nil
		}
		lastErr = e.err
		// 清掉失败的缓存项，避免后续策略一直命中同一个错误。
		f.wmu.Lock()
		if cur, ok := f.win[k]; ok && cur == e {
			delete(f.win, k)
		}
		f.wmu.Unlock()
		time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
	}
	return nil, lastErr
}

// ensureLocked 取或建某合约某天的加载任务（调用方必须持有 wmu）。
func (f *TDFeed) ensureLocked(contract string, day int64) *dayLoad {
	k := dayKey{contract: contract, day: day}
	if e, ok := f.win[k]; ok {
		return e
	}
	e := &dayLoad{done: make(chan struct{})}
	f.win[k] = e
	go func() {
		e.ts, e.err = f.loadDayDirect(contract, day)
		close(e.done)
	}()
	return e
}

// prefetchLocked 并发预取同合约 day 之后的若干天（调用方必须持有 wmu）。
// 换月点之后的新合约会在首次用到时按需加载；这里只预取当前合约，
// 不影响正确性，只影响跨换月当天首次查询的延迟。
func (f *TDFeed) prefetchLocked(contract string, day int64) {
	for i := int64(1); i <= f.prefetchDays; i++ {
		f.ensureLocked(contract, day+i*86400)
	}
}

// evictLocked 丢弃 day 之前 keepDays 天以外、且已加载完成的任务（调用方必须持有 wmu）。
// 仍在加载的不删：删了会让已经拿到 *dayLoad 的调用方等不到 done。
func (f *TDFeed) evictLocked(day int64) {
	cut := day - f.keepDays*86400
	for k, e := range f.win {
		if k.day >= cut {
			continue
		}
		select {
		case <-e.done:
			delete(f.win, k)
		default:
		}
	}
}

// loadDayDirect 直接向 TDengine 拉一天（不碰窗口，可被多个 goroutine 并发调用）。
func (f *TDFeed) loadDayDirect(contract string, day int64) ([]Tick, error) {
	table := f.table
	if f.schedule != nil && contract != "" {
		tbl, err := f.resolveContract(contract)
		if err != nil {
			return nil, err
		}
		table = tbl
	}
	mult := f.multOf(contract)
	// 取 5 档价 + 量：成交必须按对手方挂单量逐档吃，只取一档价会低估成本
	// （实测 AP 一档量中位仅 11 手、p10 仅 2 手，而手数可达 10 手）。
	sqlText := fmt.Sprintf(
		"select to_unixtimestamp(ts),last_price,volume,trading_day,"+
			"bid_price1,bid_volume1,bid_price2,bid_volume2,bid_price3,bid_volume3,bid_price4,bid_volume4,bid_price5,bid_volume5,"+
			"ask_price1,ask_volume1,ask_price2,ask_volume2,ask_price3,ask_volume3,ask_price4,ask_volume4,ask_price5,ask_volume5 "+
			"from ctp.%s where ts >= '%s' and ts < '%s' order by ts",
		table, utcISO(day), utcISO(day+86400))
	rows, err := f.db.Query(sqlText)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		tsMs          int64
		lastPrice     float64
		volume        int64
		tradingDay    string
		bidPx, bidVol [5]float64
		askPx, askVol [5]float64
	)
	dest := make([]any, 0, 24)
	dest = append(dest, &tsMs, &lastPrice, &volume, &tradingDay)
	for i := 0; i < 5; i++ {
		dest = append(dest, &bidPx[i], &bidVol[i])
	}
	for i := 0; i < 5; i++ {
		dest = append(dest, &askPx[i], &askVol[i])
	}
	out := make([]Tick, 0)
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		// ★ to_unixtimestamp 在 TDengine 里返回的是**毫秒**（实测 1795053480000），
		// 除以 1000 得秒；保留小数以区分同秒两笔快照。
		t := Tick{
			Ts:         float64(tsMs) / 1000.0,
			Contract:   contract,
			Last:       lastPrice * mult,
			Volume:     float64(volume),
			TradingDay: tradingDay,
		}
		for i := 0; i < 5; i++ {
			t.Bids[i] = Level{Px: bidPx[i] * mult, Vol: bidVol[i]}
			t.Asks[i] = Level{Px: askPx[i] * mult, Vol: askVol[i]}
		}
		if t.Last <= 0 {
			continue
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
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
	bars := a.Result()
	if f.schedule != nil {
		// 换月点若落在某根 bar 的桶中间，TickAgg 会按合约拆出两根同 Start 的
		// bar：旧合约的部分 bar 与（若有成交的）新合约 bar。同一时间窗口不能有
		// 两根 bar（否则引擎会重复拉取该窗口的 tick），保留新合约那根。
		out := make([]Bar, 0, len(bars))
		for _, b := range bars {
			if n := len(out); n > 0 && b.Start == out[n-1].Start {
				out[n-1] = b
				continue
			}
			out = append(out, b)
		}
		bars = out
	}
	return bars, nil
}

// forEachDay 逐天拉取 tick 并立即回调，不让所有天的数据同时驻留内存。
//
// 关键点：TDengine 查询本来就是逐天发的（loadDay），之前只是把每天的结果
// 拼成了一个大切片再返回。改成回调后查询次数不变、性能不变，
// 而内存峰值从「30 天合计」降到「单天」。
func (f *TDFeed) forEachDay(from, to int64, fn func(day int64, ts []Tick) error) error {
	for day := from - from%86400; day < to; day += 86400 {
		if f.schedule == nil {
			ts, err := f.loadDay("", day)
			if err != nil {
				return err
			}
			if err := fn(day, ts); err != nil {
				return err
			}
			continue
		}
		a, b := from, to
		if day > a {
			a = day
		}
		if day+86400 < b {
			b = day + 86400
		}
		if b <= a {
			continue
		}
		ts, err := f.Ticks(a, b)
		if err != nil {
			return err
		}
		if err := fn(day, ts); err != nil {
			return err
		}
	}
	return nil
}
