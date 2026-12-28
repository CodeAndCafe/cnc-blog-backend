// Package cvhandler implements /api/me/cv, /api/cv, and /api/cv/{username} HTTP handlers
// ported from rust/app/src/units/util/handlers/cv.rs.
package cvhandler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/cv"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const maxCVPosts int64 = 12

// RegisterRoutes registers /api/me/cv, /api/cv, and /api/cv/{username} on mux (lowercase post-normalization).
func RegisterRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/me/cv", func(w http.ResponseWriter, r *http.Request) {
		getMyCV(w, r, st)
	})
	mux.HandleFunc("PUT /api/me/cv", func(w http.ResponseWriter, r *http.Request) {
		upsertMyCV(w, r, st)
	})
	mux.HandleFunc("GET /api/cv", func(w http.ResponseWriter, r *http.Request) {
		listPublicCVs(w, r, st)
	})
	mux.HandleFunc("GET /api/cv/{username}", func(w http.ResponseWriter, r *http.Request) {
		getPublicCV(w, r, st)
	})
}

type publicCVIndexResponse struct {
	CVs []cv.PublicCVIndexEntry `json:"cvs"`
}

type cvPostListItem struct {
	post.PostListJSON
	IsOwner bool `json:"isOwner"`
	CanEdit bool `json:"canEdit"`
}

type cvSaveResponse struct {
	Message      string               `json:"message"`
	User         cv.PublicUserSummary `json:"user"`
	CV           cv.CVProfile         `json:"cv"`
	Posts        []any                `json:"posts"`
	IsCustomized bool                 `json:"isCustomized"`
	IsOwner      bool                 `json:"isOwner"`
	UpdatedAt    string               `json:"updatedAt"`
}

type cvUpdateRequest struct {
	CV                 cv.CVProfile
	SyncAccountProfile *bool
}

func (req *cvUpdateRequest) UnmarshalJSON(data []byte) error {
	var profile cv.CVProfile
	if err := json.Unmarshal(data, &profile); err != nil {
		return err
	}
	var extra struct {
		SyncAccountProfile *bool `json:"syncAccountProfile"`
	}
	if err := json.Unmarshal(data, &extra); err != nil {
		return err
	}
	req.CV = profile
	req.SyncAccountProfile = extra.SyncAccountProfile
	return nil
}

func shouldIncludePosts(raw string, present bool) bool {
	if !present {
		return true
	}
	t := strings.TrimSpace(raw)
	return !(strings.EqualFold(t, "false") || t == "0")
}

func fetchUserPosts(ctx context.Context, st *state.AppState, userID uuid.UUID, isOwner bool) ([]any, *apperr.AppError) {
	docs, appErr := post.ListActiveSummariesByUser(ctx, st.DB, userID, maxCVPosts)
	if appErr != nil {
		return nil, appErr
	}
	out := make([]any, 0, len(docs))
	for i := range docs {
		out = append(out, cvPostListItem{
			PostListJSON: docs[i].ToListJSON(),
			IsOwner:      isOwner,
			CanEdit:      isOwner,
		})
	}
	return out, nil
}

func getMyCV(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	u, appErr := user.FindByID(ctx, st.DB, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if u == nil {
		apperr.StatusMessage(http.StatusNotFound, "User account not found").WriteResponse(w)
		return
	}

	profile, isCustomized, updatedAt, appErr := cv.LoadCVForUser(ctx, st.DB, u)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	posts, appErr := fetchUserPosts(ctx, st, u.ID, true)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	resp := cv.CVEnvelopeResponse{
		User:         cv.PublicUserSummaryFromUser(u),
		CV:           profile,
		Posts:        posts,
		IsCustomized: isCustomized,
		IsOwner:      true,
		UpdatedAt:    updatedAt,
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, resp)
}

func upsertMyCV(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	reqBody, appErr := apperr.DecodeAppJSON[cvUpdateRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	u, appErr := user.FindByID(ctx, st.DB, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if u == nil {
		apperr.StatusMessage(http.StatusNotFound, "User account not found").WriteResponse(w)
		return
	}

	cleanCV, appErr := cv.SanitizeAndValidateCV(reqBody.CV, u)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	syncProfile := reqBody.SyncAccountProfile == nil || *reqBody.SyncAccountProfile

	tx, err := st.DB.Begin(ctx)
	if err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	updatedAt, appErr := cv.UpsertCVForUserClient(ctx, tx, u, &cleanCV)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if syncProfile {
		var syncName, syncAvatar *string
		if cleanCV.FullName != "" {
			s := cleanCV.FullName
			syncName = &s
		}
		if cleanCV.AvatarURL != "" {
			s := cleanCV.AvatarURL
			syncAvatar = &s
		}
		if appErr := user.UpdateProfileSyncClient(ctx, tx, u.ID, syncName, syncAvatar); appErr != nil {
			appErr.WriteResponse(w)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		apperr.Internal(err.Error()).WriteResponse(w)
		return
	}

	if syncProfile {
		if cleanCV.FullName != "" {
			u.FullName = cleanCV.FullName
		}
		if cleanCV.AvatarURL != "" {
			s := cleanCV.AvatarURL
			u.AvatarImageURL = &s
		}
	}

	posts, appErr := fetchUserPosts(ctx, st, u.ID, true)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	resp := cvSaveResponse{
		Message:      "CV saved successfully",
		User:         cv.PublicUserSummaryFromUser(u),
		CV:           cleanCV,
		Posts:        posts,
		IsCustomized: true,
		IsOwner:      true,
		UpdatedAt:    base.FormatJSISO(updatedAt),
	}

	if st.Redis != nil {
		redisclient.Delete(ctx, st.Redis, redisclient.KeyCVIndex)
		if cleanCV.IsPublished {
			publicPosts := make([]any, 0, len(posts))
			if cleanCV.Theme.ShowPosts {
				for _, item := range posts {
					if pItem, ok := item.(cvPostListItem); ok {
						pItem.IsOwner = false
						pItem.CanEdit = false
						publicPosts = append(publicPosts, pItem)
					} else {
						publicPosts = append(publicPosts, item)
					}
				}
			}
			pubEnvWithPosts := cv.CVEnvelopeResponse{
				User:         resp.User,
				CV:           cleanCV,
				Posts:        publicPosts,
				IsCustomized: true,
				IsOwner:      false,
				UpdatedAt:    resp.UpdatedAt,
			}
			pubEnvNoPosts := pubEnvWithPosts
			pubEnvNoPosts.Posts = []any{}
			redisclient.SetJSONExact(ctx, st.Redis, redisclient.KeyCVDetail(u.Username, true), pubEnvWithPosts, redisclient.TTLCV)
			redisclient.SetJSONExact(ctx, st.Redis, redisclient.KeyCVDetail(u.Username, false), pubEnvNoPosts, redisclient.TTLCV)
		} else {
			redisclient.Delete(ctx, st.Redis, redisclient.KeyCVDetail(u.Username, false), redisclient.KeyCVDetail(u.Username, true))
		}
		if syncProfile {
			redisclient.Delete(ctx, st.Redis, redisclient.KeyUserProfile(u.ID))
			if newListVer, ok := redisclient.BumpVersionReturn(ctx, st.Redis, redisclient.KeyPostsVersion); ok {
				st.PostCache.SetListVersion(newListVer)
			}
			if newDetailVer, ok := redisclient.BumpVersionReturn(ctx, st.Redis, redisclient.KeyPostDetailVersion); ok {
				st.PostCache.SetDetailVersion(newDetailVer)
			}
			if newCommentsVer, ok := redisclient.BumpVersionReturn(ctx, st.Redis, redisclient.KeyCommentsVersion); ok {
				st.PostCache.SetCommentsVersion(newCommentsVer)
			}
		}
	}
	if syncProfile {
		st.PostCache.InvalidateAll()
		if st.Realtime != nil {
			st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostsAll})
			st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCommentsAll})
		}
	}

	apperr.WriteExpressJSON(w, http.StatusOK, resp)
}

func writePublicCVIndexResponse(w http.ResponseWriter, cvs []cv.PublicCVIndexEntry) {
	if cvs == nil {
		cvs = []cv.PublicCVIndexEntry{}
	}
	apperr.SetCacheControl(w, "public, max-age=60")
	apperr.WriteExpressJSON(w, http.StatusOK, publicCVIndexResponse{CVs: cvs})
}

func listPublicCVs(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ctx := r.Context()
	if st.Redis != nil {
		if cached, ok := redisclient.GetJSON[[]cv.PublicCVIndexEntry](ctx, st.Redis, redisclient.KeyCVIndex); ok {
			writePublicCVIndexResponse(w, cached)
			return
		}
	}
	cvs, appErr := cv.ListPublishedCVIndex(ctx, st.DB)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if cvs == nil {
		cvs = []cv.PublicCVIndexEntry{}
	}
	redisclient.SetJSONExact(ctx, st.Redis, redisclient.KeyCVIndex, cvs, redisclient.TTLCV)
	writePublicCVIndexResponse(w, cvs)
}

func getPublicCV(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	username := strings.TrimSpace(r.PathValue("username"))
	if username == "" || cv.IsReservedUsername(username) {
		apperr.StatusMessage(http.StatusNotFound, "CV not found").WriteResponse(w)
		return
	}
	ctx := r.Context()

	var viewerID *uuid.UUID
	rawAuth := r.Header.Get("Authorization")
	if tok, ok := middleware.ExtractBearerToken(rawAuth); ok {
		if verified, err := middleware.VerifyJWT(tok, st.Config.AccessTokenSecret); err == nil {
			id := verified.ID
			viewerID = &id
		}
	}

	q := r.URL.Query()
	rawInc, hasInc := q["includePosts"]
	incVal := ""
	if hasInc && len(rawInc) > 0 {
		incVal = rawInc[0]
	}
	includePosts := shouldIncludePosts(incVal, hasInc)

	if st.Redis != nil {
		if cached, ok := redisclient.GetJSON[cv.CVEnvelopeResponse](ctx, st.Redis, redisclient.KeyCVDetail(username, includePosts)); ok {
			if viewerID == nil || cached.User.ID != *viewerID {
				if cached.Posts == nil {
					cached.Posts = []any{}
				}
				cached.IsOwner = false
				cacheControl := apperr.CacheControlPublicSWR
				if viewerID != nil || len(r.Header.Values("Authorization")) > 0 {
					cacheControl = apperr.CacheControlPrivateNoStore
				}
				apperr.SetCacheControl(w, cacheControl)
				apperr.WriteExpressJSON(w, http.StatusOK, cached)
				return
			}
		}
	}

	u, appErr := user.FindByUsernameCaseInsensitive(ctx, st.DB, username)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if u == nil || !u.EmailVerified {
		apperr.StatusMessage(http.StatusNotFound, "User CV not found").WriteResponse(w)
		return
	}
	isOwner := viewerID != nil && *viewerID == u.ID

	profile, isCustomized, updatedAt, appErr := cv.LoadCVForUser(ctx, st.DB, u)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if !profile.IsPublished && !isOwner {
		apperr.StatusMessage(http.StatusNotFound, "This CV is currently private").WriteResponse(w)
		return
	}

	posts := []any{}
	if includePosts && profile.Theme.ShowPosts {
		fetched, fErr := fetchUserPosts(ctx, st, u.ID, isOwner)
		if fErr != nil {
			fErr.WriteResponse(w)
			return
		}
		posts = fetched
	}

	resp := cv.CVEnvelopeResponse{
		User:         cv.PublicUserSummaryFromUser(u),
		CV:           profile,
		Posts:        posts,
		IsCustomized: isCustomized,
		IsOwner:      isOwner,
		UpdatedAt:    updatedAt,
	}
	if profile.IsPublished && !isOwner {
		redisclient.SetJSONExact(ctx, st.Redis, redisclient.KeyCVDetail(u.Username, includePosts), resp, redisclient.TTLCV)
	}
	cacheControl := apperr.CacheControlPublicSWR
	if viewerID != nil || len(r.Header.Values("Authorization")) > 0 {
		cacheControl = apperr.CacheControlPrivateNoStore
	}
	apperr.SetCacheControl(w, cacheControl)
	apperr.WriteExpressJSON(w, http.StatusOK, resp)
}
