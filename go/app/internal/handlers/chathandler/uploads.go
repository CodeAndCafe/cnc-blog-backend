package chathandler

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// chatUploadS3Sem bounds concurrent streaming S3 PUTs across chat attachment requests.
var chatUploadS3Sem = make(chan struct{}, 8)

type validatedAvatarImage struct {
	mimeType  string
	extension string
}

type stagedChatFile struct {
	id        uuid.UUID
	fileName  string
	mimeType  string
	kind      string
	tempPath  string
	sizeBytes int64
}

func cleanupStagedChatFiles(staged []stagedChatFile) {
	for i := range staged {
		if staged[i].tempPath != "" {
			_ = os.Remove(staged[i].tempPath)
		}
	}
}

func moveTempFileToDest(srcPath, destPath string) error {
	if err := os.Rename(srcPath, destPath); err == nil {
		return nil
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = in.Close()
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeOutErr := out.Close()
	_ = in.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return copyErr
	}
	if closeOutErr != nil {
		_ = os.Remove(destPath)
		return closeOutErr
	}
	_ = os.Remove(srcPath)
	return nil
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
	defer func() {
		cleanupStagedChatFiles(staged)
	}()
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
		tmpFile, tmpErr := os.CreateTemp("", "cnc-chat-upload-*")
		if tmpErr != nil {
			_ = part.Close()
			return apperr.Internal(tmpErr.Error())
		}
		tmpPath := tmpFile.Name()
		writer := bufio.NewWriterSize(tmpFile, multipartReadChunkBytes)
		sniffHead := make([]byte, 0, 512)
		var fileSize int64

		abortTemp := func() {
			_ = part.Close()
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}

		for {
			n, rErr := part.Read(chunk)
			if n > 0 {
				if fileSize+int64(n) > maxChatAttachmentFileBytes {
					abortTemp()
					return apperr.PayloadTooLarge("Attachment file exceeds 50 MB limit")
				}
				if totalBytes+int64(n) > maxChatAttachmentTotalBytes {
					abortTemp()
					return apperr.PayloadTooLarge("Total attachment upload exceeds 100 MB limit")
				}
				if len(sniffHead) < 512 {
					need := 512 - len(sniffHead)
					if n < need {
						need = n
					}
					sniffHead = append(sniffHead, chunk[:need]...)
				}
				if _, wErr := writer.Write(chunk[:n]); wErr != nil {
					abortTemp()
					return apperr.Internal(wErr.Error())
				}
				fileSize += int64(n)
				totalBytes += int64(n)
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				abortTemp()
				return multipartPartError(rErr)
			}
		}
		_ = part.Close()
		if flushErr := writer.Flush(); flushErr != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return apperr.Internal(flushErr.Error())
		}
		if closeErr := tmpFile.Close(); closeErr != nil {
			_ = os.Remove(tmpPath)
			return apperr.Internal(closeErr.Error())
		}

		if fileSize == 0 {
			_ = os.Remove(tmpPath)
			return apperr.StatusMessage(http.StatusBadRequest, "Empty files are not allowed")
		}

		fileName := chat.SanitizeAttachmentFilename(rawFileName)
		mimeType := detectChatAttachmentMIME(sniffHead, declaredCT, fileName)
		kind := chat.ClassifyAttachmentKind(mimeType)
		staged = append(staged, stagedChatFile{
			id:        base.GenerateUUID(),
			fileName:  fileName,
			mimeType:  mimeType,
			kind:      kind,
			tempPath:  tmpPath,
			sizeBytes: fileSize,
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
	inserts := make([]chat.ChatAttachmentInsert, len(staged))

	if st.S3 != nil {
		bucket := st.S3.ChatBucket()
		uploadCtx, cancelUploads := context.WithCancel(ctx)
		defer cancelUploads()

		type uploadResult struct {
			target uploadedObjectTarget
			insert chat.ChatAttachmentInsert
			err    error
		}
		results := make([]uploadResult, len(staged))
		var wg sync.WaitGroup
		for i := range staged {
			idx := i
			f := staged[i]
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case chatUploadS3Sem <- struct{}{}:
					defer func() { <-chatUploadS3Sem }()
				case <-uploadCtx.Done():
					results[idx].err = uploadCtx.Err()
					return
				}
				fh, openErr := os.Open(f.tempPath)
				if openErr != nil {
					results[idx].err = openErr
					cancelUploads()
					return
				}
				key := fmt.Sprintf("chat/%s/%s/%s", convID, f.id, f.fileName)
				putErr := st.S3.PutObjectReaderWithCacheControl(uploadCtx, bucket, key, fh, f.sizeBytes, f.mimeType, s3.CacheControlImmutable)
				_ = fh.Close()
				if putErr != nil {
					results[idx].err = putErr
					cancelUploads()
					return
				}
				results[idx] = uploadResult{
					target: uploadedObjectTarget{isS3: true, bucket: bucket, key: key},
					insert: chat.ChatAttachmentInsert{
						ID:             f.id,
						StorageBackend: "s3",
						StorageBucket:  bucket,
						StorageKey:     key,
						FileName:       f.fileName,
						MimeType:       f.mimeType,
						SizeBytes:      f.sizeBytes,
						Kind:           f.kind,
					},
				}
			}()
		}
		wg.Wait()

		var firstErr error
		for i := range results {
			if results[i].err != nil {
				if firstErr == nil {
					firstErr = results[i].err
				}
				continue
			}
			uploadedTargets = append(uploadedTargets, results[i].target)
			inserts[i] = results[i].insert
		}
		if firstErr != nil {
			rollbackUploadedTargets(ctx, st, uploadedTargets)
			return apperr.Internal(firstErr.Error())
		}
	} else {
		convDir := filepath.Join(st.ImagesDir, "chat-attachments", convID.String())
		if err := os.MkdirAll(convDir, 0o755); err != nil {
			return apperr.Internal(err.Error())
		}
		for i := range staged {
			f := &staged[i]
			relKey := fmt.Sprintf("chat-attachments/%s/%s", convID, f.id)
			destPath := filepath.Join(st.ImagesDir, "chat-attachments", convID.String(), f.id.String())
			if err := moveTempFileToDest(f.tempPath, destPath); err != nil {
				rollbackUploadedTargets(ctx, st, uploadedTargets)
				return apperr.Internal(err.Error())
			}
			f.tempPath = ""
			uploadedTargets = append(uploadedTargets, uploadedObjectTarget{localPath: destPath})
			inserts[i] = chat.ChatAttachmentInsert{
				ID:             f.id,
				StorageBackend: "local",
				StorageBucket:  "",
				StorageKey:     relKey,
				FileName:       f.fileName,
				MimeType:       f.mimeType,
				SizeBytes:      f.sizeBytes,
				Kind:           f.kind,
			}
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
