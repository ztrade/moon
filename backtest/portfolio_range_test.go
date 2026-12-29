package backtest

import "testing"

func TestPortfolioBarOutsideRangeDoesNotTriggerExit(t *testing.T) {
	bars := mkBars([][5]float64{{100, 100, 100, 100, 1}, {101, 101, 101, 101, 1}, {100, 100, 1, 1, 1}})
	s := &testStrat{fn: func(i int, c Context) {
		if c.Symbol() == "aa" && i == 0 {
			if _, err := c.Enter(1, 50, 0); err != nil {
				t.Fatal(err)
			}
		}
	}}
	cfg := pfCfg(pfSym("aa", 1, bars))
	cfg.To = bars[2].Start
	cfg.MaxLots = 1
	res, err := RunPortfolio(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Trades) != 1 || res.Trades[0].Reason != ExitEnd {
		t.Fatalf("portfolio bar outside range caused exit: %+v", res.Trades)
	}
}
