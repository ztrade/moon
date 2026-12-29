package live

import "testing"

func TestSymbolLossLimits(t *testing.T) {
	risk := LiveRisk{
		MaxLossPct:          0.01,
		MaxLossPoints:       10,
		SymbolMaxLossPct:    map[string]float64{"ag": 0.02, "rb2705": 0},
		SymbolMaxLossPoints: map[string]float64{"rb": 5},
	}
	if pct, pts := symbolLossLimits(risk, "ag", "ag2702"); pct != 0.02 || pts != 10 {
		t.Fatalf("ag limits = %v/%v", pct, pts)
	}
	if pct, pts := symbolLossLimits(risk, "rb", "rb2705"); pct != 0 || pts != 5 {
		t.Fatalf("rb limits = %v/%v", pct, pts)
	}
	if pct, pts := symbolLossLimits(risk, "au", "au2702"); pct != 0.01 || pts != 10 {
		t.Fatalf("fallback limits = %v/%v", pct, pts)
	}
	// A global disable can be selectively enabled per symbol.
	risk = LiveRisk{SymbolMaxLossPct: map[string]float64{"ag": 0.03}}
	if pct, pts := symbolLossLimits(risk, "ag", "ag2702"); pct != 0.03 || pts != 0 {
		t.Fatalf("ag only limits = %v/%v", pct, pts)
	}
	if pct, pts := symbolLossLimits(risk, "rb", "rb2705"); pct != 0 || pts != 0 {
		t.Fatalf("rb disabled limits = %v/%v", pct, pts)
	}
}
