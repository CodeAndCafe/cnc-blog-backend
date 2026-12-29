package minigamehandler

import (
	"net/http"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

// GET /api/minigames/kittens/leaderboard
func getKittensLeaderboard(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	params := mgmodel.KittensLeaderboardQuery{
		Filter: r.URL.Query().Get("filter"),
		Mode:   r.URL.Query().Get("mode"),
		Sort:   r.URL.Query().Get("sort"),
		Search: r.URL.Query().Get("search"),
		Limit:  parseIntQueryParam(r, "limit", mgmodel.DefaultKittensLeaderboardSize),
		Offset: parseIntQueryParam(r, "offset", 0),
	}.Normalize()

	mgr := kittensManagerForState(st)
	if st == nil || st.DB == nil {
		resp := mgr.queryMemKittensLeaderboard(params, ident)
		apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
		apperr.WriteExpressJSON(w, http.StatusOK, resp)
		return
	}

	ctx := r.Context()
	var page mgmodel.KittensLeaderboardPage
	cachedHit := false
	cacheKey := ""
	if st.Redis != nil {
		ver := redisclient.GetVersion(ctx, st.Redis, redisclient.KeyMinigameKittensLeaderboardVersion)
		cacheKey = redisclient.KeyMinigameKittensLeaderboard(ver, params.CacheSignature())
		if cached, ok := redisclient.GetJSON[mgmodel.KittensLeaderboardPage](ctx, st.Redis, cacheKey); ok {
			page = cached
			cachedHit = true
		}
	}
	if !cachedHit {
		loaded, qErr := mgmodel.QueryKittensLeaderboard(ctx, st.DB, params)
		if qErr != nil {
			qErr.WriteResponse(w)
			return
		}
		page = loaded
		if st.Redis != nil && cacheKey != "" {
			redisclient.SetJSONExactAsync(st.Redis, cacheKey, page, redisclient.TTLMinigameLeaderboard)
		}
	}

	var myEntry *mgmodel.KittensLeaderboardEntry
	if ident != nil {
		me, meErr := mgmodel.QueryMyKittensLeaderboardEntry(ctx, st.DB, params, ident.PlayerType, ident.PlayerID)
		if meErr == nil {
			myEntry = me
		}
	}

	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, mgmodel.KittensLeaderboardResponse{
		Entries: page.Entries,
		MyEntry: myEntry,
		Total:   page.Total,
		Limit:   page.Limit,
		Offset:  page.Offset,
		Filter:  page.Filter,
		Mode:    page.Mode,
		Sort:    page.Sort,
		Search:  page.Search,
	})
}

// GET /api/minigames/kittens/history
func getKittensHistory(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ident, appErr := resolveCallerIdentity(r, st, false)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	limit := parseIntQueryParam(r, "limit", 20)
	offset := parseIntQueryParam(r, "offset", 0)
	if ident == nil {
		apperr.WriteExpressJSON(w, http.StatusOK, kittensHistoryResponse{Matches: []mgmodel.KittensMatchHistoryItem{}, Total: 0})
		return
	}

	mgr := kittensManagerForState(st)
	if st == nil || st.DB == nil {
		key := ident.PlayerType + ":" + ident.PlayerID.String()
		mgr.memMu.RLock()
		all := mgr.memHistory[key]
		mgr.memMu.RUnlock()
		if offset > len(all) {
			offset = len(all)
		}
		end := offset + limit
		if end > len(all) {
			end = len(all)
		}
		slice := append([]mgmodel.KittensMatchHistoryItem{}, all[offset:end]...)
		apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
		apperr.WriteExpressJSON(w, http.StatusOK, kittensHistoryResponse{Matches: slice, Total: len(all)})
		return
	}

	matches, qErr := mgmodel.QueryKittensMatchHistory(r.Context(), st.DB, ident.PlayerType, ident.PlayerID, limit, offset)
	if qErr != nil {
		qErr.WriteResponse(w)
		return
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, kittensHistoryResponse{
		Matches: matches,
		Total:   len(matches),
	})
}
