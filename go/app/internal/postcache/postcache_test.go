package postcache

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

func TestCachePutGetExpiryTargetedAndRemoteInvalidation(t *testing.T) {
	c := NewWithTTL(120*time.Millisecond, 100*time.Millisecond)

	c.PutList("pn=1:\"1\"&ps=1:\"6\"", CachedPayload{Body: []byte(`{"posts":[]}`)})
	c.PutDetail(CachedPayload{Body: []byte(`{"slug":"post-a"}`)}, "post-a", "uuid-a")
	c.PutDetail(CachedPayload{Body: []byte(`{"slug":"post-b"}`)}, "post-b", "uuid-b")
	c.PutComments(CachedCommentEntry{AnonBody: []byte(`{"comments":[]}`)}, "post-a", "uuid-a")
	c.PutCategories("go", CachedPayload{Body: []byte(`["Go"]`)})

	if p, ok := c.GetList("pn=1:\"1\"&ps=1:\"6\""); !ok || string(p.Body) != `{"posts":[]}` || p.ETag == "" {
		t.Fatalf("GetList = (%+v, %v)", p, ok)
	}
	if p, ok := c.GetDetail("uuid-a"); !ok || string(p.Body) != `{"slug":"post-a"}` {
		t.Fatalf("GetDetail(uuid-a) = (%+v, %v)", p, ok)
	}
	if e, ok := c.GetComments("post-a"); !ok || string(e.AnonBody) != `{"comments":[]}` || e.AnonETag == "" {
		t.Fatalf("GetComments(post-a) = (%+v, %v)", e, ok)
	}

	// Invalidating lists clears lists & categories, leaving post details and comments untouched.
	c.InvalidateLists()
	if _, ok := c.GetList("pn=1:\"1\"&ps=1:\"6\""); ok {
		t.Fatal("expected list evicted after InvalidateLists")
	}
	if _, ok := c.GetCategories("go"); ok {
		t.Fatal("expected categories evicted after InvalidateLists")
	}
	if _, ok := c.GetDetail("post-a"); !ok {
		t.Fatal("expected post-a detail preserved after InvalidateLists")
	}

	// Remote targeted invalidation for post-b keeps post-a warm.
	c.ApplyRemoteInvalidation(realtime.CacheInvalidationEvent{
		Scope: ScopePostDetail,
		Keys:  []string{"post-b", "uuid-b"},
	})
	if _, ok := c.GetDetail("post-b"); ok {
		t.Fatal("expected post-b evicted after remote ScopePostDetail")
	}
	if _, ok := c.GetDetail("post-a"); !ok {
		t.Fatal("expected post-a preserved after remote ScopePostDetail for post-b")
	}

	// Remote comments invalidation for post-a evicts both slug and uuid refs.
	c.ApplyRemoteInvalidation(realtime.CacheInvalidationEvent{
		Scope: ScopeCommentsPost,
		Keys:  []string{"post-a", "uuid-a"},
	})
	if _, ok := c.GetComments("uuid-a"); ok {
		t.Fatal("expected post-a comments evicted")
	}

	// L1 TTL expiry clears stale entries automatically.
	time.Sleep(150 * time.Millisecond)
	if _, ok := c.GetDetail("post-a"); ok {
		t.Fatal("expected post-a expired after L1 TTL")
	}
}

func TestSingleflightCoalescesConcurrentCallersAndSurvivesFirstCallerCancel(t *testing.T) {
	c := New()
	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	const callers = 12
	var wg sync.WaitGroup
	results := make([]CachedPayload, callers)
	errs := make([]*apperr.AppError, callers)

	// Caller 0 starts the shared work and then cancels its own request context.
	ctx0, cancel0 := context.WithCancel(context.Background())
	wg.Add(1)
	go func() {
		defer wg.Done()
		results[0], errs[0] = c.DoDetail(ctx0, "cold-slug", func(sfCtx context.Context) (CachedPayload, *apperr.AppError) {
			if runs.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
				return CachedPayload{Body: []byte(`{"slug":"cold-slug"}`), ETag: `W/"14-ok"`}, nil
			case <-sfCtx.Done():
				return CachedPayload{}, apperr.Internal(sfCtx.Err().Error())
			}
		})
	}()

	<-started

	// Remaining callers join the in-flight singleflight call.
	for i := 1; i < callers; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[idx], errs[idx] = c.DoDetail(context.Background(), "cold-slug", func(_ context.Context) (CachedPayload, *apperr.AppError) {
				runs.Add(1)
				return CachedPayload{Body: []byte(`{"slug":"unexpected-second"}`)}, nil
			})
		}()
	}

	time.Sleep(20 * time.Millisecond)
	// Cancel caller 0 while shared work is still running.
	cancel0()
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := runs.Load(); got != 1 {
		t.Fatalf("expected exactly 1 singleflight execution across %d callers, got %d", callers, got)
	}
	if errs[0] == nil {
		t.Fatal("expected cancelled caller 0 to observe context cancellation error")
	}
	for i := 1; i < callers; i++ {
		if errs[i] != nil || string(results[i].Body) != `{"slug":"cold-slug"}` {
			t.Fatalf("caller %d = (%q, %v), want cold-slug payload", i, string(results[i].Body), errs[i])
		}
	}
}

func TestNilCacheReceiverIsSafe(t *testing.T) {
	var c *Cache
	c.PutList("k", CachedPayload{Body: []byte("{}")})
	c.PutDetail(CachedPayload{Body: []byte("{}")}, "slug")
	c.PutComments(CachedCommentEntry{AnonBody: []byte("{}")}, "slug")
	c.PutCategories("go", CachedPayload{Body: []byte("[]")})
	c.InvalidateLists()
	c.InvalidateDetail("slug")
	c.InvalidateCommentsForPost("slug")
	c.InvalidateAll()
	c.SetListVersion(1)
	c.SetDetailVersion(1)
	c.SetCommentsVersion(1)
	c.ApplyRemoteInvalidation(realtime.CacheInvalidationEvent{Scope: ScopePostsAll})

	if _, ok := c.GetList("k"); ok {
		t.Fatal("expected nil GetList miss")
	}
	p, err := c.DoDetail(context.Background(), "slug", func(_ context.Context) (CachedPayload, *apperr.AppError) {
		return CachedPayload{Body: []byte(`{"ok":true}`)}, nil
	})
	if err != nil || string(p.Body) != `{"ok":true}` {
		t.Fatalf("nil DoDetail = (%+v, %v)", p, err)
	}
}

func TestPrecompressedPayloadAndCVCacheAndRemoteInvalidation(t *testing.T) {
	c := New()
	ownerA := uuid.MustParse("01960101-0000-7000-8000-000000000001")
	ownerB := uuid.MustParse("01960101-0000-7000-8000-000000000002")

	raw := []byte(`{"posts":[{"id":"1","title":"Precompressed L1 Cache Payload Test"}]}`)
	p := NewOwnedCachedPayload(raw, "", []uuid.UUID{ownerA, ownerA})
	if !p.HasKnownOwners() || !p.ContainsOwner(ownerA) || p.ContainsOwner(ownerB) {
		t.Fatalf("owner metadata mismatch: %+v", p.OwnerIDs)
	}
	gz := p.GzipBytes()
	br := p.BrotliBytes()
	if len(gz) == 0 || len(br) == 0 {
		t.Fatalf("expected non-empty precompressed buffers: gz=%d br=%d", len(gz), len(br))
	}
	// Repeat calls return the exact same cached byte slice.
	if &gz[0] != &p.GzipBytes()[0] || &br[0] != &p.BrotliBytes()[0] {
		t.Fatal("expected lazy compressed buffers to be reused across calls")
	}

	c.PutCVIndex(NewCachedPayload([]byte(`{"cvs":[{"username":"hieulm"}]}`), ""))
	c.PutCVDetail("HieuLM", true, NewOwnedCachedPayload([]byte(`{"user":{"username":"hieulm"},"posts":[]}`), "", []uuid.UUID{ownerA}))
	c.PutCVDetail("HieuLM", false, NewOwnedCachedPayload([]byte(`{"user":{"username":"hieulm"},"posts":[]}`), "", []uuid.UUID{ownerA}))

	if idx, ok := c.GetCVIndex(); !ok || idx.ETag == "" {
		t.Fatalf("GetCVIndex = (%+v, %v)", idx, ok)
	}
	if cvd, ok := c.GetCVDetail("hieulm", true); !ok || !cvd.ContainsOwner(ownerA) {
		t.Fatalf("GetCVDetail(hieulm, true) = (%+v, %v)", cvd, ok)
	}

	c.ApplyRemoteInvalidation(realtime.CacheInvalidationEvent{Scope: ScopeCVDetail, Keys: []string{"hieulm"}})
	if _, ok := c.GetCVDetail("hieulm", true); ok {
		t.Fatal("expected hieulm CV detail (with posts) evicted")
	}
	if _, ok := c.GetCVDetail("hieulm", false); ok {
		t.Fatal("expected hieulm CV detail (no posts) evicted")
	}
	if _, ok := c.GetCVIndex(); !ok {
		t.Fatal("expected CV index preserved on ScopeCVDetail")
	}

	c.ApplyRemoteInvalidation(realtime.CacheInvalidationEvent{Scope: ScopeCVIndex})
	if _, ok := c.GetCVIndex(); ok {
		t.Fatal("expected CV index evicted on ScopeCVIndex")
	}
}

func TestLargeListOver256KiBRetainedInL1AndOwnerExtractionAndProfileCache(t *testing.T) {
	c := New()

	// 1. >256 KiB raw JSON list (e.g. ~380 KiB) must be retained in L1 (previously silently dropped at 256 KiB).
	ownerA := uuid.Must(uuid.NewV7())
	ownerB := uuid.Must(uuid.NewV7())
	pad := strings.Repeat("x", 380*1024)
	largeListJSON := []byte(fmt.Sprintf(`{"posts":[{"id":"1","user_id":"%s","title":"%s"},{"id":"2","user_id":"%s","title":"ok"}]}`, ownerA, pad, ownerB))
	if len(largeListJSON) <= 256*1024 {
		t.Fatalf("expected >256KiB test list, got %d", len(largeListJSON))
	}
	owners, ok := ExtractPostListOwners(largeListJSON)
	if !ok || len(owners) != 2 {
		t.Fatalf("ExtractPostListOwners = (%v, %v), want 2 owners", owners, ok)
	}
	p := NewOwnedCachedPayload(largeListJSON, "", owners)
	c.PutList("unpaginated", p)
	got, hit := c.GetList("unpaginated")
	if !hit || !got.HasKnownOwners() || !got.ContainsOwner(ownerA) || !got.ContainsOwner(ownerB) {
		t.Fatalf("expected >256KiB list hit with owner metadata, hit=%v hasMeta=%v", hit, got.HasKnownOwners())
	}

	// 2. Detail owner extraction works for L2->L1 backfill.
	detailJSON := []byte(fmt.Sprintf(`{"id":"1","user_id":"%s","slug":"go-fast"}`, ownerA))
	detailOwners, detailOK := ExtractPostDetailOwners(detailJSON)
	if !detailOK || len(detailOwners) != 1 || detailOwners[0] != ownerA {
		t.Fatalf("ExtractPostDetailOwners = (%v, %v)", detailOwners, detailOK)
	}

	// 3. L1 short-TTL user profile cache + remote invalidation.
	verified := true
	c.PutUserProfile(redisclient.CachedUserProfile{
		ID:            ownerA,
		Username:      "alice",
		Email:         "alice@example.com",
		FullName:      "Alice",
		EmailVerified: &verified,
	})
	prof, hit := c.GetUserProfile(ownerA)
	if !hit || prof.Username != "alice" || prof.EmailVerified == nil || !*prof.EmailVerified {
		t.Fatalf("GetUserProfile = (%+v, %v)", prof, hit)
	}
	c.ApplyRemoteInvalidation(realtime.CacheInvalidationEvent{Scope: ScopeUserProfile, Keys: []string{ownerA.String()}})
	if _, stillHit := c.GetUserProfile(ownerA); stillHit {
		t.Fatal("expected user profile evicted after remote ScopeUserProfile")
	}

	// 4. L1 mobile release cache stores precompressed payload cleanly.
	relBody := bytes.Repeat([]byte(`{"version":"1.0.0"}`), 4)
	c.PutMobileRelease(NewCachedPayload(relBody, ""))
	if rel, relHit := c.GetMobileRelease(); !relHit || len(rel.BrotliBytes()) == 0 {
		t.Fatalf("GetMobileRelease = (hit=%v, brLen=%d)", relHit, len(rel.BrotliBytes()))
	}
}
