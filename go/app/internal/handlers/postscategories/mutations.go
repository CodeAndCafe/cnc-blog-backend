package postscategories

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/slug"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func listMyPosts(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		return appErr
	}
	ctx := r.Context()
	docs, appErr := post.ListAllActiveSummariesByUser(ctx, st.DB, authUser.ID)
	if appErr != nil {
		return appErr
	}
	viewerID := authUser.ID
	posts, appErr := enrichPostsListWithRedis(ctx, st.DB, st.Redis, docs, &viewerID)
	if appErr != nil {
		return appErr
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	writeExpressJSONForRequest(w, r, http.StatusOK, postsListResponse{Posts: posts})
	return nil
}

func updatePost(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		return appErr
	}
	body, appErr := decodeBodyValue(r)
	if appErr != nil {
		return appErr
	}
	ctx := r.Context()
	postRef := r.PathValue("slug")
	existing, appErr := post.FindActiveByIDOrSlug(ctx, st.DB, postRef)
	if appErr != nil {
		return appErr
	}
	if existing == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found!")
	}
	if existing.UserID == nil || *existing.UserID != authUser.ID {
		return apperr.StatusMessage(http.StatusForbidden, "You are not authorized to edit this post")
	}

	input, appErr := parseUpdatePostInput(body, existing, r.Method == http.MethodPatch)
	if appErr != nil {
		return appErr
	}

	updated, appErr := post.UpdateActiveByIDAndUser(ctx, st.DB, existing.ID, authUser.ID, input)
	if appErr != nil {
		return appErr
	}
	if updated == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found!")
	}

	viewerID := authUser.ID
	enriched, appErr := enrichPostReadWithRedis(ctx, st.DB, st.Redis, updated, &viewerID)
	if appErr != nil {
		return appErr
	}
	if newVer, ok := redisclient.BumpVersionReturn(ctx, st.Redis, redisclient.KeyPostsVersion); ok {
		st.PostCache.SetListVersion(newVer)
	}
	st.PostCache.InvalidateLists()
	st.PostCache.InvalidateCVDetail(authUser.Username)
	anonEnriched := enriched
	anonEnriched.IsOwner = false
	anonEnriched.CanEdit = false
	slugRef := updated.Slug
	idRef := updated.ID.String()
	reqRef := strings.TrimSpace(postRef)
	detailKeys := []string{slugRef, idRef}
	if reqRef != "" && reqRef != slugRef && reqRef != idRef {
		detailKeys = append(detailKeys, reqRef)
	}
	detailVer := st.PostCache.DetailVersion(ctx, st.Redis)
	if anonBody, mErr := apperr.MarshalJSONNoEscape(anonEnriched); mErr == nil {
		var owners []uuid.UUID
		if updated.UserID != nil {
			owners = []uuid.UUID{*updated.UserID}
		}
		st.PostCache.PutDetail(postcache.NewOwnedCachedPayload(anonBody, "", owners), detailKeys...)
		if st.Redis != nil {
			redisclient.SetBytes(ctx, st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), anonBody, redisclient.TTLPosts)
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, idRef), anonBody, redisclient.TTLPosts)
			if reqRef != "" && reqRef != slugRef && reqRef != idRef {
				redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, reqRef), anonBody, redisclient.TTLPosts)
			}
		}
	} else {
		st.PostCache.InvalidateDetail(detailKeys...)
		redisclient.Delete(ctx, st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), redisclient.KeyPostDetail(detailVer, idRef))
	}
	redisclient.Delete(ctx, st.Redis, redisclient.KeyCVDetail(authUser.Username, true))
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostsLists})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostDetail, Keys: detailKeys})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCVDetail, Keys: []string{authUser.Username}})
	}
	triggerAsyncPageListsWarmup(st)
	apperr.WriteExpressJSON(w, http.StatusOK, updatePostResponse{
		Message: "Post updated successfully",
		Post:    enriched,
	})
	return nil
}

func deletePost(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		return appErr
	}
	ctx := r.Context()
	postRef := r.PathValue("slug")
	existing, appErr := post.FindActiveByIDOrSlug(ctx, st.DB, postRef)
	if appErr != nil {
		return appErr
	}
	if existing == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found!")
	}
	if existing.UserID == nil || *existing.UserID != authUser.ID {
		return apperr.StatusMessage(http.StatusForbidden, "You can only delete your own posts")
	}

	deleted, appErr := post.SoftDeleteByIDAndUser(ctx, st.DB, existing.ID, authUser.ID)
	if appErr != nil {
		return appErr
	}
	if deleted == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found!")
	}

	if newVer, ok := redisclient.BumpVersionReturn(ctx, st.Redis, redisclient.KeyPostsVersion); ok {
		st.PostCache.SetListVersion(newVer)
	}
	slugRef := deleted.Slug
	idRef := deleted.ID.String()
	reqRef := strings.TrimSpace(postRef)
	detailKeys := []string{slugRef, idRef}
	if reqRef != "" && reqRef != slugRef && reqRef != idRef {
		detailKeys = append(detailKeys, reqRef)
	}
	detailVer := st.PostCache.DetailVersion(ctx, st.Redis)
	commentsVer := st.PostCache.CommentsVersion(ctx, st.Redis)
	st.PostCache.InvalidateLists()
	st.PostCache.InvalidateDetail(detailKeys...)
	st.PostCache.InvalidateCommentsForPost(detailKeys...)
	st.PostCache.InvalidateCVDetail(authUser.Username)
	delRedisKeys := []string{
		redisclient.KeyPostDetail(detailVer, slugRef),
		redisclient.KeyPostDetail(detailVer, idRef),
		redisclient.KeyPostComments(commentsVer, slugRef),
		redisclient.KeyPostComments(commentsVer, idRef),
		redisclient.KeyCVDetail(authUser.Username, true),
	}
	if reqRef != "" && reqRef != slugRef && reqRef != idRef {
		delRedisKeys = append(
			delRedisKeys,
			redisclient.KeyPostDetail(detailVer, reqRef),
			redisclient.KeyPostComments(commentsVer, reqRef),
		)
	}
	redisclient.Delete(ctx, st.Redis, delRedisKeys...)
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostsLists})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostDetail, Keys: detailKeys})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCommentsPost, Keys: detailKeys})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCVDetail, Keys: []string{authUser.Username}})
	}
	triggerAsyncPageListsWarmup(st)
	apperr.WriteExpressJSON(w, http.StatusOK, deletePostResponse{
		Message: "Post deleted successfully",
		Deleted: true,
		PostID:  deleted.ID,
		Slug:    deleted.Slug,
	})
	return nil
}

func buildUniquePostSlug(postID uuid.UUID, title string, translations post.PostTranslations) string {
	shortID := base.UUIDRandomSuffix(postID, 8)
	baseSlug := slug.GeneratePostSlug(title)
	if baseSlug == "" {
		for _, fallbackLoc := range [3]string{"en", "vi", "ja"} {
			if tr, exists := translations[fallbackLoc]; exists {
				if candidate := slug.GeneratePostSlug(tr.Title); candidate != "" {
					baseSlug = candidate
					break
				}
			}
		}
	}
	if baseSlug == "" {
		return "post-" + shortID
	}
	return baseSlug + "-" + shortID
}

func createPost(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		return appErr
	}
	body, appErr := decodeBodyValue(r)
	if appErr != nil {
		return appErr
	}
	input, appErr := parseCreatePostInput(body)
	if appErr != nil {
		return appErr
	}

	postID := base.GenerateUUID()
	postSlug := buildUniquePostSlug(postID, input.title, input.translations)

	now := time.Now().UTC()
	ownerID := authUser.ID
	doc := post.PostDoc{
		ID:            postID,
		UserID:        &ownerID,
		Title:         input.title,
		Content:       input.content,
		Description:   input.description,
		Image:         input.image,
		Categories:    input.categories,
		Slug:          postSlug,
		DefaultLocale: input.defaultLocale,
		Translations:  input.translations,
		Deleted:       false,
		DeletedAt:     nil,
		CreatedAt:     now,
		UpdatedAt:     now,
		Version:       0,
	}

	if appErr := doc.Insert(r.Context(), st.DB); appErr != nil {
		return appErr
	}

	if newVer, ok := redisclient.BumpVersionReturn(r.Context(), st.Redis, redisclient.KeyPostsVersion); ok {
		st.PostCache.SetListVersion(newVer)
	}
	st.PostCache.InvalidateLists()
	st.PostCache.InvalidateCVDetail(authUser.Username)
	redisclient.Delete(r.Context(), st.Redis, redisclient.KeyCVDetail(authUser.Username, true))
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostsLists})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCVDetail, Keys: []string{authUser.Username}})
	}
	// Pre-warm the newly created post detail and page 1 lists in the background without slowing POST /api/posts.
	go func(created post.PostDoc) {
		warmCtx, cancel := context.WithTimeout(context.Background(), mutationWarmupTimeout)
		defer cancel()
		if enriched, eErr := enrichPostReadWithRedis(warmCtx, st.DB, st.Redis, &created, nil); eErr == nil {
			if body, mErr := apperr.MarshalJSONNoEscape(enriched); mErr == nil {
				detailVer := st.PostCache.DetailVersion(warmCtx, st.Redis)
				slugRef := created.Slug
				idRef := created.ID.String()
				var owners []uuid.UUID
				if created.UserID != nil {
					owners = []uuid.UUID{*created.UserID}
				}
				p := postcache.NewOwnedCachedPayload(body, "", owners)
				st.PostCache.PutDetail(p, slugRef, idRef)
				if st.Redis != nil {
					redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), body, redisclient.TTLPosts)
					redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, idRef), body, redisclient.TTLPosts)
				}
			}
		}
		WarmRecentPostsCache(warmCtx, st, mutationWarmupLimit, false)
	}(doc)
	apperr.WriteExpressJSON(w, http.StatusCreated, createPostResponse{
		Message: "Post created successfully",
		Post:    doc.ToCreateJSON(),
	})
	return nil
}
