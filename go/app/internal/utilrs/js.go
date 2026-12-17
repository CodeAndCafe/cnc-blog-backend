// Package utilrs ports rust/util-rs (JS value transport helpers, slug formatting,
// and email/password validators) into pure Go.
package utilrs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

var markerKeys = [10]string{
	"$undefined",
	"$utf16",
	"$num",
	"$bigint",
	"$date",
	"$bytes",
	"$buffer",
	"$map",
	"$set",
	"$object",
}

func isMarkerKey(k string) bool {
	for _, mk := range markerKeys {
		if k == mk {
			return true
		}
	}
	return false
}

func isMarkerObject(m map[string]any) bool {
	if len(m) != 1 {
		return false
	}
	for k := range m {
		return isMarkerKey(k)
	}
	return false
}

func decodeStrictJSON(text string, dst any) error {
	dec := json.NewDecoder(strings.NewReader(text))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("TypeError: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("TypeError: trailing characters")
		}
		return fmt.Errorf("TypeError: %w", err)
	}
	return nil
}

func unwrapObjectMarkers(value any) any {
	switch v := value.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = unwrapObjectMarkers(item)
		}
		return out
	case map[string]any:
		if len(v) == 1 {
			if rawInner, ok := v["$object"]; ok {
				if inner, ok := rawInner.(map[string]any); ok && isMarkerObject(inner) {
					out := make(map[string]any, len(inner))
					for k, iv := range inner {
						out[k] = unwrapObjectMarkers(iv)
					}
					return out
				}
			}
		}
		out := make(map[string]any, len(v))
		for k, mv := range v {
			out[k] = unwrapObjectMarkers(mv)
		}
		return out
	default:
		return value
	}
}

func isJSONMarkerKeyToken(keyToken string) bool {
	if len(keyToken) >= 2 && keyToken[0] == '"' && keyToken[len(keyToken)-1] == '"' {
		inner := keyToken[1 : len(keyToken)-1]
		if !strings.ContainsRune(inner, '\\') {
			return isMarkerKey(inner)
		}
	}
	var decoded string
	if err := json.Unmarshal([]byte(keyToken), &decoded); err != nil {
		return false
	}
	return isMarkerKey(decoded)
}

type jsonMarkerEscaper struct {
	src   string
	pos   int
	wraps []int
}

func (e *jsonMarkerEscaper) skipWS() {
	for e.pos < len(e.src) {
		switch e.src[e.pos] {
		case ' ', '\t', '\n', '\r':
			e.pos++
		default:
			return
		}
	}
}

func (e *jsonMarkerEscaper) scanString() string {
	start := e.pos
	e.pos++
	for e.pos < len(e.src) {
		b := e.src[e.pos]
		e.pos++
		if b == '\\' {
			if e.pos < len(e.src) {
				e.pos++
			}
		} else if b == '"' {
			break
		}
	}
	return e.src[start:e.pos]
}

func (e *jsonMarkerEscaper) writeEscaped(out *strings.Builder) {
	e.skipWS()
	if e.pos >= len(e.src) {
		return
	}
	switch e.src[e.pos] {
	case '{':
		e.writeObject(out)
	case '[':
		e.writeArray(out)
	case '"':
		out.WriteString(e.scanString())
	default:
		start := e.pos
		for e.pos < len(e.src) {
			switch e.src[e.pos] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				out.WriteString(e.src[start:e.pos])
				return
			}
			e.pos++
		}
		out.WriteString(e.src[start:e.pos])
	}
}

func (e *jsonMarkerEscaper) writeArray(out *strings.Builder) {
	e.pos++
	out.WriteByte('[')
	first := true
	for {
		e.skipWS()
		if e.pos < len(e.src) && e.src[e.pos] == ']' {
			e.pos++
			break
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		e.writeEscaped(out)
		e.skipWS()
		if e.pos >= len(e.src) {
			break
		}
		if e.src[e.pos] == ',' {
			e.pos++
		} else if e.src[e.pos] == ']' {
			e.pos++
			break
		} else {
			break
		}
	}
	out.WriteByte(']')
}

func (e *jsonMarkerEscaper) writeObject(out *strings.Builder) {
	e.pos++
	e.skipWS()
	if e.pos < len(e.src) && e.src[e.pos] == '}' {
		e.pos++
		out.WriteString("{}")
		return
	}
	objStart := out.Len()
	out.WriteByte('{')
	entryCount := 0
	firstKey := ""
	hasFirstKey := false
	for {
		e.skipWS()
		if e.pos >= len(e.src) || e.src[e.pos] != '"' {
			break
		}
		if entryCount > 0 {
			out.WriteByte(',')
		}
		key := e.scanString()
		if entryCount == 0 {
			firstKey = key
			hasFirstKey = true
		}
		entryCount++
		out.WriteString(key)
		out.WriteByte(':')
		e.skipWS()
		if e.pos < len(e.src) && e.src[e.pos] == ':' {
			e.pos++
		}
		e.writeEscaped(out)
		e.skipWS()
		if e.pos >= len(e.src) {
			break
		}
		if e.src[e.pos] == ',' {
			e.pos++
		} else if e.src[e.pos] == '}' {
			e.pos++
			break
		} else {
			break
		}
	}
	out.WriteByte('}')
	if entryCount == 1 && hasFirstKey && isJSONMarkerKeyToken(firstKey) {
		e.wraps = append(e.wraps, objStart)
		out.WriteByte('}')
	}
}

func escapeJSONMarkers(text string) string {
	escaper := jsonMarkerEscaper{src: text}
	var out strings.Builder
	out.Grow(len(text))
	escaper.writeEscaped(&out)
	raw := out.String()
	if len(escaper.wraps) == 0 {
		return raw
	}
	sort.Ints(escaper.wraps)
	const prefix = `{"$object":`
	var wrapped strings.Builder
	wrapped.Grow(len(raw) + len(escaper.wraps)*len(prefix))
	done := 0
	for _, at := range escaper.wraps {
		wrapped.WriteString(raw[done:at])
		wrapped.WriteString(prefix)
		done = at
	}
	wrapped.WriteString(raw[done:])
	return wrapped.String()
}

func marshalCompactJSON(value any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return "", err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return string(b), nil
}

// FromJSON reads a structured JSON argument (port of util_rs::js::from_json).
func FromJSON[T any](text string) (T, error) {
	var out T
	if text == `{"$undefined":true}` {
		if err := json.Unmarshal([]byte(text), &out); err == nil {
			return out, nil
		}
		var zero T
		if err := json.Unmarshal([]byte("null"), &zero); err != nil {
			return zero, fmt.Errorf("TypeError: %w", err)
		}
		return zero, nil
	}
	if err := decodeStrictJSON(text, &out); err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}

// FromPlainJSON reads a typed structured JSON argument, unwrapping $object marker escapes.
func FromPlainJSON[T any](text string) (T, error) {
	var out T
	if text == `{"$undefined":true}` {
		if err := json.Unmarshal([]byte("null"), &out); err != nil {
			return out, fmt.Errorf("TypeError: %w", err)
		}
		return out, nil
	}
	if !strings.Contains(text, `"$object"`) {
		return FromJSON[T](text)
	}
	var generic any
	if err := decodeStrictJSON(text, &generic); err != nil {
		return out, err
	}
	unwrapped := unwrapObjectMarkers(generic)
	reencoded, err := marshalCompactJSON(unwrapped)
	if err != nil {
		return out, fmt.Errorf("TypeError: %w", err)
	}
	if err := json.Unmarshal([]byte(reencoded), &out); err != nil {
		var zero T
		return zero, fmt.Errorf("TypeError: %w", err)
	}
	return out, nil
}

// ToJSON writes a compact JSON string without HTML escaping.
func ToJSON(value any) (string, error) {
	return marshalCompactJSON(value)
}

// ToPlainJSON writes a compact JSON string, escaping marker-shaped objects under $object.
func ToPlainJSON(value any) (string, error) {
	text, err := marshalCompactJSON(value)
	if err != nil {
		return "", err
	}
	if !strings.Contains(text, `"$`) && !strings.Contains(text, `\u0024`) {
		return text, nil
	}
	return escapeJSONMarkers(text), nil
}

// Undefined returns the JS undefined marker object.
func Undefined() map[string]any {
	return map[string]any{"$undefined": true}
}

// IsUndefined reports whether value represents a JS undefined marker.
func IsUndefined(value any) bool {
	m, ok := value.(map[string]any)
	if !ok || len(m) != 1 {
		return false
	}
	b, ok := m["$undefined"].(bool)
	return ok && b
}

func isValidUTF16(units []uint16) bool {
	for i := 0; i < len(units); i++ {
		u := units[i]
		if u >= 0xD800 && u <= 0xDBFF {
			if i+1 >= len(units) {
				return false
			}
			next := units[i+1]
			if next < 0xDC00 || next > 0xDFFF {
				return false
			}
			i++
		} else if u >= 0xDC00 && u <= 0xDFFF {
			return false
		}
	}
	return true
}

// UTF16String converts UTF-16 code units into a plain string when well-formed,
// or a {"$utf16": units} marker when lone surrogates are present.
func UTF16String(units []uint16) any {
	if isValidUTF16(units) {
		return string(utf16.Decode(units))
	}
	cp := make([]uint16, len(units))
	copy(cp, units)
	return map[string]any{"$utf16": cp}
}

func toUint16(v any) (uint16, bool) {
	switch n := v.(type) {
	case uint16:
		return n, true
	case uint8:
		return uint16(n), true
	case uint:
		if n <= math.MaxUint16 {
			return uint16(n), true
		}
	case uint64:
		if n <= math.MaxUint16 {
			return uint16(n), true
		}
	case int:
		if n >= 0 && n <= math.MaxUint16 {
			return uint16(n), true
		}
	case int64:
		if n >= 0 && n <= math.MaxUint16 {
			return uint16(n), true
		}
	case float64:
		if n >= 0 && n <= math.MaxUint16 && math.Trunc(n) == n {
			return uint16(n), true
		}
	case json.Number:
		if i, err := n.Int64(); err == nil && i >= 0 && i <= math.MaxUint16 {
			return uint16(i), true
		}
	}
	return 0, false
}

// StringUnits returns the UTF-16 code units of a plain string or {"$utf16": [...]} marker.
func StringUnits(value any) ([]uint16, bool) {
	switch v := value.(type) {
	case string:
		return utf16.Encode([]rune(v)), true
	case map[string]any:
		if len(v) != 1 {
			return nil, false
		}
		raw, ok := v["$utf16"]
		if !ok {
			return nil, false
		}
		switch arr := raw.(type) {
		case []uint16:
			cp := make([]uint16, len(arr))
			copy(cp, arr)
			return cp, true
		case []int:
			out := make([]uint16, len(arr))
			for i, x := range arr {
				if x < 0 || x > math.MaxUint16 {
					return nil, false
				}
				out[i] = uint16(x)
			}
			return out, true
		case []any:
			out := make([]uint16, len(arr))
			for i, x := range arr {
				u, ok := toUint16(x)
				if !ok {
					return nil, false
				}
				out[i] = u
			}
			return out, true
		}
	}
	return nil, false
}

// Number encodes a JS number into a JSON-compatible value or {"$num": ...} marker.
func Number(n float64) any {
	if math.IsNaN(n) {
		return map[string]any{"$num": "NaN"}
	}
	if math.IsInf(n, 1) {
		return map[string]any{"$num": "Infinity"}
	}
	if math.IsInf(n, -1) {
		return map[string]any{"$num": "-Infinity"}
	}
	if n == 0 && math.Signbit(n) {
		return map[string]any{"$num": "-0"}
	}
	if math.Trunc(n) == n && math.Abs(n) < 9007199254740992.0 {
		return int64(n)
	}
	return n
}

// AsNumber decodes a numeric JSON value or {"$num": ...} marker into float64.
func AsNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint64:
		return float64(v), true
	case uint32:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	case map[string]any:
		if len(v) != 1 {
			return 0, false
		}
		s, ok := v["$num"].(string)
		if !ok {
			return 0, false
		}
		switch s {
		case "NaN":
			return math.NaN(), true
		case "Infinity":
			return math.Inf(1), true
		case "-Infinity":
			return math.Inf(-1), true
		case "-0":
			return math.Copysign(0, -1), true
		default:
			return 0, false
		}
	default:
		return 0, false
	}
}

// NumberToString formats a float64 identically to JS Number.prototype.toString().
func NumberToString(x float64) string {
	if math.IsNaN(x) {
		return "NaN"
	}
	if math.IsInf(x, 1) {
		return "Infinity"
	}
	if math.IsInf(x, -1) {
		return "-Infinity"
	}
	if x == 0 {
		return "0"
	}
	if math.Trunc(x) == x && math.Abs(x) < 9007199254740992.0 {
		return strconv.FormatInt(int64(x), 10)
	}

	sign := ""
	absX := x
	if math.Signbit(x) {
		sign = "-"
		absX = -x
	}

	sci := strconv.FormatFloat(absX, 'e', -1, 64)
	eIdx := strings.IndexAny(sci, "eE")
	mantissa := sci
	var exponent int64
	if eIdx >= 0 {
		mantissa = sci[:eIdx]
		exponent, _ = strconv.ParseInt(sci[eIdx+1:], 10, 64)
	}
	intPart, fracPart, _ := strings.Cut(mantissa, ".")
	all := intPart + fracPart
	lead := len(all) - len(strings.TrimLeft(all, "0"))
	digits := strings.TrimRight(all[lead:], "0")
	k := int64(len(digits))
	n := int64(len(intPart)) - int64(lead) + exponent

	var out strings.Builder
	out.Grow(len(digits) + 8)
	out.WriteString(sign)
	switch {
	case k <= n && n <= 21:
		out.WriteString(digits)
		for i := int64(0); i < n-k; i++ {
			out.WriteByte('0')
		}
	case 0 < n && n <= 21:
		out.WriteString(digits[:n])
		out.WriteByte('.')
		out.WriteString(digits[n:])
	case -6 < n && n <= 0:
		out.WriteString("0.")
		for i := int64(0); i < -n; i++ {
			out.WriteByte('0')
		}
		out.WriteString(digits)
	default:
		e := n - 1
		out.WriteByte(digits[0])
		if k > 1 {
			out.WriteByte('.')
			out.WriteString(digits[1:])
		}
		out.WriteByte('e')
		if e < 0 {
			out.WriteByte('-')
			out.WriteString(strconv.FormatInt(-e, 10))
		} else {
			out.WriteByte('+')
			out.WriteString(strconv.FormatInt(e, 10))
		}
	}
	return out.String()
}

// MathRound implements JS Math.round (halves toward +Inf, preserves -0).
func MathRound(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) || x == math.Trunc(x) {
		return x
	}
	fl := math.Floor(x)
	r := fl
	if x-fl >= 0.5 {
		r = fl + 1.0
	}
	if r == 0 && x < 0 {
		return math.Copysign(0, -1)
	}
	return r
}

// Sort implements JS Array.prototype.sort(compare) matching V8 TimSort for <64 items.
func Sort[T any](items []T, compare func(a, b T) float64) {
	n := len(items)
	if n < 2 {
		return
	}
	if n >= 64 {
		slices.SortStableFunc(items, func(a, b T) int {
			c := compare(a, b)
			if c < 0 {
				return -1
			}
			if c > 0 {
				return 1
			}
			return 0
		})
		return
	}
	// CountAndMakeRun: leading ascending run, or strictly descending run (reversed).
	run := 2
	descending := compare(items[1], items[0]) < 0
	for run < n {
		order := compare(items[run], items[run-1])
		if (descending && order >= 0) || (!descending && order < 0) {
			break
		}
		run++
	}
	if descending {
		for l, r := 0, run-1; l < r; l, r = l+1, r-1 {
			items[l], items[r] = items[r], items[l]
		}
	}
	// BinaryInsertionSort of the rest.
	for start := run; start < n; start++ {
		left, right := 0, start
		for left < right {
			mid := left + ((right - left) >> 1)
			if compare(items[start], items[mid]) < 0 {
				right = mid
			} else {
				left = mid + 1
			}
		}
		val := items[start]
		copy(items[left+1:start+1], items[left:start])
		items[left] = val
	}
}

// FormatJSISO formats a timestamp identically to JS Date.prototype.toISOString()
// with fixed millisecond precision (YYYY-MM-DDTHH:MM:SS.sssZ).
func FormatJSISO(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
