package live

import (
	"context"
	"time"
)

// ---- 实盘交易公共类型 ----
//
// moon 根包保持纯 Go（不依赖 CTP 的 cgo 绑定）：实盘引擎只依赖这里的
// QuoteFeed / Broker 接口，CTP 适配器放在 live/ctp，盯盘界面/其它执行端
// 都可以各自实现接口并注入。策略仍然实现同一个 Strategy 接口，回测与
// 实盘共用同一份 OnTick/OnBar 代码。

// Side 买卖方向。
type Side int

const (
	Buy Side = iota + 1
	Sell
)

func (s Side) String() string {
	switch s {
	case Buy:
		return "买"
	case Sell:
		return "卖"
	default:
		return "-"
	}
}

// Offset 开平标志。上期所/能源中心平仓需要区分平今/平昨；其它交易所
// 通常接受通用平仓。
type Offset int

const (
	OffsetOpen Offset = iota + 1
	OffsetClose
	OffsetCloseToday
	OffsetCloseYesterday
)

func (o Offset) String() string {
	switch o {
	case OffsetOpen:
		return "开仓"
	case OffsetClose:
		return "平仓"
	case OffsetCloseToday:
		return "平今"
	case OffsetCloseYesterday:
		return "平昨"
	default:
		return "-"
	}
}

// IsClose 报告是否为平仓标志。
func (o Offset) IsClose() bool {
	return o == OffsetClose || o == OffsetCloseToday || o == OffsetCloseYesterday
}

// 委托状态。
const (
	OrderPending  = "待报"
	OrderWorking  = "已报"
	OrderPartial  = "部分成交"
	OrderFilled   = "全部成交"
	OrderRejected = "拒单"
	OrderCanceled = "已撤销"
)

// IsActiveOrderStatus 报告委托是否仍可能成交。
func IsActiveOrderStatus(status string) bool {
	switch status {
	case OrderPending, OrderWorking, OrderPartial:
		return true
	}
	return false
}

// OrderRequest 一笔发往交易通道的委托意向。
//
// Price 是**每手名义价**（与 moon 全库口径一致）；CTP 适配器负责按合约
// 乘数换算回柜台原始报价。
type OrderRequest struct {
	ClientID   string
	OrderRef   string // 可选：调用方预分配的 CTP OrderRef（最多 12 位数字）
	Symbol     string // 柜台合约代码，如 AP2701
	Exchange   string
	Side       Side
	Offset     Offset
	Price      float64
	Qty        int
	Reason     string
	StrategyID string
}

// Order 委托记录（由本地引擎维护，并与柜台回报合并）。
type Order struct {
	ID         string    `json:"id"`
	OrderRef   string    `json:"order_ref,omitempty"`
	OrderSysID string    `json:"order_sys_id,omitempty"`
	Exchange   string    `json:"exchange,omitempty"`
	Symbol     string    `json:"symbol"`
	Side       Side      `json:"side"`
	Offset     Offset    `json:"offset"`
	Price      float64   `json:"price"`
	Qty        int       `json:"qty"`
	Filled     int       `json:"filled"`
	Status     string    `json:"status"`
	Time       time.Time `json:"time"`
	Reason     string    `json:"reason"`
	StrategyID string    `json:"strategy_id,omitempty"`
	Synthetic  bool      `json:"-"`
}

// Fill 一笔成交回报。Price 同样是每手名义价。
type Fill struct {
	ID         string    `json:"id"`
	OrderID    string    `json:"order_id"`
	Symbol     string    `json:"symbol"`
	Exchange   string    `json:"exchange,omitempty"`
	Side       Side      `json:"side"`
	Offset     Offset    `json:"offset"`
	Price      float64   `json:"price"`
	Qty        int       `json:"qty"`
	Time       time.Time `json:"time"`
	Commission float64   `json:"commission"`
	Realized   float64   `json:"realized"`
	Reason     string    `json:"reason"`
	StrategyID string    `json:"strategy_id,omitempty"`
	Tag        string    `json:"tag,omitempty"`
}

// BrokerPosition 柜台持仓明细（含今昨仓与冻结量，供平今/平昨拆分用）。
//
// 价格均为每手名义价，PnL 不再乘乘数。
type BrokerPosition struct {
	// Possible additional exposure until a fresh position query resolves overlapping executions.
	UnconfirmedLong  int     `json:"unconfirmed_long,omitempty"`
	UnconfirmedShort int     `json:"unconfirmed_short,omitempty"`
	Symbol           string  `json:"symbol"`
	LongQty          int     `json:"long_qty"`
	ShortQty         int     `json:"short_qty"`
	LongToday        int     `json:"long_today"`
	ShortToday       int     `json:"short_today"`
	LongYd           int     `json:"long_yd"`
	ShortYd          int     `json:"short_yd"`
	LongFrozen       int     `json:"long_frozen"`
	ShortFrozen      int     `json:"short_frozen"`
	LongAvg          float64 `json:"long_avg"`
	ShortAvg         float64 `json:"short_avg"`
	Last             float64 `json:"last"`
	Realized         float64 `json:"realized"`
	Unrealized       float64 `json:"unrealized"`
	Multiplier       float64 `json:"multiplier"`
	StopPrice        float64 `json:"stop_price,omitempty"`
	TakePrice        float64 `json:"take_price,omitempty"`
}

// TotalQty 返回多空合计持仓手数。
func (p BrokerPosition) TotalQty() int { return p.LongQty + p.ShortQty }

// Account 资金账户快照。
type Account struct {
	InitialBalance float64 `json:"initial_balance"`
	Balance        float64 `json:"balance"`
	Equity         float64 `json:"equity"`
	Available      float64 `json:"available"`
	Margin         float64 `json:"margin"`
	Realized       float64 `json:"realized"`
	Unrealized     float64 `json:"unrealized"`
	Commission     float64 `json:"commission"`
	DayStartEquity float64 `json:"day_start_equity"`
	DayPnL         float64 `json:"day_pnl"`
}

// Instrument 交易所合约目录。
type Instrument struct {
	Symbol          string  `json:"symbol"`
	Name            string  `json:"name"`
	Exchange        string  `json:"exchange"`
	ProductID       string  `json:"product_id"`
	ProductClass    byte    `json:"product_class"`
	Multiplier      float64 `json:"multiplier"`
	TickSize        float64 `json:"tick_size"`
	LongMarginRate  float64 `json:"long_margin_rate"`
	ShortMarginRate float64 `json:"short_margin_rate"`
	IsTrading       bool    `json:"is_trading"`
}

// BrokerEventType 标识 BrokerEvent 负载类型。
type BrokerEventType int

const (
	EventOrder BrokerEventType = iota + 1
	EventFill
	EventFills
	EventPositions
	EventAccount
	EventInstruments
	EventLog
	EventError
	EventCancelRejected
	EventOrdersSynced
)

// BrokerEvent 交易通道异步行情/成交/持仓/资金回报。
type BrokerEvent struct {
	Type           BrokerEventType
	Order          *Order
	Fill           *Fill
	Fills          []Fill
	Positions      []BrokerPosition
	Account        *Account
	Instruments    []Instrument
	ClientID       string
	ErrorID        int
	Message        string
	CancelFinished bool
	OrderKeys      []string
	// SyncedAt is the local query start time for EventPositions and
	// EventOrdersSynced. Position adapters should populate it so the engine
	// can order a snapshot relative to fills and order acknowledgements.
	SyncedAt time.Time
	// PositionResponseAt is when the adapter received the final EventPositions
	// response. A query can include executions between SyncedAt and this time.
	// Leave it zero to use the time the engine receives the event.
	PositionResponseAt time.Time
	// PositionAsOf is the actual broker sampling time, if supplied by the source.
	PositionAsOf time.Time
	// PositionDay is the broker trading day of the position query when available.
	PositionDay int
}

// QuoteFeed 实时行情源。Start 返回后行情通过 out 推送，直到 ctx 取消或
// Close。Tick 里的价格必须是**每手名义价**（与回测口径一致）。
type QuoteFeed interface {
	Name() string
	Start(ctx context.Context, out chan<- Tick) error
	Close() error
}

// StatusFeed 可选接口：行情连接状态（供监控界面显示）。
type StatusFeed interface {
	Status() (connected bool, detail string)
}

// FeedSubscriber 可选接口：运行中动态订阅合约。
type FeedSubscriber interface {
	Subscribe(symbols []string) error
}

// FeedEvent 行情源运行期状态事件（当前用于订阅成功/失败通知）。
// Symbol 是柜台合约代码；OK=false 表示订阅被柜台异步拒绝或批量订阅失败，
// OK=true 表示此前失败的合约已重新订阅成功。
type FeedEvent struct {
	Time    time.Time `json:"time"`
	Symbol  string    `json:"symbol"`
	OK      bool      `json:"ok"`
	Message string    `json:"message,omitempty"`
}

// FeedEventSource 可选接口：行情源运行期事件流（如异步订阅被拒/恢复）。
// LiveEngine 会消费它、自动重试订阅，并暴露到 Snapshot/Events。
type FeedEventSource interface {
	FeedEvents() <-chan FeedEvent
}

// FeedIssue 某合约当前未解决的行情订阅问题（供监控快照展示）。
type FeedIssue struct {
	Key         string    `json:"key"`
	Symbol      string    `json:"symbol"`
	Kind        string    `json:"kind,omitempty"`
	Message     string    `json:"message"`
	Since       time.Time `json:"since"`
	Attempts    int       `json:"attempts"`
	NextRetry   time.Time `json:"next_retry,omitempty"`
	RiskStopped bool      `json:"risk_stopped,omitempty"`
}

// Broker 实盘交易通道接口。事件通过 Events 通道异步返回；实现方保证
// 在 Close 之前不阻塞行情循环。
type Broker interface {
	Name() string
	Start(ctx context.Context) error
	Close() error
	PlaceOrder(OrderRequest) error
	CancelOrder(clientID string) error
	Events() <-chan BrokerEvent
}

// SyncBroker 可选接口：初始持仓与资金快照都已发出后关闭返回的通道。
// LiveEngine.Start 会等到该信号并消费完初始快照后才启动行情与策略，
// 避免在柜台对账完成前按空持仓/初始权益计算手数和风险。
// CTP 适配器实现了该接口；其它 Broker 若不实现则视为同步就绪。
type SyncBroker interface {
	Synced() <-chan struct{}
}

// HistorySource 可选接口：实盘启动前加载已收盘的历史 bar 做策略预热。
// sym 包含 Key/Symbol/Spec/Contract；返回的 Bar 价格必须是 moon 每手名义价，
// 周期与 period（秒）一致，TradingDay 缺失时引擎按自然日回退。
type HistorySource interface {
	Bars(ctx context.Context, sym LiveSymbol, period int64, limit int) ([]Bar, error)
}

// LiveSymbol 实盘中的一个交易合约。
//
// Key 是策略可见的品种代码（c.Symbol()），默认取 Spec.Code；Symbol 是
// 柜台合约代码（如 AP2701）；Contract 是费率/保证金规则匹配用的合约代码，
// 默认同 Symbol。Spec 的价格量纲仍是每手名义价，乘数由 CTP 适配器换算。
type LiveSymbol struct {
	Key      string
	Symbol   string
	Exchange string
	Spec     Spec
	Contract string
	// TickSize 最小变动价位，口径与 moon 价格一致（每手名义价）：
	// 交易所原始 tick × Spec.Mult（如 IF 原始 0.2、乘数 300 => 60）。
	TickSize    float64
	InitialBars []Bar
}

// LiveRisk 实盘风控参数。数值为 0 表示关闭对应限制（与回测一致）。
type LiveRisk struct {
	// MaxDailyLossPct 日内亏损上限（占日初权益比例，如 0.02=2%）。
	MaxDailyLossPct float64 `json:"max_daily_loss_pct"`
	// MaxPosition 单合约最大持仓手数；SymbolMaxPositions 可按 Key 覆盖。
	MaxPosition        int            `json:"max_position"`
	SymbolMaxPositions map[string]int `json:"symbol_max_positions,omitempty"`
	// MaxOrderQty 单笔最大手数。
	MaxOrderQty int `json:"max_order_qty"`
	// MaxPriceDevPct 普通委托价偏离最新价阈值（百分比）；风控/强平不受限。
	MaxPriceDevPct float64 `json:"max_price_dev_pct"`
	// MaxLossPct / MaxLossPoints 单持仓方向最大浮亏（占日初权益比例 / 点数）。
	MaxLossPct    float64 `json:"max_loss_pct"`
	MaxLossPoints float64 `json:"max_loss_points"`
	// 止损冷却与单日止损停跑。
	ManualStopCooldownMin   int `json:"manual_stop_cooldown_min"`
	StrategyStopCooldownMin int `json:"strategy_stop_cooldown_min"`
	StrategyMaxDailyStops   int `json:"strategy_max_daily_stops"`
	// 止损/强平按对手价超价 N 跳报限价单；未成交自动撤单追价。
	StopSlipTicks         int `json:"stop_slip_ticks"`
	StopChaseMs           int `json:"stop_chase_ms"`
	StopChaseMax          int `json:"stop_chase_max"`
	StopChaseMaxSlipTicks int `json:"stop_chase_max_slip_ticks"`
	// ReduceOnly 只减仓：禁止新开仓，允许平仓。
	ReduceOnly bool `json:"reduce_only"`
}

// LiveConfig 实盘引擎配置。
type LiveConfig struct {
	Symbols []LiveSymbol
	Feed    QuoteFeed
	Broker  Broker
	History HistorySource

	BarSeconds   int64
	HistoryLimit int
	InitEquity   float64
	RiskMoney    float64
	MaxLots      float64
	MarginCapPct float64
	FeeMult      float64
	FlatBefore   int
	TargetFrac   float64
	Risk         LiveRisk
	// ReadOnly 只读盯盘模式：行情/策略回调照常运行，但拒绝一切下单。
	ReadOnly bool
	Verbose  bool
	Tag      string
	// StatePath 本地状态持久化文件（当前持仓簿、保护性止损/止盈，以及实现
	// StatefulStrategy 的策略内部状态）。为空表示不持久化，重启后无法恢复
	// 已有持仓的止损/止盈与策略状态；live/runner 默认写入 moon-live-state.json。
	StatePath string
	// SyncTimeout 启动时等待 SyncBroker 初始持仓/资金对账的超时，默认 30s。
	SyncTimeout time.Duration
	// FeedRetryDelay 行情订阅失败后的首次自动重试间隔，默认 1s（指数退避上限 30s）。
	FeedRetryDelay time.Duration
	// FeedFailureTimeout 行情故障（订阅异常或连接断开）持续超过该时长且有持仓时
	// 停止交易并触发风控，默认 5s。
	FeedFailureTimeout time.Duration
	// MaxTickAge 报价新鲜度上限：超过该时长未收到新 tick 时拒绝非风控下单，默认 5s。
	MaxTickAge time.Duration
	// DefaultTag 策略动作（Enter/Exit/SetStops）使用的默认归属标签。
	// 标签本身是不透明字符串，含义由上层调用方决定；空字符串保持旧的单组行为。
	DefaultTag string
	// ExternalTag 手动下单、无归属标签的柜台成交以及对账补出的持仓使用的标签。
	ExternalTag string
}

// LogEntry 实盘日志行。
type LogEntry struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
}

// LiveSignal 策略输出的盯盘信号（Context.Signal）。
type LiveSignal struct {
	Time    time.Time `json:"time"`
	Key     string    `json:"key"`
	Message string    `json:"message"`
}

// LiveEventKind 实盘事件类型。
type LiveEventKind string

const (
	LiveEventTick         LiveEventKind = "tick"
	LiveEventBar          LiveEventKind = "bar"
	LiveEventOrder        LiveEventKind = "order"
	LiveEventFill         LiveEventKind = "fill"
	LiveEventPosition     LiveEventKind = "position"
	LiveEventAccount      LiveEventKind = "account"
	LiveEventRisk         LiveEventKind = "risk"
	LiveEventSignal       LiveEventKind = "signal"
	LiveEventLog          LiveEventKind = "log"
	LiveEventFeedIssue    LiveEventKind = "feed_issue"
	LiveEventFeedResolved LiveEventKind = "feed_resolved"
)

// LiveEvent 供盯盘界面/告警/外部监控消费的事件。Events() 通道满时会丢弃
// 事件（不阻塞交易循环）；界面可以轮询 Snapshot() 拿完整状态。
type LiveEvent struct {
	Type         LiveEventKind `json:"type"`
	Time         time.Time     `json:"time"`
	Key          string        `json:"key,omitempty"`
	Symbol       string        `json:"symbol,omitempty"`
	Tick         *Tick         `json:"tick,omitempty"`
	Bar          *Bar          `json:"bar,omitempty"`
	Order        *Order        `json:"order,omitempty"`
	Fill         *Fill         `json:"fill,omitempty"`
	Positions    []BrokerPosition
	PositionTags []PositionTag
	Account      *Account
	Message      string `json:"message,omitempty"`
	Level        string `json:"level,omitempty"`
}

// LiveRiskState 风控运行状态（供监控快照）。
type LiveRiskState struct {
	Triggered         bool                 `json:"triggered"`
	TriggerTime       time.Time            `json:"trigger_time,omitempty"`
	Reason            string               `json:"reason,omitempty"`
	ReduceOnly        bool                 `json:"reduce_only"`
	DayPnL            float64              `json:"day_pnl"`
	MaxDailyLoss      float64              `json:"max_daily_loss"`
	StrategyEnabled   bool                 `json:"strategy_enabled"`
	ManualCooldowns   map[string]time.Time `json:"manual_cooldowns,omitempty"`
	StrategyCooldowns map[string]time.Time `json:"strategy_cooldowns,omitempty"`
	StrategyStops     map[string]int       `json:"strategy_stops,omitempty"`
	Halted            map[string]bool      `json:"halted,omitempty"`
}

// LiveQuote 某个合约的最新行情。
type LiveQuote struct {
	Key      string `json:"key"`
	Symbol   string `json:"symbol"`
	Exchange string `json:"exchange,omitempty"`
	Tick     Tick   `json:"tick"`
	HasTick  bool   `json:"has_tick"`
}

// LiveNetPosition 策略视角的净持仓。
type LiveNetPosition struct {
	Key    string  `json:"key"`
	Symbol string  `json:"symbol"`
	Dir    Dir     `json:"dir"`
	Lots   float64 `json:"lots"`
}

// PositionTag 某个合约下按归属标签分组的持仓与止损止盈。
// 标签是调用方定义的不透明分组，例如策略、手动或外部客户端。
type PositionTag struct {
	Key       string  `json:"key"`
	Symbol    string  `json:"symbol"`
	Tag       string  `json:"tag"`
	LongQty   int     `json:"long_qty"`
	ShortQty  int     `json:"short_qty"`
	LongAvg   float64 `json:"long_avg,omitempty"`
	ShortAvg  float64 `json:"short_avg,omitempty"`
	StopPrice float64 `json:"stop_price"`
	TakePrice float64 `json:"take_price"`
}

// LiveSnapshot 实盘引擎的一致状态副本，供 GUI/盯盘轮询。
type LiveSnapshot struct {
	Time         time.Time         `json:"time"`
	Strategy     string            `json:"strategy"`
	FeedName     string            `json:"feed_name"`
	BrokerName   string            `json:"broker_name"`
	Connected    bool              `json:"connected"`
	TradingDay   int               `json:"trading_day"`
	TickCount    int               `json:"tick_count"`
	ReadOnly     bool              `json:"read_only"`
	Quotes       []LiveQuote       `json:"quotes"`
	Bars         map[string][]Bar  `json:"bars"`
	Positions    []BrokerPosition  `json:"positions"`
	PositionTags []PositionTag     `json:"position_tags,omitempty"`
	NetPositions []LiveNetPosition `json:"net_positions"`
	Orders       []Order           `json:"orders"`
	Fills        []Fill            `json:"fills"`
	Trades       []Trade           `json:"trades"`
	Account      Account           `json:"account"`
	Risk         LiveRiskState     `json:"risk"`
	Signals      []LiveSignal      `json:"signals"`
	Logs         []LogEntry        `json:"logs"`
	CurrentBars  map[string]Bar    `json:"current_bars,omitempty"`
	FeedIssues   []FeedIssue       `json:"feed_issues,omitempty"`
	FeedOutage   *FeedIssue        `json:"feed_outage,omitempty"`
}
