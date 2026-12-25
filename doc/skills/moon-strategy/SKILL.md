---
name: moon-strategy
description: 使用 moon（Go 国内商品期货 tick 级交易/回测/实盘内核）编写策略、跑回测、解读结果或接 CTP 实盘。当任务涉及 github.com/ztrade/moon、实现 moon.Strategy、用 runner.Main 编译 bt 执行回测、单品种 -symbol 或多品种组合 -symbols/RunPortfolio（共享账户）、TDFeed/AggregateTicks 合成 bar、品种 spec、Trade/Stats 统计，或用 moon.NewLive / live/ctp / live/runner 做实盘/盯盘集成时使用。
---

# moon 使用 Skill

## 边界（先看这一节）

- moon 是**纯框架**：没有可执行文件，也不 import 任何策略。策略在独立的
  module（例如 `example.com/mystrat`），可执行器 `cmd/bt` 由策略侧装配。
- 依赖方向固定：`cmd/bt → 策略 module → moon`。不要在 moon 里加策略，
  也不要在策略里复制撮合/账户/成本逻辑。
- **回测与实盘共用内核**：源码分为 `core/`（共享类型/工具）、`backtest/`（回测引擎/
  TDFeed）、`live/`（实盘引擎及 ctp/history/runner 适配器）；根包 `moon` 是公共门面
  （类型别名 + `moon.Run`/`moon.RunPortfolio`/`moon.NewLive` 入口），策略只 import
  `github.com/ztrade/moon`，回测与实盘使用同一份 `moon.Strategy`/`moon.Context`。
- **实盘不是回测撮合**：委托发往真实 `Broker`，止损/止盈由引擎本地盯 tick
  触发后按对手价超价发限价平仓单并追价；持仓/资金以柜台回报为准。
- as-of 由 `Context` 的类型保证：策略只能通过 `History(n)` 看已收盘数据。
  不要绕过它去读 `Config.Bars` 或全量历史。

## 实盘模式（CTP）

实盘复用同一个 `Strategy` 与 `Context`（`History/HistoryOf/Tick/Position/
PositionOf/Equity/Enter/EnterLimit/ExitPart/ExitAll/Cancel/SetStops/Log/Signal`）。

### 作为库嵌入盯盘/交易程序

```go
feed := ctp.NewFeed(ctpCfg, ctpSymbols)   // moon/live/ctp
br := ctp.NewBroker(ctpCfg, ctpSymbols)
eng, err := moon.NewLive(strat, moon.LiveConfig{
    Symbols: []moon.LiveSymbol{{
        Key: "rb", Symbol: "rb2605", Exchange: "SHFE",
        Spec: rbSpec, Contract: "rb2605",
        TickSize: 10, // moon 每手名义价量纲 = 原始 tick × Spec.Mult
    }},
    Feed: feed, Broker: br,
    BarSeconds: 60, InitEquity: 100000, RiskMoney: 1000, MaxLots: 0,
    Risk: moon.LiveRisk{MaxOrderQty: 5, MaxDailyLossPct: 0.02,
        StopSlipTicks: 3, StopChaseMs: 500, StopChaseMax: 10},
})
eng.Start(ctx)
```

- 盯盘/告警只读 `eng.Snapshot()` 或消费 `eng.Events()`（通道满会丢弃，不能阻塞交易循环）；
  策略 `c.Signal(...)` 会出现在快照 `Signals` 与事件流里。
- 手动干预：`PlaceManualOrder` / `ManualTrade` / `CancelOrder` / `FlattenAll` /
  `SetStops` / `SetReduceOnly` / `TriggerRiskStop` / `ResetRisk` / `SetStrategyEnabled`。
- `ReadOnly: true` 只跑行情与策略回调，拒绝任何下单。
- `LiveConfig.History`（`moon.HistorySource`）可在启动前注入历史 bar 预热。
- `Start` 会等初始持仓/资金对账完成才启动行情/策略：未实现 `moon.SyncBroker`
  的柜台也必须先推送 `EventPositions` 与 `EventAccount`；`SyncBroker`（CTP 已实现）
  还要求 `Synced()` 关闭。`SyncTimeout` 默认 30s，超时拒绝启动；启动失败会复位
  状态以便同一引擎重试，对账超时不会关闭柜台连接。
- `LiveConfig.StatePath` 持久化本地持仓簿、保护性止损/止盈与策略状态；策略实现
  `moon.StatefulStrategy`（`SaveState` / `LoadState`）时，内部状态也随重启恢复，
  持仓已平则丢弃旧保护价。未配置时启动日志告警。

### 无界面独立运行

```go
package main

import (
    liverunner "github.com/ztrade/moon/live/runner"
    _ "example.com/mystrat"
)

func main() { liverunner.Main() }
```

```bash
/tmp/moonlive -config moon-live.json
/tmp/moonlive -config moon-live.json -readonly -verbose
```

配置模板见仓库 `moon-live.example.json`；`history_url` 可配置 HTTP 历史 K 线预热
（`live/history.NewHTTP`，返回原始报价会按乘数换算）；`state_file` 默认
`moon-live-state.json` 保存重启恢复所需的保护价与策略状态；`sync_timeout_seconds` 默认 30。`symbols[].tick_size` 填交易所原始
最小变动价位，runner 会按品种乘数换算；`risk` 字段名见示例。`live/ctp` 需要
cgo/g++ 与 CTP Linux64 动态库，`go env -w CGO_LDFLAGS_ALLOW='-l:.*'`，运行时
设置 `LD_LIBRARY_PATH`（与 supermoon 相同）。

实盘语义要点：

- 价格量纲仍是每手名义价；CTP 适配器在边界按 `Symbol.Multiplier` 与原始报价互转。
- 本地保护性止损/止盈按 `StopSlipTicks` 超价报限价平仓；未成交按
  `StopChaseMs/StopChaseMax/StopChaseMaxSlipTicks` 撤单追价。
- 上期所/能源中心平仓按持仓今昨仓自动拆平今/平昨。
- 风控：日内亏损/单笔亏损/单笔手数/持仓上限/偏离价/只减仓/止损冷却/单日止损停跑；
  风控触发后停策略、撤活动委托并平仓。
- **实盘只管理配置的合约**：账户里未在 `Symbols` 配置的持仓不会被引擎平掉。
- 柜台查询的当日历史成交只补录历史，不会重复改持仓/资金；实时成交走 `EventFill`。
- 行情源实现 `FeedEventSource`（CTP 已实现）时，异步订阅被拒会进入 `FeedIssues`
  和 `FeedIssue/FeedResolved` 事件；引擎按 `FeedRetryDelay` 自动重试、失败期间禁止
  该合约开仓，持续超过 `FeedFailureTimeout` 且有持仓时停止策略并触发风控平仓。
- `StatusFeed` 报告断线时进入 `FeedOutage`：暂停策略、禁止非风控下单；非风控下单
  按 `MaxTickAge` 拒绝过期缓存报价。订阅失败/断线/单合约 `lastTickAt` 过期
  （`Kind=stale`）的超时风控都只在对应品种交易时段内计时，午休/收盘/夜盘结束/
  周末不累计且开盘后重新获得 `FeedFailureTimeout` 宽限，不会误平跨时段持仓；
  风控/全平登记 `ForceChase` 待平仓链，行情恢复后自动报单追价。

## 新增一个策略

在策略 module 里：

1. 新建 `xxx.go`（`package mystrat` 或自己的策略包）。
2. 实现 `moon.Strategy` 的 5 个方法：`Name / ParamSpec / Init / OnTick / OnBar`。
3. `init()` 里注册：`moon.Register("xxx", func() moon.Strategy { return &Xxx{} })`。
4. 执行器通常已经存在，无需改动：

```go
package main

import (
	"github.com/ztrade/moon/runner"

	_ "example.com/mystrat"
)

func main() { runner.Main() }
```

5. 编译并验证：

```bash
go build -o /tmp/bt ./cmd/bt
/tmp/bt -list
/tmp/bt -strategy xxx -symbol ap -start 2026-08-01 -end 2026-11-01
```

## 最小策略模板

```go
package mystrat

import "github.com/ztrade/moon"

type Demo struct {
	n int
}

func (s *Demo) Name() string { return "demo" }

func (s *Demo) ParamSpec() []moon.ParamDef {
	return []moon.ParamDef{
		{Name: "n", Desc: "回看根数", Default: 20},
		{Name: "tpFrac", Desc: "止盈平仓比例（1=全平）", Default: 0.5},
	}
}

func (s *Demo) Init(p moon.Params) error {
	s.n = p.I("n")
	return nil
}

func (s *Demo) OnTick(c moon.Context) {}

func (s *Demo) OnBar(c moon.Context) {
	bars := c.History(s.n)
	if len(bars) < s.n || !c.Position().IsZero() {
		return
	}
	px := bars[len(bars)-1].Close
	_, _ = c.Enter(1, px*0.99, px*1.02)
}

func init() { moon.Register("demo", func() moon.Strategy { return &Demo{} }) }
```

要点：

- 只用 bar 的策略把 `OnTick` 写成空方法即可；引擎仍逐 tick 回调，不做跳过优化。
- `tpFrac` 是框架约定参数名：runner 把它写进 `Config.TargetFrac`，
  控制命中止盈时平仓的比例（止损永远全平）。策略自己的 `ParamSpec` 里写上它，
  才能被默认值补齐。
- 参数缺失时由 `FillDefaults` 用 `ParamSpec` 的 `Default` 补齐，
  `-param '{"n":30}'` 覆盖。

## 多品种组合策略

同一个 `Strategy` 接口也用于组合回测。`OnTick/OnBar` 会按品种分别回调，
用 `c.Symbol()` 区分：

```go
func (s *Spread) OnBar(c moon.Context) {
    switch c.Symbol() {
    case "ap":
        h := c.History(20)                 // 当前品种
        _ = h
    case "eb":
        if c.PositionOf("ap").IsZero() {   // 看其它品种的净头寸
            return
        }
        ap := c.HistoryOf("ap", 20)        // 其它品种已收盘 bar（as-of）
        _ = ap
    }
}
```

组合语义：

- `Init` 只调用一次；品种全集在第一次回调时用 `c.Symbols()` 取（或直接按
  `c.Symbol()` 懒初始化自己的状态）。
- **共享账户**：现金、手续费、保证金占用是全局的，一个品种占用的保证金
  会压缩其它品种的可开手数。
- 事件按时间全局排序；同一时刻先收所有 bar 再统一回调 `OnBar`，
  所以跨品种 `HistoryOf` 能看到彼此同一时刻刚收盘的 bar。
- 每个品种独立持仓簿与委托队列；`Position()`/`ExitAll()`/`SetStops()` 只作用于
  当前品种，跨品种用 `PositionOf`/`HistoryOf`。
- 收尾对每个品种各自强平，`Trade.Symbol` 标明来源。
- 引擎仍不做「同链一仓」「并发品种上限」这类组合风控，策略自己判断。
- 组合不做跨品种对冲保证金优惠（保证金逐品种全额相加）。

runner 直接支持：

```bash
/tmp/bt -strategy spread -symbols ap,eb -start 2026-08-01 -end 2026-11-01
```

走 `-symbols` 时（即使只给一个品种），`-json` 报告会额外输出 `symbols`、
`bar_cache_by_symbol`、`per_symbol`（分品种 R/净收益/成本）。

## 回测命令与常用参数

```bash
/tmp/bt -strategy demo -symbol ap -start 2026-08-01 -end 2026-11-01

# 多品种组合：一个账户共享资金/保证金
/tmp/bt -strategy demo -symbols ap,eb,pp -start 2026-08-01 -end 2026-11-01

# 参数覆盖 + 半仓止盈
/tmp/bt -strategy demo -symbol ap -param '{"n":30,"tpFrac":0.5}'

# 结果机读：JSON 打到 stdout / 另存文件 / 逐笔 CSV
/tmp/bt ... -json
/tmp/bt ... -report-json out.json
/tmp/bt ... -out trades.csv

# 费率敏感性：把滑点折进成本
/tmp/bt ... -fee-mult 1.5
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `-strategy` | — | 策略名；`-list` 查看已注册策略 |
| `-symbol` | — | 单品种代码（小写，如 `ap`、`eb`） |
| `-symbols` | — | 组合回测（逗号分隔，如 `ap,eb,pp`，可只给一个）；与 `-symbol` 二选一，共享账户 |
| `-start` / `-end` | `2023-01-01` / `2026-11-01` | 起止日期，**`-end` 不含当日** |
| `-tf` | `30` | 合成周期（分钟，`1`=1m） |
| `-param` | `{}` | 策略参数 JSON |
| `-equity` | `100000` | 初始权益 |
| `-risk` | `1000` | 单笔风险预算（元），决定手数 |
| `-maxlots` | `0` | 手数上限，0=不限 |
| `-margin-cap` | `40` | 保证金占用上限（占权益 %） |
| `-flat-before` | `30` | 时段结束前多少分钟强制平仓 |
| `-fee-mult` | `1` | 费率倍数（1.5 模拟加收/滑点） |
| `-tag` | 自动指纹 | 多臂合并统计的标签 |
| `-spec` | 内置表 | 品种参数 JSON（乘数/保证金/手续费） |
| `-contract` | 空 | 具体合约（如 `fu2607`）；给了才启用按合约/月份费率 |
| `-roll-file` | 空 | 单品种换月表 JSON（本地冻结，回测不联网） |
| `-roll-dir` | 空 | 组合回测换月表目录（`<symbol>.json`） |
| `-roll-mode` | `flat` | 换月处理：`flat` 换月前强平 / `transfer` 自动移仓 / `none` 关闭 |
| `-roll-adjust` | `diff` | 策略历史连续复权：`diff` / `ratio` / `none` |
| `-roll-sync` | `false` | 生成/刷新换月表后退出（配 `-roll-file/-roll-dir`） |
| `-roll-url` | 空 | ctpmonitor HTTP 地址（如 `http://127.0.0.1:8000`），`-roll-sync` 优先调 `/rolls` |
| `-roll-source` | `auto` | `auto`（有 roll-url 优先 ctpmonitor，失败回退 TDengine）/ `ctpmonitor` / `tdengine` |
| `-roll-rule` | `oi_lead_2d` | TDengine 推导规则：`oi_lead_2d` / `volume_lead_2d` 等 |
| `-cache` | `~/.cache/moon` | 合成 bar 本地缓存；`""` 禁用 |
| `-td-url` / `-td-user` / `-td-pass` | `ws://127.0.0.1:6041` / `root` / `taosdata` | TDengine WebSocket（taosWS） |
| `-json` / `-report-json` / `-out` | — | stdout JSON / JSON 文件 / 逐笔 CSV |
| `-verbose` | `false` | 打印策略 `Log` |
| `-dump-spec` | — | 导出当前品种参数 JSON 模板 |

数据只有一条来源：TDengine `ctp` 库的 tick。bar 由 tick 现合成，撮合也用同一批
tick，所以运行前必须有可访问的 TDengine（或用自定义 `TickFeed` 直接调 `moon.Run`）。

## API 速查

| 入口 | 用途 |
|---|---|
| `moon.Register` / `moon.New` / `moon.Names` | 策略注册与查找 |
| `moon.FillDefaults` | 用 `ParamSpec` 补齐参数默认值 |
| `moon.Run(strategy, Config)` | 单品种回测，返回 `*Result` |
| `moon.RunPortfolio(strategy, PortfolioConfig)` | 多品种组合回测（共享账户），返回 `*Result` |
| `moon.NewLive(strategy, LiveConfig)` | 实盘引擎（同一 `Strategy`；行情/交易通道注入） |
| `live/ctp.NewFeed / NewBroker` | CTP MD/TD 适配器（每手名义价换算） |
| `live/runner.Main` | 无界面实盘执行器 |
| `Context.History(n)` | 当前品种最近 n 根已收盘 bar（返回副本） |
| `Context.HistoryOf(symbol, n)` | 指定品种最近 n 根已收盘 bar（as-of，跨品种比较用） |
| `Context.Symbol() / Symbols()` | 当前回调品种 / 本次回测品种全集 |
| `Context.Tick()` | 当前 tick（仅 `OnTick` 非 nil，含 5 档盘口） |
| `Context.Enter / EnterLimit` | 当前品种市价 / 限价开仓（必须给 stop） |
| `Context.ExitPart / ExitAll` | 当前品种部分 / 全部平仓 |
| `Context.SetStops(stop, target)` | 修改当前品种持仓止损止盈；传 0 表示取消 |
| `Context.Signal(format, args...)` | 产生盯盘信号（实盘进事件流/快照；回测 Verbose 打印） |
| `Context.Cancel / CancelAll` | 按 ID 撤销（可跨品种）/ 撤销当前品种全部未成交委托 |
| `Context.Position / PositionOf / Equity / Now / Log` | 当前品种持仓 / 指定品种持仓 / 组合权益 / 时间 / 日志 |
| `moon.AggregateTicks(ticks, periodSec)` | tick 合成 bar |
| `TDFeed.BarsCached / BarsFromTicks` | 从 TDengine 合成 bar（带/不带缓存） |
| `moon.CalcStats(moon.RS(trades))` | 按回合聚合的 R 统计 |
| `moon.NetPerRisk / SplitHalf / MaxDrawdown` | 扣费收益 / 前后半 / 回撤 |

完整字段与语义见 `references/api.md`，完整策略示例见 `references/examples.md`。

## 务必遵守的语义

1. **决策与成交分离**：每个 tick 先撮合挂单、判止损/止盈/强平，再回调 `OnTick`；
   bar 收盘后采样权益、再回调 `OnBar`。`OnTick` 下的单由**下一个 tick**成交；
   `OnBar` 下的单由**下一根 bar 的第一条 tick**成交。不能当笔成交。
2. **OnTick 看不到正在形成的 bar**：`History(n)` 右端是上一根已收盘 bar；
   `Tick()` 才给当前行情。`OnBar` 里 `Tick()` 为 nil，`History` 含刚收盘那根。
3. **开仓必须有止损**：`stop > 0`，且多头 `stop < 参考价`、空头 `stop > 参考价`；
   `target=0` 表示不设止盈，非 0 时方向也必须正确。写反会在下单时返回 error。
4. **仓位数由引擎按风险与保证金算**：
   `lots = min(floor(RiskMoney/|入场价-止损价|), floor(权益×MarginCapPct%/每手保证金), MaxLots)`，
   取整后不足 1 手则拒开。`Result.Rejected` 计这类拒绝。
5. **引擎不限制持仓笔数**：同向再下单是加仓，反向是锁仓；不会自动只持一仓。
   需要“只持一仓”必须在策略里判断 `c.Position().IsZero()`。
   `Position()` 是**净头寸**，多空同时持有只显示净额。
6. **止损/止盈由引擎代持**：同一 tick 双触发先记止损；跳空按更差价格；
   止盈按 target 价成交（限价语义）。实盘没有交易所条件单，回测止损价偏乐观。
7. **强平窗口**：`FlatBefore>0` 时段结束前强平（`ExitFlat`）；
   强平窗口与开盘禁区会丢弃新开仓委托并记 warning。
8. **`SetStops(0,0)` 是取消止损止盈**，不是“保持不变”。
9. **价格量纲是每手名义价**：`PnL = Δprice × lots`，乘数只在 `TDFeed` 读 tick 时
   乘一次。策略里不要再乘乘数，否则 ATR、止损距离、手数全部差 N 倍。
10. **spec 是会变的业务数据**：内置 10 个品种，用 `-spec` 覆盖；只有传 `-contract`
    才启用按合约/月份分化的费率。主连回测不传 `contract` 时，月份费率不生效。
    三个费率字段都必须填，`0` 表示免费（但不能三个全 0）。
    **换月回测**：用 `-roll-sync` 生成 `rolls/<symbol>.json`（配置 `-roll-url` 时
    优先调 ctpmonitor `GET /rolls`，否则/失败回退 TDengine 逐合约推导），回测时用
    `-roll-file`/`-roll-dir` 读取；默认 `-roll-mode flat` 在换月前按旧合约最后行情
    平仓（`ExitRoll`），`transfer` 自动移仓并计真实换月成本；`-roll-adjust diff`
    只调整 `History/HistoryOf` 副本使指标连续，成交/止损/权益仍用真实合约价。
    换月表 hash 进 Tag/缓存/报告，覆盖不足直接报错；实盘仍只交易具体合约，不自动换月。
11. **没有 tick 的 bar 只能兜底**：引擎用 bar 的 OHLC 判出场并记 warning。
    这种区间结论不可信，不要用它下结论。
12. **组合回测是一个账户**：`-symbols` / `RunPortfolio` 共享资金与保证金；
    脚本循环跑多次 `-symbol` 仍是 N 个独立账户，不能当成组合结果。
    组合级风控（同链一仓、并发上限、对冲保证金）由策略或后续账户层负责。
13. **结果可复现**：相同输入必须逐笔一致。多臂合并统计时每个臂必须不同 `Tag`；
    runner 默认按策略名+参数等输入生成指纹，显式 `-tag` 可覆盖。

## 结果怎么读

- `moon.CalcStats(moon.RS(trades))` 得到的是**毛 R**（未扣费）：看 `MeanR / MedianR /
  WinRate / TStat / SumR`。`|t| < 2` 基本等于看不出差异，不要据此宣称有效。
- 扣费后看 `moon.NetPerRisk(trades)`（净利 ÷ 总风险额，与权益同号），
  不要用“每笔净 R 的简单平均”——每笔风险额可能差数倍，简单平均会得出与权益相反的方向。
- 稳定性看 `SplitHalf` 前后半是否同号；不同号说明结论不稳。
- 看成本占比：手续费 / 毛利；`-fee-mult 1.5` 做敏感性。
- 看 `Rejected`、`Warnings`、数据是否命中缓存（`-json` 的 `bar_from_cache`）。
- 验收口径：同一区间重复回测结果逐位一致；框架自身 `go test ./...` 必须全绿。

## 输出规则（给编码 Agent）

生成策略时：

1. 给出完整 `.go` 文件（含 `init()` 注册），不要只给片段。
2. 5 个接口方法都要实现；纯 bar 策略把 `OnTick` 写成空方法。
3. 解释每个参数的含义与默认值；需要止盈比例时使用 `tpFrac`。
4. 至少给一条 `go build` 和一条可直接执行的 `bt` 回测命令；单品种用 `-symbol`，
   组合用 `-symbols`。不要编造 runner 不存在的参数（例如 `-fill`）。
5. 只使用 `Context` 暴露的数据与下单方法；不要访问未来数据。
6. 用户要实盘/自动交易时：可给 `moon.LiveConfig` + `live/ctp`/`live/runner` 装配
   示例，并明确提示本地止损追价、合约范围、cgo/动态库要求与回测滑点差异；
   不要让策略直接调用 CTP API，也不要绕过 `Context` 下单。

解释结果时：优先建议 `-json` / `-report-json` / `-out` 做机读，再按上面的口径
报告毛 R、净收益/风险、前后半、成本占比与已知局限。

## 参考

- `references/api.md` —— Strategy / Context / Config / Spec / 数据源 / 统计的完整字段与语义
- `references/examples.md` —— bar 策略、tick 策略、参数扫描、组合回测的完整示例
- 仓库设计：`doc/design.md`；用法总览：`README.md`
