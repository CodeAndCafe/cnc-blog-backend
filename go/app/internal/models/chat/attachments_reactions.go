package chat

import (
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

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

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
