// Package systemupload implements system endpoints (GET /health, ALL /api/About*),
// multipart image upload (POST /api/Upload/Images with optional SeaweedFS S3 backend
// and local disk fallback), and static /images/* file serving with express.static parity.
//
// Port of rust/app/src/units/util/handlers/system_upload.rs.
package systemupload

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/media"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	s3pkg "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/s3"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

const (
	// minDecimalUptimeSecs is the sub-millisecond uptime threshold below which JSON float
	// serializers (notably Rust serde_json/ryu) may switch to scientific notation (e.g. 1e-5),
	// which would not match plain decimal replay normalizers ([0-9]+(\.[0-9]+)?).
	minDecimalUptimeSecs = 0.0001

	// MaxBlogImageUploadBytes is the maximum blog/CV/avatar image upload size when backed by S3 (20 MB).
	MaxBlogImageUploadBytes = 20 * 1024 * 1024

	// defaultFallbackPort matches config.AppConfig's default PORT when cfg is nil.
	defaultFallbackPort uint16 = 3001

	// s3CleanupTimeout bounds best-effort rollback DeleteObject calls when a multipart upload fails.
	s3CleanupTimeout = 10 * time.Second

	// uploadChunkBytes is the streaming read/write buffer size for multipart uploads.
	uploadChunkBytes = 32 * 1024

	// readinessTimeout bounds dependency ping checks in GET /health/ready.
	readinessTimeout = 2 * time.Second

	// mobileReleaseS3Key locates the Android release manifest inside S3_BUCKET.
	mobileReleaseS3Key = "releases/android/latest.json"

	// mobileReleaseFetchTimeout bounds S3 reads for GET /api/mobile-app/release.
	mobileReleaseFetchTimeout = 3 * time.Second

	// maxMobileReleaseBytes bounds Android release manifest JSON payloads read from S3.
	maxMobileReleaseBytes = 64 * 1024

	// mobileReleaseCacheControl matches S3 public cache semantics with SWR fallback.
	mobileReleaseCacheControl = "public, max-age=300, stale-while-revalidate=3600"
)

type healthResponse struct {
	Status string  `json:"status"`
	Uptime float64 `json:"uptime"`
}

type readyResponse struct {
	Status   string `json:"status"`
	Postgres string `json:"postgres"`
	Redis    string `json:"redis"`
}

type aboutResponse struct {
	Status    string `json:"status"`
	Name      string `json:"name"`
	Timestamp string `json:"timestamp"`
}

type uploadSuccessResponse struct {
	Message  string `json:"message"`
	FilePath string `json:"filePath"`
}

type uploadWriteError struct {
	isIO bool
	err  error
}

// SniffOrFallbackContentType sniffs common image magic bytes, falling back to the declared
// MIME type (when non-empty, containing '/', and not application/octet-stream) or filename extension.
// Mirrors rust/app/src/units/util/handlers/system_upload.rs::sniff_or_fallback_content_type.
func SniffOrFallbackContentType(data []byte, declared, filename string) string {
	if bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}) {
		return "image/jpeg"
	}
	if bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}) {
		return "image/png"
	}
	if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
		return "image/gif"
	}
	if len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) &&
		(bytes.Equal(data[8:12], []byte("avif")) || bytes.Equal(data[8:12], []byte("avis"))) {
		return "image/avif"
	}

	if declared != "" {
		base, _, _ := strings.Cut(declared, ";")
		base = strings.TrimSpace(base)
		if base != "" && strings.ContainsRune(base, '/') && !strings.EqualFold(base, "application/octet-stream") {
			return asciiLower(base)
		}
	}

	var ext string
	if idx := strings.LastIndexByte(filename, '.'); idx >= 0 {
		ext = asciiLower(filename[idx+1:])
	}
	switch ext {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	case "avif":
		return "image/avif"
	case "svg":
		return "image/svg+xml"
	case "txt":
		return "text/plain"
	default:
		return "application/octet-stream"
	}
}

// RegisterJSONRoutes registers logged JSON system endpoints on mux:
//   - GET /health (Go 1.22+ ServeMux also dispatches HEAD /health)
//   - /api/about (all methods)
//   - /api/about/{rest...} (all methods; empty rest returns Express 404 HTML for Axum {*rest} parity)
//
// Callers composing the application router wrap the JSON mux with CompressionMiddleware,
// BodyLimitMiddleware(middleware.JSONBodyLimitBytes), RequestDecompressionMiddleware,
// and MorganCombinedMiddleware (matching rust/app/src/units/util.rs).
func RegisterJSONRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		healthCheck(w, r, st)
	})
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, r *http.Request) {
		readyCheck(w, r, st)
	})
	mux.HandleFunc("GET /api/mobile-app/release", func(w http.ResponseWriter, r *http.Request) {
		mobileAppRelease(w, r, st)
	})
	mux.HandleFunc("/api/about", aboutIndex)
	mux.HandleFunc("/api/about/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		// Axum 0.8 `{*rest}` matches only non-empty tails so `/api/About//` (normalized to `/api/about/`)
		// falls through to Express 404 HTML instead of matching.
		if r.PathValue("rest") == "" {
			middleware.ExpressNotFoundHandler(w, r)
			return
		}
		aboutIndex(w, r)
	})
}

// JSONRoutes returns a new *http.ServeMux with all system JSON routes registered.
func JSONRoutes(st *state.AppState) *http.ServeMux {
	mux := http.NewServeMux()
	RegisterJSONRoutes(mux, st)
	return mux
}

// RegisterUploadRoutes registers the public multipart upload endpoint on mux:
//   - POST /api/upload/images
//
// Callers composing the application router mount upload routes without BodyLimitMiddleware
// (matching Axum DefaultBodyLimit::disable()) and inside MorganCombinedMiddleware.
func RegisterUploadRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("POST /api/upload/images", func(w http.ResponseWriter, r *http.Request) {
		if appErr := uploadImage(w, r, st); appErr != nil {
			appErr.WriteResponse(w)
		}
	})
}

// UploadRoutes returns a new *http.ServeMux with the system upload route registered.
func UploadRoutes(st *state.AppState) *http.ServeMux {
	mux := http.NewServeMux()
	RegisterUploadRoutes(mux, st)
	return mux
}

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

func healthCheck(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	var rawSecs float64
	if st != nil && !st.StartTime.IsZero() {
		rawSecs = time.Since(st.StartTime).Seconds()
	}
	writeExpressJSONForRequest(w, r, http.StatusOK, healthResponse{
		Status: "ok",
		Uptime: formatUptimeSecs(rawSecs),
	})
}

func readyCheck(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)

	parentCtx := context.Background()
	if r != nil && r.Context() != nil {
		parentCtx = r.Context()
	}

	pgStatus := "disabled"
	if st != nil && st.DB != nil {
		pgCtx, cancelPG := context.WithTimeout(parentCtx, readinessTimeout)
		err := st.DB.Ping(pgCtx)
		cancelPG()
		if err != nil {
			pgStatus = "error"
		} else {
			pgStatus = "ok"
		}
	}

	redisStatus := "disabled"
	if st != nil && st.Redis != nil {
		redisCtx, cancelRedis := context.WithTimeout(parentCtx, readinessTimeout)
		err := st.Redis.Ping(redisCtx)
		cancelRedis()
		if err != nil {
			redisStatus = "error"
		} else {
			redisStatus = "ok"
		}
	}

	statusCode := http.StatusOK
	overall := "ok"
	if pgStatus == "error" || redisStatus == "error" {
		statusCode = http.StatusServiceUnavailable
		overall = "degraded"
	}

	writeExpressJSONForRequest(w, r, statusCode, readyResponse{
		Status:   overall,
		Postgres: pgStatus,
		Redis:    redisStatus,
	})
}

func formatUptimeSecs(rawSecs float64) float64 {
	if math.IsNaN(rawSecs) || math.IsInf(rawSecs, 0) || rawSecs < minDecimalUptimeSecs {
		return 0.0
	}
	return rawSecs
}

func aboutIndex(w http.ResponseWriter, r *http.Request) {
	writeExpressJSONForRequest(w, r, http.StatusOK, aboutResponse{
		Status:    "ok",
		Name:      "CNC Blog Backend API",
		Timestamp: utilrs.FormatJSISO(time.Now()),
	})
}

// writeExpressJSONForRequest matches apperr.WriteExpressJSON and additionally strips the response
// body while keeping Content-Type, ETag, and Content-Length on HEAD requests (matching Axum/Express
// even when called through httptest.ResponseRecorder without net/http.Server).
func writeExpressJSONForRequest(w http.ResponseWriter, r *http.Request, status int, payload any) {
	if r == nil || r.Method != http.MethodHead {
		apperr.WriteExpressJSON(w, status, payload)
		return
	}
	body, err := apperr.MarshalJSONNoEscape(payload)
	if err != nil {
		msgBytes, _ := apperr.MarshalJSONNoEscape(err.Error())
		if len(msgBytes) == 0 {
			msgBytes = []byte(`"internal"`)
		}
		fallback := []byte(fmt.Sprintf(`{"title":"Not Found","message":%s}`, string(msgBytes)))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("ETag", apperr.ComputeWeakETag(fallback))
		w.Header().Set("Content-Length", strconv.Itoa(len(fallback)))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", apperr.ComputeWeakETag(body))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
}

func writeExpressJSONBytesForRequest(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	if r == nil || r.Method != http.MethodHead {
		apperr.WriteExpressJSONBytes(w, status, body)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", apperr.ComputeWeakETag(body))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
}

func mobileAppRelease(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st == nil {
		apperr.Internal("Application state unavailable").WriteResponse(w)
		return
	}
	ctx := r.Context()

	if cached, ok := redisclient.GetString(ctx, st.Redis, redisclient.KeyMobileReleaseAndroid); ok {
		b := []byte(cached)
		if bytes.HasPrefix(b, []byte("{")) && json.Valid(b) {
			apperr.SetCacheControl(w, mobileReleaseCacheControl)
			writeExpressJSONBytesForRequest(w, r, http.StatusOK, b)
			return
		}
	}

	if st.S3 == nil {
		apperr.StatusMessage(http.StatusNotFound, "Mobile release manifest not available").WriteResponse(w)
		return
	}

	fetchCtx, cancel := context.WithTimeout(ctx, mobileReleaseFetchTimeout)
	defer cancel()
	stream, err := st.S3.GetObjectStream(fetchCtx, st.S3.BlogBucket(), mobileReleaseS3Key)
	if err != nil {
		if errors.Is(err, s3pkg.ErrNotFound) {
			apperr.StatusMessage(http.StatusNotFound, "Mobile release manifest not found").WriteResponse(w)
			return
		}
		slog.Warn("Failed to fetch mobile release manifest from S3", "key", mobileReleaseS3Key, "error", err)
		apperr.StatusMessage(http.StatusBadGateway, "Unable to load mobile release manifest").WriteResponse(w)
		return
	}
	defer stream.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(stream.Body, maxMobileReleaseBytes+1))
	if readErr != nil || len(raw) == 0 || len(raw) > maxMobileReleaseBytes {
		apperr.StatusMessage(http.StatusBadGateway, "Invalid mobile release manifest").WriteResponse(w)
		return
	}

	var compacted bytes.Buffer
	if err := json.Compact(&compacted, raw); err != nil || !bytes.HasPrefix(compacted.Bytes(), []byte("{")) {
		apperr.StatusMessage(http.StatusBadGateway, "Invalid mobile release manifest").WriteResponse(w)
		return
	}

	redisclient.SetString(ctx, st.Redis, redisclient.KeyMobileReleaseAndroid, compacted.String(), redisclient.TTLMobileRelease)
	apperr.SetCacheControl(w, mobileReleaseCacheControl)
	writeExpressJSONBytesForRequest(w, r, http.StatusOK, compacted.Bytes())
}

// uploadImage handles POST /api/Upload/Images (public): uploads multipart "file" part to S3
// (blog/images/{now_ms}-{original_name}) when st.S3 is configured (20 MB cap -> 413), or
// streams it to local st.ImagesDir (parity with Express multer upload.single("file")).
func uploadImage(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	if st == nil {
		return apperr.Internal("Application state unavailable")
	}
	if !redisclient.EnforceRateLimit(w, r, st.Redis, "upload_image:ip", redisclient.ClientIP(r), 30, 10*time.Minute) {
		return nil
	}

	mr, err := r.MultipartReader()
	if err != nil {
		return apperr.StatusMessage(http.StatusBadRequest, "No file uploaded")
	}

	if st.S3 != nil {
		var uploadedKey string
		var formPurpose string
		cleanupS3 := func() {
			if uploadedKey == "" {
				return
			}
			key := uploadedKey
			uploadedKey = ""
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), s3CleanupTimeout)
			defer cancel()
			_ = st.S3.DeleteObject(cleanupCtx, st.S3.BlogBucket(), key)
		}

		for {
			part, nextErr := mr.NextRawPart()
			if nextErr == io.EOF {
				break
			}
			if nextErr != nil {
				cleanupS3()
				return multipartReadError(nextErr)
			}

			fieldName, rawFileName, hasFileName := parsePartDisposition(part)
			if fieldName == "" || !hasFileName {
				if isAvatarFieldName(fieldName) {
					if val, rErr := io.ReadAll(io.LimitReader(part, 64)); rErr == nil {
						if isAvatarFieldValue(fieldName, string(val)) {
							formPurpose = "avatar"
						}
					}
				}
				_ = part.Close()
				continue
			}

			originalName := sanitizeBasename(rawFileName)
			if originalName == "" {
				_ = part.Close()
				continue
			}

			if fieldName != "file" || uploadedKey != "" {
				_ = part.Close()
				cleanupS3()
				return apperr.Internal("Unexpected field")
			}

			declaredCT := part.Header.Get("Content-Type")
			data, appErr := readBoundedPart(part, MaxBlogImageUploadBytes)
			_ = part.Close()
			if appErr != nil {
				return appErr
			}

			contentType := SniffOrFallbackContentType(data, declaredCT, originalName)
			if isAvatarUpload(r, originalName, formPurpose) {
				if capped, cappedCT, cappedExt, resized := media.CapAvatarUpload(data, media.MaxAvatarUploadDimension); resized {
					data = capped
					contentType = cappedCT
					originalName = replaceFilenameExt(originalName, cappedExt)
				}
			}
			nowMs := time.Now().UnixMilli()
			key := fmt.Sprintf("blog/images/%d-%s", nowMs, originalName)

			if putErr := st.S3.PutObjectWithCacheControl(r.Context(), st.S3.BlogBucket(), key, data, contentType, s3pkg.CacheControlImmutable); putErr != nil {
				return apperr.Internal(putErr.Error())
			}

			uploadedKey = key
		}

		if uploadedKey == "" {
			return apperr.StatusMessage(http.StatusBadRequest, "No file uploaded")
		}

		apperr.WriteExpressJSON(w, http.StatusOK, uploadSuccessResponse{
			Message:  "Upload success",
			FilePath: st.S3.PublicBlogURL(uploadedKey),
		})
		return nil
	}

	var savedFilename string
	var savedPath string
	var formPurpose string
	cleanupLocal := func() {
		if savedPath == "" {
			return
		}
		p := savedPath
		savedPath = ""
		_ = os.Remove(p)
	}

	for {
		part, nextErr := mr.NextRawPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			cleanupLocal()
			return multipartReadError(nextErr)
		}

		fieldName, rawFileName, hasFileName := parsePartDisposition(part)
		if fieldName == "" || !hasFileName {
			// Non-file text field: capture optional avatar hint and drain (matching Multer upload.single("file")).
			if isAvatarFieldName(fieldName) {
				if val, rErr := io.ReadAll(io.LimitReader(part, 64)); rErr == nil {
					if isAvatarFieldValue(fieldName, string(val)) {
						formPurpose = "avatar"
					}
				}
			}
			_ = part.Close()
			continue
		}

		originalName := sanitizeBasename(rawFileName)
		if originalName == "" {
			// Parity with multer/lib/make-middleware.js:116 (`if (!filename) return fileStream.resume()`).
			_ = part.Close()
			continue
		}

		// Parity with upload.single("file") (multer/index.js:39-43):
		// reject unexpected field names or >1 file and unlink any already-written file.
		if fieldName != "file" || savedFilename != "" {
			_ = part.Close()
			cleanupLocal()
			return apperr.Internal("Unexpected field")
		}

		if mkErr := os.MkdirAll(st.ImagesDir, 0o755); mkErr != nil {
			_ = part.Close()
			return apperr.Internal(mkErr.Error())
		}

		nowMs := time.Now().UnixMilli()
		if isAvatarUpload(r, originalName, formPurpose) {
			data, appErr := readBoundedPart(part, MaxBlogImageUploadBytes)
			_ = part.Close()
			if appErr != nil {
				return appErr
			}
			if capped, _, cappedExt, resized := media.CapAvatarUpload(data, media.MaxAvatarUploadDimension); resized {
				data = capped
				originalName = replaceFilenameExt(originalName, cappedExt)
			}
			filename := fmt.Sprintf("%d-%s", nowMs, originalName)
			destPath := filepath.Join(st.ImagesDir, filename)
			if wErr := os.WriteFile(destPath, data, 0o644); wErr != nil {
				_ = os.Remove(destPath)
				return apperr.Internal(wErr.Error())
			}
			savedFilename = filename
			savedPath = destPath
			continue
		}

		filename := fmt.Sprintf("%d-%s", nowMs, originalName)
		destPath := filepath.Join(st.ImagesDir, filename)

		writeErr := streamPartToFile(part, destPath)
		_ = part.Close()
		if writeErr != nil {
			_ = os.Remove(destPath)
			if writeErr.isIO {
				return apperr.Internal(writeErr.err.Error())
			}
			return multipartReadError(writeErr.err)
		}

		savedFilename = filename
		savedPath = destPath
	}

	if savedFilename == "" {
		return apperr.StatusMessage(http.StatusBadRequest, "No file uploaded")
	}

	baseURL := ResolveBaseURL(r, st.Config)
	filePath := fmt.Sprintf("%s/images/%s", baseURL, savedFilename)

	apperr.WriteExpressJSON(w, http.StatusOK, uploadSuccessResponse{
		Message:  "Upload success",
		FilePath: filePath,
	})
	return nil
}

// parsePartDisposition extracts raw "name" and "filename" parameters from Content-Disposition
// without invoking multipart.Part.FileName()'s filepath.Base (which would turn "foo/bar/" into
// "bar" instead of "" as required for busboy@1.6.0 basename parity).
func parsePartDisposition(part *multipart.Part) (fieldName, rawFileName string, hasFileName bool) {
	v := part.Header.Get("Content-Disposition")
	if v == "" {
		return "", "", false
	}
	_, params, err := mime.ParseMediaType(v)
	if err != nil {
		return "", "", false
	}
	fieldName = params["name"]
	rawFileName, hasFileName = params["filename"]
	return fieldName, rawFileName, hasFileName
}

func readBoundedPart(r io.Reader, limit int) ([]byte, *apperr.AppError) {
	var buf bytes.Buffer
	chunk := make([]byte, uploadChunkBytes)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			if buf.Len()+n > limit {
				return nil, apperr.PayloadTooLarge("Uploaded image exceeds 20 MB limit")
			}
			_, _ = buf.Write(chunk[:n])
		}
		if err == io.EOF {
			return buf.Bytes(), nil
		}
		if err != nil {
			return nil, multipartReadError(err)
		}
	}
}

func streamPartToFile(r io.Reader, destPath string) *uploadWriteError {
	file, err := os.Create(destPath)
	if err != nil {
		return &uploadWriteError{isIO: true, err: err}
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()

	writer := bufio.NewWriterSize(file, uploadChunkBytes)
	chunk := make([]byte, uploadChunkBytes)
	for {
		n, readErr := r.Read(chunk)
		if n > 0 {
			if _, wErr := writer.Write(chunk[:n]); wErr != nil {
				return &uploadWriteError{isIO: true, err: wErr}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return &uploadWriteError{isIO: false, err: readErr}
		}
	}
	if err := writer.Flush(); err != nil {
		return &uploadWriteError{isIO: true, err: err}
	}
	closed = true
	if err := file.Close(); err != nil {
		return &uploadWriteError{isIO: true, err: err}
	}
	return nil
}

func multipartReadError(err error) *apperr.AppError {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return apperr.StatusMessage(http.StatusRequestEntityTooLarge, "length limit exceeded")
	}
	return apperr.StatusMessage(http.StatusBadRequest, err.Error())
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

// sanitizeBasename matches busboy@1.6.0 basename() (node_modules/busboy/lib/utils.js:479-491):
// strips everything up to the last '/' or '\' and rejects empty, ".", "..", or NUL-containing names.
func sanitizeBasename(raw string) string {
	trimmed := raw
	if idx := strings.LastIndexAny(raw, `/\`); idx >= 0 {
		trimmed = raw[idx+1:]
	}
	if trimmed == "" || trimmed == "." || trimmed == ".." || strings.IndexByte(trimmed, 0) >= 0 {
		return ""
	}
	return trimmed
}

// ResolveBaseURL resolves the public backend base URL with parity to UploadController.js:7-10
// and rust/app/src/units/util/handlers/system_upload.rs::resolve_base_url:
// `process.env.BACKEND_URL || "${req.protocol}://${req.get("host")}"`, trimmed of JS whitespace
// with all trailing '/' characters stripped.
//
// Express leaves `trust proxy = false`, so X-Forwarded-Proto is intentionally ignored.
// Checks Host header first, then r.Host (net/http.Server promotes Host to r.Host), then r.URL.Host,
// and finally localhost:<cfg.Port>.
func ResolveBaseURL(r *http.Request, cfg *config.AppConfig) string {
	defaultPort := defaultFallbackPort
	var raw string
	if cfg != nil {
		defaultPort = cfg.Port
		if cfg.BackendURL != nil && *cfg.BackendURL != "" {
			raw = *cfg.BackendURL
		}
	}

	if raw == "" {
		scheme := "http"
		var host string
		if r != nil {
			if r.URL != nil && r.URL.Scheme != "" {
				scheme = r.URL.Scheme
			}
			if h := r.Header.Get("Host"); h != "" {
				host = h
			} else if r.Host != "" {
				host = r.Host
			} else if r.URL != nil && r.URL.Host != "" {
				host = r.URL.Host
			}
		}
		if host == "" {
			host = fmt.Sprintf("localhost:%d", defaultPort)
		}
		raw = scheme + "://" + host
	}

	return strings.TrimRight(strings.TrimFunc(raw, utilrs.IsJSWhitespace), "/")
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

func isAvatarFieldName(name string) bool {
	return strings.EqualFold(name, "purpose") ||
		strings.EqualFold(name, "type") ||
		strings.EqualFold(name, "kind") ||
		strings.EqualFold(name, "isAvatar")
}

func isAvatarFieldValue(name, value string) bool {
	trimmed := strings.TrimSpace(value)
	if strings.EqualFold(name, "isAvatar") {
		return strings.EqualFold(trimmed, "true") || trimmed == "1"
	}
	return strings.EqualFold(trimmed, "avatar")
}

func isAvatarUpload(r *http.Request, originalName string, formPurpose string) bool {
	if r != nil && r.URL != nil {
		q := r.URL.Query()
		for _, key := range []string{"purpose", "type", "kind"} {
			if strings.EqualFold(strings.TrimSpace(q.Get(key)), "avatar") {
				return true
			}
		}
		if raw := strings.TrimSpace(q.Get("isAvatar")); strings.EqualFold(raw, "true") || raw == "1" {
			return true
		}
	}
	if strings.EqualFold(strings.TrimSpace(formPurpose), "avatar") {
		return true
	}
	return strings.Contains(asciiLower(originalName), "avatar")
}

func replaceFilenameExt(name, newExt string) string {
	if newExt == "" {
		return name
	}
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		return name[:dot+1] + newExt
	}
	return name + "." + newExt
}

func asciiLower(s string) string {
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
