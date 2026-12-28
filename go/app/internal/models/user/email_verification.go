package user

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

// TxDB extends base.DBTX with transaction initiation (implemented by *pgxpool.Pool, *pgxpool.Conn, *pgx.Conn, and pgx.Tx).
type TxDB interface {
	base.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// CreateEmailVerificationToken invalidates prior unused tokens for userID and inserts a new hashed token.
func CreateEmailVerificationToken(ctx context.Context, q base.DBTX, userID uuid.UUID, tokenHash string, expiresAt time.Time) *apperr.AppError {
	now := time.Now().UTC()
	execOn := func(execQ base.DBTX) *apperr.AppError {
		if _, err := execQ.Exec(
			ctx,
			"UPDATE email_verification_tokens SET used_at = $1 WHERE user_id = $2 AND used_at IS NULL",
			now, userID,
		); err != nil {
			return apperr.Internal(err.Error())
		}
		if _, err := execQ.Exec(
			ctx,
			"INSERT INTO email_verification_tokens (id, user_id, token_hash, expires_at, created_at) VALUES ($1, $2, $3, $4, $5)",
			base.GenerateUUID(), userID, tokenHash, expiresAt.UTC(), now,
		); err != nil {
			return apperr.Internal(err.Error())
		}
		return nil
	}

	if beginner, ok := q.(TxDB); ok {
		tx, err := beginner.Begin(ctx)
		if err != nil {
			return apperr.Internal(err.Error())
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if appErr := execOn(tx); appErr != nil {
			return appErr
		}
		if err := tx.Commit(ctx); err != nil {
			return apperr.Internal(err.Error())
		}
		return nil
	}

	return execOn(q)
}

// ConsumeEmailVerificationTokenAndActivateUser atomically consumes a valid, unused, unexpired token,
// marks any other unused tokens for that user as used, activates the user account, and returns the activated UserDoc.
// Returns (nil, nil) if the token does not exist, is already used, or is expired.
func ConsumeEmailVerificationTokenAndActivateUser(ctx context.Context, db TxDB, tokenHash string, now time.Time) (*UserDoc, *apperr.AppError) {
	nowUTC := now.UTC()
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var userID uuid.UUID
	err = tx.QueryRow(
		ctx,
		"UPDATE email_verification_tokens SET used_at = $1 WHERE token_hash = $2 AND used_at IS NULL AND expires_at > $1 RETURNING user_id",
		nowUTC, tokenHash,
	).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}

	if _, err := tx.Exec(
		ctx,
		"UPDATE email_verification_tokens SET used_at = $1 WHERE user_id = $2 AND used_at IS NULL",
		nowUTC, userID,
	); err != nil {
		return nil, apperr.Internal(err.Error())
	}

	activated, err := scanUserRow(tx.QueryRow(
		ctx,
		"UPDATE users SET email_verified = TRUE, email_verified_at = COALESCE(email_verified_at, $1), updated_at = $1, version = version + 1 WHERE id = $2 RETURNING "+userSelectColumns,
		nowUTC, userID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return activated, nil
}

// DeleteExpiredUnverifiedUserByUsernameOrEmail removes expired unverified accounts older than cutoff
// matching either username or email (case-insensitive) to prevent username/email squatting.
func DeleteExpiredUnverifiedUserByUsernameOrEmail(ctx context.Context, q base.DBTX, username, email string, cutoff time.Time) (int64, *apperr.AppError) {
	normUser := strings.ToLower(strings.TrimSpace(username))
	normEmail := strings.ToLower(strings.TrimSpace(email))
	if normUser == "" && normEmail == "" {
		return 0, nil
	}
	tag, err := q.Exec(
		ctx,
		"DELETE FROM users WHERE email_verified = FALSE AND created_at < $3 "+
			"AND (($1 <> '' AND LOWER(username) = $1) OR ($2 <> '' AND LOWER(email) = $2))",
		normUser, normEmail, cutoff.UTC(),
	)
	if err != nil {
		return 0, apperr.Internal(err.Error())
	}
	return tag.RowsAffected(), nil
}
