// Package postcache provides a bounded in-process L1 LRU cache, singleflight stampede protection,
// cached Valkey version epochs, and cross-instance Pub/Sub invalidation for public blog post feeds,
// post details, categories, and comment threads.
package postcache

import (
	"container/list"
	"context"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

const (
	// DefaultL1TTL bounds in-memory L1 entry freshness before re-checking Valkey/DB.
	DefaultL1TTL = 60 * time.Second

	// DefaultVersionCacheTTL bounds how long a Valkey cache epoch is reused locally before refreshing.
	DefaultVersionCacheTTL = 2 * time.Second

	// DefaultSingleflightTimeout bounds shared DB fetch execution inside singleflight coalescers.
	DefaultSingleflightTimeout = 10 * time.Second

	listsMaxBytes    = 8 * 1024 * 1024
	listsMaxEntries  = 128
	listsMaxItemSize = 512 * 1024

	detailsMaxBytes    = 16 * 1024 * 1024
	detailsMaxEntries  = 128
	detailsMaxItemSize = 1024 * 1024

	commentsMaxBytes    = 4 * 1024 * 1024
	commentsMaxEntries  = 128
	commentsMaxItemSize = 512 * 1024

	categoriesMaxBytes    = 1 * 1024 * 1024
	categoriesMaxEntries  = 128
	categoriesMaxItemSize = 128 * 1024

	ScopePostsLists   = "posts_lists"
	ScopePostDetail   = "post_detail"
	ScopePostsAll     = "posts_all"
	ScopeCommentsPost = "comments_post"
	ScopeCommentsAll  = "comments_all"
)

// CachedPayload holds pre-serialized public anonymous JSON bytes and a pre-computed weak ETag.
type CachedPayload struct {
	Body []byte
	ETag string
}

// CachedCommentEntry holds pre-serialized anonymous comments JSON plus an optional raw value
// (e.g. cached comment docs) so authenticated viewers can compute hasLiked/isOwner without DB hits.
type CachedCommentEntry struct {
	AnonBody []byte
	AnonETag string
	RawValue any
}

type lruItem struct {
	key       string
	value     any
	size      int
	expiresAt time.Time
}

type boundedLRU struct {
	mu          sync.Mutex
	maxBytes    int
	maxEntries  int
	maxItemSize int
	totalBytes  int
	ttl         time.Duration
	ll          *list.List
	items       map[string]*list.Element
}

func newBoundedLRU(maxBytes, maxEntries, maxItemSize int, ttl time.Duration) *boundedLRU {
	return &boundedLRU{
		maxBytes:    maxBytes,
		maxEntries:  maxEntries,
		maxItemSize: maxItemSize,
		ttl:         ttl,
		ll:          list.New(),
		items:       make(map[string]*list.Element),
	}
}

func (c *boundedLRU) get(key string) (any, bool) {
	if c == nil || key == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return nil, false
	}
	item := elem.Value.(*lruItem)
	if !item.expiresAt.IsZero() && time.Now().After(item.expiresAt) {
		delete(c.items, key)
		c.ll.Remove(elem)
		c.totalBytes -= item.size
		return nil, false
	}
	c.ll.MoveToFront(elem)
	return item.value, true
}

func (c *boundedLRU) put(key string, value any, size int) {
	if c == nil || key == "" || size <= 0 || size > c.maxItemSize || size > c.maxBytes {
		return
	}
	var exp time.Time
	if c.ttl > 0 {
		exp = time.Now().Add(c.ttl)
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.items[key]; ok {
		item := elem.Value.(*lruItem)
		c.totalBytes -= item.size
		item.value = value
		item.size = size
		item.expiresAt = exp
		c.totalBytes += size
		c.ll.MoveToFront(elem)
		c.evictLocked()
		return
	}
	elem := c.ll.PushFront(&lruItem{
		key:       key,
		value:     value,
		size:      size,
		expiresAt: exp,
	})
	c.items[key] = elem
	c.totalBytes += size
	c.evictLocked()
}

func (c *boundedLRU) delete(keys ...string) {
	if c == nil || len(keys) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		if k == "" {
			continue
		}
		if elem, ok := c.items[k]; ok {
			item := elem.Value.(*lruItem)
			delete(c.items, k)
			c.ll.Remove(elem)
			c.totalBytes -= item.size
		}
	}
}

func (c *boundedLRU) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.items = make(map[string]*list.Element)
	c.totalBytes = 0
}

func (c *boundedLRU) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

func (c *boundedLRU) evictLocked() {
	for c.ll.Len() > c.maxEntries || c.totalBytes > c.maxBytes {
		tail := c.ll.Back()
		if tail == nil {
			break
		}
		item := tail.Value.(*lruItem)
		delete(c.items, item.key)
		c.ll.Remove(tail)
		c.totalBytes -= item.size
	}
}

type cachedEpoch struct {
	mu          sync.Mutex
	val         uint64
	initialized bool
	expiresAt   time.Time
}

func (e *cachedEpoch) get(ctx context.Context, rc *redisclient.Client, key string, ttl time.Duration, onEpochChange func()) uint64 {
	if rc == nil {
		return 0
	}
	now := time.Now()
	e.mu.Lock()
	if e.initialized && now.Before(e.expiresAt) {
		v := e.val
		e.mu.Unlock()
		return v
	}
	prev := e.val
	wasInit := e.initialized
	e.mu.Unlock()

	fresh, ok := redisclient.GetVersionFast(ctx, rc, key)
	if !ok {
		return prev
	}

	changed := false
	e.mu.Lock()
	if wasInit && fresh != e.val {
		changed = true
	}
	e.val = fresh
	e.initialized = true
	e.expiresAt = time.Now().Add(ttl)
	e.mu.Unlock()

	if changed && onEpochChange != nil {
		onEpochChange()
	}
	return fresh
}

func (e *cachedEpoch) set(ver uint64, ttl time.Duration) {
	e.mu.Lock()
	e.val = ver
	e.initialized = true
	e.expiresAt = time.Now().Add(ttl)
	e.mu.Unlock()
}

func (e *cachedEpoch) reset() {
	e.mu.Lock()
	e.initialized = false
	e.expiresAt = time.Time{}
	e.mu.Unlock()
}

// Cache coordinates bounded in-process L1 storage, singleflight coalescing, and Valkey epoch caching.
type Cache struct {
	lists      *boundedLRU
	details    *boundedLRU
	comments   *boundedLRU
	categories *boundedLRU

	listEpoch     cachedEpoch
	detailEpoch   cachedEpoch
	commentsEpoch cachedEpoch
	versionTTL    time.Duration

	listSF     singleflight.Group
	detailSF   singleflight.Group
	commentsSF singleflight.Group
	catSF      singleflight.Group
}

// New constructs a bounded Cache with production-safe memory limits and TTLs.
func New() *Cache {
	return NewWithTTL(DefaultL1TTL, DefaultVersionCacheTTL)
}

// NewWithTTL constructs a Cache with custom L1 and version-epoch TTLs (useful for tests).
func NewWithTTL(l1TTL, versionTTL time.Duration) *Cache {
	if l1TTL <= 0 {
		l1TTL = DefaultL1TTL
	}
	if versionTTL <= 0 {
		versionTTL = DefaultVersionCacheTTL
	}
	return &Cache{
		lists:      newBoundedLRU(listsMaxBytes, listsMaxEntries, listsMaxItemSize, l1TTL),
		details:    newBoundedLRU(detailsMaxBytes, detailsMaxEntries, detailsMaxItemSize, l1TTL),
		comments:   newBoundedLRU(commentsMaxBytes, commentsMaxEntries, commentsMaxItemSize, l1TTL),
		categories: newBoundedLRU(categoriesMaxBytes, categoriesMaxEntries, categoriesMaxItemSize, l1TTL),
		versionTTL: versionTTL,
	}
}

// ListVersion returns the cached Valkey posts list/category epoch, clearing L1 lists if it advanced.
func (c *Cache) ListVersion(ctx context.Context, rc *redisclient.Client) uint64 {
	if c == nil {
		if v, ok := redisclient.GetVersionFast(ctx, rc, redisclient.KeyPostsVersion); ok {
			return v
		}
		return 0
	}
	return c.listEpoch.get(ctx, rc, redisclient.KeyPostsVersion, c.versionTTL, func() {
		c.lists.clear()
		c.categories.clear()
	})
}

// DetailVersion returns the cached Valkey post detail epoch, clearing L1 details if it advanced.
func (c *Cache) DetailVersion(ctx context.Context, rc *redisclient.Client) uint64 {
	if c == nil {
		if v, ok := redisclient.GetVersionFast(ctx, rc, redisclient.KeyPostDetailVersion); ok {
			return v
		}
		return 0
	}
	return c.detailEpoch.get(ctx, rc, redisclient.KeyPostDetailVersion, c.versionTTL, func() {
		c.details.clear()
	})
}

// CommentsVersion returns the cached Valkey comments epoch, clearing L1 comments if it advanced.
func (c *Cache) CommentsVersion(ctx context.Context, rc *redisclient.Client) uint64 {
	if c == nil {
		if v, ok := redisclient.GetVersionFast(ctx, rc, redisclient.KeyCommentsVersion); ok {
			return v
		}
		return 0
	}
	return c.commentsEpoch.get(ctx, rc, redisclient.KeyCommentsVersion, c.versionTTL, func() {
		c.comments.clear()
	})
}

// SetListVersion updates the local cached posts list epoch after a local INCR.
func (c *Cache) SetListVersion(ver uint64) {
	if c == nil {
		return
	}
	c.listEpoch.set(ver, c.versionTTL)
}

// SetDetailVersion updates the local cached post detail epoch after a local INCR.
func (c *Cache) SetDetailVersion(ver uint64) {
	if c == nil {
		return
	}
	c.detailEpoch.set(ver, c.versionTTL)
}

// SetCommentsVersion updates the local cached comments epoch after a local INCR.
func (c *Cache) SetCommentsVersion(ver uint64) {
	if c == nil {
		return
	}
	c.commentsEpoch.set(ver, c.versionTTL)
}

func normalizeDetailKey(ref string) string {
	return strings.TrimSpace(ref)
}

// GetList retrieves a cached anonymous post list payload from L1.
func (c *Cache) GetList(key string) (CachedPayload, bool) {
	if c == nil {
		return CachedPayload{}, false
	}
	v, ok := c.lists.get(key)
	if !ok {
		return CachedPayload{}, false
	}
	p, ok := v.(CachedPayload)
	return p, ok
}

// PutList stores a pre-serialized anonymous post list payload in L1.
func (c *Cache) PutList(key string, p CachedPayload) {
	if c == nil || len(p.Body) == 0 {
		return
	}
	if p.ETag == "" {
		p.ETag = apperr.ComputeWeakETag(p.Body)
	}
	c.lists.put(key, p, len(p.Body)+len(p.ETag))
}

// GetDetail retrieves a cached anonymous post detail payload from L1.
func (c *Cache) GetDetail(ref string) (CachedPayload, bool) {
	if c == nil {
		return CachedPayload{}, false
	}
	v, ok := c.details.get(normalizeDetailKey(ref))
	if !ok {
		return CachedPayload{}, false
	}
	p, ok := v.(CachedPayload)
	return p, ok
}

// PutDetail stores a pre-serialized anonymous post detail payload in L1 under one or more refs (e.g. slug and UUID).
func (c *Cache) PutDetail(p CachedPayload, refs ...string) {
	if c == nil || len(p.Body) == 0 {
		return
	}
	if p.ETag == "" {
		p.ETag = apperr.ComputeWeakETag(p.Body)
	}
	sz := len(p.Body) + len(p.ETag)
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		norm := normalizeDetailKey(ref)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		c.details.put(norm, p, sz)
	}
}

// GetComments retrieves a cached post comments entry from L1.
func (c *Cache) GetComments(ref string) (CachedCommentEntry, bool) {
	if c == nil {
		return CachedCommentEntry{}, false
	}
	v, ok := c.comments.get(normalizeDetailKey(ref))
	if !ok {
		return CachedCommentEntry{}, false
	}
	e, ok := v.(CachedCommentEntry)
	return e, ok
}

// PutComments stores a cached post comments entry in L1 under one or more refs (e.g. post slug and UUID).
func (c *Cache) PutComments(entry CachedCommentEntry, refs ...string) {
	if c == nil || len(entry.AnonBody) == 0 {
		return
	}
	if entry.AnonETag == "" {
		entry.AnonETag = apperr.ComputeWeakETag(entry.AnonBody)
	}
	sz := len(entry.AnonBody)*2 + len(entry.AnonETag)
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		norm := normalizeDetailKey(ref)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		c.comments.put(norm, entry, sz)
	}
}

// GetCategories retrieves cached category autocomplete JSON from L1.
func (c *Cache) GetCategories(pattern string) (CachedPayload, bool) {
	if c == nil {
		return CachedPayload{}, false
	}
	v, ok := c.categories.get(pattern)
	if !ok {
		return CachedPayload{}, false
	}
	p, ok := v.(CachedPayload)
	return p, ok
}

// PutCategories stores cached category autocomplete JSON in L1.
func (c *Cache) PutCategories(pattern string, p CachedPayload) {
	if c == nil || len(p.Body) == 0 {
		return
	}
	if p.ETag == "" {
		p.ETag = apperr.ComputeWeakETag(p.Body)
	}
	c.categories.put(pattern, p, len(p.Body)+len(p.ETag))
}

// InvalidateLists clears all cached post lists and category autocomplete entries in L1.
func (c *Cache) InvalidateLists() {
	if c == nil {
		return
	}
	c.lists.clear()
	c.categories.clear()
}

// InvalidateDetail removes specific post detail refs (slug, UUID) from L1.
func (c *Cache) InvalidateDetail(refs ...string) {
	if c == nil || len(refs) == 0 {
		return
	}
	norm := make([]string, 0, len(refs))
	for _, ref := range refs {
		if k := normalizeDetailKey(ref); k != "" {
			norm = append(norm, k)
		}
	}
	c.details.delete(norm...)
}

// InvalidateCommentsForPost removes specific post comment refs (slug, UUID) from L1.
func (c *Cache) InvalidateCommentsForPost(refs ...string) {
	if c == nil || len(refs) == 0 {
		return
	}
	norm := make([]string, 0, len(refs))
	for _, ref := range refs {
		if k := normalizeDetailKey(ref); k != "" {
			norm = append(norm, k)
		}
	}
	c.comments.delete(norm...)
}

// InvalidateAll clears all L1 caches and resets locally cached Valkey epochs.
func (c *Cache) InvalidateAll() {
	if c == nil {
		return
	}
	c.lists.clear()
	c.details.clear()
	c.comments.clear()
	c.categories.clear()
	c.listEpoch.reset()
	c.detailEpoch.reset()
	c.commentsEpoch.reset()
}

// ApplyRemoteInvalidation applies a cross-instance Pub/Sub invalidation event to L1.
func (c *Cache) ApplyRemoteInvalidation(ev realtime.CacheInvalidationEvent) {
	if c == nil {
		return
	}
	switch ev.Scope {
	case ScopePostsLists:
		c.InvalidateLists()
		c.listEpoch.reset()
	case ScopePostDetail:
		c.InvalidateDetail(ev.Keys...)
	case ScopePostsAll:
		c.lists.clear()
		c.details.clear()
		c.categories.clear()
		c.listEpoch.reset()
		c.detailEpoch.reset()
	case ScopeCommentsPost:
		c.InvalidateCommentsForPost(ev.Keys...)
	case ScopeCommentsAll:
		c.comments.clear()
		c.commentsEpoch.reset()
	}
}

// DoList coalesces concurrent uncached post-list computations using singleflight with detached cancellation.
func (c *Cache) DoList(ctx context.Context, key string, fn func(context.Context) (CachedPayload, *apperr.AppError)) (CachedPayload, *apperr.AppError) {
	if c == nil {
		return fn(ctx)
	}
	return doCoalesced(ctx, &c.listSF, key, fn)
}

// DoDetail coalesces concurrent uncached post-detail computations using singleflight with detached cancellation.
func (c *Cache) DoDetail(ctx context.Context, key string, fn func(context.Context) (CachedPayload, *apperr.AppError)) (CachedPayload, *apperr.AppError) {
	if c == nil {
		return fn(ctx)
	}
	return doCoalesced(ctx, &c.detailSF, key, fn)
}

// DoComments coalesces concurrent uncached post-comments computations using singleflight with detached cancellation.
func (c *Cache) DoComments(ctx context.Context, key string, fn func(context.Context) (CachedCommentEntry, *apperr.AppError)) (CachedCommentEntry, *apperr.AppError) {
	if c == nil {
		return fn(ctx)
	}
	return doCoalesced(ctx, &c.commentsSF, key, fn)
}

// DoCategories coalesces concurrent uncached category autocomplete queries using singleflight.
func (c *Cache) DoCategories(ctx context.Context, key string, fn func(context.Context) (CachedPayload, *apperr.AppError)) (CachedPayload, *apperr.AppError) {
	if c == nil {
		return fn(ctx)
	}
	return doCoalesced(ctx, &c.catSF, key, fn)
}

func doCoalesced[T any](
	ctx context.Context,
	g *singleflight.Group,
	key string,
	fn func(context.Context) (T, *apperr.AppError),
) (T, *apperr.AppError) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	ch := g.DoChan(key, func() (any, error) {
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultSingleflightTimeout)
		defer cancel()
		val, appErr := fn(sfCtx)
		if appErr != nil {
			return zero, appErr
		}
		return val, nil
	})
	select {
	case <-ctx.Done():
		return zero, apperr.Internal(ctx.Err().Error())
	case res := <-ch:
		if res.Err != nil {
			if appErr, ok := res.Err.(*apperr.AppError); ok {
				return zero, appErr
			}
			return zero, apperr.Internal(res.Err.Error())
		}
		if res.Val == nil {
			return zero, nil
		}
		return res.Val.(T), nil
	}
}
