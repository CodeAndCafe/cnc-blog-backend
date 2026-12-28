package chathandler

import (
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

// GET /api/chat/conversations?limit=50 — list caller's direct & group threads with unread counts.
func listConversations(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	qv, appErr := parseQueryValues(r)
	if appErr != nil {
		return appErr
	}
	limitPtr, appErr := parseOptionalInt64Query(qv, "limit")
	if appErr != nil {
		return appErr
	}
	limit := defaultConversationsLimit
	if limitPtr != nil {
		limit = *limitPtr
	}
	limit = clampInt64(limit, 1, maxConversationsLimit)

	ctx := r.Context()
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	defer conn.Release()

	rows, appErr := chat.ListConversationsForUserClient(ctx, conn, authUser.ID, limit)
	if appErr != nil {
		return appErr
	}
	convIDs := make([]uuid.UUID, len(rows))
	for i := range rows {
		convIDs[i] = rows[i].Conversation.ID
	}
	membersMap, appErr := chat.ListMembersForConversationsClient(ctx, conn, convIDs)
	if appErr != nil {
		return appErr
	}
	chat.HydrateParticipantsMap(st.Presence, membersMap)
	totalUnread, appErr := cachedTotalUnread(ctx, st, conn, authUser.ID)
	if appErr != nil {
		return appErr
	}

	conversations := make([]chat.ChatConversationViewJSON, 0, len(rows))
	for i := range rows {
		c := &rows[i].Conversation
		conversations = append(conversations, c.ToViewJSON(authUser.ID, membersMap[c.ID], rows[i].UnreadCount))
	}

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	writeJSONForRequest(w, r, http.StatusOK, chatConversationsResponse{
		TotalUnread:   totalUnread,
		Conversations: conversations,
	})
	return nil
}

// POST /api/chat/direct — idempotently find or create a 1-on-1 DM conversation.
func createOrGetDirect(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	body, appErr := apperr.DecodeAppJSON[createDirectRequest](r)
	if appErr != nil {
		return appErr
	}

	recipientIDRaw := trimmedNonEmptyPtr(body.RecipientUserID)
	recipientUsernameRaw := trimmedNonEmptyPtr(body.RecipientUsername)
	ctx := r.Context()

	var peer *user.UserDoc
	if recipientIDRaw != nil {
		targetID, appErr := base.ParseUUIDID(*recipientIDRaw, "User")
		if appErr != nil {
			return appErr
		}
		if targetID == authUser.ID {
			return apperr.StatusMessage(http.StatusBadRequest, "Cannot start a direct conversation with yourself")
		}
		peer, appErr = user.FindByID(ctx, st.DB, targetID)
		if appErr != nil {
			return appErr
		}
	} else if recipientUsernameRaw != nil {
		peer, appErr = user.FindByUsernameCaseInsensitive(ctx, st.DB, *recipientUsernameRaw)
		if appErr != nil {
			return appErr
		}
	} else {
		return apperr.StatusMessage(http.StatusBadRequest, "recipientUserId or recipientUsername is required")
	}

	if peer == nil || !peer.EmailVerified {
		return apperr.StatusMessage(http.StatusNotFound, "Recipient user not found")
	}
	if peer.ID == authUser.ID {
		return apperr.StatusMessage(http.StatusBadRequest, "Cannot start a direct conversation with yourself")
	}

	if _, appErr := resolveChatUser(ctx, st, authUser.ID); appErr != nil {
		return appErr
	}

	convID, created, appErr := chat.FindOrCreateDirect(ctx, st.DB, authUser.ID, peer.ID)
	if appErr != nil {
		return appErr
	}
	if created {
		invalidateChatPeers(ctx, st, authUser.ID, peer.ID)
	}

	var conversation chat.ChatConversationViewJSON
	if created {
		conversation, appErr = broadcastAndLoadConversation(ctx, st, convID, authUser.ID, "conversation_created", nil)
		if appErr != nil {
			return appErr
		}
	} else {
		conv, appErr := chat.FindConversationByID(ctx, st.DB, convID)
		if appErr != nil {
			return appErr
		}
		if conv == nil {
			return apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
		}
		conversation, appErr = loadConversationViewForViewer(ctx, st, conv, authUser.ID)
		if appErr != nil {
			return appErr
		}
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	apperr.WriteExpressJSON(w, status, singleConversationResponse{Conversation: conversation})
	return nil
}

// POST /api/chat/groups — create a new group chat thread and broadcast conversation_created.
func createGroup(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	body, appErr := apperr.DecodeAppJSON[createGroupRequest](r)
	if appErr != nil {
		return appErr
	}

	title, appErr := chat.SanitizeGroupTitle(body.Title)
	if appErr != nil {
		return appErr
	}
	parsedIDs, appErr := parseUniqueUUIDs(body.MemberIDs, "User")
	if appErr != nil {
		return appErr
	}
	candidateOthers := make([]uuid.UUID, 0, len(parsedIDs))
	for _, uid := range parsedIDs {
		if uid != authUser.ID {
			candidateOthers = append(candidateOthers, uid)
		}
	}
	if len(candidateOthers) == 0 {
		return apperr.StatusMessage(http.StatusBadRequest, "Group chat requires at least one other member")
	}

	ctx := r.Context()
	if _, appErr := resolveChatUser(ctx, st, authUser.ID); appErr != nil {
		return appErr
	}

	foundUsers, appErr := user.FindByIDs(ctx, st.DB, candidateOthers)
	if appErr != nil {
		return appErr
	}
	existingSet := make(map[uuid.UUID]struct{}, len(foundUsers))
	for i := range foundUsers {
		if foundUsers[i].EmailVerified {
			existingSet[foundUsers[i].ID] = struct{}{}
		}
	}
	validOthers := make([]uuid.UUID, 0, len(candidateOthers))
	for _, uid := range candidateOthers {
		if _, ok := existingSet[uid]; ok {
			validOthers = append(validOthers, uid)
		}
	}
	if len(validOthers) == 0 {
		return apperr.StatusMessage(http.StatusBadRequest, "Group chat requires at least one other valid user")
	}
	if 1+len(validOthers) > chat.MaxGroupMembers {
		return apperr.StatusMessage(http.StatusBadRequest, fmt.Sprintf("Group chat supports at most %d members", chat.MaxGroupMembers))
	}

	convID, appErr := chat.CreateGroup(ctx, st.DB, authUser.ID, title, validOthers)
	if appErr != nil {
		return appErr
	}
	groupPeers := make([]uuid.UUID, 0, 1+len(validOthers))
	groupPeers = append(groupPeers, authUser.ID)
	groupPeers = append(groupPeers, validOthers...)
	invalidateChatPeers(ctx, st, groupPeers...)
	conversation, appErr := broadcastAndLoadConversation(ctx, st, convID, authUser.ID, "conversation_created", nil)
	if appErr != nil {
		return appErr
	}
	apperr.WriteExpressJSON(w, http.StatusCreated, singleConversationResponse{Conversation: conversation})
	return nil
}

// POST /api/chat/conversations/{id}/members — add members to an existing group chat.
func addGroupMembers(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	rawID := r.PathValue("id")
	body, appErr := apperr.DecodeAppJSON[addMembersRequest](r)
	if appErr != nil {
		return appErr
	}

	convID, appErr := base.ParseUUIDID(rawID, "Conversation")
	if appErr != nil {
		return appErr
	}
	ctx := r.Context()
	conv, appErr := requireConversationMember(ctx, st, convID, authUser.ID)
	if appErr != nil {
		return appErr
	}
	if conv.Kind != "group" {
		return apperr.StatusMessage(http.StatusBadRequest, "Cannot add members to a direct conversation")
	}

	parsedIDs, appErr := parseUniqueUUIDs(body.MemberIDs, "User")
	if appErr != nil {
		return appErr
	}
	if len(parsedIDs) == 0 {
		return apperr.StatusMessage(http.StatusBadRequest, "At least one memberId is required")
	}

	foundUsers, appErr := user.FindByIDs(ctx, st.DB, parsedIDs)
	if appErr != nil {
		return appErr
	}
	validSet := make(map[uuid.UUID]struct{}, len(foundUsers))
	for i := range foundUsers {
		if foundUsers[i].EmailVerified {
			validSet[foundUsers[i].ID] = struct{}{}
		}
	}
	validIDs := make([]uuid.UUID, 0, len(parsedIDs))
	for _, uid := range parsedIDs {
		if _, ok := validSet[uid]; ok {
			validIDs = append(validIDs, uid)
		}
	}
	if len(validIDs) == 0 {
		return apperr.StatusMessage(http.StatusBadRequest, "At least one valid user is required")
	}

	existingMembersMap, appErr := chat.ListMembersForConversations(ctx, st.DB, []uuid.UUID{convID})
	if appErr != nil {
		return appErr
	}
	existingMembers := existingMembersMap[convID]
	existingIDs := make(map[uuid.UUID]struct{}, len(existingMembers))
	for i := range existingMembers {
		existingIDs[existingMembers[i].ID] = struct{}{}
	}

	newIDs := make([]uuid.UUID, 0, len(validIDs))
	for _, uid := range validIDs {
		if _, ok := existingIDs[uid]; !ok {
			newIDs = append(newIDs, uid)
		}
	}
	if len(existingIDs)+len(newIDs) > chat.MaxGroupMembers {
		return apperr.StatusMessage(http.StatusBadRequest, fmt.Sprintf("Group chat supports at most %d members", chat.MaxGroupMembers))
	}

	if len(newIDs) > 0 {
		if appErr := chat.AddMembers(ctx, st.DB, convID, newIDs); appErr != nil {
			return appErr
		}
		allPeers := make([]uuid.UUID, 0, len(existingMembers)+len(newIDs))
		for i := range existingMembers {
			allPeers = append(allPeers, existingMembers[i].ID)
		}
		allPeers = append(allPeers, newIDs...)
		invalidateChatPeers(ctx, st, allPeers...)
	}

	conversation, appErr := broadcastAndLoadConversation(ctx, st, convID, authUser.ID, "conversation_updated", nil)
	if appErr != nil {
		return appErr
	}
	apperr.WriteExpressJSON(w, http.StatusOK, singleConversationResponse{Conversation: conversation})
	return nil
}

// DELETE /api/chat/conversations/{id}/avatar — remove the custom avatar from a group chat.
func deleteGroupAvatar(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	convID, appErr := base.ParseUUIDID(r.PathValue("id"), "Conversation")
	if appErr != nil {
		return appErr
	}

	ctx := r.Context()
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	defer func() {
		if conn != nil {
			conn.Release()
		}
	}()

	conv, appErr := RequireConversationMemberClient(ctx, conn, convID, authUser.ID)
	if appErr != nil {
		return appErr
	}
	if appErr := ensureGroupConversation(conv); appErr != nil {
		return appErr
	}

	updatedConv, appErr := chat.UpdateGroupAvatarClient(ctx, conn, convID, "")
	if appErr != nil {
		return appErr
	}
	if updatedConv == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
	}

	members, conversation, appErr := loadConversationAndMembersForCallerClient(ctx, conn, st.Presence, updatedConv, authUser.ID)
	if appErr != nil {
		return appErr
	}

	bgConn := conn
	conn = nil
	spawnConversationUpdatedBroadcast(ctx, st, bgConn, *updatedConv, members, authUser.ID)

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, singleConversationResponse{Conversation: conversation})
	return nil
}

// PATCH /api/chat/conversations/{id}/members/{member_id}/nickname — set, update, or clear a member's nickname.
func updateMemberNickname(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	rawID := r.PathValue("id")
	rawMemberID := r.PathValue("member_id")
	body, appErr := apperr.DecodeAppJSON[updateNicknameRequest](r)
	if appErr != nil {
		return appErr
	}

	convID, appErr := base.ParseUUIDID(rawID, "Conversation")
	if appErr != nil {
		return appErr
	}
	targetMemberID, appErr := base.ParseUUIDID(rawMemberID, "Member")
	if appErr != nil {
		return appErr
	}
	nickname, appErr := chat.SanitizeMemberNickname(body.Nickname)
	if appErr != nil {
		return appErr
	}

	ctx := r.Context()
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	defer func() {
		if conn != nil {
			conn.Release()
		}
	}()

	conv, appErr := RequireConversationMemberClient(ctx, conn, convID, authUser.ID)
	if appErr != nil {
		return appErr
	}
	if appErr := ensureGroupConversation(conv); appErr != nil {
		return appErr
	}

	updatedConv, appErr := chat.UpdateMemberNicknameClient(ctx, conn, convID, targetMemberID, nickname)
	if appErr != nil {
		return appErr
	}
	if updatedConv == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Member not found in this conversation")
	}

	members, conversation, appErr := loadConversationAndMembersForCallerClient(ctx, conn, st.Presence, updatedConv, authUser.ID)
	if appErr != nil {
		return appErr
	}

	bgConn := conn
	conn = nil
	spawnConversationUpdatedBroadcast(ctx, st, bgConn, *updatedConv, members, authUser.ID)

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, singleConversationResponse{Conversation: conversation})
	return nil
}

// POST /api/chat/conversations/{id}/read — mark a conversation read and broadcast conversation_read.
func markConversationRead(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	convID, appErr := base.ParseUUIDID(r.PathValue("id"), "Conversation")
	if appErr != nil {
		return appErr
	}

	ctx := r.Context()
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	defer conn.Release()

	if _, appErr := RequireConversationMemberClient(ctx, conn, convID, authUser.ID); appErr != nil {
		return appErr
	}
	readAt, appErr := chat.MarkReadClient(ctx, conn, convID, authUser.ID)
	if appErr != nil {
		return appErr
	}
	if readAt == nil {
		return apperr.StatusMessage(http.StatusForbidden, "You are not a member of this conversation")
	}

	callerTotalUnread, appErr := chat.CountTotalUnreadClient(ctx, conn, authUser.ID)
	if appErr != nil {
		return appErr
	}
	redisclient.SetUint64(ctx, st.Redis, redisclient.KeyChatUnread(authUser.ID), callerTotalUnread, redisclient.TTLUnread)
	lastReadISO := base.FormatJSISO(*readAt)

	if st.Realtime != nil {
		st.Realtime.PublishChat(realtime.ChatStreamEvent{
			RecipientUserID: authUser.ID,
			Kind:            "conversation_read",
			TotalUnread:     callerTotalUnread,
			ConversationID:  uuidPtr(convID),
			ReaderUserID:    uuidPtr(authUser.ID),
			LastReadAt:      strPtr(lastReadISO),
		})
	}

	apperr.WriteExpressJSON(w, http.StatusOK, markReadResponse{
		ConversationID: convID,
		UnreadCount:    0,
		TotalUnread:    callerTotalUnread,
	})
	return nil
}
