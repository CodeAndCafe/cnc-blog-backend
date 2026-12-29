package postscategories

import (
	"errors"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

type jsQueryParamKind uint8

const (
	jsQueryMissing jsQueryParamKind = iota
	jsQuerySingle
	// jsQueryMultiple represents duplicate query keys (JS array with len >= 2), which is always
	// truthy and coerces to NaN under Number(arr) because arr.join(",") contains ','.
	jsQueryMultiple
)

type jsQueryParam struct {
	kind  jsQueryParamKind
	value string
}

func (p *jsQueryParam) push(v string) {
	if p.kind == jsQueryMissing {
		p.kind = jsQuerySingle
		p.value = v
		return
	}
	p.kind = jsQueryMultiple
	p.value = ""
}

func (p jsQueryParam) isTruthy() bool {
	switch p.kind {
	case jsQueryMissing:
		return false
	case jsQuerySingle:
		return p.value != ""
	default:
		return true
	}
}

func (p jsQueryParam) toJSNumber() float64 {
	if p.kind != jsQuerySingle {
		return math.NaN()
	}
	return jsStringToNumber(p.value)
}

type paginationComputation struct {
	start       int
	end         int
	totalPosts  int
	totalPage   any
	currentPage any
}

// parsePaginationQuery parses pageNumber and pageSize (falling back to page and limit when the
// primary parameters are absent) with Express 5 querystring.parse semantics.
func parsePaginationQuery(rawQuery string) (jsQueryParam, jsQueryParam) {
	var pageNumber, pageSize jsQueryParam
	var pageAlias, limitAlias jsQueryParam
	if rawQuery == "" {
		return pageNumber, pageSize
	}
	rest := rawQuery
	for rest != "" {
		var part string
		part, rest, _ = strings.Cut(rest, "&")
		if part == "" {
			continue
		}
		rawK, rawV, _ := strings.Cut(part, "=")
		key := queryUnescapeLossy(rawK)
		switch key {
		case "pageNumber":
			pageNumber.push(queryUnescapeLossy(rawV))
		case "pageSize":
			pageSize.push(queryUnescapeLossy(rawV))
		case "page":
			pageAlias.push(queryUnescapeLossy(rawV))
		case "limit":
			limitAlias.push(queryUnescapeLossy(rawV))
		}
	}
	if pageNumber.kind == jsQueryMissing {
		pageNumber = pageAlias
	}
	if pageSize.kind == jsQueryMissing {
		pageSize = limitAlias
	}
	return pageNumber, pageSize
}

func queryUnescapeLossy(s string) string {
	if decoded, err := url.QueryUnescape(s); err == nil {
		return decoded
	}
	// Preserve invalid percent sequences literally while converting '+' to ' ' (matching form_urlencoded).
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		if s[i] == '+' {
			out = append(out, ' ')
			i++
			continue
		}
		if s[i] == '%' && i+2 < len(s) {
			if hi, okHi := hexDigit(s[i+1]); okHi {
				if lo, okLo := hexDigit(s[i+2]); okLo {
					out = append(out, (hi<<4)|lo)
					i += 3
					continue
				}
			}
		}
		out = append(out, s[i])
		i++
	}
	return strings.ToValidUTF8(string(out), "\uFFFD")
}

func hexDigit(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func parseRadixInt(digits string, radix int) float64 {
	if digits == "" {
		return math.NaN()
	}
	for i := 0; i < len(digits); i++ {
		b := digits[i]
		switch radix {
		case 2:
			if b != '0' && b != '1' {
				return math.NaN()
			}
		case 8:
			if b < '0' || b > '7' {
				return math.NaN()
			}
		case 16:
			if _, ok := hexDigit(b); !ok {
				return math.NaN()
			}
		default:
			return math.NaN()
		}
	}
	if v, err := strconv.ParseUint(digits, radix, 64); err == nil {
		return float64(v)
	}
	baseF := float64(radix)
	acc := 0.0
	for i := 0; i < len(digits); i++ {
		d, ok := hexDigit(digits[i])
		if !ok {
			return math.NaN()
		}
		acc = acc*baseF + float64(d)
	}
	return acc
}

// jsStringToNumber implements ECMA-262 StringToNumber (Number(str)) for query string pagination values.
func jsStringToNumber(s string) float64 {
	trimmed := strings.TrimFunc(s, utilrs.IsJSWhitespace)
	if trimmed == "" {
		return 0.0
	}
	switch trimmed {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(trimmed) >= 2 && trimmed[0] == '0' {
		switch trimmed[1] {
		case 'x', 'X':
			return parseRadixInt(trimmed[2:], 16)
		case 'b', 'B':
			return parseRadixInt(trimmed[2:], 2)
		case 'o', 'O':
			return parseRadixInt(trimmed[2:], 8)
		}
	}
	// Reject non-JS case-insensitive "inf"/"infinity"/"nan" spellings and underscores.
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if !((b >= '0' && b <= '9') || b == '+' || b == '-' || b == '.' || b == 'e' || b == 'E') {
			return math.NaN()
		}
	}
	v, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return v
		}
		return math.NaN()
	}
	return v
}

// jsToIntegerOrInfinity implements ECMA-262 7.1.5 ToIntegerOrInfinity (truncates toward zero).
func jsToIntegerOrInfinity(n float64) float64 {
	if math.IsNaN(n) || n == 0.0 {
		return 0.0
	}
	if math.IsInf(n, 0) {
		return n
	}
	return math.Trunc(n)
}

// jsSliceBounds implements ECMA-262 23.1.3.26 Array.prototype.slice(start, end) bounds on length.
func jsSliceBounds(length int, start, end float64) (int, int) {
	lenF := float64(length)
	resolve := func(raw float64) int {
		rel := jsToIntegerOrInfinity(raw)
		if math.IsInf(rel, -1) {
			return 0
		}
		if rel < 0.0 {
			shifted := lenF + rel
			if shifted <= 0.0 {
				return 0
			}
			idx := int(shifted)
			if idx > length {
				return length
			}
			return idx
		}
		if rel >= lenF {
			return length
		}
		idx := int(rel)
		if idx > length {
			return length
		}
		return idx
	}
	k := resolve(start)
	finalIdx := resolve(end)
	if finalIdx <= k {
		return 0, 0
	}
	return k, finalIdx
}

func computePagination(totalItems int, pageNumber, pageSize jsQueryParam) (paginationComputation, bool) {
	if !(pageNumber.isTruthy() && pageSize.isTruthy()) {
		return paginationComputation{}, false
	}
	currentPage := pageNumber.toJSNumber()
	perPage := pageSize.toJSNumber()
	totalPage := math.Ceil(float64(totalItems) / perPage)
	startIndex := (currentPage - 1.0) * perPage
	// CRITICAL parity: startIndex + perPage (NOT currentPage * perPage), which diverges on (1, Infinity).
	endIndex := startIndex + perPage
	start, end := jsSliceBounds(totalItems, startIndex, endIndex)
	return paginationComputation{
		start:       start,
		end:         end,
		totalPosts:  totalItems,
		totalPage:   base.JSF64ToJSON(totalPage),
		currentPage: base.JSF64ToJSON(currentPage),
	}, true
}

// computeFastSQLPageBounds extracts SQL LIMIT/OFFSET for standard positive finite pagination
// queries (currentPage >= 1 && perPage > 0), preserving exact ECMA-262 Array.prototype.slice semantics.
func computeFastSQLPageBounds(pageNumber, pageSize jsQueryParam) (limit, offset int64, currentPage, perPage float64, ok bool) {
	if !(pageNumber.isTruthy() && pageSize.isTruthy()) {
		return 0, 0, 0, 0, false
	}
	currentPage = pageNumber.toJSNumber()
	perPage = pageSize.toJSNumber()
	if math.IsNaN(currentPage) || math.IsInf(currentPage, 0) ||
		math.IsNaN(perPage) || math.IsInf(perPage, 0) ||
		currentPage < 1.0 || perPage <= 0.0 {
		return 0, 0, 0, 0, false
	}
	startF := jsToIntegerOrInfinity((currentPage - 1.0) * perPage)
	endF := jsToIntegerOrInfinity((currentPage-1.0)*perPage + perPage)
	// float64(math.MaxInt64) rounds up to 2^63, so require strict '<' to avoid int64 overflow.
	const maxInt64Bound = float64(math.MaxInt64)
	if !math.IsNaN(startF) && !math.IsInf(startF, 0) &&
		!math.IsNaN(endF) && !math.IsInf(endF, 0) &&
		startF >= 0.0 && endF >= startF && endF < maxInt64Bound {
		offset = int64(startF)
		endI := int64(endF)
		limit = endI - offset
		return limit, offset, currentPage, perPage, true
	}
	return 0, 0, 0, 0, false
}
