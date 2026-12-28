// Package chathandler implements real-time 1-on-1 direct messaging, group chat,
// post forwarding, unread counters, group avatars, member nicknames, attachments,
// emoji reactions, sticker catalog, foreground online presence, and live SSE streams
// (/api/chat/*), ported from rust/app/src/units/util/handlers/chat.rs.
package chathandler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

const (
	defaultUsersLimit              int64 = 20
	maxUsersLimit                  int64 = 50
	defaultConversationsLimit      int64 = 50
	maxConversationsLimit          int64 = 100
	defaultMessagesLimit           int64 = 50
	maxMessagesLimit               int64 = 100
	maxForwardTargets                    = 50
	maxPresenceQueryUserIDs              = 100
	sseKeepAliveSecs                     = 15
	maxChatAttachmentsPerMessage         = 5
	maxChatAttachmentFileBytes           = 50 * 1024 * 1024
	maxChatAttachmentTotalBytes          = 100 * 1024 * 1024
	maxChatAttachmentContentBytes        = 32 * 1024
	maxChatReplyIDBytes                  = 256
	maxGroupAvatarBytes                  = 5 * 1024 * 1024
	localStreamChunkBytes                = 64 * 1024
	multipartReadChunkBytes              = 32 * 1024
	backgroundTaskTimeout                = 10 * time.Second
	cacheControlStickersPublic           = "public, max-age=3600"
	cacheControlChatSSE                  = "private, no-store, no-cache, no-transform"
	cacheControlAttachmentDownload       = "private, max-age=3600"
	exposeAttachmentHeaders              = "Content-Disposition, Content-Length, Content-Range, Accept-Ranges"
	stickerRateLimitedError              = "STICKER_RATE_LIMITED"
	stickerRateLimitedMessage            = "Bạn gửi sticker hơi nhanh, chờ một chút nhé"
)

// RegisterJSONRoutes registers the 14 JSON REST chat endpoints (13 path patterns)
// mounted under the standard JSON body-limit and compression middleware group.
func RegisterJSONRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/chat/stickers", func(w http.ResponseWriter, r *http.Request) {
		listStickers(w, r, st)
	})
	mux.HandleFunc("GET /api/chat/users", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return searchUsers(w, r, st)
	}))
	mux.HandleFunc("GET /api/chat/presence", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return getPresence(w, r, st)
	}))
	mux.HandleFunc("POST /api/chat/presence/heartbeat", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return presenceHeartbeat(w, r, st)
	}))
	mux.HandleFunc("GET /api/chat/conversations", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return listConversations(w, r, st)
	}))
	mux.HandleFunc("POST /api/chat/direct", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return createOrGetDirect(w, r, st)
	}))
	mux.HandleFunc("POST /api/chat/groups", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return createGroup(w, r, st)
	}))
	mux.HandleFunc("POST /api/chat/conversations/{id}/members", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return addGroupMembers(w, r, st)
	}))
	mux.HandleFunc("PATCH /api/chat/conversations/{id}/members/{member_id}/nickname", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return updateMemberNickname(w, r, st)
	}))
	mux.HandleFunc("GET /api/chat/conversations/{id}/messages", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return listMessages(w, r, st)
	}))
	mux.HandleFunc("POST /api/chat/conversations/{id}/messages", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return sendMessage(w, r, st)
	}))
	mux.HandleFunc("POST /api/chat/conversations/{id}/read", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return markConversationRead(w, r, st)
	}))
	mux.HandleFunc("POST /api/chat/messages/{id}/reactions", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return toggleMessageReaction(w, r, st)
	}))
	mux.HandleFunc("POST /api/chat/forward-post", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return forwardPost(w, r, st)
	}))
}

// RegisterUploadRoutes registers the 3 chat upload/avatar endpoints (2 path patterns)
// mounted without the outer JSON body-limit middleware (explicit streaming caps enforced).
func RegisterUploadRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("POST /api/chat/conversations/{id}/attachments", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return uploadChatAttachments(w, r, st)
	}))
	mux.HandleFunc("POST /api/chat/conversations/{id}/avatar", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return uploadGroupAvatar(w, r, st)
	}))
	mux.HandleFunc("DELETE /api/chat/conversations/{id}/avatar", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return deleteGroupAvatar(w, r, st)
	}))
}

// RegisterDownloadRoutes registers the authenticated streaming attachment download endpoint
// (mounted outside compression so binary payloads are not re-compressed and Content-Length is preserved).
func RegisterDownloadRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/chat/attachments/{id}/download", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return downloadChatAttachment(w, r, st)
	}))
}

// RegisterSSERoutes registers the long-lived SSE chat & presence stream endpoints
// (/api/chat/stream canonical and /api/chat/events compatibility alias).
func RegisterSSERoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/chat/stream", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return streamChat(w, r, st)
	}))
	mux.HandleFunc("GET /api/chat/events", wrapAppHandler(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return streamChat(w, r, st)
	}))
}

func wrapAppHandler(fn func(http.ResponseWriter, *http.Request) *apperr.AppError) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if appErr := fn(w, r); appErr != nil {
			writeAppErrorForRequest(w, r, appErr)
		}
	}
}

func writeAppErrorForRequest(w http.ResponseWriter, r *http.Request, appErr *apperr.AppError) {
	if r == nil || r.Method != http.MethodHead {
		appErr.WriteResponse(w)
		return
	}
	var payload any
	status := appErr.StatusCode()
	switch appErr.Kind {
	case apperr.KindAuthError:
		payload = apperr.AuthErrorBody{Error: appErr.Message}
	case apperr.KindInternal:
		slog.Error("Internal server error", "error", appErr.Message)
		payload = apperr.FallbackErrorBody{Title: "Not Found", Message: appErr.Message}
	default:
		payload = apperr.StatusMessageError{Status: status, Message: appErr.Message}
	}
	writeJSONForRequest(w, r, status, payload)
}

func writeJSONForRequest(w http.ResponseWriter, r *http.Request, status int, payload any) {
	if r == nil || r.Method != http.MethodHead {
		apperr.WriteExpressJSON(w, status, payload)
		return
	}
	body, err := apperr.MarshalJSONNoEscape(payload)
	if err != nil {
		msgBytes, _ := apperr.MarshalJSONNoEscape(err.Error())
		if len(msgBytes) == 0 {
			msgBytes = []byte(`"internal"`)
		}
		body = []byte(fmt.Sprintf(`{"title":"Not Found","message":%s}`, string(msgBytes)))
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", apperr.ComputeWeakETag(body))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
}

func tokenSecret(st *state.AppState) string {
	if st == nil || st.Config == nil {
		return ""
	}
	return st.Config.AccessTokenSecret
}

func authenticateBearer(r *http.Request, st *state.AppState) (middleware.JwtUser, *apperr.AppError) {
	return middleware.AuthenticateRequest(r, tokenSecret(st))
}

func authenticateHeaderOrQueryToken(headers http.Header, queryToken *string, secret string) (middleware.JwtUser, *apperr.AppError) {
	var token string
	if hdrTok, ok := middleware.ExtractBearerToken(headers.Get("Authorization")); ok {
		token = hdrTok
	} else if queryToken != nil {
		if trimmed := strings.TrimSpace(*queryToken); trimmed != "" {
			token = trimmed
		}
	}
	if token == "" {
		return middleware.JwtUser{}, apperr.StatusMessage(http.StatusUnauthorized, "User is not authorized or token is missing")
	}
	return middleware.VerifyJWT(token, secret)
}

func queryFirstParam(rawQuery, key string) *string {
	if rawQuery == "" {
		return nil
	}
	q, _ := url.ParseQuery(rawQuery)
	vals, ok := q[key]
	if !ok || len(vals) == 0 {
		return nil
	}
	v := vals[0]
	return &v
}

func authenticateHeaderOrQueryRequest(r *http.Request, st *state.AppState) (middleware.JwtUser, *apperr.AppError) {
	var rawQuery string
	if r != nil && r.URL != nil {
		rawQuery = r.URL.RawQuery
	}
	return authenticateHeaderOrQueryToken(r.Header, queryFirstParam(rawQuery, "token"), tokenSecret(st))
}

func parseQueryValues(r *http.Request) (url.Values, *apperr.AppError) {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return url.Values{}, nil
	}
	// Match url::form_urlencoded::parse (lossy percent-decoding without failing on unrelated bad escapes).
	q, _ := url.ParseQuery(r.URL.RawQuery)
	return q, nil
}

func parseOptionalInt64Query(q url.Values, key string) (*int64, *apperr.AppError) {
	vals, ok := q[key]
	if !ok || len(vals) == 0 {
		return nil, nil
	}
	n, err := strconv.ParseInt(vals[0], 10, 64)
	if err != nil {
		return nil, apperr.StatusMessage(http.StatusBadRequest, fmt.Sprintf("Failed to deserialize query string: invalid %s", key))
	}
	return &n, nil
}

func acquireConn(ctx context.Context, st *state.AppState) (*pgxpool.Conn, *apperr.AppError) {
	if st == nil || st.DB == nil {
		return nil, apperr.Internal("Database pool is not initialized")
	}
	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return conn, nil
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func trimmedNonEmptyPtr(p *string) *string {
	if p == nil {
		return nil
	}
	t := strings.TrimSpace(*p)
	if t == "" {
		return nil
	}
	return &t
}

func toASCIILower(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

func strPtr(s string) *string { return &s }

func uuidPtr(u uuid.UUID) *uuid.UUID { return &u }

func boolPtr(b bool) *bool { return &b }

func parseUniqueUUIDs(rawIDs []string, model string) ([]uuid.UUID, *apperr.AppError) {
	seen := make(map[uuid.UUID]struct{}, len(rawIDs))
	parsed := make([]uuid.UUID, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id, appErr := base.ParseUUIDID(raw, model)
		if appErr != nil {
			return nil, appErr
		}
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			parsed = append(parsed, id)
		}
	}
	return parsed, nil
}

// prepareForwardTargets parses, deduplicates (merging authorDMTarget into DM recipients),
// excludes self, and enforces 1..=maxForwardTargets bounds strictly before any DB writes.
func prepareForwardTargets(
	authUserID uuid.UUID,
	authorDMTarget *uuid.UUID,
	rawConvIDs []string,
	rawRecipientIDs []string,
) ([]uuid.UUID, []uuid.UUID, *apperr.AppError) {
	explicitConvIDs, appErr := parseUniqueUUIDs(rawConvIDs, "Conversation")
	if appErr != nil {
		return nil, nil, appErr
	}
	parsedRecipientIDs, appErr := parseUniqueUUIDs(rawRecipientIDs, "User")
	if appErr != nil {
		return nil, nil, appErr
	}

	extra := 0
	if authorDMTarget != nil {
		extra = 1
	}
	dmRecipientIDs := make([]uuid.UUID, 0, len(parsedRecipientIDs)+extra)
	seenDM := make(map[uuid.UUID]struct{}, len(parsedRecipientIDs)+extra)

	if authorDMTarget != nil && *authorDMTarget != authUserID {
		seenDM[*authorDMTarget] = struct{}{}
		dmRecipientIDs = append(dmRecipientIDs, *authorDMTarget)
	}
	for _, uid := range parsedRecipientIDs {
		if uid == authUserID {
			continue
		}
		if _, exists := seenDM[uid]; !exists {
			seenDM[uid] = struct{}{}
			dmRecipientIDs = append(dmRecipientIDs, uid)
		}
	}

	totalTargets := len(explicitConvIDs) + len(dmRecipientIDs)
	if totalTargets == 0 {
		return nil, nil, apperr.StatusMessage(http.StatusBadRequest, "At least one target conversation or recipient is required")
	}
	if totalTargets > maxForwardTargets {
		return nil, nil, apperr.StatusMessage(
			http.StatusBadRequest,
			fmt.Sprintf("Cannot forward to more than %d conversations at once", maxForwardTargets),
		)
	}
	return explicitConvIDs, dmRecipientIDs, nil
}

// ResolveChatUserClient loads userID using q and converts it into a ChatUserDirectoryJSON,
// returning 401 "User account not found" when the user row does not exist.
// Exported for wiring into callshandler.
func ResolveChatUserClient(ctx context.Context, q base.DBTX, userID uuid.UUID) (chat.ChatUserDirectoryJSON, *apperr.AppError) {
	u, appErr := user.FindByIDClient(ctx, q, userID)
	if appErr != nil {
		return chat.ChatUserDirectoryJSON{}, appErr
	}
	if u == nil {
		return chat.ChatUserDirectoryJSON{}, apperr.StatusMessage(http.StatusUnauthorized, "User account not found")
	}
	return chat.FromUser(u), nil
}

func resolveChatUser(ctx context.Context, st *state.AppState, userID uuid.UUID) (chat.ChatUserDirectoryJSON, *apperr.AppError) {
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return chat.ChatUserDirectoryJSON{}, appErr
	}
	defer conn.Release()
	return ResolveChatUserClient(ctx, conn, userID)
}

// RequireConversationMemberClient verifies that convID exists (404) and userID is a member (403).
// Exported for wiring into callshandler.
func RequireConversationMemberClient(ctx context.Context, q base.DBTX, convID, userID uuid.UUID) (*chat.ChatConversationDoc, *apperr.AppError) {
	conv, appErr := chat.FindConversationByIDClient(ctx, q, convID)
	if appErr != nil {
		return nil, appErr
	}
	if conv == nil {
		return nil, apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
	}
	isMember, appErr := chat.IsMemberClient(ctx, q, convID, userID)
	if appErr != nil {
		return nil, appErr
	}
	if !isMember {
		return nil, apperr.StatusMessage(http.StatusForbidden, "You are not a member of this conversation")
	}
	return conv, nil
}

func requireConversationMember(ctx context.Context, st *state.AppState, convID, userID uuid.UUID) (*chat.ChatConversationDoc, *apperr.AppError) {
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return nil, appErr
	}
	defer conn.Release()
	return RequireConversationMemberClient(ctx, conn, convID, userID)
}

func buildSharedPostInsertClient(ctx context.Context, q base.DBTX, p *post.PostDoc) (chat.SharedPostInsert, *apperr.AppError) {
	var authorUsername, authorFullName string
	if p.UserID != nil {
		author, appErr := user.FindByIDClient(ctx, q, *p.UserID)
		if appErr != nil {
			return chat.SharedPostInsert{}, appErr
		}
		if author != nil {
			authorUsername = author.Username
			if strings.TrimSpace(author.FullName) == "" {
				authorFullName = author.Username
			} else {
				authorFullName = author.FullName
			}
		}
	}
	cats := make([]string, len(p.Categories))
	copy(cats, p.Categories)
	return chat.SharedPostInsert{
		ID:             p.ID,
		Slug:           p.Slug,
		Title:          p.Title,
		Description:    p.Description,
		Image:          user.SanitizeImageURL(p.Image),
		Categories:     cats,
		AuthorUsername: authorUsername,
		AuthorFullName: authorFullName,
	}, nil
}

func buildSharedPostInsert(ctx context.Context, st *state.AppState, p *post.PostDoc) (chat.SharedPostInsert, *apperr.AppError) {
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return chat.SharedPostInsert{}, appErr
	}
	defer conn.Release()
	return buildSharedPostInsertClient(ctx, conn, p)
}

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
	unreadMap, appErr := chat.CountUnreadPerMemberClient(ctx, q, conv.ID)
	if appErr != nil {
		return chat.ChatConversationViewJSON{}, appErr
	}
	return conv.ToViewJSON(viewerUserID, members, unreadMap[viewerUserID]), nil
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
	if kind == "message_created" && st != nil && st.Redis != nil {
		for _, uid := range memberIDs {
			redisclient.SetUint64(ctx, st.Redis, redisclient.KeyChatUnread(uid), unreadMap[uid].Total, redisclient.TTLUnread)
		}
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
	unreadMap, appErr := chat.CountUnreadPerMemberClient(ctx, q, conv.ID)
	if appErr != nil {
		return nil, chat.ChatConversationViewJSON{}, appErr
	}
	return members, conv.ToViewJSON(callerID, members, unreadMap[callerID]), nil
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

// GET /api/chat/stickers (public) — static sticker pack catalog pointing to shared canonical CDN URLs.
func listStickers(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	baseURL := ""
	if st != nil {
		baseURL = st.Config.StickerBaseURL()
	} else {
		baseURL = stickers.ResolveStickerBaseURL("")
	}
	catalog := stickers.BuildStickerCatalogResponse(baseURL)
	apperr.SetCacheControl(w, cacheControlStickersPublic)
	writeJSONForRequest(w, r, http.StatusOK, catalog)
}

// GET /api/chat/users?q=&limit=20 — search community directory excluding caller.
func searchUsers(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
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
	limit := defaultUsersLimit
	if limitPtr != nil {
		limit = *limitPtr
	}
	limit = clampInt64(limit, 1, maxUsersLimit)

	var searchQ *string
	if vals, ok := qv["q"]; ok && len(vals) > 0 {
		v := vals[0]
		searchQ = &v
	}

	docs, appErr := user.SearchDirectory(r.Context(), st.DB, authUser.ID, searchQ, limit)
	if appErr != nil {
		return appErr
	}
	users := make([]chat.ChatUserDirectoryJSON, 0, len(docs))
	for i := range docs {
		users = append(users, chat.FromUser(&docs[i]))
	}
	chat.HydrateDirectoryUsers(st.Presence, users)

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	writeJSONForRequest(w, r, http.StatusOK, chatUsersResponse{Users: users})
	return nil
}
