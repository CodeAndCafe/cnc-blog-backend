package chathandler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func loadConversationViewForViewerClient(
	ctx context.Context,
	q base.DBTX,
	hub *presence.PresenceHub,
	conv *chat.ChatConversationDoc,
	viewerUserID uuid.UUID,
) (chat.ChatConversationViewJSON, *apperr.AppError) {
	membersMap, appErr := chat.ListMembersForConversationsClient(ctx, q, []uuid.UUID{conv.ID})
	if appErr != nil {
		return chat.ChatConversationViewJSON{}, appErr
	}
	chat.HydrateParticipantsMap(hub, membersMap)
	members := membersMap[conv.ID]
	unread, appErr := chat.CountUnreadForUserInConversationClient(ctx, q, conv.ID, viewerUserID)
	if appErr != nil {
		return chat.ChatConversationViewJSON{}, appErr
	}
	return conv.ToViewJSON(viewerUserID, members, unread), nil
}

func loadConversationViewForViewer(
	ctx context.Context,
	st *state.AppState,
	conv *chat.ChatConversationDoc,
	viewerUserID uuid.UUID,
) (chat.ChatConversationViewJSON, *apperr.AppError) {
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return chat.ChatConversationViewJSON{}, appErr
	}
	defer conn.Release()
	return loadConversationViewForViewerClient(ctx, conn, st.Presence, conv, viewerUserID)
}

// publishConversationEvents publishes a viewer-tailored SSE event (kind) for every member of conv
// and returns the caller's tailored ChatConversationViewJSON.
func publishConversationEvents(
	hub *realtime.RealtimeHub,
	conv *chat.ChatConversationDoc,
	members []chat.ChatParticipantJSON,
	unreadMap map[uuid.UUID]chat.UnreadCounts,
	callerID uuid.UUID,
	kind string,
	message *chat.ChatMessageViewJSON,
) chat.ChatConversationViewJSON {
	convID := conv.ID
	var callerView *chat.ChatConversationViewJSON

	for i := range members {
		memberID := members[i].ID
		counts := unreadMap[memberID]
		view := conv.ToViewJSON(memberID, members, counts.Conversation)
		if memberID == callerID {
			cp := view
			callerView = &cp
		}

		var msgAny any
		if message != nil {
			cp := *message
			msgAny = cp
		}
		if hub != nil {
			cid := convID
			hub.PublishChat(realtime.ChatStreamEvent{
				RecipientUserID: memberID,
				Kind:            kind,
				TotalUnread:     counts.Total,
				Conversation:    view,
				Message:         msgAny,
				ConversationID:  &cid,
			})
		}
	}

	if callerView != nil {
		return *callerView
	}
	return conv.ToViewJSON(callerID, members, unreadMap[callerID].Conversation)
}

// BroadcastAndLoadConversationWithClient broadcasts a viewer-tailored SSE event (kind) to every
// member of conv and returns the caller's tailored ChatConversationViewJSON, reusing an existing client.
// Exported for wiring into callshandler.
func BroadcastAndLoadConversationWithClient(
	ctx context.Context,
	st *state.AppState,
	q base.DBTX,
	conv *chat.ChatConversationDoc,
	callerID uuid.UUID,
	kind string,
	message *chat.ChatMessageViewJSON,
) (chat.ChatConversationViewJSON, *apperr.AppError) {
	convID := conv.ID
	membersMap, appErr := chat.ListMembersForConversationsClient(ctx, q, []uuid.UUID{convID})
	if appErr != nil {
		return chat.ChatConversationViewJSON{}, appErr
	}
	chat.HydrateParticipantsMap(st.Presence, membersMap)
	members := membersMap[convID]
	memberIDs := make([]uuid.UUID, len(members))
	for i := range members {
		memberIDs[i] = members[i].ID
	}
	unreadMap, appErr := chat.CountConvAndTotalUnreadForUsersClient(ctx, q, convID, memberIDs)
	if appErr != nil {
		return chat.ChatConversationViewJSON{}, appErr
	}
	if kind == "message_created" && st != nil && st.Redis != nil && len(memberIDs) > 0 {
		entries := make(map[string]uint64, len(memberIDs))
		for _, uid := range memberIDs {
			entries[redisclient.KeyChatUnread(uid)] = unreadMap[uid].Total
		}
		redisclient.SetUint64Batch(ctx, st.Redis, entries, redisclient.TTLUnread)
	}
	return publishConversationEvents(st.Realtime, conv, members, unreadMap, callerID, kind, message), nil
}

func cachedConversationPeerIDs(
	ctx context.Context,
	st *state.AppState,
	q base.DBTX,
	userID uuid.UUID,
) ([]uuid.UUID, *apperr.AppError) {
	if st != nil && st.Redis != nil {
		if cached, ok := redisclient.GetJSON[[]uuid.UUID](ctx, st.Redis, redisclient.KeyChatPeers(userID)); ok {
			if cached == nil {
				return []uuid.UUID{}, nil
			}
			return cached, nil
		}
	}
	ids, appErr := chat.ListConversationPeerIDsClient(ctx, q, userID)
	if appErr != nil {
		return nil, appErr
	}
	if ids == nil {
		ids = []uuid.UUID{}
	}
	if st != nil && st.Redis != nil {
		redisclient.SetJSON(ctx, st.Redis, redisclient.KeyChatPeers(userID), ids, redisclient.TTLChatPeers)
	}
	return ids, nil
}

func invalidateChatPeers(ctx context.Context, st *state.AppState, userIDs ...uuid.UUID) {
	if st == nil || st.Redis == nil || len(userIDs) == 0 {
		return
	}
	seen := make(map[uuid.UUID]struct{}, len(userIDs))
	keys := make([]string, 0, len(userIDs))
	for _, uid := range userIDs {
		if uid == uuid.Nil {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		keys = append(keys, redisclient.KeyChatPeers(uid))
	}
	redisclient.Delete(ctx, st.Redis, keys...)
}

func cachedTotalUnread(
	ctx context.Context,
	st *state.AppState,
	q base.DBTX,
	userID uuid.UUID,
) (uint64, *apperr.AppError) {
	if st != nil && st.Redis != nil {
		if cached, ok := redisclient.GetUint64(ctx, st.Redis, redisclient.KeyChatUnread(userID)); ok {
			return cached, nil
		}
	}
	total, appErr := chat.CountTotalUnreadClient(ctx, q, userID)
	if appErr != nil {
		return 0, appErr
	}
	if st != nil && st.Redis != nil {
		redisclient.SetUint64(ctx, st.Redis, redisclient.KeyChatUnread(userID), total, redisclient.TTLUnread)
	}
	return total, nil
}

func invalidateChatUnread(ctx context.Context, st *state.AppState, userIDs ...uuid.UUID) {
	if st == nil || st.Redis == nil || len(userIDs) == 0 {
		return
	}
	seen := make(map[uuid.UUID]struct{}, len(userIDs))
	keys := make([]string, 0, len(userIDs))
	for _, uid := range userIDs {
		if uid == uuid.Nil {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		keys = append(keys, redisclient.KeyChatUnread(uid))
	}
	redisclient.Delete(ctx, st.Redis, keys...)
}

func broadcastAndLoadConversation(
	ctx context.Context,
	st *state.AppState,
	convID, callerID uuid.UUID,
	kind string,
	message *chat.ChatMessageViewJSON,
) (chat.ChatConversationViewJSON, *apperr.AppError) {
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return chat.ChatConversationViewJSON{}, appErr
	}
	defer conn.Release()
	conv, appErr := chat.FindConversationByIDClient(ctx, conn, convID)
	if appErr != nil {
		return chat.ChatConversationViewJSON{}, appErr
	}
	if conv == nil {
		return chat.ChatConversationViewJSON{}, apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
	}
	return BroadcastAndLoadConversationWithClient(ctx, st, conn, conv, callerID, kind, message)
}

func ensureGroupConversation(conv *chat.ChatConversationDoc) *apperr.AppError {
	if conv.Kind != "group" {
		return apperr.StatusMessage(http.StatusBadRequest, "This action is only supported for group conversations")
	}
	return nil
}

func loadConversationAndMembersForCallerClient(
	ctx context.Context,
	q base.DBTX,
	hub *presence.PresenceHub,
	conv *chat.ChatConversationDoc,
	callerID uuid.UUID,
) ([]chat.ChatParticipantJSON, chat.ChatConversationViewJSON, *apperr.AppError) {
	membersMap, appErr := chat.ListMembersForConversationsClient(ctx, q, []uuid.UUID{conv.ID})
	if appErr != nil {
		return nil, chat.ChatConversationViewJSON{}, appErr
	}
	members := membersMap[conv.ID]
	if members == nil {
		members = []chat.ChatParticipantJSON{}
	}
	chat.HydrateParticipants(hub, members)
	unread, appErr := chat.CountUnreadForUserInConversationClient(ctx, q, conv.ID, callerID)
	if appErr != nil {
		return nil, chat.ChatConversationViewJSON{}, appErr
	}
	return members, conv.ToViewJSON(callerID, members, unread), nil
}

// spawnConversationUpdatedBroadcast takes ownership of conn and releases it when finished.
func spawnConversationUpdatedBroadcast(
	parentCtx context.Context,
	st *state.AppState,
	conn *pgxpool.Conn,
	conv chat.ChatConversationDoc,
	members []chat.ChatParticipantJSON,
	callerID uuid.UUID,
) {
	if st == nil || st.Realtime == nil || !st.Realtime.HasChatSubscribers() {
		conn.Release()
		return
	}
	go func() {
		defer conn.Release()
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), backgroundTaskTimeout)
		defer cancel()
		memberIDs := make([]uuid.UUID, len(members))
		for i := range members {
			memberIDs[i] = members[i].ID
		}
		unreadMap, appErr := chat.CountConvAndTotalUnreadForUsersClient(bgCtx, conn, conv.ID, memberIDs)
		if appErr != nil {
			slog.Warn("Background post-commit conversation_updated SSE broadcast failed",
				"conversation_id", conv.ID,
				"error", appErr.Message,
			)
			return
		}
		_ = publishConversationEvents(st.Realtime, &conv, members, unreadMap, callerID, "conversation_updated", nil)
	}()
}

// spawnMessageCreatedBroadcast takes ownership of conn and releases it when finished.
func spawnMessageCreatedBroadcast(
	parentCtx context.Context,
	st *state.AppState,
	conn *pgxpool.Conn,
	conv chat.ChatConversationDoc,
	members []chat.ChatParticipantJSON,
	callerID uuid.UUID,
	message chat.ChatMessageViewJSON,
) {
	if st == nil || st.Realtime == nil || !st.Realtime.HasChatSubscribers() {
		conn.Release()
		return
	}
	go func() {
		defer conn.Release()
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), backgroundTaskTimeout)
		defer cancel()
		memberIDs := make([]uuid.UUID, len(members))
		for i := range members {
			memberIDs[i] = members[i].ID
		}
		unreadMap, appErr := chat.CountConvAndTotalUnreadForUsersClient(bgCtx, conn, conv.ID, memberIDs)
		if appErr != nil {
			slog.Warn("Background post-commit chat SSE broadcast failed",
				"conversation_id", conv.ID,
				"message_id", message.ID,
				"error", appErr.Message,
			)
			return
		}
		_ = publishConversationEvents(st.Realtime, &conv, members, unreadMap, callerID, "message_created", &message)
	}()
}

// Request / response DTOs (exact Rust camelCase key order).

type presenceHeartbeatRequest struct {
	SessionID *string `json:"sessionId"`
	Client    *string `json:"client"`
	Active    *bool   `json:"active"`
}

type presenceHeartbeatResponse struct {
	OK            bool      `json:"ok"`
	UserID        uuid.UUID `json:"userId"`
	IsOnline      bool      `json:"isOnline"`
	OnlineClients []string  `json:"onlineClients"`
	LastSeenAt    *string   `json:"lastSeenAt"`
}

type presenceItemJSON struct {
	UserID        uuid.UUID `json:"userId"`
	IsOnline      bool      `json:"isOnline"`
	OnlineClients []string  `json:"onlineClients"`
	LastSeenAt    *string   `json:"lastSeenAt"`
}

type presenceMapResponse struct {
	Presence map[string]presenceItemJSON `json:"presence"`
}

type toggleReactionRequest struct {
	Emoji string `json:"emoji"`
}

type createDirectRequest struct {
	RecipientUserID   *string `json:"recipientUserId"`
	RecipientUsername *string `json:"recipientUsername"`
}

type createGroupRequest struct {
	Title     string   `json:"title"`
	MemberIDs []string `json:"memberIds"`
}

type addMembersRequest struct {
	MemberIDs []string `json:"memberIds"`
}

type updateNicknameRequest struct {
	Nickname *string `json:"nickname"`
}

type sendMessageRequest struct {
	Content          *string
	SharedPostRef    *string
	StickerPackID    *string
	StickerID        *string
	ReplyToMessageID *string
}

func (r *sendMessageRequest) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if v, ok := raw["content"]; ok && string(v) != "null" {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return err
		}
		r.Content = &s
	}
	if v, ok := raw["sharedPostRef"]; ok && string(v) != "null" {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return err
		}
		r.SharedPostRef = &s
	}
	packCamel, hasPackCamel := raw["stickerPackId"]
	packSnake, hasPackSnake := raw["sticker_pack_id"]
	if hasPackCamel && hasPackSnake {
		return fmt.Errorf("duplicate field `stickerPackId`")
	}
	if hasPackCamel && string(packCamel) != "null" {
		var s string
		if err := json.Unmarshal(packCamel, &s); err != nil {
			return err
		}
		r.StickerPackID = &s
	} else if hasPackSnake && string(packSnake) != "null" {
		var s string
		if err := json.Unmarshal(packSnake, &s); err != nil {
			return err
		}
		r.StickerPackID = &s
	}

	idCamel, hasIDCamel := raw["stickerId"]
	idSnake, hasIDSnake := raw["sticker_id"]
	if hasIDCamel && hasIDSnake {
		return fmt.Errorf("duplicate field `stickerId`")
	}
	if hasIDCamel && string(idCamel) != "null" {
		var s string
		if err := json.Unmarshal(idCamel, &s); err != nil {
			return err
		}
		r.StickerID = &s
	} else if hasIDSnake && string(idSnake) != "null" {
		var s string
		if err := json.Unmarshal(idSnake, &s); err != nil {
			return err
		}
		r.StickerID = &s
	}

	replyCamel, hasReplyCamel := raw["replyToMessageId"]
	replySnake, hasReplySnake := raw["reply_to_message_id"]
	if hasReplyCamel && hasReplySnake {
		return fmt.Errorf("duplicate field `replyToMessageId`")
	}
	if hasReplyCamel && string(replyCamel) != "null" {
		var s string
		if err := json.Unmarshal(replyCamel, &s); err != nil {
			return err
		}
		r.ReplyToMessageID = &s
	} else if hasReplySnake && string(replySnake) != "null" {
		var s string
		if err := json.Unmarshal(replySnake, &s); err != nil {
			return err
		}
		r.ReplyToMessageID = &s
	}
	return nil
}

type stickerRateLimitedResponse struct {
	Error        string `json:"error"`
	Message      string `json:"message"`
	RetryAfterMs uint64 `json:"retryAfterMs"`
}

type forwardPostRequest struct {
	PostRef          string   `json:"postRef"`
	ConversationIDs  []string `json:"conversationIds"`
	DMAuthor         bool     `json:"dmAuthor"`
	RecipientUserIDs []string `json:"recipientUserIds"`
	Content          *string  `json:"content"`
}

type chatUsersResponse struct {
	Users []chat.ChatUserDirectoryJSON `json:"users"`
}

type chatConversationsResponse struct {
	TotalUnread   uint64                          `json:"totalUnread"`
	Conversations []chat.ChatConversationViewJSON `json:"conversations"`
}

type singleConversationResponse struct {
	Conversation chat.ChatConversationViewJSON `json:"conversation"`
}

type conversationMessagesResponse struct {
	Conversation chat.ChatConversationViewJSON `json:"conversation"`
	Messages     []chat.ChatMessageViewJSON    `json:"messages"`
}

type sendMessageResponse struct {
	Message      chat.ChatMessageViewJSON      `json:"message"`
	Conversation chat.ChatConversationViewJSON `json:"conversation"`
}

type uploadChatAttachmentsResponse struct {
	Message      chat.ChatMessageViewJSON      `json:"message"`
	Conversation chat.ChatConversationViewJSON `json:"conversation"`
	Attachments  []chat.ChatAttachmentViewJSON `json:"attachments"`
}

type toggleReactionResponse struct {
	ConversationID uuid.UUID                      `json:"conversationId"`
	MessageID      uuid.UUID                      `json:"messageId"`
	Emoji          string                         `json:"emoji"`
	Reacted        bool                           `json:"reacted"`
	Reactions      []chat.ChatReactionSummaryJSON `json:"reactions"`
}

type forwardPostResponse struct {
	ForwardedCount int                             `json:"forwardedCount"`
	Conversations  []chat.ChatConversationViewJSON `json:"conversations"`
	Messages       []chat.ChatMessageViewJSON      `json:"messages"`
}

type markReadResponse struct {
	ConversationID uuid.UUID `json:"conversationId"`
	UnreadCount    uint64    `json:"unreadCount"`
	TotalUnread    uint64    `json:"totalUnread"`
}

type chatConnectedEvent struct {
	TotalUnread uint64 `json:"totalUnread"`
}
