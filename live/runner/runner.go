// Package runner 是无界面实盘执行器：解析 JSON 配置、连接 CTP MD/TD、
// 启动 moon.LiveEngine 并把交易/风控/策略日志打到标准输出。
//
// 策略仓库只需要一个 5 行入口（与回测 runner 对应）：
//
//	package main
//
//	import (
//	    liverunner "github.com/ztrade/moon/live/runner"
//	    _ "example.com/mystrat"
//	)
//
//	func main() { liverunner.Main() }
//
// 盯盘界面/告警程序不应依赖本包，而是直接用 live.NewLive 注入自己的
// Feed/Broker，并消费 LiveEngine.Events()/Snapshot() 或调用手动下单方法。
package runner

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ztrade/moon/core"
	"github.com/ztrade/moon/live"
	"github.com/ztrade/moon/live/ctp"
	"github.com/ztrade/moon/live/history"
)

// SymbolConfig 配置文件里的合约配置。Spec 默认按 Product（或合约代码去掉
// 月份）从 moon 内置品种表查找，可按需覆盖乘数/保证金/费率/最小变动价位。
type SymbolConfig struct {
	Key        string  `json:"key,omitempty"`
	Symbol     string  `json:"symbol"`
	Product    string  `json:"product,omitempty"`
	Exchange   string  `json:"exchange,omitempty"`
	Multiplier float64 `json:"multiplier,omitempty"`
	// TickSize 交易所原始最小变动价位（如 rb=1、au=0.02）；runner 会
	// 按合约乘数换算成 moon 的每手名义价量纲。
	TickSize   float64  `json:"tick_size,omitempty"`
	MarginRate float64  `json:"margin_rate,omitempty"`
	FeeOpen    *float64 `json:"fee_open,omitempty"`
	FeeClose   *float64 `json:"fee_close,omitempty"`
	FeeToday   *float64 `json:"fee_today,omitempty"`
	FeeByMoney *bool    `json:"fee_by_money,omitempty"`
}

// FileConfig 实盘 JSON 配置。参数与回测 runner 的语义保持一致。
type FileConfig struct {
	DefaultTag            string         `json:"default_tag,omitempty"`
	ExternalTag           string         `json:"external_tag,omitempty"`
	Strategy              string         `json:"strategy"`
	Symbols               []SymbolConfig `json:"symbols"`
	SpecFile              string         `json:"spec_file,omitempty"`
	BarSeconds            int64          `json:"bar_seconds"`
	HistoryURL            string         `json:"history_url,omitempty"`
	StateFile             string         `json:"state_file,omitempty"`
	SyncTimeoutSec        int            `json:"sync_timeout_seconds,omitempty"`
	FeedRetryDelaySec     float64        `json:"feed_retry_delay_seconds,omitempty"`
	FeedFailureTimeoutSec float64        `json:"feed_failure_timeout_seconds,omitempty"`
	MaxTickAgeSec         float64        `json:"max_tick_age_seconds,omitempty"`
	HistoryLimit          int            `json:"history_limit"`
	InitEquity            float64        `json:"init_equity"`
	RiskMoney             float64        `json:"risk_money"`
	MaxLots               float64        `json:"max_lots"`
	MarginCap             float64        `json:"margin_cap_pct"`
	FeeMult               float64        `json:"fee_mult"`
	FlatBefore            int            `json:"flat_before"`
	TargetFrac            float64        `json:"target_frac"`
	Risk                  live.LiveRisk  `json:"risk"`
	ReadOnly              bool           `json:"read_only"`
	Verbose               bool           `json:"verbose"`
	Tag                   string         `json:"tag"`
	Param                 core.Params    `json:"param"`
	CTP                   ctp.Config     `json:"ctp"`
}

func loadConfig(path string) (FileConfig, error) {
	var cfg FileConfig
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("解析配置 %s 失败：%w", path, err)
	}
	return cfg, nil
}

func productOf(symbol string) string {
	s := strings.TrimSpace(symbol)
	end := len(s)
	for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' {
		end--
	}
	return strings.ToLower(s[:end])
}

func resolveSpec(sc SymbolConfig) (core.Spec, error) {
	product := strings.ToLower(strings.TrimSpace(sc.Product))
	if product == "" {
		product = productOf(sc.Symbol)
	}
	spec, ok := core.LookupSpec(product)
	if !ok {
		return spec, fmt.Errorf("未知品种 %q（合约 %s）：内置表没有，请在 spec_file 中定义或填写 product", product, sc.Symbol)
	}
	if sc.Exchange != "" {
		spec.Exchange = sc.Exchange
	}
	if sc.Multiplier > 0 {
		spec.Mult = sc.Multiplier
	}
	if sc.MarginRate > 0 {
		spec.MarginRate = sc.MarginRate
	}
	if sc.FeeOpen != nil {
		spec.FeeOpen = *sc.FeeOpen
	}
	if sc.FeeClose != nil {
		spec.FeeClose = *sc.FeeClose
	}
	if sc.FeeToday != nil {
		spec.FeeToday = *sc.FeeToday
	}
	if sc.FeeByMoney != nil {
		spec.FeeByMoney = *sc.FeeByMoney
	}
	if err := spec.Validate(); err != nil {
		return spec, err
	}
	return spec, nil
}

// Main 是实盘执行器入口。使用前由调用方 import 策略包完成注册。
func Main() {
	var (
		configPath  = flag.String("config", "moon-live.json", "实盘 JSON 配置文件")
		configPath2 = flag.String("c", "", "alias for -config")
		strategy    = flag.String("strategy", "", "策略名（覆盖配置里的 strategy）")
		paramS      = flag.String("param", "", "策略参数 JSON（合并/覆盖配置里的 param）")
		readOnly    = flag.Bool("readonly", false, "只读盯盘模式：运行策略但不发单")
		verbose     = flag.Bool("verbose", false, "打印策略日志")
	)
	flag.Parse()
	if *configPath2 != "" {
		*configPath = *configPath2
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("moon-live: %v", err)
	}
	if *strategy != "" {
		cfg.Strategy = *strategy
	}
	if strings.TrimSpace(cfg.Strategy) == "" {
		log.Fatal("moon-live: 必须指定 -strategy 或配置文件 strategy")
	}
	if *paramS != "" {
		var override core.Params
		if err := json.Unmarshal([]byte(*paramS), &override); err != nil {
			log.Fatalf("moon-live: param JSON 解析失败：%v", err)
		}
		if cfg.Param == nil {
			cfg.Param = core.Params{}
		}
		for k, v := range override {
			cfg.Param[k] = v
		}
	}
	if *readOnly {
		cfg.ReadOnly = true
	}
	if *verbose {
		cfg.Verbose = true
	}
	if cfg.SpecFile != "" {
		codes, err := core.LoadSpecFile(cfg.SpecFile)
		if err != nil {
			log.Fatalf("moon-live: 加载品种参数失败：%v", err)
		}
		log.Printf("品种参数：%s 载入 %d 个（%v）", cfg.SpecFile, len(codes), codes)
	}
	if cfg.BarSeconds <= 0 {
		cfg.BarSeconds = 60
	}
	if cfg.InitEquity <= 0 {
		cfg.InitEquity = 100000
	}
	if cfg.RiskMoney <= 0 && cfg.MaxLots <= 0 {
		cfg.RiskMoney = 1000
	}
	if cfg.MarginCap <= 0 {
		cfg.MarginCap = 40
	}
	if cfg.FeeMult <= 0 {
		cfg.FeeMult = 1
	}
	if strings.TrimSpace(cfg.StateFile) == "" {
		cfg.StateFile = "moon-live-state.json"
	}
	if cfg.SyncTimeoutSec <= 0 {
		cfg.SyncTimeoutSec = 30
	}
	if cfg.FeedRetryDelaySec <= 0 {
		cfg.FeedRetryDelaySec = 1
	}
	if cfg.FeedFailureTimeoutSec <= 0 {
		cfg.FeedFailureTimeoutSec = 5
	}
	if cfg.MaxTickAgeSec <= 0 {
		cfg.MaxTickAgeSec = 5
	}
	if len(cfg.Symbols) == 0 {
		log.Fatal("moon-live: 配置文件至少需要一个 symbols 项")
	}

	strat, err := core.New(cfg.Strategy)
	if err != nil {
		log.Fatalf("moon-live: %v", err)
	}
	params := cfg.Param
	if params == nil {
		params = core.Params{}
	}
	params = core.FillDefaults(strat, params)
	if err := strat.Init(params); err != nil {
		log.Fatalf("moon-live: 策略 Init 失败：%v", err)
	}
	if cfg.TargetFrac <= 0 {
		if tf := params.F("tpFrac"); tf > 0 {
			cfg.TargetFrac = tf
		} else {
			cfg.TargetFrac = 1
		}
	}

	liveSymbols := make([]live.LiveSymbol, 0, len(cfg.Symbols))
	ctpSymbols := make([]ctp.Symbol, 0, len(cfg.Symbols))
	contracts := make([]string, 0, len(cfg.Symbols))
	for _, sc := range cfg.Symbols {
		if strings.TrimSpace(sc.Symbol) == "" {
			log.Fatal("moon-live: symbol 项缺少 symbol（合约代码）")
		}
		spec, err := resolveSpec(sc)
		if err != nil {
			log.Fatalf("moon-live: %s: %v", sc.Symbol, err)
		}
		if sc.TickSize <= 0 {
			log.Printf("moon-live: 警告：%s 未配置 tick_size，将依赖 CTP 合约目录加载后对齐价格", sc.Symbol)
		}
		eff := spec.Effective(sc.Symbol)
		liveTick := 0.0
		if sc.TickSize > 0 {
			liveTick = sc.TickSize * eff.Mult
		}
		ls := live.LiveSymbol{
			Key: sc.Key, Symbol: sc.Symbol, Exchange: eff.Exchange,
			Spec: spec, Contract: sc.Symbol, TickSize: liveTick,
		}
		if ls.Exchange == "" {
			ls.Exchange = eff.Exchange
		}
		liveSymbols = append(liveSymbols, ls)
		ctpSymbols = append(ctpSymbols, ctp.Symbol{
			ID: sc.Symbol, Key: ls.Key, Exchange: ls.Exchange,
			Multiplier: eff.Mult, TickSize: sc.TickSize, MarginRate: eff.MarginRate,
		})
		contracts = append(contracts, sc.Symbol)
	}

	ctpCfg := cfg.CTP
	ctpCfg.Symbols = contracts
	feed := ctp.NewFeed(ctpCfg, ctpSymbols)
	br := ctp.NewBroker(ctpCfg, ctpSymbols)

	var hist live.HistorySource
	if strings.TrimSpace(cfg.HistoryURL) != "" {
		hist = history.NewHTTP(cfg.HistoryURL)
	}
	eng, err := live.NewLive(strat, live.LiveConfig{
		Symbols: liveSymbols, Feed: feed, Broker: br, History: hist,
		BarSeconds: cfg.BarSeconds, HistoryLimit: cfg.HistoryLimit,
		InitEquity: cfg.InitEquity, RiskMoney: cfg.RiskMoney, MaxLots: cfg.MaxLots,
		MarginCapPct: cfg.MarginCap, FeeMult: cfg.FeeMult,
		FlatBefore: cfg.FlatBefore, TargetFrac: cfg.TargetFrac,
		Risk: cfg.Risk, ReadOnly: cfg.ReadOnly, Verbose: cfg.Verbose, Tag: cfg.Tag,
		DefaultTag: cfg.DefaultTag, ExternalTag: cfg.ExternalTag,
		StatePath: cfg.StateFile, SyncTimeout: time.Duration(cfg.SyncTimeoutSec) * time.Second,
		FeedRetryDelay:     time.Duration(cfg.FeedRetryDelaySec * float64(time.Second)),
		FeedFailureTimeout: time.Duration(cfg.FeedFailureTimeoutSec * float64(time.Second)),
		MaxTickAge:         time.Duration(cfg.MaxTickAgeSec * float64(time.Second)),
	})
	if err != nil {
		log.Fatalf("moon-live: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := eng.Start(ctx); err != nil {
		log.Fatalf("moon-live: 启动失败：%v", err)
	}
	log.Printf("moon-live: 已启动 策略=%s 合约=%v 只读=%v", cfg.Strategy, contracts, cfg.ReadOnly)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-eng.Events():
				if !ok {
					return
				}
				printEvent(ev)
			}
		}
	}()
	<-ctx.Done()
	log.Printf("moon-live: 收到退出信号，停止引擎")
	eng.Stop()
	snap := eng.Snapshot()
	log.Printf("moon-live: 已停止 权益=%.2f 可用=%.2f", snap.Account.Equity, snap.Account.Available)
}

func printEvent(ev live.LiveEvent) {
	switch ev.Type {
	case live.LiveEventLog, live.LiveEventSignal, live.LiveEventRisk:
		if msg := strings.TrimSpace(ev.Message); msg != "" {
			log.Printf("[%s] %s %s", ev.Type, ev.Key, msg)
		}
	case live.LiveEventOrder:
		if ev.Order != nil {
			o := ev.Order
			log.Printf("[order] %s %s %s %s %d/%d %s %s",
				ev.Key, o.ID, o.Side, o.Status, o.Filled, o.Qty, o.Reason, o.Offset)
		}
	case live.LiveEventFill:
		if ev.Fill != nil {
			f := ev.Fill
			log.Printf("[fill] %s %s %s %s %d@%.3f %s",
				ev.Key, f.ID, f.Side, f.Offset, f.Qty, f.Price, f.Reason)
		}
	}
}
