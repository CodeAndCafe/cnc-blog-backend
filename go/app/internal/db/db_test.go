package db

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

func TestCreateLazyPoolValidatesURIsAndConfig(t *testing.T) {
	ctx := context.Background()
	p1, err := CreateLazyPool(ctx, "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog")
	if err != nil {
		t.Fatalf("valid uri failed: %v", err)
	}
	p1.Close()

	p2, err := CreateLazyPool(ctx, "postgresql://postgres:postgres@localhost:5432/test?connect_timeout=2")
	if err != nil {
		t.Fatalf("valid postgresql uri failed: %v", err)
	}
	if p2.Config().ConnConfig.ConnectTimeout != 2*time.Second {
		t.Fatalf("connect timeout = %v, want 2s", p2.Config().ConnConfig.ConnectTimeout)
	}
	p2.Close()

	if _, err := CreateLazyPool(ctx, "not-a-valid-postgres-uri://[::1"); err == nil {
		t.Fatal("expected invalid uri error")
	}
	if _, err := CreateLazyPool(ctx, "postgres://user@127.0.0.1:notaport/db"); err == nil {
		t.Fatal("expected invalid port error")
	}

	cfg, err := BuildPoolConfig("postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog")
	if err != nil {
		t.Fatalf("BuildPoolConfig: %v", err)
	}
	if cfg.MaxConns != PoolMaxSize {
		t.Fatalf("MaxConns = %d, want %d", cfg.MaxConns, PoolMaxSize)
	}
	if cfg.ConnConfig.ConnectTimeout != DefaultConnectTimeout {
		t.Fatalf("ConnectTimeout = %v, want %v", cfg.ConnConfig.ConnectTimeout, DefaultConnectTimeout)
	}
	if cfg.BeforeAcquire == nil {
		t.Fatal("expected BeforeAcquire verified ping hook")
	}

	// Ensure SchemaSQL has no em/en dashes and includes all 14 tables.
	if strings.ContainsAny(SchemaSQL, "—–") {
		t.Fatal("SchemaSQL contains em/en dash")
	}
	for _, tbl := range []string{
		"users", "posts", "blogs", "cvs", "interviews", "comments", "notifications",
		"chat_conversations", "chat_members", "chat_messages", "chat_calls",
		"chat_call_participants", "chat_attachments", "chat_message_reactions",
	} {
		if !strings.Contains(SchemaSQL, "CREATE TABLE IF NOT EXISTS "+tbl) {
			t.Errorf("missing table %s in SchemaSQL", tbl)
		}
	}
}

func TestConnectDBFailsFastOnUnreachableURI(t *testing.T) {
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1",
		AccessTokenSecret: "test",
		SessionSecret:     "test",
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "http://localhost:3000",
		ImagesDir:         t.TempDir(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := ConnectDB(ctx, cfg); err == nil {
		t.Fatal("expected unreachable DB to fail")
	}
}
