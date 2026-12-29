package callshandler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/livekit"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/call"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

const testJWTSecret = "calls-handler-test-jwt-secret"

func buildTestApp(t *testing.T, lk *config.LiveKitConfig) (*middleware.ExpressApp, *state.AppState) {
	t.Helper()
	databaseURL := "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1"
	pool, err := db.CreateLazyPool(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("CreateLazyPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       databaseURL,
		AccessTokenSecret: testJWTSecret,
		SessionSecret:     "calls-handler-session-secret",
		IsProduction:      false,
		CorsOrigin:        "http://localhost:3000",
		BackendURL:        nil,
		AppURL:            "http://localhost:3000",
		ImagesDir:         "src/images",
		Rauthy:            nil,
		LiveKit:           lk,
		S3:                nil,
	}
	st := &state.AppState{
		CookieSigner:       state.DeriveCookieKey(cfg.SessionSecret),
		Config:             cfg,
		DB:                 pool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		StartTime:          time.Now(),
		ImagesDir:          "src/images",
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		S3:                 nil,
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}

	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st, nil)
	RegisterWebhookRoutes(mux, st, nil)
	mux.HandleFunc("/", middleware.ExpressNotFoundHandler)
	return middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000"), st
}

func bearerForTestUser(t *testing.T) string {
	t.Helper()
	tok, appErr := middleware.SignJWT(middleware.JwtUser{
		ID:       base.GenerateUUID(),
		Username: "calltester",
		Email:    "calltester@example.test",
	}, testJWTSecret)
	if appErr != nil {
		t.Fatalf("SignJWT failed: %v", appErr)
	}
	return tok
}

func signWebhookJWT(t *testing.T, lk *config.LiveKitConfig, payload []byte) string {
	t.Helper()
	now := time.Now().Unix()
	nbf := now - 5
	if nbf < 0 {
		nbf = 0
	}
	exp := now + 300
	sum := sha256.Sum256(payload)
	claims := livekit.WebhookClaims{
		Iss:    lk.APIKey,
		SHA256: base64.StdEncoding.EncodeToString(sum[:]),
		Nbf:    &nbf,
		Exp:    &exp,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := tok.SignedString([]byte(lk.APISecret))
	if err != nil {
		t.Fatalf("SignedString failed: %v", err)
	}
	return signed
}

func TestRegisterRoutesNoPanic(t *testing.T) {
	mux := http.NewServeMux()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Register*Routes panicked: %v", r)
		}
	}()
	RegisterJSONRoutes(mux, &state.AppState{}, nil)
	RegisterWebhookRoutes(mux, &state.AppState{}, nil)

	id := "550e8400-e29b-41d4-a716-446655440001"
	expected := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/api/chat/calls/config", "GET /api/chat/calls/config"},
		{http.MethodGet, "/api/chat/calls/active", "GET /api/chat/calls/active"},
		{http.MethodGet, "/api/chat/conversations/" + id + "/call/active", "GET /api/chat/conversations/{id}/call/active"},
		{http.MethodPost, "/api/chat/conversations/" + id + "/call/start", "POST /api/chat/conversations/{id}/call/start"},
		{http.MethodPost, "/api/chat/calls/" + id + "/join", "POST /api/chat/calls/{call_id}/join"},
		{http.MethodPost, "/api/chat/calls/" + id + "/decline", "POST /api/chat/calls/{call_id}/decline"},
		{http.MethodPost, "/api/chat/calls/" + id + "/leave", "POST /api/chat/calls/{call_id}/leave"},
		{http.MethodPost, "/api/chat/calls/" + id + "/end", "POST /api/chat/calls/{call_id}/end"},
		{http.MethodPost, "/api/livekit/webhook", "POST /api/livekit/webhook"},
	}
	for _, tc := range expected {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		_, pattern := mux.Handler(req)
		if pattern != tc.want {
			t.Errorf("%s %s matched %q, want %q", tc.method, tc.path, pattern, tc.want)
		}
	}
}

func TestCallConfigEndpointRequiresAuthAndNeverExposesSecrets(t *testing.T) {
	appUnconfigured, _ := buildTestApp(t, nil)

	unauthReq := httptest.NewRequest(http.MethodGet, "/api/Chat/Calls/Config", nil)
	unauthRec := httptest.NewRecorder()
	appUnconfigured.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status: got %d, want 401", unauthRec.Code)
	}

	token := bearerForTestUser(t)
	req := httptest.NewRequest(http.MethodGet, "/api/Chat/Calls/Config/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	appUnconfigured.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unconfigured status: got %d, want 200", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != apperr.CacheControlPrivateNoStore {
		t.Errorf("Cache-Control: got %q, want %q", cc, apperr.CacheControlPrivateNoStore)
	}
	if got, want := rec.Body.String(), `{"configured":false}`; got != want {
		t.Errorf("unconfigured body: got %s, want %s", got, want)
	}

	appConfigured, _ := buildTestApp(t, &config.LiveKitConfig{
		URL:       "wss://livekit.codeandcafe.com",
		APIKey:    "SECRET_API_KEY_VALUE",
		APISecret: "SECRET_API_SECRET_VALUE",
	})
	req2 := httptest.NewRequest(http.MethodGet, "/api/chat/calls/config", nil)
	req2.Header.Set("Authorization", "Bearer "+token)
	rec2 := httptest.NewRecorder()
	appConfigured.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("configured status: got %d, want 200", rec2.Code)
	}
	raw := rec2.Body.String()
	if strings.Contains(raw, "SECRET_API_KEY_VALUE") || strings.Contains(raw, "SECRET_API_SECRET_VALUE") {
		t.Fatalf("config leaked secret: %s", raw)
	}
	if want := `{"configured":true,"livekitUrl":"wss://livekit.codeandcafe.com"}`; raw != want {
		t.Errorf("configured body: got %s, want %s", raw, want)
	}
}

func TestWebhookEndpointReturns503WhenUnconfigured401OnBadSigAnd200OnValidUnknownRoom(t *testing.T) {
	appUnconfigured, _ := buildTestApp(t, nil)

	req503 := httptest.NewRequest(http.MethodPost, "/api/LiveKit/Webhook/", strings.NewReader(`{"event":"room_started"}`))
	req503.Header.Set("Content-Type", "application/webhook+json")
	rec503 := httptest.NewRecorder()
	appUnconfigured.ServeHTTP(rec503, req503)
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("503 status: got %d, want 503", rec503.Code)
	}
	if cc := rec503.Header().Get("Cache-Control"); cc != apperr.CacheControlPrivateNoStore {
		t.Errorf("503 Cache-Control: got %q, want %q", cc, apperr.CacheControlPrivateNoStore)
	}
	var json503 map[string]any
	if err := json.Unmarshal(rec503.Body.Bytes(), &json503); err != nil {
		t.Fatalf("unmarshal 503 failed: %v", err)
	}
	if json503["code"] != codeLiveKitNotConfigured {
		t.Errorf("503 code: got %v, want %s", json503["code"], codeLiveKitNotConfigured)
	}

	lk := &config.LiveKitConfig{
		URL:       "wss://livekit.codeandcafe.com",
		APIKey:    "APILKTest",
		APISecret: "super-secret-webhook-signing-key-123456",
	}
	appConfigured, _ := buildTestApp(t, lk)

	// Invalid signature -> 401.
	req401 := httptest.NewRequest(http.MethodPost, "/api/livekit/webhook", strings.NewReader(`{"event":"room_started"}`))
	req401.Header.Set("Content-Type", "application/webhook+json")
	req401.Header.Set("Authorization", "not-a-valid-jwt")
	rec401 := httptest.NewRecorder()
	appConfigured.ServeHTTP(rec401, req401)
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("401 status: got %d, want 401", rec401.Code)
	}

	// Valid signed webhook with no room -> 200 {"ok":true} without hitting DB (and no Cache-Control).
	payload := []byte(`{"event":"track_published"}`)
	jwtStr := signWebhookJWT(t, lk, payload)
	req200 := httptest.NewRequest(http.MethodPost, "/api/LiveKit/Webhook", bytes.NewReader(payload))
	req200.Header.Set("Content-Type", "application/webhook+json")
	req200.Header.Set("Authorization", jwtStr)
	rec200 := httptest.NewRecorder()
	appConfigured.ServeHTTP(rec200, req200)
	if rec200.Code != http.StatusOK {
		t.Fatalf("200 status: got %d, want 200 (body=%s)", rec200.Code, rec200.Body.String())
	}
	if cc := rec200.Header().Get("Cache-Control"); cc != "" {
		t.Errorf("webhook 200 should not set Cache-Control, got %q", cc)
	}
	if got, want := rec200.Body.String(), `{"ok":true}`; got != want {
		t.Errorf("200 body: got %s, want %s", got, want)
	}
}

func TestWebhookEnforces256KiBBodyLimit(t *testing.T) {
	app, _ := buildTestApp(t, nil)
	oversized := bytes.Repeat([]byte("a"), int(middleware.LiveKitWebhookBodyLimitBytes)+1)
	req := httptest.NewRequest(http.MethodPost, "/api/livekit/webhook", bytes.NewReader(oversized))
	req.Header.Set("Content-Type", "application/webhook+json")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized webhook status: got %d, want 413", rec.Code)
	}
}

func TestStartCallRejectsInvalidCallTypeAndBadUUIDBeforeDB(t *testing.T) {
	app, _ := buildTestApp(t, nil)
	token := bearerForTestUser(t)

	badUUIDReq := httptest.NewRequest(http.MethodPost, "/api/Chat/Conversations/not-a-uuid/Call/Start", strings.NewReader(`{"callType":"audio"}`))
	badUUIDReq.Header.Set("Authorization", "Bearer "+token)
	badUUIDReq.Header.Set("Content-Type", "application/json")
	badUUIDRec := httptest.NewRecorder()
	app.ServeHTTP(badUUIDRec, badUUIDReq)
	if badUUIDRec.Code != http.StatusBadRequest {
		t.Fatalf("bad uuid status: got %d, want 400", badUUIDRec.Code)
	}

	convID := base.GenerateUUID()
	badTypeReq := httptest.NewRequest(http.MethodPost, "/api/Chat/Conversations/"+convID.String()+"/Call/Start", strings.NewReader(`{"callType":"hologram"}`))
	badTypeReq.Header.Set("Authorization", "Bearer "+token)
	badTypeReq.Header.Set("Content-Type", "application/json")
	badTypeRec := httptest.NewRecorder()
	app.ServeHTTP(badTypeRec, badTypeReq)
	if badTypeRec.Code != http.StatusBadRequest {
		t.Fatalf("bad callType status: got %d, want 400", badTypeRec.Code)
	}

	// Null top-level body must return 400 (matching serde struct decoding).
	nullReq := httptest.NewRequest(http.MethodPost, "/api/Chat/Conversations/"+convID.String()+"/Call/Start", strings.NewReader(`null`))
	nullReq.Header.Set("Authorization", "Bearer "+token)
	nullReq.Header.Set("Content-Type", "application/json")
	nullRec := httptest.NewRecorder()
	app.ServeHTTP(nullRec, nullReq)
	if nullRec.Code != http.StatusBadRequest {
		t.Fatalf("null body status: got %d, want 400", nullRec.Code)
	}
}

func TestCallReaperExitsPromptlyOnShutdown(t *testing.T) {
	// Case 1: shutdown triggered immediately before goroutine parks.
	_, stImmediate := buildTestApp(t, nil)
	doneImmediate := spawnCallReaperWithDone(context.Background(), stImmediate, nil)
	stImmediate.Realtime.TriggerShutdown()
	select {
	case <-doneImmediate:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper goroutine hung on immediate shutdown")
	}

	// Case 2: shutdown triggered while reaper is parked in select.
	_, stParked := buildTestApp(t, nil)
	doneParked := spawnCallReaperWithDone(context.Background(), stParked, nil)
	time.Sleep(10 * time.Millisecond)
	stParked.Realtime.TriggerShutdown()
	select {
	case <-doneParked:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper goroutine hung after parking")
	}

	// Case 3: context cancellation exits reaper promptly.
	_, stCtx := buildTestApp(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	doneCtx := spawnCallReaperWithDone(ctx, stCtx, nil)
	cancel()
	select {
	case <-doneCtx:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper goroutine hung on context cancel")
	}
}

func TestCodedErrorResponsesAndEnvelopesMatchContractJSON(t *testing.T) {
	notCfg, err := apperr.MarshalJSONNoEscape(codedErrorResponse{
		Status:  503,
		Code:    codeLiveKitNotConfigured,
		Message: msgLiveKitNotConfigured,
	})
	if err != nil {
		t.Fatalf("marshal notCfg: %v", err)
	}
	wantNotCfg := `{"status":503,"code":"LIVEKIT_NOT_CONFIGURED","message":"Video/audio calling is not configured on this server"}`
	if string(notCfg) != wantNotCfg {
		t.Errorf("notCfg: got %s, want %s", notCfg, wantNotCfg)
	}

	ended, err := apperr.MarshalJSONNoEscape(codedErrorResponse{
		Status:  409,
		Code:    codeCallAlreadyEnded,
		Message: msgCallAlreadyEnded,
	})
	if err != nil {
		t.Fatalf("marshal ended: %v", err)
	}
	wantEnded := `{"status":409,"code":"CALL_ALREADY_ENDED","message":"Call has already ended"}`
	if string(ended) != wantEnded {
		t.Errorf("ended: got %s, want %s", ended, wantEnded)
	}

	optNil, err := apperr.MarshalJSONNoEscape(optionalCallResponse{Call: nil})
	if err != nil || string(optNil) != `{"call":null}` {
		t.Errorf("optionalCallResponse nil: got (%s, %v)", optNil, err)
	}

	emptyActive, err := apperr.MarshalJSONNoEscape(activeCallsResponse{Calls: []call.ChatCallViewJSON{}})
	if err != nil || string(emptyActive) != `{"calls":[]}` {
		t.Errorf("activeCallsResponse empty: got (%s, %v)", emptyActive, err)
	}
}

func TestParseWebhookActionRoutesCallEventsAndSkipsUnrelatedOrMalformed(t *testing.T) {
	uid := uuid.MustParse("550e8400-e29b-41d4-a716-446655440011")

	parse := func(raw string) livekit.WebhookEvent {
		t.Helper()
		var ev livekit.WebhookEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			t.Fatalf("unmarshal %s: %v", raw, err)
		}
		return ev
	}

	leftEv := parse(`{"event":"participant_left","room":{"name":" cnc-call-123 "},"participant":{"identity":" ` + uid.String() + ` "}}`)
	if got, ok := parseWebhookAction(&leftEv); !ok || got != (webhookCallAction{
		kind:     webhookActionParticipantLeft,
		roomName: "cnc-call-123",
		userID:   uid,
	}) {
		t.Errorf("participant_left: got (%+v, %v)", got, ok)
	}

	joinedEv := parse(`{"event":"participant_joined","room":{"name":"cnc-call-123"},"participant":{"identity":"` + uid.String() + `"}}`)
	if got, ok := parseWebhookAction(&joinedEv); !ok || got != (webhookCallAction{
		kind:     webhookActionParticipantJoined,
		roomName: "cnc-call-123",
		userID:   uid,
	}) {
		t.Errorf("participant_joined: got (%+v, %v)", got, ok)
	}

	finishedEv := parse(`{"event":"room_finished","room":{"name":"cnc-call-123"}}`)
	if got, ok := parseWebhookAction(&finishedEv); !ok || got != (webhookCallAction{
		kind:     webhookActionRoomFinished,
		roomName: "cnc-call-123",
	}) {
		t.Errorf("room_finished: got (%+v, %v)", got, ok)
	}

	for _, raw := range []string{
		`{"event":"participant_left","room":{"name":"cnc-call-123"},"participant":{"identity":"egress-recorder"}}`,
		`{"event":"room_finished","room":{"name":"   "}}`,
		`{"event":"track_published","room":{"name":"cnc-call-123"},"participant":{"identity":"` + uid.String() + `"}}`,
	} {
		ev := parse(raw)
		if got, ok := parseWebhookAction(&ev); ok {
			t.Errorf("expected no action for %s, got %+v", raw, got)
		}
	}
}

func TestWebhookEndpointShortCircuitsNonCallEventsAndNonUUIDParticipantLeftBeforeDB(t *testing.T) {
	lk := &config.LiveKitConfig{
		URL:       "wss://livekit.codeandcafe.com",
		APIKey:    "APILKTest",
		APISecret: "super-secret-webhook-signing-key-123456",
	}
	app, _ := buildTestApp(t, lk)

	for _, payload := range []string{
		`{"event":"track_published","room":{"name":"cnc-call-abc"}}`,
		`{"event":"room_started","room":{"name":"cnc-call-abc"}}`,
		`{"event":"participant_left","room":{"name":"cnc-call-abc"},"participant":{"identity":"not-a-uuid"}}`,
		`{}`,
	} {
		raw := []byte(payload)
		jwtStr := signWebhookJWT(t, lk, raw)
		req := httptest.NewRequest(http.MethodPost, "/api/livekit/webhook", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/webhook+json")
		req.Header.Set("Authorization", jwtStr)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("payload %s: got status %d, want 200", payload, rec.Code)
		}
		if got := rec.Body.String(); got != `{"ok":true}` {
			t.Errorf("payload %s: got %s, want {\"ok\":true}", payload, got)
		}
	}
}

func TestWebhookParticipantLeftVsExplicitLeaveHandlerOutcomes(t *testing.T) {
	initID := uuid.MustParse("00000000-0000-0000-0000-000000000065")
	peerID := uuid.MustParse("00000000-0000-0000-0000-0000000000ca")

	rawWebhook := `{"event":"participant_left","room":{"name":"cnc-call-550e8400-e29b-41d4-a716-446655440099"},"participant":{"identity":"` + peerID.String() + `"}}`
	var ev livekit.WebhookEvent
	if err := json.Unmarshal([]byte(rawWebhook), &ev); err != nil {
		t.Fatalf("unmarshal webhook: %v", err)
	}
	action, ok := parseWebhookAction(&ev)
	if !ok || action.kind != webhookActionParticipantLeft {
		t.Fatalf("expected ParticipantLeft action, got (%+v, %v)", action, ok)
	}
	if action.userID != peerID {
		t.Fatalf("userID: got %s, want %s", action.userID, peerID)
	}

	// Webhook participant_left on 1-1 active call with 1 peer still joined -> Updated (false), NOT Finalized.
	if s, r, fin := call.DecideLeaveOutcomeForSource(call.CallLeaveWebhook, "active", true, "direct", initID, action.userID, 1); fin {
		t.Errorf("expected non-finalized, got (%q, %q, %v)", s, r, fin)
	}

	// Webhook participant_left on 1-1 active call when last peer drops -> Finalized ("ended", "completed").
	if s, r, fin := call.DecideLeaveOutcomeForSource(call.CallLeaveWebhook, "active", true, "direct", initID, initID, 0); !fin || s != "ended" || r != "completed" {
		t.Errorf("expected (ended, completed, true), got (%q, %q, %v)", s, r, fin)
	}

	// Webhook participant_left during ringing (initiator transient reconnect) -> keeps ringing alive.
	if s, r, fin := call.DecideLeaveOutcomeForSource(call.CallLeaveWebhook, "ringing", false, "direct", initID, initID, 0); fin {
		t.Errorf("expected ringing kept alive, got (%q, %q, %v)", s, r, fin)
	}

	// Explicit POST /api/chat/calls/{callId}/leave on 1-1 active call with 1 peer remaining -> Finalized immediately.
	if s, r, fin := call.DecideLeaveOutcomeForSource(call.CallLeaveExplicit, "active", true, "direct", initID, action.userID, 1); !fin || s != "ended" || r != "completed" {
		t.Errorf("expected (ended, completed, true), got (%q, %q, %v)", s, r, fin)
	}
}

func TestCallReaperActivityTrackingWakesOnlyOnCallEvents(t *testing.T) {
	hub := realtime.NewRealtimeHub()
	uid := base.GenerateUUID()
	startSeq := hub.CallActivitySeq()

	// Normal chat message must NOT wake idle call reaper.
	hub.PublishChat(realtime.ChatStreamEvent{
		RecipientUserID: uid,
		Kind:            "message_created",
	})
	if hub.CallActivitySeq() != startSeq {
		t.Fatalf("message_created should not increment CallActivitySeq: got %d, want %d", hub.CallActivitySeq(), startSeq)
	}

	// call_started / call_updated MUST increment CallActivitySeq.
	hub.PublishChat(realtime.ChatStreamEvent{
		RecipientUserID: uid,
		Kind:            "call_started",
	})
	if hub.CallActivitySeq() != startSeq+1 {
		t.Fatalf("call_started should increment CallActivitySeq: got %d, want %d", hub.CallActivitySeq(), startSeq+1)
	}
	hub.PublishChat(realtime.ChatStreamEvent{
		RecipientUserID: uid,
		Kind:            "call_updated",
	})
	if hub.CallActivitySeq() != startSeq+2 {
		t.Fatalf("call_updated should increment CallActivitySeq: got %d, want %d", hub.CallActivitySeq(), startSeq+2)
	}

	// Webhook activity sequence also advances cleanly.
	beforeWH := webhookCallActivitySeq.Load()
	markWebhookCallActivity()
	if webhookCallActivitySeq.Load() != beforeWH+1 {
		t.Fatal("expected markWebhookCallActivity to increment webhookCallActivitySeq")
	}
}
