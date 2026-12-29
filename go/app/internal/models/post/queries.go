package post

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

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
		sql := "SELECT " + columns + " FROM posts WHERE deleted = FALSE AND slug IN ($1, $2) ORDER BY (slug = $1) DESC LIMIT 1"
		row = q.QueryRow(ctx, sql, trimmed, formattedSlug)
	}
	res, err := scan(row)
	if err == nil {
		return res, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.Internal(err.Error())
	}

	// 1-hop fallback via post_slug_history (soft-deleted posts are strictly excluded).
	var histRow pgx.Row
	if formattedSlug == trimmed {
		sql := "SELECT " + columns + " FROM posts WHERE deleted = FALSE AND id = ( " +
			"SELECT h.post_id FROM post_slug_history h " +
			"JOIN posts p ON p.id = h.post_id " +
			"WHERE h.slug = $1 AND p.deleted = FALSE LIMIT 1" +
			") LIMIT 1"
		histRow = q.QueryRow(ctx, sql, trimmed)
	} else {
		sql := "SELECT " + columns + " FROM posts WHERE deleted = FALSE AND id = ( " +
			"SELECT h.post_id FROM post_slug_history h " +
			"JOIN posts p ON p.id = h.post_id " +
			"WHERE h.slug IN ($1, $2) AND p.deleted = FALSE " +
			"ORDER BY (h.slug = $1) DESC LIMIT 1" +
			") LIMIT 1"
		histRow = q.QueryRow(ctx, sql, trimmed, formattedSlug)
	}
	res, err = scan(histRow)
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

// CountActive returns the exact active (non-deleted) post count using the trigger-maintained
// O(1) active_row_counts table (falling back to COUNT(*) if uninitialized).
func CountActive(ctx context.Context, q base.DBTX) (int64, *apperr.AppError) {
	var count int64
	if err := q.QueryRow(
		ctx,
		"SELECT COALESCE( "+
			"(SELECT row_count FROM active_row_counts WHERE table_name = 'posts'), "+
			"(SELECT COUNT(*)::BIGINT FROM posts WHERE deleted = FALSE) "+
			")",
	).Scan(&count); err != nil {
		return 0, apperr.Internal(err.Error())
	}
	if count < 0 {
		return 0, nil
	}
	return count, nil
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

func scanPostWithAuthorRow(row pgx.Row, requireTranslationContent bool, withTotal *int64, withHistorySlug bool) (*PostWithAuthor, error) {
	var p PostDoc
	var rawLocale string
	var rawTranslations []byte
	var cats []string
	var authorID *uuid.UUID
	var authorUsername *string
	var authorFullName *string
	var authorAvatar *string
	var matchedHistorySlug string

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
	if withHistorySlug {
		dest = append(dest, &matchedHistorySlug)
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
	return &PostWithAuthor{Doc: p, Author: author, MatchedHistorySlug: matchedHistorySlug}, nil
}

func queryPostsWithAuthor(ctx context.Context, q base.DBTX, requireTranslationContent bool, sql string, args ...any) ([]PostWithAuthor, *apperr.AppError) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []PostWithAuthor{}
	for rows.Next() {
		item, scanErr := scanPostWithAuthorRow(rows, requireTranslationContent, nil, false)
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
// Wrapping LIMIT/OFFSET inside a CTE ensures only returned rows are joined with users, while
// total_count reads the trigger-maintained O(1) active_row_counts row instead of scanning posts.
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
		"COALESCE( " +
		"(SELECT row_count FROM active_row_counts WHERE table_name = 'posts'), " +
		"(SELECT COUNT(*)::BIGINT FROM posts WHERE deleted = FALSE) " +
		") AS total_count, " +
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
		item, scanErr := scanPostWithAuthorRow(rows, false, &rowTotal, false)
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

// FindActiveWithAuthorByIDOrSlug fetches an active post and its author profile in a single SQL query,
// falling back 1-hop via post_slug_history when no active canonical slug matches.
func FindActiveWithAuthorByIDOrSlug(ctx context.Context, q base.DBTX, raw string) (*PostWithAuthor, *apperr.AppError) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if id, err := uuid.Parse(trimmed); err == nil {
		sql := "SELECT " + postSelectColumnsAliased + ", " + joinedAuthorColumns + " " +
			"FROM posts p LEFT JOIN users u ON u.id = p.user_id " +
			"WHERE p.id = $1 AND p.deleted = FALSE LIMIT 1"
		res, scanErr := scanPostWithAuthorRow(q.QueryRow(ctx, sql, id), true, nil, false)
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
			"WHERE p.deleted = FALSE AND p.slug IN ($1, $2) " +
			"ORDER BY (p.slug = $1) DESC LIMIT 1"
		row = q.QueryRow(ctx, sql, trimmed, formattedSlug)
	}
	res, err := scanPostWithAuthorRow(row, true, nil, false)
	if err == nil {
		return res, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.Internal(err.Error())
	}

	var histRow pgx.Row
	if formattedSlug == trimmed {
		sql := "SELECT " + postSelectColumnsAliased + ", " + joinedAuthorColumns + ", h.slug " +
			"FROM post_slug_history h " +
			"JOIN posts p ON p.id = h.post_id " +
			"LEFT JOIN users u ON u.id = p.user_id " +
			"WHERE h.slug = $1 AND p.deleted = FALSE LIMIT 1"
		histRow = q.QueryRow(ctx, sql, trimmed)
	} else {
		sql := "SELECT " + postSelectColumnsAliased + ", " + joinedAuthorColumns + ", h.slug " +
			"FROM post_slug_history h " +
			"JOIN posts p ON p.id = h.post_id " +
			"LEFT JOIN users u ON u.id = p.user_id " +
			"WHERE h.slug IN ($1, $2) AND p.deleted = FALSE " +
			"ORDER BY (h.slug = $1) DESC LIMIT 1"
		histRow = q.QueryRow(ctx, sql, trimmed, formattedSlug)
	}
	res, err = scanPostWithAuthorRow(histRow, true, nil, true)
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

// FindActiveBySlug finds a single active (non-deleted) post by exact canonical or historical slug.
func FindActiveBySlug(ctx context.Context, q base.DBTX, slug string) (*PostDoc, *apperr.AppError) {
	sql := "SELECT " + postSelectColumns + " FROM posts WHERE slug = $1 AND deleted = FALSE LIMIT 1"
	p, err := scanPostRow(q.QueryRow(ctx, sql, slug), true, nil)
	if err == nil {
		return p, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.Internal(err.Error())
	}
	histSQL := "SELECT " + postSelectColumnsAliased + " " +
		"FROM post_slug_history h JOIN posts p ON p.id = h.post_id " +
		"WHERE h.slug = $1 AND p.deleted = FALSE LIMIT 1"
	p, err = scanPostRow(q.QueryRow(ctx, histSQL, slug), true, nil)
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

// UpdateActiveByIDAndUser updates an active post owned by userID using the atomic slug lifecycle
// transaction (keeping id, user_id, and created_at strictly immutable).
func UpdateActiveByIDAndUser(ctx context.Context, q base.DBTX, id, userID uuid.UUID, input PostUpdateInput) (*PostDoc, *apperr.AppError) {
	buildInput := func(_ *PostDoc) (PostUpdateInput, *apperr.AppError) {
		return input, nil
	}
	if tx, ok := q.(pgx.Tx); ok {
		res, appErr := updateActiveTx(ctx, tx, id, userID, buildInput)
		if appErr != nil || res == nil {
			return nil, appErr
		}
		return res.Post, nil
	}
	if tb, ok := q.(TxBeginner); ok {
		res, appErr := UpdateActiveWithSlugLifecycle(ctx, tb, id, userID, buildInput)
		if appErr != nil || res == nil {
			return nil, appErr
		}
		return res.Post, nil
	}
	defLoc, tr := normalizeInputTranslations(input)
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

func isPlainCategoryLiteral(pattern string) bool {
	if pattern == "" {
		return false
	}
	return !strings.ContainsAny(pattern, `.*+?^$()[]{}|\`)
}

func hasRegexAnchor(pattern string) bool {
	return strings.ContainsAny(pattern, "^$") ||
		strings.Contains(pattern, `\A`) ||
		strings.Contains(pattern, `\Z`) ||
		strings.Contains(pattern, `\z`)
}

// DistinctMatchingCategories returns distinct categories from active (non-deleted) posts having at
// least one category matching pattern case-insensitively (PostgreSQL ~*).
// Uses idx_posts_categories_trgm GIN trigram index prefiltering when safe to avoid full-table Seq Scans.
func DistinctMatchingCategories(ctx context.Context, q base.DBTX, pattern string) ([]string, *apperr.AppError) {
	var (
		rows pgx.Rows
		err  error
	)
	switch {
	case isPlainCategoryLiteral(pattern):
		likePattern := "%" + user.EscapeLikePattern(pattern) + "%"
		rows, err = q.Query(
			ctx,
			"WITH matched AS ( "+
				"SELECT p.categories "+
				"FROM posts p "+
				"WHERE p.deleted = FALSE "+
				`AND cnc_categories_search_text(p.categories) ILIKE $1 ESCAPE '\' `+
				`AND EXISTS (SELECT 1 FROM unnest(p.categories) AS c WHERE c ILIKE $1 ESCAPE '\') `+
				") "+
				"SELECT DISTINCT cat "+
				"FROM matched, LATERAL unnest(matched.categories) AS cat "+
				"ORDER BY cat ASC",
			likePattern,
		)
	case !hasRegexAnchor(pattern):
		rows, err = q.Query(
			ctx,
			"WITH matched AS ( "+
				"SELECT p.categories "+
				"FROM posts p "+
				"WHERE p.deleted = FALSE "+
				"AND cnc_categories_search_text(p.categories) ~* $1 "+
				"AND EXISTS (SELECT 1 FROM unnest(p.categories) AS c WHERE c ~* $1) "+
				") "+
				"SELECT DISTINCT cat "+
				"FROM matched, LATERAL unnest(matched.categories) AS cat "+
				"ORDER BY cat ASC",
			pattern,
		)
	default:
		rows, err = q.Query(
			ctx,
			"WITH matched AS ( "+
				"SELECT p.categories "+
				"FROM posts p "+
				"WHERE p.deleted = FALSE "+
				"AND EXISTS (SELECT 1 FROM unnest(p.categories) AS c WHERE c ~* $1) "+
				") "+
				"SELECT DISTINCT cat "+
				"FROM matched, LATERAL unnest(matched.categories) AS cat "+
				"ORDER BY cat ASC",
			pattern,
		)
	}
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
