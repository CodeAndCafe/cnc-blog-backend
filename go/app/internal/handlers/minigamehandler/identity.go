// Package minigamehandler implements HTTP REST and SSE handlers for the Mini Game
// platform ("Ai La Ty Phu?" / Vietnamese Monopoly) supporting both Registered Users
// and Signed Guests.
package minigamehandler

import (
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	mgmodel "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/minigame"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const (
	guestCookieName   = "cnc_mg_guest"
	guestTokenHeader  = "X-Guest-Token"
	guestCookieMaxAge = 30 * 24 * 60 * 60 // 30 days
)

// CallerIdentity unifies an authenticated Registered User or Signed Guest.
type CallerIdentity struct {
	PlayerType  string // "user" | "guest"
	PlayerID    uuid.UUID
	DisplayName string
	Username    string
	AvatarURL   string
	AvatarSeed  string
	GuestToken  string
}

func tokenSecret(st *state.AppState) string {
	if st == nil || st.Config == nil {
		return ""
	}
	return st.Config.AccessTokenSecret
}

func isProd(st *state.AppState) bool {
	return st != nil && st.Config != nil && st.Config.IsProduction
}

func setGuestCookie(w http.ResponseWriter, st *state.AppState, guestID uuid.UUID) string {
	if st == nil || st.CookieSigner == nil {
		return ""
	}
	signed := st.CookieSigner.Sign(guestID.String())
	http.SetCookie(w, &http.Cookie{
		Name:     guestCookieName,
		Value:    signed,
		Path:     "/",
		MaxAge:   guestCookieMaxAge,
		HttpOnly: true,
		Secure:   isProd(st),
		SameSite: http.SameSiteLaxMode,
	})
	return signed
}

func clearGuestCookie(w http.ResponseWriter, st *state.AppState) {
	http.SetCookie(w, &http.Cookie{
		Name:     guestCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   isProd(st),
		SameSite: http.SameSiteLaxMode,
	})
}

func extractGuestToken(r *http.Request, allowQuery bool) string {
	if raw := strings.TrimSpace(r.Header.Get(guestTokenHeader)); raw != "" {
		return raw
	}
	if allowQuery {
		if q := strings.TrimSpace(r.URL.Query().Get("guestToken")); q != "" {
			return q
		}
	}
	if c, err := r.Cookie(guestCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value)
	}
	return ""
}

func verifyGuestToken(st *state.AppState, signed string) (uuid.UUID, bool) {
	trimmed := strings.TrimSpace(signed)
	if st == nil || st.CookieSigner == nil || trimmed == "" {
		return uuid.Nil, false
	}
	rawID, ok := st.CookieSigner.Verify(trimmed)
	if !ok && strings.Contains(trimmed, " ") {
		// Standard base64 MACs may contain '+' which unencoded URL query strings decode as ' '.
		rawID, ok = st.CookieSigner.Verify(strings.ReplaceAll(trimmed, " ", "+"))
	}
	if !ok {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(rawID)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, false
	}
	return id, true
}

func resolveRegisteredProfile(r *http.Request, st *state.AppState, jwtUser middleware.JwtUser) CallerIdentity {
	id := CallerIdentity{
		PlayerType:  "user",
		PlayerID:    jwtUser.ID,
		DisplayName: strings.TrimSpace(jwtUser.Username),
		Username:    strings.TrimSpace(jwtUser.Username),
	}
	if st == nil {
		return id
	}
	ctx := r.Context()
	if st.PostCache != nil {
		if cached, ok := st.PostCache.GetUserProfile(jwtUser.ID); ok {
			if strings.TrimSpace(cached.FullName) != "" {
				id.DisplayName = strings.TrimSpace(cached.FullName)
			}
			id.Username = strings.TrimSpace(cached.Username)
			id.AvatarURL = user.SanitizeImageURL(cached.AvatarImageURL)
			return id
		}
	}
	if st.DB != nil {
		if u, err := user.FindByID(ctx, st.DB, jwtUser.ID); err == nil && u != nil {
			if strings.TrimSpace(u.FullName) != "" {
				id.DisplayName = strings.TrimSpace(u.FullName)
			} else {
				id.DisplayName = strings.TrimSpace(u.Username)
			}
			id.Username = strings.TrimSpace(u.Username)
			if u.AvatarImageURL != nil {
				id.AvatarURL = user.SanitizeImageURL(*u.AvatarImageURL)
			}
		}
	}
	return id
}

// resolveCallerIdentity inspects optional Bearer JWT (highest priority) or Signed Guest token.
// Returns (nil, nil) if caller provided neither. Returns error only if an explicit Bearer JWT is invalid.
func resolveCallerIdentity(r *http.Request, st *state.AppState, allowQueryToken bool) (*CallerIdentity, *apperr.AppError) {
	// 1. Registered user via Bearer JWT (header or SSE query param).
	var bearer string
	if tok, ok := middleware.ExtractBearerToken(r.Header.Get("Authorization")); ok {
		bearer = tok
	} else if allowQueryToken {
		bearer = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if bearer != "" {
		jwtUser, appErr := middleware.VerifyJWT(bearer, tokenSecret(st))
		if appErr != nil {
			return nil, appErr
		}
		ident := resolveRegisteredProfile(r, st, jwtUser)
		return &ident, nil
	}

	// 2. Signed Guest via X-Guest-Token, ?guestToken=, or cnc_mg_guest cookie.
	rawGuest := extractGuestToken(r, allowQueryToken)
	if rawGuest == "" {
		return nil, nil
	}
	guestID, ok := verifyGuestToken(st, rawGuest)
	if !ok {
		return nil, nil
	}

	mgr := managerForState(st)
	var doc *mgmodel.GuestProfileDoc
	if st != nil && st.DB != nil {
		loaded, appErr := mgmodel.FindGuestProfileByID(r.Context(), st.DB, guestID)
		if appErr != nil {
			return nil, appErr
		}
		doc = loaded
	} else {
		doc = mgr.getMemGuest(guestID)
	}
	if doc == nil {
		return nil, nil
	}
	return &CallerIdentity{
		PlayerType:  "guest",
		PlayerID:    doc.ID,
		DisplayName: doc.DisplayName,
		AvatarSeed:  doc.AvatarSeed,
		GuestToken:  rawGuest,
	}, nil
}

type guestSessionRequest struct {
	DisplayName string `json:"displayName"`
}

type guestSessionResponse struct {
	Profile    mgmodel.GuestProfileJSON `json:"profile"`
	GuestToken string                   `json:"guestToken"`
}

// POST /api/minigames/guest-session
// Reuses an existing valid signed guest session if presented, or mints a fresh signed guest profile.
func createOrResumeGuestSession(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "mg:guest:create", redisclient.ClientIP(r), 30, 10*time.Minute) {
		return
	}
	body, appErr := apperr.DecodeAppJSON[guestSessionRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	mgr := managerForState(st)
	if rawTok := extractGuestToken(r, false); rawTok != "" {
		if guestID, ok := verifyGuestToken(st, rawTok); ok {
			var doc *mgmodel.GuestProfileDoc
			if st != nil && st.DB != nil {
				doc, _ = mgmodel.FindGuestProfileByID(r.Context(), st.DB, guestID)
			} else {
				doc = mgr.getMemGuest(guestID)
			}
			if doc != nil {
				if clean := mgmodel.SanitizeGuestDisplayName(body.DisplayName); len([]rune(clean)) >= mgmodel.MinGuestNameRunes && clean != doc.DisplayName {
					if st != nil && st.DB != nil {
						if updated, err := mgmodel.UpdateGuestDisplayName(r.Context(), st.DB, guestID, clean); err == nil && updated != nil {
							doc = updated
							redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameLeaderboardVersion)
							redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameGunnyLeaderboardVersion)
							redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameUnoLeaderboardVersion)
							redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameKittensLeaderboardVersion)
						}
					} else {
						doc = mgr.updateMemGuestName(guestID, clean)
						gunnyManagerForState(st).updateMemGunnyGuestName(guestID, clean)
						unoManagerForState(st).updateMemUnoGuestName(guestID, clean)
						kittensManagerForState(st).updateMemKittensGuestName(guestID, clean)
					}
				}
				signed := setGuestCookie(w, st, doc.ID)
				apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
				apperr.WriteExpressJSON(w, http.StatusOK, guestSessionResponse{
					Profile:    doc.ToJSON(signed),
					GuestToken: signed,
				})
				return
			}
		}
	}

	var doc *mgmodel.GuestProfileDoc
	if st != nil && st.DB != nil {
		var createErr *apperr.AppError
		doc, createErr = mgmodel.CreateGuestProfile(r.Context(), st.DB, body.DisplayName)
		if createErr != nil {
			createErr.WriteResponse(w)
			return
		}
	} else {
		doc = mgr.createMemGuest(body.DisplayName)
	}

	signed := setGuestCookie(w, st, doc.ID)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusCreated, guestSessionResponse{
		Profile:    doc.ToJSON(signed),
		GuestToken: signed,
	})
}

// GET /api/minigames/guest-session
func getGuestSession(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	rawTok := extractGuestToken(r, false)
	guestID, ok := verifyGuestToken(st, rawTok)
	if !ok {
		apperr.StatusMessage(http.StatusUnauthorized, "Phiên khách không hợp lệ hoặc đã hết hạn").WriteResponse(w)
		return
	}
	mgr := managerForState(st)
	var doc *mgmodel.GuestProfileDoc
	if st != nil && st.DB != nil {
		loaded, appErr := mgmodel.FindGuestProfileByID(r.Context(), st.DB, guestID)
		if appErr != nil {
			appErr.WriteResponse(w)
			return
		}
		doc = loaded
	} else {
		doc = mgr.getMemGuest(guestID)
	}
	if doc == nil {
		apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy hồ sơ khách").WriteResponse(w)
		return
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, guestSessionResponse{
		Profile:    doc.ToJSON(rawTok),
		GuestToken: rawTok,
	})
}

// PATCH /api/minigames/guest-session
func patchGuestSession(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	rawTok := extractGuestToken(r, false)
	guestID, ok := verifyGuestToken(st, rawTok)
	if !ok {
		apperr.StatusMessage(http.StatusUnauthorized, "Phiên khách không hợp lệ hoặc đã hết hạn").WriteResponse(w)
		return
	}
	body, appErr := apperr.DecodeAppJSON[guestSessionRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	cleanName := mgmodel.SanitizeGuestDisplayName(body.DisplayName)
	if len([]rune(cleanName)) < mgmodel.MinGuestNameRunes {
		apperr.StatusMessage(http.StatusBadRequest, "Tên hiển thị phải từ 2 đến 28 ký tự").WriteResponse(w)
		return
	}

	mgr := managerForState(st)
	gunnyMgr := gunnyManagerForState(st)
	unoMgr := unoManagerForState(st)
	kittensMgr := kittensManagerForState(st)
	var doc *mgmodel.GuestProfileDoc
	if st != nil && st.DB != nil {
		updated, updErr := mgmodel.UpdateGuestDisplayName(r.Context(), st.DB, guestID, cleanName)
		if updErr != nil {
			updErr.WriteResponse(w)
			return
		}
		doc = updated
		redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameLeaderboardVersion)
		redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameGunnyLeaderboardVersion)
		redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameUnoLeaderboardVersion)
		redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameKittensLeaderboardVersion)
	} else {
		doc = mgr.updateMemGuestName(guestID, cleanName)
		if doc == nil {
			apperr.StatusMessage(http.StatusNotFound, "Không tìm thấy hồ sơ khách").WriteResponse(w)
			return
		}
		gunnyMgr.updateMemGunnyGuestName(guestID, cleanName)
		unoMgr.updateMemUnoGuestName(guestID, cleanName)
		kittensMgr.updateMemKittensGuestName(guestID, cleanName)
	}

	signed := setGuestCookie(w, st, doc.ID)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, guestSessionResponse{
		Profile:    doc.ToJSON(signed),
		GuestToken: signed,
	})
}

type claimGuestRequest struct {
	GuestToken string `json:"guestToken"`
}

type claimGuestResponse struct {
	Claimed     bool   `json:"claimed"`
	MergedGames int    `json:"mergedGames"`
	UserID      string `json:"userId"`
}

// POST /api/minigames/guest-session/claim
// Requires Bearer JWT + signed guest token (in JSON body, X-Guest-Token header, or cnc_mg_guest cookie).
func claimGuestSession(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	jwtUser, authErr := middleware.AuthenticateRequest(r, tokenSecret(st))
	if authErr != nil {
		authErr.WriteResponse(w)
		return
	}
	body, appErr := apperr.DecodeAppJSON[claimGuestRequest](r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	rawGuest := strings.TrimSpace(body.GuestToken)
	if rawGuest == "" {
		rawGuest = extractGuestToken(r, false)
	}
	guestID, ok := verifyGuestToken(st, rawGuest)
	if !ok {
		apperr.StatusMessage(http.StatusBadRequest, "Token phiên khách không hợp lệ").WriteResponse(w)
		return
	}

	reg := resolveRegisteredProfile(r, st, jwtUser)
	mgr := managerForState(st)
	gunnyMgr := gunnyManagerForState(st)
	unoMgr := unoManagerForState(st)
	kittensMgr := kittensManagerForState(st)
	mergedGames := 0
	if st != nil && st.DB != nil {
		var claimErr *apperr.AppError
		mergedGames, claimErr = mgmodel.ClaimGuestProfileToUser(
			r.Context(), st.DB, guestID, reg.PlayerID, reg.Username, reg.DisplayName, reg.AvatarURL,
		)
		if claimErr != nil {
			claimErr.WriteResponse(w)
			return
		}
		redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameLeaderboardVersion)
		redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameGunnyLeaderboardVersion)
		redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameUnoLeaderboardVersion)
		redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyMinigameKittensLeaderboardVersion)
	} else {
		var claimErr *apperr.AppError
		mergedGames, claimErr = mgr.claimMemGuestToUser(guestID, reg)
		if claimErr != nil {
			claimErr.WriteResponse(w)
			return
		}
		mergedGames += gunnyMgr.claimMemGunnyGuestToUser(guestID, reg)
		mergedGames += unoMgr.claimMemUnoGuestToUser(guestID, reg)
		mergedGames += kittensMgr.claimMemKittensGuestToUser(guestID, reg)
	}

	clearGuestCookie(w, st)
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	apperr.WriteExpressJSON(w, http.StatusOK, claimGuestResponse{
		Claimed:     true,
		MergedGames: mergedGames,
		UserID:      reg.PlayerID.String(),
	})
}

func formatTimeISO(t time.Time) string {
	return base.FormatJSISO(t.UTC())
}
