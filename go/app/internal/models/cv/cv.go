// Package cv implements the PostgreSQL cvs table model, schema validation, XSS defense-in-depth
// sanitization, and parameterized JSONB persistence helpers ported from
// rust/app/src/units/util/models/cv.rs.
package cv

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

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
	"mini-game",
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
