package chathandler

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

type presenceStreamGuard struct {
	parentCtx context.Context
	state     *state.AppState
	userID    uuid.UUID
	sessionID string
	dropped   bool
}

func (g *presenceStreamGuard) close() {
	if g == nil || g.dropped {
		return
	}
	g.dropped = true
	if g.state == nil || g.state.Presence == nil {
		return
	}
	if g.state.Realtime != nil && g.state.Realtime.IsShuttingDown() {
		return
	}
	transition := g.state.Presence.RemoveSession(g.userID, g.sessionID)
	if !transition.Changed {
		return
	}
	st := g.state
	parentCtx := g.parentCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	go func() {
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), backgroundTaskTimeout)
		defer cancel()
		var lastSeenAt *string
		if transition.WentOffline {
			ts := time.Now().UTC()
			if st.DB != nil {
				persisted, appErr := user.TouchLastSeenAt(bgCtx, st.DB, transition.UserID)
				if appErr != nil {
					slog.Warn("Failed updating users.last_seen_at after SSE drop",
						"user_id", transition.UserID,
						"error", appErr.Message,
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
		}
		broadcastPresenceUpdate(bgCtx, st, transition.UserID, transition.Next.IsOnline, transition.Next.OnlineClients, lastSeenAt)
	}()
}

func writeChatSSEEvent(w io.Writer, flush func(), eventName, data string) error {
	if eventName != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", eventName); err != nil {
			return err
		}
	}
	// Multi-line data safety matching axum::response::sse::Event.
	if strings.ContainsAny(data, "\r\n") {
		normalized := strings.ReplaceAll(strings.ReplaceAll(data, "\r\n", "\n"), "\r", "\n")
		for _, line := range strings.Split(normalized, "\n") {
			if _, err := fmt.Fprintf(w, "data: %s\n", line); err != nil {
				return err
			}
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return err
		}
	}
	if flush != nil {
		flush()
	}
	return nil
}

func writeChatSSEPing(w io.Writer, flush func()) error {
	if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
		return err
	}
	if flush != nil {
		flush()
	}
	return nil
}

func isChannelClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func writeChatSSELoop(
	ctx context.Context,
	w io.Writer,
	flush func(),
	userID uuid.UUID,
	totalUnread uint64,
	chatSub *realtime.Subscription[realtime.ChatStreamEvent],
	presSub *realtime.Subscription[realtime.PresenceStreamEvent],
	shutdownCh <-chan struct{},
	guard *presenceStreamGuard,
	keepAliveInterval time.Duration,
) {
	if guard != nil {
		defer guard.close()
	}
	if isChannelClosed(shutdownCh) || ctx.Err() != nil {
		return
	}

	payloadBytes, err := apperr.MarshalJSONNoEscape(chatConnectedEvent{TotalUnread: totalUnread})
	payload := "{}"
	if err == nil {
		payload = string(payloadBytes)
	}
	if err := writeChatSSEEvent(w, flush, "connected", payload); err != nil {
		return
	}

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if keepAliveInterval > 0 {
		ticker = time.NewTicker(keepAliveInterval)
		defer ticker.Stop()
		tickCh = ticker.C
	}

	drainChat := func() bool {
		for {
			if isChannelClosed(shutdownCh) || ctx.Err() != nil {
				return false
			}
			ev, lagged, ok := chatSub.TryRecv()
			if lagged > 0 {
				if err := writeChatSSEEvent(w, flush, realtime.SSEResyncEvent, realtime.SSEResyncData); err != nil {
					return false
				}
				continue
			}
			if !ok {
				return true
			}
			if ev.RecipientUserID != userID {
				continue
			}
			encoded, encErr := apperr.MarshalJSONNoEscape(ev)
			if encErr != nil {
				continue
			}
			if err := writeChatSSEEvent(w, flush, "chat", string(encoded)); err != nil {
				return false
			}
		}
	}

	drainPresence := func() bool {
		for {
			if isChannelClosed(shutdownCh) || ctx.Err() != nil {
				return false
			}
			ev, lagged, ok := presSub.TryRecv()
			if lagged > 0 {
				if err := writeChatSSEEvent(w, flush, realtime.SSEResyncEvent, realtime.SSEResyncData); err != nil {
					return false
				}
				continue
			}
			if !ok {
				return true
			}
			if ev.RecipientUserID != userID {
				continue
			}
			encoded, encErr := apperr.MarshalJSONNoEscape(ev)
			if encErr != nil {
				continue
			}
			if err := writeChatSSEEvent(w, flush, "presence_updated", string(encoded)); err != nil {
				return false
			}
		}
	}

	if !drainChat() || !drainPresence() {
		return
	}

	chatNotify := chatSub.Notify()
	presNotify := presSub.Notify()

	for {
		if isChannelClosed(shutdownCh) || ctx.Err() != nil {
			return
		}
		select {
		case <-shutdownCh:
			return
		case <-ctx.Done():
			return
		case <-chatNotify:
			if !drainChat() {
				return
			}
		case <-presNotify:
			if !drainPresence() {
				return
			}
		case <-tickCh:
			if isChannelClosed(shutdownCh) || ctx.Err() != nil {
				return
			}
			if err := writeChatSSEPing(w, flush); err != nil {
				return
			}
		}
	}
}

// GET /api/chat/stream (and alias GET /api/chat/events) — live SSE chat & presence stream.
// Authenticated via Authorization: Bearer <jwt> OR ?token=<jwt>.
// Connecting NEVER passively marks a user online; for non-background streams with a valid
// sessionId, dropping the stream unregisters that foreground session immediately (unless shutting down).
func streamChat(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	qv, appErr := parseQueryValues(r)
	if appErr != nil {
		return appErr
	}
	var queryToken *string
	if vals, ok := qv["token"]; ok && len(vals) > 0 {
		v := vals[0]
		queryToken = &v
	}
	authUser, appErr := authenticateHeaderOrQueryToken(r.Header, queryToken, tokenSecret(st))
	if appErr != nil {
		return appErr
	}

	isBackground := false
	if vals, ok := qv["presence"]; ok && len(vals) > 0 {
		isBackground = strings.EqualFold(strings.TrimSpace(vals[0]), "background")
	}
	var rawSessionID string
	if vals, ok := qv["sessionId"]; ok && len(vals) > 0 {
		rawSessionID = vals[0]
	} else if vals, ok := qv["session_id"]; ok && len(vals) > 0 {
		rawSessionID = vals[0]
	}

	chatSub := st.Realtime.SubscribeChat()
	defer chatSub.Close()
	presSub := st.Realtime.SubscribePresence()
	defer presSub.Close()
	shutdownCh := st.Realtime.ShutdownChan()

	ctx := r.Context()
	totalUnread, appErr := chat.CountTotalUnread(ctx, st.DB, authUser.ID)
	if appErr != nil {
		return appErr
	}

	var guard *presenceStreamGuard
	if !isBackground && rawSessionID != "" {
		if validSID, err := presence.ValidateSessionID(rawSessionID); err == nil {
			guard = &presenceStreamGuard{
				parentCtx: ctx,
				state:     st,
				userID:    authUser.ID,
				sessionID: validSID,
			}
		}
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", cacheControlChatSSE)
	h.Set("X-Accel-Buffering", "no")
	h.Del("ETag")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	flush := func() { _ = rc.Flush() }
	flush()
	if r.Method == http.MethodHead {
		if guard != nil {
			guard.close()
		}
		return nil
	}

	writeChatSSELoop(
		ctx,
		w,
		flush,
		authUser.ID,
		totalUnread,
		chatSub,
		presSub,
		shutdownCh,
		guard,
		sseKeepAliveSecs*time.Second,
	)
	return nil
}
