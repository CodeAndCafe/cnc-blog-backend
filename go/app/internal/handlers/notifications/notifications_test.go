package notifications

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

func lazyTestState(t *testing.T) *state.AppState {
	t.Helper()
	pool, err := db.CreateLazyPool(context.Background(), "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &state.AppState{
		Config: &config.AppConfig{
			Port:              3001,
			HostName:          "127.0.0.1",
			AccessTokenSecret: "notif-test-secret",
			SessionSecret:     "s",
			CorsOrigin:        "http://localhost:3000",
			AppURL:            "http://localhost:3000",
			ImagesDir:         t.TempDir(),
		},
		DB:                 pool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       middleware.DeriveCookieKey("s"),
		StartTime:          time.Now(),
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
}

func TestRoutesRegisterAndAuthAndValidation(t *testing.T) {
	st := lazyTestState(t)
	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st)
	RegisterSSERoutes(mux, st)

	for _, tc := range [][2]string{
		{http.MethodGet, "/api/notifications"},
		{http.MethodPost, "/api/notifications/read-all"},
		{http.MethodPatch, "/api/notifications/bad-id/read"},
		{http.MethodGet, "/api/notifications/stream"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc[0], tc[1], nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s expected 401, got %d", tc[0], tc[1], rec.Code)
		}
	}

	tok, _ := middleware.SignJWT(middleware.JwtUser{Username: "u", Email: "u@e.com", ID: base.GenerateUUID()}, st.Config.AccessTokenSecret)
	req := httptest.NewRequest(http.MethodPatch, "/api/notifications/not-a-uuid/read", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid Notification UUID: not-a-uuid") {
		t.Fatalf("expected 400 invalid uuid, got %d %s", rec.Code, rec.Body.String())
	}

	// Invalid query ?token= returns 401.
	badSSE := httptest.NewRecorder()
	mux.ServeHTTP(badSSE, httptest.NewRequest(http.MethodGet, "/api/notifications/stream?token=invalid", nil))
	if badSSE.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bad query token, got %d", badSSE.Code)
	}
}

func TestPumpNotificationSSEFiltersAndResyncAndShutdown(t *testing.T) {
	hub := realtime.NewRealtimeHub()
	sub := hub.SubscribeNotifications()
	defer sub.Close()

	uid := base.GenerateUUID()
	other := base.GenerateUUID()
	rec := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		pumpNotificationSSE(rec, ctx, hub, sub, uid, 3, 50*time.Millisecond)
	}()

	time.Sleep(15 * time.Millisecond)
	hub.PublishNotification(realtime.NotificationStreamEvent{RecipientUserID: other, Kind: "notifications_read_all", UnreadCount: 0})
	hub.PublishNotification(realtime.NotificationStreamEvent{RecipientUserID: uid, Kind: "notification_read", UnreadCount: 2})
	time.Sleep(15 * time.Millisecond)
	hub.TriggerShutdown()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("notification SSE did not terminate on shutdown")
	}

	if rec.Header().Get("Content-Type") != "text/event-stream" ||
		rec.Header().Get("Cache-Control") != "private, no-store, no-cache, no-transform" ||
		rec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("headers = %v", rec.Header())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `event: connected`+"\n"+`data: {"unreadCount":3}`+"\n\n") {
		t.Fatalf("missing connected event in %q", body)
	}
	if !strings.Contains(body, `"notification_read"`) || strings.Contains(body, `"notifications_read_all"`) {
		t.Fatalf("filter mismatch in %q", body)
	}
}
