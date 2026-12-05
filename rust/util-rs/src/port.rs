//! The Rust port of `src/util/`.

#![forbid(unsafe_code)]

use crate::js::{self, as_number, is_undefined};
use serde_json::Value;
use unicode_normalization::UnicodeNormalization;

/// Exact ECMA-262 `WhiteSpace` + `LineTerminator` (25 chars: includes U+FEFF, excludes U+0085).
pub fn is_js_whitespace(c: char) -> bool {
    matches!(c, '\t'..='\r' | ' ' | '\u{2000}'..='\u{200A}')
        || "\u{A0}\u{1680}\u{2028}\u{2029}\u{202F}\u{205F}\u{3000}\u{FEFF}".contains(c)
}

/// Pure-Rust string port of `formatSlug` (`src/util/format.js:1`).
pub fn format_slug_str(input: &str) -> String {
    let owned: String;
    let src = if input.is_ascii() {
        input
    } else {
        owned = input
            .nfd()
            .filter(|c| !matches!(c, '\u{0300}'..='\u{036F}'))
            .map(|c| if matches!(c, 'đ' | 'Đ') { 'd' } else { c })
            .collect();
        &owned
    };
    let (mut out, mut hy) = (String::with_capacity(src.len()), false);
    for c in src.trim_matches(is_js_whitespace).chars() {
        let c = c.to_ascii_lowercase();
        if c.is_ascii_lowercase() || c.is_ascii_digit() {
            out.push(c);
            hy = false;
        } else if (c == '-' || is_js_whitespace(c)) && !hy {
            out.push('-');
            hy = true;
        }
    }
    out
}

/// Pure-Rust string port of `validateEmail` (`src/util/validate.js:1`).
pub fn validate_email_str(email: &str) -> bool {
    let Some((a, b)) = email.split_once('@') else {
        return false;
    };
    if a.is_empty() || b.contains('@') || email.chars().any(is_js_whitespace) {
        return false;
    }
    let mut c = b.chars();
    c.next().is_some() && c.next_back().is_some() && c.any(|ch| ch == '.')
}

fn matches_password(s: &str, max_len: Option<usize>) -> bool {
    let (mut n, mut mask) = (0usize, 0u8);
    for c in s.chars() {
        n += 1;
        match c {
            'a'..='z' => mask |= 1,
            'A'..='Z' => mask |= 2,
            '0'..='9' => mask |= 4,
            c if c.is_ascii_punctuation() || c == '¥' => mask |= 8,
            _ => return false,
        }
    }
    n >= 8 && max_len.is_none_or(|m| n <= m) && mask.count_ones() >= 2
}

/// Pure-Rust string port of `validatePassword` (`src/util/validate.js:6`).
pub fn validate_password_str(password: &str) -> bool {
    matches_password(password, Some(20))
}

fn js_str(v: &Value, elem: bool) -> String {
    if elem && (v.is_null() || is_undefined(v)) {
        return String::new();
    }
    if let Some(n) = as_number(v) {
        return js::number_to_string(n);
    }
    if let Some(u) = js::string_units(v) {
        return String::from_utf16_lossy(&u);
    }
    match v {
        Value::Null => "null".into(),
        Value::Bool(b) => b.to_string(),
        Value::Array(a) => {
            let items: Vec<_> = a.iter().map(|x| js_str(x, true)).collect();
            items.join(",")
        }
        _ if is_undefined(v) => "undefined".into(),
        Value::Object(o) if o.len() == 1 => match o.get("$bigint") {
            Some(Value::String(b)) => b.clone(),
            _ => "[object Object]".into(),
        },
        _ => "[object Object]".into(),
    }
}

/// Port of `formatSlug` (`src/util/format.js:1`).
pub fn format_slug(str: Value) -> Result<Value, String> {
    if let Some(s) = str.as_str() {
        return Ok(Value::String(format_slug_str(s)));
    }
    if let Some(u) = js::string_units(&str) {
        return Ok(Value::String(format_slug_str(&String::from_utf16_lossy(
            &u,
        ))));
    }
    if str.is_null() {
        return Err("TypeError: Cannot read properties of null (reading 'normalize')".into());
    }
    if is_undefined(&str) {
        return Err("TypeError: Cannot read properties of undefined (reading 'normalize')".into());
    }
    Err("TypeError: str.normalize is not a function".into())
}

/// Port of `validateEmail` (`src/util/validate.js:1`).
pub fn validate_email(email: Value) -> Result<Value, String> {
    Ok(Value::Bool(match &email {
        Value::String(s) => validate_email_str(s),
        _ => validate_email_str(&js_str(&email, false)),
    }))
}

/// Port of `validatePassword` (`src/util/validate.js:6`).
pub fn validate_password(password: Value) -> Result<Value, String> {
    Ok(Value::Bool(match &password {
        Value::String(s) => validate_password_str(s),
        Value::Array(a) => a.len() <= 20 && matches_password(&js_str(&password, false), None),
        _ => matches_password(&js_str(&password, false), None),
    }))
}

/// Port of `validateConfirmPassword` (`src/util/validate.js:15`).
pub fn validate_confirm_password(a: Value, b: Value) -> Result<Value, String> {
    let eq = match (&a, &b) {
        _ if is_undefined(&a) || is_undefined(&b) => is_undefined(&a) && is_undefined(&b),
        _ if as_number(&a).is_some() && as_number(&b).is_some() => as_number(&a) == as_number(&b),
        (Value::Null, Value::Null) => true,
        (Value::Bool(x), Value::Bool(y)) => x == y,
        (Value::String(x), Value::String(y)) => x == y,
        (Value::Object(x), Value::Object(y)) if x.len() == 1 && y.len() == 1 => {
            (x.contains_key("$utf16") || x.contains_key("$bigint")) && x == y
        }
        _ => false,
    };
    Ok(Value::Bool(eq))
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn test_format_slug() {
        let f = format_slug_str;
        assert_eq!(f("Đường đến TP Hồ Chí Minh"), "duong-den-tp-ho-chi-minh");
        assert_eq!(f("đặng ĐỖ ế ộ ử ữ ợ ệ"), "dang-do-e-o-u-u-o-e");
        assert_eq!(f("e\u{0302}\u{0323} o\u{0302} u\u{031B}\u{0309}"), "e-o-u");
        assert!(f(" \u{0300} hi") == "hi" && f("\u{20D0} hi") == "-hi" && f("Ð vs Đ") == "-vs-d");
        assert!(f("🎉 hi 🎉") == "-hi-" && f("!   !") == "-" && f("---a ! b---") == "-a-b-");
        assert_eq!(
            f("İstanbul ırmak \u{212A}elvin \u{FB01}le"),
            "istanbul-rmak-kelvin-le"
        );
        assert!(f("\u{FEFF}a\u{FEFF}b\u{FEFF}") == "a-b" && f("\u{0085}a\u{0085}b") == "ab");
        assert_eq!(f("a\u{00A0}b\u{3000}c\u{2028}d\u{000B}e"), "a-b-c-d-e");
        let lone = json!({"$utf16": [65, 0xD800, 66]});
        assert!(format_slug(Value::Null).is_err() && format_slug(js::undefined()).is_err());
        assert_eq!(format_slug(lone), Ok(json!("ab")));
    }

    #[test]
    fn test_validate_email() {
        let m = validate_email_str;
        assert!(m("user@example.com") && m("người@việt.vn") && m("a@...") && m("a\u{0085}b@c.com"));
        assert!(!m("a\u{00A0}b@c.com") && !m("a\u{FEFF}b@c.com") && !m("a@b.com\n") && !m("a@b."));
        assert_eq!(validate_email(json!(["a@b.c"])), Ok(json!(true)));
        assert_eq!(validate_email(Value::Null), Ok(json!(false)));
    }

    #[test]
    fn test_validate_password() {
        let (p, vp) = (validate_password_str, validate_password);
        assert!(p("abcdefg1") && p("ABCDEFG1") && p("abcdefgA") && p("abcdefg!") && p("1234567!"));
        assert!(p(&format!("{}¥", "a".repeat(19))) && !p(&format!("{}¥", "a".repeat(20))));
        assert!(!p("Abcdef1") && !p("abcdefgh") && !p("Abcd 1234") && !p("abcdefg١"));
        assert!(!p("MậtKhẩu1!") && !p("abcdefg€"));
        assert_eq!(vp(json!(-12345678)), Ok(json!(true)));
        assert_eq!(vp(json!(["abcdefg123456789012345"])), Ok(json!(true)));
    }

    #[test]
    fn test_validate_confirm_password() {
        let eq = |a, b| validate_confirm_password(a, b) == Ok(json!(true));
        let u = |c: u16| json!({"$utf16": [97, c]});
        assert!(eq(json!("Ab1!"), json!("Ab1!")) && !eq(json!("e\u{0301}"), json!("\u{00E9}")));
        assert!(eq(js::undefined(), js::undefined()) && !eq(Value::Null, js::undefined()));
        assert!(eq(js::number(-0.0), json!(0)) && !eq(js::number(f64::NAN), js::number(f64::NAN)));
        assert!(
            !eq(json!({}), json!({})) && !eq(json!([]), json!([])) && !eq(u(0xD800), u(0xD801))
        );
    }
}
