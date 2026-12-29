package systemupload

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/media"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	s3pkg "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/s3"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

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
			if isAvatarUpload(r, originalName, formPurpose) {
				data, appErr := readBoundedPart(part, MaxBlogImageUploadBytes)
				_ = part.Close()
				if appErr != nil {
					return appErr
				}
				contentType := SniffOrFallbackContentType(data, declaredCT, originalName)
				if capped, cappedCT, cappedExt, resized := media.CapAvatarUpload(data, media.MaxAvatarUploadDimension); resized {
					data = capped
					contentType = cappedCT
					originalName = replaceFilenameExt(originalName, cappedExt)
				}
				nowMs := time.Now().UnixMilli()
				key := fmt.Sprintf("blog/images/%d-%s", nowMs, originalName)

				if putErr := st.S3.PutObjectWithCacheControl(r.Context(), st.S3.BlogBucket(), key, data, contentType, s3pkg.CacheControlImmutable); putErr != nil {
					return apperr.Internal(putErr.Error())
				}
				uploadedKey = key
				continue
			}

			tmpFile, sniffHead, size, streamErr := streamBoundedPartToTempFile(part, MaxBlogImageUploadBytes)
			_ = part.Close()
			if streamErr != nil {
				return streamErr
			}
			tmpPath := tmpFile.Name()
			contentType := SniffOrFallbackContentType(sniffHead, declaredCT, originalName)
			nowMs := time.Now().UnixMilli()
			key := fmt.Sprintf("blog/images/%d-%s", nowMs, originalName)

			putErr := st.S3.PutObjectReaderWithCacheControl(r.Context(), st.S3.BlogBucket(), key, tmpFile, size, contentType, s3pkg.CacheControlImmutable)
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			if putErr != nil {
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

func streamBoundedPartToTempFile(r io.Reader, limit int64) (*os.File, []byte, int64, *apperr.AppError) {
	tmpFile, err := os.CreateTemp("", "cnc-blog-upload-*")
	if err != nil {
		return nil, nil, 0, apperr.Internal(err.Error())
	}
	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	writer := bufio.NewWriterSize(tmpFile, uploadChunkBytes)
	chunk := make([]byte, uploadChunkBytes)
	sniff := make([]byte, 0, 512)
	var total int64

	for {
		n, readErr := r.Read(chunk)
		if n > 0 {
			if total+int64(n) > limit {
				cleanup()
				return nil, nil, 0, apperr.PayloadTooLarge("Uploaded image exceeds 20 MB limit")
			}
			if len(sniff) < 512 {
				need := 512 - len(sniff)
				if n < need {
					need = n
				}
				sniff = append(sniff, chunk[:need]...)
			}
			if _, wErr := writer.Write(chunk[:n]); wErr != nil {
				cleanup()
				return nil, nil, 0, apperr.Internal(wErr.Error())
			}
			total += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			cleanup()
			return nil, nil, 0, multipartReadError(readErr)
		}
	}
	if err := writer.Flush(); err != nil {
		cleanup()
		return nil, nil, 0, apperr.Internal(err.Error())
	}
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, nil, 0, apperr.Internal(err.Error())
	}
	return tmpFile, sniff, total, nil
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
