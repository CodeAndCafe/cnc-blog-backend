// Package notifications implements real-time per-user notifications REST endpoints and SSE stream
// ported from rust/app/src/units/util/handlers/notifications.rs.
package notifications

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/notification"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const (
	defaultNotificationsLimit int64 = 30
	maxNotificationsLimit     int64 = 100
	sseKeepAliveInterval            = 15 * time.Second
)

// RegisterJSONRoutes registers JSON REST notification routes (mounted under JSON body limit + compression).
func RegisterJSONRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/notifications", func(w http.ResponseWriter, r *http.Request) {
		listNotifications(w, r, st)
	})
	mux.HandleFunc("POST /api/notifications/read-all", func(w http.ResponseWriter, r *http.Request) {
		markAllNotificationsRead(w, r, st)
	})
	mux.HandleFunc("PATCH /api/notifications/{id}/read", func(w http.ResponseWriter, r *http.Request) {
		markNotificationRead(w, r, st)
	})
}

// RegisterSSERoutes registers the long-lived SSE notification stream (mounted WITHOUT JSON body limit/compression).
func RegisterSSERoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/notifications/stream", func(w http.ResponseWriter, r *http.Request) {
		streamNotifications(w, r, st)
	})
}

type notificationListResponse struct {
	UnreadCount   uint64                              `json:"unreadCount"`
	Notifications []notification.NotificationViewJSON `json:"notifications"`
}

type notificationReadResponse struct {
	ID          uuid.UUID `json:"id"`
	IsRead      bool      `json:"isRead"`
	UnreadCount uint64    `json:"unreadCount"`
}

type notificationReadAllResponse struct {
	UnreadCount uint64 `json:"unreadCount"`
}

type notificationConnectedEvent struct {
	UnreadCount uint64 `json:"unreadCount"`
}

func listNotifications(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	limit := defaultNotificationsLimit
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		parsed, err := strconv.ParseInt(rawLimit, 10, 64)
		if err != nil {
			// Match Axum Query<NotificationListQuery> rejection on invalid integer query param (400).
			apperr.StatusMessage(http.StatusBadRequest, "Failed to deserialize query string").WriteResponse(w)
			return
		}
		limit = parsed
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxNotificationsLimit {
		limit = maxNotificationsLimit
	}

	ctx := r.Context()
	var (
		docs        []notification.NotificationDoc
		listErr     *apperr.AppError
		unreadCount uint64
		unreadErr   *apperr.AppError
		wg          sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		var ok bool
		unreadCount, ok = redisclient.GetUint64(ctx, st.Redis, redisclient.KeyNotifUnread(authUser.ID))
		if !ok {
			unreadCount, unreadErr = notification.CountUnread(ctx, st.DB, authUser.ID)
			if unreadErr == nil {
				redisclient.SetUint64(ctx, st.Redis, redisclient.KeyNotifUnread(authUser.ID), unreadCount, redisclient.TTLUnread)
			}
		}
	}()

	docs, listErr = notification.ListForRecipient(ctx, st.DB, authUser.ID, limit)
	wg.Wait()

	if listErr != nil {
		listErr.WriteResponse(w)
		return
	}
	if unreadErr != nil {
		unreadErr.WriteResponse(w)
		return
	}
	views := make([]notification.NotificationViewJSON, 0, len(docs))
	for i := range docs {
		views = append(views, docs[i].ToViewJSON())
	}
	apperr.WriteExpressJSON(w, http.StatusOK, notificationListResponse{
		UnreadCount:   unreadCount,
		Notifications: views,
	})
}

func writePing(w http.ResponseWriter) error {
	if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func pumpNotificationSSE(w http.ResponseWriter, ctx context.Context, hub *realtime.RealtimeHub, sub *realtime.Subscription[realtime.NotificationStreamEvent], userID uuid.UUID, unreadCount uint64, keepAlive time.Duration) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "private, no-store, no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	h.Del("ETag")
	w.WriteHeader(http.StatusOK)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	if hub.IsShuttingDown() {
		return
	}
	connBytes, err := apperr.MarshalJSONNoEscape(notificationConnectedEvent{UnreadCount: unreadCount})
	if err != nil {
		connBytes = []byte("{}")
	}
	if err := realtime.WriteSSEEvent(w, "connected", string(connBytes)); err != nil {
		return
	}

	ticker := time.NewTicker(keepAlive)
	defer ticker.Stop()
	shutdownCh := hub.ShutdownChan()

	for {
		select {
		case <-shutdownCh:
			return
		case <-ctx.Done():
			return
		default:
		}
		select {
		case <-shutdownCh:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := writePing(w); err != nil {
				return
			}
		case <-sub.Notify():
			for {
				if hub.IsShuttingDown() {
					return
				}
				ev, lagged, ok := sub.TryRecv()
				if lagged > 0 {
					if err := realtime.WriteSSEEvent(w, realtime.SSEResyncEvent, realtime.SSEResyncData); err != nil {
						return
					}
					continue
				}
				if !ok {
					break
				}
				if ev.RecipientUserID == userID {
					if payload, mErr := apperr.MarshalJSONNoEscape(ev); mErr == nil {
						if err := realtime.WriteSSEEvent(w, "notification", string(payload)); err != nil {
							return
						}
					}
				}
			}
		}
	}
}

func streamNotifications(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	token, ok := middleware.ExtractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		qt := strings.TrimSpace(r.URL.Query().Get("token"))
		if qt != "" {
			token = qt
			ok = true
		}
	}
	if !ok {
		apperr.StatusMessage(http.StatusUnauthorized, "User is not authorized or token is missing").WriteResponse(w)
		return
	}
	authUser, appErr := middleware.VerifyJWT(token, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	ctx := r.Context()
	// Subscribe BEFORE querying unread_count to match Rust ordering and avoid missing events.
	sub := st.Realtime.SubscribeNotificationsForUser(authUser.ID)
	defer sub.Close()
	unreadCount, ok := redisclient.GetUint64(ctx, st.Redis, redisclient.KeyNotifUnread(authUser.ID))
	if !ok {
		unreadCount, appErr = notification.CountUnread(ctx, st.DB, authUser.ID)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
		redisclient.SetUint64(ctx, st.Redis, redisclient.KeyNotifUnread(authUser.ID), unreadCount, redisclient.TTLUnread)
	}
	pumpNotificationSSE(w, ctx, st.Realtime, sub, authUser.ID, unreadCount, sseKeepAliveInterval)
}

func markNotificationRead(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	notifID, appErr := base.ParseUUIDID(r.PathValue("id"), "Notification")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	found, appErr := notification.MarkRead(ctx, st.DB, notifID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if !found {
		apperr.StatusMessage(http.StatusNotFound, "Notification not found").WriteResponse(w)
		return
	}
	unreadCount, appErr := notification.CountUnread(ctx, st.DB, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	redisclient.SetUint64(ctx, st.Redis, redisclient.KeyNotifUnread(authUser.ID), unreadCount, redisclient.TTLUnread)
	nid := notifID
	st.Realtime.PublishNotification(realtime.NotificationStreamEvent{
		RecipientUserID: authUser.ID,
		Kind:            "notification_read",
		UnreadCount:     unreadCount,
		NotificationID:  &nid,
	})
	apperr.WriteExpressJSON(w, http.StatusOK, notificationReadResponse{
		ID:          notifID,
		IsRead:      true,
		UnreadCount: unreadCount,
	})
}

func markAllNotificationsRead(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if _, appErr := notification.MarkAllRead(r.Context(), st.DB, authUser.ID); appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	redisclient.SetUint64(r.Context(), st.Redis, redisclient.KeyNotifUnread(authUser.ID), 0, redisclient.TTLUnread)
	st.Realtime.PublishNotification(realtime.NotificationStreamEvent{
		RecipientUserID: authUser.ID,
		Kind:            "notifications_read_all",
		UnreadCount:     0,
	})
	apperr.WriteExpressJSON(w, http.StatusOK, notificationReadAllResponse{UnreadCount: 0})
}
