package backtest

import (
	"crypto/sha256"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// 合成口径版本。合成逻辑一改就 bump，旧缓存自动失效，避免拿错口径的 bar 下结论。
const barsCacheVersion = "v5" // v5：CSV 增加 contract 列（换月回测必须保留每根 bar 所属合约）

// barsCachePath 生成 bar 缓存路径。
//
// key 必须包含**合约乘数**：TDFeed 合成 bar 时把原始报价乘过 mult，
// 调整某品种的乘数后，旧缓存的价格量纲就与新 tick 不一致了。
// 只有品种/周期/区间/版本时，改乘数会静默命中旧缓存，回测结果被污染。
func barsCachePath(dir, symbol string, period, from, to int64, mult float64) string {
	return filepath.Join(dir, fmt.Sprintf("%s_%d_%d_%d_%g_%s.csv", symbol, period, from, to, mult, barsCacheVersion))
}

// barsCachePathRoll 在旧文件名后附加换月表 hash：换月表一改，旧 bar 缓存自动失效。
// 未启用换月时保持原文件名，兼容已有缓存。
func barsCachePathRoll(dir, symbol string, period, from, to int64, mult float64, rollID string) string {
	p := barsCachePath(dir, symbol, period, from, to, mult)
	if rollID == "" {
		return p
	}
	return strings.TrimSuffix(p, ".csv") + "_r" + rollID + ".csv"
}

// loadBarsFile 读回缓存。文件不存在或格式不对都返回 error，由调用方决定降级。
func loadBarsFile(path string) ([]Bar, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = 8
	rows, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("空缓存")
	}
	bars := make([]Bar, 0, len(rows))
	for i, row := range rows {
		if i == 0 && row[0] == "start" { // 表头
			continue
		}
		v := make([]float64, 7)
		for j := 0; j < 7; j++ {
			x, err := strconv.ParseFloat(row[j], 64)
			if err != nil {
				return nil, fmt.Errorf("第 %d 行第 %d 列: %w", i+1, j+1, err)
			}
			v[j] = x
		}
		bars = append(bars, Bar{
			Start: int64(v[0]), Open: v[1], High: v[2], Low: v[3], Close: v[4], Volume: v[5],
			TradingDay: int(v[6]), Contract: row[7],
		})
	}
	if len(bars) == 0 {
		return nil, fmt.Errorf("缓存无数据行")
	}
	return bars, nil
}

// saveBarsFile 原子写入（临时文件 + rename），避免中断留下半截文件。
func saveBarsFile(path string, bars []Bar) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	w := csv.NewWriter(f)
	_ = w.Write([]string{"start", "open", "high", "low", "close", "volume", "tradingDay", "contract"})
	for _, b := range bars {
		_ = w.Write([]string{
			strconv.FormatInt(b.Start, 10),
			ff(b.Open), ff(b.High), ff(b.Low), ff(b.Close), ff(b.Volume), strconv.Itoa(b.TradingDay), b.Contract,
		})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func ff(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// BarsCached 先查本地缓存，未命中则从 tick 合成并写回。
//
// 为什么要缓存：单品种 3.8 年约有 1800 万条 tick，taosWS 拉取 + 逐行 Scan 要几十秒到数分钟；
// 而合成后的 30m bar 只有 2 万根。参数扫描时区间不变，缓存命中后是毫秒级。
// 返回 fromCache 便于在报告里标注数据是否来自缓存。
func (f *TDFeed) BarsCached(cacheDir, symbol string, from, to, period int64) (bars []Bar, fromCache bool, err error) {
	rollID := f.RollScheduleID()
	path := ""
	if cacheDir != "" {
		if f.schedule != nil && f.multFor != nil {
			segments, err := f.schedule.Segments(from, to)
			if err != nil {
				return nil, false, err
			}
			h := sha256.New()
			for _, seg := range segments {
				fmt.Fprintf(h, "%s=%g\n", seg.Contract, f.multOf(seg.Contract))
			}
			rollID += fmt.Sprintf("-%x", h.Sum(nil)[:12])
		}
		path = barsCachePathRoll(cacheDir, symbol, period, from, to, f.mult, rollID)
		if b, e := loadBarsFile(path); e == nil && len(b) > 0 {
			return b, true, nil
		}
	}
	bars, err = f.BarsFromTicks(from, to, period)
	if err != nil {
		return nil, false, err
	}
	if cacheDir != "" && len(bars) > 0 {
		// 写缓存失败不影响回测，只是下次还得重算
		_ = saveBarsFile(path, bars)
	}
	return bars, false, nil
}
