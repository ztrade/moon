package backtest

import "time"

func ts(s string) int64 {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, cst)
	if err != nil {
		panic(err)
	}
	return t.Unix()
}
