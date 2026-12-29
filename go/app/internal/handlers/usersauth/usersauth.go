// Package usersauth implements /api/Users* and /auth/* (Rauthy OIDC + PKCE S256) HTTP handlers.
//
// Port of rust/app/src/units/util/handlers/users_auth.rs.
package usersauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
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
		if cached, ok := st.PostCache.GetUserProfile(authUser.ID); ok && cached.EmailVerified != nil {
			resp.Username = cached.Username
			resp.Email = cached.Email
			resp.FullName = strings.TrimSpace(cached.FullName)
			resp.AvatarImageURL = user.SanitizeImageURL(cached.AvatarImageURL)
			resp.EmailVerified = *cached.EmailVerified
		} else if cached, ok := redisclient.GetJSON[redisclient.CachedUserProfile](ctx, st.Redis, redisclient.KeyUserProfile(authUser.ID)); ok && cached.EmailVerified != nil {
			resp.Username = cached.Username
			resp.Email = cached.Email
			resp.FullName = strings.TrimSpace(cached.FullName)
			resp.AvatarImageURL = user.SanitizeImageURL(cached.AvatarImageURL)
			resp.EmailVerified = *cached.EmailVerified
			st.PostCache.PutUserProfile(cached)
		} else if u, findErr := user.FindByID(ctx, st.DB, authUser.ID); findErr == nil && u != nil {
			resp.Username = u.Username
			resp.Email = u.Email
			resp.FullName = strings.TrimSpace(u.FullName)
			if u.AvatarImageURL != nil {
				resp.AvatarImageURL = user.SanitizeImageURL(*u.AvatarImageURL)
			}
			resp.EmailVerified = u.EmailVerified
			verified := u.EmailVerified
			prof := redisclient.CachedUserProfile{
				ID:             u.ID,
				Username:       u.Username,
				Email:          u.Email,
				FullName:       resp.FullName,
				AvatarImageURL: resp.AvatarImageURL,
				EmailVerified:  &verified,
			}
			st.PostCache.PutUserProfile(prof)
			redisclient.SetJSONExactAsync(st.Redis, redisclient.KeyUserProfile(u.ID), prof, redisclient.TTLUserProfile)
		}
	}
	apperr.WriteExpressJSON(w, http.StatusOK, resp)
}

// GET /auth/logout (src/routes/auth.js:65-73 & replay contract Set E / case 012-auth-logout).
func logout(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && st.Config != nil {
		if tok, ok := middleware.ExtractBearerToken(r.Header.Get("Authorization")); ok {
			if claims, err := middleware.VerifyJWTClaims(tok, st.Config.AccessTokenSecret); err == nil &&
				claims.Jti != "" && claims.Exp != nil {
				if remaining := time.Until(time.Unix(*claims.Exp, 0)); remaining > 0 {
					middleware.MarkJTIRevoked(claims.Jti, *claims.Exp)
					if st.Redis != nil {
						_ = redisclient.SetString(r.Context(), st.Redis, redisclient.KeyJWTRevoked(claims.Jti), "1", remaining)
					}
					if st.Realtime != nil {
						st.Realtime.PublishJWTRevocation(realtime.JWTRevocationEvent{
							Jti:     claims.Jti,
							ExpUnix: *claims.Exp,
						})
					}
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
