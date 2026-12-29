package cv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
)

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
