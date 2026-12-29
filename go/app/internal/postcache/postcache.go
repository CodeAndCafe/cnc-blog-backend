// Package postcache provides a bounded in-process L1 LRU cache, singleflight stampede protection,
// cached Valkey version epochs, pre-compressed gzip/Brotli response buffers, and cross-instance
// Pub/Sub invalidation for public blog post feeds, post details, categories, comment threads, and CVs.
package postcache

import (
	"container/list"
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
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

	listsMaxBytes    = 16 * 1024 * 1024
	listsMaxEntries  = 128
	listsMaxItemSize = 4 * 1024 * 1024

	detailsMaxBytes    = 16 * 1024 * 1024
	detailsMaxEntries  = 128
	detailsMaxItemSize = 2 * 1024 * 1024

	commentsMaxBytes    = 4 * 1024 * 1024
	commentsMaxEntries  = 128
	commentsMaxItemSize = 512 * 1024

	categoriesMaxBytes    = 1 * 1024 * 1024
	categoriesMaxEntries  = 128
	categoriesMaxItemSize = 128 * 1024

	cvIndexMaxBytes    = 1 * 1024 * 1024
	cvIndexMaxEntries  = 4
	cvIndexMaxItemSize = 512 * 1024

	cvDetailsMaxBytes    = 8 * 1024 * 1024
	cvDetailsMaxEntries  = 256
	cvDetailsMaxItemSize = 512 * 1024

	userProfilesMaxBytes    = 2 * 1024 * 1024
	userProfilesMaxEntries  = 2048
	userProfilesMaxItemSize = 4 * 1024
	defaultUserProfileL1TTL = 30 * time.Second

	mobileReleaseMaxBytes    = 256 * 1024
	mobileReleaseMaxEntries  = 4
	mobileReleaseMaxItemSize = 128 * 1024

	cvIndexCacheKey       = "index"
	mobileReleaseCacheKey = "android"

	ScopePostsLists   = "posts_lists"
	ScopePostDetail   = "post_detail"
	ScopePostsAll     = "posts_all"
	ScopeCommentsPost = "comments_post"
	ScopeCommentsAll  = "comments_all"
	ScopeCVIndex      = "cv_index"
	ScopeCVDetail     = "cv_detail"
	ScopeCVAll        = "cv_all"
	ScopeUserProfile  = "user_profile"
)

// CachedPayload holds pre-serialized public anonymous JSON bytes, a pre-computed weak ETag,
// lazy pre-compressed gzip/Brotli byte slices, and optional owner UUID metadata.
type CachedPayload struct {
	Body         []byte
	ETag         string
	OwnerIDs     []uuid.UUID
	HasOwnerMeta bool
	variants     *compressedVariants
}

// CachedCommentEntry holds pre-serialized anonymous comments JSON plus an optional raw value
// (e.g. cached comment docs) so authenticated viewers can compute hasLiked/isOwner without DB hits.
type CachedCommentEntry struct {
	AnonBody    []byte
	AnonETag    string
	RawValue    any
	AnonPayload *CachedPayload
}

type lruItem struct {
	key       string
	value     any
	size      int
	expiresAt int64 // unix nanos; 0 means no expiry
}

type boundedLRU struct {
	mu          sync.RWMutex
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
	nowNano := time.Now().UnixNano()
	c.mu.RLock()
	elem, ok := c.items[key]
	if !ok {
		c.mu.RUnlock()
		return nil, false
	}
	item := elem.Value.(*lruItem)
	if item.expiresAt != 0 && nowNano > item.expiresAt {
		c.mu.RUnlock()
		c.mu.Lock()
		if curElem, stillThere := c.items[key]; stillThere {
			curItem := curElem.Value.(*lruItem)
			if curItem.expiresAt != 0 && time.Now().UnixNano() > curItem.expiresAt {
				delete(c.items, key)
				c.ll.Remove(curElem)
				c.totalBytes -= curItem.size
			}
		}
		c.mu.Unlock()
		return nil, false
	}
	val := item.value
	needPromote := c.ll.Len() >= c.maxEntries/2 && elem != c.ll.Front()
	c.mu.RUnlock()

	if needPromote && c.mu.TryLock() {
		if curElem, stillThere := c.items[key]; stillThere {
			c.ll.MoveToFront(curElem)
		}
		c.mu.Unlock()
	}
	return val, true
}

func (c *boundedLRU) put(key string, value any, size int) {
	if c == nil || key == "" || size <= 0 || size > c.maxItemSize || size > c.maxBytes {
		return
	}
	var exp int64
	if c.ttl > 0 {
		exp = time.Now().Add(c.ttl).UnixNano()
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
	c.mu.RLock()
	n := c.ll.Len()
	c.mu.RUnlock()
	return n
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
	val         atomic.Uint64
	expiresNano atomic.Int64 // 0 means uninitialized
	mu          sync.Mutex
}

func (e *cachedEpoch) get(ctx context.Context, rc *redisclient.Client, key string, ttl time.Duration, onEpochChange func()) uint64 {
	if rc == nil {
		return 0
	}
	nowNano := time.Now().UnixNano()
	if exp := e.expiresNano.Load(); exp > 0 && nowNano < exp {
		return e.val.Load()
	}

	e.mu.Lock()
	if exp := e.expiresNano.Load(); exp > 0 && time.Now().UnixNano() < exp {
		v := e.val.Load()
		e.mu.Unlock()
		return v
	}
	prev := e.val.Load()
	wasInit := e.expiresNano.Load() != 0
	e.mu.Unlock()

	fresh, ok := redisclient.GetVersionFast(ctx, rc, key)
	if !ok {
		return prev
	}

	changed := false
	e.mu.Lock()
	if wasInit && fresh != e.val.Load() {
		changed = true
	}
	e.val.Store(fresh)
	e.expiresNano.Store(time.Now().Add(ttl).UnixNano())
	e.mu.Unlock()

	if changed && onEpochChange != nil {
		onEpochChange()
	}
	return fresh
}

func (e *cachedEpoch) set(ver uint64, ttl time.Duration) {
	e.mu.Lock()
	e.val.Store(ver)
	e.expiresNano.Store(time.Now().Add(ttl).UnixNano())
	e.mu.Unlock()
}

func (e *cachedEpoch) reset() {
	e.mu.Lock()
	e.expiresNano.Store(0)
	e.mu.Unlock()
}

// Cache coordinates bounded in-process L1 storage, singleflight coalescing, and Valkey epoch caching.
type Cache struct {
	lists         *boundedLRU
	details       *boundedLRU
	comments      *boundedLRU
	categories    *boundedLRU
	cvIndex       *boundedLRU
	cvDetails     *boundedLRU
	userProfiles  *boundedLRU
	mobileRelease *boundedLRU

	listEpoch     cachedEpoch
	detailEpoch   cachedEpoch
	commentsEpoch cachedEpoch
	versionTTL    time.Duration

	listSF          singleflight.Group
	detailSF        singleflight.Group
	commentsSF      singleflight.Group
	catSF           singleflight.Group
	cvIndexSF       singleflight.Group
	cvDetailSF      singleflight.Group
	mobileReleaseSF singleflight.Group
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
	profileTTL := defaultUserProfileL1TTL
	if l1TTL < profileTTL {
		profileTTL = l1TTL
	}
	return &Cache{
		lists:         newBoundedLRU(listsMaxBytes, listsMaxEntries, listsMaxItemSize, l1TTL),
		details:       newBoundedLRU(detailsMaxBytes, detailsMaxEntries, detailsMaxItemSize, l1TTL),
		comments:      newBoundedLRU(commentsMaxBytes, commentsMaxEntries, commentsMaxItemSize, l1TTL),
		categories:    newBoundedLRU(categoriesMaxBytes, categoriesMaxEntries, categoriesMaxItemSize, l1TTL),
		cvIndex:       newBoundedLRU(cvIndexMaxBytes, cvIndexMaxEntries, cvIndexMaxItemSize, l1TTL),
		cvDetails:     newBoundedLRU(cvDetailsMaxBytes, cvDetailsMaxEntries, cvDetailsMaxItemSize, l1TTL),
		userProfiles:  newBoundedLRU(userProfilesMaxBytes, userProfilesMaxEntries, userProfilesMaxItemSize, profileTTL),
		mobileRelease: newBoundedLRU(mobileReleaseMaxBytes, mobileReleaseMaxEntries, mobileReleaseMaxItemSize, l1TTL),
		versionTTL:    versionTTL,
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

func payloadAccountedSize(p CachedPayload) int {
	sz := len(p.Body) + len(p.ETag)
	if len(p.Body) >= minPrecompressBytes {
		// Reserve budget for lazily compressed gzip + Brotli variants (~1.5x-2x raw JSON max).
		sz += len(p.Body)
	}
	return sz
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
	p.ensureReady()
	c.lists.put(key, p, payloadAccountedSize(p))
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
	p.ensureReady()
	sz := payloadAccountedSize(p)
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
	if entry.AnonPayload == nil {
		p := NewCachedPayload(entry.AnonBody, entry.AnonETag)
		entry.AnonPayload = &p
	} else {
		entry.AnonPayload.ensureReady()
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
	p.ensureReady()
	c.categories.put(pattern, p, payloadAccountedSize(p))
}

func cvDetailKey(username string, includePosts bool) string {
	norm := strings.ToLower(strings.TrimSpace(username))
	if norm == "" {
		return ""
	}
	if includePosts {
		return norm + ":p1"
	}
	return norm + ":p0"
}

// GetCVIndex retrieves cached GET /api/cv payload from L1.
func (c *Cache) GetCVIndex() (CachedPayload, bool) {
	if c == nil {
		return CachedPayload{}, false
	}
	v, ok := c.cvIndex.get(cvIndexCacheKey)
	if !ok {
		return CachedPayload{}, false
	}
	p, ok := v.(CachedPayload)
	return p, ok
}

// PutCVIndex stores a pre-serialized GET /api/cv payload in L1.
func (c *Cache) PutCVIndex(p CachedPayload) {
	if c == nil || len(p.Body) == 0 {
		return
	}
	p.ensureReady()
	c.cvIndex.put(cvIndexCacheKey, p, payloadAccountedSize(p))
}

// GetCVDetail retrieves a cached public GET /api/cv/{username} payload from L1.
func (c *Cache) GetCVDetail(username string, includePosts bool) (CachedPayload, bool) {
	if c == nil {
		return CachedPayload{}, false
	}
	key := cvDetailKey(username, includePosts)
	if key == "" {
		return CachedPayload{}, false
	}
	v, ok := c.cvDetails.get(key)
	if !ok {
		return CachedPayload{}, false
	}
	p, ok := v.(CachedPayload)
	return p, ok
}

// PutCVDetail stores a pre-serialized public GET /api/cv/{username} payload in L1.
func (c *Cache) PutCVDetail(username string, includePosts bool, p CachedPayload) {
	if c == nil || len(p.Body) == 0 {
		return
	}
	key := cvDetailKey(username, includePosts)
	if key == "" {
		return
	}
	p.ensureReady()
	c.cvDetails.put(key, p, payloadAccountedSize(p))
}

// InvalidateCVIndex clears the cached public CV index from L1.
func (c *Cache) InvalidateCVIndex() {
	if c == nil {
		return
	}
	c.cvIndex.clear()
}

// InvalidateCVDetail evicts both includePosts=true and includePosts=false L1 entries for each username.
func (c *Cache) InvalidateCVDetail(usernames ...string) {
	if c == nil || len(usernames) == 0 {
		return
	}
	keys := make([]string, 0, len(usernames)*2)
	for _, u := range usernames {
		if k1 := cvDetailKey(u, true); k1 != "" {
			keys = append(keys, k1, cvDetailKey(u, false))
		}
	}
	c.cvDetails.delete(keys...)
}

// InvalidateCVAll clears both public CV index and all public CV detail entries from L1.
func (c *Cache) InvalidateCVAll() {
	if c == nil {
		return
	}
	c.cvIndex.clear()
	c.cvDetails.clear()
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

// GetUserProfile retrieves a cached user profile from short-TTL L1 storage.
func (c *Cache) GetUserProfile(userID uuid.UUID) (redisclient.CachedUserProfile, bool) {
	if c == nil || userID == uuid.Nil {
		return redisclient.CachedUserProfile{}, false
	}
	v, ok := c.userProfiles.get(userID.String())
	if !ok {
		return redisclient.CachedUserProfile{}, false
	}
	p, ok := v.(redisclient.CachedUserProfile)
	return p, ok
}

// PutUserProfile stores a user profile in short-TTL L1 storage.
func (c *Cache) PutUserProfile(p redisclient.CachedUserProfile) {
	if c == nil || p.ID == uuid.Nil {
		return
	}
	sz := 128 + len(p.Username) + len(p.Email) + len(p.FullName) + len(p.AvatarImageURL)
	c.userProfiles.put(p.ID.String(), p, sz)
}

// InvalidateUserProfile evicts cached L1 user profiles by UUID.
func (c *Cache) InvalidateUserProfile(userIDs ...uuid.UUID) {
	if c == nil || len(userIDs) == 0 {
		return
	}
	keys := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
		if id != uuid.Nil {
			keys = append(keys, id.String())
		}
	}
	c.userProfiles.delete(keys...)
}

// GetMobileRelease retrieves the cached precompressed Android release manifest from L1.
func (c *Cache) GetMobileRelease() (CachedPayload, bool) {
	if c == nil {
		return CachedPayload{}, false
	}
	v, ok := c.mobileRelease.get(mobileReleaseCacheKey)
	if !ok {
		return CachedPayload{}, false
	}
	p, ok := v.(CachedPayload)
	return p, ok
}

// PutMobileRelease stores the precompressed Android release manifest in L1.
func (c *Cache) PutMobileRelease(p CachedPayload) {
	if c == nil || len(p.Body) == 0 {
		return
	}
	p.ensureReady()
	c.mobileRelease.put(mobileReleaseCacheKey, p, payloadAccountedSize(p))
}

// InvalidateMobileRelease clears the cached Android release manifest from L1.
func (c *Cache) InvalidateMobileRelease() {
	if c == nil {
		return
	}
	c.mobileRelease.clear()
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
	c.cvIndex.clear()
	c.cvDetails.clear()
	c.userProfiles.clear()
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
	case ScopeCVIndex:
		c.InvalidateCVIndex()
	case ScopeCVDetail:
		c.InvalidateCVDetail(ev.Keys...)
	case ScopeCVAll:
		c.InvalidateCVAll()
	case ScopeUserProfile:
		if len(ev.Keys) == 0 {
			c.userProfiles.clear()
			return
		}
		c.userProfiles.delete(ev.Keys...)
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

// DoCVIndex coalesces concurrent uncached public CV index queries using singleflight.
func (c *Cache) DoCVIndex(ctx context.Context, fn func(context.Context) (CachedPayload, *apperr.AppError)) (CachedPayload, *apperr.AppError) {
	if c == nil {
		return fn(ctx)
	}
	return doCoalesced(ctx, &c.cvIndexSF, cvIndexCacheKey, fn)
}

// DoCVDetail coalesces concurrent uncached public CV detail queries using singleflight.
func (c *Cache) DoCVDetail(ctx context.Context, username string, includePosts bool, fn func(context.Context) (CachedPayload, *apperr.AppError)) (CachedPayload, *apperr.AppError) {
	if c == nil {
		return fn(ctx)
	}
	key := cvDetailKey(username, includePosts)
	return doCoalesced(ctx, &c.cvDetailSF, key, fn)
}

// DoMobileRelease coalesces concurrent uncached mobile release fetches using singleflight.
func (c *Cache) DoMobileRelease(ctx context.Context, fn func(context.Context) (CachedPayload, *apperr.AppError)) (CachedPayload, *apperr.AppError) {
	if c == nil {
		return fn(ctx)
	}
	return doCoalesced(ctx, &c.mobileReleaseSF, mobileReleaseCacheKey, fn)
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
