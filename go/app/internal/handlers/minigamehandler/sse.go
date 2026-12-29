package minigamehandler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const (
	minigameSSEKeepAlive = 15 * time.Second
	cacheControlSSE      = "private, no-cache, no-store, no-transform"
)

type minigameConnectedEvent struct {
	RoomID  string          `json:"roomId"`
	Version int64           `json:"version"`
	Room    RoomSnapshotDTO `json:"room"`
}

func writeMinigameSSEEvent(w io.Writer, flush func(), eventName, data string) error {
	if eventName != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", eventName); err != nil {
			return err
		}
	}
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

func writeMinigameSSEPing(w io.Writer, flush func()) error {
	if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
		return err
	}
	if flush != nil {
		flush()
	}
	return nil
}

func isClosed(ch <-chan struct{}) bool {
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

func writeMinigameSSELoop(
	ctx context.Context,
	w io.Writer,
	flush func(),
	initial RoomSnapshotDTO,
	sub *realtime.Subscription[realtime.MinigameRoomEvent],
	shutdownCh <-chan struct{},
	keepAlive time.Duration,
) {
	if isClosed(shutdownCh) || ctx.Err() != nil {
		return
	}

	connBytes, err := apperr.MarshalJSONNoEscape(minigameConnectedEvent{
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

// GET /api/minigames/monopoly/rooms/{id}/stream
// Accepts Authorization: Bearer, ?token=, X-Guest-Token, ?guestToken=, or cnc_mg_guest cookie.
func streamRoom(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if _, appErr := resolveCallerIdentity(r, st, true); appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mgr := managerForState(st)
	rm := mgr.getRoom(r.PathValue("id"))
	if rm == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy phòng chơi").WriteResponse(w)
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

	rm.mu.Lock()
	snap := rm.snapshotLocked()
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

	writeMinigameSSELoop(r.Context(), w, flush, snap, sub, shutdownCh, minigameSSEKeepAlive)
}
