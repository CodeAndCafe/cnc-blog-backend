package middleware

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
)

const (
	// JSONBodyLimitBytes matches Express express.json() / express.urlencoded() default (100 KB).
	JSONBodyLimitBytes int64 = 100 * 1024

	// RichContentBodyLimitBytes is the 4 MB limit for CV, interview, and multilingual rich-HTML posts.
	RichContentBodyLimitBytes int64 = 4 * 1024 * 1024

	// LiveKitWebhookBodyLimitBytes is the 256 KB limit for LiveKit webhook deliveries.
	LiveKitWebhookBodyLimitBytes int64 = 256 * 1024

	// minCompressBytes matches tower-http CompressionLayer DefaultPredicate (SizeAbove::new(32)).
	minCompressBytes = 32

	// StrictTransportSecurityValue is the HSTS header attached on HTTPS requests.
	StrictTransportSecurityValue = "max-age=63072000; includeSubDomains; preload"
)

type ctxKeyOriginalReq struct{}

type originalReqMeta struct {
	path   string
	rawURI string
}

// OriginalPathFromContext returns the unnormalized request path captured before URI rewriting.
func OriginalPathFromContext(ctx context.Context) (string, bool) {
	if v, ok := ctx.Value(ctxKeyOriginalReq{}).(originalReqMeta); ok {
		return v.path, true
	}
	return "", false
}

// OriginalRawURIFromContext returns the original raw request URI (path + query) captured before rewriting.
func OriginalRawURIFromContext(ctx context.Context) (string, bool) {
	if v, ok := ctx.Value(ctxKeyOriginalReq{}).(originalReqMeta); ok {
		return v.rawURI, true
	}
	return "", false
}

func makeASCIILower(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

func isAlreadyNormalizedPath(rawPath string) bool {
	if rawPath[len(rawPath)-1] == '/' {
		return false
	}
	for i := 0; i < len(rawPath); i++ {
		if rawPath[i] >= 'A' && rawPath[i] <= 'Z' {
			return false
		}
	}
	return true
}

// NormalizeExpressPath selectively normalizes an Express path (ASCII-only) before route matching:
//   - /images/*: lowercases only segment 0 ("images"), preserving filename case & trailing '/'.
//   - Other routes: strips at most ONE trailing '/', lowercases static route segments, and
//     strictly preserves dynamic parameter values ({slug}, {id}, /api/about/{rest...}).
func NormalizeExpressPath(rawPath string) string {
	if rawPath == "" || rawPath == "/" {
		return "/"
	}
	// Zero-allocation fast path for canonical lowercase routes without a trailing slash.
	if isAlreadyNormalizedPath(rawPath) {
		return rawPath
	}

	trimmedLead := strings.TrimPrefix(rawPath, "/")
	firstSeg := trimmedLead
	if idx := strings.IndexByte(trimmedLead, '/'); idx >= 0 {
		firstSeg = trimmedLead[:idx]
	}
	if strings.EqualFold(firstSeg, "images") {
		rest := strings.TrimPrefix(trimmedLead, firstSeg)
		return "/images" + rest
	}

	// Strip at most ONE trailing '/' (so /api/Posts/ -> /api/posts, while /api/Posts// -> /api/posts/).
	stripped := rawPath
	if len(rawPath) > 1 && strings.HasSuffix(rawPath, "/") {
		stripped = rawPath[:len(rawPath)-1]
	}

	segs := strings.Split(strings.TrimPrefix(stripped, "/"), "/")
	if len(segs) == 0 {
		return "/"
	}

	switch {
	case strings.EqualFold(segs[0], "health"):
		segs[0] = makeASCIILower(segs[0])
	case strings.EqualFold(segs[0], "auth"):
		for i := range segs {
			segs[i] = makeASCIILower(segs[i])
		}
	case strings.EqualFold(segs[0], "api"):
		segs[0] = makeASCIILower(segs[0])
		if len(segs) > 1 {
			second := segs[1]
			switch {
			case strings.EqualFold(second, "users"),
				strings.EqualFold(second, "upload"),
				strings.EqualFold(second, "media"),
				strings.EqualFold(second, "me"),
				strings.EqualFold(second, "livekit"):
				for i := 1; i < len(segs); i++ {
					segs[i] = makeASCIILower(segs[i])
				}
			case strings.EqualFold(second, "blogs"),
				strings.EqualFold(second, "interviews"),
				strings.EqualFold(second, "comments"):
				segs[1] = makeASCIILower(segs[1])
				if len(segs) > 3 {
					segs[3] = makeASCIILower(segs[3])
				}
			case strings.EqualFold(second, "chat"):
				segs[1] = makeASCIILower(segs[1])
				if len(segs) > 2 {
					segs[2] = makeASCIILower(segs[2])
				}
				if len(segs) == 4 &&
					((segs[2] == "calls" && (strings.EqualFold(segs[3], "config") || strings.EqualFold(segs[3], "active"))) ||
						(segs[2] == "presence" && strings.EqualFold(segs[3], "heartbeat"))) {
					segs[3] = makeASCIILower(segs[3])
				}
				if len(segs) > 4 {
					segs[4] = makeASCIILower(segs[4])
				}
				if len(segs) > 5 && segs[4] == "call" {
					segs[5] = makeASCIILower(segs[5])
				}
				if len(segs) > 6 && segs[4] == "members" {
					segs[6] = makeASCIILower(segs[6])
				}
			case strings.EqualFold(second, "notifications"):
				segs[1] = makeASCIILower(segs[1])
				if len(segs) == 3 {
					if strings.EqualFold(segs[2], "stream") || strings.EqualFold(segs[2], "read-all") {
						segs[2] = makeASCIILower(segs[2])
					}
				} else if len(segs) > 3 {
					segs[3] = makeASCIILower(segs[3])
				}
			case strings.EqualFold(second, "posts"):
				segs[1] = makeASCIILower(segs[1])
				if len(segs) > 3 && strings.EqualFold(segs[3], "comments") {
					segs[3] = makeASCIILower(segs[3])
					if len(segs) > 4 {
						segs[4] = makeASCIILower(segs[4])
					}
				}
			case strings.EqualFold(second, "categories"),
				strings.EqualFold(second, "about"),
				strings.EqualFold(second, "cv"):
				segs[1] = makeASCIILower(segs[1])
			}
		}
	}

	return "/" + strings.Join(segs, "/")
}

// NormalizeExpressURI rewrites r.URL.Path / r.URL.RawPath using NormalizeExpressPath
// while preserving the original query string.
func NormalizeExpressURI(r *http.Request) {
	if r == nil || r.URL == nil {
		return
	}
	origEscaped := r.URL.EscapedPath()
	normEscaped := NormalizeExpressPath(origEscaped)
	if normEscaped == origEscaped {
		return
	}
	unescaped, err := url.PathUnescape(normEscaped)
	if err != nil {
		r.URL.Path = normEscaped
		r.URL.RawPath = ""
		return
	}
	r.URL.Path = unescaped
	if r.URL.EscapedPath() != normEscaped {
		r.URL.RawPath = normEscaped
	} else {
		r.URL.RawPath = ""
	}
}

// ResolveAllowedOrigin selects a single Access-Control-Allow-Origin value from a single or comma-separated allowlist.
func ResolveAllowedOrigin(corsOrigin, requestOrigin string) string {
	parts := strings.Split(corsOrigin, ",")
	var allowed []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			allowed = append(allowed, t)
		}
	}
	if len(allowed) == 0 {
		return corsOrigin
	}
	if reqTrimmed := strings.TrimSpace(requestOrigin); reqTrimmed != "" {
		for _, candidate := range allowed {
			if candidate == reqTrimmed {
				return candidate
			}
		}
	}
	return allowed[0]
}

// IsHTTPSRequest reports whether r arrived over TLS or an HTTPS reverse proxy (X-Forwarded-Proto: https).
func IsHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if r.URL != nil && strings.EqualFold(r.URL.Scheme, "https") {
		return true
	}
	if xfp := r.Header.Get("X-Forwarded-Proto"); xfp != "" {
		first, _, _ := strings.Cut(xfp, ",")
		if strings.EqualFold(strings.TrimSpace(first), "https") {
			return true
		}
	}
	return false
}

// AttachSecurityHeaders sets baseline HTTP hardening headers on responses:
// X-Content-Type-Options: nosniff always, plus Strict-Transport-Security when served over HTTPS.
func AttachSecurityHeaders(h http.Header, isHTTPS bool) {
	if h.Get("X-Content-Type-Options") == "" {
		h.Set("X-Content-Type-Options", "nosniff")
	}
	if isHTTPS {
		h.Set("Strict-Transport-Security", StrictTransportSecurityValue)
	}
}

// WriteCORSPreflightResponse writes Express cors({ origin, credentials: true }) OPTIONS preflight response (204).
func WriteCORSPreflightResponse(w http.ResponseWriter, r *http.Request, corsOrigin string) {
	effectiveOrigin := ResolveAllowedOrigin(corsOrigin, r.Header.Get("Origin"))
	h := w.Header()
	AttachSecurityHeaders(h, IsHTTPSRequest(r))
	h.Set("Access-Control-Allow-Origin", effectiveOrigin)
	h.Set("Access-Control-Allow-Credentials", "true")
	h.Set("Access-Control-Allow-Methods", "GET,HEAD,PUT,PATCH,POST,DELETE")
	h.Set("Access-Control-Max-Age", "86400")
	if reqHeaders := r.Header.Get("Access-Control-Request-Headers"); reqHeaders != "" {
		h.Set("Access-Control-Allow-Headers", reqHeaders)
		h.Set("Vary", "Origin, Access-Control-Request-Headers")
	} else {
		h.Set("Vary", "Origin")
	}
	h.Del("Content-Length")
	h.Del("ETag")
	w.WriteHeader(http.StatusNoContent)
}

// AttachCORSHeaders unconditionally sets Express cors@2.8.6 headers on a response header map.
func AttachCORSHeaders(h http.Header, corsOrigin string) {
	h.Set("Access-Control-Allow-Origin", corsOrigin)
	h.Set("Access-Control-Allow-Credentials", "true")
	existing := h.Get("Vary")
	if existing == "" {
		h.Set("Vary", "Origin")
		return
	}
	rest := existing
	for rest != "" {
		var tok string
		tok, rest, _ = strings.Cut(rest, ",")
		if strings.EqualFold(strings.TrimSpace(tok), "Origin") {
			return
		}
	}
	h.Set("Vary", existing+", Origin")
}

var (
	corsWriterPool = sync.Pool{
		New: func() any {
			return &corsResponseWriter{}
		},
	}
	notFound405WriterPool = sync.Pool{
		New: func() any {
			return &notFound405Writer{}
		},
	}
	statusLenWriterPool = sync.Pool{
		New: func() any {
			return &statusLenWriter{}
		},
	}
)

// corsResponseWriter ensures CORS and baseline security headers are attached before WriteHeader/Write (including SSE streams).
type corsResponseWriter struct {
	http.ResponseWriter
	origin      string
	isHTTPS     bool
	wroteHeader bool
}

func (w *corsResponseWriter) ensureCORS() {
	if !w.wroteHeader {
		AttachCORSHeaders(w.Header(), w.origin)
		AttachSecurityHeaders(w.Header(), w.isHTTPS)
		w.wroteHeader = true
	}
}

func (w *corsResponseWriter) WriteHeader(statusCode int) {
	w.ensureCORS()
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *corsResponseWriter) Write(p []byte) (int, error) {
	w.ensureCORS()
	return w.ResponseWriter.Write(p)
}

func (w *corsResponseWriter) Flush() {
	w.ensureCORS()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *corsResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (w *corsResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// ExpressApp wraps an http.Handler with Express pre-routing semantics:
//   - OPTIONS preflight -> 204
//   - OriginalPath / OriginalRawURI context capture (using raw request URI before ServeMux path cleaning)
//   - NormalizeExpressURI
//   - Double-trailing-slash / ServeMux 405 normalization to Express 404 HTML
//   - Unconditional CORS response headers
type ExpressApp struct {
	handler        http.Handler
	corsOrigin     string
	allowedOrigins []string
}

// NewExpressApp constructs an ExpressApp wrapper around handler.
func NewExpressApp(handler http.Handler, corsOrigin string) *ExpressApp {
	parts := strings.Split(corsOrigin, ",")
	allowed := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			allowed = append(allowed, t)
		}
	}
	return &ExpressApp{
		handler:        handler,
		corsOrigin:     corsOrigin,
		allowedOrigins: allowed,
	}
}

func (a *ExpressApp) resolveOrigin(requestOrigin string) string {
	if len(a.allowedOrigins) == 0 {
		return a.corsOrigin
	}
	if len(a.allowedOrigins) == 1 {
		return a.allowedOrigins[0]
	}
	if reqTrimmed := strings.TrimSpace(requestOrigin); reqTrimmed != "" {
		for _, candidate := range a.allowedOrigins {
			if candidate == reqTrimmed {
				return candidate
			}
		}
	}
	return a.allowedOrigins[0]
}

func extractRawPathAndURI(r *http.Request) (string, string) {
	if r.RequestURI != "" {
		rawURI := r.RequestURI
		rawPath, _, _ := strings.Cut(rawURI, "?")
		if rawPath == "" {
			rawPath = "/"
		}
		return rawPath, rawURI
	}
	origPath := r.URL.EscapedPath()
	if origPath == "" {
		origPath = "/"
	}
	origURI := origPath
	if r.URL.RawQuery != "" {
		origURI += "?" + r.URL.RawQuery
	}
	return origPath, origURI
}

func (a *ExpressApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		WriteCORSPreflightResponse(w, r, a.corsOrigin)
		return
	}
	effectiveOrigin := a.resolveOrigin(r.Header.Get("Origin"))
	origPath, origURI := extractRawPathAndURI(r)

	ctx := context.WithValue(r.Context(), ctxKeyOriginalReq{}, originalReqMeta{
		path:   origPath,
		rawURI: origURI,
	})
	// Shallow copy avoids deep-cloning r.Header on every request; only copy *r.URL when path changes.
	r2 := r.WithContext(ctx)
	r2.RequestURI = ""
	if rawNorm := NormalizeExpressPath(origPath); rawNorm != origPath {
		u := *r.URL
		if unescaped, err := url.PathUnescape(rawNorm); err == nil {
			u.Path = unescaped
			if u.EscapedPath() != rawNorm {
				u.RawPath = rawNorm
			} else {
				u.RawPath = ""
			}
		} else {
			u.Path = rawNorm
		}
		r2.URL = &u
	}

	cw := corsWriterPool.Get().(*corsResponseWriter)
	*cw = corsResponseWriter{
		ResponseWriter: w,
		origin:         effectiveOrigin,
		isHTTPS:        IsHTTPSRequest(r),
	}
	defer func() {
		cw.ResponseWriter = nil
		cw.origin = ""
		corsWriterPool.Put(cw)
	}()
	a.handler.ServeHTTP(cw, r2)
	cw.ensureCORS()
}

// ExpressNotFoundHandler returns Express finalhandler's exact 404 HTML using the original request path.
func ExpressNotFoundHandler(w http.ResponseWriter, r *http.Request) {
	origPath, ok := OriginalPathFromContext(r.Context())
	if !ok || origPath == "" {
		origPath = r.URL.EscapedPath()
		if origPath == "" {
			origPath = "/"
		}
	}
	apperr.WriteExpressNotFoundHTML(w, r.Method, origPath)
}

// WrapServeMux adapts a Go 1.22+ *http.ServeMux so that:
//   - double slashes (e.g. /api/Posts//) return Express 404 HTML instead of Go's 301 redirect
//   - 405 Method Not Allowed from ServeMux becomes Express 404 HTML
//   - unmatched routes return Express 404 HTML
func WrapServeMux(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Prevent Go ServeMux's automatic 301 redirect on double slashes outside /images.
		if strings.Contains(r.URL.Path, "//") {
			ExpressNotFoundHandler(w, r)
			return
		}
		intercept := notFound405WriterPool.Get().(*notFound405Writer)
		*intercept = notFound405Writer{
			ResponseWriter: w,
			req:            r,
		}
		mux.ServeHTTP(intercept, r)
		suppressed := intercept.suppressed
		intercept.ResponseWriter = nil
		intercept.req = nil
		notFound405WriterPool.Put(intercept)
		if suppressed {
			ExpressNotFoundHandler(w, r)
		}
	})
}

type notFound405Writer struct {
	http.ResponseWriter
	req         *http.Request
	wroteHeader bool
	suppressed  bool
}

func (w *notFound405Writer) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	// Intercept Go ServeMux's synthetic plain-text 405 Method Not Allowed (sets Allow header + text/plain).
	if code == http.StatusMethodNotAllowed && w.Header().Get("Allow") != "" &&
		strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		w.Header().Del("Allow")
		w.Header().Del("Content-Type")
		w.Header().Del("X-Content-Type-Options")
		w.suppressed = true
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *notFound405Writer) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.suppressed {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

func (w *notFound405Writer) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *notFound405Writer) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// RedactURIToken redacts ?token=... query values (including percent-encoded keys like ?%74oken=<jwt>).
func RedactURIToken(rawURI string) string {
	pathPart, rest, hasQuery := strings.Cut(rawURI, "?")
	if !hasQuery {
		return rawURI
	}
	query, fragment, hasFrag := strings.Cut(rest, "#")
	// Fast scan avoids allocating strings.Split when no token parameter or percent-encoded key is present.
	hasCandidate := false
	scan := query
	for scan != "" {
		var part string
		part, scan, _ = strings.Cut(scan, "&")
		if k, _, hasEq := strings.Cut(part, "="); hasEq {
			if strings.EqualFold(k, "token") || strings.IndexByte(k, '%') >= 0 {
				hasCandidate = true
				break
			}
		}
	}
	if !hasCandidate {
		return rawURI
	}
	parts := strings.Split(query, "&")
	changed := false
	for i, part := range parts {
		if k, _, hasEq := strings.Cut(part, "="); hasEq {
			decodedK := k
			if strings.IndexByte(k, '%') >= 0 || strings.IndexByte(k, '+') >= 0 {
				if u, err := url.QueryUnescape(k); err == nil {
					decodedK = u
				}
			}
			if strings.EqualFold(decodedK, "token") {
				parts[i] = k + "=[REDACTED]"
				changed = true
			}
		}
	}
	if !changed {
		return rawURI
	}
	joined := pathPart + "?" + strings.Join(parts, "&")
	if hasFrag {
		return joined + "#" + fragment
	}
	return joined
}

type statusLenWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (w *statusLenWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusLenWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *statusLenWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusLenWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func extractRemoteIP(remoteAddr string) string {
	if remoteAddr == "" {
		return "-"
	}
	// Zero-allocation fast path for standard IPv4:port addresses (e.g. "192.0.2.1:1234").
	if remoteAddr[0] != '[' {
		if colon := strings.LastIndexByte(remoteAddr, ':'); colon > 0 && strings.IndexByte(remoteAddr[:colon], ':') < 0 {
			return remoteAddr[:colon]
		}
	}
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil && host != "" {
		return host
	}
	return remoteAddr
}

const morganLogQueueCapacity = 2048

type morganLogEntry struct {
	logger *slog.Logger
	line   string
}

var (
	morganCachedSec atomic.Int64
	morganCachedTS  atomic.Pointer[string]
	morganBufPool   = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 256)
			return &b
		},
	}
	morganLogOnce sync.Once
	morganLogCh   chan morganLogEntry
)

func cachedMorganTimestamp() string {
	nowSec := time.Now().Unix()
	if morganCachedSec.Load() == nowSec {
		if p := morganCachedTS.Load(); p != nil {
			return *p
		}
	}
	formatted := time.Unix(nowSec, 0).UTC().Format("02/Jan/2006:15:04:05 +0000")
	morganCachedTS.Store(&formatted)
	morganCachedSec.Store(nowSec)
	return formatted
}

func enqueueMorganLog(logger *slog.Logger, line string) {
	morganLogOnce.Do(func() {
		morganLogCh = make(chan morganLogEntry, morganLogQueueCapacity)
		go func(ch <-chan morganLogEntry) {
			for entry := range ch {
				entry.logger.Info(entry.line)
			}
		}(morganLogCh)
	})
	select {
	case morganLogCh <- morganLogEntry{logger: logger, line: line}:
	default:
		// Drop access log line instead of stalling HTTP request goroutines when stdout backs up.
	}
}

// MorganCombinedMiddleware emits Morgan "combined"-style access logs via slog (with ?token= redacted).
// Apply ONLY to non-/images routes.
func MorganCombinedMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := slog.Default()
		if !logger.Enabled(r.Context(), slog.LevelInfo) {
			next.ServeHTTP(w, r)
			return
		}

		sw := statusLenWriterPool.Get().(*statusLenWriter)
		*sw = statusLenWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		status := sw.status
		writtenBytes := sw.bytes
		wroteHeader := sw.wroteHeader
		header := sw.Header()
		sw.ResponseWriter = nil
		statusLenWriterPool.Put(sw)

		rawURI, ok := OriginalRawURIFromContext(r.Context())
		if !ok || rawURI == "" {
			rawURI = r.URL.RequestURI()
		}
		uri := RedactURIToken(rawURI)
		remoteIP := extractRemoteIP(r.RemoteAddr)
		referer := "-"
		if ref := r.Header.Get("Referer"); ref != "" {
			referer = RedactURIToken(ref)
		}
		userAgent := r.Header.Get("User-Agent")
		if userAgent == "" {
			userAgent = "-"
		}

		contentLen := header.Get("Content-Length")
		ts := cachedMorganTimestamp()

		bp := morganBufPool.Get().(*[]byte)
		buf := (*bp)[:0]
		buf = append(buf, remoteIP...)
		buf = append(buf, ` - - [`...)
		buf = append(buf, ts...)
		buf = append(buf, `] "`...)
		buf = append(buf, r.Method...)
		buf = append(buf, ' ')
		buf = append(buf, uri...)
		buf = append(buf, ' ')
		buf = append(buf, r.Proto...)
		buf = append(buf, `" `...)
		buf = strconv.AppendInt(buf, int64(status), 10)
		buf = append(buf, ' ')
		if contentLen != "" {
			buf = append(buf, contentLen...)
		} else if wroteHeader {
			buf = strconv.AppendInt(buf, writtenBytes, 10)
		} else {
			buf = append(buf, '-')
		}
		buf = append(buf, ` "`...)
		buf = append(buf, referer...)
		buf = append(buf, `" "`...)
		buf = append(buf, userAgent...)
		buf = append(buf, '"')
		line := string(buf)
		if cap(buf) <= 4096 {
			*bp = buf[:0]
			morganBufPool.Put(bp)
		}

		enqueueMorganLog(logger, line)
	})
}
