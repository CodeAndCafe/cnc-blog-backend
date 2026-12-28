package user

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

// CreatePasswordResetToken invalidates prior unused tokens for userID and persists a new hashed token.
func CreatePasswordResetToken(ctx context.Context, q base.DBTX, userID uuid.UUID, tokenHash string, expiresAt time.Time) *apperr.AppError {
	now := time.Now().UTC()
	if _, err := q.Exec(
		ctx,
		"UPDATE password_reset_tokens SET used_at = $1 WHERE user_id = $2 AND used_at IS NULL",
		now, userID,
	); err != nil {
		return apperr.Internal(err.Error())
	}
	if _, err := q.Exec(
		ctx,
		"INSERT INTO password_reset_tokens (id, user_id, token_hash, expires_at, created_at) VALUES ($1, $2, $3, $4, $5)",
		base.GenerateUUID(), userID, tokenHash, expiresAt.UTC(), now,
	); err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// ConsumePasswordResetToken atomically marks a valid, unexpired, unused token for a verified user as used
// and returns its userID. Returns (uuid.Nil, nil) if the token does not exist, belongs to an unverified user,
// is already used, or is expired.
func ConsumePasswordResetToken(ctx context.Context, q base.DBTX, tokenHash string, now time.Time) (uuid.UUID, *apperr.AppError) {
	var userID uuid.UUID
	err := q.QueryRow(
		ctx,
		"UPDATE password_reset_tokens t SET used_at = $1 "+
			"FROM users u "+
			"WHERE t.user_id = u.id AND u.email_verified = TRUE AND t.token_hash = $2 AND t.used_at IS NULL AND t.expires_at > $1 "+
			"RETURNING t.user_id",
		now.UTC(), tokenHash,
	).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, apperr.Internal(err.Error())
	}
	return userID, nil
}

// UpdatePassword persists a new bcrypt password hash for userID.
func UpdatePassword(ctx context.Context, q base.DBTX, userID uuid.UUID, hashedPassword string) *apperr.AppError {
	if _, err := q.Exec(
		ctx,
		"UPDATE users SET password = $1, updated_at = NOW(), version = version + 1 WHERE id = $2",
		hashedPassword, userID,
	); err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}
