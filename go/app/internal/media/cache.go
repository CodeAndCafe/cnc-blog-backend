package media

import (
	"container/list"
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

const (
	// MaxCachedVariantBytes bounds the maximum size of a single cached variant (256 KiB).
	MaxCachedVariantBytes = 256 * 1024

	// DefaultLRUMaxBytes bounds total in-memory LRU variant storage (32 MiB).
	DefaultLRUMaxBytes = 32 * 1024 * 1024

	// DefaultLRUMaxEntries bounds total in-memory LRU variant count.
	DefaultLRUMaxEntries = 512

	// DefaultSourceLRUMaxBytes bounds in-memory raw source image caching across responsive widths (16 MiB).
	DefaultSourceLRUMaxBytes = 16 * 1024 * 1024

	// DefaultSourceLRUMaxEntries bounds raw source image entries held in RAM.
	DefaultSourceLRUMaxEntries = 32

	// MaxCachedSourceBytes bounds a single raw source image cached in RAM (4 MiB).
	MaxCachedSourceBytes = 4 * 1024 * 1024

	mediaSingleflightTimeout = 15 * time.Second

	variantCodecVersion byte = 1
	variantFormatJPEG   byte = 1
	variantFormatPNG    byte = 2
	variantFormatWebP   byte = 3
	variantFormatGIF    byte = 4
)

// CachedVariant stores a pre-encoded media variant ready to serve directly.
type CachedVariant struct {
	Data        []byte
	ContentType string
	ETag        string
}

func mimeToFormatCode(ct string) (byte, bool) {
	switch ct {
	case "image/jpeg":
		return variantFormatJPEG, true
	case "image/png":
		return variantFormatPNG, true
	case "image/webp":
		return variantFormatWebP, true
	case "image/gif":
		return variantFormatGIF, true
	default:
		return 0, false
	}
}

func formatCodeToMIME(code byte) (string, bool) {
	switch code {
	case variantFormatJPEG:
		return "image/jpeg", true
	case variantFormatPNG:
		return "image/png", true
	case variantFormatWebP:
		return "image/webp", true
	case variantFormatGIF:
		return "image/gif", true
	default:
		return "", false
	}
}

// EncodeCachedVariant serializes v into a compact binary envelope for Valkey/Redis storage.
func EncodeCachedVariant(v CachedVariant) ([]byte, bool) {
	if len(v.Data) == 0 || len(v.Data) > MaxCachedVariantBytes {
		return nil, false
	}
	code, ok := mimeToFormatCode(v.ContentType)
	if !ok {
		return nil, false
	}
	out := make([]byte, 2+len(v.Data))
	out[0] = variantCodecVersion
	out[1] = code
	copy(out[2:], v.Data)
	return out, true
}

// DecodeCachedVariant deserializes a binary envelope from Valkey/Redis into a CachedVariant.
func DecodeCachedVariant(raw []byte) (CachedVariant, bool) {
	if len(raw) < 3 || raw[0] != variantCodecVersion {
		return CachedVariant{}, false
	}
	ct, ok := formatCodeToMIME(raw[1])
	if !ok {
		return CachedVariant{}, false
	}
	data := make([]byte, len(raw)-2)
	copy(data, raw[2:])
	return CachedVariant{
		Data:        data,
		ContentType: ct,
		ETag:        apperr.ComputeWeakETag(data),
	}, true
}

type lruEntry struct {
	key     string
	variant CachedVariant
	size    int
}

// VariantLRU is a thread-safe, byte-bounded and entry-bounded in-memory LRU cache.
type VariantLRU struct {
	mu          sync.Mutex
	maxBytes    int
	maxEntries  int
	maxItemSize int
	totalBytes  int
	ll          *list.List
	items       map[string]*list.Element
}

// NewVariantLRU creates a bounded in-memory LRU cache.
func NewVariantLRU(maxBytes, maxEntries, maxItemSize int) *VariantLRU {
	if maxBytes <= 0 {
		maxBytes = DefaultLRUMaxBytes
	}
	if maxEntries <= 0 {
		maxEntries = DefaultLRUMaxEntries
	}
	if maxItemSize <= 0 {
		maxItemSize = MaxCachedVariantBytes
	}
	return &VariantLRU{
		maxBytes:    maxBytes,
		maxEntries:  maxEntries,
		maxItemSize: maxItemSize,
		ll:          list.New(),
		items:       make(map[string]*list.Element),
	}
}

// Get retrieves a cached variant and promotes it to MRU.
func (c *VariantLRU) Get(key string) (CachedVariant, bool) {
	if c == nil || key == "" {
		return CachedVariant{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.ll.MoveToFront(elem)
		return elem.Value.(*lruEntry).variant, true
	}
	return CachedVariant{}, false
}

// Put stores v under key if its payload size fits within maxItemSize and maxBytes.
func (c *VariantLRU) Put(key string, v CachedVariant) {
	if c == nil || key == "" || len(v.Data) == 0 || len(v.Data) > c.maxItemSize || len(v.Data) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	entrySize := len(v.Data)
	if elem, ok := c.items[key]; ok {
		ent := elem.Value.(*lruEntry)
		c.totalBytes -= ent.size
		ent.variant = v
		ent.size = entrySize
		c.totalBytes += entrySize
		c.ll.MoveToFront(elem)
		c.evictLocked()
		return
	}

	ent := &lruEntry{
		key:     key,
		variant: v,
		size:    entrySize,
	}
	elem := c.ll.PushFront(ent)
	c.items[key] = elem
	c.totalBytes += entrySize
	c.evictLocked()
}

// Len returns the current number of entries in the LRU cache.
func (c *VariantLRU) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

// TotalBytes returns the total payload bytes currently held in the LRU cache.
func (c *VariantLRU) TotalBytes() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalBytes
}

func (c *VariantLRU) evictLocked() {
	for c.ll.Len() > c.maxEntries || c.totalBytes > c.maxBytes {
		tail := c.ll.Back()
		if tail == nil {
			break
		}
		ent := tail.Value.(*lruEntry)
		delete(c.items, ent.key)
		c.ll.Remove(tail)
		c.totalBytes -= ent.size
	}
}

// VariantCache layers a fast in-memory VariantLRU over an optional Valkey/Redis cache
// (TTL = 7 days, max variant size = 256 KiB), plus singleflight coalescing and bounded raw source caching
// so multiple responsive widths (480w/800w/1200w) of the same S3 asset fetch S3 only once.
type VariantCache struct {
	lru       *VariantLRU
	sourceLRU *VariantLRU
	variantSF singleflight.Group
	sourceSF  singleflight.Group
}

// NewVariantCache builds a VariantCache using default bounded LRU limits.
func NewVariantCache() *VariantCache {
	return &VariantCache{
		lru:       NewVariantLRU(DefaultLRUMaxBytes, DefaultLRUMaxEntries, MaxCachedVariantBytes),
		sourceLRU: NewVariantLRU(DefaultSourceLRUMaxBytes, DefaultSourceLRUMaxEntries, MaxCachedSourceBytes),
	}
}

// Get checks in-memory LRU first, then Valkey/Redis (backfilling LRU on a Redis hit).
func (vc *VariantCache) Get(ctx context.Context, rc *redisclient.Client, key string) (CachedVariant, bool) {
	if vc == nil || key == "" {
		return CachedVariant{}, false
	}
	if v, ok := vc.lru.Get(key); ok {
		return v, true
	}
	if rc == nil {
		return CachedVariant{}, false
	}
	raw, ok := redisclient.GetBytesFast(ctx, rc, redisclient.KeyMediaVariant(key))
	if !ok {
		return CachedVariant{}, false
	}
	v, decoded := DecodeCachedVariant(raw)
	if !decoded {
		return CachedVariant{}, false
	}
	vc.lru.Put(key, v)
	return v, true
}

// Set stores v in the in-memory LRU and persists bounded variants (<= 256 KiB) to Valkey/Redis for 7 days.
func (vc *VariantCache) Set(ctx context.Context, rc *redisclient.Client, key string, v CachedVariant) {
	if vc == nil || key == "" || len(v.Data) == 0 || len(v.Data) > MaxCachedVariantBytes {
		return
	}
	vc.lru.Put(key, v)
	if rc == nil {
		return
	}
	encoded, ok := EncodeCachedVariant(v)
	if !ok {
		return
	}
	redisclient.SetBytes(ctx, rc, redisclient.KeyMediaVariant(key), encoded, redisclient.TTLMediaVariant)
}

// SetAsync stores v in the in-memory LRU immediately and persists to Valkey/Redis asynchronously
// so the HTTP hot path never blocks on network cache writes.
func (vc *VariantCache) SetAsync(rc *redisclient.Client, key string, v CachedVariant) {
	if vc == nil || key == "" || len(v.Data) == 0 || len(v.Data) > MaxCachedVariantBytes {
		return
	}
	vc.lru.Put(key, v)
	if rc == nil {
		return
	}
	encoded, ok := EncodeCachedVariant(v)
	if !ok {
		return
	}
	redisclient.SetBytesAsync(rc, redisclient.KeyMediaVariant(key), encoded, redisclient.TTLMediaVariant)
}

// DoVariant coalesces concurrent cache-miss image transformations for the same variant key.
func (vc *VariantCache) DoVariant(
	ctx context.Context,
	key string,
	fn func(context.Context) (CachedVariant, error),
) (CachedVariant, error) {
	if vc == nil || key == "" {
		return fn(ctx)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ch := vc.variantSF.DoChan(key, func() (any, error) {
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mediaSingleflightTimeout)
		defer cancel()
		return fn(sfCtx)
	})
	select {
	case <-ctx.Done():
		return CachedVariant{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return CachedVariant{}, res.Err
		}
		return res.Val.(CachedVariant), nil
	}
}

// GetOrFetchSource returns raw source image bytes from bounded in-memory LRU or coalesces
// concurrent upstream fetches (e.g. S3 GET) via singleflight.
func (vc *VariantCache) GetOrFetchSource(
	ctx context.Context,
	sourceKey string,
	fetchFn func(context.Context) ([]byte, error),
) ([]byte, error) {
	if vc == nil || vc.sourceLRU == nil || sourceKey == "" {
		return fetchFn(ctx)
	}
	if cached, ok := vc.sourceLRU.Get(sourceKey); ok {
		return cached.Data, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ch := vc.sourceSF.DoChan(sourceKey, func() (any, error) {
		if cached, ok := vc.sourceLRU.Get(sourceKey); ok {
			return cached.Data, nil
		}
		sfCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mediaSingleflightTimeout)
		defer cancel()
		raw, err := fetchFn(sfCtx)
		if err != nil {
			return nil, err
		}
		if len(raw) > 0 && len(raw) <= MaxCachedSourceBytes {
			vc.sourceLRU.Put(sourceKey, CachedVariant{Data: raw})
		}
		return raw, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.([]byte), nil
	}
}
