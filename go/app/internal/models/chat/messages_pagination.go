package chat

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

const (
	minMessagePageLimit int64 = 1
	maxMessagePageLimit int64 = 200

	messageNotFoundInConversationMsg = "Message not found in this conversation"

	messageSelectColumnsJoinedAliased = "m.id, m.conversation_id, m.sender_id, " +
		"COALESCE(NULLIF(BTRIM(u.username), ''), m.sender_username) AS sender_username, " +
		"COALESCE(NULLIF(BTRIM(u.full_name), ''), m.sender_full_name) AS sender_full_name, " +
		"COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), m.sender_avatar_url) AS sender_avatar_url, " +
		"m.content, m.shared_post_id, m.shared_post_slug, " +
		"m.shared_post_title, m.shared_post_description, m.shared_post_image, m.shared_post_categories, " +
		"m.shared_post_author_username, m.shared_post_author_full_name, m.sticker_pack_id, m.sticker_id, " +
		"m.reply_to_message_id, m.created_at"
)

// MessagePageOptions configures cursor-based message window queries for a conversation.
// At most one of BeforeID, AfterID, or AroundID may be non-nil.
type MessagePageOptions struct {
	Limit    int64
	BeforeID *uuid.UUID
	AfterID  *uuid.UUID
	AroundID *uuid.UUID
}

// MessagePageResult holds a chronologically ascending (created_at ASC, id ASC) page of
// messages along with bidirectional cursor pagination metadata.
type MessagePageResult struct {
	Messages     []ChatMessageDoc
	HasMore      bool
	NextBeforeID *uuid.UUID
	HasNewer     bool
	NextAfterID  *uuid.UUID
}

func scanMessageRows(rows pgx.Rows) ([]ChatMessageDoc, *apperr.AppError) {
	out := make([]ChatMessageDoc, 0)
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

func scanBucketedMessageRow(row pgx.Row) (int64, *ChatMessageDoc, error) {
	var (
		bucket int64
		m      ChatMessageDoc
	)
	err := row.Scan(
		&bucket,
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
		return 0, nil, err
	}
	m.SharedPostCategories = cloneNonNilStrings(m.SharedPostCategories)
	m.CreatedAt = m.CreatedAt.UTC()
	return bucket, &m, nil
}

func findMessageCursorInConversationClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, messageID uuid.UUID,
) (uuid.UUID, time.Time, *apperr.AppError) {
	if messageID == uuid.Nil {
		return uuid.Nil, time.Time{}, apperr.StatusMessage(http.StatusNotFound, messageNotFoundInConversationMsg)
	}
	var (
		id        uuid.UUID
		createdAt time.Time
	)
	sql := "SELECT m.id, m.created_at " +
		"FROM chat_messages m " +
		"WHERE m.id = $1 AND m.conversation_id = $2 " +
		"LIMIT 1"
	err := q.QueryRow(ctx, sql, messageID, conversationID).Scan(&id, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, time.Time{}, apperr.StatusMessage(http.StatusNotFound, messageNotFoundInConversationMsg)
	}
	if err != nil {
		return uuid.Nil, time.Time{}, apperr.Internal(err.Error())
	}
	return id, createdAt.UTC(), nil
}

func findMessageInConversationClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, messageID uuid.UUID,
) (*ChatMessageDoc, *apperr.AppError) {
	if messageID == uuid.Nil {
		return nil, apperr.StatusMessage(http.StatusNotFound, messageNotFoundInConversationMsg)
	}
	sql := "SELECT " + messageSelectColumnsJoined + " " +
		"FROM chat_messages m " +
		"LEFT JOIN users u ON u.id = m.sender_id " +
		"WHERE m.id = $1 AND m.conversation_id = $2 " +
		"LIMIT 1"
	doc, err := scanMessageRow(q.QueryRow(ctx, sql, messageID, conversationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.StatusMessage(http.StatusNotFound, messageNotFoundInConversationMsg)
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// assembleAroundWindow builds a chronologically ascending window of up to limit messages
// centered around anchor, rebalancing unused slots from one side to the other when anchor
// sits near either boundary of the conversation.
// olderAsc and newerAsc must be chronologically ascending and may contain up to limit rows each
// (up to limit-1 candidate rows plus 1 probe row used to compute exact hasMore/hasNewer flags).
func assembleAroundWindow(
	anchor ChatMessageDoc,
	olderAsc []ChatMessageDoc,
	newerAsc []ChatMessageDoc,
	limit int64,
) MessagePageResult {
	clamped := clampInt64(limit, minMessagePageLimit, maxMessagePageLimit)
	maxSlots := int(clamped) - 1
	wantOlder := maxSlots / 2
	wantNewer := maxSlots - wantOlder

	availOlder := len(olderAsc)
	availNewer := len(newerAsc)

	takeOlder := min(availOlder, wantOlder)
	takeNewer := min(availNewer, wantNewer)

	leftover := maxSlots - takeOlder - takeNewer
	if leftover > 0 && availOlder > takeOlder {
		addOlder := min(leftover, availOlder-takeOlder)
		takeOlder += addOlder
		leftover -= addOlder
	}
	if leftover > 0 && availNewer > takeNewer {
		addNewer := min(leftover, availNewer-takeNewer)
		takeNewer += addNewer
	}

	olderStart := availOlder - takeOlder
	messages := make([]ChatMessageDoc, 0, takeOlder+1+takeNewer)
	messages = append(messages, olderAsc[olderStart:]...)
	messages = append(messages, anchor)
	messages = append(messages, newerAsc[:takeNewer]...)

	hasMore := availOlder > takeOlder
	hasNewer := availNewer > takeNewer

	var nextBeforeID, nextAfterID *uuid.UUID
	if hasMore && len(messages) > 0 {
		id := messages[0].ID
		nextBeforeID = &id
	}
	if hasNewer && len(messages) > 0 {
		id := messages[len(messages)-1].ID
		nextAfterID = &id
	}

	return MessagePageResult{
		Messages:     messages,
		HasMore:      hasMore,
		NextBeforeID: nextBeforeID,
		HasNewer:     hasNewer,
		NextAfterID:  nextAfterID,
	}
}

func listRecentMessagesPageClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	limit int64,
) (MessagePageResult, *apperr.AppError) {
	sql := "SELECT " + messageSelectColumnsJoined + " " +
		"FROM chat_messages m " +
		"LEFT JOIN users u ON u.id = m.sender_id " +
		"WHERE m.conversation_id = $1 " +
		"ORDER BY m.created_at DESC, m.id DESC " +
		"LIMIT $2"
	rows, err := q.Query(ctx, sql, conversationID, limit+1)
	if err != nil {
		return MessagePageResult{}, apperr.Internal(err.Error())
	}
	defer rows.Close()

	docs, appErr := scanMessageRows(rows)
	if appErr != nil {
		return MessagePageResult{}, appErr
	}

	hasMore := int64(len(docs)) > limit
	if hasMore {
		docs = docs[:limit]
	}
	slices.Reverse(docs)

	var nextBeforeID *uuid.UUID
	if hasMore && len(docs) > 0 {
		id := docs[0].ID
		nextBeforeID = &id
	}

	return MessagePageResult{
		Messages:     docs,
		HasMore:      hasMore,
		NextBeforeID: nextBeforeID,
		HasNewer:     false,
		NextAfterID:  nil,
	}, nil
}

func listMessagesBeforeClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, beforeID uuid.UUID,
	limit int64,
) (MessagePageResult, *apperr.AppError) {
	anchorID, anchorCreatedAt, appErr := findMessageCursorInConversationClient(ctx, q, conversationID, beforeID)
	if appErr != nil {
		return MessagePageResult{}, appErr
	}

	sql := "SELECT " + messageSelectColumnsJoined + " " +
		"FROM chat_messages m " +
		"LEFT JOIN users u ON u.id = m.sender_id " +
		"WHERE m.conversation_id = $1 " +
		"AND (m.created_at, m.id) < ($2, $3) " +
		"ORDER BY m.created_at DESC, m.id DESC " +
		"LIMIT $4"
	rows, err := q.Query(ctx, sql, conversationID, anchorCreatedAt, anchorID, limit+1)
	if err != nil {
		return MessagePageResult{}, apperr.Internal(err.Error())
	}
	defer rows.Close()

	docs, appErr := scanMessageRows(rows)
	if appErr != nil {
		return MessagePageResult{}, appErr
	}

	hasMore := int64(len(docs)) > limit
	if hasMore {
		docs = docs[:limit]
	}
	slices.Reverse(docs)

	var nextBeforeID, nextAfterID *uuid.UUID
	if hasMore && len(docs) > 0 {
		id := docs[0].ID
		nextBeforeID = &id
	}
	if len(docs) > 0 {
		id := docs[len(docs)-1].ID
		nextAfterID = &id
	}

	return MessagePageResult{
		Messages:     docs,
		HasMore:      hasMore,
		NextBeforeID: nextBeforeID,
		HasNewer:     true,
		NextAfterID:  nextAfterID,
	}, nil
}

func listMessagesAfterClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, afterID uuid.UUID,
	limit int64,
) (MessagePageResult, *apperr.AppError) {
	anchorID, anchorCreatedAt, appErr := findMessageCursorInConversationClient(ctx, q, conversationID, afterID)
	if appErr != nil {
		return MessagePageResult{}, appErr
	}

	sql := "SELECT " + messageSelectColumnsJoined + " " +
		"FROM chat_messages m " +
		"LEFT JOIN users u ON u.id = m.sender_id " +
		"WHERE m.conversation_id = $1 " +
		"AND (m.created_at, m.id) > ($2, $3) " +
		"ORDER BY m.created_at ASC, m.id ASC " +
		"LIMIT $4"
	rows, err := q.Query(ctx, sql, conversationID, anchorCreatedAt, anchorID, limit+1)
	if err != nil {
		return MessagePageResult{}, apperr.Internal(err.Error())
	}
	defer rows.Close()

	docs, appErr := scanMessageRows(rows)
	if appErr != nil {
		return MessagePageResult{}, appErr
	}

	hasNewer := int64(len(docs)) > limit
	if hasNewer {
		docs = docs[:limit]
	}

	var nextBeforeID, nextAfterID *uuid.UUID
	if len(docs) > 0 {
		id := docs[0].ID
		nextBeforeID = &id
	}
	if hasNewer && len(docs) > 0 {
		id := docs[len(docs)-1].ID
		nextAfterID = &id
	}

	return MessagePageResult{
		Messages:     docs,
		HasMore:      true,
		NextBeforeID: nextBeforeID,
		HasNewer:     hasNewer,
		NextAfterID:  nextAfterID,
	}, nil
}

func listMessagesAroundClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, aroundID uuid.UUID,
	limit int64,
) (MessagePageResult, *apperr.AppError) {
	anchor, appErr := findMessageInConversationClient(ctx, q, conversationID, aroundID)
	if appErr != nil {
		return MessagePageResult{}, appErr
	}

	sql := "SELECT bucket, id, conversation_id, sender_id, " +
		"sender_username, sender_full_name, sender_avatar_url, " +
		"content, shared_post_id, shared_post_slug, " +
		"shared_post_title, shared_post_description, shared_post_image, shared_post_categories, " +
		"shared_post_author_username, shared_post_author_full_name, sticker_pack_id, sticker_id, " +
		"reply_to_message_id, created_at " +
		"FROM ( " +
		"(SELECT -1 AS bucket, " + messageSelectColumnsJoinedAliased + " " +
		"FROM chat_messages m " +
		"LEFT JOIN users u ON u.id = m.sender_id " +
		"WHERE m.conversation_id = $1 " +
		"AND (m.created_at, m.id) < ($2, $3) " +
		"ORDER BY m.created_at DESC, m.id DESC " +
		"LIMIT $4) " +
		"UNION ALL " +
		"(SELECT 1 AS bucket, " + messageSelectColumnsJoinedAliased + " " +
		"FROM chat_messages m " +
		"LEFT JOIN users u ON u.id = m.sender_id " +
		"WHERE m.conversation_id = $1 " +
		"AND (m.created_at, m.id) > ($2, $3) " +
		"ORDER BY m.created_at ASC, m.id ASC " +
		"LIMIT $4) " +
		") window_rows " +
		"ORDER BY window_rows.created_at ASC, window_rows.id ASC"

	rows, err := q.Query(ctx, sql, conversationID, anchor.CreatedAt, anchor.ID, limit)
	if err != nil {
		return MessagePageResult{}, apperr.Internal(err.Error())
	}
	defer rows.Close()

	olderAsc := make([]ChatMessageDoc, 0)
	newerAsc := make([]ChatMessageDoc, 0)
	for rows.Next() {
		bucket, doc, scanErr := scanBucketedMessageRow(rows)
		if scanErr != nil {
			return MessagePageResult{}, apperr.Internal(scanErr.Error())
		}
		if bucket < 0 {
			olderAsc = append(olderAsc, *doc)
		} else if bucket > 0 {
			newerAsc = append(newerAsc, *doc)
		}
	}
	if err := rows.Err(); err != nil {
		return MessagePageResult{}, apperr.Internal(err.Error())
	}

	return assembleAroundWindow(*anchor, olderAsc, newerAsc, limit), nil
}

// ListMessagesPageClient fetches a chronologically ascending (created_at ASC, id ASC) page of
// messages in conversationID using optional before, after, or around cursor pagination.
// Cross-conversation or nonexistent cursor anchors return HTTP 404 without leaking existence.
func ListMessagesPageClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	opts MessagePageOptions,
) (MessagePageResult, *apperr.AppError) {
	cursorCount := 0
	if opts.BeforeID != nil {
		cursorCount++
	}
	if opts.AfterID != nil {
		cursorCount++
	}
	if opts.AroundID != nil {
		cursorCount++
	}
	if cursorCount > 1 {
		return MessagePageResult{}, apperr.StatusMessage(
			http.StatusBadRequest,
			"Cannot combine before, after, and around query parameters",
		)
	}

	clampedLimit := clampInt64(opts.Limit, minMessagePageLimit, maxMessagePageLimit)
	switch {
	case opts.BeforeID != nil:
		return listMessagesBeforeClient(ctx, q, conversationID, *opts.BeforeID, clampedLimit)
	case opts.AfterID != nil:
		return listMessagesAfterClient(ctx, q, conversationID, *opts.AfterID, clampedLimit)
	case opts.AroundID != nil:
		return listMessagesAroundClient(ctx, q, conversationID, *opts.AroundID, clampedLimit)
	default:
		return listRecentMessagesPageClient(ctx, q, conversationID, clampedLimit)
	}
}

// ListMessagesPage fetches a paginated page of messages in conversationID.
func ListMessagesPage(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
	opts MessagePageOptions,
) (MessagePageResult, *apperr.AppError) {
	return ListMessagesPageClient(ctx, q, conversationID, opts)
}
