package middleware

import (
	"compress/gzip"
	"compress/zlib"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
)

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

		// Decode in reverse order of application (RFC 9110 section 8.4).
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

// NegotiateEncoding selects "br", "gzip", or "" from an Accept-Encoding header value.
func NegotiateEncoding(acceptEncoding string) string {
	return negotiateEncoding(acceptEncoding)
}

func negotiateEncoding(acceptEncoding string) string {
	if acceptEncoding == "" {
		return ""
	}
	// Fast path for exact single-token headers common in HTTP clients and benchmarks.
	switch acceptEncoding {
	case "gzip":
		return "gzip"
	case "br":
		return "br"
	case "identity":
		return ""
	case "gzip, deflate, br", "gzip, br", "br, gzip":
		return "br"
	}

	brQ, gzipQ := -1.0, -1.0
	rest := acceptEncoding
	for rest != "" {
		var item string
		item, rest, _ = strings.Cut(rest, ",")
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, params, _ := strings.Cut(item, ";")
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "br" && name != "gzip" {
			continue
		}
		q := 1.0
		if params != "" {
			pRest := params
			for pRest != "" {
				var p string
				p, pRest, _ = strings.Cut(pRest, ";")
				pk, pv, ok := strings.Cut(strings.TrimSpace(p), "=")
				if ok && strings.EqualFold(strings.TrimSpace(pk), "q") {
					if parsed, err := strconv.ParseFloat(strings.TrimSpace(pv), 64); err == nil {
						q = parsed
					}
				}
			}
		}
		if name == "br" {
			brQ = q
		} else {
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
	rest := existing
	for rest != "" {
		var tok string
		tok, rest, _ = strings.Cut(rest, ",")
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
	compressWriterPool = sync.Pool{
		New: func() any {
			return &compressResponseWriter{}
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

// weakETagMatches implements RFC 9110 section 8.8.3.2 / 13.1.2 weak ETag comparison.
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

// WritePrecompressedJSON serves a pre-serialized JSON payload using cached gzip/Brotli bytes when
// available, avoiding per-request compression CPU and allocations while preserving exact Express/tower-http
// ETag, 304 Not Modified, HEAD, Content-Type, Content-Encoding, Content-Length, and Vary headers.
func WritePrecompressedJSON(
	w http.ResponseWriter,
	r *http.Request,
	status int,
	body []byte,
	etag string,
	gzipBody func() []byte,
	brotliBody func() []byte,
) {
	if etag == "" {
		etag = apperr.ComputeWeakETag(body)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("ETag", etag)

	if r != nil && status == http.StatusOK && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if inmVals := r.Header.Values("If-None-Match"); len(inmVals) > 0 {
			inm := inmVals[0]
			if len(inmVals) > 1 {
				inm = strings.Join(inmVals, ", ")
			}
			if weakETagMatches(inm, etag) {
				h.Del("Content-Type")
				h.Del("Content-Length")
				h.Del("Content-Encoding")
				h.Del("Accept-Ranges")
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}

	if r != nil && r.Method == http.MethodHead {
		h.Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		return
	}

	if r != nil && len(body) >= minCompressBytes {
		enc := negotiateEncoding(r.Header.Get("Accept-Encoding"))
		if enc == "br" && brotliBody != nil {
			if compressed := brotliBody(); len(compressed) > 0 {
				h.Set("Content-Encoding", "br")
				h.Set("Content-Length", strconv.Itoa(len(compressed)))
				h.Del("Accept-Ranges")
				addVaryToken(h, "accept-encoding")
				w.WriteHeader(status)
				_, _ = w.Write(compressed)
				return
			}
		} else if enc == "gzip" && gzipBody != nil {
			if compressed := gzipBody(); len(compressed) > 0 {
				h.Set("Content-Encoding", "gzip")
				h.Set("Content-Length", strconv.Itoa(len(compressed)))
				h.Del("Accept-Ranges")
				addVaryToken(h, "accept-encoding")
				w.WriteHeader(status)
				_, _ = w.Write(compressed)
				return
			}
		}
	}

	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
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
		var inm string
		if inmVals := r.Header.Values("If-None-Match"); len(inmVals) > 0 {
			if len(inmVals) == 1 {
				inm = inmVals[0]
			} else {
				inm = strings.Join(inmVals, ", ")
			}
		}
		cw := compressWriterPool.Get().(*compressResponseWriter)
		*cw = compressResponseWriter{
			ResponseWriter: w,
			reqMethod:      r.Method,
			ifNoneMatch:    inm,
			encoding:       enc,
			status:         http.StatusOK,
		}
		defer func() {
			cw.finish()
			cw.ResponseWriter = nil
			cw.ifNoneMatch = ""
			compressWriterPool.Put(cw)
		}()
		next.ServeHTTP(cw, r)
	})
}
