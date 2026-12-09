---
name: moon-strategy
description: 使用 moon（Go 国内商品期货 tick 级交易/回测内核）编写策略、跑回测、解读结果。当任务涉及 github.com/ztrade/moon、实现 moon.Strategy、用 runner.Main 编译 bt 执行回测、TDFeed/AggregateTicks 合成 bar、品种 spec 或 Trade/Stats 统计时使用。只覆盖回测，实盘 CTP 尚未实现。
---

# moon 使用 Skill

## 边界（先看这一节）

- moon 是**纯框架**：没有可执行文件，也不 import 任何策略。策略在独立的
  module（例如 `example.com/mystrat`），可执行器 `cmd/bt` 由策略侧装配。
- 依赖方向固定：`cmd/bt → 策略 module → moon`。不要在 moon 里加策略，
  也不要在策略里复制撮合/账户/成本逻辑。
- **当前只有回测**：`Broker` / `CTPBroker` 尚未实现。不要生成实盘下单、
  CTP 登录、自动交易代码，也不要声称“改个数据源就能实盘”。
- as-of 由 `Context` 的类型保证：策略只能通过 `History(n)` 看已收盘数据。
  不要绕过它去读 `Config.Bars` 或全量历史。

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

## 回测命令与常用参数

```bash
/tmp/bt -strategy demo -symbol ap -start 2026-08-01 -end 2026-11-01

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
| `-cache` | `~/.cache/moon` | 合成 bar 本地缓存；`""` 禁用 |
| `-td-url` / `-td-user` / `-td-pass` | `127.0.0.1:6041` / `root` / `taosdata` | TDengine REST |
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
| `moon.Run(strategy, Config)` | 跑一次回测，返回 `*Result` |
| `Context.History(n)` | 最近 n 根已收盘 bar（返回副本） |
| `Context.Tick()` | 当前 tick（仅 `OnTick` 非 nil，含 5 档盘口） |
| `Context.Enter / EnterLimit` | 市价 / 限价开仓（必须给 stop） |
| `Context.ExitPart / ExitAll` | 部分 / 全部平仓 |
| `Context.SetStops(stop, target)` | 修改持仓止损止盈；传 0 表示取消 |
| `Context.Cancel / CancelAll` | 撤销未成交委托 |
| `Context.Position / Equity / Now / Log` | 持仓 / 权益 / 时间 / 日志 |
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
7. **强平与禁开**：`FlatBefore>0` 时段结束前强平（`ExitFlat`）；
   强平窗口与开盘禁区会丢弃新开仓委托并记 warning。
8. **`SetStops(0,0)` 是取消止损止盈**，不是“保持不变”。
9. **价格量纲是每手名义价**：`PnL = Δprice × lots`，乘数只在 `TDFeed` 读 tick 时
   乘一次。策略里不要再乘乘数，否则 ATR、止损距离、手数全部差 N 倍。
10. **spec 是会变的业务数据**：内置 10 个品种，用 `-spec` 覆盖；只有传 `-contract`
    才启用按合约/月份分化的费率。主连回测不传 `contract` 时，月份费率不生效。
    三个费率字段都必须填，`0` 表示免费（但不能三个全 0）。
11. **没有 tick 的 bar 只能兜底**：引擎用 bar 的 OHLC 判出场并记 warning。
    这种区间结论不可信，不要用它下结论。
12. **单品种单账户**：多品种用脚本循环是 N 个独立账户，不是组合回测。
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
4. 至少给一条 `go build` 和一条可直接执行的 `bt` 回测命令；
   不要编造当前 runner 不存在的参数（例如没有 `-symbols`、`-fill`）。
5. 只使用 `Context` 暴露的数据与下单方法；不要访问未来数据。
6. 用户要实盘/自动交易时，明确说明 `Broker`/`CTPBroker` 未实现，只给回测方案。

解释结果时：优先建议 `-json` / `-report-json` / `-out` 做机读，再按上面的口径
报告毛 R、净收益/风险、前后半、成本占比与已知局限。

## 参考

- `references/api.md` —— Strategy / Context / Config / Spec / 数据源 / 统计的完整字段与语义
- `references/examples.md` —— bar 策略、tick 策略、参数扫描、多品种循环的完整示例
- 仓库设计：`doc/design.md`；用法总览：`README.md`
