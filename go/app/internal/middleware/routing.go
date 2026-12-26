package middleware

import (
	"bufio"
	"compress/gzip"
	"compress/zlib"
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"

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

type ctxKeyOriginalPath struct{}
type ctxKeyOriginalRawURI struct{}

// OriginalPathFromContext returns the unnormalized request path captured before URI rewriting.
func OriginalPathFromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(ctxKeyOriginalPath{}).(string)
	return v, ok
}

// OriginalRawURIFromContext returns the original raw request URI (path + query) captured before rewriting.
func OriginalRawURIFromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(ctxKeyOriginalRawURI{}).(string)
	return v, ok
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

// NormalizeExpressPath selectively normalizes an Express path (ASCII-only) before route matching:
//   - /images/*: lowercases only segment 0 ("images"), preserving filename case & trailing '/'.
//   - Other routes: strips at most ONE trailing '/', lowercases static route segments, and
//     strictly preserves dynamic parameter values ({slug}, {id}, /api/about/{rest...}).
func NormalizeExpressPath(rawPath string) string {
	if rawPath == "" || rawPath == "/" {
		return "/"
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
	for _, tok := range strings.Split(existing, ",") {
		if strings.EqualFold(strings.TrimSpace(tok), "Origin") {
			return
		}
	}
	h.Set("Vary", existing+", Origin")
}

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
	handler    http.Handler
	corsOrigin string
}

// NewExpressApp constructs an ExpressApp wrapper around handler.
func NewExpressApp(handler http.Handler, corsOrigin string) *ExpressApp {
	return &ExpressApp{
		handler:    handler,
		corsOrigin: corsOrigin,
	}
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
	effectiveOrigin := ResolveAllowedOrigin(a.corsOrigin, r.Header.Get("Origin"))
	origPath, origURI := extractRawPathAndURI(r)

	ctx := context.WithValue(r.Context(), ctxKeyOriginalPath{}, origPath)
	ctx = context.WithValue(ctx, ctxKeyOriginalRawURI{}, origURI)
	r2 := r.Clone(ctx)
	r2.RequestURI = ""
	// Normalize based on raw original path (so /api/Posts// does NOT get collapsed before check).
	if rawNorm := NormalizeExpressPath(origPath); rawNorm != origPath {
		if unescaped, err := url.PathUnescape(rawNorm); err == nil {
			r2.URL.Path = unescaped
			if r2.URL.EscapedPath() != rawNorm {
				r2.URL.RawPath = rawNorm
			} else {
				r2.URL.RawPath = ""
			}
		} else {
			r2.URL.Path = rawNorm
		}
	}
	// Track whether the normalized raw path contains a double slash or /images/ segment.
	// Note: Go's http.ServeMux issues a 301 for paths containing "//" or "."/"..".
	// WrapServeMux intercepts "//" as 404.

	cw := &corsResponseWriter{
		ResponseWriter: w,
		origin:         effectiveOrigin,
		isHTTPS:        IsHTTPSRequest(r),
	}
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
		intercept := &notFound405Writer{
			ResponseWriter: w,
			req:            r,
		}
		mux.ServeHTTP(intercept, r)
		if intercept.suppressed {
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
	parts := strings.Split(query, "&")
	changed := false
	for i, part := range parts {
		if k, _, hasEq := strings.Cut(part, "="); hasEq {
			decodedK, err := url.QueryUnescape(k)
			if err != nil {
				decodedK = k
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
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil && host != "" {
		return host
	}
	return remoteAddr
}

// MorganCombinedMiddleware emits Morgan "combined"-style access logs via slog (with ?token= redacted).
// Apply ONLY to non-/images routes (matching src/server.js:70 and rust util.rs).
func MorganCombinedMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

		sw := &statusLenWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)

		contentLen := sw.Header().Get("Content-Length")
		if contentLen == "" {
			if sw.wroteHeader {
				contentLen = strconv.FormatInt(sw.bytes, 10)
			} else {
				contentLen = "-"
			}
		}
		ts := time.Now().UTC().Format("02/Jan/2006:15:04:05 +0000")
		slog.Info(fmt.Sprintf(
			`%s - - [%s] "%s %s %s" %d %s "%s" "%s"`,
			remoteIP, ts, r.Method, uri, r.Proto, sw.status, contentLen, referer, userAgent,
		))
	})
}

type multiCloserReader struct {
	io.Reader
	closers []io.Closer
}

func (m *multiCloserReader) Close() error {
	var firstErr error
	for _, c := range m.closers {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RequestDecompressionMiddleware decompresses incoming gzip, deflate, and br request bodies
// and rejects unsupported Content-Encoding values with 415 Unsupported Media Type
// (matching tower-http RequestDecompressionLayer::new().gzip(true).deflate(true).br(true).pass_through_unaccepted(false)).
func RequestDecompressionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encHeader := strings.TrimSpace(r.Header.Get("Content-Encoding"))
		if encHeader == "" || strings.EqualFold(encHeader, "identity") {
			next.ServeHTTP(w, r)
			return
		}

		encodings := strings.Split(encHeader, ",")
		reader := io.Reader(r.Body)
		var closers []io.Closer
		if r.Body != nil {
			closers = append(closers, r.Body)
		} else {
			reader = strings.NewReader("")
		}

		// Decode in reverse order of application (RFC 9110 §8.4).
		for i := len(encodings) - 1; i >= 0; i-- {
			enc := strings.ToLower(strings.TrimSpace(encodings[i]))
			switch enc {
			case "", "identity":
				continue
			case "gzip", "x-gzip":
				gr, err := gzip.NewReader(reader)
				if err != nil {
					for _, c := range closers {
						_ = c.Close()
					}
					apperr.StatusMessage(http.StatusBadRequest, "Invalid gzip request body").WriteResponse(w)
					return
				}
				reader = gr
				closers = append([]io.Closer{gr}, closers...)
			case "deflate":
				// RFC 1950 zlib-wrapped deflate (matching tower-http decompression-deflate ZlibDecoder).
				zr, err := zlib.NewReader(reader)
				if err != nil {
					for _, c := range closers {
						_ = c.Close()
					}
					apperr.StatusMessage(http.StatusBadRequest, "Invalid deflate request body").WriteResponse(w)
					return
				}
				reader = zr
				closers = append([]io.Closer{zr}, closers...)
			case "br":
				reader = brotli.NewReader(reader)
			default:
				for _, c := range closers {
					_ = c.Close()
				}
				// Match tower-http RequestDecompressionLayer::pass_through_unaccepted(false):
				// 415 Unsupported Media Type with empty body and Accept-Encoding: gzip,deflate,br.
				w.Header().Set("Accept-Encoding", "gzip,deflate,br")
				w.WriteHeader(http.StatusUnsupportedMediaType)
				return
			}
		}

		r2 := r.Clone(r.Context())
		r2.Body = &multiCloserReader{Reader: reader, closers: closers}
		r2.Header.Del("Content-Encoding")
		r2.Header.Del("Content-Length")
		r2.ContentLength = -1
		next.ServeHTTP(w, r2)
	})
}

// BodyLimitMiddleware wraps r.Body with http.MaxBytesReader(w, r.Body, maxBytes).
func BodyLimitMiddleware(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if maxBytes > 0 && r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func negotiateEncoding(acceptEncoding string) string {
	if acceptEncoding == "" {
		return ""
	}
	brQ, gzipQ := -1.0, -1.0
	for _, item := range strings.Split(acceptEncoding, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, params, _ := strings.Cut(item, ";")
		name = strings.ToLower(strings.TrimSpace(name))
		q := 1.0
		if params != "" {
			for _, p := range strings.Split(params, ";") {
				pk, pv, ok := strings.Cut(strings.TrimSpace(p), "=")
				if ok && strings.EqualFold(strings.TrimSpace(pk), "q") {
					if parsed, err := strconv.ParseFloat(strings.TrimSpace(pv), 64); err == nil {
						q = parsed
					}
				}
			}
		}
		switch name {
		case "br":
			brQ = q
		case "gzip":
			gzipQ = q
		}
	}
	// Match tower-http preference: br when q >= gzipQ (and > 0), else gzip if > 0.
	if brQ > 0 && brQ >= gzipQ {
		return "br"
	}
	if gzipQ > 0 {
		return "gzip"
	}
	return ""
}

func addVaryToken(h http.Header, token string) {
	existing := h.Get("Vary")
	if existing == "" {
		h.Set("Vary", token)
		return
	}
	for _, tok := range strings.Split(existing, ",") {
		if strings.EqualFold(strings.TrimSpace(tok), token) {
			return
		}
	}
	h.Set("Vary", existing+", "+token)
}

const (
	brotliCompressionLevel = 4
	gzipCompressionLevel   = 4
)

var (
	brotliWriterPool = sync.Pool{
		New: func() any {
			return brotli.NewWriterLevel(io.Discard, brotliCompressionLevel)
		},
	}
	gzipWriterPool = sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, gzipCompressionLevel)
			return w
		},
	}
)

func stripWeakETagPrefix(tag string) string {
	tag = strings.TrimSpace(tag)
	if strings.HasPrefix(tag, "W/") {
		return strings.TrimSpace(tag[2:])
	}
	return tag
}

// WeakETagMatches implements RFC 9110 weak ETag comparison for If-None-Match.
func WeakETagMatches(ifNoneMatch, etag string) bool {
	return weakETagMatches(ifNoneMatch, etag)
}

// weakETagMatches implements RFC 9110 §8.8.3.2 / §13.1.2 weak ETag comparison.
func weakETagMatches(ifNoneMatch, etag string) bool {
	target := stripWeakETagPrefix(etag)
	if target == "" {
		return false
	}
	ifNoneMatch = strings.TrimSpace(ifNoneMatch)
	if ifNoneMatch == "" {
		return false
	}
	inQuotes := false
	escaped := false
	start := 0
	for i := 0; i <= len(ifNoneMatch); i++ {
		if i < len(ifNoneMatch) {
			c := ifNoneMatch[i]
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' && inQuotes {
				escaped = true
				continue
			}
			if c == '"' {
				inQuotes = !inQuotes
				continue
			}
			if c != ',' || inQuotes {
				continue
			}
		}
		tok := strings.TrimSpace(ifNoneMatch[start:i])
		start = i + 1
		if tok == "*" {
			return true
		}
		if tok != "" && stripWeakETagPrefix(tok) == target {
			return true
		}
	}
	return false
}

type compressResponseWriter struct {
	http.ResponseWriter
	reqMethod   string
	ifNoneMatch string
	encoding    string
	status      int
	wroteHeader bool
	decided     bool
	notModified bool
	compress    bool
	sniffBuf    [minCompressBytes]byte
	sniffLen    int
	brw         *brotli.Writer
	gzw         *gzip.Writer
}

func (w *compressResponseWriter) writeCompressed(p []byte) (int, error) {
	if w.brw != nil {
		return w.brw.Write(p)
	}
	return w.gzw.Write(p)
}

func (w *compressResponseWriter) shouldSkipCompression() bool {
	if w.status == http.StatusNoContent || w.status == http.StatusNotModified || (w.status >= 100 && w.status < 200) {
		return true
	}
	if w.Header().Get("Content-Encoding") != "" {
		return true
	}
	ct := strings.ToLower(w.Header().Get("Content-Type"))
	if strings.HasPrefix(ct, "text/event-stream") ||
		strings.HasPrefix(ct, "image/") ||
		strings.HasPrefix(ct, "video/") ||
		strings.HasPrefix(ct, "audio/") {
		return true
	}
	return false
}

func (w *compressResponseWriter) startDirect(addAcceptEncodingVary bool) {
	w.decided = true
	w.compress = false
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	if addAcceptEncodingVary {
		addVaryToken(w.Header(), "accept-encoding")
	}
	w.ResponseWriter.WriteHeader(w.status)
	if w.sniffLen > 0 {
		_, _ = w.ResponseWriter.Write(w.sniffBuf[:w.sniffLen])
		w.sniffLen = 0
	}
}

func (w *compressResponseWriter) startCompressed() {
	if w.encoding == "" {
		// tower-http emits lowercase `Vary: accept-encoding` even for identity responses >= 32 bytes.
		w.startDirect(true)
		return
	}
	w.decided = true
	w.compress = true
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	h := w.Header()
	h.Set("Content-Encoding", w.encoding)
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	addVaryToken(h, "accept-encoding")
	w.ResponseWriter.WriteHeader(w.status)
	if w.encoding == "br" {
		bw := brotliWriterPool.Get().(*brotli.Writer)
		bw.Reset(w.ResponseWriter)
		w.brw = bw
	} else {
		gw := gzipWriterPool.Get().(*gzip.Writer)
		gw.Reset(w.ResponseWriter)
		w.gzw = gw
	}
	if w.sniffLen > 0 {
		_, _ = w.writeCompressed(w.sniffBuf[:w.sniffLen])
		w.sniffLen = 0
	}
}

func (w *compressResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.status = code
	w.wroteHeader = true
	if (w.reqMethod == http.MethodGet || w.reqMethod == http.MethodHead) &&
		code == http.StatusOK &&
		w.ifNoneMatch != "" &&
		weakETagMatches(w.ifNoneMatch, w.Header().Get("ETag")) {
		w.decided = true
		w.notModified = true
		w.compress = false
		w.status = http.StatusNotModified
		h := w.Header()
		h.Del("Content-Type")
		h.Del("Content-Length")
		h.Del("Content-Encoding")
		h.Del("Accept-Ranges")
		w.ResponseWriter.WriteHeader(http.StatusNotModified)
		return
	}
	if w.shouldSkipCompression() {
		w.startDirect(false)
		return
	}
	// If the handler already announced Content-Length >= 32 (e.g. HEAD /health), honor it immediately.
	if clStr := w.Header().Get("Content-Length"); clStr != "" {
		if cl, err := strconv.Atoi(strings.TrimSpace(clStr)); err == nil && cl >= minCompressBytes {
			w.startCompressed()
		}
	}
}

func (w *compressResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", http.DetectContentType(p))
		}
		w.WriteHeader(http.StatusOK)
	}
	if w.notModified {
		return len(p), nil
	}
	if !w.decided {
		if w.sniffLen == 0 && len(p) >= minCompressBytes {
			w.startCompressed()
			if w.compress {
				return w.writeCompressed(p)
			}
			return w.ResponseWriter.Write(p)
		}
		n := copy(w.sniffBuf[w.sniffLen:], p)
		w.sniffLen += n
		if w.sniffLen >= minCompressBytes {
			w.startCompressed()
			if n < len(p) {
				if w.compress {
					nw, err := w.writeCompressed(p[n:])
					return n + nw, err
				}
				nw, err := w.ResponseWriter.Write(p[n:])
				return n + nw, err
			}
		}
		return len(p), nil
	}
	if w.compress {
		return w.writeCompressed(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *compressResponseWriter) finish() {
	if w.notModified {
		return
	}
	if !w.decided {
		if !w.wroteHeader {
			return
		}
		// Under 32 bytes (e.g. `{"configured":false}`): omit `Vary: accept-encoding`.
		w.startDirect(false)
		return
	}
	if w.compress {
		if w.brw != nil {
			_ = w.brw.Close()
			w.brw.Reset(io.Discard)
			brotliWriterPool.Put(w.brw)
			w.brw = nil
		}
		if w.gzw != nil {
			_ = w.gzw.Close()
			w.gzw.Reset(io.Discard)
			gzipWriterPool.Put(w.gzw)
			w.gzw = nil
		}
	}
}

func (w *compressResponseWriter) Flush() {
	if w.notModified {
		if f, ok := w.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
		return
	}
	if !w.decided {
		w.startDirect(false)
	}
	if w.compress {
		if w.brw != nil {
			_ = w.brw.Flush()
		}
		if w.gzw != nil {
			_ = w.gzw.Flush()
		}
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *compressResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// CompressionMiddleware negotiates Brotli (br) or gzip response compression matching tower-http CompressionLayer.
// Emits lowercase `Vary: accept-encoding` whenever the response is eligible and >= 32 bytes (even when the
// client omits Accept-Encoding / requests identity), skips < 32B payloads, SSE, already-encoded bodies, and media,
// and short-circuits matching GET/HEAD If-None-Match weak ETags with 304 Not Modified.
func CompressionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := negotiateEncoding(r.Header.Get("Accept-Encoding"))
		if r.Method == http.MethodHead {
			enc = ""
		}
		cw := &compressResponseWriter{
			ResponseWriter: w,
			reqMethod:      r.Method,
			ifNoneMatch:    strings.Join(r.Header.Values("If-None-Match"), ", "),
			encoding:       enc,
			status:         http.StatusOK,
		}
		defer cw.finish()
		next.ServeHTTP(cw, r)
	})
}

// StaticImagesMiddleware wraps a static file handler mounted under /images, enforcing:
//   - GET/HEAD only (other methods -> Express 404 HTML)
//   - dotfile rejection (any segment starting with '.' and len > 1 -> Express 404 HTML)
//   - path traversal prevention
//   - 404/405 -> Express 404 HTML
//   - 2xx headers: Cache-Control: public, max-age=31536000, immutable; Accept-Ranges: bytes;
//     text/* upgraded with ; charset=utf-8; deterministic weak ETag.
func StaticImagesMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origPath, ok := OriginalPathFromContext(r.Context())
		if !ok || origPath == "" {
			origPath = r.URL.Path
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			apperr.WriteExpressNotFoundHTML(w, r.Method, origPath)
			return
		}
		for _, seg := range strings.Split(r.URL.Path, "/") {
			if len(seg) > 1 && strings.HasPrefix(seg, ".") {
				apperr.WriteExpressNotFoundHTML(w, r.Method, origPath)
				return
			}
		}
		sw := &staticImagesWriter{
			ResponseWriter: w,
			origPath:       origPath,
		}
		next.ServeHTTP(sw, r)
		if sw.notFound {
			apperr.WriteExpressNotFoundHTML(w, r.Method, origPath)
		}
	})
}

type staticImagesWriter struct {
	http.ResponseWriter
	origPath    string
	wroteHeader bool
	notFound    bool
}

func (w *staticImagesWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
		h := w.Header()
		for k := range h {
			delete(h, k)
		}
		w.notFound = true
		return
	}
	if (code >= 200 && code < 300) || code == http.StatusNotModified {
		h := w.Header()
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cross-Origin-Resource-Policy", "cross-origin")
		if code >= 200 && code < 300 {
			if h.Get("Accept-Ranges") == "" {
				h.Set("Accept-Ranges", "bytes")
			}
			if ct := h.Get("Content-Type"); strings.HasPrefix(ct, "text/") && !strings.Contains(ct, "charset=") {
				h.Set("Content-Type", ct+"; charset=utf-8")
			}
			if h.Get("ETag") == "" {
				lenStr := h.Get("Content-Length")
				if lenStr == "" {
					lenStr = "0"
				}
				lmStr := h.Get("Last-Modified")
				seed := fmt.Sprintf("%s:%s:%s", w.origPath, lenStr, lmStr)
				h.Set("ETag", apperr.ComputeWeakETag([]byte(seed)))
			}
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *staticImagesWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.notFound {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

func (w *staticImagesWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// NewStaticImagesHandler serves files safely from imagesDir (expecting "/images" prefix stripped
// or full "/images/..." path) wrapped with StaticImagesMiddleware.
func NewStaticImagesHandler(imagesDir string) http.Handler {
	absRoot, _ := filepath.Abs(imagesDir)
	fsHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/images")
		if rel == "" || rel == "/" {
			http.NotFound(w, r)
			return
		}
		cleaned := path.Clean("/" + rel)
		if strings.HasSuffix(rel, "/") && cleaned != "/" {
			http.NotFound(w, r)
			return
		}
		relFS := strings.TrimPrefix(cleaned, "/")
		fullPath := filepath.Join(absRoot, filepath.FromSlash(relFS))
		absTarget, err := filepath.Abs(fullPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		relCheck, err := filepath.Rel(absRoot, absTarget)
		if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
			http.NotFound(w, r)
			return
		}
		info, err := os.Stat(absTarget)
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(absTarget)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(info.Name()))); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		http.ServeContent(w, r, info.Name(), info.ModTime(), f)
	})
	return StaticImagesMiddleware(fsHandler)
}
