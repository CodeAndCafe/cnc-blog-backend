package post

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/slug"
)

// SlugTransitionAdvisoryLockID serializes cross-post slug collision resolution inside transactions
// (distinct from db.SchemaAdvisoryLockID = 738291045) so concurrent slug claims never race.
const SlugTransitionAdvisoryLockID int64 = 738291046

// TxBeginner abstracts PostgreSQL transaction creation across *pgxpool.Pool, *pgxpool.Conn, and *pgx.Conn.
type TxBeginner interface {
	base.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// PostUpdateResult carries the updated post along with slug lifecycle transition details
// and every historical slug currently recorded for this post (for complete cache invalidation).
type PostUpdateResult struct {
	Post            *PostDoc
	OldSlug         string
	SlugChanged     bool
	HistoricalSlugs []string
}

// ComputeSlugBase computes the normalized slug base from title, falling back through
// ["en", "vi", "ja"] translations if the primary title produces an empty slug.
func ComputeSlugBase(title string, translations PostTranslations) string {
	baseSlug := slug.GeneratePostSlug(title)
	if baseSlug == "" {
		for _, fallbackLoc := range [3]string{"en", "vi", "ja"} {
			if tr, exists := translations[fallbackLoc]; exists {
				if candidate := slug.GeneratePostSlug(tr.Title); candidate != "" {
					baseSlug = candidate
					break
				}
			}
		}
	}
	return baseSlug
}

// BuildUniqueSlug computes "<base>-<8hex>" (or "post-<8hex>" when base is empty)
// using the trailing 8 random hex characters of postID (UUID v7 rand_b bits).
func BuildUniqueSlug(postID uuid.UUID, title string, translations PostTranslations) string {
	shortID := base.UUIDRandomSuffix(postID, 8)
	baseSlug := ComputeSlugBase(title, translations)
	if baseSlug == "" {
		return "post-" + shortID
	}
	return baseSlug + "-" + shortID
}

// ListSlugHistory returns all historical slugs currently pointing to postID.
func ListSlugHistory(ctx context.Context, q base.DBTX, postID uuid.UUID) ([]string, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT slug FROM post_slug_history WHERE post_id = $1 ORDER BY slug ASC",
		postID,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var s string
		if scanErr := rows.Scan(&s); scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

func isSlugOwnedByOtherActivePost(ctx context.Context, q base.DBTX, candidate string, selfID uuid.UUID) (bool, error) {
	var taken bool
	err := q.QueryRow(
		ctx,
		"SELECT EXISTS ( "+
			"SELECT 1 FROM posts WHERE slug = $1 AND deleted = FALSE AND id <> $2 "+
			"UNION ALL "+
			"SELECT 1 FROM post_slug_history h "+
			"JOIN posts p ON p.id = h.post_id "+
			"WHERE h.slug = $1 AND p.deleted = FALSE AND h.post_id <> $2 "+
			")",
		candidate,
		selfID,
	).Scan(&taken)
	return taken, err
}

func resolveGloballyFreeSlugTx(ctx context.Context, tx pgx.Tx, candidate string, selfID uuid.UUID) (string, error) {
	trySlug := candidate
	for suffix := 2; ; suffix++ {
		taken, err := isSlugOwnedByOtherActivePost(ctx, tx, trySlug, selfID)
		if err != nil {
			return "", err
		}
		if !taken {
			return trySlug, nil
		}
		trySlug = fmt.Sprintf("%s-%d", candidate, suffix)
	}
}

func normalizeInputTranslations(input PostUpdateInput) (string, PostTranslations) {
	defLoc, ok := NormalizePostLocale(input.DefaultLocale)
	if !ok {
		defLoc = DefaultPostLocale
	}
	tr := PostTranslations{}
	for rawLoc, entry := range input.Translations {
		if loc, valid := NormalizePostLocale(rawLoc); valid {
			if strings.TrimSpace(entry.Title) != "" && strings.TrimSpace(entry.Content) != "" {
				tr[loc] = entry
			}
		}
	}
	if _, exists := tr[defLoc]; !exists {
		tr[defLoc] = PostTranslation{
			Title:       input.Title,
			Description: input.Description,
			Content:     input.Content,
		}
	}
	return defLoc, tr
}

// InsertActiveWithUniqueSlug inserts a new active post inside a transaction while guaranteeing
// its slug never collides with any active post's canonical or historical slug, and clears any
// stale soft-deleted post's history entry for the claimed slug.
func InsertActiveWithUniqueSlug(ctx context.Context, db TxBeginner, p *PostDoc) *apperr.AppError {
	tx, err := db.Begin(ctx)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", SlugTransitionAdvisoryLockID); err != nil {
		return apperr.Internal(err.Error())
	}
	freeSlug, err := resolveGloballyFreeSlugTx(ctx, tx, p.Slug, p.ID)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	if _, err := tx.Exec(ctx, "DELETE FROM post_slug_history WHERE slug = $1", freeSlug); err != nil {
		return apperr.Internal(err.Error())
	}
	p.Slug = freeSlug
	if appErr := p.Insert(ctx, tx); appErr != nil {
		return appErr
	}
	if err := tx.Commit(ctx); err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// UpdateActiveWithSlugLifecycle atomically locks the active post owned by userID (FOR UPDATE),
// builds the validated PostUpdateInput against the locked row, applies the no-churn canonical
// slug lifecycle with global collision safety and zero loops, syncs comments/notifications/chat_messages
// in the same transaction, and returns the updated post plus all historical slugs.
func UpdateActiveWithSlugLifecycle(
	ctx context.Context,
	db TxBeginner,
	id, userID uuid.UUID,
	buildInput func(locked *PostDoc) (PostUpdateInput, *apperr.AppError),
) (*PostUpdateResult, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	res, appErr := updateActiveTx(ctx, tx, id, userID, buildInput)
	if appErr != nil || res == nil {
		return res, appErr
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return res, nil
}

func updateActiveTx(
	ctx context.Context,
	tx pgx.Tx,
	id, userID uuid.UUID,
	buildInput func(locked *PostDoc) (PostUpdateInput, *apperr.AppError),
) (*PostUpdateResult, *apperr.AppError) {
	lockSQL := "SELECT " + postSelectColumns + " FROM posts WHERE id = $1 AND user_id = $2 AND deleted = FALSE FOR UPDATE"
	locked, scanErr := scanPostRow(tx.QueryRow(ctx, lockSQL, id, userID), true, nil)
	if errors.Is(scanErr, pgx.ErrNoRows) {
		return nil, nil
	}
	if scanErr != nil {
		return nil, apperr.Internal(scanErr.Error())
	}

	input, appErr := buildInput(locked)
	if appErr != nil {
		return nil, appErr
	}

	defLoc, tr := normalizeInputTranslations(input)
	trBytes, err := apperr.MarshalJSONNoEscape(tr)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	cats := nonNilStringSlice(input.Categories)

	oldSlug := locked.Slug
	newSlug := oldSlug
	prevBase := ComputeSlugBase(locked.Title, locked.EffectiveTranslations())
	nextBase := ComputeSlugBase(input.Title, tr)
	if prevBase != nextBase {
		candidate := BuildUniqueSlug(locked.ID, input.Title, tr)
		if candidate != oldSlug {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", SlugTransitionAdvisoryLockID); err != nil {
				return nil, apperr.Internal(err.Error())
			}
			resolved, err := resolveGloballyFreeSlugTx(ctx, tx, candidate, locked.ID)
			if err != nil {
				return nil, apperr.Internal(err.Error())
			}
			newSlug = resolved
		}
	}

	slugChanged := newSlug != oldSlug
	if slugChanged {
		if _, err := tx.Exec(ctx, "DELETE FROM post_slug_history WHERE slug = $1", newSlug); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO post_slug_history (slug, post_id, created_at) "+
				"VALUES ($1, $2, NOW()) "+
				"ON CONFLICT (slug) DO UPDATE SET post_id = EXCLUDED.post_id, created_at = NOW()",
			oldSlug,
			locked.ID,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
	}

	updateSQL := "UPDATE posts SET " +
		"slug = $3, title = $4, content = $5, description = $6, image = $7, " +
		"categories = $8, default_locale = $9, translations = $10, " +
		"updated_at = NOW(), version = version + 1 " +
		"WHERE id = $1 AND user_id = $2 AND deleted = FALSE " +
		"RETURNING " + postSelectColumns
	updated, updErr := scanPostRow(
		tx.QueryRow(ctx, updateSQL, id, userID, newSlug, input.Title, input.Content, input.Description, input.Image, cats, defLoc, trBytes),
		true,
		nil,
	)
	if errors.Is(updErr, pgx.ErrNoRows) {
		return nil, nil
	}
	if updErr != nil {
		return nil, apperr.Internal(updErr.Error())
	}

	if slugChanged {
		if _, err := tx.Exec(
			ctx,
			"UPDATE comments SET post_slug = $2 WHERE post_id = $1 AND post_slug IS DISTINCT FROM $2",
			locked.ID,
			newSlug,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if _, err := tx.Exec(
			ctx,
			"UPDATE notifications SET post_slug = $2, post_title = $3 WHERE post_id = $1 AND (post_slug IS DISTINCT FROM $2 OR post_title IS DISTINCT FROM $3)",
			locked.ID,
			newSlug,
			input.Title,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if _, err := tx.Exec(
			ctx,
			"UPDATE chat_messages SET shared_post_slug = $2 WHERE shared_post_id = $1 AND shared_post_slug IS DISTINCT FROM $2",
			locked.ID,
			newSlug,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
	} else if locked.Title != input.Title {
		if _, err := tx.Exec(
			ctx,
			"UPDATE notifications SET post_title = $2 WHERE post_id = $1 AND post_title IS DISTINCT FROM $2",
			locked.ID,
			input.Title,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
	}

	histSlugs, histErr := ListSlugHistory(ctx, tx, locked.ID)
	if histErr != nil {
		return nil, histErr
	}

	return &PostUpdateResult{
		Post:            updated,
		OldSlug:         oldSlug,
		SlugChanged:     slugChanged,
		HistoricalSlugs: histSlugs,
	}, nil
}
