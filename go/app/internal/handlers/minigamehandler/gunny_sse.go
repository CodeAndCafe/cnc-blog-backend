package minigamehandler

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

type gunnyConnectedEvent struct {
	RoomID  string               `json:"roomId"`
	Version int64                `json:"version"`
	Room    GunnyRoomSnapshotDTO `json:"room"`
}

func writeGunnySSELoop(
	ctx context.Context,
	w io.Writer,
	flush func(),
	initial GunnyRoomSnapshotDTO,
	sub *realtime.Subscription[realtime.MinigameRoomEvent],
	shutdownCh <-chan struct{},
	keepAlive time.Duration,
) {
	if isClosed(shutdownCh) || ctx.Err() != nil {
		return
	}

	connBytes, err := apperr.MarshalJSONNoEscape(gunnyConnectedEvent{
		RoomID:  initial.ID,
		Version: initial.Version,
		Room:    initial,
	})
	connPayload := "{}"
	if err == nil {
		connPayload = string(connBytes)
	}
	if err := writeMinigameSSEEvent(w, flush, "connected", connPayload); err != nil {
		return
	}

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if keepAlive > 0 {
		ticker = time.NewTicker(keepAlive)
		defer ticker.Stop()
		tickCh = ticker.C
	}

	drain := func() bool {
		for {
			if isClosed(shutdownCh) || ctx.Err() != nil {
				return false
			}
			ev, lagged, ok := sub.TryRecv()
			if lagged > 0 {
				if err := writeMinigameSSEEvent(w, flush, realtime.SSEResyncEvent, realtime.SSEResyncData); err != nil {
					return false
				}
				continue
			}
			if !ok {
				return true
			}
			encoded, encErr := apperr.MarshalJSONNoEscape(ev)
			if encErr != nil {
				continue
			}
			eventName := ev.Kind
			if eventName == "" {
				eventName = "state_update"
			}
			if err := writeMinigameSSEEvent(w, flush, eventName, string(encoded)); err != nil {
				return false
			}
		}
	}

	if !drain() {
		return
	}
	notify := sub.Notify()

	for {
		if isClosed(shutdownCh) || ctx.Err() != nil {
			return
		}
		select {
		case <-shutdownCh:
			return
		case <-ctx.Done():
			return
		case <-notify:
			if !drain() {
				return
			}
		case <-tickCh:
			if isClosed(shutdownCh) || ctx.Err() != nil {
				return
			}
			if err := writeMinigameSSEPing(w, flush); err != nil {
				return
			}
		}
	}
}

// GET /api/minigames/gunny/rooms/{id}/stream
// Accepts Authorization: Bearer, ?token=, X-Guest-Token, ?guestToken=, or cnc_mg_guest cookie.
func streamGunnyRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, true)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := gunnyManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Gunny").WriteResponse(w)
		return
	}
	if st == nil || st.Realtime == nil {
		apperr.Internal("Realtime hub is not initialized").WriteResponse(w)
		return
	}

	// Subscribe BEFORE snapshotting so zero room mutations are missed across the handoff.
	sub := st.Realtime.SubscribeMinigameRoom(rm.ID)
	defer sub.Close()
	shutdownCh := st.Realtime.ShutdownChan()

	callerID := ""
	if ident != nil {
		callerID = ident.PlayerID.String()
	}
	rm.mu.Lock()
	snap := rm.snapshotLocked(callerID)
	rm.mu.Unlock()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", cacheControlSSE)
	h.Set("X-Accel-Buffering", "no")
	h.Del("ETag")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	flush := func() { _ = rc.Flush() }
	flush()
	if r.Method == http.MethodHead {
		return
	}

	writeGunnySSELoop(r.Context(), w, flush, snap, sub, shutdownCh, minigameSSEKeepAlive)
}
