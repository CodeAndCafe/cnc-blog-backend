package cv

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
)

func takeRunes(s string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxChars {
			return s[:i]
		}
		count++
	}
	return s
}

func truncateChars(s string, maxChars int) string {
	return takeRunes(strings.TrimSpace(s), maxChars)
}

func normalizeChoice(value string, allowed []string, fallback string) string {
	lower := strings.ToLower(strings.TrimSpace(value))
	for _, item := range allowed {
		if item == lower {
			return lower
		}
	}
	return fallback
}

func isASCIIHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}

func isASCIIControl(b byte) bool {
	return b <= 0x1F || b == 0x7F
}

func toASCIILowerRune(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + ('a' - 'A')
	}
	return r
}

func normalizeHexColor(value string) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) == 7 && trimmed[0] == '#' {
		ok := true
		for i := 1; i < 7; i++ {
			if !isASCIIHexDigit(trimmed[i]) {
				ok = false
				break
			}
		}
		if ok {
			return strings.ToLower(trimmed)
		}
	}
	return "#6941c6"
}

// SanitizeURL accepts only http://, https://, mailto:, tel:, or root-relative '/' paths
// (excluding protocol-relative '//' and '/\'), rejecting control characters and dangerous schemes.
func SanitizeURL(raw string) string {
	trimmed := truncateChars(raw, 2048)
	if trimmed == "" {
		return ""
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return ""
		}
	}
	lower := strings.ToLower(trimmed)
	allowed := strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:") ||
		(strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") && !strings.HasPrefix(trimmed, `/\`))
	if allowed {
		return trimmed
	}
	return ""
}

// SanitizeTextOrHTML strips dangerous tags, inline on*= event handlers, dangerous URL attributes,
// and obfuscated URI schemes in a bounded fixed-point loop (up to 8 passes).
func SanitizeTextOrHTML(input string, maxChars int) string {
	s := takeRunes(input, maxChars)
	for pass := 0; pass < maxSanitizePasses; pass++ {
		prev := s
		for _, tag := range dangerousContainerTags {
			s = stripHTMLTagBlocks(s, tag, true)
		}
		for _, tag := range dangerousVoidTags {
			s = stripHTMLTagBlocks(s, tag, false)
		}
		s = stripInlineEventHandlers(s)
		for _, scheme := range dangerousSchemes {
			s = stripObfuscatedScheme(s, scheme)
		}
		if s == prev {
			break
		}
	}
	return s
}

func findASCIICI(haystack, needle string) int {
	n := len(needle)
	if n == 0 || n > len(haystack) {
		return -1
	}
	for i := 0; i <= len(haystack)-n; i++ {
		if strings.EqualFold(haystack[i:i+n], needle) {
			return i
		}
	}
	return -1
}

func equalFoldASCIIByte(a, b byte) bool {
	if a >= 'A' && a <= 'Z' {
		a += 'a' - 'A'
	}
	if b >= 'A' && b <= 'Z' {
		b += 'a' - 'A'
	}
	return a == b
}

func isTagNameBoundary(b byte) bool {
	return isASCIIWhitespace(b) || b == '>' || b == '/'
}

func stripHTMLTagBlocks(input, tag string, isContainer bool) string {
	openPat := "<" + tag
	closePat := "</" + tag
	var stripped strings.Builder
	stripped.Grow(len(input))
	cursor := 0

	for cursor < len(input) {
		relStart := findASCIICI(input[cursor:], openPat)
		if relStart < 0 {
			stripped.WriteString(input[cursor:])
			break
		}
		start := cursor + relStart
		afterName := start + len(openPat)
		if afterName < len(input) && !isTagNameBoundary(input[afterName]) {
			stripped.WriteString(input[cursor:afterName])
			cursor = afterName
			continue
		}

		stripped.WriteString(input[cursor:start])

		foundCloseEnd := -1
		if isContainer {
			searchFrom := afterName
			for {
				relClose := findASCIICI(input[searchFrom:], closePat)
				if relClose < 0 {
					break
				}
				closeStart := searchFrom + relClose
				idx := closeStart + len(closePat)
				for idx < len(input) && isASCIIWhitespace(input[idx]) {
					idx++
				}
				if idx < len(input) && input[idx] == '>' {
					foundCloseEnd = idx + 1
					break
				}
				searchFrom = closeStart + len(closePat)
			}
		}

		if foundCloseEnd >= 0 {
			cursor = foundCloseEnd
		} else if relGT := strings.IndexByte(input[afterName:], '>'); relGT >= 0 {
			cursor = afterName + relGT + 1
		} else {
			cursor = len(input)
		}
	}

	s := stripped.String()
	var out strings.Builder
	out.Grow(len(s))
	pos := 0
	for pos < len(s) {
		relClose := findASCIICI(s[pos:], closePat)
		if relClose < 0 {
			out.WriteString(s[pos:])
			break
		}
		closeStart := pos + relClose
		idx := closeStart + len(closePat)
		for idx < len(s) && isASCIIWhitespace(s[idx]) {
			idx++
		}
		if idx < len(s) && s[idx] == '>' {
			out.WriteString(s[pos:closeStart])
			pos = idx + 1
		} else {
			next := closeStart + len(closePat)
			out.WriteString(s[pos:next])
			pos = next
		}
	}
	return out.String()
}

func findTagEnd(s string, ltPos int) int {
	i := ltPos + 1
	var quote byte
	for i < len(s) {
		b := s[i]
		if quote != 0 {
			if b == quote {
				quote = 0
			}
		} else {
			if b == '"' || b == '\'' {
				quote = b
			} else if b == '>' {
				return i + 1
			}
		}
		i++
	}
	return len(s)
}

func isHTMLURLAttr(attrName string) bool {
	return strings.EqualFold(attrName, "href") ||
		strings.EqualFold(attrName, "src") ||
		strings.EqualFold(attrName, "xlink:href") ||
		strings.EqualFold(attrName, "action") ||
		strings.EqualFold(attrName, "formaction") ||
		strings.EqualFold(attrName, "poster") ||
		strings.EqualFold(attrName, "background")
}

func decodeBasicHTMLEntities(raw string) string {
	var out strings.Builder
	out.Grow(len(raw))
	i := 0
	for i < len(raw) {
		if raw[i] == '&' {
			rest := raw[i:]
			if len(rest) >= 7 && strings.EqualFold(rest[:7], "&colon;") {
				out.WriteByte(':')
				i += 7
				continue
			}
			if len(rest) >= 5 && strings.EqualFold(rest[:5], "&tab;") {
				out.WriteByte('\t')
				i += 5
				continue
			}
			if len(rest) >= 9 && strings.EqualFold(rest[:9], "&newline;") {
				out.WriteByte('\n')
				i += 9
				continue
			}
			if len(rest) >= 5 && strings.EqualFold(rest[:5], "&amp;") {
				out.WriteByte('&')
				i += 5
				continue
			}
			if strings.HasPrefix(rest, "&#") {
				numRest := rest[2:]
				isHex := false
				digitsSlice := numRest
				if strings.HasPrefix(numRest, "x") || strings.HasPrefix(numRest, "X") {
					isHex = true
					digitsSlice = numRest[1:]
				}
				digitCount := 0
				for digitCount < len(digitsSlice) && digitCount < 8 {
					b := digitsSlice[digitCount]
					if (isHex && isASCIIHexDigit(b)) || (!isHex && isASCIIDigit(b)) {
						digitCount++
					} else {
						break
					}
				}
				if digitCount > 0 {
					baseNum := 10
					if isHex {
						baseNum = 16
					}
					if code, err := strconv.ParseUint(digitsSlice[:digitCount], baseNum, 32); err == nil {
						r := rune(code)
						if utf8.ValidRune(r) {
							out.WriteRune(r)
							advance := 2 + digitCount
							if isHex {
								advance++
							}
							if i+advance < len(raw) && raw[i+advance] == ';' {
								advance++
							}
							i += advance
							continue
						}
					}
				}
			}
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		out.WriteRune(r)
		i += size
	}
	return out.String()
}

func isDangerousHTMLURLValue(rawVal string) bool {
	unquoted := rawVal
	if len(rawVal) >= 2 && ((rawVal[0] == '"' && rawVal[len(rawVal)-1] == '"') || (rawVal[0] == '\'' && rawVal[len(rawVal)-1] == '\'')) {
		unquoted = rawVal[1 : len(rawVal)-1]
	}
	decoded := decodeBasicHTMLEntities(unquoted)
	var compact strings.Builder
	compact.Grow(len(decoded))
	for _, r := range decoded {
		if !unicode.IsSpace(r) && !unicode.IsControl(r) {
			compact.WriteRune(toASCIILowerRune(r))
		}
	}
	c := compact.String()
	return strings.HasPrefix(c, "javascript:") || strings.HasPrefix(c, "vbscript:") || strings.HasPrefix(c, "data:")
}

func stripEventHandlersInTag(tag string) string {
	if len(tag) < 3 || tag[0] != '<' || tag[1] == '/' || tag[1] == '!' {
		return tag
	}
	hasClosingGT := tag[len(tag)-1] == '>'
	bodyEnd := len(tag)
	if hasClosingGT {
		bodyEnd--
	}

	i := 1
	for i < bodyEnd && !isASCIIWhitespace(tag[i]) && tag[i] != '/' {
		i++
	}
	var out strings.Builder
	out.Grow(len(tag))
	out.WriteString(tag[:i])

	for i < bodyEnd {
		sepStart := i
		for i < bodyEnd && (isASCIIWhitespace(tag[i]) || tag[i] == '/') {
			i++
		}
		sepEnd := i
		if i >= bodyEnd {
			out.WriteString(tag[sepStart:sepEnd])
			break
		}

		nameStart := i
		for i < bodyEnd && !isASCIIWhitespace(tag[i]) && tag[i] != '=' && tag[i] != '/' && tag[i] != '"' && tag[i] != '\'' {
			i++
		}
		nameEnd := i
		if nameStart == nameEnd {
			out.WriteString(tag[sepStart : i+1])
			i++
			continue
		}

		look := i
		for look < bodyEnd && isASCIIWhitespace(tag[look]) {
			look++
		}
		hasEq := look < bodyEnd && tag[look] == '='
		valStart := nameEnd
		attrEnd := nameEnd
		if hasEq {
			valIdx := look + 1
			for valIdx < bodyEnd && isASCIIWhitespace(tag[valIdx]) {
				valIdx++
			}
			valStart = valIdx
			if valIdx < bodyEnd && (tag[valIdx] == '"' || tag[valIdx] == '\'') {
				q := tag[valIdx]
				valIdx++
				for valIdx < bodyEnd && tag[valIdx] != q {
					valIdx++
				}
				if valIdx < bodyEnd {
					valIdx++
				}
			} else {
				for valIdx < bodyEnd && !isASCIIWhitespace(tag[valIdx]) {
					valIdx++
				}
			}
			attrEnd = valIdx
		}

		attrName := tag[nameStart:nameEnd]
		valSlice := ""
		if valStart <= attrEnd {
			valSlice = tag[valStart:attrEnd]
		}
		isEventHandler := hasEq && len(attrName) >= 3 && strings.EqualFold(attrName[:2], "on")
		isBadURLAttr := hasEq && isHTMLURLAttr(attrName) && isDangerousHTMLURLValue(valSlice)
		isSrcdoc := strings.EqualFold(attrName, "srcdoc")

		if !isEventHandler && !isBadURLAttr && !isSrcdoc {
			if sepStart == sepEnd {
				cur := out.String()
				if len(cur) > 0 && !isASCIIWhitespace(cur[len(cur)-1]) && cur[len(cur)-1] != '<' {
					out.WriteByte(' ')
				}
			}
			out.WriteString(tag[sepStart:attrEnd])
		}
		i = attrEnd
	}

	if hasClosingGT {
		out.WriteByte('>')
	}
	return out.String()
}

func stripInlineEventHandlers(input string) string {
	var out strings.Builder
	out.Grow(len(input))
	cursor := 0
	for cursor < len(input) {
		relLT := strings.IndexByte(input[cursor:], '<')
		if relLT < 0 {
			out.WriteString(input[cursor:])
			break
		}
		ltPos := cursor + relLT
		out.WriteString(input[cursor:ltPos])
		tagEnd := findTagEnd(input, ltPos)
		out.WriteString(stripEventHandlersInTag(input[ltPos:tagEnd]))
		cursor = tagEnd
	}
	return out.String()
}

func matchObfuscatedSchemeAt(s string, start int, scheme string) (int, bool) {
	if len(scheme) == 0 || start >= len(s) || !equalFoldASCIIByte(s[start], scheme[0]) {
		return 0, false
	}
	pos := start + 1
	for idx := 1; idx < len(scheme); idx++ {
		expected := scheme[idx]
		for pos < len(s) && (isASCIIWhitespace(s[pos]) || isASCIIControl(s[pos])) {
			pos++
		}
		if expected == ':' && pos < len(s) {
			rem := s[pos:]
			if len(rem) >= 7 && strings.EqualFold(rem[:7], "&colon;") {
				pos += 7
				continue
			}
			if len(rem) >= 5 && strings.EqualFold(rem[:5], "&#58;") {
				pos += 5
				continue
			}
			if len(rem) >= 6 && strings.EqualFold(rem[:6], "&#x3a;") {
				pos += 6
				continue
			}
		}
		if pos >= len(s) || !equalFoldASCIIByte(s[pos], expected) {
			return 0, false
		}
		pos++
	}
	return pos, true
}

func stripObfuscatedScheme(input, scheme string) string {
	if len(scheme) == 0 {
		return input
	}
	var out strings.Builder
	out.Grow(len(input))
	cursor := 0
	i := 0
	for i < len(input) {
		if end, ok := matchObfuscatedSchemeAt(input, i, scheme); ok {
			out.WriteString(input[cursor:i])
			i = end
			cursor = end
		} else {
			i++
		}
	}
	out.WriteString(input[cursor:])
	return out.String()
}

func sanitizeJSONValue(val any, depth int) any {
	if depth > 10 {
		return nil
	}
	switch v := val.(type) {
	case string:
		return SanitizeTextOrHTML(v, 200000)
	case []any:
		limit := len(v)
		if limit > 100 {
			limit = 100
		}
		out := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			out = append(out, sanitizeJSONValue(v[i], depth+1))
		}
		return out
	case map[string]any:
		limit := len(v)
		if limit > 64 {
			limit = 64
		}
		clean := make(map[string]any, limit)
		count := 0
		for k, mv := range v {
			if count >= 64 {
				break
			}
			count++
			cleanKey := truncateChars(k, 64)
			lowerKey := strings.ToLower(cleanKey)
			isURLKey := strings.HasSuffix(lowerKey, "url") || lowerKey == "link" || strings.HasSuffix(lowerKey, "href")
			if isURLKey {
				if s, ok := mv.(string); ok {
					clean[cleanKey] = SanitizeURL(s)
				} else {
					clean[cleanKey] = sanitizeJSONValue(mv, depth+1)
				}
			} else {
				clean[cleanKey] = sanitizeJSONValue(mv, depth+1)
			}
		}
		return clean
	default:
		return val
	}
}

// SanitizeAndValidateCV validates and sanitizes an incoming CVProfile payload prior to persistence.
func SanitizeAndValidateCV(input CVProfile, fallbackUser *user.UserDoc) (CVProfile, *apperr.AppError) {
	if len(input.Blocks) > MaxCVBlocks {
		return CVProfile{}, apperr.StatusMessage(
			http.StatusBadRequest,
			fmt.Sprintf("CV cannot exceed %d blocks", MaxCVBlocks),
		)
	}
	if len(input.SocialLinks) > MaxSocialLinks {
		input.SocialLinks = input.SocialLinks[:MaxSocialLinks]
	}

	input.FullName = truncateChars(input.FullName, 120)
	if input.FullName == "" && fallbackUser != nil {
		if strings.TrimSpace(fallbackUser.FullName) == "" {
			input.FullName = fallbackUser.Username
		} else {
			input.FullName = fallbackUser.FullName
		}
	}
	input.Headline = truncateChars(input.Headline, 200)
	input.Tagline = truncateChars(input.Tagline, 280)
	input.Bio = strings.TrimSpace(SanitizeTextOrHTML(input.Bio, 4000))
	input.Location = truncateChars(input.Location, 120)
	input.Availability = truncateChars(input.Availability, 120)
	input.AvatarURL = user.SanitizeImageURL(input.AvatarURL)
	input.PublicEmail = truncateChars(input.PublicEmail, 160)
	input.Phone = truncateChars(input.Phone, 60)
	input.Website = SanitizeURL(input.Website)
	input.ResumePDFURL = SanitizeURL(input.ResumePDFURL)

	input.Theme.Layout = normalizeChoice(input.Theme.Layout, validLayouts, "editorial")
	input.Theme.AccentColor = normalizeHexColor(input.Theme.AccentColor)
	input.Theme.CoverStyle = normalizeChoice(input.Theme.CoverStyle, validCoverStyles, "aurora")
	input.Theme.CoverImageURL = SanitizeURL(input.Theme.CoverImageURL)
	input.Theme.ThemePreset = normalizeChoice(input.Theme.ThemePreset, ValidCVThemePresets, "sync")
	input.Theme.AccentMode = normalizeChoice(input.Theme.AccentMode, ValidAccentModes, "preset")
	input.Theme.VisitorPolarity = normalizeChoice(input.Theme.VisitorPolarity, ValidVisitorPolarities, "auto")

	cleanLinks := make([]CVSocialLink, 0, len(input.SocialLinks))
	for idx, link := range input.SocialLinks {
		if strings.TrimSpace(link.ID) == "" {
			link.ID = fmt.Sprintf("social-%d", idx+1)
		} else {
			link.ID = truncateChars(link.ID, 64)
		}
		link.Platform = truncateChars(link.Platform, 40)
		link.Label = truncateChars(link.Label, 80)
		link.URL = SanitizeURL(link.URL)
		if link.URL != "" || link.Label != "" {
			cleanLinks = append(cleanLinks, link)
		}
	}
	input.SocialLinks = cleanLinks

	cleanBlocks := make([]CVBlock, len(input.Blocks))
	for idx, block := range input.Blocks {
		if strings.TrimSpace(block.ID) == "" {
			block.ID = fmt.Sprintf("block-%d", idx+1)
		} else {
			block.ID = truncateChars(block.ID, 64)
		}
		block.BlockType = normalizeChoice(block.BlockType, validBlockTypes, "rich_canvas")
		block.Title = truncateChars(block.Title, 160)
		block.Subtitle = truncateChars(block.Subtitle, 280)
		block.Span = normalizeChoice(block.Span, validSpans, "full")
		block.StyleVariant = normalizeChoice(block.StyleVariant, validStyleVariants, "card")
		rawData := block.Data
		if rawData != nil {
			if _, isMap := rawData.(map[string]any); !isMap {
				if encoded, err := json.Marshal(rawData); err == nil {
					var decoded any
					if err := json.Unmarshal(encoded, &decoded); err == nil {
						rawData = decoded
					}
				}
			}
		}
		cleanedData := sanitizeJSONValue(rawData, 0)
		if _, isObj := cleanedData.(map[string]any); !isObj {
			cleanedData = map[string]any{}
		}
		block.Data = cleanedData
		cleanBlocks[idx] = block
	}
	input.Blocks = cleanBlocks

	return input, nil
}
