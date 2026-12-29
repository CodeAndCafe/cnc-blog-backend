// Package systemupload implements system endpoints (GET /health, ALL /api/About*),
// multipart image upload (POST /api/Upload/Images with optional SeaweedFS S3 backend
// and local disk fallback), and static /images/* file serving with express.static parity.
//
// Port of rust/app/src/units/util/handlers/system_upload.rs.
package systemupload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	s3pkg "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/s3"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
	"golang.org/x/sync/singleflight"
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

// RegisterJSONRoutes registers logged JSON system endpoints on mux:
//   - GET /health (Go 1.22+ ServeMux also dispatches HEAD /health)
//   - /api/about (all methods)
//   - /api/about/{rest...} (all methods; empty rest returns Express 404 HTML for Axum {*rest} parity)
//
// Callers composing the application router wrap the JSON mux with CompressionMiddleware,
// BodyLimitMiddleware(middleware.JSONBodyLimitBytes), RequestDecompressionMiddleware,
// and MorganCombinedMiddleware (matching rust/app/src/units/util.rs).
func RegisterJSONRoutes(mux *http.ServeMux, st *state.AppState) {
	var fallbackSF singleflight.Group
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		healthCheck(w, r, st)
	})
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, r *http.Request) {
		readyCheck(w, r, st)
	})
	mux.HandleFunc("GET /api/mobile-app/release", func(w http.ResponseWriter, r *http.Request) {
		mobileAppRelease(w, r, st, &fallbackSF)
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

func writeMobileReleasePayload(w http.ResponseWriter, r *http.Request, payload postcache.CachedPayload) {
	apperr.SetCacheControl(w, mobileReleaseCacheControl)
	middleware.WritePrecompressedJSON(
		w,
		r,
		http.StatusOK,
		payload.Body,
		payload.ETag,
		payload.GzipBytes,
		payload.BrotliBytes,
	)
}

func mobileAppRelease(w http.ResponseWriter, r *http.Request, st *state.AppState, fallbackSF *singleflight.Group) {
	if st == nil {
		apperr.Internal("Application state unavailable").WriteResponse(w)
		return
	}
	cache := st.PostCache
	if payload, ok := cache.GetMobileRelease(); ok {
		writeMobileReleasePayload(w, r, payload)
		return
	}

	load := func(sfCtx context.Context) (postcache.CachedPayload, *apperr.AppError) {
		if existing, ok := cache.GetMobileRelease(); ok {
			return existing, nil
		}

		if st.Redis != nil {
			if raw, ok := redisclient.GetBytesFast(sfCtx, st.Redis, redisclient.KeyMobileReleaseAndroid); ok {
				trimmed := bytes.TrimSpace(raw)
				if bytes.HasPrefix(trimmed, []byte("{")) && json.Valid(trimmed) {
					p := postcache.NewCachedPayload(trimmed, "")
					cache.PutMobileRelease(p)
					return p, nil
				}
			}
		}

		if st.S3 == nil {
			return postcache.CachedPayload{}, apperr.StatusMessage(http.StatusNotFound, "Mobile release manifest not available")
		}

		fetchCtx, cancel := context.WithTimeout(sfCtx, mobileReleaseFetchTimeout)
		defer cancel()
		stream, err := st.S3.GetObjectStream(fetchCtx, st.S3.BlogBucket(), mobileReleaseS3Key)
		if err != nil {
			if errors.Is(err, s3pkg.ErrNotFound) {
				return postcache.CachedPayload{}, apperr.StatusMessage(http.StatusNotFound, "Mobile release manifest not found")
			}
			slog.Warn("Failed to fetch mobile release manifest from S3", "key", mobileReleaseS3Key, "error", err)
			return postcache.CachedPayload{}, apperr.StatusMessage(http.StatusBadGateway, "Unable to load mobile release manifest")
		}
		defer stream.Body.Close()

		raw, readErr := io.ReadAll(io.LimitReader(stream.Body, maxMobileReleaseBytes+1))
		if readErr != nil || len(raw) == 0 || len(raw) > maxMobileReleaseBytes {
			return postcache.CachedPayload{}, apperr.StatusMessage(http.StatusBadGateway, "Invalid mobile release manifest")
		}

		var compacted bytes.Buffer
		if err := json.Compact(&compacted, raw); err != nil || !bytes.HasPrefix(compacted.Bytes(), []byte("{")) {
			return postcache.CachedPayload{}, apperr.StatusMessage(http.StatusBadGateway, "Invalid mobile release manifest")
		}

		body := append([]byte(nil), compacted.Bytes()...)
		p := postcache.NewCachedPayload(body, "")
		cache.PutMobileRelease(p)
		if st.Redis != nil {
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyMobileReleaseAndroid, body, redisclient.TTLMobileRelease)
		}
		return p, nil
	}

	ctx := r.Context()
	var (
		payload postcache.CachedPayload
		appErr  *apperr.AppError
	)
	if cache != nil {
		payload, appErr = cache.DoMobileRelease(ctx, load)
	} else if fallbackSF != nil {
		v, err, _ := fallbackSF.Do("android", func() (any, error) {
			sfCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mobileReleaseFetchTimeout+time.Second)
			defer cancel()
			p, aErr := load(sfCtx)
			if aErr != nil {
				return postcache.CachedPayload{}, aErr
			}
			return p, nil
		})
		if err != nil {
			if aErr, ok := err.(*apperr.AppError); ok {
				appErr = aErr
			} else {
				appErr = apperr.Internal(err.Error())
			}
		} else if v != nil {
			payload = v.(postcache.CachedPayload)
		}
	} else {
		payload, appErr = load(ctx)
	}
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	writeMobileReleasePayload(w, r, payload)
}
