package systemupload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/media"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	s3pkg "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/s3"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const mediaFetchTimeout = 10 * time.Second

// RegisterMediaRoutes registers the SSRF-hardened first-party image optimizer endpoint:
//   - GET /api/media/image?url=<encoded_url>&w=<width>&q=<quality>
//
// Mount on download_routes (uncompressed, no JSON body limit) so binary image bytes
// are served directly without gzip/brotli recompression.
func RegisterMediaRoutes(mux *http.ServeMux, st *state.AppState) {
	fallbackCache := media.NewVariantCache()
	fallbackHTTP := media.NewSafePublicHTTPClient()
	mux.HandleFunc("GET /api/media/image", func(w http.ResponseWriter, r *http.Request) {
		serveMediaImage(w, r, st, fallbackCache, fallbackHTTP)
	})
}

func resolveMediaCache(st *state.AppState, fallback *media.VariantCache) *media.VariantCache {
	if st != nil && st.MediaCache != nil {
		return st.MediaCache
	}
	return fallback
}

func resolveMediaHTTPClient(st *state.AppState, fallback *http.Client) *http.Client {
	if st != nil && st.MediaHTTPClient != nil {
		return st.MediaHTTPClient
	}
	return fallback
}

func writeMediaVariantResponse(w http.ResponseWriter, r *http.Request, v media.CachedVariant) {
	h := w.Header()
	h.Set("Cache-Control", media.CacheControlImmutable)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Vary", "Accept")
	h.Set("ETag", v.ETag)

	if inm := strings.Join(r.Header.Values("If-None-Match"), ", "); inm != "" && middleware.WeakETagMatches(inm, v.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	h.Set("Content-Type", v.ContentType)
	h.Set("Content-Length", strconv.Itoa(len(v.Data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(v.Data)
	}
}

func readSafeLocalImage(imagesDir, relPath string) ([]byte, os.FileInfo, int, error) {
	if imagesDir == "" {
		return nil, nil, http.StatusNotFound, os.ErrNotExist
	}
	absRoot, err := filepath.Abs(imagesDir)
	if err != nil {
		return nil, nil, http.StatusNotFound, err
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(relPath, "/"))
	relFS := strings.TrimPrefix(cleaned, "/")
	if relFS == "" {
		return nil, nil, http.StatusNotFound, os.ErrNotExist
	}
	fullPath := filepath.Join(absRoot, filepath.FromSlash(relFS))
	absTarget, err := filepath.Abs(fullPath)
	if err != nil {
		return nil, nil, http.StatusNotFound, err
	}
	relCheck, err := filepath.Rel(absRoot, absTarget)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return nil, nil, http.StatusNotFound, os.ErrNotExist
	}
	info, err := os.Stat(absTarget)
	if err != nil || info.IsDir() {
		return nil, nil, http.StatusNotFound, os.ErrNotExist
	}
	if info.Size() > media.MaxSourceBytes {
		return nil, info, http.StatusRequestEntityTooLarge, media.ErrImageTooLarge
	}
	data, err := os.ReadFile(absTarget)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, http.StatusNotFound, err
		}
		return nil, nil, http.StatusInternalServerError, err
	}
	return data, info, http.StatusOK, nil
}

func statSafeLocalImage(imagesDir, relPath string) (string, os.FileInfo, bool) {
	if imagesDir == "" {
		return "", nil, false
	}
	absRoot, err := filepath.Abs(imagesDir)
	if err != nil {
		return "", nil, false
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(relPath, "/"))
	relFS := strings.TrimPrefix(cleaned, "/")
	if relFS == "" {
		return "", nil, false
	}
	fullPath := filepath.Join(absRoot, filepath.FromSlash(relFS))
	absTarget, err := filepath.Abs(fullPath)
	if err != nil {
		return "", nil, false
	}
	relCheck, err := filepath.Rel(absRoot, absTarget)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", nil, false
	}
	info, err := os.Stat(absTarget)
	if err != nil || info.IsDir() {
		return "", nil, false
	}
	return absTarget, info, true
}

func serveMediaImage(
	w http.ResponseWriter,
	r *http.Request,
	st *state.AppState,
	fallbackCache *media.VariantCache,
	fallbackHTTP *http.Client,
) {
	if st == nil {
		apperr.Internal("Application state unavailable").WriteResponse(w)
		return
	}

	q := r.URL.Query()
	rawURL := strings.TrimSpace(q.Get("url"))
	resolved, errStatus, errMsg := media.ValidateAndResolveMediaURL(rawURL, st.Config)
	if errStatus != 0 {
		apperr.StatusMessage(errStatus, errMsg).WriteResponse(w)
		return
	}

	targetW, wProvided, wValid := media.ParseWidthParam(q.Get("w"))
	if wProvided && !wValid {
		apperr.BadRequest("Invalid width parameter").WriteResponse(w)
		return
	}
	if !wProvided {
		// Cap unparameterized proxy requests to the largest safe bucket (never upscales smaller images).
		targetW = media.MaxWidthBucket
	}
	quality := media.ParseQualityParam(q.Get("q"))
	acceptWebP := media.AcceptsWebP(r.Header.Get("Accept"))

	cache := resolveMediaCache(st, fallbackCache)
	ctx := r.Context()

	var (
		cacheKey    string
		localTarget string
		localInfo   os.FileInfo
	)

	if resolved.Kind == media.SourceLocalImage {
		var ok bool
		localTarget, localInfo, ok = statSafeLocalImage(st.ImagesDir, resolved.LocalRelPath)
		if !ok {
			apperr.StatusMessage(http.StatusNotFound, "Image not found").WriteResponse(w)
			return
		}
		cacheKey = fmt.Sprintf(
			"media-local:%s:%d:%d|w=%d|q=%d|webp=%t",
			resolved.LocalRelPath,
			localInfo.Size(),
			localInfo.ModTime().UTC().UnixNano(),
			targetW,
			quality,
			acceptWebP,
		)
	} else {
		cacheKey = fmt.Sprintf(
			"media-s3:%s|w=%d|q=%d|webp=%t",
			resolved.CanonicalURL,
			targetW,
			quality,
			acceptWebP,
		)
	}

	if cached, hit := cache.Get(ctx, st.Redis, cacheKey); hit {
		writeMediaVariantResponse(w, r, cached)
		return
	}

	var srcBytes []byte
	switch resolved.Kind {
	case media.SourceLocalImage:
		if localInfo.Size() > media.MaxSourceBytes {
			apperr.PayloadTooLarge("Source image exceeds maximum size").WriteResponse(w)
			return
		}
		var readErr error
		srcBytes, readErr = os.ReadFile(localTarget)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				apperr.StatusMessage(http.StatusNotFound, "Image not found").WriteResponse(w)
				return
			}
			apperr.Internal("Failed to read local image").WriteResponse(w)
			return
		}

	case media.SourceS3Object:
		fetchCtx, cancel := context.WithTimeout(ctx, mediaFetchTimeout)
		defer cancel()

		if st.S3 != nil {
			stream, s3Err := st.S3.GetObjectStream(fetchCtx, resolved.S3Bucket, resolved.S3Key)
			if s3Err != nil {
				if errors.Is(s3Err, s3pkg.ErrNotFound) {
					apperr.StatusMessage(http.StatusNotFound, "Image not found").WriteResponse(w)
					return
				}
				slog.Warn("Failed to fetch media object from S3", "bucket", resolved.S3Bucket, "key", resolved.S3Key, "error", s3Err)
				apperr.StatusMessage(http.StatusBadGateway, "Unable to fetch media image").WriteResponse(w)
				return
			}
			raw, readErr := io.ReadAll(io.LimitReader(stream.Body, media.MaxSourceBytes+1))
			_ = stream.Body.Close()
			if readErr != nil {
				apperr.StatusMessage(http.StatusBadGateway, "Unable to read media image").WriteResponse(w)
				return
			}
			if len(raw) > media.MaxSourceBytes {
				apperr.PayloadTooLarge("Source image exceeds maximum size").WriteResponse(w)
				return
			}
			srcBytes = raw
		} else {
			client := resolveMediaHTTPClient(st, fallbackHTTP)
			raw, fetchErr := media.FetchPublicMedia(fetchCtx, client, resolved.CanonicalURL)
			if fetchErr != nil {
				if errors.Is(fetchErr, media.ErrRemoteNotFound) {
					apperr.StatusMessage(http.StatusNotFound, "Image not found").WriteResponse(w)
					return
				}
				if errors.Is(fetchErr, media.ErrImageTooLarge) {
					apperr.PayloadTooLarge("Source image exceeds maximum size").WriteResponse(w)
					return
				}
				slog.Warn("Failed to fetch public media object", "url", resolved.CanonicalURL, "error", fetchErr)
				apperr.StatusMessage(http.StatusBadGateway, "Unable to fetch media image").WriteResponse(w)
				return
			}
			srcBytes = raw
		}
	}

	transformed, tErr := media.TransformImage(srcBytes, targetW, quality, acceptWebP)
	if tErr != nil {
		if errors.Is(tErr, media.ErrImageTooLarge) {
			apperr.PayloadTooLarge("Source image exceeds maximum dimensions").WriteResponse(w)
			return
		}
		if errors.Is(tErr, media.ErrUnsupportedImage) {
			apperr.StatusMessage(http.StatusUnsupportedMediaType, "Unsupported image format").WriteResponse(w)
			return
		}
		apperr.Internal("Failed to transform image").WriteResponse(w)
		return
	}

	variant := media.CachedVariant{
		Data:        transformed.Data,
		ContentType: transformed.ContentType,
		ETag:        transformed.ETag,
	}
	cache.Set(ctx, st.Redis, cacheKey, variant)
	writeMediaVariantResponse(w, r, variant)
}
