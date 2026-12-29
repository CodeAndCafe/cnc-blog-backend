package router

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

type routerMiniValkey struct {
	ln        net.Listener
	mu        sync.Mutex
	store     map[string][]byte
	published []struct {
		channel string
		data    string
	}
}

func startRouterMiniValkey(t *testing.T) (*routerMiniValkey, *redisclient.Client) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("miniValkey listen: %v", err)
	}
	srv := &routerMiniValkey{
		ln:    ln,
		store: make(map[string][]byte),
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.serveConn(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	rc, err := redisclient.New(config.RedisConfig{URL: fmt.Sprintf("redis://%s/0", ln.Addr().String())})
	if err != nil {
		t.Fatalf("redisclient.New: %v", err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	return srv, rc
}

func (s *routerMiniValkey) readCmd(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" || line[0] != '*' {
		return nil, io.EOF
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, io.EOF
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if len(hdr) == 0 || hdr[0] != '$' {
			return nil, io.EOF
		}
		sz, err := strconv.Atoi(hdr[1:])
		if err != nil || sz < 0 {
			return nil, io.EOF
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:sz]))
	}
	return args, nil
}

func (s *routerMiniValkey) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	for {
		args, err := s.readCmd(r)
		if err != nil || len(args) == 0 {
			return
		}
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			_, _ = w.WriteString("-ERR unknown command 'HELLO'\r\n")
		case "CLIENT", "AUTH", "SELECT":
			_, _ = w.WriteString("+OK\r\n")
		case "PING":
			_, _ = w.WriteString("+PONG\r\n")
		case "QUIT":
			_, _ = w.WriteString("+OK\r\n")
			_ = w.Flush()
			return
		case "GET":
			s.mu.Lock()
			val, ok := s.store[args[1]]
			s.mu.Unlock()
			if !ok {
				_, _ = w.WriteString("$-1\r\n")
			} else {
				_, _ = fmt.Fprintf(w, "$%d\r\n%s\r\n", len(val), string(val))
			}
		case "MGET":
			_, _ = fmt.Fprintf(w, "*%d\r\n", len(args)-1)
			s.mu.Lock()
			for _, k := range args[1:] {
				if val, ok := s.store[k]; ok {
					_, _ = fmt.Fprintf(w, "$%d\r\n%s\r\n", len(val), string(val))
				} else {
					_, _ = w.WriteString("$-1\r\n")
				}
			}
			s.mu.Unlock()
		case "SET":
			if len(args) >= 3 {
				s.mu.Lock()
				s.store[args[1]] = []byte(args[2])
				s.mu.Unlock()
			}
			_, _ = w.WriteString("+OK\r\n")
		case "DEL":
			removed := 0
			s.mu.Lock()
			for _, k := range args[1:] {
				if _, ok := s.store[k]; ok {
					delete(s.store, k)
					removed++
				}
			}
			s.mu.Unlock()
			_, _ = fmt.Fprintf(w, ":%d\r\n", removed)
		case "INCR":
			var next int64 = 1
			s.mu.Lock()
			if cur, ok := s.store[args[1]]; ok {
				if v, err := strconv.ParseInt(string(cur), 10, 64); err == nil {
					next = v + 1
				}
			}
			s.store[args[1]] = []byte(strconv.FormatInt(next, 10))
			s.mu.Unlock()
			_, _ = fmt.Fprintf(w, ":%d\r\n", next)
		case "EXISTS":
			cnt := 0
			s.mu.Lock()
			for _, k := range args[1:] {
				if _, ok := s.store[k]; ok {
					cnt++
				}
			}
			s.mu.Unlock()
			_, _ = fmt.Fprintf(w, ":%d\r\n", cnt)
		case "PUBLISH":
			if len(args) >= 3 {
				s.mu.Lock()
				s.published = append(s.published, struct {
					channel string
					data    string
				}{channel: args[1], data: args[2]})
				s.mu.Unlock()
			}
			_, _ = w.WriteString(":1\r\n")
		case "SUBSCRIBE":
			for i, ch := range args[1:] {
				_, _ = fmt.Fprintf(w, "*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, i+1)
			}
		default:
			_, _ = w.WriteString("+OK\r\n")
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

func (s *routerMiniValkey) hasKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.store[key]
	return ok
}

func (s *routerMiniValkey) waitForKey(key string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.hasKey(key) {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return s.hasKey(key)
}

func (s *routerMiniValkey) findPublishedCacheEvent(scope string, requiredKey string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		msgs := make([]struct {
			channel string
			data    string
		}, len(s.published))
		copy(msgs, s.published)
		s.mu.Unlock()
		for _, m := range msgs {
			if m.channel != realtime.ChannelCacheInvalidate {
				continue
			}
			var env struct {
				Payload realtime.CacheInvalidationEvent `json:"payload"`
			}
			if err := json.Unmarshal([]byte(m.data), &env); err == nil {
				if env.Payload.Scope == scope && slices.Contains(env.Payload.Keys, requiredKey) {
					return true
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func makeTestTailUUID(tail string) uuid.UUID {
	u := base.GenerateUUID()
	hexStr := strings.ReplaceAll(u.String(), "-", "")
	c := hexStr[:24] + tail
	return uuid.MustParse(c[0:8] + "-" + c[8:12] + "-" + c[12:16] + "-" + c[16:20] + "-" + c[20:32])
}

// TestSlugLifecycleFullHTTPIntegrationLiveDB exercises the complete production ExpressApp router
// across posts, comments (REST + SSE), notifications, chat post-sharing/forwarding, CV, L1 cache,
// Valkey cache, Realtime Pub/Sub invalidation, cross-post collisions, concurrent edits, and soft-delete.
func TestSlugLifecycleFullHTTPIntegrationLiveDB(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	tmpSchema := fmt.Sprintf("test_slug_http_%d", time.Now().UnixNano())
	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping full HTTP slug lifecycle test: %v", err)
	}
	adminConn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping full HTTP slug lifecycle test (DB unreachable): %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("create schema: %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("set search_path: %v", err)
	}
	if err := db.EnsureSchema(ctx, adminConn); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("EnsureSchema #1: %v", err)
	}
	// Verify schema migration is strictly idempotent on repeated startup.
	if err := db.EnsureSchema(ctx, adminConn); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("EnsureSchema #2 (idempotency): %v", err)
	}
	adminConn.Release()

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = adminPool.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		adminPool.Close()
	})

	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	pool, err := db.CreateLazyPool(ctx, dbURL+sep+"search_path="+tmpSchema)
	if err != nil {
		t.Fatalf("scoped pool: %v", err)
	}
	t.Cleanup(pool.Close)

	valkeySrv, rc := startRouterMiniValkey(t)
	hub := realtime.NewRealtimeHub()
	hub.StartRedisBridge(ctx, rc)
	t.Cleanup(hub.TriggerShutdown)

	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       dbURL + sep + "search_path=" + tmpSchema,
		AccessTokenSecret: "router-slug-test-secret",
		SessionSecret:     "router-slug-session",
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         t.TempDir(),
	}
	st := &state.AppState{
		Config:             cfg,
		DB:                 pool,
		Redis:              rc,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:          time.Now(),
		ImagesDir:          cfg.ImagesDir,
		Realtime:           hub,
		Presence:           presence.NewPresenceHub(),
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
		PostCache:          postcache.New(),
	}
	app := BuildExpressApp(st)

	// Seed author + commenter users.
	authorID := base.GenerateUUID()
	readerID := base.GenerateUUID()
	now := time.Now().UTC()
	for _, u := range []user.UserDoc{
		{ID: authorID, Username: "slugauthor", Email: "slugauthor@test.local", FullName: "Slug Author", EmailVerified: true, CreatedAt: now, UpdatedAt: now},
		{ID: readerID, Username: "slugreader", Email: "slugreader@test.local", FullName: "Slug Reader", EmailVerified: true, CreatedAt: now, UpdatedAt: now},
	} {
		if appErr := u.Insert(ctx, pool); appErr != nil {
			t.Fatalf("insert user: %v", appErr)
		}
	}
	authorTok, _ := middleware.SignJWT(middleware.JwtUser{Username: "slugauthor", Email: "slugauthor@test.local", ID: authorID}, cfg.AccessTokenSecret)
	readerTok, _ := middleware.SignJWT(middleware.JwtUser{Username: "slugreader", Email: "slugreader@test.local", ID: readerID}, cfg.AccessTokenSecret)

	doJSON := func(method, path, token string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var reader io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			reader = strings.NewReader(string(b))
		}
		req := httptest.NewRequest(method, path, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}

	// 1. Create post A via POST /api/posts.
	createRec := doJSON(http.MethodPost, "/api/posts", authorTok, map[string]any{
		"defaultLocale": "vi",
		"translations": map[string]any{
			"vi": map[string]any{"title": "Kiến trúc Go 2026", "description": "Mô tả ban đầu", "content": "<p>Nội dung A</p>"},
			"en": map[string]any{"title": "Go Architecture 2026", "description": "Initial EN", "content": "<p>Body EN</p>"},
		},
		"image":      "https://example.com/cover.png",
		"categories": []string{"Go", "Backend"},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/posts = %d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		Post struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
		} `json:"post"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal create: %v", err)
	}
	postID := uuid.MustParse(created.Post.ID)
	slugA := created.Post.Slug
	shortID := base.UUIDRandomSuffix(postID, 8)
	if slugA != "kien-truc-go-2026-"+shortID {
		t.Fatalf("slugA = %q, want kien-truc-go-2026-%s", slugA, shortID)
	}

	// 2. Warm L1 + Valkey caches on slugA (detail + comments + CV).
	if rec := doJSON(http.MethodGet, "/api/posts/"+slugA, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET detail slugA = %d", rec.Code)
	}
	cmtCreateRec := doJSON(http.MethodPost, "/api/posts/"+slugA+"/comments", readerTok, map[string]any{
		"content": "First comment on slugA",
	})
	if cmtCreateRec.Code != http.StatusCreated {
		t.Fatalf("POST comment on slugA = %d %s", cmtCreateRec.Code, cmtCreateRec.Body.String())
	}
	if rec := doJSON(http.MethodGet, "/api/posts/"+slugA+"/comments", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET comments slugA = %d", rec.Code)
	}
	// Share slugA into a DM conversation via /api/chat/forward-post.
	fwdRec := doJSON(http.MethodPost, "/api/chat/forward-post", readerTok, map[string]any{
		"postRef":          slugA,
		"recipientUserIds": []string{authorID.String()},
		"content":          "Check out this post",
	})
	if fwdRec.Code != http.StatusCreated {
		t.Fatalf("POST forward-post slugA = %d %s", fwdRec.Code, fwdRec.Body.String())
	}
	var fwdResp struct {
		Conversations []struct {
			ID string `json:"id"`
		} `json:"conversations"`
	}
	_ = json.Unmarshal(fwdRec.Body.Bytes(), &fwdResp)
	if len(fwdResp.Conversations) != 1 {
		t.Fatalf("expected 1 forwarded conversation, got %d", len(fwdResp.Conversations))
	}
	dmConvID := fwdResp.Conversations[0].ID

	// Wait for async Valkey writes for slugA detail & comments so we prove they are evicted on rename.
	detailVer := st.PostCache.DetailVersion(ctx, rc)
	commentsVer := st.PostCache.CommentsVersion(ctx, rc)
	if !valkeySrv.waitForKey(redisclient.KeyPostDetail(detailVer, slugA), time.Second) {
		t.Fatal("expected slugA detail populated in Valkey before rename")
	}
	if !valkeySrv.waitForKey(redisclient.KeyPostComments(commentsVer, slugA), time.Second) {
		t.Fatal("expected slugA comments populated in Valkey before rename")
	}

	// 3. No-churn edits: punctuation/casing, content-only, secondary-locale edit -> slugA unchanged, 0 history rows.
	for _, tc := range []struct {
		name   string
		method string
		body   map[string]any
	}{
		{"content-only PATCH", http.MethodPatch, map[string]any{"content": "<p>Updated body only</p>"}},
		{"punctuation/casing PATCH", http.MethodPatch, map[string]any{"title": "  KIẾN   TRÚC go 2026!!! "}},
		{"secondary-locale PUT", http.MethodPut, map[string]any{
			"defaultLocale": "vi",
			"translations": map[string]any{
				"vi": map[string]any{"title": "Kiến trúc Go 2026", "description": "Mô tả", "content": "<p>Body</p>"},
				"en": map[string]any{"title": "Brand New English Title Only", "description": "D", "content": "<p>C</p>"},
			},
		}},
	} {
		rec := doJSON(tc.method, "/api/posts/"+slugA, authorTok, tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s failed: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		var upd struct {
			Post struct {
				Slug string `json:"slug"`
			} `json:"post"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &upd)
		if upd.Post.Slug != slugA {
			t.Fatalf("%s churned slug: got %q, want %q", tc.name, upd.Post.Slug, slugA)
		}
		hist, _ := post.ListSlugHistory(ctx, pool, postID)
		if len(hist) != 0 {
			t.Fatalf("%s wrote unexpected history rows: %v", tc.name, hist)
		}
	}

	// 4. Multi-hop rename A -> B -> C -> D (calling PUT/PATCH using both current and older slugs!).
	renameStep := func(method, reqSlug, newTitle string) string {
		t.Helper()
		body := map[string]any{"title": newTitle}
		if method == http.MethodPut {
			body["description"] = "Desc " + newTitle
			body["content"] = "<p>Body " + newTitle + "</p>"
		}
		rec := doJSON(method, "/api/posts/"+reqSlug, authorTok, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /api/posts/%s -> %q failed: %d %s", method, reqSlug, newTitle, rec.Code, rec.Body.String())
		}
		var upd struct {
			Post struct {
				Slug string `json:"slug"`
			} `json:"post"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &upd)
		return upd.Post.Slug
	}

	slugB := renameStep(http.MethodPut, slugA, "Beta Architecture Guide")
	if slugB != "beta-architecture-guide-"+shortID {
		t.Fatalf("slugB = %q", slugB)
	}
	// Verify Valkey keys for slugA detail & comments were immediately evicted on A -> B!
	if valkeySrv.hasKey(redisclient.KeyPostDetail(detailVer, slugA)) {
		t.Fatal("expected slugA detail evicted from Valkey on rename")
	}
	if valkeySrv.hasKey(redisclient.KeyPostComments(commentsVer, slugA)) {
		t.Fatal("expected slugA comments evicted from Valkey on rename")
	}
	if !valkeySrv.findPublishedCacheEvent(postcache.ScopePostDetail, slugA, time.Second) {
		t.Fatal("expected Realtime ScopePostDetail invalidation containing slugA")
	}
	if !valkeySrv.findPublishedCacheEvent(postcache.ScopeCommentsPost, slugA, time.Second) {
		t.Fatal("expected Realtime ScopeCommentsPost invalidation containing slugA")
	}

	// Rename B -> C by addressing the OLD slugA!
	slugC := renameStep(http.MethodPatch, slugA, "Gamma Production Notes")
	if slugC != "gamma-production-notes-"+shortID {
		t.Fatalf("slugC = %q", slugC)
	}
	// Rename C -> D by addressing the OLD slugB!
	slugD := renameStep(http.MethodPut, slugB, "Delta Final Edition")
	if slugD != "delta-final-edition-"+shortID {
		t.Fatalf("slugD = %q", slugD)
	}

	// 5. Verify ALL historical slugs A, B, C + uppercase variant + UUID resolve in 1 hop to canonical slugD across ALL endpoints!
	for _, ref := range []string{slugA, slugB, slugC, slugD, strings.ToUpper(slugA), postID.String()} {
		// 5a. GET /api/posts/{ref}
		rec := doJSON(http.MethodGet, "/api/posts/"+ref, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/posts/%s = %d %s", ref, rec.Code, rec.Body.String())
		}
		var detail struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &detail)
		if detail.ID != postID.String() || detail.Slug != slugD {
			t.Fatalf("GET /api/posts/%s = (%s, %q), want (%s, %q)", ref, detail.ID, detail.Slug, postID, slugD)
		}

		// 5b. GET /api/posts/{ref}/comments returns canonical postSlug & canonical comment.postSlug
		cRec := doJSON(http.MethodGet, "/api/posts/"+ref+"/comments", "", nil)
		if cRec.Code != http.StatusOK {
			t.Fatalf("GET /api/posts/%s/comments = %d %s", ref, cRec.Code, cRec.Body.String())
		}
		var cList struct {
			PostSlug string `json:"postSlug"`
			Comments []struct {
				PostSlug string `json:"postSlug"`
			} `json:"comments"`
		}
		_ = json.Unmarshal(cRec.Body.Bytes(), &cList)
		if cList.PostSlug != slugD || len(cList.Comments) == 0 || cList.Comments[0].PostSlug != slugD {
			t.Fatalf("GET /api/posts/%s/comments = %+v, want canonical %q", ref, cList, slugD)
		}
	}

	// 5c. POST /api/posts/{oldSlug}/comments stores canonical slugD!
	cPostOld := doJSON(http.MethodPost, "/api/posts/"+slugA+"/comments", readerTok, map[string]any{
		"content": "Comment posted via old slugA",
	})
	if cPostOld.Code != http.StatusCreated {
		t.Fatalf("POST /api/posts/%s/comments = %d %s", slugA, cPostOld.Code, cPostOld.Body.String())
	}
	var cPostResp struct {
		Comment struct {
			PostSlug string `json:"postSlug"`
		} `json:"comment"`
	}
	_ = json.Unmarshal(cPostOld.Body.Bytes(), &cPostResp)
	if cPostResp.Comment.PostSlug != slugD {
		t.Fatalf("POST comment via old slugA returned postSlug=%q, want %q", cPostResp.Comment.PostSlug, slugD)
	}

	// 5d. GET /api/posts/{oldSlug}/comments/stream (SSE) emits canonical postSlug = slugD!
	sseCtx, sseCancel := context.WithCancel(ctx)
	sseReq := httptest.NewRequest(http.MethodGet, "/api/posts/"+slugA+"/comments/stream", nil).WithContext(sseCtx)
	sseRec := httptest.NewRecorder()
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		app.ServeHTTP(sseRec, sseReq)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(sseRec.Body.String(), "event: connected\n") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sseCancel()
	<-sseDone
	wantSSE := fmt.Sprintf(`data: {"postId":"%s","postSlug":"%s"}`, postID, slugD)
	if !strings.Contains(sseRec.Body.String(), wantSSE) {
		t.Fatalf("SSE stream via old slugA body=%q, want substring %q", sseRec.Body.String(), wantSSE)
	}

	// 5e. Notifications API reflects atomically updated postSlug=slugD and postTitle="Delta Final Edition"!
	notifRec := doJSON(http.MethodGet, "/api/notifications", authorTok, nil)
	if notifRec.Code != http.StatusOK {
		t.Fatalf("GET /api/notifications = %d %s", notifRec.Code, notifRec.Body.String())
	}
	var notifList struct {
		Notifications []struct {
			PostSlug  string `json:"postSlug"`
			PostTitle string `json:"postTitle"`
		} `json:"notifications"`
	}
	_ = json.Unmarshal(notifRec.Body.Bytes(), &notifList)
	if len(notifList.Notifications) < 2 {
		t.Fatalf("expected >= 2 notifications, got %d", len(notifList.Notifications))
	}
	for i, n := range notifList.Notifications {
		if n.PostSlug != slugD || n.PostTitle != "Delta Final Edition" {
			t.Fatalf("notification[%d] = %+v, want slug=%q title=%q", i, n, slugD, "Delta Final Edition")
		}
	}

	// 5f. Chat messages API reflects atomically updated sharedPost.slug=slugD, and sharing via old slugA stores canonical slugD!
	sendOldRec := doJSON(http.MethodPost, "/api/chat/conversations/"+dmConvID+"/messages", readerTok, map[string]any{
		"sharedPostRef": slugB,
		"content":       "Sharing via old slugB",
	})
	if sendOldRec.Code != http.StatusCreated {
		t.Fatalf("POST chat message with old sharedPostRef = %d %s", sendOldRec.Code, sendOldRec.Body.String())
	}
	msgsRec := doJSON(http.MethodGet, "/api/chat/conversations/"+dmConvID+"/messages", authorTok, nil)
	if msgsRec.Code != http.StatusOK {
		t.Fatalf("GET chat messages = %d %s", msgsRec.Code, msgsRec.Body.String())
	}
	var msgsResp struct {
		Messages []struct {
			SharedPost *struct {
				Slug string `json:"slug"`
			} `json:"sharedPost"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(msgsRec.Body.Bytes(), &msgsResp)
	if len(msgsResp.Messages) != 2 {
		t.Fatalf("expected 2 chat messages, got %d", len(msgsResp.Messages))
	}
	for i, m := range msgsResp.Messages {
		if m.SharedPost == nil || m.SharedPost.Slug != slugD {
			t.Fatalf("chat message[%d].sharedPost = %+v, want slug=%q", i, m.SharedPost, slugD)
		}
	}

	// 6. Revert D -> A: slug returns to slugA, zero self-loop (slugA deleted from post_slug_history), slugD recorded in history!
	revertedSlug := renameStep(http.MethodPut, slugD, "Kiến trúc Go 2026")
	if revertedSlug != slugA {
		t.Fatalf("revert D -> A got %q, want %q", revertedSlug, slugA)
	}
	histAfterRevert, _ := post.ListSlugHistory(ctx, pool, postID)
	if slices.Contains(histAfterRevert, slugA) {
		t.Fatalf("SELF-LOOP after revert: %q still present in post_slug_history %v", slugA, histAfterRevert)
	}
	for _, wantHist := range []string{slugB, slugC, slugD} {
		if !slices.Contains(histAfterRevert, wantHist) {
			t.Fatalf("missing historical slug %q after revert: %v", wantHist, histAfterRevert)
		}
	}

	// 7. Cross-post collision safety: seed 2 posts with identical trailing 8-hex suffix as postID!
	p2ID := makeTestTailUUID(shortID)
	p3ID := makeTestTailUUID(shortID)
	for i, pid := range []uuid.UUID{p2ID, p3ID} {
		doc := post.PostDoc{
			ID: pid, UserID: &authorID, Title: fmt.Sprintf("Other Post %d", i),
			Content: "<p>Body</p>", Description: "Desc", Image: "https://example.com/o.png",
			Categories: []string{"Go"}, Slug: fmt.Sprintf("other-post-%d-%s", i, shortID),
			DefaultLocale: "vi",
			Translations:  post.PostTranslations{"vi": {Title: fmt.Sprintf("Other Post %d", i), Description: "Desc", Content: "<p>Body</p>"}},
			CreatedAt:     now, UpdatedAt: now,
		}
		if appErr := post.InsertActiveWithUniqueSlug(ctx, pool, &doc); appErr != nil {
			t.Fatalf("insert colliding post %d: %v", i, appErr)
		}
	}
	// p2 tries to claim postID's historical slugB ("Beta Architecture Guide") -> MUST disambiguate to slugB+"-2"!
	p2Slug := renameStep(http.MethodPatch, p2ID.String(), "Beta Architecture Guide")
	if p2Slug != slugB+"-2" {
		t.Fatalf("p2 colliding with active history got %q, want %q", p2Slug, slugB+"-2")
	}
	// p3 also tries "Beta Architecture Guide" -> MUST disambiguate to slugB+"-3"!
	p3Slug := renameStep(http.MethodPatch, p3ID.String(), "Beta Architecture Guide")
	if p3Slug != slugB+"-3" {
		t.Fatalf("p3 colliding with active history+canonical got %q, want %q", p3Slug, slugB+"-3")
	}
	// Verify slugB STILL resolves to original postID (NEVER hijacked by p2)!
	recCheck := doJSON(http.MethodGet, "/api/posts/"+slugB, "", nil)
	if recCheck.Code != http.StatusOK || !strings.Contains(recCheck.Body.String(), postID.String()) {
		t.Fatalf("slugB hijacked! got %d %s", recCheck.Code, recCheck.Body.String())
	}

	// 8. Concurrent cross-post collision storm: 3 posts with same 8-hex suffix concurrently rename to "Storm Title".
	var wg sync.WaitGroup
	stormSlugs := make([]string, 3)
	stormErrs := make([]string, 3)
	for idx, pid := range []uuid.UUID{postID, p2ID, p3ID} {
		wg.Add(1)
		go func(i int, target uuid.UUID) {
			defer wg.Done()
			rec := doJSON(http.MethodPatch, "/api/posts/"+target.String(), authorTok, map[string]any{"title": "Storm Title"})
			if rec.Code != http.StatusOK {
				stormErrs[i] = fmt.Sprintf("status=%d body=%s", rec.Code, rec.Body.String())
				return
			}
			var u struct {
				Post struct {
					Slug string `json:"slug"`
				} `json:"post"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &u)
			stormSlugs[i] = u.Post.Slug
		}(idx, pid)
	}
	wg.Wait()
	for i, e := range stormErrs {
		if e != "" {
			t.Fatalf("concurrent storm[%d] failed: %s", i, e)
		}
	}
	slices.Sort(stormSlugs)
	wantStorm := []string{"storm-title-" + shortID, "storm-title-" + shortID + "-2", "storm-title-" + shortID + "-3"}
	slices.Sort(wantStorm)
	if !slices.Equal(stormSlugs, wantStorm) {
		t.Fatalf("concurrent storm slugs = %v, want %v", stormSlugs, wantStorm)
	}

	// 9. Soft-delete postID via an OLD historical slug (slugC) -> verify 404 on canonical AND every historical slug across ALL endpoints!
	post1BeforeDel, _ := post.FindByID(ctx, pool, postID)
	post1Hist, _ := post.ListSlugHistory(ctx, pool, postID)
	// Warm L1 + Valkey on slugC before deleting to verify deletePost invalidates all aliases.
	if rec := doJSON(http.MethodGet, "/api/posts/"+slugC, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("warm slugC before delete = %d", rec.Code)
	}
	if rec := doJSON(http.MethodGet, "/api/posts/"+slugC+"/comments", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("warm slugC comments before delete = %d", rec.Code)
	}
	valkeySrv.waitForKey(redisclient.KeyPostDetail(detailVer, slugC), time.Second)
	valkeySrv.waitForKey(redisclient.KeyPostComments(commentsVer, slugC), time.Second)

	delRec := doJSON(http.MethodDelete, "/api/posts/"+slugC, authorTok, nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/posts/%s = %d %s", slugC, delRec.Code, delRec.Body.String())
	}
	allDeadRefs := append([]string{post1BeforeDel.Slug, postID.String()}, post1Hist...)
	for _, deadRef := range allDeadRefs {
		if r := doJSON(http.MethodGet, "/api/posts/"+deadRef, "", nil); r.Code != http.StatusNotFound {
			t.Fatalf("deleted GET /api/posts/%s = %d, want 404", deadRef, r.Code)
		}
		if r := doJSON(http.MethodGet, "/api/posts/"+deadRef+"/comments", "", nil); r.Code != http.StatusNotFound {
			t.Fatalf("deleted GET /api/posts/%s/comments = %d, want 404", deadRef, r.Code)
		}
		if r := doJSON(http.MethodPost, "/api/posts/"+deadRef+"/comments", readerTok, map[string]any{"content": "nope"}); r.Code != http.StatusNotFound {
			t.Fatalf("deleted POST /api/posts/%s/comments = %d, want 404", deadRef, r.Code)
		}
		if r := doJSON(http.MethodGet, "/api/posts/"+deadRef+"/comments/stream", "", nil); r.Code != http.StatusNotFound {
			t.Fatalf("deleted GET /api/posts/%s/comments/stream = %d, want 404", deadRef, r.Code)
		}
		if r := doJSON(http.MethodPost, "/api/chat/forward-post", readerTok, map[string]any{"postRef": deadRef, "recipientUserIds": []string{authorID.String()}}); r.Code != http.StatusNotFound {
			t.Fatalf("deleted forward-post(%s) = %d, want 404", deadRef, r.Code)
		}
		if valkeySrv.hasKey(redisclient.KeyPostDetail(detailVer, deadRef)) {
			t.Fatalf("Valkey detail key still present for deleted ref %q", deadRef)
		}
		if valkeySrv.hasKey(redisclient.KeyPostComments(commentsVer, deadRef)) {
			t.Fatalf("Valkey comments key still present for deleted ref %q", deadRef)
		}
	}

	// 10. After soft-deleting postID, active p2 CAN safely reclaim postID's old slugA (cleaning up soft-deleted alias)!
	reclaimedSlug := renameStep(http.MethodPatch, p2ID.String(), "Kiến trúc Go 2026")
	if reclaimedSlug != slugA {
		t.Fatalf("expected active p2 to reclaim soft-deleted slugA %q, got %q", slugA, reclaimedSlug)
	}
	var histOwnerAfterReclaim int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM post_slug_history WHERE slug = $1`, slugA).Scan(&histOwnerAfterReclaim); err != nil || histOwnerAfterReclaim != 0 {
		t.Fatalf("expected reclaimed slugA removed from post_slug_history, count=%d err=%v", histOwnerAfterReclaim, err)
	}
}
