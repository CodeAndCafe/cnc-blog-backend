package middleware

import (
	"fmt"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
)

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
