package redisclient

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

func TestBuildOptionsSchemesAndDefaults(t *testing.T) {
	opts, err := BuildOptions("  valkey://default:pw@valkey:6379/2  ")
	if err != nil {
		t.Fatalf("BuildOptions(valkey) failed: %v", err)
	}
	if opts.Addr != "valkey:6379" || opts.Username != "default" || opts.Password != "pw" || opts.DB != 2 {
		t.Fatalf("unexpected parsed connection fields: %+v", opts)
	}
	if opts.TLSConfig != nil {
		t.Fatalf("expected nil TLSConfig for non-TLS valkey://, got %+v", opts.TLSConfig)
	}
	if opts.ClientName != defaultClientName {
		t.Fatalf("ClientName = %q, want %q", opts.ClientName, defaultClientName)
	}
	if opts.PoolSize != defaultPoolSize || opts.MinIdleConns != defaultMinIdleConns || opts.MaxRetries != defaultMaxRetries {
		t.Fatalf("unexpected pool/retry defaults: PoolSize=%d MinIdleConns=%d MaxRetries=%d", opts.PoolSize, opts.MinIdleConns, opts.MaxRetries)
	}
	if opts.DialTimeout != defaultDialTimeout || opts.ReadTimeout != defaultReadTimeout || opts.WriteTimeout != defaultWriteTimeout || opts.PoolTimeout != defaultPoolTimeout {
		t.Fatalf("unexpected timeout defaults: Dial=%v Read=%v Write=%v Pool=%v", opts.DialTimeout, opts.ReadTimeout, opts.WriteTimeout, opts.PoolTimeout)
	}
	if opts.MaintNotificationsConfig == nil || opts.MaintNotificationsConfig.Mode != maintnotifications.ModeDisabled {
		t.Fatalf("expected MaintNotificationsConfig ModeDisabled, got %+v", opts.MaintNotificationsConfig)
	}

	plainOpts, err := BuildOptions("redis://127.0.0.1:6389/0")
	if err != nil {
		t.Fatalf("BuildOptions(redis) failed: %v", err)
	}
	if plainOpts.Addr != "127.0.0.1:6389" || plainOpts.TLSConfig != nil || plainOpts.ClientName != defaultClientName {
		t.Fatalf("unexpected plain redis options: %+v", plainOpts)
	}

	for _, tlsURL := range []string{
		"rediss://default:secret@tls.example.com:6380/0",
		"valkeys://default:secret@tls.example.com:6380/1",
	} {
		tlsOpts, tlsErr := BuildOptions(tlsURL)
		if tlsErr != nil {
			t.Fatalf("BuildOptions(%q) failed: %v", tlsURL, tlsErr)
		}
		if tlsOpts.TLSConfig == nil {
			t.Fatalf("expected non-nil TLSConfig for %q", tlsURL)
		}
		if tlsOpts.ClientName != defaultClientName {
			t.Fatalf("ClientName for %q = %q, want %q", tlsURL, tlsOpts.ClientName, defaultClientName)
		}
	}
}

func TestBuildOptionsRejectsInvalidWithoutLeakingSecret(t *testing.T) {
	for _, bad := range []string{
		"",
		"http://user:topsecret@host:6379",
		"redis://:topsecret@",
	} {
		opts, err := BuildOptions(bad)
		if err == nil {
			t.Fatalf("expected BuildOptions(%q) to fail, got %+v", bad, opts)
		}
		if strings.Contains(err.Error(), "topsecret") {
			t.Fatalf("error leaked secret for %q: %v", bad, err)
		}
	}
}

func TestClientRedactionNilSafetyAndPingError(t *testing.T) {
	var nilClient *Client
	if nilClient.String() != "<nil>" || nilClient.GoString() != "<nil>" || nilClient.LogValue().String() != "<nil>" {
		t.Fatalf("unexpected nil client formatting: %q %q %q", nilClient.String(), nilClient.GoString(), nilClient.LogValue().String())
	}
	if nilClient.Host() != "" || nilClient.Raw() != nil {
		t.Fatalf("expected empty Host/nil Raw on nil client")
	}
	if err := nilClient.Close(); err != nil {
		t.Fatalf("nilClient.Close() returned %v", err)
	}
	if err := nilClient.Ping(context.Background()); err == nil {
		t.Fatal("expected nilClient.Ping() to return an error")
	}

	c, err := New(config.RedisConfig{URL: "redis://default:ultra-secret-pw@127.0.0.1:1/0"})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	defer func() {
		if closeErr := c.Close(); closeErr != nil {
			t.Fatalf("Close() failed: %v", closeErr)
		}
	}()

	if c.Host() != "127.0.0.1:1" {
		t.Fatalf("Host() = %q, want 127.0.0.1:1", c.Host())
	}
	if c.Raw() == nil {
		t.Fatal("expected non-nil Raw() client")
	}

	for _, formatted := range []string{fmt.Sprintf("%s", c), fmt.Sprintf("%v", c), fmt.Sprintf("%#v", c), c.LogValue().String()} {
		if !strings.Contains(formatted, "[REDACTED]") || !strings.Contains(formatted, "127.0.0.1:1") {
			t.Fatalf("unexpected formatted client: %q", formatted)
		}
		if strings.Contains(formatted, "ultra-secret-pw") {
			t.Fatalf("formatted client leaked password: %q", formatted)
		}
	}

	pingCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if pingErr := c.Ping(pingCtx); pingErr == nil {
		t.Fatal("expected Ping to unreachable address to return an error")
	}
}
