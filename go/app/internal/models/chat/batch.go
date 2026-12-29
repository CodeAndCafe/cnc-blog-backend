package chat

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

// BatchSender is satisfied by *pgxpool.Pool, *pgxpool.Conn, *pgx.Conn, and pgx.Tx.
type BatchSender interface {
	base.DBTX
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// MessageHydrationBatch holds attachments, reactions, and reply previews loaded in 1 pgx.Batch RTT.
type MessageHydrationBatch struct {
	Attachments   map[uuid.UUID][]ChatAttachmentViewJSON
	Reactions     map[uuid.UUID][]ChatReactionSummaryJSON
	ReplyPreviews map[uuid.UUID]ChatReplyPreviewJSON
}

// HydrateMessagesPageBatchClient fetches attachments, reactions, and reply previews (including
// first attachment + attachment count via LATERAL) in a single pgx.Batch network roundtrip.
func HydrateMessagesPageBatchClient(
	ctx context.Context,
	bs BatchSender,
	conversationID uuid.UUID,
	messageIDs []uuid.UUID,
	replyIDs []uuid.UUID,
	viewerID uuid.UUID,
	nicknameByUser map[uuid.UUID]string,
	stickerBaseURL string,
) (MessageHydrationBatch, *apperr.AppError) {
	result := MessageHydrationBatch{
		Attachments:   make(map[uuid.UUID][]ChatAttachmentViewJSON),
		Reactions:     make(map[uuid.UUID][]ChatReactionSummaryJSON),
		ReplyPreviews: make(map[uuid.UUID]ChatReplyPreviewJSON),
	}
	if len(messageIDs) == 0 {
		return result, nil
	}

	seenReply := make(map[uuid.UUID]struct{}, len(replyIDs))
	uniqueReplyIDs := make([]uuid.UUID, 0, len(replyIDs))
	for _, id := range replyIDs {
		if id == uuid.Nil {
			continue
		}
		if _, dup := seenReply[id]; dup {
			continue
		}
		seenReply[id] = struct{}{}
		uniqueReplyIDs = append(uniqueReplyIDs, id)
	}

	var batch pgx.Batch
	batch.Queue(
		"SELECT "+attachmentSelectColumns+" "+
			"FROM chat_attachments "+
			"WHERE message_id = ANY($1) "+
			"ORDER BY created_at ASC, id ASC",
		messageIDs,
	)
	batch.Queue(
		"SELECT message_id, user_id, emoji, created_at "+
			"FROM chat_message_reactions "+
			"WHERE message_id = ANY($1) "+
			"ORDER BY created_at ASC, emoji ASC, user_id ASC",
		messageIDs,
	)
	if len(uniqueReplyIDs) > 0 {
		batch.Queue(
			"SELECT "+messageSelectColumnsJoined+", "+
				"COALESCE(att_agg.cnt, 0)::BIGINT AS attachment_count, "+
				"att_first.id, att_first.file_name, att_first.mime_type, att_first.kind "+
				"FROM chat_messages m "+
				"LEFT JOIN users u ON u.id = m.sender_id "+
				"LEFT JOIN LATERAL ( "+
				"SELECT COUNT(*) AS cnt FROM chat_attachments a WHERE a.message_id = m.id "+
				") att_agg ON TRUE "+
				"LEFT JOIN LATERAL ( "+
				"SELECT a.id, a.file_name, a.mime_type, a.kind "+
				"FROM chat_attachments a "+
				"WHERE a.message_id = m.id "+
				"ORDER BY a.created_at ASC, a.id ASC "+
				"LIMIT 1 "+
				") att_first ON TRUE "+
				"WHERE m.conversation_id = $1 AND m.id = ANY($2)",
			conversationID,
			uniqueReplyIDs,
		)
	}

	br := bs.SendBatch(ctx, &batch)
	defer func() { _ = br.Close() }()

	// 1. Attachments
	attRows, err := br.Query()
	if err != nil {
		return result, apperr.Internal(err.Error())
	}
	for attRows.Next() {
		doc, scanErr := scanAttachmentRow(attRows)
		if scanErr != nil {
			attRows.Close()
			return result, apperr.Internal(scanErr.Error())
		}
		result.Attachments[doc.MessageID] = append(result.Attachments[doc.MessageID], doc.ToViewJSON())
	}
	if err := attRows.Err(); err != nil {
		attRows.Close()
		return result, apperr.Internal(err.Error())
	}
	attRows.Close()

	// 2. Reactions
	rxRows, err := br.Query()
	if err != nil {
		return result, apperr.Internal(err.Error())
	}
	rawByMsg := make(map[uuid.UUID][]ReactionRow)
	for rxRows.Next() {
		var (
			messageID uuid.UUID
			r         ReactionRow
		)
		if scanErr := rxRows.Scan(&messageID, &r.UserID, &r.Emoji, &r.CreatedAt); scanErr != nil {
			rxRows.Close()
			return result, apperr.Internal(scanErr.Error())
		}
		r.CreatedAt = r.CreatedAt.UTC()
		rawByMsg[messageID] = append(rawByMsg[messageID], r)
	}
	if err := rxRows.Err(); err != nil {
		rxRows.Close()
		return result, apperr.Internal(err.Error())
	}
	rxRows.Close()
	for msgID, rawRows := range rawByMsg {
		result.Reactions[msgID] = BuildReactionSummaries(rawRows, viewerID)
	}

	// 3. Reply previews (optional)
	if len(uniqueReplyIDs) > 0 {
		replyRows, err := br.Query()
		if err != nil {
			return result, apperr.Internal(err.Error())
		}
		for replyRows.Next() {
			var (
				m             ChatMessageDoc
				attCount      int64
				firstID       *uuid.UUID
				firstFileName *string
				firstMimeType *string
				firstKind     *string
			)
			if scanErr := replyRows.Scan(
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
				&attCount,
				&firstID,
				&firstFileName,
				&firstMimeType,
				&firstKind,
			); scanErr != nil {
				replyRows.Close()
				return result, apperr.Internal(scanErr.Error())
			}
			m.SharedPostCategories = cloneNonNilStrings(m.SharedPostCategories)
			m.CreatedAt = m.CreatedAt.UTC()

			senderFullName := m.SenderFullName
			if strings.TrimSpace(senderFullName) == "" {
				senderFullName = m.SenderUsername
			}
			var normalizedNickname *string
			if nicknameByUser != nil {
				if nick, ok := nicknameByUser[m.SenderID]; ok {
					normalizedNickname = nonEmptyTrimmedPtr(nick)
				}
			}
			var sharedPostTitle *string
			if m.SharedPostTitle != nil {
				sharedPostTitle = nonEmptyTrimmedPtr(*m.SharedPostTitle)
			}
			var firstAtt *ChatReplyAttachmentPreviewJSON
			if firstID != nil {
				kind := derefOrEmpty(firstKind)
				if kind == "" {
					kind = "file"
				}
				firstAtt = &ChatReplyAttachmentPreviewJSON{
					ID:          *firstID,
					FileName:    derefOrEmpty(firstFileName),
					MimeType:    derefOrEmpty(firstMimeType),
					Kind:        kind,
					DownloadURL: fmt.Sprintf("/api/chat/attachments/%s/download", *firstID),
				}
			}
			result.ReplyPreviews[m.ID] = ChatReplyPreviewJSON{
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
				AttachmentCount: int(attCount),
				FirstAttachment: firstAtt,
			}
		}
		if err := replyRows.Err(); err != nil {
			replyRows.Close()
			return result, apperr.Internal(err.Error())
		}
		replyRows.Close()
	}

	if err := br.Close(); err != nil {
		return result, apperr.Internal(err.Error())
	}
	return result, nil
}

// FindOrCreateDirectBatchResult holds resolved direct conversation IDs in peerIDs order
// plus the peer IDs for which new direct conversations were created.
type FindOrCreateDirectBatchResult struct {
	ConvIDByPeer   map[uuid.UUID]uuid.UUID
	CreatedPeerIDs []uuid.UUID
}

// FindOrCreateDirectBatchClient atomically finds or creates direct conversations for all peerIDs
// inside a single transaction using bulk unnest() INSERTs (2-3 statements total instead of 3*N).
func FindOrCreateDirectBatchClient(
	ctx context.Context,
	db TxBeginner,
	callerID uuid.UUID,
	peerIDs []uuid.UUID,
) (FindOrCreateDirectBatchResult, *apperr.AppError) {
	out := FindOrCreateDirectBatchResult{
		ConvIDByPeer:   make(map[uuid.UUID]uuid.UUID, len(peerIDs)),
		CreatedPeerIDs: []uuid.UUID{},
	}
	if len(peerIDs) == 0 {
		return out, nil
	}

	candIDs := make([]uuid.UUID, len(peerIDs))
	pairKeys := make([]string, len(peerIDs))
	peerByPairKey := make(map[string]uuid.UUID, len(peerIDs))
	for i, peerID := range peerIDs {
		candIDs[i] = base.GenerateUUID()
		pk := DirectPairKey(callerID, peerID)
		pairKeys[i] = pk
		peerByPairKey[pk] = peerID
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return out, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	insRows, err := tx.Query(
		ctx,
		"INSERT INTO chat_conversations ( "+
			"id, kind, title, direct_pair_key, creator_id, last_message_preview, "+
			"last_message_at, created_at, updated_at "+
			") "+
			"SELECT t.cid, 'direct', '', t.pkey, $1, '', "+
			"clock_timestamp(), clock_timestamp(), clock_timestamp() "+
			"FROM unnest($2::uuid[], $3::text[]) AS t(cid, pkey) "+
			"ON CONFLICT (direct_pair_key) WHERE direct_pair_key IS NOT NULL DO NOTHING "+
			"RETURNING id, direct_pair_key",
		callerID,
		candIDs,
		pairKeys,
	)
	if err != nil {
		return out, apperr.Internal(err.Error())
	}

	createdConvIDs := make([]uuid.UUID, 0, len(peerIDs))
	memberConvIDs := make([]uuid.UUID, 0, len(peerIDs)*2)
	memberUserIDs := make([]uuid.UUID, 0, len(peerIDs)*2)

	for insRows.Next() {
		var (
			convID  uuid.UUID
			pairKey string
		)
		if scanErr := insRows.Scan(&convID, &pairKey); scanErr != nil {
			insRows.Close()
			return out, apperr.Internal(scanErr.Error())
		}
		if peerID, ok := peerByPairKey[pairKey]; ok {
			out.ConvIDByPeer[peerID] = convID
			out.CreatedPeerIDs = append(out.CreatedPeerIDs, peerID)
			createdConvIDs = append(createdConvIDs, convID)
			memberConvIDs = append(memberConvIDs, convID, convID)
			memberUserIDs = append(memberUserIDs, callerID, peerID)
		}
	}
	if err := insRows.Err(); err != nil {
		insRows.Close()
		return out, apperr.Internal(err.Error())
	}
	insRows.Close()

	if len(createdConvIDs) > 0 {
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) "+
				"SELECT m.conv_id, m.user_id, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond' "+
				"FROM unnest($1::uuid[], $2::uuid[]) AS m(conv_id, user_id) "+
				"ON CONFLICT (conversation_id, user_id) DO NOTHING",
			memberConvIDs,
			memberUserIDs,
		); err != nil {
			return out, apperr.Internal(err.Error())
		}
	}

	if len(out.ConvIDByPeer) < len(peerIDs) {
		missingKeys := make([]string, 0, len(peerIDs)-len(out.ConvIDByPeer))
		for i, peerID := range peerIDs {
			if _, ok := out.ConvIDByPeer[peerID]; !ok {
				missingKeys = append(missingKeys, pairKeys[i])
			}
		}
		selRows, err := tx.Query(
			ctx,
			"SELECT id, direct_pair_key FROM chat_conversations WHERE direct_pair_key = ANY($1)",
			missingKeys,
		)
		if err != nil {
			return out, apperr.Internal(err.Error())
		}
		for selRows.Next() {
			var (
				convID  uuid.UUID
				pairKey string
			)
			if scanErr := selRows.Scan(&convID, &pairKey); scanErr != nil {
				selRows.Close()
				return out, apperr.Internal(scanErr.Error())
			}
			if peerID, ok := peerByPairKey[pairKey]; ok {
				out.ConvIDByPeer[peerID] = convID
			}
		}
		if err := selRows.Err(); err != nil {
			selRows.Close()
			return out, apperr.Internal(err.Error())
		}
		selRows.Close()
	}

	if len(out.ConvIDByPeer) < len(peerIDs) {
		return out, apperr.Internal("Direct conversation lookup failed after unique conflict")
	}

	if err := tx.Commit(ctx); err != nil {
		return out, apperr.Internal(err.Error())
	}
	return out, nil
}

// ForwardedMessageBatchItem holds one inserted message, its updated conversation, and caller nickname.
type ForwardedMessageBatchItem struct {
	Message        ChatMessageDoc
	Conversation   ChatConversationDoc
	SenderNickname *string
}

// InsertForwardedMessagesBatchClient atomically inserts a shared-post message across all
// conversationIDs in a single writable CTE statement (1 DB roundtrip), locking conversations
// in ascending UUID order to avoid deadlocks and returning caller nicknames inline.
func InsertForwardedMessagesBatchClient(
	ctx context.Context,
	q base.DBTX,
	conversationIDs []uuid.UUID,
	sender *ChatUserDirectoryJSON,
	content string,
	sharedPost *SharedPostInsert,
	preview string,
) ([]ForwardedMessageBatchItem, *apperr.AppError) {
	if len(conversationIDs) == 0 {
		return []ForwardedMessageBatchItem{}, nil
	}
	msgIDs := make([]uuid.UUID, len(conversationIDs))
	for i := range conversationIDs {
		msgIDs[i] = base.GenerateUUID()
	}

	var (
		sharedPostID             *uuid.UUID
		sharedPostSlug           *string
		sharedPostTitle          *string
		sharedPostDescription    *string
		sharedPostImage          *string
		sharedPostCategories     = []string{}
		sharedPostAuthorUsername *string
		sharedPostAuthorFullName *string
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

	sql := "WITH targets AS ( " +
		"SELECT t.ord, t.conv_id, t.msg_id " +
		"FROM unnest($1::uuid[], $2::uuid[]) WITH ORDINALITY AS t(conv_id, msg_id, ord) " +
		"), " +
		"locked_convs AS ( " +
		"SELECT c.id FROM chat_conversations c WHERE c.id = ANY($1::uuid[]) ORDER BY c.id FOR UPDATE " +
		"), " +
		"prev_max AS ( " +
		"SELECT t.conv_id, pm.created_at AS max_created_at " +
		"FROM targets t " +
		"LEFT JOIN LATERAL ( " +
		"SELECT m.created_at FROM chat_messages m " +
		"WHERE m.conversation_id = t.conv_id " +
		"ORDER BY m.created_at DESC, m.id DESC LIMIT 1 " +
		") pm ON TRUE " +
		"), " +
		"updated_conv AS ( " +
		"UPDATE chat_conversations c " +
		"SET last_message_id = t.msg_id, " +
		"last_message_preview = $16::text, " +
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
		"FROM targets t " +
		"JOIN locked_convs lc ON lc.id = t.conv_id " +
		"LEFT JOIN prev_max pm ON pm.conv_id = t.conv_id " +
		"WHERE c.id = t.conv_id " +
		"RETURNING t.ord, t.msg_id, " +
		"c.id AS conv_id, c.kind AS conv_kind, c.title AS conv_title, c.avatar_url AS conv_avatar_url, " +
		"c.last_message_preview AS conv_last_message_preview, c.last_message_sender_id AS conv_last_message_sender_id, " +
		"c.last_message_at AS conv_last_message_at, c.created_at AS conv_created_at, c.updated_at AS conv_updated_at " +
		"), " +
		"inserted_msg AS ( " +
		"INSERT INTO chat_messages ( " +
		"id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url, " +
		"content, shared_post_id, shared_post_slug, shared_post_title, shared_post_description, " +
		"shared_post_image, shared_post_categories, shared_post_author_username, " +
		"shared_post_author_full_name, sticker_pack_id, sticker_id, reply_to_message_id, created_at " +
		") " +
		"SELECT " +
		"uc.msg_id, uc.conv_id, $3::uuid, $4::text, $5::text, $6::text, " +
		"$7::text, $8::uuid, $9::text, $10::text, $11::text, " +
		"$12::text, $13::text[], $14::text, " +
		"$15::text, NULL::text, NULL::text, NULL::uuid, " +
		"uc.conv_last_message_at " +
		"FROM updated_conv uc " +
		"RETURNING " + messageSelectColumns + " " +
		"), " +
		"updated_member AS ( " +
		"UPDATE chat_members cm " +
		"SET last_read_at = GREATEST(cm.last_read_at, uc.conv_last_message_at) " +
		"FROM updated_conv uc " +
		"WHERE cm.conversation_id = uc.conv_id AND cm.user_id = $3::uuid " +
		"RETURNING cm.conversation_id, cm.nickname " +
		") " +
		"SELECT im.id, im.conversation_id, im.sender_id, im.sender_username, " +
		"im.sender_full_name, im.sender_avatar_url, im.content, " +
		"im.shared_post_id, im.shared_post_slug, im.shared_post_title, " +
		"im.shared_post_description, im.shared_post_image, im.shared_post_categories, " +
		"im.shared_post_author_username, im.shared_post_author_full_name, " +
		"im.sticker_pack_id, im.sticker_id, im.reply_to_message_id, im.created_at, " +
		"uc.conv_id, uc.conv_kind, uc.conv_title, uc.conv_avatar_url, " +
		"uc.conv_last_message_preview, uc.conv_last_message_sender_id, " +
		"uc.conv_last_message_at, uc.conv_created_at, uc.conv_updated_at, " +
		"COALESCE(um.nickname, '') " +
		"FROM updated_conv uc " +
		"JOIN inserted_msg im ON im.id = uc.msg_id " +
		"LEFT JOIN updated_member um ON um.conversation_id = uc.conv_id " +
		"ORDER BY uc.ord ASC"

	rows, err := q.Query(
		ctx,
		sql,
		conversationIDs,
		msgIDs,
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
		preview,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	items := make([]ForwardedMessageBatchItem, 0, len(conversationIDs))
	for rows.Next() {
		var (
			item    ForwardedMessageBatchItem
			rawNick string
		)
		if scanErr := rows.Scan(
			&item.Message.ID,
			&item.Message.ConversationID,
			&item.Message.SenderID,
			&item.Message.SenderUsername,
			&item.Message.SenderFullName,
			&item.Message.SenderAvatarURL,
			&item.Message.Content,
			&item.Message.SharedPostID,
			&item.Message.SharedPostSlug,
			&item.Message.SharedPostTitle,
			&item.Message.SharedPostDescription,
			&item.Message.SharedPostImage,
			&item.Message.SharedPostCategories,
			&item.Message.SharedPostAuthorUsername,
			&item.Message.SharedPostAuthorFullName,
			&item.Message.StickerPackID,
			&item.Message.StickerID,
			&item.Message.ReplyToMessageID,
			&item.Message.CreatedAt,
			&item.Conversation.ID,
			&item.Conversation.Kind,
			&item.Conversation.Title,
			&item.Conversation.AvatarURL,
			&item.Conversation.LastMessagePreview,
			&item.Conversation.LastMessageSenderID,
			&item.Conversation.LastMessageAt,
			&item.Conversation.CreatedAt,
			&item.Conversation.UpdatedAt,
			&rawNick,
		); scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		item.Message.SharedPostCategories = cloneNonNilStrings(item.Message.SharedPostCategories)
		item.Message.CreatedAt = item.Message.CreatedAt.UTC()
		item.Conversation.LastMessageAt = item.Conversation.LastMessageAt.UTC()
		item.Conversation.CreatedAt = item.Conversation.CreatedAt.UTC()
		item.Conversation.UpdatedAt = item.Conversation.UpdatedAt.UTC()
		item.SenderNickname = nonEmptyTrimmedPtr(rawNick)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return items, nil
}

// CountUnreadForConversationsAndUsersBatchClient computes per-conversation unread counts for
// conversationIDs AND total cross-conversation unread counts for userIDs in 1 pgx.Batch RTT.
func CountUnreadForConversationsAndUsersBatchClient(
	ctx context.Context,
	bs BatchSender,
	conversationIDs []uuid.UUID,
	userIDs []uuid.UUID,
) (map[uuid.UUID]map[uuid.UUID]uint64, map[uuid.UUID]uint64, *apperr.AppError) {
	convUnread := make(map[uuid.UUID]map[uuid.UUID]uint64, len(conversationIDs))
	totalUnread := make(map[uuid.UUID]uint64, len(userIDs))
	if len(conversationIDs) == 0 || len(userIDs) == 0 {
		return convUnread, totalUnread, nil
	}

	var batch pgx.Batch
	batch.Queue(
		"SELECT m.conversation_id, m.user_id, u.cnt::BIGINT "+
			"FROM chat_members m "+
			"CROSS JOIN LATERAL ( "+
			"SELECT COUNT(*) AS cnt "+
			"FROM chat_messages msg "+
			"WHERE msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			") u "+
			"WHERE m.conversation_id = ANY($1) "+
			"AND u.cnt > 0",
		conversationIDs,
	)
	batch.Queue(
		"SELECT m.user_id, COALESCE(SUM(u.cnt), 0)::BIGINT "+
			"FROM chat_members m "+
			"CROSS JOIN LATERAL ( "+
			"SELECT COUNT(*) AS cnt "+
			"FROM chat_messages msg "+
			"WHERE msg.conversation_id = m.conversation_id "+
			"AND msg.created_at > m.last_read_at "+
			"AND msg.sender_id <> m.user_id "+
			") u "+
			"WHERE m.user_id = ANY($1) "+
			"GROUP BY m.user_id "+
			"HAVING COALESCE(SUM(u.cnt), 0) > 0",
		userIDs,
	)

	br := bs.SendBatch(ctx, &batch)
	defer func() { _ = br.Close() }()

	cRows, err := br.Query()
	if err != nil {
		return nil, nil, apperr.Internal(err.Error())
	}
	for cRows.Next() {
		var (
			cid uuid.UUID
			uid uuid.UUID
			cnt int64
		)
		if scanErr := cRows.Scan(&cid, &uid, &cnt); scanErr != nil {
			cRows.Close()
			return nil, nil, apperr.Internal(scanErr.Error())
		}
		if convUnread[cid] == nil {
			convUnread[cid] = make(map[uuid.UUID]uint64)
		}
		convUnread[cid][uid] = i64ToU64Clamped(cnt)
	}
	if err := cRows.Err(); err != nil {
		cRows.Close()
		return nil, nil, apperr.Internal(err.Error())
	}
	cRows.Close()

	tRows, err := br.Query()
	if err != nil {
		return nil, nil, apperr.Internal(err.Error())
	}
	for tRows.Next() {
		var (
			uid uuid.UUID
			cnt int64
		)
		if scanErr := tRows.Scan(&uid, &cnt); scanErr != nil {
			tRows.Close()
			return nil, nil, apperr.Internal(scanErr.Error())
		}
		totalUnread[uid] = i64ToU64Clamped(cnt)
	}
	if err := tRows.Err(); err != nil {
		tRows.Close()
		return nil, nil, apperr.Internal(err.Error())
	}
	tRows.Close()

	if err := br.Close(); err != nil {
		return nil, nil, apperr.Internal(err.Error())
	}
	return convUnread, totalUnread, nil
}
