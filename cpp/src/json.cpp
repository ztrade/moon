#include "moon/json.hpp"

#include <cmath>
#include <cstdio>
#include <cstdlib>

namespace moon {
namespace {

class Parser {
 public:
  explicit Parser(std::string_view text) : text_(text) {}

  bool parse(Json& out, std::string& error) {
    skip_ws();
    if (!parse_value(out, error)) return false;
    skip_ws();
    if (pos_ != text_.size()) {
      error = "json: trailing characters at offset " + std::to_string(pos_);
      return false;
    }
    return true;
  }

 private:
  void skip_ws() {
    while (pos_ < text_.size()) {
      char c = text_[pos_];
      if (c == ' ' || c == '\t' || c == '\n' || c == '\r') {
        ++pos_;
      } else {
        break;
      }
    }
  }

  bool fail(const std::string& msg, std::string& error) {
    error = "json: " + msg + " at offset " + std::to_string(pos_);
    return false;
  }

  bool parse_value(Json& out, std::string& error) {
    skip_ws();
    if (pos_ >= text_.size()) return fail("unexpected end", error);
    char c = text_[pos_];
    switch (c) {
      case 'n':
        return parse_literal("null", Json(), out, error);
      case 't':
        return parse_literal("true", Json(true), out, error);
      case 'f':
        return parse_literal("false", Json(false), out, error);
      case '"': {
        std::string s;
        if (!parse_string(s, error)) return false;
        out = Json(std::move(s));
        return true;
      }
      case '[':
        return parse_array(out, error);
      case '{':
        return parse_object(out, error);
      default:
        if (c == '-' || (c >= '0' && c <= '9')) return parse_number(out, error);
        return fail("unexpected character", error);
    }
  }

  bool parse_literal(std::string_view lit, Json value, Json& out, std::string& error) {
    if (text_.substr(pos_, lit.size()) != lit) return fail("bad literal", error);
    pos_ += lit.size();
    out = std::move(value);
    return true;
  }

  bool parse_number(Json& out, std::string& error) {
    const size_t start = pos_;
    if (text_[pos_] == '-') ++pos_;
    while (pos_ < text_.size() && text_[pos_] >= '0' && text_[pos_] <= '9') ++pos_;
    if (pos_ < text_.size() && text_[pos_] == '.') {
      ++pos_;
      while (pos_ < text_.size() && text_[pos_] >= '0' && text_[pos_] <= '9') ++pos_;
    }
    if (pos_ < text_.size() && (text_[pos_] == 'e' || text_[pos_] == 'E')) {
      ++pos_;
      if (pos_ < text_.size() && (text_[pos_] == '+' || text_[pos_] == '-')) ++pos_;
      while (pos_ < text_.size() && text_[pos_] >= '0' && text_[pos_] <= '9') ++pos_;
    }
    std::string num(text_.substr(start, pos_ - start));
    char* end = nullptr;
    double v = std::strtod(num.c_str(), &end);
    if (end == num.c_str() || *end != '\0') return fail("bad number", error);
    out = Json(v);
    return true;
  }

  static void append_utf8(std::string& out, unsigned cp) {
    if (cp <= 0x7F) {
      out.push_back(static_cast<char>(cp));
    } else if (cp <= 0x7FF) {
      out.push_back(static_cast<char>(0xC0 | (cp >> 6)));
      out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
    } else {
      out.push_back(static_cast<char>(0xE0 | (cp >> 12)));
      out.push_back(static_cast<char>(0x80 | ((cp >> 6) & 0x3F)));
      out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
    }
  }

  bool parse_string(std::string& out, std::string& error) {
    if (pos_ >= text_.size() || text_[pos_] != '"') return fail("expected string", error);
    ++pos_;
    out.clear();
    while (pos_ < text_.size()) {
      char c = text_[pos_++];
      if (c == '"') return true;
      if (static_cast<unsigned char>(c) < 0x20) return fail("control char in string", error);
      if (c != '\\') {
        out.push_back(c);
        continue;
      }
      if (pos_ >= text_.size()) return fail("bad escape", error);
      char e = text_[pos_++];
      switch (e) {
        case '"':
        case '\\':
        case '/':
          out.push_back(e);
          break;
        case 'b':
          out.push_back('\b');
          break;
        case 'f':
          out.push_back('\f');
          break;
        case 'n':
          out.push_back('\n');
          break;
        case 'r':
          out.push_back('\r');
          break;
        case 't':
          out.push_back('\t');
          break;
        case 'u': {
          if (pos_ + 4 > text_.size()) return fail("bad unicode escape", error);
          unsigned cp = 0;
          for (int i = 0; i < 4; ++i) {
            char h = text_[pos_++];
            cp <<= 4;
            if (h >= '0' && h <= '9')
              cp |= static_cast<unsigned>(h - '0');
            else if (h >= 'a' && h <= 'f')
              cp |= static_cast<unsigned>(h - 'a' + 10);
            else if (h >= 'A' && h <= 'F')
              cp |= static_cast<unsigned>(h - 'A' + 10);
            else
              return fail("bad unicode escape", error);
          }
          append_utf8(out, cp);
          break;
        }
        default:
          return fail("bad escape", error);
      }
    }
    return fail("unterminated string", error);
  }

  bool parse_array(Json& out, std::string& error) {
    ++pos_;
    Json::Array arr;
    skip_ws();
    if (pos_ < text_.size() && text_[pos_] == ']') {
      ++pos_;
      out = Json(std::move(arr));
      return true;
    }
    while (true) {
      Json item;
      if (!parse_value(item, error)) return false;
      arr.push_back(std::move(item));
      skip_ws();
      if (pos_ >= text_.size()) return fail("unterminated array", error);
      if (text_[pos_] == ']') {
        ++pos_;
        out = Json(std::move(arr));
        return true;
      }
      if (text_[pos_] != ',') return fail("expected ',' in array", error);
      ++pos_;
    }
  }

  bool parse_object(Json& out, std::string& error) {
    ++pos_;
    Json::Object obj;
    skip_ws();
    if (pos_ < text_.size() && text_[pos_] == '}') {
      ++pos_;
      out = Json(std::move(obj));
      return true;
    }
    while (true) {
      skip_ws();
      std::string key;
      if (!parse_string(key, error)) return false;
      skip_ws();
      if (pos_ >= text_.size() || text_[pos_] != ':') return fail("expected ':'", error);
      ++pos_;
      Json val;
      if (!parse_value(val, error)) return false;
      obj[std::move(key)] = std::move(val);
      skip_ws();
      if (pos_ >= text_.size()) return fail("unterminated object", error);
      if (text_[pos_] == '}') {
        ++pos_;
        out = Json(std::move(obj));
        return true;
      }
      if (text_[pos_] != ',') return fail("expected ',' in object", error);
      ++pos_;
    }
  }

  std::string_view text_;
  size_t pos_ = 0;
};

std::string escape_string(const std::string& s) {
  std::string out;
  out.reserve(s.size() + 2);
  out.push_back('"');
  for (unsigned char c : s) {
    switch (c) {
      case '"':
        out += "\\\"";
        break;
      case '\\':
        out += "\\\\";
        break;
      case '\b':
        out += "\\b";
        break;
      case '\f':
        out += "\\f";
        break;
      case '\n':
        out += "\\n";
        break;
      case '\r':
        out += "\\r";
        break;
      case '\t':
        out += "\\t";
        break;
      default:
        if (c < 0x20) {
          char buf[8];
          std::snprintf(buf, sizeof(buf), "\\u%04x", c);
          out += buf;
        } else {
          out.push_back(static_cast<char>(c));
        }
    }
  }
  out.push_back('"');
  return out;
}

void dump_value(const Json& v, int indent, int depth, std::string& out) {
  auto newline = [&](int d) {
    (void)d;
    if (indent < 0) return;
    out.push_back('\n');
  };
  switch (v.type()) {
    case Json::Type::Null:
      out += "null";
      break;
    case Json::Type::Bool:
      out += v.as_bool() ? "true" : "false";
      break;
    case Json::Type::Number: {
      double n = v.as_number();
      if (std::isfinite(n) && n == std::floor(n) && std::fabs(n) < 1e15) {
        char buf[32];
        std::snprintf(buf, sizeof(buf), "%.0f", n);
        out += buf;
      } else {
        char buf[40];
        std::snprintf(buf, sizeof(buf), "%.10g", n);
        out += buf;
      }
      break;
    }
    case Json::Type::String:
      out += escape_string(v.as_string());
      break;
    case Json::Type::Array: {
      const auto& arr = v.array();
      if (arr.empty()) {
        out += "[]";
        break;
      }
      out.push_back('[');
      for (size_t i = 0; i < arr.size(); ++i) {
        if (i > 0) out.push_back(',');
        newline(depth + 1);
        if (indent >= 0) out.append(static_cast<size_t>(indent * (depth + 1)), ' ');
        dump_value(arr[i], indent, depth + 1, out);
      }
      newline(depth);
      if (indent >= 0) out.append(static_cast<size_t>(indent * depth), ' ');
      out.push_back(']');
      break;
    }
    case Json::Type::Object: {
      const auto& obj = v.object();
      if (obj.empty()) {
        out += "{}";
        break;
      }
      out.push_back('{');
      bool first = true;
      for (const auto& [k, val] : obj) {
        if (!first) out.push_back(',');
        first = false;
        newline(depth + 1);
        if (indent >= 0) out.append(static_cast<size_t>(indent * (depth + 1)), ' ');
        out += escape_string(k);
        out += indent >= 0 ? ": " : ":";
        dump_value(val, indent, depth + 1, out);
      }
      newline(depth);
      if (indent >= 0) out.append(static_cast<size_t>(indent * depth), ' ');
      out.push_back('}');
      break;
    }
  }
}

}  // namespace

bool Json::parse(std::string_view text, Json& out, std::string& error) {
  Parser p(text);
  return p.parse(out, error);
}

std::string Json::dump(int indent) const {
  std::string out;
  dump_value(*this, indent, 0, out);
  return out;
}

}  // namespace moon
