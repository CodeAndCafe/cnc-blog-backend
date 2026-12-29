package usersauth

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

// GET /auth/rauthy - initiates Rauthy OIDC Authorization Code + PKCE (S256) flow.
func rauthyLogin(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	cfg := st.Config.Rauthy
	if cfg == nil {
		unconfiguredRauthyErr().WriteResponse(w)
		return
	}

	csrfState, err := generateCSRFState()
	if err != nil {
		apperr.Internal(fmt.Sprintf("Failed to generate CSRF state: %v", err)).WriteResponse(w)
		return
	}
	pkceVerifier, err := generatePKCEVerifier()
	if err != nil {
		apperr.Internal(fmt.Sprintf("Failed to generate PKCE verifier: %v", err)).WriteResponse(w)
		return
	}
	pkceChallenge := computePKCEChallenge(pkceVerifier)
	nowUnix := time.Now().UTC().Unix()
	var exp int64
	if nowUnix > math.MaxInt64-stateTTLSecs {
		exp = math.MaxInt64
	} else {
		exp = nowUnix + stateTTLSecs
	}
	cookiePayload := fmt.Sprintf("%s:%s:%d", csrfState, pkceVerifier, exp)
	cookieMaxAge := stateTTLSecs
	if st.Redis != nil {
		if redisclient.SetString(r.Context(), st.Redis, redisclient.KeyOIDCState(csrfState), pkceVerifier, redisclient.TTLOIDCState) {
			oidcExp := nowUnix + int64(redisclient.TTLOIDCState.Seconds())
			cookiePayload = fmt.Sprintf("%s::%d", csrfState, oidcExp)
			cookieMaxAge = int(redisclient.TTLOIDCState.Seconds())
		}
	}

	authURL, err := url.Parse(cfg.AuthorizationURL)
	if err != nil || authURL.Scheme == "" {
		errMsg := "missing URL scheme"
		if err != nil {
			errMsg = err.Error()
		}
		apperr.Internal(fmt.Sprintf("Invalid Rauthy authorization URL: %s", errMsg)).WriteResponse(w)
		return
	}

	pairs := []queryPair{
		{key: "response_type", val: "code"},
		{key: "client_id", val: cfg.ClientID},
	}
	if cfg.CallbackURL != nil {
		pairs = append(pairs, queryPair{key: "redirect_uri", val: *cfg.CallbackURL})
	}
	pairs = append(pairs,
		queryPair{key: "scope", val: "openid profile email"},
		queryPair{key: "state", val: csrfState},
		queryPair{key: "code_challenge", val: pkceChallenge},
		queryPair{key: "code_challenge_method", val: "S256"},
	)
	encoded := encodeFormPairs(pairs)
	if authURL.RawQuery != "" {
		authURL.RawQuery += "&" + encoded
	} else {
		authURL.RawQuery = encoded
	}

	location := authURL.String()
	if appErr := validateRedirectLocation(location); appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	if st.CookieSigner == nil {
		apperr.Internal("Failed to sign state cookie: nil cookie signer").WriteResponse(w)
		return
	}
	signed := st.CookieSigner.Sign(cookiePayload)
	w.Header().Add("Set-Cookie", formatStateCookieHeader(encodeCookieValue(signed), st.Config.IsProduction, cookieMaxAge))
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusFound)
}

// GET /auth/rauthy/callback - completes Rauthy OIDC + PKCE login and redirects with JWT.
func rauthyCallback(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	cfg := st.Config.Rauthy
	if cfg == nil {
		unconfiguredRauthyErr().WriteResponse(w)
		return
	}
	q := parseQueryOrEmpty(r)

	failureRedirect := st.Config.AppURL + "/login?error=auth_failed"
	clearCookie := func() {
		w.Header().Add("Set-Cookie", formatClearStateCookie(st.Config.IsProduction))
	}
	respondClearedErr := func(appErr *apperr.AppError) {
		clearCookie()
		appErr.WriteResponse(w)
	}
	respondClearedRedirect := func(location string) {
		if appErr := validateRedirectLocation(location); appErr != nil {
			appErr.WriteResponse(w)
			return
		}
		clearCookie()
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	}

	// 1. Provider error parameter.
	if errCode := q.Get("error"); errCode != "" {
		if errCode == "access_denied" {
			respondClearedRedirect(failureRedirect)
			return
		}
		msg := q.Get("error_description")
		if msg == "" {
			msg = errCode
		}
		respondClearedErr(apperr.Internal(msg))
		return
	}

	// 2. Missing code re-initiates authorization redirect.
	code := q.Get("code")
	if code == "" {
		rauthyLogin(w, r, st)
		return
	}

	// 3. Verify HMAC-signed CSRF state cookie with expiry & constant-time comparison, extracting PKCE verifier.
	nowUnix := time.Now().UTC().Unix()
	pkceVerifier, ok := verifyCSRFStateAndPKCEWithRedis(r.Context(), st.Redis, st.CookieSigner, r, q.Get("state"), nowUnix)
	if !ok {
		respondClearedRedirect(failureRedirect)
		return
	}

	// 4. Token exchange via client_secret_post + RFC 7636 PKCE code_verifier.
	formPairs := []queryPair{
		{key: "grant_type", val: "authorization_code"},
		{key: "client_id", val: cfg.ClientID},
		{key: "client_secret", val: cfg.ClientSecret},
		{key: "code", val: code},
		{key: "code_verifier", val: pkceVerifier},
	}
	if cfg.CallbackURL != nil {
		formPairs = append(formPairs, queryPair{key: "redirect_uri", val: *cfg.CallbackURL})
	}
	formBody := encodeFormPairs(formPairs)

	tokenReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cfg.TokenURL, strings.NewReader(formBody))
	if err != nil {
		slog.Error("Rauthy OIDC token exchange network error", "error", err)
		respondClearedErr(apperr.Internal("Failed to obtain access token"))
		return
	}
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	tokenResp, err := st.HTTPClient.Do(tokenReq)
	if err != nil {
		slog.Error("Rauthy OIDC token exchange network error", "error", err)
		respondClearedErr(apperr.Internal("Failed to obtain access token"))
		return
	}
	defer tokenResp.Body.Close()

	if tokenResp.StatusCode < 200 || tokenResp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(tokenResp.Body)
		slog.Error("Rauthy OIDC token endpoint returned error", "status", tokenResp.Status, "body", string(errBody))
		respondClearedErr(apperr.Internal("Failed to obtain access token"))
		return
	}

	rawTokenBytes, err := io.ReadAll(tokenResp.Body)
	if err != nil {
		respondClearedErr(apperr.Internal(fmt.Sprintf("Invalid token response: %v", err)))
		return
	}

	tokenBody, err := parseTokenResponse(rawTokenBytes)
	if err != nil {
		respondClearedErr(apperr.Internal(err.Error()))
		return
	}

	// 5. Decode and verify ID token claims.
	if tokenBody.IDToken == nil || *tokenBody.IDToken == "" {
		respondClearedErr(apperr.Internal("ID token not present in token response"))
		return
	}

	claims, decodeErrMsg, ok := decodeIDTokenClaims(*tokenBody.IDToken)
	if !ok {
		respondClearedErr(apperr.Internal(decodeErrMsg))
		return
	}

	nowSecs := float64(time.Now().UTC().UnixNano()) / 1e9
	validation := validateIDTokenClaims(&claims, cfg.IssuerBase, cfg.ClientID, nowSecs)
	var sub string
	switch validation.kind {
	case idTokenValid:
		sub = validation.sub
	case idTokenMissingRequired:
		respondClearedErr(apperr.Internal(validation.message))
		return
	case idTokenFailed:
		respondClearedRedirect(failureRedirect)
		return
	}

	// 5b. Enrich from /oidc/userinfo only if email or display name claims were omitted from the ID token.
	needsUserinfo := isBlankPtr(claims.Email) ||
		(isBlankPtr(claims.Name) && isBlankPtr(claims.GivenName) && isBlankPtr(claims.FamilyName))
	if needsUserinfo && tokenBody.AccessToken != nil && *tokenBody.AccessToken != "" {
		if uiReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, cfg.UserinfoURL, nil); err == nil {
			uiReq.Header.Set("Authorization", "Bearer "+*tokenBody.AccessToken)
			if uiResp, err := st.HTTPClient.Do(uiReq); err == nil {
				func() {
					defer uiResp.Body.Close()
					if uiResp.StatusCode >= 200 && uiResp.StatusCode < 300 {
						var info userInfoClaims
						if err := json.NewDecoder(uiResp.Body).Decode(&info); err == nil {
							mergeUserinfoClaims(&claims, info)
						}
					}
				}()
			}
		}
	}

	// 6. Map profile and upsert user by email.
	prof, appErr := extractSSOProfile(&claims, sub)
	if appErr != nil {
		respondClearedErr(appErr)
		return
	}

	existing, appErr := user.FindByEmailCaseInsensitive(r.Context(), st.DB, prof.email)
	if appErr != nil {
		slog.Error("Rauthy SSO user lookup failed", "error", appErr)
		respondClearedErr(appErr)
		return
	}

	var jwtUser middleware.JwtUser
	if existing == nil {
		finalUsername := prof.username
		if isReservedRegistrationUsername(finalUsername) {
			finalUsername = "user_" + base.UUIDRandomSuffix(base.GenerateUUID(), 6)
		} else if found, err := user.FindByUsernameCaseInsensitive(r.Context(), st.DB, finalUsername); err == nil && found != nil {
			finalUsername = finalUsername + "_" + base.UUIDRandomSuffix(base.GenerateUUID(), 6)
		}

		placeholderPW, err := generateSSOPlaceholderPassword()
		if err != nil {
			respondClearedErr(apperr.Internal(fmt.Sprintf("Failed to generate placeholder password: %v", err)))
			return
		}
		hashedPassword, appErr := middleware.HashPassword(placeholderPW)
		if appErr != nil {
			respondClearedErr(appErr)
			return
		}

		now := time.Now().UTC()
		verifiedAt := now
		dob := "2000-01-01"
		avatarURL := "https://api.dicebear.com/7.x/avataaars/svg?seed=" + finalUsername
		provider := "rauthy"
		providerID := prof.profileID
		newUser := user.UserDoc{
			ID:              base.GenerateUUID(),
			Username:        finalUsername,
			Email:           strings.ToLower(strings.TrimSpace(prof.email)),
			Password:        &hashedPassword,
			FullName:        prof.fullName,
			DateOfBirth:     &dob,
			AvatarImageURL:  &avatarURL,
			AuthProvider:    &provider,
			AuthProviderID:  &providerID,
			IsSSOUser:       true,
			EmailVerified:   true,
			EmailVerifiedAt: &verifiedAt,
			LastSeenAt:      nil,
			CreatedAt:       now,
			UpdatedAt:       now,
			Version:         0,
		}

		if appErr := newUser.Insert(r.Context(), st.DB); appErr != nil {
			slog.Error("Rauthy SSO user insert failed", "error", appErr)
			respondClearedErr(appErr)
			return
		}

		sendWelcomeEmailAsync(st, resolveRequestLocale(nil, r), newUser.Email, newUser.FullName, newUser.Username)

		jwtUser = middleware.JwtUser{
			Username: newUser.Username,
			Email:    newUser.Email,
			ID:       newUser.ID,
		}
	} else {
		if !existing.EmailVerified {
			// Pre-account-takeover defense: clear any unverified local password and pending tokens
			// before promoting this account to verified SSO ownership.
			if appErr := user.UpgradeUnverifiedUserToSSO(r.Context(), st.DB, existing.ID, prof.fullName, "rauthy", prof.profileID); appErr != nil {
				slog.Error("Rauthy SSO unverified account upgrade failed", "error", appErr)
				respondClearedErr(appErr)
				return
			}
			sendWelcomeEmailAsync(st, resolveRequestLocale(nil, r), existing.Email, prof.fullName, existing.Username)
		} else {
			shouldLinkRauthy := existing.AuthProvider == nil ||
				*existing.AuthProvider == "" ||
				*existing.AuthProvider == "authentik" ||
				*existing.AuthProvider == "local"
			var setProvider *user.SSOProviderLink
			if shouldLinkRauthy {
				setProvider = &user.SSOProviderLink{
					Provider:   "rauthy",
					ProviderID: prof.profileID,
				}
			}
			if appErr := user.UpdateSSOLogin(r.Context(), st.DB, existing.ID, prof.fullName, setProvider); appErr != nil {
				slog.Error("Rauthy SSO user update failed", "error", appErr)
				respondClearedErr(appErr)
				return
			}
		}
		st.PostCache.InvalidateUserProfile(existing.ID)
		st.PostCache.InvalidateCVIndex()
		st.PostCache.InvalidateCVDetail(existing.Username)
		if st.Redis != nil {
			redisclient.Delete(
				r.Context(),
				st.Redis,
				redisclient.KeyUserProfile(existing.ID),
				redisclient.KeyCVIndex,
				redisclient.KeyCVDetail(existing.Username, false),
				redisclient.KeyCVDetail(existing.Username, true),
			)
			redisclient.BumpVersion(r.Context(), st.Redis, redisclient.KeyPostsVersion)
		}
		if st.Realtime != nil {
			st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeUserProfile, Keys: []string{existing.ID.String()}})
			st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCVIndex})
			st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCVDetail, Keys: []string{existing.Username}})
		}

		jwtUser = middleware.JwtUser{
			Username: existing.Username,
			Email:    existing.Email,
			ID:       existing.ID,
		}
	}

	// 7. Sign 30-day JWT and redirect 302 Found to frontend SSO callback.
	userID := jwtUser.ID
	token, appErr := middleware.SignJWT(jwtUser, st.Config.AccessTokenSecret)
	if appErr != nil {
		respondClearedErr(appErr)
		return
	}

	successURL := fmt.Sprintf("%s/auth/sso-callback?token=%s&userId=%s", st.Config.AppURL, token, userID.String())
	respondClearedRedirect(successURL)
}

type ssoCallbackResponse struct {
	Token   string `json:"token"`
	UserID  string `json:"userId"`
	Success bool   `json:"success"`
}

// GET /auth/sso-callback (src/routes/auth.js:52-58).
func ssoCallback(w http.ResponseWriter, r *http.Request) {
	q := parseQueryOrEmpty(r)
	token := q.Get("token")
	userID := q.Get("userId")
	if token == "" || userID == "" {
		apperr.AuthError(http.StatusBadRequest, "Missing token or userId").WriteResponse(w)
		return
	}

	apperr.WriteExpressJSON(w, http.StatusOK, ssoCallbackResponse{
		Token:   token,
		UserID:  userID,
		Success: true,
	})
}
