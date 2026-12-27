// Package post provides the PostgreSQL posts table model, multilingual translation helpers,
// exact field-order JSON renderers, and parameterized query helpers ported from
// rust/app/src/units/util/models/post.rs.
package post

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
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

const postSelectColumns = "id, user_id, title, content, description, image, " +
	"categories, slug, default_locale, translations, deleted, deleted_at, created_at, updated_at, version"

const postSummarySelectColumns = "id, user_id, title, ''::text AS content, description, image, " +
	"categories, slug, default_locale, COALESCE(translations_summary, '{}'::jsonb) AS translations, " +
	"deleted, deleted_at, created_at, updated_at, version"

const postMetaSelectColumns = "id, slug, user_id, title"

const postSelectColumnsAliased = "p.id, p.user_id, p.title, p.content, p.description, p.image, " +
	"p.categories, p.slug, p.default_locale, p.translations, p.deleted, p.deleted_at, p.created_at, p.updated_at, p.version"

const postSummarySelectColumnsAliased = "p.id, p.user_id, p.title, ''::text AS content, p.description, p.image, " +
	"p.categories, p.slug, p.default_locale, COALESCE(p.translations_summary, '{}'::jsonb) AS translations, " +
	"p.deleted, p.deleted_at, p.created_at, p.updated_at, p.version"

const joinedAuthorColumns = "u.id, u.username, u.full_name, u.avatar_image_url"

// PostAuthorRow holds the non-sensitive user profile columns joined onto a post query.
type PostAuthorRow struct {
	ID             uuid.UUID
	Username       string
	FullName       string
	AvatarImageURL *string
}

// PostWithAuthor pairs a PostDoc with its optionally LEFT JOINed author row from a single SQL query.
type PostWithAuthor struct {
	Doc    PostDoc
	Author *PostAuthorRow
}

// PostMeta is a lightweight post metadata projection omitting content and translations JSONB.
type PostMeta struct {
	ID     uuid.UUID
	Slug   string
	UserID *uuid.UUID
	Title  string
}

func scanPostMetaRow(row pgx.Row) (*PostMeta, error) {
	var m PostMeta
	if err := row.Scan(&m.ID, &m.Slug, &m.UserID, &m.Title); err != nil {
		return nil, err
	}
	return &m, nil
}

func queryActiveByIDOrSlug[T any](
	ctx context.Context,
	q base.DBTX,
	columns string,
	raw string,
	scan func(pgx.Row) (*T, error),
) (*T, *apperr.AppError) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if id, err := uuid.Parse(trimmed); err == nil {
		sql := "SELECT " + columns + " FROM posts WHERE id = $1 AND deleted = FALSE LIMIT 1"
		res, scanErr := scan(q.QueryRow(ctx, sql, id))
		if scanErr == nil {
			return res, nil
		}
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			return nil, apperr.Internal(scanErr.Error())
		}
	}
	formattedSlug := utilrs.FormatSlugStr(trimmed)
	var row pgx.Row
	if formattedSlug == trimmed {
		sql := "SELECT " + columns + " FROM posts WHERE slug = $1 AND deleted = FALSE LIMIT 1"
		row = q.QueryRow(ctx, sql, trimmed)
	} else {
		sql := "SELECT " + columns + " FROM posts WHERE deleted = FALSE AND slug IN ($1, $2) LIMIT 1"
		row = q.QueryRow(ctx, sql, trimmed, formattedSlug)
	}
	res, err := scan(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return res, nil
}

// FindMetaActiveByIDOrSlug finds active post metadata by UUID id, exact slug, or normalized slug.
func FindMetaActiveByIDOrSlug(ctx context.Context, q base.DBTX, raw string) (*PostMeta, *apperr.AppError) {
	return queryActiveByIDOrSlug(ctx, q, postMetaSelectColumns, raw, scanPostMetaRow)
}

// FindMetaByID finds post metadata by UUID id (regardless of soft-delete status).
func FindMetaByID(ctx context.Context, q base.DBTX, id uuid.UUID) (*PostMeta, *apperr.AppError) {
	sql := "SELECT " + postMetaSelectColumns + " FROM posts WHERE id = $1 LIMIT 1"
	m, err := scanPostMetaRow(q.QueryRow(ctx, sql, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return m, nil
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

func scanPostRow(row pgx.Row, requireTranslationContent bool, withTotal *int64) (*PostDoc, error) {
	var p PostDoc
	var rawLocale string
	var rawTranslations []byte
	var cats []string

	dest := []any{
		&p.ID,
		&p.UserID,
		&p.Title,
		&p.Content,
		&p.Description,
		&p.Image,
		&cats,
		&p.Slug,
		&rawLocale,
		&rawTranslations,
		&p.Deleted,
		&p.DeletedAt,
		&p.CreatedAt,
		&p.UpdatedAt,
		&p.Version,
	}
	if withTotal != nil {
		dest = append(dest, withTotal)
	}
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	if loc, ok := NormalizePostLocale(rawLocale); ok {
		p.DefaultLocale = loc
	} else {
		p.DefaultLocale = DefaultPostLocale
	}
	p.Translations = decodeTranslationsBytes(rawTranslations, requireTranslationContent)
	p.Categories = nonNilStringSlice(cats)
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()
	if p.DeletedAt != nil {
		utc := p.DeletedAt.UTC()
		p.DeletedAt = &utc
	}
	return &p, nil
}

func queryPosts(ctx context.Context, q base.DBTX, requireTranslationContent bool, sql string, args ...any) ([]PostDoc, *apperr.AppError) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []PostDoc{}
	for rows.Next() {
		p, err := scanPostRow(rows, requireTranslationContent, nil)
		if err != nil {
			return nil, apperr.Internal(err.Error())
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// Insert inserts a new post record into PostgreSQL posts.
func (p *PostDoc) Insert(ctx context.Context, q base.DBTX) *apperr.AppError {
	defLoc := p.EffectiveDefaultLocale()
	translations := p.EffectiveTranslations()
	trBytes, err := apperr.MarshalJSONNoEscape(translations)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	cats := nonNilStringSlice(p.Categories)
	_, err = q.Exec(
		ctx,
		"INSERT INTO posts ( "+
			"id, user_id, title, content, description, image, "+
			"categories, slug, default_locale, translations, "+
			"deleted, deleted_at, created_at, updated_at, version "+
			") VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)",
		p.ID,
		p.UserID,
		p.Title,
		p.Content,
		p.Description,
		p.Image,
		cats,
		p.Slug,
		defLoc,
		trBytes,
		p.Deleted,
		p.DeletedAt,
		p.CreatedAt,
		p.UpdatedAt,
		p.Version,
	)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// CountActive counts active (non-deleted) posts via the partial index.
func CountActive(ctx context.Context, q base.DBTX) (int64, *apperr.AppError) {
	var count int64
	if err := q.QueryRow(ctx, "SELECT COUNT(*)::BIGINT FROM posts WHERE deleted = FALSE").Scan(&count); err != nil {
		return 0, apperr.Internal(err.Error())
	}
	if count < 0 {
		return 0, nil
	}
	return count, nil
}

// LimitOffset bounds SQL queries when non-nil.
type LimitOffset struct {
	Limit  int64
	Offset int64
}

// ListActiveSummaries lists active (non-deleted) post summaries omitting content and translations.*.content.
func ListActiveSummaries(ctx context.Context, q base.DBTX, lo *LimitOffset) ([]PostDoc, *apperr.AppError) {
	if lo != nil {
		if lo.Limit <= 0 {
			return []PostDoc{}, nil
		}
		offset := lo.Offset
		if offset < 0 {
			offset = 0
		}
		sql := "SELECT " + postSummarySelectColumns + " FROM posts WHERE deleted = FALSE ORDER BY created_at DESC, id DESC LIMIT $1 OFFSET $2"
		return queryPosts(ctx, q, false, sql, lo.Limit, offset)
	}
	sql := "SELECT " + postSummarySelectColumns + " FROM posts WHERE deleted = FALSE ORDER BY created_at DESC, id DESC"
	return queryPosts(ctx, q, false, sql)
}

// ListActiveSummariesPage lists one SQL-paginated page of active post summaries together with exact total_posts.
func ListActiveSummariesPage(ctx context.Context, q base.DBTX, limit, offset int64) ([]PostDoc, int64, *apperr.AppError) {
	if limit <= 0 {
		total, appErr := CountActive(ctx, q)
		if appErr != nil {
			return nil, 0, appErr
		}
		return []PostDoc{}, total, nil
	}
	if offset < 0 {
		offset = 0
	}
	sql := "SELECT " + postSummarySelectColumns + ", COUNT(*) OVER()::BIGINT AS total_count " +
		"FROM posts WHERE deleted = FALSE ORDER BY created_at DESC, id DESC LIMIT $1 OFFSET $2"
	rows, err := q.Query(ctx, sql, limit, offset)
	if err != nil {
		return nil, 0, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []PostDoc{}
	var total int64
	hasTotal := false
	for rows.Next() {
		var rowTotal int64
		p, scanErr := scanPostRow(rows, false, &rowTotal)
		if scanErr != nil {
			return nil, 0, apperr.Internal(scanErr.Error())
		}
		if !hasTotal {
			total = rowTotal
			hasTotal = true
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, apperr.Internal(err.Error())
	}
	if hasTotal {
		if total < 0 {
			total = int64(len(out))
		}
		return out, total, nil
	}
	fallbackTotal, appErr := CountActive(ctx, q)
	if appErr != nil {
		return nil, 0, appErr
	}
	return []PostDoc{}, fallbackTotal, nil
}

func scanPostWithAuthorRow(row pgx.Row, requireTranslationContent bool, withTotal *int64) (*PostWithAuthor, error) {
	var p PostDoc
	var rawLocale string
	var rawTranslations []byte
	var cats []string
	var authorID *uuid.UUID
	var authorUsername *string
	var authorFullName *string
	var authorAvatar *string

	dest := []any{
		&p.ID,
		&p.UserID,
		&p.Title,
		&p.Content,
		&p.Description,
		&p.Image,
		&cats,
		&p.Slug,
		&rawLocale,
		&rawTranslations,
		&p.Deleted,
		&p.DeletedAt,
		&p.CreatedAt,
		&p.UpdatedAt,
		&p.Version,
	}
	if withTotal != nil {
		dest = append(dest, withTotal)
	}
	dest = append(dest, &authorID, &authorUsername, &authorFullName, &authorAvatar)

	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	if loc, ok := NormalizePostLocale(rawLocale); ok {
		p.DefaultLocale = loc
	} else {
		p.DefaultLocale = DefaultPostLocale
	}
	p.Translations = decodeTranslationsBytes(rawTranslations, requireTranslationContent)
	p.Categories = nonNilStringSlice(cats)
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()
	if p.DeletedAt != nil {
		utc := p.DeletedAt.UTC()
		p.DeletedAt = &utc
	}

	var author *PostAuthorRow
	if authorID != nil && authorUsername != nil {
		fullName := ""
		if authorFullName != nil {
			fullName = *authorFullName
		}
		author = &PostAuthorRow{
			ID:             *authorID,
			Username:       *authorUsername,
			FullName:       fullName,
			AvatarImageURL: authorAvatar,
		}
	}
	return &PostWithAuthor{Doc: p, Author: author}, nil
}

func queryPostsWithAuthor(ctx context.Context, q base.DBTX, requireTranslationContent bool, sql string, args ...any) ([]PostWithAuthor, *apperr.AppError) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []PostWithAuthor{}
	for rows.Next() {
		item, scanErr := scanPostWithAuthorRow(rows, requireTranslationContent, nil)
		if scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		out = append(out, *item)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// ListActiveSummariesWithAuthorPage fetches one paginated page of post summaries, joined author
// profiles, and exact total active count in a single PostgreSQL round-trip.
// Wrapping LIMIT/OFFSET inside a CTE ensures jsonb_each(translations) only runs on returned rows
// and total_count uses an index-only count on idx_posts_active_created.
func ListActiveSummariesWithAuthorPage(ctx context.Context, q base.DBTX, limit, offset int64) ([]PostWithAuthor, int64, *apperr.AppError) {
	if limit <= 0 {
		total, appErr := CountActive(ctx, q)
		if appErr != nil {
			return nil, 0, appErr
		}
		return []PostWithAuthor{}, total, nil
	}
	if offset < 0 {
		offset = 0
	}
	sql := "WITH page AS ( " +
		"SELECT id, user_id, title, description, image, categories, slug, default_locale, translations_summary, " +
		"deleted, deleted_at, created_at, updated_at, version " +
		"FROM posts WHERE deleted = FALSE ORDER BY created_at DESC, id DESC LIMIT $1 OFFSET $2 " +
		") " +
		"SELECT " + postSummarySelectColumnsAliased + ", " +
		"(SELECT COUNT(*)::BIGINT FROM posts WHERE deleted = FALSE) AS total_count, " +
		joinedAuthorColumns + " " +
		"FROM page p LEFT JOIN users u ON u.id = p.user_id " +
		"ORDER BY p.created_at DESC, p.id DESC"
	rows, err := q.Query(ctx, sql, limit, offset)
	if err != nil {
		return nil, 0, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []PostWithAuthor{}
	var total int64
	hasTotal := false
	for rows.Next() {
		var rowTotal int64
		item, scanErr := scanPostWithAuthorRow(rows, false, &rowTotal)
		if scanErr != nil {
			return nil, 0, apperr.Internal(scanErr.Error())
		}
		if !hasTotal {
			total = rowTotal
			hasTotal = true
		}
		out = append(out, *item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, apperr.Internal(err.Error())
	}
	if hasTotal {
		if total < 0 {
			total = int64(len(out))
		}
		return out, total, nil
	}
	fallbackTotal, appErr := CountActive(ctx, q)
	if appErr != nil {
		return nil, 0, appErr
	}
	return []PostWithAuthor{}, fallbackTotal, nil
}

// ListActiveSummariesWithAuthor lists active post summaries with LEFT JOINed author profiles in 1 query.
func ListActiveSummariesWithAuthor(ctx context.Context, q base.DBTX, lo *LimitOffset) ([]PostWithAuthor, *apperr.AppError) {
	if lo != nil {
		if lo.Limit <= 0 {
			return []PostWithAuthor{}, nil
		}
		offset := lo.Offset
		if offset < 0 {
			offset = 0
		}
		sql := "WITH page AS ( " +
			"SELECT id, user_id, title, description, image, categories, slug, default_locale, translations_summary, " +
			"deleted, deleted_at, created_at, updated_at, version " +
			"FROM posts WHERE deleted = FALSE ORDER BY created_at DESC, id DESC LIMIT $1 OFFSET $2 " +
			") " +
			"SELECT " + postSummarySelectColumnsAliased + ", " + joinedAuthorColumns + " " +
			"FROM page p LEFT JOIN users u ON u.id = p.user_id " +
			"ORDER BY p.created_at DESC, p.id DESC"
		return queryPostsWithAuthor(ctx, q, false, sql, lo.Limit, offset)
	}
	sql := "SELECT " + postSummarySelectColumnsAliased + ", " + joinedAuthorColumns + " " +
		"FROM posts p LEFT JOIN users u ON u.id = p.user_id " +
		"WHERE p.deleted = FALSE ORDER BY p.created_at DESC, p.id DESC"
	return queryPostsWithAuthor(ctx, q, false, sql)
}

// FindActiveWithAuthorByIDOrSlug fetches an active post and its author profile in a single SQL query.
func FindActiveWithAuthorByIDOrSlug(ctx context.Context, q base.DBTX, raw string) (*PostWithAuthor, *apperr.AppError) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if id, err := uuid.Parse(trimmed); err == nil {
		sql := "SELECT " + postSelectColumnsAliased + ", " + joinedAuthorColumns + " " +
			"FROM posts p LEFT JOIN users u ON u.id = p.user_id " +
			"WHERE p.id = $1 AND p.deleted = FALSE LIMIT 1"
		res, scanErr := scanPostWithAuthorRow(q.QueryRow(ctx, sql, id), true, nil)
		if scanErr == nil {
			return res, nil
		}
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			return nil, apperr.Internal(scanErr.Error())
		}
	}
	formattedSlug := utilrs.FormatSlugStr(trimmed)
	var row pgx.Row
	if formattedSlug == trimmed {
		sql := "SELECT " + postSelectColumnsAliased + ", " + joinedAuthorColumns + " " +
			"FROM posts p LEFT JOIN users u ON u.id = p.user_id " +
			"WHERE p.slug = $1 AND p.deleted = FALSE LIMIT 1"
		row = q.QueryRow(ctx, sql, trimmed)
	} else {
		sql := "SELECT " + postSelectColumnsAliased + ", " + joinedAuthorColumns + " " +
			"FROM posts p LEFT JOIN users u ON u.id = p.user_id " +
			"WHERE p.deleted = FALSE AND p.slug IN ($1, $2) LIMIT 1"
		row = q.QueryRow(ctx, sql, trimmed, formattedSlug)
	}
	res, err := scanPostWithAuthorRow(row, true, nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return res, nil
}

// ListRecentActiveWithAuthor fetches up to limit full active posts with their authors in 1 batch query
// for non-blocking startup cache warm-up.
func ListRecentActiveWithAuthor(ctx context.Context, q base.DBTX, limit int64) ([]PostWithAuthor, *apperr.AppError) {
	if limit <= 0 {
		return []PostWithAuthor{}, nil
	}
	sql := "SELECT " + postSelectColumnsAliased + ", " + joinedAuthorColumns + " " +
		"FROM posts p LEFT JOIN users u ON u.id = p.user_id " +
		"WHERE p.deleted = FALSE ORDER BY p.created_at DESC, p.id DESC LIMIT $1"
	return queryPostsWithAuthor(ctx, q, true, sql, limit)
}

// ListActive lists all active (non-deleted) posts sorted newest-first.
func ListActive(ctx context.Context, q base.DBTX) ([]PostDoc, *apperr.AppError) {
	sql := "SELECT " + postSelectColumns + " FROM posts WHERE deleted = FALSE ORDER BY created_at DESC, id DESC"
	return queryPosts(ctx, q, true, sql)
}

// FindActiveBySlug finds a single active (non-deleted) post by exact slug.
func FindActiveBySlug(ctx context.Context, q base.DBTX, slug string) (*PostDoc, *apperr.AppError) {
	sql := "SELECT " + postSelectColumns + " FROM posts WHERE slug = $1 AND deleted = FALSE LIMIT 1"
	p, err := scanPostRow(q.QueryRow(ctx, sql, slug), true, nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return p, nil
}

// FindActiveSummaryByIDOrSlugClient is an alias for FindActiveSummaryByIDOrSlug accepting any base.DBTX.
func FindActiveSummaryByIDOrSlugClient(ctx context.Context, q base.DBTX, raw string) (*PostDoc, *apperr.AppError) {
	return FindActiveSummaryByIDOrSlug(ctx, q, raw)
}

// FindActiveSummaryByIDOrSlug finds an active post summary by UUID id, exact slug, or normalized slug.
func FindActiveSummaryByIDOrSlug(ctx context.Context, q base.DBTX, raw string) (*PostDoc, *apperr.AppError) {
	return queryActiveByIDOrSlug(ctx, q, postSummarySelectColumns, raw, func(r pgx.Row) (*PostDoc, error) {
		return scanPostRow(r, false, nil)
	})
}

// FindActiveByIDOrSlug finds an active post by UUID id, exact slug, or normalized slug.
func FindActiveByIDOrSlug(ctx context.Context, q base.DBTX, raw string) (*PostDoc, *apperr.AppError) {
	return queryActiveByIDOrSlug(ctx, q, postSelectColumns, raw, func(r pgx.Row) (*PostDoc, error) {
		return scanPostRow(r, true, nil)
	})
}

// FindByID finds a single post by UUID id (regardless of soft-delete status).
func FindByID(ctx context.Context, q base.DBTX, id uuid.UUID) (*PostDoc, *apperr.AppError) {
	sql := "SELECT " + postSelectColumns + " FROM posts WHERE id = $1 LIMIT 1"
	p, err := scanPostRow(q.QueryRow(ctx, sql, id), true, nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return p, nil
}

// ListActiveSummariesByUser lists up to limit active post summaries authored by userID, newest-first.
func ListActiveSummariesByUser(ctx context.Context, q base.DBTX, userID uuid.UUID, limit int64) ([]PostDoc, *apperr.AppError) {
	sql := "SELECT " + postSummarySelectColumns + " FROM posts WHERE user_id = $1 AND deleted = FALSE ORDER BY created_at DESC, id DESC LIMIT $2"
	return queryPosts(ctx, q, false, sql, userID, limit)
}

// ListAllActiveSummariesByUser lists active post summaries authored by userID (capped at 500).
func ListAllActiveSummariesByUser(ctx context.Context, q base.DBTX, userID uuid.UUID) ([]PostDoc, *apperr.AppError) {
	return ListActiveSummariesByUser(ctx, q, userID, maxMyPostsLimit)
}

// ListActiveByUser lists up to limit active posts authored by userID, newest-first.
func ListActiveByUser(ctx context.Context, q base.DBTX, userID uuid.UUID, limit int64) ([]PostDoc, *apperr.AppError) {
	sql := "SELECT " + postSelectColumns + " FROM posts WHERE user_id = $1 AND deleted = FALSE ORDER BY created_at DESC, id DESC LIMIT $2"
	return queryPosts(ctx, q, true, sql, userID, limit)
}

// ListAllActiveByUser lists active posts authored by userID (capped at 500), newest-first.
func ListAllActiveByUser(ctx context.Context, q base.DBTX, userID uuid.UUID) ([]PostDoc, *apperr.AppError) {
	return ListActiveByUser(ctx, q, userID, maxMyPostsLimit)
}

// UpdateActiveByIDAndUser updates an active post owned by userID (slug, id, user_id, created_at stay immutable).
func UpdateActiveByIDAndUser(ctx context.Context, q base.DBTX, id, userID uuid.UUID, input PostUpdateInput) (*PostDoc, *apperr.AppError) {
	defLoc, ok := NormalizePostLocale(input.DefaultLocale)
	if !ok {
		defLoc = DefaultPostLocale
	}
	tr := input.Translations
	if tr == nil {
		tr = PostTranslations{}
	}
	trBytes, err := apperr.MarshalJSONNoEscape(tr)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	cats := nonNilStringSlice(input.Categories)
	sql := "UPDATE posts SET " +
		"title = $3, content = $4, description = $5, image = $6, " +
		"categories = $7, default_locale = $8, translations = $9, " +
		"updated_at = NOW(), version = version + 1 " +
		"WHERE id = $1 AND user_id = $2 AND deleted = FALSE " +
		"RETURNING " + postSelectColumns
	p, scanErr := scanPostRow(q.QueryRow(ctx, sql, id, userID, input.Title, input.Content, input.Description, input.Image, cats, defLoc, trBytes), true, nil)
	if errors.Is(scanErr, pgx.ErrNoRows) {
		return nil, nil
	}
	if scanErr != nil {
		return nil, apperr.Internal(scanErr.Error())
	}
	return p, nil
}

// SoftDeleteByIDAndUser soft-deletes an active post owned by userID and returns the updated PostDoc (or nil).
func SoftDeleteByIDAndUser(ctx context.Context, q base.DBTX, id, userID uuid.UUID) (*PostDoc, *apperr.AppError) {
	sql := "UPDATE posts SET deleted = TRUE, deleted_at = NOW(), updated_at = NOW(), version = version + 1 " +
		"WHERE id = $1 AND user_id = $2 AND deleted = FALSE RETURNING " + postSelectColumns
	p, err := scanPostRow(q.QueryRow(ctx, sql, id, userID), true, nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return p, nil
}

// DistinctMatchingCategories returns distinct categories from all posts having at least one category
// matching pattern case-insensitively (PostgreSQL ~*).
func DistinctMatchingCategories(ctx context.Context, q base.DBTX, pattern string) ([]string, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT DISTINCT unnest(p.categories) AS cat "+
			"FROM posts p "+
			"WHERE EXISTS (SELECT 1 FROM unnest(p.categories) AS c WHERE c ~* $1) "+
			"ORDER BY cat ASC",
		pattern,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	categories := []string{}
	for rows.Next() {
		var cat string
		if err := rows.Scan(&cat); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		categories = append(categories, cat)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return categories, nil
}
