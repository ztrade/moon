# moon C++20

`moon` 期货交易内核的现代 C++20 实现，与仓库根目录 Go 版本的核心语义保持一致。
无外部依赖，仅依赖标准库；覆盖共享内核、单品种回测、组合回测、tick 合成 bar、
品种规格、交易日历、手续费、止盈止损、统计与风险指标，以及本地文件 / TDengine
数据源 CLI。

本目录是独立实现，不修改 Go 代码，也不依赖 Go 构建。CLI runner 同时支持：

- 本地 CSV / JSON tick 文件（`-data`）；
- 通过 **TDengine C 接口（libtaos，原生端口 6030，不走 REST/WebSocket）** 直连
  ctpmonitor 写入的 `ctp.market` 主连 tick 表（`-td-url`）。

CTP 实盘交易适配属于后续独立的适配层，当前不包含。

## 目录结构

```text
cpp/
  include/moon/     公开头文件
    types.hpp       基础类型：Status/Expected/PnL 口径/Tick/Bar/Trade/Position
    calendar.hpp    交易日历、CST 时间解析、交易时段、强平窗口
    aggregate.hpp   TickAgg：累计成交量语义的 tick -> bar 合成
    spec.hpp        品种规格 Spec / SpecRule、内置表、JSON 规格加载
    stats.hpp       R 统计、最大回撤、前后半对比、日收益与风险指标
    strategy.hpp    Strategy 接口、参数默认值、策略注册表
    context.hpp     Context：as-of History / 下单 / 撤单 / 查询
    backtest.hpp    单品种回测 run(Strategy&, Config)
    portfolio.hpp   组合回测 run_portfolio(Strategy&, PortfolioConfig)
    tdengine.hpp    TDengine C API tick 源 TDFeed、日缓存/并发预取、bar 缓存
    json.hpp        自带轻量 JSON 解析与序列化
    runner.hpp      报告结构、JSON/CSV 输出、runner_main
  src/              对应实现与 runner_main.cpp
  tests/            自研轻量断言框架下的单元测试与 CLI 集成测试
  examples/         示例 tick 数据与自定义品种规格
  CMakeLists.txt    CMake 构建（静态库 moon、moon_tests、moon_runner）
```

## 构建与测试

要求：支持 C++20 的编译器（GCC 10+ / Clang 12+）、CMake 3.20+、Ninja（可选）。
使用 TDengine 数据源时还需要 TDengine 客户端开发包（`taos.h` + `libtaos`）。
构建产物建议放在仓库外（例如 `/tmp/opencode`）：

```bash
cmake -S cpp -B /tmp/opencode/build-cpp -G Ninja -DCMAKE_BUILD_TYPE=Release
cmake --build /tmp/opencode/build-cpp
ctest --test-dir /tmp/opencode/build-cpp --output-on-failure
# 或直接运行：
/tmp/opencode/build-cpp/moon_tests
```

CMake 会自动在常见路径和 `TAOS_HOME` 环境变量下查找 `taos.h` / `libtaos`；
也可以显式指定（或关闭）：

```bash
cmake -S cpp -B /tmp/opencode/build-cpp -G Ninja -DCMAKE_BUILD_TYPE=Release \
  -DTAOS_INCLUDE_DIR=/path/to/taos/include \
  -DTAOS_LIBRARY=/path/to/libtaos.so
# 不需要 TDengine 时：
cmake -S cpp -B /tmp/opencode/build-cpp -G Ninja -DMOON_WITH_TAOS=OFF
```

找到 libtaos 时，可执行文件会带构建 RPATH 指向库目录；部署到其它机器时请保证
`libtaos.so` 在动态库搜索路径中。TDengine C 客户端默认使用 `/etc/taos/taos.cfg`
和 `/var/log/taos`；若系统配置不存在（非 root 常见），运行时会自动在
`~/.cache/moon/taos-client` 生成只含可写 `logDir`/`tempDir` 的最小配置并
`taos_options(CONFIGDIR)` 指向它。也可以用 CLI 的 `-td-config DIR` 或环境变量
`TAOS_CONFIG_DIR` 指定自定义配置目录（优先级高于自动回落）。

可选开关：`-DMOON_BUILD_TESTS=OFF`、`-DMOON_BUILD_RUNNER=OFF`、
`-DMOON_WITH_TAOS=OFF`。

产物：

- `libmoon.a`：内核静态库
- `moon_tests`：测试程序（可按名称过滤，如 `moon_tests TestLimitOrderMechanics`）
- `moon_runner`：命令行回测器

## CLI：moon_runner

```bash
/tmp/opencode/build-cpp/moon_runner -h
/tmp/opencode/build-cpp/moon_runner -list        # 已注册策略
/tmp/opencode/build-cpp/moon_runner -dump-spec   # 导出当前品种规格 JSON
```

内置策略（在 `src/strategy.cpp` 中注册，参数通过 `-param` 覆盖）：

| 策略 | 参数（默认值） | 说明 |
|---|---|---|
| `buy_hold` | `stopPct=8`, `tpFrac=1` | 每个品种首次 bar 收盘市价做多，带百分比止损 |
| `ma_cross` | `fast=5`, `slow=20`, `stopLookback=10`, `tpFrac=1` | 快慢均线交叉/趋势跟随，前低/前高止损 |
| `tick_breakout` | `thresholdPct=0.05`, `stopPct=0.2`, `tpFrac=1` | 相邻 tick 涨跌幅突破，按 tick 市价开仓 |

常用参数：

```text
-strategy NAME         策略名
-symbol CODE           单品种回测（详细文本报告）
-symbols A,B           组合回测（共享账户与保证金；代码去重、排序）
-data PATH             本地 tick 文件，可重复；也可写 SYMBOL=PATH 指定品种归属
-td-url HOST[:PORT]    TDengine C 接口地址（默认端口 6030；支持 host:port / taos://host:port）
-td-user USER          TDengine 用户名（默认 root）
-td-pass PASS          TDengine 密码（默认 taosdata）
-td-config DIR         可选 TDengine 客户端配置目录（含 taos.cfg；同 TAOS_CONFIG_DIR）
-cache DIR             合成 bar 本地缓存目录（默认 ~/.cache/moon；空=禁用；TDengine 模式用）
-spec FILE             外部品种规格 JSON，原子校验后注册/覆盖
-param JSON            策略参数 JSON
-start YYYY-MM-DD      开始日期（CST，含当日；默认 2023-01-01）
-end YYYY-MM-DD        结束日期（CST，不含当日；默认 2026-11-01）
-tf MIN                合成周期（分钟，默认 30）
-equity N              初始权益（默认 100000）
-risk N                单笔风险预算（默认 1000）
-maxlots N             手数上限（默认 0=不限）
-margin-cap PCT        保证金占用上限（占权益百分比，默认 40）
-flat-before MIN       时段结束前强平窗口（默认 30；0=关闭）
-fee-mult N            费率倍数（默认 1）
-tag TAG               统计标签（默认按策略名与输入指纹生成）
-contract CODE         具体合约代码（启用按合约/月份规则）
-out FILE              逐笔明细 CSV 输出
-json                  报告以 JSON 输出到 stdout
-report-json FILE      另存 JSON 报告文件
-verbose               打印策略 signal/log
```

数据源二选一：给了 `-data` 就走本地文件（此时 `-td-*` / `-cache` 不影响结果）；
没给 `-data` 时必须给 `-td-url`，走 TDengine C 接口。`-td-url` 只接受原生
`host[:port]` / `taos://host:port` 形式（默认端口 6030）；`ws://`、`http://`
等 taosadapter/REST 地址会被明确拒绝，全程使用 libtaos 原生协议。

### 示例

以下命令均在仓库根目录执行，使用 `cpp/examples/` 中的示例数据：

```bash
# 单品种：CSV tick -> 合成 1 分钟 bar -> 文本报告
/tmp/opencode/build-cpp/moon_runner \
  -strategy buy_hold -symbol eb -data cpp/examples/ticks_eb.csv \
  -start 2026-08-03 -end 2026-08-04 -tf 1 -flat-before 0 \
  -param '{"stopPct":10}'

# 输出逐笔 CSV 与 JSON 报告
/tmp/opencode/build-cpp/moon_runner \
  -strategy buy_hold -symbol eb -data cpp/examples/ticks_eb.csv \
  -start 2026-08-03 -end 2026-08-04 -tf 1 -flat-before 0 \
  -param '{"stopPct":10}' \
  -out /tmp/opencode/trades.csv -report-json /tmp/opencode/report.json

# 组合：ap + eb 共享一个账户（每个品种用 -data SYMBOL=PATH 标注归属）
/tmp/opencode/build-cpp/moon_runner \
  -strategy buy_hold -symbols ap,eb \
  -data ap=cpp/examples/ticks_ap.csv -data eb=cpp/examples/ticks_eb.csv \
  -start 2026-08-03 -end 2026-08-04 -tf 1 -flat-before 0 \
  -param '{"stopPct":10}'

# JSON tick 数据源 + JSON 报告（可直接 | jq）
/tmp/opencode/build-cpp/moon_runner \
  -strategy tick_breakout -symbol eb -data cpp/examples/ticks_eb.json \
  -start 2026-08-03 -end 2026-08-04 -tf 1 -flat-before 0 -json

# 加载自定义品种规格（demo 品种及 demo2609 合约规则）
/tmp/opencode/build-cpp/moon_runner \
  -spec cpp/examples/spec_demo.json -contract demo2609 \
  -strategy buy_hold -symbol demo -data demo=cpp/examples/ticks_eb.csv \
  -start 2026-08-03 -end 2026-08-04 -tf 1 -flat-before 0 \
  -param '{"stopPct":10}'

# 直连 TDengine C 接口（ctpmonitor 写入的 ctp.market 主连 tick 表）
/tmp/opencode/build-cpp/moon_runner \
  -strategy buy_hold -symbol ap \
  -td-url 192.168.0.2:6030 -td-user root -td-pass 123456 \
  -start 2026-08-03 -end 2026-08-04 -tf 30
# 组合回测同样可用 -symbols ap,eb（共享账户；每个品种各自解析主连子表）
```

## 数据文件格式

### CSV tick

第一行若包含可识别的列名则按表头解析（也支持 Tab / 分号分隔和 UTF-8 BOM），
常见表头：

```text
ts,last,symbol,trading_day,volume,bid1,bid1_vol,ask1,ask1_vol
```

- `ts`：`YYYY-MM-DD HH:MM[:SS]`（CST，UTC+8）或 Unix 秒/毫秒数值。
- `last`：最新价，必须为正数。
- `symbol`、`trading_day`（`YYYYMMDD` 或 `YYYY-MM-DD`）可选；缺省 `trading_day`
  时由 `ts` 按交易日历推导（18:00 后归属下一交易日并跳过周末）。
- `volume`：**累计成交量**。仅当累计量增加时才计入合成 bar 的 OHLC；负增量按 0。
  若文件缺少 volume 或全为 0，runner 会按 tick 序号自动合成累计量（并打印提示），
  使 bar 仍可合成；合成 bar 的第一个 tick 作为基线不贡献 OHLC，因此每根 bar
  至少需要 2 个 tick。
- 盘口：`bid1,bid1_vol,...bid5,bid5_vol` / `ask1,ask1_vol,...`；也支持
  `bids` / `asks` 列放 JSON 数组。缺数量时按大数量处理，仅给价格也视为可成交。
- 可选列：`open,high,low,pre_close,open_interest,upper_limit,lower_limit`。
- 无表头时默认按 `ts,last[,volume|盘口...]` 推断（2 列为 `ts,last`）。

### JSON tick

支持根为 tick 对象数组、`{"ticks":[...]}`、`{"data":[...]}` 或单个 tick 对象：

```json
{
  "ticks": [
    {
      "ts": "2026-08-03 10:00:00",
      "last": 8200,
      "symbol": "eb",
      "trading_day": "20260803",
      "volume": 1,
      "bids": [{"px": 8199, "vol": 20}],
      "asks": [{"px": 8201, "vol": 20}]
    }
  ]
}
```

盘口档位也可写成 `[px, vol]` 数组；`volume` 缺省时同样自动合成。

### 品种归属规则

- 单品种 `-symbol`：文件内无 `symbol` 的匿名 tick 自动归入目标品种；有 `symbol`
  时按文件内代码归池（其他品种的 tick 不参与本次回测），`-data SYMBOL=PATH`
  可显式覆盖文件内的品种归属。
- 组合 `-symbols`：多品种时每个 tick 必须能确定品种（文件内 `symbol` 字段/列，
  或 `-data SYMBOL=PATH`），否则报错；单品种组合可接受匿名 tick。

### TDengine C 接口数据源（ctpmonitor）

- 原生协议直连 `taosd`（默认端口 6030），依赖客户端 `libtaos`；不使用 taosWS /
  REST / taosadapter。
- 启动时查询 `information_schema.ins_tables` 自动解析主连子表：
  `t_<symbol>_+<16位小写hex>`（如 `t_ap_____7f716a7fa417a2e9`），无需手填表名。
- 每个 UTC 日发一条 SQL 拉取 `ctp.<table>` 的 24 列：
  `to_unixtimestamp(ts),last_price,volume,trading_day` + 五档 `bid/ask` 价量；
  `ts` 返回毫秒并转为秒（保留小数），`last/bid/ask` 乘以生效规格的 `mult`
  （CTP 存原始报价，内核用每手名义价；`-spec` / `-contract` 覆盖的乘数会生效）。
- 日缓存 + 并发预取：默认后台并发加载后续 8 天、保留最近 16 天；组合回测自动
  调小为 2 天预取 / 2 天保留。每个 worker 使用独立 libtaos 连接。
- bar 由 tick 按日流式合成（`TickAgg`），不把全区间 tick 一次性放进内存；
  合成结果可写入 `-cache` 目录（路径与 Go 版一致：
  `<symbol>_<period>_<from>_<to>_<mult>_v4.csv`，含 `tradingDay`）。
  后续参数扫描命中缓存时为毫秒级，报告中的 `bar_from_cache` /
  `bar_cache_by_symbol` 会正确标记。
- 合成完 bar 后会主动清空日缓存，再用同一个 `TDFeed` 逐 bar 拉取 tick 撮合；
  内存峰值约为单日 tick + 少量预取窗口。

需要自定义客户端配置目录（无权限写 `/var/log/taos` 且不想用自动回落时）：

```bash
mkdir -p /tmp/taos-client/log /tmp/taos-client/tmp
cat > /tmp/taos-client/taos.cfg <<'EOF'
logDir /tmp/taos-client/log
tempDir /tmp/taos-client/tmp
EOF
/tmp/opencode/build-cpp/moon_runner ... -td-url 127.0.0.1:6030 -td-config /tmp/taos-client
```

#### 本机 Docker 部署 ctpmonitor 时的连接方式

本机 Docker 部署的 ctpmonitor 通常把 TDengine 容器配置为：

- 容器名 `ctpmonitor-tdengine`，hostname/FQDN `tdengine`
- 端口映射 `127.0.0.1:16030 -> 6030`（原生），`127.0.0.1:6041 -> 6041`（taosadapter）

libtaos 原生 C 客户端连上后会按 mnode 返回的节点地址继续访问 `tdengine:6030`，
因此宿主机需要能把 `tdengine` 解析到容器 IP；只配端口映射时，原生客户端可能
报 `rpc network error` / `Version not compatible`（而 taosadapter 6041 没这个
问题，因为它在容器网络内解析）。可在宿主机加一条 hosts 映射：

```bash
CID=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' ctpmonitor-tdengine)
grep -qE '[[:space:]]tdengine$' /etc/hosts || echo "$CID tdengine" | sudo tee -a /etc/hosts
getent hosts tdengine

/tmp/opencode/build-cpp/moon_runner \
  -strategy buy_hold -symbol ap \
  -td-url tdengine:6030 -td-user root -td-pass taosdata \
  -start 2026-12-22 -end 2026-12-23 -tf 30 \
  -cache /tmp/moon-cache
```

也可以直接用容器 IP：`-td-url "$CID:6030"`（仍需 hosts 里的 `tdengine` 解析，
除非在容器网络内运行）。容器重建后 IP 变化时更新 hosts 中的 IP；不要填 6041，
那是 taosadapter WebSocket 端口，不是原生 C 接口端口。若在容器网络内运行
（例如把 runner 放进同一个 Docker network），`-td-url tdengine:6030` 可直接工作。

## 品种规格（-spec / -dump-spec）

内置 93 个国内期货品种规格（交易所、乘数、保证金率、开/平/平今手续费、是否按
成交额计费、夜盘结束时间、日盘结束时间），并支持按合约/月份分化的规则：

```json
{
  "specs": [
    {
      "code": "demo",
      "exchange": "DCE",
      "mult": 10,
      "marginRate": 10,
      "feeOpen": 1,
      "feeClose": 1,
      "feeToday": 0,
      "nightEnd": 0,
      "rules": [
        {"contracts": ["demo2609"], "feeOpen": 2, "feeClose": 2, "feeToday": 2}
      ]
    }
  ]
}
```

- `feeByMoney=true` 时手续费为 `price * lots * rate / 10000`，否则 `lots * rate`；
  最终再乘 `-fee-mult`。
- 规则支持 `contracts`（合约代码，大小写不敏感）、`months`（1..12）或两者组合；
  匹配优先级为 合约+月份 > 合约 > 月份 > 默认值；矛盾/重复的同优先级规则会被
  校验拒绝。使用 `-contract` 时按合约折叠规则。
- `-spec` 先完整校验所有规格再原子注册，任何一项非法（负费率、非法规则等）
  都不会部分生效。
- `-dump-spec` 导出当前全部规格 JSON，格式与 Go 版导出兼容。

## 库 API

策略继承 `moon::Strategy`，通过 `Context` 获取 as-of 历史并下单；回测与组合回测
共用同一个策略实例（组合中按 `ctx.symbol()` 区分品种）：

```cpp
#include "moon/backtest.hpp"
#include "moon/strategy.hpp"

class MyStrategy final : public moon::Strategy {
 public:
  std::string name() const override { return "my"; }
  std::vector<moon::ParamDef> param_spec() const override {
    return {{"stopPct", "止损百分比", 5.0, {}}};
  }
  moon::Status init(const moon::Params& p) override {
    stop_pct_ = p.at("stopPct");
    return moon::Status::ok();
  }
  void on_tick(moon::Context&) override {}
  void on_bar(moon::Context& ctx) override {
    auto bars = ctx.history(1);
    if (ctx.position().is_zero() && !bars.empty()) {
      double stop = bars.back().close * (1.0 - stop_pct_ / 100.0);
      (void)ctx.enter(1, stop, 0.0);
    }
  }
 private:
  double stop_pct_ = 5.0;
};
```

回测：

```cpp
moon::Spec spec = *moon::lookup_spec("eb");
moon::Config cfg;
cfg.spec = spec.effective("");        // 折叠合约规则；无合约时用默认值
cfg.bars = moon::aggregate_ticks(ticks, 60);  // 或自行构造 Bar
cfg.feed = &feed;                     // TickFeed：按 [from,to) 返回 tick
cfg.init_equity = 100000;
cfg.risk_money = 1000;
cfg.bar_seconds = 60;
auto res = moon::run(strategy, cfg);
if (!res) { /* res.error() */ }
```

组合回测使用 `moon::run_portfolio(strategy, cfg)`，配置多个 `SymbolConfig`
（各自的 `Spec` / `Bars` / `Feed` / `contract`），共享初始权益、保证金上限与
手续费账户。

主要模块入口：

- `moon::aggregate_ticks(ticks, period_seconds)` / `TickAgg`
- `moon::trading_day(unix_ts)`、`parse_cst_datetime`、`format_cst_datetime`、
  `trading_session_start`、`in_trading_session`、`flat_window`
- `moon::lookup_spec / register_spec / load_spec_file / dump_specs`
- `moon::calc_stats / max_drawdown / rs / net_per_risk / split_half /
  daily_returns / calc_risk`
- `moon::parse_symbols / build_symbol_outs / build_report / report_json_string /
  write_report_json / write_trades_csv`（runner 报告复用，格式与 Go 版一致）
- `moon::TDFeed::create(...)`（TDengine C 接口 `TickFeed`）、`parse_td_endpoint`、
  `td_bars_cache_path / td_load_bars_cache / td_save_bars_cache`、`td_set_config_dir`
- `moon::Json` 轻量 JSON 解析与序列化（拒绝 NaN/Inf）

## 核心语义

- **as-of 历史**：`OnTick` 中 `history(n)` 不包含当前未收盘 bar；单品种 `OnBar`
  可见当前刚收盘 bar；组合 `history_of(sym, n)` 截断到该事件时刻各品种已收盘 bar。
- **tick 成交**：信号在 bar k 收盘产生，市价单在 bar k+1 第一条 tick 吃对手盘口
  （买吃 ask、卖吃 bid，按档位加权消耗）；无盘口时回落最新价。限价单价格到了才
  成交，并取更优价格；支持跨 tick 挂单、部分成交与撤单（队列上限 16 张）。
- **悲观优先**：同一根 bar 同时触及止损与止盈先记止损；跳空穿越止损按更差价格
  （开盘/盘口）成交；止损永远全平，`tpFrac` 只影响止盈部分平仓。
- **手续费与保证金**：手续费用开/平/平今三档，平今/平昨按各自 `TradingDay`
  判断；保证金按 `price * MarginRate / 100` 计，组合内跨品种共享保证金上限。
- **强平窗口**：`flat_before > 0` 时在日盘/夜盘结束前 N 分钟按 CST 判断并强平。
- **交易时间**：18:00 后的夜盘归属下一交易日并跳过周末；周五夜盘与周一日盘
  共享同一交易日。
- **统计与报告**：R 统计、前后半分组（按回合/开仓 id/旧版 entry_ts+dir 归并）、
  日收益与风险指标（年化、波动、夏普、索提诺、Calmar、最大回撤、活跃日胜率）；
  报告 JSON 字段、省略规则、胜率字段 `win_pct`、CSV 逐笔格式均对齐 Go `runner`。

## 示例文件

- `examples/ticks_eb.csv`、`examples/ticks_ap.csv`：带累计成交量与一档盘口的 CSV tick
- `examples/ticks_eb.json`：JSON tick（`{ticks:[...]}`）
- `examples/spec_demo.json`：自定义品种与合约规则的 `-spec` 示例
