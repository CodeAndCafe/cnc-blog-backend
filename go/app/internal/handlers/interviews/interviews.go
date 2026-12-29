// Package interviews implements members-only /api/interviews* HTTP handlers
// ported from rust/app/src/units/util/handlers/interviews.rs.
package interviews

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/interview"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/slug"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

// RegisterRoutes registers all members-only /api/interviews* routes (every handler enforces Bearer JWT).
func RegisterRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/interviews", func(w http.ResponseWriter, r *http.Request) {
		listInterviews(w, r, st)
	})
	mux.HandleFunc("POST /api/interviews", func(w http.ResponseWriter, r *http.Request) {
		createInterview(w, r, st)
	})
	mux.HandleFunc("GET /api/interviews/{id}", func(w http.ResponseWriter, r *http.Request) {
		getInterviewDetail(w, r, st)
	})
	mux.HandleFunc("PUT /api/interviews/{id}", func(w http.ResponseWriter, r *http.Request) {
		updateInterview(w, r, st)
	})
	mux.HandleFunc("DELETE /api/interviews/{id}", func(w http.ResponseWriter, r *http.Request) {
		deleteInterview(w, r, st)
	})
	mux.HandleFunc("POST /api/interviews/{id}/helpful", func(w http.ResponseWriter, r *http.Request) {
		toggleHelpful(w, r, st)
	})
}

type interviewStats struct {
	Total          int    `json:"total"`
	CompaniesCount int    `json:"companiesCount"`
	OfferRate      uint64 `json:"offerRate"`
}

type interviewListResponse struct {
	Interviews []interview.InterviewViewJSON `json:"interviews"`
	Stats      interviewStats                `json:"stats"`
}

type interviewMutationResponse struct {
	Message   string                      `json:"message"`
	Interview interview.InterviewViewJSON `json:"interview"`
}

type messageResponse struct {
	Message string `json:"message"`
}

type helpfulResponse struct {
	HelpfulCount     int  `json:"helpfulCount"`
	HasMarkedHelpful bool `json:"hasMarkedHelpful"`
}

func computeStats(docs []interview.InterviewDoc) interviewStats {
	total := len(docs)
	companies := make(map[string]struct{}, total)
	offers := uint64(0)
	for i := range docs {
		if c := strings.ToLower(strings.TrimSpace(docs[i].Company)); c != "" {
			companies[c] = struct{}{}
		}
		if strings.EqualFold(docs[i].Outcome, "Offer") || strings.EqualFold(docs[i].Outcome, "Passed") {
			offers++
		}
	}
	var offerRate uint64
	if total > 0 {
		offerRate = (offers * 100) / uint64(total)
	}
	return interviewStats{
		Total:          total,
		CompaniesCount: len(companies),
		OfferRate:      offerRate,
	}
}

func nonAllParam(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" || strings.EqualFold(t, "all") {
		return ""
	}
	return t
}

const (
	defaultInterviewsLimit int64 = 200
	maxInterviewsLimit     int64 = 200
	statsCacheTTL                = 30 * time.Second
)

type cachedInterviewStats struct {
	mu        sync.RWMutex
	valid     bool
	expiresAt time.Time
	poolPtr   any
	stats     interviewStats
}

var globalStatsCache cachedInterviewStats

func (c *cachedInterviewStats) get(poolKey any, now time.Time) (interviewStats, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.valid && c.poolPtr == poolKey && now.Before(c.expiresAt) {
		return c.stats, true
	}
	return interviewStats{}, false
}

func (c *cachedInterviewStats) set(poolKey any, stats interviewStats, now time.Time) {
	c.mu.Lock()
	c.poolPtr = poolKey
	c.stats = stats
	c.expiresAt = now.Add(statsCacheTTL)
	c.valid = true
	c.mu.Unlock()
}

func invalidateStatsCache() {
	globalStatsCache.mu.Lock()
	globalStatsCache.valid = false
	globalStatsCache.mu.Unlock()
}

func parseInterviewPagination(q url.Values) (int64, int64) {
	limit := defaultInterviewsLimit
	offset := int64(0)
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		if v, err := strconv.ParseInt(rawLimit, 10, 64); err == nil {
			limit = v
		}
	} else if rawPageSize := strings.TrimSpace(q.Get("pageSize")); rawPageSize != "" {
		if v, err := strconv.ParseInt(rawPageSize, 10, 64); err == nil {
			limit = v
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxInterviewsLimit {
		limit = maxInterviewsLimit
	}

	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		if v, err := strconv.ParseInt(rawOffset, 10, 64); err == nil && v >= 0 {
			offset = v
		}
	} else if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
		if v, err := strconv.ParseInt(rawPage, 10, 64); err == nil && v > 1 {
			offset = (v - 1) * limit
		}
	}
	return limit, offset
}

func loadInterviewStats(ctx context.Context, st *state.AppState) (interviewStats, *apperr.AppError) {
	now := time.Now()
	if cached, ok := globalStatsCache.get(st.DB, now); ok {
		return cached, nil
	}
	s, appErr := interview.ComputeStats(ctx, st.DB)
	if appErr != nil {
		return interviewStats{}, appErr
	}
	res := interviewStats{
		Total:          s.Total,
		CompaniesCount: s.CompaniesCount,
		OfferRate:      s.OfferRate,
	}
	globalStatsCache.set(st.DB, res, now)
	return res, nil
}

func listInterviews(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	q := r.URL.Query()
	sortMode := strings.TrimSpace(q.Get("sort"))
	if sortMode == "" {
		sortMode = "newest"
	}
	limit, offset := parseInterviewPagination(q)
	ownerID := authUser.ID
	filterOpts := interview.InterviewFilterOptions{
		Search:     strings.TrimSpace(q.Get("search")),
		Difficulty: nonAllParam(q.Get("difficulty")),
		Outcome:    nonAllParam(q.Get("outcome")),
		Tag:        nonAllParam(q.Get("tag")),
		SortMode:   sortMode,
		MineUserID: &ownerID,
		Limit:      limit,
		Offset:     offset,
	}

	ctx := r.Context()
	var (
		filtered []interview.InterviewDoc
		listErr  *apperr.AppError
		stats    interviewStats
		statsErr *apperr.AppError
		statsHit bool
		wg       sync.WaitGroup
	)
	if cached, ok := globalStatsCache.get(st.DB, time.Now()); ok {
		stats = cached
		statsHit = true
	}
	if !statsHit {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stats, statsErr = loadInterviewStats(ctx, st)
		}()
	}

	filtered, listErr = interview.ListFiltered(ctx, st.DB, filterOpts)
	wg.Wait()

	if listErr != nil {
		listErr.WriteResponse(w)
		return
	}
	if statsErr != nil {
		statsErr.WriteResponse(w)
		return
	}

	views := make([]interview.InterviewViewJSON, 0, len(filtered))
	for i := range filtered {
		views = append(views, filtered[i].ToViewJSON(authUser.ID))
	}
	apperr.WriteExpressJSON(w, http.StatusOK, interviewListResponse{
		Interviews: views,
		Stats:      stats,
	})
}

func getInterviewDetail(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	doc, appErr := interview.FindActiveByIDOrSlug(r.Context(), st.DB, r.PathValue("id"))
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if doc == nil {
		apperr.StatusMessage(http.StatusNotFound, "Interview experience not found").WriteResponse(w)
		return
	}
	apperr.WriteExpressJSON(w, http.StatusOK, doc.ToViewJSON(authUser.ID))
}

func createInterview(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	body, appErr := apperr.DecodeAppJSON[interview.CreateInterviewInput](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	valid, appErr := interview.ValidateAndSanitizeInput(body)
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
	authorUsername := authUser.Username
	authorFullName := authUser.Username
	authorAvatarURL := ""
	if u != nil {
		authorUsername = u.Username
		authorFullName = u.FullName
		if u.AvatarImageURL != nil {
			authorAvatarURL = *u.AvatarImageURL
		}
	}

	id := base.GenerateUUID()
	shortID := base.UUIDRandomSuffix(id, 8)
	baseSlug := slug.GeneratePostSlug(valid.Company + " " + valid.Role)
	slugVal := "interview-" + shortID
	if baseSlug != "" {
		slugVal = baseSlug + "-" + shortID
	}
	now := time.Now().UTC()
	ownerID := authUser.ID
	doc := interview.InterviewDoc{
		ID:              id,
		UserID:          &ownerID,
		AuthorUsername:  authorUsername,
		AuthorFullName:  authorFullName,
		AuthorAvatarURL: authorAvatarURL,
		IsAnonymous:     valid.IsAnonymous,
		Company:         valid.Company,
		Role:            valid.Role,
		Level:           valid.Level,
		Location:        valid.Location,
		InterviewDate:   valid.InterviewDate,
		Difficulty:      valid.Difficulty,
		Outcome:         valid.Outcome,
		RoundsSummary:   valid.RoundsSummary,
		Questions:       valid.Questions,
		Content:         valid.Content,
		Tips:            valid.Tips,
		SalaryRange:     valid.SalaryRange,
		Tags:            valid.Tags,
		Slug:            slugVal,
		HelpfulUserIDs:  []uuid.UUID{},
		Deleted:         false,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if appErr := doc.Insert(ctx, st.DB); appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	invalidateStatsCache()
	apperr.WriteExpressJSON(w, http.StatusCreated, interviewMutationResponse{
		Message:   "Interview experience shared successfully",
		Interview: doc.ToViewJSON(authUser.ID),
	})
}

func updateInterview(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	body, appErr := apperr.DecodeAppJSON[interview.CreateInterviewInput](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	existing, appErr := interview.FindActiveByIDOrSlug(ctx, st.DB, r.PathValue("id"))
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existing == nil {
		apperr.StatusMessage(http.StatusNotFound, "Interview experience not found").WriteResponse(w)
		return
	}
	if existing.UserID == nil || *existing.UserID != authUser.ID {
		apperr.StatusMessage(http.StatusForbidden, "You are not authorized to edit this interview experience").WriteResponse(w)
		return
	}
	valid, appErr := interview.ValidateAndSanitizeInput(body)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	updated, appErr := interview.UpdateByID(ctx, st.DB, existing.ID, valid)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if updated == nil {
		apperr.StatusMessage(http.StatusNotFound, "Interview experience not found").WriteResponse(w)
		return
	}
	invalidateStatsCache()
	apperr.WriteExpressJSON(w, http.StatusOK, interviewMutationResponse{
		Message:   "Interview experience updated successfully",
		Interview: updated.ToViewJSON(authUser.ID),
	})
}

func deleteInterview(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	existing, appErr := interview.FindActiveByIDOrSlug(ctx, st.DB, r.PathValue("id"))
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existing == nil {
		apperr.StatusMessage(http.StatusNotFound, "Interview experience not found").WriteResponse(w)
		return
	}
	if existing.UserID == nil || *existing.UserID != authUser.ID {
		apperr.StatusMessage(http.StatusForbidden, "You are not authorized to delete this interview experience").WriteResponse(w)
		return
	}
	if _, appErr := interview.SoftDeleteByID(ctx, st.DB, existing.ID); appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	invalidateStatsCache()
	apperr.WriteExpressJSON(w, http.StatusOK, messageResponse{
		Message: "Interview experience deleted successfully",
	})
}

func toggleHelpful(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	ctx := r.Context()
	existing, appErr := interview.FindActiveByIDOrSlug(ctx, st.DB, r.PathValue("id"))
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existing == nil {
		apperr.StatusMessage(http.StatusNotFound, "Interview experience not found").WriteResponse(w)
		return
	}
	count, hasMarked, found, appErr := interview.ToggleHelpful(ctx, st.DB, existing.ID, authUser.ID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if !found {
		apperr.StatusMessage(http.StatusNotFound, "Interview experience not found").WriteResponse(w)
		return
	}
	apperr.WriteExpressJSON(w, http.StatusOK, helpfulResponse{
		HelpfulCount:     count,
		HasMarkedHelpful: hasMarked,
	})
}
