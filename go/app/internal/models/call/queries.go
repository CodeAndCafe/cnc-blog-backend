package call

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
)

func scanCallRow(row pgx.Row) (*ChatCallDoc, error) {
	var c ChatCallDoc
	err := row.Scan(
		&c.ID,
		&c.ConversationID,
		&c.RoomName,
		&c.CallType,
		&c.Status,
		&c.InitiatorID,
		&c.StartedAt,
		&c.AnsweredAt,
		&c.EndedAt,
		&c.EndReason,
	)
	if err != nil {
		return nil, err
	}
	if c.CallType == "" {
		c.CallType = "audio"
	}
	if c.Status == "" {
		c.Status = "ended"
	}
	c.StartedAt = c.StartedAt.UTC()
	c.AnsweredAt = normalizeOptUTC(c.AnsweredAt)
	c.EndedAt = normalizeOptUTC(c.EndedAt)
	return &c, nil
}

// ToViewJSON builds a viewer-tailored ChatCallViewJSON DTO.
func (c *ChatCallDoc) ToViewJSON(
	conv *chat.ChatConversationDoc,
	viewerUserID uuid.UUID,
	convMembers []chat.ChatParticipantJSON,
	participants []ChatCallParticipantViewJSON,
	initiatorFallback *chat.ChatUserDirectoryJSON,
) ChatCallViewJSON {
	conversationTitle := ResolveViewerConversationTitle(conv, viewerUserID, convMembers)

	var initiator chat.ChatUserDirectoryJSON
	foundInitiator := false
	for i := range convMembers {
		m := &convMembers[i]
		if m.ID == c.InitiatorID {
			initiator = chat.ChatUserDirectoryJSON{
				ID:            m.ID,
				Username:      m.Username,
				FullName:      m.FullName,
				AvatarURL:     user.SanitizeImageURL(m.AvatarURL),
				IsOnline:      m.IsOnline,
				LastSeenAt:    cloneStringPtr(m.LastSeenAt),
				OnlineClients: cloneNonNilStrings(m.OnlineClients),
			}
			foundInitiator = true
			break
		}
	}
	if !foundInitiator {
		for i := range participants {
			p := &participants[i]
			if p.UserID == c.InitiatorID {
				initiator = chat.ChatUserDirectoryJSON{
					ID:            p.UserID,
					Username:      p.Username,
					FullName:      p.FullName,
					AvatarURL:     user.SanitizeImageURL(p.AvatarURL),
					IsOnline:      false,
					LastSeenAt:    nil,
					OnlineClients: []string{},
				}
				foundInitiator = true
				break
			}
		}
	}
	if !foundInitiator && initiatorFallback != nil {
		initiator = *initiatorFallback
		initiator.LastSeenAt = cloneStringPtr(initiatorFallback.LastSeenAt)
		initiator.OnlineClients = cloneNonNilStrings(initiatorFallback.OnlineClients)
		foundInitiator = true
	}
	if !foundInitiator {
		initiator = chat.ChatUserDirectoryJSON{
			ID:            c.InitiatorID,
			Username:      "",
			FullName:      "",
			AvatarURL:     "",
			IsOnline:      false,
			LastSeenAt:    nil,
			OnlineClients: []string{},
		}
	}

	outParticipants := make([]ChatCallParticipantViewJSON, len(participants))
	activeCount := 0
	for i := range participants {
		p := participants[i]
		p.JoinedAt = cloneStringPtr(p.JoinedAt)
		p.LeftAt = cloneStringPtr(p.LeftAt)
		if p.State == "joined" {
			activeCount++
		}
		outParticipants[i] = p
	}

	return ChatCallViewJSON{
		ID:                     c.ID,
		ConversationID:         c.ConversationID,
		ConversationKind:       conv.Kind,
		ConversationTitle:      conversationTitle,
		RoomName:               c.RoomName,
		CallType:               c.CallType,
		Status:                 c.Status,
		Initiator:              initiator,
		Participants:           outParticipants,
		ActiveParticipantCount: activeCount,
		StartedAt:              base.FormatJSISO(c.StartedAt),
		AnsweredAt:             formatOptTime(c.AnsweredAt),
		EndedAt:                formatOptTime(c.EndedAt),
		EndReason:              cloneStringPtr(c.EndReason),
	}
}

// FindByIDClient finds a call by UUID callID using an existing DB client.
func FindByIDClient(ctx context.Context, q base.DBTX, callID uuid.UUID) (*ChatCallDoc, *apperr.AppError) {
	sql := "SELECT " + callSelectColumns + " FROM chat_calls WHERE id = $1 LIMIT 1"
	doc, err := scanCallRow(q.QueryRow(ctx, sql, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// FindByRoomNameClient finds a call by LiveKit roomName using an existing DB client.
func FindByRoomNameClient(ctx context.Context, q base.DBTX, roomName string) (*ChatCallDoc, *apperr.AppError) {
	sql := "SELECT " + callSelectColumns + " FROM chat_calls WHERE room_name = $1 LIMIT 1"
	doc, err := scanCallRow(q.QueryRow(ctx, sql, roomName))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// FindLiveForConversationClient finds the live ("ringing" or "active") call in conversationID, if any.
func FindLiveForConversationClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
) (*ChatCallDoc, *apperr.AppError) {
	sql := "SELECT " + callSelectColumns + " " +
		"FROM chat_calls " +
		"WHERE conversation_id = $1 AND status IN ('ringing', 'active') " +
		"ORDER BY started_at DESC, id DESC " +
		"LIMIT 1"
	doc, err := scanCallRow(q.QueryRow(ctx, sql, conversationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// ListLiveForUserClient lists all live ("ringing" or "active") calls across conversations where
// userID is a member.
func ListLiveForUserClient(
	ctx context.Context,
	q base.DBTX,
	userID uuid.UUID,
) ([]CallWithConversation, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT "+
			"cc.id, cc.conversation_id, cc.room_name, cc.call_type, cc.status, "+
			"cc.initiator_id, cc.started_at, cc.answered_at, cc.ended_at, cc.end_reason, "+
			"conv.kind AS conv_kind, conv.title AS conv_title, "+
			"conv.avatar_url AS conv_avatar_url, "+
			"conv.last_message_preview AS conv_last_message_preview, "+
			"conv.last_message_sender_id AS conv_last_message_sender_id, "+
			"conv.last_message_at AS conv_last_message_at, "+
			"conv.created_at AS conv_created_at, "+
			"conv.updated_at AS conv_updated_at "+
			"FROM chat_calls cc "+
			"JOIN chat_conversations conv ON conv.id = cc.conversation_id "+
			"JOIN chat_members cm ON cm.conversation_id = cc.conversation_id AND cm.user_id = $1 "+
			"WHERE cc.status IN ('ringing', 'active') "+
			"ORDER BY cc.started_at DESC, cc.id DESC",
		userID,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	results := []CallWithConversation{}
	for rows.Next() {
		var (
			c    ChatCallDoc
			conv chat.ChatConversationDoc
		)
		if err := rows.Scan(
			&c.ID,
			&c.ConversationID,
			&c.RoomName,
			&c.CallType,
			&c.Status,
			&c.InitiatorID,
			&c.StartedAt,
			&c.AnsweredAt,
			&c.EndedAt,
			&c.EndReason,
			&conv.Kind,
			&conv.Title,
			&conv.AvatarURL,
			&conv.LastMessagePreview,
			&conv.LastMessageSenderID,
			&conv.LastMessageAt,
			&conv.CreatedAt,
			&conv.UpdatedAt,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if c.CallType == "" {
			c.CallType = "audio"
		}
		if c.Status == "" {
			c.Status = "ended"
		}
		c.StartedAt = c.StartedAt.UTC()
		c.AnsweredAt = normalizeOptUTC(c.AnsweredAt)
		c.EndedAt = normalizeOptUTC(c.EndedAt)
		conv.ID = c.ConversationID
		conv.LastMessageAt = conv.LastMessageAt.UTC()
		conv.CreatedAt = conv.CreatedAt.UTC()
		conv.UpdatedAt = conv.UpdatedAt.UTC()
		results = append(results, CallWithConversation{
			Call:         c,
			Conversation: conv,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return results, nil
}

// ListParticipantsForCallsClient batch-fetches participants (joined with users) for callIDs.
func ListParticipantsForCallsClient(
	ctx context.Context,
	q base.DBTX,
	callIDs []uuid.UUID,
) (map[uuid.UUID][]ChatCallParticipantViewJSON, *apperr.AppError) {
	grouped := make(map[uuid.UUID][]ChatCallParticipantViewJSON)
	if len(callIDs) == 0 {
		return grouped, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT p.call_id, p.user_id, p.state, p.joined_at, p.left_at, "+
			"u.username, u.full_name, u.avatar_image_url "+
			"FROM chat_call_participants p "+
			"JOIN users u ON u.id = p.user_id "+
			"WHERE p.call_id = ANY($1) "+
			"ORDER BY (p.state = 'joined') DESC, p.joined_at ASC NULLS LAST, p.updated_at ASC, p.user_id ASC",
		callIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			callID      uuid.UUID
			userID      uuid.UUID
			state       string
			joinedTS    *time.Time
			leftTS      *time.Time
			username    string
			rawFullName string
			rawAvatar   *string
		)
		if err := rows.Scan(
			&callID,
			&userID,
			&state,
			&joinedTS,
			&leftTS,
			&username,
			&rawFullName,
			&rawAvatar,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if state == "" {
			state = "invited"
		}
		fullName := rawFullName
		if strings.TrimSpace(fullName) == "" {
			fullName = username
		}
		avatarRaw := ""
		if rawAvatar != nil {
			avatarRaw = *rawAvatar
		}
		grouped[callID] = append(grouped[callID], ChatCallParticipantViewJSON{
			UserID:    userID,
			Username:  username,
			FullName:  fullName,
			AvatarURL: user.SanitizeImageURL(avatarRaw),
			State:     state,
			JoinedAt:  formatOptTime(joinedTS),
			LeftAt:    formatOptTime(leftTS),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return grouped, nil
}

// GetMemberRoleClient looks up a user's membership role in conversationID (nil if not a member).
func GetMemberRoleClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, userID uuid.UUID,
) (*string, *apperr.AppError) {
	var role string
	err := q.QueryRow(
		ctx,
		"SELECT role FROM chat_members WHERE conversation_id = $1 AND user_id = $2 LIMIT 1",
		conversationID,
		userID,
	).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	if role == "" {
		role = "member"
	}
	return &role, nil
}

// ListStaleRingingIDsClient finds up to 50 "ringing" calls older than ringingTimeoutSecs seconds.
func ListStaleRingingIDsClient(
	ctx context.Context,
	q base.DBTX,
	ringingTimeoutSecs int64,
) ([]uuid.UUID, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT id FROM chat_calls "+
			"WHERE status = 'ringing' "+
			"AND started_at < clock_timestamp() - make_interval(secs => $1::double precision) "+
			"ORDER BY started_at ASC "+
			"LIMIT 50",
		float64(ringingTimeoutSecs),
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return ids, nil
}

// ListStaleEmptyActiveIDsClient finds up to 50 zombie "active" calls with zero "joined" participants
// for longer than emptyTimeoutSecs seconds.
func ListStaleEmptyActiveIDsClient(
	ctx context.Context,
	q base.DBTX,
	emptyTimeoutSecs int64,
) ([]uuid.UUID, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT cc.id FROM chat_calls cc "+
			"WHERE cc.status = 'active' "+
			"AND NOT EXISTS ( "+
			"SELECT 1 FROM chat_call_participants p "+
			"WHERE p.call_id = cc.id AND p.state = 'joined' "+
			") "+
			"AND COALESCE( "+
			"(SELECT MAX(p.left_at) FROM chat_call_participants p WHERE p.call_id = cc.id), "+
			"cc.updated_at "+
			") < clock_timestamp() - make_interval(secs => $1::double precision) "+
			"ORDER BY cc.updated_at ASC "+
			"LIMIT 50",
		float64(emptyTimeoutSecs),
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return ids, nil
}
