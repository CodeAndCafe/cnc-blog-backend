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
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/livekit"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/call"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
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
