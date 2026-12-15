package core

import "math"

// ValidOHLC 校验一根 bar 的四价：必须全部是正的有限值，且 High/Low 与开收一致。
func ValidOHLC(b Bar) bool {
	for _, v := range []float64{b.Open, b.High, b.Low, b.Close} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return false
		}
	}
	return b.High >= b.Open && b.High >= b.Close && b.High >= b.Low &&
		b.Low <= b.Open && b.Low <= b.Close
}
