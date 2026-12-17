package utilrs

import (
	"errors"
	"math/bits"
	"strconv"
	"strings"
	"unicode/utf16"

	"golang.org/x/text/unicode/norm"
)

// IsJSWhitespace matches exact ECMA-262 WhiteSpace + LineTerminator
// (25 chars: includes U+FEFF, excludes U+0085).
func IsJSWhitespace(c rune) bool {
	if (c >= '\t' && c <= '\r') || c == ' ' || (c >= 0x2000 && c <= 0x200A) {
		return true
	}
	switch c {
	case 0x00A0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	default:
		return false
	}
}

func isAllASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func toASCIILower(c rune) rune {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// FormatSlugStr is the pure-Go string port of formatSlug (src/util/format.js).
func FormatSlugStr(input string) string {
	src := input
	if !isAllASCII(input) {
		decomposed := norm.NFD.String(input)
		var b strings.Builder
		b.Grow(len(decomposed))
		for _, c := range decomposed {
			if c >= 0x0300 && c <= 0x036F {
				continue
			}
			if c == 'đ' || c == 'Đ' {
				b.WriteByte('d')
			} else {
				b.WriteRune(c)
			}
		}
		src = b.String()
	}

	trimmed := strings.TrimFunc(src, IsJSWhitespace)
	var out strings.Builder
	out.Grow(len(trimmed))
	hy := false
	for _, c := range trimmed {
		c = toASCIILower(c)
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			out.WriteRune(c)
			hy = false
		} else if (c == '-' || IsJSWhitespace(c)) && !hy {
			out.WriteByte('-')
			hy = true
		}
	}
	return out.String()
}

// ValidateEmailStr is the pure-Go string port of validateEmail (src/util/validate.js).
func ValidateEmailStr(email string) bool {
	a, b, ok := strings.Cut(email, "@")
	if !ok {
		return false
	}
	if len(a) == 0 || strings.ContainsRune(b, '@') {
		return false
	}
	for _, ch := range email {
		if IsJSWhitespace(ch) {
			return false
		}
	}
	runes := []rune(b)
	if len(runes) < 3 {
		return false
	}
	for _, ch := range runes[1 : len(runes)-1] {
		if ch == '.' {
			return true
		}
	}
	return false
}

func isASCIIPunctuation(c rune) bool {
	return (c >= '!' && c <= '/') ||
		(c >= ':' && c <= '@') ||
		(c >= '[' && c <= '`') ||
		(c >= '{' && c <= '~')
}

func matchesPassword(s string, maxLen int) bool {
	n := 0
	var mask uint8
	for _, c := range s {
		n++
		switch {
		case c >= 'a' && c <= 'z':
			mask |= 1
		case c >= 'A' && c <= 'Z':
			mask |= 2
		case c >= '0' && c <= '9':
			mask |= 4
		case isASCIIPunctuation(c) || c == '¥':
			mask |= 8
		default:
			return false
		}
	}
	if n < 8 {
		return false
	}
	if maxLen >= 0 && n > maxLen {
		return false
	}
	return bits.OnesCount8(mask) >= 2
}

// ValidatePasswordStr is the pure-Go string port of validatePassword (src/util/validate.js).
func ValidatePasswordStr(password string) bool {
	return matchesPassword(password, 20)
}

func jsStr(v any, elem bool) string {
	if elem && (v == nil || IsUndefined(v)) {
		return ""
	}
	if n, ok := AsNumber(v); ok {
		return NumberToString(n)
	}
	if u, ok := StringUnits(v); ok {
		return string(utf16.Decode(u))
	}
	if v == nil {
		return "null"
	}
	if IsUndefined(v) {
		return "undefined"
	}
	switch val := v.(type) {
	case bool:
		return strconv.FormatBool(val)
	case []any:
		items := make([]string, len(val))
		for i, x := range val {
			items[i] = jsStr(x, true)
		}
		return strings.Join(items, ",")
	case []string:
		return strings.Join(val, ",")
	case map[string]any:
		if len(val) == 1 {
			if bi, ok := val["$bigint"].(string); ok {
				return bi
			}
		}
		return "[object Object]"
	default:
		return "[object Object]"
	}
}

// FormatSlug ports JS formatSlug(str) with exact TypeError messages on non-string values.
func FormatSlug(v any) (string, error) {
	if s, ok := v.(string); ok {
		return FormatSlugStr(s), nil
	}
	if u, ok := StringUnits(v); ok {
		return FormatSlugStr(string(utf16.Decode(u))), nil
	}
	if v == nil {
		return "", errors.New("TypeError: Cannot read properties of null (reading 'normalize')")
	}
	if IsUndefined(v) {
		return "", errors.New("TypeError: Cannot read properties of undefined (reading 'normalize')")
	}
	return "", errors.New("TypeError: str.normalize is not a function")
}

// ValidateEmail ports JS validateEmail(email).
func ValidateEmail(v any) bool {
	if s, ok := v.(string); ok {
		return ValidateEmailStr(s)
	}
	return ValidateEmailStr(jsStr(v, false))
}

// ValidatePassword ports JS validatePassword(password).
func ValidatePassword(v any) bool {
	switch val := v.(type) {
	case string:
		return ValidatePasswordStr(val)
	case []any:
		return len(val) <= 20 && matchesPassword(jsStr(val, false), -1)
	case []string:
		return len(val) <= 20 && matchesPassword(jsStr(val, false), -1)
	default:
		return matchesPassword(jsStr(v, false), -1)
	}
}

func sameMarkerMap(a, b map[string]any) bool {
	if len(a) != 1 || len(b) != 1 {
		return false
	}
	if ua, okA := StringUnits(a); okA {
		ub, okB := StringUnits(b)
		if !okB || len(ua) != len(ub) {
			return false
		}
		for i := range ua {
			if ua[i] != ub[i] {
				return false
			}
		}
		return true
	}
	if ba, okA := a["$bigint"].(string); okA {
		bb, okB := b["$bigint"].(string)
		return okB && ba == bb
	}
	return false
}

// ValidateConfirmPassword ports JS validateConfirmPassword(a, b) using JS === semantics.
func ValidateConfirmPassword(a, b any) bool {
	if IsUndefined(a) || IsUndefined(b) {
		return IsUndefined(a) && IsUndefined(b)
	}
	if na, okA := AsNumber(a); okA {
		if nb, okB := AsNumber(b); okB {
			return na == nb
		}
		return false
	}
	if a == nil && b == nil {
		return true
	}
	switch va := a.(type) {
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case map[string]any:
		vb, ok := b.(map[string]any)
		return ok && sameMarkerMap(va, vb)
	default:
		return false
	}
}
