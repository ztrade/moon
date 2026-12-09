package moon

import (
	"strings"
	"sync"
)

// builtinSpecs 内置的品种元数据（覆盖国内 6 家交易所已上市品种，共 93 条，2026-11-20 口径）。
//
// 来源：~/matters/交易/期货/保证金手续费标准-20261120-整理.csv（客户经理版）
//   - 乘数、公司保证金 D1 逐品种取自该表，**已含期货公司加收**，不要再乘系数。
//   - 手续费是**交易所公布标准**（表内「交易手续费（原文）」即交易所公告口径），
//     **不含期货公司加收**。实收通常更高，所以回测成本偏乐观，结论偏保守方向相反
//     —— 这一点必须写进报告，并用 -fee-mult 做敏感性对照。
//   - 含各品种**默认档**；月份/合约特例（如 ag 的 6/12 月、fu 的 1/5/9 月、hc/rb 的 1/5/10 月、
//     au 的 6/12 月、pg 的 2605-2606、sc 的 2607）未建模，需要时用 -spec 的 Rules 按合约/月份覆盖。
//   - FeeOpen / FeeClose / FeeToday **三个都必须填**：0 表示免费（如 bu/fu 平今为 0），
//     不是「未配置」。引擎不会拿 0 去回落其它字段。
//
// NightEnd 来源：TDengine ctp.market 最近 25 天 tick 实测（截至 2026-11-20）——
//
//	取每个品种夜盘时段的最后成交时刻：23:00 / 01:00 / 02:30；实测无夜盘 tick 的填 0。
//	仅 wr 例外：SHFE 标准有夜盘 21:00-23:00，实测无 tick 是流动性问题，按标准填 2300。
//	GFEX 五个品种（si/lc/ps/pt/pd）与 UR/PK/AP/CJ 等经交易所合约表/上市通知核实无夜盘。
var builtinSpecs = map[string]Spec{
	// ---- SHFE ----
	"ad": {Code: "ad", Exchange: "SHFE", Mult: 10, MarginRate: 13, FeeOpen: 0.5, FeeClose: 0.5, FeeToday: 0, FeeByMoney: true, NightEnd: 100},    // 铝合金
	"ag": {Code: "ag", Exchange: "SHFE", Mult: 15, MarginRate: 23, FeeOpen: 0.1, FeeClose: 0.1, FeeToday: 0.1, FeeByMoney: true, NightEnd: 230},  // 白银
	"al": {Code: "al", Exchange: "SHFE", Mult: 5, MarginRate: 14, FeeOpen: 3, FeeClose: 3, FeeToday: 3, NightEnd: 100},                           // 铝
	"ao": {Code: "ao", Exchange: "SHFE", Mult: 20, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 1, FeeByMoney: true, NightEnd: 100},        // 氧化铝
	"au": {Code: "au", Exchange: "SHFE", Mult: 1000, MarginRate: 20, FeeOpen: 10, FeeClose: 10, FeeToday: 0, NightEnd: 230},                      // 黄金
	"br": {Code: "br", Exchange: "SHFE", Mult: 5, MarginRate: 17, FeeOpen: 0.2, FeeClose: 0.2, FeeToday: 0.2, FeeByMoney: true, NightEnd: 2300},  // 丁二烯橡胶
	"bu": {Code: "bu", Exchange: "SHFE", Mult: 10, MarginRate: 18, FeeOpen: 0.5, FeeClose: 0.5, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},   // 石油沥青
	"cu": {Code: "cu", Exchange: "SHFE", Mult: 5, MarginRate: 14, FeeOpen: 0.5, FeeClose: 0.5, FeeToday: 1, FeeByMoney: true, NightEnd: 100},     // 铜
	"fu": {Code: "fu", Exchange: "SHFE", Mult: 10, MarginRate: 22, FeeOpen: 0.1, FeeClose: 0.1, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},   // 燃料油
	"hc": {Code: "hc", Exchange: "SHFE", Mult: 10, MarginRate: 13, FeeOpen: 0.2, FeeClose: 0.2, FeeToday: 0.2, FeeByMoney: true, NightEnd: 2300}, // 热轧卷板
	"ni": {Code: "ni", Exchange: "SHFE", Mult: 1, MarginRate: 15, FeeOpen: 3, FeeClose: 3, FeeToday: 3, NightEnd: 100},                           // 镍
	"op": {Code: "op", Exchange: "SHFE", Mult: 40, MarginRate: 13, FeeOpen: 0.2, FeeClose: 0.2, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},   // 胶版纸
	"pb": {Code: "pb", Exchange: "SHFE", Mult: 5, MarginRate: 14, FeeOpen: 0.4, FeeClose: 0.4, FeeToday: 0, FeeByMoney: true, NightEnd: 100},     // 铅
	"rb": {Code: "rb", Exchange: "SHFE", Mult: 10, MarginRate: 13, FeeOpen: 0.2, FeeClose: 0.2, FeeToday: 0.2, FeeByMoney: true, NightEnd: 2300}, // 螺纹钢
	"ru": {Code: "ru", Exchange: "SHFE", Mult: 10, MarginRate: 14, FeeOpen: 3, FeeClose: 3, FeeToday: 0, NightEnd: 2300},                         // 天然橡胶
	"sn": {Code: "sn", Exchange: "SHFE", Mult: 1, MarginRate: 18, FeeOpen: 3, FeeClose: 3, FeeToday: 3, NightEnd: 100},                           // 锡
	"sp": {Code: "sp", Exchange: "SHFE", Mult: 10, MarginRate: 13, FeeOpen: 0.2, FeeClose: 0.2, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},   // 漂针浆
	"ss": {Code: "ss", Exchange: "SHFE", Mult: 5, MarginRate: 13, FeeOpen: 2, FeeClose: 2, FeeToday: 0, NightEnd: 100},                           // 不锈钢
	"wr": {Code: "wr", Exchange: "SHFE", Mult: 10, MarginRate: 17, FeeOpen: 0.4, FeeClose: 0.4, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},   // 线材
	"zn": {Code: "zn", Exchange: "SHFE", Mult: 5, MarginRate: 14, FeeOpen: 3, FeeClose: 3, FeeToday: 0, NightEnd: 100},                           // 锌
	// ---- INE ----
	"bc": {Code: "bc", Exchange: "INE", Mult: 5, MarginRate: 14, FeeOpen: 0.1, FeeClose: 0.1, FeeToday: 0, FeeByMoney: true, NightEnd: 100},     // 国际铜
	"ec": {Code: "ec", Exchange: "INE", Mult: 50, MarginRate: 26, FeeOpen: 6, FeeClose: 6, FeeToday: 12, FeeByMoney: true, NightEnd: 0},         // SCFIS欧线
	"lu": {Code: "lu", Exchange: "INE", Mult: 10, MarginRate: 22, FeeOpen: 0.1, FeeClose: 0.1, FeeToday: 0.1, FeeByMoney: true, NightEnd: 2300}, // 低硫燃料油
	"nr": {Code: "nr", Exchange: "INE", Mult: 10, MarginRate: 14, FeeOpen: 0.2, FeeClose: 0.2, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},   // 20号胶
	"sc": {Code: "sc", Exchange: "INE", Mult: 1000, MarginRate: 22, FeeOpen: 20, FeeClose: 20, FeeToday: 0, NightEnd: 230},                      // 原油
	// ---- DCE ----
	"a":  {Code: "a", Exchange: "DCE", Mult: 10, MarginRate: 12, FeeOpen: 2, FeeClose: 2, FeeToday: 2, NightEnd: 2300},                        // 黄大豆1号
	"b":  {Code: "b", Exchange: "DCE", Mult: 10, MarginRate: 13, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300},                        // 黄大豆2号
	"bb": {Code: "bb", Exchange: "DCE", Mult: 500, MarginRate: 30, FeeOpen: 0.5, FeeClose: 0.5, FeeToday: 0.5, FeeByMoney: true, NightEnd: 0}, // 胶合板
	"bz": {Code: "bz", Exchange: "DCE", Mult: 30, MarginRate: 14, FeeOpen: 3, FeeClose: 3, FeeToday: 3, NightEnd: 2300},                       // 纯苯
	"c":  {Code: "c", Exchange: "DCE", Mult: 10, MarginRate: 12, FeeOpen: 1.2, FeeClose: 1.2, FeeToday: 1.2, NightEnd: 2300},                  // 黄玉米
	"cs": {Code: "cs", Exchange: "DCE", Mult: 10, MarginRate: 11, FeeOpen: 1.5, FeeClose: 1.5, FeeToday: 1.5, NightEnd: 2300},                 // 玉米淀粉
	"eb": {Code: "eb", Exchange: "DCE", Mult: 5, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300},                        // 苯乙烯
	"eg": {Code: "eg", Exchange: "DCE", Mult: 10, MarginRate: 14, FeeOpen: 3, FeeClose: 3, FeeToday: 3, NightEnd: 2300},                       // 乙二醇
	"fb": {Code: "fb", Exchange: "DCE", Mult: 10, MarginRate: 23, FeeOpen: 0.5, FeeClose: 0.5, FeeToday: 0.5, FeeByMoney: true, NightEnd: 0},  // 纤维板
	"i":  {Code: "i", Exchange: "DCE", Mult: 100, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 1, FeeByMoney: true, NightEnd: 2300},     // 铁矿石
	"j":  {Code: "j", Exchange: "DCE", Mult: 100, MarginRate: 17, FeeOpen: 1, FeeClose: 1, FeeToday: 1.4, FeeByMoney: true, NightEnd: 2300},   // 冶金焦炭
	"jd": {Code: "jd", Exchange: "DCE", Mult: 10, MarginRate: 13, FeeOpen: 1.5, FeeClose: 1.5, FeeToday: 1.5, FeeByMoney: true, NightEnd: 0},  // 鸡蛋
	"jm": {Code: "jm", Exchange: "DCE", Mult: 60, MarginRate: 17, FeeOpen: 1, FeeClose: 1, FeeToday: 1, FeeByMoney: true, NightEnd: 2300},     // 焦煤
	"l":  {Code: "l", Exchange: "DCE", Mult: 5, MarginRate: 13, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300},                         // 线型低密度聚乙烯
	"lg": {Code: "lg", Exchange: "DCE", Mult: 90, MarginRate: 11, FeeOpen: 0.3, FeeClose: 0.3, FeeToday: 0.3, FeeByMoney: true, NightEnd: 0},  // 原木
	"lh": {Code: "lh", Exchange: "DCE", Mult: 16, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 2, FeeByMoney: true, NightEnd: 0},        // 生猪
	"m":  {Code: "m", Exchange: "DCE", Mult: 10, MarginRate: 13, FeeOpen: 1.5, FeeClose: 1.5, FeeToday: 1.5, NightEnd: 2300},                  // 豆粕
	"p":  {Code: "p", Exchange: "DCE", Mult: 10, MarginRate: 13, FeeOpen: 2.5, FeeClose: 2.5, FeeToday: 2.5, NightEnd: 2300},                  // 棕榈油
	"pg": {Code: "pg", Exchange: "DCE", Mult: 20, MarginRate: 14, FeeOpen: 6, FeeClose: 6, FeeToday: 6, NightEnd: 2300},                       // 液化石油气
	"pp": {Code: "pp", Exchange: "DCE", Mult: 5, MarginRate: 13, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300},                        // 聚丙烯
	"rr": {Code: "rr", Exchange: "DCE", Mult: 10, MarginRate: 11, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300},                       // 粳米
	"v":  {Code: "v", Exchange: "DCE", Mult: 5, MarginRate: 13, FeeOpen: 1, FeeClose: 1, FeeToday: 1, NightEnd: 2300},                         // 聚氯乙烯
	"y":  {Code: "y", Exchange: "DCE", Mult: 10, MarginRate: 13, FeeOpen: 2.5, FeeClose: 2.5, FeeToday: 2.5, NightEnd: 2300},                  // 豆油
	// ---- CZCE ----
	"ap": {Code: "ap", Exchange: "CZCE", Mult: 10, MarginRate: 14, FeeOpen: 5, FeeClose: 5, FeeToday: 10, NightEnd: 0},                         // 苹果
	"cf": {Code: "cf", Exchange: "CZCE", Mult: 5, MarginRate: 12, FeeOpen: 4.3, FeeClose: 4.3, FeeToday: 0, NightEnd: 2300},                    // 一号棉花
	"cj": {Code: "cj", Exchange: "CZCE", Mult: 5, MarginRate: 13, FeeOpen: 3, FeeClose: 3, FeeToday: 3, NightEnd: 0},                           // 红枣
	"cy": {Code: "cy", Exchange: "CZCE", Mult: 5, MarginRate: 15, FeeOpen: 1, FeeClose: 1, FeeToday: 0, NightEnd: 2300},                        // 棉纱
	"fg": {Code: "fg", Exchange: "CZCE", Mult: 20, MarginRate: 15, FeeOpen: 2, FeeClose: 2, FeeToday: 2, NightEnd: 2300},                       // 玻璃
	"jr": {Code: "jr", Exchange: "CZCE", Mult: 20, MarginRate: 25, FeeOpen: 3, FeeClose: 3, FeeToday: 3, NightEnd: 0},                          // 粳稻
	"lr": {Code: "lr", Exchange: "CZCE", Mult: 20, MarginRate: 25, FeeOpen: 3, FeeClose: 3, FeeToday: 3, NightEnd: 0},                          // 晚籼稻
	"ma": {Code: "ma", Exchange: "CZCE", Mult: 10, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 1, FeeByMoney: true, NightEnd: 2300},     // 甲醇
	"oi": {Code: "oi", Exchange: "CZCE", Mult: 10, MarginRate: 13, FeeOpen: 2, FeeClose: 2, FeeToday: 2, NightEnd: 2300},                       // 菜籽油
	"pf": {Code: "pf", Exchange: "CZCE", Mult: 5, MarginRate: 13, FeeOpen: 2, FeeClose: 2, FeeToday: 0, NightEnd: 2300},                        // 短纤
	"pk": {Code: "pk", Exchange: "CZCE", Mult: 5, MarginRate: 13, FeeOpen: 2, FeeClose: 2, FeeToday: 2, NightEnd: 0},                           // 花生仁
	"pl": {Code: "pl", Exchange: "CZCE", Mult: 20, MarginRate: 14, FeeOpen: 3, FeeClose: 3, FeeToday: 0, NightEnd: 2300},                       // 丙烯
	"pm": {Code: "pm", Exchange: "CZCE", Mult: 50, MarginRate: 40, FeeOpen: 30, FeeClose: 30, FeeToday: 30, NightEnd: 0},                       // 普通小麦
	"pr": {Code: "pr", Exchange: "CZCE", Mult: 15, MarginRate: 13, FeeOpen: 0.5, FeeClose: 0.5, FeeToday: 0, FeeByMoney: true, NightEnd: 2300}, // 瓶片
	"px": {Code: "px", Exchange: "CZCE", Mult: 5, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},      // 对二甲苯
	"ri": {Code: "ri", Exchange: "CZCE", Mult: 20, MarginRate: 25, FeeOpen: 2.5, FeeClose: 2.5, FeeToday: 2.5, NightEnd: 0},                    // 早籼稻
	"rm": {Code: "rm", Exchange: "CZCE", Mult: 10, MarginRate: 13, FeeOpen: 1.5, FeeClose: 1.5, FeeToday: 0, NightEnd: 2300},                   // 菜籽粕
	"rs": {Code: "rs", Exchange: "CZCE", Mult: 10, MarginRate: 25, FeeOpen: 2, FeeClose: 2, FeeToday: 0, NightEnd: 0},                          // 油菜籽
	"sa": {Code: "sa", Exchange: "CZCE", Mult: 20, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 1, FeeByMoney: true, NightEnd: 2300},     // 纯碱
	"sf": {Code: "sf", Exchange: "CZCE", Mult: 5, MarginRate: 13, FeeOpen: 2, FeeClose: 2, FeeToday: 0, NightEnd: 2300},                        // 硅铁
	"sh": {Code: "sh", Exchange: "CZCE", Mult: 30, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 0, FeeByMoney: true, NightEnd: 2300},     // 烧碱
	"sm": {Code: "sm", Exchange: "CZCE", Mult: 5, MarginRate: 13, FeeOpen: 2, FeeClose: 2, FeeToday: 0, NightEnd: 2300},                        // 锰硅
	"so": {Code: "so", Exchange: "CZCE", Mult: 20, MarginRate: 14, FeeOpen: 1, FeeClose: 1, FeeToday: 1, FeeByMoney: true, NightEnd: 2300},     // 葵花籽油
	"sr": {Code: "sr", Exchange: "CZCE", Mult: 10, MarginRate: 12, FeeOpen: 2, FeeClose: 2, FeeToday: 0, NightEnd: 2300},                       // 白砂糖
	"ta": {Code: "ta", Exchange: "CZCE", Mult: 5, MarginRate: 14, FeeOpen: 3, FeeClose: 3, FeeToday: 0, NightEnd: 2300},                        // 精对苯二甲酸
	"ur": {Code: "ur", Exchange: "CZCE", Mult: 20, MarginRate: 13, FeeOpen: 1, FeeClose: 1, FeeToday: 1, FeeByMoney: true, NightEnd: 0},        // 尿素
	"wh": {Code: "wh", Exchange: "CZCE", Mult: 20, MarginRate: 40, FeeOpen: 30, FeeClose: 30, FeeToday: 30, NightEnd: 0},                       // 优质强筋小麦
	"zc": {Code: "zc", Exchange: "CZCE", Mult: 100, MarginRate: 55, FeeOpen: 150, FeeClose: 150, FeeToday: 150, NightEnd: 0},                   // 动力煤
	// ---- GFEX ----
	"lc": {Code: "lc", Exchange: "GFEX", Mult: 1, MarginRate: 22, FeeOpen: 0.8, FeeClose: 0.8, FeeToday: 0.8, FeeByMoney: true, NightEnd: 0}, // 碳酸锂
	"li": {Code: "li", Exchange: "GFEX", Mult: 1, MarginRate: 18, FeeOpen: 1, FeeClose: 1, FeeToday: 0, FeeByMoney: true, NightEnd: 0},       // 氢氧化锂
	"pd": {Code: "pd", Exchange: "GFEX", Mult: 1000, MarginRate: 20, FeeOpen: 1, FeeClose: 1, FeeToday: 0, FeeByMoney: true, NightEnd: 0},    // 钯
	"ps": {Code: "ps", Exchange: "GFEX", Mult: 3, MarginRate: 20, FeeOpen: 1, FeeClose: 1, FeeToday: 2.5, FeeByMoney: true, NightEnd: 0},     // 多晶硅
	"pt": {Code: "pt", Exchange: "GFEX", Mult: 1000, MarginRate: 20, FeeOpen: 1, FeeClose: 1, FeeToday: 0, FeeByMoney: true, NightEnd: 0},    // 铂
	"si": {Code: "si", Exchange: "GFEX", Mult: 5, MarginRate: 17, FeeOpen: 1, FeeClose: 1, FeeToday: 0, FeeByMoney: true, NightEnd: 0},       // 工业硅
	// ---- CFFEX ----
	"ic": {Code: "ic", Exchange: "CFFEX", Mult: 200, MarginRate: 15, FeeOpen: 0.23, FeeClose: 0.23, FeeToday: 2.3, FeeByMoney: true, NightEnd: 0}, // 中证500指数
	"if": {Code: "if", Exchange: "CFFEX", Mult: 300, MarginRate: 15, FeeOpen: 0.23, FeeClose: 0.23, FeeToday: 2.3, FeeByMoney: true, NightEnd: 0}, // 沪深300指数
	"ih": {Code: "ih", Exchange: "CFFEX", Mult: 300, MarginRate: 15, FeeOpen: 0.23, FeeClose: 0.23, FeeToday: 2.3, FeeByMoney: true, NightEnd: 0}, // 上证50指数
	"im": {Code: "im", Exchange: "CFFEX", Mult: 200, MarginRate: 15, FeeOpen: 0.23, FeeClose: 0.23, FeeToday: 2.3, FeeByMoney: true, NightEnd: 0}, // 中证1000指数
	"t":  {Code: "t", Exchange: "CFFEX", Mult: 10000, MarginRate: 3, FeeOpen: 3, FeeClose: 3, FeeToday: 0, NightEnd: 0},                           // 10年期国债期货
	"tf": {Code: "tf", Exchange: "CFFEX", Mult: 10000, MarginRate: 2, FeeOpen: 3, FeeClose: 3, FeeToday: 0, NightEnd: 0},                          // 5年期国债期货
	"tl": {Code: "tl", Exchange: "CFFEX", Mult: 10000, MarginRate: 5, FeeOpen: 3, FeeClose: 3, FeeToday: 0, NightEnd: 0},                          // 30年期国债期货
	"ts": {Code: "ts", Exchange: "CFFEX", Mult: 20000, MarginRate: 1, FeeOpen: 3, FeeClose: 3, FeeToday: 0, NightEnd: 0},                          // 2年期国债期货
	"ho": {Code: "ho", Exchange: "CFFEX", Mult: 100, MarginRate: 15, FeeOpen: 15, FeeClose: 15, FeeToday: 15, NightEnd: 0},                        // 上证50股指期权
	"io": {Code: "io", Exchange: "CFFEX", Mult: 100, MarginRate: 15, FeeOpen: 15, FeeClose: 15, FeeToday: 15, NightEnd: 0},                        // 沪深300股指期权
	"mo": {Code: "mo", Exchange: "CFFEX", Mult: 100, MarginRate: 15, FeeOpen: 15, FeeClose: 15, FeeToday: 15, NightEnd: 0},                        // 中证1000股指期权
}

var (
	specMu sync.RWMutex
	// extraSpecs 由使用方通过 RegisterSpec 注入：新增品种，或覆盖内置表里会变的费率/保证金。
	extraSpecs = map[string]Spec{}
)

// RegisterSpec 注册（或覆盖）品种元数据。
//
// 为什么允许外部注入：乘数/保证金/手续费是**会变的业务数据**，
// 客户经理版表一改就要改框架，等于框架永远「稳定」不了。
// 所以框架只带一份初始表，业务侧可随时覆盖。
func RegisterSpec(s Spec) {
	code := strings.ToLower(strings.TrimSpace(s.Code))
	if code == "" {
		return
	}
	s.Code = code
	specMu.Lock()
	extraSpecs[code] = s
	specMu.Unlock()
}

// LookupSpec 查品种元数据：先查外部注册，再回落内置表。
func LookupSpec(code string) (Spec, bool) {
	code = strings.ToLower(strings.TrimSpace(code))
	specMu.RLock()
	s, ok := extraSpecs[code]
	specMu.RUnlock()
	if ok {
		return s, true
	}
	s, ok = builtinSpecs[code]
	return s, ok
}

// BuiltinSpec 取内置品种元数据（不含外部注册的）。保留给需要区分来源的调用方。
func BuiltinSpec(code string) (Spec, bool) {
	s, ok := builtinSpecs[code]
	return s, ok
}

// BuiltinCodes 返回内置品种代码（无序）。
func BuiltinCodes() []string {
	out := make([]string, 0, len(builtinSpecs))
	for k := range builtinSpecs {
		out = append(out, k)
	}
	return out
}
