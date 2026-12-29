#[cfg(moon_have_taos)]
use std::collections::{BTreeMap, VecDeque};
#[cfg(moon_have_taos)]
use std::ffi::{c_void, CStr, CString};
use std::fs;
use std::path::Path;
#[cfg(moon_have_taos)]
use std::sync::Condvar;
use std::sync::{Arc, Mutex, OnceLock};
#[cfg(moon_have_taos)]
use std::thread::{self, JoinHandle};

use crate::aggregate::TickAgg;
#[cfg(moon_have_taos)]
use crate::types::{Level, BOOK_LEVELS};
use crate::types::{Bar, Tick, TickFeed};
use crate::MoonResult;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct TdEndpoint {
    pub host: String,
    pub port: u16,
}

fn trim(s: &str) -> String {
    s.trim().to_string()
}

pub fn parse_td_endpoint(url: &str) -> MoonResult<TdEndpoint> {
    let input = trim(url);
    if input.is_empty() {
        return Err("td-url: TDengine 地址为空".into());
    }
    let mut rest = input.as_str();
    if let Some(pos) = rest.find("://") {
        let scheme = rest[..pos].to_ascii_lowercase();
        if matches!(scheme.as_str(), "ws" | "wss" | "http" | "https") {
            return Err(format!(
                "td-url: 不支持 WebSocket/REST 地址（{}://）；TDengine C 接口请填原生 host:port（如 tdengine:6030 或 127.0.0.1:16030）",
                scheme
            ));
        }
        if !matches!(scheme.as_str(), "taos" | "tcp" | "native") {
            return Err(format!("td-url: 不支持的 URL scheme: {}", scheme));
        }
        rest = &rest[pos + 3..];
    }
    if let Some(slash) = rest.find('/') {
        rest = &rest[..slash];
    }
    if rest.is_empty() {
        return Err("td-url: 缺少主机名".into());
    }
    let (host, port_text, has_port) = if let Some(after) = rest.strip_prefix('[') {
        let close = after
            .find(']')
            .ok_or_else(|| "td-url: IPv6 地址缺少 ']'".to_string())?;
        let host = &after[..close];
        let tail = &after[close + 1..];
        if tail.is_empty() {
            (host.to_string(), String::new(), false)
        } else if let Some(p) = tail.strip_prefix(':') {
            (host.to_string(), p.to_string(), true)
        } else {
            return Err("td-url: 地址格式非法".into());
        }
    } else {
        let first = rest.find(':');
        let last = rest.rfind(':');
        if let Some(colon) = last {
            if Some(colon) == first {
                (
                    rest[..colon].to_string(),
                    rest[colon + 1..].to_string(),
                    true,
                )
            } else {
                (rest.to_string(), String::new(), false)
            }
        } else {
            (rest.to_string(), String::new(), false)
        }
    };
    let host = trim(&host);
    if host.is_empty() {
        return Err("td-url: 缺少主机名".into());
    }
    let mut port: u16 = 6030;
    if has_port {
        if port_text.is_empty() || !port_text.chars().all(|c| c.is_ascii_digit()) {
            return Err(format!("td-url: 端口非法: {}", port_text));
        }
        let v: u32 = port_text
            .parse()
            .map_err(|_| format!("td-url: 端口非法: {}", port_text))?;
        if v == 0 || v > 65535 {
            return Err(format!("td-url: 端口非法: {}", port_text));
        }
        port = v as u16;
    }
    Ok(TdEndpoint { host, port })
}

pub fn td_table_matches(symbol: &str, table: &str) -> bool {
    let sym = symbol.trim().to_lowercase();
    if sym.is_empty() {
        return false;
    }
    let prefix = format!("t_{}", sym);
    if !table.starts_with(&prefix) {
        return false;
    }
    let rest = &table[prefix.len()..];
    if !rest.starts_with('_') {
        return false;
    }
    let mut i = 0usize;
    let bytes = rest.as_bytes();
    while i < bytes.len() && bytes[i] == b'_' {
        i += 1;
    }
    let hex = &rest[i..];
    if hex.len() != 16 {
        return false;
    }
    hex.bytes()
        .all(|c| c.is_ascii_digit() || (b'a'..=b'f').contains(&c))
}

fn cache_join(dir: &str, file: &str) -> String {
    if dir.is_empty() {
        file.to_string()
    } else if dir.ends_with('/') {
        format!("{}{}", dir, file)
    } else {
        format!("{}/{}", dir, file)
    }
}

pub fn td_bars_cache_path(
    dir: &str,
    symbol: &str,
    period: i64,
    from: i64,
    to: i64,
    mult: f64,
) -> String {
    if dir.is_empty() {
        return String::new();
    }
    let sym = symbol.trim().to_lowercase();
    let mult_text = format_g_like_c(mult);
    cache_join(
        dir,
        &format!("{}_{}_{}_{}_{}_v4.csv", sym, period, from, to, mult_text),
    )
}

fn format_g_like_c(v: f64) -> String {
    if v == v.trunc() && v.abs() < 1e15 {
        format!("{:.0}", v)
    } else {
        format!("{}", v)
    }
}

pub fn td_load_bars_cache(path: &str) -> MoonResult<Vec<Bar>> {
    let text = fs::read_to_string(path).map_err(|_| format!("{}: 无法读取缓存", path))?;
    let mut bars = Vec::new();
    let mut line_no = 0usize;
    let mut saw_header = false;
    for line in text.lines() {
        line_no += 1;
        if line.trim().is_empty() {
            continue;
        }
        let fields: Vec<&str> = line.split(',').map(|s| s.trim()).collect();
        if !saw_header && line_no == 1 && fields.first() == Some(&"start") {
            saw_header = true;
            continue;
        }
        if fields.len() != 7 {
            return Err(format!("{}: 第 {} 行应有 7 列", path, line_no));
        }
        let mut vals = [0.0f64; 7];
        for j in 0..7 {
            let v: f64 = fields[j]
                .parse()
                .map_err(|_| format!("{}: 第 {} 行第 {} 列不是有效数值: {}", path, line_no, j + 1, fields[j]))?;
            if !v.is_finite() {
                return Err(format!("{}: 第 {} 行第 {} 列不是有效数值", path, line_no, j + 1));
            }
            vals[j] = v;
        }
        bars.push(Bar {
            start: vals[0] as i64,
            open: vals[1],
            high: vals[2],
            low: vals[3],
            close: vals[4],
            volume: vals[5],
            trading_day: vals[6] as i32,
        });
    }
    if bars.is_empty() {
        return Err(format!("{}: 缓存无数据行", path));
    }
    Ok(bars)
}

fn format_full_number(v: f64) -> String {
    // Round-trip exact representation.
    format!("{}", v)
}

pub fn td_save_bars_cache(path: &str, bars: &[Bar]) -> MoonResult<()> {
    if path.is_empty() {
        return Err("缓存路径为空".into());
    }
    if let Some(parent) = Path::new(path).parent() {
        if !parent.as_os_str().is_empty() {
            fs::create_dir_all(parent)
                .map_err(|e| format!("{}: 创建缓存目录失败: {}", path, e))?;
        }
    }
    let tmp = format!("{}.tmp", path);
    let mut out = String::from("start,open,high,low,close,volume,tradingDay\n");
    for b in bars {
        out.push_str(&format!(
            "{},{},{},{},{},{},{}\n",
            b.start,
            format_full_number(b.open),
            format_full_number(b.high),
            format_full_number(b.low),
            format_full_number(b.close),
            format_full_number(b.volume),
            b.trading_day
        ));
    }
    fs::write(&tmp, out).map_err(|_| format!("{}: 无法写入缓存", tmp))?;
    fs::rename(&tmp, path).map_err(|e| {
        let _ = fs::remove_file(&tmp);
        format!("{}: 替换缓存失败: {}", path, e)
    })
}

// ---------------------------------------------------------------------------
// FFI to libtaos C API
// ---------------------------------------------------------------------------

#[cfg(moon_have_taos)]
mod ffi {
    use std::ffi::{c_char, c_int, c_void};

    pub const TSDB_OPTION_CONFIGDIR: c_int = 3;
    pub const TYPE_BOOL: i8 = 1;
    pub const TYPE_TINYINT: i8 = 2;
    pub const TYPE_SMALLINT: i8 = 3;
    pub const TYPE_INT: i8 = 4;
    pub const TYPE_BIGINT: i8 = 5;
    pub const TYPE_FLOAT: i8 = 6;
    pub const TYPE_DOUBLE: i8 = 7;
    pub const TYPE_VARCHAR: i8 = 8;
    pub const TYPE_TIMESTAMP: i8 = 9;
    pub const TYPE_NCHAR: i8 = 10;
    pub const TYPE_UTINYINT: i8 = 11;
    pub const TYPE_USMALLINT: i8 = 12;
    pub const TYPE_UINT: i8 = 13;
    pub const TYPE_UBIGINT: i8 = 14;
    pub const TYPE_VARBINARY: i8 = 16;

    #[repr(C)]
    pub struct TaosField {
        pub name: [c_char; 65],
        pub ty: i8,
        pub bytes: i32,
    }

    pub type Taos = c_void;
    pub type TaosRes = c_void;

    extern "C" {
        pub fn taos_options(option: c_int, arg: *const c_void, ...) -> c_int;
        pub fn taos_connect(
            ip: *const c_char,
            user: *const c_char,
            pass: *const c_char,
            db: *const c_char,
            port: u16,
        ) -> *mut Taos;
        pub fn taos_close(taos: *mut Taos);
        pub fn taos_query(taos: *mut Taos, sql: *const c_char) -> *mut TaosRes;
        pub fn taos_free_result(res: *mut TaosRes);
        pub fn taos_errno(res: *mut TaosRes) -> c_int;
        pub fn taos_errstr(res: *mut TaosRes) -> *const c_char;
        pub fn taos_field_count(res: *mut TaosRes) -> c_int;
        pub fn taos_fetch_fields(res: *mut TaosRes) -> *mut TaosField;
        pub fn taos_fetch_row(res: *mut TaosRes) -> *mut *mut c_void;
        pub fn taos_fetch_lengths(res: *mut TaosRes) -> *mut c_int;
    }
}

#[cfg(not(moon_have_taos))]
mod ffi {
    pub const TSDB_OPTION_CONFIGDIR: i32 = 3;
}

static TAOS_CFG: OnceLock<Mutex<TaosConfigState>> = OnceLock::new();
#[allow(dead_code)]
struct TaosConfigState {
    done: bool,
    storage: String,
}

pub fn td_set_config_dir(dir: &str) {
    let d = trim(dir);
    if d.is_empty() {
        return;
    }
    let state = TAOS_CFG.get_or_init(|| {
        Mutex::new(TaosConfigState {
            done: false,
            storage: String::new(),
        })
    });
    let mut st = state.lock().unwrap();
    if st.done {
        return;
    }
    #[cfg(moon_have_taos)]
    {
        st.storage = d;
        let c = CString::new(st.storage.clone()).unwrap_or_default();
        unsafe {
            ffi::taos_options(ffi::TSDB_OPTION_CONFIGDIR, c.as_ptr() as *const c_void);
        }
    }
    let _ = &mut *st;
    st.done = true;
}

fn ensure_default_td_config() {
    let state = TAOS_CFG.get_or_init(|| {
        Mutex::new(TaosConfigState {
            done: false,
            storage: String::new(),
        })
    });
    let mut st = state.lock().unwrap();
    if st.done {
        return;
    }
    st.done = true;
    if Path::new("/etc/taos/taos.cfg").exists() {
        return;
    }
    let base = std::env::var("XDG_CACHE_HOME")
        .ok()
        .filter(|s| !s.is_empty())
        .or_else(|| {
            std::env::var("HOME")
                .ok()
                .filter(|s| !s.is_empty())
                .map(|h| format!("{}/.cache", h))
        })
        .unwrap_or_else(|| "/tmp".to_string());
    let dir = format!("{}/moon/taos-client", base);
    let log_dir = format!("{}/log", dir);
    let tmp_dir = format!("{}/tmp", dir);
    let _ = fs::create_dir_all(&log_dir);
    let _ = fs::create_dir_all(&tmp_dir);
    let cfg = format!("{}/taos.cfg", dir);
    if !Path::new(&cfg).exists() {
        let _ = fs::write(&cfg, format!("logDir {}\ntempDir {}\n", log_dir, tmp_dir));
    }
    if Path::new(&cfg).exists() {
        #[cfg(moon_have_taos)]
        {
            st.storage = dir;
            let c = CString::new(st.storage.clone()).unwrap_or_default();
            unsafe {
                ffi::taos_options(ffi::TSDB_OPTION_CONFIGDIR, c.as_ptr() as *const c_void);
            }
        }
        let _ = &mut *st;
    }
}

#[cfg(moon_have_taos)]
mod imp {
    use super::*;
    use std::ffi::c_int;

    fn last_error(res: *mut ffi::TaosRes) -> String {
        unsafe {
            let p = ffi::taos_errstr(res);
            if p.is_null() {
                "unknown error".into()
            } else {
                CStr::from_ptr(p).to_string_lossy().into_owned()
            }
        }
    }

    unsafe fn field_double(row: *mut *mut c_void, fields: *const ffi::TaosField, idx: usize) -> f64 {
        let p = *row.add(idx);
        if p.is_null() {
            return 0.0;
        }
        let f = &*fields.add(idx);
        match f.ty {
            ffi::TYPE_BOOL => (*(p as *const u8)) as f64,
            ffi::TYPE_TINYINT => (*(p as *const i8)) as f64,
            ffi::TYPE_UTINYINT => (*(p as *const u8)) as f64,
            ffi::TYPE_SMALLINT => (*(p as *const i16)) as f64,
            ffi::TYPE_USMALLINT => (*(p as *const u16)) as f64,
            ffi::TYPE_INT => (*(p as *const i32)) as f64,
            ffi::TYPE_UINT => (*(p as *const u32)) as f64,
            ffi::TYPE_BIGINT | ffi::TYPE_TIMESTAMP => (*(p as *const i64)) as f64,
            ffi::TYPE_UBIGINT => (*(p as *const u64)) as f64,
            ffi::TYPE_FLOAT => (*(p as *const f32)) as f64,
            ffi::TYPE_DOUBLE => *(p as *const f64),
            _ => 0.0,
        }
    }

    unsafe fn field_i64(row: *mut *mut c_void, fields: *const ffi::TaosField, idx: usize) -> i64 {
        let p = *row.add(idx);
        if p.is_null() {
            return 0;
        }
        let f = &*fields.add(idx);
        match f.ty {
            ffi::TYPE_TINYINT => (*(p as *const i8)) as i64,
            ffi::TYPE_UTINYINT => (*(p as *const u8)) as i64,
            ffi::TYPE_SMALLINT => (*(p as *const i16)) as i64,
            ffi::TYPE_USMALLINT => (*(p as *const u16)) as i64,
            ffi::TYPE_INT => (*(p as *const i32)) as i64,
            ffi::TYPE_UINT => (*(p as *const u32)) as i64,
            ffi::TYPE_BIGINT | ffi::TYPE_TIMESTAMP => *(p as *const i64),
            ffi::TYPE_UBIGINT => (*(p as *const u64)) as i64,
            ffi::TYPE_FLOAT | ffi::TYPE_DOUBLE => field_double(row, fields, idx) as i64,
            _ => 0,
        }
    }

    unsafe fn field_string(
        row: *mut *mut c_void,
        fields: *const ffi::TaosField,
        idx: usize,
        lengths: *mut c_int,
    ) -> String {
        let p = *row.add(idx);
        if p.is_null() {
            return String::new();
        }
        let f = &*fields.add(idx);
        if f.ty != ffi::TYPE_VARCHAR && f.ty != ffi::TYPE_NCHAR && f.ty != ffi::TYPE_VARBINARY {
            return String::new();
        }
        let mut len = if lengths.is_null() {
            0
        } else {
            (*lengths.add(idx)) as i32
        };
        if len <= 0 {
            len = if f.bytes > 0 { f.bytes } else { 0 };
        }
        let len = len.clamp(0, 1024) as usize;
        if len == 0 {
            return String::new();
        }
        let slice = std::slice::from_raw_parts(p as *const u8, len);
        String::from_utf8_lossy(slice).into_owned()
    }

    fn extract_trading_day(raw: &str) -> String {
        let digits: String = raw.chars().filter(|c| c.is_ascii_digit()).take(9).collect();
        if digits.len() == 8 {
            return digits;
        }
        raw.split('\0')
            .next()
            .unwrap_or("")
            .trim()
            .to_string()
    }

    fn utc_iso(unix_sec: i64) -> String {
        let days = unix_sec.div_euclid(86400);
        let sec = unix_sec.rem_euclid(86400);
        let z = days + 719468;
        let era = if z >= 0 { z } else { z - 146096 } / 146097;
        let doe = (z - era * 146097) as u32;
        let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
        let y = yoe as i64 + era * 400;
        let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
        let mp = (5 * doy + 2) / 153;
        let d = doy - (153 * mp + 2) / 5 + 1;
        let m = if mp < 10 { mp + 3 } else { mp - 9 };
        let y = y + if m <= 2 { 1 } else { 0 };
        format!(
            "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}.000Z",
            y,
            m,
            d,
            sec / 3600,
            (sec % 3600) / 60,
            sec % 60
        )
    }

    pub struct TaosConnGuard(pub *mut ffi::Taos);
    impl Drop for TaosConnGuard {
        fn drop(&mut self) {
            if !self.0.is_null() {
                unsafe { ffi::taos_close(self.0) };
            }
        }
    }

    pub struct TdFeedInner {
        pub host: String,
        pub port: u16,
        pub user: String,
        pub pass: String,
        pub symbol: String,
        pub table: String,
        pub mult: f64,
        pub state: Mutex<FeedState>,
        pub cv: Condvar,
        pub workers: Mutex<Vec<JoinHandle<()>>>,
    }

    pub struct FeedEntry {
        pub done: bool,
        pub ticks: Arc<Vec<Tick>>,
        pub error: String,
    }

    pub struct FeedState {
        pub entries: BTreeMap<i64, FeedEntry>,
        pub jobs: VecDeque<i64>,
        pub workers_started: bool,
        pub stopping: bool,
        pub prefetch_days: i32,
        pub keep_days: i32,
    }

    impl TdFeedInner {
        pub fn connect(&self) -> Result<TaosConnGuard, String> {
            let host = CString::new(self.host.as_str()).unwrap_or_default();
            let user = CString::new(self.user.as_str()).unwrap_or_default();
            let pass = CString::new(self.pass.as_str()).unwrap_or_default();
            unsafe {
                let conn = ffi::taos_connect(
                    host.as_ptr(),
                    user.as_ptr(),
                    pass.as_ptr(),
                    std::ptr::null(),
                    self.port,
                );
                if conn.is_null() {
                    let msg = last_error(std::ptr::null_mut());
                    return Err(format!(
                        "TDengine 连接失败（{}:{}）：{}；请确认 taosd 端点与本地 libtaos 版本，以及是否需要调整客户端配置",
                        self.host, self.port, msg
                    ));
                }
                Ok(TaosConnGuard(conn))
            }
        }

        pub fn resolve_table(&self, conn: &TaosConnGuard) -> Result<String, String> {
            let sql = CString::new(
                "select table_name from information_schema.ins_tables where db_name='ctp'",
            )
            .unwrap();
            unsafe {
                let res = ffi::taos_query(conn.0, sql.as_ptr());
                if res.is_null() {
                    return Err(format!(
                        "TDengine 查询 information_schema 失败：{}",
                        last_error(std::ptr::null_mut())
                    ));
                }
                if ffi::taos_errno(res) != 0 {
                    let e = last_error(res);
                    ffi::taos_free_result(res);
                    return Err(format!("TDengine 查询 information_schema 失败：{}", e));
                }
                let nf = ffi::taos_field_count(res);
                let fields = if nf > 0 {
                    ffi::taos_fetch_fields(res)
                } else {
                    std::ptr::null_mut()
                };
                if nf < 1 || fields.is_null() {
                    ffi::taos_free_result(res);
                    return Err("TDengine information_schema 查询没有返回列".into());
                }
                let mut found: Option<String> = None;
                loop {
                    let row = ffi::taos_fetch_row(res);
                    if row.is_null() {
                        break;
                    }
                    let lens = ffi::taos_fetch_lengths(res);
                    let name = field_string(row, fields, 0, lens);
                    if td_table_matches(&self.symbol, &name) {
                        found = Some(name);
                        break;
                    }
                }
                let fetch_err = if found.is_none() {
                    let e = ffi::taos_errno(res);
                    if e != 0 {
                        Some(last_error(res))
                    } else {
                        None
                    }
                } else {
                    None
                };
                ffi::taos_free_result(res);
                if let Some(name) = found {
                    return Ok(name);
                }
                if let Some(e) = fetch_err {
                    return Err(format!("TDengine 查询 information_schema 失败：{}", e));
                }
                Err(format!(
                    "TDengine 里找不到 {} 的主连 tick 表（t_{}_*_<hash>）",
                    self.symbol, self.symbol
                ))
            }
        }

        pub fn load_day_direct(
            &self,
            conn: &TaosConnGuard,
            day: i64,
        ) -> Result<Vec<Tick>, String> {
            let sql = format!(
                "select to_unixtimestamp(ts),last_price,volume,trading_day,\
bid_price1,bid_volume1,bid_price2,bid_volume2,bid_price3,bid_volume3,\
bid_price4,bid_volume4,bid_price5,bid_volume5,\
ask_price1,ask_volume1,ask_price2,ask_volume2,ask_price3,ask_volume3,\
ask_price4,ask_volume4,ask_price5,ask_volume5 \
from ctp.{} where ts >= '{}' and ts < '{}' order by ts",
                self.table,
                utc_iso(day),
                utc_iso(day + 86400)
            );
            let csql = CString::new(sql).map_err(|_| "SQL 含 NUL".to_string())?;
            unsafe {
                let res = ffi::taos_query(conn.0, csql.as_ptr());
                if res.is_null() {
                    return Err(format!(
                        "TDengine 查询失败（{}）：{}",
                        self.table,
                        last_error(std::ptr::null_mut())
                    ));
                }
                if ffi::taos_errno(res) != 0 {
                    let e = last_error(res);
                    ffi::taos_free_result(res);
                    return Err(format!("TDengine 查询失败（{}）：{}", self.table, e));
                }
                let nf = ffi::taos_field_count(res);
                let fields = if nf > 0 {
                    ffi::taos_fetch_fields(res)
                } else {
                    std::ptr::null_mut()
                };
                if nf < 24 || fields.is_null() {
                    ffi::taos_free_result(res);
                    return Err(format!(
                        "TDengine 查询列数不足（{}，期望 24 列，实际 {} 列）",
                        self.table, nf
                    ));
                }
                let mut out = Vec::new();
                loop {
                    let row = ffi::taos_fetch_row(res);
                    if row.is_null() {
                        break;
                    }
                    let lens = ffi::taos_fetch_lengths(res);
                    let ts_raw = field_i64(row, fields, 0);
                    let last_raw = field_double(row, fields, 1);
                    let volume = field_double(row, fields, 2);
                    let trading_day =
                        extract_trading_day(&field_string(row, fields, 3, lens));
                    let mut ts_sec = ts_raw as f64;
                    let abs_ts = ts_sec.abs();
                    if abs_ts > 1e14 {
                        ts_sec /= 1e6;
                    } else if abs_ts > 1e11 {
                        ts_sec /= 1e3;
                    }
                    let last = last_raw * self.mult;
                    if last <= 0.0 {
                        continue;
                    }
                    let mut t = Tick::default();
                    t.symbol = self.symbol.clone();
                    t.ts = ts_sec;
                    t.last = last;
                    t.volume = volume;
                    t.trading_day = trading_day;
                    for i in 0..BOOK_LEVELS {
                        let bi = 4 + i * 2;
                        let ai = 14 + i * 2;
                        t.bids[i] = Level {
                            px: field_double(row, fields, bi) * self.mult,
                            vol: field_double(row, fields, bi + 1),
                        };
                        t.asks[i] = Level {
                            px: field_double(row, fields, ai) * self.mult,
                            vol: field_double(row, fields, ai + 1),
                        };
                    }
                    out.push(t);
                }
                let fetch_err = ffi::taos_errno(res);
                if fetch_err != 0 {
                    let e = last_error(res);
                    ffi::taos_free_result(res);
                    return Err(format!("TDengine 拉取 tick 失败（{}）：{}", self.table, e));
                }
                ffi::taos_free_result(res);
                Ok(out)
            }
        }
    }

    fn worker_loop(inner: Arc<TdFeedInner>) {
        let mut conn: Option<TaosConnGuard> = None;
        loop {
            let day = {
                let mut st = inner.state.lock().unwrap();
                loop {
                    if st.stopping {
                        return;
                    }
                    if let Some(d) = st.jobs.pop_front() {
                        break d;
                    }
                    st = inner.cv.wait(st).unwrap();
                }
            };
            if conn.is_none() {
                match inner.connect() {
                    Ok(c) => conn = Some(c),
                    Err(e) => {
                        let mut st = inner.state.lock().unwrap();
                        if let Some(entry) = st.entries.get_mut(&day) {
                            entry.error = e;
                            entry.done = true;
                        }
                        inner.cv.notify_all();
                        continue;
                    }
                }
            }
            let result = inner.load_day_direct(conn.as_ref().unwrap(), day);
            let mut st = inner.state.lock().unwrap();
            if let Some(entry) = st.entries.get_mut(&day) {
                match result {
                    Ok(ticks) => {
                        entry.ticks = Arc::new(ticks);
                        entry.error.clear();
                    }
                    Err(e) => entry.error = e,
                }
                entry.done = true;
            }
            inner.cv.notify_all();
        }
    }

    pub fn start_workers(inner: &Arc<TdFeedInner>, prefetch_days: i32) {
        let mut handles = inner.workers.lock().unwrap();
        if !handles.is_empty() {
            return;
        }
        let n = (prefetch_days + 1).clamp(1, 8) as usize;
        for _ in 0..n {
            let clone = Arc::clone(inner);
            handles.push(thread::spawn(move || worker_loop(clone)));
        }
    }

    pub fn load_day(inner: &Arc<TdFeedInner>, day: i64) -> MoonResult<Arc<Vec<Tick>>> {
        let mut st = inner.state.lock().unwrap();
        if !st.workers_started {
            st.workers_started = true;
            let pd = st.prefetch_days;
            drop(st);
            start_workers(inner, pd);
            st = inner.state.lock().unwrap();
        }
        let mut inserted = false;
        if !st.entries.contains_key(&day) {
            st.entries.insert(
                day,
                FeedEntry {
                    done: false,
                    ticks: Arc::new(Vec::new()),
                    error: String::new(),
                },
            );
            inserted = true;
        }
        if inserted {
            st.jobs.push_back(day);
        }
        let prefetch = st.prefetch_days;
        for i in 1..=prefetch {
            let d = day + i as i64 * 86400;
            if !st.entries.contains_key(&d) {
                st.entries.insert(
                    d,
                    FeedEntry {
                        done: false,
                        ticks: Arc::new(Vec::new()),
                        error: String::new(),
                    },
                );
                st.jobs.push_back(d);
            }
        }
        let keep = st.keep_days.max(0) as i64;
        let cut = day - keep * 86400;
        let old_keys: Vec<i64> = st
            .entries
            .iter()
            .filter(|(d, e)| **d < cut && e.done)
            .map(|(d, _)| *d)
            .collect();
        for k in old_keys {
            st.entries.remove(&k);
        }
        inner.cv.notify_all();
        loop {
            let e = match st.entries.get(&day) {
                Some(e) => e,
                None => return Err("TDengine feed day entry evicted".into()),
            };
            if e.done {
                if !e.error.is_empty() {
                    return Err(e.error.clone());
                }
                return Ok(Arc::clone(&e.ticks));
            }
            st = inner.cv.wait(st).unwrap();
        }
    }

    pub fn floor_day(ts: i64) -> i64 {
        ts.div_euclid(86400) * 86400
    }
}

#[cfg(not(moon_have_taos))]
mod imp {
    pub fn floor_day(ts: i64) -> i64 {
        ts.div_euclid(86400) * 86400
    }
}

pub struct TDFeed {
    #[cfg(moon_have_taos)]
    inner: Arc<imp::TdFeedInner>,
    #[cfg(moon_have_taos)]
    table: String,
    #[cfg(moon_have_taos)]
    mult: f64,
}

impl TDFeed {
    pub fn available() -> bool {
        cfg!(moon_have_taos)
    }

    pub fn create(
        url: &str,
        user: &str,
        password: &str,
        symbol: &str,
        mult: f64,
    ) -> MoonResult<TDFeed> {
        let env_cfg = std::env::var("TAOS_CONFIG_DIR").unwrap_or_default();
        if !env_cfg.is_empty() {
            td_set_config_dir(&env_cfg);
        }
        ensure_default_td_config();
        let ep = parse_td_endpoint(url)?;
        Self::create_with_endpoint(ep, user, password, symbol, mult)
    }

    #[cfg(moon_have_taos)]
    fn create_with_endpoint(
        ep: TdEndpoint,
        user: &str,
        password: &str,
        symbol: &str,
        mult: f64,
    ) -> MoonResult<TDFeed> {
        let sym = symbol.trim().to_lowercase();
        if sym.is_empty() {
            return Err("TDengine feed: 品种代码为空".into());
        }
        let user = if user.is_empty() { "root" } else { user };
        let pass = if password.is_empty() { "taosdata" } else { password };
        let mult = if mult > 0.0 { mult } else { 1.0 };
        let mut inner = Arc::new(imp::TdFeedInner {
            host: ep.host,
            port: ep.port,
            user: user.to_string(),
            pass: pass.to_string(),
            symbol: sym,
            table: String::new(),
            mult,
            state: Mutex::new(imp::FeedState {
                entries: BTreeMap::new(),
                jobs: VecDeque::new(),
                workers_started: false,
                stopping: false,
                prefetch_days: 8,
                keep_days: 16,
            }),
            cv: Condvar::new(),
            workers: Mutex::new(Vec::new()),
        });
        let table = {
            let conn = inner.connect()?;
            inner.resolve_table(&conn)?
        };
        Arc::get_mut(&mut inner)
            .expect("unique TDengine feed before workers")
            .table = table.clone();
        Ok(TDFeed {
            inner,
            table,
            mult,
        })
    }

    #[cfg(not(moon_have_taos))]
    fn create_with_endpoint(
        ep: TdEndpoint,
        user: &str,
        password: &str,
        symbol: &str,
        mult: f64,
    ) -> MoonResult<TDFeed> {
        let _ = (ep, user, password, symbol, mult);
        Err(
            "当前构建未启用 TDengine C 接口（需要 libtaos，Cargo 用 TAOS_LIBRARY=... 或 MOON_WITH_TAOS=0）"
                .into(),
        )
    }

    pub fn table(&self) -> &str {
        #[cfg(moon_have_taos)]
        {
            &self.table
        }
        #[cfg(not(moon_have_taos))]
        {
            ""
        }
    }

    pub fn mult(&self) -> f64 {
        #[cfg(moon_have_taos)]
        {
            self.mult
        }
        #[cfg(not(moon_have_taos))]
        {
            0.0
        }
    }

    pub fn set_cache_window(&self, prefetch_days: i32, keep_days: i32) {
        #[cfg(moon_have_taos)]
        {
            let mut st = self.inner.state.lock().unwrap();
            st.prefetch_days = prefetch_days.max(0);
            st.keep_days = keep_days.max(0);
        }
        #[cfg(not(moon_have_taos))]
        {
            let _ = (prefetch_days, keep_days);
        }
    }

    pub fn reset(&self) {
        #[cfg(moon_have_taos)]
        {
            let mut st = self.inner.state.lock().unwrap();
            st.entries.clear();
            st.jobs.clear();
            self.inner.cv.notify_all();
        }
    }

    fn load_day(&self, day: i64) -> MoonResult<Arc<Vec<Tick>>> {
        #[cfg(moon_have_taos)]
        {
            imp::load_day(&self.inner, day)
        }
        #[cfg(not(moon_have_taos))]
        {
            let _ = day;
            Err("当前构建未启用 TDengine C 接口".into())
        }
    }

    pub fn ticks(&self, from: i64, to: i64) -> MoonResult<Vec<Tick>> {
        let mut out = Vec::new();
        if to <= from {
            return Ok(out);
        }
        let mut day = imp::floor_day(from);
        while day < to {
            let all = self.load_day(day)?;
            let start = all.partition_point(|t| (t.ts as i64) < from);
            for t in &all[start..] {
                if t.ts as i64 >= to {
                    break;
                }
                out.push(t.clone());
            }
            day += 86400;
        }
        Ok(out)
    }

    pub fn bars_from_ticks(
        &self,
        from: i64,
        to: i64,
        period_seconds: i64,
    ) -> MoonResult<Vec<Bar>> {
        if period_seconds <= 0 {
            return Err("TDengine feed: bar 周期必须 > 0".into());
        }
        let mut agg = TickAgg::new(period_seconds);
        if to <= from {
            return Ok(agg.result());
        }
        let mut day = imp::floor_day(from);
        while day < to {
            let all = self.load_day(day)?;
            if from > day || to < day + 86400 {
                let seg: Vec<Tick> = all
                    .iter()
                    .filter(|t| {
                        let ti = t.ts as i64;
                        ti >= from && ti < to
                    })
                    .cloned()
                    .collect();
                agg.add_ticks(&seg);
            } else {
                agg.add_ticks(&all);
            }
            day += 86400;
        }
        Ok(agg.result())
    }

    pub fn bars_cached(
        &self,
        cache_dir: &str,
        symbol: &str,
        from: i64,
        to: i64,
        period_seconds: i64,
        from_cache: &mut bool,
    ) -> MoonResult<Vec<Bar>> {
        *from_cache = false;
        let sym = if symbol.trim().is_empty() {
            #[cfg(moon_have_taos)]
            {
                self.inner.symbol.clone()
            }
            #[cfg(not(moon_have_taos))]
            {
                String::new()
            }
        } else {
            symbol.trim().to_lowercase()
        };
        let mult = self.mult();
        if !cache_dir.is_empty() {
            let path = td_bars_cache_path(cache_dir, &sym, period_seconds, from, to, mult);
            if let Ok(bars) = td_load_bars_cache(&path) {
                if !bars.is_empty() {
                    *from_cache = true;
                    return Ok(bars);
                }
            }
        }
        let bars = self.bars_from_ticks(from, to, period_seconds)?;
        if !cache_dir.is_empty() && !bars.is_empty() {
            let path = td_bars_cache_path(cache_dir, &sym, period_seconds, from, to, mult);
            let _ = td_save_bars_cache(&path, &bars);
        }
        Ok(bars)
    }
}

impl TickFeed for TDFeed {
    fn ticks(&self, from: i64, to: i64) -> MoonResult<Vec<Tick>> {
        TDFeed::ticks(self, from, to)
    }
}

impl Drop for TDFeed {
    fn drop(&mut self) {
        #[cfg(moon_have_taos)]
        {
            {
                let mut st = self.inner.state.lock().unwrap();
                st.stopping = true;
                st.jobs.clear();
                self.inner.cv.notify_all();
            }
            let handles: Vec<JoinHandle<()>> = {
                let mut w = self.inner.workers.lock().unwrap();
                w.drain(..).collect()
            };
            for h in handles {
                let _ = h.join();
            }
        }
    }
}

impl std::fmt::Debug for TDFeed {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "TDFeed({})", self.table())
    }
}
