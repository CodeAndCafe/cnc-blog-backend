package chat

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

func scanConversationRow(row pgx.Row) (*ChatConversationDoc, error) {
	var c ChatConversationDoc
	err := row.Scan(
		&c.ID,
		&c.Kind,
		&c.Title,
		&c.AvatarURL,
		&c.LastMessagePreview,
		&c.LastMessageSenderID,
		&c.LastMessageAt,
		&c.CreatedAt,
		&c.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	c.LastMessageAt = c.LastMessageAt.UTC()
	c.CreatedAt = c.CreatedAt.UTC()
	c.UpdatedAt = c.UpdatedAt.UTC()
	return &c, nil
}

// ToViewJSON builds a viewer-tailored JSON DTO (peerUser and title resolved for "direct" threads).
func (c *ChatConversationDoc) ToViewJSON(
	viewerUserID uuid.UUID,
	members []ChatParticipantJSON,
	unreadCount uint64,
) ChatConversationViewJSON {
	outMembers := make([]ChatParticipantJSON, len(members))
	for i := range members {
		m := members[i]
		m.Nickname = cloneStringPtr(m.Nickname)
		m.LastSeenAt = cloneStringPtr(m.LastSeenAt)
		m.OnlineClients = cloneNonNilStrings(m.OnlineClients)
		outMembers[i] = m
	}

	var peerUser *ChatUserDirectoryJSON
	if c.Kind == "direct" {
		for i := range members {
			m := &members[i]
			if m.ID != viewerUserID {
				peerUser = &ChatUserDirectoryJSON{
					ID:            m.ID,
					Username:      m.Username,
					FullName:      m.FullName,
					AvatarURL:     user.SanitizeImageURL(m.AvatarURL),
					IsOnline:      m.IsOnline,
					LastSeenAt:    cloneStringPtr(m.LastSeenAt),
					OnlineClients: cloneNonNilStrings(m.OnlineClients),
				}
				break
			}
		}
	}

	title := c.Title
	if c.Kind == "direct" && peerUser != nil {
		if strings.TrimSpace(peerUser.FullName) == "" {
			title = peerUser.Username
		} else {
			title = peerUser.FullName
		}
	}

	var avatarURL *string
	if c.Kind == "group" {
		sanitized := user.SanitizeImageURL(c.AvatarURL)
		if sanitized != "" {
			avatarURL = &sanitized
		}
	}

	return ChatConversationViewJSON{
		ID:                  c.ID,
		Kind:                c.Kind,
		Title:               title,
		AvatarURL:           avatarURL,
		PeerUser:            peerUser,
		Members:             outMembers,
		MemberCount:         len(outMembers),
		UnreadCount:         unreadCount,
		LastMessagePreview:  c.LastMessagePreview,
		LastMessageSenderID: cloneUUIDPtr(c.LastMessageSenderID),
		LastMessageAt:       base.FormatJSISO(c.LastMessageAt),
		CreatedAt:           base.FormatJSISO(c.CreatedAt),
		UpdatedAt:           base.FormatJSISO(c.UpdatedAt),
	}
}

// FindConversationByIDClient finds a single conversation by UUID id using an existing client.
func FindConversationByIDClient(ctx context.Context, q base.DBTX, id uuid.UUID) (*ChatConversationDoc, *apperr.AppError) {
	sql := "SELECT " + conversationSelectColumns + " FROM chat_conversations WHERE id = $1 LIMIT 1"
	doc, err := scanConversationRow(q.QueryRow(ctx, sql, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// FindConversationByID finds a single conversation by UUID id.
func FindConversationByID(ctx context.Context, q base.DBTX, id uuid.UUID) (*ChatConversationDoc, *apperr.AppError) {
	return FindConversationByIDClient(ctx, q, id)
}

// ListConversationsForUserClient lists up to limit conversations (clamped to [1, 100]) for userID
// sorted newest-activity-first, returning each conversation alongside its unread count.
func ListConversationsForUserClient(
	ctx context.Context,
	q base.DBTX,
	userID uuid.UUID,
	limit int64,
) ([]ConversationWithUnread, *apperr.AppError) {
	clampedLimit := clampInt64(limit, 1, 100)
	rows, err := q.Query(
		ctx,
		"SELECT c.id, c.kind, c.title, c.avatar_url, c.last_message_preview, c.last_message_sender_id, "+
			"c.last_message_at, c.created_at, c.updated_at, "+
			"( "+
			"SELECT COUNT(*)::BIGINT "+
			"FROM chat_messages msg "+
			"WHERE msg.conversation_id = c.id "+
			"AND msg.created_at > my_m.last_read_at "+
			"AND msg.sender_id <> $1 "+
			") AS unread_count "+
			"FROM chat_conversations c "+
			"JOIN chat_members my_m "+
			"ON my_m.conversation_id = c.id AND my_m.user_id = $1 "+
			"ORDER BY c.last_message_at DESC, c.id DESC "+
			"LIMIT $2",
		userID,
		clampedLimit,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	results := []ConversationWithUnread{}
	for rows.Next() {
		var (
			doc       ChatConversationDoc
			unreadI64 int64
		)
		if err := rows.Scan(
			&doc.ID,
			&doc.Kind,
			&doc.Title,
			&doc.AvatarURL,
			&doc.LastMessagePreview,
			&doc.LastMessageSenderID,
			&doc.LastMessageAt,
			&doc.CreatedAt,
			&doc.UpdatedAt,
			&unreadI64,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		doc.LastMessageAt = doc.LastMessageAt.UTC()
		doc.CreatedAt = doc.CreatedAt.UTC()
		doc.UpdatedAt = doc.UpdatedAt.UTC()
		results = append(results, ConversationWithUnread{
			Conversation: doc,
			UnreadCount:  i64ToU64Clamped(unreadI64),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return results, nil
}

// ListConversationsForUser lists up to limit conversations for userID sorted newest-activity-first.
func ListConversationsForUser(
	ctx context.Context,
	q base.DBTX,
	userID uuid.UUID,
	limit int64,
) ([]ConversationWithUnread, *apperr.AppError) {
	return ListConversationsForUserClient(ctx, q, userID, limit)
}

// CountTotalUnreadClient counts total unread messages across ALL conversations for userID.
func CountTotalUnreadClient(ctx context.Context, q base.DBTX, userID uuid.UUID) (uint64, *apperr.AppError) {
	var count int64
	err := q.QueryRow(
		ctx,
		"SELECT COUNT(msg.id)::BIGINT "+
			"FROM chat_members m "+
			"JOIN chat_messages msg "+
			"ON msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			"WHERE m.user_id = $1",
		userID,
	).Scan(&count)
	if err != nil {
		return 0, apperr.Internal(err.Error())
	}
	return i64ToU64Clamped(count), nil
}

// CountTotalUnread counts total unread messages across ALL conversations for userID.
func CountTotalUnread(ctx context.Context, q base.DBTX, userID uuid.UUID) (uint64, *apperr.AppError) {
	return CountTotalUnreadClient(ctx, q, userID)
}

// CountTotalUnreadForUsersClient batch-computes total unread messages across all conversations for userIDs.
func CountTotalUnreadForUsersClient(
	ctx context.Context,
	q base.DBTX,
	userIDs []uuid.UUID,
) (map[uuid.UUID]uint64, *apperr.AppError) {
	counts := make(map[uuid.UUID]uint64)
	if len(userIDs) == 0 {
		return counts, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT m.user_id, COUNT(msg.id)::BIGINT AS unread_count "+
			"FROM chat_members m "+
			"JOIN chat_messages msg "+
			"ON msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			"WHERE m.user_id = ANY($1) "+
			"GROUP BY m.user_id",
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
		if err := rows.Scan(&uid, &cnt); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		counts[uid] = i64ToU64Clamped(cnt)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return counts, nil
}

// CountTotalUnreadForUsers batch-computes total unread messages across all conversations for userIDs.
func CountTotalUnreadForUsers(
	ctx context.Context,
	q base.DBTX,
	userIDs []uuid.UUID,
) (map[uuid.UUID]uint64, *apperr.AppError) {
	return CountTotalUnreadForUsersClient(ctx, q, userIDs)
}

// CountConvAndTotalUnreadForUsersClient batch-computes per-conversation and total unread counts
// for each user in userIDs in a single roundtrip.
func CountConvAndTotalUnreadForUsersClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	userIDs []uuid.UUID,
) (map[uuid.UUID]UnreadCounts, *apperr.AppError) {
	counts := make(map[uuid.UUID]UnreadCounts)
	if len(userIDs) == 0 {
		return counts, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT m.user_id, "+
			"COUNT(msg.id) FILTER (WHERE m.conversation_id = $1)::BIGINT AS conv_unread, "+
			"COUNT(msg.id)::BIGINT AS total_unread "+
			"FROM chat_members m "+
			"JOIN chat_messages msg "+
			"ON msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			"WHERE m.user_id = ANY($2) "+
			"GROUP BY m.user_id",
		conversationID,
		userIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			uid      uuid.UUID
			convCnt  int64
			totalCnt int64
		)
		if err := rows.Scan(&uid, &convCnt, &totalCnt); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		counts[uid] = UnreadCounts{
			Conversation: i64ToU64Clamped(convCnt),
			Total:        i64ToU64Clamped(totalCnt),
		}
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return counts, nil
}

// CountUnreadPerMemberClient computes unread message count within conversationID for each member.
func CountUnreadPerMemberClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
) (map[uuid.UUID]uint64, *apperr.AppError) {
	counts := make(map[uuid.UUID]uint64)
	rows, err := q.Query(
		ctx,
		"SELECT m.user_id, COUNT(msg.id)::BIGINT AS unread_count "+
			"FROM chat_members m "+
			"JOIN chat_messages msg "+
			"ON msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			"WHERE m.conversation_id = $1 "+
			"GROUP BY m.user_id",
		conversationID,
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
		if err := rows.Scan(&uid, &cnt); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		counts[uid] = i64ToU64Clamped(cnt)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return counts, nil
}

// CountUnreadPerMember computes unread message count within conversationID for each member.
func CountUnreadPerMember(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
) (map[uuid.UUID]uint64, *apperr.AppError) {
	return CountUnreadPerMemberClient(ctx, q, conversationID)
}

// FindOrCreateDirect atomically finds or creates the unique direct conversation between callerID and peerID.
// Returns (conversationID, createdNow, err).
func FindOrCreateDirect(
	ctx context.Context,
	db TxBeginner,
	callerID, peerID uuid.UUID,
) (uuid.UUID, bool, *apperr.AppError) {
	pairKey := DirectPairKey(callerID, peerID)
	candidateID := base.GenerateUUID()

	tx, err := db.Begin(ctx)
	if err != nil {
		return uuid.Nil, false, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var convID uuid.UUID
	err = tx.QueryRow(
		ctx,
		"INSERT INTO chat_conversations ( "+
			"id, kind, title, direct_pair_key, creator_id, last_message_preview, "+
			"last_message_at, created_at, updated_at "+
			") VALUES ( "+
			"$1, 'direct', '', $2, $3, '', "+
			"clock_timestamp(), clock_timestamp(), clock_timestamp() "+
			") "+
			"ON CONFLICT (direct_pair_key) WHERE direct_pair_key IS NOT NULL DO NOTHING "+
			"RETURNING id",
		candidateID,
		pairKey,
		callerID,
	).Scan(&convID)
	if err == nil {
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) "+
				"VALUES "+
				"($1, $2, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond'), "+
				"($1, $3, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond') "+
				"ON CONFLICT (conversation_id, user_id) DO NOTHING",
			convID,
			callerID,
			peerID,
		); err != nil {
			return uuid.Nil, false, apperr.Internal(err.Error())
		}
		if err := tx.Commit(ctx); err != nil {
			return uuid.Nil, false, apperr.Internal(err.Error())
		}
		return convID, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, apperr.Internal(err.Error())
	}

	err = tx.QueryRow(
		ctx,
		"SELECT id FROM chat_conversations WHERE direct_pair_key = $1 LIMIT 1",
		pairKey,
	).Scan(&convID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, apperr.Internal("Direct conversation lookup failed after unique conflict")
	}
	if err != nil {
		return uuid.Nil, false, apperr.Internal(err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, false, apperr.Internal(err.Error())
	}
	return convID, false, nil
}

// CreateGroup atomically creates a new group conversation with creatorID ("admin") and otherMemberIDs ("member").
func CreateGroup(
	ctx context.Context,
	db TxBeginner,
	creatorID uuid.UUID,
	title string,
	otherMemberIDs []uuid.UUID,
) (uuid.UUID, *apperr.AppError) {
	convID := base.GenerateUUID()

	tx, err := db.Begin(ctx)
	if err != nil {
		return uuid.Nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(
		ctx,
		"INSERT INTO chat_conversations ( "+
			"id, kind, title, direct_pair_key, creator_id, last_message_preview, "+
			"last_message_at, created_at, updated_at "+
			") VALUES ( "+
			"$1, 'group', $2, NULL, $3, '', "+
			"clock_timestamp(), clock_timestamp(), clock_timestamp() "+
			")",
		convID,
		title,
		creatorID,
	); err != nil {
		return uuid.Nil, apperr.Internal(err.Error())
	}

	if _, err := tx.Exec(
		ctx,
		"INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) "+
			"VALUES ($1, $2, 'admin', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond') "+
			"ON CONFLICT (conversation_id, user_id) DO NOTHING",
		convID,
		creatorID,
	); err != nil {
		return uuid.Nil, apperr.Internal(err.Error())
	}

	for _, memberID := range otherMemberIDs {
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) "+
				"VALUES ($1, $2, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond') "+
				"ON CONFLICT (conversation_id, user_id) DO NOTHING",
			convID,
			memberID,
		); err != nil {
			return uuid.Nil, apperr.Internal(err.Error())
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, apperr.Internal(err.Error())
	}
	return convID, nil
}

// UpdateGroupAvatarClient updates a group conversation's avatar_url (use "" to clear) and bumps
// updated_at = NOW(). Returns (nil, nil) if the conversation does not exist or is not a "group".
func UpdateGroupAvatarClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	avatarURL string,
) (*ChatConversationDoc, *apperr.AppError) {
	sql := "UPDATE chat_conversations " +
		"SET avatar_url = $2, updated_at = NOW() " +
		"WHERE id = $1 AND kind = 'group' " +
		"RETURNING " + conversationSelectColumns
	doc, err := scanConversationRow(q.QueryRow(ctx, sql, conversationID, avatarURL))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// ClearGroupAvatarClient clears a group conversation's avatar_url (sets it to "") and bumps updated_at = NOW().
// Returns (nil, nil) if the conversation does not exist or is not a "group".
func ClearGroupAvatarClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
) (*ChatConversationDoc, *apperr.AppError) {
	return UpdateGroupAvatarClient(ctx, q, conversationID, "")
}

// MarkReadClient marks all messages in conversationID as read for userID and returns the new last_read_at.
func MarkReadClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, userID uuid.UUID,
) (*time.Time, *apperr.AppError) {
	var lastReadAt time.Time
	err := q.QueryRow(
		ctx,
		"UPDATE chat_members "+
			"SET last_read_at = GREATEST( "+
			"clock_timestamp(), "+
			"COALESCE( "+
			"(SELECT MAX(created_at) FROM chat_messages WHERE conversation_id = $1), "+
			"clock_timestamp() "+
			") "+
			") "+
			"WHERE conversation_id = $1 AND user_id = $2 "+
			"RETURNING last_read_at",
		conversationID,
		userID,
	).Scan(&lastReadAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	utc := lastReadAt.UTC()
	return &utc, nil
}

// MarkRead marks all messages in conversationID as read for userID and returns the new last_read_at.
func MarkRead(
	ctx context.Context,
	q base.DBTX,
	conversationID, userID uuid.UUID,
) (*time.Time, *apperr.AppError) {
	return MarkReadClient(ctx, q, conversationID, userID)
}
