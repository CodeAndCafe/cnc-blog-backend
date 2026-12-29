// Package postscategories implements /api/Posts*, /api/me/posts, and /api/Categories/:slug
// handlers ported from rust/app/src/units/util/handlers/posts_categories.rs
// (PostsController.js, CategoryController.js).
package postscategories

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

const (
	maxPostTitleChars       = 300
	maxPostDescriptionChars = 1_000
	maxPostContentChars     = 500_000
	maxPostCategories       = 20
	maxCategoryChars        = 60
	maxDataURIImageBytes    = 1_500_000
)

// RegisterRoutes registers the 4 lowercase route patterns (8 method+path bindings, plus Go 1.22+
// ServeMux auto-HEAD on the 4 GET bindings) on mux:
//   - GET /api/posts
//   - POST /api/posts
//   - GET /api/posts/{slug}
//   - PUT /api/posts/{slug}
//   - PATCH /api/posts/{slug}
//   - DELETE /api/posts/{slug}
//   - GET /api/me/posts
//   - GET /api/categories/{slug}
//
// Callers composing the application router mount these routes inside rich_content_routes
// (CompressionMiddleware, BodyLimitMiddleware(middleware.RichContentBodyLimitBytes),
// RequestDecompressionMiddleware, MorganCombinedMiddleware) matching rust/app/src/units/util.rs.
func RegisterRoutes(mux *http.ServeMux, st *state.AppState) {
	handle := func(fn func(http.ResponseWriter, *http.Request) *apperr.AppError) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if st == nil || st.Config == nil {
				apperr.Internal("Application state unavailable").WriteResponse(w)
				return
			}
			if appErr := fn(w, r); appErr != nil {
				appErr.WriteResponse(w)
			}
		}
	}

	mux.HandleFunc("GET /api/posts", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return listPosts(w, r, st)
	}))
	mux.HandleFunc("POST /api/posts", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return createPost(w, r, st)
	}))
	mux.HandleFunc("GET /api/posts/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return postDetail(w, r, st)
	}))
	mux.HandleFunc("PUT /api/posts/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return updatePost(w, r, st)
	}))
	mux.HandleFunc("PATCH /api/posts/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return updatePost(w, r, st)
	}))
	mux.HandleFunc("DELETE /api/posts/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return deletePost(w, r, st)
	}))
	mux.HandleFunc("GET /api/me/posts", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return listMyPosts(w, r, st)
	}))
	mux.HandleFunc("GET /api/categories/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return listCategories(w, r, st)
	}))
}

func writeExpressJSONForRequest(w http.ResponseWriter, r *http.Request, status int, payload any) {
	if r == nil || r.Method != http.MethodHead {
		apperr.WriteExpressJSON(w, status, payload)
		return
	}
	body, err := apperr.MarshalJSONNoEscape(payload)
	if err != nil {
		msgBytes, _ := apperr.MarshalJSONNoEscape(err.Error())
		if len(msgBytes) == 0 {
			msgBytes = []byte(`"internal"`)
		}
		fallback := []byte(fmt.Sprintf(`{"title":"Not Found","message":%s}`, string(msgBytes)))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("ETag", apperr.ComputeWeakETag(fallback))
		w.Header().Set("Content-Length", strconv.Itoa(len(fallback)))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", apperr.ComputeWeakETag(body))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
}

func canonicalPostsQueryKey(pn, ps jsQueryParam) string {
	return fmt.Sprintf("pn=%d:%q&ps=%d:%q", pn.kind, pn.value, ps.kind, ps.value)
}

func writeCachedJSONForRequest(w http.ResponseWriter, r *http.Request, status int, payload postcache.CachedPayload) {
	middleware.WritePrecompressedJSON(
		w,
		r,
		status,
		payload.Body,
		payload.ETag,
		payload.GzipBytes,
		payload.BrotliBytes,
	)
}

// decodeCachedPostsListBytes extracts direct JSON bytes from either the new direct response
// format ({"posts":[...]}) or legacy cachedPostsListPayload envelopes (rolling deploy safe).
func decodeCachedPostsListBytes(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	if bytes.HasPrefix(trimmed, []byte(`{"posts":`)) {
		return trimmed, true
	}
	var legacy cachedPostsListPayload
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&legacy); err != nil {
		return nil, false
	}
	if legacy.Paginated && legacy.Page != nil {
		if legacy.Page.Posts == nil {
			legacy.Page.Posts = []enrichedPostListJSON{}
		}
		if b, err := apperr.MarshalJSONNoEscape(*legacy.Page); err == nil {
			return b, true
		}
	}
	if !legacy.Paginated && legacy.Flat != nil {
		if legacy.Flat.Posts == nil {
			legacy.Flat.Posts = []enrichedPostListJSON{}
		}
		if b, err := apperr.MarshalJSONNoEscape(*legacy.Flat); err == nil {
			return b, true
		}
	}
	return nil, false
}

func servePostsListPayload(
	w http.ResponseWriter,
	r *http.Request,
	payload postcache.CachedPayload,
	viewerID *uuid.UUID,
	cacheControl string,
) *apperr.AppError {
	apperr.SetCacheControl(w, cacheControl)
	if viewerID == nil || (payload.HasKnownOwners() && !payload.ContainsOwner(*viewerID)) {
		writeCachedJSONForRequest(w, r, http.StatusOK, payload)
		return nil
	}
	type flexPostsList struct {
		Posts       []enrichedPostListJSON `json:"posts"`
		TotalPosts  *int                   `json:"totalPosts,omitempty"`
		TotalPage   any                    `json:"totalPage,omitempty"`
		CurrentPage any                    `json:"currentPage,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(payload.Body))
	dec.UseNumber()
	var parsed flexPostsList
	if err := dec.Decode(&parsed); err != nil {
		return apperr.Internal(err.Error())
	}
	if parsed.Posts == nil {
		parsed.Posts = []enrichedPostListJSON{}
	}
	applyViewerOwnershipList(parsed.Posts, viewerID)
	if parsed.TotalPosts != nil {
		writeExpressJSONForRequest(w, r, http.StatusOK, paginatedPostsResponse{
			Posts:       parsed.Posts,
			TotalPosts:  *parsed.TotalPosts,
			TotalPage:   parsed.TotalPage,
			CurrentPage: parsed.CurrentPage,
		})
		return nil
	}
	writeExpressJSONForRequest(w, r, http.StatusOK, postsListResponse{Posts: parsed.Posts})
	return nil
}

func servePostDetailPayload(
	w http.ResponseWriter,
	r *http.Request,
	payload postcache.CachedPayload,
	viewerID *uuid.UUID,
	cacheControl string,
) *apperr.AppError {
	apperr.SetCacheControl(w, cacheControl)
	if viewerID == nil || (payload.HasKnownOwners() && !payload.ContainsOwner(*viewerID)) {
		writeCachedJSONForRequest(w, r, http.StatusOK, payload)
		return nil
	}
	var item enrichedPostReadJSON
	if err := json.Unmarshal(payload.Body, &item); err != nil {
		return apperr.Internal(err.Error())
	}
	applyViewerOwnershipRead(&item, viewerID)
	writeExpressJSONForRequest(w, r, http.StatusOK, item)
	return nil
}

func collectPostRowOwners(rows []post.PostWithAuthor) []uuid.UUID {
	owners := make([]uuid.UUID, 0, len(rows))
	for i := range rows {
		if rows[i].Doc.UserID != nil {
			owners = append(owners, *rows[i].Doc.UserID)
		}
	}
	return owners
}

func listPosts(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	ctx := r.Context()
	rawQuery := ""
	if r != nil && r.URL != nil {
		rawQuery = r.URL.RawQuery
	}
	pageNumber, pageSize := parsePaginationQuery(rawQuery)
	viewerID := optionalViewerID(r.Header, st.Config.AccessTokenSecret)
	cacheControl := publicOrPrivateCacheControl(r.Header, viewerID)

	cache := st.PostCache
	canonKey := canonicalPostsQueryKey(pageNumber, pageSize)
	postsVer := cache.ListVersion(ctx, st.Redis)

	if payload, ok := cache.GetList(canonKey); ok {
		return servePostsListPayload(w, r, payload, viewerID, cacheControl)
	}

	redisKey := redisclient.KeyPostsList(postsVer, canonKey)
	if st.Redis != nil {
		if raw, ok := redisclient.GetBytesFast(ctx, st.Redis, redisKey); ok {
			if body, valid := decodeCachedPostsListBytes(raw); valid {
				var payload postcache.CachedPayload
				if owners, ownersOK := postcache.ExtractPostListOwners(body); ownersOK {
					payload = postcache.NewOwnedCachedPayload(body, "", owners)
				} else {
					payload = postcache.NewCachedPayload(body, "")
				}
				cache.PutList(canonKey, payload)
				return servePostsListPayload(w, r, payload, viewerID, cacheControl)
			}
		}
	}

	sfKey := fmt.Sprintf("v%d:%s", postsVer, canonKey)
	payload, appErr := cache.DoList(ctx, sfKey, func(sfCtx context.Context) (postcache.CachedPayload, *apperr.AppError) {
		if existing, ok := cache.GetList(canonKey); ok {
			return existing, nil
		}

		var resp any
		var ownerIDs []uuid.UUID
		if limit, offset, currentPage, perPage, ok := computeFastSQLPageBounds(pageNumber, pageSize); ok {
			rows, totalPosts, qErr := post.ListActiveSummariesWithAuthorPage(sfCtx, st.DB, limit, offset)
			if qErr != nil {
				return postcache.CachedPayload{}, qErr
			}
			ownerIDs = collectPostRowOwners(rows)
			posts := make([]enrichedPostListJSON, len(rows))
			for i := range rows {
				posts[i] = attachAuthorRowList(&rows[i].Doc, rows[i].Author, nil)
			}
			resp = paginatedPostsResponse{
				Posts:       posts,
				TotalPosts:  int(totalPosts),
				TotalPage:   base.JSF64ToJSON(math.Ceil(float64(totalPosts) / perPage)),
				CurrentPage: base.JSF64ToJSON(currentPage),
			}
		} else if pageNumber.isTruthy() && pageSize.isTruthy() {
			totalPosts, qErr := post.CountActive(sfCtx, st.DB)
			if qErr != nil {
				return postcache.CachedPayload{}, qErr
			}
			if page, ok := computePagination(int(totalPosts), pageNumber, pageSize); ok {
				posts := []enrichedPostListJSON{}
				if page.end > page.start {
					rows, listErr := post.ListActiveSummariesWithAuthor(sfCtx, st.DB, &post.LimitOffset{
						Limit:  int64(page.end - page.start),
						Offset: int64(page.start),
					})
					if listErr != nil {
						return postcache.CachedPayload{}, listErr
					}
					ownerIDs = collectPostRowOwners(rows)
					posts = make([]enrichedPostListJSON, len(rows))
					for i := range rows {
						posts[i] = attachAuthorRowList(&rows[i].Doc, rows[i].Author, nil)
					}
				}
				resp = paginatedPostsResponse{
					Posts:       posts,
					TotalPosts:  page.totalPosts,
					TotalPage:   page.totalPage,
					CurrentPage: page.currentPage,
				}
			}
		}

		if resp == nil {
			rows, qErr := post.ListActiveSummariesWithAuthor(sfCtx, st.DB, nil)
			if qErr != nil {
				return postcache.CachedPayload{}, qErr
			}
			ownerIDs = collectPostRowOwners(rows)
			posts := make([]enrichedPostListJSON, len(rows))
			for i := range rows {
				posts[i] = attachAuthorRowList(&rows[i].Doc, rows[i].Author, nil)
			}
			resp = postsListResponse{Posts: posts}
		}

		body, mErr := apperr.MarshalJSONNoEscape(resp)
		if mErr != nil {
			return postcache.CachedPayload{}, apperr.Internal(mErr.Error())
		}
		p := postcache.NewOwnedCachedPayload(body, "", ownerIDs)
		cache.PutList(canonKey, p)
		if st.Redis != nil {
			redisclient.SetBytesAsync(st.Redis, redisKey, body, redisclient.TTLPosts)
		}
		return p, nil
	})
	if appErr != nil {
		return appErr
	}
	return servePostsListPayload(w, r, payload, viewerID, cacheControl)
}

func postDetail(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	ctx := r.Context()
	postSlug := r.PathValue("slug")
	trimmed := strings.TrimSpace(postSlug)
	formatted := utilrs.FormatSlugStr(trimmed)
	viewerID := optionalViewerID(r.Header, st.Config.AccessTokenSecret)
	cacheControl := publicOrPrivateCacheControl(r.Header, viewerID)

	cache := st.PostCache
	detailVer := cache.DetailVersion(ctx, st.Redis)

	if payload, ok := cache.GetDetail(trimmed); ok {
		return servePostDetailPayload(w, r, payload, viewerID, cacheControl)
	}
	if formatted != "" && formatted != trimmed {
		if payload, ok := cache.GetDetail(formatted); ok {
			return servePostDetailPayload(w, r, payload, viewerID, cacheControl)
		}
	}

	if st.Redis != nil {
		redisLookupKeys := []string{trimmed}
		if formatted != "" && formatted != trimmed {
			redisLookupKeys = append(redisLookupKeys, formatted)
		}
		for _, lk := range redisLookupKeys {
			if raw, ok := redisclient.GetBytesFast(ctx, st.Redis, redisclient.KeyPostDetail(detailVer, lk)); ok && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
				body := bytes.TrimSpace(raw)
				var payload postcache.CachedPayload
				if owners, ownersOK := postcache.ExtractPostDetailOwners(body); ownersOK {
					payload = postcache.NewOwnedCachedPayload(body, "", owners)
				} else {
					payload = postcache.NewCachedPayload(body, "")
				}
				cache.PutDetail(payload, lk)
				return servePostDetailPayload(w, r, payload, viewerID, cacheControl)
			}
		}
	}

	sfKey := fmt.Sprintf("v%d:%s", detailVer, trimmed)
	if formatted != "" && formatted != trimmed {
		if _, err := uuid.Parse(trimmed); err != nil {
			sfKey = fmt.Sprintf("v%d:%s", detailVer, formatted)
		}
	}

	payload, appErr := cache.DoDetail(ctx, sfKey, func(sfCtx context.Context) (postcache.CachedPayload, *apperr.AppError) {
		if existing, ok := cache.GetDetail(trimmed); ok {
			return existing, nil
		}
		if formatted != "" && formatted != trimmed {
			if existing, ok := cache.GetDetail(formatted); ok {
				return existing, nil
			}
		}
		item, qErr := post.FindActiveWithAuthorByIDOrSlug(sfCtx, st.DB, postSlug)
		if qErr != nil {
			return postcache.CachedPayload{}, qErr
		}
		if item == nil {
			return postcache.CachedPayload{}, apperr.StatusMessage(http.StatusNotFound, "Post not found!")
		}
		enriched := attachAuthorRowRead(&item.Doc, item.Author, nil)
		body, mErr := apperr.MarshalJSONNoEscape(enriched)
		if mErr != nil {
			return postcache.CachedPayload{}, apperr.Internal(mErr.Error())
		}
		var owners []uuid.UUID
		if item.Doc.UserID != nil {
			owners = []uuid.UUID{*item.Doc.UserID}
		}
		p := postcache.NewOwnedCachedPayload(body, "", owners)
		slugRef := item.Doc.Slug
		idRef := item.Doc.ID.String()
		cacheKeys := []string{slugRef, idRef}
		if item.MatchedHistorySlug != "" && item.MatchedHistorySlug != slugRef && item.MatchedHistorySlug != idRef {
			cacheKeys = append(cacheKeys, item.MatchedHistorySlug)
		}
		cache.PutDetail(p, cacheKeys...)
		if st.Redis != nil {
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), body, redisclient.TTLPosts)
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, idRef), body, redisclient.TTLPosts)
			if item.MatchedHistorySlug != "" && item.MatchedHistorySlug != slugRef && item.MatchedHistorySlug != idRef {
				redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, item.MatchedHistorySlug), body, redisclient.TTLPosts)
			}
		}
		return p, nil
	})
	if appErr != nil {
		return appErr
	}
	return servePostDetailPayload(w, r, payload, viewerID, cacheControl)
}

func listCategories(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	ctx := r.Context()
	pattern := r.PathValue("slug")
	cache := st.PostCache
	postsVer := cache.ListVersion(ctx, st.Redis)
	if payload, ok := cache.GetCategories(pattern); ok {
		writeCachedJSONForRequest(w, r, http.StatusOK, payload)
		return nil
	}
	cacheKey := redisclient.KeyCategories(postsVer, pattern)
	if st.Redis != nil {
		if raw, ok := redisclient.GetBytesFast(ctx, st.Redis, cacheKey); ok && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
			body := bytes.TrimSpace(raw)
			payload := postcache.NewCachedPayload(body, "")
			cache.PutCategories(pattern, payload)
			writeCachedJSONForRequest(w, r, http.StatusOK, payload)
			return nil
		}
	}
	sfKey := fmt.Sprintf("v%d:%s", postsVer, pattern)
	payload, appErr := cache.DoCategories(ctx, sfKey, func(sfCtx context.Context) (postcache.CachedPayload, *apperr.AppError) {
		if existing, ok := cache.GetCategories(pattern); ok {
			return existing, nil
		}
		categories, qErr := post.DistinctMatchingCategories(sfCtx, st.DB, pattern)
		if qErr != nil {
			return postcache.CachedPayload{}, qErr
		}
		if categories == nil {
			categories = []string{}
		}
		body, mErr := apperr.MarshalJSONNoEscape(categories)
		if mErr != nil {
			return postcache.CachedPayload{}, apperr.Internal(mErr.Error())
		}
		p := postcache.NewCachedPayload(body, "")
		cache.PutCategories(pattern, p)
		if st.Redis != nil {
			redisclient.SetBytesAsyncJittered(st.Redis, cacheKey, body, redisclient.TTLCategories)
		}
		return p, nil
	})
	if appErr != nil {
		return appErr
	}
	writeCachedJSONForRequest(w, r, http.StatusOK, payload)
	return nil
}
