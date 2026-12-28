// Package callshandler implements LiveKit 1-1 and group video/audio calling REST endpoints,
// the signed webhook receiver, SSE call event fan-out, and the shutdown-aware stale-call reaper
// (/api/chat/calls/*, /api/chat/conversations/{id}/call/*, /api/livekit/webhook).
//
// Port of rust/app/src/units/util/handlers/calls.rs.
package callshandler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/livekit"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/call"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const (
	reaperInterval         = 15 * time.Second
	ringingTimeoutSecs     = int64(45)
	emptyActiveTimeoutSecs = int64(120)

	codeLiveKitNotConfigured = "LIVEKIT_NOT_CONFIGURED"
	msgLiveKitNotConfigured  = "Video/audio calling is not configured on this server"

	codeCallAlreadyEnded = "CALL_ALREADY_ENDED"
	msgCallAlreadyEnded  = "Call has already ended"
)

// ChatBridge exposes the 3 chat-handler helpers required by callshandler
// (mirroring rust/app/src/units/util/handlers/calls.rs:33-36) without creating
// a compile-time dependency on internal/handlers/chathandler.
type ChatBridge interface {
	BroadcastAndLoadConversationWithClient(
		ctx context.Context,
		st *state.AppState,
		q base.DBTX,
		conv *chat.ChatConversationDoc,
		callerID uuid.UUID,
		kind string,
		message *chat.ChatMessageViewJSON,
	) (chat.ChatConversationViewJSON, *apperr.AppError)

	RequireConversationMemberClient(
		ctx context.Context,
		q base.DBTX,
		convID, userID uuid.UUID,
	) (*chat.ChatConversationDoc, *apperr.AppError)

	ResolveChatUserClient(
		ctx context.Context,
		q base.DBTX,
		userID uuid.UUID,
	) (chat.ChatUserDirectoryJSON, *apperr.AppError)
}

// RegisterJSONRoutes registers all 8 authenticated calling JSON REST endpoints on mux
// (normalized to lowercase by ExpressApp; Go 1.22+ ServeMux also dispatches HEAD on GET patterns).
// Callers mount this mux under the standard 100 KiB JSON middleware stack.
func RegisterJSONRoutes(mux *http.ServeMux, st *state.AppState, bridge ChatBridge) {
	mux.HandleFunc("GET /api/chat/calls/config", func(w http.ResponseWriter, r *http.Request) {
		getCallConfig(w, r, st)
	})
	mux.HandleFunc("GET /api/chat/calls/active", func(w http.ResponseWriter, r *http.Request) {
		listActiveCalls(w, r, st)
	})
	mux.HandleFunc("GET /api/chat/conversations/{id}/call/active", func(w http.ResponseWriter, r *http.Request) {
		getConversationActiveCall(w, r, st, bridge)
	})
	mux.HandleFunc("POST /api/chat/conversations/{id}/call/start", func(w http.ResponseWriter, r *http.Request) {
		startOrJoinCall(w, r, st, bridge)
	})
	mux.HandleFunc("POST /api/chat/calls/{call_id}/join", func(w http.ResponseWriter, r *http.Request) {
		joinCall(w, r, st, bridge)
	})
	mux.HandleFunc("POST /api/chat/calls/{call_id}/decline", func(w http.ResponseWriter, r *http.Request) {
		declineCall(w, r, st, bridge)
	})
	mux.HandleFunc("POST /api/chat/calls/{call_id}/leave", func(w http.ResponseWriter, r *http.Request) {
		leaveCall(w, r, st, bridge)
	})
	mux.HandleFunc("POST /api/chat/calls/{call_id}/end", func(w http.ResponseWriter, r *http.Request) {
		endCall(w, r, st, bridge)
	})
}

// JSONRoutes returns a new *http.ServeMux with all 8 authenticated calling JSON routes registered.
func JSONRoutes(st *state.AppState, bridge ChatBridge) *http.ServeMux {
	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st, bridge)
	return mux
}

// RegisterWebhookRoutes registers the raw-body LiveKit Server webhook endpoint on mux.
// Enforces the 256 KiB body limit (middleware.LiveKitWebhookBodyLimitBytes) directly as well as
// when wrapped with BodyLimitMiddleware(middleware.LiveKitWebhookBodyLimitBytes).
func RegisterWebhookRoutes(mux *http.ServeMux, st *state.AppState, bridge ChatBridge) {
	mux.HandleFunc("POST /api/livekit/webhook", func(w http.ResponseWriter, r *http.Request) {
		livekitWebhook(w, r, st, bridge)
	})
}

// WebhookRoutes returns a new *http.ServeMux with the LiveKit webhook route registered.
func WebhookRoutes(st *state.AppState, bridge ChatBridge) *http.ServeMux {
	mux := http.NewServeMux()
	RegisterWebhookRoutes(mux, st, bridge)
	return mux
}

type startCallRequest struct {
	CallType *string
}

type codedErrorResponse struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type callConfigResponse struct {
	Configured bool    `json:"configured"`
	LiveKitURL *string `json:"livekitUrl,omitempty"`
}

type activeCallsResponse struct {
	Calls []call.ChatCallViewJSON `json:"calls"`
}

type optionalCallResponse struct {
	Call *call.ChatCallViewJSON `json:"call"`
}

type singleCallResponse struct {
	Call call.ChatCallViewJSON `json:"call"`
}

type callTokenResponse struct {
	Call           call.ChatCallViewJSON `json:"call"`
	LiveKitURL     string                `json:"livekitUrl"`
	Token          string                `json:"token"`
	RoomName       string                `json:"roomName"`
	Identity       string                `json:"identity"`
	JoinedExisting bool                  `json:"joinedExisting"`
}

type webhookOkResponse struct {
	OK bool `json:"ok"`
}

func privateJSON(w http.ResponseWriter, status int, payload any) {
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, status, payload)
}

func writeLiveKitNotConfigured(w http.ResponseWriter) {
	privateJSON(w, http.StatusServiceUnavailable, codedErrorResponse{
		Status:  http.StatusServiceUnavailable,
		Code:    codeLiveKitNotConfigured,
		Message: msgLiveKitNotConfigured,
	})
}

func writeCallAlreadyEnded(w http.ResponseWriter) {
	privateJSON(w, http.StatusConflict, codedErrorResponse{
		Status:  http.StatusConflict,
		Code:    codeCallAlreadyEnded,
		Message: msgCallAlreadyEnded,
	})
}

func tokenUserFromChat(u chat.ChatUserDirectoryJSON) livekit.TokenUser {
	return livekit.TokenUser{
		ID:        u.ID,
		Username:  u.Username,
		FullName:  u.FullName,
		AvatarURL: u.AvatarURL,
	}
}

func decodeStartCallRequest(r *http.Request) (startCallRequest, *apperr.AppError) {
	raw, appErr := apperr.DecodeAppJSON[json.RawMessage](r)
	if appErr != nil {
		return startCallRequest{}, appErr
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return startCallRequest{}, apperr.BadRequest("invalid type: expected JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return startCallRequest{}, apperr.BadRequest(err.Error())
	}
	var out startCallRequest
	if rawCallType, ok := fields["callType"]; ok {
		ctTrimmed := bytes.TrimSpace(rawCallType)
		if !bytes.Equal(ctTrimmed, []byte("null")) {
			var s string
			if err := json.Unmarshal(ctTrimmed, &s); err != nil {
				return startCallRequest{}, apperr.BadRequest(err.Error())
			}
			out.CallType = &s
		}
	}
	return out, nil
}

func resolveInitiatorFallbackIfMissing(
	ctx context.Context,
	q base.DBTX,
	initiatorID uuid.UUID,
	convMembers []chat.ChatParticipantJSON,
	participants []call.ChatCallParticipantViewJSON,
) (*chat.ChatUserDirectoryJSON, *apperr.AppError) {
	for i := range convMembers {
		if convMembers[i].ID == initiatorID {
			return nil, nil
		}
	}
	for i := range participants {
		if participants[i].UserID == initiatorID {
			return nil, nil
		}
	}
	u, appErr := user.FindByIDClient(ctx, q, initiatorID)
	if appErr != nil || u == nil {
		return nil, appErr
	}
	dto := chat.FromUser(u)
	return &dto, nil
}

func loadCallViewForViewerClient(
	ctx context.Context,
	st *state.AppState,
	q base.DBTX,
	conv *chat.ChatConversationDoc,
	c *call.ChatCallDoc,
	viewerUserID uuid.UUID,
) (call.ChatCallViewJSON, *apperr.AppError) {
	membersMap, appErr := chat.ListMembersForConversationsClient(ctx, q, []uuid.UUID{conv.ID})
	if appErr != nil {
		return call.ChatCallViewJSON{}, appErr
	}
	chat.HydrateParticipantsMap(st.Presence, membersMap)
	convMembers := membersMap[conv.ID]

	participantsMap, appErr := call.ListParticipantsForCallsClient(ctx, q, []uuid.UUID{c.ID})
	if appErr != nil {
		return call.ChatCallViewJSON{}, appErr
	}
	participants := participantsMap[c.ID]

	fallback, appErr := resolveInitiatorFallbackIfMissing(ctx, q, c.InitiatorID, convMembers, participants)
	if appErr != nil {
		return call.ChatCallViewJSON{}, appErr
	}
	return c.ToViewJSON(conv, viewerUserID, convMembers, participants, fallback), nil
}

// broadcastCallEventWithClient broadcasts a viewer-tailored SSE call_started / call_updated / call_ended
// event to every member of conv (with accurate totalUnread) and returns the caller's tailored ChatCallViewJSON.
func broadcastCallEventWithClient(
	ctx context.Context,
	st *state.AppState,
	q base.DBTX,
	conv *chat.ChatConversationDoc,
	c *call.ChatCallDoc,
	callerID *uuid.UUID,
	kind string,
) (call.ChatCallViewJSON, *apperr.AppError) {
	membersMap, appErr := chat.ListMembersForConversationsClient(ctx, q, []uuid.UUID{conv.ID})
	if appErr != nil {
		return call.ChatCallViewJSON{}, appErr
	}
	chat.HydrateParticipantsMap(st.Presence, membersMap)
	convMembers := membersMap[conv.ID]

	participantsMap, appErr := call.ListParticipantsForCallsClient(ctx, q, []uuid.UUID{c.ID})
	if appErr != nil {
		return call.ChatCallViewJSON{}, appErr
	}
	participants := participantsMap[c.ID]

	fallback, appErr := resolveInitiatorFallbackIfMissing(ctx, q, c.InitiatorID, convMembers, participants)
	if appErr != nil {
		return call.ChatCallViewJSON{}, appErr
	}

	memberIDs := make([]uuid.UUID, len(convMembers))
	for i := range convMembers {
		memberIDs[i] = convMembers[i].ID
	}
	totalUnreadMap, appErr := chat.CountTotalUnreadForUsersClient(ctx, q, memberIDs)
	if appErr != nil {
		return call.ChatCallViewJSON{}, appErr
	}

	var callerView *call.ChatCallViewJSON
	for i := range convMembers {
		member := &convMembers[i]
		totalUnread := totalUnreadMap[member.ID]
		view := c.ToViewJSON(conv, member.ID, convMembers, participants, fallback)
		if callerID != nil && *callerID == member.ID {
			cp := view
			callerView = &cp
		}
		convID := conv.ID
		st.Realtime.PublishChat(realtime.ChatStreamEvent{
			RecipientUserID: member.ID,
			Kind:            kind,
			TotalUnread:     totalUnread,
			ConversationID:  &convID,
			Call:            view,
		})
	}

	if callerView != nil {
		return *callerView, nil
	}
	fallbackViewer := c.InitiatorID
	if callerID != nil {
		fallbackViewer = *callerID
	}
	return c.ToViewJSON(conv, fallbackViewer, convMembers, participants, fallback), nil
}

// finalizeAndBroadcastCall persists the single idempotent Vietnamese call summary chat message,
// broadcasts message_created, and broadcasts call_ended with up-to-date totalUnread to all members.
func finalizeAndBroadcastCall(
	ctx context.Context,
	st *state.AppState,
	bridge ChatBridge,
	q base.DBTX,
	conv *chat.ChatConversationDoc,
	finalizedCall *call.ChatCallDoc,
	callerID *uuid.UUID,
) call.ChatCallViewJSON {
	summaryText := call.FormatCallSummaryMessage(finalizedCall)
	preview := chat.MakeMessagePreview(summaryText, nil)

	initiatorDoc, appErr := user.FindByIDClient(ctx, q, finalizedCall.InitiatorID)
	switch {
	case appErr != nil:
		slog.Warn("Failed loading initiator for call summary message",
			"call_id", finalizedCall.ID.String(),
			"error", appErr,
		)
	case initiatorDoc == nil:
		slog.Warn("Call initiator user missing; skipping summary message insert",
			"call_id", finalizedCall.ID.String(),
			"initiator_id", finalizedCall.InitiatorID.String(),
		)
	default:
		sender := chat.FromUser(initiatorDoc)
		msgDoc, updatedConv, insertErr := chat.InsertMessageAndTouchConversationClient(
			ctx,
			q,
			finalizedCall.ConversationID,
			&sender,
			summaryText,
			nil,
			nil,
			nil,
			preview,
		)
		if insertErr != nil {
			slog.Warn("Failed to insert call summary message after atomic call finalization",
				"call_id", finalizedCall.ID.String(),
				"conversation_id", finalizedCall.ConversationID.String(),
				"error", insertErr,
			)
		} else {
			senderNickname, nickErr := chat.GetMemberNicknameClient(ctx, q, finalizedCall.ConversationID, finalizedCall.InitiatorID)
			if nickErr != nil {
				senderNickname = nil
			}
			stickerBaseURL := st.Config.StickerBaseURL()
			msgView := msgDoc.ToViewJSONFull(senderNickname, nil, nil, stickerBaseURL)
			if bridge == nil {
				slog.Warn("Post-commit call summary message broadcast skipped: nil chat bridge",
					"call_id", finalizedCall.ID.String(),
					"conversation_id", finalizedCall.ConversationID.String(),
				)
			} else if _, bErr := bridge.BroadcastAndLoadConversationWithClient(
				ctx,
				st,
				q,
				updatedConv,
				finalizedCall.InitiatorID,
				"message_created",
				&msgView,
			); bErr != nil {
				slog.Warn("Post-commit call summary message broadcast failed",
					"call_id", finalizedCall.ID.String(),
					"conversation_id", finalizedCall.ConversationID.String(),
					"error", bErr,
				)
			}
		}
	}

	view, bErr := broadcastCallEventWithClient(ctx, st, q, conv, finalizedCall, callerID, "call_ended")
	if bErr != nil {
		slog.Warn("Post-commit call_ended broadcast/reload failed; returning fallback view",
			"call_id", finalizedCall.ID.String(),
			"error", bErr,
		)
		fallbackViewer := finalizedCall.InitiatorID
		if callerID != nil {
			fallbackViewer = *callerID
		}
		return finalizedCall.ToViewJSON(conv, fallbackViewer, nil, nil, nil)
	}
	return view
}

// GET /api/chat/calls/config — report whether LiveKit calling is configured (never exposes key/secret).
func getCallConfig(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if _, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret); appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	var payload callConfigResponse
	if st.Config.LiveKit != nil {
		lkURL := st.Config.LiveKit.URL
		payload = callConfigResponse{
			Configured: true,
			LiveKitURL: &lkURL,
		}
	}
	privateJSON(w, http.StatusOK, payload)
}

// GET /api/chat/calls/active — list all live (ringing | active) calls in caller's conversations.
func listActiveCalls(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	ctx := r.Context()
	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}
	defer conn.Release()

	liveRows, appErr := call.ListLiveForUserClient(ctx, conn, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if len(liveRows) == 0 {
		privateJSON(w, http.StatusOK, activeCallsResponse{Calls: []call.ChatCallViewJSON{}})
		return
	}

	convIDs := make([]uuid.UUID, len(liveRows))
	callIDs := make([]uuid.UUID, len(liveRows))
	for i := range liveRows {
		convIDs[i] = liveRows[i].Conversation.ID
		callIDs[i] = liveRows[i].Call.ID
	}
	membersMap, appErr := chat.ListMembersForConversationsClient(ctx, conn, convIDs)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	chat.HydrateParticipantsMap(st.Presence, membersMap)

	participantsMap, appErr := call.ListParticipantsForCallsClient(ctx, conn, callIDs)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	var missingInitiators []uuid.UUID
	for i := range liveRows {
		c := &liveRows[i].Call
		conv := &liveRows[i].Conversation
		members := membersMap[conv.ID]
		participants := participantsMap[c.ID]
		found := false
		for j := range members {
			if members[j].ID == c.InitiatorID {
				found = true
				break
			}
		}
		if !found {
			for j := range participants {
				if participants[j].UserID == c.InitiatorID {
					found = true
					break
				}
			}
		}
		if !found && !slices.Contains(missingInitiators, c.InitiatorID) {
			missingInitiators = append(missingInitiators, c.InitiatorID)
		}
	}

	fallbackMap := make(map[uuid.UUID]chat.ChatUserDirectoryJSON, len(missingInitiators))
	if len(missingInitiators) > 0 {
		users, appErr := user.FindByIDs(ctx, conn, missingInitiators)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
		for i := range users {
			fallbackMap[users[i].ID] = chat.FromUser(&users[i])
		}
	}

	calls := make([]call.ChatCallViewJSON, len(liveRows))
	for i := range liveRows {
		c := &liveRows[i].Call
		conv := &liveRows[i].Conversation
		var fb *chat.ChatUserDirectoryJSON
		if v, ok := fallbackMap[c.InitiatorID]; ok {
			cp := v
			fb = &cp
		}
		calls[i] = c.ToViewJSON(conv, authUser.ID, membersMap[conv.ID], participantsMap[c.ID], fb)
	}

	privateJSON(w, http.StatusOK, activeCallsResponse{Calls: calls})
}

// GET /api/chat/conversations/{id}/call/active — fetch active/ringing call for a conversation, or null.
func getConversationActiveCall(w http.ResponseWriter, r *http.Request, st *state.AppState, bridge ChatBridge) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	convID, appErr := base.ParseUUIDID(r.PathValue("id"), "Conversation")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if bridge == nil {
		apperr.Internal("chat bridge is not configured").WriteResponse(w)
		return
	}

	ctx := r.Context()
	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}
	defer conn.Release()

	conv, appErr := bridge.RequireConversationMemberClient(ctx, conn, convID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	liveCall, appErr := call.FindLiveForConversationClient(ctx, conn, convID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	var callView *call.ChatCallViewJSON
	if liveCall != nil {
		v, appErr := loadCallViewForViewerClient(ctx, st, conn, conv, liveCall, authUser.ID)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
		callView = &v
	}

	privateJSON(w, http.StatusOK, optionalCallResponse{Call: callView})
}

// POST /api/chat/conversations/{id}/call/start — idempotently start a new call (201) or join existing (200).
func startOrJoinCall(w http.ResponseWriter, r *http.Request, st *state.AppState, bridge ChatBridge) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	rawID := r.PathValue("id")
	// Decode body before ParseUUIDID to match Axum extractor order (AppJson runs before handler body).
	body, appErr := decodeStartCallRequest(r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	convID, appErr := base.ParseUUIDID(rawID, "Conversation")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	callType, appErr := call.ParseCallType(body.CallType)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if bridge == nil {
		apperr.Internal("chat bridge is not configured").WriteResponse(w)
		return
	}

	ctx := r.Context()
	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}
	defer conn.Release()

	conv, appErr := bridge.RequireConversationMemberClient(ctx, conn, convID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	lkCfg := st.Config.LiveKit
	if lkCfg == nil {
		writeLiveKitNotConfigured(w)
		return
	}

	caller, appErr := bridge.ResolveChatUserClient(ctx, conn, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	callDoc, joinedExisting, appErr := call.StartOrJoinClient(ctx, conn, convID, authUser.ID, callType)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	token, appErr := livekit.MintAccessToken(lkCfg, tokenUserFromChat(caller), callDoc.RoomName)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	eventKind := "call_started"
	if joinedExisting {
		eventKind = "call_updated"
	}

	callerID := authUser.ID
	callView, bErr := broadcastCallEventWithClient(ctx, st, conn, conv, callDoc, &callerID, eventKind)
	if bErr != nil {
		slog.Warn("Post-commit call start/join broadcast failed; returning committed call",
			"call_id", callDoc.ID.String(),
			"conversation_id", convID.String(),
			"error", bErr,
		)
		callView = callDoc.ToViewJSON(conv, authUser.ID, nil, nil, &caller)
	}

	status := http.StatusCreated
	if joinedExisting {
		status = http.StatusOK
	}

	privateJSON(w, status, callTokenResponse{
		Call:           callView,
		LiveKitURL:     lkCfg.URL,
		Token:          token,
		RoomName:       callDoc.RoomName,
		Identity:       authUser.ID.String(),
		JoinedExisting: joinedExisting,
	})
}

// POST /api/chat/calls/{call_id}/join — join a live call and mint a LiveKit HS256 access token.
func joinCall(w http.ResponseWriter, r *http.Request, st *state.AppState, bridge ChatBridge) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	callID, appErr := base.ParseUUIDID(r.PathValue("call_id"), "Call")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if bridge == nil {
		apperr.Internal("chat bridge is not configured").WriteResponse(w)
		return
	}

	ctx := r.Context()
	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}
	defer conn.Release()

	existingCall, appErr := call.FindByIDClient(ctx, conn, callID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existingCall == nil {
		apperr.StatusMessage(http.StatusNotFound, "Call not found").WriteResponse(w)
		return
	}

	conv, appErr := bridge.RequireConversationMemberClient(ctx, conn, existingCall.ConversationID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	lkCfg := st.Config.LiveKit
	if lkCfg == nil {
		writeLiveKitNotConfigured(w)
		return
	}

	caller, appErr := bridge.ResolveChatUserClient(ctx, conn, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	outcome, appErr := call.JoinExistingClient(ctx, conn, callID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	var callDoc *call.ChatCallDoc
	switch outcome.Kind {
	case call.JoinCallJoined:
		callDoc = outcome.Call
	case call.JoinCallAlreadyEnded:
		writeCallAlreadyEnded(w)
		return
	default:
		apperr.StatusMessage(http.StatusNotFound, "Call not found").WriteResponse(w)
		return
	}

	token, appErr := livekit.MintAccessToken(lkCfg, tokenUserFromChat(caller), callDoc.RoomName)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	callerID := authUser.ID
	callView, bErr := broadcastCallEventWithClient(ctx, st, conn, conv, callDoc, &callerID, "call_updated")
	if bErr != nil {
		slog.Warn("Post-commit call join broadcast failed; returning committed call",
			"call_id", callDoc.ID.String(),
			"error", bErr,
		)
		callView = callDoc.ToViewJSON(conv, authUser.ID, nil, nil, &caller)
	}

	privateJSON(w, http.StatusOK, callTokenResponse{
		Call:           callView,
		LiveKitURL:     lkCfg.URL,
		Token:          token,
		RoomName:       callDoc.RoomName,
		Identity:       authUser.ID.String(),
		JoinedExisting: true,
	})
}

// POST /api/chat/calls/{call_id}/decline — decline an incoming call (idempotent if already terminal).
func declineCall(w http.ResponseWriter, r *http.Request, st *state.AppState, bridge ChatBridge) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	callID, appErr := base.ParseUUIDID(r.PathValue("call_id"), "Call")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if bridge == nil {
		apperr.Internal("chat bridge is not configured").WriteResponse(w)
		return
	}

	ctx := r.Context()
	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}
	defer conn.Release()

	existingCall, appErr := call.FindByIDClient(ctx, conn, callID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existingCall == nil {
		apperr.StatusMessage(http.StatusNotFound, "Call not found").WriteResponse(w)
		return
	}

	conv, appErr := bridge.RequireConversationMemberClient(ctx, conn, existingCall.ConversationID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	outcome, appErr := call.DeclineClient(ctx, conn, callID, conv.Kind, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	callerID := authUser.ID
	var callView call.ChatCallViewJSON
	switch outcome.Kind {
	case call.CallMutationNotFound:
		apperr.StatusMessage(http.StatusNotFound, "Call not found").WriteResponse(w)
		return
	case call.CallMutationAlreadyTerminal, call.CallMutationNoOp:
		callView, appErr = loadCallViewForViewerClient(ctx, st, conn, conv, outcome.Call, authUser.ID)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
	case call.CallMutationUpdated:
		v, bErr := broadcastCallEventWithClient(ctx, st, conn, conv, outcome.Call, &callerID, "call_updated")
		if bErr != nil {
			slog.Warn("Decline call_updated broadcast failed", "call_id", outcome.Call.ID.String(), "error", bErr)
			v = outcome.Call.ToViewJSON(conv, authUser.ID, nil, nil, nil)
		}
		callView = v
	case call.CallMutationFinalized:
		callView = finalizeAndBroadcastCall(ctx, st, bridge, conn, conv, outcome.Call, &callerID)
	}

	privateJSON(w, http.StatusOK, singleCallResponse{Call: callView})
}

// POST /api/chat/calls/{call_id}/leave — leave a live call (idempotent if already terminal).
func leaveCall(w http.ResponseWriter, r *http.Request, st *state.AppState, bridge ChatBridge) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	callID, appErr := base.ParseUUIDID(r.PathValue("call_id"), "Call")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if bridge == nil {
		apperr.Internal("chat bridge is not configured").WriteResponse(w)
		return
	}

	ctx := r.Context()
	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}
	defer conn.Release()

	existingCall, appErr := call.FindByIDClient(ctx, conn, callID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existingCall == nil {
		apperr.StatusMessage(http.StatusNotFound, "Call not found").WriteResponse(w)
		return
	}

	conv, appErr := bridge.RequireConversationMemberClient(ctx, conn, existingCall.ConversationID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	outcome, appErr := call.LeaveClient(ctx, conn, callID, conv.Kind, authUser.ID, call.CallLeaveExplicit)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	callerID := authUser.ID
	var callView call.ChatCallViewJSON
	switch outcome.Kind {
	case call.CallMutationNotFound:
		apperr.StatusMessage(http.StatusNotFound, "Call not found").WriteResponse(w)
		return
	case call.CallMutationAlreadyTerminal, call.CallMutationNoOp:
		callView, appErr = loadCallViewForViewerClient(ctx, st, conn, conv, outcome.Call, authUser.ID)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
	case call.CallMutationUpdated:
		v, bErr := broadcastCallEventWithClient(ctx, st, conn, conv, outcome.Call, &callerID, "call_updated")
		if bErr != nil {
			slog.Warn("Leave call_updated broadcast failed", "call_id", outcome.Call.ID.String(), "error", bErr)
			v = outcome.Call.ToViewJSON(conv, authUser.ID, nil, nil, nil)
		}
		callView = v
	case call.CallMutationFinalized:
		callView = finalizeAndBroadcastCall(ctx, st, bridge, conn, conv, outcome.Call, &callerID)
	}

	privateJSON(w, http.StatusOK, singleCallResponse{Call: callView})
}

// POST /api/chat/calls/{call_id}/end — end a call (initiator, group admin, or either direct member).
func endCall(w http.ResponseWriter, r *http.Request, st *state.AppState, bridge ChatBridge) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	callID, appErr := base.ParseUUIDID(r.PathValue("call_id"), "Call")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if bridge == nil {
		apperr.Internal("chat bridge is not configured").WriteResponse(w)
		return
	}

	ctx := r.Context()
	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}
	defer conn.Release()

	existingCall, appErr := call.FindByIDClient(ctx, conn, callID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existingCall == nil {
		apperr.StatusMessage(http.StatusNotFound, "Call not found").WriteResponse(w)
		return
	}

	conv, appErr := bridge.RequireConversationMemberClient(ctx, conn, existingCall.ConversationID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	memberRole, appErr := call.GetMemberRoleClient(ctx, conn, conv.ID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if memberRole == nil {
		apperr.StatusMessage(http.StatusForbidden, "You are not a member of this conversation").WriteResponse(w)
		return
	}

	if !call.CanEndCall(conv.Kind, existingCall.InitiatorID, authUser.ID, *memberRole) {
		apperr.StatusMessage(http.StatusForbidden, "Only the call initiator or a group admin can end this call").WriteResponse(w)
		return
	}

	outcome, appErr := call.EndClient(ctx, conn, callID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	callerID := authUser.ID
	var callView call.ChatCallViewJSON
	switch outcome.Kind {
	case call.CallMutationNotFound:
		apperr.StatusMessage(http.StatusNotFound, "Call not found").WriteResponse(w)
		return
	case call.CallMutationAlreadyTerminal, call.CallMutationNoOp, call.CallMutationUpdated:
		callView, appErr = loadCallViewForViewerClient(ctx, st, conn, conv, outcome.Call, authUser.ID)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
	case call.CallMutationFinalized:
		callView = finalizeAndBroadcastCall(ctx, st, bridge, conn, conv, outcome.Call, &callerID)
	}

	privateJSON(w, http.StatusOK, singleCallResponse{Call: callView})
}

type webhookActionKind int

const (
	webhookActionParticipantJoined webhookActionKind = iota + 1
	webhookActionParticipantLeft
	webhookActionRoomFinished
)

type webhookCallAction struct {
	kind     webhookActionKind
	roomName string
	userID   uuid.UUID
}

func parseWebhookAction(payload *livekit.WebhookEvent) (webhookCallAction, bool) {
	if payload == nil || payload.Room == nil {
		return webhookCallAction{}, false
	}
	roomName := strings.TrimSpace(payload.Room.Name)
	if roomName == "" {
		return webhookCallAction{}, false
	}
	parseParticipantID := func() (uuid.UUID, bool) {
		if payload.Participant == nil {
			return uuid.Nil, false
		}
		trimmed := strings.TrimSpace(payload.Participant.Identity)
		if trimmed == "" {
			return uuid.Nil, false
		}
		id, err := uuid.Parse(trimmed)
		if err != nil {
			return uuid.Nil, false
		}
		return id, true
	}
	switch payload.Event {
	case "participant_joined":
		uid, ok := parseParticipantID()
		if !ok {
			return webhookCallAction{}, false
		}
		return webhookCallAction{
			kind:     webhookActionParticipantJoined,
			roomName: roomName,
			userID:   uid,
		}, true
	case "participant_left":
		uid, ok := parseParticipantID()
		if !ok {
			return webhookCallAction{}, false
		}
		return webhookCallAction{
			kind:     webhookActionParticipantLeft,
			roomName: roomName,
			userID:   uid,
		}, true
	case "room_finished":
		return webhookCallAction{
			kind:     webhookActionRoomFinished,
			roomName: roomName,
		}, true
	default:
		return webhookCallAction{}, false
	}
}

// POST /api/livekit/webhook — verify LiveKit HS256 JWT + SHA-256 body digest and sync call state.
func livekitWebhook(w http.ResponseWriter, r *http.Request, st *state.AppState, bridge ChatBridge) {
	var rawBody []byte
	if r.Body != nil {
		reader := http.MaxBytesReader(w, r.Body, middleware.LiveKitWebhookBodyLimitBytes)
		var err error
		rawBody, err = io.ReadAll(reader)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				apperr.PayloadTooLarge("length limit exceeded").WriteResponse(w)
				return
			}
			apperr.BadRequest(err.Error()).WriteResponse(w)
			return
		}
	}

	lkCfg := st.Config.LiveKit
	if lkCfg == nil {
		writeLiveKitNotConfigured(w)
		return
	}

	if _, appErr := livekit.VerifyWebhookRequest(lkCfg, r.Header.Get("Authorization"), rawBody); appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		apperr.BadRequest("Invalid LiveKit webhook payload: expected JSON object").WriteResponse(w)
		return
	}
	var payload livekit.WebhookEvent
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		apperr.BadRequest(fmt.Sprintf("Invalid LiveKit webhook payload: %v", err)).WriteResponse(w)
		return
	}

	action, ok := parseWebhookAction(&payload)
	if !ok {
		apperr.WriteExpressJSON(w, http.StatusOK, webhookOkResponse{OK: true})
		return
	}
	if evtID := strings.TrimSpace(payload.ID); evtID != "" && st.Redis != nil {
		acquired, setOK := redisclient.SetNX(r.Context(), st.Redis, redisclient.KeyLiveKitEvent(evtID), "1", redisclient.TTLLiveKitEvent)
		if setOK && !acquired {
			apperr.WriteExpressJSON(w, http.StatusOK, webhookOkResponse{OK: true})
			return
		}
	}

	ctx := r.Context()
	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}
	defer conn.Release()

	callDoc, appErr := call.FindByRoomNameClient(ctx, conn, action.roomName)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if callDoc == nil {
		apperr.WriteExpressJSON(w, http.StatusOK, webhookOkResponse{OK: true})
		return
	}

	conv, appErr := chat.FindConversationByIDClient(ctx, conn, callDoc.ConversationID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if conv == nil {
		apperr.WriteExpressJSON(w, http.StatusOK, webhookOkResponse{OK: true})
		return
	}

	switch action.kind {
	case webhookActionParticipantJoined:
		isMember, appErr := chat.IsMemberClient(ctx, conn, conv.ID, action.userID)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
		if isMember {
			outcome, appErr := call.JoinExistingClient(ctx, conn, callDoc.ID, action.userID)
			if appErr != nil {
				appErr.WriteResponse(w)
				return
			}
			if outcome.Kind == call.JoinCallJoined {
				if _, bErr := broadcastCallEventWithClient(ctx, st, conn, conv, outcome.Call, nil, "call_updated"); bErr != nil {
					slog.Warn("Webhook participant_joined broadcast failed",
						"call_id", callDoc.ID.String(),
						"error", bErr,
					)
				}
			}
		}
	case webhookActionParticipantLeft:
		outcome, appErr := call.LeaveClient(ctx, conn, callDoc.ID, conv.Kind, action.userID, call.CallLeaveWebhook)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
		switch outcome.Kind {
		case call.CallMutationUpdated:
			if _, bErr := broadcastCallEventWithClient(ctx, st, conn, conv, outcome.Call, nil, "call_updated"); bErr != nil {
				slog.Warn("Webhook participant_left broadcast failed",
					"call_id", callDoc.ID.String(),
					"error", bErr,
				)
			}
		case call.CallMutationFinalized:
			_ = finalizeAndBroadcastCall(ctx, st, bridge, conn, conv, outcome.Call, nil)
		}
	case webhookActionRoomFinished:
		outcome, appErr := call.FinishFromWebhookClient(ctx, conn, callDoc.ID)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
		if outcome.Kind == call.CallMutationFinalized {
			_ = finalizeAndBroadcastCall(ctx, st, bridge, conn, conv, outcome.Call, nil)
		}
	}

	apperr.WriteExpressJSON(w, http.StatusOK, webhookOkResponse{OK: true})
}

// reapStaleCalls sweeps stale ringing calls (>45s -> missed / timeout) and zombie empty active calls (>120s -> ended / empty_timeout).
func reapStaleCalls(ctx context.Context, st *state.AppState, bridge ChatBridge) {
	if st == nil || st.DB == nil {
		return
	}
	owner := ""
	if st.Realtime != nil {
		owner = st.Realtime.InstanceID()
	}
	if owner == "" {
		owner = "call-reaper"
	}
	release, run := redisclient.AcquireLock(ctx, st.Redis, "call_reaper", owner, 12*time.Second)
	if !run {
		return
	}
	defer release()

	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		slog.Warn("Call reaper failed to acquire DB connection", "error", err)
		return
	}
	defer conn.Release()

	ringingIDs, appErr := call.ListStaleRingingIDsClient(ctx, conn, ringingTimeoutSecs)
	if appErr != nil {
		slog.Warn("Call reaper failed to query stale ringing calls", "error", appErr)
	} else {
		for _, callID := range ringingIDs {
			finalized, reapErr := call.ReapStaleRingingClient(ctx, conn, callID, ringingTimeoutSecs)
			if reapErr != nil {
				slog.Warn("Call reaper failed to timeout ringing call", "call_id", callID.String(), "error", reapErr)
				continue
			}
			if finalized != nil {
				if conv, convErr := chat.FindConversationByIDClient(ctx, conn, finalized.ConversationID); convErr == nil && conv != nil {
					_ = finalizeAndBroadcastCall(ctx, st, bridge, conn, conv, finalized, nil)
				}
			}
		}
	}

	emptyActiveIDs, appErr := call.ListStaleEmptyActiveIDsClient(ctx, conn, emptyActiveTimeoutSecs)
	if appErr != nil {
		slog.Warn("Call reaper failed to query empty active calls", "error", appErr)
	} else {
		for _, callID := range emptyActiveIDs {
			finalized, reapErr := call.ReapStaleEmptyActiveClient(ctx, conn, callID, emptyActiveTimeoutSecs)
			if reapErr != nil {
				slog.Warn("Call reaper failed to close empty active call", "call_id", callID.String(), "error", reapErr)
				continue
			}
			if finalized != nil {
				if conv, convErr := chat.FindConversationByIDClient(ctx, conn, finalized.ConversationID); convErr == nil && conv != nil {
					_ = finalizeAndBroadcastCall(ctx, st, bridge, conn, conv, finalized, nil)
				}
			}
		}
	}
}

// SpawnCallReaper starts the shutdown-aware background call reaper goroutine (15s interval,
// 45s ringing timeout, 120s empty active timeout). Exits promptly on ctx cancellation or
// st.Realtime.TriggerShutdown().
func SpawnCallReaper(ctx context.Context, st *state.AppState, bridge ChatBridge) {
	_ = spawnCallReaperWithDone(ctx, st, bridge)
}

func spawnCallReaperWithDone(ctx context.Context, st *state.AppState, bridge ChatBridge) <-chan struct{} {
	done := make(chan struct{})
	if ctx == nil {
		ctx = context.Background()
	}
	var shutdownCh <-chan struct{}
	if st != nil && st.Realtime != nil {
		shutdownCh = st.Realtime.ShutdownChan()
	}
	isStopped := func() bool {
		if ctx.Err() != nil {
			return true
		}
		if st != nil && st.Realtime != nil && st.Realtime.IsShuttingDown() {
			return true
		}
		return false
	}

	go func() {
		defer close(done)
		if st == nil || isStopped() {
			return
		}
		// Use a reset-after-sweep timer to match tokio::time::MissedTickBehavior::Delay
		// with an initial delay of reaperInterval (15s).
		timer := time.NewTimer(reaperInterval)
		defer timer.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-shutdownCh:
				return
			case <-timer.C:
				if isStopped() {
					return
				}
				runReapWithShutdown(ctx, shutdownCh, st, bridge)
				if isStopped() {
					return
				}
				timer.Reset(reaperInterval)
			}
		}
	}()
	return done
}

func runReapWithShutdown(ctx context.Context, shutdownCh <-chan struct{}, st *state.AppState, bridge ChatBridge) {
	if shutdownCh == nil {
		reapStaleCalls(ctx, st, bridge)
		return
	}
	reapCtx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() {
		select {
		case <-shutdownCh:
			cancel()
		case <-finished:
		}
	}()
	reapStaleCalls(reapCtx, st, bridge)
	close(finished)
	cancel()
}
