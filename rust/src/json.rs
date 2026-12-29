use std::collections::BTreeMap;
use std::sync::OnceLock;

#[derive(Clone, Debug, PartialEq)]
pub enum Json {
    Null,
    Bool(bool),
    Number(f64),
    String(String),
    Array(Vec<Json>),
    Object(BTreeMap<String, Json>),
}

impl Default for Json {
    fn default() -> Self {
        Json::Null
    }
}

impl From<bool> for Json {
    fn from(v: bool) -> Self {
        Json::Bool(v)
    }
}
impl From<i32> for Json {
    fn from(v: i32) -> Self {
        Json::Number(v as f64)
    }
}
impl From<i64> for Json {
    fn from(v: i64) -> Self {
        Json::Number(v as f64)
    }
}
impl From<usize> for Json {
    fn from(v: usize) -> Self {
        Json::Number(v as f64)
    }
}
impl From<f64> for Json {
    fn from(v: f64) -> Self {
        Json::Number(v)
    }
}
impl From<String> for Json {
    fn from(v: String) -> Self {
        Json::String(v)
    }
}
impl From<&str> for Json {
    fn from(v: &str) -> Self {
        Json::String(v.to_string())
    }
}
impl From<Vec<Json>> for Json {
    fn from(v: Vec<Json>) -> Self {
        Json::Array(v)
    }
}
impl From<BTreeMap<String, Json>> for Json {
    fn from(v: BTreeMap<String, Json>) -> Self {
        Json::Object(v)
    }
}

impl Json {
    pub fn is_null(&self) -> bool {
        matches!(self, Json::Null)
    }
    pub fn is_bool(&self) -> bool {
        matches!(self, Json::Bool(_))
    }
    pub fn is_number(&self) -> bool {
        matches!(self, Json::Number(_))
    }
    pub fn is_string(&self) -> bool {
        matches!(self, Json::String(_))
    }
    pub fn is_array(&self) -> bool {
        matches!(self, Json::Array(_))
    }
    pub fn is_object(&self) -> bool {
        matches!(self, Json::Object(_))
    }
    pub fn as_bool(&self) -> bool {
        match self {
            Json::Bool(v) => *v,
            _ => false,
        }
    }
    pub fn as_f64(&self) -> f64 {
        match self {
            Json::Number(v) => *v,
            _ => 0.0,
        }
    }
    pub fn as_number(&self) -> f64 {
        self.as_f64()
    }
    pub fn as_int(&self) -> i32 {
        self.as_f64() as i32
    }
    pub fn as_string(&self) -> &str {
        match self {
            Json::String(v) => v.as_str(),
            _ => "",
        }
    }
    pub fn as_str(&self) -> &str {
        self.as_string()
    }
    pub fn array(&self) -> &[Json] {
        match self {
            Json::Array(v) => v.as_slice(),
            _ => &[],
        }
    }
    pub fn object(&self) -> &BTreeMap<String, Json> {
        static EMPTY: OnceLock<BTreeMap<String, Json>> = OnceLock::new();
        match self {
            Json::Object(v) => v,
            _ => EMPTY.get_or_init(BTreeMap::new),
        }
    }
    pub fn contains(&self, key: &str) -> bool {
        matches!(self, Json::Object(m) if m.contains_key(key))
    }
    pub fn get(&self, key: &str) -> Option<&Json> {
        match self {
            Json::Object(m) => m.get(key),
            _ => None,
        }
    }
    pub fn at(&self, key: &str) -> &Json {
        static NULL: OnceLock<Json> = OnceLock::new();
        self.get(key).unwrap_or_else(|| NULL.get_or_init(|| Json::Null))
    }

    pub fn parse(text: &str) -> Result<Json, String> {
        let mut p = Parser {
            bytes: text.as_bytes(),
            pos: 0,
        };
        p.skip_ws();
        let out = p.parse_value()?;
        p.skip_ws();
        if p.pos != p.bytes.len() {
            return Err(format!("json: trailing characters at offset {}", p.pos));
        }
        Ok(out)
    }

    pub fn dump(&self, indent: i32) -> String {
        let mut out = String::new();
        dump_value(self, indent, 0, &mut out);
        out
    }
}

struct Parser<'a> {
    bytes: &'a [u8],
    pos: usize,
}

impl<'a> Parser<'a> {
    fn skip_ws(&mut self) {
        while self.pos < self.bytes.len() {
            let c = self.bytes[self.pos];
            if c == b' ' || c == b'\t' || c == b'\n' || c == b'\r' {
                self.pos += 1;
            } else {
                break;
            }
        }
    }
    fn fail<T>(&self, msg: &str) -> Result<T, String> {
        Err(format!("json: {} at offset {}", msg, self.pos))
    }
    fn parse_value(&mut self) -> Result<Json, String> {
        self.skip_ws();
        if self.pos >= self.bytes.len() {
            return self.fail("unexpected end");
        }
        match self.bytes[self.pos] {
            b'n' => {
                self.literal("null")?;
                Ok(Json::Null)
            }
            b't' => {
                self.literal("true")?;
                Ok(Json::Bool(true))
            }
            b'f' => {
                self.literal("false")?;
                Ok(Json::Bool(false))
            }
            b'"' => Ok(Json::String(self.parse_string()?)),
            b'[' => self.parse_array(),
            b'{' => self.parse_object(),
            c if c == b'-' || c.is_ascii_digit() => self.parse_number(),
            _ => self.fail("unexpected character"),
        }
    }
    fn literal(&mut self, lit: &str) -> Result<(), String> {
        if self.pos + lit.len() > self.bytes.len()
            || &self.bytes[self.pos..self.pos + lit.len()] != lit.as_bytes()
        {
            return self.fail("bad literal");
        }
        self.pos += lit.len();
        Ok(())
    }
    fn parse_number(&mut self) -> Result<Json, String> {
        let start = self.pos;
        if self.bytes[self.pos] == b'-' {
            self.pos += 1;
        }
        while self.pos < self.bytes.len() && self.bytes[self.pos].is_ascii_digit() {
            self.pos += 1;
        }
        if self.pos < self.bytes.len() && self.bytes[self.pos] == b'.' {
            self.pos += 1;
            while self.pos < self.bytes.len() && self.bytes[self.pos].is_ascii_digit() {
                self.pos += 1;
            }
        }
        if self.pos < self.bytes.len()
            && (self.bytes[self.pos] == b'e' || self.bytes[self.pos] == b'E')
        {
            self.pos += 1;
            if self.pos < self.bytes.len()
                && (self.bytes[self.pos] == b'+' || self.bytes[self.pos] == b'-')
            {
                self.pos += 1;
            }
            while self.pos < self.bytes.len() && self.bytes[self.pos].is_ascii_digit() {
                self.pos += 1;
            }
        }
        let s = std::str::from_utf8(&self.bytes[start..self.pos])
            .map_err(|_| "json: bad number".to_string())?;
        let v: f64 = s.parse().map_err(|_| "json: bad number".to_string())?;
        Ok(Json::Number(v))
    }
    fn parse_string(&mut self) -> Result<String, String> {
        if self.pos >= self.bytes.len() || self.bytes[self.pos] != b'"' {
            return self.fail("expected string");
        }
        self.pos += 1;
        let mut out: Vec<u8> = Vec::new();
        while self.pos < self.bytes.len() {
            let c = self.bytes[self.pos];
            self.pos += 1;
            if c == b'"' {
                return String::from_utf8(out).map_err(|_| "json: invalid utf8".to_string());
            }
            if c < 0x20 {
                return self.fail("control char in string");
            }
            if c != b'\\' {
                out.push(c);
                continue;
            }
            if self.pos >= self.bytes.len() {
                return self.fail("bad escape");
            }
            let e = self.bytes[self.pos];
            self.pos += 1;
            match e {
                b'"' | b'\\' | b'/' => out.push(e),
                b'b' => out.push(8),
                b'f' => out.push(12),
                b'n' => out.push(b'\n'),
                b'r' => out.push(b'\r'),
                b't' => out.push(b'\t'),
                b'u' => {
                    if self.pos + 4 > self.bytes.len() {
                        return self.fail("bad unicode escape");
                    }
                    let mut cp: u32 = 0;
                    for _ in 0..4 {
                        let h = self.bytes[self.pos];
                        self.pos += 1;
                        cp <<= 4;
                        match h {
                            b'0'..=b'9' => cp |= (h - b'0') as u32,
                            b'a'..=b'f' => cp |= (h - b'a' + 10) as u32,
                            b'A'..=b'F' => cp |= (h - b'A' + 10) as u32,
                            _ => return self.fail("bad unicode escape"),
                        }
                    }
                    if let Some(ch) = char::from_u32(cp) {
                        let mut buf = [0u8; 4];
                        out.extend_from_slice(ch.encode_utf8(&mut buf).as_bytes());
                    }
                }
                _ => return self.fail("bad escape"),
            }
        }
        self.fail("unterminated string")
    }
    fn parse_array(&mut self) -> Result<Json, String> {
        self.pos += 1;
        let mut arr = Vec::new();
        self.skip_ws();
        if self.pos < self.bytes.len() && self.bytes[self.pos] == b']' {
            self.pos += 1;
            return Ok(Json::Array(arr));
        }
        loop {
            let item = self.parse_value()?;
            arr.push(item);
            self.skip_ws();
            if self.pos >= self.bytes.len() {
                return self.fail("unterminated array");
            }
            if self.bytes[self.pos] == b']' {
                self.pos += 1;
                return Ok(Json::Array(arr));
            }
            if self.bytes[self.pos] != b',' {
                return self.fail("expected ',' in array");
            }
            self.pos += 1;
        }
    }
    fn parse_object(&mut self) -> Result<Json, String> {
        self.pos += 1;
        let mut obj = BTreeMap::new();
        self.skip_ws();
        if self.pos < self.bytes.len() && self.bytes[self.pos] == b'}' {
            self.pos += 1;
            return Ok(Json::Object(obj));
        }
        loop {
            self.skip_ws();
            let key = self.parse_string()?;
            self.skip_ws();
            if self.pos >= self.bytes.len() || self.bytes[self.pos] != b':' {
                return self.fail("expected ':'");
            }
            self.pos += 1;
            let val = self.parse_value()?;
            obj.insert(key, val);
            self.skip_ws();
            if self.pos >= self.bytes.len() {
                return self.fail("unterminated object");
            }
            if self.bytes[self.pos] == b'}' {
                self.pos += 1;
                return Ok(Json::Object(obj));
            }
            if self.bytes[self.pos] != b',' {
                return self.fail("expected ',' in object");
            }
            self.pos += 1;
        }
    }
}

fn escape_string(s: &str) -> String {
    let mut out = String::with_capacity(s.len() + 2);
    out.push('"');
    for ch in s.chars() {
        match ch {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\u{0008}' => out.push_str("\\b"),
            '\u{000c}' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            c if (c as u32) < 0x20 => out.push_str(&format!("\\u{:04x}", c as u32)),
            c => out.push(c),
        }
    }
    out.push('"');
    out
}

fn dump_value(v: &Json, indent: i32, depth: usize, out: &mut String) {
    let newline = |out: &mut String| {
        if indent >= 0 {
            out.push('\n');
        }
    };
    match v {
        Json::Null => out.push_str("null"),
        Json::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Json::Number(n) => {
            if !n.is_finite() {
                out.push_str("null");
            } else if *n == n.floor() && n.abs() < 1e15 {
                out.push_str(&format!("{:.0}", n));
            } else {
                out.push_str(&format!("{}", n));
            }
        }
        Json::String(s) => out.push_str(&escape_string(s)),
        Json::Array(arr) => {
            if arr.is_empty() {
                out.push_str("[]");
                return;
            }
            out.push('[');
            for (i, item) in arr.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                newline(out);
                if indent >= 0 {
                    out.push_str(&" ".repeat(indent as usize * (depth + 1)));
                }
                dump_value(item, indent, depth + 1, out);
            }
            newline(out);
            if indent >= 0 {
                out.push_str(&" ".repeat(indent as usize * depth));
            }
            out.push(']');
        }
        Json::Object(obj) => {
            if obj.is_empty() {
                out.push_str("{}");
                return;
            }
            out.push('{');
            for (i, (k, val)) in obj.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                newline(out);
                if indent >= 0 {
                    out.push_str(&" ".repeat(indent as usize * (depth + 1)));
                }
                out.push_str(&escape_string(k));
                out.push_str(if indent >= 0 { ": " } else { ":" });
                dump_value(val, indent, depth + 1, out);
            }
            newline(out);
            if indent >= 0 {
                out.push_str(&" ".repeat(indent as usize * depth));
            }
            out.push('}');
        }
    }
}
