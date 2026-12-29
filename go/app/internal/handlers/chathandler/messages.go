package chathandler

import (
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// validateSendStickerRequest validates optional sticker fields against the static catalog.
func validateSendStickerRequest(rawPackID, rawStickerID *string) (*stickers.StickerSpec, *apperr.AppError) {
	packID := trimmedNonEmptyPtr(rawPackID)
	stickerID := trimmedNonEmptyPtr(rawStickerID)
	if packID == nil && stickerID == nil {
		return nil, nil
	}
	if packID == nil || stickerID == nil {
		return nil, apperr.StatusMessage(http.StatusBadRequest, "Both stickerPackId and stickerId are required")
	}
	spec, ok := stickers.FindSticker(*packID, *stickerID)
	if !ok {
		return nil, apperr.StatusMessage(http.StatusBadRequest, "Invalid sticker packId or stickerId")
	}
	return spec, nil
}

// writeStickerRateLimitedResponse writes the 429 Too Many Requests response for sticker anti-spam.
func writeStickerRateLimitedResponse(w http.ResponseWriter, retryAfterMs uint64) {
	retryAfterSecs := retryAfterMs / 1000
	if retryAfterMs%1000 != 0 {
		retryAfterSecs++
	}
	if retryAfterSecs < 1 {
		retryAfterSecs = 1
	}
	h := w.Header()
	h.Set("Retry-After", strconv.FormatUint(retryAfterSecs, 10))
	h.Set("Access-Control-Expose-Headers", "Retry-After")
	apperr.WriteExpressJSON(w, http.StatusTooManyRequests, stickerRateLimitedResponse{
		Error:        stickerRateLimitedError,
		Message:      stickerRateLimitedMessage,
		RetryAfterMs: retryAfterMs,
	})
}

type conversationMessagesPageResponse struct {
	conversationMessagesResponse
	HasMore      bool       `json:"hasMore"`
	NextBeforeID *uuid.UUID `json:"nextBeforeId"`
	HasNewer     bool       `json:"hasNewer"`
	NextAfterID  *uuid.UUID `json:"nextAfterId"`
}

func parseOptionalUUIDQuery(q url.Values, key, label string) (*uuid.UUID, *apperr.AppError) {
	vals, ok := q[key]
	if !ok || len(vals) == 0 {
		return nil, nil
	}
	id, appErr := base.ParseUUIDID(vals[0], label)
	if appErr != nil {
		return nil, appErr
	}
	return &id, nil
}

func parseMessagePageQuery(qv url.Values) (chat.MessagePageOptions, *apperr.AppError) {
	limitPtr, appErr := parseOptionalInt64Query(qv, "limit")
	if appErr != nil {
		return chat.MessagePageOptions{}, appErr
	}
	limit := defaultMessagesLimit
	if limitPtr != nil {
		limit = *limitPtr
	}
	limit = clampInt64(limit, 1, maxMessagesLimit)

	beforeID, appErr := parseOptionalUUIDQuery(qv, "before", "before message")
	if appErr != nil {
		return chat.MessagePageOptions{}, appErr
	}
	afterID, appErr := parseOptionalUUIDQuery(qv, "after", "after message")
	if appErr != nil {
		return chat.MessagePageOptions{}, appErr
	}
	aroundID, appErr := parseOptionalUUIDQuery(qv, "around", "around message")
	if appErr != nil {
		return chat.MessagePageOptions{}, appErr
	}

	cursorCount := 0
	if beforeID != nil {
		cursorCount++
	}
	if afterID != nil {
		cursorCount++
	}
	if aroundID != nil {
		cursorCount++
	}
	if cursorCount > 1 {
		return chat.MessagePageOptions{}, apperr.StatusMessage(
			http.StatusBadRequest,
			"Cannot combine before, after, and around query parameters",
		)
	}

	return chat.MessagePageOptions{
		Limit:    limit,
		BeforeID: beforeID,
		AfterID:  afterID,
		AroundID: aroundID,
	}, nil
}

// GET /api/chat/conversations/{id}/messages?limit=50&before=&after=&around= - fetch messages chronologically with cursor pagination.
func listMessages(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	convID, appErr := base.ParseUUIDID(r.PathValue("id"), "Conversation")
	if appErr != nil {
		return appErr
	}
	qv, appErr := parseQueryValues(r)
	if appErr != nil {
		return appErr
	}
	pageOpts, appErr := parseMessagePageQuery(qv)
	if appErr != nil {
		return appErr
	}

	ctx := r.Context()
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	defer conn.Release()

	// RTT 1: Load conversation metadata, verify caller membership (404/403), load all members,
	// and compute caller-only unread count in a single query.
	conv, members, callerUnread, appErr := chat.LoadConversationMembersAndUnreadForCallerClient(ctx, conn, convID, authUser.ID)
	if appErr != nil {
		return appErr
	}
	// RTT 2: Fetch cursor-paginated message page.
	page, appErr := chat.ListMessagesPageClient(ctx, conn, convID, pageOpts)
	if appErr != nil {
		return appErr
	}

	chat.HydrateParticipants(st.Presence, members)
	conversation := conv.ToViewJSON(authUser.ID, members, callerUnread)

	messageDocs := page.Messages
	messageIDs := make([]uuid.UUID, len(messageDocs))
	replyIDs := make([]uuid.UUID, 0)
	for i := range messageDocs {
		messageIDs[i] = messageDocs[i].ID
		if messageDocs[i].ReplyToMessageID != nil {
			replyIDs = append(replyIDs, *messageDocs[i].ReplyToMessageID)
		}
	}
	nicknameByUser := make(map[uuid.UUID]string, len(conversation.Members))
	for i := range conversation.Members {
		if conversation.Members[i].Nickname != nil {
			nicknameByUser[conversation.Members[i].ID] = *conversation.Members[i].Nickname
		}
	}
	stickerBaseURL := st.Config.StickerBaseURL()

	// RTT 3: Batch-hydrate attachments, reactions, and reply previews in 1 pgx.Batch roundtrip.
	hydrated, appErr := chat.HydrateMessagesPageBatchClient(
		ctx, conn, convID, messageIDs, replyIDs, authUser.ID, nicknameByUser, stickerBaseURL,
	)
	if appErr != nil {
		return appErr
	}
	messages := make([]chat.ChatMessageViewJSON, 0, len(messageDocs))
	for i := range messageDocs {
		doc := &messageDocs[i]
		var senderNickname *string
		if nick, ok := nicknameByUser[doc.SenderID]; ok {
			n := nick
			senderNickname = &n
		}
		var replyPreview *chat.ChatReplyPreviewJSON
		if doc.ReplyToMessageID != nil {
			if preview, ok := hydrated.ReplyPreviews[*doc.ReplyToMessageID]; ok {
				cp := preview
				replyPreview = &cp
			}
		}
		messages = append(messages, doc.ToViewJSONWithReply(
			senderNickname,
			hydrated.Attachments[doc.ID],
			hydrated.Reactions[doc.ID],
			replyPreview,
			stickerBaseURL,
		))
	}

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	writeJSONForRequest(w, r, http.StatusOK, conversationMessagesPageResponse{
		conversationMessagesResponse: conversationMessagesResponse{
			Conversation: conversation,
			Messages:     messages,
		},
		HasMore:      page.HasMore,
		NextBeforeID: page.NextBeforeID,
		HasNewer:     page.HasNewer,
		NextAfterID:  page.NextAfterID,
	})
	return nil
}

// POST /api/chat/conversations/{id}/messages - send plain-text, shared-post, or sticker message.
func sendMessage(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	if !redisclient.EnforceRateLimit(w, r, st.Redis, "chat_msg:user", authUser.ID.String(), 60, time.Minute) {
		return nil
	}
	rawID := r.PathValue("id")
	body, appErr := apperr.DecodeAppJSON[sendMessageRequest](r)
	if appErr != nil {
		return appErr
	}

	convID, appErr := base.ParseUUIDID(rawID, "Conversation")
	if appErr != nil {
		return appErr
	}
	content := chat.SanitizeMessageContent(derefStr(body.Content))
	stickerSpec, appErr := validateSendStickerRequest(body.StickerPackID, body.StickerID)
	if appErr != nil {
		return appErr
	}
	sharedPostRef := trimmedNonEmptyPtr(body.SharedPostRef)

	var replyToMessageID *uuid.UUID
	if rawReplyID := trimmedNonEmptyPtr(body.ReplyToMessageID); rawReplyID != nil {
		parsedReplyID, parseErr := base.ParseUUIDID(*rawReplyID, "Message")
		if parseErr != nil {
			return parseErr
		}
		replyToMessageID = &parsedReplyID
	}

	if stickerSpec != nil && sharedPostRef != nil {
		return apperr.StatusMessage(http.StatusBadRequest, "Cannot combine a sticker with a shared post")
	}
	if content == "" && sharedPostRef == nil && stickerSpec == nil {
		return apperr.StatusMessage(http.StatusBadRequest, "Message content, sharedPostRef, or sticker is required")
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

	members, sender, appErr := chat.LoadMembersAndVerifySenderClient(ctx, conn, convID, authUser.ID)
	if appErr != nil {
		return appErr
	}
	chat.HydrateParticipants(st.Presence, members)

	var (
		replyTargetDoc         *chat.ChatMessageDoc
		replyTargetAttachments []chat.ChatAttachmentViewJSON
	)
	if replyToMessageID != nil {
		replyTargetDoc, replyTargetAttachments, appErr = chat.ResolveReplyTargetClient(ctx, conn, convID, *replyToMessageID)
		if appErr != nil {
			return appErr
		}
	}

	var sharedPost *chat.SharedPostInsert
	if sharedPostRef != nil {
		p, appErr := post.FindActiveSummaryByIDOrSlugClient(ctx, conn, *sharedPostRef)
		if appErr != nil {
			return appErr
		}
		if p == nil {
			return apperr.StatusMessage(http.StatusNotFound, "Shared post not found")
		}
		sp, appErr := buildSharedPostInsertClient(ctx, conn, p)
		if appErr != nil {
			return appErr
		}
		sharedPost = &sp
	}

	if stickerSpec != nil && st.StickerRateLimiter != nil {
		if retryAfterMs, ok := st.StickerRateLimiter.CheckAndRecord(authUser.ID.String(), convID.String()); !ok {
			writeStickerRateLimitedResponse(w, retryAfterMs)
			return nil
		}
	}

	var sharedTitle, stickerLabelVI *string
	if sharedPost != nil {
		t := sharedPost.Title
		sharedTitle = &t
	}
	if stickerSpec != nil {
		l := stickerSpec.LabelVI
		stickerLabelVI = &l
	}
	preview := chat.MakeMessagePreviewWithSticker(content, sharedTitle, stickerLabelVI)

	msgDoc, updatedConv, appErr := chat.InsertMessageAndTouchConversationClient(
		ctx, conn, convID, sender, content, sharedPost, stickerSpec, replyToMessageID, preview,
	)
	if appErr != nil {
		return appErr
	}
	if st != nil && st.Redis != nil {
		memberIDs := make([]uuid.UUID, len(members))
		for i := range members {
			memberIDs[i] = members[i].ID
		}
		invalidateChatUnread(ctx, st, memberIDs...)
	}

	var senderNickname *string
	var replyTargetNickname *string
	for i := range members {
		if members[i].ID == msgDoc.SenderID && members[i].Nickname != nil {
			n := *members[i].Nickname
			senderNickname = &n
		}
		if replyTargetDoc != nil && members[i].ID == replyTargetDoc.SenderID && members[i].Nickname != nil {
			n := *members[i].Nickname
			replyTargetNickname = &n
		}
	}
	stickerBaseURL := st.Config.StickerBaseURL()
	var replyPreview *chat.ChatReplyPreviewJSON
	if replyTargetDoc != nil {
		p := replyTargetDoc.ToReplyPreviewJSON(replyTargetNickname, replyTargetAttachments, stickerBaseURL)
		replyPreview = &p
	}
	msgView := msgDoc.ToViewJSONWithReply(
		senderNickname,
		[]chat.ChatAttachmentViewJSON{},
		[]chat.ChatReactionSummaryJSON{},
		replyPreview,
		stickerBaseURL,
	)
	conversation := updatedConv.ToViewJSON(authUser.ID, members, 0)

	bgConn := conn
	conn = nil
	spawnMessageCreatedBroadcast(ctx, st, bgConn, *updatedConv, members, authUser.ID, msgView)

	apperr.WriteExpressJSON(w, http.StatusCreated, sendMessageResponse{
		Message:      msgView,
		Conversation: conversation,
	})
	return nil
}

// POST /api/chat/forward-post - forward a blog post to DMs, groups, and/or directly to the post author.
func forwardPost(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	body, appErr := apperr.DecodeAppJSON[forwardPostRequest](r)
	if appErr != nil {
		return appErr
	}

	trimmedRef := strings.TrimSpace(body.PostRef)
	if trimmedRef == "" {
		return apperr.StatusMessage(http.StatusBadRequest, "postRef is required")
	}

	ctx := r.Context()
	p, appErr := post.FindActiveSummaryByIDOrSlug(ctx, st.DB, trimmedRef)
	if appErr != nil {
		return appErr
	}
	if p == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found")
	}

	var authorDMTarget *uuid.UUID
	if body.DMAuthor {
		if p.UserID == nil {
			return apperr.StatusMessage(http.StatusBadRequest, "Post does not have a linked author")
		}
		if *p.UserID == authUser.ID {
			return apperr.StatusMessage(http.StatusBadRequest, "Cannot direct-message yourself as the post author")
		}
		id := *p.UserID
		authorDMTarget = &id
	}

	explicitConvIDs, dmRecipientIDs, appErr := prepareForwardTargets(
		authUser.ID, authorDMTarget, body.ConversationIDs, body.RecipientUserIDs,
	)
	if appErr != nil {
		return appErr
	}

	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	defer conn.Release()

	// 1. Batch-verify membership across all explicit conversations in 1 RTT.
	if len(explicitConvIDs) > 0 {
		memberStatus, appErr := chat.VerifyConversationsMembershipClient(ctx, conn, explicitConvIDs, authUser.ID)
		if appErr != nil {
			return appErr
		}
		for _, cid := range explicitConvIDs {
			isMember, exists := memberStatus[cid]
			if !exists {
				return apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
			}
			if !isMember {
				return apperr.StatusMessage(http.StatusForbidden, "You are not a member of this conversation")
			}
		}
	}

	// 2. Batch-load DM recipients, sender profile, and post author profile in 1 RTT.
	userFetchIDs := make([]uuid.UUID, 0, len(dmRecipientIDs)+2)
	seenUserIDs := make(map[uuid.UUID]struct{}, len(dmRecipientIDs)+2)
	addUserFetch := func(uid uuid.UUID) {
		if _, dup := seenUserIDs[uid]; !dup {
			seenUserIDs[uid] = struct{}{}
			userFetchIDs = append(userFetchIDs, uid)
		}
	}
	addUserFetch(authUser.ID)
	for _, uid := range dmRecipientIDs {
		addUserFetch(uid)
	}
	if p.UserID != nil {
		addUserFetch(*p.UserID)
	}

	foundUsers, appErr := user.FindByIDs(ctx, conn, userFetchIDs)
	if appErr != nil {
		return appErr
	}
	usersByID := make(map[uuid.UUID]*user.UserDoc, len(foundUsers))
	for i := range foundUsers {
		usersByID[foundUsers[i].ID] = &foundUsers[i]
	}

	for _, uid := range dmRecipientIDs {
		if _, ok := usersByID[uid]; !ok {
			msg := "Recipient user not found"
			if authorDMTarget != nil && *authorDMTarget == uid {
				msg = "Post author account not found"
			}
			return apperr.StatusMessage(http.StatusNotFound, msg)
		}
	}
	senderDoc, ok := usersByID[authUser.ID]
	if !ok {
		return apperr.StatusMessage(http.StatusUnauthorized, "User account not found")
	}
	sender := chat.FromUser(senderDoc)

	var authorUsername, authorFullName string
	if p.UserID != nil {
		if authorDoc, ok := usersByID[*p.UserID]; ok {
			authorUsername = authorDoc.Username
			if strings.TrimSpace(authorDoc.FullName) == "" {
				authorFullName = authorDoc.Username
			} else {
				authorFullName = authorDoc.FullName
			}
		}
	}
	cats := make([]string, len(p.Categories))
	copy(cats, p.Categories)
	sharedPost := chat.SharedPostInsert{
		ID:             p.ID,
		Slug:           p.Slug,
		Title:          p.Title,
		Description:    p.Description,
		Image:          user.SanitizeImageURL(p.Image),
		Categories:     cats,
		AuthorUsername: authorUsername,
		AuthorFullName: authorFullName,
	}

	content := chat.SanitizeMessageContent(derefStr(body.Content))
	preview := chat.MakeMessagePreview(content, &sharedPost.Title)

	targetConvIDs := make([]uuid.UUID, 0, len(dmRecipientIDs)+len(explicitConvIDs))
	seenConvs := make(map[uuid.UUID]struct{}, len(dmRecipientIDs)+len(explicitConvIDs))

	// 3. Batch-resolve or create all direct conversations in 1 transaction + 1 Valkey invalidation.
	if len(dmRecipientIDs) > 0 {
		dmBatch, appErr := chat.FindOrCreateDirectBatchClient(ctx, conn, authUser.ID, dmRecipientIDs)
		if appErr != nil {
			return appErr
		}
		if len(dmBatch.CreatedPeerIDs) > 0 {
			toInvalidate := make([]uuid.UUID, 0, 1+len(dmBatch.CreatedPeerIDs))
			toInvalidate = append(toInvalidate, authUser.ID)
			toInvalidate = append(toInvalidate, dmBatch.CreatedPeerIDs...)
			invalidateChatPeers(ctx, st, toInvalidate...)
		}
		for _, uid := range dmRecipientIDs {
			convID := dmBatch.ConvIDByPeer[uid]
			if _, dup := seenConvs[convID]; !dup {
				seenConvs[convID] = struct{}{}
				targetConvIDs = append(targetConvIDs, convID)
			}
		}
	}
	for _, cid := range explicitConvIDs {
		if _, dup := seenConvs[cid]; !dup {
			seenConvs[cid] = struct{}{}
			targetConvIDs = append(targetConvIDs, cid)
		}
	}

	// 4. Batch-insert messages and touch all target conversations in 1 writable CTE RTT.
	insertedItems, appErr := chat.InsertForwardedMessagesBatchClient(
		ctx, conn, targetConvIDs, &sender, content, &sharedPost, preview,
	)
	if appErr != nil {
		return appErr
	}

	// 5. Batch-load members, unread counts (1 pgx.Batch RTT), and pipeline Valkey unread updates.
	membersMap, bErr := chat.ListMembersForConversationsClient(ctx, conn, targetConvIDs)
	var (
		convUnreadByConv map[uuid.UUID]map[uuid.UUID]uint64
		totalUnreadByUID map[uuid.UUID]uint64
	)
	if bErr == nil {
		chat.HydrateParticipantsMap(st.Presence, membersMap)
		uniqueMemberIDs := make([]uuid.UUID, 0, len(targetConvIDs)*2)
		seenMembers := make(map[uuid.UUID]struct{}, len(targetConvIDs)*2)
		for _, cid := range targetConvIDs {
			for _, m := range membersMap[cid] {
				if _, dup := seenMembers[m.ID]; !dup {
					seenMembers[m.ID] = struct{}{}
					uniqueMemberIDs = append(uniqueMemberIDs, m.ID)
				}
			}
		}
		convUnreadByConv, totalUnreadByUID, bErr = chat.CountUnreadForConversationsAndUsersBatchClient(
			ctx, conn, targetConvIDs, uniqueMemberIDs,
		)
		if bErr == nil && st != nil && st.Redis != nil && len(uniqueMemberIDs) > 0 {
			entries := make(map[string]uint64, len(uniqueMemberIDs))
			for _, uid := range uniqueMemberIDs {
				entries[redisclient.KeyChatUnread(uid)] = totalUnreadByUID[uid]
			}
			redisclient.SetUint64Batch(ctx, st.Redis, entries, redisclient.TTLUnread)
		}
	}
	if bErr != nil {
		slog.Warn("Post-commit forward batch broadcast/reload failed; returning committed messages",
			"target_count", len(targetConvIDs),
			"error", bErr.Message,
		)
	}

	stickerBaseURL := st.Config.StickerBaseURL()
	conversations := make([]chat.ChatConversationViewJSON, 0, len(insertedItems))
	messages := make([]chat.ChatMessageViewJSON, 0, len(insertedItems))
	for i := range insertedItems {
		item := &insertedItems[i]
		msgView := item.Message.ToViewJSONFull(
			item.SenderNickname,
			[]chat.ChatAttachmentViewJSON{},
			[]chat.ChatReactionSummaryJSON{},
			stickerBaseURL,
		)
		var convView chat.ChatConversationViewJSON
		if bErr == nil {
			convMembers := membersMap[item.Conversation.ID]
			perConv := convUnreadByConv[item.Conversation.ID]
			unreadMap := make(map[uuid.UUID]chat.UnreadCounts, len(convMembers))
			for j := range convMembers {
				uid := convMembers[j].ID
				unreadMap[uid] = chat.UnreadCounts{
					Conversation: perConv[uid],
					Total:        totalUnreadByUID[uid],
				}
			}
			convView = publishConversationEvents(
				st.Realtime, &item.Conversation, convMembers, unreadMap, authUser.ID, "message_created", &msgView,
			)
		} else {
			convView = item.Conversation.ToViewJSON(authUser.ID, []chat.ChatParticipantJSON{}, 0)
		}
		conversations = append(conversations, convView)
		messages = append(messages, msgView)
	}

	apperr.WriteExpressJSON(w, http.StatusCreated, forwardPostResponse{
		ForwardedCount: len(messages),
		Conversations:  conversations,
		Messages:       messages,
	})
	return nil
}

// POST /api/chat/messages/{id}/reactions - toggle caller's emoji reaction on a chat message.
func toggleMessageReaction(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	rawID := r.PathValue("id")
	body, appErr := apperr.DecodeAppJSON[toggleReactionRequest](r)
	if appErr != nil {
		return appErr
	}

	messageID, appErr := base.ParseUUIDID(rawID, "Message")
	if appErr != nil {
		return appErr
	}
	emoji, appErr := chat.ValidateReactionEmoji(body.Emoji)
	if appErr != nil {
		return appErr
	}

	ctx := r.Context()
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	defer conn.Release()

	msg, appErr := chat.FindMessageByIDClient(ctx, conn, messageID)
	if appErr != nil {
		return appErr
	}
	if msg == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Message not found")
	}
	if _, appErr := RequireConversationMemberClient(ctx, conn, msg.ConversationID, authUser.ID); appErr != nil {
		return appErr
	}

	reacted, callerReactions, appErr := chat.ToggleMessageReactionClient(ctx, conn, messageID, authUser.ID, emoji)
	if appErr != nil {
		return appErr
	}
	if callerReactions == nil {
		callerReactions = []chat.ChatReactionSummaryJSON{}
	}

	// Best-effort post-commit SSE broadcast tailored per member (reactedByMe & totalUnread).
	if st.Realtime != nil {
		membersMap, bErr := chat.ListMembersForConversationsClient(ctx, conn, []uuid.UUID{msg.ConversationID})
		if bErr == nil {
			members := membersMap[msg.ConversationID]
			memberIDs := make([]uuid.UUID, len(members))
			for i := range members {
				memberIDs[i] = members[i].ID
			}
			var totalUnreadMap map[uuid.UUID]uint64
			totalUnreadMap, bErr = chat.CountTotalUnreadForUsersClient(ctx, conn, memberIDs)
			if bErr == nil {
				for i := range members {
					memberID := members[i].ID
					memberReactions := callerReactions
					if memberID != authUser.ID {
						memberReactions = chat.PersonalizeReactionSummaries(callerReactions, memberID)
					}
					if memberReactions == nil {
						memberReactions = []chat.ChatReactionSummaryJSON{}
					}
					st.Realtime.PublishChat(realtime.ChatStreamEvent{
						RecipientUserID: memberID,
						Kind:            "message_reaction_updated",
						TotalUnread:     totalUnreadMap[memberID],
						ConversationID:  uuidPtr(msg.ConversationID),
						MessageID:       uuidPtr(messageID),
						ActorUserID:     uuidPtr(authUser.ID),
						Emoji:           strPtr(emoji),
						Reacted:         boolPtr(reacted),
						Reactions:       memberReactions,
					})
				}
			}
		}
		if bErr != nil {
			slog.Warn("Post-commit reaction SSE broadcast failed; returning committed toggle",
				"conversation_id", msg.ConversationID,
				"message_id", messageID,
				"error", bErr.Message,
			)
		}
	}

	apperr.WriteExpressJSON(w, http.StatusOK, toggleReactionResponse{
		ConversationID: msg.ConversationID,
		MessageID:      messageID,
		Emoji:          emoji,
		Reacted:        reacted,
		Reactions:      callerReactions,
	})
	return nil
}
