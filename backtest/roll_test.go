package backtest

import (
	"math"
	"testing"
)

func rollSpecForTest() Spec {
	f := func(v float64) *float64 { return &v }
	return Spec{
		Code: "ap", Exchange: "CZCE", Mult: 1, MarginRate: 10,
		FeeOpen: 1, FeeClose: 2, FeeToday: 3, NightEnd: 0,
		Rules: []SpecRule{{
			Contracts: []string{"AP2605"},
			FeeOpen:   f(5), FeeClose: f(6), FeeToday: f(7),
		}},
	}
}

func rollBarsForTest() []Bar {
	return []Bar{
		{Start: ts("2026-12-10 10:00"), Contract: "AP2601", TradingDay: 20261210, Open: 100, High: 100, Low: 100, Close: 100},
		{Start: ts("2026-12-10 10:01"), Contract: "AP2601", TradingDay: 20261210, Open: 105, High: 105, Low: 105, Close: 105},
		{Start: ts("2026-12-10 10:02"), Contract: "AP2605", TradingDay: 20261210, Open: 115, High: 116, Low: 115, Close: 116},
		{Start: ts("2026-12-10 10:03"), Contract: "AP2605", TradingDay: 20261210, Open: 116, High: 116, Low: 116, Close: 116},
	}
}

func rollScheduleForTest() *RollSchedule {
	return &RollSchedule{
		Version: 1, Symbol: "ap", Initial: "AP2601",
		Coverage: RollCoverage{From: "2026-12-01", To: "2026-12-31"},
		Rolls: []Roll{{
			TradingDay: 20261210, SwitchTs: ts("2026-12-10 10:02"),
			Old: "AP2601", New: "AP2605", Reason: "test_roll",
		}},
	}
}

func rollTicksForTest(newPx float64) []Tick {
	t0, t1, t2a, t2b, t3 :=
		ts("2026-12-10 10:00")+45, ts("2026-12-10 10:01")+15,
		ts("2026-12-10 10:02")+15, ts("2026-12-10 10:02")+45,
		ts("2026-12-10 10:03")+15
	return []Tick{
		{Ts: float64(t0), Contract: "AP2601", TradingDay: "20261210", Last: 100, Bids: lv(100, 100), Asks: lv(100, 100)},
		{Ts: float64(t1), Contract: "AP2601", TradingDay: "20261210", Last: 105, Bids: lv(105, 100), Asks: lv(105, 100)},
		{Ts: float64(t2a), Contract: "AP2605", TradingDay: "20261210", Last: newPx, Bids: lv(newPx, 100), Asks: lv(newPx, 100)},
		{Ts: float64(t2b), Contract: "AP2605", TradingDay: "20261210", Last: newPx + 1, Bids: lv(newPx+1, 100), Asks: lv(newPx+1, 100)},
		{Ts: float64(t3), Contract: "AP2605", TradingDay: "20261210", Last: 116, Bids: lv(116, 100), Asks: lv(116, 100)},
	}
}

func TestRollForceFlatNoPhantomPnLAndContractFees(t *testing.T) {
	bars := rollBarsForTest()
	sched := rollScheduleForTest()
	feed := &mockFeed{all: rollTicksForTest(115)}
	enteredNew := false
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 95, 0) // AP2601 开多，次根成交 105
		}
		if i == 2 && !enteredNew {
			enteredNew = true
			if got := c.(ContractContext).Contract(); got != "AP2605" {
				t.Fatalf("换月后 Contract=%q，应为 AP2605", got)
			}
			_, _ = c.Enter(1, 100, 0) // 新合约 AP2605 开多，次根成交 113
		}
	}}
	cfg := baseCfg(bars)
	cfg.Spec = rollSpecForTest()
	cfg.Feed = feed
	cfg.MaxLots = 1
	cfg.Contract = ""
	cfg.RollSchedule = sched
	cfg.RollMode = RollFlat
	cfg.AdjustMode = AdjustDiff
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rolls) != 1 {
		t.Fatalf("应记录 1 次换月，得 %+v", res.Rolls)
	}
	rr := res.Rolls[0]
	if rr.Old != "AP2601" || rr.New != "AP2605" || rr.Action != "flat" || rr.Lots != 1 || rr.OldPx != 105 {
		t.Fatalf("换月记录错误：%+v", rr)
	}
	if len(res.Trades) != 2 {
		t.Fatalf("应有旧合约平仓 + 新合约交易 2 腿，得 %+v", res.Trades)
	}
	oldTr, newTr := res.Trades[0], res.Trades[1]
	if oldTr.Reason != ExitRoll || oldTr.Contract != "AP2601" || oldTr.EntryPx != 105 || oldTr.ExitPx != 105 {
		t.Fatalf("旧合约应换月强平在 105（不能拿新合约 115 平仓）：%+v", oldTr)
	}
	if oldTr.Fees != 4 { // 开 1 + 平今 3
		t.Errorf("旧合约费率应按 AP2601 生效（1+3=4），得 %.2f", oldTr.Fees)
	}
	if newTr.Contract != "AP2605" || newTr.EntryPx != 116 || newTr.ExitPx != 116 {
		t.Fatalf("新合约交易记录错误：%+v", newTr)
	}
	if newTr.Fees != 12 { // 开 5 + 平今 7（AP2605 规则覆盖）
		t.Errorf("新合约费率应按 AP2605 规则生效（5+7=12），得 %.2f", newTr.Fees)
	}
	// 换月跳空 105→115 不能变成旧仓盈亏
	if math.Abs(oldTr.R) > 1e-9 {
		t.Errorf("旧仓 R 应为 0，得 %.4f", oldTr.R)
	}
}

func TestRollTransferCostsAndStopShift(t *testing.T) {
	bars := rollBarsForTest()
	sched := rollScheduleForTest()
	feed := &mockFeed{all: rollTicksForTest(115)}
	var histBefore, histAfter []Bar
	s := &testStrat{fn: func(i int, c Context) {
		switch i {
		case 0:
			_, _ = c.Enter(1, 95, 0)
		case 1:
			histBefore = c.History(1)
		case 2:
			histAfter = c.History(2)
		}
	}}
	cfg := baseCfg(bars)
	cfg.Spec = rollSpecForTest()
	cfg.Feed = feed
	cfg.MaxLots = 1
	cfg.Contract = ""
	cfg.RollSchedule = sched
	cfg.RollMode = RollTransfer
	cfg.AdjustMode = AdjustDiff
	res, err := Run(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rolls) != 1 {
		t.Fatalf("应记录 1 次换月：%+v", res.Rolls)
	}
	rr := res.Rolls[0]
	if rr.Action != "transfer" || rr.OldPx != 105 || rr.NewPx != 115 || rr.Lots != 1 {
		t.Fatalf("移仓记录错误：%+v", rr)
	}
	if len(res.Trades) != 2 {
		t.Fatalf("移仓应产生旧仓平仓腿 + 新仓最终平仓腿，得 %+v", res.Trades)
	}
	oldTr, newTr := res.Trades[0], res.Trades[1]
	if oldTr.Reason != ExitRoll || oldTr.Contract != "AP2601" || oldTr.ExitPx != 105 {
		t.Fatalf("旧仓平仓腿错误：%+v", oldTr)
	}
	if newTr.Contract != "AP2605" || newTr.EntryPx != 115 || newTr.ExitPx != 116 {
		t.Fatalf("新仓应等量开回：%+v", newTr)
	}
	// 止损从 95 平移 +10 到 105（而不是留在 95 被旧基准错误触发）
	if newTr.StopPx != 105 {
		t.Errorf("新仓止损应平移为 105，得 %.4f", newTr.StopPx)
	}
	// 换月后总毛利 = 旧仓 0 + 新仓 +1；不是主连 105→116 的假跳空 +11
	gross := 0.0
	for _, tr := range res.Trades {
		gross += (tr.ExitPx - tr.EntryPx) * float64(tr.Dir) * tr.Lots
	}
	if math.Abs(gross-1) > 1e-9 {
		t.Errorf("移仓后总毛利应为 1（105→105 与 115→116），得 %.4f", gross)
	}
	if got := res.EndEquity - res.InitEquity; math.Abs(got-(gross-res.Fees)) > 1e-6 {
		t.Errorf("权益应等于毛利-手续费 %.4f，得 %.4f", gross-res.Fees, got)
	}

	// 复权只影响策略历史：换月后旧 bar 价差平移 +10，新 bar 保持真实价
	if len(histBefore) != 1 || histBefore[0].Close != 105 || histBefore[0].Contract != "AP2601" {
		t.Fatalf("换月前历史应为原始价：%+v", histBefore)
	}
	if len(histAfter) != 2 {
		t.Fatalf("换月后应看到 2 根 bar：%+v", histAfter)
	}
	if histAfter[0].Close != 115 || histAfter[0].Contract != "AP2601" {
		t.Errorf("换月后旧合约 bar 应平移 +10 到 115（仍保留 Contract）：%+v", histAfter[0])
	}
	if histAfter[1].Close != 116 || histAfter[1].Contract != "AP2605" {
		t.Errorf("新合约 bar 应保持真实价 116：%+v", histAfter[1])
	}
}

func TestPortfolioRollForceFlat(t *testing.T) {
	bars := rollBarsForTest()
	sched := rollScheduleForTest()
	feed := &mockFeed{all: rollTicksForTest(115)}
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			_, _ = c.Enter(1, 95, 0)
		}
	}}
	cfg := PortfolioConfig{
		Symbols: []SymbolConfig{{
			Spec: rollSpecForTest(), Bars: bars, Feed: feed,
			RollSchedule: sched, RollMode: RollFlat, AdjustMode: AdjustDiff,
		}},
		InitEquity: 100000, RiskMoney: 1000, MaxLots: 1, MarginCapPct: 90,
		FeeMult: 1, BarSeconds: 60,
	}
	res, err := RunPortfolio(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rolls) != 1 || res.Rolls[0].Action != "flat" || res.Rolls[0].Symbol != "ap" {
		t.Fatalf("组合换月记录错误：%+v", res.Rolls)
	}
	if len(res.Trades) != 1 || res.Trades[0].Reason != ExitRoll || res.Trades[0].ExitPx != 105 {
		t.Fatalf("组合旧仓应在旧合约 105 强平：%+v", res.Trades)
	}
	if res.Trades[0].Contract != "AP2601" {
		t.Errorf("Trade.Contract 应为 AP2601：%+v", res.Trades[0])
	}
}

func TestRollAdjustRatio(t *testing.T) {
	a := newRollAdjust(AdjustRatio, "OLD")
	a.onRoll("OLD", "NEW", 100, 110)
	b := Bar{Contract: "OLD", Open: 50, High: 60, Low: 40, Close: 55}
	a.apply(&b, nil)
	if math.Abs(b.Close-60.5) > 1e-9 || math.Abs(b.Open-55) > 1e-9 {
		t.Fatalf("比例复权错误：%+v", b)
	}
	bn := Bar{Contract: "NEW", Close: 110}
	a.apply(&bn, nil)
	if bn.Close != 110 {
		t.Fatalf("当前合约不应被复权：%+v", bn)
	}
}

func TestRollScheduleRequiredForRollMode(t *testing.T) {
	bars := rollBarsForTest()
	s := &testStrat{fn: func(i int, c Context) {}}
	cfg := baseCfg(bars)
	cfg.RollMode = RollFlat
	if _, err := Run(s, cfg); err == nil {
		t.Fatal("没有换月表却启用换月模式应报错")
	}
	cfg.RollMode = ""
	cfg.RollSchedule = rollScheduleForTest()
	cfg.Spec = rollSpecForTest()
	cfg.Feed = &mockFeed{all: rollTicksForTest(115)}
	if _, err := Run(s, cfg); err != nil {
		t.Fatalf("提供换月表但未填模式应默认 flat：%v", err)
	}
}

func TestRollScheduleCoverageEnforcedByEngine(t *testing.T) {
	bars := rollBarsForTest()
	sched := rollScheduleForTest()
	sched.Coverage = RollCoverage{From: "2026-12-11", To: "2026-12-31"}
	s := &testStrat{fn: func(i int, c Context) {}}
	cfg := baseCfg(bars)
	cfg.Spec = rollSpecForTest()
	cfg.Feed = &mockFeed{all: rollTicksForTest(115)}
	cfg.RollSchedule = sched
	cfg.RollMode = RollFlat
	if _, err := Run(s, cfg); err == nil {
		t.Fatal("回测区间超出换月表覆盖应直接报错")
	}
}

func TestSavedBarContextKeepsPreRollPrices(t *testing.T) {
	cfg := baseCfg(rollBarsForTest())
	cfg.Spec, cfg.Feed = rollSpecForTest(), &mockFeed{all: rollTicksForTest(115)}
	cfg.RollSchedule, cfg.RollMode, cfg.AdjustMode = rollScheduleForTest(), RollFlat, AdjustDiff
	var before Context
	s := &testStrat{fn: func(i int, c Context) {
		if i == 0 {
			before = c
		}
	}}
	if _, err := Run(s, cfg); err != nil {
		t.Fatal(err)
	}
	h := before.History(1)
	if len(h) != 1 || h[0].Close != 100 || before.(ContractContext).Contract() != "AP2601" {
		t.Fatalf("saved bar changed after roll: history=%+v contract=%s", h, before.(ContractContext).Contract())
	}
}
