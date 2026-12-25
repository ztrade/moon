# moon 策略与回测示例

以下示例可直接放进任意独立的策略 module（例如 `example.com/mystrat`），编译进 `cmd/bt`。

## 1. 纯 bar 策略：Donchian 突破

```go
package mystrat

import "github.com/ztrade/moon"

type Donchian struct {
	n       int
	stopPct float64
	tpR     float64
}

func (s *Donchian) Name() string { return "donchian" }

func (s *Donchian) ParamSpec() []moon.ParamDef {
	return []moon.ParamDef{
		{Name: "n", Desc: "突破窗口（根）", Default: 20},
		{Name: "stopPct", Desc: "止损距离（占价格比例）", Default: 0.005},
		{Name: "tpR", Desc: "止盈 R 倍数，0=不止盈", Default: 2},
		{Name: "tpFrac", Desc: "止盈平仓比例", Default: 1},
	}
}

func (s *Donchian) Init(p moon.Params) error {
	s.n = p.I("n")
	s.stopPct = p.F("stopPct")
	s.tpR = p.F("tpR")
	return nil
}

func (s *Donchian) OnTick(c moon.Context) {}

func (s *Donchian) OnBar(c moon.Context) {
	bars := c.History(s.n + 1)
	if len(bars) < s.n+1 || !c.Position().IsZero() {
		return
	}
	hist := bars[:s.n]
	hi, lo := hist[0].High, hist[0].Low
	for _, b := range hist[1:] {
		if b.High > hi {
			hi = b.High
		}
		if b.Low < lo {
			lo = b.Low
		}
	}
	px := bars[len(bars)-1].Close
	dist := px * s.stopPct
	if px > hi {
		target := 0.0
		if s.tpR > 0 {
			target = px + s.tpR*dist
		}
		_, _ = c.Enter(1, px-dist, target)
	} else if px < lo {
		target := 0.0
		if s.tpR > 0 {
			target = px - s.tpR*dist
		}
		_, _ = c.Enter(-1, px+dist, target)
	}
}

func init() { moon.Register("donchian", func() moon.Strategy { return &Donchian{} }) }
```

回测：

```bash
go build -o /tmp/bt ./cmd/bt
/tmp/bt -strategy donchian -symbol ap -start 2026-08-01 -end 2026-11-01
```

## 2. tick 策略：盘口失衡

```go
package mystrat

import "github.com/ztrade/moon"

type Imbalance struct {
	ratio   float64
	stopPct float64
}

func (s *Imbalance) Name() string { return "imbalance" }

func (s *Imbalance) ParamSpec() []moon.ParamDef {
	return []moon.ParamDef{
		{Name: "ratio", Desc: "一档挂单量倍数阈值", Default: 2},
		{Name: "stopPct", Desc: "止损距离（占价格比例）", Default: 0.003},
		{Name: "tpFrac", Desc: "止盈平仓比例（本策略无 target，保留约定参数）", Default: 1},
	}
}

func (s *Imbalance) Init(p moon.Params) error {
	s.ratio = p.F("ratio")
	s.stopPct = p.F("stopPct")
	return nil
}

func (s *Imbalance) OnTick(c moon.Context) {
	if !c.Position().IsZero() {
		return
	}
	t := c.Tick()
	if t == nil || t.Last <= 0 {
		return
	}
	ask, bid := t.Asks[0], t.Bids[0]
	if ask.Px <= 0 || bid.Px <= 0 || ask.Vol <= 0 || bid.Vol <= 0 {
		return
	}
	dist := t.Last * s.stopPct
	if bid.Vol >= s.ratio*ask.Vol {
		_, _ = c.Enter(1, t.Last-dist, 0)
	} else if ask.Vol >= s.ratio*bid.Vol {
		_, _ = c.Enter(-1, t.Last+dist, 0)
	}
}

func (s *Imbalance) OnBar(c moon.Context) {}

func init() { moon.Register("imbalance", func() moon.Strategy { return &Imbalance{} }) }
```

说明：

- `OnTick` 里下的单由**下一个 tick** 的盘口成交，不会当笔成交。
- `t.Last` 是每手名义价；止损按比例设置，不涉及乘数。
- 同一 tick 里先撮合旧委托，再判出场，最后才回调 `OnTick`；所以这里不需要
  担心“刚下的单在同一 tick 里被止损”。

## 2.5 组合策略：跨品种同向过滤

同一份策略跑在多个品种上；用 `HistoryOf` 看领涨/领跌品种，用 `PositionOf`
控制组合敞口。示例：只有当 `eb` 与 `pp` 最近一根都收涨时，才做多 `l`。

```go
package mystrat

import "github.com/ztrade/moon"

type Lead struct {
	n int
}

func (s *Lead) Name() string          { return "lead" }
func (s *Lead) ParamSpec() []moon.ParamDef {
	return []moon.ParamDef{{Name: "n", Desc: "回看根数", Default: 5}}
}
func (s *Lead) Init(p moon.Params) error { s.n = p.I("n"); return nil }
func (s *Lead) OnTick(c moon.Context)   {}

func (s *Lead) OnBar(c moon.Context) {
	if c.Symbol() != "l" || !c.Position().IsZero() {
		return
	}
	eb := c.HistoryOf("eb", 1)
	pp := c.HistoryOf("pp", 1)
	h := c.History(1)
	if len(eb) == 0 || len(pp) == 0 || len(h) == 0 {
		return
	}
	if eb[0].Close > eb[0].Open && pp[0].Close > pp[0].Open {
		px := h[0].Close
		_, _ = c.Enter(1, px*0.99, 0)
	}
}

func init() { moon.Register("lead", func() moon.Strategy { return &Lead{} }) }
```

```bash
/tmp/bt -strategy lead -symbols eb,pp,l -start 2026-08-01 -end 2026-11-01
```

注意：`eb/pp` 的 `HistoryOf` 只包含当前时刻已收盘的 bar；如果它们的
bar 周期或交易时段与 `l` 不同，`len(...)=0` 的时段要显式跳过。

## 3. 参数扫描与组合回测

参数扫描仍是脚本循环，每臂一个独立回测；多品种有两条路，语义完全不同：

```bash
set -euo pipefail
BIN=/tmp/bt
START=2026-08-01
END=2026-11-01
mkdir -p out

# 参数扫描：每臂一个 JSON 报告
for r in 1.2 1.5 1.8; do
  "$BIN" -strategy donchian -symbol ap \
    -start "$START" -end "$END" \
    -param "{\"stopPct\":0.005,\"tpR\":$r}" \
    -tag "tpR=$r" \
    -report-json "out/ap-tpR-$r.json" >/dev/null
done

# 组合回测：一个账户共享资金/保证金
"$BIN" -strategy donchian -symbols eb,pp,l,eg,jm \
  -start "$START" -end "$END" \
  -report-json out/portfolio.json >/dev/null

# 分品种拆解（JSON 的 per_symbol 字段）
jq '.per_symbol[] | {symbol, n: .r.n, mean_r: .r.mean,
  net_per_risk, gross_pnl, fees}' out/portfolio.json
```

组合模式下策略要按 `c.Symbol()` 区分回调，用 `c.HistoryOf(sym, n)` 做跨品种
比较；每个品种的 `OnBar` 都发生在同一时刻所有 bar 收盘之后。

如果只是想要 N 份独立账户的横向对比，用循环跑 `-symbol`：

```bash
for sym in eb pp l eg jm bu fu br ap ma; do
  "$BIN" -strategy donchian -symbol "$sym" \
    -start "$START" -end "$END" \
    -report-json "out/symbol-$sym.json" >/dev/null
done

jq -s 'map({symbol, n: .r.n, mean_r: .r.mean, net_per_risk,
  return_pct: .equity.return_pct, max_dd_pct: .equity.max_dd_pct,
  same_sign: .half.same_sign})' out/symbol-*.json
```

注意：循环跑 `-symbol` **不是**组合回测——各品种从各自的 `-equity` 起步，
资金不共享，也不会有「一个品种占用保证金压缩其它品种手数」的约束。

## 4. 逐笔明细与机读报告

```bash
/tmp/bt -strategy donchian -symbol ap \
  -start 2026-08-01 -end 2026-11-01 \
  -out out/ap-trades.csv \
  -report-json out/ap.json

# 只看止损/止盈分布
awk -F, 'NR>1 {c[$NF]++} END {for (k in c) print k, c[k]}' out/ap-trades.csv

# 把一个回合的多条平仓腿合并（部分止盈 + 止损）
# 按 tag/openId 分组，r 已按腿记录，聚合口径参考 moon.RS
```

CSV 列：`tag, openId, symbol, seq, dir, entryTs, exitTs, entryPx, exitPx,
lots, stopPx, risk, r, fees, reason, contract, exitContract`。

## 5. 使用外部品种参数

费率/保证金是业务数据，用 JSON 覆盖，不要改框架：

```bash
# 生成模板
/tmp/bt -dump-spec > specs/specs.json

# 编辑乘数/保证金/手续费后
/tmp/bt -spec specs/specs.json -strategy donchian -symbol fu \
  -start 2026-08-01 -end 2026-11-01

# 启用按合约/月份分化的规则（不传则只用品种默认档）
/tmp/bt -spec specs/specs.json -strategy donchian -symbol fu -contract fu2607 \
  -start 2026-08-01 -end 2026-11-01
```

`-contract` 只改变费率/保证金口径，不改变价格序列（仍是主连），
不能当成真实逐合约回测；真实换月回测用本地换月表：

```bash
# 先从 ctpmonitor /rolls 生成并冻结换月表（配 -roll-url 时优先，失败回退 TDengine）
/tmp/bt -roll-sync -symbol fu -roll-file rolls/fu.json   -roll-url http://127.0.0.1:8000 -roll-source auto -start 2023-01-01 -end 2026-11-01

# 也支持完全用 TDengine 逐合约 OI/成交量推导
/tmp/bt -roll-sync -symbol fu -roll-file rolls/fu.json   -roll-source tdengine -roll-rule oi_lead_2d -start 2023-01-01 -end 2026-11-01

# 回测读取本地换月表；默认 flat 换月前强平，diff 只复权 History
/tmp/bt -strategy donchian -symbol fu -roll-file rolls/fu.json   -start 2023-01-01 -end 2026-11-01

# 自动移仓 + 比例复权
/tmp/bt -strategy donchian -symbol fu -roll-file rolls/fu.json   -roll-mode transfer -roll-adjust ratio -start 2023-01-01 -end 2026-11-01
```

换月表 `coverage` 必须覆盖回测区间，否则直接报错；主要字段：`symbol/initial/
rule/coverage/rolls[{trading_day,switch_ts,old,new,reason}]`。`Result.Rolls` 和
报告会列出实际换月的旧/新合约、参考价、手数与费用；`Trade.Contract/ExitContract`
标明成交合约。策略默认看复权后的连续 `History`，成交/止损/权益仍按真实合约价。

## 6. 常见错误清单

- **乘数乘两遍**：TDFeed 已经把原始报价乘过 `Spec.Mult`；策略里再乘一次，
  ATR、止损距离、手数全部差 N 倍。库内价格一律当“每手名义价”直接用。
- **在 OnTick 里读当前 bar 的收盘价**：`History(n)` 在 `OnTick` 里不含正在形成的
  bar；不要试图从 `Equity()` 反推未收盘价，引擎已用 tick 价估值。
- **忘记判空仓**：引擎不加仓/锁仓限制，策略不判 `c.Position().IsZero()` 就会
  连续开仓，直到保证金上限。
- **止损写反**：多头 stop 必须低于参考价，空头必须高于；target 同理，否则
  `Enter` 返回 error。务必处理返回值。
- **以为 OnBar 的单当根成交**：回测里在下一根 bar 的第一条 tick 撮合；实盘里
  `OnBar` 下单直接发真实委托，不保证当笔/下一 tick 成交，需按 `Position()` 状态机处理。
- **tpFrac 没写进 ParamSpec**：runner 用 `params.F("tpFrac")` 设置
  `Config.TargetFrac`；参数未声明就不会出现在默认值里，止盈会全平。
- **多臂共用 Tag**：`RS` 按 `(Tag, OpenID)` 归组，多个臂同 Tag 会把不同臂的
  同号仓合并，统计失真。
- **用循环跑多个品种当组合回测**：那是 N 个独立账户；组合回测要用
  `-symbols` / `RunPortfolio`，共享资金与保证金。
- **组合里对其它品种直接下单**：`Enter/ExitAll/SetStops` 只作用于当前
  `c.Symbol()`；对其它品种先用 `PositionOf/HistoryOf` 决策，等它的回调再下单。
- **拿无 tick 区间的结果下结论**：引擎会退回 bar 级兜底并记 warning，
  该区间成交价系统性偏乐观。

## 7. 同一策略做实盘（live/runner）

策略文件不变（仍 `package mystrat`、实现 `moon.Strategy`、`init()` 注册）。
在策略仓库新增 `cmd/live/main.go`：

```go
package main

import (
    liverunner "github.com/ztrade/moon/live/runner"
    _ "example.com/mystrat"
)

func main() { liverunner.Main() }
```

```bash
go build -o /tmp/moonlive ./cmd/live
cp moon-live.example.json moon-live.json
# 修改 strategy/symbols(合约+tick_size)/param/risk/ctp/state_file
/tmp/moonlive -config moon-live.json
/tmp/moonlive -config moon-live.json -readonly -verbose   # 只读盯盘
```

作为库嵌入盯盘程序（如 supermoon 风格 GUI）时，复用其现有 CTP MD/TD 实例写桥接
实现 `moon.QuoteFeed` / `moon.Broker`（实现 `SyncBroker` 更好），再调用：

```go
eng, err := live.NewLive(strat, live.LiveConfig{
    Symbols: []live.LiveSymbol{{
        Key: "ap", Symbol: "AP2701", Exchange: "CZCE",
        Spec: apSpec, Contract: "AP2701",
        TickSize: rawTick * apSpec.Mult, // moon 每手名义价量纲
    }},
    Feed: bridgeFeed, Broker: bridgeBroker,
    BarSeconds: 60, InitEquity: 100000, RiskMoney: 1000,
    StatePath: "moon-live-state.json",
    Risk: live.LiveRisk{MaxOrderQty: 5, MaxDailyLossPct: 0.02,
        StopSlipTicks: 3, StopChaseMs: 500, StopChaseMax: 10},
})
```

实盘差异：`OnBar` 下单直接发真实委托（对手价限价）；止损/止盈由引擎本地盯 tick
触发并追价；持仓/资金以柜台回报为准；重启恢复保护价与策略状态需要 `StatePath`
（策略内部状态还需实现 `StatefulStrategy`）；实盘仍只交易具体合约，合约换月需人工换配置/重启（本地换月表只用于回测）。不要同时
在 supermoon 和 moon 各起一套 CTP 交易链路。
