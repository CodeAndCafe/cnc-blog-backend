// Package user provides the PostgreSQL users table model and parameterized query helpers
// ported from rust/app/src/units/util/models/user.rs.
package user

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

const userSelectColumns = "id, username, email, password, full_name, date_of_birth, " +
	"avatar_image_url, auth_provider, auth_provider_id, is_sso_user, email_verified, email_verified_at, last_seen_at, created_at, updated_at, version"

// userDirectorySelectColumns omits sensitive password hashes and unused auth columns for directory search.
const userDirectorySelectColumns = "id, username, full_name, avatar_image_url, email_verified, last_seen_at, created_at, updated_at"

const maxImageURLChars = 2048

func truncateRunes(s string, maxChars int) string {
	count := 0
	for i := range s {
		if count == maxChars {
			return s[:i]
		}
		count++
	}
	return s
}

// SanitizeImageURL allows ONLY https://, http://, or single leading '/' relative paths
// (rejecting //, /\, mailto:, tel:, javascript:, data:, control characters, and missing hosts).
func SanitizeImageURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return ""
		}
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		parsed, err := url.Parse(trimmed)
		if err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Hostname() != "" {
			return truncateRunes(trimmed, maxImageURLChars)
		}
		return ""
	}
	if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") && !strings.HasPrefix(trimmed, `/\`) {
		return truncateRunes(trimmed, maxImageURLChars)
	}
	return ""
}

// EscapeLikePattern escapes SQL LIKE/ILIKE wildcard characters (\, %, _).
func EscapeLikePattern(raw string) string {
	var out strings.Builder
	out.Grow(len(raw))
	for _, ch := range raw {
		if ch == '\\' || ch == '%' || ch == '_' {
			out.WriteByte('\\')
		}
		out.WriteRune(ch)
	}
	return out.String()
}

// UserDoc is a persistent users record backed by native PostgreSQL UUID.
type UserDoc struct {
	ID              uuid.UUID  `json:"id"`
	Username        string     `json:"username"`
	Email           string     `json:"email"`
	Password        *string    `json:"password,omitempty"`
	FullName        string     `json:"fullName"`
	DateOfBirth     *string    `json:"dateOfBirth,omitempty"`
	AvatarImageURL  *string    `json:"avatarImageUrl,omitempty"`
	AuthProvider    *string    `json:"authProvider"`
	AuthProviderID  *string    `json:"authProviderId,omitempty"`
	IsSSOUser       bool       `json:"isSSOUser"`
	EmailVerified   bool       `json:"emailVerified"`
	EmailVerifiedAt *time.Time `json:"emailVerifiedAt,omitempty"`
	LastSeenAt      *time.Time `json:"lastSeenAt,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
	Version         int32      `json:"__v"`
}

func scanUserRow(row pgx.Row) (*UserDoc, error) {
	var u UserDoc
	err := row.Scan(
		&u.ID,
		&u.Username,
		&u.Email,
		&u.Password,
		&u.FullName,
		&u.DateOfBirth,
		&u.AvatarImageURL,
		&u.AuthProvider,
		&u.AuthProviderID,
		&u.IsSSOUser,
		&u.EmailVerified,
		&u.EmailVerifiedAt,
		&u.LastSeenAt,
		&u.CreatedAt,
		&u.UpdatedAt,
		&u.Version,
	)
	if err != nil {
		return nil, err
	}
	u.CreatedAt = u.CreatedAt.UTC()
	u.UpdatedAt = u.UpdatedAt.UTC()
	if u.EmailVerifiedAt != nil {
		utc := u.EmailVerifiedAt.UTC()
		u.EmailVerifiedAt = &utc
	}
	if u.LastSeenAt != nil {
		utc := u.LastSeenAt.UTC()
		u.LastSeenAt = &utc
	}
	return &u, nil
}

func queryOptUser(ctx context.Context, q base.DBTX, sql string, args ...any) (*UserDoc, *apperr.AppError) {
	u, err := scanUserRow(q.QueryRow(ctx, sql, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return u, nil
}

func queryUsers(ctx context.Context, q base.DBTX, sql string, args ...any) ([]UserDoc, *apperr.AppError) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []UserDoc{}
	for rows.Next() {
		u, err := scanUserRow(rows)
		if err != nil {
			return nil, apperr.Internal(err.Error())
		}
		out = append(out, *u)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// FindByIDClient finds a user by UUID id using an existing pool, connection, or transaction.
func FindByIDClient(ctx context.Context, q base.DBTX, id uuid.UUID) (*UserDoc, *apperr.AppError) {
	return queryOptUser(ctx, q, "SELECT "+userSelectColumns+" FROM users WHERE id = $1 LIMIT 1", id)
}

// FindByID finds a user by UUID id.
func FindByID(ctx context.Context, q base.DBTX, id uuid.UUID) (*UserDoc, *apperr.AppError) {
	return FindByIDClient(ctx, q, id)
}

// FindByIDs batch-loads users by UUID list (WHERE id = ANY($1)).
func FindByIDs(ctx context.Context, q base.DBTX, ids []uuid.UUID) ([]UserDoc, *apperr.AppError) {
	if len(ids) == 0 {
		return []UserDoc{}, nil
	}
	return queryUsers(ctx, q, "SELECT "+userSelectColumns+" FROM users WHERE id = ANY($1)", ids)
}

func scanDirectoryUserRow(row pgx.Row) (*UserDoc, error) {
	var u UserDoc
	err := row.Scan(
		&u.ID,
		&u.Username,
		&u.FullName,
		&u.AvatarImageURL,
		&u.EmailVerified,
		&u.LastSeenAt,
		&u.CreatedAt,
		&u.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	u.CreatedAt = u.CreatedAt.UTC()
	u.UpdatedAt = u.UpdatedAt.UTC()
	if u.LastSeenAt != nil {
		utc := u.LastSeenAt.UTC()
		u.LastSeenAt = &utc
	}
	return &u, nil
}

func queryDirectoryUsers(ctx context.Context, q base.DBTX, sql string, args ...any) ([]UserDoc, *apperr.AppError) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []UserDoc{}
	for rows.Next() {
		u, err := scanDirectoryUserRow(rows)
		if err != nil {
			return nil, apperr.Internal(err.Error())
		}
		out = append(out, *u)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// SearchDirectory searches the user directory for chat (excluding excludeUserID),
// matching username or full_name, with limit clamped to [1, 100].
// Omits bcrypt password hashes and uses partial trigram/directory indexes.
func SearchDirectory(ctx context.Context, q base.DBTX, excludeUserID uuid.UUID, query *string, limit int64) ([]UserDoc, *apperr.AppError) {
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	trimmed := ""
	if query != nil {
		trimmed = strings.TrimSpace(*query)
	}
	if trimmed != "" {
		escaped := EscapeLikePattern(trimmed)
		containsPattern := "%" + escaped + "%"
		prefixPattern := escaped + "%"
		sql := "SELECT " + userDirectorySelectColumns + " FROM users " +
			"WHERE id <> $1 " +
			"AND email_verified = TRUE " +
			`AND (username ILIKE $2 ESCAPE '\' OR full_name ILIKE $2 ESCAPE '\') ` +
			"ORDER BY (LOWER(username) = LOWER($3)) DESC, " +
			`(username ILIKE $4 ESCAPE '\') DESC, ` +
			"LOWER(CASE WHEN full_name <> '' THEN full_name ELSE username END) ASC, " +
			"username ASC " +
			"LIMIT $5"
		return queryDirectoryUsers(ctx, q, sql, excludeUserID, containsPattern, trimmed, prefixPattern, limit)
	}
	sql := "SELECT " + userDirectorySelectColumns + " FROM users " +
		"WHERE id <> $1 " +
		"AND email_verified = TRUE " +
		"ORDER BY LOWER(CASE WHEN full_name <> '' THEN full_name ELSE username END) ASC, " +
		"username ASC " +
		"LIMIT $2"
	return queryDirectoryUsers(ctx, q, sql, excludeUserID, limit)
}

// FindByUsername finds a user by exact username match.
func FindByUsername(ctx context.Context, q base.DBTX, username string) (*UserDoc, *apperr.AppError) {
	return queryOptUser(ctx, q, "SELECT "+userSelectColumns+" FROM users WHERE username = $1 LIMIT 1", username)
}

// FindByUsernameCaseInsensitive finds a user by username, preferring an exact-case match first.
func FindByUsernameCaseInsensitive(ctx context.Context, q base.DBTX, username string) (*UserDoc, *apperr.AppError) {
	sql := "SELECT " + userSelectColumns + " FROM users " +
		"WHERE LOWER(username) = LOWER($1) " +
		"ORDER BY (username = $1) DESC LIMIT 1"
	return queryOptUser(ctx, q, sql, username)
}

// FindByUsernamesCaseInsensitive finds all users whose LOWER(username) matches any entry in usernames.
func FindByUsernamesCaseInsensitive(ctx context.Context, q base.DBTX, usernames []string) ([]UserDoc, *apperr.AppError) {
	if len(usernames) == 0 {
		return []UserDoc{}, nil
	}
	lowered := make([]string, 0, len(usernames))
	for _, u := range usernames {
		t := strings.ToLower(strings.TrimSpace(u))
		if t != "" {
			lowered = append(lowered, t)
		}
	}
	if len(lowered) == 0 {
		return []UserDoc{}, nil
	}
	sql := "SELECT " + userSelectColumns + " FROM users WHERE LOWER(username) = ANY($1)"
	return queryUsers(ctx, q, sql, lowered)
}

// FindByEmail finds a user by exact email.
func FindByEmail(ctx context.Context, q base.DBTX, email string) (*UserDoc, *apperr.AppError) {
	return queryOptUser(ctx, q, "SELECT "+userSelectColumns+" FROM users WHERE email = $1 LIMIT 1", email)
}

// FindByEmailCaseInsensitive finds a user by email, preferring an exact-case match first.
func FindByEmailCaseInsensitive(ctx context.Context, q base.DBTX, email string) (*UserDoc, *apperr.AppError) {
	sql := "SELECT " + userSelectColumns + " FROM users " +
		"WHERE LOWER(email) = LOWER($1) " +
		"ORDER BY (email = $1) DESC LIMIT 1"
	return queryOptUser(ctx, q, sql, email)
}

// Insert inserts a new user record into PostgreSQL users.
func (u *UserDoc) Insert(ctx context.Context, q base.DBTX) *apperr.AppError {
	_, err := q.Exec(
		ctx,
		"INSERT INTO users ( "+
			"id, username, email, password, full_name, date_of_birth, "+
			"avatar_image_url, auth_provider, auth_provider_id, is_sso_user, "+
			"email_verified, email_verified_at, "+
			"created_at, updated_at, version "+
			") VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)",
		u.ID,
		u.Username,
		u.Email,
		u.Password,
		u.FullName,
		u.DateOfBirth,
		u.AvatarImageURL,
		u.AuthProvider,
		u.AuthProviderID,
		u.IsSSOUser,
		u.EmailVerified,
		u.EmailVerifiedAt,
		u.CreatedAt,
		u.UpdatedAt,
		u.Version,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return apperr.StatusMessage(409, "Email is already registered!")
		}
		return apperr.Internal(err.Error())
	}
	return nil
}

// DeleteUnverifiedByID deletes an unverified user record (used for fail-closed rollback on email delivery failure).
func DeleteUnverifiedByID(ctx context.Context, q base.DBTX, id uuid.UUID) *apperr.AppError {
	if _, err := q.Exec(ctx, "DELETE FROM users WHERE id = $1 AND email_verified = FALSE", id); err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// SSOProviderLink pairs auth_provider and auth_provider_id when updating an SSO login.
type SSOProviderLink struct {
	Provider   string
	ProviderID string
}

// UpdateSSOLogin updates full_name (and optionally SSO provider link) during OIDC login.
func UpdateSSOLogin(ctx context.Context, q base.DBTX, id uuid.UUID, fullName string, setProvider *SSOProviderLink) *apperr.AppError {
	var err error
	if setProvider != nil {
		_, err = q.Exec(
			ctx,
			"UPDATE users SET full_name = $1, auth_provider = $2, auth_provider_id = $3, updated_at = NOW() WHERE id = $4",
			fullName, setProvider.Provider, setProvider.ProviderID, id,
		)
	} else {
		_, err = q.Exec(
			ctx,
			"UPDATE users SET full_name = $1, updated_at = NOW() WHERE id = $2",
			fullName, id,
		)
	}
	if err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// UpgradeUnverifiedUserToSSO links an unverified local account to a verified SSO identity,
// clearing any unverified local password and invalidating pending verification/reset tokens
// to prevent pre-account-takeover attacks.
func UpgradeUnverifiedUserToSSO(ctx context.Context, db TxDB, id uuid.UUID, fullName, provider, providerID string) *apperr.AppError {
	tx, err := db.Begin(ctx)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	now := time.Now().UTC()
	if _, err := tx.Exec(
		ctx,
		"UPDATE users SET full_name = $1, auth_provider = $2, auth_provider_id = $3, is_sso_user = TRUE, password = NULL, email_verified = TRUE, email_verified_at = COALESCE(email_verified_at, $4), updated_at = $4, version = version + 1 WHERE id = $5",
		fullName, provider, providerID, now, id,
	); err != nil {
		return apperr.Internal(err.Error())
	}
	if _, err := tx.Exec(
		ctx,
		"UPDATE email_verification_tokens SET used_at = $1 WHERE user_id = $2 AND used_at IS NULL",
		now, id,
	); err != nil {
		return apperr.Internal(err.Error())
	}
	if _, err := tx.Exec(
		ctx,
		"UPDATE password_reset_tokens SET used_at = $1 WHERE user_id = $2 AND used_at IS NULL",
		now, id,
	); err != nil {
		return apperr.Internal(err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// UpdateProfileSyncClient syncs optional full_name and/or avatar_image_url updates back to users
// and propagates changed values to denormalized snapshots across comments, notifications,
// interviews, and chat_messages in 1 batched writable CTE using sender_id/user_id/actor_user_id
// indexes. No-op saves (when neither full_name nor avatar_image_url changed) skip all 4 table updates.
func UpdateProfileSyncClient(ctx context.Context, q base.DBTX, id uuid.UUID, fullName, avatarURL *string) *apperr.AppError {
	var (
		nameChanged   bool
		avatarChanged bool
		err           error
	)
	switch {
	case fullName != nil && avatarURL != nil:
		err = q.QueryRow(
			ctx,
			"WITH prev AS (SELECT full_name, avatar_image_url FROM users WHERE id = $3 FOR UPDATE), "+
				"upd AS (UPDATE users SET full_name = $1, avatar_image_url = $2, updated_at = NOW() WHERE id = $3 RETURNING id) "+
				"SELECT (prev.full_name IS DISTINCT FROM $1), (prev.avatar_image_url IS DISTINCT FROM $2) "+
				"FROM prev JOIN upd ON upd.id = $3",
			*fullName, *avatarURL, id,
		).Scan(&nameChanged, &avatarChanged)
	case fullName != nil:
		err = q.QueryRow(
			ctx,
			"WITH prev AS (SELECT full_name FROM users WHERE id = $2 FOR UPDATE), "+
				"upd AS (UPDATE users SET full_name = $1, updated_at = NOW() WHERE id = $2 RETURNING id) "+
				"SELECT (prev.full_name IS DISTINCT FROM $1), FALSE "+
				"FROM prev JOIN upd ON upd.id = $2",
			*fullName, id,
		).Scan(&nameChanged, &avatarChanged)
	case avatarURL != nil:
		err = q.QueryRow(
			ctx,
			"WITH prev AS (SELECT avatar_image_url FROM users WHERE id = $2 FOR UPDATE), "+
				"upd AS (UPDATE users SET avatar_image_url = $1, updated_at = NOW() WHERE id = $2 RETURNING id) "+
				"SELECT FALSE, (prev.avatar_image_url IS DISTINCT FROM $1) "+
				"FROM prev JOIN upd ON upd.id = $2",
			*avatarURL, id,
		).Scan(&nameChanged, &avatarChanged)
	default:
		_, err = q.Exec(ctx, "UPDATE users SET updated_at = NOW() WHERE id = $1", id)
		if err != nil {
			return apperr.Internal(err.Error())
		}
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return apperr.Internal(err.Error())
	}
	if !nameChanged && !avatarChanged {
		return nil
	}

	switch {
	case nameChanged && avatarChanged:
		_, err = q.Exec(
			ctx,
			"WITH u_msg AS ( "+
				"UPDATE chat_messages SET sender_full_name = $1, sender_avatar_url = $2 "+
				"WHERE sender_id = $3 AND (sender_full_name IS DISTINCT FROM $1 OR sender_avatar_url IS DISTINCT FROM $2) "+
				"), u_cmt AS ( "+
				"UPDATE comments SET author_full_name = $1, author_avatar_url = $2 "+
				"WHERE user_id = $3 AND (author_full_name IS DISTINCT FROM $1 OR author_avatar_url IS DISTINCT FROM $2) "+
				"), u_notif AS ( "+
				"UPDATE notifications SET actor_full_name = $1, actor_avatar_url = $2 "+
				"WHERE actor_user_id = $3 AND (actor_full_name IS DISTINCT FROM $1 OR actor_avatar_url IS DISTINCT FROM $2) "+
				") "+
				"UPDATE interviews SET author_full_name = $1, author_avatar_url = $2 "+
				"WHERE user_id = $3 AND (author_full_name IS DISTINCT FROM $1 OR author_avatar_url IS DISTINCT FROM $2)",
			*fullName, *avatarURL, id,
		)
	case nameChanged:
		_, err = q.Exec(
			ctx,
			"WITH u_msg AS ( "+
				"UPDATE chat_messages SET sender_full_name = $1 "+
				"WHERE sender_id = $2 AND sender_full_name IS DISTINCT FROM $1 "+
				"), u_cmt AS ( "+
				"UPDATE comments SET author_full_name = $1 "+
				"WHERE user_id = $2 AND author_full_name IS DISTINCT FROM $1 "+
				"), u_notif AS ( "+
				"UPDATE notifications SET actor_full_name = $1 "+
				"WHERE actor_user_id = $2 AND actor_full_name IS DISTINCT FROM $1 "+
				") "+
				"UPDATE interviews SET author_full_name = $1 "+
				"WHERE user_id = $2 AND author_full_name IS DISTINCT FROM $1",
			*fullName, id,
		)
	case avatarChanged:
		_, err = q.Exec(
			ctx,
			"WITH u_msg AS ( "+
				"UPDATE chat_messages SET sender_avatar_url = $1 "+
				"WHERE sender_id = $2 AND sender_avatar_url IS DISTINCT FROM $1 "+
				"), u_cmt AS ( "+
				"UPDATE comments SET author_avatar_url = $1 "+
				"WHERE user_id = $2 AND author_avatar_url IS DISTINCT FROM $1 "+
				"), u_notif AS ( "+
				"UPDATE notifications SET actor_avatar_url = $1 "+
				"WHERE actor_user_id = $2 AND actor_avatar_url IS DISTINCT FROM $1 "+
				") "+
				"UPDATE interviews SET author_avatar_url = $1 "+
				"WHERE user_id = $2 AND author_avatar_url IS DISTINCT FROM $1",
			*avatarURL, id,
		)
	}
	if err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// UpdateProfileSync is an alias of UpdateProfileSyncClient.
func UpdateProfileSync(ctx context.Context, q base.DBTX, id uuid.UUID, fullName, avatarURL *string) *apperr.AppError {
	return UpdateProfileSyncClient(ctx, q, id, fullName, avatarURL)
}

// TouchLastSeenAtClient sets users.last_seen_at = NOW() for a single user and returns the persisted timestamp.
func TouchLastSeenAtClient(ctx context.Context, q base.DBTX, userID uuid.UUID) (*time.Time, *apperr.AppError) {
	var ts *time.Time
	err := q.QueryRow(
		ctx,
		"UPDATE users SET last_seen_at = NOW() WHERE id = $1 RETURNING last_seen_at",
		userID,
	).Scan(&ts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	if ts != nil {
		utc := ts.UTC()
		return &utc, nil
	}
	return nil, nil
}

// TouchLastSeenAt is an alias of TouchLastSeenAtClient.
func TouchLastSeenAt(ctx context.Context, q base.DBTX, userID uuid.UUID) (*time.Time, *apperr.AppError) {
	return TouchLastSeenAtClient(ctx, q, userID)
}

// TouchLastSeenAtBatchClient batch-updates users.last_seen_at = NOW() for multiple users.
func TouchLastSeenAtBatchClient(ctx context.Context, q base.DBTX, userIDs []uuid.UUID) (map[uuid.UUID]time.Time, *apperr.AppError) {
	if len(userIDs) == 0 {
		return map[uuid.UUID]time.Time{}, nil
	}
	rows, err := q.Query(
		ctx,
		"UPDATE users SET last_seen_at = NOW() WHERE id = ANY($1) RETURNING id, last_seen_at",
		userIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	updated := make(map[uuid.UUID]time.Time)
	for rows.Next() {
		var id uuid.UUID
		var ts *time.Time
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if ts != nil {
			updated[id] = ts.UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return updated, nil
}

// FindLastSeenAt fetches users.last_seen_at for a single user.
func FindLastSeenAt(ctx context.Context, q base.DBTX, userID uuid.UUID) (*time.Time, *apperr.AppError) {
	var ts *time.Time
	err := q.QueryRow(ctx, "SELECT last_seen_at FROM users WHERE id = $1 LIMIT 1", userID).Scan(&ts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	if ts != nil {
		utc := ts.UTC()
		return &utc, nil
	}
	return nil, nil
}

// ListLastSeenAtClient batch-fetches users.last_seen_at for a slice of user UUIDs.
func ListLastSeenAtClient(ctx context.Context, q base.DBTX, userIDs []uuid.UUID) (map[uuid.UUID]*time.Time, *apperr.AppError) {
	if len(userIDs) == 0 {
		return map[uuid.UUID]*time.Time{}, nil
	}
	rows, err := q.Query(ctx, "SELECT id, last_seen_at FROM users WHERE id = ANY($1)", userIDs)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := make(map[uuid.UUID]*time.Time)
	for rows.Next() {
		var id uuid.UUID
		var ts *time.Time
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if ts != nil {
			utc := ts.UTC()
			out[id] = &utc
		} else {
			out[id] = nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}
