package config

import (
	"fmt"
	"strings"
	"testing"
)

func mapLookup(m map[string]string) LookupFunc {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok && v != ""
	}
}

func baseProdEnv() map[string]string {
	return map[string]string{
		"NODE_ENV":            "production",
		"PORT":                "3001",
		"HOST_NAME":           "0.0.0.0",
		"DATABASE_URL":        "postgres://postgres:pw@db:5432/postgres",
		"ACCESS_TOKEN_SECRET": "prod-jwt-secret",
		"SESSION_SECRET":      "prod-session-secret",
		"CORS_ORIGIN":         "https://codeandcafe.com",
		"APP_URL":             "https://codeandcafe.com",
		"BACKEND_URL":         "https://api.codeandcafe.com",
		"IMAGES_DIR":          "/app/data/images",
	}
}

func cloneMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func TestDefaultsFromEmptyEnv(t *testing.T) {
	cfg := FromEnvWithLookup(mapLookup(map[string]string{}))
	if cfg.Port != 3001 || cfg.HostName != "0.0.0.0" || cfg.SessionSecret != "default-session-secret" ||
		cfg.CorsOrigin != "http://localhost:3000" || cfg.AppURL != "undefined" || cfg.ImagesDir != "src/images" ||
		cfg.DatabaseURL != "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.StickerBaseURL() != "https://s3.codeandcafe.com/cnc-blog" {
		t.Fatalf("unexpected sticker base: %s", cfg.StickerBaseURL())
	}
}

func TestProductionValidationRejectsMissingAndPartialRauthy(t *testing.T) {
	err := ValidateProductionLookup(mapLookup(map[string]string{"NODE_ENV": "production"}))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, k := range []string{"PORT", "DATABASE_URL", "ACCESS_TOKEN_SECRET", "CORS_ORIGIN", "IMAGES_DIR"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("expected %s in %q", k, err.Error())
		}
	}

	partial := baseProdEnv()
	partial["RAUTHY_ISSUER"] = "https://sso.codeandcafe.com/auth/v1/"
	err = ValidateProductionLookup(mapLookup(partial))
	if err == nil {
		t.Fatal("expected partial rauthy error")
	}
	for _, k := range []string{"RAUTHY_CLIENT_ID", "RAUTHY_CLIENT_SECRET", "RAUTHY_CALLBACK_URL"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("expected %s in %q", k, err.Error())
		}
	}

	complete := cloneMap(partial)
	complete["RAUTHY_CLIENT_ID"] = "cnc-blog"
	complete["RAUTHY_CLIENT_SECRET"] = "rauthy-secret"
	complete["RAUTHY_CALLBACK_URL"] = "https://api.codeandcafe.com/auth/rauthy/callback"
	if err := ValidateProductionLookup(mapLookup(complete)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cfg := FromEnvWithLookup(mapLookup(complete))
	if cfg.Rauthy == nil || cfg.Rauthy.IssuerBase != "https://sso.codeandcafe.com/auth/v1" ||
		cfg.Rauthy.RawIssuer != "https://sso.codeandcafe.com/auth/v1/" ||
		cfg.Rauthy.TokenURL != "https://sso.codeandcafe.com/auth/v1/oidc/token" {
		t.Fatalf("unexpected rauthy cfg: %v", cfg.Rauthy)
	}
}

func TestStringRedactsSecrets(t *testing.T) {
	be := "https://api.example.com"
	cb := "https://api.example.com/auth/rauthy/callback"
	cfg := AppConfig{
		Port:              3001,
		HostName:          "0.0.0.0",
		DatabaseURL:       "postgres://admin:supersecretpw@db.example.com:5432/prod",
		AccessTokenSecret: "jwt-top-secret-value",
		SessionSecret:     "session-top-secret-value",
		IsProduction:      true,
		CorsOrigin:        "https://blog.example.com",
		BackendURL:        &be,
		AppURL:            "https://blog.example.com",
		ImagesDir:         "src/images",
		Rauthy: &RauthyConfig{
			ClientID:     "cnc-blog",
			ClientSecret: "oidc-client-super-secret",
			CallbackURL:  &cb,
		},
		LiveKit: &LiveKitConfig{
			URL:       "wss://livekit.example.com",
			APIKey:    "APILIVEKITKEY",
			APISecret: "livekit-super-secret-value",
		},
		S3: &S3Config{
			Endpoint:        "https://s3.example.com",
			PublicURL:       "https://s3.example.com/cnc-blog",
			Bucket:          "cnc-blog",
			ChatBucket:      "cnc-blog-chat",
			Region:          "us-east-1",
			AccessKeyID:     "S3ACCESSKEY01",
			SecretAccessKey: "s3-super-secret-value",
		},
	}
	for _, formatted := range []string{fmt.Sprintf("%s", cfg), fmt.Sprintf("%v", cfg), fmt.Sprintf("%#v", cfg)} {
		if !strings.Contains(formatted, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in %s", formatted)
		}
		for _, secret := range []string{
			"supersecretpw", "jwt-top-secret-value", "session-top-secret-value",
			"oidc-client-super-secret", "livekit-super-secret-value", "s3-super-secret-value",
		} {
			if strings.Contains(formatted, secret) {
				t.Fatalf("leaked secret %s in %s", secret, formatted)
			}
		}
		for _, pub := range []string{"cnc-blog", "cnc-blog-chat", "S3ACCESSKEY01", "wss://livekit.example.com", "APILIVEKITKEY"} {
			if !strings.Contains(formatted, pub) {
				t.Fatalf("missing public field %s in %s", pub, formatted)
			}
		}
	}
}

func TestLiveKitAndS3ValidationAndParsing(t *testing.T) {
	base := baseProdEnv()
	if err := ValidateProductionLookup(mapLookup(base)); err != nil {
		t.Fatalf("base should pass: %v", err)
	}

	partialLK := cloneMap(base)
	partialLK["LIVEKIT_URL"] = "wss://livekit.codeandcafe.com/"
	if err := ValidateProductionLookup(mapLookup(partialLK)); err == nil || !strings.Contains(err.Error(), "LIVEKIT_API_KEY") {
		t.Fatalf("expected partial livekit err, got %v", err)
	}

	badLK := cloneMap(partialLK)
	badLK["LIVEKIT_URL"] = "https://livekit.codeandcafe.com"
	badLK["LIVEKIT_API_KEY"] = "k"
	badLK["LIVEKIT_API_SECRET"] = "s"
	if err := ValidateProductionLookup(mapLookup(badLK)); err == nil || !strings.Contains(err.Error(), "ws://") {
		t.Fatalf("expected bad scheme err, got %v", err)
	}

	if got, ok := NormalizeLiveKitURL("  wss://livekit.codeandcafe.com///  "); !ok || got != "wss://livekit.codeandcafe.com" {
		t.Fatalf("NormalizeLiveKitURL = (%q, %v)", got, ok)
	}
	if _, ok := NormalizeLiveKitURL("ws://"); ok {
		t.Fatal("expected ws:// to fail")
	}

	completeS3 := cloneMap(base)
	completeS3["S3_ENDPOINT"] = "  https://s3.codeandcafe.com///  "
	completeS3["S3_PUBLIC_URL"] = "https://s3.codeandcafe.com/cnc-blog/"
	completeS3["S3_BUCKET"] = "cnc-blog"
	completeS3["S3_REGION"] = "us-east-1"
	completeS3["S3_ACCESS_KEY_ID"] = "access-key"
	completeS3["S3_SECRET_ACCESS_KEY"] = "secret-key"
	parsed := ParseS3Config(mapLookup(completeS3))
	if parsed == nil || parsed.ChatBucket != "cnc-blog" || parsed.Endpoint != "https://s3.codeandcafe.com" {
		t.Fatalf("unexpected s3: %v", parsed)
	}

	splitS3 := cloneMap(completeS3)
	splitS3["S3_CHAT_BUCKET"] = "  cnc-blog-chat  "
	parsedSplit := ParseS3Config(mapLookup(splitS3))
	if parsedSplit == nil || parsedSplit.ChatBucket != "cnc-blog-chat" {
		t.Fatalf("unexpected split s3: %v", parsedSplit)
	}

	badEp := cloneMap(completeS3)
	badEp["S3_ENDPOINT"] = "ftp://s3.codeandcafe.com"
	if err := ValidateProductionLookup(mapLookup(badEp)); err == nil || !strings.Contains(err.Error(), "S3_ENDPOINT") {
		t.Fatalf("expected S3_ENDPOINT err, got %v", err)
	}
}

func TestFromEnvValidatedMatchesCICDSmokeCheck(t *testing.T) {
	// Run inside an empty temp dir so loadDotenvNonOverriding cannot pick up a repo .env file.
	t.Chdir(t.TempDir())
	t.Setenv("NODE_ENV", "production")
	for _, key := range []string{
		"PORT", "HOST_NAME", "DATABASE_URL", "POSTGRES_URL",
		"ACCESS_TOKEN_SECRET", "SESSION_SECRET", "CORS_ORIGIN",
		"APP_URL", "BACKEND_URL", "IMAGES_DIR",
		"RAUTHY_ISSUER", "RAUTHY_CLIENT_ID", "RAUTHY_CLIENT_SECRET", "RAUTHY_CALLBACK_URL",
		"LIVEKIT_URL", "LIVEKIT_API_KEY", "LIVEKIT_API_SECRET",
		"S3_ENDPOINT", "S3_PUBLIC_URL", "S3_BUCKET", "S3_CHAT_BUCKET",
		"S3_REGION", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY",
	} {
		t.Setenv(key, "")
	}

	cfg, err := FromEnvValidated()
	if err == nil {
		t.Fatalf("expected FromEnvValidated to fail in production with empty env, got %v", cfg)
	}
	// Matches cnc-blog-backend/.github/workflows/ci-cd.yml:96 and rust/app/src/units/util/config.rs:398.
	const wantExact = "NODE_ENV=production requires explicit environment variables (no hidden defaults): " +
		"PORT, HOST_NAME, DATABASE_URL, ACCESS_TOKEN_SECRET, SESSION_SECRET, CORS_ORIGIN, APP_URL, BACKEND_URL, IMAGES_DIR"
	if err.Error() != wantExact {
		t.Fatalf("FromEnvValidated() error = %q, want %q", err.Error(), wantExact)
	}

	// Verify POSTGRES_URL also satisfies DATABASE_URL requirement when all required keys are provided.
	for k, v := range baseProdEnv() {
		if k == "DATABASE_URL" {
			t.Setenv("POSTGRES_URL", v)
			continue
		}
		t.Setenv(k, v)
	}
	if _, err := FromEnvValidated(); err != nil {
		t.Fatalf("expected FromEnvValidated to succeed with POSTGRES_URL, got %v", err)
	}
}
