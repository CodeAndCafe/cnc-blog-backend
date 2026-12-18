package state

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

func TestDeriveCookieKeyAndOIDCClient(t *testing.T) {
	signer := DeriveCookieKey("default-session-secret")
	if signer == nil || len(signer.SigningKey()) != 32 {
		t.Fatal("expected valid CookieSigner")
	}
	client := BuildOIDCHTTPClient()
	if client == nil || client.Timeout != 15*time.Second || client.CheckRedirect == nil {
		t.Fatalf("unexpected OIDC client: %+v", client)
	}
	InitLogging()
}

func TestBuildStateFailsFastOnUnreachablePostgres(t *testing.T) {
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1",
		AccessTokenSecret: "test-secret",
		SessionSecret:     "test-session",
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         t.TempDir(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := BuildStateWithConfig(ctx, cfg)
	if err == nil || !strings.Contains(err.Error(), "failed to connect to PostgreSQL") {
		t.Fatalf("expected PostgreSQL error, got %v", err)
	}
}

func TestAppStateCloseHandlesNilAndRedisClient(t *testing.T) {
	var nilState *AppState
	nilState.Close()

	rc, err := redisclient.New(config.RedisConfig{URL: "redis://127.0.0.1:6389/0"})
	if err != nil {
		t.Fatalf("redisclient.New failed: %v", err)
	}
	st := &AppState{Redis: rc}
	st.Close()
	st.Close()
}
