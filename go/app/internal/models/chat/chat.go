// Package chat provides PostgreSQL chat_conversations, chat_members, chat_messages,
// chat_attachments, and chat_message_reactions models, plain-text sanitizers, camelCase JSON DTOs,
// batch presence hydration helpers, and parameterized query helpers ported from
// rust/app/src/units/util/models/chat.rs.
package chat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

const (
	MaxChatMessageChars            = 4000
	MaxGroupTitleChars             = 80
	MaxMemberNicknameChars         = 64
	MaxGroupMembers                = 50
	MaxEmojiScalars                = 16
	MaxEmojiUTF8Bytes              = 32
	MaxDistinctReactionsPerMessage = 20

	maxAttachmentFilenameChars = 180
	maxPreviewChars            = 140
)

const (
	conversationSelectColumns = "id, kind, title, avatar_url, last_message_preview, " +
		"last_message_sender_id, last_message_at, created_at, updated_at"

	messageSelectColumns = "id, conversation_id, sender_id, sender_username, " +
		"sender_full_name, sender_avatar_url, content, shared_post_id, shared_post_slug, " +
		"shared_post_title, shared_post_description, shared_post_image, shared_post_categories, " +
		"shared_post_author_username, shared_post_author_full_name, sticker_pack_id, sticker_id, " +
		"reply_to_message_id, created_at"

	messageSelectColumnsJoined = "m.id, m.conversation_id, m.sender_id, " +
		"COALESCE(NULLIF(BTRIM(u.username), ''), m.sender_username), " +
		"COALESCE(NULLIF(BTRIM(u.full_name), ''), m.sender_full_name), " +
		"COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), m.sender_avatar_url), " +
		"m.content, m.shared_post_id, m.shared_post_slug, " +
		"m.shared_post_title, m.shared_post_description, m.shared_post_image, m.shared_post_categories, " +
		"m.shared_post_author_username, m.shared_post_author_full_name, m.sticker_pack_id, m.sticker_id, " +
		"m.reply_to_message_id, m.created_at"

	attachmentSelectColumns = "id, conversation_id, message_id, uploader_id, " +
		"storage_backend, storage_bucket, storage_key, file_name, mime_type, size_bytes, kind, created_at"
)

// TxBeginner extends base.DBTX with Begin so transactional model helpers accept
// *pgxpool.Pool (db.PgPool), *pgxpool.Conn, *pgx.Conn, or pgx.Tx.
type TxBeginner interface {
	base.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ChatParticipantJSON is a member entry inside a direct or group conversation.
type ChatParticipantJSON struct {
	ID            uuid.UUID `json:"id"`
	Username      string    `json:"username"`
	FullName      string    `json:"fullName"`
	AvatarURL     string    `json:"avatarUrl"`
	Role          string    `json:"role"`
	Nickname      *string   `json:"nickname"`
	IsOnline      bool      `json:"isOnline"`
	LastSeenAt    *string   `json:"lastSeenAt"`
	OnlineClients []string  `json:"onlineClients"`
}

// MarshalJSON ensures OnlineClients always serializes as [] instead of null.
func (p ChatParticipantJSON) MarshalJSON() ([]byte, error) {
	type alias ChatParticipantJSON
	a := alias(p)
	if a.OnlineClients == nil {
		a.OnlineClients = []string{}
	}
	return apperr.MarshalJSONNoEscape(a)
}

// ChatMessageSenderJSON is the sender profile embedded inside ChatMessageViewJSON
// (hydrated with conversation-scoped nickname).
type ChatMessageSenderJSON struct {
	ID        uuid.UUID `json:"id"`
	Username  string    `json:"username"`
	FullName  string    `json:"fullName"`
	AvatarURL string    `json:"avatarUrl"`
	Nickname  *string   `json:"nickname"`
}

// ChatUserDirectoryJSON is a compact user profile for the chat directory, DM peerUser,
// and call initiator.
type ChatUserDirectoryJSON struct {
	ID            uuid.UUID `json:"id"`
	Username      string    `json:"username"`
	FullName      string    `json:"fullName"`
	AvatarURL     string    `json:"avatarUrl"`
	IsOnline      bool      `json:"isOnline"`
	LastSeenAt    *string   `json:"lastSeenAt"`
	OnlineClients []string  `json:"onlineClients"`
}

// MarshalJSON ensures OnlineClients always serializes as [] instead of null.
func (u ChatUserDirectoryJSON) MarshalJSON() ([]byte, error) {
	type alias ChatUserDirectoryJSON
	a := alias(u)
	if a.OnlineClients == nil {
		a.OnlineClients = []string{}
	}
	return apperr.MarshalJSONNoEscape(a)
}

// FromUser converts a user.UserDoc into a safe public directory/sender DTO.
func FromUser(u *user.UserDoc) ChatUserDirectoryJSON {
	fullName := u.FullName
	if strings.TrimSpace(fullName) == "" {
		fullName = u.Username
	}
	var lastSeenAt *string
	if u.LastSeenAt != nil {
		formatted := base.FormatJSISO(*u.LastSeenAt)
		lastSeenAt = &formatted
	}
	return ChatUserDirectoryJSON{
		ID:            u.ID,
		Username:      u.Username,
		FullName:      fullName,
		AvatarURL:     user.SanitizeImageURL(derefOrEmpty(u.AvatarImageURL)),
		IsOnline:      false,
		LastSeenAt:    lastSeenAt,
		OnlineClients: []string{},
	}
}

// SharedPostPreviewJSON is an embedded shared blog post preview card attached to a forwarded chat message.
type SharedPostPreviewJSON struct {
	ID             uuid.UUID `json:"id"`
	Slug           string    `json:"slug"`
	Title          string    `json:"title"`
	Description    string    `json:"description"`
	Image          string    `json:"image"`
	Categories     []string  `json:"categories"`
	AuthorUsername string    `json:"authorUsername"`
	AuthorFullName string    `json:"authorFullName"`
}

// MarshalJSON ensures Categories always serializes as [] instead of null.
func (s SharedPostPreviewJSON) MarshalJSON() ([]byte, error) {
	type alias SharedPostPreviewJSON
	a := alias(s)
	if a.Categories == nil {
		a.Categories = []string{}
	}
	return apperr.MarshalJSONNoEscape(a)
}

// ChatAttachmentViewJSON is private chat file attachment metadata returned by REST and SSE
// (never exposes raw S3 URLs).
type ChatAttachmentViewJSON struct {
	ID          uuid.UUID `json:"id"`
	FileName    string    `json:"fileName"`
	MimeType    string    `json:"mimeType"`
	SizeBytes   int64     `json:"sizeBytes"`
	Kind        string    `json:"kind"`
	DownloadURL string    `json:"downloadUrl"`
}

// ChatReactionSummaryJSON is an aggregated emoji reaction pill on a chat message
// (ordered by earliest MIN(created_at) ASC, emoji ASC).
type ChatReactionSummaryJSON struct {
	Emoji       string      `json:"emoji"`
	Count       int         `json:"count"`
	UserIDs     []uuid.UUID `json:"userIds"`
	ReactedByMe bool        `json:"reactedByMe"`
}

// MarshalJSON ensures UserIDs always serializes as [] instead of null.
func (r ChatReactionSummaryJSON) MarshalJSON() ([]byte, error) {
	type alias ChatReactionSummaryJSON
	a := alias(r)
	if a.UserIDs == nil {
		a.UserIDs = []uuid.UUID{}
	}
	return apperr.MarshalJSONNoEscape(a)
}

// ChatReplyAttachmentPreviewJSON is a compact preview of the first attachment on a quoted message.
type ChatReplyAttachmentPreviewJSON struct {
	ID          uuid.UUID `json:"id"`
	FileName    string    `json:"fileName"`
	MimeType    string    `json:"mimeType"`
	Kind        string    `json:"kind"`
	DownloadURL string    `json:"downloadUrl"`
}

// ChatReplyPreviewJSON is a compact Teams-style snapshot of a quoted message hydrated inside ChatMessageViewJSON.
type ChatReplyPreviewJSON struct {
	ID              uuid.UUID                       `json:"id"`
	Sender          ChatMessageSenderJSON           `json:"sender"`
	Content         string                          `json:"content"`
	CreatedAt       string                          `json:"createdAt"`
	Sticker         *stickers.ChatStickerDTO        `json:"sticker,omitempty"`
	SharedPostTitle *string                         `json:"sharedPostTitle,omitempty"`
	AttachmentCount int                             `json:"attachmentCount,omitempty"`
	FirstAttachment *ChatReplyAttachmentPreviewJSON `json:"firstAttachment,omitempty"`
}

// ChatMessageViewJSON is the JSON DTO for a single chat message returned by REST and SSE.
type ChatMessageViewJSON struct {
	ID               uuid.UUID                 `json:"id"`
	ConversationID   uuid.UUID                 `json:"conversationId"`
	Sender           ChatMessageSenderJSON     `json:"sender"`
	Content          string                    `json:"content"`
	SharedPost       *SharedPostPreviewJSON    `json:"sharedPost,omitempty"`
	Sticker          *stickers.ChatStickerDTO  `json:"sticker,omitempty"`
	Attachments      []ChatAttachmentViewJSON  `json:"attachments,omitempty"`
	Reactions        []ChatReactionSummaryJSON `json:"reactions,omitempty"`
	ReplyToMessageID *uuid.UUID                `json:"replyToMessageId,omitempty"`
	ReplyTo          *ChatReplyPreviewJSON     `json:"replyTo,omitempty"`
	CreatedAt        string                    `json:"createdAt"`
}

// ChatConversationViewJSON is the viewer-tailored JSON DTO for a direct or group chat conversation.
type ChatConversationViewJSON struct {
	ID                  uuid.UUID              `json:"id"`
	Kind                string                 `json:"kind"`
	Title               string                 `json:"title"`
	AvatarURL           *string                `json:"avatarUrl"`
	PeerUser            *ChatUserDirectoryJSON `json:"peerUser,omitempty"`
	Members             []ChatParticipantJSON  `json:"members"`
	MemberCount         int                    `json:"memberCount"`
	UnreadCount         uint64                 `json:"unreadCount"`
	LastMessagePreview  string                 `json:"lastMessagePreview"`
	LastMessageSenderID *uuid.UUID             `json:"lastMessageSenderId,omitempty"`
	LastMessageAt       string                 `json:"lastMessageAt"`
	CreatedAt           string                 `json:"createdAt"`
	UpdatedAt           string                 `json:"updatedAt"`
}

// MarshalJSON ensures Members always serializes as [] instead of null.
func (c ChatConversationViewJSON) MarshalJSON() ([]byte, error) {
	type alias ChatConversationViewJSON
	a := alias(c)
	if a.Members == nil {
		a.Members = []ChatParticipantJSON{}
	}
	return apperr.MarshalJSONNoEscape(a)
}

// ChatConversationDoc is a persistent row inside PostgreSQL chat_conversations.
type ChatConversationDoc struct {
	ID                  uuid.UUID  `json:"id"`
	Kind                string     `json:"kind"`
	Title               string     `json:"title"`
	AvatarURL           string     `json:"avatarUrl"`
	LastMessagePreview  string     `json:"lastMessagePreview"`
	LastMessageSenderID *uuid.UUID `json:"lastMessageSenderId,omitempty"`
	LastMessageAt       time.Time  `json:"lastMessageAt"`
	CreatedAt           time.Time  `json:"createdAt"`
	UpdatedAt           time.Time  `json:"updatedAt"`
}

// ChatMemberDoc is a persistent row inside PostgreSQL chat_members.
type ChatMemberDoc struct {
	ConversationID uuid.UUID `json:"conversationId"`
	UserID         uuid.UUID `json:"userId"`
	Role           string    `json:"role"`
	Nickname       string    `json:"nickname"`
	JoinedAt       time.Time `json:"joinedAt"`
	LastReadAt     time.Time `json:"lastReadAt"`
}

// ChatMessageDoc is a persistent row inside PostgreSQL chat_messages.
type ChatMessageDoc struct {
	ID                       uuid.UUID  `json:"id"`
	ConversationID           uuid.UUID  `json:"conversationId"`
	SenderID                 uuid.UUID  `json:"senderId"`
	SenderUsername           string     `json:"senderUsername"`
	SenderFullName           string     `json:"senderFullName"`
	SenderAvatarURL          string     `json:"senderAvatarUrl"`
	Content                  string     `json:"content"`
	SharedPostID             *uuid.UUID `json:"sharedPostId,omitempty"`
	SharedPostSlug           *string    `json:"sharedPostSlug,omitempty"`
	SharedPostTitle          *string    `json:"sharedPostTitle,omitempty"`
	SharedPostDescription    *string    `json:"sharedPostDescription,omitempty"`
	SharedPostImage          *string    `json:"sharedPostImage,omitempty"`
	SharedPostCategories     []string   `json:"sharedPostCategories"`
	SharedPostAuthorUsername *string    `json:"sharedPostAuthorUsername,omitempty"`
	SharedPostAuthorFullName *string    `json:"sharedPostAuthorFullName,omitempty"`
	StickerPackID            *string    `json:"stickerPackId,omitempty"`
	StickerID                *string    `json:"stickerId,omitempty"`
	ReplyToMessageID         *uuid.UUID `json:"replyToMessageId,omitempty"`
	CreatedAt                time.Time  `json:"createdAt"`
}

// SharedPostInsert is a snapshot of a blog post persisted alongside a forwarded chat message.
type SharedPostInsert struct {
	ID             uuid.UUID
	Slug           string
	Title          string
	Description    string
	Image          string
	Categories     []string
	AuthorUsername string
	AuthorFullName string
}

// ChatAttachmentDoc is a persistent row inside PostgreSQL chat_attachments.
type ChatAttachmentDoc struct {
	ID             uuid.UUID `json:"id"`
	ConversationID uuid.UUID `json:"conversationId"`
	MessageID      uuid.UUID `json:"messageId"`
	UploaderID     uuid.UUID `json:"uploaderId"`
	StorageBackend string    `json:"storageBackend"`
	StorageBucket  string    `json:"storageBucket"`
	StorageKey     string    `json:"storageKey"`
	FileName       string    `json:"fileName"`
	MimeType       string    `json:"mimeType"`
	SizeBytes      int64     `json:"sizeBytes"`
	Kind           string    `json:"kind"`
	CreatedAt      time.Time `json:"createdAt"`
}

// ChatAttachmentInsert is a staged attachment record inserted atomically alongside a chat_messages row.
type ChatAttachmentInsert struct {
	ID             uuid.UUID
	StorageBackend string
	StorageBucket  string
	StorageKey     string
	FileName       string
	MimeType       string
	SizeBytes      int64
	Kind           string
}

// ConversationWithUnread pairs a conversation row with its unread message count for a user.
type ConversationWithUnread struct {
	Conversation ChatConversationDoc
	UnreadCount  uint64
}

// UnreadCounts holds both per-conversation and cross-conversation unread counts for a user.
type UnreadCounts struct {
	Conversation uint64
	Total        uint64
}

// ReactionRow represents a raw (user_id, emoji, created_at) row from chat_message_reactions.
type ReactionRow struct {
	UserID    uuid.UUID
	Emoji     string
	CreatedAt time.Time
}

func derefOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneUUIDPtr(p *uuid.UUID) *uuid.UUID {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneReplyPreviewPtr(p *ChatReplyPreviewJSON) *ChatReplyPreviewJSON {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Sender.Nickname = cloneStringPtr(p.Sender.Nickname)
	cp.SharedPostTitle = cloneStringPtr(p.SharedPostTitle)
	if p.Sticker != nil {
		st := *p.Sticker
		cp.Sticker = &st
	}
	if p.FirstAttachment != nil {
		fa := *p.FirstAttachment
		cp.FirstAttachment = &fa
	}
	return &cp
}

func isReplyTargetFKError(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23503" && strings.Contains(toASCIILower(pgErr.ConstraintName), "reply_to_message_id")
}

func cloneNonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneNonNilUUIDs(in []uuid.UUID) []uuid.UUID {
	if len(in) == 0 {
		return []uuid.UUID{}
	}
	out := make([]uuid.UUID, len(in))
	copy(out, in)
	return out
}

func nonEmptyTrimmedPtr(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func takeRunes(s string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxChars {
			return s[:i]
		}
		count++
	}
	return s
}

func toASCIILower(s string) string {
	hasUpper := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true
			break
		}
	}
	if !hasUpper {
		return s
	}
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func i64ToU64Clamped(v int64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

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

// ValidateReactionEmoji validates and normalizes a chat reaction emoji: rejects control chars anywhere,
// trims leading/trailing whitespace, requires non-empty, rejects internal whitespace, and caps at
// MaxEmojiScalars (16 Unicode scalars) and MaxEmojiUTF8Bytes (32 UTF-8 bytes).
func ValidateReactionEmoji(raw string) (string, *apperr.AppError) {
	for _, ch := range raw {
		if unicode.IsControl(ch) {
			return "", apperr.StatusMessage(http.StatusBadRequest, "Emoji must not contain control characters")
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", apperr.StatusMessage(http.StatusBadRequest, "Emoji is required")
	}
	for _, ch := range trimmed {
		if unicode.IsSpace(ch) {
			return "", apperr.StatusMessage(http.StatusBadRequest, "Emoji must not contain whitespace")
		}
	}
	if utf8.RuneCountInString(trimmed) > MaxEmojiScalars || len(trimmed) > MaxEmojiUTF8Bytes {
		return "", apperr.StatusMessage(http.StatusBadRequest, "Emoji exceeds maximum allowed length")
	}
	return trimmed, nil
}

// BuildReactionSummaries aggregates raw reaction rows into ordered ChatReactionSummaryJSON
// entries sorted by earliest MIN(created_at) ASC, emoji ASC.
func BuildReactionSummaries(rows []ReactionRow, viewerID uuid.UUID) []ChatReactionSummaryJSON {
	if len(rows) == 0 {
		return []ChatReactionSummaryJSON{}
	}
	type reactionGroup struct {
		emoji    string
		earliest time.Time
		userIDs  []uuid.UUID
	}
	grouped := make(map[string]*reactionGroup)
	for i := range rows {
		r := &rows[i]
		g, exists := grouped[r.Emoji]
		if !exists {
			g = &reactionGroup{
				emoji:    r.Emoji,
				earliest: r.CreatedAt,
				userIDs:  []uuid.UUID{},
			}
			grouped[r.Emoji] = g
		}
		if r.CreatedAt.Before(g.earliest) {
			g.earliest = r.CreatedAt
		}
		if !slices.Contains(g.userIDs, r.UserID) {
			g.userIDs = append(g.userIDs, r.UserID)
		}
	}
	entries := make([]*reactionGroup, 0, len(grouped))
	for _, g := range grouped {
		entries = append(entries, g)
	}
	slices.SortFunc(entries, func(a, b *reactionGroup) int {
		if cmp := a.earliest.Compare(b.earliest); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.emoji, b.emoji)
	})

	out := make([]ChatReactionSummaryJSON, 0, len(entries))
	for _, g := range entries {
		out = append(out, ChatReactionSummaryJSON{
			Emoji:       g.emoji,
			Count:       len(g.userIDs),
			UserIDs:     g.userIDs,
			ReactedByMe: slices.Contains(g.userIDs, viewerID),
		})
	}
	return out
}

// PersonalizeReactionSummaries recomputes ReactedByMe for a specific SSE recipient without re-querying PostgreSQL.
func PersonalizeReactionSummaries(summaries []ChatReactionSummaryJSON, viewerID uuid.UUID) []ChatReactionSummaryJSON {
	out := make([]ChatReactionSummaryJSON, 0, len(summaries))
	for i := range summaries {
		item := &summaries[i]
		userIDs := cloneNonNilUUIDs(item.UserIDs)
		out = append(out, ChatReactionSummaryJSON{
			Emoji:       item.Emoji,
			Count:       item.Count,
			UserIDs:     userIDs,
			ReactedByMe: slices.Contains(userIDs, viewerID),
		})
	}
	return out
}

// HydrateParticipants overlays live IsOnline, OnlineClients, and fresh LastSeenAt onto participant DTOs
// using batched snapshot retrieval when multiple users are hydrated.
func HydrateParticipants(hub *presence.PresenceHub, participants []ChatParticipantJSON) {
	if hub == nil || len(participants) == 0 {
		return
	}
	if len(participants) > 1 {
		ids := make([]uuid.UUID, len(participants))
		for i := range participants {
			ids[i] = participants[i].ID
		}
		snaps := hub.Snapshots(ids)
		nowISO := base.FormatJSISO(time.Now())
		for i := range participants {
			snap := snaps[participants[i].ID]
			participants[i].IsOnline = snap.IsOnline
			participants[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
			if snap.IsOnline {
				ts := nowISO
				participants[i].LastSeenAt = &ts
			}
		}
		return
	}
	hub.WithSnapshotReader(func(lookup func(uuid.UUID) presence.PresenceSnapshot, nowISO string) {
		for i := range participants {
			snap := lookup(participants[i].ID)
			participants[i].IsOnline = snap.IsOnline
			participants[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
			if snap.IsOnline {
				ts := nowISO
				participants[i].LastSeenAt = &ts
			}
		}
	})
}

// HydrateParticipantsMap overlays live presence onto every conversation member list in a batch map
// using a single batched snapshot lookup across all unique user IDs.
func HydrateParticipantsMap(hub *presence.PresenceHub, m map[uuid.UUID][]ChatParticipantJSON) {
	if hub == nil || len(m) == 0 {
		return
	}
	ids := make([]uuid.UUID, 0)
	for _, participants := range m {
		for i := range participants {
			ids = append(ids, participants[i].ID)
		}
	}
	if len(ids) > 1 {
		snaps := hub.Snapshots(ids)
		nowISO := base.FormatJSISO(time.Now())
		for _, participants := range m {
			for i := range participants {
				snap := snaps[participants[i].ID]
				participants[i].IsOnline = snap.IsOnline
				participants[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
				if snap.IsOnline {
					ts := nowISO
					participants[i].LastSeenAt = &ts
				}
			}
		}
		return
	}
	hub.WithSnapshotReader(func(lookup func(uuid.UUID) presence.PresenceSnapshot, nowISO string) {
		for _, participants := range m {
			for i := range participants {
				snap := lookup(participants[i].ID)
				participants[i].IsOnline = snap.IsOnline
				participants[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
				if snap.IsOnline {
					ts := nowISO
					participants[i].LastSeenAt = &ts
				}
			}
		}
	})
}

// HydrateDirectoryUsers overlays live IsOnline, OnlineClients, and fresh LastSeenAt onto user directory DTOs
// using batched snapshot retrieval when multiple users are hydrated.
func HydrateDirectoryUsers(hub *presence.PresenceHub, users []ChatUserDirectoryJSON) {
	if hub == nil || len(users) == 0 {
		return
	}
	if len(users) > 1 {
		ids := make([]uuid.UUID, len(users))
		for i := range users {
			ids[i] = users[i].ID
		}
		snaps := hub.Snapshots(ids)
		nowISO := base.FormatJSISO(time.Now())
		for i := range users {
			snap := snaps[users[i].ID]
			users[i].IsOnline = snap.IsOnline
			users[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
			if snap.IsOnline {
				ts := nowISO
				users[i].LastSeenAt = &ts
			}
		}
		return
	}
	hub.WithSnapshotReader(func(lookup func(uuid.UUID) presence.PresenceSnapshot, nowISO string) {
		for i := range users {
			snap := lookup(users[i].ID)
			users[i].IsOnline = snap.IsOnline
			users[i].OnlineClients = cloneNonNilStrings(snap.OnlineClients)
			if snap.IsOnline {
				ts := nowISO
				users[i].LastSeenAt = &ts
			}
		}
	})
}

func scanConversationRow(row pgx.Row) (*ChatConversationDoc, error) {
	var c ChatConversationDoc
	err := row.Scan(
		&c.ID,
		&c.Kind,
		&c.Title,
		&c.AvatarURL,
		&c.LastMessagePreview,
		&c.LastMessageSenderID,
		&c.LastMessageAt,
		&c.CreatedAt,
		&c.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	c.LastMessageAt = c.LastMessageAt.UTC()
	c.CreatedAt = c.CreatedAt.UTC()
	c.UpdatedAt = c.UpdatedAt.UTC()
	return &c, nil
}

// ToViewJSON builds a viewer-tailored JSON DTO (peerUser and title resolved for "direct" threads).
func (c *ChatConversationDoc) ToViewJSON(
	viewerUserID uuid.UUID,
	members []ChatParticipantJSON,
	unreadCount uint64,
) ChatConversationViewJSON {
	outMembers := make([]ChatParticipantJSON, len(members))
	for i := range members {
		m := members[i]
		m.Nickname = cloneStringPtr(m.Nickname)
		m.LastSeenAt = cloneStringPtr(m.LastSeenAt)
		m.OnlineClients = cloneNonNilStrings(m.OnlineClients)
		outMembers[i] = m
	}

	var peerUser *ChatUserDirectoryJSON
	if c.Kind == "direct" {
		for i := range members {
			m := &members[i]
			if m.ID != viewerUserID {
				peerUser = &ChatUserDirectoryJSON{
					ID:            m.ID,
					Username:      m.Username,
					FullName:      m.FullName,
					AvatarURL:     user.SanitizeImageURL(m.AvatarURL),
					IsOnline:      m.IsOnline,
					LastSeenAt:    cloneStringPtr(m.LastSeenAt),
					OnlineClients: cloneNonNilStrings(m.OnlineClients),
				}
				break
			}
		}
	}

	title := c.Title
	if c.Kind == "direct" && peerUser != nil {
		if strings.TrimSpace(peerUser.FullName) == "" {
			title = peerUser.Username
		} else {
			title = peerUser.FullName
		}
	}

	var avatarURL *string
	if c.Kind == "group" {
		sanitized := user.SanitizeImageURL(c.AvatarURL)
		if sanitized != "" {
			avatarURL = &sanitized
		}
	}

	return ChatConversationViewJSON{
		ID:                  c.ID,
		Kind:                c.Kind,
		Title:               title,
		AvatarURL:           avatarURL,
		PeerUser:            peerUser,
		Members:             outMembers,
		MemberCount:         len(outMembers),
		UnreadCount:         unreadCount,
		LastMessagePreview:  c.LastMessagePreview,
		LastMessageSenderID: cloneUUIDPtr(c.LastMessageSenderID),
		LastMessageAt:       base.FormatJSISO(c.LastMessageAt),
		CreatedAt:           base.FormatJSISO(c.CreatedAt),
		UpdatedAt:           base.FormatJSISO(c.UpdatedAt),
	}
}

// FindConversationByIDClient finds a single conversation by UUID id using an existing client.
func FindConversationByIDClient(ctx context.Context, q base.DBTX, id uuid.UUID) (*ChatConversationDoc, *apperr.AppError) {
	sql := "SELECT " + conversationSelectColumns + " FROM chat_conversations WHERE id = $1 LIMIT 1"
	doc, err := scanConversationRow(q.QueryRow(ctx, sql, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// FindConversationByID finds a single conversation by UUID id.
func FindConversationByID(ctx context.Context, q base.DBTX, id uuid.UUID) (*ChatConversationDoc, *apperr.AppError) {
	return FindConversationByIDClient(ctx, q, id)
}

// IsMemberClient checks whether userID is a member of conversationID using an existing client.
func IsMemberClient(ctx context.Context, q base.DBTX, conversationID, userID uuid.UUID) (bool, *apperr.AppError) {
	var exists bool
	err := q.QueryRow(
		ctx,
		"SELECT EXISTS ( "+
			"SELECT 1 FROM chat_members "+
			"WHERE conversation_id = $1 AND user_id = $2 "+
			")",
		conversationID,
		userID,
	).Scan(&exists)
	if err != nil {
		return false, apperr.Internal(err.Error())
	}
	return exists, nil
}

// IsMember checks whether userID is a member of conversationID.
func IsMember(ctx context.Context, q base.DBTX, conversationID, userID uuid.UUID) (bool, *apperr.AppError) {
	return IsMemberClient(ctx, q, conversationID, userID)
}

// ListMembersForConversationsClient batch-fetches all members (joined with users) for conversationIDs.
func ListMembersForConversationsClient(
	ctx context.Context,
	q base.DBTX,
	conversationIDs []uuid.UUID,
) (map[uuid.UUID][]ChatParticipantJSON, *apperr.AppError) {
	grouped := make(map[uuid.UUID][]ChatParticipantJSON)
	if len(conversationIDs) == 0 {
		return grouped, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT cm.conversation_id, cm.user_id, cm.role, cm.nickname, "+
			"u.username, u.full_name, u.avatar_image_url, u.last_seen_at "+
			"FROM chat_members cm "+
			"JOIN users u ON u.id = cm.user_id "+
			"WHERE cm.conversation_id = ANY($1) "+
			"ORDER BY (cm.role = 'admin') DESC, cm.joined_at ASC, cm.user_id ASC",
		conversationIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			convID      uuid.UUID
			userID      uuid.UUID
			role        string
			rawNickname string
			username    string
			rawFullName string
			rawAvatar   *string
			lastSeenTS  *time.Time
		)
		if err := rows.Scan(
			&convID,
			&userID,
			&role,
			&rawNickname,
			&username,
			&rawFullName,
			&rawAvatar,
			&lastSeenTS,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if role == "" {
			role = "member"
		}
		fullName := rawFullName
		if strings.TrimSpace(fullName) == "" {
			fullName = username
		}
		var lastSeenAt *string
		if lastSeenTS != nil {
			formatted := base.FormatJSISO(lastSeenTS.UTC())
			lastSeenAt = &formatted
		}
		grouped[convID] = append(grouped[convID], ChatParticipantJSON{
			ID:            userID,
			Username:      username,
			FullName:      fullName,
			AvatarURL:     user.SanitizeImageURL(derefOrEmpty(rawAvatar)),
			Role:          role,
			Nickname:      nonEmptyTrimmedPtr(rawNickname),
			IsOnline:      false,
			LastSeenAt:    lastSeenAt,
			OnlineClients: []string{},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return grouped, nil
}

// ListMembersForConversations batch-fetches all members (joined with users) for conversationIDs.
func ListMembersForConversations(
	ctx context.Context,
	q base.DBTX,
	conversationIDs []uuid.UUID,
) (map[uuid.UUID][]ChatParticipantJSON, *apperr.AppError) {
	return ListMembersForConversationsClient(ctx, q, conversationIDs)
}

// LoadMembersAndVerifySenderClient verifies that conversationID exists (404) and callerID is a
// member (403) with a valid user profile (401), returning the full ordered participant list and
// sender DTO in a single roundtrip.
func LoadMembersAndVerifySenderClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, callerID uuid.UUID,
) ([]ChatParticipantJSON, *ChatUserDirectoryJSON, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT c.id AS conv_id, "+
			"cm.user_id, "+
			"cm.role, "+
			"cm.nickname, "+
			"u.id AS resolved_user_id, "+
			"u.username, "+
			"u.full_name, "+
			"u.avatar_image_url, "+
			"u.last_seen_at "+
			"FROM chat_conversations c "+
			"LEFT JOIN chat_members cm ON cm.conversation_id = c.id "+
			"LEFT JOIN users u ON u.id = cm.user_id "+
			"WHERE c.id = $1 "+
			"ORDER BY (cm.role = 'admin') DESC NULLS LAST, cm.joined_at ASC, cm.user_id ASC",
		conversationID,
	)
	if err != nil {
		return nil, nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	members := []ChatParticipantJSON{}
	rowCount := 0
	callerIsMember := false
	var sender *ChatUserDirectoryJSON

	for rows.Next() {
		rowCount++
		var (
			convID         uuid.UUID
			userID         *uuid.UUID
			rawRole        *string
			rawNickname    *string
			resolvedUserID *uuid.UUID
			rawUsername    *string
			rawFullName    *string
			rawAvatar      *string
			lastSeenTS     *time.Time
		)
		if err := rows.Scan(
			&convID,
			&userID,
			&rawRole,
			&rawNickname,
			&resolvedUserID,
			&rawUsername,
			&rawFullName,
			&rawAvatar,
			&lastSeenTS,
		); err != nil {
			return nil, nil, apperr.Internal(err.Error())
		}
		if userID == nil {
			continue
		}
		if *userID == callerID {
			callerIsMember = true
		}
		if resolvedUserID == nil {
			continue
		}
		role := "member"
		if rawRole != nil && *rawRole != "" {
			role = *rawRole
		}
		username := derefOrEmpty(rawUsername)
		fullName := derefOrEmpty(rawFullName)
		if strings.TrimSpace(fullName) == "" {
			fullName = username
		}
		avatarURL := user.SanitizeImageURL(derefOrEmpty(rawAvatar))
		var lastSeenAt *string
		if lastSeenTS != nil {
			formatted := base.FormatJSISO(lastSeenTS.UTC())
			lastSeenAt = &formatted
		}

		if *userID == callerID {
			sender = &ChatUserDirectoryJSON{
				ID:            *userID,
				Username:      username,
				FullName:      fullName,
				AvatarURL:     avatarURL,
				IsOnline:      false,
				LastSeenAt:    cloneStringPtr(lastSeenAt),
				OnlineClients: []string{},
			}
		}
		members = append(members, ChatParticipantJSON{
			ID:            *userID,
			Username:      username,
			FullName:      fullName,
			AvatarURL:     avatarURL,
			Role:          role,
			Nickname:      nonEmptyTrimmedPtr(derefOrEmpty(rawNickname)),
			IsOnline:      false,
			LastSeenAt:    lastSeenAt,
			OnlineClients: []string{},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, apperr.Internal(err.Error())
	}

	if rowCount == 0 {
		return nil, nil, apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
	}
	if !callerIsMember {
		return nil, nil, apperr.StatusMessage(http.StatusForbidden, "You are not a member of this conversation")
	}
	if sender == nil {
		return nil, nil, apperr.StatusMessage(http.StatusUnauthorized, "User account not found")
	}
	return members, sender, nil
}

// ListConversationPeerIDsClient returns every distinct user ID that shares at least one chat
// conversation with userID (always including userID itself for multi-device fan-out and self-presence).
func ListConversationPeerIDsClient(ctx context.Context, q base.DBTX, userID uuid.UUID) ([]uuid.UUID, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT DISTINCT cm2.user_id "+
			"FROM chat_members cm1 "+
			"JOIN chat_members cm2 ON cm2.conversation_id = cm1.conversation_id "+
			"WHERE cm1.user_id = $1",
		userID,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	ids := []uuid.UUID{}
	hasSelf := false
	for rows.Next() {
		var uid uuid.UUID
		if err := rows.Scan(&uid); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if uid == userID {
			hasSelf = true
		}
		ids = append(ids, uid)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	if !hasSelf {
		ids = append(ids, userID)
	}
	return ids, nil
}

// ListConversationPeerIDs returns every distinct user ID that shares at least one chat conversation with userID.
func ListConversationPeerIDs(ctx context.Context, q base.DBTX, userID uuid.UUID) ([]uuid.UUID, *apperr.AppError) {
	return ListConversationPeerIDsClient(ctx, q, userID)
}

// ListConversationsForUserClient lists up to limit conversations (clamped to [1, 100]) for userID
// sorted newest-activity-first, returning each conversation alongside its unread count.
func ListConversationsForUserClient(
	ctx context.Context,
	q base.DBTX,
	userID uuid.UUID,
	limit int64,
) ([]ConversationWithUnread, *apperr.AppError) {
	clampedLimit := clampInt64(limit, 1, 100)
	rows, err := q.Query(
		ctx,
		"SELECT c.id, c.kind, c.title, c.avatar_url, c.last_message_preview, c.last_message_sender_id, "+
			"c.last_message_at, c.created_at, c.updated_at, "+
			"( "+
			"SELECT COUNT(*)::BIGINT "+
			"FROM chat_messages msg "+
			"WHERE msg.conversation_id = c.id "+
			"AND msg.created_at > my_m.last_read_at "+
			"AND msg.sender_id <> $1 "+
			") AS unread_count "+
			"FROM chat_conversations c "+
			"JOIN chat_members my_m "+
			"ON my_m.conversation_id = c.id AND my_m.user_id = $1 "+
			"ORDER BY c.last_message_at DESC, c.id DESC "+
			"LIMIT $2",
		userID,
		clampedLimit,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	results := []ConversationWithUnread{}
	for rows.Next() {
		var (
			doc       ChatConversationDoc
			unreadI64 int64
		)
		if err := rows.Scan(
			&doc.ID,
			&doc.Kind,
			&doc.Title,
			&doc.AvatarURL,
			&doc.LastMessagePreview,
			&doc.LastMessageSenderID,
			&doc.LastMessageAt,
			&doc.CreatedAt,
			&doc.UpdatedAt,
			&unreadI64,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		doc.LastMessageAt = doc.LastMessageAt.UTC()
		doc.CreatedAt = doc.CreatedAt.UTC()
		doc.UpdatedAt = doc.UpdatedAt.UTC()
		results = append(results, ConversationWithUnread{
			Conversation: doc,
			UnreadCount:  i64ToU64Clamped(unreadI64),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return results, nil
}

// ListConversationsForUser lists up to limit conversations for userID sorted newest-activity-first.
func ListConversationsForUser(
	ctx context.Context,
	q base.DBTX,
	userID uuid.UUID,
	limit int64,
) ([]ConversationWithUnread, *apperr.AppError) {
	return ListConversationsForUserClient(ctx, q, userID, limit)
}

// CountTotalUnreadClient counts total unread messages across ALL conversations for userID.
func CountTotalUnreadClient(ctx context.Context, q base.DBTX, userID uuid.UUID) (uint64, *apperr.AppError) {
	var count int64
	err := q.QueryRow(
		ctx,
		"SELECT COUNT(msg.id)::BIGINT "+
			"FROM chat_members m "+
			"JOIN chat_messages msg "+
			"ON msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			"WHERE m.user_id = $1",
		userID,
	).Scan(&count)
	if err != nil {
		return 0, apperr.Internal(err.Error())
	}
	return i64ToU64Clamped(count), nil
}

// CountTotalUnread counts total unread messages across ALL conversations for userID.
func CountTotalUnread(ctx context.Context, q base.DBTX, userID uuid.UUID) (uint64, *apperr.AppError) {
	return CountTotalUnreadClient(ctx, q, userID)
}

// CountTotalUnreadForUsersClient batch-computes total unread messages across all conversations for userIDs.
func CountTotalUnreadForUsersClient(
	ctx context.Context,
	q base.DBTX,
	userIDs []uuid.UUID,
) (map[uuid.UUID]uint64, *apperr.AppError) {
	counts := make(map[uuid.UUID]uint64)
	if len(userIDs) == 0 {
		return counts, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT m.user_id, COUNT(msg.id)::BIGINT AS unread_count "+
			"FROM chat_members m "+
			"JOIN chat_messages msg "+
			"ON msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			"WHERE m.user_id = ANY($1) "+
			"GROUP BY m.user_id",
		userIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			uid uuid.UUID
			cnt int64
		)
		if err := rows.Scan(&uid, &cnt); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		counts[uid] = i64ToU64Clamped(cnt)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return counts, nil
}

// CountTotalUnreadForUsers batch-computes total unread messages across all conversations for userIDs.
func CountTotalUnreadForUsers(
	ctx context.Context,
	q base.DBTX,
	userIDs []uuid.UUID,
) (map[uuid.UUID]uint64, *apperr.AppError) {
	return CountTotalUnreadForUsersClient(ctx, q, userIDs)
}

// CountConvAndTotalUnreadForUsersClient batch-computes per-conversation and total unread counts
// for each user in userIDs in a single roundtrip.
func CountConvAndTotalUnreadForUsersClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	userIDs []uuid.UUID,
) (map[uuid.UUID]UnreadCounts, *apperr.AppError) {
	counts := make(map[uuid.UUID]UnreadCounts)
	if len(userIDs) == 0 {
		return counts, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT m.user_id, "+
			"COUNT(msg.id) FILTER (WHERE m.conversation_id = $1)::BIGINT AS conv_unread, "+
			"COUNT(msg.id)::BIGINT AS total_unread "+
			"FROM chat_members m "+
			"JOIN chat_messages msg "+
			"ON msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			"WHERE m.user_id = ANY($2) "+
			"GROUP BY m.user_id",
		conversationID,
		userIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			uid      uuid.UUID
			convCnt  int64
			totalCnt int64
		)
		if err := rows.Scan(&uid, &convCnt, &totalCnt); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		counts[uid] = UnreadCounts{
			Conversation: i64ToU64Clamped(convCnt),
			Total:        i64ToU64Clamped(totalCnt),
		}
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return counts, nil
}

// CountUnreadPerMemberClient computes unread message count within conversationID for each member.
func CountUnreadPerMemberClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
) (map[uuid.UUID]uint64, *apperr.AppError) {
	counts := make(map[uuid.UUID]uint64)
	rows, err := q.Query(
		ctx,
		"SELECT m.user_id, COUNT(msg.id)::BIGINT AS unread_count "+
			"FROM chat_members m "+
			"JOIN chat_messages msg "+
			"ON msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			"WHERE m.conversation_id = $1 "+
			"GROUP BY m.user_id",
		conversationID,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			uid uuid.UUID
			cnt int64
		)
		if err := rows.Scan(&uid, &cnt); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		counts[uid] = i64ToU64Clamped(cnt)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return counts, nil
}

// CountUnreadPerMember computes unread message count within conversationID for each member.
func CountUnreadPerMember(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
) (map[uuid.UUID]uint64, *apperr.AppError) {
	return CountUnreadPerMemberClient(ctx, q, conversationID)
}

// FindOrCreateDirect atomically finds or creates the unique direct conversation between callerID and peerID.
// Returns (conversationID, createdNow, err).
func FindOrCreateDirect(
	ctx context.Context,
	db TxBeginner,
	callerID, peerID uuid.UUID,
) (uuid.UUID, bool, *apperr.AppError) {
	pairKey := DirectPairKey(callerID, peerID)
	candidateID := base.GenerateUUID()

	tx, err := db.Begin(ctx)
	if err != nil {
		return uuid.Nil, false, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var convID uuid.UUID
	err = tx.QueryRow(
		ctx,
		"INSERT INTO chat_conversations ( "+
			"id, kind, title, direct_pair_key, creator_id, last_message_preview, "+
			"last_message_at, created_at, updated_at "+
			") VALUES ( "+
			"$1, 'direct', '', $2, $3, '', "+
			"clock_timestamp(), clock_timestamp(), clock_timestamp() "+
			") "+
			"ON CONFLICT (direct_pair_key) WHERE direct_pair_key IS NOT NULL DO NOTHING "+
			"RETURNING id",
		candidateID,
		pairKey,
		callerID,
	).Scan(&convID)
	if err == nil {
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) "+
				"VALUES "+
				"($1, $2, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond'), "+
				"($1, $3, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond') "+
				"ON CONFLICT (conversation_id, user_id) DO NOTHING",
			convID,
			callerID,
			peerID,
		); err != nil {
			return uuid.Nil, false, apperr.Internal(err.Error())
		}
		if err := tx.Commit(ctx); err != nil {
			return uuid.Nil, false, apperr.Internal(err.Error())
		}
		return convID, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, apperr.Internal(err.Error())
	}

	err = tx.QueryRow(
		ctx,
		"SELECT id FROM chat_conversations WHERE direct_pair_key = $1 LIMIT 1",
		pairKey,
	).Scan(&convID)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, apperr.Internal("Direct conversation lookup failed after unique conflict")
	}
	if err != nil {
		return uuid.Nil, false, apperr.Internal(err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, false, apperr.Internal(err.Error())
	}
	return convID, false, nil
}

// CreateGroup atomically creates a new group conversation with creatorID ("admin") and otherMemberIDs ("member").
func CreateGroup(
	ctx context.Context,
	db TxBeginner,
	creatorID uuid.UUID,
	title string,
	otherMemberIDs []uuid.UUID,
) (uuid.UUID, *apperr.AppError) {
	convID := base.GenerateUUID()

	tx, err := db.Begin(ctx)
	if err != nil {
		return uuid.Nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(
		ctx,
		"INSERT INTO chat_conversations ( "+
			"id, kind, title, direct_pair_key, creator_id, last_message_preview, "+
			"last_message_at, created_at, updated_at "+
			") VALUES ( "+
			"$1, 'group', $2, NULL, $3, '', "+
			"clock_timestamp(), clock_timestamp(), clock_timestamp() "+
			")",
		convID,
		title,
		creatorID,
	); err != nil {
		return uuid.Nil, apperr.Internal(err.Error())
	}

	if _, err := tx.Exec(
		ctx,
		"INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) "+
			"VALUES ($1, $2, 'admin', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond') "+
			"ON CONFLICT (conversation_id, user_id) DO NOTHING",
		convID,
		creatorID,
	); err != nil {
		return uuid.Nil, apperr.Internal(err.Error())
	}

	for _, memberID := range otherMemberIDs {
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) "+
				"VALUES ($1, $2, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond') "+
				"ON CONFLICT (conversation_id, user_id) DO NOTHING",
			convID,
			memberID,
		); err != nil {
			return uuid.Nil, apperr.Internal(err.Error())
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, apperr.Internal(err.Error())
	}
	return convID, nil
}

// AddMembers adds one or more users to an existing group conversation atomically.
func AddMembers(
	ctx context.Context,
	db TxBeginner,
	conversationID uuid.UUID,
	userIDs []uuid.UUID,
) *apperr.AppError {
	tx, err := db.Begin(ctx)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, uid := range userIDs {
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) "+
				"VALUES ($1, $2, 'member', clock_timestamp(), clock_timestamp()) "+
				"ON CONFLICT (conversation_id, user_id) DO NOTHING",
			conversationID,
			uid,
		); err != nil {
			return apperr.Internal(err.Error())
		}
	}

	if _, err := tx.Exec(
		ctx,
		"UPDATE chat_conversations SET updated_at = clock_timestamp() WHERE id = $1",
		conversationID,
	); err != nil {
		return apperr.Internal(err.Error())
	}

	if err := tx.Commit(ctx); err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// UpdateGroupAvatarClient updates a group conversation's avatar_url (use "" to clear) and bumps
// updated_at = NOW(). Returns (nil, nil) if the conversation does not exist or is not a "group".
func UpdateGroupAvatarClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	avatarURL string,
) (*ChatConversationDoc, *apperr.AppError) {
	sql := "UPDATE chat_conversations " +
		"SET avatar_url = $2, updated_at = NOW() " +
		"WHERE id = $1 AND kind = 'group' " +
		"RETURNING " + conversationSelectColumns
	doc, err := scanConversationRow(q.QueryRow(ctx, sql, conversationID, avatarURL))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// ClearGroupAvatarClient clears a group conversation's avatar_url (sets it to "") and bumps updated_at = NOW().
// Returns (nil, nil) if the conversation does not exist or is not a "group".
func ClearGroupAvatarClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
) (*ChatConversationDoc, *apperr.AppError) {
	return UpdateGroupAvatarClient(ctx, q, conversationID, "")
}

// UpdateMemberNicknameClient atomically updates memberUserID's nickname inside a group conversation
// and bumps chat_conversations.updated_at = NOW(). Returns (nil, nil) if memberUserID is not a
// member of conversationID (or the conversation is not a "group", rolling back the nickname update).
func UpdateMemberNicknameClient(
	ctx context.Context,
	db TxBeginner,
	conversationID, memberUserID uuid.UUID,
	nickname string,
) (*ChatConversationDoc, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var updatedUserID uuid.UUID
	err = tx.QueryRow(
		ctx,
		"UPDATE chat_members "+
			"SET nickname = $3 "+
			"WHERE conversation_id = $1 AND user_id = $2 "+
			"RETURNING user_id",
		conversationID,
		memberUserID,
		nickname,
	).Scan(&updatedUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}

	convSQL := "UPDATE chat_conversations " +
		"SET updated_at = NOW() " +
		"WHERE id = $1 AND kind = 'group' " +
		"RETURNING " + conversationSelectColumns
	doc, err := scanConversationRow(tx.QueryRow(ctx, convSQL, conversationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// GetMemberNicknameClient fetches a member's non-empty nickname within conversationID,
// or (nil, nil) if unset or not a member.
func GetMemberNicknameClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, userID uuid.UUID,
) (*string, *apperr.AppError) {
	var raw string
	err := q.QueryRow(
		ctx,
		"SELECT nickname FROM chat_members WHERE conversation_id = $1 AND user_id = $2 LIMIT 1",
		conversationID,
		userID,
	).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return nonEmptyTrimmedPtr(raw), nil
}

// MarkReadClient marks all messages in conversationID as read for userID and returns the new last_read_at.
func MarkReadClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, userID uuid.UUID,
) (*time.Time, *apperr.AppError) {
	var lastReadAt time.Time
	err := q.QueryRow(
		ctx,
		"UPDATE chat_members "+
			"SET last_read_at = GREATEST( "+
			"clock_timestamp(), "+
			"COALESCE( "+
			"(SELECT MAX(created_at) FROM chat_messages WHERE conversation_id = $1), "+
			"clock_timestamp() "+
			") "+
			") "+
			"WHERE conversation_id = $1 AND user_id = $2 "+
			"RETURNING last_read_at",
		conversationID,
		userID,
	).Scan(&lastReadAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	utc := lastReadAt.UTC()
	return &utc, nil
}

// MarkRead marks all messages in conversationID as read for userID and returns the new last_read_at.
func MarkRead(
	ctx context.Context,
	q base.DBTX,
	conversationID, userID uuid.UUID,
) (*time.Time, *apperr.AppError) {
	return MarkReadClient(ctx, q, conversationID, userID)
}

func scanMessageRow(row pgx.Row) (*ChatMessageDoc, error) {
	var m ChatMessageDoc
	err := row.Scan(
		&m.ID,
		&m.ConversationID,
		&m.SenderID,
		&m.SenderUsername,
		&m.SenderFullName,
		&m.SenderAvatarURL,
		&m.Content,
		&m.SharedPostID,
		&m.SharedPostSlug,
		&m.SharedPostTitle,
		&m.SharedPostDescription,
		&m.SharedPostImage,
		&m.SharedPostCategories,
		&m.SharedPostAuthorUsername,
		&m.SharedPostAuthorFullName,
		&m.StickerPackID,
		&m.StickerID,
		&m.ReplyToMessageID,
		&m.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	m.SharedPostCategories = cloneNonNilStrings(m.SharedPostCategories)
	m.CreatedAt = m.CreatedAt.UTC()
	return &m, nil
}

// ToViewJSON builds the REST/SSE JSON DTO using stickers.DefaultStickerBaseURL.
func (m *ChatMessageDoc) ToViewJSON() ChatMessageViewJSON {
	return m.ToViewJSONWithStickerBase(stickers.DefaultStickerBaseURL)
}

// ToViewJSONWithStickerBase builds the REST/SSE JSON DTO with an explicit sticker CDN base URL.
func (m *ChatMessageDoc) ToViewJSONWithStickerBase(stickerBaseURL string) ChatMessageViewJSON {
	return m.ToViewJSONWithExtras([]ChatAttachmentViewJSON{}, []ChatReactionSummaryJSON{}, stickerBaseURL)
}

// ToViewJSONWithExtras builds the REST/SSE JSON DTO with attached files, reaction summaries,
// and in-memory sticker hydration (zero extra SQL joins).
func (m *ChatMessageDoc) ToViewJSONWithExtras(
	attachments []ChatAttachmentViewJSON,
	reactions []ChatReactionSummaryJSON,
	stickerBaseURL string,
) ChatMessageViewJSON {
	return m.ToViewJSONFull(nil, attachments, reactions, stickerBaseURL)
}

// ToReplyPreviewJSON builds a compact Teams-style snapshot of this message when quoted by another message.
func (m *ChatMessageDoc) ToReplyPreviewJSON(
	senderNickname *string,
	attachments []ChatAttachmentViewJSON,
	stickerBaseURL string,
) ChatReplyPreviewJSON {
	senderFullName := m.SenderFullName
	if strings.TrimSpace(senderFullName) == "" {
		senderFullName = m.SenderUsername
	}
	var normalizedNickname *string
	if senderNickname != nil {
		normalizedNickname = nonEmptyTrimmedPtr(*senderNickname)
	}
	var sharedPostTitle *string
	if m.SharedPostTitle != nil {
		sharedPostTitle = nonEmptyTrimmedPtr(*m.SharedPostTitle)
	}
	var firstAttachment *ChatReplyAttachmentPreviewJSON
	if len(attachments) > 0 {
		first := attachments[0]
		firstAttachment = &ChatReplyAttachmentPreviewJSON{
			ID:          first.ID,
			FileName:    first.FileName,
			MimeType:    first.MimeType,
			Kind:        first.Kind,
			DownloadURL: first.DownloadURL,
		}
	}
	return ChatReplyPreviewJSON{
		ID: m.ID,
		Sender: ChatMessageSenderJSON{
			ID:        m.SenderID,
			Username:  m.SenderUsername,
			FullName:  senderFullName,
			AvatarURL: user.SanitizeImageURL(m.SenderAvatarURL),
			Nickname:  normalizedNickname,
		},
		Content:         m.Content,
		CreatedAt:       base.FormatJSISO(m.CreatedAt),
		Sticker:         stickers.HydrateChatSticker(m.StickerPackID, m.StickerID, stickerBaseURL),
		SharedPostTitle: sharedPostTitle,
		AttachmentCount: len(attachments),
		FirstAttachment: firstAttachment,
	}
}

// ToViewJSONFull builds the REST/SSE JSON DTO with hydrated conversation-scoped senderNickname,
// attached files, reaction summaries, and in-memory sticker hydration.
func (m *ChatMessageDoc) ToViewJSONFull(
	senderNickname *string,
	attachments []ChatAttachmentViewJSON,
	reactions []ChatReactionSummaryJSON,
	stickerBaseURL string,
) ChatMessageViewJSON {
	return m.ToViewJSONWithReply(senderNickname, attachments, reactions, nil, stickerBaseURL)
}

// ToViewJSONWithReply builds the REST/SSE JSON DTO with hydrated conversation-scoped senderNickname,
// attached files, reaction summaries, optional reply preview, and in-memory sticker hydration.
func (m *ChatMessageDoc) ToViewJSONWithReply(
	senderNickname *string,
	attachments []ChatAttachmentViewJSON,
	reactions []ChatReactionSummaryJSON,
	replyTo *ChatReplyPreviewJSON,
	stickerBaseURL string,
) ChatMessageViewJSON {
	senderFullName := m.SenderFullName
	if strings.TrimSpace(senderFullName) == "" {
		senderFullName = m.SenderUsername
	}
	var normalizedNickname *string
	if senderNickname != nil {
		normalizedNickname = nonEmptyTrimmedPtr(*senderNickname)
	}

	hasSharedPost := m.SharedPostID != nil || (m.SharedPostSlug != nil && *m.SharedPostSlug != "")
	var sharedPost *SharedPostPreviewJSON
	if hasSharedPost {
		authorUsername := derefOrEmpty(m.SharedPostAuthorUsername)
		authorFullName := derefOrEmpty(m.SharedPostAuthorFullName)
		if strings.TrimSpace(authorFullName) == "" {
			authorFullName = authorUsername
		}
		sharedID := uuid.Nil
		if m.SharedPostID != nil {
			sharedID = *m.SharedPostID
		}
		sharedPost = &SharedPostPreviewJSON{
			ID:             sharedID,
			Slug:           derefOrEmpty(m.SharedPostSlug),
			Title:          derefOrEmpty(m.SharedPostTitle),
			Description:    derefOrEmpty(m.SharedPostDescription),
			Image:          user.SanitizeImageURL(derefOrEmpty(m.SharedPostImage)),
			Categories:     cloneNonNilStrings(m.SharedPostCategories),
			AuthorUsername: authorUsername,
			AuthorFullName: authorFullName,
		}
	}

	sticker := stickers.HydrateChatSticker(m.StickerPackID, m.StickerID, stickerBaseURL)

	if attachments == nil {
		attachments = []ChatAttachmentViewJSON{}
	}
	if reactions == nil {
		reactions = []ChatReactionSummaryJSON{}
	}

	return ChatMessageViewJSON{
		ID:             m.ID,
		ConversationID: m.ConversationID,
		Sender: ChatMessageSenderJSON{
			ID:        m.SenderID,
			Username:  m.SenderUsername,
			FullName:  senderFullName,
			AvatarURL: user.SanitizeImageURL(m.SenderAvatarURL),
			Nickname:  normalizedNickname,
		},
		Content:          m.Content,
		SharedPost:       sharedPost,
		Sticker:          sticker,
		Attachments:      attachments,
		Reactions:        reactions,
		ReplyToMessageID: cloneUUIDPtr(m.ReplyToMessageID),
		ReplyTo:          cloneReplyPreviewPtr(replyTo),
		CreatedAt:        base.FormatJSISO(m.CreatedAt),
	}
}

// ResolveReplyTargetClient validates that replyID exists strictly inside conversationID and
// returns the target message along with its ordered attachments, or HTTP 400 when missing or
// belonging to another conversation.
func ResolveReplyTargetClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, replyID uuid.UUID,
) (*ChatMessageDoc, []ChatAttachmentViewJSON, *apperr.AppError) {
	if replyID == uuid.Nil {
		return nil, nil, apperr.StatusMessage(http.StatusBadRequest, "Quoted message not found in this conversation")
	}
	sql := "SELECT " + messageSelectColumnsJoined + " " +
		"FROM chat_messages m " +
		"LEFT JOIN users u ON u.id = m.sender_id " +
		"WHERE m.id = $1 AND m.conversation_id = $2 " +
		"LIMIT 1"
	doc, err := scanMessageRow(q.QueryRow(ctx, sql, replyID, conversationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, apperr.StatusMessage(http.StatusBadRequest, "Quoted message not found in this conversation")
	}
	if err != nil {
		return nil, nil, apperr.Internal(err.Error())
	}
	attachmentsMap, appErr := ListAttachmentsForMessagesClient(ctx, q, []uuid.UUID{doc.ID})
	if appErr != nil {
		return nil, nil, appErr
	}
	return doc, attachmentsMap[doc.ID], nil
}

// ListReplyPreviewsForMessagesClient batch-loads reply preview snapshots for replyIDs strictly
// scoped to conversationID in O(1) queries (1 query for messages + 1 query for attachments).
func ListReplyPreviewsForMessagesClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	replyIDs []uuid.UUID,
	nicknameByUser map[uuid.UUID]string,
	stickerBaseURL string,
) (map[uuid.UUID]ChatReplyPreviewJSON, *apperr.AppError) {
	previews := make(map[uuid.UUID]ChatReplyPreviewJSON)
	if len(replyIDs) == 0 {
		return previews, nil
	}
	seen := make(map[uuid.UUID]struct{}, len(replyIDs))
	uniqueIDs := make([]uuid.UUID, 0, len(replyIDs))
	for _, id := range replyIDs {
		if id == uuid.Nil {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return previews, nil
	}

	sql := "SELECT " + messageSelectColumnsJoined + " " +
		"FROM chat_messages m " +
		"LEFT JOIN users u ON u.id = m.sender_id " +
		"WHERE m.conversation_id = $1 AND m.id = ANY($2)"
	rows, err := q.Query(ctx, sql, conversationID, uniqueIDs)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	docs := make([]ChatMessageDoc, 0, len(uniqueIDs))
	foundIDs := make([]uuid.UUID, 0, len(uniqueIDs))
	for rows.Next() {
		doc, scanErr := scanMessageRow(rows)
		if scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		docs = append(docs, *doc)
		foundIDs = append(foundIDs, doc.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	if len(docs) == 0 {
		return previews, nil
	}

	attachmentsMap, appErr := ListAttachmentsForMessagesClient(ctx, q, foundIDs)
	if appErr != nil {
		return nil, appErr
	}

	for i := range docs {
		doc := &docs[i]
		var senderNickname *string
		if nicknameByUser != nil {
			if nick, ok := nicknameByUser[doc.SenderID]; ok {
				n := nick
				senderNickname = &n
			}
		}
		previews[doc.ID] = doc.ToReplyPreviewJSON(senderNickname, attachmentsMap[doc.ID], stickerBaseURL)
	}
	return previews, nil
}

// FindMessageByIDClient finds a single chat message by UUID messageID using an existing client.
func FindMessageByIDClient(ctx context.Context, q base.DBTX, messageID uuid.UUID) (*ChatMessageDoc, *apperr.AppError) {
	sql := "SELECT " + messageSelectColumnsJoined + " FROM chat_messages m LEFT JOIN users u ON u.id = m.sender_id WHERE m.id = $1 LIMIT 1"
	doc, err := scanMessageRow(q.QueryRow(ctx, sql, messageID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// ListRecentMessagesClient fetches the latest limit messages (clamped to [1, 200]) for
// conversationID ordered chronologically (created_at ASC, id ASC).
func ListRecentMessagesClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	limit int64,
) ([]ChatMessageDoc, *apperr.AppError) {
	clampedLimit := clampInt64(limit, 1, 200)
	sql := "SELECT * FROM ( " +
		"SELECT " + messageSelectColumnsJoined + " " +
		"FROM chat_messages m " +
		"LEFT JOIN users u ON u.id = m.sender_id " +
		"WHERE m.conversation_id = $1 " +
		"ORDER BY m.created_at DESC, m.id DESC " +
		"LIMIT $2 " +
		") recent " +
		"ORDER BY recent.created_at ASC, recent.id ASC"
	rows, err := q.Query(ctx, sql, conversationID, clampedLimit)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []ChatMessageDoc{}
	for rows.Next() {
		doc, err := scanMessageRow(rows)
		if err != nil {
			return nil, apperr.Internal(err.Error())
		}
		out = append(out, *doc)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// ListRecentMessages fetches the latest limit messages for conversationID ordered chronologically.
func ListRecentMessages(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	limit int64,
) ([]ChatMessageDoc, *apperr.AppError) {
	return ListRecentMessagesClient(ctx, q, conversationID, limit)
}

// InsertMessageAndTouchConversationClient inserts a new chat message, locks and updates
// chat_conversations.last_message_*, and bumps sender's last_read_at atomically inside a single
// writable CTE statement (1 DB roundtrip).
func InsertMessageAndTouchConversationClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	sender *ChatUserDirectoryJSON,
	content string,
	sharedPost *SharedPostInsert,
	sticker *stickers.StickerSpec,
	replyToMessageID *uuid.UUID,
	preview string,
) (*ChatMessageDoc, *ChatConversationDoc, *apperr.AppError) {
	msgID := base.GenerateUUID()
	var (
		sharedPostID             *uuid.UUID
		sharedPostSlug           *string
		sharedPostTitle          *string
		sharedPostDescription    *string
		sharedPostImage          *string
		sharedPostCategories     = []string{}
		sharedPostAuthorUsername *string
		sharedPostAuthorFullName *string
		stickerPackID            *string
		stickerID                *string
	)
	if sharedPost != nil {
		id := sharedPost.ID
		sharedPostID = &id
		sharedPostSlug = &sharedPost.Slug
		sharedPostTitle = &sharedPost.Title
		sharedPostDescription = &sharedPost.Description
		sharedPostImage = &sharedPost.Image
		sharedPostCategories = cloneNonNilStrings(sharedPost.Categories)
		sharedPostAuthorUsername = &sharedPost.AuthorUsername
		sharedPostAuthorFullName = &sharedPost.AuthorFullName
	}
	if sticker != nil {
		packID := sticker.PackID
		sID := sticker.ID
		stickerPackID = &packID
		stickerID = &sID
	}

	sql := "WITH prev_max AS ( " +
		"SELECT MAX(created_at) AS max_created_at " +
		"FROM chat_messages " +
		"WHERE conversation_id = $2::uuid " +
		"), " +
		"updated_conv AS ( " +
		"UPDATE chat_conversations c " +
		"SET last_message_id = $1::uuid, " +
		"last_message_preview = $19::text, " +
		"last_message_sender_id = $3::uuid, " +
		"last_message_at = GREATEST( " +
		"statement_timestamp(), " +
		"COALESCE(c.last_message_at + INTERVAL '1 microsecond', statement_timestamp()), " +
		"COALESCE(pm.max_created_at + INTERVAL '1 microsecond', statement_timestamp()) " +
		"), " +
		"updated_at = GREATEST( " +
		"statement_timestamp(), " +
		"COALESCE(c.last_message_at + INTERVAL '1 microsecond', statement_timestamp()), " +
		"COALESCE(pm.max_created_at + INTERVAL '1 microsecond', statement_timestamp()) " +
		") " +
		"FROM prev_max pm " +
		"WHERE c.id = $2::uuid " +
		"RETURNING c.id AS conv_id, " +
		"c.kind AS conv_kind, " +
		"c.title AS conv_title, " +
		"c.avatar_url AS conv_avatar_url, " +
		"c.last_message_preview AS conv_last_message_preview, " +
		"c.last_message_sender_id AS conv_last_message_sender_id, " +
		"c.last_message_at AS conv_last_message_at, " +
		"c.created_at AS conv_created_at, " +
		"c.updated_at AS conv_updated_at " +
		"), " +
		"inserted_msg AS ( " +
		"INSERT INTO chat_messages ( " +
		"id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url, " +
		"content, shared_post_id, shared_post_slug, shared_post_title, shared_post_description, " +
		"shared_post_image, shared_post_categories, shared_post_author_username, " +
		"shared_post_author_full_name, sticker_pack_id, sticker_id, reply_to_message_id, created_at " +
		") " +
		"SELECT " +
		"$1::uuid, uc.conv_id, $3::uuid, $4::text, $5::text, $6::text, " +
		"$7::text, $8::uuid, $9::text, $10::text, $11::text, " +
		"$12::text, $13::text[], $14::text, " +
		"$15::text, $16::text, $17::text, $18::uuid, " +
		"uc.conv_last_message_at " +
		"FROM updated_conv uc " +
		"RETURNING " + messageSelectColumns + " " +
		"), " +
		"updated_member AS ( " +
		"UPDATE chat_members cm " +
		"SET last_read_at = GREATEST(cm.last_read_at, uc.conv_last_message_at) " +
		"FROM updated_conv uc " +
		"WHERE cm.conversation_id = uc.conv_id AND cm.user_id = $3::uuid " +
		"RETURNING cm.last_read_at " +
		") " +
		"SELECT im.id, im.conversation_id, im.sender_id, im.sender_username, " +
		"im.sender_full_name, im.sender_avatar_url, im.content, " +
		"im.shared_post_id, im.shared_post_slug, im.shared_post_title, " +
		"im.shared_post_description, im.shared_post_image, im.shared_post_categories, " +
		"im.shared_post_author_username, im.shared_post_author_full_name, " +
		"im.sticker_pack_id, im.sticker_id, im.reply_to_message_id, im.created_at, " +
		"uc.conv_id, uc.conv_kind, uc.conv_title, uc.conv_avatar_url, " +
		"uc.conv_last_message_preview, uc.conv_last_message_sender_id, " +
		"uc.conv_last_message_at, uc.conv_created_at, uc.conv_updated_at " +
		"FROM inserted_msg im " +
		"JOIN updated_conv uc ON uc.conv_id = im.conversation_id"

	var (
		doc         ChatMessageDoc
		updatedConv ChatConversationDoc
	)
	err := q.QueryRow(
		ctx,
		sql,
		msgID,
		conversationID,
		sender.ID,
		sender.Username,
		sender.FullName,
		sender.AvatarURL,
		content,
		sharedPostID,
		sharedPostSlug,
		sharedPostTitle,
		sharedPostDescription,
		sharedPostImage,
		sharedPostCategories,
		sharedPostAuthorUsername,
		sharedPostAuthorFullName,
		stickerPackID,
		stickerID,
		replyToMessageID,
		preview,
	).Scan(
		&doc.ID,
		&doc.ConversationID,
		&doc.SenderID,
		&doc.SenderUsername,
		&doc.SenderFullName,
		&doc.SenderAvatarURL,
		&doc.Content,
		&doc.SharedPostID,
		&doc.SharedPostSlug,
		&doc.SharedPostTitle,
		&doc.SharedPostDescription,
		&doc.SharedPostImage,
		&doc.SharedPostCategories,
		&doc.SharedPostAuthorUsername,
		&doc.SharedPostAuthorFullName,
		&doc.StickerPackID,
		&doc.StickerID,
		&doc.ReplyToMessageID,
		&doc.CreatedAt,
		&updatedConv.ID,
		&updatedConv.Kind,
		&updatedConv.Title,
		&updatedConv.AvatarURL,
		&updatedConv.LastMessagePreview,
		&updatedConv.LastMessageSenderID,
		&updatedConv.LastMessageAt,
		&updatedConv.CreatedAt,
		&updatedConv.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
	}
	if isReplyTargetFKError(err) {
		return nil, nil, apperr.StatusMessage(http.StatusBadRequest, "Quoted message not found in this conversation")
	}
	if err != nil {
		return nil, nil, apperr.Internal(err.Error())
	}
	doc.SharedPostCategories = cloneNonNilStrings(doc.SharedPostCategories)
	doc.CreatedAt = doc.CreatedAt.UTC()
	updatedConv.LastMessageAt = updatedConv.LastMessageAt.UTC()
	updatedConv.CreatedAt = updatedConv.CreatedAt.UTC()
	updatedConv.UpdatedAt = updatedConv.UpdatedAt.UTC()
	return &doc, &updatedConv, nil
}

// InsertMessageWithAttachmentsAndTouchConversationClient atomically inserts a chat message together
// with attachments, updates chat_conversations.last_message_*, and bumps sender's last_read_at
// inside one PostgreSQL transaction.
func InsertMessageWithAttachmentsAndTouchConversationClient(
	ctx context.Context,
	db TxBeginner,
	conversationID uuid.UUID,
	sender *ChatUserDirectoryJSON,
	content, preview string,
	replyToMessageID *uuid.UUID,
	attachments []ChatAttachmentInsert,
) (*ChatMessageDoc, *ChatConversationDoc, []ChatAttachmentDoc, *apperr.AppError) {
	msgID := base.GenerateUUID()
	emptyCategories := []string{}
	var (
		noneUUID *uuid.UUID
		noneStr  *string
	)

	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, nil, nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lockedID uuid.UUID
	err = tx.QueryRow(
		ctx,
		"SELECT id FROM chat_conversations WHERE id = $1 FOR UPDATE",
		conversationID,
	).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil, apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
	}
	if err != nil {
		return nil, nil, nil, apperr.Internal(err.Error())
	}

	msgSQL := "INSERT INTO chat_messages ( " +
		"id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url, " +
		"content, shared_post_id, shared_post_slug, shared_post_title, shared_post_description, " +
		"shared_post_image, shared_post_categories, shared_post_author_username, " +
		"shared_post_author_full_name, reply_to_message_id, created_at " +
		") VALUES ( " +
		"$1, $2, $3, $4, $5, $6, " +
		"$7, $8, $9, $10, $11, " +
		"$12, $13, $14, " +
		"$15, $16, " +
		"GREATEST( " +
		"clock_timestamp(), " +
		"COALESCE( " +
		"(SELECT MAX(created_at) + INTERVAL '1 microsecond' FROM chat_messages WHERE conversation_id = $2), " +
		"clock_timestamp() " +
		") " +
		") " +
		") " +
		"RETURNING " + messageSelectColumns
	doc, err := scanMessageRow(tx.QueryRow(
		ctx,
		msgSQL,
		msgID,
		conversationID,
		sender.ID,
		sender.Username,
		sender.FullName,
		sender.AvatarURL,
		content,
		noneUUID,
		noneStr,
		noneStr,
		noneStr,
		noneStr,
		emptyCategories,
		noneStr,
		noneStr,
		replyToMessageID,
	))
	if isReplyTargetFKError(err) {
		return nil, nil, nil, apperr.StatusMessage(http.StatusBadRequest, "Quoted message not found in this conversation")
	}
	if err != nil {
		return nil, nil, nil, apperr.Internal(err.Error())
	}

	attSQL := "INSERT INTO chat_attachments ( " +
		"id, conversation_id, message_id, uploader_id, storage_backend, storage_bucket, " +
		"storage_key, file_name, mime_type, size_bytes, kind, created_at " +
		") VALUES ( " +
		"$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, clock_timestamp() " +
		") " +
		"RETURNING " + attachmentSelectColumns
	insertedAttachments := make([]ChatAttachmentDoc, 0, len(attachments))
	for i := range attachments {
		att := &attachments[i]
		attDoc, err := scanAttachmentRow(tx.QueryRow(
			ctx,
			attSQL,
			att.ID,
			conversationID,
			doc.ID,
			sender.ID,
			att.StorageBackend,
			att.StorageBucket,
			att.StorageKey,
			att.FileName,
			att.MimeType,
			att.SizeBytes,
			att.Kind,
		))
		if err != nil {
			return nil, nil, nil, apperr.Internal(err.Error())
		}
		insertedAttachments = append(insertedAttachments, *attDoc)
	}

	updateConvSQL := "UPDATE chat_conversations " +
		"SET last_message_id = $2, " +
		"last_message_preview = $3, " +
		"last_message_sender_id = $4, " +
		"last_message_at = $5, " +
		"updated_at = $5 " +
		"WHERE id = $1 " +
		"RETURNING " + conversationSelectColumns
	updatedConv, err := scanConversationRow(tx.QueryRow(
		ctx,
		updateConvSQL,
		conversationID,
		doc.ID,
		preview,
		sender.ID,
		doc.CreatedAt,
	))
	if err != nil {
		return nil, nil, nil, apperr.Internal(err.Error())
	}

	if _, err := tx.Exec(
		ctx,
		"UPDATE chat_members "+
			"SET last_read_at = GREATEST(last_read_at, $3) "+
			"WHERE conversation_id = $1 AND user_id = $2",
		conversationID,
		sender.ID,
		doc.CreatedAt,
	); err != nil {
		return nil, nil, nil, apperr.Internal(err.Error())
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, nil, apperr.Internal(err.Error())
	}
	return doc, updatedConv, insertedAttachments, nil
}

// InsertMessageAndTouchConversation inserts a new chat message, updates conversation metadata,
// and bumps sender's last_read_at atomically (without a sticker).
func InsertMessageAndTouchConversation(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	sender *ChatUserDirectoryJSON,
	content string,
	sharedPost *SharedPostInsert,
	preview string,
) (*ChatMessageDoc, *apperr.AppError) {
	doc, _, appErr := InsertMessageAndTouchConversationClient(
		ctx,
		q,
		conversationID,
		sender,
		content,
		sharedPost,
		nil,
		nil,
		preview,
	)
	if appErr != nil {
		return nil, appErr
	}
	return doc, nil
}

func scanAttachmentRow(row pgx.Row) (*ChatAttachmentDoc, error) {
	var a ChatAttachmentDoc
	err := row.Scan(
		&a.ID,
		&a.ConversationID,
		&a.MessageID,
		&a.UploaderID,
		&a.StorageBackend,
		&a.StorageBucket,
		&a.StorageKey,
		&a.FileName,
		&a.MimeType,
		&a.SizeBytes,
		&a.Kind,
		&a.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if a.StorageBackend == "" {
		a.StorageBackend = "s3"
	}
	if a.Kind == "" {
		a.Kind = "file"
	}
	a.CreatedAt = a.CreatedAt.UTC()
	return &a, nil
}

// ToViewJSON converts ChatAttachmentDoc to its canonical camelCase REST/SSE DTO pointing to
// /api/chat/attachments/{id}/download.
func (a *ChatAttachmentDoc) ToViewJSON() ChatAttachmentViewJSON {
	return ChatAttachmentViewJSON{
		ID:          a.ID,
		FileName:    a.FileName,
		MimeType:    a.MimeType,
		SizeBytes:   a.SizeBytes,
		Kind:        a.Kind,
		DownloadURL: fmt.Sprintf("/api/chat/attachments/%s/download", a.ID),
	}
}

// FindAttachmentByIDClient looks up a single attachment by UUID attachmentID.
func FindAttachmentByIDClient(
	ctx context.Context,
	q base.DBTX,
	attachmentID uuid.UUID,
) (*ChatAttachmentDoc, *apperr.AppError) {
	sql := "SELECT " + attachmentSelectColumns + " FROM chat_attachments WHERE id = $1 LIMIT 1"
	doc, err := scanAttachmentRow(q.QueryRow(ctx, sql, attachmentID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// ListAttachmentsForMessagesClient batch-fetches all attachments for messageIDs in a single flat ANY($1) query.
func ListAttachmentsForMessagesClient(
	ctx context.Context,
	q base.DBTX,
	messageIDs []uuid.UUID,
) (map[uuid.UUID][]ChatAttachmentViewJSON, *apperr.AppError) {
	grouped := make(map[uuid.UUID][]ChatAttachmentViewJSON)
	if len(messageIDs) == 0 {
		return grouped, nil
	}
	sql := "SELECT " + attachmentSelectColumns + " " +
		"FROM chat_attachments " +
		"WHERE message_id = ANY($1) " +
		"ORDER BY created_at ASC, id ASC"
	rows, err := q.Query(ctx, sql, messageIDs)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		doc, err := scanAttachmentRow(rows)
		if err != nil {
			return nil, apperr.Internal(err.Error())
		}
		grouped[doc.MessageID] = append(grouped[doc.MessageID], doc.ToViewJSON())
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return grouped, nil
}

// ListReactionsForMessagesClient batch-fetches all reactions for messageIDs in a single flat ANY($1)
// query and aggregates them into ChatReactionSummaryJSON lists tailored to viewerID.
func ListReactionsForMessagesClient(
	ctx context.Context,
	q base.DBTX,
	messageIDs []uuid.UUID,
	viewerID uuid.UUID,
) (map[uuid.UUID][]ChatReactionSummaryJSON, *apperr.AppError) {
	if len(messageIDs) == 0 {
		return make(map[uuid.UUID][]ChatReactionSummaryJSON), nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT message_id, user_id, emoji, created_at "+
			"FROM chat_message_reactions "+
			"WHERE message_id = ANY($1) "+
			"ORDER BY created_at ASC, emoji ASC, user_id ASC",
		messageIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	rawByMsg := make(map[uuid.UUID][]ReactionRow)
	for rows.Next() {
		var (
			messageID uuid.UUID
			r         ReactionRow
		)
		if err := rows.Scan(&messageID, &r.UserID, &r.Emoji, &r.CreatedAt); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		r.CreatedAt = r.CreatedAt.UTC()
		rawByMsg[messageID] = append(rawByMsg[messageID], r)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}

	grouped := make(map[uuid.UUID][]ChatReactionSummaryJSON, len(rawByMsg))
	for msgID, rawRows := range rawByMsg {
		grouped[msgID] = BuildReactionSummaries(rawRows, viewerID)
	}
	return grouped, nil
}

// ToggleMessageReactionClient atomically toggles (messageID, userID, emoji) inside a PostgreSQL
// transaction, enforcing MaxDistinctReactionsPerMessage (20) on new emojis.
func ToggleMessageReactionClient(
	ctx context.Context,
	db TxBeginner,
	messageID, userID uuid.UUID,
	emoji string,
) (bool, []ChatReactionSummaryJSON, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return false, nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lockedID uuid.UUID
	err = tx.QueryRow(
		ctx,
		"SELECT id FROM chat_messages WHERE id = $1 FOR UPDATE",
		messageID,
	).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, apperr.StatusMessage(http.StatusNotFound, "Message not found")
	}
	if err != nil {
		return false, nil, apperr.Internal(err.Error())
	}

	var deletedEmoji string
	err = tx.QueryRow(
		ctx,
		"DELETE FROM chat_message_reactions "+
			"WHERE message_id = $1 AND user_id = $2 AND emoji = $3 "+
			"RETURNING emoji",
		messageID,
		userID,
		emoji,
	).Scan(&deletedEmoji)

	var reacted bool
	if err == nil {
		reacted = false
	} else if errors.Is(err, pgx.ErrNoRows) {
		var (
			distinctCount int64
			emojiExists   bool
		)
		if err := tx.QueryRow(
			ctx,
			"SELECT COUNT(DISTINCT emoji)::BIGINT AS distinct_count, "+
				"COALESCE(BOOL_OR(emoji = $2), FALSE) AS emoji_exists "+
				"FROM chat_message_reactions "+
				"WHERE message_id = $1",
			messageID,
			emoji,
		).Scan(&distinctCount, &emojiExists); err != nil {
			return false, nil, apperr.Internal(err.Error())
		}
		if !emojiExists && distinctCount >= MaxDistinctReactionsPerMessage {
			return false, nil, apperr.StatusMessage(
				http.StatusBadRequest,
				fmt.Sprintf("Message supports at most %d distinct reactions", MaxDistinctReactionsPerMessage),
			)
		}
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO chat_message_reactions (message_id, user_id, emoji, created_at) "+
				"VALUES ($1, $2, $3, clock_timestamp()) "+
				"ON CONFLICT (message_id, user_id, emoji) DO NOTHING",
			messageID,
			userID,
			emoji,
		); err != nil {
			return false, nil, apperr.Internal(err.Error())
		}
		reacted = true
	} else {
		return false, nil, apperr.Internal(err.Error())
	}

	grouped, appErr := ListReactionsForMessagesClient(ctx, tx, []uuid.UUID{messageID}, userID)
	if appErr != nil {
		return false, nil, appErr
	}
	summaries := grouped[messageID]
	if summaries == nil {
		summaries = []ChatReactionSummaryJSON{}
	}

	if err := tx.Commit(ctx); err != nil {
		return false, nil, apperr.Internal(err.Error())
	}
	return reacted, summaries, nil
}
