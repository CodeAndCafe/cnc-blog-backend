package chat

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
)

// DirectPairKey builds the canonical "<min_uuid>:<max_uuid>" uniqueness key for direct conversations.
func DirectPairKey(a, b uuid.UUID) string {
	if bytes.Compare(a[:], b[:]) <= 0 {
		return a.String() + ":" + b.String()
	}
	return b.String() + ":" + a.String()
}

// SanitizeMemberNickname strips control characters, trims whitespace, treats nil/empty as clear (""),
// and rejects inputs exceeding MaxMemberNicknameChars (64).
func SanitizeMemberNickname(raw *string) (string, *apperr.AppError) {
	if raw == nil {
		return "", nil
	}
	var cleaned strings.Builder
	cleaned.Grow(len(*raw))
	for _, ch := range *raw {
		if !unicode.IsControl(ch) {
			cleaned.WriteRune(ch)
		}
	}
	trimmed := strings.TrimSpace(cleaned.String())
	if trimmed == "" {
		return "", nil
	}
	if utf8.RuneCountInString(trimmed) > MaxMemberNicknameChars {
		return "", apperr.StatusMessage(
			http.StatusBadRequest,
			fmt.Sprintf("Member nickname must be at most %d characters", MaxMemberNicknameChars),
		)
	}
	return trimmed, nil
}

// SanitizeGroupTitle sanitizes a plain-text group chat title (strip control chars, collapse whitespace, 1..=80 chars).
func SanitizeGroupTitle(raw string) (string, *apperr.AppError) {
	var cleaned strings.Builder
	cleaned.Grow(len(raw))
	for _, ch := range raw {
		switch ch {
		case '\r', '\n', '\t':
			cleaned.WriteByte(' ')
		default:
			if !unicode.IsControl(ch) {
				cleaned.WriteRune(ch)
			}
		}
	}
	collapsed := strings.Join(strings.Fields(cleaned.String()), " ")
	finalTitle := strings.TrimSpace(takeRunes(collapsed, MaxGroupTitleChars))
	if finalTitle == "" {
		return "", apperr.StatusMessage(http.StatusBadRequest, "Group title is required")
	}
	return finalTitle, nil
}

// SanitizeMessageContent normalizes CRLF/CR, strips control chars except '\n', trims,
// and caps at MaxChatMessageChars (4,000 Unicode characters).
func SanitizeMessageContent(raw string) string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	var stripped strings.Builder
	stripped.Grow(len(normalized))
	for _, ch := range normalized {
		if !unicode.IsControl(ch) || ch == '\n' {
			stripped.WriteRune(ch)
		}
	}
	trimmed := strings.TrimSpace(stripped.String())
	return strings.TrimSpace(takeRunes(trimmed, MaxChatMessageChars))
}

func truncatePreview(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	count := 0
	for i := range collapsed {
		if count == maxPreviewChars {
			return collapsed[:i] + "…"
		}
		count++
	}
	return collapsed
}

// MakeMessagePreviewWithSticker builds last_message_preview: truncated content if non-empty,
// otherwise sticker or shared-post preview.
func MakeMessagePreviewWithSticker(content string, sharedPostTitle, stickerLabelVI *string) string {
	if strings.TrimSpace(content) != "" {
		return truncatePreview(content)
	}
	if stickerLabelVI != nil {
		trimmed := strings.TrimSpace(*stickerLabelVI)
		if trimmed == "" {
			return "Nhãn dán"
		}
		return truncatePreview("Nhãn dán: " + trimmed)
	}
	if sharedPostTitle != nil {
		return truncatePreview("Đã chia sẻ bài viết: " + strings.TrimSpace(*sharedPostTitle))
	}
	return ""
}

// MakeMessagePreview builds last_message_preview: truncated content if non-empty,
// otherwise "Đã chia sẻ bài viết: <title>".
func MakeMessagePreview(content string, sharedPostTitle *string) string {
	return MakeMessagePreviewWithSticker(content, sharedPostTitle, nil)
}

// SanitizeAttachmentFilename extracts the basename, strips control chars/quotes/slashes,
// avoids dotfile/traversal names, and bounds length while preserving extension.
func SanitizeAttachmentFilename(raw string) string {
	baseName := raw
	if idx := strings.LastIndexAny(raw, `/\`); idx >= 0 {
		baseName = raw[idx+1:]
	}
	var cleaned strings.Builder
	cleaned.Grow(len(baseName))
	for _, ch := range baseName {
		if !unicode.IsControl(ch) && ch != '"' && ch != '\\' && ch != '/' {
			cleaned.WriteRune(ch)
		}
	}
	trimmed := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(cleaned.String()), "."))
	if trimmed == "" {
		return "attachment"
	}
	if utf8.RuneCountInString(trimmed) <= maxAttachmentFilenameChars {
		return trimmed
	}
	if dot := strings.LastIndexByte(trimmed, '.'); dot > 0 {
		stem := trimmed[:dot]
		ext := trimmed[dot+1:]
		extLen := utf8.RuneCountInString(ext)
		if extLen > 0 && extLen <= 16 {
			maxStem := maxAttachmentFilenameChars - (extLen + 1)
			if maxStem < 0 {
				maxStem = 0
			}
			truncatedStem := strings.TrimRightFunc(takeRunes(stem, maxStem), unicode.IsSpace)
			if truncatedStem != "" {
				return truncatedStem + "." + ext
			}
		}
	}
	finalName := strings.TrimSpace(takeRunes(trimmed, maxAttachmentFilenameChars))
	if finalName == "" {
		return "attachment"
	}
	return finalName
}

// ClassifyAttachmentKind classifies an attachment MIME type into "image", "video", "audio", or "file".
// Note: image/svg+xml is deliberately classified as "file" (never "image").
func ClassifyAttachmentKind(mimeType string) string {
	baseMime, _, _ := strings.Cut(mimeType, ";")
	switch toASCIILower(strings.TrimSpace(baseMime)) {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/avif", "image/heic", "image/heif":
		return "image"
	case "video/mp4", "video/webm", "video/quicktime", "video/ogg", "video/x-m4v", "video/3gpp", "video/x-matroska":
		return "video"
	case "audio/mpeg", "audio/mp4", "audio/ogg", "audio/wav", "audio/webm":
		return "audio"
	default:
		return "file"
	}
}

// MakeAttachmentMessagePreview builds last_message_preview for attachment messages when caption
// content is empty. Uses Vietnamese previews with zero em-dashes or en-dashes.
func MakeAttachmentMessagePreview(content string, attachments []ChatAttachmentInsert) string {
	if strings.TrimSpace(content) != "" {
		return truncatePreview(content)
	}
	count := len(attachments)
	if count == 0 {
		return ""
	}
	imageCount := 0
	videoCount := 0
	for i := range attachments {
		switch attachments[i].Kind {
		case "image":
			imageCount++
		case "video":
			videoCount++
		}
	}
	if imageCount == count {
		if count == 1 {
			return truncatePreview("Đã gửi hình ảnh: " + attachments[0].FileName)
		}
		return fmt.Sprintf("Đã gửi %d hình ảnh", count)
	}
	if videoCount == count {
		if count == 1 {
			return "Đã gửi một video"
		}
		return fmt.Sprintf("Đã gửi %d video", count)
	}
	if imageCount > 0 && videoCount > 0 && imageCount+videoCount == count {
		return fmt.Sprintf("Đã gửi %d hình ảnh và %d video", imageCount, videoCount)
	}
	if count == 1 {
		return truncatePreview("Đã gửi tệp: " + attachments[0].FileName)
	}
	return fmt.Sprintf("Đã gửi %d tệp", count)
}
