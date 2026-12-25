package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ztrade/moon"
)

// loadRollSchedules 读取本地换月表并检查覆盖区间。回测运行期绝不联网取映射：
// 换月表是冻结在本地 JSON 的数据口径，覆盖不足必须显式 -roll-sync 更新。
func (o *opts) loadRollSchedules(symbols []string) error {
	if o.rollFile == "" && o.rollDir == "" {
		return nil
	}
	if o.rollMode == moon.RollNone {
		return nil // 显式关闭换月：忽略换月文件
	}
	if o.rollFile != "" && o.rollDir != "" {
		return fmt.Errorf("-roll-file 与 -roll-dir 只能给一个")
	}
	if o.rollFile != "" && len(symbols) > 1 {
		return fmt.Errorf("多品种回测请用 -roll-dir（每品种 <symbol>.json），不能用单个 -roll-file")
	}
	for _, symbol := range symbols {
		var path string
		if o.rollFile != "" {
			path = o.rollFile
		} else {
			path = filepath.Join(o.rollDir, symbol+".json")
		}
		sched, err := moon.LoadRollSchedule(path)
		if err != nil {
			return err
		}
		if !strings.EqualFold(sched.Symbol, symbol) {
			return fmt.Errorf("换月表 %s 的 symbol=%q 与回测品种 %q 不一致", path, sched.Symbol, symbol)
		}
		ok, err := sched.Covers(o.startTs, o.endTs)
		if err != nil {
			return fmt.Errorf("换月表 %s 覆盖区间非法：%w", path, err)
		}
		if !ok {
			return fmt.Errorf("换月表 %s 覆盖 [%s, %s) 不足（表覆盖 [%s, %s)），请先运行 -roll-sync 更新",
				path, o.startS, o.endS, sched.Coverage.From, sched.Coverage.To)
		}
		o.rollSchedules[symbol] = sched
	}
	return nil
}

// dayStartTs 把 YYYYMMDD 交易日转成当日 0 点（CST）unix 秒。
func dayStartTs(day int) int64 {
	y, m, d := day/10000, (day/100)%100, day%100
	return time.Date(y, time.Month(m), d, 0, 0, 0, 0, cst).Unix()
}

func tdengineRollSchedule(symbol, rule, tdURL, tdUser, tdPass, startS, endS string, startTs, endTs int64) (*moon.RollSchedule, error) {
	if _, _, _, err := moon.ParseRollRule(rule); err != nil {
		return nil, err
	}
	days, err := moon.QueryTDengineRollDays(tdURL, tdUser, tdPass, symbol, startTs, endTs)
	if err != nil {
		return nil, fmt.Errorf("%s: 读取换月数据失败：%w", symbol, err)
	}
	// 查询窗口前后各放宽了一天，过滤回请求区间内的交易日。
	var filtered []moon.RollDay
	for _, d := range days {
		ts := dayStartTs(d.TradingDay)
		if ts >= startTs && ts < endTs {
			filtered = append(filtered, d)
		}
	}
	if len(filtered) == 0 {
		return nil, fmt.Errorf("%s: 区间 %s..%s 内没有真实合约快照，无法生成换月表", symbol, startS, endS)
	}
	return moon.GenerateRollSchedule(symbol, filtered, moon.RollGenOptions{
		Rule: rule, CoverageFrom: startS, CoverageTo: endS,
		Source:      "tdengine:ctp.market",
		GeneratedAt: time.Now().Format(time.RFC3339),
	})
}

// runRollSync 生成换月表 JSON：优先走 ctpmonitor GET /rolls（其主力规则口径），
// 失败或未配置 -roll-url 时回退现有 TDengine 逐合约推导。它是一次显式同步动作，
// 不参与回测热路径；生成后由 -roll-file / -roll-dir 读取，保证回测可复现。
func runRollSync(symbols []string, tdURL, tdUser, tdPass, rollFile, rollDir, rule, startS, endS, rollURL, rollSource string) error {
	if rollFile == "" && rollDir == "" {
		return fmt.Errorf("-roll-sync 需要 -roll-file（单品种）或 -roll-dir（多品种）")
	}
	if rollFile != "" && rollDir != "" {
		return fmt.Errorf("-roll-file 与 -roll-dir 只能给一个")
	}
	if rollFile != "" && len(symbols) > 1 {
		return fmt.Errorf("-roll-sync 多品种请用 -roll-dir")
	}
	source := strings.ToLower(strings.TrimSpace(rollSource))
	if source == "" {
		source = "auto"
	}
	if source != "auto" && source != "ctpmonitor" && source != "tdengine" {
		return fmt.Errorf("-roll-source 只支持 auto / ctpmonitor / tdengine，得 %q", rollSource)
	}
	if source == "ctpmonitor" && strings.TrimSpace(rollURL) == "" {
		return fmt.Errorf("-roll-source ctpmonitor 需要 -roll-url（如 http://127.0.0.1:8000）")
	}
	startTs, err := parseDay(startS)
	if err != nil {
		return fmt.Errorf("start: %w", err)
	}
	endTs, err := parseDay(endS)
	if err != nil {
		return fmt.Errorf("end: %w", err)
	}
	if endTs <= startTs {
		return fmt.Errorf("-roll-sync: end 必须晚于 start")
	}
	for _, symbol := range symbols {
		var (
			sched *moon.RollSchedule
			err   error
		)
		useCtp := source == "ctpmonitor" || (source == "auto" && strings.TrimSpace(rollURL) != "")
		if useCtp {
			sched, err = moon.FetchRollScheduleFromCtpMonitor(rollURL, symbol, startTs, endTs, moon.RollGenOptions{
				CoverageFrom: startS, CoverageTo: endS,
				Source: "ctpmonitor:" + strings.TrimRight(strings.TrimSpace(rollURL), "/") + "/rolls",
			})
			if err != nil {
				if source == "ctpmonitor" {
					return fmt.Errorf("%s: ctpmonitor /rolls 失败：%w", symbol, err)
				}
				fmt.Fprintf(os.Stderr, "警告：%s ctpmonitor /rolls 失败（%v），回退 TDengine 推导\n", symbol, err)
				sched = nil
			}
		}
		if sched == nil {
			sched, err = tdengineRollSchedule(symbol, rule, tdURL, tdUser, tdPass, startS, endS, startTs, endTs)
			if err != nil {
				return err
			}
		}
		path := rollFile
		if path == "" {
			path = filepath.Join(rollDir, symbol+".json")
		}
		if err := moon.SaveRollSchedule(path, sched); err != nil {
			return err
		}
		fmt.Printf("换月表已写入 %s：symbol=%s initial=%s rolls=%d hash=%s source=%s\n",
			path, sched.Symbol, sched.Initial, len(sched.Rolls), sched.ID(), sched.Source)
	}
	_, _ = fmt.Fprintln(os.Stderr, "换月表为本地冻结快照；之后回测可直接用 -roll-file / -roll-dir 读取。")
	return nil
}
