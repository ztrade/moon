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

## 3. 参数扫描与多品种循环

runner 只跑单品种。参数扫描与多品种都是脚本循环，每个品种/参数臂是独立账户：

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

# 多品种：每个品种一个 JSON 报告
for sym in eb pp l eg jm bu fu br ap ma; do
  "$BIN" -strategy donchian -symbol "$sym" \
    -start "$START" -end "$END" \
    -report-json "out/symbol-$sym.json" >/dev/null
done

# 汇总
jq -s 'map({
  symbol,
  n: .r.n,
  mean_r: .r.mean,
  net_per_risk: .net_per_risk,
  return_pct: .equity.return_pct,
  max_dd_pct: .equity.max_dd_pct,
  same_sign: .half.same_sign
})' out/symbol-*.json
```

注意：这不是组合回测。`N` 个品种各自从 `-equity` 起始，资金不共享。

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
lots, stopPx, risk, r, fees, reason`。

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
不能当成真实逐合约回测。

## 6. 常见错误清单

- **乘数乘两遍**：TDFeed 已经把原始报价乘过 `Spec.Mult`；策略里再乘一次，
  ATR、止损距离、手数全部差 N 倍。库内价格一律当“每手名义价”直接用。
- **在 OnTick 里读当前 bar 的收盘价**：`History(n)` 在 `OnTick` 里不含正在形成的
  bar；不要试图从 `Equity()` 反推未收盘价，引擎已用 tick 价估值。
- **忘记判空仓**：引擎不加仓/锁仓限制，策略不判 `c.Position().IsZero()` 就会
  连续开仓，直到保证金上限。
- **止损写反**：多头 stop 必须低于参考价，空头必须高于；target 同理，否则
  `Enter` 返回 error。务必处理返回值。
- **以为 OnBar 的单当根成交**：它在下一根 bar 的第一条 tick 才撮合。
- **tpFrac 没写进 ParamSpec**：runner 用 `params.F("tpFrac")` 设置
  `Config.TargetFrac`；参数未声明就不会出现在默认值里，止盈会全平。
- **多臂共用 Tag**：`RS` 按 `(Tag, OpenID)` 归组，多个臂同 Tag 会把不同臂的
  同号仓合并，统计失真。
- **用循环跑多个品种当组合回测**：那是 N 个独立账户；组合级资金约束未实现。
- **拿无 tick 区间的结果下结论**：引擎会退回 bar 级兜底并记 warning，
  该区间成交价系统性偏乐观。
