# Go 代码审查 · 2026-12-29

## 修复复测

本次已修复清单中的 **49 项**，包括 P1 高 28 项、P2 中 19 项、P3 低 2 项。2026-12-29 的最终复测覆盖 8 个 Go 包、352 个顶层测试，含 53 个专项审查测试。开启竞态检测并打乱测试顺序，连续运行两轮，每轮全部通过。含审查用例的 `go vet` 通过。[修复后测试结果](fixed-results.txt)

| 编号 | 复核结果 |
| --- | --- |
| 01–46 | 原报告的复现用例全部通过。冻结止损既覆盖柜台快照冻结，也覆盖已有平仓单占满可平量、触发止损后撤单的情况。 |
| 47 | 按交易日提取合约行情。在本地 SQLite 内存表上执行生产聚合 SQL，周一交易日返回上周五 21:00 的首笔行情和周一收盘持仓量。TDengine 函数用等值实现代替，尚未连接真实 TDengine。 |
| 48 | 在锁内复制预热清单。在启动预热和行情订阅两个阶段分别插入新合约，两项并发回归通过。 |
| 49 | 订单超过 5,000 行后仍可撤活动单，淘汰终态行时同步释放其元数据。跨交易日重放已过期成交不会恢复旧持仓。两项回归通过。 |

**第 19 项的对账规则。** 适配器知道柜台实际采样时刻时可填写 `BrokerEvent.PositionAsOf`。原复现补入了场景描述中的采样时刻，仍断言两笔各 1 手的成交合计为 2 手。CTP 回报缺少采样时刻时，同价同量的两笔开仓可能无法区分。引擎通过 `UnconfirmedLong` 或 `UnconfirmedShort` 展示可能多出的数量，按上界预留风险，暂停该合约开仓，等新的柜台快照确认。已覆盖实际持仓为 1 手和 2 手，也覆盖成交先于快照到达。[专项测试](testdata/live_test.go#L516)

第 19 项复核时新增 8 个用例，覆盖外部账户成交、秒级时间戳，以及成交先到和快照先到两种顺序。补修前 6 个用例少预留了 1 手。现在即使已知采样时刻，若秒级成交时间仍可能落在采样时刻两侧，引擎也会按可能的最大持仓预留，直至新快照确认。8 个用例已加入日常 Go 测试并全部通过。[回归用例](../../live/reconcile_audit_test.go#L11)

**第 40 项的首日主力规则。** 样本没有上一交易日数据时，在开盘已知的合约中按代码顺序选第一个。之后按收盘指标和配置的连续领先天数切换。TDengine 路径使用各合约首笔行情时刻判定开盘可见性。直接构造 `RollDay` 时，`FirstTick` 为零表示调用方确认该合约在开盘时已知。

## 修复前审查记录

以下条目保留修复前的触发条件、观测结果和当时的源码行号。原审查列出 49 项，其中 6 项来自上次报告，另有 43 项新增。46 项有可执行用例，最后 3 项来自源码检查。

审查基于 `9fb9051` 及当时工作区的未提交修改，覆盖 Go 门面、共享核心、实盘、CTP 行情与交易适配器、历史行情、单品种及组合回测、换月、缓存与两个 runner。最后核对时间为北京时间 12:45。生产代码与现有测试共 90 个 Go 文件，按路径和内容计算的审查版本指纹为 `2e4d537f49f55377`。新增发现的时间不能用来判断缺陷源自哪次提交。

| 等级 | 本报告采用的影响标准 |
| --- | --- |
| P1 高 | 可发出违反配置的交易指令、失去持仓保护、实质性记错仓位，或使关键回测结论失真。 |
| P2 中 | 特定并发时序、配置或输入下出现拒单、状态错误、延迟或可恢复的数据错误。 |
| P3 低 | 需误用只读视图，或长时间积累后才体现的资源问题。 |

测试环境为 Linux amd64、Go 1.27.4、CGO 开启。柜台、策略、行情流和 HTTP 返回使用本地测试数据。CTP 项使用项目依赖的适配器代码，没有接入真实账户、发送实盘订单或查询真实 TDengine。下文写“报出”代表请求到达模拟柜台，交易所是否接受需要与本地错误区分。

## 上次的 6 项

| 编号 | 等级 | 触发条件与实际影响 | 实现及复现用例 |
| --- | --- | --- | --- |
| 01 | P1 | **仓位全被冻结时，已经触发的止损会丢失**。1 手多仓带止损 95，报价跌到 94 时可平量为 0。随后解冻，价格回到 101，连追单检查也没有发出平仓单。触发当刻提前返回，没有记录待执行止损。 | [live/risk.go:439](../../live/risk.go#L439)<br>[TestReviewFreezeAtStop](testdata/previous_test.go#L11) |
| 02 | P1 | **全品种止损不会被后来的标签仓位继承**。先设全品种止损 95，再收到带手动标签的开仓成交。价格跌至 94 时，总持仓仍展示 95，标签仓的止损为 0，模拟柜台收到 0 笔平仓单。 | [live/risk.go:1297](../../live/risk.go#L1297)<br>[TestReviewGlobalStops](testdata/previous_test.go#L91) |
| 03 | P1 | **已平仓后，迟到的开仓明细重新增加持仓**。持仓快照先反映外部开仓，随后收到平仓，再补到原来那笔开仓明细。柜台已平，本地又出现 1 手多仓。 | [live/exec.go:1646](../../live/exec.go#L1646)<br>[TestReviewLateOpenAlreadyClosed](testdata/previous_test.go#L28) |
| 04 | P1 | **重启恢复时，昨仓的标签和止损会套到今仓**。状态文件有两笔不同交易日的仓位，柜台只剩 1 手今仓。恢复按方向和旧记录顺序取第一笔，把策略今仓的止损 98 恢复成手动昨仓的 80。 | [live/state.go:155](../../live/state.go#L155)<br>[TestReviewRestoreDate](testdata/previous_test.go#L48) |
| 05 | P2 | **新外部平仓单被当成旧快照里已计入的冻结量**。快照有 2 手，其中 1 手已冻结。快照之后又来一笔新的 1 手外部平仓委托，本地仍允许再报 1 手。复现到额外委托送达模拟柜台。 | [live/exec.go:414](../../live/exec.go#L414)<br>[TestReviewNewExternalFreeze](testdata/previous_test.go#L77) |
| 06 | P1 | **其他策略平掉本策略仓位后，账本留下幽灵仓**。本策略开 1 手，来自另一个策略标识的外部平仓成交平掉这手。总持仓为 0，策略标签仍有 1 手，已平交易记录为空。 | [live/exec.go:2797](../../live/exec.go#L2797)<br>[TestReviewOtherStrategyCloses](testdata/previous_test.go#L67) |

## 实盘委托和风控

| 编号 | 等级 | 触发条件与实际影响 | 实现及复现用例 |
| --- | --- | --- | --- |
| 07 | P1 | **保护性平仓接口在只减仓模式下仍能开仓**。调用公开的 `PlaceProtectiveOrder` 并传入 `OffsetOpen`，即使开启 `ReduceOnly`，模拟柜台仍收到有效的买开委托。该接口直接使用了跳过常规风控的提交路径。 | [live/api.go:47](../../live/api.go#L47)<br>[live/exec.go:845](../../live/exec.go#L845)<br>[TestReviewProtectiveOpen](testdata/live_test.go#L22) |
| 08 | P1 | **未知开平标志跳过只减仓检查，CTP 默认编码成开仓**。手工单传 `Offset(99)`，在只减仓模式下仍送达模拟柜台。下游 `offsetFlag` 对未知值返回开仓代码 `0`。后一段由适配器源码核对。 | [live/exec.go:798](../../live/exec.go#L798)<br>[live/ctp/broker.go:2158](../../live/ctp/broker.go#L2158)<br>[TestReviewInvalidOrder/unknown_offset](testdata/live_test.go#L30) |
| 09 | P2 | **手工委托接受 NaN 价格**。`PlaceManualOrder` 接受 `math.NaN()` 并送进模拟柜台。下单前的大小比较和价格对齐都没拦住该值，调用方收到提交成功。 | [live/exec.go:807](../../live/exec.go#L807)<br>[TestReviewInvalidOrder/NaN_price](testdata/live_test.go#L30) |
| 10 | P1 | **开仓状态先报全成时，最大持仓限制可被突破**。最大持仓设 1 手。第一单回报全成，成交明细和持仓快照还没到，第二笔买开 1 手也通过。该窗口内，第一手既没计入活动挂单，也没计入持仓。 | [live/exec.go:352](../../live/exec.go#L352)<br>[TestReviewFilledOpenLimit](testdata/live_test.go#L48) |
| 11 | P1 | **多笔未成交开仓单可以重复使用同一份保证金额度**。策略当前可用额度为 10.1，每笔开仓需 10。在持仓与资金尚未更新时，连续两笔开仓都报出。两笔若均成交，预计占用 20，超过配置上限。 | [live/exec.go:321](../../live/exec.go#L321)<br>[TestReviewMarginReservation](testdata/live_test.go#L60) |
| 12 | P1 | **只读盯盘会向柜台撤单**。只读引擎接收到已有挂单后触发 `TriggerRiskStop`，模拟柜台收到对该挂单的撤单请求。接入已有账户做只读监控时同样会经过这里。 | [live/risk.go:916](../../live/risk.go#L916)<br>[live/exec.go:1021](../../live/exec.go#L1021)<br>[TestReviewReadOnlyCancels](testdata/live_test.go#L71) |
| 13 | P1 | **触发全局风控后，在途开仓的迟到成交没有被平掉**。风控先撤开仓单，当时持仓为 0。撤单确认前收到这笔开仓的成交，下一笔行情和追单检查后，仍持多 1 手、风控状态已触发、平仓请求为 0。 | [live/risk.go:982](../../live/risk.go#L982)<br>[live/risk.go:924](../../live/risk.go#L924)<br>[TestReviewRiskStoppedLateOpen](testdata/live_test.go#L81) |
| 14 | P1 | **策略开仓成交价跳过止损时，保护价被清零**。策略买入限价 101、止损 95，实际以 90 成交。下一笔报价 89 时仍持有多仓，止损已经清零，也没有发出平仓单。 | [live/exec.go:2747](../../live/exec.go#L2747)<br>[TestReviewGapThroughStop](testdata/live_test.go#L434) |
| 15 | P2 | **全平在旧平仓单撤单确认前再次提交相同仓量**。郑商所通用平仓场景中，账户只有 1 手，多仓已有 1 手待平。`FlattenAll` 撤原单后立刻再报平 1 手。复现到两笔请求，柜台对第二笔的处理取决于真实冻结状态。 | [live/risk.go:946](../../live/risk.go#L946)<br>[TestReviewFlattenActiveClose](testdata/live_test.go#L99) |
| 16 | P1 | **外部订单先来部分成交时，剩余挂单被当成全成**。先到 1 手成交，系统临时生成一笔 1/1 的全成单。随后真实委托回报为 1/4 部分成交，状态仍锁定为全成，剩余 3 手在风险计算中预留为 0。 | [live/exec.go:1152](../../live/exec.go#L1152)<br>[TestReviewSyntheticPartial](testdata/live_test.go#L289) |
| 17 | P1 | **不同交易所的相同委托系统号合并成同一订单**。给郑商所和上期所各推一笔订单，合约、方向、本地 ID 均不同，仅 `OrderSysID` 相同，最后只留下一行。CTP 的系统号索引也缺少交易所维度。 | [live/exec.go:1108](../../live/exec.go#L1108)<br>[live/ctp/broker.go:1509](../../live/ctp/broker.go#L1509)<br>[TestReviewOrderIDsAcrossExchanges](testdata/live_test.go#L127) |
| 18 | P1 | **订单历史达到上限会把仍在挂着的单子挤掉**。先挂 1 笔，再接收 5,000 笔终态订单。原挂单从活动检查和撤单查找使用的切片消失，按原 ID 撤单返回“委托不存在”。 | [live/exec.go:1115](../../live/exec.go#L1115)<br>[live/exec.go:1014](../../live/exec.go#L1014)<br>[TestReviewExpiredActiveOrder](testdata/live_test.go#L139) |

## 实盘对账、标签和恢复

| 编号 | 等级 | 触发条件与实际影响 | 实现及复现用例 |
| --- | --- | --- | --- |
| 19 | P1 | **查询处理中发生两笔同价开仓时，本地会少记一手**。柜台快照采样时已包含一笔外部买开。采样后、响应到达前，本地另有同价同量的买开成交。先交付快照，再交付本地成交，实际应为 2 手，本地只记 1 手。该窗口缺少能区分两笔成交的快照标识，直到后续对账前，风控会低估持仓。 | [live/exec.go:1632](../../live/exec.go#L1632)<br>[live/exec.go:1653](../../live/exec.go#L1653)<br>[TestReviewDistinctFillsInQueryWindow](testdata/live_test.go#L489) |
| 20 | P1 | **首次持仓快照前的平仓成交丢失交易回合并恢复错标签**。磁盘有策略仓、手动仓各 1 手。启动对账期间先到策略平仓成交，再到只剩手动仓的快照。成交被标记为已处理，回合为空，余仓恢复成策略仓。 | [live/exec.go:2609](../../live/exec.go#L2609)<br>[live/exec.go:2799](../../live/exec.go#L2799)<br>[live/state.go:151](../../live/state.go#L151)<br>[TestReviewStateStopsBeforeStartupClose](testdata/live_test.go#L395) |
| 21 | P1 | **日内因止损次数触发的停开仓状态在重启后消失**。将每日策略止损上限设为 1，成交后确认该策略品种已停开仓。使用同一状态文件在同一交易日新建引擎，停开仓标志消失。 | [live/state.go:15](../../live/state.go#L15)<br>[live/risk.go:1172](../../live/risk.go#L1172)<br>[TestReviewRiskStateSurvivesRestart](testdata/live_test.go#L410) |
| 22 | P1 | **跨标签的通用平仓挂单会占光策略自己的可平量**。策略有 3 手、手动有 2 手，手动通用平仓挂 3 手，按标签顺序占手动 2 手和策略 1 手。策略此时仍可平 2 手，但 `ExitAll()` 没有报出任何平仓单。 | [live/risk.go:350](../../live/risk.go#L350)<br>[TestReviewGenericCloseScope](testdata/live_test.go#L329) |
| 23 | P2 | **手动标签触发止损会让独立策略也进入当日停开仓状态**。手动和策略用不同标签。只平手动标签的止损单成交后，在每日策略止损上限为 1 时，策略品种也被标记为停开仓。 | [live/risk.go:1126](../../live/risk.go#L1126)<br>[TestReviewScopedStopCooldown](testdata/live_test.go#L153) |
| 24 | P2 | **策略取名为 manual 时，策略撤单会撤掉界面手工单**。配置独立的策略和外部标签，策略名为 `manual`。策略调用 `CancelAll()` 后，模拟柜台收到针对界面手动单的撤单。撤单筛选直接比较策略名。 | [live/exec.go:999](../../live/exec.go#L999)<br>[TestReviewReservedStrategyNameCancelsManual](testdata/live_test.go#L310) |
| 25 | P2 | **普通平仓后的今昨仓分布在两本账里相反**。初始今昨各 1 手，收到普通平仓 1 手。总持仓和明细簿都剩 1，但持仓视图剩昨仓，明细簿剩今仓。后续按日期拆单或归算费用会读到冲突数据。 | [live/exec.go:2558](../../live/exec.go#L2558)<br>[live/exec.go:2799](../../live/exec.go#L2799)<br>[TestReviewReconcileRealizedDates](testdata/live_test.go#L299) |

## 行情、启动和配置

| 编号 | 等级 | 触发条件与实际影响 | 实现及复现用例 |
| --- | --- | --- | --- |
| 26 | P1 | **交易事件通道已经关闭，引擎仍报告就绪**。初始资金和持仓快照之后立即关闭柜台事件通道，`Start` 返回成功。运行中的接收循环遇到相同关闭也只停读该通道，仍然处理行情和策略。 | [live/engine.go:663](../../live/engine.go#L663)<br>[live/engine.go:766](../../live/engine.go#L766)<br>[TestReviewCloseAfterBrokerStreamEnded](testdata/live_test.go#L175) |
| 27 | P2 | **两个调用方并发启动时，第二个会收到虚假的成功结果**。第一个 `Start` 仍在等待行情连接时第二个 `Start` 返回成功。复现中第一次连接最终失败，引擎没有启动。 | [live/engine.go:549](../../live/engine.go#L549)<br>[TestReviewConcurrentStart](testdata/live_test.go#L470) |
| 28 | P2 | **在启动订阅窗口新增的合约可能永远收不到订阅**。在初始订阅拿到合约清单后、引擎设为就绪前调用 `AddSymbols`。新增合约已注册，启动成功，但 feed 只收到了原有合约，重复新增也会被幂等跳过。 | [live/engine.go:461](../../live/engine.go#L461)<br>[live/engine.go:599](../../live/engine.go#L599)<br>[TestReviewAddSymbolDuringStart](testdata/live_test.go#L370) |
| 29 | P1 | **迟到行情可以倒退最新价，并进入策略和止损判断**。先推最新价 101，再推时间早一分钟的报价 80。快照里的最新时间和价格都回退，随后该报价进入估值、风控与策略回调。复现确认了快照回退。 | [live/engine.go:880](../../live/engine.go#L880)<br>[live/engine.go:894](../../live/engine.go#L894)<br>[TestReviewOlderTickRewindsQuote](testdata/live_test.go#L201) |
| 30 | P2 | **新周期只有零增量报价时，上一根已完成 K 线不收盘**。上一分钟有成交，下一分钟已经来了报价但累计成交量不变。聚合器提前返回，`OnBar` 回调次数为 0，策略要等后续有量行情才能看到前一根。 | [live/agg.go:39](../../live/agg.go#L39)<br>[TestReviewBarCloseOnIdleQuote](testdata/live_test.go#L188) |
| 31 | P2 | **保留旧回调上下文后，读持仓会看到后来的成交**。保存空仓时的 `Context`，后续成交后再读旧对象，实盘显示 1 手，单品种回测显示 90 手。组合回测 `Position()` 同样直接读当前对象。此项针对旧引用上的持仓读取。 | [live/ctx.go:103](../../live/ctx.go#L103)<br>[backtest/ctx_impl.go:84](../../backtest/ctx_impl.go#L84)<br>[backtest/portfolio_ctx.go:88](../../backtest/portfolio_ctx.go#L88)<br>[TestReviewSavedPosition](testdata/live_test.go#L211)<br>[TestReviewSavedBacktestPosition](testdata/backtest_test.go#L11) |
| 32 | P2 | **实盘命令行配置无法传入策略和外部持仓标签**。JSON 指定 `default_tag`、`external_tag` 后会被配置解析静默忽略，构造 `LiveConfig` 时也没有传入这两个值。依赖 runner 配置归属隔离的部署会使用默认空标签。 | [live/runner/runner.go:56](../../live/runner/runner.go#L56)<br>[live/runner/runner.go:286](../../live/runner/runner.go#L286)<br>[TestReviewRunnerTags](testdata/runner_test.go#L11) |
| 33 | P2 | **HTTP 历史预热接受完全落在请求区间之外的数据**。秒和毫秒两种请求都返回 2000 年的 K 线。`Bars` 判定两批数据均不与近期区间重叠，最后仍将旧数据作为有效预热结果返回。 | [live/history/http.go:83](../../live/history/http.go#L83)<br>[TestReviewOutOfRangeHistory](testdata/history_test.go#L20) |

## CTP 行情和交易适配器

| 编号 | 等级 | 触发条件与实际影响 | 实现及复现用例 |
| --- | --- | --- | --- |
| 34 | P1 | **强平、强减、本地强平的成交被翻译成开仓**。用 CTP 的三种合法开平标志 `2`、`5`、`6` 调适配器，三者全部得到 `OffsetOpen`。例如卖平多仓回报会被引擎当作卖开空仓处理。 | [live/ctp/broker.go:2162](../../live/ctp/broker.go#L2162)<br>[TestReviewCTPForcedClose](testdata/ctp_test.go#L14) |
| 35 | P1 | **同一交易所跨交易日复用成交号时，第二笔成交可能被去重**。连续两个交易日分别推相同交易所、成交号和方向的回报，适配器生成了相同的成交 ID。持续运行的引擎通过该 ID 去重，会跳过第二笔。 | [live/ctp/broker.go:2211](../../live/ctp/broker.go#L2211)<br>[live/exec.go:2566](../../live/exec.go#L2566)<br>[TestReviewCTPTradingDayIDs](testdata/ctp_test.go#L22) |
| 36 | P1 | **柜台事件队列满时直接丢弃成交回报**。用日志事件填满适配器队列后送入一笔成交，发送函数返回，排空队列也找不到这笔成交。后续查询能否补回取决于订单是否仍可识别。 | [live/ctp/broker.go:598](../../live/ctp/broker.go#L598)<br>[TestReviewCTPEventBacklog](testdata/ctp_test.go#L101) |
| 37 | P1 | **动态订阅合约缺乘数元数据，行情价格单位会错**。同一 rb 合约、原始报价 101，启动时配置乘数 10 得到每手价 1010，运行期新增且不在 feed 初始化目录中只得到 101。`AddSymbols` 只把合约名传给行情订阅。 | [live/ctp/feed.go:489](../../live/ctp/feed.go#L489)<br>[live/engine.go:463](../../live/engine.go#L463)<br>[TestReviewCTPDynamicMultiplier](testdata/ctp_test.go#L73) |
| 38 | P2 | **其他客户端新挂的委托不会立即进入本地活动委托**。对未知本地引用推送一笔来自其他会话的活动委托，`OnRtnOrder` 没有发出委托事件。直到后续查询补到之前，本地活动单与冻结判断可能滞后。 | [live/ctp/broker.go:1533](../../live/ctp/broker.go#L1533)<br>[TestReviewCTPExternalWorking](testdata/ctp_test.go#L39) |
| 39 | P2 | **CTP 缺少交易日时，周五夜盘被归入周五**。周五 21:15，`TradingDay` 为空而 `ActionDay` 是周五。适配器直接填入周五，覆盖引擎按夜盘推导下一交易日的机会。测试日期的下一交易日为周一。 | [live/ctp/feed.go:500](../../live/ctp/feed.go#L500)<br>[TestReviewCTPQuoteDayFallback](testdata/ctp_test.go#L53) |

## 回测、换月和指标

| 编号 | 等级 | 触发条件与实际影响 | 实现及复现用例 |
| --- | --- | --- | --- |
| 40 | P1 | **初始主力合约使用首日收盘数据，产生前视偏差**。保持开盘时刻和其余输入不变，仅改首日收盘持仓量，生成的换月表就把当日上午使用的合约从 ap2705 改成 ap2701。影响包含样本首日且用该规则决定初始合约的回测。 | [backtest/rollgen.go:146](../../backtest/rollgen.go#L146)<br>[TestReviewRollCausality](testdata/backtest_test.go#L50) |
| 41 | P1 | **共享 K 线缓存没有包含实际合约乘数覆盖规则**。品种基础乘数和换月表保持不变，单独把真实合约的有效乘数从 10 改为 20。同一窗口重算收盘价为 2020，命中旧缓存返回 1010。 | [backtest/cache.go:114](../../backtest/cache.go#L114)<br>[TestReviewRollCacheMultiplier](testdata/backtest_test.go#L68) |
| 42 | P1 | **回测遗漏权益归零当天的全部亏损**。初始权益 100，两个交易日收盘权益依次为 110 和 0。单品种、组合的日收益都只返回 +10%，缺少 −100%。基于这串收益计算的绩效指标会失真。 | [core/risk.go:104](../../core/risk.go#L104)<br>[backtest/portfolio.go:1272](../../backtest/portfolio.go#L1272)<br>[TestReviewZeroEquityReturn](testdata/backtest_test.go#L96) |
| 43 | P2 | **单品种 Run 可使用区间外的 K 线触发止损**。直接调用 `Run` 时传入一根起点等于 `To` 的额外 K 线。该根的 tick 被裁掉，区间外的最低价却触发兜底止损，生成了结束时间之后的交易。前提是调用方传入比区间更宽的 `Bars`。 | [backtest/engine.go:853](../../backtest/engine.go#L853)<br>[backtest/engine.go:509](../../backtest/engine.go#L509)<br>[TestReviewBarOutsideRange](testdata/backtest_test.go#L107) |
| 44 | P2 | **并发回测写同一缓存文件会发生临时文件冲突**。12 个写入者向同一路径保存 K 线，各自使用同一个 `.tmp` 路径。本次有 11 次重命名失败。上层 `BarsCached` 丢弃写入错误。复现确认了保存失败。 | [backtest/cache.go:80](../../backtest/cache.go#L80)<br>[backtest/cache.go:125](../../backtest/cache.go#L125)<br>[TestReviewConcurrentCacheWriters](testdata/backtest_test.go#L128) |
| 45 | P2 | **并行回测共享未指定版本的换月表会发生数据竞争**。程序构造 `Version == 0` 的换月表，两个调用方同时校验。Go 竞态检测器定位到 `Validate` 同时读写 `Version`。`Run` 对共享指针也会执行该校验。 | [core/roll.go:148](../../core/roll.go#L148)<br>[backtest/engine.go:214](../../backtest/engine.go#L214)<br>[TestReviewConcurrentScheduleValidation](testdata/backtest_test.go#L155) |
| 46 | P3 | **对只读 tick 窗口执行 append 可以覆盖下一笔缓存行情**。单日零复制视图保留了后续元素的容量。对返回窗口追加报价 888，再通过普通 `Ticks` 接口读取下一窗口，原报价 101 已变为 888。触发条件是调用方在标作只读的视图上追加。 | [backtest/tick_view.go:13](../../backtest/tick_view.go#L13)<br>[TestReviewViewAppend](testdata/backtest_test.go#L29) |

## 静态检查项

| 编号 | 等级 | 触发条件与实际影响 | 实现及复现用例 |
| --- | --- | --- | --- |
| 47 | P2 | **周一交易日的换月查询窗口漏掉上一周五的夜盘**。`QueryTDengineRollDays` 按交易日减一个自然日设下界。周一的下界是周日零点，带周一交易日的周五 21:00 行情落在过滤范围外。若该日切换合约，`first(ts)` 得到的切换时刻将推迟。 | [backtest/rollgen.go:260](../../backtest/rollgen.go#L260)<br>[backtest/rollgen.go:173](../../backtest/rollgen.go#L173) |
| 48 | P2 | **启动预热遍历的合约清单与动态新增缺少同一把锁**。`loadHistory` 在锁外遍历 `e.codes`，初始订阅也在加锁前读取其长度。`AddSymbols` 同时可追加并排序该切片。并发调用时存在未同步读写，此项独立于已复现的漏订阅时序。 | [live/engine.go:700](../../live/engine.go#L700)<br>[live/engine.go:593](../../live/engine.go#L593)<br>[live/engine.go:448](../../live/engine.go#L448) |
| 49 | P3 | **长时间运行时订单元数据与成交去重集合持续增长**。引擎限制了展示订单行数，但每个新本地委托、策略意图或唯一成交 ID 仍可向 `orderMeta`、`intentClients`、`appliedFills` 增加条目。未找到按终态或交易日回收这些索引的路径。影响大小取决于单进程运行时间与成交量。 | [live/exec.go:916](../../live/exec.go#L916)<br>[live/exec.go:94](../../live/exec.go#L94)<br>[live/exec.go:2609](../../live/exec.go#L2609) |

## 修复前已通过的两个场景

- **本地成交已包含在持仓快照中。** 开仓和平仓各测一次，成交分别发生在查询前、查询中、查询后，再枚举持仓快照、委托状态和成交明细三者的 6 种到达顺序。之前有 3 种把 1 手开仓计了两次，最后复测 36/36 通过。清单中的“同价开仓少记”对应另一种输入事实，快照只包含单独一笔外部成交，本地成交发生在柜台采样之后。[36 种时序](testdata/live_test.go#L224)
- **已撤委托后收到旧的已报回报。** 更新后的代码保留已撤终态，替换平仓单可以提交。[TestReviewTerminalOrderReopened](testdata/live_test.go#L111)

## 验证与复跑

修复前，日常测试和 `go vet` 通过，附加审查的 48 个顶层测试中有 46 个失败。修复后，原 48 个和新增的 5 个审查测试均通过。审查用例通过 Go overlay 加载。在仓库根目录运行以下命令可复跑日常和专项测试。[修复前结果](results.txt) · [修复后结果](fixed-results.txt)

```sh
ctp_lib="$(go env GOMODCACHE)/github.com/ztrade/ctp@v0.0.6/libs/linux64"
go test ./... -exec "env LD_LIBRARY_PATH=$ctp_lib" \
  -overlay doc/go-review-20261229/overlay.json -race -shuffle=on -count=2
go vet -overlay doc/go-review-20261229/overlay.json ./...
```
