// Package blog provides the PostgreSQL blogs table model, exact field-order JSON renderers,
// and soft-delete / CRUD query helpers ported from rust/app/src/units/util/models/blog.rs.
package blog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

const blogSelectColumns = "id, user_id, name, description, image, level, slug, " +
	"deleted, deleted_at, created_at, updated_at, version"

// BlogDoc is a persistent blogs record backed by native PostgreSQL UUID.
type BlogDoc struct {
	ID          uuid.UUID  `json:"id"`
	UserID      *uuid.UUID `json:"user_id"`
	Name        string     `json:"name"`
	Description *string    `json:"description,omitempty"`
	Image       *string    `json:"image,omitempty"`
	Level       *string    `json:"level,omitempty"`
	Slug        string     `json:"slug"`
	Deleted     bool       `json:"deleted"`
	DeletedAt   *time.Time `json:"deletedAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	Version     int32      `json:"__v"`
}

// BlogCreateJSON is the POST /api/Blogs (201) response JSON payload in exact Rust key order.
type BlogCreateJSON struct {
	UserID      *uuid.UUID `json:"user_id,omitempty"`
	Name        string     `json:"name"`
	Description *string    `json:"description,omitempty"`
	Image       *string    `json:"image,omitempty"`
	Level       *string    `json:"level,omitempty"`
	ID          uuid.UUID  `json:"id"`
	OID         uuid.UUID  `json:"_id"`
	Deleted     bool       `json:"deleted"`
	CreatedAt   string     `json:"createdAt"`
	UpdatedAt   string     `json:"updatedAt"`
	Slug        string     `json:"slug"`
	BlogID      uuid.UUID  `json:"blogId"`
	Version     int32      `json:"__v"`
}

// BlogReadJSON is the GET /api/Blogs* / /api/Me/*/blogs response JSON payload in exact Rust key order.
type BlogReadJSON struct {
	OID         string  `json:"_id"`
	ID          string  `json:"id"`
	UserID      *string `json:"user_id,omitempty"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
	Image       *string `json:"image,omitempty"`
	Level       *string `json:"level,omitempty"`
	Deleted     bool    `json:"deleted"`
	DeletedAt   *string `json:"deletedAt,omitempty"`
	CreatedAt   string  `json:"createdAt"`
	UpdatedAt   string  `json:"updatedAt"`
	Slug        string  `json:"slug"`
	BlogID      string  `json:"blogId"`
	Version     int32   `json:"__v"`
}

// BlogUpdatePatch is a whitelisted tri-state update patch for PUT /api/Blogs/:id.
type BlogUpdatePatch struct {
	Name        base.OptionalString
	Description base.OptionalString
	Image       base.OptionalString
	Level       base.OptionalString
	Slug        base.OptionalString
	UserID      base.OptionalUUID
}

// IsEmpty reports whether no patch fields are set.
func (p BlogUpdatePatch) IsEmpty() bool {
	return !p.Name.Set &&
		!p.Description.Set &&
		!p.Image.Set &&
		!p.Level.Set &&
		!p.Slug.Set &&
		!p.UserID.Set
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneUUIDPtr(p *uuid.UUID) *uuid.UUID {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

// ToCreateJSON builds the POST /api/Blogs (201) response struct emitting UUID on id, _id, and blogId.
func (b *BlogDoc) ToCreateJSON() BlogCreateJSON {
	return BlogCreateJSON{
		UserID:      cloneUUIDPtr(b.UserID),
		Name:        b.Name,
		Description: cloneStringPtr(b.Description),
		Image:       cloneStringPtr(b.Image),
		Level:       cloneStringPtr(b.Level),
		ID:          b.ID,
		OID:         b.ID,
		Deleted:     b.Deleted,
		CreatedAt:   base.FormatJSISO(b.CreatedAt),
		UpdatedAt:   base.FormatJSISO(b.UpdatedAt),
		Slug:        b.Slug,
		BlogID:      b.ID,
		Version:     b.Version,
	}
}

// ToReadJSON builds the GET /api/Blogs* / /api/Me/*/blogs read JSON struct in exact key order.
func (b *BlogDoc) ToReadJSON() BlogReadJSON {
	idStr := b.ID.String()
	var userIDStr *string
	if b.UserID != nil {
		s := b.UserID.String()
		userIDStr = &s
	}
	var deletedAtStr *string
	if b.DeletedAt != nil {
		s := base.FormatJSISO(*b.DeletedAt)
		deletedAtStr = &s
	}
	return BlogReadJSON{
		OID:         idStr,
		ID:          idStr,
		UserID:      userIDStr,
		Name:        b.Name,
		Description: cloneStringPtr(b.Description),
		Image:       cloneStringPtr(b.Image),
		Level:       cloneStringPtr(b.Level),
		Deleted:     b.Deleted,
		DeletedAt:   deletedAtStr,
		CreatedAt:   base.FormatJSISO(b.CreatedAt),
		UpdatedAt:   base.FormatJSISO(b.UpdatedAt),
		Slug:        b.Slug,
		BlogID:      idStr,
		Version:     b.Version,
	}
}

func scanBlogRow(row pgx.Row) (*BlogDoc, error) {
	var b BlogDoc
	err := row.Scan(
		&b.ID,
		&b.UserID,
		&b.Name,
		&b.Description,
		&b.Image,
		&b.Level,
		&b.Slug,
		&b.Deleted,
		&b.DeletedAt,
		&b.CreatedAt,
		&b.UpdatedAt,
		&b.Version,
	)
	if err != nil {
		return nil, err
	}
	b.CreatedAt = b.CreatedAt.UTC()
	b.UpdatedAt = b.UpdatedAt.UTC()
	if b.DeletedAt != nil {
		utc := b.DeletedAt.UTC()
		b.DeletedAt = &utc
	}
	return &b, nil
}

func queryBlogs(ctx context.Context, q base.DBTX, sql string, args ...any) ([]BlogDoc, *apperr.AppError) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []BlogDoc{}
	for rows.Next() {
		b, err := scanBlogRow(rows)
		if err != nil {
			return nil, apperr.Internal(err.Error())
		}
		out = append(out, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// Insert inserts a new blog record into PostgreSQL blogs.
func (b *BlogDoc) Insert(ctx context.Context, q base.DBTX) *apperr.AppError {
	_, err := q.Exec(
		ctx,
		"INSERT INTO blogs ( "+
			"id, user_id, name, description, image, level, slug, "+
			"deleted, deleted_at, created_at, updated_at, version "+
			") VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)",
		b.ID,
		b.UserID,
		b.Name,
		b.Description,
		b.Image,
		b.Level,
		b.Slug,
		b.Deleted,
		b.DeletedAt,
		b.CreatedAt,
		b.UpdatedAt,
		b.Version,
	)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// ListActive lists all active (non-deleted) blogs in deterministic insertion order.
func ListActive(ctx context.Context, q base.DBTX) ([]BlogDoc, *apperr.AppError) {
	sql := "SELECT " + blogSelectColumns + " FROM blogs WHERE deleted = FALSE ORDER BY created_at ASC, id ASC"
	return queryBlogs(ctx, q, sql)
}

// ListDeleted lists all soft-deleted blogs (deleted = TRUE) in deterministic insertion order.
func ListDeleted(ctx context.Context, q base.DBTX) ([]BlogDoc, *apperr.AppError) {
	sql := "SELECT " + blogSelectColumns + " FROM blogs WHERE deleted = TRUE ORDER BY created_at ASC, id ASC"
	return queryBlogs(ctx, q, sql)
}

// CountDeleted counts soft-deleted blogs (deleted = TRUE).
func CountDeleted(ctx context.Context, q base.DBTX) (int64, *apperr.AppError) {
	var count int64
	if err := q.QueryRow(ctx, "SELECT COUNT(*) FROM blogs WHERE deleted = TRUE").Scan(&count); err != nil {
		return 0, apperr.Internal(err.Error())
	}
	if count < 0 {
		return 0, nil
	}
	return count, nil
}

// FindActiveByID finds an active (non-deleted) blog by its UUID id.
func FindActiveByID(ctx context.Context, q base.DBTX, id uuid.UUID) (*BlogDoc, *apperr.AppError) {
	sql := "SELECT " + blogSelectColumns + " FROM blogs WHERE id = $1 AND deleted = FALSE LIMIT 1"
	b, err := scanBlogRow(q.QueryRow(ctx, sql, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return b, nil
}

// UpdateActiveByID updates an active blog using parameterized SET clauses for provided patch fields + updated_at = NOW().
// Returns the number of matched/modified rows (0 or 1).
func UpdateActiveByID(ctx context.Context, q base.DBTX, id uuid.UUID, patch BlogUpdatePatch) (int64, *apperr.AppError) {
	sets := make([]string, 0, 7)
	args := make([]any, 0, 7)
	idx := 1

	if patch.Name.Set {
		sets = append(sets, fmt.Sprintf("name = $%d", idx))
		if patch.Name.Value != nil {
			args = append(args, *patch.Name.Value)
		} else {
			args = append(args, "")
		}
		idx++
	}
	if patch.Description.Set {
		sets = append(sets, fmt.Sprintf("description = $%d", idx))
		args = append(args, patch.Description.Value)
		idx++
	}
	if patch.Image.Set {
		sets = append(sets, fmt.Sprintf("image = $%d", idx))
		args = append(args, patch.Image.Value)
		idx++
	}
	if patch.Level.Set {
		sets = append(sets, fmt.Sprintf("level = $%d", idx))
		args = append(args, patch.Level.Value)
		idx++
	}
	if patch.Slug.Set {
		sets = append(sets, fmt.Sprintf("slug = $%d", idx))
		if patch.Slug.Value != nil {
			args = append(args, *patch.Slug.Value)
		} else {
			args = append(args, "")
		}
		idx++
	}
	if patch.UserID.Set {
		sets = append(sets, fmt.Sprintf("user_id = $%d", idx))
		args = append(args, patch.UserID.Value)
		idx++
	}

	sets = append(sets, "updated_at = NOW()")
	args = append(args, id)

	sql := fmt.Sprintf("UPDATE blogs SET %s WHERE id = $%d AND deleted = FALSE", strings.Join(sets, ", "), idx)
	tag, err := q.Exec(ctx, sql, args...)
	if err != nil {
		return 0, apperr.Internal(err.Error())
	}
	return tag.RowsAffected(), nil
}

// SoftDeleteByID soft-deletes a blog by id.
func SoftDeleteByID(ctx context.Context, q base.DBTX, id uuid.UUID) (int64, *apperr.AppError) {
	tag, err := q.Exec(
		ctx,
		"UPDATE blogs SET deleted = TRUE, deleted_at = NOW(), updated_at = NOW() WHERE id = $1",
		id,
	)
	if err != nil {
		return 0, apperr.Internal(err.Error())
	}
	return tag.RowsAffected(), nil
}

// RestoreByID restores a soft-deleted blog by id.
func RestoreByID(ctx context.Context, q base.DBTX, id uuid.UUID) (int64, *apperr.AppError) {
	tag, err := q.Exec(
		ctx,
		"UPDATE blogs SET deleted = FALSE, deleted_at = NULL, updated_at = NOW() WHERE id = $1",
		id,
	)
	if err != nil {
		return 0, apperr.Internal(err.Error())
	}
	return tag.RowsAffected(), nil
}

// ForceDeleteByID permanently deletes a blog by id.
func ForceDeleteByID(ctx context.Context, q base.DBTX, id uuid.UUID) (int64, *apperr.AppError) {
	tag, err := q.Exec(ctx, "DELETE FROM blogs WHERE id = $1", id)
	if err != nil {
		return 0, apperr.Internal(err.Error())
	}
	return tag.RowsAffected(), nil
}
