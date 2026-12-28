package usersauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/mailer"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

const (
	passwordResetTTL        = 30 * time.Minute
	passwordResetTTLMinutes = 30
	minPasswordLength       = 6
	maxPasswordLength       = 128
)

type forgotPasswordResponse struct {
	Message string `json:"message"`
	Sent    bool   `json:"sent"`
}

func resolveAppBaseURL(st *state.AppState) string {
	if st != nil && st.Config != nil {
		trimmed := strings.TrimRight(strings.TrimSpace(st.Config.AppURL), "/")
		if trimmed != "" && trimmed != "undefined" {
			return trimmed
		}
	}
	return "https://codeandcafe.com"
}

func resolveRequestLocale(body map[string]any, r *http.Request) string {
	if body != nil {
		if raw, ok := body["locale"]; ok {
			if s, okStr := raw.(string); okStr && strings.TrimSpace(s) != "" {
				return mailer.NormalizeLocale(s)
			}
		}
	}
	if r != nil {
		if accept := strings.TrimSpace(r.Header.Get("Accept-Language")); accept != "" {
			return mailer.NormalizeLocale(accept)
		}
	}
	return "vi"
}

func generateResetToken() (rawToken string, tokenHash string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	rawToken = base64.RawURLEncoding.EncodeToString(buf)
	tokenHash = hashResetToken(rawToken)
	return rawToken, tokenHash, nil
}

func hashResetToken(rawToken string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawToken)))
	return hex.EncodeToString(sum[:])
}

func sendWelcomeEmailAsync(st *state.AppState, locale, recipientEmail, displayName, username string) {
	if st == nil || st.Mailer == nil || !st.Mailer.Enabled() {
		return
	}
	email := strings.TrimSpace(recipientEmail)
	if email == "" {
		return
	}
	appURL := resolveAppBaseURL(st)
	subject, htmlBody, textBody := mailer.BuildWelcomeEmail(locale, displayName, username, appURL)
	mc := st.Mailer
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := mc.Send(ctx, mailer.EmailMessage{
			To:      []string{email},
			Subject: subject,
			HTML:    htmlBody,
			Text:    textBody,
			Tags:    []mailer.EmailTag{{Name: "category", Value: "welcome"}},
		}); err != nil {
			slog.Warn("Failed to send welcome email via Resend", "error", err)
		}
	}()
}

// POST /api/users/forgot-password and POST /api/auth/forgot-password
func forgotPassword(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "forgot:ip", redisclient.ClientIP(r), 10, 15*time.Minute) {
		return
	}

	body, appErr := decodeJSONObject(r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	rawEmail, hasEmail := body["email"]
	if !isJSTruthy(rawEmail, hasEmail) {
		apperr.StatusMessage(http.StatusBadRequest, "Email is required").WriteResponse(w)
		return
	}
	emailStr, appErr := valueToMongooseString(rawEmail, hasEmail, "email")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	normalizedEmail, validEmail := normalizeAndValidateEmail(emailStr)
	if !validEmail {
		apperr.StatusMessage(http.StatusBadRequest, "Please enter a valid email address").WriteResponse(w)
		return
	}

	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "forgot:email", normalizedEmail, 5, 15*time.Minute) {
		return
	}

	locale := resolveRequestLocale(body, r)
	ackMsg := "If an account with that email exists, a password reset link has been sent."

	if st != nil && st.DB != nil {
		existing, lookupErr := user.FindByEmailCaseInsensitive(r.Context(), st.DB, normalizedEmail)
		if lookupErr != nil {
			slog.Error("Forgot password email lookup failed", "error", lookupErr)
			apperr.Internal("Unable to process password reset request").WriteResponse(w)
			return
		}
		if existing != nil {
			// Guard against bypassing mandatory email activation via password reset:
			// resend an activation email instead of issuing a password reset token.
			if !existing.EmailVerified {
				if _, sendErr := issueAndSendActivationEmail(r.Context(), st, existing, locale); sendErr != nil {
					sendErr.WriteResponse(w)
					return
				}
				apperr.WriteExpressJSON(w, http.StatusOK, forgotPasswordResponse{
					Message: ackMsg,
					Sent:    true,
				})
				return
			}

			rawToken, tokenHash, genErr := generateResetToken()
			if genErr != nil {
				apperr.Internal("Failed to generate password reset token").WriteResponse(w)
				return
			}
			expiresAt := time.Now().UTC().Add(passwordResetTTL)
			if saveErr := user.CreatePasswordResetToken(r.Context(), st.DB, existing.ID, tokenHash, expiresAt); saveErr != nil {
				slog.Error("Failed to persist password reset token", "error", saveErr)
				saveErr.WriteResponse(w)
				return
			}

			if st.Mailer != nil && st.Mailer.Enabled() {
				resetURL := resolveAppBaseURL(st) + "/reset-password?token=" + url.QueryEscape(rawToken)
				displayName := strings.TrimSpace(existing.FullName)
				if displayName == "" {
					displayName = existing.Username
				}
				subject, htmlBody, textBody := mailer.BuildPasswordResetEmail(locale, displayName, resetURL, passwordResetTTLMinutes)
				sendCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
				_, sendErr := st.Mailer.Send(sendCtx, mailer.EmailMessage{
					To:             []string{existing.Email},
					Subject:        subject,
					HTML:           htmlBody,
					Text:           textBody,
					IdempotencyKey: "pwreset-" + tokenHash[:24],
					Tags:           []mailer.EmailTag{{Name: "category", Value: "password_reset"}},
				})
				cancel()
				if sendErr != nil {
					slog.Error("Failed to send password reset email via Resend", "userId", existing.ID.String(), "error", sendErr)
					apperr.StatusMessage(http.StatusBadGateway, "Unable to deliver password reset email right now. Please try again shortly.").WriteResponse(w)
					return
				}
			} else {
				slog.Warn("Password reset requested but RESEND_API_KEY is not configured; email delivery skipped", "userId", existing.ID.String())
			}
		}
	}

	apperr.WriteExpressJSON(w, http.StatusOK, forgotPasswordResponse{
		Message: ackMsg,
		Sent:    true,
	})
}

// POST /api/users/reset-password and POST /api/auth/reset-password
func resetPassword(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if st != nil && !redisclient.EnforceRateLimit(w, r, st.Redis, "reset:ip", redisclient.ClientIP(r), 15, 15*time.Minute) {
		return
	}

	body, appErr := decodeJSONObject(r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	rawToken, hasToken := body["token"]
	rawPassword, hasPassword := body["password"]
	if !isJSTruthy(rawToken, hasToken) || !isJSTruthy(rawPassword, hasPassword) {
		apperr.StatusMessage(http.StatusBadRequest, "Reset token and new password are required").WriteResponse(w)
		return
	}
	tokenStr, appErr := valueToMongooseString(rawToken, hasToken, "token")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	tokenStr = strings.TrimSpace(tokenStr)
	if len(tokenStr) < 16 {
		apperr.StatusMessage(http.StatusBadRequest, "Reset link is invalid or has expired").WriteResponse(w)
		return
	}

	password, appErr := valueToBcryptString(rawPassword, hasPassword)
	if appErr != nil {
		appErr.WriteResponse(w)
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
	if rawConfirm, hasConfirm := body["confirmPassword"]; hasConfirm && rawConfirm != nil {
		confirmPassword, confirmErr := valueToBcryptString(rawConfirm, true)
		if confirmErr != nil {
			confirmErr.WriteResponse(w)
			return
		}
		if confirmPassword != password {
			apperr.StatusMessage(http.StatusBadRequest, "Passwords do not match").WriteResponse(w)
			return
		}
	}

	if st == nil || st.DB == nil {
		apperr.Internal("Database is not initialized").WriteResponse(w)
		return
	}

	tokenHash := hashResetToken(tokenStr)
	userID, consumeErr := user.ConsumePasswordResetToken(r.Context(), st.DB, tokenHash, time.Now().UTC())
	if consumeErr != nil {
		consumeErr.WriteResponse(w)
		return
	}
	if userID == uuid.Nil {
		apperr.StatusMessage(http.StatusBadRequest, "Reset link is invalid or has expired").WriteResponse(w)
		return
	}

	hashedPassword, hashErr := middleware.HashPassword(password)
	if hashErr != nil {
		hashErr.WriteResponse(w)
		return
	}
	if updateErr := user.UpdatePassword(r.Context(), st.DB, userID, hashedPassword); updateErr != nil {
		updateErr.WriteResponse(w)
		return
	}

	locale := resolveRequestLocale(body, r)
	if st.Mailer != nil && st.Mailer.Enabled() {
		updatedUser, findErr := user.FindByID(r.Context(), st.DB, userID)
		if findErr == nil && updatedUser != nil && strings.TrimSpace(updatedUser.Email) != "" {
			displayName := strings.TrimSpace(updatedUser.FullName)
			if displayName == "" {
				displayName = updatedUser.Username
			}
			loginURL := resolveAppBaseURL(st) + "/login"
			subject, htmlBody, textBody := mailer.BuildPasswordChangedEmail(locale, displayName, loginURL)
			mc := st.Mailer
			recipient := updatedUser.Email
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if _, err := mc.Send(ctx, mailer.EmailMessage{
					To:      []string{recipient},
					Subject: subject,
					HTML:    htmlBody,
					Text:    textBody,
					Tags:    []mailer.EmailTag{{Name: "category", Value: "password_changed"}},
				}); err != nil {
					slog.Warn("Failed to send password changed confirmation email via Resend", "error", err)
				}
			}()
		}
	}

	apperr.WriteExpressJSON(w, http.StatusOK, messageResponse{
		Message: "Password updated successfully",
	})
}
