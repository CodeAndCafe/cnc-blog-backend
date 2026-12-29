package postcache

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
)

const (
	minPrecompressBytes       = 32
	precompressBrotliLevel    = 4
	precompressGzipLevel      = 4
	maxPooledCompressBufBytes = 256 * 1024
)

var (
	compressBufPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 4096))
		},
	}
	gzipCompressPool = sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, precompressGzipLevel)
			return w
		},
	}
	brotliCompressPool = sync.Pool{
		New: func() any {
			return brotli.NewWriterLevel(io.Discard, precompressBrotliLevel)
		},
	}
)

type compressedVariants struct {
	gzOnce sync.Once
	gzBody []byte
	brOnce sync.Once
	brBody []byte
}

func compressGzipBytes(src []byte) []byte {
	if len(src) < minPrecompressBytes {
		return nil
	}
	buf := compressBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	gw := gzipCompressPool.Get().(*gzip.Writer)
	gw.Reset(buf)
	_, wErr := gw.Write(src)
	cErr := gw.Close()
	gw.Reset(io.Discard)
	gzipCompressPool.Put(gw)

	var out []byte
	if wErr == nil && cErr == nil && buf.Len() > 0 {
		out = make([]byte, buf.Len())
		copy(out, buf.Bytes())
	}
	if buf.Cap() <= maxPooledCompressBufBytes {
		buf.Reset()
		compressBufPool.Put(buf)
	}
	return out
}

func compressBrotliBytes(src []byte) []byte {
	if len(src) < minPrecompressBytes {
		return nil
	}
	buf := compressBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	bw := brotliCompressPool.Get().(*brotli.Writer)
	bw.Reset(buf)
	_, wErr := bw.Write(src)
	cErr := bw.Close()
	bw.Reset(io.Discard)
	brotliCompressPool.Put(bw)

	var out []byte
	if wErr == nil && cErr == nil && buf.Len() > 0 {
		out = make([]byte, buf.Len())
		copy(out, buf.Bytes())
	}
	if buf.Cap() <= maxPooledCompressBufBytes {
		buf.Reset()
		compressBufPool.Put(buf)
	}
	return out
}

// NewCachedPayload builds a CachedPayload with a computed weak ETag, lazy pre-compression state,
// and optional deduplicated owner UUIDs for zero-marshal authenticated non-owner reads.
func NewCachedPayload(body []byte, etag string, ownerIDs ...uuid.UUID) CachedPayload {
	if etag == "" && len(body) > 0 {
		etag = apperr.ComputeWeakETag(body)
	}
	var owners []uuid.UUID
	if len(ownerIDs) > 0 {
		owners = make([]uuid.UUID, 0, len(ownerIDs))
		for _, id := range ownerIDs {
			if id == uuid.Nil {
				continue
			}
			dup := false
			for _, existing := range owners {
				if existing == id {
					dup = true
					break
				}
			}
			if !dup {
				owners = append(owners, id)
			}
		}
	}
	var variants *compressedVariants
	if len(body) >= minPrecompressBytes {
		variants = &compressedVariants{}
	}
	return CachedPayload{
		Body:     body,
		ETag:     etag,
		OwnerIDs: owners,
		variants: variants,
	}
}

func (p *CachedPayload) ensureReady() {
	if p == nil {
		return
	}
	if p.ETag == "" && len(p.Body) > 0 {
		p.ETag = apperr.ComputeWeakETag(p.Body)
	}
	if p.variants == nil && len(p.Body) >= minPrecompressBytes {
		p.variants = &compressedVariants{}
	}
}

// GzipBytes lazily compresses Body once and returns the shared immutable gzip bytes (or nil if < 32 B).
func (p CachedPayload) GzipBytes() []byte {
	if len(p.Body) < minPrecompressBytes {
		return nil
	}
	if p.variants == nil {
		return compressGzipBytes(p.Body)
	}
	p.variants.gzOnce.Do(func() {
		p.variants.gzBody = compressGzipBytes(p.Body)
	})
	return p.variants.gzBody
}

// BrotliBytes lazily compresses Body once and returns the shared immutable Brotli bytes (or nil if < 32 B).
func (p CachedPayload) BrotliBytes() []byte {
	if len(p.Body) < minPrecompressBytes {
		return nil
	}
	if p.variants == nil {
		return compressBrotliBytes(p.Body)
	}
	p.variants.brOnce.Do(func() {
		p.variants.brBody = compressBrotliBytes(p.Body)
	})
	return p.variants.brBody
}

// Precompress warms both gzip and Brotli variants immediately (useful for static or warmed payloads).
func (p CachedPayload) Precompress() {
	_ = p.GzipBytes()
	_ = p.BrotliBytes()
}

// ContainsOwner reports whether id appears in OwnerIDs.
func (p CachedPayload) ContainsOwner(id uuid.UUID) bool {
	if id == uuid.Nil || len(p.OwnerIDs) == 0 {
		return false
	}
	for _, owner := range p.OwnerIDs {
		if owner == id {
			return true
		}
	}
	return false
}

// HasKnownOwners reports whether OwnerIDs metadata was populated on this payload.
// When HasOwnerMeta is true and ContainsOwner(viewer) is false, an authenticated non-owner can safely
// receive the pre-serialized/pre-compressed anonymous payload with Cache-Control: private, no-store.
func (p CachedPayload) HasKnownOwners() bool {
	return p.HasOwnerMeta
}

// NewOwnedCachedPayload builds a CachedPayload with explicit HasOwnerMeta=true so callers can
// safely distinguish "known zero owners" from "owner metadata not populated".
func NewOwnedCachedPayload(body []byte, etag string, ownerIDs []uuid.UUID) CachedPayload {
	p := NewCachedPayload(body, etag, ownerIDs...)
	p.HasOwnerMeta = true
	return p
}

// ExtractPostListOwners parses only the user_id fields from a cached posts-list JSON body
// once on L2->L1 backfill so authenticated non-owner readers hit the precompressed L1 fast path.
func ExtractPostListOwners(body []byte) ([]uuid.UUID, bool) {
	var parsed struct {
		Posts []struct {
			UserID *string `json:"user_id"`
		} `json:"posts"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, false
	}
	if len(parsed.Posts) == 0 {
		return nil, true
	}
	owners := make([]uuid.UUID, 0, len(parsed.Posts))
	for i := range parsed.Posts {
		if parsed.Posts[i].UserID == nil || *parsed.Posts[i].UserID == "" {
			continue
		}
		if id, err := uuid.Parse(*parsed.Posts[i].UserID); err == nil && id != uuid.Nil {
			owners = append(owners, id)
		}
	}
	return owners, true
}

// ExtractPostDetailOwners parses only the top-level user_id field from a cached post-detail JSON body
// once on L2->L1 backfill so authenticated non-owner readers hit the precompressed L1 fast path.
func ExtractPostDetailOwners(body []byte) ([]uuid.UUID, bool) {
	var parsed struct {
		UserID *string `json:"user_id"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, false
	}
	if parsed.UserID == nil || *parsed.UserID == "" {
		return nil, true
	}
	id, err := uuid.Parse(*parsed.UserID)
	if err != nil || id == uuid.Nil {
		return nil, true
	}
	return []uuid.UUID{id}, true
}
