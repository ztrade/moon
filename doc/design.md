# moon 设计说明

面向国内商品期货的交易内核。本文说明**它是什么**、**为什么这样设计**、**边界在哪**。

---

## 1. 定位

| 是 | 不是 |
|---|---|
| 逐 bar 推进的 **as-of** 回测，结构上不允许未来函数 | 高频/做市系统 |
| 期货特有成本：逐品种保证金、手续费、平今、交易分钟 | 组合级资金分配优化（已支持共享账户，不做风险预算优化） |
| tick 级撮合：用真实盘口价成交 | 盘口排队/毫秒抢单 |
| 回测与实盘**共用同一份策略代码** | 图形界面 |
| 核心逻辑能在 `go test` 里毫秒级验证 | 兼容任何第三方插件 ABI |

仓库边界：**本仓库只有框架，没有策略**。策略在独立 module（例如
`example.com/mystrat`），依赖方向单向：

```
cmd/bt (策略仓库)  →  mystrat (策略仓库)  →  moon (本仓库)
```

框架永不 import 策略，因此 API 可以冻结，加策略不必动框架。

---

## 2. as-of：靠类型系统，不靠自律

这是整个库唯一不可妥协的设计。

```go
type Context interface {
    History(n int) []Bar             // 右端恒为「当前品种已收盘 bar」
    HistoryOf(symbol string, n int) []Bar // 其它品种，同样是 as-of
    Symbol() string                  // 当前回调属于哪个品种
    Symbols() []string               // 本次回测的品种全集
    Now() int64
    Position() Position              // 当前品种
    PositionOf(symbol string) Position // 其它品种
    Equity() float64                 // 组合总权益（单品种时即账户权益）
    Enter(dir int, stop, target float64) (int64, error)
    EnterLimit(dir int, limit, stop, target float64) (int64, error)
    ExitPart(frac float64) (int64, error)
    ExitAll() (int64, error)
    Cancel(id int64) error
    CancelAll() int
    SetStops(stop, target float64)
    Log(format string, args ...any)
}
```

**没有** `AllBars()`、**没有** `BarsAfter(t)`、**不暴露底层切片**。
`History(n)`/`HistoryOf` 返回副本，右端恒为「当前已收盘 bar」，n 超界自动截断。
组合回测里 `HistoryOf` 的右端是该品种截至**当前事件时刻**最后一根已收盘 bar：
同一时刻的 bar 收盘会先全部落定、再统一回调 `OnBar`，所以跨品种可以看到彼此
同一时刻刚收盘的 bar；更晚或正在形成的 bar 一律不可见。

为什么这么较真：同一套 30m 分型规则，在能一次拿到全历史的研究脚本上算出
**+0.15~0.23R**，换成严格 as-of 推进后是 **0.000**。差别不在规则，在能不能偷看未来。
把约束做进类型里，比写十行注释管用——**想作弊得先改库的 API**。

`TestAsofTruncationInvariance` 是这条设计的守门测试：用前一半数据跑，
与用全量数据跑但只取前一半时间的成交，必须逐笔一致。

---

## 3. 数据链路：tick 单一来源

### 3.1 来源

回测数据只有一条来源：**TDengine `ctp` 库的 `market` 超级表**，即
ctpmonitor（`github.com/ztrade/ctpmonitor`）采集入库的 CTP 行情快照。
子表命名 `t_<code>_____<16位hex>`（如 AP 主连 `t_ap_____7f716a7fa417a2e9`），
`TDFeed` 构造时自动解析。启用换月表（`NewTDFeedWithRoll`）时不再读主连子表，
而是按换月表分段解析真实合约子表 `t_<contract>_<16位hex>`（如 `t_ap701_...`），
给 `Tick/Bar` 打 `Contract` 并按 `Spec.Effective(contract)` 换算乘数；bar 缓存
文件名附换月表 hash、格式 v5 保留 `Contract`。换月映射由 `-roll-sync` 从逐合约
日度 OI/成交量生成并冻结成本地 JSON，回测只读本地文件。

bar **不是**外部表，而是从同一批 tick 现合成。这样 bar 与撮合用到的 tick
出自同一批原始数据，回测结果里不会混入两个数据源的差异。

### 3.2 合成口径：`AggregateTicks`

```go
bars := moon.AggregateTicks(ticks, 1800)          // 纯函数：period=60 得 1m，1800 得 30m
bars, err := feed.BarsFromTicks(from, to, 1800)       // 直连 TDengine 并分段拉取
bars, _, err := feed.BarsCached(dir, sym, from, to, 1800) // 带本地缓存
```

五条口径，逐条有测试（`aggregate_tick_test.go`）：

1. **只有累计 `Volume` 增加的 tick 才算成交**，才参与 OHLC；无成交快照跳过，
   否则分钟边界的残值会变成下一根的开盘价。
2. **成交量增量归属到「后一笔 tick 所在的 bar」**：新 bar 的第一条 tick 会把它与
   上一笔 tick 之间的成交量计入本 bar。两笔快照跨着 bar 边界时无法按时间切分，
   与 ctpmonitor 口径一致（它同样把增量记到当前 tick 的分钟）。
3. **全局第一条 tick、以及 `TradingDay` 变化后的第一条，只作累计量基准**（inc=0）。
   否则「整夜累计量」会灌进开盘第一根，造出量级差几万倍的假 bar。
4. **负增量一律按 0**，不用累计值填补（断采/重启都会造成负增量）。
5. **整周期无成交不产 bar**，不补空 bar。
6. 分段边界对齐到 30 天整数倍（UTC 零点 = 北京 08:00 盘前死区），不会劈开 bar。

因为缺口处本来就没有 tick，桶内自然只含有效成交——**不需要额外的「遇缺口切分」逻辑**，
午休和隔夜不会被跨过去。

### 3.3 三处必须处理的数据口径

**数据质量不在本库职责内。** 缺口、补数、异常快照属于采集入库侧要解决的；
回测框架读到的 tick 什么样就什么样。在本库再做一遍过滤，只会把数据问题藏进回测逻辑里。
唯一的兜底是：盘口价缺失（买一/卖一为 0）时退回最新价成交。

| 口径 | 事实 | 处理 |
|---|---|---|
| **价格量纲** | `ctp.market` 存**原始报价**（元/吨、元/桶） | `TDFeed` 读入时乘 `spec.Mult`，全库统一为每手名义价（见 §4） |
| **时间戳** | CTP 是约 500ms 快照；郑商所同秒两笔在采集侧按 +500ms 顺延；`to_unixtimestamp` 返回**毫秒** | 转秒并保留小数；`FlatWindow`/`TradingDay` 按秒判定 |
| **非交易时段静态快照** | 03:00–08:50 每合约每天 1–2 条，`volume` 不增 | 合成时按「无成交」跳过；撮合时价格不变，不会误触止损 |

### 3.4 缓存与性能

单品种 3.8 年约 1800 万条 tick，每次回测都重合成不现实。

| 方式 | 单品种 3.8 年 | 说明 |
|---|---:|---|
| 逐月拉 tick 现场合成 | **66 秒** | 只取 6 个必要字段，砍掉盘口量/持仓量等 |
| 命中本地 bar 缓存 | **28 秒** | `~/.cache/moon/*.csv`（约 324KB/品种）；余额是策略侧 O(n²) 结构重算 |

缓存 key 含合成口径版本（`barsCacheVersion`），合成逻辑一改旧缓存自动失效，
避免拿错口径的 bar 下结论。写入用「临时文件 + rename」，中断不留半截文件。

组合回测里每个品种各有一份 `TDFeed`：批量合成后调用 `Reset` 释放区间末尾的
日缓存（合成窗口的位置与随后从区间起点开始的逐 bar 撮合不匹配），并用
`SetCacheWindow(2,2)` 把预取/保留天数调小，避免 N 个品种各驻留十余天 tick。

---

## 4. 价格量纲：全库统一「每手名义价」

所有价格按 per-lot notional 解释，于是：

```
PnL    = Δprice × 手数              （元）
名义    = price × 手数
保证金  = price × 手数 × MarginRate/100
```

**不再乘乘数。** 乘数只出现在「原始报价 → 每手价」这一处换算（`Spec.Mult`），
且只在 `TDFeed` 读 tick 时发生一次。

把这条搞错的后果很实在：按原始报价当每手价算，ATR 会小 N 倍（EB 5 倍、AP 10 倍），
手数闸门全部误判。

---

## 5. 撮合与记账

### 5.1 时序

每根 bar 依次做三件事：

```
1. execPending      —— 用本根第一条 tick 的盘口（或开盘价）执行上一根收盘时下的委托
2. tickExits/checkExits —— 判定止损/止盈/强平
3. OnBar(strategy)  —— 通知策略，策略只能看到 <= 本根
```

所以「信号在 bar k 收盘，成交在 bar k+1 开盘」，与实盘的决策-执行关系一致。

**稀疏 bar 之间的空窗也逐笔消费**：bar 由 tick 现合成，只有「有成交量」的时段
才会产出 bar。首根 bar 之前、两根 bar 之间、末根 bar 窗口之后都可能隔着几分钟
到几小时的**无成交行情**——那些 tick 不参与 OHLC，但价格与盘口仍在变。引擎通过
`Config.From/To` 拿到回测区间起止，把这三类空窗里的行情逐笔喂进同一条撮合路径
（挂单成交、止损/止盈、OnTick 都照常），空窗 tick 不算作相邻 bar「收到过行情」——
bar 自身无 tick 时 High/Low 兜底仍生效。所有 tick 查询（bar 窗口与空窗）都裁剪到
`[From, To)`：区间边界落在 bar 中间时，首根 bar 不处理 From 之前的行情、末根 bar
不处理 To 之后的行情。结束强平按区间内最后一笔行情**的盘口**成交（逐档吃单，
不按最新价兜底——那会低估点差与盘口冲击），成交时刻记区间终点；平今/平昨按
结束时的交易日判——尾段行情若已跨入下一交易日，持仓按隔夜平仓计平昨，而不是
回落末根 bar 的交易日。日收益同理按日切开：尾段每跨一次交易日就记一次跨日权益
采样，逐日结算末根 bar 所属日、每个中间交易日与最终日——连续跨多个交易日时
中间日的收益不会丢，日收益序列与由此推导的风险指标不被污染。
空窗回调里 `Context.Now()` 返回该 tick 所属空窗窗口的起点（恒不晚于行情时刻），
不会把相邻 bar 的起点（未来时间）暴露给策略。

### 5.2 成交判定：只有一条规则

**入场**：本根第一条 tick 的盘口——买入取卖一、卖出取买一。
**出场**：逐 tick 判穿价，止损/止盈都按触发那一刻的盘口成交。

没有「成交模型」可选。有 tick 数据就用 tick 判成交，这是唯一诚实的做法；
把它做成一个可选参数（次根开盘/收盘）只会让人选到明知更差的假设。

**bar 级判定只作为兜底**：当某个时段完全没有 tick（数据缺口、或单测环境）时，
才回落到 bar 的 OHLC 判穿价、按 `min/max(open, stop)` 成交。
实测这个兜底假设系统性偏乐观——AP 主连 20 个交易日、262 笔双向样本中，
bar 级成交价比 tick 真实盘口成交平均好 **1.21 点 ≈ 0.084R**，
78% 的止损被高估、p90 差 2.5 点、多空对称。所以它不能用来下结论，
只能说明「这时段没数据、结论不可信」。

### 5.2.1 策略能看到 tick 吗

能，但是**可选**的：

能。`Strategy` 有两个一等回调，都在接口里：

| 回调 | 调用时机 | 用途 |
|---|---|---|
| `OnTick(c)` | 每个 tick | 盘口失衡、大单跟随、瞬时突破 |
| `OnBar(c)` | 每根 bar 收盘 | 分型、中枢、均线 |

同一根 bar 内先逐 tick 调 `OnTick`，收盘后调 `OnBar`。

为什么两个都给：多数策略的决策频率就是 bar 频率，逼它们处理每一笔 tick 只会把代码写复杂；
但既然数据源与撮合都是 tick，「决策更细」必须可行。所以两者都放在接口里，
只用 bar 的策略把 `OnTick` 写成空方法即可。

**不做 NeedTick 之类的跳过优化**：每笔行情一律回调 `OnTick`。
一次空函数调用对编译型语言的开销可以忽略，而"在某些状态下不回调"会让
as-of 语义与出场判定变得依赖内部状态——省下的时间远不如引入的心智负担值钱。

**as-of 在 tick 级同样成立**：`OnTick` 里 `c.Tick()` 只给当前这一笔，
`c.History(n)` 不含正在形成的那根 bar；下的单由**下一个 tick** 的盘口成交，
不能当笔成交（那等于用同一笔行情既决策又成交）。

### 5.3 悲观优先

同一时刻同时触及止损与止盈时，**先记止损**。这是唯一诚实的做法——
bar 内部无法知道谁先发生。

跳空穿价按更差的价格成交：多头止损 `min(open, stop)`，空头止损 `max(open, stop)`。

### 5.4 部分平仓

`Config.TargetFrac` 控制命中止盈时平掉的比例（0.5 = 半仓止盈），止损永远全平。

平仓记账由本库自己完成（开仓时一次性算保证金，不冻结订单资金），
所以反复半仓止盈不会耗尽可用资金，也不会中止回测。

### 5.5 手数

```
lots = min( floor(RiskMoney / |入场价 − 止损价|),
            floor(权益 × MarginCapPct% / 每手保证金),
            MaxLots )
```

两个上限取小：风险预算与保证金占用。任何一项算不出 ≥1 手就不开仓。

### 5.6 多品种组合（共享账户）

`RunPortfolio` 把「一个账户、一份策略实例、多个品种」放进同一个事件循环：

- **账户共享**：现金、手续费、权益、保证金占用、手数闸门都是全局的。
  一个品种占用的保证金会直接压缩其它品种的可开手数。
  「脚本循环跑 N 次单品种」是 N 个独立账户，不是组合——这是两者的分界。
- **事件全局排序**：同一时刻先处理所有 bar 收盘（先推进全部品种的状态与
  权益采样），再统一回调各品种的 `OnBar`；之后才处理该时刻的 tick。
  同一时刻的多笔 tick 按品种代码排序。时间戳相同时 bar 收盘优先于 tick。
  bar 的收盘事件时间是**窗口终点**，而不是单品种引擎里的「最后一笔 tick 之后」，
  这样其它品种仍在本窗口内的 tick 会先被消费，跨品种的先后关系确定且不泄漏未来。
- **逐品种持仓簿**：引擎仍不限制持仓笔数；加仓、锁仓、只持一仓都由策略决定。
  `PositionOf` 看其它品种，`Trade.Symbol` 记录来源，`OpenID` 在组合内唯一。
- **手数**：风险预算与 `MaxLots` 按单笔；保证金上限按**全组合已占用**扣减，
  每手保证金用「拟成交价 × 该品种保证金率」，其它品种按各自最新价估值。
- **交易日**：开仓归属与平今/平昨按**该品种自己**的 `TradingDay` 判断，
  不会被其它品种的事件覆盖。组合日收益另用一条**单调递增**的日轴：
  取各事件 `TradingDay` 的运行最大值，低于日轴的事件不回拨；日收益再按
  交易日全局归并（同一交易日只取最后一条），避免股指/商品日历交错时
  把同一交易日拆成多段。
- **收尾**：每个品种按自己的最后一笔行情（无行情回落末根收盘）强平，
  再记最终权益；强平的手续费也按各品种自己的交易日判平今/平昨。

组合回测不做跨品种对冲保证金优惠、不做组合级风控规则（如「同链一仓」），
这些属于策略或后续的账户层扩展。

---

## 6. 账户与成本

### 6.1 费率存在哪里

品种参数（乘数、保证金率、三个手续费）存在**外部 JSON**，不存在代码里：

```bash
bt -spec specs/specs.json -strategy ...      # 加载
bt -dump-spec > specs/specs.json             # 导出内置表作为模板
```

理由：费率是**会变的业务数据**（交易所调费、换期货公司、保证金随时调整）。
写死在框架里意味着费率一变就要改框架、重编译，框架就永远冻结不了。
`Spec.Validate()` 会拦住会让回测静默失真的配置（mult/marginRate 非正、三费全 0）。

**不同期货公司不同费率**：每家一份 JSON，用 `-spec` 切换即可，不碰代码。
本仓库的 `specs/` 只是模板；实盘应按自己账户的实际标准维护。

### 6.2 费率分化：按合约/月份

真实费率表不是「一个品种一套」——手续费按合约月份分化、保证金按具体合约调整。
`Spec.Rules` 表达这类特例，匹配优先级 **具体合约 > 按月份 > 无条件**：

```json
{"code":"fu","mult":10,"marginRate":22,
 "feeOpen":0.1,"feeClose":0.1,"feeToday":0,"feeByMoney":true,
 "rules":[
   {"contracts":["fu2607"], "feeOpen":1, "feeClose":1, "feeToday":3},
   {"months":[1,5,9],       "feeOpen":0.5,"feeClose":0.5,"feeToday":0}
 ]}
```

覆盖字段一律用**指针**：`null`/省略表示沿用默认，`0` 表示真的免费。
这条设计直接来自平今 bug 的教训——用数值 0 兼作「未配置」的哨兵一定会出事。

`-contract fu2607` 启用按合约匹配。**用主力连续回测时留空**，此时只剩默认档，
按月份分化的费率不生效，这是已知偏差（见 §8）。


- **保证金**：逐品种 `MarginRate`（公司 D1，已含加收），按开仓价 × 手数计。
- **手续费**：逐品种 `FeeOpen/FeeClose/FeeToday`，支持「元/手」与「成交额万分之 X」
  两种口径（`FeeByMoney`），平今单独计费。
- 费率来源是客户经理版「交易手续费（原文）」，即**交易所公布标准**，
  **不含期货公司加收**。实收通常更高，所以回测成本偏低、结论偏乐观，
  须用 `-fee-mult` 做敏感性对照（1.5 模拟加收 50%）。
- **部分品种费率依赖合约月份**（如 fu：1/5/9 月合约万分之0.5、其他月万分之0.1、
  2607 万分之1）。主力连续没有合约月份信息，只能填一个代表值；若传 `-contract`
  只改变费率、不改变价格序列（仍是主连），因此仅用于试算费率影响，不是真实逐合约回测。
- 权益逐 bar 记录；`Result.EndEquity` 与逐笔 PnL 可对账。

---

## 7. 架构：回测与实盘共用内核

这是命名 `moon`（futures **core**）的理由。目标不是「先做回测、以后再写一套实盘」，
而是**两端跑同一份策略代码**，只在两个端口分流。

```
                  ┌─────────────────────────────┐
   策略（唯一）    │  Strategy.OnTick/OnBar(ctx) │  ← 回测/实盘完全同一份
                  └──────────────┬──────────────┘
                                 │ Context（as-of 视图）
                  ┌──────────────▼──────────────┐
                  │  Core：撮合 / 账户 / 风控     │
                  └───────┬─────────────┬───────┘
                          │             │
              ┌───────────▼──┐    ┌─────▼────────────┐
              │  TickFeed    │    │  Broker          │
              │  QuoteFeed   │    │                  │
              ├──────────────┤    ├──────────────────┤
              │ 历史 tick     │    │ 回测：内部虚拟撮合  │
              │ CTP 实时行情  │    │ 实盘：CTPBroker   │
              └──────────────┘    └──────────────────┘
```

| 抽象 | 回测实现 | 实盘实现 |
|---|---|---|
| 行情 | `TickFeed`：TDengine tick → `AggregateTicks` | `QuoteFeed`：`live/ctp.Feed` 订阅 CTP MD → 同口径实时合成 bar |
| 执行 | `engine` / `portfolioEngine` 内部撮合 | `Broker`：`live/ctp.Broker` 报单/撤单 + 回报驱动仓位 |
| 策略 | `moon.Run` / `moon.RunPortfolio` | `moon.NewLive` |

代码按三层组织：`core/` 放共享类型/工具（Strategy/Context、Tick/Bar、Spec、
交易日历、统计、tick 合成），`backtest/` 放回测引擎与 TDFeed/缓存，`live/` 放实盘
引擎及其 `ctp`/`history`/`runner` 适配器；根包 `moon` 只做类型别名与入口门面
（`moon.Run`/`moon.RunPortfolio`/`moon.NewLive` 等），策略仍只 import
`github.com/ztrade/moon`。`core/` 与根包门面均不 import cgo；CTP cgo 适配器只在
`live/ctp`，因此纯回测不链接动态库，实盘时再装配即可。

### 7.1 实盘引擎做什么

`LiveEngine`（`live/` 目录）复用同一个 `Strategy` 接口与 `Context` 方法：

- **启动对账门闩**：`Start` 先消费初始持仓/资金事件，要求 `EventPositions` 与
  `EventAccount` 都已应用；`Broker` 若实现 `SyncBroker`（CTP 适配器实现）还要求
  `Synced()` 关闭，全部满足后才启动行情与策略，超时拒绝启动。这样不会在柜台
  查询回来前按空持仓/初始权益算手数和风控。启动失败会复位 `started/ready` 允许
  同一引擎重试；对账超时保持柜台连接以继续查询。查询回来的当日历史成交
  （`EventFills`）中，不属于当前实时订单的历史记录只补录成交/委托历史；若属于
  当前跟踪订单且有未入账成交，则走正常成交路径补记并释放订单预留，重复查询按
  成交 ID 去重。
- **归属标签隔离**：`LiveConfig.DefaultTag` / `ExternalTag` 是不透明归属标签。
  策略动作、手动/外部委托以及柜台对账补出的仓按标签维护独立 lot，止损止盈、
  可平量、触发平仓、止损冷却与持久化状态都按标签隔离；策略 `Context.Position` /
  `PositionOf` 只暴露默认标签仓位。空标签是合法分组且与旧状态文件兼容。
  提供 `SetStopsForTag`、`PositionTags` 与 `Snapshot().PositionTags`，moon 不解释
  标签业务含义，由上层定义（supermoon 使用 `strategy` / `manual`）。
- **保护价与策略状态持久化**：`LiveConfig.StatePath` 保存本地持仓簿、每笔 lot
  的归属标签、止损/止盈与实现 `StatefulStrategy` 的策略内部状态（原子写 JSON）；
  策略状态在 `Init` 之后立即恢复，持仓数据在首次柜台持仓快照到达时按实际持仓
  数量恢复，持仓已被平掉则丢弃旧保护价，不会套到新仓位上。策略状态恢复失败会
  拒绝启动，避免带着不一致状态交易。
- **行情与 bar**：`QuoteFeed` 推来的 tick 按 `Spec.Mult` 已是每手名义价；
  `liveBarAgg` 用与 `AggregateTicks` 相同的口径逐 tick 合成 bar（成交量增量
  才参与 OHLC、交易日/负增量重置、首条基准、整周期无成交不产 bar）。
  `History` 只含已收盘 bar，`OnBar` 时包含刚收盘的那根，`OnTick` 看不到正在
  形成的 bar——与回测一致。
- **委托**：`Context.Enter/EnterLimit/ExitPart/ExitAll/Cancel/CancelAll/
  SetStops` 在回调返回后由引擎统一校验、按风险预算/保证金算手数并发往
  `Broker`；手数、保证金、手续费、平今/平昨与回测同口径。
- **本地保护性止损/止盈**：实盘没有交易所条件单。引擎每笔 tick 检查每笔持仓的
  `stop/target`：触发后用对手价超价 `StopSlipTicks` 跳报限价平仓（保证可成交），
  未成交按 `StopChaseMs/StopChaseMax/StopChaseMaxSlipTicks` 自动撤单追价；
  同一合约同一方向只保留一条保护性平仓链，避免重复发单。
- **持仓/资金对账**：成交先更新本地持仓簿与回合 `Trade`（含手续费、R、出场原因），
  柜台 `EventPositions/EventAccount` 到达时以柜台为权威校准今昨仓/均价/冻结量。
  对账按方向、今昨仓和标签匹配 `EventOrder` / `EventPositions` / `EventFill`：
  支持分笔成交与部分快照覆盖、旧快照晚到、外部开平仓与本地成交交错、组合快照
  边际成本反推、快照冻结量与未入账委托预留核销；拒绝/撤销委托只在对应快照冻结
  确实包含该委托时释放，避免误清外部冻结量。上期所/能源中心平仓按今昨仓自动拆成
  平今/平昨两笔；本地平仓标签只扣本标签，手动/外部平仓在自身不足时才可跨标签
  fallback，且目标日期/数量与活动委托互斥。历史成交补录与实时成交按成交 ID 去重。
  CTP 的 `EventPositions.SyncedAt` 记录查询发起时间。成交发生在查询期间时，
  已对账的合约沿用成交后的状态，等下一次查询校准。若是首次查询，启动流程会
  等待该合约取得有效快照，超时沿用现有的启动重试机制。查询早于委托确认时，不用该快照
  推断此委托的冻结量。自定义 Broker 填写同一字段即可提供这一时序信息。
- **回调视图隔离**：每次 `OnTick` / `OnBar` 分配独立 `Context`，`OnTick` 的
  `Context.Tick()` 返回独立行情副本；策略保存旧视图不会在后续回调被覆盖。
- **风控**：初始对账完成前不启动策略/风控计算；日内亏损上限、单笔最大手数、单品种持仓上限、报价偏离阈值、单笔亏损
  （点数或权益比例）、只减仓、止损冷却与单日止损停跑；触发全局风控时停策略、
  撤全部活动委托并超价平仓。`ReadOnly` 模式只跑行情与策略回调，拒绝任何下单。
- **行情故障监控**：`FeedEventSource` 把异步订阅被拒/批量失败送入引擎，进入
  `Snapshot().FeedIssues` 与事件流；`StatusFeed` 报告的连接断开进入
  `Snapshot().FeedOutage` 并暂停策略、禁止非风控下单；连接正常但单合约
  `lastTickAt` 超过 `MaxTickAge` 时生成 `Kind=stale` 的故障并禁止该合约开仓，
  新 tick 到达自动清除；stale 检查按 `TradingSessionStart` 只在品种交易时段内计时
  （商品日盘/夜盘、CFFEX 与国债时段、周末均排除，进入休市即清除 stale 状态，不会
  在午休/收盘/夜盘结束时误触发风控）。连接断开与订阅失败的超时风控同样只在持仓
  合约的交易时段内累计，休市不累计且开盘后重新获得 `FeedFailureTimeout` 宽限；
  各类故障持续超过 `FeedFailureTimeout` 且有持仓时触发全局
  风控。订阅失败按 `FeedRetryDelay` 指数退避重试；非风控委托校验 `MaxTickAge`
  报价新鲜度。风控/全平登记到 `ForceChase` 待平仓链：行情异常/报价过期时不使用
  缓存价报单，恢复后按新 tick 报单并自动撤单追价。
- **盯盘/监控边界**：界面/告警只读 `LiveEngine.Snapshot()`（行情、K 线、持仓、
  按标签持仓、委托、成交、回合、资金、风控、信号、日志）或消费
  `LiveEngine.Events()`；手动干预走 `PlaceManualOrder/ManualTrade/CancelOrder/
  FlattenAll/SetStops/SetStopsForTag/SetReduceOnly/TriggerRiskStop/ResetRisk`，
  按标签查询用 `PositionTags`。交易状态在引擎内，界面可替换/无界面。

### 7.2 ★ 回测与实盘之间仍有一处语义差异

**回测里的止损是引擎用 tick 盘的买一/卖一或 bar 极值瞬间成交的**；
**实盘止损是本地盯 tick 后报对手价超价限价单**，还要经历撤单/追价与市场滑点。
⇒ 回测的止损成交价仍偏乐观。实盘应按「触发价 + 若干 tick 滑点」预期，
并在回测里用 `-fee-mult` 把滑点折进成本做敏感性对照。

### 7.3 已经补齐的实盘问题

1. **交易日历与夜盘归属**：复用 `TradingDay` / `FlatWindow`；
   实盘引擎每次 tick 滚动交易日并重置止损冷却与单日止损计数。
2. **持仓与权益对账**：`Broker` 每 3 秒查询持仓/资金（CTP 适配器），
   柜台回报权威覆盖本地缓存。
3. **断线重连与重复报单**：CTP MD/TD 适配器沿用 supermoon 的重连、重新认证/
   登录/结算确认/订阅与查询对账；委托有本地 `ClientID`/`OrderRef` 映射，
   撤单在 -25 时尝试多种柜台匹配方式；重启后查询当日委托/成交去重恢复。
4. **盯盘结合**：`Snapshot()/Events()` 与手动方法构成稳定边界，盯盘程序（如
   supermoon 风格 GUI）可直接把它当作交易后端；`live/runner` 提供无界面模式。

### 7.4 现在能做什么

| 场景 | 能做吗 |
|---|---|
| 验证策略有没有 edge | 能（tick 级） |
| 参数扫描 / 消融 | 能（`-param` 改参数，脚本循环品种） |
| 盘中算信号、只读不下单 | 能（`LiveConfig.ReadOnly` 或 `live/runner -readonly`） |
| 自动实盘下单（CTP） | 能（`moon.NewLive` + `live/ctp`，或 `live/runner`） |
| 和盯盘界面共用同一交易后端 | 能（`LiveEngine.Events()/Snapshot()` + 手动 API） |

## 8. 已知局限（不要当成已解决）

1. **主连换月已支持显式换月表**：用 `-roll-file/-roll-dir` 读取本地 JSON 换月表后，
   `TDFeed` 按换月表读取逐合约子表并打 `Contract`，引擎在换月时按 `flat`（默认，
   旧合约最后一笔行情平仓）或 `transfer`（旧平新开、两边计成本）处理，策略历史可
   选 `diff/ratio` 复权；换月表 hash 进入报告、Tag 与 bar 缓存 key。不传换月表时
   仍按旧主连序列跑，跳空未处理（兼容旧行为）。换月表通过 `-roll-sync` 显式生成
   并冻结到本地：配 `-roll-url` 时优先调用 ctpmonitor `GET /rolls`（失败回退），
   否则从 TDengine 逐合约 OI/成交量推导；覆盖不足会直接报错。
2. **组合级规则仍由策略负责**：`RunPortfolio` 已实现共享资金池与跨品种保证金占用，
   但「同链只能留一仓」「同时最多持有 N 个品种」「按组合波动定手数」这类规则
   没有内置，策略要用 `PositionOf` / `Equity` 自己判断。
   **不做跨品种对冲保证金优惠**：保证金逐品种全额相加，套利/锁仓组合的真实
   保证金优惠未建模，偏保守。
   **组合日轴 vs 单品种交易日**：组合日收益用事件 `TradingDay` 的运行最大值
   作为单调日轴（并按交易日全局归并）；各品种 CTP 交易日不一致时，该日轴
   与单品种回测（直接使用该品种 `TradingDay`）可能略有差异。
   开仓归属与平今/平昨不受影响，始终按各品种自己的 `TradingDay` 判断。
3. **500ms 精度**：CTP 行情是快照不是逐笔，盘口排队、毫秒抢单模拟不了；
   tick 只有 5 档，大单冲击成本估不出来。**回测依然偏乐观**，只是把乐观幅度从
   0.084R 压到了可接受范围。
4. **停板拒单、部分成交未建模**，申报费未计。
5. **手续费只到交易所标准**，公司加收未全列，成本偏乐观。
6. **无交易日历校验**：依赖数据本身没有 bar 来跳过非交易日。
7. **策略侧 O(n²)**：每根 bar 重算 1500 根结构，长区间回测的剩余时间主要花在这里。
8. **实盘保护性止损不是交易所条件单**：本地盯 tick 触发后报对手价超价限价单，
   真实滑点/拒单/部分成交由市场决定；回测止损价仍偏乐观，必须做敏感性对照。
9. **实盘只管理配置合约**：`EventPositions` 里未配置的合约当前不纳入本地持仓簿/平仓；
   若账户可能同时有其它合约持仓，应把它们也写进 `LiveConfig.Symbols` 或先人工平掉。
10. **stale 监控无节假日日历**：按商品/CFFEX 交易时段与周末排除休市，但无法仅凭时间
    识别法定节假日；节假日休市请勿保持实盘引擎空跑（或自行在策略/停机流程处理）。
11. **实盘历史预热可选**：`LiveConfig.History` 接口可注入自定义 `HistorySource`；
    `live/runner` 已内置 HTTP 历史 K 线源（`history_url`），未配置时由策略按实时 bar 预热。

---

## 9. 测试与验收

| 测试 | 验证什么 |
|---|---|
| `TestTradingDay` | 夜盘归属、跨月、跨年 |
| `TestFlatWindow*` | 14:30 起平、夜盘结束前平、无夜盘品种 |
| `TestAggregateTicks` | 合成口径五条（无成交跳过、首条基准、跨日重置、负增量、周期对齐） |
| `TestEnterAtNextOpen` | 成交在次根开盘 |
| `TestStopLongGapThrough` / `Short` | 跳空穿价按更差价格成交 |
| `TestStopWinsOverTargetSameBar` | 同根双触发时悲观优先 |
| `TestTargetFraction` | 半仓止盈两条腿、R 加权合并 |
| `TestMarginCapLimitsLots` | 保证金上限约束手数 |
| `TestFeePerLotAndToday` | 逐手费率与平今 |
| `TestOpenFeeUsesFeeOpen` | 开仓用 FeeOpen，不回落到平昨费率 |
| `TestTickEntryUsesAsk` | tick 级入场按卖一成交 |
| `TestTickStopUsesBid` / `Ask` | tick 级止损按买一/卖一成交 |
| `TestTickNoDataFallsBackToBar` | 无 tick 时退回 bar 级 |
| `TestAsofTruncationInvariance` | **as-of 守门测试** |
| `TestPortfolioSharedMarginAcrossSymbols` | 组合账户共享保证金、后成交品种被拒 |
| `TestPortfolioBarCloseSynchronized` | 同一时刻收盘的跨品种 bar 互相可见 |
| `TestPortfolioHistoryOfAsOf` | 组合 `HistoryOf` 不暴露未收盘/未来 bar |
| `TestPortfolioEndCloseAllSymbols` | 收尾强平覆盖所有品种、权益可对账 |
| `TestPortfolioFeeUsesOwnTradingDay` | 平今/平昨按品种自己的交易日，不被其它品种覆盖 |
| `TestPortfolioDailyReturnsNoDuplicateDays` | 组合日轴单调、同一交易日不重复计日 |
| `TestPortfolioAsofTruncationInvariance` | 组合回测的 as-of 守门测试 |
| `TestPortfolioFeedErrorStops` | 任一品种数据源失败立即中止 |
| `TestPortfolioDeterministic` | 相同输入逐笔一致 |
| `TestTDFeedProbe` | 真实 TDengine 连通与时间口径（无库时跳过） |
| `TestLiveOrderFlowAndStop` | 实盘下单、成交入账、本地止损触发对手价平仓、R/手续费 |
| `TestLiveBarAggregationAndHistory` | 实盘流式 bar 与回测 `AggregateTicks` 同口径、OnBar/History as-of |
| `TestLiveShfeCloseSplitsTodayYesterday` | 实盘上期所平仓按今/昨仓拆单 |
| `TestLiveReadOnlyAndRiskRejectOpen` | 只读模式与单笔手数风控拒单 |
| `TestLiveReconcilePositionAndLimits` | 柜台持仓对账、可平量校验、止损线同步 |
| `TestLiveCancelOrder` | 策略撤单与已结束委托幂等 |
| `TestLiveSignalAndPartialTarget` | 盯盘信号、半仓止盈只平一次 |
| `TestLiveDailyLossRiskFlattens` | 日内亏损风控停策略并平仓 |
| `TestLiveFlatWindowBlocksAndForces` | 强平窗口禁开与强制平仓 |
| `TestLiveStopCooldownBlocksReopen` | 止损冷却禁止重新开仓 |
| `TestLiveChasePendingExit` | 保护性平仓未成交撤单追价 |
| `TestLiveStartAndStopWithEvents` | 实盘 Start/Stop 生命周期与资源关闭 |
| `TestLiveWaitsForInitialSyncBeforeTrading` | 初始持仓/资金对账完成前不启动行情与策略、不绕过持仓风控 |
| `TestLiveSyncTimeoutFailsStart` | 初始对账超时拒绝启动且不启动行情 |
| `TestLiveRestoresStopsAfterRestart` | 重启后恢复保护价/持仓笔，持仓已平则丢弃旧保护价 |
| `TestLiveRestoresStrategyStateAfterRestart` | 实现 StatefulStrategy 的策略内部状态随重启恢复 |
| `TestLiveIgnoresStrategyStateForOtherStrategy` | 状态文件中的策略状态只恢复给同名策略 |
| `TestLiveRejectsUnrestorableStrategyState` | 策略状态恢复失败时拒绝启动 |
| `TestLiveKeepsOldStateWhenStrategySaveFails` | 策略状态序列化失败时保留旧状态文件 |
| `TestLiveHistoricalFillsReplayDoesNotChangePosition` | 历史成交回放只补录历史不改持仓 |
| `TestLiveWaitsForInitialStateOnNonSyncBroker` | 未实现 SyncBroker 的自定义柜台也须等持仓/资金事件后才启动行情 |
| `TestLiveStartRetryAfterSyncTimeout` | 对账超时后可重试且不关闭柜台连接 |
| `TestLiveStartRetryAfterBrokerOrFeedFailure` | 柜台或行情启动失败后可重试同一引擎 |
| `TestLiveFeedIssueBlocksOpenRetriesAndResolves` | 订阅失败可观察、自动重试、禁止开仓与恢复清除 |
| `TestLiveFeedIssueTimeoutTriggersRiskWithPosition` | 有持仓合约订阅异常超时触发风控平仓 |
| `TestLiveDisconnectPausesStrategyBlocksOrdersAndStaleQuote` | 断线暂停策略/拒单、恢复继续、过期报价拒单 |
| `TestLiveDisconnectTimeoutTriggersRiskWithPosition` | 断线超时有持仓触发风控、恢复后自动追价平仓 |
| `TestLiveStaleSymbolDetectedAndRiskStopped` | 单合约行情停止更新检测、超时风控与恢复追价 |
| `TestLiveStaleSymbolIssueBlocksOpenAndClearsOnTick` | 单合约行情过期禁止开仓、新 tick 清除故障 |
| `TestLiveStaleMonitorRespectsTradingSessions` | 午休/收盘/夜盘结束/开盘重新计时不产生 stale 误判 |
| `TestTradingSessionWindows` | 商品/CFFEX/国债/夜盘/周末交易时段口径 |
| `TestLiveOutageTimeoutRespectsTradingSessions` | 休市断线不触发风控，开盘恢复后重新计时 |
| `TestLiveSubscriptionIssueTimeoutRespectsTradingSessions` | 休市订阅异常不触发风控，开盘恢复后重新计时 |

验收标准：`go test ./...` 全绿；同一区间重复回测结果逐位一致。
