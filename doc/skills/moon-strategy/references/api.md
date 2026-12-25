# moon API 参考

权威定义以源码为准：共享类型在 `core/`（strategy/ctx/bar/tick/spec/calendar/stats/types），
回测在 `backtest/`（engine/portfolio/tick_td/cache），实盘在 `live/`（engine/exec/risk/
feed_monitor/state 及 ctp/history/runner）；根包 `moon` 是公共门面别名与入口。
本文件是使用视角的摘要，字段语义以源码注释为准。

## 1. Strategy 与注册

```go
type Strategy interface {
	Name() string
	ParamSpec() []ParamDef
	Init(p Params) error
	OnTick(c Context)
	OnBar(c Context)
}

type ParamDef struct {
	Name    string
	Desc    string
	Default float64
}

type Params map[string]float64
func (p Params) F(k string) float64
func (p Params) I(k string) int
```

可选的状态恢复接口（实盘 `StatePath` 非空时生效）：

```go
type StatefulStrategy interface {
	Strategy
	SaveState() ([]byte, error)
	LoadState(data []byte) error
}
```

- `SaveState` 返回策略内部状态（必须是合法 JSON）；实盘引擎把它原样存入状态文件，
  在 `Init` 之后、开始行情前调用 `LoadState`。状态按策略名隔离，换策略不会误用。
- `SaveState` 失败会保留旧状态文件；`LoadState` 失败会拒绝启动，避免状态不一致时交易。
- 只用 `History(n)` 现算指标的策略不需要实现该接口；维护增量指标/内部计数器的策略才需要。

- `Name()` 应与 `moon.Register` 的键一致，runner 用键查找策略。
- `ParamSpec()` 用于补齐默认值与文档化；未声明的参数不会自动出现。
- `Init` 在回测开始前调用一次；参数已由 `FillDefaults` 补齐。
- `OnTick` 每笔行情一次，`OnBar` 每根 bar 收盘一次；同一根内先 tick 后 bar。
- 注册：`moon.Register(name, func() moon.Strategy { return &X{} })`。
- 查找：`moon.New(name)`、`moon.Names()`；参数补齐：`moon.FillDefaults(s, p)`。

## 2. Context（as-of 的唯一窗口）

```go
type Context interface {
	History(n int) []Bar
	HistoryOf(symbol string, n int) []Bar
	Tick() *Tick
	Symbol() string
	Symbols() []string
	Now() int64
	Position() Position
	PositionOf(symbol string) Position
	Equity() float64

	Enter(dir int, stop, target float64) (int64, error)
	EnterLimit(dir int, limitPx, stop, target float64) (int64, error)
	ExitPart(frac float64) (int64, error)
	ExitAll() (int64, error)
	Cancel(id int64) error
	CancelAll() int

	SetStops(stop, target float64)
	Signal(format string, args ...any)
	Log(format string, args ...any)
}
```

| 方法 | 语义 |
|---|---|
| `History(n)` | 当前品种最近 n 根已收盘 bar（含当前根，仅 `OnBar` 时含刚收盘那根）。返回副本，n 超界自动截断。`OnTick` 里右端是上一根，**不含正在形成的 bar**。 |
| `HistoryOf(symbol, n)` | 指定品种最近 n 根已收盘 bar，口径同 `History`。组合回测里右端是该品种截至当前事件时刻最后一根已收盘 bar；同一时刻的 bar 收盘先全部落定再回调 `OnBar`。 |
| `Symbol()` / `Symbols()` | 当前回调所属品种 / 本次回测品种全集（有序、副本）。单品种恒为 `Spec.Code`。 |
| `Tick()` | 当前行情，仅在 `OnTick` 内非 nil；含 `Bids/Asks` 5 档。`OnBar` 里为 nil。 |
| `Now()` | 当前 bar 开始时间（unix 秒）。空窗 tick 返回其所属空窗窗口起点，恒不晚于行情时刻。 |
| `Position()` | 当前品种聚合**净**头寸（`Dir` + `Lots`）；多空同时存在时只显示净额。 |
| `PositionOf(symbol)` | 指定品种的聚合净头寸（组合回测看其它品种用）。 |
| `Equity()` | 账户当前权益。组合回测是**所有品种共享账户**的总权益（现金 + 全部浮盈）。`OnTick` 用当前 tick 最新价估值，不会泄漏未收盘 bar 的 Close。 |
| `Enter` | 市价开仓。`dir` 为 `1/-1`；`stop` 必须 >0 且方向正确；`target=0` 不设止盈。返回委托 ID。 |
| `EnterLimit` | 限价开仓。买单要求对手卖一 ≤ limit、卖单要求买一 ≥ limit 才可成交；未到价留在队列里等。 |
| `ExitPart(frac)` | 平掉**当前品种**仓位的一部分，`frac ∈ (0,1]`，按方向 FIFO。 |
| `ExitAll` | **当前品种**多空全部平仓。 |
| `Cancel(id)` | 按委托 ID 撤销未成交委托。ID 全组合唯一，组合里可撤其它品种的挂单；已成交/已作废的返回 error。 |
| `CancelAll` | 撤销**当前品种**全部未成交委托，返回张数。 |
| `SetStops` | 修改**当前品种**所有持仓的止损/止盈；**传 0 表示取消该项**。 |
| `Log` | 受 `Config.Verbose` 控制的日志。 |

### 委托与成交时序

- 所有下单都进 FIFO 委托队列，`Context` 只负责提交，不立即成交。
- 可选扩展：`TickSizer`（`TickSize()`）；换月回测可用 `ContractContext` 的
  `Contract()` 取当前真实合约，策略按需 type-assert。
- 每个 tick：`execOrders`（撮合挂单）→ 止损/止盈/强平 → `OnTick`。
- bar 收盘：采样权益 → `OnBar`。
- 所以 `OnTick` 下的单在**下一个 tick**成交；`OnBar` 下的单在**下一根 bar 的第一条
  tick** 成交。`OnTick` 当笔不能成交（否则等于同一笔行情既决策又成交）。
- 限价单未到价会一直挂着，直到成交或 `Cancel/CancelAll`。
- 待成交委托上限 16 张，超过返回 error。
- 开仓在撮合时才校验止损/止盈方向、强平窗口、手数与保证金；被拒开仓计
  `Result.Rejected`（保证金/手数）或记 `Warnings`（强平窗口丢单）。

## 3. 数据类型

### Bar

```go
type Bar struct {
	Start      int64   // 开始时间，unix 秒（CST）
	TradingDay int     // 交易所交易日 YYYYMMDD，0=未知
	Open, High, Low, Close float64
	Volume     float64
}
```

`TradingDay` 来自 tick 的 CTP 字段；夜盘归属于下一交易日。

### Tick / Level

```go
type Level struct { Px, Vol float64 }

type Tick struct {
	Ts         float64 // 秒，含小数（CTP 约 500ms 快照）
	Last       float64 // 最新价（已是每手名义价）
	Volume     float64 // 交易日累计成交量
	TradingDay string  // 交易所交易日
	Bids       [5]Level
	Asks       [5]Level
}
```

### 方向、持仓、出场原因

```go
type Dir int
const ( Flat Dir = 0; Long Dir = 1; Short Dir = -1 )

type Position struct { Dir Dir; Lots float64 }
func (p Position) IsZero() bool

type ExitReason string
const (
	ExitStop   ExitReason = "stop"   // 止损
	ExitTarget ExitReason = "target" // 止盈
	ExitFlat   ExitReason = "flat"   // 时段强平
	ExitSignal ExitReason = "signal" // 策略主动平仓
	ExitEnd    ExitReason = "end"    // 回测结束强平
)
```

### Trade（一条平仓腿）

```go
type Trade struct {
	Tag      string
	Symbol   string
	Seq      int
	Dir      Dir
	EntryTs  int64
	ExitTs   int64
	EntryPx  float64
	ExitPx   float64
	Lots     float64
	OpenID   int64   // 同一笔开仓的部分平仓共享
	StopPx   float64
	Risk     float64 // |入场价-止损价|，价格单位
	R        float64
	Fees     float64
	Reason   ExitReason
}
```

## 4. Config / Result

```go
type Config struct {
	Spec       Spec
	Bars       []Bar
	InitEquity float64

	RiskMoney    float64
	MaxLots      float64
	MarginCapPct float64
	FeeMult      float64
	FlatBefore   int
	TargetFrac   float64
	Feed         TickFeed
	BarSeconds   int64
	From         int64
	To           int64
	Verbose      bool
	Tag          string
	Contract     string
	RollSchedule *RollSchedule // 本地换月表；nil = 旧主连行为
	RollMode     RollMode      // flat(默认) / transfer / none
	AdjustMode   AdjustMode    // History 复权：diff(默认) / ratio / none
}
```

必填与默认：

- `Spec.Code` 必填；`Spec.Validate()` 会检查乘数、保证金率、费率。
- `Bars` 不能为空；`InitEquity > 0`。
- `RiskMoney` 与 `MaxLots` 至少一个 >0。
- `Feed` 必填（tick 级框架）。
- `BarSeconds` 必须与 bar 周期一致（如 30m=1800），否则 tick 窗口会错位并记 warning。
- `MarginCapPct <= 0` 时取 40；`FeeMult <= 0` 时取 1；
  `TargetFrac <= 0` 时止盈全平；`FlatBefore=0` 表示不强制平仓。
- `From/To` 给出回测区间起止（unix 秒），用于把首根 bar 之前、bar 之间、
  末根 bar 之后的空窗行情也喂进撮合与 `OnTick`。0 表示不额外消费。
- `Contract` 非空时启用 `Spec.Rules` 的按合约/月份覆盖。
- `RollSchedule` 非空时按换月表逐合约取数/计费；`TDFeed` 的 `Tick/Bar` 带 `Contract`，
  `Result.Rolls` 记录每次换月。换月模式与复权口径见根 README「换月回测（主连）」。
- `Tag` 写进每笔 `Trade`，多臂合并统计必须不同。

组合回测用 `PortfolioConfig`：账户与风险参数全组合共享，数据入口换成
`Symbols` 列表（每项自己的 `Spec/Bars/Feed/Contract`）。

```go
type SymbolConfig struct {
	Spec         Spec
	Bars         []Bar
	Feed         TickFeed
	Contract     string
	RollSchedule *RollSchedule // nil = 该品种仍按旧主连行为
	RollMode     RollMode      // 空时继承 PortfolioConfig
	AdjustMode   AdjustMode    // 空时继承 PortfolioConfig
}

type PortfolioConfig struct {
	Symbols      []SymbolConfig
	InitEquity   float64
	RiskMoney    float64
	MaxLots      float64
	MarginCapPct float64
	FeeMult      float64
	FlatBefore   int
	TargetFrac   float64
	BarSeconds   int64
	From, To     int64
	Verbose      bool
	Tag          string
	RollMode     RollMode   // 组合内各品种默认换月模式
	AdjustMode   AdjustMode // 组合内各品种默认复权口径
}
```

必填/默认与 `Config` 相同（`Symbols` 不能为空、每个品种都要有 Bars 与 Feed）；
`Symbols` 会被按代码排序，重复品种报错。

```go
type Result struct {
	Trades     []Trade
	Equity     []float64 // 单品种逐 bar；组合按 bar 收盘事件采样
	EquityTs   []int64   // 与 Equity 对应；单品种为 nil
	InitEquity float64
	EndEquity  float64
	Fees       float64
	Bars       int // 单品种=bar 数；组合=各品种 bar 数之和
	Rejected   int
	MaxDD      float64
	Risk       RiskStats
	Warnings   []string
	Symbols    []string      // 本次回测品种（单品种为 []string{Spec.Code}）
	Rolls      []RollRecord  // 实际触发的换月记录（旧/新合约、时间、价格、手数、费用）
}
```

`moon.Run(s Strategy, cfg Config) (*Result, error)` 跑单品种回测。
`moon.RunPortfolio(s Strategy, cfg PortfolioConfig) (*Result, error)` 跑组合回测：
现金/手续费/权益/保证金占用共享；事件按时间全局排序，同一时刻先收所有 bar
再统一回调 `OnBar`；每个品种独立持仓簿，收尾各自强平。

## 5. 品种 Spec 与 spec JSON

```go
type Spec struct {
	Code       string
	Exchange   string
	Mult       float64 // 乘数：仅用于把 CTP 原始报价换算成每手名义价
	MarginRate float64 // 保证金率，百分数（14 = 14%）
	FeeOpen    float64
	FeeClose   float64
	FeeToday   float64
	FeeByMoney bool // true=费率是成交额万分之 X；false=元/手
	NightEnd   int  // 夜盘结束 HHMM，0=无夜盘
	DayEnd     int  // 日盘结束 HHMM，默认 1500
	Rules      []SpecRule
}
```

- 库内价格统一为**每手名义价**：`PnL = Δprice × lots`，保证金 =
  `price × 手数 × MarginRate/100`。不要再次乘 `Mult`。
- 手续费：`FeeByMoney=true` 时 `px*lots*rate/10000`，否则 `lots*rate`；
  平今用 `FeeToday`，否则用 `FeeClose`。结果再乘 `FeeMult`。
- 内置品种：`eb pp l eg jm bu fu br ap ma`。
- 查询/注册：`LookupSpec`、`BuiltinSpec`、`BuiltinCodes`、`RegisterSpec`。
- 文件加载：`LoadSpecFile(path)`；导出模板：`DumpSpecs()`（runner 的 `-dump-spec`）。
- 规则匹配优先级：具体合约 > 按月份 > 无条件；多个条件同时给出时须全部满足。
  覆盖字段是指针，省略=沿用默认，`0`=真的免费。
- `Effective(contract)` 返回折叠规则后的 Spec；引擎启动时算一次。
  主连回测不传 `contract` 时，按月份分化的规则不生效（已知偏差）。

spec JSON 示例：

```json
{
  "note": "交易所公布标准，不含期货公司加收",
  "specs": [
    {
      "code": "fu", "exchange": "SHFE", "mult": 10, "marginRate": 22,
      "feeOpen": 0.1, "feeClose": 0.1, "feeToday": 0, "feeByMoney": true,
      "nightEnd": 2300,
      "rules": [
        {"contracts": ["fu2607"], "feeOpen": 1, "feeClose": 1, "feeToday": 3},
        {"months": [1, 5, 9], "feeOpen": 0.5, "feeClose": 0.5, "feeToday": 0}
      ]
    }
  ]
}
```

## 6. 数据源与 bar 合成

```go
type TickFeed interface {
	Ticks(from, to int64) ([]Tick, error) // [from, to)，按时间升序
}
```

- `moon.AggregateTicks(ticks []Tick, period int64) []Bar`：纯函数，period 为**秒**
  （1m=60、30m=1800）。
- `moon.NewTDFeed(baseURL, user, pass, symbol string, mult float64) (*TDFeed, error)`：
  baseURL 为 WebSocket 地址（默认 `ws://127.0.0.1:6041`，支持 `wss://`/`host:port`）；
  symbol 小写；自动解析 `ctp` 库中 `t_<code>_____<16位hex>` 主连子表。
- `(*TDFeed).Ticks(from, to)`：实现 `TickFeed`，按天缓存。
- `(*TDFeed).BarsFromTicks(from, to, period)`：分段拉 tick 合成 bar。
- `FetchRollScheduleFromCtpMonitor(baseURL, symbol, from, to, RollGenOptions)`：
  调用 ctpmonitor `GET /rolls`（兼容 `switchTs` 字符串/数字）并转换为本地换月表。
- `NewTDFeedWithRoll(baseURL, user, pass, symbol, mult, schedule, multFor)`：
  按换月表读取逐合约子表并给 `Tick.Contract` 打标；`multFor(contract)` 解析各合约乘数。
  换月模式下 bar 带 `Contract`，缓存文件名附换月表短 hash，缓存格式 v5 保留 `Contract`。
- `(*TDFeed).BarsCached(cacheDir, symbol, from, to, period)`：先查本地缓存，
  未命中再合成并写回；period 同样是**秒**。返回 `(bars, fromCache, err)`。
- `(*TDFeed).Reset()`：清空已加载的日缓存。批量合成后调用可释放区间末尾的
  日数据，避免组合回测按品种数放大内存；之后按需重新加载。
- `(*TDFeed).Close()`：关闭底层 taosWS 连接池。
- `(*TDFeed).SetCacheWindow(prefetch, keep)`：调整日缓存的预取/保留天数
  （默认 8/16）。组合回测里每个品种一份 feed，runner 会调成 2/2 控制内存。
- 缓存默认目录 `~/.cache/moon`；key 含品种、周期、区间、乘数与合成口径版本。
- `mult` 必须与 `Spec.Effective(contract).Mult` 一致：合成 bar 与撮合共用它换算价格。

合成口径（详见 `core/aggregate_tick.go` 注释）：

1. 只有累计 `Volume` 增加的 tick 才算成交并参与 OHLC。
2. 成交量增量归属到后一笔 tick 所在 bar（与 ctpmonitor 一致）。
3. 全局第一条与 `TradingDay` 变化后的第一条只作累计量基准（inc=0）。
4. 负增量按 0；整周期无成交不产 bar，不补空 bar。
5. bar 的 Start 对齐 epoch 周期边界；分段拉取不会劈开 bar。

## 7. 统计与风险

```go
type Stats struct { N int; MeanR, MedianR, WinRate, TStat, SumR float64 }
func CalcStats(rs []float64) Stats
func RS(trades []Trade) []float64
func NetPerRisk(trades []Trade) float64
func SplitHalf(trades []Trade) (Stats, Stats)
func MaxDrawdown(init float64, eq []float64) float64
```

- `RS` 按 `(Tag, OpenID)` 把部分平仓的腿合并成回合，再按手数加权；
  合并多臂结果时每个臂必须不同 `Tag`。
- `CalcStats` 的 R 是**毛 R**（未扣手续费）；`TStat` 用总体标准差，仅作粗判。
- `NetPerRisk` = `(毛利 - 手续费) / Σ(risk × lots)`，与权益同号；扣费后应看它，
  不要看每笔净 R 的简单平均。
- `SplitHalf` 按回合进场时间中位数切前后半；不同号说明结论不稳。
- `RiskStats`：`Days/ActiveDays/WinDays/AnnualReturn/AnnualVol/Sharpe/Sortino/Calmar/MaxDD`，
  由**日收益**推导，年化系数 252。`Result.Risk` 已算好。

## 8. runner 命令行

策略仓库的执行器只需：

```go
package main

import (
	"github.com/ztrade/moon/runner"
	_ "example.com/mystrat"
)

func main() { runner.Main() }
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `-list` | — | 列出已注册策略并退出 |
| `-strategy` | 空 | 策略名（必填，除 `-list/-dump-spec`） |
| `-symbol` | 空 | 单品种小写代码（与 `-symbols` 二选一） |
| `-symbols` | 空 | 组合回测（逗号分隔，如 `ap,eb,pp`，可只给一个）；共享账户 |
| `-param` | `{}` | 策略参数 JSON |
| `-start` | `2023-01-01` | 开始日期（CST） |
| `-end` | `2026-11-01` | 结束日期，**不含当日** |
| `-equity` | `100000` | 初始权益 |
| `-risk` | `1000` | 单笔风险预算（元） |
| `-maxlots` | `0` | 手数上限，0=不限 |
| `-margin-cap` | `40` | 保证金占用上限（% 权益） |
| `-tag` | 自动指纹 | 多臂标签；空时按策略名+参数+品种+区间等生成 |
| `-flat-before` | `30` | 时段结束前强平分钟数 |
| `-tf` | `30` | 合成周期（分钟） |
| `-fee-mult` | `1` | 费率倍数 |
| `-out` | 空 | 逐笔 CSV 路径 |
| `-json` | `false` | 报告 JSON 打到 stdout |
| `-report-json` | 空 | 报告 JSON 写入文件（文本报告照常打印） |
| `-verbose` | `false` | 打印策略日志 |
| `-td-url` | `ws://127.0.0.1:6041` | TDengine WebSocket（taosWS） |
| `-td-user` / `-td-pass` | `root` / `taosdata` | TDengine 认证 |
| `-cache` | `~/.cache/moon` | bar 缓存目录；空=禁用 |
| `-contract` | 空 | 具体合约，启用 spec 规则 |
| `-spec` | 空 | 品种参数 JSON |
| `-dump-spec` | `false` | 导出当前品种参数 JSON |

`-symbol` 跑单品种；`-symbols` 跑**组合回测**：一个账户共享现金与保证金。
脚本循环跑多次 `-symbol` 仍是 N 个独立账户，不是组合结果。

### 逐笔 CSV 列

`tag, openId, symbol, seq, dir, entryTs, exitTs, entryPx, exitPx, lots, stopPx,
risk, r, fees, reason`

部分平仓会产生多条腿，用 `(tag, openId)` 合并回同一回合。

### 报告 JSON 顶层字段

`strategy, symbol, start, end, tf, fee_mult, bar_from_cache, bars, legs, rounds,
rejected, r{...}, net_per_risk, half{...}, equity{...}, risk{...}, cost{...},
exits{...}, warnings`

组合回测入口额外输出：只要本次走的是 `-symbols` / `RunPortfolio`，即使只给
一个品种，也按组合报告的同一形状输出：

- `symbols`: 品种列表；
- `bar_cache_by_symbol`: 逐品种缓存命中；
- `per_symbol`: 分品种 `legs/rounds/r{...}/net_per_risk/gross_pnl/fees/exits`；
  配置了但没成交的品种也会输出零值一行；
- 顶层 `symbol` 为逗号拼接的品种列表。

单品种 `-symbol` 路径不输出以上字段，保持旧报告形状。

字段名是稳定契约；新增只追加。

## 9. 直接调用 moon.Run / RunPortfolio

不用 runner 时（例如在 `go test` 里用内存数据）：

1. 生成或读取 tick，`AggregateTicks(ticks, barSeconds)` 得到 `Config.Bars`。
2. 实现 `TickFeed`，按 `[from,to)` 返回同一批 tick。
3. `Config.Feed`、`Config.BarSeconds` 必须与实际 bar 周期一致。
4. 给了 `Config.From/To` 才会消费首尾空窗行情；否则从首根 bar 窗口开始。
5. `Spec` 用 `LookupSpec(code)` 或手工构造；`Mult` 必须与生成 tick 时使用的乘数一致。

```go
res, err := moon.Run(strategy, moon.Config{
	Spec: spec, Bars: bars, Feed: feed, BarSeconds: 1800,
	InitEquity: 100000, RiskMoney: 1000,
	From: from, To: to,
})
```

组合回测同理，把每个品种的 `Spec/Bars/Feed` 放进 `Symbols`：

```go
res, err := moon.RunPortfolio(strategy, moon.PortfolioConfig{
	Symbols: []moon.SymbolConfig{
		{Spec: apSpec, Bars: apBars, Feed: apFeed},
		{Spec: ebSpec, Bars: ebBars, Feed: ebFeed},
	},
	InitEquity: 100000, RiskMoney: 1000, MarginCapPct: 40,
	BarSeconds: 1800, From: from, To: to,
})
```

组合里策略通过 `c.Symbol()` 区分回调；`HistoryOf/PositionOf` 看其它品种。
同一时刻的 bar 收盘会先全部落定再回调 `OnBar`，所以跨品种历史是同步的。

## 9. 实盘（live）API 速查

根包 `moon` 保持纯 Go，实盘引擎通过两个接口注入行情与交易通道：

```go
type QuoteFeed interface {
    Name() string
    Start(ctx context.Context, out chan<- Tick) error
    Close() error
}
type Broker interface {
    Name() string
    Start(ctx context.Context) error
    Close() error
    PlaceOrder(OrderRequest) error
    CancelOrder(clientID string) error
    Events() <-chan BrokerEvent
}
```

- `moon.NewLive(strategy Strategy, cfg LiveConfig) (*LiveEngine, error)`
  - `LiveConfig.Symbols []LiveSymbol`：`Key` 是 `c.Symbol()`，`Symbol` 是柜台合约，
    `Spec` 口径同回测，`TickSize` 是 moon 每手名义价量纲（原始 tick × `Spec.Mult`）。
  - `Feed` / `Broker` / 可选 `History`；`ReadOnly` 只读盯盘；其余风险/手数参数与
    `Config` 同口径，`Risk LiveRisk` 控制实盘风控。
  - `StatePath` 持久化本地持仓簿、保护性止损/止盈与策略状态（重启后首次持仓快照
    到达时恢复持仓数据；实现 `StatefulStrategy` 时策略状态在 `Init` 后立即恢复）；
    `SyncTimeout` 默认 30s，启动等待初始持仓/资金对账的超时。
  - `FeedRetryDelay`（默认 1s）与 `FeedFailureTimeout`（默认 5s）控制行情故障后的
    指数退避重试与有持仓异常超时的风控处置；`MaxTickAge`（默认 5s）拒绝过期报价下单。
  - `SyncBroker` 可选接口：`Synced() <-chan struct{}`；CTP Broker 实现。未实现该
    接口的 Broker 也必须先推送 `EventPositions` 与 `EventAccount`，否则 Start 超时失败。
    启动失败会复位 started 允许同一引擎重试；对账超时不关闭柜台连接。
- `LiveEngine.Start(ctx) / Stop() / Wait()`
- `LiveEngine.Snapshot() LiveSnapshot`：`Quotes/Bars/Positions/NetPositions/Orders/
  Fills/Trades/Account/Risk/Signals/Logs/CurrentBars/FeedIssues/FeedOutage`。
  `FeedIssue.Kind` 区分 `subscribe`/`stale`（`FeedOutage.Kind=connection`）；各类
  行情故障的超时风控都按 `TradingSessionStart` 只在相关品种交易时段内计时，休市
  不累计、开盘后重新获得 `FeedFailureTimeout` 宽限；风控全平登记到 `ForceChase`
  待平仓链，行情异常时不使用缓存价，恢复后自动追价。
- `FeedEventSource` 可选接口：`FeedEvents() <-chan FeedEvent`；行情源异步订阅失败/
  恢复事件进入 `FeedIssues` 与 `LiveEventFeedIssue/FeedResolved`，引擎自动重试。
- `LiveEngine.Events() <-chan LiveEvent`：`tick/bar/order/fill/position/account/risk/signal/log`。
  `BrokerEvent.EventFill` 是实时成交并改持仓；`BrokerEvent.EventFills` 是查询回来的
  历史成交回放，只补录历史/委托，不重复改持仓和资金。
- 手动干预：`PlaceManualOrder` / `ManualTrade` / `CancelOrder` / `FlattenAll` /
  `SetStops` / `SetReduceOnly` / `TriggerRiskStop` / `ResetRisk` /
  `SetStrategyEnabled` / `StrategyEnabled` / `History`。
- `ctp.Config` / `ctp.Symbol`：`live/ctp.NewFeed`、`live/ctp.NewBroker` 负责
  CTP 登录/查询/重连，并在原始报价与每手名义价之间换算。
- `live/runner.Main()`：JSON 配置 + 策略注册的无界面实盘入口；
  配置模板 `moon-live.example.json`。
- `live/history.NewHTTP(url)`：可选 HTTP 历史 bar 源（`history_url`），按合约乘数换算价格。

实盘语义：止损/止盈是本地盯 tick 触发后报对手价超价限价单并追价，不是交易所
条件单；委托/成交/持仓/资金以柜台回报为准；上期所/能源中心自动拆平今/平昨；
风控触发会停策略、撤单并平仓。
