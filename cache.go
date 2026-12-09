package moon

import (
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// 合成口径版本。合成逻辑一改就 bump，旧缓存自动失效，避免拿错口径的 bar 下结论。
const barsCacheVersion = "v2" // v2：不再过滤补写行，合成口径变化

// barsCachePath 生成 bar 缓存路径。key 覆盖品种、周期、区间与口径版本。
func barsCachePath(dir, symbol string, period, from, to int64) string {
	return filepath.Join(dir, fmt.Sprintf("%s_%d_%d_%d_%s.csv", symbol, period, from, to, barsCacheVersion))
}

// loadBarsFile 读回缓存。文件不存在或格式不对都返回 error，由调用方决定降级。
func loadBarsFile(path string) ([]Bar, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = 6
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
		v := make([]float64, 6)
		for j := 0; j < 6; j++ {
			x, err := strconv.ParseFloat(row[j], 64)
			if err != nil {
				return nil, fmt.Errorf("第 %d 行第 %d 列: %w", i+1, j+1, err)
			}
			v[j] = x
		}
		bars = append(bars, Bar{
			Start: int64(v[0]), Open: v[1], High: v[2], Low: v[3], Close: v[4], Volume: v[5],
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
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	_ = w.Write([]string{"start", "open", "high", "low", "close", "volume"})
	for _, b := range bars {
		_ = w.Write([]string{
			strconv.FormatInt(b.Start, 10),
			ff(b.Open), ff(b.High), ff(b.Low), ff(b.Close), ff(b.Volume),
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
// 为什么要缓存：单品种 3.8 年约有 1800 万条 tick，REST 拉取 + JSON 解析要几十秒到数分钟；
// 而合成后的 30m bar 只有 2 万根。参数扫描时区间不变，缓存命中后是毫秒级。
// 返回 fromCache 便于在报告里标注数据是否来自缓存。
func (f *TDFeed) BarsCached(cacheDir, symbol string, from, to, period int64) (bars []Bar, fromCache bool, err error) {
	if cacheDir != "" {
		p := barsCachePath(cacheDir, symbol, period, from, to)
		if b, e := loadBarsFile(p); e == nil && len(b) > 0 {
			return b, true, nil
		}
	}
	bars, err = f.BarsFromTicks(from, to, period)
	if err != nil {
		return nil, false, err
	}
	if cacheDir != "" && len(bars) > 0 {
		// 写缓存失败不影响回测，只是下次还得重算
		_ = saveBarsFile(barsCachePath(cacheDir, symbol, period, from, to), bars)
	}
	return bars, false, nil
}
