// Package comments implements real-time post comments, 2-level threaded replies, likes,
// notification fan-out, and SSE live comment stream ported from
// rust/app/src/units/util/handlers/comments.rs.
package comments

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/comment"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/cv"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/notification"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

const sseKeepAliveInterval = 15 * time.Second

// RegisterJSONRoutes registers JSON CRUD & like routes (mounted under JSON body limit + compression).
func RegisterJSONRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/posts/{slug}/comments", func(w http.ResponseWriter, r *http.Request) {
		listPostComments(w, r, st)
	})
	mux.HandleFunc("POST /api/posts/{slug}/comments", func(w http.ResponseWriter, r *http.Request) {
		createPostComment(w, r, st)
	})
	mux.HandleFunc("PUT /api/comments/{id}", func(w http.ResponseWriter, r *http.Request) {
		updateComment(w, r, st)
	})
	mux.HandleFunc("DELETE /api/comments/{id}", func(w http.ResponseWriter, r *http.Request) {
		deleteComment(w, r, st)
	})
	mux.HandleFunc("POST /api/comments/{id}/like", func(w http.ResponseWriter, r *http.Request) {
		toggleCommentLike(w, r, st)
	})
}

// RegisterSSERoutes registers the long-lived SSE stream route (mounted WITHOUT JSON body limit/compression).
func RegisterSSERoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/posts/{slug}/comments/stream", func(w http.ResponseWriter, r *http.Request) {
		streamPostComments(w, r, st)
	})
}

type createCommentRequest struct {
	Content          string  `json:"content"`
	ParentID         *string `json:"parentId"`
	ReplyToCommentID *string `json:"replyToCommentId"`
}

type updateCommentRequest struct {
	Content string `json:"content"`
}

type commentListResponse struct {
	PostID     uuid.UUID                 `json:"postId"`
	PostSlug   string                    `json:"postSlug"`
	TotalCount int                       `json:"totalCount"`
	Comments   []comment.CommentViewJSON `json:"comments"`
}

type commentMutationResponse struct {
	Message string                  `json:"message"`
	Comment comment.CommentViewJSON `json:"comment"`
}

type commentDeleteResponse struct {
	Message    string      `json:"message"`
	DeletedIDs []uuid.UUID `json:"deletedIds"`
}

type commentLikeResponse struct {
	CommentID uuid.UUID `json:"commentId"`
	LikeCount int       `json:"likeCount"`
	HasLiked  bool      `json:"hasLiked"`
}

type commentConnectedEvent struct {
	PostID   uuid.UUID `json:"postId"`
	PostSlug string    `json:"postSlug"`
}

func parseOptionalCommentUUID(raw *string) (*uuid.UUID, *apperr.AppError) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, nil
	}
	id, appErr := base.ParseUUIDID(trimmed, "Comment")
	if appErr != nil {
		return nil, appErr
	}
	return &id, nil
}

func optionalViewerID(r *http.Request, secret string) *uuid.UUID {
	tok, ok := middleware.ExtractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		return nil
	}
	u, err := middleware.VerifyJWT(tok, secret)
	if err != nil {
		return nil
	}
	id := u.ID
	return &id
}

func resolveAuthorProfile(ctx context.Context, st *state.AppState, userID uuid.UUID) (string, string, string, *apperr.AppError) {
	u, appErr := user.FindByID(ctx, st.DB, userID)
	if appErr != nil {
		return "", "", "", appErr
	}
	if u == nil {
		return "", "", "", apperr.StatusMessage(http.StatusUnauthorized, "User account not found")
	}
	fullName := u.FullName
	if strings.TrimSpace(fullName) == "" {
		fullName = u.Username
	}
	avatar := ""
	if u.AvatarImageURL != nil {
		avatar = *u.AvatarImageURL
	}
	return u.Username, fullName, cv.SanitizeURL(avatar), nil
}

func buildCommentEntry(postID uuid.UUID, postSlug string, docs []comment.CommentDoc) (postcache.CachedCommentEntry, comment.PostCommentsLookup, *apperr.AppError) {
	if docs == nil {
		docs = []comment.CommentDoc{}
	}
	tree := comment.BuildCommentTree(docs, nil)
	totalCount := 0
	for i := range tree {
		totalCount += 1 + len(tree[i].Replies)
	}
	anonBody, err := apperr.MarshalJSONNoEscape(commentListResponse{
		PostID:     postID,
		PostSlug:   postSlug,
		TotalCount: totalCount,
		Comments:   tree,
	})
	if err != nil {
		return postcache.CachedCommentEntry{}, comment.PostCommentsLookup{}, apperr.Internal(err.Error())
	}
	payload := comment.PostCommentsLookup{
		PostID:   postID,
		PostSlug: postSlug,
		Comments: docs,
	}
	p := postcache.NewCachedPayload(anonBody, "")
	return postcache.CachedCommentEntry{
		AnonBody:    anonBody,
		AnonETag:    p.ETag,
		RawValue:    payload,
		AnonPayload: &p,
	}, payload, nil
}

func extractCachedCommentsPayload(raw any) (comment.PostCommentsLookup, bool) {
	switch v := raw.(type) {
	case comment.PostCommentsLookup:
		return v, true
	case *comment.PostCommentsLookup:
		if v != nil {
			return *v, true
		}
		return comment.PostCommentsLookup{}, false
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return comment.PostCommentsLookup{}, false
		}
		var parsed comment.PostCommentsLookup
		if err := json.Unmarshal(b, &parsed); err != nil {
			return comment.PostCommentsLookup{}, false
		}
		return parsed, true
	}
}

func writeCommentEntryResponse(w http.ResponseWriter, r *http.Request, entry postcache.CachedCommentEntry, viewerID *uuid.UUID) {
	if viewerID == nil {
		if entry.AnonPayload != nil {
			middleware.WritePrecompressedJSON(
				w, r, http.StatusOK,
				entry.AnonPayload.Body, entry.AnonPayload.ETag,
				entry.AnonPayload.GzipBytes, entry.AnonPayload.BrotliBytes,
			)
			return
		}
		apperr.WriteExpressJSONBytesWithETag(w, http.StatusOK, entry.AnonBody, entry.AnonETag)
		return
	}
	rec, ok := extractCachedCommentsPayload(entry.RawValue)
	if !ok {
		apperr.WriteExpressJSONBytesWithETag(w, http.StatusOK, entry.AnonBody, entry.AnonETag)
		return
	}
	tree := comment.BuildCommentTree(rec.Comments, viewerID)
	totalCount := 0
	for i := range tree {
		totalCount += 1 + len(tree[i].Replies)
	}
	apperr.WriteExpressJSON(w, http.StatusOK, commentListResponse{
		PostID:     rec.PostID,
		PostSlug:   rec.PostSlug,
		TotalCount: totalCount,
		Comments:   tree,
	})
}

func invalidatePostCommentsCache(ctx context.Context, st *state.AppState, postID uuid.UUID, postSlug string) {
	if st == nil {
		return
	}
	idRef := postID.String()
	rawKeys := []string{postSlug, idRef}
	if st.DB != nil {
		if histSlugs, hErr := post.ListSlugHistory(ctx, st.DB, postID); hErr == nil && len(histSlugs) > 0 {
			rawKeys = append(rawKeys, histSlugs...)
		}
	}
	seen := make(map[string]struct{}, len(rawKeys)*2)
	keys := make([]string, 0, len(rawKeys)*2)
	addKey := func(raw string) {
		t := strings.TrimSpace(raw)
		if t == "" {
			return
		}
		if _, dup := seen[t]; !dup {
			seen[t] = struct{}{}
			keys = append(keys, t)
		}
	}
	for _, rk := range rawKeys {
		addKey(rk)
		if f := utilrs.FormatSlugStr(strings.TrimSpace(rk)); f != "" {
			addKey(f)
		}
	}

	commentsVer := st.PostCache.CommentsVersion(ctx, st.Redis)
	st.PostCache.InvalidateCommentsForPost(keys...)
	if st.Redis != nil {
		delKeys := make([]string, 0, len(keys))
		for _, k := range keys {
			delKeys = append(delKeys, redisclient.KeyPostComments(commentsVer, k))
		}
		redisclient.Delete(ctx, st.Redis, delKeys...)
	}
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{
			Scope: postcache.ScopeCommentsPost,
			Keys:  keys,
		})
	}
}

func listPostComments(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ctx := r.Context()
	rawSlug := r.PathValue("slug")
	trimmed := strings.TrimSpace(rawSlug)
	formatted := utilrs.FormatSlugStr(trimmed)
	viewerID := optionalViewerID(r, st.Config.AccessTokenSecret)

	cache := st.PostCache
	commentsVer := cache.CommentsVersion(ctx, st.Redis)

	if entry, ok := cache.GetComments(trimmed); ok {
		writeCommentEntryResponse(w, r, entry, viewerID)
		return
	}
	if formatted != "" && formatted != trimmed {
		if entry, ok := cache.GetComments(formatted); ok {
			writeCommentEntryResponse(w, r, entry, viewerID)
			return
		}
	}

	if st.Redis != nil {
		redisLookupKeys := []string{trimmed}
		if formatted != "" && formatted != trimmed {
			redisLookupKeys = append(redisLookupKeys, formatted)
		}
		for _, lk := range redisLookupKeys {
			if raw, ok := redisclient.GetBytesFast(ctx, st.Redis, redisclient.KeyPostComments(commentsVer, lk)); ok {
				var cached comment.PostCommentsLookup
				if err := json.Unmarshal(raw, &cached); err == nil && cached.PostID != uuid.Nil {
					if entry, _, bErr := buildCommentEntry(cached.PostID, cached.PostSlug, cached.Comments); bErr == nil {
						cache.PutComments(entry, cached.PostSlug, cached.PostID.String(), lk)
						writeCommentEntryResponse(w, r, entry, viewerID)
						return
					}
				}
			}
		}
	}

	sfKey := fmt.Sprintf("v%d:%s", commentsVer, trimmed)
	entry, appErr := cache.DoComments(ctx, sfKey, func(sfCtx context.Context) (postcache.CachedCommentEntry, *apperr.AppError) {
		if existing, ok := cache.GetComments(trimmed); ok {
			return existing, nil
		}
		if formatted != "" && formatted != trimmed {
			if existing, ok := cache.GetComments(formatted); ok {
				return existing, nil
			}
		}
		lookup, qErr := comment.FindPostAndListActiveByIDOrSlug(sfCtx, st.DB, rawSlug)
		if qErr != nil {
			return postcache.CachedCommentEntry{}, qErr
		}
		if lookup == nil {
			return postcache.CachedCommentEntry{}, apperr.StatusMessage(http.StatusNotFound, "Post not found")
		}
		built, rec, bErr := buildCommentEntry(lookup.PostID, lookup.PostSlug, lookup.Comments)
		if bErr != nil {
			return postcache.CachedCommentEntry{}, bErr
		}
		idRef := lookup.PostID.String()
		cacheKeys := []string{lookup.PostSlug, idRef}
		if lookup.MatchedHistorySlug != "" && lookup.MatchedHistorySlug != lookup.PostSlug && lookup.MatchedHistorySlug != idRef {
			cacheKeys = append(cacheKeys, lookup.MatchedHistorySlug)
		}
		cache.PutComments(built, cacheKeys...)
		if st.Redis != nil {
			if recBytes, mErr := apperr.MarshalJSONNoEscape(rec); mErr == nil {
				redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostComments(commentsVer, lookup.PostSlug), recBytes, redisclient.TTLPostComments)
				redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostComments(commentsVer, idRef), recBytes, redisclient.TTLPostComments)
				if lookup.MatchedHistorySlug != "" && lookup.MatchedHistorySlug != lookup.PostSlug && lookup.MatchedHistorySlug != idRef {
					redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostComments(commentsVer, lookup.MatchedHistorySlug), recBytes, redisclient.TTLPostComments)
				}
			}
		}
		return built, nil
	})
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	writeCommentEntryResponse(w, r, entry, viewerID)
}

func writePing(w http.ResponseWriter) error {
	if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func serveCommentSSE(w http.ResponseWriter, ctx context.Context, hub *realtime.RealtimeHub, postID uuid.UUID, postSlug string, keepAlive time.Duration) {
	sub := hub.SubscribeCommentsForPost(postID)
	defer sub.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	h.Del("ETag")
	w.WriteHeader(http.StatusOK)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	if hub.IsShuttingDown() {
		return
	}
	connBytes, err := apperr.MarshalJSONNoEscape(commentConnectedEvent{PostID: postID, PostSlug: postSlug})
	if err != nil {
		connBytes = []byte("{}")
	}
	if err := realtime.WriteSSEEvent(w, "connected", string(connBytes)); err != nil {
		return
	}

	ticker := time.NewTicker(keepAlive)
	defer ticker.Stop()
	shutdownCh := hub.ShutdownChan()

	for {
		select {
		case <-shutdownCh:
			return
		case <-ctx.Done():
			return
		default:
		}
		select {
		case <-shutdownCh:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := writePing(w); err != nil {
				return
			}
		case <-sub.Notify():
			for {
				if hub.IsShuttingDown() {
					return
				}
				ev, lagged, ok := sub.TryRecv()
				if lagged > 0 {
					if err := realtime.WriteSSEEvent(w, realtime.SSEResyncEvent, realtime.SSEResyncData); err != nil {
						return
					}
					continue
				}
				if !ok {
					break
				}
				if ev.PostID == postID {
					if payload, mErr := apperr.MarshalJSONNoEscape(ev); mErr == nil {
						if err := realtime.WriteSSEEvent(w, "comment", string(payload)); err != nil {
							return
						}
					}
				}
			}
		}
	}
}

func streamPostComments(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ctx := r.Context()
	p, appErr := post.FindMetaActiveByIDOrSlug(ctx, st.DB, r.PathValue("slug"))
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if p == nil {
		apperr.StatusMessage(http.StatusNotFound, "Post not found").WriteResponse(w)
		return
	}
	serveCommentSSE(w, ctx, st.Realtime, p.ID, p.Slug, sseKeepAliveInterval)
}

func createPostComment(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if !redisclient.EnforceRateLimit(w, r, st.Redis, "comment:user", authUser.ID.String(), 20, time.Minute) {
		return
	}
	body, appErr := apperr.DecodeAppJSON[createCommentRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	p, appErr := post.FindMetaActiveByIDOrSlug(ctx, st.DB, r.PathValue("slug"))
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if p == nil {
		apperr.StatusMessage(http.StatusNotFound, "Post not found").WriteResponse(w)
		return
	}

	content, appErr := comment.SanitizeCommentContent(body.Content)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mentionedUsernames := comment.ExtractMentionedUsernames(content)

	replyToParam, appErr := parseOptionalCommentUUID(body.ReplyToCommentID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	parentParam, appErr := parseOptionalCommentUUID(body.ParentID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	targetLookupID := replyToParam
	if targetLookupID == nil {
		targetLookupID = parentParam
	}

	var targetComment *comment.CommentDoc
	if targetLookupID != nil {
		found, fErr := comment.FindActiveByID(ctx, st.DB, *targetLookupID)
		if fErr != nil {
			fErr.WriteResponse(w)
			return
		}
		if found == nil || found.PostID != p.ID {
			apperr.StatusMessage(http.StatusNotFound, "Target comment not found").WriteResponse(w)
			return
		}
		targetComment = found
	}

	var parentID, replyToCommentID, replyToUserID *uuid.UUID
	var replyToUsername, replyToFullName *string
	if targetComment != nil {
		if targetComment.UserID != authUser.ID && strings.TrimSpace(targetComment.AuthorUsername) != "" {
			already := false
			for _, u := range mentionedUsernames {
				if strings.EqualFold(u, targetComment.AuthorUsername) {
					already = true
					break
				}
			}
			if !already {
				mentionedUsernames = append(mentionedUsernames, targetComment.AuthorUsername)
			}
		}
		rootID := targetComment.ID
		if targetComment.ParentID != nil {
			rootID = *targetComment.ParentID
		}
		parentID = &rootID
		tid := targetComment.ID
		replyToCommentID = &tid
		tuid := targetComment.UserID
		replyToUserID = &tuid
		tun := targetComment.AuthorUsername
		replyToUsername = &tun
		tfn := targetComment.AuthorFullName
		replyToFullName = &tfn
	}

	authorUsername, authorFullName, authorAvatarURL, appErr := resolveAuthorProfile(ctx, st, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	now := time.Now().UTC()
	doc := comment.CommentDoc{
		ID:                 base.GenerateUUID(),
		PostID:             p.ID,
		PostSlug:           p.Slug,
		UserID:             authUser.ID,
		AuthorUsername:     authorUsername,
		AuthorFullName:     authorFullName,
		AuthorAvatarURL:    authorAvatarURL,
		ParentID:           parentID,
		ReplyToCommentID:   replyToCommentID,
		ReplyToUserID:      replyToUserID,
		ReplyToUsername:    replyToUsername,
		ReplyToFullName:    replyToFullName,
		MentionedUsernames: mentionedUsernames,
		Content:            content,
		LikeUserIDs:        []uuid.UUID{},
		Deleted:            false,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if appErr := doc.Insert(ctx, st.DB); appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	notified := map[uuid.UUID]struct{}{authUser.ID: {}}
	preview := notification.MakeNotificationPreview(content)
	var pending []notification.NotificationDoc

	if targetComment != nil {
		if _, seen := notified[targetComment.UserID]; !seen {
			notified[targetComment.UserID] = struct{}{}
			pending = append(pending, notification.NotificationDoc{
				ID:              base.GenerateUUID(),
				RecipientUserID: targetComment.UserID,
				ActorUserID:     authUser.ID,
				ActorUsername:   authorUsername,
				ActorFullName:   authorFullName,
				ActorAvatarURL:  authorAvatarURL,
				Kind:            "reply",
				PostID:          p.ID,
				PostSlug:        p.Slug,
				PostTitle:       p.Title,
				CommentID:       doc.ID,
				Preview:         preview,
				IsRead:          false,
				CreatedAt:       now,
			})
		}
	}

	if len(mentionedUsernames) > 0 {
		mentionedUsers, mErr := user.FindByUsernamesCaseInsensitive(ctx, st.DB, mentionedUsernames)
		if mErr != nil {
			mErr.WriteResponse(w)
			return
		}
		for i := range mentionedUsers {
			mu := mentionedUsers[i]
			if !mu.EmailVerified {
				continue
			}
			if _, seen := notified[mu.ID]; !seen {
				notified[mu.ID] = struct{}{}
				pending = append(pending, notification.NotificationDoc{
					ID:              base.GenerateUUID(),
					RecipientUserID: mu.ID,
					ActorUserID:     authUser.ID,
					ActorUsername:   authorUsername,
					ActorFullName:   authorFullName,
					ActorAvatarURL:  authorAvatarURL,
					Kind:            "mention",
					PostID:          p.ID,
					PostSlug:        p.Slug,
					PostTitle:       p.Title,
					CommentID:       doc.ID,
					Preview:         preview,
					IsRead:          false,
					CreatedAt:       now,
				})
			}
		}
	}

	if p.UserID != nil {
		if _, seen := notified[*p.UserID]; !seen {
			notified[*p.UserID] = struct{}{}
			pending = append(pending, notification.NotificationDoc{
				ID:              base.GenerateUUID(),
				RecipientUserID: *p.UserID,
				ActorUserID:     authUser.ID,
				ActorUsername:   authorUsername,
				ActorFullName:   authorFullName,
				ActorAvatarURL:  authorAvatarURL,
				Kind:            "post_comment",
				PostID:          p.ID,
				PostSlug:        p.Slug,
				PostTitle:       p.Title,
				CommentID:       doc.ID,
				Preview:         preview,
				IsRead:          false,
				CreatedAt:       now,
			})
		}
	}

	if len(pending) > 0 {
		if nErr := notification.InsertBatch(ctx, st.DB, pending); nErr != nil {
			nErr.WriteResponse(w)
			return
		}
		recipientIDs := make([]uuid.UUID, len(pending))
		for i := range pending {
			recipientIDs[i] = pending[i].RecipientUserID
		}
		unreadByUser, cErr := notification.CountUnreadForUsers(ctx, st.DB, recipientIDs)
		if cErr != nil {
			cErr.WriteResponse(w)
			return
		}
		if st.Redis != nil {
			entries := make(map[string]uint64, len(pending))
			for i := range pending {
				uid := pending[i].RecipientUserID
				entries[redisclient.KeyNotifUnread(uid)] = unreadByUser[uid]
			}
			redisclient.SetUint64Batch(ctx, st.Redis, entries, redisclient.TTLUnread)
		}
		for i := range pending {
			n := pending[i]
			nid := n.ID
			st.Realtime.PublishNotification(realtime.NotificationStreamEvent{
				RecipientUserID: n.RecipientUserID,
				Kind:            "notification_created",
				UnreadCount:     unreadByUser[n.RecipientUserID],
				Notification:    n.ToViewJSON(),
				NotificationID:  &nid,
			})
		}
	}

	invalidatePostCommentsCache(ctx, st, p.ID, p.Slug)

	zeroLikes := 0
	st.Realtime.PublishComment(realtime.CommentStreamEvent{
		Kind:        "comment_created",
		PostID:      p.ID,
		PostSlug:    p.Slug,
		CommentID:   doc.ID,
		ParentID:    doc.ParentID,
		Comment:     doc.ToViewJSON(nil, []comment.CommentViewJSON{}),
		LikeCount:   &zeroLikes,
		ActorUserID: authUser.ID,
	})

	viewerID := authUser.ID
	apperr.WriteExpressJSON(w, http.StatusCreated, commentMutationResponse{
		Message: "Comment posted successfully",
		Comment: doc.ToViewJSON(&viewerID, []comment.CommentViewJSON{}),
	})
}

func updateComment(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	commentID, appErr := base.ParseUUIDID(r.PathValue("id"), "Comment")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	body, appErr := apperr.DecodeAppJSON[updateCommentRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	existing, appErr := comment.FindActiveByID(ctx, st.DB, commentID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existing == nil {
		apperr.StatusMessage(http.StatusNotFound, "Comment not found").WriteResponse(w)
		return
	}
	if existing.UserID != authUser.ID {
		apperr.StatusMessage(http.StatusForbidden, "You are not authorized to edit this comment").WriteResponse(w)
		return
	}
	content, appErr := comment.SanitizeCommentContent(body.Content)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	mentions := comment.ExtractMentionedUsernames(content)
	updated, appErr := comment.UpdateContent(ctx, st.DB, existing.ID, content, mentions)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if updated == nil {
		apperr.StatusMessage(http.StatusNotFound, "Comment not found").WriteResponse(w)
		return
	}

	invalidatePostCommentsCache(ctx, st, updated.PostID, updated.PostSlug)

	likes := len(updated.LikeUserIDs)
	st.Realtime.PublishComment(realtime.CommentStreamEvent{
		Kind:        "comment_updated",
		PostID:      updated.PostID,
		PostSlug:    updated.PostSlug,
		CommentID:   updated.ID,
		ParentID:    updated.ParentID,
		Comment:     updated.ToViewJSON(nil, []comment.CommentViewJSON{}),
		LikeCount:   &likes,
		ActorUserID: authUser.ID,
	})

	viewerID := authUser.ID
	apperr.WriteExpressJSON(w, http.StatusOK, commentMutationResponse{
		Message: "Comment updated successfully",
		Comment: updated.ToViewJSON(&viewerID, []comment.CommentViewJSON{}),
	})
}

func deleteComment(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	commentID, appErr := base.ParseUUIDID(r.PathValue("id"), "Comment")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	existing, appErr := comment.FindActiveByID(ctx, st.DB, commentID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existing == nil {
		apperr.StatusMessage(http.StatusNotFound, "Comment not found").WriteResponse(w)
		return
	}
	isCommentOwner := existing.UserID == authUser.ID
	isPostOwner := false
	if !isCommentOwner {
		pm, pErr := post.FindMetaByID(ctx, st.DB, existing.PostID)
		if pErr != nil {
			pErr.WriteResponse(w)
			return
		}
		isPostOwner = pm != nil && pm.UserID != nil && *pm.UserID == authUser.ID
	}
	if !isCommentOwner && !isPostOwner {
		apperr.StatusMessage(http.StatusForbidden, "You are not authorized to delete this comment").WriteResponse(w)
		return
	}
	deletedIDs, appErr := comment.SoftDeleteWithChildren(ctx, st.DB, existing.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	invalidatePostCommentsCache(ctx, st, existing.PostID, existing.PostSlug)

	st.Realtime.PublishComment(realtime.CommentStreamEvent{
		Kind:        "comment_deleted",
		PostID:      existing.PostID,
		PostSlug:    existing.PostSlug,
		CommentID:   existing.ID,
		ParentID:    existing.ParentID,
		DeletedIDs:  deletedIDs,
		ActorUserID: authUser.ID,
	})
	apperr.WriteExpressJSON(w, http.StatusOK, commentDeleteResponse{
		Message:    "Comment deleted successfully",
		DeletedIDs: deletedIDs,
	})
}

func toggleCommentLike(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	commentID, appErr := base.ParseUUIDID(r.PathValue("id"), "Comment")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	existing, appErr := comment.FindActiveByID(ctx, st.DB, commentID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existing == nil {
		apperr.StatusMessage(http.StatusNotFound, "Comment not found").WriteResponse(w)
		return
	}
	likeCount, hasLiked, found, appErr := comment.ToggleLike(ctx, st.DB, existing.ID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if !found {
		apperr.StatusMessage(http.StatusNotFound, "Comment not found").WriteResponse(w)
		return
	}

	canonicalPostSlug := existing.PostSlug
	if hasLiked && existing.UserID != authUser.ID {
		alreadyUnread, hErr := notification.HasUnreadLikeNotification(ctx, st.DB, existing.UserID, authUser.ID, existing.ID)
		if hErr != nil {
			hErr.WriteResponse(w)
			return
		}
		if !alreadyUnread {
			actor, uErr := user.FindByID(ctx, st.DB, authUser.ID)
			if uErr != nil {
				uErr.WriteResponse(w)
				return
			}
			if actor != nil {
				postTitle := ""
				if pm, pErr := post.FindMetaByID(ctx, st.DB, existing.PostID); pErr != nil {
					pErr.WriteResponse(w)
					return
				} else if pm != nil {
					postTitle = pm.Title
					if pm.Slug != "" {
						canonicalPostSlug = pm.Slug
					}
				}
				actorFullName := actor.FullName
				if strings.TrimSpace(actorFullName) == "" {
					actorFullName = actor.Username
				}
				actorAvatar := ""
				if actor.AvatarImageURL != nil {
					actorAvatar = *actor.AvatarImageURL
				}
				notif := notification.NotificationDoc{
					ID:              base.GenerateUUID(),
					RecipientUserID: existing.UserID,
					ActorUserID:     authUser.ID,
					ActorUsername:   actor.Username,
					ActorFullName:   actorFullName,
					ActorAvatarURL:  cv.SanitizeURL(actorAvatar),
					Kind:            "comment_like",
					PostID:          existing.PostID,
					PostSlug:        canonicalPostSlug,
					PostTitle:       postTitle,
					CommentID:       existing.ID,
					Preview:         notification.MakeNotificationPreview(existing.Content),
					IsRead:          false,
					CreatedAt:       time.Now().UTC(),
				}
				if iErr := notif.Insert(ctx, st.DB); iErr != nil {
					iErr.WriteResponse(w)
					return
				}
				unread, cErr := notification.CountUnread(ctx, st.DB, notif.RecipientUserID)
				if cErr != nil {
					cErr.WriteResponse(w)
					return
				}
				redisclient.SetUint64(ctx, st.Redis, redisclient.KeyNotifUnread(notif.RecipientUserID), unread, redisclient.TTLUnread)
				nid := notif.ID
				st.Realtime.PublishNotification(realtime.NotificationStreamEvent{
					RecipientUserID: notif.RecipientUserID,
					Kind:            "notification_created",
					UnreadCount:     unread,
					Notification:    notif.ToViewJSON(),
					NotificationID:  &nid,
				})
			}
		}
	}

	invalidatePostCommentsCache(ctx, st, existing.PostID, canonicalPostSlug)

	lc := likeCount
	st.Realtime.PublishComment(realtime.CommentStreamEvent{
		Kind:        "comment_liked",
		PostID:      existing.PostID,
		PostSlug:    canonicalPostSlug,
		CommentID:   existing.ID,
		ParentID:    existing.ParentID,
		LikeCount:   &lc,
		ActorUserID: authUser.ID,
	})
	apperr.WriteExpressJSON(w, http.StatusOK, commentLikeResponse{
		CommentID: existing.ID,
		LikeCount: likeCount,
		HasLiked:  hasLiked,
	})
}
