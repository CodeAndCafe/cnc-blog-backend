package postscategories

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/comment"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const (
	startupWarmupLimit    int64 = 30
	startupWarmupTimeout        = 15 * time.Second
	mutationWarmupLimit   int64 = 12
	mutationWarmupTimeout       = 5 * time.Second
)

type warmupPageSpec struct {
	pageNumber int
	pageSize   int
}

var commonWarmupPages = []warmupPageSpec{
	{pageNumber: 1, pageSize: 6},
	{pageNumber: 1, pageSize: 3},
	{pageNumber: 1, pageSize: 4},
	{pageNumber: 1, pageSize: 10},
	{pageNumber: 2, pageSize: 6},
	{pageNumber: 2, pageSize: 10},
}

// SpawnPostCacheWarmer launches a non-blocking background goroutine at server startup to warm
// the newest blog posts (details by slug and UUID), common page 1/2 post lists, and their comment
// threads in L1 and L2 Valkey (strictly respecting TTLPosts <= 7 days).
func SpawnPostCacheWarmer(ctx context.Context, st *state.AppState) {
	if st == nil || st.DB == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		warmCtx, cancel := context.WithTimeout(ctx, startupWarmupTimeout)
		defer cancel()
		WarmRecentPostsCache(warmCtx, st, startupWarmupLimit, true)
	}()
}

// WarmRecentPostsCache loads up to limit newest active posts (with authors) in a single query,
// builds and stores pre-serialized page 1/2 list responses and post detail responses into L1 and
// async L2 Valkey, and optionally warms their comment threads in one batch query.
func WarmRecentPostsCache(ctx context.Context, st *state.AppState, limit int64, includeDetailsAndComments bool) int {
	if st == nil || st.DB == nil || limit <= 0 {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	cache := st.PostCache

	items, appErr := post.ListRecentActiveWithAuthor(ctx, st.DB, limit)
	if appErr != nil {
		slog.Warn("Post cache warmup query failed", "error", appErr.Message)
		return 0
	}
	totalPosts := int64(len(items))
	if int64(len(items)) == limit {
		if cnt, cErr := post.CountActive(ctx, st.DB); cErr == nil {
			totalPosts = cnt
		}
	}

	listVer := cache.ListVersion(ctx, st.Redis)
	detailVer := cache.DetailVersion(ctx, st.Redis)

	// 1. Build compact list items once from the fetched slice and warm all common paginated views.
	allListItems := make([]enrichedPostListJSON, len(items))
	for i := range items {
		allListItems[i] = attachAuthorRowList(&items[i].Doc, items[i].Author, nil)
	}

	for _, spec := range commonWarmupPages {
		startIdx := (spec.pageNumber - 1) * spec.pageSize
		if startIdx > len(allListItems) {
			if int64(len(allListItems)) < totalPosts {
				continue
			}
			startIdx = len(allListItems)
		}
		endIdx := startIdx + spec.pageSize
		if endIdx > len(allListItems) {
			if int64(len(allListItems)) < totalPosts && endIdx > len(allListItems) {
				continue
			}
			endIdx = len(allListItems)
		}
		sliceCopy := make([]enrichedPostListJSON, endIdx-startIdx)
		copy(sliceCopy, allListItems[startIdx:endIdx])
		sliceOwners := collectPostRowOwners(items[startIdx:endIdx])

		resp := paginatedPostsResponse{
			Posts:       sliceCopy,
			TotalPosts:  int(totalPosts),
			TotalPage:   base.JSF64ToJSON(math.Ceil(float64(totalPosts) / float64(spec.pageSize))),
			CurrentPage: base.JSF64ToJSON(float64(spec.pageNumber)),
		}
		body, mErr := apperr.MarshalJSONNoEscape(resp)
		if mErr != nil {
			continue
		}
		p := postcache.NewOwnedCachedPayload(body, "", sliceOwners)
		p.Precompress()
		canonKey := canonicalPostsQueryKey(
			jsQueryParam{kind: jsQuerySingle, value: itoaFast(spec.pageNumber)},
			jsQueryParam{kind: jsQuerySingle, value: itoaFast(spec.pageSize)},
		)
		cache.PutList(canonKey, p)
		if st.Redis != nil {
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostsList(listVer, canonKey), body, redisclient.TTLPosts)
		}
	}

	// Warm unpaginated list when all active posts fit in the startup warmup batch.
	if int64(len(allListItems)) == totalPosts {
		resp := postsListResponse{Posts: allListItems}
		if body, mErr := apperr.MarshalJSONNoEscape(resp); mErr == nil {
			p := postcache.NewOwnedCachedPayload(body, "", collectPostRowOwners(items))
			p.Precompress()
			canonKey := canonicalPostsQueryKey(jsQueryParam{}, jsQueryParam{})
			cache.PutList(canonKey, p)
			if st.Redis != nil {
				redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostsList(listVer, canonKey), body, redisclient.TTLPosts)
			}
		}
	}

	if !includeDetailsAndComments {
		slog.Info("Warmed post list cache", "posts", len(items), "elapsedMs", time.Since(start).Milliseconds())
		return len(items)
	}

	// 2. Warm full post detail payloads under both slug and UUID keys.
	postIDs := make([]uuid.UUID, 0, len(items))
	for i := range items {
		postIDs = append(postIDs, items[i].Doc.ID)
		enriched := attachAuthorRowRead(&items[i].Doc, items[i].Author, nil)
		body, mErr := apperr.MarshalJSONNoEscape(enriched)
		if mErr != nil {
			continue
		}
		var owners []uuid.UUID
		if items[i].Doc.UserID != nil {
			owners = []uuid.UUID{*items[i].Doc.UserID}
		}
		p := postcache.NewOwnedCachedPayload(body, "", owners)
		p.Precompress()
		slugRef := items[i].Doc.Slug
		idRef := items[i].Doc.ID.String()
		cache.PutDetail(p, slugRef, idRef)
		if st.Redis != nil {
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), body, redisclient.TTLPosts)
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, idRef), body, redisclient.TTLPosts)
		}
	}

	// 3. Warm comments for those recent posts in a single batch query.
	if len(postIDs) > 0 {
		if commentsByPost, cErr := comment.ListActiveByPostIDs(ctx, st.DB, postIDs); cErr == nil {
			commentsVer := cache.CommentsVersion(ctx, st.Redis)
			for i := range items {
				pid := items[i].Doc.ID
				pslug := items[i].Doc.Slug
				docs := commentsByPost[pid]
				if docs == nil {
					docs = []comment.CommentDoc{}
				}
				warmPostCommentsEntry(st, commentsVer, pid, pslug, docs)
			}
		}
	}

	slog.Info("Completed startup post cache warmup", "posts", len(items), "totalPosts", totalPosts, "elapsedMs", time.Since(start).Milliseconds())
	return len(items)
}

type warmedCommentListResponse struct {
	PostID     uuid.UUID                 `json:"postId"`
	PostSlug   string                    `json:"postSlug"`
	TotalCount int                       `json:"totalCount"`
	Comments   []comment.CommentViewJSON `json:"comments"`
}

func warmPostCommentsEntry(st *state.AppState, commentsVer uint64, postID uuid.UUID, postSlug string, docs []comment.CommentDoc) {
	if st == nil || st.PostCache == nil {
		return
	}
	if docs == nil {
		docs = []comment.CommentDoc{}
	}
	tree := comment.BuildCommentTree(docs, nil)
	totalCount := 0
	for i := range tree {
		totalCount += 1 + len(tree[i].Replies)
	}
	anonBody, err := apperr.MarshalJSONNoEscape(warmedCommentListResponse{
		PostID:     postID,
		PostSlug:   postSlug,
		TotalCount: totalCount,
		Comments:   tree,
	})
	if err != nil {
		return
	}
	rec := comment.PostCommentsLookup{
		PostID:   postID,
		PostSlug: postSlug,
		Comments: docs,
	}
	entry := postcache.CachedCommentEntry{
		AnonBody: anonBody,
		AnonETag: apperr.ComputeWeakETag(anonBody),
		RawValue: rec,
	}
	idRef := postID.String()
	st.PostCache.PutComments(entry, postSlug, idRef)
	if st.Redis != nil {
		if recBytes, mErr := apperr.MarshalJSONNoEscape(rec); mErr == nil {
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostComments(commentsVer, postSlug), recBytes, redisclient.TTLPostComments)
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostComments(commentsVer, idRef), recBytes, redisclient.TTLPostComments)
		}
	}
}

func triggerAsyncPageListsWarmup(st *state.AppState) {
	if st == nil || st.DB == nil {
		return
	}
	go func() {
		warmCtx, cancel := context.WithTimeout(context.Background(), mutationWarmupTimeout)
		defer cancel()
		WarmRecentPostsCache(warmCtx, st, mutationWarmupLimit, false)
	}()
}

func itoaFast(n int) string {
	switch n {
	case 1:
		return "1"
	case 2:
		return "2"
	case 3:
		return "3"
	case 4:
		return "4"
	case 6:
		return "6"
	case 10:
		return "10"
	default:
		if n < 0 {
			return ""
		}
		var buf [20]byte
		pos := len(buf)
		if n == 0 {
			return "0"
		}
		for n > 0 {
			pos--
			buf[pos] = byte('0' + n%10)
			n /= 10
		}
		return string(buf[pos:])
	}
}
