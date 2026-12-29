package redisclient

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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

	// Cache circuit breaker opens after 3 transport failures so subsequent reads fail fast without waiting.
	for i := 0; i < cacheCircuitFailureThreshold; i++ {
		if _, ok := GetBytesFast(context.Background(), c, "k-fail"); ok {
			t.Fatal("expected GetBytesFast miss on unreachable Redis")
		}
	}
	tFast := time.Now()
	if _, ok := GetBytesFast(context.Background(), c, "k-circuit-open"); ok {
		t.Fatal("expected GetBytesFast fail-fast when circuit open")
	}
	if elapsed := time.Since(tFast); elapsed > 50*time.Millisecond {
		t.Fatalf("expected circuit-open GetBytesFast to return immediately, took %v", elapsed)
	}
	// Cache circuit breaker also protects Exists so auth fallback fails fast on Valkey outage.
	tExists := time.Now()
	if Exists(context.Background(), c, KeyJWTRevoked("jti-circuit-open")) {
		t.Fatal("expected Exists fail-open false when circuit open")
	}
	if elapsed := time.Since(tExists); elapsed > 50*time.Millisecond {
		t.Fatalf("expected circuit-open Exists to return immediately, took %v", elapsed)
	}
	// Pipelined batch helpers fail open cleanly when circuit is open.
	SetUint64Batch(context.Background(), c, map[string]uint64{"k1": 1}, TTLUnread)
	SetJSONBatch(context.Background(), c, map[string]any{"k2": map[string]int{"a": 1}}, TTLUserProfile)
}

func TestKeyBuildersClientIPAndNilFailOpen(t *testing.T) {
	k1 := KeyPostsList(3, "page=1&limit=10")
	k2 := KeyPostsList(3, "page=2&limit=10")
	if k1 == k2 || !strings.HasPrefix(k1, "cnc:v1:posts:v3:list:") {
		t.Fatalf("unexpected post list keys: %q %q", k1, k2)
	}
	if KeyCVDetail("Alice", true) != KeyCVDetail("  alice ", true) {
		t.Fatal("expected case/whitespace-normalized CV detail key")
	}
	cvKey := KeyCVDetail("alice", false)
	if !strings.HasPrefix(cvKey, "cnc:v1:cv:u:") || strings.Contains(cvKey, ":pv") || !strings.HasSuffix(cvKey, ":p0") {
		t.Fatalf("CV key must be fixed (non-versioned), got %q", cvKey)
	}
	if KeyCVIndex != "cnc:v1:cv:idx" {
		t.Fatalf("unexpected KeyCVIndex: %q", KeyCVIndex)
	}
	if KeyMobileReleaseAndroid != "cnc:v1:mobile:release:android" {
		t.Fatalf("unexpected KeyMobileReleaseAndroid: %q", KeyMobileReleaseAndroid)
	}
	if TTLMobileRelease != 5*time.Minute {
		t.Fatalf("unexpected TTLMobileRelease: %v", TTLMobileRelease)
	}
	if TTLMediaVariant != 7*24*time.Hour {
		t.Fatalf("unexpected TTLMediaVariant: %v", TTLMediaVariant)
	}
	mv1 := KeyMediaVariant("media-s3:https://s3.codeandcafe.com/cnc-blog/a.png|w=480|q=82|webp=true")
	mv2 := KeyMediaVariant("media-s3:https://s3.codeandcafe.com/cnc-blog/a.png|w=800|q=82|webp=true")
	if mv1 == mv2 || !strings.HasPrefix(mv1, "cnc:v1:media:img:") {
		t.Fatalf("unexpected KeyMediaVariant keys: %q %q", mv1, mv2)
	}
	if KeyPostDetailVersion != "cnc:v1:posts:detail:ver" || KeyCommentsVersion != "cnc:v1:comments:ver" {
		t.Fatalf("unexpected detail/comments version keys: %q %q", KeyPostDetailVersion, KeyCommentsVersion)
	}
	if TTLPostComments <= 0 || TTLPostComments > TTLPosts {
		t.Fatalf("TTLPostComments must be > 0 and <= TTLPosts (7d), got %v", TTLPostComments)
	}
	if ck := KeyPostComments(2, " my-slug "); !strings.HasPrefix(ck, "cnc:v1:comments:v2:") || ck != KeyPostComments(2, "my-slug") {
		t.Fatalf("unexpected KeyPostComments: %q", ck)
	}
	if TTLCV != 24*time.Hour {
		t.Fatalf("expected finite TTLCV=24h to prevent Valkey volatile-lru OOM, got %v", TTLCV)
	}
	if CacheReadOpTimeout <= 0 || CacheReadOpTimeout >= DefaultOpTimeout {
		t.Fatalf("expected CacheReadOpTimeout < DefaultOpTimeout, got %v vs %v", CacheReadOpTimeout, DefaultOpTimeout)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/users/login", nil)
	req.RemoteAddr = "10.0.0.5:43210"
	if got := ClientIP(req); got != "10.0.0.5" {
		t.Fatalf("RemoteAddr IP = %q", got)
	}
	req.Header.Set("X-Forwarded-For", "invalid-ip, 203.0.113.9")
	if got := ClientIP(req); got != "10.0.0.5" {
		t.Fatalf("invalid XFF should fall back to RemoteAddr, got %q", got)
	}
	req.Header.Set("X-Forwarded-For", "198.51.100.7, 10.0.0.1")
	if got := ClientIP(req); got != "198.51.100.7" {
		t.Fatalf("XFF first IP = %q", got)
	}
	req.Header.Set("CF-Connecting-IP", "203.0.113.42")
	if got := ClientIP(req); got != "203.0.113.42" {
		t.Fatalf("CF-Connecting-IP = %q", got)
	}

	ctx := context.Background()
	if _, ok := GetJSON[CachedUserProfile](ctx, nil, "k"); ok {
		t.Fatal("expected GetJSON miss on nil client")
	}
	if raw, ok := GetBytes(ctx, nil, "k"); ok || raw != nil {
		t.Fatalf("expected GetBytes miss on nil client, got (%v, %v)", raw, ok)
	}
	if SetBytes(ctx, nil, "k", []byte("abc"), TTLMediaVariant) {
		t.Fatal("expected SetBytes false on nil client")
	}
	if ver := GetVersion(ctx, nil, KeyPostsVersion); ver != 0 {
		t.Fatalf("expected GetVersion=0 on nil client, got %d", ver)
	}
	if Exists(ctx, nil, "k") {
		t.Fatal("expected Exists=false on nil client")
	}
	if acq, ok := SetNX(ctx, nil, "k", "v", time.Second); acq || ok {
		t.Fatalf("expected SetNX=(false,false) on nil client, got (%v,%v)", acq, ok)
	}
	release, run := AcquireLock(ctx, nil, "job", "inst", time.Second)
	if !run {
		t.Fatal("expected AcquireLock fail-open run=true on nil client")
	}
	release()

	rec := httptest.NewRecorder()
	if !EnforceRateLimit(rec, req, nil, "login:ip", "127.0.0.1", 1, time.Minute) || rec.Code != 200 {
		t.Fatalf("expected EnforceRateLimit fail-open allow on nil client, code=%d", rec.Code)
	}
}

func TestRedisPrimitivesIntegration(t *testing.T) {
	redisURL := strings.TrimSpace(os.Getenv("TEST_REDIS_URL"))
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL not set; skipping Redis integration test")
	}
	rc, err := New(config.RedisConfig{URL: redisURL})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	ctx := context.Background()
	t.Cleanup(func() {
		_ = rc.Raw().FlushDB(context.Background()).Err()
		_ = rc.Close()
	})
	if err := rc.Raw().FlushDB(ctx).Err(); err != nil {
		t.Fatalf("FlushDB failed: %v", err)
	}

	// Posts cache strictly 7 days; public CV cache indefinite (TTL = -1).
	postKey := KeyPostsList(GetVersion(ctx, rc, KeyPostsVersion), "page=1&limit=5")
	SetJSONExact(ctx, rc, postKey, map[string]int{"total": 5}, TTLPosts)
	postTTL, err := rc.Raw().TTL(ctx, postKey).Result()
	if err != nil || postTTL <= 0 || postTTL > TTLPosts {
		t.Fatalf("unexpected postTTL: %v (err=%v)", postTTL, err)
	}

	cvKey := KeyCVDetail("Alice", false)
	uid := uuid.Must(uuid.NewV7())
	SetJSONExact(ctx, rc, cvKey, CachedUserProfile{ID: uid, Username: "Alice"}, TTLCV)
	cvTTL, err := rc.Raw().TTL(ctx, cvKey).Result()
	if err != nil || cvTTL <= 0 || cvTTL > TTLCV {
		t.Fatalf("expected finite CV TTL in (0, %v], got %v (err=%v)", TTLCV, cvTTL, err)
	}

	// Pipelined SetUint64Batch and SetJSONBatch persist all keys in one round-trip.
	u1 := uuid.Must(uuid.NewV7())
	u2 := uuid.Must(uuid.NewV7())
	SetUint64Batch(ctx, rc, map[string]uint64{
		KeyChatUnread(u1): 4,
		KeyChatUnread(u2): 9,
	}, TTLUnread)
	if v1, ok := GetUint64(ctx, rc, KeyChatUnread(u1)); !ok || v1 != 4 {
		t.Fatalf("SetUint64Batch u1 = (%d, %v), want (4, true)", v1, ok)
	}
	if v2, ok := GetUint64(ctx, rc, KeyChatUnread(u2)); !ok || v2 != 9 {
		t.Fatalf("SetUint64Batch u2 = (%d, %v), want (9, true)", v2, ok)
	}

	verTrue := true
	SetJSONBatch(ctx, rc, map[string]any{
		KeyUserProfile(u1): CachedUserProfile{ID: u1, Username: "batch1", EmailVerified: &verTrue},
		KeyUserProfile(u2): CachedUserProfile{ID: u2, Username: "batch2", EmailVerified: &verTrue},
	}, TTLUserProfile)
	if p1, ok := GetJSON[CachedUserProfile](ctx, rc, KeyUserProfile(u1)); !ok || p1.Username != "batch1" || p1.EmailVerified == nil || !*p1.EmailVerified {
		t.Fatalf("SetJSONBatch u1 = (%+v, %v)", p1, ok)
	}
	if p2, ok := GetJSON[CachedUserProfile](ctx, rc, KeyUserProfile(u2)); !ok || p2.Username != "batch2" || p2.EmailVerified == nil || !*p2.EmailVerified {
		t.Fatalf("SetJSONBatch u2 = (%+v, %v)", p2, ok)
	}
	gotCV, ok := GetJSON[CachedUserProfile](ctx, rc, cvKey)
	if !ok || gotCV.ID != uid || gotCV.Username != "Alice" {
		t.Fatalf("GetJSON(cvKey) = (%+v, %v)", gotCV, ok)
	}

	// Version bump + MGetStrings.
	if nextVer, ok := BumpVersionReturn(ctx, rc, KeyPostsVersion); !ok || nextVer != 1 {
		t.Fatalf("expected BumpVersionReturn=1, got (%d, %v)", nextVer, ok)
	}
	if v, ok := GetVersionFast(ctx, rc, KeyPostsVersion); !ok || v != 1 {
		t.Fatalf("expected GetVersionFast=1, got (%d, %v)", v, ok)
	}
	SetBytesAsync(rc, "cnc:v1:test:async", []byte("hello-async"), 30*time.Second)
	var asyncGot []byte
	for i := 0; i < 40; i++ {
		if b, ok := GetBytesFast(ctx, rc, "cnc:v1:test:async"); ok {
			asyncGot = b
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if string(asyncGot) != "hello-async" {
		t.Fatalf("expected SetBytesAsync to persist hello-async, got %q", string(asyncGot))
	}
	mvals, ok := MGetStrings(ctx, rc, []string{cvKey, "cnc:v1:missing"})
	if !ok || len(mvals) != 2 || mvals[0] == nil || mvals[1] != nil {
		t.Fatalf("unexpected MGetStrings result: ok=%v vals=%v", ok, mvals)
	}

	// GetDelString one-time consume & SetNX idempotency.
	if !SetString(ctx, rc, KeyOIDCState("state1"), "verifier1", time.Minute) {
		t.Fatal("SetString failed")
	}
	if v, ok := GetDelString(ctx, rc, KeyOIDCState("state1")); !ok || v != "verifier1" {
		t.Fatalf("GetDelString #1 = (%q, %v)", v, ok)
	}
	if v, ok := GetDelString(ctx, rc, KeyOIDCState("state1")); ok || v != "" {
		t.Fatalf("GetDelString #2 expected miss, got (%q, %v)", v, ok)
	}

	if acq, ok := SetNX(ctx, rc, KeyLiveKitEvent("evt-1"), "1", time.Minute); !ok || !acq {
		t.Fatalf("SetNX #1 = (%v, %v)", acq, ok)
	}
	if acq, ok := SetNX(ctx, rc, KeyLiveKitEvent("evt-1"), "1", time.Minute); !ok || acq {
		t.Fatalf("SetNX #2 expected duplicate, got (%v, %v)", acq, ok)
	}

	// Distributed lock mutual exclusion & release.
	rel1, run1 := AcquireLock(ctx, rc, "call_reaper", "inst-a", 10*time.Second)
	_, run2 := AcquireLock(ctx, rc, "call_reaper", "inst-b", 10*time.Second)
	if !run1 || run2 {
		t.Fatalf("expected lock exclusion (run1=%v run2=%v)", run1, run2)
	}
	rel1()
	rel3, run3 := AcquireLock(ctx, rc, "call_reaper", "inst-b", 10*time.Second)
	if !run3 {
		t.Fatal("expected inst-b to acquire lock after release")
	}
	rel3()

	// Sliding window rate limiter including two calls at identical timestamp.
	now := time.Now().UTC()
	rlKey := KeyRateLimit("test", "user-1")
	if _, allow, used := AllowSlidingWindow(ctx, rc, rlKey, 2, 10*time.Second, now); !used || !allow {
		t.Fatalf("sliding #1 = (allow=%v used=%v)", allow, used)
	}
	if _, allow, used := AllowSlidingWindow(ctx, rc, rlKey, 2, 10*time.Second, now); !used || !allow {
		t.Fatalf("sliding #2 same-ms = (allow=%v used=%v)", allow, used)
	}
	if retryMs, allow, used := AllowSlidingWindow(ctx, rc, rlKey, 2, 10*time.Second, now); !used || allow || retryMs == 0 {
		t.Fatalf("sliding #3 expected block, got (retry=%d allow=%v used=%v)", retryMs, allow, used)
	}

	// Distributed sticker limiter cooldown & burst.
	if _, allow, used := AllowSticker(ctx, rc, uid.String(), "conv-1", 400*time.Millisecond, 10*time.Second, 3, now); !used || !allow {
		t.Fatalf("sticker #1 failed: allow=%v used=%v", allow, used)
	}
	if retryMs, allow, _ := AllowSticker(ctx, rc, uid.String(), "conv-1", 400*time.Millisecond, 10*time.Second, 3, now.Add(200*time.Millisecond)); allow || retryMs != 200 {
		t.Fatalf("sticker cooldown = (%d, %v), want (200, false)", retryMs, allow)
	}
	if _, allow, _ := AllowSticker(ctx, rc, uid.String(), "conv-1", 400*time.Millisecond, 10*time.Second, 3, now.Add(400*time.Millisecond)); !allow {
		t.Fatal("sticker #2 at 400ms expected allowed")
	}
	if _, allow, _ := AllowSticker(ctx, rc, uid.String(), "conv-1", 400*time.Millisecond, 10*time.Second, 3, now.Add(800*time.Millisecond)); !allow {
		t.Fatal("sticker #3 at 800ms expected allowed")
	}
	if retryMs, allow, _ := AllowSticker(ctx, rc, uid.String(), "conv-1", 400*time.Millisecond, 10*time.Second, 3, now.Add(1200*time.Millisecond)); allow || retryMs < 8000 {
		t.Fatalf("sticker burst cap = (%d, %v), want retry >= 8000", retryMs, allow)
	}
}
