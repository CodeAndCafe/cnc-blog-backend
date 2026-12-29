package stickers

import (
	"bytes"
	"compress/gzip"
	"sync"

	"github.com/andybalholm/brotli"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
)

const maxCachedCatalogBaseURLs = 16

// CachedStickerCatalog holds pre-serialized JSON, weak ETag, and pre-compressed gzip/Brotli
// byte slices for GET /api/chat/stickers keyed by resolved CDN base URL.
type CachedStickerCatalog struct {
	Body       []byte
	ETag       string
	GzipBody   []byte
	BrotliBody []byte
}

var (
	catalogCacheMu sync.RWMutex
	catalogCache   = make(map[string]*CachedStickerCatalog, 4)
)

func buildCachedStickerCatalog(effectiveBase string) *CachedStickerCatalog {
	catalog := BuildStickerCatalogResponse(effectiveBase)
	body, err := apperr.MarshalJSONNoEscape(catalog)
	if err != nil {
		return nil
	}
	etag := apperr.ComputeWeakETag(body)

	var gzBuf bytes.Buffer
	if gw, gErr := gzip.NewWriterLevel(&gzBuf, 4); gErr == nil {
		_, wErr := gw.Write(body)
		cErr := gw.Close()
		if wErr != nil || cErr != nil {
			gzBuf.Reset()
		}
	}

	var brBuf bytes.Buffer
	bw := brotli.NewWriterLevel(&brBuf, 4)
	if _, wErr := bw.Write(body); wErr != nil || bw.Close() != nil {
		brBuf.Reset()
	}

	return &CachedStickerCatalog{
		Body:       body,
		ETag:       etag,
		GzipBody:   gzBuf.Bytes(),
		BrotliBody: brBuf.Bytes(),
	}
}

// GetCachedStickerCatalog returns the pre-serialized and pre-compressed static sticker catalog
// for baseURL, building and caching it once per distinct resolved CDN base URL.
func GetCachedStickerCatalog(baseURL string) *CachedStickerCatalog {
	effectiveBase := ResolveStickerBaseURL(baseURL)

	catalogCacheMu.RLock()
	cached := catalogCache[effectiveBase]
	catalogCacheMu.RUnlock()
	if cached != nil {
		return cached
	}

	built := buildCachedStickerCatalog(effectiveBase)
	if built == nil {
		return nil
	}

	catalogCacheMu.Lock()
	if existing := catalogCache[effectiveBase]; existing != nil {
		catalogCacheMu.Unlock()
		return existing
	}
	if len(catalogCache) >= maxCachedCatalogBaseURLs {
		catalogCache = make(map[string]*CachedStickerCatalog, 4)
	}
	catalogCache[effectiveBase] = built
	catalogCacheMu.Unlock()
	return built
}
