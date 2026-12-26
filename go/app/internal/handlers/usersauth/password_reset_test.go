package usersauth

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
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
