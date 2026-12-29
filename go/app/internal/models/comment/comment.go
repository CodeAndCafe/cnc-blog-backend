// Package comment implements the PostgreSQL comments table model, plain-text XSS sanitization,
// @mention extraction, 2-level chronological thread builder, and parameterized SQL helpers
// ported from rust/app/src/units/util/models/comment.rs.
package comment

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

const (
	MaxCommentChars = 4000
	MaxMentionLen   = 40
	MaxMentions     = 20
)

const commentSelectColumns = "id, post_id, post_slug, user_id, author_username, " +
	"author_full_name, author_avatar_url, parent_id, reply_to_comment_id, reply_to_user_id, " +
	"reply_to_username, reply_to_full_name, mentioned_usernames, content, like_user_ids, " +
	"deleted, created_at, updated_at"

const commentSelectColumnsJoined = "c.id, c.post_id, c.post_slug, c.user_id, " +
	"COALESCE(NULLIF(BTRIM(u.username), ''), c.author_username), " +
	"COALESCE(NULLIF(BTRIM(u.full_name), ''), c.author_full_name), " +
	"COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), c.author_avatar_url), " +
	"c.parent_id, c.reply_to_comment_id, c.reply_to_user_id, " +
	"c.reply_to_username, c.reply_to_full_name, c.mentioned_usernames, c.content, c.like_user_ids, " +
	"c.deleted, c.created_at, c.updated_at"

// CommentDoc is a persistent row inside the PostgreSQL comments table.
type CommentDoc struct {
	ID                 uuid.UUID
	PostID             uuid.UUID
	PostSlug           string
	UserID             uuid.UUID
	AuthorUsername     string
	AuthorFullName     string
	AuthorAvatarURL    string
	ParentID           *uuid.UUID
	ReplyToCommentID   *uuid.UUID
	ReplyToUserID      *uuid.UUID
	ReplyToUsername    *string
	ReplyToFullName    *string
	MentionedUsernames []string
	Content            string
	LikeUserIDs        []uuid.UUID
	Deleted            bool
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// CommentAuthorView is the author summary exposed in REST and SSE JSON responses.
type CommentAuthorView struct {
	ID        uuid.UUID `json:"id"`
	Username  string    `json:"username"`
	FullName  string    `json:"fullName"`
	AvatarURL string    `json:"avatarUrl"`
}

// ReplyToUserView is the target user summary for threaded replies.
type ReplyToUserView struct {
	ID       uuid.UUID `json:"id"`
	Username string    `json:"username"`
	FullName string    `json:"fullName"`
}

// CommentViewJSON is the viewer-aware JSON DTO for a comment or threaded reply (ICommentItem).
type CommentViewJSON struct {
	ID                 uuid.UUID         `json:"id"`
	PostID             uuid.UUID         `json:"postId"`
	PostSlug           string            `json:"postSlug"`
	ParentID           *uuid.UUID        `json:"parentId"`
	ReplyToCommentID   *uuid.UUID        `json:"replyToCommentId"`
	ReplyToUser        *ReplyToUserView  `json:"replyToUser"`
	Author             CommentAuthorView `json:"author"`
	Content            string            `json:"content"`
	MentionedUsernames []string          `json:"mentionedUsernames"`
	LikeCount          int               `json:"likeCount"`
	HasLiked           bool              `json:"hasLiked"`
	IsOwner            bool              `json:"isOwner"`
	CreatedAt          string            `json:"createdAt"`
	UpdatedAt          string            `json:"updatedAt"`
	Replies            []CommentViewJSON `json:"replies"`
}

// SanitizeCommentContent normalizes line endings to \n, strips <, >, and control chars except \n,
// trims and caps at MaxCommentChars (4,000 Unicode chars), and rejects empty strings with 400.
func SanitizeCommentContent(raw string) (string, *apperr.AppError) {
	normalized := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	var stripped strings.Builder
	stripped.Grow(len(normalized))
	for _, ch := range normalized {
		if ch != '<' && ch != '>' && (!unicode.IsControl(ch) || ch == '\n') {
			stripped.WriteRune(ch)
		}
	}
	trimmed := strings.TrimSpace(stripped.String())
	count := 0
	bounded := trimmed
	for i := range trimmed {
		if count == MaxCommentChars {
			bounded = trimmed[:i]
			break
		}
		count++
	}
	finalContent := strings.TrimSpace(bounded)
	if finalContent == "" {
		return "", apperr.StatusMessage(http.StatusBadRequest, "Comment content cannot be empty")
	}
	return finalContent, nil
}

func isASCIIAlnum(ch rune) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
}

func isMentionChar(ch rune) bool {
	return isASCIIAlnum(ch) || ch == '_' || ch == '.' || ch == '-'
}

// ExtractMentionedUsernames extracts unique @([A-Za-z0-9_.-]{1,40}) mentions with case-insensitive
// deduplication (max 20), ignoring email addresses like alice@example.com.
func ExtractMentionedUsernames(content string) []string {
	mentions := []string{}
	seenLower := make(map[string]struct{})
	chars := []rune(content)
	idx := 0

	for idx < len(chars) {
		if chars[idx] == '@' {
			validBoundary := idx == 0 || (!isASCIIAlnum(chars[idx-1]) && chars[idx-1] != '_')
			if validBoundary {
				start := idx + 1
				end := start
				for end < len(chars) && (end-start) < MaxMentionLen && isMentionChar(chars[end]) {
					end++
				}
				if end > start {
					rawHandle := string(chars[start:end])
					cleaned := strings.TrimRight(rawHandle, ".")
					if cleaned != "" {
						lower := strings.ToLower(cleaned)
						if _, dup := seenLower[lower]; !dup {
							seenLower[lower] = struct{}{}
							mentions = append(mentions, cleaned)
							if len(mentions) >= MaxMentions {
								break
							}
						}
					}
					idx = end
					continue
				}
			}
		}
		idx++
	}
	return mentions
}

// ToViewJSON builds a viewer-aware JSON DTO for REST or SSE delivery.
func (d *CommentDoc) ToViewJSON(viewerID *uuid.UUID, replies []CommentViewJSON) CommentViewJSON {
	displayName := d.AuthorFullName
	if strings.TrimSpace(displayName) == "" {
		displayName = d.AuthorUsername
	}
	var replyToUser *ReplyToUserView
	if d.ReplyToUserID != nil && d.ReplyToUsername != nil && strings.TrimSpace(*d.ReplyToUsername) != "" {
		targetFullName := *d.ReplyToUsername
		if d.ReplyToFullName != nil && strings.TrimSpace(*d.ReplyToFullName) != "" {
			targetFullName = strings.TrimSpace(*d.ReplyToFullName)
		}
		replyToUser = &ReplyToUserView{
			ID:       *d.ReplyToUserID,
			Username: *d.ReplyToUsername,
			FullName: targetFullName,
		}
	}
	hasLiked := viewerID != nil && slices.Contains(d.LikeUserIDs, *viewerID)
	isOwner := viewerID != nil && *viewerID == d.UserID

	mentions := make([]string, len(d.MentionedUsernames))
	copy(mentions, d.MentionedUsernames)
	if replies == nil {
		replies = []CommentViewJSON{}
	}

	var parentID, replyToCommentID *uuid.UUID
	if d.ParentID != nil {
		cp := *d.ParentID
		parentID = &cp
	}
	if d.ReplyToCommentID != nil {
		cp := *d.ReplyToCommentID
		replyToCommentID = &cp
	}

	return CommentViewJSON{
		ID:               d.ID,
		PostID:           d.PostID,
		PostSlug:         d.PostSlug,
		ParentID:         parentID,
		ReplyToCommentID: replyToCommentID,
		ReplyToUser:      replyToUser,
		Author: CommentAuthorView{
			ID:        d.UserID,
			Username:  d.AuthorUsername,
			FullName:  displayName,
			AvatarURL: user.SanitizeImageURL(d.AuthorAvatarURL),
		},
		Content:            d.Content,
		MentionedUsernames: mentions,
		LikeCount:          len(d.LikeUserIDs),
		HasLiked:           hasLiked,
		IsOwner:            isOwner,
		CreatedAt:          base.FormatJSISO(d.CreatedAt),
		UpdatedAt:          base.FormatJSISO(d.UpdatedAt),
		Replies:            replies,
	}
}

// BuildCommentTree groups flat active comments into a deterministic 2-level chronological tree (created_at ASC, id ASC).
func BuildCommentTree(docs []CommentDoc, viewerID *uuid.UUID) []CommentViewJSON {
	active := make([]*CommentDoc, 0, len(docs))
	for i := range docs {
		if !docs[i].Deleted {
			active = append(active, &docs[i])
		}
	}
	sort.Slice(active, func(i, j int) bool {
		if !active[i].CreatedAt.Equal(active[j].CreatedAt) {
			return active[i].CreatedAt.Before(active[j].CreatedAt)
		}
		return bytes.Compare(active[i].ID[:], active[j].ID[:]) < 0
	})

	roots := make([]*CommentDoc, 0)
	repliesByParent := make(map[uuid.UUID][]CommentViewJSON)
	for _, doc := range active {
		if doc.ParentID == nil {
			roots = append(roots, doc)
		} else {
			pid := *doc.ParentID
			repliesByParent[pid] = append(repliesByParent[pid], doc.ToViewJSON(viewerID, []CommentViewJSON{}))
		}
	}

	out := make([]CommentViewJSON, 0, len(roots))
	for _, root := range roots {
		replies := repliesByParent[root.ID]
		if replies == nil {
			replies = []CommentViewJSON{}
		}
		out = append(out, root.ToViewJSON(viewerID, replies))
	}
	return out
}

func scanCommentRow(row pgx.Row) (*CommentDoc, error) {
	var d CommentDoc
	var mentions []string
	var likes []uuid.UUID
	err := row.Scan(
		&d.ID,
		&d.PostID,
		&d.PostSlug,
		&d.UserID,
		&d.AuthorUsername,
		&d.AuthorFullName,
		&d.AuthorAvatarURL,
		&d.ParentID,
		&d.ReplyToCommentID,
		&d.ReplyToUserID,
		&d.ReplyToUsername,
		&d.ReplyToFullName,
		&mentions,
		&d.Content,
		&likes,
		&d.Deleted,
		&d.CreatedAt,
		&d.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if mentions != nil {
		d.MentionedUsernames = mentions
	} else {
		d.MentionedUsernames = []string{}
	}
	if likes != nil {
		d.LikeUserIDs = likes
	} else {
		d.LikeUserIDs = []uuid.UUID{}
	}
	d.CreatedAt = d.CreatedAt.UTC()
	d.UpdatedAt = d.UpdatedAt.UTC()
	return &d, nil
}

// PostCommentsLookup holds the resolved active post identity and its active comments from 1 SQL query.
type PostCommentsLookup struct {
	PostID             uuid.UUID    `json:"postId"`
	PostSlug           string       `json:"postSlug"`
	Comments           []CommentDoc `json:"comments"`
	MatchedHistorySlug string       `json:"-"`
}

// FindPostAndListActiveByIDOrSlug resolves an active post by UUID, canonical slug, or 1-hop
// historical slug and loads all of its active comments (joined with users) in 1 SQL round-trip.
// Returns (nil, nil) when no active post matches raw. Both PostSlug and every CommentDoc.PostSlug
// always carry the canonical posts.slug.
func FindPostAndListActiveByIDOrSlug(ctx context.Context, q base.DBTX, raw string) (*PostCommentsLookup, *apperr.AppError) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	formattedSlug := utilrs.FormatSlugStr(trimmed)
	var (
		sql  string
		args []any
	)

	const selectTail = "SELECT tp.id, tp.slug, tp.matched_history_slug, " +
		"c.id, c.post_id, c.post_slug, c.user_id, " +
		"COALESCE(NULLIF(BTRIM(u.username), ''), c.author_username), " +
		"COALESCE(NULLIF(BTRIM(u.full_name), ''), c.author_full_name), " +
		"COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), c.author_avatar_url), " +
		"c.parent_id, c.reply_to_comment_id, c.reply_to_user_id, " +
		"c.reply_to_username, c.reply_to_full_name, c.mentioned_usernames, c.content, c.like_user_ids, " +
		"c.deleted, c.created_at, c.updated_at " +
		"FROM target_post tp " +
		"LEFT JOIN comments c ON c.post_id = tp.id AND c.deleted = FALSE " +
		"LEFT JOIN users u ON u.id = c.user_id " +
		"ORDER BY c.created_at ASC, c.id ASC"

	if id, err := uuid.Parse(trimmed); err == nil {
		if formattedSlug == trimmed {
			sql = "WITH target_post AS ( " +
				"(SELECT id, slug, ''::text AS matched_history_slug FROM posts WHERE id = $1 AND deleted = FALSE LIMIT 1) " +
				"UNION ALL " +
				"(SELECT id, slug, ''::text AS matched_history_slug FROM posts WHERE slug = $2 AND deleted = FALSE LIMIT 1) " +
				"UNION ALL " +
				"(SELECT p.id, p.slug, h.slug AS matched_history_slug FROM post_slug_history h JOIN posts p ON p.id = h.post_id WHERE h.slug = $2 AND p.deleted = FALSE LIMIT 1) " +
				"LIMIT 1) " + selectTail
			args = []any{id, trimmed}
		} else {
			sql = "WITH target_post AS ( " +
				"(SELECT id, slug, ''::text AS matched_history_slug FROM posts WHERE id = $1 AND deleted = FALSE LIMIT 1) " +
				"UNION ALL " +
				"(SELECT id, slug, ''::text AS matched_history_slug FROM posts WHERE deleted = FALSE AND slug IN ($2, $3) ORDER BY (slug = $2) DESC LIMIT 1) " +
				"UNION ALL " +
				"(SELECT p.id, p.slug, h.slug AS matched_history_slug FROM post_slug_history h JOIN posts p ON p.id = h.post_id WHERE h.slug IN ($2, $3) AND p.deleted = FALSE ORDER BY (h.slug = $2) DESC LIMIT 1) " +
				"LIMIT 1) " + selectTail
			args = []any{id, trimmed, formattedSlug}
		}
	} else if formattedSlug == trimmed {
		sql = "WITH target_post AS ( " +
			"(SELECT id, slug, ''::text AS matched_history_slug FROM posts WHERE slug = $1 AND deleted = FALSE LIMIT 1) " +
			"UNION ALL " +
			"(SELECT p.id, p.slug, h.slug AS matched_history_slug FROM post_slug_history h JOIN posts p ON p.id = h.post_id WHERE h.slug = $1 AND p.deleted = FALSE LIMIT 1) " +
			"LIMIT 1) " + selectTail
		args = []any{trimmed}
	} else {
		sql = "WITH target_post AS ( " +
			"(SELECT id, slug, ''::text AS matched_history_slug FROM posts WHERE deleted = FALSE AND slug IN ($1, $2) ORDER BY (slug = $1) DESC LIMIT 1) " +
			"UNION ALL " +
			"(SELECT p.id, p.slug, h.slug AS matched_history_slug FROM post_slug_history h JOIN posts p ON p.id = h.post_id WHERE h.slug IN ($1, $2) AND p.deleted = FALSE ORDER BY (h.slug = $1) DESC LIMIT 1) " +
			"LIMIT 1) " + selectTail
		args = []any{trimmed, formattedSlug}
	}

	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	var result *PostCommentsLookup
	for rows.Next() {
		var (
			postID             uuid.UUID
			postSlug           string
			matchedHistorySlug string
			commentID          *uuid.UUID
			cPostID            *uuid.UUID
			cPostSlug          *string
			cUserID            *uuid.UUID
			authorUser         *string
			authorFull         *string
			authorAvatar       *string
			parentID           *uuid.UUID
			replyToCmtID       *uuid.UUID
			replyToUserID      *uuid.UUID
			replyToUser        *string
			replyToFull        *string
			mentions           []string
			content            *string
			likes              []uuid.UUID
			deleted            *bool
			createdAt          *time.Time
			updatedAt          *time.Time
		)
		if scanErr := rows.Scan(
			&postID, &postSlug, &matchedHistorySlug,
			&commentID, &cPostID, &cPostSlug, &cUserID,
			&authorUser, &authorFull, &authorAvatar,
			&parentID, &replyToCmtID, &replyToUserID,
			&replyToUser, &replyToFull, &mentions, &content, &likes,
			&deleted, &createdAt, &updatedAt,
		); scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		if result == nil {
			result = &PostCommentsLookup{
				PostID:             postID,
				PostSlug:           postSlug,
				Comments:           []CommentDoc{},
				MatchedHistorySlug: matchedHistorySlug,
			}
		}
		if commentID == nil {
			continue
		}
		doc := CommentDoc{
			ID:                 *commentID,
			PostID:             postID,
			PostSlug:           postSlug,
			ParentID:           parentID,
			ReplyToCommentID:   replyToCmtID,
			ReplyToUserID:      replyToUserID,
			ReplyToUsername:    replyToUser,
			ReplyToFullName:    replyToFull,
			MentionedUsernames: mentions,
			LikeUserIDs:        likes,
		}
		if cPostID != nil {
			doc.PostID = *cPostID
		}
		// Always expose canonical tp.slug on CommentDoc.PostSlug (never a stale denormalized value).
		doc.PostSlug = postSlug
		if cUserID != nil {
			doc.UserID = *cUserID
		}
		if authorUser != nil {
			doc.AuthorUsername = *authorUser
		}
		if authorFull != nil {
			doc.AuthorFullName = *authorFull
		}
		if authorAvatar != nil {
			doc.AuthorAvatarURL = *authorAvatar
		}
		if content != nil {
			doc.Content = *content
		}
		if deleted != nil {
			doc.Deleted = *deleted
		}
		if createdAt != nil {
			doc.CreatedAt = createdAt.UTC()
		}
		if updatedAt != nil {
			doc.UpdatedAt = updatedAt.UTC()
		}
		if doc.MentionedUsernames == nil {
			doc.MentionedUsernames = []string{}
		}
		if doc.LikeUserIDs == nil {
			doc.LikeUserIDs = []uuid.UUID{}
		}
		result.Comments = append(result.Comments, doc)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return result, nil
}

// ListActiveByPostIDs batch-fetches active comments for multiple posts in 1 query for startup warm-up.
func ListActiveByPostIDs(ctx context.Context, q base.DBTX, postIDs []uuid.UUID) (map[uuid.UUID][]CommentDoc, *apperr.AppError) {
	out := make(map[uuid.UUID][]CommentDoc, len(postIDs))
	if len(postIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT "+commentSelectColumnsJoined+" FROM comments c LEFT JOIN users u ON u.id = c.user_id WHERE c.post_id = ANY($1) AND c.deleted = FALSE ORDER BY c.post_id ASC, c.created_at ASC, c.id ASC",
		postIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		d, scanErr := scanCommentRow(rows)
		if scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		out[d.PostID] = append(out[d.PostID], *d)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// ListActiveByPost fetches all active comments for postID ordered chronologically (created_at ASC, id ASC).
func ListActiveByPost(ctx context.Context, q base.DBTX, postID uuid.UUID) ([]CommentDoc, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT "+commentSelectColumnsJoined+" FROM comments c LEFT JOIN users u ON u.id = c.user_id WHERE c.post_id = $1 AND c.deleted = FALSE ORDER BY c.created_at ASC, c.id ASC",
		postID,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []CommentDoc{}
	for rows.Next() {
		d, scanErr := scanCommentRow(rows)
		if scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// FindActiveByID finds an active (non-deleted) comment by UUID id.
func FindActiveByID(ctx context.Context, q base.DBTX, id uuid.UUID) (*CommentDoc, *apperr.AppError) {
	d, err := scanCommentRow(q.QueryRow(
		ctx,
		"SELECT "+commentSelectColumnsJoined+" FROM comments c LEFT JOIN users u ON u.id = c.user_id WHERE c.id = $1 AND c.deleted = FALSE LIMIT 1",
		id,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return d, nil
}

// Insert inserts a new comment into PostgreSQL comments.
func (d *CommentDoc) Insert(ctx context.Context, q base.DBTX) *apperr.AppError {
	mentions := d.MentionedUsernames
	if mentions == nil {
		mentions = []string{}
	}
	likes := d.LikeUserIDs
	if likes == nil {
		likes = []uuid.UUID{}
	}
	_, err := q.Exec(
		ctx,
		"INSERT INTO comments ( "+
			"id, post_id, post_slug, user_id, author_username, author_full_name, "+
			"author_avatar_url, parent_id, reply_to_comment_id, reply_to_user_id, "+
			"reply_to_username, reply_to_full_name, mentioned_usernames, content, "+
			"like_user_ids, deleted, created_at, updated_at "+
			") VALUES ( "+
			"$1, $2, $3, $4, $5, $6, "+
			"$7, $8, $9, $10, "+
			"$11, $12, $13, $14, "+
			"$15, $16, $17, $18 "+
			")",
		d.ID, d.PostID, d.PostSlug, d.UserID, d.AuthorUsername, d.AuthorFullName,
		d.AuthorAvatarURL, d.ParentID, d.ReplyToCommentID, d.ReplyToUserID,
		d.ReplyToUsername, d.ReplyToFullName, mentions, d.Content,
		likes, d.Deleted, d.CreatedAt, d.UpdatedAt,
	)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// UpdateContent updates an active comment's content and mentioned usernames, returning the updated record (or nil).
func UpdateContent(ctx context.Context, q base.DBTX, id uuid.UUID, content string, mentionedUsernames []string) (*CommentDoc, *apperr.AppError) {
	if mentionedUsernames == nil {
		mentionedUsernames = []string{}
	}
	d, err := scanCommentRow(q.QueryRow(
		ctx,
		"UPDATE comments SET content = $2, mentioned_usernames = $3, updated_at = NOW() "+
			"WHERE id = $1 AND deleted = FALSE RETURNING "+commentSelectColumns,
		id, content, mentionedUsernames,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return d, nil
}

// SoftDeleteWithChildren soft-deletes a comment and all its direct replies, returning every deleted UUID.
func SoftDeleteWithChildren(ctx context.Context, q base.DBTX, id uuid.UUID) ([]uuid.UUID, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"UPDATE comments SET deleted = TRUE, updated_at = NOW() WHERE (id = $1 OR parent_id = $1) AND deleted = FALSE RETURNING id",
		id,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	deletedIDs := []uuid.UUID{}
	for rows.Next() {
		var cid uuid.UUID
		if err := rows.Scan(&cid); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		deletedIDs = append(deletedIDs, cid)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return deletedIDs, nil
}

// ToggleLike atomically toggles userID inside like_user_ids and returns (likeCount, hasLiked, found, err).
func ToggleLike(ctx context.Context, q base.DBTX, id, userID uuid.UUID) (int, bool, bool, *apperr.AppError) {
	var ids []uuid.UUID
	err := q.QueryRow(
		ctx,
		"UPDATE comments SET "+
			"like_user_ids = CASE "+
			"WHEN $2 = ANY(like_user_ids) THEN array_remove(like_user_ids, $2) "+
			"ELSE array_append(like_user_ids, $2) "+
			"END "+
			"WHERE id = $1 AND deleted = FALSE "+
			"RETURNING like_user_ids",
		id, userID,
	).Scan(&ids)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, apperr.Internal(err.Error())
	}
	return len(ids), slices.Contains(ids, userID), true, nil
}
