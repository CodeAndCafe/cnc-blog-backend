package callshandler

import (
	"log/slog"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/livekit"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/call"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

// GET /api/chat/calls/config - report whether LiveKit calling is configured (never exposes key/secret).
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

// GET /api/chat/calls/active - list all live (ringing | active) calls in caller's conversations.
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

// GET /api/chat/conversations/{id}/call/active - fetch active/ringing call for a conversation, or null.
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

// POST /api/chat/conversations/{id}/call/start - idempotently start a new call (201) or join existing (200).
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

// POST /api/chat/calls/{call_id}/join - join a live call and mint a LiveKit HS256 access token.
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

// POST /api/chat/calls/{call_id}/decline - decline an incoming call (idempotent if already terminal).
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

// POST /api/chat/calls/{call_id}/leave - leave a live call (idempotent if already terminal).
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

// POST /api/chat/calls/{call_id}/end - end a call (initiator, group admin, or either direct member).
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
