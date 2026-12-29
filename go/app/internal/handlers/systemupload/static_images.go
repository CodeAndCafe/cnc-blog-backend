package systemupload

import (
	"context"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/media"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

// StaticImagesHandler returns the unlogged static file handler for /images/* (mounted
// outside MorganCombinedMiddleware). It accepts either full "/images/..." paths or paths
// already stripped of the "/images" prefix, matching express.static + system_upload.rs parity:
//   - GET/HEAD only; other methods return Express 404 HTML.
//   - Rejects raw and percent-encoded dotfiles, parent-directory traversal (..), backslashes,
//     and NUL bytes with Express 404 HTML.
//   - Computes a deterministic weak ETag prior to http.ServeContent so RFC 9110 weak
//     If-None-Match validation returns 304 Not Modified with the weak ETag preserved.
//   - Upgrades application/json and application/javascript to include "; charset=utf-8",
//     and relies on middleware.StaticImagesMiddleware for Cache-Control, Accept-Ranges,
//     text/* charset upgrade, and Express 404 HTML conversion.
func StaticImagesHandler(st *state.AppState) http.Handler {
	if st == nil || st.ImagesDir == "" {
		return middleware.StaticImagesMiddleware(http.NotFoundHandler())
	}
	absRoot, absErr := filepath.Abs(st.ImagesDir)
	fallbackCache := media.NewVariantCache()
	serveFile := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if absErr != nil {
			http.NotFound(w, r)
			return
		}
		rel := r.URL.Path
		if rel == "/images" {
			rel = ""
		} else if strings.HasPrefix(rel, "/images/") {
			rel = rel[len("/images"):]
		}
		if rel == "" || rel == "/" || strings.ContainsRune(rel, '\\') || strings.IndexByte(rel, 0) >= 0 {
			http.NotFound(w, r)
			return
		}
		cleaned := path.Clean("/" + rel)
		if strings.HasSuffix(rel, "/") && cleaned != "/" {
			http.NotFound(w, r)
			return
		}
		relFS := strings.TrimPrefix(cleaned, "/")
		if relFS == "" {
			http.NotFound(w, r)
			return
		}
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
		modTime := info.ModTime().UTC()

		// Optional on-the-fly image resizing when ?w=<width> is provided.
		// When ?w is omitted, preserve exact original static file serving behavior.
		if r.URL != nil && r.URL.RawQuery != "" {
			q := r.URL.Query()
			targetW, wProvided, wValid := media.ParseWidthParam(q.Get("w"))
			if wProvided && !wValid {
				apperr.BadRequest("Invalid width parameter").WriteResponse(w)
				return
			}
			if wProvided {
				quality := media.ParseQualityParam(q.Get("q"))
				acceptWebP := media.AcceptsWebP(r.Header.Get("Accept"))
				cacheKey := fmt.Sprintf(
					"static:%s:%d:%d|w=%d|q=%d|webp=%t",
					cleaned,
					info.Size(),
					modTime.UnixNano(),
					targetW,
					quality,
					acceptWebP,
				)
				cache := resolveMediaCache(st, fallbackCache)
				if cached, hit := cache.Get(r.Context(), st.Redis, cacheKey); hit {
					writeMediaVariantResponse(w, r, cached)
					return
				}
				if info.Size() <= media.MaxSourceBytes {
					sourceKey := fmt.Sprintf("static-src:%s:%d:%d", cleaned, info.Size(), modTime.UnixNano())
					if variant, sfErr := cache.DoVariant(r.Context(), cacheKey, func(sfCtx context.Context) (media.CachedVariant, error) {
						if cached, hit := cache.Get(sfCtx, st.Redis, cacheKey); hit {
							return cached, nil
						}
						rawBytes, readErr := cache.GetOrFetchSource(sfCtx, sourceKey, func(_ context.Context) ([]byte, error) {
							return os.ReadFile(absTarget)
						})
						if readErr != nil {
							return media.CachedVariant{}, readErr
						}
						transformed, tErr := media.TransformImage(rawBytes, targetW, quality, acceptWebP)
						if tErr != nil {
							return media.CachedVariant{}, tErr
						}
						v := media.CachedVariant{
							Data:        transformed.Data,
							ContentType: transformed.ContentType,
							ETag:        transformed.ETag,
						}
						cache.SetAsync(st.Redis, cacheKey, v)
						return v, nil
					}); sfErr == nil {
						writeMediaVariantResponse(w, r, variant)
						return
					}
				}
			}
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

		// Set deterministic weak ETag before http.ServeContent so If-None-Match yields 304
		// with the matching weak ETag on both GET and HEAD requests.
		lmStr := ""
		if !modTime.IsZero() && !modTime.Equal(time.Unix(0, 0).UTC()) {
			lmStr = modTime.Format(http.TimeFormat)
		}
		seed := fmt.Sprintf("%s:%d:%s", cleaned, info.Size(), lmStr)
		w.Header().Set("ETag", apperr.ComputeWeakETag([]byte(seed)))

		http.ServeContent(w, r, info.Name(), modTime, f)
	})

	return middleware.StaticImagesMiddleware(staticImagesParityMiddleware(serveFile))
}

// staticImagesParityMiddleware runs beneath middleware.StaticImagesMiddleware:
//   - Rejects raw or percent-encoded dotfiles, parent-directory traversal (..), and NUL bytes.
//   - Converts any strong ETag ("...") into a weak Express-style ETag (W/"...") on 2xx/304.
//   - Adds "; charset=utf-8" to application/json and application/javascript responses on 2xx/304.
func staticImagesParityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requestHasForbiddenStaticSegment(r) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		pw := &parityResponseWriter{ResponseWriter: w}
		next.ServeHTTP(pw, r)
	})
}

type parityResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *parityResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	if (code >= 200 && code < 300) || code == http.StatusNotModified {
		ensureWeakETag(w.Header())
		ensureUTF8CharsetForScriptOrJSON(w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *parityResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *parityResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *parityResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func ensureWeakETag(h http.Header) {
	etag := h.Get("ETag")
	if etag != "" && !strings.HasPrefix(etag, "W/") {
		h.Set("ETag", "W/"+etag)
	}
}

func ensureUTF8CharsetForScriptOrJSON(h http.Header) {
	ct := h.Get("Content-Type")
	if ct == "application/json" || ct == "application/javascript" {
		h.Set("Content-Type", ct+"; charset=utf-8")
	}
}

func requestHasForbiddenStaticSegment(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.URL != nil {
		if r.URL.RawPath != "" && hasForbiddenStaticSegment(r.URL.RawPath) {
			return true
		}
		if hasForbiddenStaticSegment(r.URL.Path) {
			return true
		}
	}
	if origPath, ok := middleware.OriginalPathFromContext(r.Context()); ok && origPath != "" {
		if hasForbiddenStaticSegment(origPath) {
			return true
		}
	}
	return false
}

func decodePercentLossy(input string) string {
	out := make([]byte, 0, len(input))
	for i := 0; i < len(input); {
		if input[i] == '%' && i+2 < len(input) {
			if hi, okHi := hexVal(input[i+1]); okHi {
				if lo, okLo := hexVal(input[i+2]); okLo {
					out = append(out, (hi<<4)|lo)
					i += 3
					continue
				}
			}
		}
		out = append(out, input[i])
		i++
	}
	return strings.ToValidUTF8(string(out), "\uFFFD")
}

func hexVal(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func hasForbiddenStaticSegment(rawPath string) bool {
	decoded := decodePercentLossy(rawPath)
	if strings.IndexByte(decoded, 0) >= 0 {
		return true
	}
	for _, seg := range strings.FieldsFunc(decoded, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		if seg == ".." || (len(seg) > 1 && seg[0] == '.') {
			return true
		}
	}
	return false
}
