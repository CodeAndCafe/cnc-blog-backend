package chat

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

func isReplyTargetFKError(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23503" && strings.Contains(toASCIILower(pgErr.ConstraintName), "reply_to_message_id")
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

	insertedAttachments := make([]ChatAttachmentDoc, 0, len(attachments))
	if len(attachments) > 0 {
		attIDs := make([]uuid.UUID, len(attachments))
		backends := make([]string, len(attachments))
		buckets := make([]string, len(attachments))
		keys := make([]string, len(attachments))
		fileNames := make([]string, len(attachments))
		mimeTypes := make([]string, len(attachments))
		sizeBytes := make([]int64, len(attachments))
		kinds := make([]string, len(attachments))
		for i := range attachments {
			att := &attachments[i]
			attIDs[i] = att.ID
			backends[i] = att.StorageBackend
			buckets[i] = att.StorageBucket
			keys[i] = att.StorageKey
			fileNames[i] = att.FileName
			mimeTypes[i] = att.MimeType
			sizeBytes[i] = att.SizeBytes
			kinds[i] = att.Kind
		}

		attSQL := "INSERT INTO chat_attachments ( " +
			"id, conversation_id, message_id, uploader_id, storage_backend, storage_bucket, " +
			"storage_key, file_name, mime_type, size_bytes, kind, created_at " +
			") " +
			"SELECT a.id, $1, $2, $3, a.storage_backend, a.storage_bucket, " +
			"a.storage_key, a.file_name, a.mime_type, a.size_bytes, a.kind, clock_timestamp() " +
			"FROM unnest($4::uuid[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::bigint[], $11::text[]) " +
			"WITH ORDINALITY AS a(id, storage_backend, storage_bucket, storage_key, file_name, mime_type, size_bytes, kind, ord) " +
			"ORDER BY a.ord ASC " +
			"RETURNING " + attachmentSelectColumns
		attRows, err := tx.Query(
			ctx,
			attSQL,
			conversationID,
			doc.ID,
			sender.ID,
			attIDs,
			backends,
			buckets,
			keys,
			fileNames,
			mimeTypes,
			sizeBytes,
			kinds,
		)
		if err != nil {
			return nil, nil, nil, apperr.Internal(err.Error())
		}
		for attRows.Next() {
			attDoc, scanErr := scanAttachmentRow(attRows)
			if scanErr != nil {
				attRows.Close()
				return nil, nil, nil, apperr.Internal(scanErr.Error())
			}
			insertedAttachments = append(insertedAttachments, *attDoc)
		}
		if err := attRows.Err(); err != nil {
			attRows.Close()
			return nil, nil, nil, apperr.Internal(err.Error())
		}
		attRows.Close()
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
