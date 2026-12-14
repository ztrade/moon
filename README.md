# moon

面向国内商品期货的**交易内核**：同一套策略 / 撮合 / 账户 / 风控，
**回测与实盘（CTP）共用**，只在「数据源」与「执行端」分流。

名字取自 `supermoon`（实盘盯盘程序）——moon 是它下面的内核层：
moon 只描述「市场怎么运作」，盯盘、信号、下单这些属于上层应用。

当前状态：**历史回测与参数扫描可用**；实盘接入见 [doc/design.md](doc/design.md) §7。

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
| **as-of 硬约束** | `Context` 只提供 `History(n)`（右端恒为当前 bar），不暴露任何能取到未来数据的 API |
| **tick 单一数据源** | bar 由 tick 现合成（`AggregateTicks`），撮合用真实盘口价；bar 与 tick 不存在数据源差异 |
| **成交可执行** | 信号在 bar k 收盘，成交在 bar k+1 第一条 tick 的盘口价 |
| **悲观优先** | 同一时刻同时触及止损止盈，先记止损；跳空按更差价格成交 |
| **部分平仓** | `Config.TargetFrac` 控制止盈平仓比例，引擎自记账，不冻结订单资金 |
| **交易时间感知** | 交易日归属、夜盘、时段结束前强平、开盘禁入窗口 |
| **逐笔可核** | 每笔留痕：成交价、止损位、R、出场原因、手续费 |
| **组合共享账户** | 多品种事件全局排序，现金/保证金跨品种共享，跨品种 as-of 视图 |

## 仓库边界

**本仓库只放框架，不放任何策略。** 策略在独立仓库
（例如 `example.com/mystrat`），依赖方向单向：

```
cmd/bt (策略仓库)  →  mystrat (策略仓库)  →  moon (本仓库)
```

框架永不 import 策略。这样框架的 API 一旦稳定就能冻结，加策略不必动框架。
框架逻辑约 **5.8k 行**（测试另计），`go test` 毫秒级全绿。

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

## 提供什么

| 能力 | 入口 |
|---|---|
| as-of 回测引擎（撮合/账户/保证金/手续费） | `moon.Run` |
| 多品种组合回测（共享账户） | `moon.RunPortfolio` / `runner -symbols` |
| tick 级撮合（真实盘口成交） | `Config.Feed` / `SymbolConfig.Feed` |
| tick 合成 bar | `AggregateTicks`、`TDFeed.BarsFromTicks` |
| bar 本地缓存 | `TDFeed.BarsCached` |
| 策略注册表 | `moon.Register` / `moon.New` |
| 品种元数据（可外部覆盖） | `moon.RegisterSpec` / `moon.LookupSpec` / `LoadSpecFile` |
| 通用 CLI | `runner.Main` |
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

## 已知局限

- **主力连续 tick**：换月处的跳空未剔除，换月附近的分型与 ATR 可能被污染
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

完整清单见 [doc/design.md](doc/design.md) §6。
