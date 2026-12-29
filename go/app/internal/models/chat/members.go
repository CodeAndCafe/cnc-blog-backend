package chat

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
)

// HydrateParticipants overlays live IsOnline, OnlineClients, and fresh LastSeenAt onto participant DTOs
// using batched snapshot retrieval when multiple users are hydrated.
func HydrateParticipants(hub *presence.PresenceHub, participants []ChatParticipantJSON) {
	if hub == nil || len(participants) == 0 {
		return
	}
	if len(participants) > 1 {
		ids := make([]uuid.UUID, len(participants))
		for i := range participants {
			ids[i] = participants[i].ID
		}
		snaps := hub.Snapshots(ids)
		nowISO := base.FormatJSISO(time.Now())
		for i := range participants {
			snap := snaps[participants[i].ID]
			participants[i].IsOnline = snap.IsOnline
			participants[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
			if snap.IsOnline {
				ts := nowISO
				participants[i].LastSeenAt = &ts
			}
		}
		return
	}
	hub.WithSnapshotReader(func(lookup func(uuid.UUID) presence.PresenceSnapshot, nowISO string) {
		for i := range participants {
			snap := lookup(participants[i].ID)
			participants[i].IsOnline = snap.IsOnline
			participants[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
			if snap.IsOnline {
				ts := nowISO
				participants[i].LastSeenAt = &ts
			}
		}
	})
}

// HydrateParticipantsMap overlays live presence onto every conversation member list in a batch map
// using a single batched snapshot lookup across all unique user IDs.
func HydrateParticipantsMap(hub *presence.PresenceHub, m map[uuid.UUID][]ChatParticipantJSON) {
	if hub == nil || len(m) == 0 {
		return
	}
	ids := make([]uuid.UUID, 0)
	for _, participants := range m {
		for i := range participants {
			ids = append(ids, participants[i].ID)
		}
	}
	if len(ids) > 1 {
		snaps := hub.Snapshots(ids)
		nowISO := base.FormatJSISO(time.Now())
		for _, participants := range m {
			for i := range participants {
				snap := snaps[participants[i].ID]
				participants[i].IsOnline = snap.IsOnline
				participants[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
				if snap.IsOnline {
					ts := nowISO
					participants[i].LastSeenAt = &ts
				}
			}
		}
		return
	}
	hub.WithSnapshotReader(func(lookup func(uuid.UUID) presence.PresenceSnapshot, nowISO string) {
		for _, participants := range m {
			for i := range participants {
				snap := lookup(participants[i].ID)
				participants[i].IsOnline = snap.IsOnline
				participants[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
				if snap.IsOnline {
					ts := nowISO
					participants[i].LastSeenAt = &ts
				}
			}
		}
	})
}

// HydrateDirectoryUsers overlays live IsOnline, OnlineClients, and fresh LastSeenAt onto user directory DTOs
// using batched snapshot retrieval when multiple users are hydrated.
func HydrateDirectoryUsers(hub *presence.PresenceHub, users []ChatUserDirectoryJSON) {
	if hub == nil || len(users) == 0 {
		return
	}
	if len(users) > 1 {
		ids := make([]uuid.UUID, len(users))
		for i := range users {
			ids[i] = users[i].ID
		}
		snaps := hub.Snapshots(ids)
		nowISO := base.FormatJSISO(time.Now())
		for i := range users {
			snap := snaps[users[i].ID]
			users[i].IsOnline = snap.IsOnline
			users[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
			if snap.IsOnline {
				ts := nowISO
				users[i].LastSeenAt = &ts
			}
		}
		return
	}
	hub.WithSnapshotReader(func(lookup func(uuid.UUID) presence.PresenceSnapshot, nowISO string) {
		for i := range users {
			snap := lookup(users[i].ID)
			users[i].IsOnline = snap.IsOnline
			users[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
			if snap.IsOnline {
				ts := nowISO
				users[i].LastSeenAt = &ts
			}
		}
	})
}

// IsMemberClient checks whether userID is a member of conversationID using an existing client.
func IsMemberClient(ctx context.Context, q base.DBTX, conversationID, userID uuid.UUID) (bool, *apperr.AppError) {
	var exists bool
	err := q.QueryRow(
		ctx,
		"SELECT EXISTS ( "+
			"SELECT 1 FROM chat_members "+
			"WHERE conversation_id = $1 AND user_id = $2 "+
			")",
		conversationID,
		userID,
	).Scan(&exists)
	if err != nil {
		return false, apperr.Internal(err.Error())
	}
	return exists, nil
}

// IsMember checks whether userID is a member of conversationID.
func IsMember(ctx context.Context, q base.DBTX, conversationID, userID uuid.UUID) (bool, *apperr.AppError) {
	return IsMemberClient(ctx, q, conversationID, userID)
}

// ListMembersForConversationsClient batch-fetches all members (joined with users) for conversationIDs.
func ListMembersForConversationsClient(
	ctx context.Context,
	q base.DBTX,
	conversationIDs []uuid.UUID,
) (map[uuid.UUID][]ChatParticipantJSON, *apperr.AppError) {
	grouped := make(map[uuid.UUID][]ChatParticipantJSON)
	if len(conversationIDs) == 0 {
		return grouped, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT cm.conversation_id, cm.user_id, cm.role, cm.nickname, "+
			"u.username, u.full_name, u.avatar_image_url, u.last_seen_at "+
			"FROM chat_members cm "+
			"JOIN users u ON u.id = cm.user_id "+
			"WHERE cm.conversation_id = ANY($1) "+
			"ORDER BY (cm.role = 'admin') DESC, cm.joined_at ASC, cm.user_id ASC",
		conversationIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			convID      uuid.UUID
			userID      uuid.UUID
			role        string
			rawNickname string
			username    string
			rawFullName string
			rawAvatar   *string
			lastSeenTS  *time.Time
		)
		if err := rows.Scan(
			&convID,
			&userID,
			&role,
			&rawNickname,
			&username,
			&rawFullName,
			&rawAvatar,
			&lastSeenTS,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if role == "" {
			role = "member"
		}
		fullName := rawFullName
		if strings.TrimSpace(fullName) == "" {
			fullName = username
		}
		var lastSeenAt *string
		if lastSeenTS != nil {
			formatted := base.FormatJSISO(lastSeenTS.UTC())
			lastSeenAt = &formatted
		}
		grouped[convID] = append(grouped[convID], ChatParticipantJSON{
			ID:            userID,
			Username:      username,
			FullName:      fullName,
			AvatarURL:     user.SanitizeImageURL(derefOrEmpty(rawAvatar)),
			Role:          role,
			Nickname:      nonEmptyTrimmedPtr(rawNickname),
			IsOnline:      false,
			LastSeenAt:    lastSeenAt,
			OnlineClients: []string{},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return grouped, nil
}

// ListMembersForConversations batch-fetches all members (joined with users) for conversationIDs.
func ListMembersForConversations(
	ctx context.Context,
	q base.DBTX,
	conversationIDs []uuid.UUID,
) (map[uuid.UUID][]ChatParticipantJSON, *apperr.AppError) {
	return ListMembersForConversationsClient(ctx, q, conversationIDs)
}

// LoadMembersAndVerifySenderClient verifies that conversationID exists (404) and callerID is a
// member (403) with a valid user profile (401), returning the full ordered participant list and
// sender DTO in a single roundtrip.
func LoadMembersAndVerifySenderClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, callerID uuid.UUID,
) ([]ChatParticipantJSON, *ChatUserDirectoryJSON, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT c.id AS conv_id, "+
			"cm.user_id, "+
			"cm.role, "+
			"cm.nickname, "+
			"u.id AS resolved_user_id, "+
			"u.username, "+
			"u.full_name, "+
			"u.avatar_image_url, "+
			"u.last_seen_at "+
			"FROM chat_conversations c "+
			"LEFT JOIN chat_members cm ON cm.conversation_id = c.id "+
			"LEFT JOIN users u ON u.id = cm.user_id "+
			"WHERE c.id = $1 "+
			"ORDER BY (cm.role = 'admin') DESC NULLS LAST, cm.joined_at ASC, cm.user_id ASC",
		conversationID,
	)
	if err != nil {
		return nil, nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	members := []ChatParticipantJSON{}
	rowCount := 0
	callerIsMember := false
	var sender *ChatUserDirectoryJSON

	for rows.Next() {
		rowCount++
		var (
			convID         uuid.UUID
			userID         *uuid.UUID
			rawRole        *string
			rawNickname    *string
			resolvedUserID *uuid.UUID
			rawUsername    *string
			rawFullName    *string
			rawAvatar      *string
			lastSeenTS     *time.Time
		)
		if err := rows.Scan(
			&convID,
			&userID,
			&rawRole,
			&rawNickname,
			&resolvedUserID,
			&rawUsername,
			&rawFullName,
			&rawAvatar,
			&lastSeenTS,
		); err != nil {
			return nil, nil, apperr.Internal(err.Error())
		}
		if userID == nil {
			continue
		}
		if *userID == callerID {
			callerIsMember = true
		}
		if resolvedUserID == nil {
			continue
		}
		role := "member"
		if rawRole != nil && *rawRole != "" {
			role = *rawRole
		}
		username := derefOrEmpty(rawUsername)
		fullName := derefOrEmpty(rawFullName)
		if strings.TrimSpace(fullName) == "" {
			fullName = username
		}
		avatarURL := user.SanitizeImageURL(derefOrEmpty(rawAvatar))
		var lastSeenAt *string
		if lastSeenTS != nil {
			formatted := base.FormatJSISO(lastSeenTS.UTC())
			lastSeenAt = &formatted
		}

		if *userID == callerID {
			sender = &ChatUserDirectoryJSON{
				ID:            *userID,
				Username:      username,
				FullName:      fullName,
				AvatarURL:     avatarURL,
				IsOnline:      false,
				LastSeenAt:    cloneStringPtr(lastSeenAt),
				OnlineClients: []string{},
			}
		}
		members = append(members, ChatParticipantJSON{
			ID:            *userID,
			Username:      username,
			FullName:      fullName,
			AvatarURL:     avatarURL,
			Role:          role,
			Nickname:      nonEmptyTrimmedPtr(derefOrEmpty(rawNickname)),
			IsOnline:      false,
			LastSeenAt:    lastSeenAt,
			OnlineClients: []string{},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, apperr.Internal(err.Error())
	}

	if rowCount == 0 {
		return nil, nil, apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
	}
	if !callerIsMember {
		return nil, nil, apperr.StatusMessage(http.StatusForbidden, "You are not a member of this conversation")
	}
	if sender == nil {
		return nil, nil, apperr.StatusMessage(http.StatusUnauthorized, "User account not found")
	}
	return members, sender, nil
}

// ListConversationPeerIDsClient returns every distinct user ID that shares at least one chat
// conversation with userID (always including userID itself for multi-device fan-out and self-presence).
func ListConversationPeerIDsClient(ctx context.Context, q base.DBTX, userID uuid.UUID) ([]uuid.UUID, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT DISTINCT cm2.user_id "+
			"FROM chat_members cm1 "+
			"JOIN chat_members cm2 ON cm2.conversation_id = cm1.conversation_id "+
			"WHERE cm1.user_id = $1",
		userID,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	ids := []uuid.UUID{}
	hasSelf := false
	for rows.Next() {
		var uid uuid.UUID
		if err := rows.Scan(&uid); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if uid == userID {
			hasSelf = true
		}
		ids = append(ids, uid)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	if !hasSelf {
		ids = append(ids, userID)
	}
	return ids, nil
}

// ListConversationPeerIDs returns every distinct user ID that shares at least one chat conversation with userID.
func ListConversationPeerIDs(ctx context.Context, q base.DBTX, userID uuid.UUID) ([]uuid.UUID, *apperr.AppError) {
	return ListConversationPeerIDsClient(ctx, q, userID)
}

// LoadConversationMembersAndUnreadForCallerClient loads a conversation, verifies callerID
// membership (404 if missing, 403 if not a member), returns the ordered participant list, and
// computes caller-only unread count in a single DB roundtrip.
func LoadConversationMembersAndUnreadForCallerClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, callerID uuid.UUID,
) (*ChatConversationDoc, []ChatParticipantJSON, uint64, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT c.id, c.kind, c.title, c.avatar_url, c.last_message_preview, "+
			"c.last_message_sender_id, c.last_message_at, c.created_at, c.updated_at, "+
			"cm.user_id, cm.role, cm.nickname, "+
			"u.id AS resolved_user_id, u.username, u.full_name, u.avatar_image_url, u.last_seen_at, "+
			"CASE WHEN cm.user_id = $2 THEN ( "+
			"SELECT COUNT(*)::BIGINT "+
			"FROM chat_messages msg "+
			"WHERE msg.conversation_id = c.id "+
			"AND msg.created_at > cm.last_read_at "+
			"AND msg.sender_id <> $2 "+
			") ELSE 0::BIGINT END AS caller_unread "+
			"FROM chat_conversations c "+
			"LEFT JOIN chat_members cm ON cm.conversation_id = c.id "+
			"LEFT JOIN users u ON u.id = cm.user_id "+
			"WHERE c.id = $1 "+
			"ORDER BY (cm.role = 'admin') DESC NULLS LAST, cm.joined_at ASC, cm.user_id ASC",
		conversationID,
		callerID,
	)
	if err != nil {
		return nil, nil, 0, apperr.Internal(err.Error())
	}
	defer rows.Close()

	var conv *ChatConversationDoc
	members := []ChatParticipantJSON{}
	callerIsMember := false
	var callerUnread uint64

	for rows.Next() {
		var (
			c              ChatConversationDoc
			userID         *uuid.UUID
			rawRole        *string
			rawNickname    *string
			resolvedUserID *uuid.UUID
			rawUsername    *string
			rawFullName    *string
			rawAvatar      *string
			lastSeenTS     *time.Time
			unreadI64      int64
		)
		if err := rows.Scan(
			&c.ID,
			&c.Kind,
			&c.Title,
			&c.AvatarURL,
			&c.LastMessagePreview,
			&c.LastMessageSenderID,
			&c.LastMessageAt,
			&c.CreatedAt,
			&c.UpdatedAt,
			&userID,
			&rawRole,
			&rawNickname,
			&resolvedUserID,
			&rawUsername,
			&rawFullName,
			&rawAvatar,
			&lastSeenTS,
			&unreadI64,
		); err != nil {
			return nil, nil, 0, apperr.Internal(err.Error())
		}
		if conv == nil {
			c.LastMessageAt = c.LastMessageAt.UTC()
			c.CreatedAt = c.CreatedAt.UTC()
			c.UpdatedAt = c.UpdatedAt.UTC()
			conv = &c
		}
		if userID == nil {
			continue
		}
		if *userID == callerID {
			callerIsMember = true
			callerUnread = i64ToU64Clamped(unreadI64)
		}
		if resolvedUserID == nil {
			continue
		}
		role := "member"
		if rawRole != nil && *rawRole != "" {
			role = *rawRole
		}
		username := derefOrEmpty(rawUsername)
		fullName := derefOrEmpty(rawFullName)
		if strings.TrimSpace(fullName) == "" {
			fullName = username
		}
		var lastSeenAt *string
		if lastSeenTS != nil {
			formatted := base.FormatJSISO(lastSeenTS.UTC())
			lastSeenAt = &formatted
		}
		members = append(members, ChatParticipantJSON{
			ID:            *userID,
			Username:      username,
			FullName:      fullName,
			AvatarURL:     user.SanitizeImageURL(derefOrEmpty(rawAvatar)),
			Role:          role,
			Nickname:      nonEmptyTrimmedPtr(derefOrEmpty(rawNickname)),
			IsOnline:      false,
			LastSeenAt:    lastSeenAt,
			OnlineClients: []string{},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, apperr.Internal(err.Error())
	}
	if conv == nil {
		return nil, nil, 0, apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
	}
	if !callerIsMember {
		return nil, nil, 0, apperr.StatusMessage(http.StatusForbidden, "You are not a member of this conversation")
	}
	return conv, members, callerUnread, nil
}

// VerifyConversationsMembershipClient batch-checks existence and caller membership for conversationIDs
// in a single query. Map presence means conversation exists; bool value indicates caller membership.
func VerifyConversationsMembershipClient(
	ctx context.Context,
	q base.DBTX,
	conversationIDs []uuid.UUID,
	userID uuid.UUID,
) (map[uuid.UUID]bool, *apperr.AppError) {
	status := make(map[uuid.UUID]bool, len(conversationIDs))
	if len(conversationIDs) == 0 {
		return status, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT c.id, "+
			"EXISTS (SELECT 1 FROM chat_members cm WHERE cm.conversation_id = c.id AND cm.user_id = $2) AS is_member "+
			"FROM chat_conversations c "+
			"WHERE c.id = ANY($1)",
		conversationIDs,
		userID,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid      uuid.UUID
			isMember bool
		)
		if err := rows.Scan(&cid, &isMember); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		status[cid] = isMember
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return status, nil
}

// AddMembers adds one or more users to an existing group conversation atomically in 1 statement
// using unnest() instead of an N+1 INSERT loop.
func AddMembers(
	ctx context.Context,
	db TxBeginner,
	conversationID uuid.UUID,
	userIDs []uuid.UUID,
) *apperr.AppError {
	if len(userIDs) == 0 {
		if _, err := db.Exec(
			ctx,
			"UPDATE chat_conversations SET updated_at = clock_timestamp() WHERE id = $1",
			conversationID,
		); err != nil {
			return apperr.Internal(err.Error())
		}
		return nil
	}
	if _, err := db.Exec(
		ctx,
		"WITH inserted AS ( "+
			"INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) "+
			"SELECT $1, uid, 'member', clock_timestamp(), clock_timestamp() "+
			"FROM unnest($2::uuid[]) AS uid "+
			"ON CONFLICT (conversation_id, user_id) DO NOTHING "+
			") "+
			"UPDATE chat_conversations SET updated_at = clock_timestamp() WHERE id = $1",
		conversationID,
		userIDs,
	); err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// UpdateMemberNicknameClient atomically updates memberUserID's nickname inside a group conversation
// and bumps chat_conversations.updated_at = NOW(). Returns (nil, nil) if memberUserID is not a
// member of conversationID (or the conversation is not a "group", rolling back the nickname update).
func UpdateMemberNicknameClient(
	ctx context.Context,
	db TxBeginner,
	conversationID, memberUserID uuid.UUID,
	nickname string,
) (*ChatConversationDoc, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var updatedUserID uuid.UUID
	err = tx.QueryRow(
		ctx,
		"UPDATE chat_members "+
			"SET nickname = $3 "+
			"WHERE conversation_id = $1 AND user_id = $2 "+
			"RETURNING user_id",
		conversationID,
		memberUserID,
		nickname,
	).Scan(&updatedUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}

	convSQL := "UPDATE chat_conversations " +
		"SET updated_at = NOW() " +
		"WHERE id = $1 AND kind = 'group' " +
		"RETURNING " + conversationSelectColumns
	doc, err := scanConversationRow(tx.QueryRow(ctx, convSQL, conversationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// GetMemberNicknameClient fetches a member's non-empty nickname within conversationID,
// or (nil, nil) if unset or not a member.
func GetMemberNicknameClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, userID uuid.UUID,
) (*string, *apperr.AppError) {
	var raw string
	err := q.QueryRow(
		ctx,
		"SELECT nickname FROM chat_members WHERE conversation_id = $1 AND user_id = $2 LIMIT 1",
		conversationID,
		userID,
	).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return nonEmptyTrimmedPtr(raw), nil
}
