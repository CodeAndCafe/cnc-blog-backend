package postscategories

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

type postsListResponse struct {
	Posts []enrichedPostListJSON `json:"posts"`
}

type paginatedPostsResponse struct {
	Posts       []enrichedPostListJSON `json:"posts"`
	TotalPosts  int                    `json:"totalPosts"`
	TotalPage   any                    `json:"totalPage"`
	CurrentPage any                    `json:"currentPage"`
}

type createPostResponse struct {
	Message string              `json:"message"`
	Post    post.PostCreateJSON `json:"post"`
}

type updatePostResponse struct {
	Message string               `json:"message"`
	Post    enrichedPostReadJSON `json:"post"`
}

type deletePostResponse struct {
	Message string    `json:"message"`
	Deleted bool      `json:"deleted"`
	PostID  uuid.UUID `json:"postId"`
	Slug    string    `json:"slug"`
}

type postAuthorProfileJSON struct {
	ID        uuid.UUID `json:"id"`
	Username  string    `json:"username"`
	FullName  string    `json:"fullName"`
	AvatarURL string    `json:"avatarUrl"`
}

type cachedPostsListPayload struct {
	Paginated bool                    `json:"paginated"`
	Page      *paginatedPostsResponse `json:"page,omitempty"`
	Flat      *postsListResponse      `json:"flat,omitempty"`
}

// enrichedPostReadJSON appends authorProfile, isOwner, and canEdit immediately after
// PostReadJSON's __v field, matching serde_json preserve_order Map::insert in Rust.
type enrichedPostReadJSON struct {
	post.PostReadJSON
	AuthorProfile *postAuthorProfileJSON `json:"authorProfile,omitempty"`
	IsOwner       bool                   `json:"isOwner"`
	CanEdit       bool                   `json:"canEdit"`
}

// enrichedPostListJSON appends authorProfile, isOwner, and canEdit immediately after
// PostListJSON's __v field, matching serde_json preserve_order Map::insert in Rust.
type enrichedPostListJSON struct {
	post.PostListJSON
	AuthorProfile *postAuthorProfileJSON `json:"authorProfile,omitempty"`
	IsOwner       bool                   `json:"isOwner"`
	CanEdit       bool                   `json:"canEdit"`
}

func postAuthorProfileFromUser(u *user.UserDoc) postAuthorProfileJSON {
	fullName := u.FullName
	if strings.TrimSpace(fullName) == "" {
		fullName = u.Username
	}
	rawAvatar := ""
	if u.AvatarImageURL != nil {
		rawAvatar = *u.AvatarImageURL
	}
	return postAuthorProfileJSON{
		ID:        u.ID,
		Username:  u.Username,
		FullName:  fullName,
		AvatarURL: user.SanitizeImageURL(rawAvatar),
	}
}

func postAuthorProfileFromRow(a *post.PostAuthorRow) *postAuthorProfileJSON {
	if a == nil {
		return nil
	}
	fullName := a.FullName
	if strings.TrimSpace(fullName) == "" {
		fullName = a.Username
	}
	rawAvatar := ""
	if a.AvatarImageURL != nil {
		rawAvatar = *a.AvatarImageURL
	}
	return &postAuthorProfileJSON{
		ID:        a.ID,
		Username:  a.Username,
		FullName:  fullName,
		AvatarURL: user.SanitizeImageURL(rawAvatar),
	}
}

func attachAuthorRowRead(
	doc *post.PostDoc,
	author *post.PostAuthorRow,
	viewerID *uuid.UUID,
) enrichedPostReadJSON {
	owner := isPostOwner(doc, viewerID)
	return enrichedPostReadJSON{
		PostReadJSON:  doc.ToReadJSON(),
		AuthorProfile: postAuthorProfileFromRow(author),
		IsOwner:       owner,
		CanEdit:       owner,
	}
}

func attachAuthorRowList(
	doc *post.PostDoc,
	author *post.PostAuthorRow,
	viewerID *uuid.UUID,
) enrichedPostListJSON {
	owner := isPostOwner(doc, viewerID)
	return enrichedPostListJSON{
		PostListJSON:  doc.ToListJSON(),
		AuthorProfile: postAuthorProfileFromRow(author),
		IsOwner:       owner,
		CanEdit:       owner,
	}
}

func optionalViewerID(h http.Header, secret string) *uuid.UUID {
	tok, ok := middleware.ExtractBearerToken(h.Get("Authorization"))
	if !ok {
		return nil
	}
	u, appErr := middleware.VerifyJWT(tok, secret)
	if appErr != nil {
		return nil
	}
	id := u.ID
	return &id
}

func publicOrPrivateCacheControl(h http.Header, viewerID *uuid.UUID) string {
	if viewerID != nil || len(h.Values("Authorization")) > 0 {
		return apperr.CacheControlPrivateNoStore
	}
	return apperr.CacheControlPublicSWR
}

func isPostOwner(doc *post.PostDoc, viewerID *uuid.UUID) bool {
	return viewerID != nil && doc.UserID != nil && *doc.UserID == *viewerID
}

func lookupAuthorProfile(doc *post.PostDoc, authors map[uuid.UUID]postAuthorProfileJSON) *postAuthorProfileJSON {
	if doc.UserID == nil {
		return nil
	}
	profile, ok := authors[*doc.UserID]
	if !ok {
		return nil
	}
	cp := profile
	return &cp
}

func attachAuthorProfileRead(
	doc *post.PostDoc,
	authors map[uuid.UUID]postAuthorProfileJSON,
	viewerID *uuid.UUID,
) enrichedPostReadJSON {
	owner := isPostOwner(doc, viewerID)
	return enrichedPostReadJSON{
		PostReadJSON:  doc.ToReadJSON(),
		AuthorProfile: lookupAuthorProfile(doc, authors),
		IsOwner:       owner,
		CanEdit:       owner,
	}
}

func attachAuthorProfileList(
	doc *post.PostDoc,
	authors map[uuid.UUID]postAuthorProfileJSON,
	viewerID *uuid.UUID,
) enrichedPostListJSON {
	owner := isPostOwner(doc, viewerID)
	return enrichedPostListJSON{
		PostListJSON:  doc.ToListJSON(),
		AuthorProfile: lookupAuthorProfile(doc, authors),
		IsOwner:       owner,
		CanEdit:       owner,
	}
}

func applyViewerOwnershipList(items []enrichedPostListJSON, viewerID *uuid.UUID) {
	if viewerID == nil {
		for i := range items {
			items[i].IsOwner = false
			items[i].CanEdit = false
		}
		return
	}
	vid := viewerID.String()
	for i := range items {
		owner := items[i].UserID != nil && *items[i].UserID == vid
		items[i].IsOwner = owner
		items[i].CanEdit = owner
	}
}

func applyViewerOwnershipRead(item *enrichedPostReadJSON, viewerID *uuid.UUID) {
	if item == nil {
		return
	}
	if viewerID == nil {
		item.IsOwner = false
		item.CanEdit = false
		return
	}
	owner := item.UserID != nil && *item.UserID == viewerID.String()
	item.IsOwner = owner
	item.CanEdit = owner
}

func postAuthorProfileFromCached(p redisclient.CachedUserProfile) postAuthorProfileJSON {
	fullName := p.FullName
	if strings.TrimSpace(fullName) == "" {
		fullName = p.Username
	}
	return postAuthorProfileJSON{
		ID:        p.ID,
		Username:  p.Username,
		FullName:  fullName,
		AvatarURL: user.SanitizeImageURL(p.AvatarImageURL),
	}
}

func loadAuthorsForPostsWithRedis(
	ctx context.Context,
	q base.DBTX,
	rc *redisclient.Client,
	docs []post.PostDoc,
) (map[uuid.UUID]postAuthorProfileJSON, *apperr.AppError) {
	seen := make(map[uuid.UUID]struct{}, len(docs))
	authorIDs := make([]uuid.UUID, 0, len(docs))
	for i := range docs {
		if docs[i].UserID == nil {
			continue
		}
		id := *docs[i].UserID
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		authorIDs = append(authorIDs, id)
	}
	authors := make(map[uuid.UUID]postAuthorProfileJSON, len(authorIDs))
	if len(authorIDs) == 0 {
		return authors, nil
	}

	missIDs := authorIDs
	if rc != nil {
		keys := make([]string, len(authorIDs))
		for i, id := range authorIDs {
			keys[i] = redisclient.KeyUserProfile(id)
		}
		if cachedVals, ok := redisclient.MGetStrings(ctx, rc, keys); ok && len(cachedVals) == len(authorIDs) {
			misses := make([]uuid.UUID, 0, len(authorIDs))
			for i, raw := range cachedVals {
				if raw != nil {
					var prof redisclient.CachedUserProfile
					if err := json.Unmarshal([]byte(*raw), &prof); err == nil && prof.ID != uuid.Nil {
						authors[prof.ID] = postAuthorProfileFromCached(prof)
						continue
					}
				}
				misses = append(misses, authorIDs[i])
			}
			missIDs = misses
		}
	}

	if len(missIDs) == 0 {
		return authors, nil
	}

	users, appErr := user.FindByIDs(ctx, q, missIDs)
	if appErr != nil {
		return nil, appErr
	}
	var batch map[string]any
	if rc != nil && len(users) > 0 {
		batch = make(map[string]any, len(users))
	}
	for i := range users {
		authors[users[i].ID] = postAuthorProfileFromUser(&users[i])
		if batch != nil {
			rawAvatar := ""
			if users[i].AvatarImageURL != nil {
				rawAvatar = *users[i].AvatarImageURL
			}
			verified := users[i].EmailVerified
			batch[redisclient.KeyUserProfile(users[i].ID)] = redisclient.CachedUserProfile{
				ID:             users[i].ID,
				Username:       users[i].Username,
				Email:          users[i].Email,
				FullName:       strings.TrimSpace(users[i].FullName),
				AvatarImageURL: user.SanitizeImageURL(rawAvatar),
				EmailVerified:  &verified,
			}
		}
	}
	if len(batch) > 0 {
		redisclient.SetJSONBatch(ctx, rc, batch, redisclient.TTLUserProfile)
	}
	return authors, nil
}

func loadAuthorsForPosts(ctx context.Context, q base.DBTX, docs []post.PostDoc) (map[uuid.UUID]postAuthorProfileJSON, *apperr.AppError) {
	return loadAuthorsForPostsWithRedis(ctx, q, nil, docs)
}

func enrichPostsListWithRedis(
	ctx context.Context,
	q base.DBTX,
	rc *redisclient.Client,
	docs []post.PostDoc,
	viewerID *uuid.UUID,
) ([]enrichedPostListJSON, *apperr.AppError) {
	authors, appErr := loadAuthorsForPostsWithRedis(ctx, q, rc, docs)
	if appErr != nil {
		return nil, appErr
	}
	out := make([]enrichedPostListJSON, len(docs))
	for i := range docs {
		out[i] = attachAuthorProfileList(&docs[i], authors, viewerID)
	}
	return out, nil
}

func enrichPostsList(
	ctx context.Context,
	q base.DBTX,
	docs []post.PostDoc,
	viewerID *uuid.UUID,
) ([]enrichedPostListJSON, *apperr.AppError) {
	return enrichPostsListWithRedis(ctx, q, nil, docs, viewerID)
}

func enrichPostReadWithRedis(
	ctx context.Context,
	q base.DBTX,
	rc *redisclient.Client,
	doc *post.PostDoc,
	viewerID *uuid.UUID,
) (enrichedPostReadJSON, *apperr.AppError) {
	authors, appErr := loadAuthorsForPostsWithRedis(ctx, q, rc, []post.PostDoc{*doc})
	if appErr != nil {
		return enrichedPostReadJSON{}, appErr
	}
	return attachAuthorProfileRead(doc, authors, viewerID), nil
}

func enrichPostRead(
	ctx context.Context,
	q base.DBTX,
	doc *post.PostDoc,
	viewerID *uuid.UUID,
) (enrichedPostReadJSON, *apperr.AppError) {
	return enrichPostReadWithRedis(ctx, q, nil, doc, viewerID)
}
