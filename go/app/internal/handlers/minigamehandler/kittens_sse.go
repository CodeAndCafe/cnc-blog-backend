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

type kittensSSEEnvelope struct {
	RoomID  string                 `json:"roomId"`
	Kind    string                 `json:"kind,omitempty"`
	Version int64                  `json:"version"`
	Room    KittensRoomSnapshotDTO `json:"room"`
}

func writeKittensSSELoop(
	ctx context.Context,
	w io.Writer,
	flush func(),
	rm *kittensRoom,
	viewerActorID string,
	initial KittensRoomSnapshotDTO,
	sub *realtime.Subscription[realtime.MinigameRoomEvent],
	shutdownCh <-chan struct{},
	keepAlive time.Duration,
) {
	if isClosed(shutdownCh) || ctx.Err() != nil {
		return
	}

	connBytes, err := apperr.MarshalJSONNoEscape(kittensSSEEnvelope{
		RoomID:  initial.ID,
		Kind:    "connected",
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
	lastVersion := initial.Version

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if keepAlive > 0 {
		ticker = time.NewTicker(keepAlive)
		defer ticker.Stop()
		tickCh = ticker.C
	}

	// Drain lightweight public wake-up triggers and project a fresh viewer-sanitized
	// snapshot exclusively for THIS subscriber's viewerActorID (ZERO cross-player leaks!).
	drain := func() bool {
		needEmit := false
		for {
			if isClosed(shutdownCh) || ctx.Err() != nil {
				return false
			}
			ev, lagged, ok := sub.TryRecv()
			if lagged > 0 {
				if err := writeMinigameSSEEvent(w, flush, realtime.SSEResyncEvent, realtime.SSEResyncData); err != nil {
					return false
				}
				needEmit = true
				continue
			}
			if !ok {
				break
			}
			if ev.Version > lastVersion || ev.Kind == "emote" {
				needEmit = true
			}
		}
		if !needEmit {
			return true
		}
		snap := rm.SnapshotForViewer(viewerActorID)
		if snap.Version > lastVersion {
			lastVersion = snap.Version
		}
		encoded, encErr := apperr.MarshalJSONNoEscape(kittensSSEEnvelope{
			RoomID:  snap.ID,
			Kind:    "state_update",
			Version: snap.Version,
			Room:    snap,
		})
		if encErr != nil {
			return true
		}
		if err := writeMinigameSSEEvent(w, flush, "state_update", string(encoded)); err != nil {
			return false
		}
		return true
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

// GET /api/minigames/kittens/rooms/{id}/stream
// Accepts Authorization: Bearer, ?token=, X-Guest-Token, ?guestToken=, or cnc_mg_guest cookie.
// Each connection projects its OWN viewer-scoped snapshot on connect and every wake-up.
func streamKittensRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, true)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := kittensManagerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi Mèo Nổ").WriteResponse(w)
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

	viewerActorID := ""
	if ident != nil {
		viewerActorID = ident.PlayerID.String()
	}
	initial := rm.SnapshotForViewer(viewerActorID)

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

	writeKittensSSELoop(r.Context(), w, flush, rm, viewerActorID, initial, sub, shutdownCh, minigameSSEKeepAlive)
}
