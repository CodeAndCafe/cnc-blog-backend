package chathandler

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// parsePresenceUserIDs parses comma-separated UUIDs for GET /api/chat/presence?userIds=...,
// deduplicating and capping at maxPresenceQueryUserIDs (100).
func parsePresenceUserIDs(raw string) ([]uuid.UUID, *apperr.AppError) {
	seen := make(map[uuid.UUID]struct{})
	parsed := []uuid.UUID{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if len(parsed) >= maxPresenceQueryUserIDs {
			break
		}
		uid, appErr := base.ParseUUIDID(part, "User")
		if appErr != nil {
			return nil, appErr
		}
		if _, exists := seen[uid]; !exists {
			seen[uid] = struct{}{}
			parsed = append(parsed, uid)
		}
	}
	return parsed, nil
}

func publishPresenceToRecipients(
	hub *realtime.RealtimeHub,
	recipients []uuid.UUID,
	subjectUserID uuid.UUID,
	isOnline bool,
	onlineClients []string,
	lastSeenAt *string,
) {
	if hub == nil {
		return
	}
	delivered := make(map[uuid.UUID]struct{}, len(recipients)+1)
	deliver := func(recipientID uuid.UUID) {
		if _, exists := delivered[recipientID]; exists {
			return
		}
		delivered[recipientID] = struct{}{}
		var ls *string
		if lastSeenAt != nil {
			cp := *lastSeenAt
			ls = &cp
		}
		hub.PublishPresence(realtime.PresenceStreamEvent{
			RecipientUserID: recipientID,
			Kind:            "presence_updated",
			UserID:          subjectUserID,
			IsOnline:        isOnline,
			OnlineClients:   nonNilStrings(onlineClients),
			LastSeenAt:      ls,
		})
	}
	for _, rid := range recipients {
		deliver(rid)
	}
	deliver(subjectUserID)
}

func broadcastPresenceUpdate(
	ctx context.Context,
	st *state.AppState,
	subjectUserID uuid.UUID,
	isOnline bool,
	onlineClients []string,
	lastSeenAt *string,
) {
	if st == nil || st.Realtime == nil || !st.Realtime.HasPresenceSubscribers() {
		return
	}
	recipients := []uuid.UUID{subjectUserID}
	if st.DB != nil {
		ids, appErr := cachedConversationPeerIDs(ctx, st, st.DB, subjectUserID)
		if appErr != nil {
			slog.Warn("Failed resolving conversation peers for presence_updated broadcast",
				"user_id", subjectUserID,
				"error", appErr.Message,
			)
		} else {
			recipients = ids
		}
	}
	publishPresenceToRecipients(st.Realtime, recipients, subjectUserID, isOnline, onlineClients, lastSeenAt)
}

// sweepExpiredPresence expires stale foreground presence sessions (> 45s), persists
// users.last_seen_at = NOW() for accounts transitioning offline, and broadcasts presence_updated.
func sweepExpiredPresence(ctx context.Context, st *state.AppState) {
	if st == nil || st.Presence == nil {
		return
	}
	owner := ""
	if st.Realtime != nil {
		owner = st.Realtime.InstanceID()
	}
	if owner == "" {
		owner = "presence-sweeper"
	}
	release, run := redisclient.AcquireLock(ctx, st.Redis, "presence_sweeper", owner, 12*time.Second)
	if !run {
		return
	}
	defer release()
	transitions := st.Presence.SweepExpired()
	if len(transitions) == 0 {
		return
	}

	var offlineIDs []uuid.UUID
	for i := range transitions {
		if transitions[i].WentOffline {
			offlineIDs = append(offlineIDs, transitions[i].UserID)
		}
	}

	persistedLastSeen := make(map[uuid.UUID]time.Time)
	if len(offlineIDs) > 0 {
		conn, appErr := acquireConn(ctx, st)
		if appErr != nil {
			slog.Warn("Presence sweeper failed to acquire DB connection", "error", appErr.Message)
		} else {
			updated, touchErr := user.TouchLastSeenAtBatchClient(ctx, conn, offlineIDs)
			conn.Release()
			if touchErr != nil {
				slog.Warn("Presence sweeper failed batch updating users.last_seen_at", "error", touchErr.Message)
			} else {
				persistedLastSeen = updated
			}
		}
	}

	if st.Realtime == nil || !st.Realtime.HasPresenceSubscribers() {
		return
	}

	fallbackNow := time.Now().UTC()
	for i := range transitions {
		t := &transitions[i]
		var lastSeenAt *string
		if t.WentOffline {
			ts, ok := persistedLastSeen[t.UserID]
			if !ok {
				ts = fallbackNow
			}
			formatted := base.FormatJSISO(ts)
			lastSeenAt = &formatted
		} else if t.Next.IsOnline {
			formatted := base.FormatJSISO(fallbackNow)
			lastSeenAt = &formatted
		}
		broadcastPresenceUpdate(ctx, st, t.UserID, t.Next.IsOnline, t.Next.OnlineClients, lastSeenAt)
	}
}

// SpawnPresenceSweeper spawns the shutdown-aware background presence sweeper goroutine
// (15s cadence, 45s TTL). Stops cleanly when ctx is canceled or st.Realtime.ShutdownChan() closes.
func SpawnPresenceSweeper(ctx context.Context, st *state.AppState) {
	_ = spawnPresenceSweeperWithDone(ctx, st)
}

func spawnPresenceSweeperWithDone(ctx context.Context, st *state.AppState) <-chan struct{} {
	done := make(chan struct{})
	if st == nil || st.Realtime == nil {
		close(done)
		return done
	}
	shutdownCh := st.Realtime.ShutdownChan()
	go func() {
		defer close(done)
		if st.Realtime.IsShuttingDown() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-shutdownCh:
			return
		default:
		}
		ticker := time.NewTicker(presence.PresenceSweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-shutdownCh:
				return
			default:
			}
			select {
			case <-ctx.Done():
				return
			case <-shutdownCh:
				return
			case <-ticker.C:
				if st.Realtime.IsShuttingDown() {
					return
				}
				sweepExpiredPresence(ctx, st)
			}
		}
	}()
	return done
}

// POST /api/chat/presence/heartbeat — register/refresh or unregister an active foreground session.
// Validates HeaderOrQueryAuth BEFORE decoding JSON body so unauthenticated calls always return 401.
func presenceHeartbeat(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateHeaderOrQueryRequest(r, st)
	if appErr != nil {
		return appErr
	}
	body, appErr := apperr.DecodeAppJSON[presenceHeartbeatRequest](r)
	if appErr != nil {
		return appErr
	}
	if body.SessionID == nil {
		return apperr.BadRequest("missing field `sessionId`")
	}
	if body.Client == nil {
		return apperr.BadRequest("missing field `client`")
	}
	if body.Active == nil {
		return apperr.BadRequest("missing field `active`")
	}

	sessionID, appErr := presence.ValidateSessionID(*body.SessionID)
	if appErr != nil {
		return appErr
	}
	client, appErr := presence.ParsePresenceClient(*body.Client)
	if appErr != nil {
		return appErr
	}

	transition := st.Presence.Heartbeat(authUser.ID, sessionID, client, *body.Active)
	ctx := r.Context()

	var lastSeenAt *string
	if transition.WentOffline {
		ts := time.Now().UTC()
		if st.DB != nil {
			persisted, touchErr := user.TouchLastSeenAt(ctx, st.DB, authUser.ID)
			if touchErr != nil {
				slog.Warn("Failed updating users.last_seen_at on presence offline heartbeat",
					"user_id", authUser.ID,
					"error", touchErr.Message,
				)
			} else if persisted != nil {
				ts = *persisted
			}
		}
		formatted := base.FormatJSISO(ts)
		lastSeenAt = &formatted
	} else if transition.Next.IsOnline {
		formatted := base.FormatJSISO(time.Now().UTC())
		lastSeenAt = &formatted
	} else if st.DB != nil {
		if persisted, _ := user.FindLastSeenAt(ctx, st.DB, authUser.ID); persisted != nil {
			formatted := base.FormatJSISO(*persisted)
			lastSeenAt = &formatted
		}
	}

	clients := nonNilStrings(transition.Next.OnlineClients)
	if transition.Changed {
		var bgLastSeen *string
		if lastSeenAt != nil {
			cp := *lastSeenAt
			bgLastSeen = &cp
		}
		bgClients := nonNilStrings(clients)
		bgOnline := transition.Next.IsOnline
		bgUID := authUser.ID
		go func() {
			bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), backgroundTaskTimeout)
			defer cancel()
			broadcastPresenceUpdate(bgCtx, st, bgUID, bgOnline, bgClients, bgLastSeen)
		}()
	}

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, presenceHeartbeatResponse{
		OK:            true,
		UserID:        authUser.ID,
		IsOnline:      transition.Next.IsOnline,
		OnlineClients: clients,
		LastSeenAt:    lastSeenAt,
	})
	return nil
}

// GET /api/chat/presence — fetch current online status and lastSeenAt for ?userIds= (max 100)
// or all users sharing a chat conversation with caller (+ caller).
func getPresence(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	qv, appErr := parseQueryValues(r)
	if appErr != nil {
		return appErr
	}

	var rawUserIDs string
	if vals, ok := qv["userIds"]; ok && len(vals) > 0 {
		rawUserIDs = vals[0]
	} else if vals, ok := qv["user_ids"]; ok && len(vals) > 0 {
		rawUserIDs = vals[0]
	}

	var explicitIDs []uuid.UUID
	hasExplicit := false
	if trimmed := strings.TrimSpace(rawUserIDs); trimmed != "" {
		explicitIDs, appErr = parsePresenceUserIDs(trimmed)
		if appErr != nil {
			return appErr
		}
		hasExplicit = true
	}

	if hasExplicit && len(explicitIDs) == 0 {
		apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
		writeJSONForRequest(w, r, http.StatusOK, presenceMapResponse{
			Presence: map[string]presenceItemJSON{},
		})
		return nil
	}

	ctx := r.Context()
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	defer conn.Release()

	targetIDs := explicitIDs
	if !hasExplicit {
		targetIDs, appErr = cachedConversationPeerIDs(ctx, st, conn, authUser.ID)
		if appErr != nil {
			return appErr
		}
	}
	lastSeenMap, appErr := user.ListLastSeenAtClient(ctx, conn, targetIDs)
	if appErr != nil {
		return appErr
	}

	presenceMap := make(map[string]presenceItemJSON, len(targetIDs))
	if st.Presence != nil {
		if len(targetIDs) > 1 {
			snaps := st.Presence.Snapshots(targetIDs)
			nowISO := base.FormatJSISO(time.Now())
			for _, uid := range targetIDs {
				snap := snaps[uid]
				var lastSeenAt *string
				if snap.IsOnline {
					ts := nowISO
					lastSeenAt = &ts
				} else if ts := lastSeenMap[uid]; ts != nil {
					formatted := base.FormatJSISO(*ts)
					lastSeenAt = &formatted
				}
				presenceMap[uid.String()] = presenceItemJSON{
					UserID:        uid,
					IsOnline:      snap.IsOnline,
					OnlineClients: nonNilStrings(snap.OnlineClients),
					LastSeenAt:    lastSeenAt,
				}
			}
		} else {
			st.Presence.WithSnapshotReader(func(lookup func(uuid.UUID) presence.PresenceSnapshot, nowISO string) {
				for _, uid := range targetIDs {
					snap := lookup(uid)
					var lastSeenAt *string
					if snap.IsOnline {
						ts := nowISO
						lastSeenAt = &ts
					} else if ts := lastSeenMap[uid]; ts != nil {
						formatted := base.FormatJSISO(*ts)
						lastSeenAt = &formatted
					}
					presenceMap[uid.String()] = presenceItemJSON{
						UserID:        uid,
						IsOnline:      snap.IsOnline,
						OnlineClients: nonNilStrings(snap.OnlineClients),
						LastSeenAt:    lastSeenAt,
					}
				}
			})
		}
	} else {
		for _, uid := range targetIDs {
			var lastSeenAt *string
			if ts := lastSeenMap[uid]; ts != nil {
				formatted := base.FormatJSISO(*ts)
				lastSeenAt = &formatted
			}
			presenceMap[uid.String()] = presenceItemJSON{
				UserID:        uid,
				IsOnline:      false,
				OnlineClients: []string{},
				LastSeenAt:    lastSeenAt,
			}
		}
	}

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	writeJSONForRequest(w, r, http.StatusOK, presenceMapResponse{Presence: presenceMap})
	return nil
}
