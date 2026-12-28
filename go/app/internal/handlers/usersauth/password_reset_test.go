package usersauth

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func TestForgotPasswordValidationAndAntiEnumeration(t *testing.T) {
	st := &state.AppState{
		Config: &config.AppConfig{AppURL: "https://codeandcafe.com"},
	}
	mux := Routes(st)

	// Missing email -> 400
	req := httptest.NewRequest(http.MethodPost, "/api/auth/forgot-password", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing email, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Invalid email -> 400
	req = httptest.NewRequest(http.MethodPost, "/api/users/forgot-password", strings.NewReader(`{"email":"not-an-email"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid email, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Valid email without DB -> anti-enumeration 200
	req = httptest.NewRequest(http.MethodPost, "/api/auth/forgot-password", strings.NewReader(`{"email":"nobody@codeandcafe.com","locale":"vi"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid email, got %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"sent":true`) {
		t.Fatalf("expected sent:true in body, got %s", rec.Body.String())
	}
}

func TestResetPasswordValidation(t *testing.T) {
	st := &state.AppState{
		Config: &config.AppConfig{AppURL: "https://codeandcafe.com"},
	}
	mux := Routes(st)

	cases := []struct {
		name string
		body string
		code int
	}{
		{"missing fields", `{}`, http.StatusBadRequest},
		{"short token", `{"token":"abc","password":"password123"}`, http.StatusBadRequest},
		{"short password", `{"token":"0123456789abcdef0123456789abcdef","password":"123"}`, http.StatusBadRequest},
		{"mismatch confirm", `{"token":"0123456789abcdef0123456789abcdef","password":"password123","confirmPassword":"otherpassword"}`, http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/auth/reset-password", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("%s: expected %d, got %d (%s)", tc.name, tc.code, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestGenerateAndHashResetToken(t *testing.T) {
	raw1, hash1, err := generateResetToken()
	if err != nil {
		t.Fatalf("generateResetToken: %v", err)
	}
	raw2, hash2, err := generateResetToken()
	if err != nil {
		t.Fatalf("generateResetToken 2: %v", err)
	}
	if len(raw1) < 32 || len(hash1) != 64 {
		t.Fatalf("unexpected token/hash lengths: %d / %d", len(raw1), len(hash1))
	}
	if raw1 == raw2 || hash1 == hash2 {
		t.Fatal("reset tokens must be unique")
	}
	if hashResetToken(" "+raw1+" ") != hash1 {
		t.Fatal("hashResetToken mismatch")
	}
}

var resetTokenExtractRegex = regexp.MustCompile(`/reset-password\?token=([A-Za-z0-9_%-]+)`)

func TestForgotPasswordBlocksUnverifiedBypassAndWorksForVerifiedUsers(t *testing.T) {
	mockResend := newMockResendServer(t)
	st, pool := openIsolatedAuthState(t, nil, mockResend.client)
	app := Routes(st)
	ctx := context.Background()

	// 1. Register unverified user.
	regRec := postJSON(app, "/api/users", validRegisterPayload("unverified_pw", "unverified.pw@example.com"))
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register failed: %d (%s)", regRec.Code, regRec.Body.String())
	}
	u, appErr := user.FindByEmailCaseInsensitive(ctx, pool, "unverified.pw@example.com")
	if appErr != nil || u == nil {
		t.Fatalf("FindByEmailCaseInsensitive: (%+v, %v)", u, appErr)
	}

	// 2. Request forgot-password for unverified user -> returns generic 200 OK, sends account_activation (NOT password_reset),
	//    and creates ZERO password_reset_tokens rows.
	fpRec := postJSON(app, "/api/auth/forgot-password", map[string]any{
		"email":  "unverified.pw@example.com",
		"locale": "en",
	})
	if fpRec.Code != http.StatusOK || !strings.Contains(fpRec.Body.String(), `"sent":true`) {
		t.Fatalf("forgot-password unverified expected 200 anti-enumeration, got %d (%s)", fpRec.Code, fpRec.Body.String())
	}
	emails := mockResend.emails()
	if len(emails) != 2 || emails[1].Category != "account_activation" {
		t.Fatalf("expected account_activation email on forgot-password for unverified user, got %+v", emails)
	}
	var resetRowCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM password_reset_tokens WHERE user_id = $1`, u.ID).Scan(&resetRowCount); err != nil || resetRowCount != 0 {
		t.Fatalf("expected 0 password_reset_tokens for unverified user, got %d err=%v", resetRowCount, err)
	}

	// 3. Even if a password_reset_tokens row existed for an unverified user, reset-password rejects it.
	rawBypassTok, hashBypassTok, err := generateResetToken()
	if err != nil {
		t.Fatalf("generateResetToken: %v", err)
	}
	if saveErr := user.CreatePasswordResetToken(ctx, pool, u.ID, hashBypassTok, time.Now().UTC().Add(30*time.Minute)); saveErr != nil {
		t.Fatalf("CreatePasswordResetToken: %v", saveErr)
	}
	rpBlocked := postJSON(app, "/api/auth/reset-password", map[string]any{
		"token":           rawBypassTok,
		"password":        "BypassPass123!",
		"confirmPassword": "BypassPass123!",
	})
	if rpBlocked.Code != http.StatusBadRequest {
		t.Fatalf("reset-password for unverified user must fail with 400, got %d (%s)", rpBlocked.Code, rpBlocked.Body.String())
	}

	// 4. Activate the account using the activation link sent by forgot-password, then forgot-password -> reset-password works!
	actToken := extractActivationTokenFromEmail(t, emails[1])
	vRec := postJSON(app, "/api/auth/verify-email", map[string]any{"token": actToken})
	if vRec.Code != http.StatusOK {
		t.Fatalf("verify-email failed: %d (%s)", vRec.Code, vRec.Body.String())
	}
	_ = mockResend.waitForCount(t, 3) // wait for async welcome email

	fpVerified := postJSON(app, "/api/auth/forgot-password", map[string]any{
		"email":  "unverified.pw@example.com",
		"locale": "en",
	})
	if fpVerified.Code != http.StatusOK {
		t.Fatalf("forgot-password verified failed: %d (%s)", fpVerified.Code, fpVerified.Body.String())
	}
	emails = mockResend.emails()
	last := emails[len(emails)-1]
	if last.Category != "password_reset" {
		t.Fatalf("expected password_reset email for verified user, got %+v", last)
	}
	m := resetTokenExtractRegex.FindStringSubmatch(last.Text)
	if len(m) < 2 {
		t.Fatalf("missing reset token in email text: %q", last.Text)
	}
	resetTok, _ := url.QueryUnescape(m[1])

	rpOK := postJSON(app, "/api/auth/reset-password", map[string]any{
		"token":           resetTok,
		"password":        "NewVerifiedPass123!",
		"confirmPassword": "NewVerifiedPass123!",
	})
	if rpOK.Code != http.StatusOK {
		t.Fatalf("reset-password verified failed: %d (%s)", rpOK.Code, rpOK.Body.String())
	}

	// Login with new password succeeds.
	loginOK := postJSON(app, "/api/users/login", map[string]any{
		"username": "unverified_pw",
		"password": "NewVerifiedPass123!",
	})
	if loginOK.Code != http.StatusOK {
		t.Fatalf("login with reset password failed: %d (%s)", loginOK.Code, loginOK.Body.String())
	}
}
