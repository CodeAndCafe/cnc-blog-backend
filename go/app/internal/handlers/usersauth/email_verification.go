package usersauth

import (
	"context"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/mailer"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/cv"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const (
	emailVerificationTTL      = 24 * time.Hour
	emailVerificationTTLHours = 24

	codeEmailNotVerified                  = "EMAIL_NOT_VERIFIED"
	codeInvalidOrExpiredVerificationToken = "INVALID_OR_EXPIRED_VERIFICATION_TOKEN"
)

var (
	registrationUsernameRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,30}[a-zA-Z0-9]$`)

	extraReservedRegistrationUsernames = []string{
		"verify-email",
		"activate",
		"reset-password",
		"admin",
		"administrator",
		"root",
		"support",
		"system",
		"staff",
		"moderator",
		"security",
		"register",
		"signup",
		"sign-up",
		"signin",
		"sign-in",
		"logout",
		"account",
		"users",
		"user",
		"null",
		"undefined",
	}
)

type registerResponse struct {
	Message              string `json:"message"`
	RequiresVerification bool   `json:"requiresVerification"`
	Email                string `json:"email"`
	VerificationSent     bool   `json:"verificationSent"`
	ExpiresInHours       int    `json:"expiresInHours"`
}

type verificationRequiredErrorResponse struct {
	Status               int    `json:"status"`
	Code                 string `json:"code"`
	RequiresVerification bool   `json:"requiresVerification"`
	Email                string `json:"email"`
	Message              string `json:"message"`
}

type codedErrorResponse struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type verifyEmailResponse struct {
	Message  string `json:"message"`
	Verified bool   `json:"verified"`
	Username string `json:"username"`
	Email    string `json:"email"`
}

type resendVerificationResponse struct {
	Message string `json:"message"`
	Sent    bool   `json:"sent"`
}

func isReservedRegistrationUsername(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if cv.IsReservedUsername(trimmed) {
		return true
	}
	for _, r := range extraReservedRegistrationUsernames {
		if strings.EqualFold(r, trimmed) {
			return true
		}
	}
	return false
}

func isValidRegistrationUsername(raw string) bool {
	return registrationUsernameRegex.MatchString(raw)
}

func normalizeAndValidateEmail(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 254 || strings.ContainsAny(trimmed, " \t\r\n<>") {
		return "", false
	}
	parsed, err := mail.ParseAddress(trimmed)
	if err != nil || parsed == nil {
		return "", false
	}
	addr := strings.ToLower(strings.TrimSpace(parsed.Address))
	if !strings.EqualFold(addr, trimmed) {
		return "", false
	}
	local, domain, ok := strings.Cut(addr, "@")
	if !ok || local == "" || domain == "" || !strings.Contains(domain, ".") {
		return "", false
	}
	if strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return "", false
	}
	lastDot := strings.LastIndexByte(domain, '.')
	if lastDot < 0 || len(domain)-lastDot-1 < 2 {
		return "", false
	}
	return addr, true
}

func maskEmail(raw string) string {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	local, domain, ok := strings.Cut(trimmed, "@")
	if !ok || domain == "" {
		return ""
	}
	runes := []rune(local)
	switch {
	case len(runes) == 0:
		return "***@" + domain
	case len(runes) <= 2:
		return string(runes[:1]) + "***@" + domain
	default:
		return string(runes[:2]) + "***@" + domain
	}
}

func issueAndSendActivationEmail(ctx context.Context, st *state.AppState, u *user.UserDoc, locale string) (bool, *apperr.AppError) {
	rawToken, tokenHash, genErr := generateResetToken()
	if genErr != nil {
		return false, apperr.Internal("Failed to generate activation token")
	}
	expiresAt := time.Now().UTC().Add(emailVerificationTTL)
	if saveErr := user.CreateEmailVerificationToken(ctx, st.DB, u.ID, tokenHash, expiresAt); saveErr != nil {
		slog.Error("Failed to persist email verification token", "userId", u.ID.String(), "error", saveErr)
		return false, saveErr
	}

	if st.Mailer == nil || !st.Mailer.Enabled() {
		slog.Warn("Activation email requested but RESEND_API_KEY is not configured; email delivery skipped", "userId", u.ID.String())
		return false, nil
	}

	activateURL := resolveAppBaseURL(st) + "/verify-email?token=" + url.QueryEscape(rawToken)
	displayName := strings.TrimSpace(u.FullName)
	if displayName == "" {
		displayName = u.Username
	}
	subject, htmlBody, textBody := mailer.BuildAccountActivationEmail(locale, displayName, activateURL, emailVerificationTTLHours)
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, sendErr := st.Mailer.Send(sendCtx, mailer.EmailMessage{
		To:             []string{u.Email},
		Subject:        subject,
		HTML:           htmlBody,
		Text:           textBody,
		IdempotencyKey: "verify-" + tokenHash[:24],
		Tags:           []mailer.EmailTag{{Name: "category", Value: "account_activation"}},
	})
	cancel()
	if sendErr != nil {
		slog.Error("Failed to send activation email via Resend", "userId", u.ID.String(), "error", sendErr)
		return false, apperr.StatusMessage(http.StatusBadGateway, "Unable to send activation email right now. Please try again shortly.")
	}
	return true, nil
}

func writeInvalidVerificationToken(w http.ResponseWriter) {
	apperr.WriteExpressJSON(w, http.StatusBadRequest, codedErrorResponse{
		Status:  http.StatusBadRequest,
		Code:    codeInvalidOrExpiredVerificationToken,
		Message: "Activation link is invalid or has expired. Please request a new activation email.",
	})
}

// POST /api/users/verify-email and POST /api/auth/verify-email
func verifyEmail(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "verify:ip", redisclient.ClientIP(r), 20, 15*time.Minute) {
		return
	}

	body, appErr := decodeJSONObject(r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	rawToken, hasToken := body["token"]
	if !isJSTruthy(rawToken, hasToken) {
		writeInvalidVerificationToken(w)
		return
	}
	tokenStr, ok := rawToken.(string)
	if !ok {
		writeInvalidVerificationToken(w)
		return
	}
	tokenStr = strings.TrimSpace(tokenStr)
	if len(tokenStr) < 16 {
		writeInvalidVerificationToken(w)
		return
	}

	if st == nil || st.DB == nil {
		apperr.Internal("Database is not initialized").WriteResponse(w)
		return
	}

	tokenHash := hashResetToken(tokenStr)
	activated, consumeErr := user.ConsumeEmailVerificationTokenAndActivateUser(r.Context(), st.DB, tokenHash, time.Now().UTC())
	if consumeErr != nil {
		consumeErr.WriteResponse(w)
		return
	}
	if activated == nil {
		writeInvalidVerificationToken(w)
		return
	}

	st.PostCache.InvalidateCVIndex()
	st.PostCache.InvalidateCVDetail(activated.Username)
	st.PostCache.InvalidateUserProfile(activated.ID)
	if st.Redis != nil {
		redisclient.Delete(
			r.Context(),
			st.Redis,
			redisclient.KeyUserProfile(activated.ID),
			redisclient.KeyCVIndex,
			redisclient.KeyCVDetail(activated.Username, false),
			redisclient.KeyCVDetail(activated.Username, true),
		)
	}
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCVIndex})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCVDetail, Keys: []string{activated.Username}})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeUserProfile, Keys: []string{activated.ID.String()}})
	}

	sendWelcomeEmailAsync(st, resolveRequestLocale(body, r), activated.Email, activated.FullName, activated.Username)

	apperr.WriteExpressJSON(w, http.StatusOK, verifyEmailResponse{
		Message:  "Account activated successfully. You can now sign in.",
		Verified: true,
		Username: activated.Username,
		Email:    activated.Email,
	})
}

// POST /api/users/resend-verification and POST /api/auth/resend-verification
func resendVerification(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "resend_verify:ip", redisclient.ClientIP(r), 5, 15*time.Minute) {
		return
	}

	body, appErr := decodeJSONObject(r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	var rawIdent any
	identKind := ""
	if v, ok := body["email"]; ok && isJSTruthy(v, true) {
		rawIdent = v
		identKind = "email"
	} else if v, ok := body["identifier"]; ok && isJSTruthy(v, true) {
		rawIdent = v
		identKind = "identifier"
	} else if v, ok := body["username"]; ok && isJSTruthy(v, true) {
		rawIdent = v
		identKind = "username"
	}
	if identKind == "" {
		apperr.StatusMessage(http.StatusBadRequest, "Email or username is required").WriteResponse(w)
		return
	}

	identStr, appErr := valueToMongooseString(rawIdent, true, identKind)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	identStr = strings.TrimSpace(identStr)
	if identStr == "" {
		apperr.StatusMessage(http.StatusBadRequest, "Email or username is required").WriteResponse(w)
		return
	}

	normIdent := strings.ToLower(identStr)
	if identKind == "email" {
		normalizedEmail, valid := normalizeAndValidateEmail(identStr)
		if !valid {
			apperr.StatusMessage(http.StatusBadRequest, "Please enter a valid email address").WriteResponse(w)
			return
		}
		normIdent = normalizedEmail
	}

	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "resend_verify:acct", normIdent, 3, 15*time.Minute) {
		return
	}

	ackMsg := "If an unverified account matches that address, a new activation email has been sent."
	if st != nil && st.DB != nil {
		ctx := r.Context()
		var existing *user.UserDoc
		var lookupErr *apperr.AppError

		switch identKind {
		case "email":
			existing, lookupErr = user.FindByEmailCaseInsensitive(ctx, st.DB, normIdent)
		case "username":
			existing, lookupErr = user.FindByUsernameCaseInsensitive(ctx, st.DB, identStr)
		default:
			if strings.Contains(identStr, "@") {
				existing, lookupErr = user.FindByEmailCaseInsensitive(ctx, st.DB, normIdent)
				if lookupErr == nil && existing == nil {
					existing, lookupErr = user.FindByUsernameCaseInsensitive(ctx, st.DB, identStr)
				}
			} else {
				existing, lookupErr = user.FindByUsernameCaseInsensitive(ctx, st.DB, identStr)
			}
		}

		if lookupErr != nil {
			slog.Error("Resend verification lookup failed", "error", lookupErr)
			apperr.Internal("Unable to process verification request").WriteResponse(w)
			return
		}
		if existing != nil && !existing.EmailVerified {
			if _, sendErr := issueAndSendActivationEmail(ctx, st, existing, resolveRequestLocale(body, r)); sendErr != nil {
				sendErr.WriteResponse(w)
				return
			}
		}
	}

	apperr.WriteExpressJSON(w, http.StatusOK, resendVerificationResponse{
		Message: ackMsg,
		Sent:    true,
	})
}
