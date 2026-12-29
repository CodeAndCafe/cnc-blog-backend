// Package chat provides PostgreSQL chat_conversations, chat_members, chat_messages,
// chat_attachments, and chat_message_reactions models, plain-text sanitizers, camelCase JSON DTOs,
// batch presence hydration helpers, and parameterized query helpers ported from
// rust/app/src/units/util/models/chat.rs.
package chat

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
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
