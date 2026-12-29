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
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/livekit"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/call"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

type webhookActionKind int

var webhookCallActivitySeq atomic.Uint64

// markWebhookCallActivity records live call webhook activity so idle reapers resume PG sweeps.
func markWebhookCallActivity() {
	webhookCallActivitySeq.Add(1)
}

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

// POST /api/livekit/webhook - verify LiveKit HS256 JWT + SHA-256 body digest and sync call state.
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
		markWebhookCallActivity()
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
		markWebhookCallActivity()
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
	_ = reapStaleCallsCheckLive(ctx, st, bridge)
}

// reapStaleCallsCheckLive executes one stale-call sweep and reports whether any live
// (ringing or active) calls remain in PostgreSQL (returning true conservatively on errors
// or lock contention so the reaper never misses a live call).
func reapStaleCallsCheckLive(ctx context.Context, st *state.AppState, bridge ChatBridge) bool {
	if st == nil || st.DB == nil {
		return false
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
		return true
	}
	defer release()

	conn, err := db.AcquireWithTimeout(ctx, st.DB)
	if err != nil {
		slog.Warn("Call reaper failed to acquire DB connection", "error", err)
		return true
	}
	defer conn.Release()

	ringingIDs, appErr := call.ListStaleRingingIDsClient(ctx, conn, ringingTimeoutSecs)
	if appErr != nil {
		slog.Warn("Call reaper failed to query stale ringing calls", "error", appErr)
		return true
	}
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

	emptyActiveIDs, appErr := call.ListStaleEmptyActiveIDsClient(ctx, conn, emptyActiveTimeoutSecs)
	if appErr != nil {
		slog.Warn("Call reaper failed to query empty active calls", "error", appErr)
		return true
	}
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

	var hasLive bool
	if qErr := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM chat_calls WHERE status IN ('ringing', 'active'))`).Scan(&hasLive); qErr != nil {
		return true
	}
	return hasLive
}

// SpawnCallReaper starts the shutdown-aware background call reaper goroutine (15s interval,
// 45s ringing timeout, 120s empty active timeout). Skips PostgreSQL polling while 0 calls are active
// and wakes immediately on any local or cross-instance call activity. Exits promptly on ctx
// cancellation or st.Realtime.TriggerShutdown().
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
		// Perform one initial sweep after the first interval to catch any orphaned calls from
		// before process startup; once PG confirms 0 live calls, skip idle sweeps until new
		// local or Pub/Sub call activity arrives.
		activeLikely := true
		var lastRTSeq uint64
		if st.Realtime != nil {
			lastRTSeq = st.Realtime.CallActivitySeq()
		}
		lastWHSeq := webhookCallActivitySeq.Load()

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
				var curRTSeq uint64
				if st.Realtime != nil {
					curRTSeq = st.Realtime.CallActivitySeq()
				}
				curWHSeq := webhookCallActivitySeq.Load()
				if activeLikely || curRTSeq != lastRTSeq || curWHSeq != lastWHSeq {
					lastRTSeq = curRTSeq
					lastWHSeq = curWHSeq
					stillLive := runReapWithShutdown(ctx, shutdownCh, st, bridge)
					if stillLive {
						activeLikely = true
					} else {
						var afterRTSeq uint64
						if st.Realtime != nil {
							afterRTSeq = st.Realtime.CallActivitySeq()
						}
						afterWHSeq := webhookCallActivitySeq.Load()
						activeLikely = afterRTSeq != lastRTSeq || afterWHSeq != lastWHSeq
					}
				}
				if isStopped() {
					return
				}
				timer.Reset(reaperInterval)
			}
		}
	}()
	return done
}

func runReapWithShutdown(ctx context.Context, shutdownCh <-chan struct{}, st *state.AppState, bridge ChatBridge) bool {
	if shutdownCh == nil {
		return reapStaleCallsCheckLive(ctx, st, bridge)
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
	hasLive := reapStaleCallsCheckLive(reapCtx, st, bridge)
	close(finished)
	cancel()
	return hasLive
}
