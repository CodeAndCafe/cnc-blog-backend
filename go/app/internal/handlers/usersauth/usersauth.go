// Package usersauth implements /api/Users* and /auth/* (Rauthy OIDC + PKCE S256) HTTP handlers.
//
// Port of rust/app/src/units/util/handlers/users_auth.rs.
package usersauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const (
	stateCookieName = "oidc_state"
	stateTTLSecs    = 86_400 // Matches express-session cookie.maxAge (24 hours)

	connectSIDClearDev  = "connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly"
	connectSIDClearProd = "connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly; Secure"
)

// RegisterRoutes registers all /api/users*, /api/auth/*, and /auth/* routes (normalized to lowercase by ExpressApp)
// onto mux. Go 1.22+ ServeMux automatically dispatches HEAD requests to GET patterns.
func RegisterRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("POST /api/users", func(w http.ResponseWriter, r *http.Request) {
		register(w, r, st)
	})
	mux.HandleFunc("POST /api/users/login", func(w http.ResponseWriter, r *http.Request) {
		login(w, r, st)
	})
	mux.HandleFunc("POST /api/users/verify-email", func(w http.ResponseWriter, r *http.Request) {
		verifyEmail(w, r, st)
	})
	mux.HandleFunc("POST /api/auth/verify-email", func(w http.ResponseWriter, r *http.Request) {
		verifyEmail(w, r, st)
	})
	mux.HandleFunc("POST /api/users/resend-verification", func(w http.ResponseWriter, r *http.Request) {
		resendVerification(w, r, st)
	})
	mux.HandleFunc("POST /api/auth/resend-verification", func(w http.ResponseWriter, r *http.Request) {
		resendVerification(w, r, st)
	})
	mux.HandleFunc("POST /api/users/forgot-password", func(w http.ResponseWriter, r *http.Request) {
		forgotPassword(w, r, st)
	})
	mux.HandleFunc("POST /api/auth/forgot-password", func(w http.ResponseWriter, r *http.Request) {
		forgotPassword(w, r, st)
	})
	mux.HandleFunc("POST /api/users/reset-password", func(w http.ResponseWriter, r *http.Request) {
		resetPassword(w, r, st)
	})
	mux.HandleFunc("POST /api/auth/reset-password", func(w http.ResponseWriter, r *http.Request) {
		resetPassword(w, r, st)
	})
	mux.HandleFunc("GET /api/users/profile", func(w http.ResponseWriter, r *http.Request) {
		profile(w, r, st)
	})
	mux.HandleFunc("GET /auth/rauthy", func(w http.ResponseWriter, r *http.Request) {
		rauthyLogin(w, r, st)
	})
	mux.HandleFunc("GET /auth/rauthy/callback", func(w http.ResponseWriter, r *http.Request) {
		rauthyCallback(w, r, st)
	})
	mux.HandleFunc("GET /auth/sso-callback", func(w http.ResponseWriter, r *http.Request) {
		ssoCallback(w, r)
	})
	mux.HandleFunc("GET /auth/logout", func(w http.ResponseWriter, r *http.Request) {
		logout(w, r, st)
	})
}

// Routes returns a new *http.ServeMux with all /api/users* and /auth/* routes registered.
func Routes(st *state.AppState) *http.ServeMux {
	mux := http.NewServeMux()
	RegisterRoutes(mux, st)
	return mux
}

// isJSTruthy evaluates JavaScript truthiness on an optional decoded JSON value
// (undefined/missing, null, false, 0, NaN, "" are falsy; all other values including [] and {} are truthy).
func isJSTruthy(val any, present bool) bool {
	if !present || val == nil {
		return false
	}
	switch v := val.(type) {
	case bool:
		return v
	case json.Number:
		f, err := v.Float64()
		return err == nil && f != 0 && !math.IsNaN(f)
	case float64:
		return v != 0 && !math.IsNaN(v)
	case float32:
		return v != 0 && !math.IsNaN(float64(v))
	case int:
		return v != 0
	case int64:
		return v != 0
	case uint64:
		return v != 0
	case string:
		return v != ""
	case []any, map[string]any:
		return true
	default:
		return false
	}
}

// valueToMongooseString converts a JSON scalar value to a string matching Mongoose String schema casting.
func valueToMongooseString(val any, present bool, field string) (string, *apperr.AppError) {
	if present {
		switch v := val.(type) {
		case string:
			return v, nil
		case json.Number:
			return v.String(), nil
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64), nil
		case float32:
			return strconv.FormatFloat(float64(v), 'f', -1, 32), nil
		case int:
			return strconv.Itoa(v), nil
		case int64:
			return strconv.FormatInt(v, 10), nil
		case uint64:
			return strconv.FormatUint(v, 10), nil
		case bool:
			return strconv.FormatBool(v), nil
		}
	}
	return "", apperr.Internal(fmt.Sprintf("Cast to string failed for path %q", field))
}

// valueToBcryptString requires a JSON string value for bcrypt.hash / bcrypt.compare parity.
func valueToBcryptString(val any, present bool) (string, *apperr.AppError) {
	if present {
		if s, ok := val.(string); ok {
			return s, nil
		}
	}
	return "", apperr.Internal("data must be a string")
}

// decodeJSONObject decodes a JSON or form-urlencoded request body into a case-sensitive
// map[string]any using json.Number for exact number representation. Non-object JSON values
// (including null, arrays, and primitives) fail with 400 Bad Request, matching serde struct decoding.
func decodeJSONObject(r *http.Request) (map[string]any, *apperr.AppError) {
	raw, appErr := apperr.DecodeAppJSON[json.RawMessage](r)
	if appErr != nil {
		return nil, appErr
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, apperr.BadRequest("invalid type: expected JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return obj, nil
}

type messageResponse struct {
	Message string `json:"message"`
}

type loginResponse struct {
	Token  string    `json:"token"`
	UserID uuid.UUID `json:"userId"`
}

// POST /api/Users (UserController.register).
func register(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "register:ip", redisclient.ClientIP(r), 10, 15*time.Minute) {
		return
	}
	body, appErr := decodeJSONObject(r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	rawUsername, hasUsername := body["username"]
	rawEmail, hasEmail := body["email"]
	rawPassword, hasPassword := body["password"]
	rawConfirmPassword, hasConfirmPassword := body["confirmPassword"]
	rawFullName, hasFullName := body["fullName"]
	rawDateOfBirth, hasDateOfBirth := body["dateOfBirth"]
	rawAvatarImageURL, hasAvatarImageURL := body["avatarImageUrl"]

	if !isJSTruthy(rawUsername, hasUsername) ||
		!isJSTruthy(rawEmail, hasEmail) ||
		!isJSTruthy(rawPassword, hasPassword) ||
		!isJSTruthy(rawConfirmPassword, hasConfirmPassword) ||
		!isJSTruthy(rawFullName, hasFullName) ||
		!isJSTruthy(rawDateOfBirth, hasDateOfBirth) ||
		!isJSTruthy(rawAvatarImageURL, hasAvatarImageURL) {
		apperr.StatusMessage(http.StatusBadRequest, "All fields are mandatory!").WriteResponse(w)
		return
	}

	username, appErr := valueToMongooseString(rawUsername, hasUsername, "username")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	email, appErr := valueToMongooseString(rawEmail, hasEmail, "email")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	password, appErr := valueToBcryptString(rawPassword, hasPassword)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	confirmPassword, okConfirm := rawConfirmPassword.(string)
	if !okConfirm || confirmPassword != password {
		apperr.StatusMessage(http.StatusBadRequest, "Passwords do not match").WriteResponse(w)
		return
	}
	fullName, appErr := valueToMongooseString(rawFullName, hasFullName, "fullName")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	dateOfBirth, appErr := valueToMongooseString(rawDateOfBirth, hasDateOfBirth, "dateOfBirth")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	avatarImageURL, appErr := valueToMongooseString(rawAvatarImageURL, hasAvatarImageURL, "avatarImageUrl")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	username = strings.TrimSpace(username)
	if !isValidRegistrationUsername(username) {
		apperr.StatusMessage(http.StatusBadRequest, "Username must be 2 to 32 characters and use only letters, numbers, dots, underscores, or hyphens").WriteResponse(w)
		return
	}
	if isReservedRegistrationUsername(username) {
		apperr.StatusMessage(http.StatusBadRequest, "This username is reserved and cannot be used").WriteResponse(w)
		return
	}

	normalizedEmail, emailOK := normalizeAndValidateEmail(email)
	if !emailOK {
		apperr.StatusMessage(http.StatusBadRequest, "Please enter a valid email address").WriteResponse(w)
		return
	}

	if len(password) < minPasswordLength {
		apperr.StatusMessage(http.StatusBadRequest, "Password must be at least 6 characters").WriteResponse(w)
		return
	}
	if len(password) > maxPasswordLength {
		apperr.StatusMessage(http.StatusBadRequest, "Password is too long").WriteResponse(w)
		return
	}

	fullName = strings.TrimSpace(fullName)
	if fullName == "" || len([]rune(fullName)) > 120 {
		apperr.StatusMessage(http.StatusBadRequest, "Full name must be between 1 and 120 characters").WriteResponse(w)
		return
	}
	dateOfBirth = strings.TrimSpace(dateOfBirth)
	if dateOfBirth == "" || len(dateOfBirth) > 64 {
		apperr.StatusMessage(http.StatusBadRequest, "Invalid date of birth").WriteResponse(w)
		return
	}
	cleanAvatarURL := user.SanitizeImageURL(avatarImageURL)
	if cleanAvatarURL == "" {
		apperr.StatusMessage(http.StatusBadRequest, "Invalid avatar image URL").WriteResponse(w)
		return
	}

	if st == nil || st.DB == nil {
		apperr.Internal("Database is not initialized").WriteResponse(w)
		return
	}

	// Clean up expired (>24h) unverified accounts holding this username or email (anti-squatting).
	cutoff := time.Now().UTC().Add(-emailVerificationTTL)
	if _, cleanupErr := user.DeleteExpiredUnverifiedUserByUsernameOrEmail(r.Context(), st.DB, username, normalizedEmail, cutoff); cleanupErr != nil {
		cleanupErr.WriteResponse(w)
		return
	}

	existingByEmail, appErr := user.FindByEmailCaseInsensitive(r.Context(), st.DB, normalizedEmail)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existingByEmail != nil {
		if !existingByEmail.EmailVerified {
			apperr.WriteExpressJSON(w, http.StatusConflict, verificationRequiredErrorResponse{
				Status:               http.StatusConflict,
				Code:                 codeEmailNotVerified,
				RequiresVerification: true,
				Email:                maskEmail(existingByEmail.Email),
				Message:              "This email is already registered and waiting for activation. Please check your inbox or resend the activation email.",
			})
			return
		}
		apperr.StatusMessage(http.StatusConflict, "Email is already registered!").WriteResponse(w)
		return
	}

	existingByUsername, appErr := user.FindByUsernameCaseInsensitive(r.Context(), st.DB, username)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if existingByUsername != nil {
		apperr.StatusMessage(http.StatusBadRequest, "User already registered!").WriteResponse(w)
		return
	}

	hashedPassword, appErr := middleware.HashPassword(password)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	now := time.Now().UTC()
	localProvider := "local"
	userDoc := user.UserDoc{
		ID:              base.GenerateUUID(),
		Username:        username,
		Email:           normalizedEmail,
		Password:        &hashedPassword,
		FullName:        fullName,
		DateOfBirth:     &dateOfBirth,
		AvatarImageURL:  &cleanAvatarURL,
		AuthProvider:    &localProvider,
		AuthProviderID:  nil,
		IsSSOUser:       false,
		EmailVerified:   false,
		EmailVerifiedAt: nil,
		LastSeenAt:      nil,
		CreatedAt:       now,
		UpdatedAt:       now,
		Version:         0,
	}

	if appErr := userDoc.Insert(r.Context(), st.DB); appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	verificationSent, sendErr := issueAndSendActivationEmail(r.Context(), st, &userDoc, resolveRequestLocale(body, r))
	if sendErr != nil {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if rbErr := user.DeleteUnverifiedByID(rollbackCtx, st.DB, userDoc.ID); rbErr != nil {
			slog.Error("Failed to roll back unverified user after activation email error", "userId", userDoc.ID.String(), "error", rbErr)
		}
		rollbackCancel()
		sendErr.WriteResponse(w)
		return
	}

	apperr.WriteExpressJSON(w, http.StatusCreated, registerResponse{
		Message:              "Registration successful. Please check your email to activate your account.",
		RequiresVerification: true,
		Email:                userDoc.Email,
		VerificationSent:     verificationSent,
		ExpiresInHours:       emailVerificationTTLHours,
	})
}

// POST /api/Users/Login (UserController.login).
func login(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "login:ip", redisclient.ClientIP(r), 30, 5*time.Minute) {
		return
	}
	body, appErr := decodeJSONObject(r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	rawUsername, hasUsername := body["username"]
	rawPassword, hasPassword := body["password"]
	if !isJSTruthy(rawUsername, hasUsername) || !isJSTruthy(rawPassword, hasPassword) {
		apperr.StatusMessage(http.StatusBadRequest, "All fields are mandatory!").WriteResponse(w)
		return
	}

	username, appErr := valueToMongooseString(rawUsername, hasUsername, "username")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	normUser := strings.ToLower(strings.TrimSpace(username))
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "login:acct", normUser, 15, 5*time.Minute) {
		return
	}
	password, appErr := valueToBcryptString(rawPassword, hasPassword)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	u, appErr := user.FindByUsernameCaseInsensitive(r.Context(), st.DB, strings.TrimSpace(username))
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if u == nil {
		apperr.StatusMessage(http.StatusUnauthorized, "Username or password is not valid").WriteResponse(w)
		return
	}

	if u.Password == nil || *u.Password == "" {
		apperr.StatusMessage(http.StatusUnauthorized, "This account uses SSO login. Please use CNC SSO to sign in.").WriteResponse(w)
		return
	}

	if !middleware.VerifyPassword(password, *u.Password) {
		apperr.StatusMessage(http.StatusUnauthorized, "Username or password is not valid").WriteResponse(w)
		return
	}

	if !u.EmailVerified {
		apperr.WriteExpressJSON(w, http.StatusForbidden, verificationRequiredErrorResponse{
			Status:               http.StatusForbidden,
			Code:                 codeEmailNotVerified,
			RequiresVerification: true,
			Email:                maskEmail(u.Email),
			Message:              "Please activate your account via the link sent to your email before signing in.",
		})
		return
	}

	token, appErr := middleware.SignJWT(middleware.JwtUser{
		Username: u.Username,
		Email:    u.Email,
		ID:       u.ID,
	}, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if st != nil {
		redisclient.Delete(r.Context(), st.Redis, redisclient.KeyRateLimit("login:acct", normUser))
	}
	apperr.WriteExpressJSON(w, http.StatusOK, loginResponse{
		Token:  token,
		UserID: u.ID,
	})
}

type profileResponse struct {
	Username       string    `json:"username"`
	Email          string    `json:"email"`
	ID             uuid.UUID `json:"id"`
	FullName       string    `json:"fullName,omitempty"`
	AvatarImageURL string    `json:"avatarImageUrl,omitempty"`
	EmailVerified  bool      `json:"emailVerified"`
}

// GET /api/Users/Profile (validateTokenHandler + UserController.profile).
func profile(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	resp := profileResponse{
		Username:      authUser.Username,
		Email:         authUser.Email,
		ID:            authUser.ID,
		EmailVerified: false,
	}
	if st != nil && st.DB != nil {
		ctx := r.Context()
		if cached, ok := redisclient.GetJSON[redisclient.CachedUserProfile](ctx, st.Redis, redisclient.KeyUserProfile(authUser.ID)); ok && cached.EmailVerified != nil {
			resp.Username = cached.Username
			resp.Email = cached.Email
			resp.FullName = strings.TrimSpace(cached.FullName)
			resp.AvatarImageURL = user.SanitizeImageURL(cached.AvatarImageURL)
			resp.EmailVerified = *cached.EmailVerified
		} else if u, findErr := user.FindByID(ctx, st.DB, authUser.ID); findErr == nil && u != nil {
			resp.Username = u.Username
			resp.Email = u.Email
			resp.FullName = strings.TrimSpace(u.FullName)
			if u.AvatarImageURL != nil {
				resp.AvatarImageURL = user.SanitizeImageURL(*u.AvatarImageURL)
			}
			resp.EmailVerified = u.EmailVerified
			verified := u.EmailVerified
			redisclient.SetJSON(ctx, st.Redis, redisclient.KeyUserProfile(u.ID), redisclient.CachedUserProfile{
				ID:             u.ID,
				Username:       u.Username,
				Email:          u.Email,
				FullName:       resp.FullName,
				AvatarImageURL: resp.AvatarImageURL,
				EmailVerified:  &verified,
			}, redisclient.TTLUserProfile)
		}
	}
	apperr.WriteExpressJSON(w, http.StatusOK, resp)
}

func unconfiguredRauthyErr() *apperr.AppError {
	return apperr.AuthError(http.StatusServiceUnavailable, "CNC SSO is not configured on this server")
}

// generateCSRFState generates 24 CSPRNG bytes -> 32 URL-safe unpadded base64 chars.
func generateCSRFState() (string, error) {
	var buf [24]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// generatePKCEVerifier generates 32 CSPRNG bytes -> 43-char RFC 7636 PKCE code_verifier.
func generatePKCEVerifier() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// computePKCEChallenge computes RFC 7636 S256 PKCE code_challenge = BASE64URL(SHA256(verifier)).
func computePKCEChallenge(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// generateSSOPlaceholderPassword generates a CSPRNG placeholder password for new SSO users.
func generateSSOPlaceholderPassword() (string, error) {
	var buf [24]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]) + "!", nil
}

const hexUpper = "0123456789ABCDEF"

func shouldPercentEncodeCookieByte(b byte) bool {
	// Matches Rust cookie 0.18.3 COOKIE AsciiSet (CONTROLS | FRAGMENT | PATH | USERINFO | '(', ')', ',').
	if b <= 0x20 || b >= 0x7f {
		return true
	}
	switch b {
	case '"', '<', '>', '`',
		'#', '?', '{', '}',
		'/', ':', ';', '=', '@', '[', '\\', ']', '^', '|', '%',
		'(', ')', ',':
		return true
	}
	return false
}

// encodeCookieValue percent-encodes a cookie value identically to axum-extra / cookie 0.18.3 Cookie::encoded().
func encodeCookieValue(raw string) string {
	needsEncode := false
	for i := 0; i < len(raw); i++ {
		if shouldPercentEncodeCookieByte(raw[i]) {
			needsEncode = true
			break
		}
	}
	if !needsEncode {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw) + 16)
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if shouldPercentEncodeCookieByte(ch) {
			b.WriteByte('%')
			b.WriteByte(hexUpper[ch>>4])
			b.WriteByte(hexUpper[ch&0x0f])
		} else {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// formatStateCookieHeader formats oidc_state's Set-Cookie header in exact Rust cookie 0.18.3 attribute order:
// HttpOnly; SameSite=Lax; [Secure; ]Path=/; Max-Age=<secs>.
func formatStateCookieHeader(encodedValue string, isProduction bool, maxAge int) string {
	if isProduction {
		return fmt.Sprintf("%s=%s; HttpOnly; SameSite=Lax; Secure; Path=/; Max-Age=%d", stateCookieName, encodedValue, maxAge)
	}
	return fmt.Sprintf("%s=%s; HttpOnly; SameSite=Lax; Path=/; Max-Age=%d", stateCookieName, encodedValue, maxAge)
}

func formatClearStateCookie(isProduction bool) string {
	return formatStateCookieHeader("", isProduction, 0)
}

func isValidHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}

func validateRedirectLocation(location string) *apperr.AppError {
	if !isValidHeaderValue(location) {
		return apperr.Internal("Invalid redirect URL: failed to parse header value")
	}
	return nil
}

type queryPair struct {
	key string
	val string
}

func encodeFormPairs(pairs []queryPair) string {
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(p.key))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(p.val))
	}
	return b.String()
}

func parseQueryOrEmpty(r *http.Request) url.Values {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return url.Values{}
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return url.Values{}
	}
	return q
}

// GET /auth/rauthy — initiates Rauthy OIDC Authorization Code + PKCE (S256) flow.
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

type tokenResponse struct {
	IDToken     *string `json:"id_token"`
	AccessToken *string `json:"access_token"`
}

type audience struct {
	values  []string
	isMulti bool
}

func (a *audience) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty audience")
	}
	switch trimmed[0] {
	case '"':
		var single string
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return err
		}
		a.values = []string{single}
		a.isMulti = false
		return nil
	case '[':
		var multi []string
		if err := json.Unmarshal(trimmed, &multi); err != nil {
			return err
		}
		a.values = multi
		a.isMulti = true
		return nil
	default:
		return errors.New("invalid audience type")
	}
}

type idTokenClaims struct {
	Iss               *string   `json:"iss"`
	Sub               *string   `json:"sub"`
	Aud               *audience `json:"aud"`
	Azp               *string   `json:"azp"`
	Exp               *float64  `json:"exp"`
	Iat               *float64  `json:"iat"`
	Name              *string   `json:"name"`
	GivenName         *string   `json:"given_name"`
	FamilyName        *string   `json:"family_name"`
	PreferredUsername *string   `json:"preferred_username"`
	Email             *string   `json:"email"`
}

type userInfoClaims struct {
	Email             *string `json:"email"`
	Name              *string `json:"name"`
	GivenName         *string `json:"given_name"`
	FamilyName        *string `json:"family_name"`
	PreferredUsername *string `json:"preferred_username"`
}

type ssoProfile struct {
	profileID string
	email     string
	username  string
	fullName  string
}

type idTokenValidationKind int

const (
	idTokenValid idTokenValidationKind = iota
	idTokenMissingRequired
	idTokenFailed
)

type idTokenValidation struct {
	kind    idTokenValidationKind
	sub     string
	message string
}

// verifyCSRFStateAndPKCE validates the HMAC-signed oidc_state cookie ({state}:{pkce_verifier}:{exp})
// with expiry and constant-time state comparison, returning pkce_verifier on success.
func verifyCSRFStateAndPKCE(signer *middleware.CookieSigner, r *http.Request, providedState string, nowUnix int64) (string, bool) {
	return verifyCSRFStateAndPKCEWithRedis(context.Background(), nil, signer, r, providedState, nowUnix)
}

func verifyCSRFStateAndPKCEWithRedis(
	ctx context.Context,
	rc *redisclient.Client,
	signer *middleware.CookieSigner,
	r *http.Request,
	providedState string,
	nowUnix int64,
) (string, bool) {
	if signer == nil || r == nil || providedState == "" {
		return "", false
	}
	c, err := r.Cookie(stateCookieName)
	if err != nil {
		return "", false
	}
	// Decode percent-encoded cookie values emitted by axum-extra / Cookie::encoded() (preserving literal '+').
	decoded, err := url.PathUnescape(c.Value)
	if err != nil {
		return "", false
	}
	raw, ok := signer.Verify(decoded)
	if !ok {
		return "", false
	}
	parts := strings.SplitN(raw, ":", 3)
	if len(parts) != 3 {
		return "", false
	}
	expected, pkceVerifier, expStr := parts[0], parts[1], parts[2]
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || nowUnix > exp {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(providedState)) != 1 {
		return "", false
	}
	if pkceVerifier == "" {
		if rc == nil {
			return "", false
		}
		storedVerifier, ok := redisclient.GetDelString(ctx, rc, redisclient.KeyOIDCState(expected))
		if !ok || storedVerifier == "" {
			return "", false
		}
		return storedVerifier, true
	}
	return pkceVerifier, true
}

func parseTokenResponse(raw []byte) (tokenResponse, error) {
	trimmed := bytes.TrimSpace(raw)
	var jsonErr error
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var parsed tokenResponse
		if err := json.Unmarshal(trimmed, &parsed); err == nil {
			return parsed, nil
		} else {
			jsonErr = err
		}
	} else {
		var probe map[string]any
		jsonErr = json.Unmarshal(trimmed, &probe)
		if jsonErr == nil {
			jsonErr = errors.New("expected JSON object")
		}
	}

	var idToken *string
	var accessToken *string
	query := string(raw)
	for query != "" {
		var part string
		part, query, _ = strings.Cut(query, "&")
		if part == "" {
			continue
		}
		rawK, rawV, _ := strings.Cut(part, "=")
		k, errK := url.QueryUnescape(rawK)
		if errK != nil {
			k = rawK
		}
		v, errV := url.QueryUnescape(rawV)
		if errV != nil {
			v = rawV
		}
		if k == "id_token" && v != "" {
			cp := v
			idToken = &cp
		} else if k == "access_token" && v != "" {
			cp := v
			accessToken = &cp
		}
	}
	if idToken != nil || accessToken != nil {
		return tokenResponse{
			IDToken:     idToken,
			AccessToken: accessToken,
		}, nil
	}
	return tokenResponse{}, fmt.Errorf("Invalid token response: %w", jsonErr)
}

func decodeBase64URLIndifferent(encoded string) ([]byte, error) {
	if strings.ContainsRune(encoded, '=') {
		return base64.URLEncoding.DecodeString(encoded)
	}
	return base64.RawURLEncoding.DecodeString(encoded)
}

func decodeIDTokenClaims(idToken string) (idTokenClaims, string, bool) {
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return idTokenClaims{}, "malformed id_token", false
	}
	payloadBytes, err := decodeBase64URLIndifferent(parts[1])
	if err != nil {
		return idTokenClaims{}, "invalid base64", false
	}
	trimmed := bytes.TrimSpace(payloadBytes)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return idTokenClaims{}, "invalid claims json", false
	}
	var claims idTokenClaims
	if err := json.Unmarshal(trimmed, &claims); err != nil {
		return idTokenClaims{}, "invalid claims json", false
	}
	return claims, "", true
}

// validateIDTokenClaims validates OIDC ID token claims (iss, sub, aud/azp, exp, iat),
// tolerant of trailing '/' on iss, with zero clock skew leeway (exp <= now fails).
func validateIDTokenClaims(claims *idTokenClaims, expectedIssuer, clientID string, nowSecs float64) idTokenValidation {
	if claims.Iss == nil || *claims.Iss == "" {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing iss claim"}
	}
	if claims.Sub == nil || *claims.Sub == "" {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing sub claim"}
	}
	if claims.Aud == nil || (!claims.Aud.isMulti && (len(claims.Aud.values) == 0 || claims.Aud.values[0] == "")) {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing aud claim"}
	}
	if claims.Exp == nil || math.IsNaN(*claims.Exp) || math.IsInf(*claims.Exp, 0) || *claims.Exp == 0 {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing exp claim"}
	}
	if claims.Iat == nil || math.IsNaN(*claims.Iat) || math.IsInf(*claims.Iat, 0) || *claims.Iat == 0 {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing iat claim"}
	}

	if strings.TrimRight(*claims.Iss, "/") != strings.TrimRight(expectedIssuer, "/") {
		return idTokenValidation{kind: idTokenFailed}
	}

	azp := ""
	hasAZP := false
	if claims.Azp != nil && *claims.Azp != "" {
		azp = *claims.Azp
		hasAZP = true
	}

	audValid := false
	if !claims.Aud.isMulti {
		audValid = claims.Aud.values[0] == clientID
	} else {
		containsClient := false
		for _, a := range claims.Aud.values {
			if a == clientID {
				containsClient = true
				break
			}
		}
		audValid = containsClient && (len(claims.Aud.values) <= 1 || hasAZP)
	}
	azpValid := !hasAZP || azp == clientID

	if !audValid || !azpValid || *claims.Exp <= nowSecs {
		return idTokenValidation{kind: idTokenFailed}
	}

	return idTokenValidation{kind: idTokenValid, sub: *claims.Sub}
}

func isBlankPtr(p *string) bool {
	return p == nil || strings.TrimSpace(*p) == ""
}

func trimmedPtr(p *string) (string, bool) {
	if p == nil {
		return "", false
	}
	t := strings.TrimSpace(*p)
	if t == "" {
		return "", false
	}
	return t, true
}

func sanitizeSSOUsername(raw string) string {
	trimmed := strings.TrimSpace(raw)
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteByte(byte(r + ('a' - 'A')))
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.':
			b.WriteByte(byte(r))
		}
	}
	return b.String()
}

// extractSSOProfile maps Rauthy OIDC claims (name, given_name + family_name, preferred_username, email).
func extractSSOProfile(claims *idTokenClaims, profileID string) (ssoProfile, *apperr.AppError) {
	email, ok := trimmedPtr(claims.Email)
	if !ok {
		return ssoProfile{}, apperr.Internal("ID token missing email claim")
	}

	displayName, hasDisplay := trimmedPtr(claims.Name)
	if !hasDisplay {
		given, hasGiven := trimmedPtr(claims.GivenName)
		family, hasFamily := trimmedPtr(claims.FamilyName)
		switch {
		case hasGiven && hasFamily:
			displayName = given + " " + family
			hasDisplay = true
		case hasGiven:
			displayName = given
			hasDisplay = true
		case hasFamily:
			displayName = family
			hasDisplay = true
		}
	}

	candidateUsername := ""
	if pref, hasPref := trimmedPtr(claims.PreferredUsername); hasPref &&
		!strings.ContainsRune(pref, '@') &&
		!strings.ContainsFunc(pref, unicode.IsSpace) {
		candidateUsername = sanitizeSSOUsername(pref)
	}
	if candidateUsername == "" {
		emailLocal, _, _ := strings.Cut(email, "@")
		candidateUsername = sanitizeSSOUsername(emailLocal)
	}
	if candidateUsername == "" {
		candidateUsername = "cncuser"
	}

	fullName := candidateUsername
	if hasDisplay {
		fullName = displayName
	}

	return ssoProfile{
		profileID: profileID,
		email:     email,
		username:  candidateUsername,
		fullName:  fullName,
	}, nil
}

// mergeUserinfoClaims fills missing or blank profile fields on claims from Rauthy's /oidc/userinfo response.
func mergeUserinfoClaims(claims *idTokenClaims, info userInfoClaims) {
	if isBlankPtr(claims.Email) {
		claims.Email = info.Email
	}
	if isBlankPtr(claims.Name) {
		claims.Name = info.Name
	}
	if isBlankPtr(claims.GivenName) {
		claims.GivenName = info.GivenName
	}
	if isBlankPtr(claims.FamilyName) {
		claims.FamilyName = info.FamilyName
	}
	if isBlankPtr(claims.PreferredUsername) {
		claims.PreferredUsername = info.PreferredUsername
	}
}

// GET /auth/rauthy/callback — completes Rauthy OIDC + PKCE login and redirects with JWT.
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

// GET /auth/logout (src/routes/auth.js:65-73 & replay contract Set E / case 012-auth-logout).
func logout(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && st.Redis != nil && st.Config != nil {
		if tok, ok := middleware.ExtractBearerToken(r.Header.Get("Authorization")); ok {
			if claims, err := middleware.VerifyJWTClaims(tok, st.Config.AccessTokenSecret); err == nil &&
				claims.Jti != "" && claims.Exp != nil {
				if remaining := time.Until(time.Unix(*claims.Exp, 0)); remaining > 0 {
					_ = redisclient.SetString(r.Context(), st.Redis, redisclient.KeyJWTRevoked(claims.Jti), "1", remaining)
				}
			}
		}
	}

	if st.Config.IsProduction {
		w.Header().Add("Set-Cookie", connectSIDClearProd)
	} else {
		w.Header().Add("Set-Cookie", connectSIDClearDev)
	}

	if _, err := r.Cookie(stateCookieName); err == nil {
		w.Header().Add("Set-Cookie", formatClearStateCookie(st.Config.IsProduction))
	}

	apperr.WriteExpressJSON(w, http.StatusOK, messageResponse{
		Message: "Logged out successfully",
	})
}
