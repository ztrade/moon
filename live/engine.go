package live

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxLiveLogs     = 300
	maxLiveOrders   = 5000
	maxLiveFills    = 5000
	maxLiveTrades   = 5000
	maxLiveBars     = 20000
	maxLiveSignals  = 500
	liveEventBuffer = 4096
)

type liveLevels struct {
	Stop float64 `json:"stop,omitempty"`
	Take float64 `json:"take,omitempty"`
}

type livePositionSnapshot struct {
	positions           []BrokerPosition
	queryAt, responseAt time.Time
	responseAtExplicit  bool
	asOf                time.Time
}

type liveSnapshotAddition struct {
	Closed             map[int64]float64
	AsOf               time.Time
	Lots               []lot
	Orders             map[string]bool
	Seq                uint64
	After              time.Time
	QueryAt            time.Time
	ReceivedAt         time.Time
	ResponseAtExplicit bool
}

type snapshotClose struct {
	after, through time.Time
	dir, day       int
	lots           []lot
}

type liveSymbol struct {
	cfg                        LiveSymbol
	key                        string
	contract                   string
	exchange                   string
	spec                       Spec
	tickSize                   float64
	agg                        *liveBarAgg
	bars                       []Bar
	latest                     Tick
	hasTick                    bool
	lastTickAt                 time.Time
	addedAt                    time.Time
	tickSeq                    int64
	lastFillAppliedAt          time.Time
	positionFills              []livePositionFill
	positionFillsOverflow      bool
	overflowOpenLong           int
	overflowOpenShort          int
	book                       book
	pos                        BrokerPosition
	hasPos                     bool
	levels                     liveLevels
	tagLevels                  map[string]liveLevels
	lastDay                    int
	stateRestored              bool
	lastPositionAt             time.Time
	freezeAsOf                 time.Time
	snapshotRemoved            []snapshotClose
	snapshotAdded              map[int][]*liveSnapshotAddition
	snapshotClosePool          map[int]int
	snapshotCloseToday         map[int]int
	snapshotCloseYd            map[int]int
	snapshotCloseReserveCredit map[int]int
	snapshotCloseFrozen        [Sell + 1]map[string]int
	// Lower bound on the freeze to retain when a local order terminates.
	// A decrease in the aggregate freeze alone cannot identify the canceled order.
	snapshotExternalFrozen [Sell + 1]int
}

const tagAll = "\x00all"

type livePositionFill struct {
	at     time.Time
	side   Side
	offset Offset
	price  float64
	qty    int
}

type liveOrderMeta struct {
	strategyOrder bool
	key           string
	open          bool
	dir           int
	stop          float64
	target        float64
	intentID      int64
	orderRef      string
	tag           string
	fallbackClose bool // manual/external close may consume other tags
	snapshotSeq   uint64
	submittedAt   time.Time
	cancelPending bool
}

func (m *liveOrderMeta) submittedBy(at time.Time) bool {
	return m != nil && (at.IsZero() || !m.submittedAt.After(at))
}

type liveOrderWorking struct {
	snapshotSeq uint64
	at          time.Time
}

type livePendingExit struct {
	Key             string
	Symbol          string
	Side            Side
	Reason          string
	Tag             string
	StopPrice       float64
	TriggeredAt     time.Time
	Qty             int
	Initial         int
	Remaining       int
	WaitForCloseQty bool // retry the unsubmitted quantity as lots become available
	OrderIDs        []string
	Attempts        int
	FirstPrice      float64
	LastPrice       float64
	NextChaseAt     time.Time
	CancelSent      bool
	CancelAt        time.Time
	CancelTries     int
	Failed          bool
	ForceChase      bool
	FlatSince       time.Time
}

type liveStopRisk struct {
	day              int
	manualCooldown   map[string]time.Time
	strategyCooldown map[string]time.Time
	strategyStops    map[string]int
	halted           map[string]bool
	seenFills        map[string]bool
	lastEvent        map[string]time.Time
}

func newLiveStopRisk(day int) *liveStopRisk {
	return &liveStopRisk{
		day:              day,
		manualCooldown:   make(map[string]time.Time),
		strategyCooldown: make(map[string]time.Time),
		strategyStops:    make(map[string]int),
		halted:           make(map[string]bool),
		seenFills:        make(map[string]bool),
		lastEvent:        make(map[string]time.Time),
	}
}

type liveStartup struct {
	done chan struct{}
	err  error
}

// LiveEngine 实盘引擎：接收实时行情合成 bar、驱动同一个 Strategy、把
// Context 的委托意向发往 Broker，并以柜台回报对账持仓/资金；同时本地
// 盯盘止损止盈、平今拆单、风控与追价。
//
// 交易状态与界面完全分离：盯盘程序/告警只读 Events()/Snapshot()，并可通过
// 导出的手动方法干预；无界面时也可以单独运行。
type LiveEngine struct {
	mu sync.Mutex

	str Strategy
	cfg LiveConfig

	symbols    map[string]*liveSymbol
	codes      []string
	byContract map[string]*liveSymbol

	span       int64
	strategyID string

	cash          float64
	nextIntent    int64
	nextOrder     int
	nextLot       int64
	tradingDayNum int

	orders        []Order
	fills         []Fill
	trades        []Trade
	tradeSeq      int
	orderMeta     map[string]*liveOrderMeta
	intentClients map[int64][]string
	pendingExits  map[string]*livePendingExit
	orderMisses   map[string]int
	riskExitAt    map[string]time.Time

	account    Account
	hasAccount bool
	hasStatus  bool
	connected  bool
	tickCount  int

	strategyEnabled bool
	riskTriggered   bool
	riskTriggerTime time.Time
	riskReason      string
	reduceOnly      bool
	stopRisk        *liveStopRisk

	logs                 []LogEntry
	signals              []LiveSignal
	lastSignal           map[string]string
	restored             map[string]livePersistedSymbol
	awaitRestoreBaseline bool
	lastState            []byte
	stateDirty           bool
	feedIssues           map[string]*FeedIssue
	feedOutage           *FeedIssue

	appliedFills         map[string]bool
	previousFills        map[string]bool
	previousFillDay      int
	orderFillQty         map[string]int
	orderBookApplied     map[string]int
	orderPosApplied      map[string]int
	orderWorking         map[string]liveOrderWorking
	snapshotSeq          uint64
	lastPositionQueryAt  time.Time
	lastPositionSnapshot livePositionSnapshot
	seenPositions        bool
	seenAccount          bool
	ready                bool
	readyAt              time.Time
	feedHealthySince     time.Time

	events chan LiveEvent

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	started   bool
	starting  *liveStartup
	closeOnce sync.Once
}

// NewLive 创建实盘引擎。策略需由调用方完成参数补齐与 Init（与 moon.Run 一致）。
// 若配置了 StatePath 且状态文件存在，会在返回前通过 StatefulStrategy.LoadState
// 恢复策略内部状态（恢复失败返回错误）。
func NewLive(s Strategy, cfg LiveConfig) (*LiveEngine, error) {
	if s == nil {
		return nil, fmt.Errorf("moon: nil strategy")
	}
	if cfg.Feed == nil {
		return nil, fmt.Errorf("moon: live feed required")
	}
	if len(cfg.Symbols) == 0 {
		return nil, fmt.Errorf("moon: live symbols required")
	}
	if cfg.InitEquity <= 0 {
		return nil, fmt.Errorf("moon: InitEquity must be > 0")
	}
	if cfg.RiskMoney <= 0 && cfg.MaxLots <= 0 {
		return nil, fmt.Errorf("moon: need RiskMoney or MaxLots")
	}
	if cfg.BarSeconds <= 0 {
		cfg.BarSeconds = 60
	}
	if cfg.HistoryLimit <= 0 {
		cfg.HistoryLimit = 5000
	}
	if cfg.MarginCapPct <= 0 {
		cfg.MarginCapPct = 40
	}
	if cfg.FeeMult <= 0 {
		cfg.FeeMult = 1
	}
	if cfg.TargetFrac <= 0 {
		cfg.TargetFrac = 1
	}
	if cfg.SyncTimeout <= 0 {
		cfg.SyncTimeout = 30 * time.Second
	}
	if cfg.FeedRetryDelay <= 0 {
		cfg.FeedRetryDelay = time.Second
	}
	if cfg.FeedFailureTimeout <= 0 {
		cfg.FeedFailureTimeout = 5 * time.Second
	}
	if cfg.MaxTickAge <= 0 {
		cfg.MaxTickAge = 5 * time.Second
	}

	e := &LiveEngine{
		str:              s,
		cfg:              cfg,
		symbols:          make(map[string]*liveSymbol, len(cfg.Symbols)),
		byContract:       make(map[string]*liveSymbol, len(cfg.Symbols)),
		span:             cfg.BarSeconds,
		strategyID:       s.Name(),
		cash:             cfg.InitEquity,
		orderMeta:        make(map[string]*liveOrderMeta),
		intentClients:    make(map[int64][]string),
		pendingExits:     make(map[string]*livePendingExit),
		orderMisses:      make(map[string]int),
		riskExitAt:       make(map[string]time.Time),
		appliedFills:     make(map[string]bool),
		orderFillQty:     make(map[string]int),
		orderBookApplied: make(map[string]int),
		orderPosApplied:  make(map[string]int),
		orderWorking:     make(map[string]liveOrderWorking),
		feedIssues:       make(map[string]*FeedIssue),
		strategyEnabled:  true,
		reduceOnly:       cfg.Risk.ReduceOnly,
		stopRisk:         newLiveStopRisk(0),
		lastSignal:       make(map[string]string),
		events:           make(chan LiveEvent, liveEventBuffer),
	}
	e.account = Account{
		InitialBalance: cfg.InitEquity,
		Balance:        cfg.InitEquity,
		Equity:         cfg.InitEquity,
		Available:      cfg.InitEquity,
		DayStartEquity: cfg.InitEquity,
	}
	if cfg.Tag == "" {
		e.cfg.Tag = s.Name()
	}

	for i, ls := range cfg.Symbols {
		sym, err := e.buildLiveSymbol(ls, fmt.Sprintf("live symbol %d", i))
		if err != nil {
			return nil, err
		}
		key := sym.key
		if _, dup := e.symbols[key]; dup {
			return nil, fmt.Errorf("moon: live symbol key %q duplicated", key)
		}
		up := strings.ToUpper(ls.Symbol)
		if prev := e.byContract[up]; prev != nil {
			return nil, fmt.Errorf("moon: live contract %q used by both %q and %q", ls.Symbol, prev.key, key)
		}
		e.symbols[key] = sym
		e.byContract[up] = sym
		e.codes = append(e.codes, key)
	}
	sort.Strings(e.codes)
	e.logLocked("info", "实盘引擎初始化：%d 个合约，策略 %s，周期 %ds", len(e.codes), s.Name(), cfg.BarSeconds)
	if err := e.loadStateLocked(); err != nil {
		return nil, err
	}
	if e.cfg.StatePath == "" {
		e.logLocked("warn", "未配置 StatePath：重启后无法恢复已有持仓的本地止损/止盈与策略状态")
	}
	return e, nil
}

func (e *LiveEngine) buildLiveSymbol(ls LiveSymbol, label string) (*liveSymbol, error) {
	ls.Key = strings.TrimSpace(ls.Key)
	ls.Symbol = strings.TrimSpace(ls.Symbol)
	if ls.Symbol == "" {
		return nil, fmt.Errorf("moon: %s: Symbol required", label)
	}
	if ls.Spec.Code == "" {
		if sp, ok := LookupSpec(productCode(ls.Symbol)); ok {
			ls.Spec = sp
		}
	}
	ls.Spec.Code = strings.ToLower(strings.TrimSpace(ls.Spec.Code))
	if ls.Spec.Code == "" {
		return nil, fmt.Errorf("moon: live symbol %s: Spec.Code required", ls.Symbol)
	}
	if err := ls.Spec.Validate(); err != nil {
		return nil, fmt.Errorf("moon: %s: %w", ls.Symbol, err)
	}
	if ls.Key == "" {
		ls.Key = ls.Spec.Code
	}
	key := strings.ToLower(strings.TrimSpace(ls.Key))
	if key == "" {
		return nil, fmt.Errorf("moon: live symbol %s: Key required", ls.Symbol)
	}
	contract := strings.TrimSpace(ls.Contract)
	if contract == "" {
		contract = ls.Symbol
	}
	if ls.Exchange == "" {
		ls.Exchange = ls.Spec.Exchange
	}
	eff := ls.Spec.Effective(contract)
	if err := eff.Validate(); err != nil {
		return nil, fmt.Errorf("moon: %s: %w", ls.Symbol, err)
	}
	ls.Key = key
	ls.Contract = contract
	tickSize := ls.TickSize
	if tickSize < 0 {
		tickSize = 0
	}
	sym := &liveSymbol{
		cfg:      ls,
		key:      key,
		contract: ls.Symbol,
		exchange: ls.Exchange,
		spec:     eff,
		tickSize: tickSize,
		agg:      newLiveBarAgg(e.cfg.BarSeconds),
	}
	if len(ls.InitialBars) > 0 {
		sym.bars = normalizeLiveBars(ls.InitialBars, e.cfg.HistoryLimit)
	}
	return sym, nil
}

// AddSymbols 动态注册运行期新增的合约（例如 CTP 目录晚到的合约）。
// 可重复调用；已存在的同一合约会幂等跳过，整批校验失败不会修改引擎状态。
func (e *LiveEngine) AddSymbols(symbols []LiveSymbol) error {
	if len(symbols) == 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	pending := make([]*liveSymbol, 0, len(symbols))
	batchKeys := make(map[string]string, len(symbols))
	batchContracts := make(map[string]bool, len(symbols))
	for _, ls := range symbols {
		sym, err := e.buildLiveSymbol(ls, fmt.Sprintf("live symbol %s", strings.TrimSpace(ls.Symbol)))
		if err != nil {
			return err
		}
		up := strings.ToUpper(sym.contract)
		if prev := e.byContract[up]; prev != nil {
			continue
		}
		if batchContracts[up] {
			continue
		}
		if prev := e.symbols[sym.key]; prev != nil {
			return fmt.Errorf("moon: live symbol key %q duplicated", sym.key)
		}
		if _, dup := batchKeys[sym.key]; dup {
			return fmt.Errorf("moon: live symbol key %q duplicated", sym.key)
		}
		batchKeys[sym.key] = up
		batchContracts[up] = true
		pending = append(pending, sym)
	}
	if len(pending) == 0 {
		return nil
	}
	now := time.Now()
	contracts := make([]string, 0, len(pending))
	for _, sym := range pending {
		up := strings.ToUpper(sym.contract)
		if feed, ok := e.cfg.Feed.(interface{ RegisterLiveSymbol(LiveSymbol) }); ok {
			feed.RegisterLiveSymbol(sym.cfg)
		}
		e.symbols[sym.key] = sym
		e.byContract[up] = sym
		e.codes = append(e.codes, sym.key)
		if e.ready {
			sym.addedAt = now
		}
		contracts = append(contracts, sym.contract)
	}
	sort.Strings(e.codes)
	for _, sym := range pending {
		e.logLocked("info", "新增合约：%s (%s)", sym.key, sym.contract)
	}
	if e.seenPositions && len(e.lastPositionSnapshot.positions) > 0 {
		e.syncPositionsLocked(e.lastPositionSnapshot, true)
	}
	if e.ready {
		if sub, ok := e.cfg.Feed.(FeedSubscriber); ok {
			if err := sub.Subscribe(contracts); err != nil {
				e.logLocked("warn", "订阅新增合约行情失败：%v", err)
				if _, hasEvents := e.cfg.Feed.(FeedEventSource); !hasEvents {
					for _, sym := range pending {
						e.recordFeedFailureLocked(sym, err.Error(), now)
					}
				}
			}
		}
	}
	return nil
}

func productCode(symbol string) string {
	s := strings.TrimSpace(symbol)
	end := len(s)
	for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' {
		end--
	}
	return strings.ToLower(s[:end])
}

func normalizeLiveBars(in []Bar, limit int) []Bar {
	out := make([]Bar, 0, len(in))
	for _, b := range in {
		if !validOHLC(b) {
			continue
		}
		if b.TradingDay == 0 {
			b.TradingDay = TradingDay(b.Start)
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
	if limit > 0 && len(dedup) > limit {
		dedup = dedup[len(dedup)-limit:]
	}
	return dedup
}

// Events 返回事件通道。通道有界且不阻塞交易循环；消费方应持续读取或轮询
// Snapshot，避免把通道塞满丢事件。
func (e *LiveEngine) Events() <-chan LiveEvent { return e.events }

// StrategyEnabled 返回策略当前是否允许开仓。
func (e *LiveEngine) StrategyEnabled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.strategyEnabled
}

// SetStrategyEnabled 暂停/恢复策略回调与开仓。风控触发或单日止损停跑后
// 需先 ResetRisk 或等下一交易日。
func (e *LiveEngine) SetStrategyEnabled(on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if on && e.riskTriggered {
		e.logLocked("warn", "风控已触发，不能直接恢复策略；请先 ResetRisk")
		return
	}
	if e.strategyEnabled == on {
		return
	}
	e.strategyEnabled = on
	if on {
		e.logLocked("info", "策略已恢复")
	} else {
		e.logLocked("warn", "策略已暂停")
	}
}

// Start 连接交易通道与行情源并启动事件循环。若 Broker 实现 SyncBroker，
// 会先等初始持仓/资金快照全部到达并应用到引擎后才启动行情与策略，
// 避免对账完成前按空持仓/初始权益计算手数和风控；未实现 SyncBroker 的
// 柜台也必须先推送首次 EventPositions 与 EventAccount。启动失败会复位
// started 状态，允许使用同一引擎重试。
func (e *LiveEngine) Start(ctx context.Context) (err error) {
	e.mu.Lock()
	if attempt := e.starting; attempt != nil {
		e.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-attempt.done:
			return attempt.err
		}
	}
	if e.started {
		e.mu.Unlock()
		return nil
	}
	// 成功运行后重启不受支持；失败重试时复用仍然存活的上下文，
	// 避免把已连接柜台的查询协程一并取消。
	if e.ctx == nil || e.ctx.Err() != nil {
		e.ctx, e.cancel = context.WithCancel(ctx)
	}
	engCtx := e.ctx
	attempt := &liveStartup{done: make(chan struct{})}
	e.starting = attempt
	defer func() {
		e.mu.Lock()
		attempt.err = err
		e.starting = nil
		close(attempt.done)
		e.mu.Unlock()
	}()
	e.started = true
	e.ready = false
	e.mu.Unlock()

	fail := func() {
		e.mu.Lock()
		e.started = false
		e.ready = false
		e.mu.Unlock()
	}

	e.loadHistory(engCtx)

	var brokerCh <-chan BrokerEvent
	if e.cfg.Broker != nil {
		if err := e.cfg.Broker.Start(engCtx); err != nil {
			fail()
			return err
		}
		brokerCh = e.cfg.Broker.Events()
		if err := e.waitBrokerSync(engCtx, brokerCh); err != nil {
			// 对账超时不关闭柜台连接：查询协程继续运行，重试 Start 可以
			// 继续等待/消费随后到达的初始快照。
			fail()
			return err
		}
	}

	tickCh := make(chan Tick, 4096)
	if err := e.cfg.Feed.Start(engCtx, tickCh); err != nil {
		fail()
		return err
	}
	e.mu.Lock()
	if sub, ok := e.cfg.Feed.(FeedSubscriber); ok {
		subscribed := make(map[string]bool)
		for {
			var contracts []string
			for _, code := range e.codes {
				if !subscribed[code] {
					subscribed[code] = true
					contracts = append(contracts, e.symbols[code].contract)
				}
			}
			if len(contracts) == 0 {
				break
			}
			e.mu.Unlock()
			if err := sub.Subscribe(contracts); err != nil {
				e.mu.Lock()
				e.logLocked("warn", "订阅行情失败：%v", err)
				if _, hasEvents := e.cfg.Feed.(FeedEventSource); !hasEvents {
					for _, contract := range contracts {
						e.recordFeedFailureLocked(e.byContract[strings.ToUpper(contract)], err.Error(), time.Now())
					}
				}
				e.mu.Unlock()
			}
			e.mu.Lock()
		}
	}
	now := time.Now()
	e.ready = true
	e.readyAt = now
	e.feedHealthySince = now
	e.hasStatus = false
	e.connected = true
	if sf, ok := e.cfg.Feed.(StatusFeed); ok {
		e.hasStatus = true
		okConn, detail := sf.Status()
		e.setFeedConnectionLocked(okConn, detail, time.Now())
	}
	e.logLocked("info", "实盘启动：行情=%s 交易=%s 只读=%v", e.cfg.Feed.Name(), e.brokerNameLocked(), e.cfg.ReadOnly)
	e.mu.Unlock()

	var feedEvCh <-chan FeedEvent
	if fes, ok := e.cfg.Feed.(FeedEventSource); ok {
		feedEvCh = fes.FeedEvents()
	}
	e.wg.Add(2)
	go e.loop(tickCh, brokerCh, feedEvCh)
	go e.housekeeping()
	return nil
}

func (e *LiveEngine) bootstrapReady() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.seenPositions && e.seenAccount
}

// waitBrokerSync 消费柜台初始回报，直到首次持仓与资金快照都已应用，
// 且（若 Broker 实现 SyncBroker）同步信号已关闭。期间到达的成交/委托/
// 合约事件按正常路径处理。超时或通道提前关闭则拒绝本次启动（可重试）。
func (e *LiveEngine) waitBrokerSync(ctx context.Context, brokerCh <-chan BrokerEvent) error {
	sb, hasSync := e.cfg.Broker.(SyncBroker)
	var synced <-chan struct{}
	syncDone := true
	if hasSync {
		synced = sb.Synced()
		syncDone = false
	}
	timer := time.NewTimer(e.cfg.SyncTimeout)
	defer timer.Stop()
	for {
		if syncDone && e.bootstrapReady() {
			for {
				select {
				case ev, ok := <-brokerCh:
					if !ok {
						return fmt.Errorf("交易事件通道已关闭")
					}
					e.handleBrokerEvent(ev)
				default:
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("moon: 等待初始持仓/资金对账超时（%s）", e.cfg.SyncTimeout)
		case <-synced:
			synced = nil
			syncDone = true
		case ev, ok := <-brokerCh:
			if !ok {
				return fmt.Errorf("moon: 交易通道在初始持仓/资金对账完成前关闭")
			}
			e.handleBrokerEvent(ev)
		}
	}
}

func (e *LiveEngine) brokerNameLocked() string {
	if e.cfg.Broker == nil {
		return "无"
	}
	return e.cfg.Broker.Name()
}

func (e *LiveEngine) loadHistory(ctx context.Context) {
	if e.cfg.History == nil {
		return
	}
	e.mu.Lock()
	codes := slices.Clone(e.codes)
	e.mu.Unlock()
	for _, code := range codes {
		e.mu.Lock()
		sym := e.symbols[code]
		has := len(sym.bars) > 0
		e.mu.Unlock()
		if has {
			continue
		}
		bars, err := e.cfg.History.Bars(ctx, sym.cfg, e.span, e.cfg.HistoryLimit)
		e.mu.Lock()
		if err != nil {
			e.logLocked("warn", "%s 历史 K 线加载失败：%v", code, err)
		} else if len(bars) > 0 {
			sym.bars = normalizeLiveBars(bars, e.cfg.HistoryLimit)
			e.logLocked("info", "%s 历史 K 线加载完成：%d 根", code, len(sym.bars))
		}
		e.mu.Unlock()
	}
}

// Stop 停止行情/交易连接并等待后台协程退出。不会自动平仓；需要平仓请在
// Stop 前调用 FlattenAll 并等待成交。
func (e *LiveEngine) Stop() {
	e.mu.Lock()
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.closeIO()
	e.wg.Wait()
	e.mu.Lock()
	e.ready = false
	e.saveStateLocked()
	e.mu.Unlock()
}

// Wait 阻塞到事件循环结束（ctx 取消或 Stop）。
func (e *LiveEngine) Wait() { e.wg.Wait() }

func (e *LiveEngine) closeIO() {
	e.closeOnce.Do(func() {
		if e.cfg.Feed != nil {
			_ = e.cfg.Feed.Close()
		}
		if e.cfg.Broker != nil {
			_ = e.cfg.Broker.Close()
		}
	})
}

func (e *LiveEngine) loop(tickCh <-chan Tick, brokerCh <-chan BrokerEvent, feedEvCh <-chan FeedEvent) {
	defer e.wg.Done()
	defer e.cancel()
	defer e.closeIO()
	for {
		select {
		case <-e.ctx.Done():
			return
		case t, ok := <-tickCh:
			if !ok {
				return
			}
			e.handleTick(t)
		case ev, ok := <-brokerCh:
			if !ok {
				e.mu.Lock()
				e.ready = false
				e.strategyEnabled = false
				e.reduceOnly = true
				e.logLocked("error", "交易事件通道已关闭，停止实盘引擎")
				e.mu.Unlock()
				return
			}
			e.handleBrokerEvent(ev)
		case fe, ok := <-feedEvCh:
			if !ok {
				feedEvCh = nil
				continue
			}
			e.handleFeedEvent(fe)
		}
	}
}

func (e *LiveEngine) housekeeping() {
	defer e.wg.Done()
	chase := time.NewTicker(200 * time.Millisecond)
	defer chase.Stop()
	sec := time.NewTicker(time.Second)
	defer sec.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case now := <-chase.C:
			e.mu.Lock()
			e.retryFeedIssuesLocked(now)
			e.chasePendingExitsLocked(now)
			e.mu.Unlock()
		case now := <-sec.C:
			var connected bool
			var detail string
			var hasStatus bool
			if sf, ok := e.cfg.Feed.(StatusFeed); ok {
				hasStatus = true
				connected, detail = sf.Status()
			}
			e.mu.Lock()
			if hasStatus {
				e.setFeedConnectionLocked(connected, detail, now)
			}
			e.checkStaleSymbolsLocked(now)
			e.retryFeedIssuesLocked(now)
			e.markPositionsLocked()
			e.checkRiskLocked(now)
			e.saveStateLocked()
			e.mu.Unlock()
		}
	}
}

func (e *LiveEngine) symbolForTickLocked(t Tick) *liveSymbol {
	if s := strings.TrimSpace(t.Symbol); s != "" {
		if sym := e.byContract[strings.ToUpper(s)]; sym != nil {
			return sym
		}
		if sym := e.symbols[strings.ToLower(s)]; sym != nil {
			return sym
		}
		return nil
	}
	if len(e.codes) == 1 {
		return e.symbols[e.codes[0]]
	}
	return nil
}

func (e *LiveEngine) lookupSymbolLocked(symbol string) *liveSymbol {
	s := strings.TrimSpace(symbol)
	if s == "" {
		return nil
	}
	if sym := e.symbols[strings.ToLower(s)]; sym != nil {
		return sym
	}
	return e.byContract[strings.ToUpper(s)]
}

func (e *LiveEngine) handleTick(raw Tick) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if raw.Last <= 0 {
		return
	}
	t := raw
	if t.Ts <= 0 {
		t.Ts = float64(time.Now().UnixNano()) / 1e9
	}
	sym := e.symbolForTickLocked(t)
	if sym == nil {
		return
	}
	if sym.hasTick && t.Ts < sym.latest.Ts {
		return
	}
	if t.Symbol == "" || strings.EqualFold(t.Symbol, sym.key) {
		t.Symbol = sym.contract
	}

	// 先让 bar 合成器消费这笔行情：如果它开启了新周期，上一根 bar 在
	// 这笔新 tick 可见之前就已经收盘。先回调 OnBar（此时 sym.latest 仍是
	// 旧 tick，Equity/持仓估值不会泄漏新 tick），再更新当前 tick 状态并
	// 回调 OnTick。
	closed, _ := sym.agg.Push(t)
	if closed != nil {
		if closed.TradingDay == 0 {
			closed.TradingDay = barDay(*closed)
		}
		e.appendBarLocked(sym, *closed)
		barCopy := *closed
		e.emitLocked(LiveEvent{Type: LiveEventBar, Key: sym.key, Symbol: sym.contract, Bar: &barCopy})
		e.runStrategyLocked(sym, nil, true, *closed)
	}

	day := tickDay(t)
	e.rollDayLocked(day)
	sym.lastDay = day
	sym.latest = t
	sym.hasTick = true
	sym.lastTickAt = time.Now()
	e.tickCount++
	sym.tickSeq++
	if issue := e.feedIssues[sym.key]; issue != nil {
		delete(e.feedIssues, sym.key)
		e.logLocked("info", "%s 行情更新恢复", sym.key)
		e.emitLocked(LiveEvent{Type: LiveEventFeedResolved, Key: sym.key, Symbol: sym.contract})
	}
	e.markSymbolLocked(sym)
	e.emitLocked(LiveEvent{Type: LiveEventTick, Key: sym.key, Symbol: sym.contract, Tick: &t})

	e.checkRiskLocked(time.Now())
	e.checkLiveExitsLocked(sym, t)
	e.runStrategyLocked(sym, &t, false, Bar{})
	e.checkPositionRiskLocked(time.Now())
	e.markSymbolLocked(sym)
}

func (e *LiveEngine) appendBarLocked(sym *liveSymbol, b Bar) {
	n := len(sym.bars)
	if n > 0 && sym.bars[n-1].Start == b.Start {
		// Earlier strategy contexts may still read this version of the bar.
		sym.bars = slices.Clone(sym.bars)
		sym.bars[n-1] = b
		return
	}
	sym.bars = append(sym.bars, b)
	if len(sym.bars) > maxLiveBars {
		sym.bars = sym.bars[len(sym.bars)-maxLiveBars:]
	}
}

func (e *LiveEngine) rollDayLocked(day int) {
	if day <= 0 {
		return
	}
	if e.tradingDayNum == 0 {
		e.tradingDayNum = day
		e.stopRisk.day = day
	} else if day > e.tradingDayNum {
		old := e.tradingDayNum
		e.previousFillDay = old
		e.previousFills = e.appliedFills
		e.appliedFills = make(map[string]bool)
		e.tradingDayNum = day
		e.stopRisk = newLiveStopRisk(day)
		e.stateDirty = true
		e.logLocked("info", "新交易日 %d（原 %d）：止损冷却与策略单日止损次数已重置", day, old)
	}
	// Positions seeded from the broker before the first tick have openedDay
	// unknown (0). Bind them to the first known trading day so they naturally
	// age into yesterday on the next trading day instead of staying "today"
	// forever.
	for _, sym := range e.symbols {
		for _, dir := range []int{1, -1} {
			s := sym.book.slice(dir)
			for i := range *s {
				if (*s)[i].lots > 1e-9 && (*s)[i].openedDay == 0 {
					(*s)[i].openedDay = day
					e.stateDirty = true
				}
			}
		}
	}
}

func (e *LiveEngine) markSymbolLocked(sym *liveSymbol) {
	if !sym.hasTick || sym.latest.Last <= 0 {
		return
	}
	last := sym.latest.Last
	sym.pos.Last = last
	if sym.pos.TotalQty() > 0 {
		sym.pos.Unrealized = (last-sym.pos.LongAvg)*float64(sym.pos.LongQty) +
			(sym.pos.ShortAvg-last)*float64(sym.pos.ShortQty)
	} else {
		sym.pos.Unrealized = 0
	}
}

func (e *LiveEngine) markPositionsLocked() {
	for _, sym := range e.symbols {
		e.markSymbolLocked(sym)
	}
}

func (e *LiveEngine) referencePriceLocked(sym *liveSymbol, tick *Tick) float64 {
	if tick != nil && tick.Last > 0 {
		return tick.Last
	}
	if sym.hasTick && sym.latest.Last > 0 {
		return sym.latest.Last
	}
	return 0
}

func (e *LiveEngine) runStrategyLocked(sym *liveSymbol, tick *Tick, isBar bool, closed Bar) {
	if !e.strategyEnabled || e.feedOutage != nil {
		return
	}
	ctx := &liveContext{e: e, sym: sym, bars: sym.bars}
	ctx.histories = make([]liveContextHistory, 0, len(e.codes))
	for _, code := range e.codes {
		s := e.symbols[code]
		ctx.histories = append(ctx.histories, liveContextHistory{key: s.key, contract: s.contract, bars: s.bars, position: s.book.posTag(e.defaultOrderTag())})
	}
	if isBar {
		ctx.now = closed.Start
	} else if tick != nil {
		tickCopy := *tick
		ctx.tick = &tickCopy
		ctx.now = int64(tick.Ts) / e.span * e.span
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				e.strategyEnabled = false
				msg := fmt.Sprintf("策略 %s panic：%v", e.str.Name(), r)
				e.logLocked("error", "%s", msg)
				e.emitLocked(LiveEvent{Type: LiveEventRisk, Key: sym.key, Message: msg, Level: "error"})
			}
		}()
		if isBar {
			e.str.OnBar(ctx)
		} else {
			e.str.OnTick(ctx)
		}
		if _, ok := e.str.(StatefulStrategy); ok {
			e.stateDirty = true
		}
	}()
	e.applyActionsLocked(sym, ctx.acts)
}

func (e *LiveEngine) logLocked(level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	entry := LogEntry{Time: time.Now(), Level: level, Message: msg}
	e.logs = append(e.logs, entry)
	if len(e.logs) > maxLiveLogs {
		e.logs = e.logs[len(e.logs)-maxLiveLogs:]
	}
	if e.cfg.Verbose {
		fmt.Printf("[live %s] %s\n", level, msg)
	}
	e.emitLocked(LiveEvent{Type: LiveEventLog, Level: level, Message: msg})
}

func (e *LiveEngine) signalLocked(key, msg string) {
	sig := LiveSignal{Time: time.Now(), Key: key, Message: msg}
	e.signals = append(e.signals, sig)
	if len(e.signals) > maxLiveSignals {
		e.signals = e.signals[len(e.signals)-maxLiveSignals:]
	}
	e.lastSignal[key] = msg
	e.logLocked("signal", "%s 信号：%s", key, msg)
	e.emitLocked(LiveEvent{Type: LiveEventSignal, Key: key, Message: msg})
}

func (e *LiveEngine) emitLocked(ev LiveEvent) {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	select {
	case e.events <- ev:
	default:
	}
}

func (e *LiveEngine) nextIntentIDLocked() int64 {
	e.nextIntent++
	return e.nextIntent
}

// NextTradingDay 当前运行交易日（YYYYMMDD，取自行情 TradingDay）。
func (e *LiveEngine) TradingDay() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tradingDayNum
}
