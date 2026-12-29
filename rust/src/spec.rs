use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::fs;
use std::sync::{Mutex, OnceLock};

use crate::json::Json;
use crate::spec_data::builtin_specs;
use crate::MoonResult;

#[derive(Clone, Debug, Default)]
pub struct SpecRule {
    pub contracts: Vec<String>,
    pub months: Vec<i32>,
    pub mult: Option<f64>,
    pub margin_rate: Option<f64>,
    pub fee_open: Option<f64>,
    pub fee_close: Option<f64>,
    pub fee_today: Option<f64>,
    pub fee_by_money: Option<bool>,
}

#[derive(Clone, Debug)]
pub struct Spec {
    pub code: String,
    pub exchange: String,
    pub mult: f64,
    pub margin_rate: f64,
    pub fee_open: f64,
    pub fee_close: f64,
    pub fee_today: f64,
    pub fee_by_money: bool,
    pub night_end: i32,
    pub day_end: i32,
    pub rules: Vec<SpecRule>,
}

impl Default for Spec {
    fn default() -> Self {
        Spec {
            code: String::new(),
            exchange: String::new(),
            mult: 1.0,
            margin_rate: 0.0,
            fee_open: 0.0,
            fee_close: 0.0,
            fee_today: 0.0,
            fee_by_money: false,
            night_end: 0,
            day_end: 0,
            rules: Vec::new(),
        }
    }
}

impl Spec {
    pub fn margin_per_lot(&self, price: f64) -> f64 {
        price * self.margin_rate / 100.0
    }

    pub fn effective(&self, contract: &str) -> Spec {
        let mut out = self.clone();
        out.rules.clear();
        if self.rules.is_empty() {
            return out;
        }
        let (year, month, have_ym) = contract_ym(contract);
        let mut best = -1i32;
        let mut best_idx: Option<usize> = None;
        for (i, r) in self.rules.iter().enumerate() {
            let sc = match_score(r, contract, year, month, have_ym);
            if sc > best {
                best = sc;
                best_idx = Some(i);
            }
        }
        if let Some(i) = best_idx {
            apply_rule(&self.rules[i], &mut out);
        }
        out
    }

    pub fn validate_rules(&self) -> MoonResult<()> {
        let mut seen: BTreeSet<(String, i32)> = BTreeSet::new();
        let mut month_seen: HashMap<i32, usize> = HashMap::new();
        for (i, r) in self.rules.iter().enumerate() {
            let prio = rule_priority(r);
            for &m in &r.months {
                if !(1..=12).contains(&m) {
                    return Err(format!("{}: 规则 {} 的月份 {} 非法", self.code, i, m));
                }
            }
            if let Some(v) = r.mult {
                if v <= 0.0 {
                    return Err(format!("{}: 规则 {} 的 mult 覆盖值必须 > 0", self.code, i));
                }
            }
            if let Some(v) = r.margin_rate {
                if v <= 0.0 {
                    return Err(format!(
                        "{}: 规则 {} 的 marginRate 覆盖值必须 > 0",
                        self.code, i
                    ));
                }
            }
            if let Some(v) = r.fee_open {
                if v < 0.0 {
                    return Err(format!("{}: 规则 {} 的 feeOpen 不能为负", self.code, i));
                }
            }
            if let Some(v) = r.fee_close {
                if v < 0.0 {
                    return Err(format!("{}: 规则 {} 的 feeClose 不能为负", self.code, i));
                }
            }
            if let Some(v) = r.fee_today {
                if v < 0.0 {
                    return Err(format!("{}: 规则 {} 的 feeToday 不能为负", self.code, i));
                }
            }
            let mut live = 0;
            for c in &r.contracts {
                let k = c.trim().to_lowercase();
                let (_, cm, have) = contract_ym(c);
                if !have {
                    return Err(format!(
                        "{}: 规则 {} 的合约 \"{}\" 解析不出年月",
                        self.code, i, c
                    ));
                }
                if !r.months.is_empty() && !r.months.contains(&cm) {
                    continue;
                }
                live += 1;
                if !seen.insert((k, prio)) {
                    return Err(format!(
                        "{}: 规则 {} 的合约 \"{}\" 与前面的同档规则同时生效，谁胜出取决于摆放顺序",
                        self.code, i, c
                    ));
                }
            }
            if !r.contracts.is_empty() && live == 0 {
                return Err(format!(
                    "{}: 规则 {} 的合约与月份条件永不匹配（死配置，覆盖值不会生效）",
                    self.code, i
                ));
            }
            if r.contracts.is_empty() {
                for &m in &r.months {
                    if let Some(j) = month_seen.get(&m) {
                        return Err(format!(
                            "{}: 月份 {} 同时出现在规则 {} 与 {}，两者同为月份规则，匹配顺序会决定哪条生效",
                            self.code, m, j, i
                        ));
                    }
                    month_seen.insert(m, i);
                }
            }
            if r.contracts.is_empty() && r.months.is_empty() && i + 1 != self.rules.len() {
                return Err(format!(
                    "{}: 第 {} 条是无条件规则，必须放在规则表最后",
                    self.code, i
                ));
            }
        }
        Ok(())
    }

    pub fn validate(&self) -> MoonResult<()> {
        if self.code.is_empty() {
            return Err("spec 缺少 code".into());
        }
        if self.mult <= 0.0 {
            return Err(format!("{}: mult 必须 > 0", self.code));
        }
        if self.margin_rate <= 0.0 {
            return Err(format!("{}: marginRate 必须 > 0", self.code));
        }
        if self.fee_open < 0.0 || self.fee_close < 0.0 || self.fee_today < 0.0 {
            return Err(format!("{}: 费率不能为负", self.code));
        }
        if self.fee_open == 0.0 && self.fee_close == 0.0 && self.fee_today == 0.0 {
            return Err(format!(
                "{}: 三个费率全为 0，若是真免费请显式说明，否则是漏填",
                self.code
            ));
        }
        if self.night_end != 0 && (self.night_end < 100 || self.night_end > 2400) {
            return Err(format!("{}: nightEnd 应为 HHMM（如 2300）", self.code));
        }
        self.validate_rules()
    }
}

fn lower_trim(s: &str) -> String {
    s.trim().to_lowercase()
}

fn equal_fold(a: &str, b: &str) -> bool {
    a.len() == b.len() && a.eq_ignore_ascii_case(b)
}

fn contract_ym(contract: &str) -> (i32, i32, bool) {
    let digits: String = contract.chars().filter(|c| c.is_ascii_digit()).collect();
    match digits.len() {
        3 => {
            let y = digits[0..1].parse::<i32>().unwrap_or(0);
            let m = digits[1..3].parse::<i32>().unwrap_or(0);
            (2020 + y, m, (1..=12).contains(&m))
        }
        4 => {
            let y = digits[0..2].parse::<i32>().unwrap_or(0);
            let m = digits[2..4].parse::<i32>().unwrap_or(0);
            (2000 + y, m, (1..=12).contains(&m))
        }
        _ => (0, 0, false),
    }
}

fn rule_priority(r: &SpecRule) -> i32 {
    let has_c = !r.contracts.is_empty();
    let has_m = !r.months.is_empty();
    if has_c && has_m {
        150
    } else if has_c {
        100
    } else if has_m {
        50
    } else {
        0
    }
}

fn match_score(r: &SpecRule, contract: &str, _year: i32, month: i32, have_ym: bool) -> i32 {
    let has_c = !r.contracts.is_empty();
    let has_m = !r.months.is_empty();
    if has_c && !r.contracts.iter().any(|c| equal_fold(c, contract)) {
        return -1;
    }
    if has_m {
        if !have_ym || !r.months.contains(&month) {
            return -1;
        }
    }
    if has_c && has_m {
        150
    } else if has_c {
        100
    } else if has_m {
        50
    } else {
        0
    }
}

fn apply_rule(r: &SpecRule, dst: &mut Spec) {
    if let Some(v) = r.mult {
        dst.mult = v;
    }
    if let Some(v) = r.margin_rate {
        dst.margin_rate = v;
    }
    if let Some(v) = r.fee_open {
        dst.fee_open = v;
    }
    if let Some(v) = r.fee_close {
        dst.fee_close = v;
    }
    if let Some(v) = r.fee_today {
        dst.fee_today = v;
    }
    if let Some(v) = r.fee_by_money {
        dst.fee_by_money = v;
    }
}

struct Registry {
    builtins: BTreeMap<String, Spec>,
    extra: BTreeMap<String, Spec>,
}

fn registry() -> &'static Mutex<Registry> {
    static REG: OnceLock<Mutex<Registry>> = OnceLock::new();
    REG.get_or_init(|| {
        let mut builtins = BTreeMap::new();
        for s in builtin_specs() {
            builtins.insert(lower_trim(&s.code), s);
        }
        Mutex::new(Registry {
            builtins,
            extra: BTreeMap::new(),
        })
    })
}

pub fn register_spec(mut spec: Spec) {
    let code = lower_trim(&spec.code);
    if code.is_empty() {
        return;
    }
    spec.code = code.clone();
    let mut reg = registry().lock().unwrap();
    reg.extra.insert(code, spec);
}

pub fn lookup_spec(code: &str) -> Option<Spec> {
    let key = lower_trim(code);
    let reg = registry().lock().unwrap();
    if let Some(s) = reg.extra.get(&key) {
        return Some(s.clone());
    }
    reg.builtins.get(&key).cloned()
}

pub fn builtin_spec(code: &str) -> Option<Spec> {
    let key = lower_trim(code);
    let reg = registry().lock().unwrap();
    reg.builtins.get(&key).cloned()
}

pub fn builtin_codes() -> Vec<String> {
    let reg = registry().lock().unwrap();
    reg.builtins.keys().cloned().collect()
}

#[derive(Clone, Debug, Default)]
pub struct SpecFile {
    pub note: String,
    pub specs: Vec<Spec>,
}

pub fn load_spec_file(path: &str) -> MoonResult<Vec<String>> {
    let text = fs::read_to_string(path).map_err(|_| format!("{}: 无法读取文件", path))?;
    let root = Json::parse(&text).map_err(|e| format!("{}: {}", path, e))?;
    if !root.is_object() {
        return Err(format!("{}: 根必须为 JSON 对象", path));
    }
    let specs_json = root.at("specs");
    if !specs_json.is_array() || specs_json.array().is_empty() {
        return Err(format!("{}: specs 为空", path));
    }
    let mut specs: Vec<Spec> = Vec::new();
    for item in specs_json.array() {
        if !item.is_object() {
            return Err(format!("{}: specs 元素必须为对象", path));
        }
        let mut s = Spec::default();
        if item.contains("code") && item.at("code").is_string() {
            s.code = item.at("code").as_string().to_string();
        }
        if item.contains("exchange") && item.at("exchange").is_string() {
            s.exchange = item.at("exchange").as_string().to_string();
        }
        if item.contains("mult") && item.at("mult").is_number() {
            s.mult = item.at("mult").as_f64();
        }
        if item.contains("marginRate") && item.at("marginRate").is_number() {
            s.margin_rate = item.at("marginRate").as_f64();
        }
        if item.contains("feeOpen") && item.at("feeOpen").is_number() {
            s.fee_open = item.at("feeOpen").as_f64();
        }
        if item.contains("feeClose") && item.at("feeClose").is_number() {
            s.fee_close = item.at("feeClose").as_f64();
        }
        if item.contains("feeToday") && item.at("feeToday").is_number() {
            s.fee_today = item.at("feeToday").as_f64();
        }
        if item.contains("feeByMoney") && item.at("feeByMoney").is_bool() {
            s.fee_by_money = item.at("feeByMoney").as_bool();
        }
        if item.contains("nightEnd") && item.at("nightEnd").is_number() {
            s.night_end = item.at("nightEnd").as_int();
        }
        if item.contains("dayEnd") && item.at("dayEnd").is_number() {
            s.day_end = item.at("dayEnd").as_int();
        }
        if item.contains("rules") && item.at("rules").is_array() {
            for rj in item.at("rules").array() {
                if !rj.is_object() {
                    return Err(format!("{}: rules 元素必须为对象", path));
                }
                let mut r = SpecRule::default();
                if rj.contains("contracts") && rj.at("contracts").is_array() {
                    for c in rj.at("contracts").array() {
                        if !c.is_string() {
                            return Err(format!("{}: contracts 必须为字符串", path));
                        }
                        r.contracts.push(c.as_string().to_string());
                    }
                }
                if rj.contains("months") && rj.at("months").is_array() {
                    for m in rj.at("months").array() {
                        if !m.is_number() {
                            return Err(format!("{}: months 必须为数字", path));
                        }
                        r.months.push(m.as_int());
                    }
                }
                let opt_num = |key: &str| -> Option<f64> {
                    if rj.contains(key) && rj.at(key).is_number() {
                        Some(rj.at(key).as_f64())
                    } else {
                        None
                    }
                };
                r.mult = opt_num("mult");
                r.margin_rate = opt_num("marginRate");
                r.fee_open = opt_num("feeOpen");
                r.fee_close = opt_num("feeClose");
                r.fee_today = opt_num("feeToday");
                if rj.contains("feeByMoney") {
                    if !rj.at("feeByMoney").is_bool() {
                        return Err(format!("{}: feeByMoney 必须为布尔", path));
                    }
                    r.fee_by_money = Some(rj.at("feeByMoney").as_bool());
                }
                s.rules.push(r);
            }
        }
        specs.push(s);
    }
    let mut seen: BTreeSet<String> = BTreeSet::new();
    for s in &specs {
        s.validate()
            .map_err(|e| format!("{}: {}", path, e))?;
        let k = lower_trim(&s.code);
        if !seen.insert(k) {
            return Err(format!("{}: 品种代码 \"{}\" 重复出现", path, s.code));
        }
    }
    let mut codes = Vec::new();
    for s in specs {
        codes.push(s.code.clone());
        register_spec(s);
    }
    Ok(codes)
}

pub fn dump_specs() -> SpecFile {
    let mut out = SpecFile {
        note: "导出快照；注意手续费为交易所公布标准，不含期货公司加收".into(),
        specs: Vec::new(),
    };
    let reg = registry().lock().unwrap();
    let mut seen: BTreeSet<String> = BTreeSet::new();
    for (code, s) in &reg.builtins {
        out.specs.push(s.clone());
        seen.insert(code.clone());
    }
    for (code, s) in &reg.extra {
        if !seen.contains(code) {
            out.specs.push(s.clone());
        }
    }
    out.specs.sort_by(|a, b| a.code.cmp(&b.code));
    out
}
