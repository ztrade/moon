# moon Rust

`moon` 期货交易内核的 Rust 实现，与 Go 版本和 `cpp/` 版本保持相同的核心语义。
零外部 crate 依赖（仅标准库）；TDengine 行情通过手写 FFI 调用 `libtaos` 原生 C
接口（不使用 REST / taosWebSocket）。

## 目录结构

```text
rust/
  Cargo.toml
  build.rs              可选探测 libtaos 并链接（TAOS_LIBRARY / TAOS_HOME）
  src/
    lib.rs
    types.rs            Dir/ExitReason/Trade/Tick/Bar/Order/TickFeed 等
    calendar.rs         交易日历、CST 时间解析、交易时段、强平窗口
    aggregate.rs        TickAgg：累计成交量 tick -> bar 合成
    spec.rs             品种规格、规则校验/折叠、原子加载、内置 93 品种
    spec_data.rs        内置品种表（由 moon_runner -dump-spec 生成）
    stats.rs            R 统计、回撤、前后半、日收益与风险指标
    context.rs          Context trait（as-of 历史与下单接口）
    strategy.rs         Strategy trait、参数默认值、策略注册表、内置策略
    backtest.rs         单品种 tick 级回测引擎
    portfolio.rs        组合共享账户回测引擎
    tdengine.rs         TDengine C 接口 TickFeed、日缓存/并发预取、bar 缓存
    runner.rs           报告结构、JSON/CSV 输出、CLI 实现
    bin/moon_runner.rs  CLI 入口
  tests/                单元测试与 CLI 集成测试
  examples/             示例 CSV/JSON tick 与自定义品种规格
```

## 构建与测试

要求：Rust 1.75+（本机使用 1.97），无需任何 crate 依赖。构建产物放到仓库外：

```bash
cd rust
CARGO_TARGET_DIR=/tmp/opencode/target-rust cargo build --release
CARGO_TARGET_DIR=/tmp/opencode/target-rust cargo test --release
# 二进制：
/tmp/opencode/target-rust/release/moon_runner
```

启用 TDengine C 接口需要本机有 `libtaos`：

```bash
# 自动在 /usr/local/taos、/usr/lib、TAOS_HOME 等路径查找；
# 也可以显式指定：
TAOS_LIBRARY=/path/to/libtaos.so \
  CARGO_TARGET_DIR=/tmp/opencode/target-rust cargo build --release
# 关闭 TDengine（仅本地文件数据源）：
MOON_WITH_TAOS=0 CARGO_TARGET_DIR=/tmp/opencode/target-rust cargo build --release
```

与 C++ 版一样，若系统没有 `/etc/taos/taos.cfg`，运行时会自动在
`~/.cache/moon/taos-client` 生成可写 `logDir`/`tempDir` 配置；也可以用
`-td-config DIR` 或 `TAOS_CONFIG_DIR` 指定自定义配置目录。

## CLI：moon_runner

支持与 `cpp/` 版本相同的参数和报告格式：

```bash
moon_runner -h
moon_runner -list
moon_runner -dump-spec

# 本地 CSV/JSON 数据源（示例数据在 rust/examples/）
moon_runner -strategy buy_hold -symbol eb -data examples/ticks_eb.csv \
  -start 2026-08-03 -end 2026-08-04 -tf 1 -flat-before 0 \
  -param '{"stopPct":10}'

# 组合回测（共享账户与保证金）
moon_runner -strategy buy_hold -symbols ap,eb \
  -data ap=examples/ticks_ap.csv -data eb=examples/ticks_eb.csv \
  -start 2026-08-03 -end 2026-08-04 -tf 1 -flat-before 0 -json

# TDengine C 接口直连 ctpmonitor 数据
moon_runner -strategy buy_hold -symbol ap \
  -td-url tdengine:6030 -td-user root -td-pass taosdata \
  -start 2026-12-22 -end 2026-12-23 -tf 30 \
  -cache /tmp/moon-cache
```

内置策略：`buy_hold`、`ma_cross`、`tick_breakout`（参数与 C++ 版一致）。
CLI 参数：`-strategy -symbol -symbols -data -td-url -td-user -td-pass -td-config
-cache -param -start -end -equity -risk -maxlots -margin-cap -flat-before -tf
-fee-mult -tag -contract -spec -out -json -report-json -verbose -list -dump-spec
-h/-help`。

数据源二选一：有 `-data` 时用本地 CSV/JSON 文件；没有 `-data` 时必须给
`-td-url HOST[:PORT]`（原生 `taosd` 地址，默认端口 6030；`ws://`/`http://`
适配器地址会被拒绝）。

TDengine 数据源行为与 C++ 版一致：

- 查询 `information_schema.ins_tables` 自动解析主连子表
  `t_<symbol>_+<16位hex>`；
- 按 UTC 日查询 `ctp.<table>` 的 24 列（时间、最新价、累计量、交易日、五档盘口），
  价格乘以生效规格的 `mult`；
- 日缓存 + 后台并发预取（默认 8 天/保留 16 天，组合回测 2 天/2 天）；
- bar 按日流式合成，支持 `-cache` 本地 CSV 缓存（文件名/列与 Go/C++ 一致）；
- 宿主机直连 Docker 部署的 `ctpmonitor-tdengine` 时，需保证 `tdengine` 这个
  FQDN 能解析到容器 IP（mnode 会返回 `tdengine:6030`），例如：

```bash
CID=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' ctpmonitor-tdengine)
grep -qE '[[:space:]]tdengine$' /etc/hosts || echo "$CID tdengine" | sudo tee -a /etc/hosts
```

## 库 API

```rust
use moon::{backtest, Context, Spec, Strategy, TickFeed};

struct MyStrategy { stop_pct: f64 }

impl Strategy for MyStrategy {
    fn name(&self) -> String { "my".into() }
    fn init(&mut self, params: &moon::Params) -> moon::MoonResult<()> {
        self.stop_pct = *params.get("stopPct").unwrap_or(&5.0);
        Ok(())
    }
    fn on_tick(&mut self, _ctx: &mut dyn Context) {}
    fn on_bar(&mut self, ctx: &mut dyn Context) {
        if let Some(bar) = ctx.history(1).last() {
            let stop = bar.close * (1.0 - self.stop_pct / 100.0);
            let _ = ctx.enter(1, stop, 0.0);
        }
    }
}
```

单品种回测使用 `backtest::run(&mut strategy, backtest::Config::new(spec, bars, &feed))`；
组合回测使用 `portfolio::run_portfolio(&mut strategy, portfolio::PortfolioConfig::new(symbols))`。
核心语义（as-of 历史、tick 盘口成交、悲观优先、手续费/保证金、交易日与强平窗口、
组合共享账户、统计与风险指标、报告 JSON/CSV 字段）均对齐 Go/C++ 实现。

## 示例文件

- `examples/ticks_eb.csv`、`examples/ticks_ap.csv`
- `examples/ticks_eb.json`
- `examples/spec_demo.json`
