// Package notification implements the PostgreSQL notifications table model, preview formatting,
// and parameterized query helpers ported from rust/app/src/units/util/models/notification.rs.
package notification

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
)

const MaxPreviewChars = 140

const notificationSelectColumnsJoined = "n.id, n.recipient_user_id, n.actor_user_id, " +
	"COALESCE(NULLIF(BTRIM(u.username), ''), n.actor_username), " +
	"COALESCE(NULLIF(BTRIM(u.full_name), ''), n.actor_full_name), " +
	"COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), n.actor_avatar_url), " +
	"n.kind, n.post_id, n.post_slug, n.post_title, n.comment_id, " +
	"n.preview, n.is_read, n.created_at"

// NotificationDoc is a persistent row inside the PostgreSQL notifications table.
type NotificationDoc struct {
	ID              uuid.UUID
	RecipientUserID uuid.UUID
	ActorUserID     uuid.UUID
	ActorUsername   string
	ActorFullName   string
	ActorAvatarURL  string
	Kind            string
	PostID          uuid.UUID
	PostSlug        string
	PostTitle       string
	CommentID       uuid.UUID
	Preview         string
	IsRead          bool
	CreatedAt       time.Time
}

// NotificationActorView is actor metadata rendered inside notification cards and toasts.
type NotificationActorView struct {
	ID        uuid.UUID `json:"id"`
	Username  string    `json:"username"`
	FullName  string    `json:"fullName"`
	AvatarURL string    `json:"avatarUrl"`
}

// NotificationViewJSON is the JSON DTO for a single notification (INotificationItem).
type NotificationViewJSON struct {
	ID        uuid.UUID             `json:"id"`
	Kind      string                `json:"kind"`
	Actor     NotificationActorView `json:"actor"`
	PostID    uuid.UUID             `json:"postId"`
	PostSlug  string                `json:"postSlug"`
	PostTitle string                `json:"postTitle"`
	CommentID uuid.UUID             `json:"commentId"`
	Preview   string                `json:"preview"`
	IsRead    bool                  `json:"isRead"`
	CreatedAt string                `json:"createdAt"`
}

// MakeNotificationPreview collapses whitespace and truncates a comment excerpt to at most 140 Unicode chars
// (appending '…' when truncated).
func MakeNotificationPreview(content string) string {
	collapsed := strings.Join(strings.Fields(content), " ")
	count := 0
	for i := range collapsed {
		if count == MaxPreviewChars {
			return collapsed[:i] + "…"
		}
		count++
	}
	return collapsed
}

// ToViewJSON builds the REST / SSE JSON DTO for this notification.
func (d *NotificationDoc) ToViewJSON() NotificationViewJSON {
	displayName := d.ActorFullName
	if strings.TrimSpace(displayName) == "" {
		displayName = d.ActorUsername
	}
	return NotificationViewJSON{
		ID:   d.ID,
		Kind: d.Kind,
		Actor: NotificationActorView{
			ID:        d.ActorUserID,
			Username:  d.ActorUsername,
			FullName:  displayName,
			AvatarURL: user.SanitizeImageURL(d.ActorAvatarURL),
		},
		PostID:    d.PostID,
		PostSlug:  d.PostSlug,
		PostTitle: d.PostTitle,
		CommentID: d.CommentID,
		Preview:   d.Preview,
		IsRead:    d.IsRead,
		CreatedAt: base.FormatJSISO(d.CreatedAt),
	}
}

func scanNotificationRow(row pgx.Row) (*NotificationDoc, error) {
	var d NotificationDoc
	err := row.Scan(
		&d.ID,
		&d.RecipientUserID,
		&d.ActorUserID,
		&d.ActorUsername,
		&d.ActorFullName,
		&d.ActorAvatarURL,
		&d.Kind,
		&d.PostID,
		&d.PostSlug,
		&d.PostTitle,
		&d.CommentID,
		&d.Preview,
		&d.IsRead,
		&d.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	d.CreatedAt = d.CreatedAt.UTC()
	return &d, nil
}

// Insert inserts a new notification record into PostgreSQL notifications.
func (d *NotificationDoc) Insert(ctx context.Context, q base.DBTX) *apperr.AppError {
	_, err := q.Exec(
		ctx,
		"INSERT INTO notifications ( "+
			"id, recipient_user_id, actor_user_id, actor_username, actor_full_name, "+
			"actor_avatar_url, kind, post_id, post_slug, post_title, comment_id, "+
			"preview, is_read, created_at "+
			") VALUES ( "+
			"$1, $2, $3, $4, $5, "+
			"$6, $7, $8, $9, $10, $11, "+
			"$12, $13, $14 "+
			")",
		d.ID, d.RecipientUserID, d.ActorUserID, d.ActorUsername, d.ActorFullName,
		d.ActorAvatarURL, d.Kind, d.PostID, d.PostSlug, d.PostTitle, d.CommentID,
		d.Preview, d.IsRead, d.CreatedAt,
	)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// InsertBatch bulk-inserts multiple notification rows in 1 roundtrip using unnest().
func InsertBatch(ctx context.Context, q base.DBTX, docs []NotificationDoc) *apperr.AppError {
	if len(docs) == 0 {
		return nil
	}
	if len(docs) == 1 {
		return docs[0].Insert(ctx, q)
	}
	n := len(docs)
	ids := make([]uuid.UUID, n)
	recipientIDs := make([]uuid.UUID, n)
	actorIDs := make([]uuid.UUID, n)
	actorUsernames := make([]string, n)
	actorFullNames := make([]string, n)
	actorAvatars := make([]string, n)
	kinds := make([]string, n)
	postIDs := make([]uuid.UUID, n)
	postSlugs := make([]string, n)
	postTitles := make([]string, n)
	commentIDs := make([]uuid.UUID, n)
	previews := make([]string, n)
	isReads := make([]bool, n)
	createdAts := make([]time.Time, n)
	for i := range docs {
		d := &docs[i]
		ids[i] = d.ID
		recipientIDs[i] = d.RecipientUserID
		actorIDs[i] = d.ActorUserID
		actorUsernames[i] = d.ActorUsername
		actorFullNames[i] = d.ActorFullName
		actorAvatars[i] = d.ActorAvatarURL
		kinds[i] = d.Kind
		postIDs[i] = d.PostID
		postSlugs[i] = d.PostSlug
		postTitles[i] = d.PostTitle
		commentIDs[i] = d.CommentID
		previews[i] = d.Preview
		isReads[i] = d.IsRead
		createdAts[i] = d.CreatedAt
	}
	_, err := q.Exec(
		ctx,
		"INSERT INTO notifications ( "+
			"id, recipient_user_id, actor_user_id, actor_username, actor_full_name, "+
			"actor_avatar_url, kind, post_id, post_slug, post_title, comment_id, "+
			"preview, is_read, created_at "+
			") "+
			"SELECT * FROM unnest( "+
			"$1::uuid[], $2::uuid[], $3::uuid[], $4::text[], $5::text[], "+
			"$6::text[], $7::text[], $8::uuid[], $9::text[], $10::text[], $11::uuid[], "+
			"$12::text[], $13::bool[], $14::timestamptz[] "+
			")",
		ids, recipientIDs, actorIDs, actorUsernames, actorFullNames,
		actorAvatars, kinds, postIDs, postSlugs, postTitles, commentIDs,
		previews, isReads, createdAts,
	)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// ListForRecipient lists up to limit newest notifications for userID (created_at DESC, id DESC).
// Wraps LIMIT in a CTE before LEFT JOIN users so PostgreSQL avoids hashing the entire users table.
func ListForRecipient(ctx context.Context, q base.DBTX, userID uuid.UUID, limit int64) ([]NotificationDoc, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"WITH page AS ( "+
			"SELECT id, recipient_user_id, actor_user_id, actor_username, actor_full_name, "+
			"actor_avatar_url, kind, post_id, post_slug, post_title, comment_id, "+
			"preview, is_read, created_at "+
			"FROM notifications "+
			"WHERE recipient_user_id = $1 "+
			"ORDER BY created_at DESC, id DESC "+
			"LIMIT $2 "+
			") "+
			"SELECT "+notificationSelectColumnsJoined+" "+
			"FROM page n "+
			"LEFT JOIN users u ON u.id = n.actor_user_id "+
			"ORDER BY n.created_at DESC, n.id DESC",
		userID, limit,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []NotificationDoc{}
	for rows.Next() {
		d, scanErr := scanNotificationRow(rows)
		if scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// CountUnreadForUsers batch-counts unread notifications for userIDs in 1 query.
func CountUnreadForUsers(ctx context.Context, q base.DBTX, userIDs []uuid.UUID) (map[uuid.UUID]uint64, *apperr.AppError) {
	out := make(map[uuid.UUID]uint64, len(userIDs))
	if len(userIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT recipient_user_id, COUNT(*)::BIGINT "+
			"FROM notifications "+
			"WHERE recipient_user_id = ANY($1) AND is_read = FALSE "+
			"GROUP BY recipient_user_id",
		userIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			uid uuid.UUID
			cnt int64
		)
		if scanErr := rows.Scan(&uid, &cnt); scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		if cnt > 0 {
			out[uid] = uint64(cnt)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// CountUnread counts unread notifications for userID.
func CountUnread(ctx context.Context, q base.DBTX, userID uuid.UUID) (uint64, *apperr.AppError) {
	var count int64
	if err := q.QueryRow(
		ctx,
		"SELECT COUNT(*) FROM notifications WHERE recipient_user_id = $1 AND is_read = FALSE",
		userID,
	).Scan(&count); err != nil {
		return 0, apperr.Internal(err.Error())
	}
	if count < 0 {
		return 0, nil
	}
	return uint64(count), nil
}

// HasUnreadLikeNotification checks whether an unread comment_like notification already exists
// for (recipient, actor, commentID).
func HasUnreadLikeNotification(ctx context.Context, q base.DBTX, recipient, actor, commentID uuid.UUID) (bool, *apperr.AppError) {
	var exists bool
	if err := q.QueryRow(
		ctx,
		"SELECT EXISTS ( "+
			"SELECT 1 FROM notifications "+
			"WHERE recipient_user_id = $1 AND actor_user_id = $2 AND comment_id = $3 "+
			"AND kind = 'comment_like' AND is_read = FALSE "+
			")",
		recipient, actor, commentID,
	).Scan(&exists); err != nil {
		return false, apperr.Internal(err.Error())
	}
	return exists, nil
}

// MarkRead marks a single notification as read (idempotent if already read). Returns true if owned & found.
func MarkRead(ctx context.Context, q base.DBTX, id, userID uuid.UUID) (bool, *apperr.AppError) {
	var returnedID uuid.UUID
	err := q.QueryRow(
		ctx,
		"UPDATE notifications SET is_read = TRUE WHERE id = $1 AND recipient_user_id = $2 RETURNING id",
		id, userID,
	).Scan(&returnedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, apperr.Internal(err.Error())
	}
	return true, nil
}

// MarkAllRead marks all unread notifications for userID as read and returns the updated row count.
func MarkAllRead(ctx context.Context, q base.DBTX, userID uuid.UUID) (int64, *apperr.AppError) {
	tag, err := q.Exec(
		ctx,
		"UPDATE notifications SET is_read = TRUE WHERE recipient_user_id = $1 AND is_read = FALSE",
		userID,
	)
	if err != nil {
		return 0, apperr.Internal(err.Error())
	}
	return tag.RowsAffected(), nil
}
