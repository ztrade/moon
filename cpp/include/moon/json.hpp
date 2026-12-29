#pragma once

#include <cstddef>
#include <map>
#include <string>
#include <string_view>
#include <variant>
#include <vector>

namespace moon {

// Tiny dependency-free JSON value used for spec files and reports.
class Json {
 public:
  enum class Type { Null, Bool, Number, String, Array, Object };

  using Array = std::vector<Json>;
  using Object = std::map<std::string, Json>;

  Json() = default;
  Json(std::nullptr_t) {}
  Json(bool v) : type_(Type::Bool), bool_(v) {}
  Json(double v) : type_(Type::Number), number_(v) {}
  Json(int v) : type_(Type::Number), number_(static_cast<double>(v)) {}
  Json(int64_t v) : type_(Type::Number), number_(static_cast<double>(v)) {}
  Json(std::string v) : type_(Type::String), string_(std::move(v)) {}
  Json(const char* v) : type_(Type::String), string_(v) {}
  Json(Array v) : type_(Type::Array), array_(std::move(v)) {}
  Json(Object v) : type_(Type::Object), object_(std::move(v)) {}

  [[nodiscard]] Type type() const noexcept { return type_; }
  [[nodiscard]] bool is_null() const noexcept { return type_ == Type::Null; }
  [[nodiscard]] bool is_bool() const noexcept { return type_ == Type::Bool; }
  [[nodiscard]] bool is_number() const noexcept { return type_ == Type::Number; }
  [[nodiscard]] bool is_string() const noexcept { return type_ == Type::String; }
  [[nodiscard]] bool is_array() const noexcept { return type_ == Type::Array; }
  [[nodiscard]] bool is_object() const noexcept { return type_ == Type::Object; }

  [[nodiscard]] bool as_bool() const noexcept { return bool_; }
  [[nodiscard]] double as_number() const noexcept { return number_; }
  [[nodiscard]] int as_int() const noexcept { return static_cast<int>(number_); }
  [[nodiscard]] const std::string& as_string() const noexcept { return string_; }
  [[nodiscard]] const Array& array() const noexcept { return array_; }
  [[nodiscard]] const Object& object() const noexcept { return object_; }

  [[nodiscard]] bool contains(const std::string& key) const {
    return type_ == Type::Object && object_.find(key) != object_.end();
  }
  [[nodiscard]] const Json& at(const std::string& key) const {
    static const Json null_value;
    if (type_ != Type::Object) return null_value;
    auto it = object_.find(key);
    return it == object_.end() ? null_value : it->second;
  }

  static bool parse(std::string_view text, Json& out, std::string& error);
  [[nodiscard]] std::string dump(int indent = -1) const;

 private:
  Type type_ = Type::Null;
  bool bool_ = false;
  double number_ = 0.0;
  std::string string_;
  Array array_;
  Object object_;
};

}  // namespace moon
