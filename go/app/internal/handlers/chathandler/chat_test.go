package chathandler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

// Compile-time signature assertions for exported routes, sweeper, and callshandler bridge helpers.
var (
	_ func(*http.ServeMux, *state.AppState)  = RegisterJSONRoutes
	_ func(*http.ServeMux, *state.AppState)  = RegisterUploadRoutes
	_ func(*http.ServeMux, *state.AppState)  = RegisterDownloadRoutes
	_ func(*http.ServeMux, *state.AppState)  = RegisterSSERoutes
	_ func(context.Context, *state.AppState) = SpawnPresenceSweeper

	_ func(context.Context, base.DBTX, uuid.UUID) (chat.ChatUserDirectoryJSON, *apperr.AppError)                                                                                   = ResolveChatUserClient
	_ func(context.Context, base.DBTX, uuid.UUID, uuid.UUID) (*chat.ChatConversationDoc, *apperr.AppError)                                                                         = RequireConversationMemberClient
	_ func(context.Context, *state.AppState, base.DBTX, *chat.ChatConversationDoc, uuid.UUID, string, *chat.ChatMessageViewJSON) (chat.ChatConversationViewJSON, *apperr.AppError) = BroadcastAndLoadConversationWithClient
)

const testJWTSecret = "chat-sticker-test-secret"

func uuidFromU128(hi, lo uint64) uuid.UUID {
	var u uuid.UUID
	binary.BigEndian.PutUint64(u[0:8], hi)
	binary.BigEndian.PutUint64(u[8:16], lo)
	return u
}

func uuidFromLow(lo uint64) uuid.UUID {
	return uuidFromU128(0, lo)
}

func u64Ptr(v uint64) *uint64 { return &v }

func buildChatTestAppWithState(t *testing.T, s3PublicURL *string) (*middleware.ExpressApp, *state.AppState) {
	t.Helper()
	databaseURL := "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:1/cnc_blog_unit_test"
	pool, err := db.CreateLazyPool(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("create lazy pool: %v", err)
	}
	t.Cleanup(func() { pool.Close() })

	var s3Cfg *config.S3Config
	if s3PublicURL != nil {
		s3Cfg = &config.S3Config{
			Endpoint:        "https://s3.example.test",
			PublicURL:       *s3PublicURL,
			Bucket:          "cnc-blog",
			ChatBucket:      "cnc-blog-chat",
			Region:          "us-east-1",
			AccessKeyID:     "test-key",
			SecretAccessKey: "test-secret",
		}
	}
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       databaseURL,
		AccessTokenSecret: testJWTSecret,
		SessionSecret:     "chat-sticker-test-session",
		IsProduction:      false,
		CorsOrigin:        "http://localhost:3000",
		BackendURL:        nil,
		AppURL:            "http://localhost:3000",
		ImagesDir:         "src/images",
		S3:                s3Cfg,
	}
	st := &state.AppState{
		Config:             cfg,
		DB:                 pool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:          time.Now(),
		ImagesDir:          cfg.ImagesDir,
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		S3:                 nil,
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st)
	RegisterSSERoutes(mux, st)
	RegisterUploadRoutes(mux, st)
	RegisterDownloadRoutes(mux, st)
	return middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000"), st
}

func doReq(app http.Handler, method, target string, headers map[string]string, body string) *httptest.ResponseRecorder {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, r)
	req.Host = "localhost:3001"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	return rec
}

func mustSignTestJWT(t *testing.T, id uuid.UUID, username, email string) string {
	t.Helper()
	tok, appErr := middleware.SignJWT(middleware.JwtUser{
		ID:       id,
		Username: username,
		Email:    email,
	}, testJWTSecret)
	if appErr != nil {
		t.Fatalf("sign jwt: %v", appErr)
	}
	return tok
}

func readFrameWithTimeout(t *testing.T, reader *bufio.Reader, timeout time.Duration) (string, bool) {
	t.Helper()
	type res struct {
		frame string
		ok    bool
	}
	ch := make(chan res, 1)
	go func() {
		var buf strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				buf.WriteString(line)
				if line == "\n" && buf.Len() > 1 {
					ch <- res{frame: buf.String(), ok: true}
					return
				}
			}
			if err != nil {
				if buf.Len() > 0 {
					ch <- res{frame: buf.String(), ok: true}
					return
				}
				ch <- res{ok: false}
				return
			}
		}
	}()
	select {
	case out := <-ch:
		return out.frame, out.ok
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for SSE frame after %v", timeout)
		return "", false
	}
}

func TestRegisterRoutesNoPanic(t *testing.T) {
	_, st := buildChatTestAppWithState(t, nil)

	// Separate muxes (matching middleware-grouped router layout).
	RegisterJSONRoutes(http.NewServeMux(), st)
	RegisterUploadRoutes(http.NewServeMux(), st)
	RegisterDownloadRoutes(http.NewServeMux(), st)
	RegisterSSERoutes(http.NewServeMux(), st)

	// Combined single mux (including calls.rs wildcard patterns) must not panic on conflicts.
	combined := http.NewServeMux()
	RegisterJSONRoutes(combined, st)
	RegisterUploadRoutes(combined, st)
	RegisterDownloadRoutes(combined, st)
	RegisterSSERoutes(combined, st)
	noop := func(http.ResponseWriter, *http.Request) {}
	combined.HandleFunc("GET /api/chat/calls/config", noop)
	combined.HandleFunc("GET /api/chat/calls/active", noop)
	combined.HandleFunc("GET /api/chat/conversations/{id}/call/active", noop)
	combined.HandleFunc("POST /api/chat/conversations/{id}/call/start", noop)
	combined.HandleFunc("POST /api/chat/calls/{call_id}/join", noop)
	combined.HandleFunc("POST /api/chat/calls/{call_id}/decline", noop)
	combined.HandleFunc("POST /api/chat/calls/{call_id}/leave", noop)
	combined.HandleFunc("POST /api/chat/calls/{call_id}/end", noop)
}

func TestParseUniqueUUIDsDeduplicatesPreservingOrderAndRejectsInvalid(t *testing.T) {
	u1 := uuidFromU128(0x550e_8400_e29b_41d4, 0xa716_4466_5544_0001)
	u2 := uuidFromU128(0x550e_8400_e29b_41d4, 0xa716_4466_5544_0002)
	raw := []string{u1.String(), strings.ToUpper(u2.String()), u1.String()}
	got, err := parseUniqueUUIDs(raw, "User")
	if err != nil || !slices.Equal(got, []uuid.UUID{u1, u2}) {
		t.Fatalf("got (%v, %v), want ([%v %v], nil)", got, err, u1, u2)
	}

	_, err = parseUniqueUUIDs([]string{u1.String(), "not-a-uuid"}, "User")
	if err == nil || err.StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400, got %v", err)
	}
}

func TestPrepareForwardTargetsDeduplicatesAuthorAndRejectsEmptyOrOversizedBeforeDB(t *testing.T) {
	caller := uuidFromLow(1)
	author := uuidFromLow(2)
	peer := uuidFromLow(3)
	conv := uuidFromLow(10)

	explicit, dms, err := prepareForwardTargets(
		caller,
		&author,
		[]string{conv.String()},
		[]string{caller.String(), author.String(), peer.String()},
	)
	if err != nil || !slices.Equal(explicit, []uuid.UUID{conv}) || !slices.Equal(dms, []uuid.UUID{author, peer}) {
		t.Fatalf("got (%v, %v, %v)", explicit, dms, err)
	}

	if _, _, err := prepareForwardTargets(caller, nil, nil, []string{caller.String()}); err == nil || err.StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400 for self-only recipient, got %v", err)
	}

	fortyNine := make([]string, 49)
	for i := range fortyNine {
		fortyNine[i] = uuidFromLow(uint64(100 + i)).String()
	}
	if _, _, err := prepareForwardTargets(caller, &author, fortyNine, []string{author.String()}); err != nil {
		t.Fatalf("expected 50 total (with author deduped) to succeed, got %v", err)
	}

	fifty := make([]string, 50)
	for i := range fifty {
		fifty[i] = uuidFromLow(uint64(100 + i)).String()
	}
	if _, _, err := prepareForwardTargets(caller, &author, fifty, nil); err == nil || err.StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400 for 51 targets, got %v", err)
	}
}

func TestChatResponseDTOsSerializeWithExpectedCamelCaseKeys(t *testing.T) {
	b, err := apperr.MarshalJSONNoEscape(chatConnectedEvent{TotalUnread: 4})
	if err != nil || string(b) != `{"totalUnread":4}` {
		t.Fatalf("connected: got (%s, %v)", b, err)
	}

	convID := uuidFromU128(0x550e_8400_e29b_41d4, 0xa716_4466_5544_0099)
	b, err = apperr.MarshalJSONNoEscape(markReadResponse{ConversationID: convID, UnreadCount: 0, TotalUnread: 1})
	wantRead := `{"conversationId":"550e8400-e29b-41d4-a716-446655440099","unreadCount":0,"totalUnread":1}`
	if err != nil || string(b) != wantRead {
		t.Fatalf("markRead: got (%s, %v), want %s", b, err, wantRead)
	}

	b, err = apperr.MarshalJSONNoEscape(forwardPostResponse{
		ForwardedCount: 0,
		Conversations:  []chat.ChatConversationViewJSON{},
		Messages:       []chat.ChatMessageViewJSON{},
	})
	wantFwd := `{"forwardedCount":0,"conversations":[],"messages":[]}`
	if err != nil || string(b) != wantFwd {
		t.Fatalf("forwardPost: got (%s, %v), want %s", b, err, wantFwd)
	}
}

func TestChatSSEStreamEmitsResyncOnLagAndExitsPromptlyOnShutdown(t *testing.T) {
	hub := realtime.NewRealtimeHub()
	uid := uuidFromLow(0x9999)
	chatSub := hub.SubscribeChat()
	defer chatSub.Close()
	presSub := hub.SubscribePresence()
	defer presSub.Close()

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = pw.Close() }()
		writeChatSSELoop(context.Background(), pw, nil, uid, 3, chatSub, presSub, hub.ShutdownChan(), nil, 15*time.Second)
	}()

	// Push 520 events while the writer is blocked waiting for us to read `connected`
	// so the 512-slot channel deterministically overflows before drainChat runs.
	for range 520 {
		hub.PublishChat(realtime.ChatStreamEvent{
			RecipientUserID: uuidFromLow(0x1111),
			Kind:            "conversation_read",
			TotalUnread:     0,
		})
	}

	reader := bufio.NewReader(pr)
	connected, ok := readFrameWithTimeout(t, reader, 2*time.Second)
	if !ok || !strings.Contains(connected, "event: connected") || !strings.Contains(connected, `{"totalUnread":3}`) {
		t.Fatalf("unexpected connected frame: ok=%v frame=%q", ok, connected)
	}

	resync, ok := readFrameWithTimeout(t, reader, 2*time.Second)
	if !ok || !strings.Contains(resync, "event: resync") || !strings.Contains(resync, `data: {"resync":true}`) {
		t.Fatalf("unexpected resync frame: ok=%v frame=%q", ok, resync)
	}

	hub.TriggerShutdown()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("SSE stream hung instead of exiting on shutdown")
	}
}

func TestDetectChatAttachmentMIMEBlocksSVGAndHTMLSpoofing(t *testing.T) {
	pngBytes := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0}
	if got := detectChatAttachmentMIME(pngBytes, strPtr("application/octet-stream"), "photo.bin"); got != "image/png" {
		t.Fatalf("got %q, want image/png", got)
	}

	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	svgMIME := detectChatAttachmentMIME(svg, strPtr("image/png"), "innocent.png")
	if svgMIME != "image/svg+xml" || chat.ClassifyAttachmentKind(svgMIME) != "file" {
		t.Fatalf("svg spoof: mime=%q kind=%q", svgMIME, chat.ClassifyAttachmentKind(svgMIME))
	}

	html := []byte(`  <!DOCTYPE html><html><script>alert(1)</script></html>`)
	htmlMIME := detectChatAttachmentMIME(html, strPtr("image/jpeg"), "pic.jpg")
	if htmlMIME != "text/html" || chat.ClassifyAttachmentKind(htmlMIME) != "file" {
		t.Fatalf("html spoof: mime=%q kind=%q", htmlMIME, chat.ClassifyAttachmentKind(htmlMIME))
	}

	if got := detectChatAttachmentMIME([]byte("%PDF-1.7\n..."), nil, "doc.bin"); got != "application/pdf" {
		t.Fatalf("pdf: got %q", got)
	}

	mp4Ftyp := []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0}
	mp4MIME := detectChatAttachmentMIME(mp4Ftyp, strPtr("application/octet-stream"), "clip.bin")
	if mp4MIME != "video/mp4" || chat.ClassifyAttachmentKind(mp4MIME) != "video" {
		t.Fatalf("mp4: mime=%q", mp4MIME)
	}

	m4aIsom := []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0}
	if got := detectChatAttachmentMIME(m4aIsom, strPtr("audio/mp4"), "voice.m4a"); got != "audio/mp4" {
		t.Fatalf("m4a: got %q, want audio/mp4", got)
	}

	qtFtyp := []byte{0, 0, 0, 0x14, 'f', 't', 'y', 'p', 'q', 't', ' ', ' ', 0, 0, 0, 0}
	if got := detectChatAttachmentMIME(qtFtyp, nil, "iphone.mov"); got != "video/quicktime" || chat.ClassifyAttachmentKind(got) != "video" {
		t.Fatalf("qt: got %q", got)
	}

	m4vFtyp := []byte{0, 0, 0, 0x14, 'f', 't', 'y', 'p', 'M', '4', 'V', ' ', 0, 0, 0, 0}
	if got := detectChatAttachmentMIME(m4vFtyp, nil, "clip.m4v"); got != "video/x-m4v" || chat.ClassifyAttachmentKind(got) != "video" {
		t.Fatalf("m4v: got %q", got)
	}

	if got := detectChatAttachmentMIME([]byte("OggS\x00\x02"), nil, "demo.ogv"); got != "video/ogg" {
		t.Fatalf("ogv: got %q", got)
	}
	if got := detectChatAttachmentMIME([]byte("random"), strPtr("video/webm"), "demo.webm"); got != "video/webm" {
		t.Fatalf("webm: got %q", got)
	}

	svgAsVideo := detectChatAttachmentMIME(svg, strPtr("video/mp4"), "spoof.mp4")
	if svgAsVideo != "image/svg+xml" || chat.ClassifyAttachmentKind(svgAsVideo) != "file" {
		t.Fatalf("svg as video: mime=%q", svgAsVideo)
	}

	// Hardened EBML (WebM/MKV), 3GP, HEIC, HEIF magic-byte sniffing and extension fallbacks.
	ebmlWebM := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01, 0x42, 0x82, 0x84, 'w', 'e', 'b', 'm'}
	if got := detectChatAttachmentMIME(ebmlWebM, strPtr("application/octet-stream"), "clip.bin"); got != "video/webm" || chat.ClassifyAttachmentKind(got) != "video" {
		t.Fatalf("webm ebml: got %q", got)
	}
	ebmlBare := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x00, 0x00, 0x00, 0x00}
	if got := detectChatAttachmentMIME(ebmlBare, nil, "movie.mkv"); got != "video/x-matroska" || chat.ClassifyAttachmentKind(got) != "video" {
		t.Fatalf("mkv ext ebml: got %q", got)
	}
	ebmlMatroska := append([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x82, 0x88}, []byte("matroska")...)
	if got := detectChatAttachmentMIME(ebmlMatroska, strPtr("application/octet-stream"), "movie.bin"); got != "video/x-matroska" || chat.ClassifyAttachmentKind(got) != "video" {
		t.Fatalf("matroska doctype ebml: got %q", got)
	}
	if got := detectChatAttachmentMIME(ebmlBare, strPtr("audio/webm"), "voice.webm"); got != "audio/webm" || chat.ClassifyAttachmentKind(got) != "audio" {
		t.Fatalf("audio webm ebml: got %q", got)
	}

	for _, brand := range []string{"3gp4", "3gp5", "3gp6"} {
		ftyp3gp := append([]byte{0, 0, 0, 0x14, 'f', 't', 'y', 'p'}, []byte(brand)...)
		if got := detectChatAttachmentMIME(ftyp3gp, strPtr("application/octet-stream"), "cam.bin"); got != "video/3gpp" || chat.ClassifyAttachmentKind(got) != "video" {
			t.Fatalf("3gp %s: got %q", brand, got)
		}
	}

	for _, brand := range []string{"heic", "heix"} {
		ftypHeic := append([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p'}, []byte(brand)...)
		if got := detectChatAttachmentMIME(ftypHeic, strPtr("application/octet-stream"), "photo.bin"); got != "image/heic" || chat.ClassifyAttachmentKind(got) != "image" {
			t.Fatalf("heic %s: got %q", brand, got)
		}
	}
	ftypMif1 := []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'm', 'i', 'f', '1'}
	if got := detectChatAttachmentMIME(ftypMif1, strPtr("application/octet-stream"), "photo.bin"); got != "image/heif" || chat.ClassifyAttachmentKind(got) != "image" {
		t.Fatalf("heif mif1: got %q", got)
	}

	extCases := []struct {
		name string
		mime string
		kind string
	}{
		{"a.mp4", "video/mp4", "video"},
		{"a.webm", "video/webm", "video"},
		{"a.mov", "video/quicktime", "video"},
		{"a.m4v", "video/x-m4v", "video"},
		{"a.ogv", "video/ogg", "video"},
		{"a.3gp", "video/3gpp", "video"},
		{"a.mkv", "video/x-matroska", "video"},
		{"a.heic", "image/heic", "image"},
		{"a.heif", "image/heif", "image"},
	}
	for _, tc := range extCases {
		gotMIME := detectChatAttachmentMIME([]byte("non-magic-bytes"), nil, tc.name)
		gotKind := chat.ClassifyAttachmentKind(gotMIME)
		if gotMIME != tc.mime || gotKind != tc.kind {
			t.Fatalf("ext %s: got (%q, %q), want (%q, %q)", tc.name, gotMIME, gotKind, tc.mime, tc.kind)
		}
	}

	for _, fakeName := range []string{"spoof.webm", "spoof.mkv", "spoof.3gp", "spoof.heic"} {
		if got := detectChatAttachmentMIME(svg, strPtr("video/webm"), fakeName); got != "image/svg+xml" || chat.ClassifyAttachmentKind(got) != "file" {
			t.Fatalf("svg spoof %s: got %q", fakeName, got)
		}
	}
}

func TestByteRangeSpecValidatesFormatsAndResolvesBounds(t *testing.T) {
	b, ok := parseByteRangeSpec("bytes=0-1023")
	if !ok || *b != (byteRangeSpec{kind: byteRangeBounded, start: 0, end: 1023}) {
		t.Fatalf("bounded: got (%+v, %v)", b, ok)
	}
	b, ok = parseByteRangeSpec("  BYTES=1024-  ")
	if !ok || *b != (byteRangeSpec{kind: byteRangeFromStart, start: 1024}) {
		t.Fatalf("fromStart: got (%+v, %v)", b, ok)
	}
	b, ok = parseByteRangeSpec("bytes=-512")
	if !ok || *b != (byteRangeSpec{kind: byteRangeSuffix, suffixLen: 512}) {
		t.Fatalf("suffix: got (%+v, %v)", b, ok)
	}
	if (byteRangeSpec{kind: byteRangeBounded, start: 0, end: 99}).toHeaderValue() != "bytes=0-99" {
		t.Fatalf("unexpected bounded header")
	}
	if (byteRangeSpec{kind: byteRangeFromStart, start: 4096}).toHeaderValue() != "bytes=4096-" {
		t.Fatalf("unexpected fromStart header")
	}
	if (byteRangeSpec{kind: byteRangeSuffix, suffixLen: 256}).toHeaderValue() != "bytes=-256" {
		t.Fatalf("unexpected suffix header")
	}

	assertRes := func(spec byteRangeSpec, total uint64, ws, we uint64, wok bool) {
		t.Helper()
		gs, ge, gok := spec.resolve(total)
		if gs != ws || ge != we || gok != wok {
			t.Fatalf("%+v resolve(%d) = (%d,%d,%v), want (%d,%d,%v)", spec, total, gs, ge, gok, ws, we, wok)
		}
	}
	assertRes(byteRangeSpec{kind: byteRangeBounded, start: 0, end: 99}, 50, 0, 49, true)
	assertRes(byteRangeSpec{kind: byteRangeBounded, start: 50, end: 99}, 50, 0, 0, false)
	assertRes(byteRangeSpec{kind: byteRangeFromStart, start: 10}, 50, 10, 49, true)
	assertRes(byteRangeSpec{kind: byteRangeFromStart, start: 50}, 50, 0, 0, false)
	assertRes(byteRangeSpec{kind: byteRangeSuffix, suffixLen: 10}, 50, 40, 49, true)
	assertRes(byteRangeSpec{kind: byteRangeSuffix, suffixLen: 999}, 50, 0, 49, true)
	assertRes(byteRangeSpec{kind: byteRangeFromStart, start: 0}, 0, 0, 0, false)

	for _, invalid := range []string{
		"", "items=0-10", "bytes=", "bytes=-", "bytes=-0",
		"bytes=10-5", "bytes=0-10, 20-30", "bytes=abc-def",
		"bytes=+0-10", "bytes=0-10\r\nX-Injected: 1",
	} {
		if _, ok := parseByteRangeSpec(invalid); ok {
			t.Fatalf("expected invalid Range rejected: %q", invalid)
		}
	}

	if l, ok := parseContentRangeLength("bytes 0-4/11"); !ok || l != 5 {
		t.Fatalf("got (%d, %v), want (5, true)", l, ok)
	}
	if l, ok := parseContentRangeLength("bytes 100-199/*"); !ok || l != 100 {
		t.Fatalf("got (%d, %v), want (100, true)", l, ok)
	}
	if _, ok := parseContentRangeLength("bytes */11"); ok {
		t.Fatalf("expected false for bytes */11")
	}
}

func TestAttachmentDownloadResponseEnforcesMIMEDispositionRangeAndCSPSecurityHeaders(t *testing.T) {
	render := func(meta attachmentDownloadMeta) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		writeAttachmentDownloadHeaders(rec, meta)
		return rec
	}

	img := render(attachmentDownloadMeta{
		status: http.StatusOK, rawMIME: "image/png", rawFileName: "ảnh bìa.png",
		contentLength: u64Ptr(3), inlineRequested: true,
	})
	if img.Code != http.StatusOK ||
		img.Header().Get("Content-Type") != "image/png" ||
		img.Header().Get("Accept-Ranges") != "bytes" ||
		img.Header().Get("X-Content-Type-Options") != "nosniff" ||
		img.Header().Get("Cache-Control") != "private, max-age=3600" ||
		img.Header().Get("Content-Length") != "3" ||
		img.Header().Get("Access-Control-Expose-Headers") != "Content-Disposition, Content-Length, Content-Range, Accept-Ranges" ||
		img.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("unexpected inline image headers: %+v", img.Header())
	}
	imgCD := img.Header().Get("Content-Disposition")
	if !strings.HasPrefix(imgCD, `inline; filename="`) || !strings.Contains(imgCD, "filename*=UTF-8''%E1%BA%A3nh%20b%C3%ACa.png") {
		t.Fatalf("unexpected image Content-Disposition: %q", imgCD)
	}

	for _, vm := range []string{"video/mp4", "video/webm", "video/quicktime", "video/ogg", "video/x-m4v", "video/3gpp", "video/x-matroska"} {
		vid := render(attachmentDownloadMeta{
			status: http.StatusPartialContent, rawMIME: vm, rawFileName: "demo clip.mp4",
			contentLength: u64Ptr(5), contentRange: strPtr("bytes 0-4/100"), inlineRequested: true,
		})
		if vid.Code != http.StatusPartialContent ||
			vid.Header().Get("Content-Type") != vm ||
			vid.Header().Get("Content-Range") != "bytes 0-4/100" ||
			vid.Header().Get("Content-Length") != "5" ||
			vid.Header().Get("Content-Security-Policy") != "sandbox" ||
			!strings.HasPrefix(vid.Header().Get("Content-Disposition"), `inline; filename="demo clip.mp4"`) {
			t.Fatalf("unexpected video headers for %s: code=%d hdr=%+v", vm, vid.Code, vid.Header())
		}
	}
	for _, im := range []string{"image/heic", "image/heif"} {
		heicRes := render(attachmentDownloadMeta{
			status: http.StatusOK, rawMIME: im, rawFileName: "iphone.heic",
			contentLength: u64Ptr(4), inlineRequested: true,
		})
		if heicRes.Code != http.StatusOK ||
			heicRes.Header().Get("Content-Type") != im ||
			heicRes.Header().Get("Content-Security-Policy") != "sandbox" ||
			!strings.HasPrefix(heicRes.Header().Get("Content-Disposition"), `inline; filename="iphone.heic"`) {
			t.Fatalf("unexpected image headers for %s: code=%d hdr=%+v", im, heicRes.Code, heicRes.Header())
		}
	}

	dl := render(attachmentDownloadMeta{
		status: http.StatusOK, rawMIME: "image/png", rawFileName: "photo.png",
		contentLength: u64Ptr(3), inlineRequested: false,
	})
	if !strings.HasPrefix(dl.Header().Get("Content-Disposition"), `attachment; filename="photo.png"`) || dl.Header().Get("Content-Security-Policy") != "" {
		t.Fatalf("unexpected download headers: %+v", dl.Header())
	}

	for _, am := range []string{"text/html", "application/xhtml+xml", "image/svg+xml", "application/javascript", "text/javascript", "application/xml", "text/xml"} {
		active := render(attachmentDownloadMeta{
			status: http.StatusOK, rawMIME: am, rawFileName: "evil\"\r\n.svg",
			contentLength: u64Ptr(6), inlineRequested: true,
		})
		cd := active.Header().Get("Content-Disposition")
		if active.Header().Get("Content-Type") != "application/octet-stream" ||
			!strings.HasPrefix(cd, "attachment; ") ||
			strings.ContainsAny(cd, "\r\n") ||
			active.Header().Get("Content-Security-Policy") != "" {
			t.Fatalf("active MIME %s not neutralized: hdr=%+v", am, active.Header())
		}
	}

	pdf := render(attachmentDownloadMeta{
		status: http.StatusOK, rawMIME: "application/pdf", rawFileName: "spec.pdf",
		contentLength: u64Ptr(8), inlineRequested: true,
	})
	if pdf.Header().Get("Content-Type") != "application/pdf" ||
		!strings.HasPrefix(pdf.Header().Get("Content-Disposition"), "inline; ") ||
		pdf.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("unexpected pdf headers: %+v", pdf.Header())
	}

	r416 := httptest.NewRecorder()
	writeRangeNotSatisfiableResponse(r416, strPtr("bytes */4096"))
	if r416.Code != http.StatusRequestedRangeNotSatisfiable ||
		r416.Header().Get("Content-Range") != "bytes */4096" ||
		r416.Header().Get("Accept-Ranges") != "bytes" ||
		r416.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected 416 headers: code=%d hdr=%+v", r416.Code, r416.Header())
	}
}

func TestResolveSafeLocalAttachmentPathBlocksTraversalAndAbsolutePaths(t *testing.T) {
	baseDir := "/app/data/images"
	if _, err := resolveSafeLocalAttachmentPath(baseDir, "chat-attachments/c1/a1"); err != nil {
		t.Fatalf("expected valid path, got %v", err)
	}
	for _, bad := range []string{"../secret.txt", "chat-attachments/../../etc/passwd", "", "/etc/passwd", `chat\..\..\a`} {
		if _, err := resolveSafeLocalAttachmentPath(baseDir, bad); err == nil {
			t.Fatalf("expected rejection for %q", bad)
		}
	}
}

func TestReactionSSEEventSerializesCanonicalCamelCaseFieldsAndEmptyArray(t *testing.T) {
	convID := uuidFromLow(10)
	msgID := uuidFromLow(20)
	actorID := uuidFromLow(30)
	peerID := uuidFromLow(40)

	ev := realtime.ChatStreamEvent{
		RecipientUserID: peerID,
		Kind:            "message_reaction_updated",
		TotalUnread:     3,
		ConversationID:  &convID,
		MessageID:       &msgID,
		ActorUserID:     &actorID,
		Emoji:           strPtr("👍"),
		Reacted:         boolPtr(true),
		Reactions: []chat.ChatReactionSummaryJSON{{
			Emoji:       "👍",
			Count:       2,
			UserIDs:     []uuid.UUID{actorID, peerID},
			ReactedByMe: true,
		}},
	}
	raw, err := apperr.MarshalJSONNoEscape(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var val map[string]any
	if err := json.Unmarshal(raw, &val); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if val["kind"] != "message_reaction_updated" ||
		val["conversationId"] != convID.String() ||
		val["totalUnread"] != float64(3) ||
		val["messageId"] != msgID.String() ||
		val["actorUserId"] != actorID.String() ||
		val["emoji"] != "👍" ||
		val["reacted"] != true {
		t.Fatalf("unexpected reaction event: %+v", val)
	}
	if _, has := val["recipientUserId"]; has {
		t.Fatalf("recipientUserId must be omitted")
	}
	rx := val["reactions"].([]any)[0].(map[string]any)
	if rx["emoji"] != "👍" || rx["count"] != float64(2) || rx["reactedByMe"] != true {
		t.Fatalf("unexpected reaction item: %+v", rx)
	}

	cleared := ev
	cleared.Reacted = boolPtr(false)
	cleared.Reactions = []chat.ChatReactionSummaryJSON{}
	clearedRaw, err := apperr.MarshalJSONNoEscape(cleared)
	if err != nil {
		t.Fatalf("marshal cleared: %v", err)
	}
	if !strings.Contains(string(clearedRaw), `"reactions":[]`) {
		t.Fatalf("expected empty reactions array preserved, got %s", string(clearedRaw))
	}
}

func TestHeadChatAttachmentDownloadRoutesToHandlerWithout404Or405(t *testing.T) {
	app, _ := buildChatTestAppWithState(t, nil)
	attID := uuidFromU128(0x550e_8400_e29b_41d4, 0xa716_4466_5544_00bb)
	rec := doReq(app, http.MethodHead, fmt.Sprintf("/api/Chat/Attachments/%s/Download?inline=1", attID), nil, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", rec.Code)
	}
}

func TestGetChatStickersReturnsCatalogWithCacheControlAndBaseURLOverride(t *testing.T) {
	appDefault, _ := buildChatTestAppWithState(t, nil)
	rec := doReq(appDefault, http.MethodGet, "/api/Chat/Stickers/", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("unexpected Cache-Control: %q", rec.Header().Get("Cache-Control"))
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	packs := payload["packs"].([]any)
	if len(packs) != 5 {
		t.Fatalf("got %d packs, want 5", len(packs))
	}
	p0 := packs[0].(map[string]any)
	if p0["id"] != "capybara" || p0["name"] != "Capybara Chill" ||
		p0["iconUrl"] != "https://s3.codeandcafe.com/cnc-blog/stickers/capybara/hi.webp" ||
		len(p0["stickers"].([]any)) != 20 {
		t.Fatalf("unexpected capybara pack: %+v", p0)
	}
	if packs[1].(map[string]any)["id"] != "cat_meme" || len(packs[1].(map[string]any)["stickers"].([]any)) != 12 {
		t.Fatalf("unexpected cat_meme pack")
	}
	if packs[2].(map[string]any)["id"] != "husky" || len(packs[2].(map[string]any)["stickers"].([]any)) != 12 {
		t.Fatalf("unexpected husky pack")
	}
	p3 := packs[3].(map[string]any)
	if p3["id"] != "fat_tiger" || p3["name"] != "Hổ Béo Meme" ||
		p3["iconUrl"] != "https://s3.codeandcafe.com/cnc-blog/stickers/fat_tiger/smug.webp" ||
		len(p3["stickers"].([]any)) != 24 {
		t.Fatalf("unexpected fat_tiger pack: %+v", p3)
	}
	p4 := packs[4].(map[string]any)
	if p4["id"] != "fat_dragon" || p4["name"] != "Rồng Béo Meme" ||
		p4["iconUrl"] != "https://s3.codeandcafe.com/cnc-blog/stickers/fat_dragon/fire.webp" ||
		len(p4["stickers"].([]any)) != 24 {
		t.Fatalf("unexpected fat_dragon pack: %+v", p4)
	}

	appCustom, _ := buildChatTestAppWithState(t, strPtr("https://cdn.custom.test/bucket/"))
	rec2 := doReq(appCustom, http.MethodGet, "/api/chat/stickers", nil, "")
	if rec2.Code != http.StatusOK {
		t.Fatalf("custom got %d, want 200", rec2.Code)
	}
	var payload2 map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &payload2); err != nil {
		t.Fatalf("unmarshal custom: %v", err)
	}
	cp0 := payload2["packs"].([]any)[0].(map[string]any)
	if cp0["iconUrl"] != "https://cdn.custom.test/bucket/stickers/capybara/hi.webp" {
		t.Fatalf("unexpected custom iconUrl: %v", cp0["iconUrl"])
	}
	coffee := cp0["stickers"].([]any)[3].(map[string]any)
	if coffee["url"] != "https://cdn.custom.test/bucket/stickers/capybara/coffee.webp" {
		t.Fatalf("unexpected custom coffee url: %v", coffee["url"])
	}
	cp4 := payload2["packs"].([]any)[4].(map[string]any)
	if cp4["iconUrl"] != "https://cdn.custom.test/bucket/stickers/fat_dragon/fire.webp" {
		t.Fatalf("unexpected custom fat_dragon iconUrl: %v", cp4["iconUrl"])
	}
	fireSticker := cp4["stickers"].([]any)[1].(map[string]any)
	if fireSticker["id"] != "fire" || fireSticker["url"] != "https://cdn.custom.test/bucket/stickers/fat_dragon/fire.webp" {
		t.Fatalf("unexpected custom fat_dragon fire sticker: %+v", fireSticker)
	}
}

func TestSendMessageRejectsInvalidAndPartialStickersWith400AndAcceptsBothCasings(t *testing.T) {
	var camel sendMessageRequest
	if err := json.Unmarshal([]byte(`{"stickerPackId":"capybara","stickerId":"party"}`), &camel); err != nil {
		t.Fatalf("decode camelCase: %v", err)
	}
	if derefStr(camel.StickerPackID) != "capybara" || derefStr(camel.StickerID) != "party" {
		t.Fatalf("unexpected camel: %+v", camel)
	}

	var snake sendMessageRequest
	if err := json.Unmarshal([]byte(`{"sticker_pack_id":"capybara","sticker_id":"shy"}`), &snake); err != nil {
		t.Fatalf("decode snake_case: %v", err)
	}
	if derefStr(snake.StickerPackID) != "capybara" || derefStr(snake.StickerID) != "shy" {
		t.Fatalf("unexpected snake: %+v", snake)
	}

	var dup sendMessageRequest
	if err := json.Unmarshal([]byte(`{"stickerPackId":"capybara","sticker_pack_id":"capybara","stickerId":"hi"}`), &dup); err == nil {
		t.Fatalf("expected duplicate field error")
	}

	if spec, err := validateSendStickerRequest(nil, nil); err != nil || spec != nil {
		t.Fatalf("empty: got (%v, %v)", spec, err)
	}
	if spec, err := validateSendStickerRequest(strPtr("capybara"), strPtr("hi")); err != nil || spec == nil || spec.ID != "hi" {
		t.Fatalf("valid: got (%v, %v)", spec, err)
	}
	if spec, err := validateSendStickerRequest(strPtr("fat_dragon"), strPtr("fire")); err != nil || spec == nil || spec.PackID != "fat_dragon" || spec.ID != "fire" {
		t.Fatalf("valid fat_dragon: got (%v, %v)", spec, err)
	}
	for _, tc := range [][2]*string{
		{strPtr("capybara"), strPtr("nonexistent")},
		{strPtr("unknown_pack"), strPtr("hi")},
		{strPtr("capybara"), nil},
		{nil, strPtr("hi")},
		{strPtr("capybara"), strPtr("   ")},
	} {
		if _, err := validateSendStickerRequest(tc[0], tc[1]); err == nil || err.StatusCode() != http.StatusBadRequest {
			t.Fatalf("expected 400 for (%v, %v), got %v", tc[0], tc[1], err)
		}
	}

	tok := mustSignTestJWT(t, uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_0001), "tester", "tester@example.test")
	app, _ := buildChatTestAppWithState(t, nil)
	convID := uuidFromU128(0x550e_8400_e29b_41d4, 0xa716_4466_5544_00aa)
	hdrs := map[string]string{
		"Authorization": "Bearer " + tok,
		"Content-Type":  "application/json",
	}
	for _, body := range []string{
		`{}`,
		`{"content":"   "}`,
		`{"stickerPackId":"capybara","stickerId":"does-not-exist"}`,
		`{"stickerPackId":"fake","stickerId":"hi"}`,
		`{"stickerPackId":"capybara"}`,
		`{"stickerId":"hi"}`,
		`{"stickerPackId":"capybara","stickerId":"hi","sharedPostRef":"some-slug"}`,
	} {
		rec := doReq(app, http.MethodPost, fmt.Sprintf("/api/chat/conversations/%s/messages", convID), hdrs, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d (%s)", body, rec.Code, rec.Body.String())
		}
	}
}

func TestStickerRateLimitedResponseEmits429RetryAfterAndVietnameseCopy(t *testing.T) {
	rec := httptest.NewRecorder()
	writeStickerRateLimitedResponse(rec, 1500)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "2" || rec.Header().Get("Access-Control-Expose-Headers") != "Retry-After" {
		t.Fatalf("unexpected 429 response: code=%d hdr=%+v", rec.Code, rec.Header())
	}
	var val map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &val); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if val["error"] != "STICKER_RATE_LIMITED" ||
		val["message"] != "Bạn gửi sticker hơi nhanh, chờ một chút nhé" ||
		val["retryAfterMs"] != float64(1500) {
		t.Fatalf("unexpected 429 json: %+v", val)
	}
	msg := val["message"].(string)
	if strings.ContainsRune(msg, '\u2014') || strings.ContainsRune(msg, '\u2013') {
		t.Fatalf("forbidden dash in %q", msg)
	}

	recSub := httptest.NewRecorder()
	writeStickerRateLimitedResponse(recSub, 400)
	if recSub.Header().Get("Retry-After") != "1" {
		t.Fatalf("expected Retry-After 1, got %q", recSub.Header().Get("Retry-After"))
	}
	var subVal map[string]any
	_ = json.Unmarshal(recSub.Body.Bytes(), &subVal)
	if subVal["retryAfterMs"] != float64(400) {
		t.Fatalf("expected retryAfterMs 400, got %v", subVal["retryAfterMs"])
	}
}

func TestPublishConversationEventsBroadcastsTailoredMessageCreatedToAllMembers(t *testing.T) {
	hub := realtime.NewRealtimeHub()
	sub := hub.SubscribeChat()
	defer sub.Close()
	convID := uuidFromLow(0x10)
	msgID := uuidFromLow(0x20)
	senderID := uuidFromLow(0x30)
	peerID := uuidFromLow(0x40)
	dt := time.UnixMilli(1_764_694_766_000).UTC()

	members := []chat.ChatParticipantJSON{
		{ID: senderID, Username: "hieulm", FullName: "Hiếu Lương Minh", Role: "member", IsOnline: true, LastSeenAt: strPtr("2026-12-16T16:48:00.000Z"), OnlineClients: []string{"web"}},
		{ID: peerID, Username: "minhnguyen", FullName: "Minh Nguyễn", Role: "member", OnlineClients: []string{}},
	}
	conv := chat.ChatConversationDoc{
		ID: convID, Kind: "direct", LastMessagePreview: "Nhãn dán: Quẩy lên",
		LastMessageSenderID: &senderID, LastMessageAt: dt, CreatedAt: dt, UpdatedAt: dt,
	}
	msgDoc := chat.ChatMessageDoc{
		ID: msgID, ConversationID: convID, SenderID: senderID, SenderUsername: "hieulm",
		SenderFullName: "Hiếu Lương Minh", StickerPackID: strPtr("capybara"), StickerID: strPtr("party"), CreatedAt: dt,
	}
	msgView := msgDoc.ToViewJSONWithStickerBase("https://s3.codeandcafe.com/cnc-blog")
	unreadMap := map[uuid.UUID]chat.UnreadCounts{
		senderID: {Conversation: 0, Total: 2},
		peerID:   {Conversation: 1, Total: 5},
	}

	callerView := publishConversationEvents(hub, &conv, members, unreadMap, senderID, "message_created", &msgView)
	if callerView.UnreadCount != 0 || callerView.Title != "Minh Nguyễn" || callerView.MemberCount != 2 ||
		callerView.PeerUser == nil || callerView.PeerUser.ID != peerID || callerView.LastMessagePreview != "Nhãn dán: Quẩy lên" {
		t.Fatalf("unexpected callerView: %+v", callerView)
	}

	evSender, _, ok := sub.TryRecv()
	if !ok || evSender.RecipientUserID != senderID || evSender.Kind != "message_created" || evSender.TotalUnread != 2 {
		t.Fatalf("unexpected sender event: %+v ok=%v", evSender, ok)
	}
	sc := evSender.Conversation.(chat.ChatConversationViewJSON)
	if sc.UnreadCount != 0 || sc.PeerUser == nil || sc.PeerUser.ID != peerID {
		t.Fatalf("unexpected sender conv: %+v", sc)
	}

	evPeer, _, ok := sub.TryRecv()
	if !ok || evPeer.RecipientUserID != peerID || evPeer.Kind != "message_created" || evPeer.TotalUnread != 5 {
		t.Fatalf("unexpected peer event: %+v ok=%v", evPeer, ok)
	}
	pc := evPeer.Conversation.(chat.ChatConversationViewJSON)
	if pc.UnreadCount != 1 || pc.PeerUser == nil || pc.PeerUser.ID != senderID {
		t.Fatalf("unexpected peer conv: %+v", pc)
	}
	if _, _, more := sub.TryRecv(); more {
		t.Fatalf("expected no further events")
	}
}

func TestStickerMessageCreatedSSEEventHydratesCamelCaseStickerWithoutText(t *testing.T) {
	convID := uuidFromLow(0x10)
	msgID := uuidFromLow(0x20)
	senderID := uuidFromLow(0x30)
	recipientID := uuidFromLow(0x40)
	dt := time.UnixMilli(1_764_694_766_000).UTC()

	doc := chat.ChatMessageDoc{
		ID: msgID, ConversationID: convID, SenderID: senderID, SenderUsername: "hieulm",
		SenderFullName: "Hiếu Lương Minh", StickerPackID: strPtr("capybara"), StickerID: strPtr("party"), CreatedAt: dt,
	}
	msgView := doc.ToViewJSONWithStickerBase("https://s3.codeandcafe.com/cnc-blog")
	ev := realtime.ChatStreamEvent{
		RecipientUserID: recipientID, Kind: "message_created", TotalUnread: 1,
		Message: msgView, ConversationID: &convID,
	}
	raw, err := apperr.MarshalJSONNoEscape(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var val map[string]any
	_ = json.Unmarshal(raw, &val)
	msg := val["message"].(map[string]any)
	st := msg["sticker"].(map[string]any)
	lbl := st["label"].(map[string]any)
	if val["kind"] != "message_created" || msg["content"] != "" ||
		st["packId"] != "capybara" || st["id"] != "party" ||
		st["url"] != "https://s3.codeandcafe.com/cnc-blog/stickers/capybara/party.webp" ||
		lbl["vi"] != "Quẩy lên" || lbl["en"] != "Party!" || lbl["ja"] != "やったー！" ||
		st["width"] != float64(512) || st["height"] != float64(512) {
		t.Fatalf("unexpected sticker event: %+v", val)
	}
	if _, exists := msg["attachments"]; exists {
		t.Fatalf("expected attachments omitted")
	}
}

func TestValidateGroupAvatarImageEnforcesMagicBytesContentTypeAndSizeLimit(t *testing.T) {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}
	png := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0}
	webp := []byte{'R', 'I', 'F', 'F', 0x10, 0, 0, 0, 'W', 'E', 'B', 'P'}
	gif89 := []byte("GIF89a\x01\x00\x01\x00")

	if got, err := validateGroupAvatarImage(jpeg, strPtr("image/jpeg")); err != nil || got != (validatedAvatarImage{"image/jpeg", "jpg"}) {
		t.Fatalf("jpeg: got (%+v, %v)", got, err)
	}
	if got, err := validateGroupAvatarImage(png, strPtr("IMAGE/PNG; charset=binary")); err != nil || got != (validatedAvatarImage{"image/png", "png"}) {
		t.Fatalf("png: got (%+v, %v)", got, err)
	}
	if got, err := validateGroupAvatarImage(webp, strPtr("image/webp")); err != nil || got != (validatedAvatarImage{"image/webp", "webp"}) {
		t.Fatalf("webp: got (%+v, %v)", got, err)
	}
	if got, err := validateGroupAvatarImage(gif89, strPtr("image/gif")); err != nil || got != (validatedAvatarImage{"image/gif", "gif"}) {
		t.Fatalf("gif: got (%+v, %v)", got, err)
	}

	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	html := []byte(`<!DOCTYPE html><html><script>alert(1)</script></html>`)
	badCases := []struct {
		data []byte
		ct   *string
	}{
		{svg, strPtr("image/png")},
		{svg, strPtr("image/svg+xml")},
		{html, strPtr("image/jpeg")},
		{html, strPtr("text/html")},
		{[]byte("plain text bytes"), strPtr("image/png")},
		{[]byte{}, strPtr("image/png")},
		{png, strPtr("image/svg+xml")},
		{png, strPtr("text/html")},
		{png, strPtr("application/octet-stream")},
		{png, strPtr("image/avif")},
		{png, nil},
	}
	for _, tc := range badCases {
		if _, err := validateGroupAvatarImage(tc.data, tc.ct); err == nil || err.StatusCode() != http.StatusBadRequest {
			t.Fatalf("expected 400 for ct=%v len=%d, got %v", tc.ct, len(tc.data), err)
		}
	}

	oversized := bytes.Repeat([]byte{0}, maxGroupAvatarBytes+1)
	copy(oversized, png)
	if _, err := validateGroupAvatarImage(oversized, strPtr("image/png")); err == nil || err.StatusCode() != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized avatar, got %v", err)
	}
}

func TestEnsureGroupConversationRejectsDirectAndAllowsGroup(t *testing.T) {
	direct := chat.ChatConversationDoc{ID: uuidFromLow(1), Kind: "direct"}
	if err := ensureGroupConversation(&direct); err == nil || err.StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400 for direct, got %v", err)
	}
	group := chat.ChatConversationDoc{ID: uuidFromLow(1), Kind: "group", Title: "Nhóm Dev"}
	if err := ensureGroupConversation(&group); err != nil {
		t.Fatalf("expected nil for group, got %v", err)
	}
}

func TestConversationUpdatedSSEEventHydratesGroupAvatarAndMemberNicknames(t *testing.T) {
	hub := realtime.NewRealtimeHub()
	sub := hub.SubscribeChat()
	defer sub.Close()
	convID := uuidFromLow(0x55)
	u1 := uuidFromLow(0x11)
	u2 := uuidFromLow(0x22)
	dt := time.UnixMilli(1_764_694_766_000).UTC()

	members := []chat.ChatParticipantJSON{
		{ID: u1, Username: "hieulm", FullName: "Hiếu Lương Minh", AvatarURL: "https://s3.codeandcafe.com/cnc-blog/hieu.png", Role: "admin", Nickname: strPtr("Trưởng nhóm"), IsOnline: true, LastSeenAt: strPtr("2026-12-16T16:48:00.000Z"), OnlineClients: []string{"mobile"}},
		{ID: u2, Username: "minhnguyen", FullName: "Minh Nguyễn", Role: "member", OnlineClients: []string{}},
	}
	conv := chat.ChatConversationDoc{
		ID: convID, Kind: "group", Title: "Cộng đồng CNC Tech",
		AvatarURL:     "https://s3.codeandcafe.com/cnc-blog/blog/images/chat-avatars/55/icon.png",
		LastMessageAt: dt, CreatedAt: dt, UpdatedAt: dt,
	}
	unreadMap := map[uuid.UUID]chat.UnreadCounts{
		u1: {Conversation: 0, Total: 0},
		u2: {Conversation: 2, Total: 3},
	}

	view := publishConversationEvents(hub, &conv, members, unreadMap, u1, "conversation_updated", nil)
	if derefStr(view.AvatarURL) != conv.AvatarURL || derefStr(view.Members[0].Nickname) != "Trưởng nhóm" || view.Members[1].Nickname != nil {
		t.Fatalf("unexpected view: %+v", view)
	}
	ev1, _, ok := sub.TryRecv()
	if !ok {
		t.Fatalf("missing ev1")
	}
	raw, err := apperr.MarshalJSONNoEscape(ev1)
	if err != nil {
		t.Fatalf("marshal ev1: %v", err)
	}
	var j map[string]any
	_ = json.Unmarshal(raw, &j)
	if _, hasMsg := j["message"]; hasMsg {
		t.Fatalf("message must be omitted when nil (no typed-nil null): %s", string(raw))
	}
	jc := j["conversation"].(map[string]any)
	jm := jc["members"].([]any)
	if j["kind"] != "conversation_updated" || jc["avatarUrl"] != conv.AvatarURL || jm[0].(map[string]any)["nickname"] != "Trưởng nhóm" || jm[1].(map[string]any)["nickname"] != nil {
		t.Fatalf("unexpected ev1 json: %s", string(raw))
	}

	ev2, _, ok := sub.TryRecv()
	if !ok || ev2.RecipientUserID != u2 || ev2.TotalUnread != 3 || ev2.Conversation.(chat.ChatConversationViewJSON).UnreadCount != 2 {
		t.Fatalf("unexpected ev2: %+v", ev2)
	}
}

func TestGroupAvatarAndNicknameRoutesEnforceAuthAndFastValidation(t *testing.T) {
	app, _ := buildChatTestAppWithState(t, nil)
	convID := uuidFromU128(0x550e_8400_e29b_41d4, 0xa716_4466_5544_00cc)
	memberID := uuidFromU128(0x550e_8400_e29b_41d4, 0xa716_4466_5544_00dd)

	for _, tc := range [][2]string{
		{http.MethodPost, fmt.Sprintf("/api/Chat/Conversations/%s/Avatar/", convID)},
		{http.MethodDelete, fmt.Sprintf("/api/Chat/Conversations/%s/Avatar", convID)},
		{http.MethodPatch, fmt.Sprintf("/api/Chat/Conversations/%s/Members/%s/Nickname/", convID, memberID)},
	} {
		rec := doReq(app, tc[0], tc[1], nil, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for %s %s, got %d", tc[0], tc[1], rec.Code)
		}
	}

	tok := mustSignTestJWT(t, uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_0001), "tester", "tester@example.test")
	authJSON := map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json"}

	rec := doReq(app, http.MethodPatch, fmt.Sprintf("/api/chat/conversations/%s/members/%s/nickname", convID, memberID), authJSON, fmt.Sprintf(`{"nickname":"%s"}`, strings.Repeat("a", 65)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("overlong nickname: got %d, want 400", rec.Code)
	}

	rec = doReq(app, http.MethodPatch, fmt.Sprintf("/api/chat/conversations/%s/members/not-a-uuid/nickname", convID), authJSON, `{"nickname":"ok"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad member UUID: got %d, want 400", rec.Code)
	}

	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		rec = doReq(app, method, "/api/chat/conversations/not-a-uuid/avatar", map[string]string{"Authorization": "Bearer " + tok}, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad conv UUID on %s: got %d, want 400", method, rec.Code)
		}
	}
}

func TestParsePresenceUserIDsDeduplicatesCapsAt100AndRejectsMalformed(t *testing.T) {
	u1 := uuidFromLow(1)
	u2 := uuidFromLow(2)
	got, err := parsePresenceUserIDs(fmt.Sprintf(" %s , , %s, %s ", u1, u2, u1))
	if err != nil || !slices.Equal(got, []uuid.UUID{u1, u2}) {
		t.Fatalf("got (%v, %v)", got, err)
	}

	parts := make([]string, 120)
	for i := range parts {
		parts[i] = uuidFromLow(uint64(i + 1)).String()
	}
	capped, err := parsePresenceUserIDs(strings.Join(parts, ","))
	if err != nil || len(capped) != maxPresenceQueryUserIDs || capped[0] != uuidFromLow(1) || capped[99] != uuidFromLow(100) {
		t.Fatalf("capped: len=%d err=%v", len(capped), err)
	}

	if _, err := parsePresenceUserIDs(fmt.Sprintf("%s,not-a-uuid", u1)); err == nil || err.StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400, got %v", err)
	}
}

func TestPresenceEndpointsEnforceAuthValidationCORSAndLiveHeartbeatTransitions(t *testing.T) {
	app, st := buildChatTestAppWithState(t, nil)
	userID := uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_0077)
	tok := mustSignTestJWT(t, userID, "presence_tester", "presence@example.test")

	for _, tc := range [][2]string{
		{http.MethodPost, "/api/Chat/Presence/Heartbeat/"},
		{http.MethodGet, "/api/Chat/Presence/"},
		{http.MethodGet, "/api/Chat/Stream/?presence=background"},
		{http.MethodGet, "/api/Chat/Events/?presence=background"},
	} {
		rec := doReq(app, tc[0], tc[1], nil, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for %s %s, got %d", tc[0], tc[1], rec.Code)
		}
	}

	// Auth must run BEFORE JSON decode on heartbeat (401 on `{bad`).
	badJSONUnauth := doReq(app, http.MethodPost, "/api/chat/presence/heartbeat", map[string]string{"Content-Type": "application/json"}, "{bad")
	if badJSONUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauth {bad, got %d", badJSONUnauth.Code)
	}

	preflight := doReq(app, http.MethodOptions, "/api/chat/presence/heartbeat", map[string]string{
		"Origin":                         "http://localhost:3000",
		"Access-Control-Request-Headers": "authorization,content-type",
	}, "")
	if preflight.Code != http.StatusNoContent || preflight.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("unexpected preflight: code=%d hdr=%+v", preflight.Code, preflight.Header())
	}

	authJSON := map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json"}
	for _, badBody := range []string{
		`{"sessionId":"","client":"web","active":true}`,
		fmt.Sprintf(`{"sessionId":"%s","client":"web","active":true}`, strings.Repeat("x", 65)),
		`{"sessionId":"tab-1","client":"desktop","active":true}`,
		`{"sessionId":"tab\n1","client":"mobile","active":true}`,
		`{"sessionId":"tab-1","client":"web"}`,
		`{}`,
	} {
		rec := doReq(app, http.MethodPost, "/api/chat/presence/heartbeat", authJSON, badBody)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", badBody, rec.Code)
		}
	}

	recWeb := doReq(app, http.MethodPost, "/api/Chat/Presence/Heartbeat/", authJSON, `{"sessionId":"web-tab-1","client":"web","active":true}`)
	if recWeb.Code != http.StatusOK || recWeb.Header().Get("Cache-Control") != apperr.CacheControlPrivateNoStore {
		t.Fatalf("web hb: code=%d hdr=%+v body=%s", recWeb.Code, recWeb.Header(), recWeb.Body.String())
	}
	var jw map[string]any
	_ = json.Unmarshal(recWeb.Body.Bytes(), &jw)
	if jw["ok"] != true || jw["userId"] != userID.String() || jw["isOnline"] != true || !slices.Equal(toStringSlice(jw["onlineClients"]), []string{"web"}) {
		t.Fatalf("unexpected web hb json: %+v", jw)
	}
	if _, ok := jw["lastSeenAt"].(string); !ok {
		t.Fatalf("expected string lastSeenAt, got %T", jw["lastSeenAt"])
	}

	// Query token auth works too.
	recMob := doReq(app, http.MethodPost, "/api/chat/presence/heartbeat?token="+tok, map[string]string{"Content-Type": "application/json"}, `{"sessionId":"mob-app-1","client":"mobile","active":true}`)
	if recMob.Code != http.StatusOK {
		t.Fatalf("mob hb: code=%d body=%s", recMob.Code, recMob.Body.String())
	}
	var jm map[string]any
	_ = json.Unmarshal(recMob.Body.Bytes(), &jm)
	if !slices.Equal(toStringSlice(jm["onlineClients"]), []string{"mobile", "web"}) {
		t.Fatalf("unexpected mob hb clients: %+v", jm["onlineClients"])
	}

	recWebOff := doReq(app, http.MethodPost, "/api/chat/presence/heartbeat", authJSON, `{"sessionId":"web-tab-1","client":"web","active":false}`)
	if recWebOff.Code != http.StatusOK {
		t.Fatalf("web off: code=%d", recWebOff.Code)
	}
	var jo map[string]any
	_ = json.Unmarshal(recWebOff.Body.Bytes(), &jo)
	if jo["isOnline"] != true || !slices.Equal(toStringSlice(jo["onlineClients"]), []string{"mobile"}) || !st.Presence.Snapshot(userID).IsOnline {
		t.Fatalf("unexpected web off: %+v", jo)
	}

	// GET /api/chat/presence?userIds=,,, returns {"presence":{}} without DB.
	emptyPres := doReq(app, http.MethodGet, "/api/chat/presence?userIds=,,,", map[string]string{"Authorization": "Bearer " + tok}, "")
	if emptyPres.Code != http.StatusOK || emptyPres.Body.String() != `{"presence":{}}` {
		t.Fatalf("empty presence: code=%d body=%s", emptyPres.Code, emptyPres.Body.String())
	}

	badQ := doReq(app, http.MethodGet, "/api/chat/presence?userIds=not-a-uuid", map[string]string{"Authorization": "Bearer " + tok}, "")
	if badQ.Code != http.StatusBadRequest {
		t.Fatalf("bad presence query: got %d, want 400", badQ.Code)
	}
}

func toStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, len(arr))
	for i, item := range arr {
		out[i], _ = item.(string)
	}
	return out
}

func TestChatSSEStreamEmitsPresenceUpdatedAndUnregistersSessionOnDrop(t *testing.T) {
	_, st := buildChatTestAppWithState(t, nil)
	st.DB = nil // avoid background DB dial during guard drop
	peerID := uuidFromLow(0x7001)
	subjectID := uuidFromLow(0x7002)

	st.Presence.Heartbeat(subjectID, "tab-live", presence.ClientWeb, true)
	if !st.Presence.Snapshot(subjectID).IsOnline {
		t.Fatalf("expected subject online")
	}

	chatSub := st.Realtime.SubscribeChat()
	defer chatSub.Close()
	presSub := st.Realtime.SubscribePresence()
	defer presSub.Close()

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = pw.Close() }()
		writeChatSSELoop(context.Background(), pw, nil, peerID, 0, chatSub, presSub, st.Realtime.ShutdownChan(), nil, 15*time.Second)
	}()

	reader := bufio.NewReader(pr)
	if _, ok := readFrameWithTimeout(t, reader, 2*time.Second); !ok {
		t.Fatalf("expected connected frame")
	}

	publishPresenceToRecipients(st.Realtime, []uuid.UUID{peerID}, subjectID, true, []string{"web"}, strPtr("2026-12-16T16:48:00.000Z"))
	frame, ok := readFrameWithTimeout(t, reader, 2*time.Second)
	if !ok ||
		!strings.Contains(frame, "event: presence_updated") ||
		!strings.Contains(frame, fmt.Sprintf(`"userId":"%s"`, subjectID)) ||
		!strings.Contains(frame, `"isOnline":true`) ||
		!strings.Contains(frame, `"onlineClients":["web"]`) ||
		!strings.Contains(frame, `"lastSeenAt":"2026-12-16T16:48:00.000Z"`) {
		t.Fatalf("unexpected presence frame: ok=%v frame=%q", ok, frame)
	}

	guard := &presenceStreamGuard{state: st, userID: subjectID, sessionID: "tab-live"}
	guard.close()
	if st.Presence.Snapshot(subjectID).IsOnline {
		t.Fatalf("expected SSE drop guard to flip session offline immediately")
	}

	st.Realtime.TriggerShutdown()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("peer SSE stream hung on shutdown")
	}
}

func TestChatSSEKeepAlivePingAndShutdownGuard(t *testing.T) {
	_, st := buildChatTestAppWithState(t, nil)
	st.DB = nil
	uid := uuidFromLow(0x8001)
	st.Presence.Heartbeat(uid, "tab-keep", presence.ClientWeb, true)

	chatSub := st.Realtime.SubscribeChat()
	defer chatSub.Close()
	presSub := st.Realtime.SubscribePresence()
	defer presSub.Close()

	pr, pw := io.Pipe()
	done := make(chan struct{})
	guard := &presenceStreamGuard{state: st, userID: uid, sessionID: "tab-keep"}
	go func() {
		defer close(done)
		defer func() { _ = pw.Close() }()
		writeChatSSELoop(context.Background(), pw, nil, uid, 0, chatSub, presSub, st.Realtime.ShutdownChan(), guard, 20*time.Millisecond)
	}()

	reader := bufio.NewReader(pr)
	_, _ = readFrameWithTimeout(t, reader, 2*time.Second) // connected
	ping, ok := readFrameWithTimeout(t, reader, 2*time.Second)
	if !ok || ping != ": ping\n\n" {
		t.Fatalf("expected ': ping\\n\\n', got %q", ping)
	}

	// Triggering shutdown must exit loop AND skip removing session (matching Rust Drop guard).
	st.Realtime.TriggerShutdown()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("SSE loop did not exit on shutdown")
	}
	if !st.Presence.Snapshot(uid).IsOnline {
		t.Fatalf("expected guard to skip session removal when shutting down")
	}
}

func TestPresenceSweeperExitsPromptlyOnShutdown(t *testing.T) {
	_, stImm := buildChatTestAppWithState(t, nil)
	d1 := spawnPresenceSweeperWithDone(context.Background(), stImm)
	stImm.Realtime.TriggerShutdown()
	select {
	case <-d1:
	case <-time.After(2 * time.Second):
		t.Fatalf("presence sweeper hung on immediate shutdown")
	}

	_, stParked := buildChatTestAppWithState(t, nil)
	d2 := spawnPresenceSweeperWithDone(context.Background(), stParked)
	time.Sleep(10 * time.Millisecond)
	stParked.Realtime.TriggerShutdown()
	select {
	case <-d2:
	case <-time.After(2 * time.Second):
		t.Fatalf("presence sweeper hung after parking")
	}

	_, stCtx := buildChatTestAppWithState(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	d3 := spawnPresenceSweeperWithDone(ctx, stCtx)
	cancel()
	select {
	case <-d3:
	case <-time.After(2 * time.Second):
		t.Fatalf("presence sweeper hung on context cancellation")
	}
}

func TestSendMessageRequestReplyToUnmarshalingAndFastValidation(t *testing.T) {
	replyID := uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_0099)

	var camel sendMessageRequest
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"content":"hi","replyToMessageId":"%s"}`, replyID)), &camel); err != nil {
		t.Fatalf("camel unmarshal: %v", err)
	}
	if derefStr(camel.ReplyToMessageID) != replyID.String() {
		t.Fatalf("unexpected camel replyToMessageId: %+v", camel.ReplyToMessageID)
	}

	var snake sendMessageRequest
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"content":"hi","reply_to_message_id":"%s"}`, replyID)), &snake); err != nil {
		t.Fatalf("snake unmarshal: %v", err)
	}
	if derefStr(snake.ReplyToMessageID) != replyID.String() {
		t.Fatalf("unexpected snake replyToMessageId: %+v", snake.ReplyToMessageID)
	}

	var nullField sendMessageRequest
	if err := json.Unmarshal([]byte(`{"content":"hi","replyToMessageId":null}`), &nullField); err != nil {
		t.Fatalf("null unmarshal: %v", err)
	}
	if nullField.ReplyToMessageID != nil {
		t.Fatalf("expected nil replyToMessageId for JSON null")
	}

	var dup sendMessageRequest
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"content":"hi","replyToMessageId":"%s","reply_to_message_id":"%s"}`, replyID, replyID)), &dup); err == nil {
		t.Fatalf("expected duplicate field error")
	}

	tok := mustSignTestJWT(t, uuidFromU128(0x0194_50e8_4000_71d4, 0xa716_4466_5544_0001), "tester", "tester@example.test")
	app, _ := buildChatTestAppWithState(t, nil)
	convID := uuidFromU128(0x550e_8400_e29b_41d4, 0xa716_4466_5544_00aa)
	hdrs := map[string]string{
		"Authorization": "Bearer " + tok,
		"Content-Type":  "application/json",
	}
	for _, body := range []string{
		`{"content":"hello","replyToMessageId":"not-a-uuid"}`,
		`{"stickerPackId":"capybara","stickerId":"hi","replyToMessageId":"bad-id"}`,
	} {
		rec := doReq(app, http.MethodPost, fmt.Sprintf("/api/chat/conversations/%s/messages", convID), hdrs, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d (%s)", body, rec.Code, rec.Body.String())
		}
	}
}

func TestMessageCreatedSSEBroadcastIncludesHydratedReplyToPreview(t *testing.T) {
	hub := realtime.NewRealtimeHub()
	sub := hub.SubscribeChat()
	defer sub.Close()

	convID := uuidFromLow(0x10)
	origID := uuidFromLow(0x19)
	msgID := uuidFromLow(0x20)
	senderID := uuidFromLow(0x30)
	peerID := uuidFromLow(0x40)
	attID := uuidFromLow(0x50)
	dt := time.UnixMilli(1_764_694_766_000).UTC()

	members := []chat.ChatParticipantJSON{
		{ID: senderID, Username: "alice", FullName: "Alice", Role: "member", Nickname: strPtr("Lead Alice"), OnlineClients: []string{}},
		{ID: peerID, Username: "bob", FullName: "Bob", Role: "member", Nickname: strPtr("Dev Bob"), OnlineClients: []string{}},
	}
	conv := chat.ChatConversationDoc{
		ID: convID, Kind: "group", Title: "Team", LastMessagePreview: "Reply text",
		LastMessageSenderID: &senderID, LastMessageAt: dt, CreatedAt: dt, UpdatedAt: dt,
	}
	targetDoc := chat.ChatMessageDoc{
		ID: origID, ConversationID: convID, SenderID: peerID, SenderUsername: "bob",
		SenderFullName: "Bob", Content: "Watch this clip", CreatedAt: dt,
	}
	targetPreview := targetDoc.ToReplyPreviewJSON(strPtr("Dev Bob"), []chat.ChatAttachmentViewJSON{{
		ID: attID, FileName: "demo.webm", MimeType: "video/webm", SizeBytes: 512, Kind: "video",
		DownloadURL: fmt.Sprintf("/api/chat/attachments/%s/download", attID),
	}}, stickers.DefaultStickerBaseURL)

	replyDoc := chat.ChatMessageDoc{
		ID: msgID, ConversationID: convID, SenderID: senderID, SenderUsername: "alice",
		SenderFullName: "Alice", Content: "Reply text", ReplyToMessageID: &origID, CreatedAt: dt,
	}
	replyView := replyDoc.ToViewJSONWithReply(strPtr("Lead Alice"), nil, nil, &targetPreview, stickers.DefaultStickerBaseURL)
	unreadMap := map[uuid.UUID]chat.UnreadCounts{
		senderID: {Conversation: 0, Total: 0},
		peerID:   {Conversation: 1, Total: 1},
	}

	_ = publishConversationEvents(hub, &conv, members, unreadMap, senderID, "message_created", &replyView)

	for range 2 {
		ev, _, ok := sub.TryRecv()
		if !ok || ev.Kind != "message_created" {
			t.Fatalf("expected message_created SSE event, got ok=%v ev=%+v", ok, ev)
		}
		raw, err := apperr.MarshalJSONNoEscape(ev)
		if err != nil {
			t.Fatalf("marshal SSE event: %v", err)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("unmarshal SSE event: %v", err)
		}
		msgObj := payload["message"].(map[string]any)
		if msgObj["replyToMessageId"] != origID.String() {
			t.Fatalf("missing replyToMessageId in SSE event: %s", string(raw))
		}
		rt := msgObj["replyTo"].(map[string]any)
		if rt["id"] != origID.String() || rt["content"] != "Watch this clip" || rt["attachmentCount"] != float64(1) {
			t.Fatalf("unexpected replyTo in SSE event: %s", string(raw))
		}
		if rt["sender"].(map[string]any)["nickname"] != "Dev Bob" {
			t.Fatalf("missing quoted sender nickname in SSE event: %s", string(raw))
		}
		if rt["firstAttachment"].(map[string]any)["kind"] != "video" {
			t.Fatalf("missing firstAttachment in SSE event: %s", string(raw))
		}
	}
}

type multipartFileSpec struct {
	fileName    string
	contentType string
	data        []byte
}

func buildMultipartAttachmentBody(t *testing.T, fields map[string]string, files []multipartFileSpec) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("write field %s: %v", k, err)
		}
	}
	for _, f := range files {
		hdr := make(textproto.MIMEHeader)
		hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, f.fileName))
		if f.contentType != "" {
			hdr.Set("Content-Type", f.contentType)
		}
		part, err := mw.CreatePart(hdr)
		if err != nil {
			t.Fatalf("create file part %s: %v", f.fileName, err)
		}
		if _, err := part.Write(f.data); err != nil {
			t.Fatalf("write file part %s: %v", f.fileName, err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return &buf, mw.FormDataContentType()
}

func countFilesRecursive(t *testing.T, root string) int {
	t.Helper()
	count := 0
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return 0
	}
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return count
}

func TestChatQuoteEndToEndRESTMultipartAndSSE(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PostgreSQL quote integration test (pool config): %v", err)
	}
	t.Cleanup(func() { adminPool.Close() })

	adminConn, err := adminPool.Acquire(ctx)
	if err != nil {
		t.Skipf("skipping live PostgreSQL quote integration test (DB unreachable): %v", err)
	}
	var one int
	if err := adminConn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		adminConn.Release()
		t.Skipf("skipping live PostgreSQL quote integration test (ping failed): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_chat_quote_%d", time.Now().UnixNano())
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		adminConn.Release()
		t.Fatalf("create temp schema: %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		adminConn.Release()
		t.Fatalf("set search_path: %v", err)
	}
	if err := db.EnsureSchema(ctx, adminConn); err != nil {
		adminConn.Release()
		t.Fatalf("EnsureSchema failed: %v", err)
	}
	adminConn.Release()

	poolCfg, err := db.BuildPoolConfig(dbURL)
	if err != nil {
		t.Fatalf("BuildPoolConfig: %v", err)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = tmpSchema
	testPool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatalf("pgxpool.NewWithConfig: %v", err)
	}
	t.Cleanup(func() {
		testPool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		if c, aErr := adminPool.Acquire(cleanCtx); aErr == nil {
			_, _ = c.Exec(cleanCtx, "SET search_path TO public")
			_, _ = c.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
			c.Release()
		}
	})

	imagesDir := t.TempDir()
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       dbURL,
		AccessTokenSecret: testJWTSecret,
		SessionSecret:     "quote-test-session",
		IsProduction:      false,
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         imagesDir,
	}
	st := &state.AppState{
		Config:             cfg,
		DB:                 testPool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:          time.Now(),
		ImagesDir:          imagesDir,
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		S3:                 nil,
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st)
	RegisterSSERoutes(mux, st)
	RegisterUploadRoutes(mux, st)
	RegisterDownloadRoutes(mux, st)
	app := middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000")

	// Seed users, post, and two conversations (convA group + convB direct).
	aliceID := base.GenerateUUID()
	bobID := base.GenerateUUID()
	postID := base.GenerateUUID()
	convA := base.GenerateUUID()
	convB := base.GenerateUUID()

	mustExec := func(sqlStmt string, args ...any) {
		t.Helper()
		if _, e := testPool.Exec(ctx, sqlStmt, args...); e != nil {
			t.Fatalf("exec failed (%s): %v", sqlStmt, e)
		}
	}
	mustExec(`INSERT INTO users (id, username, email, full_name, avatar_image_url) VALUES ($1, 'alice', 'alice@quote.test', 'Alice Tran', 'https://cdn.example.test/alice.png'), ($2, 'bob', 'bob@quote.test', 'Bob Le', '')`, aliceID, bobID)
	mustExec(`INSERT INTO posts (id, user_id, title, content, description, image, categories, slug) VALUES ($1, $2, 'Go Deep Dive', '<p>Hi</p>', 'Desc', 'https://cdn.example.test/p.png', ARRAY['Go'], 'go-deep-dive')`, postID, aliceID)
	mustExec(`INSERT INTO chat_conversations (id, kind, title, creator_id) VALUES ($1, 'group', 'Quote Lab', $2), ($3, 'direct', '', $2)`, convA, aliceID, convB)
	mustExec(`INSERT INTO chat_members (conversation_id, user_id, role, nickname) VALUES ($1, $2, 'admin', 'Chef Alice'), ($1, $3, 'member', 'Dev Bob'), ($4, $2, 'member', ''), ($4, $3, 'member', '')`, convA, aliceID, bobID, convB)

	aliceTok := mustSignTestJWT(t, aliceID, "alice", "alice@quote.test")
	bobTok := mustSignTestJWT(t, bobID, "bob", "bob@quote.test")

	postJSON := func(tok, path, body string) *httptest.ResponseRecorder {
		return doReq(app, http.MethodPost, path, map[string]string{
			"Authorization": "Bearer " + tok,
			"Content-Type":  "application/json",
		}, body)
	}
	postMultipart := func(tok, path string, fields map[string]string, files []multipartFileSpec) *httptest.ResponseRecorder {
		buf, ct := buildMultipartAttachmentBody(t, fields, files)
		req := httptest.NewRequest(http.MethodPost, path, buf)
		req.Host = "localhost:3001"
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", ct)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}

	chatSub := st.Realtime.SubscribeChat()
	defer chatSub.Close()

	drainSSEForRecipient := func(recipient uuid.UUID, msgID string) map[string]any {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case ev := <-chatSub.Events():
				if ev.RecipientUserID != recipient || ev.Kind != "message_created" {
					continue
				}
				raw, err := apperr.MarshalJSONNoEscape(ev)
				if err != nil {
					t.Fatalf("marshal sse event: %v", err)
				}
				var m map[string]any
				_ = json.Unmarshal(raw, &m)
				if msg, ok := m["message"].(map[string]any); ok && msg["id"] == msgID {
					return msg
				}
			case <-deadline:
				t.Fatalf("timed out waiting for SSE message_created id=%s for recipient=%s", msgID, recipient)
			}
		}
	}

	// 1. Seed target messages in convA (text, sticker, shared post, HEIC image, WebM+PNG multi-media)
	// and one target message in convB.
	recText := postJSON(aliceTok, fmt.Sprintf("/api/chat/conversations/%s/messages", convA), `{"content":"Original text message"}`)
	if recText.Code != http.StatusCreated {
		t.Fatalf("seed text: %d %s", recText.Code, recText.Body.String())
	}
	var resText map[string]any
	_ = json.Unmarshal(recText.Body.Bytes(), &resText)
	mTextID := resText["message"].(map[string]any)["id"].(string)

	recSticker := postJSON(aliceTok, fmt.Sprintf("/api/chat/conversations/%s/messages", convA), `{"stickerPackId":"capybara","stickerId":"coffee"}`)
	if recSticker.Code != http.StatusCreated {
		t.Fatalf("seed sticker: %d %s", recSticker.Code, recSticker.Body.String())
	}
	var resSticker map[string]any
	_ = json.Unmarshal(recSticker.Body.Bytes(), &resSticker)
	mStickerID := resSticker["message"].(map[string]any)["id"].(string)

	recPost := postJSON(aliceTok, fmt.Sprintf("/api/chat/conversations/%s/messages", convA), `{"sharedPostRef":"go-deep-dive"}`)
	if recPost.Code != http.StatusCreated {
		t.Fatalf("seed shared post: %d %s", recPost.Code, recPost.Body.String())
	}
	var resPost map[string]any
	_ = json.Unmarshal(recPost.Body.Bytes(), &resPost)
	mPostID := resPost["message"].(map[string]any)["id"].(string)

	heicData := []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c', 0, 0, 0, 0}
	recImg := postMultipart(aliceTok, fmt.Sprintf("/api/chat/conversations/%s/attachments", convA), nil, []multipartFileSpec{
		{fileName: "shot.heic", contentType: "application/octet-stream", data: heicData},
	})
	if recImg.Code != http.StatusCreated {
		t.Fatalf("seed heic: %d %s", recImg.Code, recImg.Body.String())
	}
	var resImg map[string]any
	_ = json.Unmarshal(recImg.Body.Bytes(), &resImg)
	mImgID := resImg["message"].(map[string]any)["id"].(string)
	imgAtt := resImg["attachments"].([]any)[0].(map[string]any)
	if imgAtt["mimeType"] != "image/heic" || imgAtt["kind"] != "image" {
		t.Fatalf("unexpected heic attachment: %+v", imgAtt)
	}

	webmData := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01, 0x42, 0x82, 0x84, 'w', 'e', 'b', 'm'}
	pngData := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0}
	recMedia := postMultipart(aliceTok, fmt.Sprintf("/api/chat/conversations/%s/attachments", convA), nil, []multipartFileSpec{
		{fileName: "demo.webm", contentType: "application/octet-stream", data: webmData},
		{fileName: "thumb.png", contentType: "image/png", data: pngData},
	})
	if recMedia.Code != http.StatusCreated {
		t.Fatalf("seed multi media: %d %s", recMedia.Code, recMedia.Body.String())
	}
	var resMedia map[string]any
	_ = json.Unmarshal(recMedia.Body.Bytes(), &resMedia)
	mMediaID := resMedia["message"].(map[string]any)["id"].(string)
	webmAttID := resMedia["attachments"].([]any)[0].(map[string]any)["id"].(string)
	if resMedia["conversation"].(map[string]any)["lastMessagePreview"] != "Đã gửi 1 hình ảnh và 1 video" {
		t.Fatalf("unexpected mixed media preview: %v", resMedia["conversation"].(map[string]any)["lastMessagePreview"])
	}

	recOther := postJSON(aliceTok, fmt.Sprintf("/api/chat/conversations/%s/messages", convB), `{"content":"Secret in convB"}`)
	if recOther.Code != http.StatusCreated {
		t.Fatalf("seed convB msg: %d %s", recOther.Code, recOther.Body.String())
	}
	var resOther map[string]any
	_ = json.Unmarshal(recOther.Body.Bytes(), &resOther)
	mOtherConvID := resOther["message"].(map[string]any)["id"].(string)

	// 2. Bob sends replies quoting text, sticker, shared post, image, and multi-attachment video.
	// Text reply quoting text:
	recReplyText := postJSON(bobTok, fmt.Sprintf("/api/chat/conversations/%s/messages", convA),
		fmt.Sprintf(`{"content":"Replying to text","replyToMessageId":"%s"}`, mTextID))
	if recReplyText.Code != http.StatusCreated {
		t.Fatalf("reply text: %d %s", recReplyText.Code, recReplyText.Body.String())
	}
	var resReplyText map[string]any
	_ = json.Unmarshal(recReplyText.Body.Bytes(), &resReplyText)
	replyTextMsg := resReplyText["message"].(map[string]any)
	if replyTextMsg["replyToMessageId"] != mTextID {
		t.Fatalf("missing replyToMessageId on text reply: %+v", replyTextMsg)
	}
	rtText := replyTextMsg["replyTo"].(map[string]any)
	if rtText["id"] != mTextID || rtText["content"] != "Original text message" || rtText["sender"].(map[string]any)["nickname"] != "Chef Alice" {
		t.Fatalf("unexpected text replyTo: %+v", rtText)
	}
	sseReplyText := drainSSEForRecipient(aliceID, replyTextMsg["id"].(string))
	if sseReplyText["replyTo"].(map[string]any)["id"] != mTextID ||
		sseReplyText["replyTo"].(map[string]any)["sender"].(map[string]any)["nickname"] != "Chef Alice" {
		t.Fatalf("SSE text reply missing hydrated replyTo: %+v", sseReplyText)
	}

	// Sticker reply quoting sticker:
	recReplySticker := postJSON(bobTok, fmt.Sprintf("/api/chat/conversations/%s/messages", convA),
		fmt.Sprintf(`{"stickerPackId":"capybara","stickerId":"party","replyToMessageId":"%s"}`, mStickerID))
	if recReplySticker.Code != http.StatusCreated {
		t.Fatalf("reply sticker: %d %s", recReplySticker.Code, recReplySticker.Body.String())
	}
	var resReplySticker map[string]any
	_ = json.Unmarshal(recReplySticker.Body.Bytes(), &resReplySticker)
	replyStickerMsg := resReplySticker["message"].(map[string]any)
	if replyStickerMsg["replyTo"].(map[string]any)["sticker"].(map[string]any)["id"] != "coffee" {
		t.Fatalf("unexpected sticker replyTo: %+v", replyStickerMsg["replyTo"])
	}
	sseReplySticker := drainSSEForRecipient(aliceID, replyStickerMsg["id"].(string))
	if sseReplySticker["replyTo"].(map[string]any)["sticker"].(map[string]any)["id"] != "coffee" {
		t.Fatalf("SSE sticker reply missing sticker preview: %+v", sseReplySticker)
	}

	// Text reply quoting shared post:
	recReplyPost := postJSON(bobTok, fmt.Sprintf("/api/chat/conversations/%s/messages", convA),
		fmt.Sprintf(`{"content":"Nice article!","replyToMessageId":"%s"}`, mPostID))
	if recReplyPost.Code != http.StatusCreated {
		t.Fatalf("reply post: %d %s", recReplyPost.Code, recReplyPost.Body.String())
	}
	var resReplyPost map[string]any
	_ = json.Unmarshal(recReplyPost.Body.Bytes(), &resReplyPost)
	if resReplyPost["message"].(map[string]any)["replyTo"].(map[string]any)["sharedPostTitle"] != "Go Deep Dive" {
		t.Fatalf("unexpected post replyTo: %+v", resReplyPost["message"].(map[string]any)["replyTo"])
	}

	// Text reply quoting single HEIC image:
	recReplyImg := postJSON(bobTok, fmt.Sprintf("/api/chat/conversations/%s/messages", convA),
		fmt.Sprintf(`{"content":"Sharp photo","replyToMessageId":"%s"}`, mImgID))
	if recReplyImg.Code != http.StatusCreated {
		t.Fatalf("reply img: %d %s", recReplyImg.Code, recReplyImg.Body.String())
	}
	var resReplyImg map[string]any
	_ = json.Unmarshal(recReplyImg.Body.Bytes(), &resReplyImg)
	rtImg := resReplyImg["message"].(map[string]any)["replyTo"].(map[string]any)
	if rtImg["attachmentCount"] != float64(1) || rtImg["firstAttachment"].(map[string]any)["mimeType"] != "image/heic" {
		t.Fatalf("unexpected img replyTo: %+v", rtImg)
	}

	// Multipart attachment reply (3GP video) quoting multi-attachment WebM+PNG message:
	ftyp3gp5 := []byte{0, 0, 0, 0x14, 'f', 't', 'y', 'p', '3', 'g', 'p', '5', 0, 0, 0, 0}
	recReplyAtt := postMultipart(bobTok, fmt.Sprintf("/api/chat/conversations/%s/attachments", convA), map[string]string{
		"content":          "Here is my clip too",
		"replyToMessageId": mMediaID,
	}, []multipartFileSpec{
		{fileName: "reply.3gp", contentType: "application/octet-stream", data: ftyp3gp5},
	})
	if recReplyAtt.Code != http.StatusCreated {
		t.Fatalf("reply attachment: %d %s", recReplyAtt.Code, recReplyAtt.Body.String())
	}
	var resReplyAtt map[string]any
	_ = json.Unmarshal(recReplyAtt.Body.Bytes(), &resReplyAtt)
	replyAttMsg := resReplyAtt["message"].(map[string]any)
	if replyAttMsg["replyToMessageId"] != mMediaID {
		t.Fatalf("missing replyToMessageId on attachment reply: %+v", replyAttMsg)
	}
	rtMedia := replyAttMsg["replyTo"].(map[string]any)
	if rtMedia["attachmentCount"] != float64(2) ||
		rtMedia["firstAttachment"].(map[string]any)["mimeType"] != "video/webm" ||
		rtMedia["firstAttachment"].(map[string]any)["kind"] != "video" ||
		rtMedia["sender"].(map[string]any)["nickname"] != "Chef Alice" {
		t.Fatalf("unexpected attachment replyTo: %+v", rtMedia)
	}
	uploaded3gp := resReplyAtt["attachments"].([]any)[0].(map[string]any)
	if uploaded3gp["mimeType"] != "video/3gpp" || uploaded3gp["kind"] != "video" {
		t.Fatalf("unexpected 3gp attachment: %+v", uploaded3gp)
	}
	sseReplyAtt := drainSSEForRecipient(aliceID, replyAttMsg["id"].(string))
	if sseReplyAtt["replyTo"].(map[string]any)["attachmentCount"] != float64(2) ||
		sseReplyAtt["replyTo"].(map[string]any)["firstAttachment"].(map[string]any)["mimeType"] != "video/webm" {
		t.Fatalf("SSE attachment reply missing hydrated replyTo: %+v", sseReplyAtt)
	}

	// 3. GET /api/chat/conversations/{convA}/messages batch-hydrates all replyTo previews.
	recList := doReq(app, http.MethodGet, fmt.Sprintf("/api/chat/conversations/%s/messages?limit=50", convA), map[string]string{
		"Authorization": "Bearer " + aliceTok,
	}, "")
	if recList.Code != http.StatusOK {
		t.Fatalf("list messages: %d %s", recList.Code, recList.Body.String())
	}
	var listRes map[string]any
	_ = json.Unmarshal(recList.Body.Bytes(), &listRes)
	msgs := listRes["messages"].([]any)
	if len(msgs) != 10 {
		t.Fatalf("expected 10 messages in convA, got %d", len(msgs))
	}
	byID := make(map[string]map[string]any, len(msgs))
	for _, item := range msgs {
		m := item.(map[string]any)
		byID[m["id"].(string)] = m
	}
	if _, has := byID[mTextID]["replyTo"]; has {
		t.Fatalf("non-reply message must omit replyTo")
	}
	if byID[replyTextMsg["id"].(string)]["replyTo"].(map[string]any)["content"] != "Original text message" {
		t.Fatalf("GET messages did not hydrate text replyTo")
	}
	if byID[replyStickerMsg["id"].(string)]["replyTo"].(map[string]any)["sticker"].(map[string]any)["id"] != "coffee" {
		t.Fatalf("GET messages did not hydrate sticker replyTo")
	}
	if byID[replyAttMsg["id"].(string)]["replyTo"].(map[string]any)["attachmentCount"] != float64(2) {
		t.Fatalf("GET messages did not hydrate attachment replyTo")
	}

	// 4. Reject cross-conversation and non-existent replyToMessageId with HTTP 400 on BOTH /messages and /attachments,
	// and confirm ZERO files are written to local disk when /attachments fails validation!
	for _, badTarget := range []string{mOtherConvID, base.GenerateUUID().String()} {
		recBad := postJSON(bobTok, fmt.Sprintf("/api/chat/conversations/%s/messages", convA),
			fmt.Sprintf(`{"content":"cross","replyToMessageId":"%s"}`, badTarget))
		if recBad.Code != http.StatusBadRequest || !strings.Contains(recBad.Body.String(), "Quoted message not found in this conversation") {
			t.Fatalf("expected 400 cross-conv on /messages, got %d %s", recBad.Code, recBad.Body.String())
		}
	}

	filesBefore := countFilesRecursive(t, imagesDir)
	for _, tc := range []struct {
		replyID string
		wantMsg string
	}{
		{"not-a-uuid", "Invalid Message UUID"},
		{mOtherConvID, "Quoted message not found in this conversation"},
	} {
		recBadAtt := postMultipart(bobTok, fmt.Sprintf("/api/chat/conversations/%s/attachments", convA), map[string]string{
			"replyToMessageId": tc.replyID,
		}, []multipartFileSpec{
			{fileName: "should-not-write.png", contentType: "image/png", data: pngData},
		})
		if recBadAtt.Code != http.StatusBadRequest || !strings.Contains(recBadAtt.Body.String(), tc.wantMsg) {
			t.Fatalf("expected 400 %q on /attachments, got %d %s", tc.wantMsg, recBadAtt.Code, recBadAtt.Body.String())
		}
	}
	if filesAfter := countFilesRecursive(t, imagesDir); filesAfter != filesBefore {
		t.Fatalf("rejected attachment upload wrote files to disk: before=%d after=%d", filesBefore, filesAfter)
	}

	// 5. Verify inline Range streaming of uploaded WebM attachment.
	recStream := doReq(app, http.MethodGet, fmt.Sprintf("/api/chat/attachments/%s/download?inline=1", webmAttID), map[string]string{
		"Authorization": "Bearer " + bobTok,
		"Range":         "bytes=0-3",
	}, "")
	if recStream.Code != http.StatusPartialContent ||
		recStream.Header().Get("Content-Type") != "video/webm" ||
		recStream.Header().Get("Content-Range") != fmt.Sprintf("bytes 0-3/%d", len(webmData)) ||
		recStream.Header().Get("Content-Security-Policy") != "sandbox" ||
		!strings.HasPrefix(recStream.Header().Get("Content-Disposition"), "inline; ") ||
		!bytes.Equal(recStream.Body.Bytes(), webmData[:4]) {
		t.Fatalf("unexpected webm range stream: code=%d hdr=%+v body=%x", recStream.Code, recStream.Header(), recStream.Body.Bytes())
	}
}
