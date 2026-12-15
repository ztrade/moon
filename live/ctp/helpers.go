package ctp

import (
	"math"
	"strings"
	"time"
)

var cst = time.FixedZone("CST", 8*3600)

func validPrice(v float64) bool {
	return v > 0 && v < 1e15 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func validNum(v float64) bool {
	return v >= 0 && v < 1e15 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func validPositive(v float64) bool {
	return v > 0 && validNum(v)
}

func finiteNum(v float64) (float64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func splitFronts(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if !strings.Contains(f, "://") {
			f = "tcp://" + f
		}
		out = append(out, f)
	}
	return out
}
