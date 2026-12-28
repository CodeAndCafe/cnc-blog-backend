// Package cv implements the PostgreSQL cvs table model, schema validation, XSS defense-in-depth
// sanitization, and parameterized JSONB persistence helpers ported from
// rust/app/src/units/util/models/cv.rs.
package cv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
)

const (
	// MaxCVBlocks is the maximum number of creative blocks allowed per user CV.
	MaxCVBlocks = 50

	// MaxSocialLinks is the maximum number of social links allowed per user CV.
	MaxSocialLinks = 20

	// MaxPublicCVIndexEntries is the maximum number of public CV index entries returned (sitemap spec).
	MaxPublicCVIndexEntries = 50000

	maxSanitizePasses = 8
)

// ReservedUsernames lists route slugs reserved by the frontend and backend that cannot resolve as public CV usernames.
var ReservedUsernames = []string{
	"login",
	"create-account",
	"verify-email",
	"activate",
	"forgot-password",
	"reset-password",
	"about",
	"app",
	"admin",
	"new-post",
	"edit-post",
	"posts",
	"blogs",
	"cv-studio",
	"interviews",
	"messenger",
	"profile",
	"settings",
	"api",
	"auth",
	"brand",
	"icons",
	"images",
	"health",
	"me",
	"_next",
	"favicon.ico",
	"robots.txt",
	"sitemap.xml",
	"manifest.webmanifest",
	"manifest.json",
	"icon.png",
	"apple-icon.png",
	"opengraph-image",
	"twitter-image",
	"runtime-env.js",
}

var (
	validLayouts     = []string{"editorial", "split", "bento", "minimal", "apple"}
	validCoverStyles = []string{"editorial", "aurora", "grid", "minimal", "apple_mesh"}

	// ValidCVThemePresets lists "sync" plus the 14 synchronized website theme presets.
	ValidCVThemePresets = []string{
		"sync",
		"apple-glass",
		"espresso-roast",
		"cyber-indigo",
		"matcha-zen",
		"nordic-aurora",
		"rose-noir",
		"catppuccin",
		"tokyo-night",
		"dracula",
		"gruvbox",
		"solarized",
		"kanagawa",
		"monokai-pro",
		"geist-mono",
	}

	// ValidAccentModes lists valid CV accent color modes ("preset" or "custom").
	ValidAccentModes = []string{"preset", "custom"}

	// ValidVisitorPolarities lists valid visitor light/dark polarity settings ("auto", "light", "dark").
	ValidVisitorPolarities = []string{"auto", "light", "dark"}

	validSpans         = []string{"full", "half"}
	validStyleVariants = []string{"default", "card", "bordered", "accent", "minimal"}
	validBlockTypes    = []string{
		"rich_canvas",
		"experience",
		"projects",
		"skills",
		"education",
		"metrics",
		"gallery",
		"callout",
		"links",
		"custom_cards",
		"apple_bento",
		"impact_spotlight",
		"tech_stack",
		"quote_manifesto",
		"credentials_bar",
	}

	dangerousContainerTags = []string{"script", "iframe", "object", "svg", "style", "form", "math"}
	dangerousVoidTags      = []string{"embed", "meta", "link", "base"}
	dangerousSchemes       = []string{
		"javascript:",
		"vbscript:",
		"data:text/html",
		"data:image/svg+xml",
	}
)

// IsReservedUsername reports whether raw matches a reserved route segment (ASCII case-insensitive) or is blank.
func IsReservedUsername(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return true
	}
	for _, r := range ReservedUsernames {
		if strings.EqualFold(r, trimmed) {
			return true
		}
	}
	return false
}

// CVTheme holds visual theme configuration for a user's public CV page.
type CVTheme struct {
	Layout          string `json:"layout"`
	AccentColor     string `json:"accentColor"`
	CoverStyle      string `json:"coverStyle"`
	CoverImageURL   string `json:"coverImageUrl"`
	ShowPosts       bool   `json:"showPosts"`
	CompactMode     bool   `json:"compactMode"`
	ThemePreset     string `json:"themePreset"`
	AccentMode      string `json:"accentMode"`
	VisitorPolarity string `json:"visitorPolarity"`
}

// DefaultCVTheme returns the default CVTheme matching Rust CvTheme::default().
func DefaultCVTheme() CVTheme {
	return CVTheme{
		Layout:          "editorial",
		AccentColor:     "#6941c6",
		CoverStyle:      "aurora",
		CoverImageURL:   "",
		ShowPosts:       true,
		CompactMode:     false,
		ThemePreset:     "sync",
		AccentMode:      "preset",
		VisitorPolarity: "auto",
	}
}

// UnmarshalJSON applies backward-compatible Rust #[serde(default = "...")] defaults for omitted fields.
func (t *CVTheme) UnmarshalJSON(data []byte) error {
	type rawCVTheme struct {
		Layout          *string `json:"layout"`
		AccentColor     *string `json:"accentColor"`
		CoverStyle      *string `json:"coverStyle"`
		CoverImageURL   *string `json:"coverImageUrl"`
		ShowPosts       *bool   `json:"showPosts"`
		CompactMode     *bool   `json:"compactMode"`
		ThemePreset     *string `json:"themePreset"`
		AccentMode      *string `json:"accentMode"`
		VisitorPolarity *string `json:"visitorPolarity"`
	}
	var raw rawCVTheme
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := DefaultCVTheme()
	if raw.Layout != nil {
		out.Layout = *raw.Layout
	}
	if raw.AccentColor != nil {
		out.AccentColor = *raw.AccentColor
	}
	if raw.CoverStyle != nil {
		out.CoverStyle = *raw.CoverStyle
	}
	if raw.CoverImageURL != nil {
		out.CoverImageURL = *raw.CoverImageURL
	}
	if raw.ShowPosts != nil {
		out.ShowPosts = *raw.ShowPosts
	}
	if raw.CompactMode != nil {
		out.CompactMode = *raw.CompactMode
	}
	if raw.ThemePreset != nil {
		out.ThemePreset = *raw.ThemePreset
	}
	if raw.AccentMode != nil {
		out.AccentMode = *raw.AccentMode
	}
	if raw.VisitorPolarity != nil {
		out.VisitorPolarity = *raw.VisitorPolarity
	}
	*t = out
	return nil
}

// CVSocialLink represents a social profile link displayed on the CV hero header.
type CVSocialLink struct {
	ID       string `json:"id"`
	Platform string `json:"platform"`
	Label    string `json:"label"`
	URL      string `json:"url"`
}

// CVBlock represents an individual modular block inside the CV creative canvas.
type CVBlock struct {
	ID           string `json:"id"`
	BlockType    string `json:"type"`
	Title        string `json:"title"`
	Subtitle     string `json:"subtitle"`
	Visible      bool   `json:"visible"`
	Span         string `json:"span"`
	StyleVariant string `json:"styleVariant"`
	Data         any    `json:"data"`
}

// DefaultCVBlock returns a CVBlock with Rust serde defaults.
func DefaultCVBlock() CVBlock {
	return CVBlock{
		BlockType:    "rich_canvas",
		Visible:      true,
		Span:         "full",
		StyleVariant: "card",
		Data:         map[string]any{},
	}
}

// UnmarshalJSON applies backward-compatible Rust #[serde(default = "...")] defaults for CVBlock.
func (b *CVBlock) UnmarshalJSON(data []byte) error {
	type rawCVBlock struct {
		ID           *string          `json:"id"`
		BlockType    *string          `json:"type"`
		Title        *string          `json:"title"`
		Subtitle     *string          `json:"subtitle"`
		Visible      *bool            `json:"visible"`
		Span         *string          `json:"span"`
		StyleVariant *string          `json:"styleVariant"`
		Data         *json.RawMessage `json:"data"`
	}
	var raw rawCVBlock
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := DefaultCVBlock()
	if raw.ID != nil {
		out.ID = *raw.ID
	}
	if raw.BlockType != nil {
		out.BlockType = *raw.BlockType
	}
	if raw.Title != nil {
		out.Title = *raw.Title
	}
	if raw.Subtitle != nil {
		out.Subtitle = *raw.Subtitle
	}
	if raw.Visible != nil {
		out.Visible = *raw.Visible
	}
	if raw.Span != nil {
		out.Span = *raw.Span
	}
	if raw.StyleVariant != nil {
		out.StyleVariant = *raw.StyleVariant
	}
	if raw.Data != nil {
		var parsed any
		if err := json.Unmarshal(*raw.Data, &parsed); err != nil {
			return err
		}
		out.Data = parsed
	}
	*b = out
	return nil
}

// CVProfile is the complete customizable CV profile stored in PostgreSQL cvs.profile (JSONB).
type CVProfile struct {
	IsPublished  bool           `json:"isPublished"`
	FullName     string         `json:"fullName"`
	Headline     string         `json:"headline"`
	Tagline      string         `json:"tagline"`
	Bio          string         `json:"bio"`
	Location     string         `json:"location"`
	Availability string         `json:"availability"`
	AvatarURL    string         `json:"avatarUrl"`
	PublicEmail  string         `json:"publicEmail"`
	Phone        string         `json:"phone"`
	Website      string         `json:"website"`
	ResumePDFURL string         `json:"resumePdfUrl"`
	Theme        CVTheme        `json:"theme"`
	SocialLinks  []CVSocialLink `json:"socialLinks"`
	Blocks       []CVBlock      `json:"blocks"`
}

// UnmarshalJSON applies Rust #[serde(default)] defaults (isPublished=true, theme=DefaultCVTheme, non-nil slices).
func (p *CVProfile) UnmarshalJSON(data []byte) error {
	type rawCVProfile struct {
		IsPublished  *bool          `json:"isPublished"`
		FullName     *string        `json:"fullName"`
		Headline     *string        `json:"headline"`
		Tagline      *string        `json:"tagline"`
		Bio          *string        `json:"bio"`
		Location     *string        `json:"location"`
		Availability *string        `json:"availability"`
		AvatarURL    *string        `json:"avatarUrl"`
		PublicEmail  *string        `json:"publicEmail"`
		Phone        *string        `json:"phone"`
		Website      *string        `json:"website"`
		ResumePDFURL *string        `json:"resumePdfUrl"`
		Theme        *CVTheme       `json:"theme"`
		SocialLinks  []CVSocialLink `json:"socialLinks"`
		Blocks       []CVBlock      `json:"blocks"`
	}
	var raw rawCVProfile
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	out := CVProfile{
		IsPublished: true,
		Theme:       DefaultCVTheme(),
		SocialLinks: []CVSocialLink{},
		Blocks:      []CVBlock{},
	}
	if raw.IsPublished != nil {
		out.IsPublished = *raw.IsPublished
	}
	if raw.FullName != nil {
		out.FullName = *raw.FullName
	}
	if raw.Headline != nil {
		out.Headline = *raw.Headline
	}
	if raw.Tagline != nil {
		out.Tagline = *raw.Tagline
	}
	if raw.Bio != nil {
		out.Bio = *raw.Bio
	}
	if raw.Location != nil {
		out.Location = *raw.Location
	}
	if raw.Availability != nil {
		out.Availability = *raw.Availability
	}
	if raw.AvatarURL != nil {
		out.AvatarURL = *raw.AvatarURL
	}
	if raw.PublicEmail != nil {
		out.PublicEmail = *raw.PublicEmail
	}
	if raw.Phone != nil {
		out.Phone = *raw.Phone
	}
	if raw.Website != nil {
		out.Website = *raw.Website
	}
	if raw.ResumePDFURL != nil {
		out.ResumePDFURL = *raw.ResumePDFURL
	}
	if raw.Theme != nil {
		out.Theme = *raw.Theme
	}
	if raw.SocialLinks != nil {
		out.SocialLinks = raw.SocialLinks
	}
	if raw.Blocks != nil {
		out.Blocks = raw.Blocks
	}
	*p = out
	return nil
}

// PublicUserSummary is the public-safe user metadata bundled with CV responses.
type PublicUserSummary struct {
	ID             uuid.UUID `json:"id"`
	Username       string    `json:"username"`
	FullName       string    `json:"fullName"`
	AvatarImageURL string    `json:"avatarImageUrl"`
	CreatedAt      string    `json:"createdAt"`
}

// PublicUserSummaryFromUser constructs a PublicUserSummary from a UserDoc.
func PublicUserSummaryFromUser(u *user.UserDoc) PublicUserSummary {
	avatar := ""
	if u.AvatarImageURL != nil {
		avatar = *u.AvatarImageURL
	}
	return PublicUserSummary{
		ID:             u.ID,
		Username:       u.Username,
		FullName:       u.FullName,
		AvatarImageURL: avatar,
		CreatedAt:      base.FormatJSISO(u.CreatedAt),
	}
}

// PublicCVIndexEntry is a lightweight public CV discovery entry returned by GET /api/cv.
type PublicCVIndexEntry struct {
	Username  string `json:"username"`
	UpdatedAt string `json:"updatedAt"`
}

// PublicCVCandidate is an input tuple for FilterPublicCVIndexEntries.
type PublicCVCandidate struct {
	Username    string
	IsPublished bool
	UpdatedAt   time.Time
}

// CVEnvelopeResponse is the API envelope returned by GET /api/me/cv and GET /api/cv/{username}.
type CVEnvelopeResponse struct {
	User         PublicUserSummary `json:"user"`
	CV           CVProfile         `json:"cv"`
	Posts        []any             `json:"posts"`
	IsCustomized bool              `json:"isCustomized"`
	IsOwner      bool              `json:"isOwner"`
	UpdatedAt    string            `json:"updatedAt"`
}

func escapeBasicHTML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

type starterRichCanvasData struct {
	HTML string `json:"html"`
}

type starterSkillItem struct {
	Name  string `json:"name"`
	Level int    `json:"level"`
}

type starterSkillGroup struct {
	ID       string             `json:"id"`
	Category string             `json:"category"`
	Items    []starterSkillItem `json:"items"`
}

type starterSkillsData struct {
	DisplayMode string              `json:"displayMode"`
	Groups      []starterSkillGroup `json:"groups"`
}

// DefaultCVForUser synthesizes a starter CV derived from UserDoc so /<username> works out of the box.
func DefaultCVForUser(u *user.UserDoc) CVProfile {
	displayName := u.FullName
	if strings.TrimSpace(displayName) == "" {
		displayName = u.Username
	}
	avatar := ""
	if u.AvatarImageURL != nil {
		avatar = *u.AvatarImageURL
	}
	return CVProfile{
		IsPublished: true,
		FullName:    displayName,
		Headline:    "Builder, Writer & Creator on CNC Blog",
		Tagline:     fmt.Sprintf("Personal interactive CV & digital garden of @%s", u.Username),
		Bio: fmt.Sprintf(
			"Xin chào! Mình là %s. Trang cá nhân này được khởi tạo tự động từ tài khoản CNC Blog \u2014 hãy mở CV Studio để tự do sáng chế bố cục, dự án, kỹ năng và nội dung theo phong cách riêng của bạn.",
			displayName,
		),
		Location:     "",
		Availability: "Open to connect",
		AvatarURL:    avatar,
		PublicEmail:  "",
		Phone:        "",
		Website:      "",
		ResumePDFURL: "",
		Theme:        DefaultCVTheme(),
		SocialLinks:  []CVSocialLink{},
		Blocks: []CVBlock{
			{
				ID:           "starter-intro",
				BlockType:    "rich_canvas",
				Title:        "Giới thiệu & Tuyên ngôn",
				Subtitle:     "Khối sáng chế tự do \u2014 bạn có thể viết câu chuyện, case study hoặc thêm hình ảnh",
				Visible:      true,
				Span:         "full",
				StyleVariant: "card",
				Data: starterRichCanvasData{
					HTML: fmt.Sprintf(
						"<p>Chào mừng bạn đến với trang CV cá nhân của <strong>%s</strong>.</p><p>Tại đây mình chia sẻ hành trình nghề nghiệp, các dự án tâm huyết, kỹ năng chuyên môn và bài viết kỹ thuật trên CNC Blog.</p>",
						escapeBasicHTML(displayName),
					),
				},
			},
			{
				ID:           "starter-skills",
				BlockType:    "skills",
				Title:        "Kỹ năng nổi bật",
				Subtitle:     "Công nghệ & lĩnh vực chuyên môn",
				Visible:      true,
				Span:         "full",
				StyleVariant: "bordered",
				Data: starterSkillsData{
					DisplayMode: "tags",
					Groups: []starterSkillGroup{
						{
							ID:       "sg-1",
							Category: "Core Stack",
							Items: []starterSkillItem{
								{Name: "TypeScript", Level: 90},
								{Name: "Rust", Level: 85},
								{Name: "System Design", Level: 80},
							},
						},
					},
				},
			},
		},
	}
}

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

// FilterPublicCVIndexEntries filters candidates into public sitemap-safe PublicCVIndexEntry items,
// excluding unpublished CVs, blank/whitespace usernames, reserved slugs, and duplicates, capped at maxEntries.
func FilterPublicCVIndexEntries(candidates []PublicCVCandidate, maxEntries int) []PublicCVIndexEntry {
	out := []PublicCVIndexEntry{}
	seen := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		if len(out) >= maxEntries {
			break
		}
		if !c.IsPublished {
			continue
		}
		trimmed := strings.TrimSpace(c.Username)
		if trimmed == "" || IsReservedUsername(trimmed) {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, PublicCVIndexEntry{
			Username:  trimmed,
			UpdatedAt: base.FormatJSISO(c.UpdatedAt),
		})
	}
	return out
}

// ListPublishedCVIndex lists active users whose CV is published (COALESCE(c.is_published, TRUE) = TRUE),
// excluding blank and reserved usernames, capped at MaxPublicCVIndexEntries (50,000).
func ListPublishedCVIndex(ctx context.Context, q base.DBTX) ([]PublicCVIndexEntry, *apperr.AppError) {
	reserved := make([]string, len(ReservedUsernames))
	for i, s := range ReservedUsernames {
		reserved[i] = strings.ToLower(s)
	}
	rows, err := q.Query(
		ctx,
		"SELECT BTRIM(u.username) AS username, "+
			"COALESCE(c.updated_at, u.updated_at, u.created_at) AS updated_at "+
			"FROM users u "+
			"LEFT JOIN cvs c ON c.user_id = u.id "+
			"WHERE BTRIM(u.username) <> '' "+
			"AND u.email_verified = TRUE "+
			"AND COALESCE(c.is_published, TRUE) = TRUE "+
			"AND LOWER(BTRIM(u.username)) <> ALL($1) "+
			"ORDER BY COALESCE(c.updated_at, u.updated_at, u.created_at) DESC, "+
			"LOWER(BTRIM(u.username)) ASC "+
			"LIMIT $2",
		reserved,
		int64(MaxPublicCVIndexEntries),
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	candidates := []PublicCVCandidate{}
	for rows.Next() {
		var username string
		var updatedAt time.Time
		if err := rows.Scan(&username, &updatedAt); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		candidates = append(candidates, PublicCVCandidate{
			Username:    username,
			IsPublished: true,
			UpdatedAt:   updatedAt.UTC(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return FilterPublicCVIndexEntries(candidates, MaxPublicCVIndexEntries), nil
}

// LoadCVForUser loads a user's customized CV from PostgreSQL cvs, falling back to DefaultCVForUser.
// Returns (profile, isCustomized, updatedAtISO, err).
func LoadCVForUser(ctx context.Context, q base.DBTX, u *user.UserDoc) (CVProfile, bool, string, *apperr.AppError) {
	var rawProfile []byte
	var updatedAt time.Time
	err := q.QueryRow(ctx, "SELECT profile, updated_at FROM cvs WHERE user_id = $1", u.ID).Scan(&rawProfile, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultCVForUser(u), false, base.FormatJSISO(u.UpdatedAt), nil
	}
	if err != nil {
		return CVProfile{}, false, "", apperr.Internal(err.Error())
	}
	var profile CVProfile
	dec := json.NewDecoder(bytes.NewReader(rawProfile))
	if decErr := dec.Decode(&profile); decErr != nil {
		profile = DefaultCVForUser(u)
	}
	if strings.TrimSpace(profile.AvatarURL) == "" && u.AvatarImageURL != nil && strings.TrimSpace(*u.AvatarImageURL) != "" {
		profile.AvatarURL = user.SanitizeImageURL(*u.AvatarImageURL)
	}
	return profile, true, base.FormatJSISO(updatedAt.UTC()), nil
}

// UpsertCVForUserClient upserts a sanitized CVProfile into PostgreSQL cvs and returns the stored updated_at.
func UpsertCVForUserClient(ctx context.Context, q base.DBTX, u *user.UserDoc, profile *CVProfile) (time.Time, *apperr.AppError) {
	profileBytes, err := apperr.MarshalJSONNoEscape(profile)
	if err != nil {
		return time.Time{}, apperr.Internal(fmt.Sprintf("failed to serialize CV profile: %v", err))
	}
	usernameLower := strings.ToLower(u.Username)
	var updatedAt time.Time
	err = q.QueryRow(
		ctx,
		"INSERT INTO cvs ( "+
			"user_id, username, username_lower, is_published, profile, created_at, updated_at "+
			") VALUES ($1, $2, $3, $4, $5, NOW(), NOW()) "+
			"ON CONFLICT (user_id) DO UPDATE SET "+
			"username = EXCLUDED.username, "+
			"username_lower = EXCLUDED.username_lower, "+
			"is_published = EXCLUDED.is_published, "+
			"profile = EXCLUDED.profile, "+
			"updated_at = NOW() "+
			"RETURNING updated_at",
		u.ID,
		u.Username,
		usernameLower,
		profile.IsPublished,
		profileBytes,
	).Scan(&updatedAt)
	if err != nil {
		return time.Time{}, apperr.Internal(err.Error())
	}
	return updatedAt.UTC(), nil
}

// UpsertCVForUser is an alias of UpsertCVForUserClient.
func UpsertCVForUser(ctx context.Context, q base.DBTX, u *user.UserDoc, profile *CVProfile) (time.Time, *apperr.AppError) {
	return UpsertCVForUserClient(ctx, q, u, profile)
}
