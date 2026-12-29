// Package post provides the PostgreSQL posts table model, multilingual translation helpers,
// exact field-order JSON renderers, and parameterized query helpers ported from
// rust/app/src/units/util/models/post.rs.
package post

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

const (
	// DefaultPostLocale is the canonical default locale for posts.
	DefaultPostLocale = "vi"

	maxMyPostsLimit int64 = 500
)

// SupportedPostLocales lists canonical supported locales in presentation order.
var SupportedPostLocales = [3]string{"vi", "en", "ja"}

// NormalizePostLocale normalizes an arbitrary locale string to "vi", "en", or "ja".
func NormalizePostLocale(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "vi":
		return "vi", true
	case "en":
		return "en", true
	case "ja":
		return "ja", true
	default:
		return "", false
	}
}

// PostTranslation holds localized title, description, and rich-HTML content for a single locale.
type PostTranslation struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Content     string `json:"content"`
}

// PostTranslationSummary holds localized title and description without content (for list JSON).
type PostTranslationSummary struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

// PostTranslations maps canonical locale code ("vi" | "en" | "ja") to its localized content.
// Note: Go encoding/json serializes map[string]T keys in sorted lexicographical order, matching Rust BTreeMap.
type PostTranslations map[string]PostTranslation

// PostAuthorRow holds the non-sensitive user profile columns joined onto a post query.
type PostAuthorRow struct {
	ID             uuid.UUID
	Username       string
	FullName       string
	AvatarImageURL *string
}

// PostWithAuthor pairs a PostDoc with its optionally LEFT JOINed author row from a single SQL query.
// MatchedHistorySlug is populated when the lookup resolved via post_slug_history rather than posts.slug or id.
type PostWithAuthor struct {
	Doc                PostDoc
	Author             *PostAuthorRow
	MatchedHistorySlug string
}

// PostMeta is a lightweight post metadata projection omitting content and translations JSONB.
type PostMeta struct {
	ID     uuid.UUID
	Slug   string
	UserID *uuid.UUID
	Title  string
}

// LimitOffset bounds SQL queries when non-nil.
type LimitOffset struct {
	Limit  int64
	Offset int64
}

func decodeTranslationsJSONWithOptions(raw any, requireContent bool) PostTranslations {
	out := PostTranslations{}
	obj, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	for rawLocale, entry := range obj {
		locale, valid := NormalizePostLocale(rawLocale)
		if !valid {
			continue
		}
		entryObj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		title, _ := entryObj["title"].(string)
		description, _ := entryObj["description"].(string)
		content := ""
		if requireContent {
			content, _ = entryObj["content"].(string)
		}
		if strings.TrimSpace(title) != "" && (!requireContent || strings.TrimSpace(content) != "") {
			out[locale] = PostTranslation{
				Title:       title,
				Description: description,
				Content:     content,
			}
		}
	}
	return out
}

// DecodeTranslationsJSON gracefully decodes a parsed JSON value into a normalized PostTranslations map.
func DecodeTranslationsJSON(raw any) PostTranslations {
	return decodeTranslationsJSONWithOptions(raw, true)
}

// DecodeSummaryTranslationsJSON decodes a summary JSONB translations projection ({ title, description }).
func DecodeSummaryTranslationsJSON(raw any) PostTranslations {
	return decodeTranslationsJSONWithOptions(raw, false)
}

func decodeTranslationsBytes(raw []byte, requireContent bool) PostTranslations {
	if len(raw) == 0 {
		return PostTranslations{}
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return PostTranslations{}
	}
	return decodeTranslationsJSONWithOptions(parsed, requireContent)
}

// PostDoc is a persistent posts record backed by native PostgreSQL UUID.
type PostDoc struct {
	ID            uuid.UUID        `json:"id"`
	UserID        *uuid.UUID       `json:"user_id"`
	Title         string           `json:"title"`
	Content       string           `json:"content"`
	Description   string           `json:"description"`
	Image         string           `json:"image"`
	Categories    []string         `json:"categories"`
	Slug          string           `json:"slug"`
	DefaultLocale string           `json:"defaultLocale"`
	Translations  PostTranslations `json:"translations"`
	Deleted       bool             `json:"deleted"`
	DeletedAt     *time.Time       `json:"deletedAt,omitempty"`
	CreatedAt     time.Time        `json:"createdAt"`
	UpdatedAt     time.Time        `json:"updatedAt"`
	Version       int32            `json:"__v"`
}

// PostUpdateInput is the validated update payload for PUT/PATCH /api/posts/{id_or_slug}.
type PostUpdateInput struct {
	Title         string
	Content       string
	Description   string
	Image         string
	Categories    []string
	DefaultLocale string
	Translations  PostTranslations
}

// PostCreateJSON is the POST /api/Posts (201) response JSON payload in exact Rust key order.
type PostCreateJSON struct {
	UserID           *uuid.UUID       `json:"user_id,omitempty"`
	Title            string           `json:"title"`
	Content          string           `json:"content"`
	Description      string           `json:"description"`
	Image            string           `json:"image"`
	Categories       []string         `json:"categories"`
	ID               uuid.UUID        `json:"id"`
	OID              uuid.UUID        `json:"_id"`
	Deleted          bool             `json:"deleted"`
	CreatedAt        string           `json:"createdAt"`
	UpdatedAt        string           `json:"updatedAt"`
	Slug             string           `json:"slug"`
	PostID           uuid.UUID        `json:"post_id"`
	DefaultLocale    string           `json:"defaultLocale"`
	AvailableLocales []string         `json:"availableLocales"`
	Translations     PostTranslations `json:"translations"`
	Version          int32            `json:"__v"`
}

// PostReadJSON is the GET /api/Posts/:slug response JSON payload in exact Rust key order.
type PostReadJSON struct {
	ID               string           `json:"id"`
	OID              string           `json:"_id"`
	UserID           *string          `json:"user_id,omitempty"`
	Title            string           `json:"title"`
	Content          string           `json:"content"`
	Description      string           `json:"description"`
	Image            string           `json:"image"`
	Categories       []string         `json:"categories"`
	Deleted          bool             `json:"deleted"`
	DeletedAt        *string          `json:"deletedAt,omitempty"`
	CreatedAt        string           `json:"createdAt"`
	UpdatedAt        string           `json:"updatedAt"`
	Slug             string           `json:"slug"`
	PostID           string           `json:"post_id"`
	DefaultLocale    string           `json:"defaultLocale"`
	AvailableLocales []string         `json:"availableLocales"`
	Translations     PostTranslations `json:"translations"`
	Version          int32            `json:"__v"`
}

// PostListJSON is the compact GET /api/Posts list JSON payload (content="" and translations omit content).
type PostListJSON struct {
	ID               string                            `json:"id"`
	OID              string                            `json:"_id"`
	UserID           *string                           `json:"user_id,omitempty"`
	Title            string                            `json:"title"`
	Content          string                            `json:"content"`
	Description      string                            `json:"description"`
	Image            string                            `json:"image"`
	Categories       []string                          `json:"categories"`
	Deleted          bool                              `json:"deleted"`
	DeletedAt        *string                           `json:"deletedAt,omitempty"`
	CreatedAt        string                            `json:"createdAt"`
	UpdatedAt        string                            `json:"updatedAt"`
	Slug             string                            `json:"slug"`
	PostID           string                            `json:"post_id"`
	DefaultLocale    string                            `json:"defaultLocale"`
	AvailableLocales []string                          `json:"availableLocales"`
	Translations     map[string]PostTranslationSummary `json:"translations"`
	Version          int32                             `json:"__v"`
}

func nonNilStringSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	cp := make([]string, len(s))
	copy(cp, s)
	return cp
}

// EffectiveDefaultLocale returns the normalized default locale ("vi" | "en" | "ja"), falling back to "vi".
func (p *PostDoc) EffectiveDefaultLocale() string {
	if loc, ok := NormalizePostLocale(p.DefaultLocale); ok {
		return loc
	}
	return DefaultPostLocale
}

// EffectiveTranslations returns normalized supported translations, synthesizing the default locale
// entry from top-level title/description/content when absent.
func (p *PostDoc) EffectiveTranslations() PostTranslations {
	effective := PostTranslations{}
	for rawLocale, tr := range p.Translations {
		locale, ok := NormalizePostLocale(rawLocale)
		if !ok {
			continue
		}
		if strings.TrimSpace(tr.Title) != "" && strings.TrimSpace(tr.Content) != "" {
			effective[locale] = tr
		}
	}
	defLoc := p.EffectiveDefaultLocale()
	if _, exists := effective[defLoc]; !exists {
		effective[defLoc] = PostTranslation{
			Title:       p.Title,
			Description: p.Description,
			Content:     p.Content,
		}
	}
	return effective
}

func (p *PostDoc) effectiveSummaryTranslations() map[string]PostTranslationSummary {
	effective := map[string]PostTranslationSummary{}
	for rawLocale, tr := range p.Translations {
		locale, ok := NormalizePostLocale(rawLocale)
		if !ok {
			continue
		}
		if strings.TrimSpace(tr.Title) != "" {
			effective[locale] = PostTranslationSummary{
				Title:       tr.Title,
				Description: tr.Description,
			}
		}
	}
	defLoc := p.EffectiveDefaultLocale()
	if _, exists := effective[defLoc]; !exists {
		effective[defLoc] = PostTranslationSummary{
			Title:       p.Title,
			Description: p.Description,
		}
	}
	return effective
}

func orderedLocalesFromFull(m PostTranslations) []string {
	out := make([]string, 0, len(SupportedPostLocales))
	for _, loc := range SupportedPostLocales {
		if _, ok := m[loc]; ok {
			out = append(out, loc)
		}
	}
	return out
}

func orderedLocalesFromSummary(m map[string]PostTranslationSummary) []string {
	out := make([]string, 0, len(SupportedPostLocales))
	for _, loc := range SupportedPostLocales {
		if _, ok := m[loc]; ok {
			out = append(out, loc)
		}
	}
	return out
}

// AvailableLocales returns the canonically ordered (["vi", "en", "ja"]) subset of available locales.
func (p *PostDoc) AvailableLocales() []string {
	return orderedLocalesFromFull(p.EffectiveTranslations())
}

// ToCreateJSON builds the POST /api/Posts (201) response struct emitting UUID on id, _id, and post_id.
func (p *PostDoc) ToCreateJSON() PostCreateJSON {
	var uid *uuid.UUID
	if p.UserID != nil {
		cp := *p.UserID
		uid = &cp
	}
	effective := p.EffectiveTranslations()
	return PostCreateJSON{
		UserID:           uid,
		Title:            p.Title,
		Content:          p.Content,
		Description:      p.Description,
		Image:            p.Image,
		Categories:       nonNilStringSlice(p.Categories),
		ID:               p.ID,
		OID:              p.ID,
		Deleted:          p.Deleted,
		CreatedAt:        base.FormatJSISO(p.CreatedAt),
		UpdatedAt:        base.FormatJSISO(p.UpdatedAt),
		Slug:             p.Slug,
		PostID:           p.ID,
		DefaultLocale:    p.EffectiveDefaultLocale(),
		AvailableLocales: orderedLocalesFromFull(effective),
		Translations:     effective,
		Version:          p.Version,
	}
}

// ToReadJSON builds the full GET /api/Posts/:slug read JSON struct (including content).
func (p *PostDoc) ToReadJSON() PostReadJSON {
	idStr := p.ID.String()
	var uidStr *string
	if p.UserID != nil {
		s := p.UserID.String()
		uidStr = &s
	}
	var delStr *string
	if p.DeletedAt != nil {
		s := base.FormatJSISO(*p.DeletedAt)
		delStr = &s
	}
	effective := p.EffectiveTranslations()
	return PostReadJSON{
		ID:               idStr,
		OID:              idStr,
		UserID:           uidStr,
		Title:            p.Title,
		Content:          p.Content,
		Description:      p.Description,
		Image:            p.Image,
		Categories:       nonNilStringSlice(p.Categories),
		Deleted:          p.Deleted,
		DeletedAt:        delStr,
		CreatedAt:        base.FormatJSISO(p.CreatedAt),
		UpdatedAt:        base.FormatJSISO(p.UpdatedAt),
		Slug:             p.Slug,
		PostID:           idStr,
		DefaultLocale:    p.EffectiveDefaultLocale(),
		AvailableLocales: orderedLocalesFromFull(effective),
		Translations:     effective,
		Version:          p.Version,
	}
}

// ToListJSON builds the compact list JSON struct (content="" and translations omit content).
func (p *PostDoc) ToListJSON() PostListJSON {
	idStr := p.ID.String()
	var uidStr *string
	if p.UserID != nil {
		s := p.UserID.String()
		uidStr = &s
	}
	var delStr *string
	if p.DeletedAt != nil {
		s := base.FormatJSISO(*p.DeletedAt)
		delStr = &s
	}
	effective := p.effectiveSummaryTranslations()
	return PostListJSON{
		ID:               idStr,
		OID:              idStr,
		UserID:           uidStr,
		Title:            p.Title,
		Content:          "",
		Description:      p.Description,
		Image:            p.Image,
		Categories:       nonNilStringSlice(p.Categories),
		Deleted:          p.Deleted,
		DeletedAt:        delStr,
		CreatedAt:        base.FormatJSISO(p.CreatedAt),
		UpdatedAt:        base.FormatJSISO(p.UpdatedAt),
		Slug:             p.Slug,
		PostID:           idStr,
		DefaultLocale:    p.EffectiveDefaultLocale(),
		AvailableLocales: orderedLocalesFromSummary(effective),
		Translations:     effective,
		Version:          p.Version,
	}
}
