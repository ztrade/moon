package moon

import "github.com/ztrade/moon/live"

type Side = live.Side
type Offset = live.Offset
type OrderRequest = live.OrderRequest
type Order = live.Order
type Fill = live.Fill
type BrokerPosition = live.BrokerPosition
type Account = live.Account
type Instrument = live.Instrument
type BrokerEventType = live.BrokerEventType
type BrokerEvent = live.BrokerEvent
type QuoteFeed = live.QuoteFeed
type StatusFeed = live.StatusFeed
type FeedSubscriber = live.FeedSubscriber
type FeedEvent = live.FeedEvent
type FeedEventSource = live.FeedEventSource
type FeedIssue = live.FeedIssue
type Broker = live.Broker
type SyncBroker = live.SyncBroker
type HistorySource = live.HistorySource
type LiveSymbol = live.LiveSymbol
type LiveRisk = live.LiveRisk
type LiveConfig = live.LiveConfig
type LogEntry = live.LogEntry
type LiveSignal = live.LiveSignal
type LiveEventKind = live.LiveEventKind
type LiveEvent = live.LiveEvent
type LiveRiskState = live.LiveRiskState
type LiveQuote = live.LiveQuote
type LiveNetPosition = live.LiveNetPosition
type LiveSnapshot = live.LiveSnapshot
type LiveEngine = live.LiveEngine

const (
	Buy  = live.Buy
	Sell = live.Sell

	OffsetOpen           = live.OffsetOpen
	OffsetClose          = live.OffsetClose
	OffsetCloseToday     = live.OffsetCloseToday
	OffsetCloseYesterday = live.OffsetCloseYesterday

	OrderPending  = live.OrderPending
	OrderWorking  = live.OrderWorking
	OrderPartial  = live.OrderPartial
	OrderFilled   = live.OrderFilled
	OrderRejected = live.OrderRejected
	OrderCanceled = live.OrderCanceled

	EventOrder          = live.EventOrder
	EventFill           = live.EventFill
	EventFills          = live.EventFills
	EventPositions      = live.EventPositions
	EventAccount        = live.EventAccount
	EventInstruments    = live.EventInstruments
	EventLog            = live.EventLog
	EventError          = live.EventError
	EventCancelRejected = live.EventCancelRejected
	EventOrdersSynced   = live.EventOrdersSynced

	LiveEventTick         = live.LiveEventTick
	LiveEventBar          = live.LiveEventBar
	LiveEventOrder        = live.LiveEventOrder
	LiveEventFill         = live.LiveEventFill
	LiveEventPosition     = live.LiveEventPosition
	LiveEventAccount      = live.LiveEventAccount
	LiveEventRisk         = live.LiveEventRisk
	LiveEventSignal       = live.LiveEventSignal
	LiveEventLog          = live.LiveEventLog
	LiveEventFeedIssue    = live.LiveEventFeedIssue
	LiveEventFeedResolved = live.LiveEventFeedResolved
)

func NewLive(s Strategy, cfg LiveConfig) (*LiveEngine, error) { return live.NewLive(s, cfg) }
func IsActiveOrderStatus(status string) bool                  { return live.IsActiveOrderStatus(status) }
