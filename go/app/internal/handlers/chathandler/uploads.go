package chathandler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/handlers/systemupload"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/media"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/s3"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

type validatedAvatarImage struct {
	mimeType  string
	extension string
}

type stagedChatFile struct {
	id       uuid.UUID
	fileName string
	mimeType string
	kind     string
	data     []byte
}

type uploadedObjectTarget struct {
	isS3      bool
	bucket    string
	key       string
	localPath string
}

func rollbackUploadedTargets(parentCtx context.Context, st *state.AppState, targets []uploadedObjectTarget) {
	if len(targets) == 0 {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), backgroundTaskTimeout)
	defer cancel()
	for _, t := range targets {
		if t.isS3 {
			if st != nil && st.S3 != nil {
				if err := st.S3.DeleteObject(cleanupCtx, t.bucket, t.key); err != nil {
					slog.Warn("S3 rollback delete failed", "bucket", t.bucket, "key", t.key, "error", err)
				}
			}
		} else if t.localPath != "" {
			_ = os.Remove(t.localPath)
		}
	}
}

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

func multipartPartError(err error) *apperr.AppError {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return apperr.PayloadTooLarge("length limit exceeded")
	}
	return apperr.StatusMessage(http.StatusBadRequest, err.Error())
}

func optionalPartContentType(part *multipart.Part) *string {
	ct := part.Header.Get("Content-Type")
	if ct == "" {
		return nil
	}
	return &ct
}

func looksLikeActiveMarkup(data []byte) (string, bool) {
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	prefixEnd := len(trimmed)
	if prefixEnd > 512 {
		prefixEnd = 512
	}
	prefix := trimmed[:prefixEnd]
	if !utf8.Valid(prefix) {
		return "", false
	}
	head := toASCIILower(strings.TrimLeftFunc(string(prefix), unicode.IsSpace))
	if strings.HasPrefix(head, "<svg") || (strings.HasPrefix(head, "<?xml") && strings.Contains(head, "<svg")) {
		return "image/svg+xml", true
	}
	if strings.HasPrefix(head, "<!doctype html") || strings.HasPrefix(head, "<html") || strings.HasPrefix(head, "<script") {
		return "text/html", true
	}
	return "", false
}

func validateGroupAvatarImage(data []byte, declaredContentType *string) (validatedAvatarImage, *apperr.AppError) {
	if len(data) == 0 {
		return validatedAvatarImage{}, apperr.StatusMessage(http.StatusBadRequest, "Avatar image file is empty")
	}
	if len(data) > maxGroupAvatarBytes {
		return validatedAvatarImage{}, apperr.PayloadTooLarge("Group avatar exceeds 5 MB limit")
	}
	if _, isMarkup := looksLikeActiveMarkup(data); isMarkup {
		return validatedAvatarImage{}, apperr.StatusMessage(http.StatusBadRequest, "Only JPEG, PNG, WebP, and GIF images are allowed")
	}

	var sniffed validatedAvatarImage
	switch {
	case bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}):
		sniffed = validatedAvatarImage{mimeType: "image/jpeg", extension: "jpg"}
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}):
		sniffed = validatedAvatarImage{mimeType: "image/png", extension: "png"}
	case len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		sniffed = validatedAvatarImage{mimeType: "image/webp", extension: "webp"}
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		sniffed = validatedAvatarImage{mimeType: "image/gif", extension: "gif"}
	default:
		return validatedAvatarImage{}, apperr.StatusMessage(http.StatusBadRequest, "Unsupported image format; only JPEG, PNG, WebP, and GIF are allowed")
	}

	var declaredBase string
	if declaredContentType != nil {
		baseCT, _, _ := strings.Cut(*declaredContentType, ";")
		declaredBase = toASCIILower(strings.TrimSpace(baseCT))
	}
	switch declaredBase {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		return sniffed, nil
	default:
		return validatedAvatarImage{}, apperr.StatusMessage(
			http.StatusBadRequest,
			"Unsupported Content-Type; only image/jpeg, image/png, image/webp, and image/gif are allowed",
		)
	}
}

func isValidMIMEToken(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		isAlnum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlnum && b != '/' && b != '-' && b != '+' && b != '.' && b != '_' {
			return false
		}
	}
	return true
}

func fileExtensionLower(fileName string) string {
	if dot := strings.LastIndexByte(fileName, '.'); dot >= 0 {
		return toASCIILower(fileName[dot+1:])
	}
	return ""
}

func normalizedDeclaredMIME(declared *string) string {
	if declared == nil {
		return ""
	}
	baseCT, _, _ := strings.Cut(*declared, ";")
	return toASCIILower(strings.TrimSpace(baseCT))
}

// detectChatAttachmentMIME detects a safe MIME type using markup sniffing, magic bytes,
// declared MIME, and filename extension fallback.
func detectChatAttachmentMIME(data []byte, declared *string, fileName string) string {
	if active, ok := looksLikeActiveMarkup(data); ok {
		return active
	}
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
	ext := fileExtensionLower(fileName)
	declaredBase := normalizedDeclaredMIME(declared)
	if bytes.HasPrefix(data, []byte{0x1A, 0x45, 0xDF, 0xA3}) {
		if ext == "mkv" || declaredBase == "video/x-matroska" {
			return "video/x-matroska"
		}
		if declaredBase == "audio/webm" || ext == "weba" {
			return "audio/webm"
		}
		headerEnd := len(data)
		if headerEnd > 64 {
			headerEnd = 64
		}
		if ext != "webm" && bytes.Contains(data[:headerEnd], []byte("matroska")) {
			return "video/x-matroska"
		}
		return "video/webm"
	}
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		switch string(data[8:12]) {
		case "avif", "avis":
			return "image/avif"
		case "heic", "heix", "hevc", "hevx":
			return "image/heic"
		case "mif1", "msf1", "heif":
			return "image/heif"
		case "qt  ":
			return "video/quicktime"
		case "M4V ":
			return "video/x-m4v"
		case "3gp4", "3gp5", "3gp6", "3gp7", "3gp8", "3gp9", "3g2a", "3g2b", "3g2c":
			return "video/3gpp"
		case "isom", "iso2", "mp41", "mp42", "avc1", "mp4v", "f4v ", "dash":
			declaredIsAudio := strings.HasPrefix(declaredBase, "audio/")
			if !declaredIsAudio && ext != "m4a" {
				return "video/mp4"
			}
		}
	}
	if bytes.HasPrefix(data, []byte("%PDF-")) {
		return "application/pdf"
	}

	if declared != nil {
		baseCT, _, _ := strings.Cut(*declared, ";")
		baseCT = strings.TrimSpace(baseCT)
		if baseCT != "" && strings.ContainsRune(baseCT, '/') && !strings.EqualFold(baseCT, "application/octet-stream") && isValidMIMEToken(baseCT) {
			return toASCIILower(baseCT)
		}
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
	case "heic":
		return "image/heic"
	case "heif":
		return "image/heif"
	case "svg":
		return "image/svg+xml"
	case "mp4":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "mov":
		return "video/quicktime"
	case "ogv":
		return "video/ogg"
	case "m4v":
		return "video/x-m4v"
	case "3gp", "3gpp":
		return "video/3gpp"
	case "mkv":
		return "video/x-matroska"
	case "mp3":
		return "audio/mpeg"
	case "m4a":
		return "audio/mp4"
	case "ogg":
		return "audio/ogg"
	case "wav":
		return "audio/wav"
	case "pdf":
		return "application/pdf"
	case "txt", "md":
		return "text/plain"
	case "csv":
		return "text/csv"
	case "json":
		return "application/json"
	case "zip":
		return "application/zip"
	case "html", "htm":
		return "text/html"
	case "xhtml":
		return "application/xhtml+xml"
	case "xml":
		return "application/xml"
	case "js", "mjs":
		return "text/javascript"
	default:
		return "application/octet-stream"
	}
}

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

// POST /api/chat/conversations/{id}/avatar - upload custom group avatar ("file" or fallback "avatar", <= 5 MB).
func uploadGroupAvatar(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	convID, appErr := base.ParseUUIDID(r.PathValue("id"), "Conversation")
	if appErr != nil {
		return appErr
	}

	ctx := r.Context()
	// Check membership and group type BEFORE reading multipart payload or uploading.
	checkConn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	conv, appErr := RequireConversationMemberClient(ctx, checkConn, convID, authUser.ID)
	checkConn.Release()
	if appErr != nil {
		return appErr
	}
	if appErr := ensureGroupConversation(conv); appErr != nil {
		return appErr
	}

	mr, err := r.MultipartReader()
	if err != nil {
		return apperr.StatusMessage(http.StatusBadRequest, "Multipart form-data with an image file is required")
	}

	type rawAvatarPart struct {
		declaredCT *string
		data       []byte
	}
	var filePart, avatarPart *rawAvatarPart

	chunk := make([]byte, multipartReadChunkBytes)
	for {
		part, nextErr := mr.NextRawPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return multipartPartError(nextErr)
		}
		fieldName, _, _ := parsePartDisposition(part)
		isFile := fieldName == "file"
		isAvatar := fieldName == "avatar"
		if (!isFile && !isAvatar) ||
			(isFile && filePart != nil) ||
			(isAvatar && (filePart != nil || avatarPart != nil)) {
			_ = part.Close()
			continue
		}

		declaredCT := optionalPartContentType(part)
		var buf bytes.Buffer
		for {
			n, rErr := part.Read(chunk)
			if n > 0 {
				if buf.Len()+n > maxGroupAvatarBytes {
					_ = part.Close()
					return apperr.PayloadTooLarge("Group avatar exceeds 5 MB limit")
				}
				_, _ = buf.Write(chunk[:n])
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				_ = part.Close()
				return multipartPartError(rErr)
			}
		}
		_ = part.Close()

		captured := &rawAvatarPart{declaredCT: declaredCT, data: buf.Bytes()}
		if isFile {
			filePart = captured
		} else {
			avatarPart = captured
		}
	}

	chosen := filePart
	if chosen == nil {
		chosen = avatarPart
	}
	if chosen == nil {
		return apperr.StatusMessage(http.StatusBadRequest, "Avatar image file is required")
	}

	validated, appErr := validateGroupAvatarImage(chosen.data, chosen.declaredCT)
	if appErr != nil {
		return appErr
	}
	if capped, cappedCT, cappedExt, resized := media.CapAvatarUpload(chosen.data, media.MaxAvatarUploadDimension); resized {
		chosen.data = capped
		validated.mimeType = cappedCT
		validated.extension = cappedExt
	}
	avatarUUID := base.GenerateUUID()

	var (
		publicURL      string
		uploadedTarget uploadedObjectTarget
	)
	if st.S3 != nil {
		bucket := st.S3.BlogBucket()
		key := fmt.Sprintf("blog/images/chat-avatars/%s/%s.%s", convID, avatarUUID, validated.extension)
		if err := st.S3.PutObjectWithCacheControl(ctx, bucket, key, chosen.data, validated.mimeType, s3.CacheControlImmutable); err != nil {
			return apperr.Internal(err.Error())
		}
		publicURL = st.S3.PublicBlogURL(key)
		uploadedTarget = uploadedObjectTarget{isS3: true, bucket: bucket, key: key}
	} else {
		fileName := fmt.Sprintf("%s.%s", avatarUUID, validated.extension)
		dir := filepath.Join(st.ImagesDir, "chat-avatars", convID.String())
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return apperr.Internal(err.Error())
		}
		destPath := filepath.Join(dir, fileName)
		if err := os.WriteFile(destPath, chosen.data, 0o644); err != nil {
			return apperr.Internal(err.Error())
		}
		baseURL := systemupload.ResolveBaseURL(r, st.Config)
		publicURL = fmt.Sprintf("%s/images/chat-avatars/%s/%s", baseURL, convID, fileName)
		uploadedTarget = uploadedObjectTarget{localPath: destPath}
	}

	targets := []uploadedObjectTarget{uploadedTarget}
	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		rollbackUploadedTargets(ctx, st, targets)
		return appErr
	}
	defer func() {
		if conn != nil {
			conn.Release()
		}
	}()

	if _, appErr := RequireConversationMemberClient(ctx, conn, convID, authUser.ID); appErr != nil {
		rollbackUploadedTargets(ctx, st, targets)
		return appErr
	}

	updatedConv, appErr := chat.UpdateGroupAvatarClient(ctx, conn, convID, publicURL)
	if appErr != nil {
		rollbackUploadedTargets(ctx, st, targets)
		return appErr
	}
	if updatedConv == nil {
		rollbackUploadedTargets(ctx, st, targets)
		return apperr.StatusMessage(http.StatusBadRequest, "This action is only supported for group conversations")
	}

	members, conversation, appErr := loadConversationAndMembersForCallerClient(ctx, conn, st.Presence, updatedConv, authUser.ID)
	if appErr != nil {
		return appErr
	}

	bgConn := conn
	conn = nil
	spawnConversationUpdatedBroadcast(ctx, st, bgConn, *updatedConv, members, authUser.ID)

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, singleConversationResponse{Conversation: conversation})
	return nil
}

// POST /api/chat/conversations/{id}/attachments - atomic upload & send (1..=5 "file" parts + optional "content" and "replyToMessageId").
func uploadChatAttachments(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := authenticateBearer(r, st)
	if appErr != nil {
		return appErr
	}
	convID, appErr := base.ParseUUIDID(r.PathValue("id"), "Conversation")
	if appErr != nil {
		return appErr
	}

	ctx := r.Context()
	// Check membership & caller account BEFORE reading/uploading multipart payload.
	checkConn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		return appErr
	}
	_, memErr := RequireConversationMemberClient(ctx, checkConn, convID, authUser.ID)
	var sender chat.ChatUserDirectoryJSON
	var senderErr *apperr.AppError
	if memErr == nil {
		sender, senderErr = ResolveChatUserClient(ctx, checkConn, authUser.ID)
	}
	checkConn.Release()
	if memErr != nil {
		return memErr
	}
	if senderErr != nil {
		return senderErr
	}

	mr, err := r.MultipartReader()
	if err != nil {
		return apperr.StatusMessage(http.StatusBadRequest, "Multipart form-data with at least one file is required")
	}

	var (
		content          string
		replyToMessageID *uuid.UUID
		staged           []stagedChatFile
		totalBytes       int64
	)
	chunk := make([]byte, multipartReadChunkBytes)
	for {
		part, nextErr := mr.NextRawPart()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			return multipartPartError(nextErr)
		}
		fieldName, rawFileName, hasFileName := parsePartDisposition(part)
		if fieldName == "" {
			_ = part.Close()
			continue
		}

		if fieldName == "content" && !hasFileName {
			var textBuf bytes.Buffer
			for {
				n, rErr := part.Read(chunk)
				if n > 0 {
					if textBuf.Len()+n > maxChatAttachmentContentBytes {
						_ = part.Close()
						return apperr.PayloadTooLarge("Message caption exceeds maximum allowed size")
					}
					_, _ = textBuf.Write(chunk[:n])
				}
				if rErr == io.EOF {
					break
				}
				if rErr != nil {
					_ = part.Close()
					return multipartPartError(rErr)
				}
			}
			_ = part.Close()
			if utf8.Valid(textBuf.Bytes()) {
				content = chat.SanitizeMessageContent(textBuf.String())
			}
			continue
		}

		if (fieldName == "replyToMessageId" || fieldName == "reply_to_message_id") && !hasFileName {
			var idBuf bytes.Buffer
			for {
				n, rErr := part.Read(chunk)
				if n > 0 {
					if idBuf.Len()+n > maxChatReplyIDBytes {
						_ = part.Close()
						return apperr.StatusMessage(http.StatusBadRequest, "Invalid Message UUID")
					}
					_, _ = idBuf.Write(chunk[:n])
				}
				if rErr == io.EOF {
					break
				}
				if rErr != nil {
					_ = part.Close()
					return multipartPartError(rErr)
				}
			}
			_ = part.Close()
			if !utf8.Valid(idBuf.Bytes()) {
				return apperr.StatusMessage(http.StatusBadRequest, "Invalid Message UUID")
			}
			rawReplyID := strings.TrimSpace(idBuf.String())
			if rawReplyID != "" {
				parsedReplyID, parseErr := base.ParseUUIDID(rawReplyID, "Message")
				if parseErr != nil {
					return parseErr
				}
				replyToMessageID = &parsedReplyID
			}
			continue
		}

		if fieldName != "file" || !hasFileName {
			_ = part.Close()
			continue
		}
		if len(staged) >= maxChatAttachmentsPerMessage {
			_ = part.Close()
			return apperr.StatusMessage(
				http.StatusBadRequest,
				fmt.Sprintf("At most %d files can be uploaded per message", maxChatAttachmentsPerMessage),
			)
		}

		declaredCT := optionalPartContentType(part)
		var fileBuf bytes.Buffer
		for {
			n, rErr := part.Read(chunk)
			if n > 0 {
				if int64(fileBuf.Len())+int64(n) > maxChatAttachmentFileBytes {
					_ = part.Close()
					return apperr.PayloadTooLarge("Attachment file exceeds 50 MB limit")
				}
				if totalBytes+int64(n) > maxChatAttachmentTotalBytes {
					_ = part.Close()
					return apperr.PayloadTooLarge("Total attachment upload exceeds 100 MB limit")
				}
				totalBytes += int64(n)
				_, _ = fileBuf.Write(chunk[:n])
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				_ = part.Close()
				return multipartPartError(rErr)
			}
		}
		_ = part.Close()

		fileBytes := fileBuf.Bytes()
		if len(fileBytes) == 0 {
			return apperr.StatusMessage(http.StatusBadRequest, "Empty files are not allowed")
		}

		fileName := chat.SanitizeAttachmentFilename(rawFileName)
		mimeType := detectChatAttachmentMIME(fileBytes, declaredCT, fileName)
		kind := chat.ClassifyAttachmentKind(mimeType)
		staged = append(staged, stagedChatFile{
			id:       base.GenerateUUID(),
			fileName: fileName,
			mimeType: mimeType,
			kind:     kind,
			data:     fileBytes,
		})
	}

	if len(staged) == 0 {
		return apperr.StatusMessage(http.StatusBadRequest, "At least one file is required")
	}

	// Validate quoted message ownership BEFORE uploading objects to S3 or local disk.
	var (
		replyTargetDoc         *chat.ChatMessageDoc
		replyTargetAttachments []chat.ChatAttachmentViewJSON
	)
	if replyToMessageID != nil {
		validateConn, valErr := acquireConn(ctx, st)
		if valErr != nil {
			return valErr
		}
		replyTargetDoc, replyTargetAttachments, appErr = chat.ResolveReplyTargetClient(ctx, validateConn, convID, *replyToMessageID)
		validateConn.Release()
		if appErr != nil {
			return appErr
		}
	}

	uploadedTargets := make([]uploadedObjectTarget, 0, len(staged))
	inserts := make([]chat.ChatAttachmentInsert, 0, len(staged))

	if st.S3 != nil {
		bucket := st.S3.ChatBucket()
		for _, f := range staged {
			key := fmt.Sprintf("chat/%s/%s/%s", convID, f.id, f.fileName)
			if err := st.S3.PutObjectWithCacheControl(ctx, bucket, key, f.data, f.mimeType, s3.CacheControlImmutable); err != nil {
				rollbackUploadedTargets(ctx, st, uploadedTargets)
				return apperr.Internal(err.Error())
			}
			uploadedTargets = append(uploadedTargets, uploadedObjectTarget{isS3: true, bucket: bucket, key: key})
			inserts = append(inserts, chat.ChatAttachmentInsert{
				ID:             f.id,
				StorageBackend: "s3",
				StorageBucket:  bucket,
				StorageKey:     key,
				FileName:       f.fileName,
				MimeType:       f.mimeType,
				SizeBytes:      int64(len(f.data)),
				Kind:           f.kind,
			})
		}
	} else {
		convDir := filepath.Join(st.ImagesDir, "chat-attachments", convID.String())
		if err := os.MkdirAll(convDir, 0o755); err != nil {
			return apperr.Internal(err.Error())
		}
		for _, f := range staged {
			relKey := fmt.Sprintf("chat-attachments/%s/%s", convID, f.id)
			destPath := filepath.Join(st.ImagesDir, "chat-attachments", convID.String(), f.id.String())
			if err := os.WriteFile(destPath, f.data, 0o644); err != nil {
				rollbackUploadedTargets(ctx, st, uploadedTargets)
				return apperr.Internal(err.Error())
			}
			uploadedTargets = append(uploadedTargets, uploadedObjectTarget{localPath: destPath})
			inserts = append(inserts, chat.ChatAttachmentInsert{
				ID:             f.id,
				StorageBackend: "local",
				StorageBucket:  "",
				StorageKey:     relKey,
				FileName:       f.fileName,
				MimeType:       f.mimeType,
				SizeBytes:      int64(len(f.data)),
				Kind:           f.kind,
			})
		}
	}

	preview := chat.MakeAttachmentMessagePreview(content, inserts)

	conn, appErr := acquireConn(ctx, st)
	if appErr != nil {
		rollbackUploadedTargets(ctx, st, uploadedTargets)
		return appErr
	}
	defer conn.Release()

	msgDoc, updatedConv, attDocs, appErr := chat.InsertMessageWithAttachmentsAndTouchConversationClient(
		ctx, conn, convID, &sender, content, preview, replyToMessageID, inserts,
	)
	if appErr != nil {
		rollbackUploadedTargets(ctx, st, uploadedTargets)
		return appErr
	}

	attachments := make([]chat.ChatAttachmentViewJSON, 0, len(attDocs))
	for i := range attDocs {
		attachments = append(attachments, attDocs[i].ToViewJSON())
	}
	senderNickname, _ := chat.GetMemberNicknameClient(ctx, conn, convID, authUser.ID)
	stickerBaseURL := st.Config.StickerBaseURL()
	var replyPreview *chat.ChatReplyPreviewJSON
	if replyTargetDoc != nil {
		var replyTargetNickname *string
		if replyTargetDoc.SenderID == authUser.ID {
			replyTargetNickname = senderNickname
		} else {
			replyTargetNickname, _ = chat.GetMemberNicknameClient(ctx, conn, convID, replyTargetDoc.SenderID)
		}
		p := replyTargetDoc.ToReplyPreviewJSON(replyTargetNickname, replyTargetAttachments, stickerBaseURL)
		replyPreview = &p
	}
	msgAttachments := make([]chat.ChatAttachmentViewJSON, len(attachments))
	copy(msgAttachments, attachments)
	msgView := msgDoc.ToViewJSONWithReply(
		senderNickname,
		msgAttachments,
		[]chat.ChatReactionSummaryJSON{},
		replyPreview,
		stickerBaseURL,
	)

	conversation, bErr := BroadcastAndLoadConversationWithClient(ctx, st, conn, updatedConv, authUser.ID, "message_created", &msgView)
	if bErr != nil {
		slog.Warn("Post-commit chat attachment broadcast/reload failed; returning committed message",
			"conversation_id", convID,
			"message_id", msgView.ID,
			"error", bErr.Message,
		)
		conversation = updatedConv.ToViewJSON(authUser.ID, []chat.ChatParticipantJSON{}, 0)
	}

	apperr.WriteExpressJSON(w, http.StatusCreated, uploadChatAttachmentsResponse{
		Message:      msgView,
		Conversation: conversation,
		Attachments:  attachments,
	})
	return nil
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
