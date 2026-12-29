package chathandler

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/s3"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func isActiveWebMIME(baseMIME string) bool {
	switch baseMIME {
	case "text/html",
		"application/xhtml+xml",
		"image/svg+xml",
		"application/javascript",
		"text/javascript",
		"application/x-javascript",
		"text/xml",
		"application/xml":
		return true
	default:
		return false
	}
}

func isInlineAllowedMIME(baseMIME string) bool {
	switch baseMIME {
	case "image/jpeg",
		"image/png",
		"image/gif",
		"image/webp",
		"image/avif",
		"image/heic",
		"image/heif",
		"audio/mpeg",
		"audio/mp4",
		"audio/ogg",
		"audio/wav",
		"audio/webm",
		"video/mp4",
		"video/webm",
		"video/quicktime",
		"video/ogg",
		"video/x-m4v",
		"video/3gpp",
		"video/x-matroska",
		"application/pdf":
		return true
	default:
		return false
	}
}

type byteRangeKind int

const (
	byteRangeBounded byteRangeKind = iota
	byteRangeFromStart
	byteRangeSuffix
)

type byteRangeSpec struct {
	kind      byteRangeKind
	start     uint64
	end       uint64
	suffixLen uint64
}

func parseASCIIDigitsU64(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseByteRangeSpec(raw string) (*byteRangeSpec, bool) {
	if len(raw) > 128 {
		return nil, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7F {
			return nil, false
		}
	}
	trimmed := strings.TrimSpace(raw)
	unit, spec, ok := strings.Cut(trimmed, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(unit), "bytes") {
		return nil, false
	}
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.ContainsRune(spec, ',') {
		return nil, false
	}
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok {
		return nil, false
	}
	switch {
	case startStr == "" && endStr == "":
		return nil, false
	case startStr == "":
		suffixLen, ok := parseASCIIDigitsU64(endStr)
		if !ok || suffixLen == 0 {
			return nil, false
		}
		return &byteRangeSpec{kind: byteRangeSuffix, suffixLen: suffixLen}, true
	case endStr == "":
		start, ok := parseASCIIDigitsU64(startStr)
		if !ok {
			return nil, false
		}
		return &byteRangeSpec{kind: byteRangeFromStart, start: start}, true
	default:
		start, okS := parseASCIIDigitsU64(startStr)
		end, okE := parseASCIIDigitsU64(endStr)
		if !okS || !okE || start > end {
			return nil, false
		}
		return &byteRangeSpec{kind: byteRangeBounded, start: start, end: end}, true
	}
}

func (b byteRangeSpec) toHeaderValue() string {
	switch b.kind {
	case byteRangeBounded:
		return fmt.Sprintf("bytes=%d-%d", b.start, b.end)
	case byteRangeFromStart:
		return fmt.Sprintf("bytes=%d-", b.start)
	case byteRangeSuffix:
		return fmt.Sprintf("bytes=-%d", b.suffixLen)
	default:
		return ""
	}
}

func (b byteRangeSpec) resolve(totalLen uint64) (uint64, uint64, bool) {
	if totalLen == 0 {
		return 0, 0, false
	}
	lastIdx := totalLen - 1
	switch b.kind {
	case byteRangeBounded:
		if b.start >= totalLen {
			return 0, 0, false
		}
		end := b.end
		if end > lastIdx {
			end = lastIdx
		}
		return b.start, end, true
	case byteRangeFromStart:
		if b.start >= totalLen {
			return 0, 0, false
		}
		return b.start, lastIdx, true
	case byteRangeSuffix:
		if b.suffixLen == 0 {
			return 0, 0, false
		}
		if b.suffixLen >= totalLen {
			return 0, lastIdx, true
		}
		return totalLen - b.suffixLen, lastIdx, true
	default:
		return 0, 0, false
	}
}

func parseContentRangeLength(contentRange string) (uint64, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(contentRange), "bytes ")
	if !ok {
		return 0, false
	}
	rangePart, _, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, false
	}
	startStr, endStr, ok := strings.Cut(strings.TrimSpace(rangePart), "-")
	if !ok {
		return 0, false
	}
	start, errS := strconv.ParseUint(strings.TrimSpace(startStr), 10, 64)
	end, errE := strconv.ParseUint(strings.TrimSpace(endStr), 10, 64)
	if errS != nil || errE != nil || end < start {
		return 0, false
	}
	diff := end - start
	if diff == math.MaxUint64 {
		return 0, false
	}
	return diff + 1, true
}

func encodeRFC5987Value(input string) string {
	const hexUpper = "0123456789ABCDEF"
	var out strings.Builder
	out.Grow(len(input))
	for i := 0; i < len(input); i++ {
		b := input[i]
		isAttrChar := (b >= 'a' && b <= 'z') ||
			(b >= 'A' && b <= 'Z') ||
			(b >= '0' && b <= '9') ||
			b == '!' || b == '#' || b == '$' || b == '&' || b == '+' || b == '-' ||
			b == '.' || b == '^' || b == '_' || b == '`' || b == '|' || b == '~'
		if isAttrChar {
			out.WriteByte(b)
		} else {
			out.WriteByte('%')
			out.WriteByte(hexUpper[b>>4])
			out.WriteByte(hexUpper[b&0x0F])
		}
	}
	return out.String()
}

func sanitizeASCIIDispositionFilename(fileName string) string {
	var out strings.Builder
	out.Grow(len(fileName))
	for _, ch := range fileName {
		if ch == '\r' || ch == '\n' || ch == '"' || ch == '\\' || ch == 0 || unicode.IsControl(ch) {
			continue
		}
		if (ch >= 0x21 && ch <= 0x7E) || ch == ' ' {
			out.WriteRune(ch)
		} else {
			out.WriteByte('_')
		}
	}
	trimmed := strings.TrimSpace(out.String())
	if trimmed == "" {
		return "attachment"
	}
	return trimmed
}

func isValidHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b < 0x20 && b != '\t') || b == 0x7F {
			return false
		}
	}
	return true
}

type attachmentDownloadMeta struct {
	status          int
	rawMIME         string
	rawFileName     string
	contentLength   *uint64
	contentRange    *string
	inlineRequested bool
}

func writeAttachmentDownloadHeaders(w http.ResponseWriter, meta attachmentDownloadMeta) {
	baseMIME, _, _ := strings.Cut(meta.rawMIME, ";")
	baseMIME = toASCIILower(strings.TrimSpace(baseMIME))
	effectiveInline := meta.inlineRequested && isInlineAllowedMIME(baseMIME)
	effectiveCT := baseMIME
	if isActiveWebMIME(baseMIME) || baseMIME == "" || !isValidHeaderValue(baseMIME) {
		effectiveCT = "application/octet-stream"
	}

	cleanName := chat.SanitizeAttachmentFilename(meta.rawFileName)
	asciiFallback := sanitizeASCIIDispositionFilename(cleanName)
	utf8Encoded := encodeRFC5987Value(cleanName)
	dispositionKind := "attachment"
	if effectiveInline {
		dispositionKind = "inline"
	}
	dispositionVal := fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, dispositionKind, asciiFallback, utf8Encoded)

	h := w.Header()
	h.Set("Content-Type", effectiveCT)
	if isValidHeaderValue(dispositionVal) {
		h.Set("Content-Disposition", dispositionVal)
	}
	h.Set("Accept-Ranges", "bytes")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", cacheControlAttachmentDownload)
	h.Set("Access-Control-Expose-Headers", exposeAttachmentHeaders)
	if meta.contentLength != nil {
		h.Set("Content-Length", strconv.FormatUint(*meta.contentLength, 10))
	}
	if meta.contentRange != nil {
		if cr := strings.TrimSpace(*meta.contentRange); cr != "" && isValidHeaderValue(cr) {
			h.Set("Content-Range", cr)
		}
	}
	if effectiveInline {
		h.Set("Content-Security-Policy", "sandbox")
	}
	w.WriteHeader(meta.status)
}

func writeRangeNotSatisfiableResponse(w http.ResponseWriter, contentRange *string) {
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Access-Control-Expose-Headers", exposeAttachmentHeaders)
	if contentRange != nil {
		if cr := strings.TrimSpace(*contentRange); cr != "" && isValidHeaderValue(cr) {
			h.Set("Content-Range", cr)
		}
	}
	w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
}

func resolveSafeLocalAttachmentPath(imagesDir, storageKey string) (string, *apperr.AppError) {
	notFound := func() *apperr.AppError {
		return apperr.StatusMessage(http.StatusNotFound, "Attachment file not found")
	}
	if storageKey == "" ||
		strings.ContainsRune(storageKey, 0) ||
		strings.ContainsRune(storageKey, '\\') ||
		strings.HasPrefix(storageKey, "/") ||
		filepath.IsAbs(storageKey) ||
		filepath.VolumeName(storageKey) != "" {
		return "", notFound()
	}
	parts := strings.Split(storageKey, "/")
	normalParts := make([]string, 0, len(parts)+1)
	normalParts = append(normalParts, imagesDir)
	for _, seg := range parts {
		if seg == "" {
			return "", notFound()
		}
		if seg == "." || seg == ".." || filepath.VolumeName(seg) != "" {
			return "", notFound()
		}
		normalParts = append(normalParts, seg)
	}
	if len(normalParts) == 1 {
		return "", notFound()
	}
	return filepath.Join(normalParts...), nil
}

// GET /api/chat/attachments/{id}/download - authenticated streaming proxy (accepts Bearer or ?token=).
func downloadChatAttachment(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	qv, appErr := parseQueryValues(r)
	if appErr != nil {
		return appErr
	}
	var queryToken *string
	if vals, ok := qv["token"]; ok && len(vals) > 0 {
		v := vals[0]
		queryToken = &v
	}
	authUser, appErr := authenticateHeaderOrQueryToken(r.Header, queryToken, tokenSecret(st))
	if appErr != nil {
		return appErr
	}
	attachmentID, appErr := base.ParseUUIDID(r.PathValue("id"), "Attachment")
	if appErr != nil {
		return appErr
	}

	ctx := r.Context()
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	att, findErr := chat.FindAttachmentByIDClient(ctx, conn, attachmentID)
	var isMember bool
	var memErr *apperr.AppError
	if findErr == nil && att != nil {
		isMember, memErr = chat.IsMemberClient(ctx, conn, att.ConversationID, authUser.ID)
	}
	conn.Release()

	if findErr != nil {
		return findErr
	}
	if att == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Attachment not found")
	}
	if memErr != nil {
		return memErr
	}
	if !isMember {
		return apperr.StatusMessage(http.StatusForbidden, "You are not a member of this conversation")
	}

	inlineRequested := false
	if vals, ok := qv["inline"]; ok && len(vals) > 0 {
		inlineRequested = vals[0] == "1" || strings.EqualFold(vals[0], "true")
	}
	var expectedLen *uint64
	if att.SizeBytes >= 0 {
		v := uint64(att.SizeBytes)
		expectedLen = &v
	}
	var requestedRange *byteRangeSpec
	if rawRange := r.Header.Get("Range"); rawRange != "" {
		if parsed, ok := parseByteRangeSpec(rawRange); ok {
			requestedRange = parsed
		}
	}

	var (
		status        int
		bodyReader    io.Reader
		closer        io.Closer
		contentLength *uint64
		contentRange  *string
	)

	switch att.StorageBackend {
	case "s3":
		if st.S3 == nil {
			return apperr.StatusMessage(http.StatusServiceUnavailable, "Object storage is not configured")
		}
		bucket := att.StorageBucket
		if bucket == "" {
			bucket = st.S3.ChatBucket()
		}
		var rangeHeader *string
		if requestedRange != nil {
			rv := requestedRange.toHeaderValue()
			rangeHeader = &rv
		}
		stream, err := st.S3.GetObjectWithRange(ctx, bucket, att.StorageKey, rangeHeader)
		if err != nil {
			if errors.Is(err, s3.ErrNotFound) {
				return apperr.StatusMessage(http.StatusNotFound, "Attachment file not found")
			}
			var rErr *s3.RangeNotSatisfiableError
			if errors.As(err, &rErr) {
				cr := rErr.ContentRange
				if cr == nil && expectedLen != nil {
					s := fmt.Sprintf("bytes */%d", *expectedLen)
					cr = &s
				}
				writeRangeNotSatisfiableResponse(w, cr)
				return nil
			}
			return apperr.Internal(err.Error())
		}
		closer = stream.Body
		bodyReader = stream.Body
		status = stream.Status
		contentRange = stream.ContentRange
		if stream.Status == http.StatusPartialContent {
			if stream.ContentLength != nil {
				contentLength = stream.ContentLength
			} else if stream.ContentRange != nil {
				if parsedLen, ok := parseContentRangeLength(*stream.ContentRange); ok {
					contentLength = &parsedLen
				}
			}
		} else {
			if stream.ContentLength != nil {
				contentLength = stream.ContentLength
			} else {
				contentLength = expectedLen
			}
		}

	case "local":
		path, appErr := resolveSafeLocalAttachmentPath(st.ImagesDir, att.StorageKey)
		if appErr != nil {
			return appErr
		}
		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return apperr.StatusMessage(http.StatusNotFound, "Attachment file not found")
			}
			return apperr.Internal(err.Error())
		}
		closer = f
		var totalLen *uint64
		if info, statErr := f.Stat(); statErr == nil && info.Size() >= 0 {
			sz := uint64(info.Size())
			totalLen = &sz
		} else {
			totalLen = expectedLen
		}
		if requestedRange != nil && totalLen != nil {
			start, end, ok := requestedRange.resolve(*totalLen)
			if !ok {
				_ = f.Close()
				cr := fmt.Sprintf("bytes */%d", *totalLen)
				writeRangeNotSatisfiableResponse(w, &cr)
				return nil
			}
			if _, err := f.Seek(int64(start), io.SeekStart); err != nil {
				_ = f.Close()
				return apperr.Internal(err.Error())
			}
			sliceLen := end - start + 1
			cr := fmt.Sprintf("bytes %d-%d/%d", start, end, *totalLen)
			status = http.StatusPartialContent
			bodyReader = io.LimitReader(f, int64(sliceLen))
			contentLength = &sliceLen
			contentRange = &cr
		} else {
			status = http.StatusOK
			bodyReader = f
			contentLength = totalLen
		}

	default:
		return apperr.Internal("Unsupported attachment storage backend")
	}

	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	writeAttachmentDownloadHeaders(w, attachmentDownloadMeta{
		status:          status,
		rawMIME:         att.MimeType,
		rawFileName:     att.FileName,
		contentLength:   contentLength,
		contentRange:    contentRange,
		inlineRequested: inlineRequested,
	})
	if r.Method != http.MethodHead && bodyReader != nil {
		buf := make([]byte, localStreamChunkBytes)
		_, _ = io.CopyBuffer(w, bodyReader, buf)
	}
	return nil
}
