package mailer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

func TestClientSendSuccessAndHeaders(t *testing.T) {
	var gotAuth string
	var gotIdempotency string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/emails" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		gotIdempotency = r.Header.Get("Idempotency-Key")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"re_msg_12345"}`))
	}))
	defer srv.Close()

	client := NewClientWithHTTPClient(config.ResendConfig{
		APIKey:  "re_test_secret_key",
		From:    "Code & Cafe <no-reply@codeandcafe.com>",
		ReplyTo: "hello@codeandcafe.com",
		BaseURL: srv.URL,
	}, srv.Client())

	if !client.Enabled() {
		t.Fatal("expected mailer client to be enabled")
	}

	res, err := client.Send(context.Background(), EmailMessage{
		To:             []string{"user@example.com"},
		Subject:        "Test Subject",
		HTML:           "<p>Hello</p>",
		Text:           "Hello",
		IdempotencyKey: "reset-123",
		Tags:           []EmailTag{{Name: "category", Value: "password_reset"}},
	})
	if err != nil {
		t.Fatalf("Send returned error: %v", err)
	}
	if res == nil || res.ID != "re_msg_12345" {
		t.Fatalf("unexpected SendResult: %+v", res)
	}
	if gotAuth != "Bearer re_test_secret_key" {
		t.Errorf("expected Bearer auth header, got %q", gotAuth)
	}
	if gotIdempotency != "reset-123" {
		t.Errorf("expected Idempotency-Key reset-123, got %q", gotIdempotency)
	}
	if gotBody["from"] != "Code & Cafe <no-reply@codeandcafe.com>" {
		t.Errorf("unexpected from: %v", gotBody["from"])
	}
	if gotBody["reply_to"] != "hello@codeandcafe.com" {
		t.Errorf("unexpected reply_to: %v", gotBody["reply_to"])
	}
}

func TestClientSendErrorDoesNotLeakAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"statusCode":422,"name":"validation_error","message":"Domain not verified"}`))
	}))
	defer srv.Close()

	secret := "re_super_secret_should_not_leak"
	client := NewClientWithHTTPClient(config.ResendConfig{
		APIKey:  secret,
		From:    "Code & Cafe <no-reply@codeandcafe.com>",
		BaseURL: srv.URL,
	}, srv.Client())

	_, err := client.Send(context.Background(), EmailMessage{
		To:      []string{"user@example.com"},
		Subject: "Test",
		Text:    "Body",
	})
	if err == nil {
		t.Fatal("expected error for 422 response")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked API key: %v", err)
	}
	if !strings.Contains(err.Error(), "Domain not verified") {
		t.Fatalf("expected resend message in error, got: %v", err)
	}
}

func TestNilClientDisabledAndErrNotConfigured(t *testing.T) {
	var client *Client
	if client.Enabled() {
		t.Fatal("nil client must not be enabled")
	}
	if _, err := client.Send(context.Background(), EmailMessage{
		To:      []string{"a@b.com"},
		Subject: "Hi",
		Text:    "Body",
	}); err != ErrNotConfigured {
		t.Fatalf("expected ErrNotConfigured, got %v", err)
	}
}

func TestTemplatesEscapeHTMLAndLocalize(t *testing.T) {
	for _, loc := range []string{"vi", "en", "ja"} {
		subj, htmlBody, textBody := BuildPasswordResetEmail(loc, `<script>alert(1)</script>`, "https://codeandcafe.com/reset-password?token=abc", 30)
		if subj == "" || htmlBody == "" || textBody == "" {
			t.Fatalf("empty template output for locale %s", loc)
		}
		if strings.Contains(htmlBody, "<script>") {
			t.Fatalf("HTML template did not escape displayName for locale %s", loc)
		}
		if !strings.Contains(htmlBody, "https://codeandcafe.com/reset-password?token=abc") {
			t.Fatalf("reset URL missing in html for locale %s", loc)
		}
		if strings.Contains(htmlBody, "\u2014") || strings.Contains(htmlBody, "\u2013") ||
			strings.Contains(textBody, "\u2014") || strings.Contains(textBody, "\u2013") {
			t.Fatalf("em/en dash found in template for locale %s", loc)
		}
	}

	wSubj, wHTML, wText := BuildWelcomeEmail("vi", "Hieu", "minhhieudn98", "https://codeandcafe.com")
	if wSubj == "" || !strings.Contains(wHTML, "https://codeandcafe.com/minhhieudn98") || !strings.Contains(wText, "minhhieudn98") {
		t.Fatalf("unexpected welcome template: %q", wSubj)
	}

	cSubj, cHTML, cText := BuildPasswordChangedEmail("en", "Hieu", "https://codeandcafe.com/login")
	if cSubj == "" || !strings.Contains(cHTML, "https://codeandcafe.com/login") || !strings.Contains(cText, "https://codeandcafe.com/login") {
		t.Fatalf("unexpected password-changed template: %q", cSubj)
	}

	for _, loc := range []string{"vi", "en", "ja"} {
		aSubj, aHTML, aText := BuildAccountActivationEmail(loc, `<img src=x onerror=alert(1)>`, "https://codeandcafe.com/verify-email?token=tok123", 24)
		if aSubj == "" || aHTML == "" || aText == "" {
			t.Fatalf("empty activation template output for locale %s", loc)
		}
		if strings.Contains(aHTML, "<img src=x") {
			t.Fatalf("activation HTML did not escape displayName for locale %s", loc)
		}
		if !strings.Contains(aHTML, "https://codeandcafe.com/verify-email?token=tok123") {
			t.Fatalf("activation URL missing in HTML for locale %s", loc)
		}
		if !strings.Contains(aText, "https://codeandcafe.com/verify-email?token=tok123") {
			t.Fatalf("activation URL missing in text for locale %s", loc)
		}
		if !strings.Contains(aHTML, "24") || !strings.Contains(aText, "24") {
			t.Fatalf("24-hour expiry note missing for locale %s", loc)
		}
		if strings.ContainsAny(aSubj+aHTML+aText, "\u2014\u2013") {
			t.Fatalf("em/en dash found in activation template for locale %s", loc)
		}
	}

	// Default expiry hours fallback when <= 0 and blank displayName fallback.
	fbSubj, fbHTML, fbText := BuildAccountActivationEmail("en", "   ", "https://codeandcafe.com/verify-email?token=fb", 0)
	if fbSubj == "" || !strings.Contains(fbHTML, "24") || !strings.Contains(fbText, "24") {
		t.Fatalf("activation fallback template failed: subj=%q", fbSubj)
	}
}
