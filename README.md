# moon

面向国内商品期货的**交易内核**：同一套策略 / 撮合 / 账户 / 风控，
**回测与实盘（CTP）共用**，只在「数据源」与「执行端」分流。

名字取自 `supermoon`（实盘盯盘程序）——moon 是它下面的内核层：
moon 只描述「市场怎么运作」，盯盘、信号、下单这些属于上层应用。

当前状态：**历史回测、参数扫描与 CTP 实盘可用**。实盘与回测共用同一个
`Strategy`；本地止损/止盈、风控、追价与持仓/资金对账见 [doc/design.md](doc/design.md) §7。

## 为什么需要专门的期货内核

期货与股票、加密的差别不只是品种，而是三件底层的事：

1. **交易时间不是钟表时间** —— 有午休、夜盘、跨日归属。按钟表切周期会把休息段的跳空
   算进同一根 bar，ATR 直接失真。
2. **合约有生命周期** —— 乘数决定价格量纲，保证金决定能开几手，交割月有限制。
3. **成本结构复杂** —— 逐品种费率、按手或按成交额、平今另计。

通用 bar 回测器默认「钟表切分 + 单一费率 + 单一标的」，在期货上会系统性失真。
本库把这三件事做进内核，并把 as-of 做成结构性保证。

## 核心设计（详见 [doc/design.md](doc/design.md)）

| 原则 | 实现 |
|---|---|
| **as-of 硬约束** | `Context` 只提供 `History(n)`（右端恒为当前 bar），不暴露任何能取到未来数据的 API；每次回调的 `Context` 与 `Tick` 视图相互独立，保存旧引用不会被后续行情改写 |
| **tick 单一数据源** | bar 由 tick 现合成（`AggregateTicks`），撮合用真实盘口价；bar 与 tick 不存在数据源差异 |
| **成交可执行** | 信号在 bar k 收盘，成交在 bar k+1 第一条 tick 的盘口价 |
| **悲观优先** | 同一时刻同时触及止损止盈，先记止损；跳空按更差价格成交 |
| **部分平仓** | `Config.TargetFrac` 控制止盈平仓比例，引擎自记账，不冻结订单资金 |
| **交易时间感知** | 交易日归属、夜盘、时段结束前强平 |
| **逐笔可核** | 每笔留痕：成交价、止损位、R、出场原因、手续费 |
| **组合共享账户** | 多品种事件全局排序，现金/保证金跨品种共享，跨品种 as-of 视图 |
| **回测/实盘同内核** | `LiveEngine` 复用同一个 `Strategy` / `Context`；只在 `QuoteFeed` 与 `Broker` 两个端口分流 |
| **盯盘与交易解耦** | `LiveEngine` 的 `Snapshot()/Events()` 给界面/告警，手动下单/撤单/平仓/改止损通过导出方法；可无界面独立运行 |

## 仓库边界

**本仓库只放框架，不放任何策略。** 策略在独立仓库
（例如 `example.com/mystrat`），依赖方向单向：

```
cmd/bt (策略仓库)  →  mystrat (策略仓库)  →  moon (本仓库)
```

框架永不 import 策略。这样框架的 API 一旦稳定就能冻结，加策略不必动框架。
框架逻辑约 **8k 行**（测试另计），`go test` 毫秒级全绿。

目录按「共享内核 + 模式实现 + 适配器」拆分：

```text
core/       共享类型与工具：Strategy/Context、Tick/Bar、Spec、交易日历、统计、tick 合成
backtest/   单品种/组合回测引擎、TDengine TDFeed、bar 缓存
live/       实盘引擎（engine/exec/risk/feed_monitor/state）及其 ctp、history、runner 子包
runner/     回测命令行执行器
根包 moon   公共门面：类型别名 + Run/RunPortfolio/NewLive/NewTDFeed 入口，
            策略只需 import github.com/ztrade/moon，回测与实盘共用同一份 Strategy/Context
```

## 用法

框架本身没有可执行文件，用策略仓库的 `bt`：

```bash
# 在策略仓库里
cd ../mystrat
go build -o /tmp/bt ./cmd/bt

/tmp/bt -list                              # 列出策略
/tmp/bt -strategy my -symbol ap -start 2026-08-01 -end 2026-11-01

# 多品种组合：一个账户共享资金/保证金
/tmp/bt -strategy my -symbols ap,eb,pp -start 2026-08-01 -end 2026-11-01

/tmp/bt ... -json                          # 结果以 JSON 打到 stdout，可直接 | jq
/tmp/bt ... -report-json out.json          # 结果另存 JSON 文件（文本报告照常打印）
/tmp/bt ... -out trades.csv                # 逐笔明细 CSV（symbol 列区分品种）
```

完整参数用 `bt -h` 查看。

给 AI 编码助手用的完整使用 skill（策略接口、回测参数、语义约束、示例）在
[`doc/skills/moon-strategy/SKILL.md`](doc/skills/moon-strategy/SKILL.md)。
在 opencode 中把 `doc/skills` 加入 `skills.paths`，或把该目录复制/软链到
`.opencode/skills/moon-strategy`，即可自动加载。

**数据只有一条来源**：TDengine `ctp` 库的 tick（ctpmonitor 采集入库）。
bar 由 tick 现合成（`AggregateTicks`），撮合走 tick 的真实盘口。
bar 与撮合共用同一批原始数据，不存在两个数据源的差异。

**性能**：单品种 3.8 年（约 1800 万条 tick）首次约 66 秒；合成结果缓存在
`~/.cache/moon/`，再次回测 28 秒。`-cache ""` 可禁用。

## 多品种组合回测

`-symbols`（或直接调 `moon.RunPortfolio`）跑的是**一个账户、一份策略实例**：
现金、手续费、保证金占用、手数闸门由所有品种共享。一个品种占用的保证金会
直接压缩其它品种的可开手数——这是它与「脚本循环跑 N 次 `-symbol`」的本质区别；
后者是 N 个各自从 `-equity` 起步的独立账户，不是组合。

```go
cfg := moon.PortfolioConfig{
    Symbols: []moon.SymbolConfig{
        {Spec: apSpec, Bars: apBars, Feed: apFeed},
        {Spec: ebSpec, Bars: ebBars, Feed: ebFeed},
    },
    InitEquity: 100000, RiskMoney: 1000, MarginCapPct: 40,
    BarSeconds: 1800, From: from, To: to,
}
res, err := moon.RunPortfolio(strat, cfg)
```

策略仍是同一个 `Strategy`，用 `c.Symbol()` 区分当前回调属于哪个品种：

```go
func (s *Spread) OnBar(c moon.Context) {
    switch c.Symbol() {
    case "ap":
        _ = c.History(20)                 // 当前品种（ap）
    case "eb":
        ap := c.HistoryOf("ap", 20)       // 其它品种，口径同样是 as-of
        _ = ap
    }
    _ = c.PositionOf("eb")                // 其它品种的净头寸
}
```

事件按时间全局排序；同一时刻先收所有 bar、再统一回调 `OnBar`，因此跨品种的
`HistoryOf` 能看到彼此同一时刻刚收盘的 bar，看不到任何未来数据。
每个品种保持独立的持仓簿与委托队列，`Trade.Symbol` 标明来源；回合统计仍按
`(Tag, OpenID)` 走，`OpenID` 在组合内全局唯一。文本报告和 `-json` 都会给出
分品种拆解（`per_symbol`：腿数/回合/R/净收益/成本）；`-symbols` 只给一个品种
时仍按组合入口运行，报告形状不变。

## 换月回测（主连）

主连在换月处会跳空，直接按主连价格撮合会把基差跳空算成虚假盈亏。moon 用**本地
冻结的换月表 JSON** 处理换月，回测运行期不联网取映射：

```bash
# 1) 显式生成（或刷新）换月表：优先调 ctpmonitor /rolls，失败回退 TDengine 推导
/tmp/bt -roll-sync -symbol ap -roll-file rolls/ap.json \
  -roll-url http://127.0.0.1:8000 -roll-source auto \
  -start 2023-01-01 -end 2026-11-01

# 只用 TDengine 逐合约 tick/OI 推导（不配 -roll-url 时的行为）
/tmp/bt -roll-sync -symbol ap -roll-file rolls/ap.json \
  -roll-rule oi_lead_2d -start 2023-01-01 -end 2026-11-01

# 2) 回测读取本地换月表（默认换月前强平 flat，默认历史价差复权 diff）
/tmp/bt -strategy my -symbol ap -roll-file rolls/ap.json -start 2023-01-01 -end 2026-11-01

# 自动移仓 + 比例复权
/tmp/bt -strategy my -symbol ap -roll-file rolls/ap.json -roll-mode transfer -roll-adjust ratio

# 组合：按 rolls/<symbol>.json 读取
/tmp/bt -strategy spread -symbols ap,eb -roll-dir rolls -start 2023-01-01 -end 2026-11-01
```

换月表要点：

- 文件是冻结的数据口径，含 `symbol/initial/rule/coverage/rolls` 和 `switch_ts`；
  回测区间超出 `coverage` 会直接报错，需重新 `-roll-sync`。换月表 hash 会写进
  报告、Tag 指纹与 bar 缓存文件名，换表不会静默复用旧缓存。
- `-roll-mode flat`（默认）：换月遇到新合约第一笔行情前，撤销旧合约挂单并按旧
  合约最后一笔行情平仓（`ExitRoll`），不持仓跳过换月跳空；
  `transfer`：旧合约平仓 + 新合约等量开仓，两边计手续费与盘口冲击，止损/止盈
  按换月价差平移，真实换月成本进入权益；`none`：退回旧的主进行为。
- `-roll-adjust diff|ratio|none`：只影响策略 `History/HistoryOf` 返回的连续价格
  副本（锚定当前真实合约，最新 bar 与盘口同价），成交、止损止盈与权益始终用
  真实合约原始价。`TDFeed` 按换月表读取逐合约子表并给 `Tick/Bar` 打 `Contract`；
  费率/保证金按 `Spec.Effective(contract)` 随合约切换。
- 结果 `Result.Rolls` / 报告与文本输出会列出每次换月的旧/新合约、时间、参考价、
  手数与费用；`Trade.Contract/ExitContract` 标明实际成交合约。
- `-roll-sync` 默认 `-roll-source auto`：配置了 `-roll-url` 时优先调 ctpmonitor
  `GET /rolls`（其 `rule` 记为 `ctpmonitor:juejin_main@v1`，同步时补 `switchTs/initial`），
  失败则警告并回退 TDengine 推导；也可用 `-roll-source ctpmonitor|tdengine` 强制指定。
- TDengine 推导规则默认 `oi_lead_2d`（新合约持仓量连续 2 个交易日领先，下一交易日
  首个行情时刻切换），也支持 `volume_lead_Nd`。规则只看当时已知日度快照，不用未来
  数据反推历史主力。

## 实盘交易（CTP）

实盘引擎在根包 `moon`，只依赖 `QuoteFeed` / `Broker` 两个接口；CTP 的
cgo 适配器单独放在 `live/ctp`，因此策略仓库执行回测时不需要链接 CTP 动态库。
策略仍然是同一个 `Strategy`（`OnTick`/`OnBar` 与 `Context` 完全一致）。

最小装配：

```go
feed := ctp.NewFeed(ctpCfg, ctpSymbols)
br := ctp.NewBroker(ctpCfg, ctpSymbols)
eng, err := moon.NewLive(strat, moon.LiveConfig{
    Symbols: []moon.LiveSymbol{{
        Key: "rb", Symbol: "rb2605", Exchange: "SHFE",
        Spec: rbSpec, Contract: "rb2605", TickSize: 10, // 10 = 原始 tick 1 × 乘数 10
    }},
    Feed: feed, Broker: br,
    BarSeconds: 60, InitEquity: 100000, RiskMoney: 1000,
    Risk: moon.LiveRisk{MaxOrderQty: 5, StopSlipTicks: 3, StopChaseMs: 500, StopChaseMax: 10},
})
```

实盘行为要点：

- `Start` 会先消费并应用初始持仓/资金快照，再启动行情与策略，避免对账完成前
  按空持仓/初始权益计算手数和风控；若 `Broker` 实现 `moon.SyncBroker` 还会等其
  同步信号，否则至少要求先收到 `EventPositions` 与 `EventAccount`（超时拒绝启动）。
  启动失败（柜台/行情启动失败、对账超时）会复位内部状态，允许同一引擎重试；
  对账超时不会关闭柜台连接，柜台查询可继续并在重试时完成。
- 行情由 `Feed` 推送，bar 按与回测相同的口径（只在成交量增加时参与 OHLC、
  交易日/负增量重置）实时合成；`History` 只含已收盘 bar。
- `Context.Enter/EnterLimit/ExitPart/ExitAll/Cancel/SetStops` 会转成真实委托；
  手数仍按 `RiskMoney` / `MaxLots` / `MarginCapPct` 计算，价格统一为每手名义价。
- `LiveConfig.DefaultTag` / `ExternalTag` 定义不透明归属标签：策略动作、手动/外部
  委托和柜台补出的持仓按标签隔离 lot、止损止盈、可平量、触发平仓归属与止损冷却；
  策略回调里的 `Context.Position` / `PositionOf` 只看到默认标签的仓位。
  `SetStopsForTag` / `PositionTags` 以及 `Snapshot().PositionTags` 提供按标签设置与
  查询；空字符串是合法标签并会随状态文件持久化。
- 实盘没有交易所条件单：策略的止损/止盈由引擎盯 tick，触发后按对手价超价
  `StopSlipTicks` 跳报限价平仓，未成交按 `StopChaseMs` 撤单追价；
  上期所/能源中心按今昨仓自动拆平今/平昨。
- 持仓/资金以 `Broker` 回报为准；本地按成交维护持仓簿、手续费与回合 `Trade`。
  对账会处理 `EventOrder` / `EventPositions` / `EventFill` / `EventFills` 乱序和
  重复：部分成交、旧快照、外部开平仓、平今/平昨拆单、标签归属、快照冻结量与
  未入账委托预留会按方向/日期/标签匹配，避免重复扣仓、漏记外部仓或抢占其他标签
  仓位；策略/手动仓的止损止盈与可平量互不干扰。
- 配置 `StatePath` 后，本地持仓簿、每笔 lot 的归属标签、止损止盈与策略内部状态
  原子写入 JSON；重启时策略状态在 `Init` 后立即恢复，持仓数据在首次柜台持仓
  快照到达后恢复；若停机期间持仓已平掉，旧保护价会被丢弃。空标签持久化为显式
  空字段，重启用 `DefaultTag` / `ExternalTag` 时不会被误归到另一分组。策略要实现
  可恢复需额外实现 `moon.StatefulStrategy`（`SaveState` / `LoadState`，状态须为
  合法 JSON）。未配置时启动日志会告警。`live/runner` 默认写入
  `moon-live-state.json`（`state_file`）。
- 柜台查询回来的当日历史成交（`EventFills`）：未知的历史成交只补录成交/委托
  历史，不会改变本地持仓；若成交属于当前仍跟踪的实时订单且尚未入账，会按正常
  成交路径补记持仓/回合并释放订单预留，重复查询按成交 ID 去重。
- 策略回调里可保存 `Context` / `Context.Tick()` 引用用于比较上一笔行情：每次
  `OnTick`、`OnBar` 都使用独立副本，旧视图不会被后续回调覆盖。
- 行情源可提供 `FeedEvents()`（`moon.FeedEventSource`，CTP 已实现）：异步订阅被拒
  或批量订阅失败进入 `Snapshot().FeedIssues` 与 `LiveEventFeedIssue/FeedResolved`
  事件；引擎自动按 `FeedRetryDelay` 指数退避重试订阅，失败期间禁止该合约开仓；
  异常持续超过 `FeedFailureTimeout`（默认 5s）且该合约有持仓时停止策略并触发风控平仓。
- `StatusFeed` 报告行情连接断开时同样进入行情故障状态：`Snapshot().FeedOutage`、
  `LiveEventFeedIssue/FeedResolved`，暂停策略、禁止非风控下单；订阅失败/连接断开的
  超时风控只在持仓合约的交易时段内累计，休市时段不触发并在重新开盘后重新获得
  `FeedFailureTimeout` 宽限。所有非风控委托校验最新 tick 新鲜度（`MaxTickAge`，默认 5s），
  拒绝使用缓存/过期报价。
- 引擎还逐个合约检查 `lastTickAt`：仅在品种自身交易时段内检查（商品日盘三段的
  10:15/11:30/13:30 休市、21:00-NightEnd 夜盘、CFFEX 09:30/13:00 及国债 15:15、
  周末；各合约按自己的 `Spec.Exchange/Spec.DayEnd/Spec.NightEnd` 判断），连接正常但
  某合约超过 `MaxTickAge` 无新 tick 时生成 `Kind=stale` 的 `FeedIssues` 并禁止该合约
  开仓，持续超时且有持仓同样触发风控；新 tick 到达或进入休市自动清除，不会在午休/
  收盘/夜盘结束时误平仓。风控/手动全平不再用缓存价立即报单，而是登记待追价平仓链
  （`ForceChase`），行情恢复收到新鲜 tick 后自动报单/撤单追价。
- 盯盘/界面只读 `eng.Snapshot()` 或消费 `eng.Events()`，并通过
  `PlaceManualOrder` / `ManualTrade` / `CancelOrder` / `FlattenAll` /
  `SetStops` / `SetReduceOnly` / `TriggerRiskStop` / `ResetRisk` 干预；
  `ReadOnly: true` 时只跑行情与策略、不发任何单。

策略仓库若只需要无界面独立运行，添加一个可执行器：

```go
package main

import (
    liverunner "github.com/ztrade/moon/live/runner"
    _ "example.com/mystrat"
)

func main() { liverunner.Main() }
```

```bash
cp moon-live.example.json moon-live.json
# 填写 ctp 账号、symbols、strategy、risk 等
/tmp/moonlive -config moon-live.json
```

`live/runner` 可选配置 `history_url` 指向 CTP K 线服务（与 supermoon 相同，
返回的原始报价会按合约乘数换算为每手名义价）用于启动预热；`state_file` 默认
`moon-live-state.json` 用于重启恢复保护价与策略状态，`sync_timeout_seconds` 默认 30 秒。
`live/ctp` 需要 cgo/g++ 与 CTP Linux64 动态库（由 `github.com/ztrade/ctp` 自带，
与 supermoon 相同）：

```bash
export CGO_LDFLAGS_ALLOW='-l:.*'   # Go 1.27 cgo 安全检查放行 -l:*.so
export LD_LIBRARY_PATH="$(go list -m -f '{{.Dir}}' github.com/ztrade/ctp)/libs/linux64"
```

## 提供什么

| 能力 | 入口 |
|---|---|
| as-of 回测引擎（撮合/账户/保证金/手续费） | `moon.Run` |
| 多品种组合回测（共享账户） | `moon.RunPortfolio` / `runner -symbols` |
| 实盘引擎（同一 `Strategy`，本地止损/风控/对账） | `moon.NewLive` |
| CTP 行情/交易适配器（价格量纲换算） | `moon/live/ctp` |
| 无界面实盘执行器 / HTTP 历史预热 | `moon/live/runner` / `moon/live/history` |
| 盯盘事件流/状态快照/手动干预 | `LiveEngine.Events/Snapshot` 及 `LiveEngine` 方法 |
| tick 级撮合（真实盘口成交） | `Config.Feed` / `SymbolConfig.Feed` |
| tick 合成 bar | `AggregateTicks`、`TDFeed.BarsFromTicks` |
| bar 本地缓存 | `TDFeed.BarsCached` |
| 策略注册表 | `moon.Register` / `moon.New` |
| 品种元数据（可外部覆盖） | `moon.RegisterSpec` / `moon.LookupSpec` / `LoadSpecFile` |
| 通用 CLI | `runner.Main`（回测）/ `live/runner.Main`（实盘） |
| 统计（R/胜率/t/前后半） | `moon.Stats` |

## 新仓库里怎么写一个策略

在一个**独立 module** 里（`require github.com/ztrade/moon`）：

```go
type MyStrat struct{ /* 参数 */ }

func (s *MyStrat) Name() string          { return "my" }
func (s *MyStrat) ParamSpec() []moon.ParamDef { return []moon.ParamDef{...} }
func (s *MyStrat) Init(p moon.Params) error   { /* 读参数 */ return nil }
func (s *MyStrat) OnBar(c moon.Context)       { /* 读 History、下市价单 */ }

func init() { moon.Register("my", func() moon.Strategy { return &MyStrat{} }) }
```

`Strategy` 有两个一等回调，对应两种决策粒度：

```go
func (s *MyStrat) OnTick(c moon.Context) {
    t := c.Tick()          // 当前 tick（含 5 档盘口）
    if c.Position().IsZero() && t.Asks[0].Vol < 5 {
        _ = c.Enter(1, t.Last*0.99, 0)   // 下一 tick 的盘口成交
    }
}

func (s *MyStrat) OnBar(c moon.Context) {
    // 只用 bar 的策略在这里决策，OnTick 写空方法即可
}
```

同一根 bar 内先逐 tick 调 `OnTick`，收盘后调 `OnBar`。
`OnTick` 里下的单由**下一个 tick** 成交（不能当笔成交，那等于作弊）。
纯 bar 策略把 `OnTick` 写成空方法即可；引擎每笔行情都会回调，不做跳过优化。

策略与框架在同一个编译单元内，**可以被 `go test` 直接引用**——这是不用 Go 插件（`.so`）换来的最大好处：
单测、类型检查、mock Context 都可用，而重编译只要 <1 秒。

可执行器只需 5 行：

```go
package main

import (
	"github.com/ztrade/moon/runner"
	_ "example.com/mystrat"
)

func main() { runner.Main() }
```

## 测试

```bash
go test ./...   # 毫秒级
```

其中 `TestAsofTruncationInvariance` 是**防自欺守门测试**：
用前一半数据跑，与用全量数据跑但只取前一半时间的成交，必须逐笔一致。
任何能让策略偷看未来的改动都会让它失败。组合回测有对应的
`TestPortfolioAsofTruncationInvariance`，另外用
`TestPortfolioHistoryOfAsOf` 守住跨品种 `HistoryOf` 的右端。
实盘引擎用 `live/engine_test.go` 的假行情/假柜台覆盖下单、成交入账、本地止损/止盈、
今昨仓拆单、风控、冷却与追价（`TestLive*`）。

## 已知局限

- **实盘止损是本地触发**：回测里止损按盘口瞬间成交，实盘要先由引擎看到 tick 再发
  对手价限价单，滑点、拒单与部分成交由市场决定；回测结论仍需做滑点/费率敏感性对照
- **实盘不做本地撮合**：委托状态/成交/持仓/资金以 CTP 回报和定时查询（约 3 秒）为准；
  `live/runner` 可通过 `history_url` 配置 HTTP 历史 K 线预热；自定义源可用 `LiveConfig.History` 注入
- **CTP 适配器依赖 cgo**：`live/ctp` 需要 g++ 与 Linux64 动态库，纯回测只 import 根包
  不触发 cgo；盯盘界面应消费 `LiveEngine.Events()/Snapshot()` 而不是直接复用 CTP 适配器
- **主连换月需显式换月表**：不传 `-roll-file/-roll-dir` 时仍按旧的主连原始序列跑，
  换月跳空未处理；传入本地换月表后由引擎按 `flat/transfer` 处理换月，交易时才不会
  把基差跳空算成盈亏。换月表覆盖不足会报错，需先 `-roll-sync` 更新
- **组合风控仍由策略负责**：引擎共享现金与保证金，但不替你实现「同链只留一仓」、
  「最多同时持有 N 个品种」这类规则；按 `PositionOf`/`HistoryOf` 自己判断
- **组合不做跨品种对冲保证金**：保证金逐品种全额相加，套利/锁仓组合的真实
  保证金优惠没有建模，偏保守（可用 `-margin-cap` 做敏感性对照）
- **组合日收益的交易日轴**：取各事件 CTP `TradingDay` 的运行最大值（单调递增），
  日收益按交易日全局归并，不会因品种日历不同而重复计日；该轴与单品种回测
  （直接使用该品种 `TradingDay`）可能略有差异。开仓归属与平今/平昨始终按
  **该品种自己**的 `TradingDay` 判断
- **500ms 精度**：CTP 是快照不是逐笔，盘口排队与毫秒抢单模拟不了；tick 只有 5 档，
  大单冲击成本估不出来
- 停板拒单、部分成交、申报费均未建模
- 手续费只到交易所标准，公司加收未全列，成本偏乐观
- 不建模涨跌停拒单与申报费

完整清单见 [doc/design.md](doc/design.md) §8。
