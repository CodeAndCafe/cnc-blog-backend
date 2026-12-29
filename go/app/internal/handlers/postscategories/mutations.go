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
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

func buildPostCacheKeys(refs ...string) []string {
	seen := make(map[string]struct{}, len(refs)*2)
	out := make([]string, 0, len(refs)*2)
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		if _, dup := seen[trimmed]; !dup {
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	for _, ref := range refs {
		add(ref)
		if formatted := utilrs.FormatSlugStr(strings.TrimSpace(ref)); formatted != "" {
			add(formatted)
		}
	}
	return out
}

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

	isPatch := r.Method == http.MethodPatch
	updateRes, appErr := post.UpdateActiveWithSlugLifecycle(
		ctx,
		st.DB,
		existing.ID,
		authUser.ID,
		func(locked *post.PostDoc) (post.PostUpdateInput, *apperr.AppError) {
			return parseUpdatePostInput(body, locked, isPatch)
		},
	)
	if appErr != nil {
		return appErr
	}
	if updateRes == nil || updateRes.Post == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found!")
	}
	updated := updateRes.Post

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
	rawKeys := make([]string, 0, 4+len(updateRes.HistoricalSlugs))
	rawKeys = append(rawKeys, slugRef, updateRes.OldSlug, idRef, reqRef)
	rawKeys = append(rawKeys, updateRes.HistoricalSlugs...)
	allKeys := buildPostCacheKeys(rawKeys...)

	detailVer := st.PostCache.DetailVersion(ctx, st.Redis)
	if anonBody, mErr := apperr.MarshalJSONNoEscape(anonEnriched); mErr == nil {
		var owners []uuid.UUID
		if updated.UserID != nil {
			owners = []uuid.UUID{*updated.UserID}
		}
		st.PostCache.InvalidateDetail(allKeys...)
		st.PostCache.PutDetail(postcache.NewOwnedCachedPayload(anonBody, "", owners), slugRef, idRef)
		if st.Redis != nil {
			redisclient.SetBytes(ctx, st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), anonBody, redisclient.TTLPosts)
			redisclient.SetBytes(ctx, st.Redis, redisclient.KeyPostDetail(detailVer, idRef), anonBody, redisclient.TTLPosts)
			aliasRedisKeys := make([]string, 0, len(allKeys))
			for _, k := range allKeys {
				if k != slugRef && k != idRef {
					aliasRedisKeys = append(aliasRedisKeys, redisclient.KeyPostDetail(detailVer, k))
				}
			}
			if len(aliasRedisKeys) > 0 {
				redisclient.Delete(ctx, st.Redis, aliasRedisKeys...)
			}
		}
	} else {
		st.PostCache.InvalidateDetail(allKeys...)
		if st.Redis != nil {
			delDetailKeys := make([]string, 0, len(allKeys))
			for _, k := range allKeys {
				delDetailKeys = append(delDetailKeys, redisclient.KeyPostDetail(detailVer, k))
			}
			redisclient.Delete(ctx, st.Redis, delDetailKeys...)
		}
	}
	if updateRes.SlugChanged {
		commentsVer := st.PostCache.CommentsVersion(ctx, st.Redis)
		st.PostCache.InvalidateCommentsForPost(allKeys...)
		if st.Redis != nil {
			delCommentKeys := make([]string, 0, len(allKeys))
			for _, k := range allKeys {
				delCommentKeys = append(delCommentKeys, redisclient.KeyPostComments(commentsVer, k))
			}
			redisclient.Delete(ctx, st.Redis, delCommentKeys...)
		}
	}
	redisclient.Delete(ctx, st.Redis, redisclient.KeyCVDetail(authUser.Username, true))
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostsLists})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostDetail, Keys: allKeys})
		if updateRes.SlugChanged {
			st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCommentsPost, Keys: allKeys})
		}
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
	histSlugs, _ := post.ListSlugHistory(ctx, st.DB, deleted.ID)

	if newVer, ok := redisclient.BumpVersionReturn(ctx, st.Redis, redisclient.KeyPostsVersion); ok {
		st.PostCache.SetListVersion(newVer)
	}
	slugRef := deleted.Slug
	idRef := deleted.ID.String()
	reqRef := strings.TrimSpace(postRef)
	rawKeys := make([]string, 0, 3+len(histSlugs))
	rawKeys = append(rawKeys, slugRef, idRef, reqRef)
	rawKeys = append(rawKeys, histSlugs...)
	allKeys := buildPostCacheKeys(rawKeys...)

	detailVer := st.PostCache.DetailVersion(ctx, st.Redis)
	commentsVer := st.PostCache.CommentsVersion(ctx, st.Redis)
	st.PostCache.InvalidateLists()
	st.PostCache.InvalidateDetail(allKeys...)
	st.PostCache.InvalidateCommentsForPost(allKeys...)
	st.PostCache.InvalidateCVDetail(authUser.Username)
	if st.Redis != nil {
		delRedisKeys := make([]string, 0, len(allKeys)*2+1)
		delRedisKeys = append(delRedisKeys, redisclient.KeyCVDetail(authUser.Username, true))
		for _, k := range allKeys {
			delRedisKeys = append(
				delRedisKeys,
				redisclient.KeyPostDetail(detailVer, k),
				redisclient.KeyPostComments(commentsVer, k),
			)
		}
		redisclient.Delete(ctx, st.Redis, delRedisKeys...)
	}
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostsLists})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostDetail, Keys: allKeys})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCommentsPost, Keys: allKeys})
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

func computePostSlugBase(title string, translations post.PostTranslations) string {
	return post.ComputeSlugBase(title, translations)
}

func buildUniquePostSlug(postID uuid.UUID, title string, translations post.PostTranslations) string {
	return post.BuildUniqueSlug(postID, title, translations)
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

	if appErr := post.InsertActiveWithUniqueSlug(r.Context(), st.DB, &doc); appErr != nil {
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
