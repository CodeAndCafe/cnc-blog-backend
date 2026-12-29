// Package router composes all HTTP handler packages, middleware groups, and background workers
// into the Express-compatible application router, ported from rust/app/src/units/util.rs (lines 1-110)
// and rust/app/src/units/mod.rs.
package router

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/blogsme"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/callshandler"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/chathandler"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/comments"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/cvhandler"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/interviews"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/minigamehandler"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/notifications"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/postscategories"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/systemupload"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/usersauth"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

// chatBridgeAdapter adapts chathandler's 3 exported helpers to callshandler.ChatBridge.
type chatBridgeAdapter struct{}

func (chatBridgeAdapter) BroadcastAndLoadConversationWithClient(
	ctx context.Context,
	st *state.AppState,
	q base.DBTX,
	conv *chat.ChatConversationDoc,
	callerID uuid.UUID,
	kind string,
	message *chat.ChatMessageViewJSON,
) (chat.ChatConversationViewJSON, *apperr.AppError) {
	return chathandler.BroadcastAndLoadConversationWithClient(ctx, st, q, conv, callerID, kind, message)
}

func (chatBridgeAdapter) RequireConversationMemberClient(
	ctx context.Context,
	q base.DBTX,
	convID, userID uuid.UUID,
) (*chat.ChatConversationDoc, *apperr.AppError) {
	return chathandler.RequireConversationMemberClient(ctx, q, convID, userID)
}

func (chatBridgeAdapter) ResolveChatUserClient(
	ctx context.Context,
	q base.DBTX,
	userID uuid.UUID,
) (chat.ChatUserDirectoryJSON, *apperr.AppError) {
	return chathandler.ResolveChatUserClient(ctx, q, userID)
}

// NewChatBridge returns the production callshandler.ChatBridge backed by chathandler.
func NewChatBridge() callshandler.ChatBridge {
	return chatBridgeAdapter{}
}

// routeGroup pairs a per-group Go 1.22+ ServeMux with its wrapped http.Handler.
type routeGroup struct {
	name          string
	mux           *http.ServeMux
	handler       http.Handler
	directHandler http.Handler
	wrapStatic    func(http.Handler) http.Handler
}

// bodyLimitIfHasBody avoids allocating http.MaxBytesReader on empty-body GET/HEAD requests.
func bodyLimitIfHasBody(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if maxBytes > 0 && r.Body != nil && r.Body != http.NoBody {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}

type cachedPatternTarget struct {
	group         *routeGroup
	staticHandler http.Handler
}

var methodProbeWriterPool = sync.Pool{
	New: func() any {
		return &methodProbeWriter{header: make(http.Header, 4)}
	},
}

// BuildAppHandler composes all 10 handler packages and middleware groups into an http.Handler
// (excluding the outer ExpressApp CORS/path-normalization wrapper), matching util.rs::build_app_router:
//   - json_api_routes (Compression + 100 KiB BodyLimit + RequestDecompression)
//   - sse_routes (uncompressed, no body limit)
//   - download_routes (uncompressed, no body limit)
//   - rich_content_routes (Compression + 4 MiB BodyLimit + RequestDecompression)
//   - upload_routes (no body limit)
//   - webhook_routes (256 KiB BodyLimit)
//   - All 6 groups wrapped in MorganCombinedMiddleware
//   - /images & /images/* dispatched to systemupload.StaticImagesHandler BEFORE the mux and OUTSIDE Morgan
//   - Unmatched routes, double slashes, path-dot redirects, and 405s -> Express 404 HTML
func BuildAppHandler(st *state.AppState) http.Handler {
	_, handler := buildAppHandlerWithGroups(st)
	return handler
}

func buildAppHandlerWithGroups(st *state.AppState) ([]routeGroup, http.Handler) {
	bridge := NewChatBridge()

	// Validate globally that no two route patterns conflict across all groups (mirrors Axum Router::merge).
	combinedMux := http.NewServeMux()
	registerAllGroups := func(
		jsonMux, sseMux, downloadMux, richMux, uploadMux, webhookMux *http.ServeMux,
	) {
		usersauth.RegisterRoutes(jsonMux, st)
		blogsme.RegisterRoutes(jsonMux, st)
		comments.RegisterJSONRoutes(jsonMux, st)
		notifications.RegisterJSONRoutes(jsonMux, st)
		chathandler.RegisterJSONRoutes(jsonMux, st)
		callshandler.RegisterJSONRoutes(jsonMux, st, bridge)
		systemupload.RegisterJSONRoutes(jsonMux, st)
		minigamehandler.RegisterJSONRoutes(jsonMux, st)

		comments.RegisterSSERoutes(sseMux, st)
		notifications.RegisterSSERoutes(sseMux, st)
		chathandler.RegisterSSERoutes(sseMux, st)
		minigamehandler.RegisterSSERoutes(sseMux, st)

		chathandler.RegisterDownloadRoutes(downloadMux, st)
		systemupload.RegisterMediaRoutes(downloadMux, st)

		cvhandler.RegisterRoutes(richMux, st)
		interviews.RegisterRoutes(richMux, st)
		postscategories.RegisterRoutes(richMux, st)

		systemupload.RegisterUploadRoutes(uploadMux, st)
		chathandler.RegisterUploadRoutes(uploadMux, st)

		callshandler.RegisterWebhookRoutes(webhookMux, st, bridge)
	}
	registerAllGroups(combinedMux, combinedMux, combinedMux, combinedMux, combinedMux, combinedMux)

	jsonMux := http.NewServeMux()
	sseMux := http.NewServeMux()
	downloadMux := http.NewServeMux()
	richMux := http.NewServeMux()
	uploadMux := http.NewServeMux()
	webhookMux := http.NewServeMux()
	registerAllGroups(jsonMux, sseMux, downloadMux, richMux, uploadMux, webhookMux)

	// Per-group middleware stacks matching rust/app/src/units/util.rs:38-89.
	// Note: in Axum/Tower, later .layer() calls wrap earlier ones, so RequestDecompression runs outermost,
	// then BodyLimit on the decompressed body, then Compression around the response.
	wrapJSON := func(inner http.Handler) http.Handler {
		return middleware.RequestDecompressionMiddleware(
			bodyLimitIfHasBody(middleware.JSONBodyLimitBytes)(
				middleware.CompressionMiddleware(inner),
			),
		)
	}
	wrapRich := func(inner http.Handler) http.Handler {
		return middleware.RequestDecompressionMiddleware(
			bodyLimitIfHasBody(middleware.RichContentBodyLimitBytes)(
				middleware.CompressionMiddleware(inner),
			),
		)
	}
	wrapIdentity := func(inner http.Handler) http.Handler { return inner }
	wrapWebhook := func(inner http.Handler) http.Handler {
		return bodyLimitIfHasBody(middleware.LiveKitWebhookBodyLimitBytes)(inner)
	}

	jsonHandler := wrapJSON(middleware.WrapServeMux(jsonMux))
	sseHandler := middleware.WrapServeMux(sseMux)
	downloadHandler := middleware.WrapServeMux(downloadMux)
	richHandler := wrapRich(middleware.WrapServeMux(richMux))
	uploadHandler := middleware.WrapServeMux(uploadMux)
	webhookHandler := wrapWebhook(middleware.WrapServeMux(webhookMux))

	groups := []routeGroup{
		{name: "json_api_routes", mux: jsonMux, handler: jsonHandler, directHandler: wrapJSON(jsonMux), wrapStatic: wrapJSON},
		{name: "rich_content_routes", mux: richMux, handler: richHandler, directHandler: wrapRich(richMux), wrapStatic: wrapRich},
		{name: "sse_routes", mux: sseMux, handler: sseHandler, directHandler: sseMux, wrapStatic: wrapIdentity},
		{name: "download_routes", mux: downloadMux, handler: downloadHandler, directHandler: downloadMux, wrapStatic: wrapIdentity},
		{name: "upload_routes", mux: uploadMux, handler: uploadHandler, directHandler: uploadMux, wrapStatic: wrapIdentity},
		{name: "webhook_routes", mux: webhookMux, handler: webhookHandler, directHandler: wrapWebhook(webhookMux), wrapStatic: wrapWebhook},
	}

	// Single-mux dispatch cache: combinedMux.Handler(r) resolves any request in 1 ServeMux lookup.
	// Static patterns (no '{') invoke their pre-wrapped handler directly with 0 secondary mux lookups;
	// parameterized patterns invoke directHandler (bypassing WrapServeMux) so r.PathValue is populated;
	// unmatched 404/405 routes probe the already-resolved handler once instead of scanning 7 muxes.
	var patternCache sync.Map // map[string]cachedPatternTarget

	loggedDispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasServeMuxRedirectPath(r.URL.Path) {
			middleware.ExpressNotFoundHandler(w, r)
			return
		}
		h, pattern := combinedMux.Handler(r)
		if pattern == "" {
			if allow := probeMethodNotAllowedAllowHandler(h, r); allow != "" {
				w.Header().Set("Allow", allow)
			}
			middleware.ExpressNotFoundHandler(w, r)
			return
		}
		if cached, ok := patternCache.Load(pattern); ok {
			target := cached.(cachedPatternTarget)
			if target.staticHandler != nil {
				target.staticHandler.ServeHTTP(w, r)
				return
			}
			target.group.directHandler.ServeHTTP(w, r)
			return
		}
		if g := matchGroup(groups, r); g != nil {
			target := cachedPatternTarget{group: g}
			if !strings.ContainsRune(pattern, '{') {
				target.staticHandler = g.wrapStatic(h)
			}
			patternCache.Store(pattern, target)
			if target.staticHandler != nil {
				target.staticHandler.ServeHTTP(w, r)
				return
			}
			g.directHandler.ServeHTTP(w, r)
			return
		}
		middleware.ExpressNotFoundHandler(w, r)
	})

	loggedHandler := middleware.MorganCombinedMiddleware(loggedDispatch)
	staticImages := systemupload.StaticImagesHandler(st)

	// Dispatch /images and /images/* outside MorganCombinedMiddleware and before ServeMux
	// so percent-encoded traversal like /images/%2e%2e/Cargo.toml yields Express 404 HTML, not 301.
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/images" || strings.HasPrefix(r.URL.Path, "/images/") {
			staticImages.ServeHTTP(w, r)
			return
		}
		loggedHandler.ServeHTTP(w, r)
	})

	return groups, root
}

// matchGroup selects the single routeGroup whose ServeMux matches r (both path and method).
// ServeMux.Handler(r) returns pattern=="" when no pattern matches the path OR when a path matches
// only other methods (which produces a synthetic 405 handler with pattern==""). That guarantees
// e.g. GET /api/posts matches rich_content_routes while GET /api/posts/{slug}/comments matches
// json_api_routes, and any unregistered method/path returns nil -> Express 404 HTML.
func matchGroup(groups []routeGroup, r *http.Request) *routeGroup {
	for i := range groups {
		if _, pattern := groups[i].mux.Handler(r); pattern != "" {
			return &groups[i]
		}
	}
	return nil
}

// hasServeMuxRedirectPath detects paths that Go's http.ServeMux would automatically 301-redirect
// (double slashes or dot path segments) without allocating a slice on every request.
func hasServeMuxRedirectPath(p string) bool {
	if strings.Contains(p, "//") {
		return true
	}
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			segLen := i - start
			if segLen == 1 && p[start] == '.' {
				return true
			}
			if segLen == 2 && p[start] == '.' && p[start+1] == '.' {
				return true
			}
			start = i + 1
		}
	}
	return false
}

// methodProbeWriter captures status code and headers from ServeMux's synthetic 405 handler
// without writing anything to the real response writer.
type methodProbeWriter struct {
	header http.Header
	status int
}

func (w *methodProbeWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *methodProbeWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *methodProbeWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(p), nil
}

// probeMethodNotAllowedAllowHandler checks whether an unmatched ServeMux handler rejects r with
// 405 Method Not Allowed and returns the space-stripped Allow header value (e.g. "GET,HEAD").
func probeMethodNotAllowedAllowHandler(h http.Handler, r *http.Request) string {
	if h == nil {
		return ""
	}
	probe := methodProbeWriterPool.Get().(*methodProbeWriter)
	clear(probe.header)
	probe.status = 0
	h.ServeHTTP(probe, r)
	status := probe.status
	allow := ""
	if status == http.StatusMethodNotAllowed {
		allow = probe.header.Get("Allow")
	}
	clear(probe.header)
	methodProbeWriterPool.Put(probe)
	if allow == "" {
		return ""
	}
	return strings.ReplaceAll(allow, " ", "")
}

// BuildExpressApp wraps BuildAppHandler in middleware.ExpressApp using st.Config.CorsOrigin.
func BuildExpressApp(st *state.AppState) *middleware.ExpressApp {
	corsOrigin := "http://localhost:3000"
	if st != nil && st.Config != nil && st.Config.CorsOrigin != "" {
		corsOrigin = st.Config.CorsOrigin
	}
	return middleware.NewExpressApp(BuildAppHandler(st), corsOrigin)
}

// InitLogging initializes the global slog default logger (idempotent), matching rust units::init_tracing.
func InitLogging() {
	state.InitLogging()
}

// InitExpressApp eagerly initializes AppState (env validation, images_dir, PostgreSQL + schema, optional S3),
// spawns the shutdown-aware call reaper and presence sweeper goroutines, and builds the ExpressApp.
func InitExpressApp(ctx context.Context) (*middleware.ExpressApp, *state.AppState, *realtime.RealtimeHub, error) {
	st, err := state.BuildState(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if st.Redis != nil {
		rc := st.Redis
		hub := st.Realtime
		middleware.ResetRevokedJTICache()

		syncRevokedJTIs := func(syncParent context.Context) {
			if syncParent == nil {
				syncParent = context.Background()
			}
			scanCtx, cancel := context.WithTimeout(syncParent, 2*time.Second)
			defer cancel()
			keys, ok := redisclient.ScanKeysWithTTL(scanCtx, rc, redisclient.KeyJWTRevokedPrefix+"*", 50_000)
			if !ok {
				middleware.SetRevokedJTISynced(false)
				return
			}
			now := time.Now()
			snapshot := make(map[string]int64, len(keys))
			for k, ttl := range keys {
				jti := strings.TrimPrefix(k, redisclient.KeyJWTRevokedPrefix)
				if jti != "" && ttl > 0 {
					snapshot[jti] = now.Add(ttl).Unix()
				}
			}
			middleware.LoadRevokedJTIs(snapshot)
		}

		hub.RegisterJWTRevoker(func(ev realtime.JWTRevocationEvent) {
			middleware.MarkJTIRevoked(ev.Jti, ev.ExpUnix)
		})
		hub.RegisterPubSubReconnectHook(func() {
			go syncRevokedJTIs(ctx)
		})
		hub.StartRedisBridge(ctx, rc)
		syncRevokedJTIs(ctx)

		middleware.SetTokenRevocationChecker(func(checkCtx context.Context, jti string) bool {
			if middleware.IsRevokedJTISynced() && hub.IsPubSubConnected() {
				return false
			}
			return redisclient.Exists(checkCtx, rc, redisclient.KeyJWTRevoked(jti))
		})
	} else {
		middleware.ResetRevokedJTICache()
		middleware.SetTokenRevocationChecker(nil)
	}
	bridge := NewChatBridge()
	callshandler.SpawnCallReaper(ctx, st, bridge)
	chathandler.SpawnPresenceSweeper(ctx, st)
	postscategories.SpawnPostCacheWarmer(ctx, st)
	minigamehandler.SpawnRoomSweeper(ctx, st)
	app := BuildExpressApp(st)
	return app, st, st.Realtime, nil
}
