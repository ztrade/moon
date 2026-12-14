package runner

import (
	"reflect"
	"testing"

	"github.com/ztrade/moon"
)

func TestParseSymbols(t *testing.T) {
	got := parseSymbols(" EB, ap ,eb,,pp,Ap ")
	want := []string{"ap", "eb", "pp"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseSymbols = %v, want %v", got, want)
	}
}

func TestBuildSymbolOuts(t *testing.T) {
	trades := []moon.Trade{
		{Symbol: "bb", Dir: 1, EntryPx: 100, ExitPx: 101, Lots: 2, Risk: 1, R: 1, Fees: 2, Reason: moon.ExitTarget},
		{Symbol: "aa", Dir: 1, EntryPx: 100, ExitPx: 99, Lots: 1, Risk: 1, R: -1, Fees: 1, Reason: moon.ExitStop},
		{Symbol: "aa", Dir: -1, EntryPx: 100, ExitPx: 99, Lots: 1, Risk: 1, R: 1, Fees: 1, Reason: moon.ExitTarget},
	}
	outs := buildSymbolOuts(trades, []string{"aa", "bb", "cc"})
	if len(outs) != 3 || outs[0].Symbol != "aa" || outs[1].Symbol != "bb" || outs[2].Symbol != "cc" {
		t.Fatalf("应按代码排序输出全部品种（含未成交），得 %+v", outs)
	}
	if outs[0].Legs != 2 || outs[0].Rounds != 2 || outs[0].Gross != 0 {
		t.Errorf("aa 拆解错误：%+v", outs[0])
	}
	if outs[1].Legs != 1 || outs[1].Rounds != 1 || outs[1].Gross != 2 {
		t.Errorf("bb 拆解错误：%+v", outs[1])
	}
	if outs[2].Legs != 0 || outs[2].Rounds != 0 || outs[2].Net != 0 {
		t.Errorf("cc 未成交应为零值：%+v", outs[2])
	}
}

func TestBuildReportPortfolio(t *testing.T) {
	o := &opts{
		strategy: "s", startS: "a", endS: "b", tf: 30, feeMult: 1,
		barCache: map[string]bool{"aa": true, "bb": false},
	}
	res := &moon.Result{
		Trades: []moon.Trade{
			{Symbol: "aa", Dir: 1, EntryPx: 100, ExitPx: 101, Lots: 1, Risk: 1, R: 1, Fees: 1, Reason: moon.ExitTarget},
			{Symbol: "bb", Dir: 1, EntryPx: 100, ExitPx: 99, Lots: 1, Risk: 1, R: -1, Fees: 1, Reason: moon.ExitStop},
		},
		Equity: []float64{100000}, InitEquity: 100000, EndEquity: 100000,
		Bars: 2, Symbols: []string{"aa", "bb"},
	}
	rep := buildReport(o, []string{"aa", "bb"}, true, res)
	if rep.Symbol != "aa,bb" {
		t.Errorf("symbol 应为逗号拼接，得 %q", rep.Symbol)
	}
	if !reflect.DeepEqual(rep.Symbols, []string{"aa", "bb"}) {
		t.Errorf("symbols 字段错误：%v", rep.Symbols)
	}
	if rep.BarCache {
		t.Error("任一品种未命中缓存时 bar_from_cache 应为 false")
	}
	if rep.BarCacheBySymbol["aa"] != true || rep.BarCacheBySymbol["bb"] != false {
		t.Errorf("逐品种缓存状态错误：%v", rep.BarCacheBySymbol)
	}
	if len(rep.PerSymbol) != 2 {
		t.Fatalf("per_symbol 应有 2 项，得 %+v", rep.PerSymbol)
	}
}

func TestBuildReportSingleCompatibility(t *testing.T) {
	o := &opts{
		strategy: "s", startS: "a", endS: "b", tf: 30, feeMult: 1,
		barCache: map[string]bool{"ap": true},
	}
	res := &moon.Result{
		Trades: []moon.Trade{
			{Symbol: "ap", Dir: 1, EntryPx: 100, ExitPx: 101, Lots: 1, Risk: 1, R: 1, Fees: 1, Reason: moon.ExitTarget},
		},
		Equity: []float64{100000}, InitEquity: 100000, EndEquity: 100000,
		Bars: 1, Symbols: []string{"ap"},
	}
	rep := buildReport(o, []string{"ap"}, false, res)
	if rep.Symbol != "ap" || !rep.BarCache {
		t.Fatalf("单品种报告字段变化：symbol=%q cache=%v", rep.Symbol, rep.BarCache)
	}
	if rep.Symbols != nil || rep.BarCacheBySymbol != nil || rep.PerSymbol != nil {
		t.Errorf("单品种不应输出组合字段：%+v", rep)
	}
}

// -symbols 只给一个品种时仍走组合入口，JSON 必须保持组合报告的形状。
func TestBuildReportPortfolioSingleSymbol(t *testing.T) {
	o := &opts{
		strategy: "s", startS: "a", endS: "b", tf: 30, feeMult: 1,
		barCache: map[string]bool{"ap": true},
	}
	res := &moon.Result{
		Trades: []moon.Trade{
			{Symbol: "ap", Dir: 1, EntryPx: 100, ExitPx: 101, Lots: 1, Risk: 1, R: 1, Fees: 1, Reason: moon.ExitTarget},
		},
		Equity: []float64{100000}, InitEquity: 100000, EndEquity: 100000,
		Bars: 1, Symbols: []string{"ap"},
	}
	rep := buildReport(o, []string{"ap"}, true, res)
	if !reflect.DeepEqual(rep.Symbols, []string{"ap"}) {
		t.Errorf("单品种组合也应输出 symbols：%v", rep.Symbols)
	}
	if rep.BarCacheBySymbol["ap"] != true {
		t.Errorf("单品种组合也应输出逐品种缓存状态：%v", rep.BarCacheBySymbol)
	}
	if len(rep.PerSymbol) != 1 || rep.PerSymbol[0].Symbol != "ap" {
		t.Errorf("单品种组合也应输出 per_symbol：%+v", rep.PerSymbol)
	}
}
