// Package media provides pure-Go on-the-fly image resizing, format optimization
// (JPEG, PNG, lossless WebP), avatar upload dimension capping, SSRF-safe first-party
// media URL validation, and two-tier (in-memory LRU + Valkey/Redis) variant caching.
package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"runtime"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/HugoSmits86/nativewebp"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
)

const (
	// CacheControlImmutable is the 1-year immutable Cache-Control header for static and transformed images.
	CacheControlImmutable = "public, max-age=31536000, immutable"

	// MinQuality is the minimum accepted image encoding quality.
	MinQuality = 60

	// MaxQuality is the maximum accepted image encoding quality.
	MaxQuality = 90

	// DefaultQuality is the default image encoding quality when q is omitted.
	DefaultQuality = 82

	// AvatarUploadQuality is the JPEG quality used when downscaling oversized opaque avatars on upload.
	AvatarUploadQuality = 85

	// MaxAvatarUploadDimension caps newly uploaded avatar width and height to 512x512.
	MaxAvatarUploadDimension = 512

	// MaxSourceBytes caps raw source image bytes read for on-the-fly resizing (20 MiB).
	MaxSourceBytes = 20 * 1024 * 1024

	// MaxSourceDimension caps source image width or height to defend against decompression bombs.
	MaxSourceDimension = 8192

	// MaxSourcePixels caps total source pixel count (36 MP) to bound peak decode memory.
	MaxSourcePixels = 36_000_000

	// MaxWidthBucket is the largest allowed output width bucket.
	MaxWidthBucket = 1200

	// maxOpaqueWebPPixels bounds when lossless VP8L WebP is considered for small flat opaque graphics.
	maxOpaqueWebPPixels = 640 * 480

	// maxTransparentWebPPixels bounds when lossless VP8L WebP is tried for transparent images.
	maxTransparentWebPPixels = 800 * 800
)

var (
	// WidthBuckets is the fixed allowlist of safe output widths to prevent cache-busting DoS.
	WidthBuckets = []int{48, 64, 96, 128, 320, 480, 640, 800, 1200}

	// ErrUnsupportedImage indicates the input bytes are not a supported raster image (JPEG, PNG, WebP, GIF).
	ErrUnsupportedImage = errors.New("unsupported or invalid raster image")

	// ErrImageTooLarge indicates the source image exceeds byte or pixel safety limits.
	ErrImageTooLarge = errors.New("source image exceeds maximum allowed dimensions or size")

	// mediaTransformSem bounds concurrent full-image decode/resize/encode operations
	// to cap peak RGBA heap spikes under cold bursts.
	mediaTransformSem = make(chan struct{}, defaultMediaConcurrency())
)

func defaultMediaConcurrency() int {
	n := runtime.GOMAXPROCS(0)
	if n < 2 {
		return 2
	}
	if n > 4 {
		return 4
	}
	return n
}

func acquireMediaSlot(ctx context.Context) error {
	if ctx == nil {
		mediaTransformSem <- struct{}{}
		return nil
	}
	select {
	case mediaTransformSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releaseMediaSlot() {
	<-mediaTransformSem
}

// TransformedImage holds an encoded image variant and its HTTP metadata.
type TransformedImage struct {
	Data        []byte
	ContentType string
	ETag        string
	Width       int
	Height      int
}

// SnapWidth snaps a requested positive pixel width into the fixed WidthBuckets slice.
// Values below the smallest bucket clamp to 48; values above the largest clamp to 1200;
// intermediate values snap upward to the nearest bucket so images are never overly soft.
func SnapWidth(requested int) int {
	if requested <= WidthBuckets[0] {
		return WidthBuckets[0]
	}
	for _, b := range WidthBuckets {
		if requested <= b {
			return b
		}
	}
	return WidthBuckets[len(WidthBuckets)-1]
}

// ParseWidthParam parses the optional ?w=<width> query parameter.
// Returns (0, false, true) when empty/omitted; (snapped, true, true) when valid positive integer;
// and (0, true, false) when present but malformed or non-positive.
func ParseWidthParam(raw string) (width int, provided bool, valid bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false, true
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed <= 0 {
		return 0, true, false
	}
	return SnapWidth(parsed), true, true
}

// ParseQualityParam parses the optional ?q=<quality> query parameter, defaulting to DefaultQuality (82)
// and clamping all parsed integer values to [MinQuality, MaxQuality] (60..90).
func ParseQualityParam(raw string) int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultQuality
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil {
		return DefaultQuality
	}
	return ClampQuality(parsed)
}

// ClampQuality clamps q into [MinQuality, MaxQuality].
func ClampQuality(q int) int {
	if q < MinQuality {
		return MinQuality
	}
	if q > MaxQuality {
		return MaxQuality
	}
	return q
}

// AcceptsWebP reports whether the HTTP Accept header explicitly advertises image/webp with q > 0.
func AcceptsWebP(acceptHeader string) bool {
	if acceptHeader == "" {
		return false
	}
	for _, part := range strings.Split(acceptHeader, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		mediaType, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(mediaType), "image/webp") {
			continue
		}
		q := 1.0
		if params != "" {
			for _, p := range strings.Split(params, ";") {
				pk, pv, ok := strings.Cut(strings.TrimSpace(p), "=")
				if ok && strings.EqualFold(strings.TrimSpace(pk), "q") {
					if parsed, err := strconv.ParseFloat(strings.TrimSpace(pv), 64); err == nil {
						q = parsed
					}
				}
			}
		}
		if q > 0 {
			return true
		}
	}
	return false
}

// HasTransparency reports whether img contains any pixel with alpha < 100%.
func HasTransparency(img image.Image) bool {
	if img == nil {
		return false
	}
	type opaquer interface {
		Opaque() bool
	}
	if op, ok := img.(opaquer); ok {
		return !op.Opaque()
	}
	bounds := img.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a < 0xffff {
				return true
			}
		}
	}
	return false
}

func looksLikeActiveMarkup(data []byte) bool {
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	limit := len(trimmed)
	if limit > 512 {
		limit = 512
	}
	prefix := trimmed[:limit]
	if !utf8.Valid(prefix) {
		return false
	}
	head := strings.ToLower(strings.TrimLeftFunc(string(prefix), unicode.IsSpace))
	return strings.HasPrefix(head, "<svg") ||
		(strings.HasPrefix(head, "<?xml") && strings.Contains(head, "<svg")) ||
		strings.HasPrefix(head, "<!doctype html") ||
		strings.HasPrefix(head, "<html") ||
		strings.HasPrefix(head, "<script")
}

func formatToMIME(format string) string {
	switch strings.ToLower(format) {
	case "jpeg", "jpg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	default:
		return ""
	}
}

func scaleImage(src image.Image, newW, newH int, transparent bool) image.Image {
	rect := image.Rect(0, 0, newW, newH)
	if transparent {
		dst := image.NewNRGBA(rect)
		xdraw.BiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Src, nil)
		return dst
	}
	dst := image.NewRGBA(rect)
	xdraw.BiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Src, nil)
	return dst
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.DefaultCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// shouldTryLosslessWebP samples a tiny 16x16 grid (<10 microseconds) to decide whether
// pure-Go lossless VP8L WebP is likely to beat JPEG on an opaque image.
// Decoded JPEGs and noisy/gradient photographs never compress smaller as lossless VP8L,
// whereas flat diagrams and solid UI cards have few unique colors and high adjacent-pixel runs.
func shouldTryLosslessWebP(img image.Image, decodedFmt string) bool {
	if strings.EqualFold(decodedFmt, "jpeg") || strings.EqualFold(decodedFmt, "jpg") {
		return false
	}
	if img == nil {
		return false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return false
	}
	const grid = 16
	stepX := max(1, w/grid)
	stepY := max(1, h/grid)

	unique := make(map[uint32]struct{}, 96)
	adjTotal := 0
	adjEqual := 0

	for sy := 0; sy < grid; sy++ {
		y := b.Min.Y + sy*stepY
		if y >= b.Max.Y {
			break
		}
		for sx := 0; sx < grid; sx++ {
			x := b.Min.X + sx*stepX
			if x >= b.Max.X {
				break
			}
			r, g, bl, _ := img.At(x, y).RGBA()
			key := ((r >> 8) << 16) | ((g >> 8) << 8) | (bl >> 8)
			unique[key] = struct{}{}
			if x+1 < b.Max.X {
				r2, g2, b2, _ := img.At(x+1, y).RGBA()
				key2 := ((r2 >> 8) << 16) | ((g2 >> 8) << 8) | (b2 >> 8)
				adjTotal++
				if key == key2 {
					adjEqual++
				}
			}
		}
	}
	return len(unique) <= 48 && adjTotal > 0 && adjEqual*100 >= adjTotal*70
}

func encodeWebP(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := nativewebp.Encode(&buf, img, &nativewebp.Options{
		UseExtendedFormat: false,
		CompressionLevel:  nativewebp.DefaultCompression,
	}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// TransformImage decodes srcBytes, optionally downscales to targetWidth (never upscaling past
// the source width), and encodes an optimized image variant respecting transparency and WebP support.
// If targetWidth <= 0, the source dimensions are preserved (while still optimizing format).
func TransformImage(srcBytes []byte, targetWidth int, quality int, acceptWebP bool) (TransformedImage, error) {
	return TransformImageContext(context.Background(), srcBytes, targetWidth, quality, acceptWebP)
}

// TransformImageContext behaves identically to TransformImage while honoring ctx cancellation
// when waiting for the global bounded media transform concurrency semaphore.
func TransformImageContext(ctx context.Context, srcBytes []byte, targetWidth int, quality int, acceptWebP bool) (TransformedImage, error) {
	if len(srcBytes) == 0 {
		return TransformedImage{}, ErrUnsupportedImage
	}
	if len(srcBytes) > MaxSourceBytes {
		return TransformedImage{}, ErrImageTooLarge
	}
	if looksLikeActiveMarkup(srcBytes) {
		return TransformedImage{}, ErrUnsupportedImage
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(srcBytes))
	if err != nil {
		return TransformedImage{}, fmt.Errorf("%w: %v", ErrUnsupportedImage, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return TransformedImage{}, ErrUnsupportedImage
	}
	if cfg.Width > MaxSourceDimension || cfg.Height > MaxSourceDimension ||
		int64(cfg.Width)*int64(cfg.Height) > MaxSourcePixels {
		return TransformedImage{}, ErrImageTooLarge
	}

	if err := acquireMediaSlot(ctx); err != nil {
		return TransformedImage{}, err
	}
	defer releaseMediaSlot()

	// Preserve animated GIFs untouched so animation frames are not lost.
	if format == "gif" {
		if g, gErr := gif.DecodeAll(bytes.NewReader(srcBytes)); gErr == nil && len(g.Image) > 1 {
			cp := make([]byte, len(srcBytes))
			copy(cp, srcBytes)
			return TransformedImage{
				Data:        cp,
				ContentType: "image/gif",
				ETag:        apperr.ComputeWeakETag(cp),
				Width:       cfg.Width,
				Height:      cfg.Height,
			}, nil
		}
	}

	srcImg, decodedFmt, err := image.Decode(bytes.NewReader(srcBytes))
	if err != nil {
		return TransformedImage{}, fmt.Errorf("%w: %v", ErrUnsupportedImage, err)
	}
	if decodedFmt == "" {
		decodedFmt = format
	}

	srcBounds := srcImg.Bounds()
	srcW := srcBounds.Dx()
	srcH := srcBounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return TransformedImage{}, ErrUnsupportedImage
	}

	q := ClampQuality(quality)
	newW := srcW
	newH := srcH
	resized := false
	if targetWidth > 0 && targetWidth < srcW {
		newW = targetWidth
		newH = int(math.Round(float64(srcH) * float64(newW) / float64(srcW)))
		if newH < 1 {
			newH = 1
		}
		resized = true
	}

	transparent := HasTransparency(srcImg)
	outImg := srcImg
	if resized {
		outImg = scaleImage(srcImg, newW, newH, transparent)
	}

	var bestBytes []byte
	var bestCT string

	if transparent {
		// Avoid wasteful serial PNG + VP8L WebP double-encoding and skip slow pure-Go VP8L
		// on complex/gradient transparent images where stdlib PNG is 4x-6x faster and uses ~3x less RAM.
		if acceptWebP && int64(newW)*int64(newH) <= maxTransparentWebPPixels && shouldTryLosslessWebP(outImg, decodedFmt) {
			if webpBytes, wErr := encodeWebP(outImg); wErr == nil && len(webpBytes) > 0 {
				bestBytes = webpBytes
				bestCT = "image/webp"
			}
		}
		if len(bestBytes) == 0 {
			pngBytes, pErr := encodePNG(outImg)
			if pErr != nil {
				return TransformedImage{}, pErr
			}
			bestBytes = pngBytes
			bestCT = "image/png"
		}
	} else {
		jpgBytes, jErr := encodeJPEG(outImg, q)
		if jErr != nil {
			return TransformedImage{}, jErr
		}
		bestBytes = jpgBytes
		bestCT = "image/jpeg"

		// For flat/diagram covers (e.g. code cards or solid UI graphics), pure-Go VP8L WebP
		// can be both sharper and smaller than JPEG; adopt it strictly when smaller, and skip
		// expensive lossless VP8L encoding on photographic/gradient covers.
		if acceptWebP && int64(newW)*int64(newH) <= maxOpaqueWebPPixels && shouldTryLosslessWebP(outImg, decodedFmt) {
			if webpBytes, wErr := encodeWebP(outImg); wErr == nil && len(webpBytes) > 0 && len(webpBytes) < len(bestBytes) {
				bestBytes = webpBytes
				bestCT = "image/webp"
			}
		}
	}

	// If no resize occurred and the original source is already smaller (and client-compatible),
	// keep the original bytes to avoid unnecessary recompression bloat.
	if !resized && len(srcBytes) <= len(bestBytes) {
		origMIME := formatToMIME(decodedFmt)
		clientAcceptsOrig := origMIME == "image/jpeg" || origMIME == "image/png" || origMIME == "image/gif" ||
			(origMIME == "image/webp" && acceptWebP)
		if clientAcceptsOrig {
			cp := make([]byte, len(srcBytes))
			copy(cp, srcBytes)
			bestBytes = cp
			bestCT = origMIME
		}
	}

	return TransformedImage{
		Data:        bestBytes,
		ContentType: bestCT,
		ETag:        apperr.ComputeWeakETag(bestBytes),
		Width:       newW,
		Height:      newH,
	}, nil
}

// CapAvatarUpload downscales newly uploaded avatar images so neither width nor height
// exceeds maxDim (default MaxAvatarUploadDimension = 512), preserving aspect ratio and
// transparency. Non-decodable payloads, animated GIFs, or images already within maxDim
// are returned untouched with resized=false.
func CapAvatarUpload(srcBytes []byte, maxDim int) (data []byte, contentType string, ext string, resized bool) {
	if maxDim <= 0 {
		maxDim = MaxAvatarUploadDimension
	}
	if len(srcBytes) == 0 || len(srcBytes) > MaxSourceBytes || looksLikeActiveMarkup(srcBytes) {
		return srcBytes, "", "", false
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(srcBytes))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return srcBytes, "", "", false
	}
	if cfg.Width <= maxDim && cfg.Height <= maxDim {
		return srcBytes, "", "", false
	}
	if cfg.Width > MaxSourceDimension || cfg.Height > MaxSourceDimension ||
		int64(cfg.Width)*int64(cfg.Height) > MaxSourcePixels {
		return srcBytes, "", "", false
	}

	_ = acquireMediaSlot(nil)
	defer releaseMediaSlot()

	if format == "gif" {
		if g, gErr := gif.DecodeAll(bytes.NewReader(srcBytes)); gErr == nil && len(g.Image) > 1 {
			return srcBytes, "", "", false
		}
	}

	srcImg, _, err := image.Decode(bytes.NewReader(srcBytes))
	if err != nil {
		return srcBytes, "", "", false
	}

	srcW := srcImg.Bounds().Dx()
	srcH := srcImg.Bounds().Dy()
	if srcW <= maxDim && srcH <= maxDim {
		return srcBytes, "", "", false
	}

	var newW, newH int
	if srcW >= srcH {
		newW = maxDim
		newH = int(math.Round(float64(srcH) * float64(maxDim) / float64(srcW)))
	} else {
		newH = maxDim
		newW = int(math.Round(float64(srcW) * float64(maxDim) / float64(srcH)))
	}
	if newW < 1 {
		newW = 1
	}
	if newH < 1 {
		newH = 1
	}

	transparent := HasTransparency(srcImg)
	scaled := scaleImage(srcImg, newW, newH, transparent)

	if transparent {
		encoded, encErr := encodePNG(scaled)
		if encErr != nil {
			return srcBytes, "", "", false
		}
		return encoded, "image/png", "png", true
	}

	encoded, encErr := encodeJPEG(scaled, AvatarUploadQuality)
	if encErr != nil {
		return srcBytes, "", "", false
	}
	return encoded, "image/jpeg", "jpg", true
}
