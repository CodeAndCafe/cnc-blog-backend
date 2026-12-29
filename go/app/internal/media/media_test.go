package media

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

// makeRealisticPhotoJPEG generates a richly textured w x h opaque JPEG (smooth gradients + fine noise)
// that produces realistic photographic byte sizes (comparable to 2048x2048 avatars).
func makeRealisticPhotoJPEG(t *testing.T, w, h, quality int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var seed uint32 = 0x12345678
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			seed = seed*1664525 + 1013904223
			noise := int((seed >> 24) & 0x3f)
			r := uint8((x*255/max(1, w-1) + noise) % 256)
			g := uint8((y*255/max(1, h-1) + (noise / 2)) % 256)
			b := uint8((int(127+100*math.Sin(float64(x+y)/37.0)) + noise) % 256)
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

// makeOpaqueBlogCoverPNG generates an opaque 1007x630 PNG with gradients and crisp card shapes.
func makeOpaqueBlogCoverPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var seed uint32 = 0x87654321
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			seed = seed*1664525 + 1013904223
			grain := int((seed >> 28) & 0x0f)
			r := uint8(min(255, 24+(x*90/max(1, w))+grain))
			g := uint8(min(255, 42+(y*120/max(1, h))+grain))
			b := uint8(min(255, 96+((x+y)*60/max(1, w+h))+grain))
			if x > w/6 && x < 5*w/6 && y > h/5 && y < 4*h/5 {
				r = uint8(min(255, int(r)+40))
				g = uint8(min(255, int(g)+35))
			}
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// makeFlatDiagramPNG generates a flat-color graphic PNG where lossless VP8L WebP beats JPEG.
func makeFlatDiagramPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{R: 15, G: 23, B: 42, A: 255}
	box := color.RGBA{R: 56, G: 189, B: 248, A: 255}
	accent := color.RGBA{R: 248, G: 250, B: 252, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := bg
			if x >= 40 && x < w-40 && y >= 40 && y < h-40 {
				c = box
			}
			if x >= 120 && x < w-120 && y >= 100 && y < h-100 {
				c = accent
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// makeTransparentPNG generates a w x h PNG with real transparency around a centered opaque badge.
func makeTransparentPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	cx, cy := float64(w)/2.0, float64(h)/2.0
	rad := float64(min(w, h)) * 0.35
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dx := float64(x) - cx
			dy := float64(y) - cy
			if dx*dx+dy*dy <= rad*rad {
				img.SetNRGBA(x, y, color.NRGBA{R: 37, G: 99, B: 235, A: 255})
			} else {
				img.SetNRGBA(x, y, color.NRGBA{R: 0, G: 0, B: 0, A: 0})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestSnapWidthAndParamsAndAcceptWebP(t *testing.T) {
	widthCases := [][2]int{
		{1, 48},
		{22, 48},
		{48, 48},
		{49, 64},
		{64, 64},
		{90, 96},
		{96, 96},
		{100, 128},
		{128, 128},
		{200, 320},
		{320, 320},
		{407, 480},
		{480, 480},
		{600, 640},
		{640, 640},
		{737, 800},
		{800, 800},
		{1007, 1200},
		{1200, 1200},
		{4096, 1200},
	}
	for _, tc := range widthCases {
		if got := SnapWidth(tc[0]); got != tc[1] {
			t.Errorf("SnapWidth(%d) = %d, want %d", tc[0], got, tc[1])
		}
	}

	if w, prov, ok := ParseWidthParam(""); w != 0 || prov || !ok {
		t.Fatalf("ParseWidthParam empty = (%d, %v, %v)", w, prov, ok)
	}
	if w, prov, ok := ParseWidthParam("96"); w != 96 || !prov || !ok {
		t.Fatalf("ParseWidthParam(96) = (%d, %v, %v)", w, prov, ok)
	}
	for _, bad := range []string{"0", "-48", "abc", "96px"} {
		if _, prov, ok := ParseWidthParam(bad); !prov || ok {
			t.Errorf("ParseWidthParam(%q) expected invalid, got prov=%v ok=%v", bad, prov, ok)
		}
	}

	if got := ParseQualityParam(""); got != DefaultQuality {
		t.Errorf("empty q = %d, want %d", got, DefaultQuality)
	}
	if got := ParseQualityParam("10"); got != MinQuality {
		t.Errorf("low q = %d, want %d", got, MinQuality)
	}
	if got := ParseQualityParam("100"); got != MaxQuality {
		t.Errorf("high q = %d, want %d", got, MaxQuality)
	}
	if got := ParseQualityParam("75"); got != 75 {
		t.Errorf("mid q = %d, want 75", got)
	}
	if got := ParseQualityParam("bad"); got != DefaultQuality {
		t.Errorf("invalid q = %d, want %d", got, DefaultQuality)
	}

	if !AcceptsWebP("image/avif,image/webp,image/apng,*/*;q=0.8") {
		t.Error("expected AcceptsWebP true for modern browser Accept header")
	}
	if !AcceptsWebP("IMAGE/WEBP; q=0.9") {
		t.Error("expected AcceptsWebP true for uppercase with q=0.9")
	}
	if AcceptsWebP("image/webp;q=0, image/png") {
		t.Error("expected AcceptsWebP false when q=0")
	}
	if AcceptsWebP("*/*") || AcceptsWebP("image/jpeg, image/png") || AcceptsWebP("") {
		t.Error("expected AcceptsWebP false when image/webp is not explicitly advertised")
	}
}

func TestValidateAndResolveMediaURLSSRFAllowlist(t *testing.T) {
	cfg := &config.AppConfig{
		S3: &config.S3Config{
			PublicURL: "https://s3.codeandcafe.com/cnc-blog",
			Bucket:    "cnc-blog",
		},
	}

	// Allowed first-party URLs.
	s3Res, status, msg := ValidateAndResolveMediaURL("https://s3.codeandcafe.com/cnc-blog/blog/images/1700-my%20cover.png", cfg)
	if status != 0 || s3Res.Kind != SourceS3Object || s3Res.S3Bucket != "cnc-blog" || s3Res.S3Key != "blog/images/1700-my cover.png" {
		t.Fatalf("allowed S3 URL failed: res=%+v status=%d msg=%q", s3Res, status, msg)
	}
	if s3Res.CanonicalURL != "https://s3.codeandcafe.com/cnc-blog/blog/images/1700-my%20cover.png" {
		t.Fatalf("unexpected canonical S3 URL: %q", s3Res.CanonicalURL)
	}

	apiRes, status, msg := ValidateAndResolveMediaURL("https://api.codeandcafe.com/images/1796580959844-hieulm-avatar.jpg", cfg)
	if status != 0 || apiRes.Kind != SourceLocalImage || apiRes.LocalRelPath != "1796580959844-hieulm-avatar.jpg" {
		t.Fatalf("allowed API URL failed: res=%+v status=%d msg=%q", apiRes, status, msg)
	}

	// Blocked SSRF, scheme, host, port, IP, bucket, traversal, and query cases.
	blocked := []struct {
		url      string
		wantCode int
	}{
		{"", http.StatusBadRequest},
		{"not-a-url", http.StatusForbidden},
		{"http://s3.codeandcafe.com/cnc-blog/blog/images/a.png", http.StatusForbidden},
		{"http://api.codeandcafe.com/images/a.jpg", http.StatusForbidden},
		{"file:///etc/passwd", http.StatusForbidden},
		{"gopher://127.0.0.1:6379/_INFO", http.StatusForbidden},
		{"https://evil.com/cnc-blog/blog/images/a.png", http.StatusForbidden},
		{"https://s3.codeandcafe.com.evil.com/cnc-blog/a.png", http.StatusForbidden},
		{"https://s3.codeandcafe.com@evil.com/cnc-blog/a.png", http.StatusForbidden},
		{"https://s3.codeandcafe.com:8443/cnc-blog/a.png", http.StatusForbidden},
		{"https://127.0.0.1/cnc-blog/a.png", http.StatusForbidden},
		{"https://169.254.169.254/latest/meta-data/", http.StatusForbidden},
		{"https://[::1]/images/a.jpg", http.StatusForbidden},
		{"https://localhost/images/a.jpg", http.StatusForbidden},
		{"https://s3.codeandcafe.com/other-bucket/a.png", http.StatusForbidden},
		{"https://api.codeandcafe.com/api/users/profile", http.StatusForbidden},
		{"https://s3.codeandcafe.com/cnc-blog/../secret.png", http.StatusBadRequest},
		{"https://s3.codeandcafe.com/cnc-blog/%2e%2e/secret.png", http.StatusBadRequest},
		{"https://s3.codeandcafe.com/cnc-blog/%252e%252e/secret.png", http.StatusBadRequest},
		{"https://s3.codeandcafe.com/cnc-blog/.env", http.StatusBadRequest},
		{"https://api.codeandcafe.com/images/../.env", http.StatusBadRequest},
		{"https://api.codeandcafe.com/images/a.jpg?sig=1", http.StatusBadRequest},
		{"https://api.codeandcafe.com/images/a.jpg#frag", http.StatusBadRequest},
		{"https://api.codeandcafe.com/images/a%5cb.jpg", http.StatusBadRequest},
		{"https://api.codeandcafe.com/images/a%00.jpg", http.StatusBadRequest},
	}

	for _, tc := range blocked {
		_, code, _ := ValidateAndResolveMediaURL(tc.url, cfg)
		if code != tc.wantCode {
			t.Errorf("ValidateAndResolveMediaURL(%q) status = %d, want %d", tc.url, code, tc.wantCode)
		}
	}
}

func TestTransformImageOpaqueTransparentAndByteReductionBenchmark(t *testing.T) {
	// 1. 2048x2048 opaque JPEG avatar -> 96x96 (massive byte reduction).
	avatarOrig := makeRealisticPhotoJPEG(t, 2048, 2048, 92)
	avatarResized, err := TransformImage(avatarOrig, 96, DefaultQuality, true)
	if err != nil {
		t.Fatalf("TransformImage avatar: %v", err)
	}
	if avatarResized.Width != 96 || avatarResized.Height != 96 {
		t.Fatalf("avatar dims = %dx%d, want 96x96", avatarResized.Width, avatarResized.Height)
	}
	if avatarResized.ContentType != "image/jpeg" {
		t.Fatalf("avatar content-type = %q, want image/jpeg", avatarResized.ContentType)
	}
	if !strings.HasPrefix(avatarResized.ETag, `W/"`) {
		t.Fatalf("expected weak ETag, got %q", avatarResized.ETag)
	}
	if len(avatarResized.Data) >= len(avatarOrig)/20 {
		t.Fatalf("expected >95%% avatar reduction: orig=%d resized=%d", len(avatarOrig), len(avatarResized.Data))
	}
	t.Logf("BENCHMARK avatar 2048x2048 JPEG -> 96x96 %s: %d bytes -> %d bytes (%.2f%% smaller)",
		avatarResized.ContentType, len(avatarOrig), len(avatarResized.Data),
		100.0*(1.0-float64(len(avatarResized.Data))/float64(len(avatarOrig))))

	// 2. 1007x630 opaque PNG blog cover -> 480x300 JPEG/WebP.
	coverOrig := makeOpaqueBlogCoverPNG(t, 1007, 630)
	coverResized, err := TransformImage(coverOrig, 480, DefaultQuality, true)
	if err != nil {
		t.Fatalf("TransformImage cover: %v", err)
	}
	if coverResized.Width != 480 || coverResized.Height != 300 {
		t.Fatalf("cover dims = %dx%d, want 480x300", coverResized.Width, coverResized.Height)
	}
	if len(coverResized.Data) >= len(coverOrig)/3 {
		t.Fatalf("expected significant cover reduction: orig=%d resized=%d", len(coverOrig), len(coverResized.Data))
	}
	t.Logf("BENCHMARK blog cover 1007x630 PNG -> 480x300 %s: %d bytes -> %d bytes (%.2f%% smaller)",
		coverResized.ContentType, len(coverOrig), len(coverResized.Data),
		100.0*(1.0-float64(len(coverResized.Data))/float64(len(coverOrig))))

	// 3. Flat UI diagram PNG with Accept: image/webp selects WebP when strictly smaller than JPEG.
	flatOrig := makeFlatDiagramPNG(t, 800, 500)
	flatNoWebP, err := TransformImage(flatOrig, 480, DefaultQuality, false)
	if err != nil {
		t.Fatalf("TransformImage flat no-webp: %v", err)
	}
	flatWebP, err := TransformImage(flatOrig, 480, DefaultQuality, true)
	if err != nil {
		t.Fatalf("TransformImage flat webp: %v", err)
	}
	if flatWebP.ContentType != "image/webp" || len(flatWebP.Data) >= len(flatNoWebP.Data) {
		t.Fatalf("expected flat diagram to prefer smaller webp: webp=(%s,%dB) jpeg=(%s,%dB)",
			flatWebP.ContentType, len(flatWebP.Data), flatNoWebP.ContentType, len(flatNoWebP.Data))
	}
	t.Logf("BENCHMARK flat diagram 800x500 PNG -> 480x300: jpeg=%d bytes, webp=%d bytes",
		len(flatNoWebP.Data), len(flatWebP.Data))

	// 4. Transparent PNG preserves alpha channel (PNG fallback and WebP when accepted).
	alphaOrig := makeTransparentPNG(t, 600, 400)
	alphaPNG, err := TransformImage(alphaOrig, 320, DefaultQuality, false)
	if err != nil {
		t.Fatalf("TransformImage alpha png: %v", err)
	}
	if alphaPNG.ContentType != "image/png" || alphaPNG.Width != 320 || alphaPNG.Height != 213 {
		t.Fatalf("alpha png = (%s, %dx%d)", alphaPNG.ContentType, alphaPNG.Width, alphaPNG.Height)
	}
	decPNG, _, err := image.Decode(bytes.NewReader(alphaPNG.Data))
	if err != nil {
		t.Fatalf("decode resized alpha png: %v", err)
	}
	if !HasTransparency(decPNG) {
		t.Fatal("expected resized transparent PNG to preserve alpha transparency")
	}
	if _, _, _, cornerA := decPNG.At(0, 0).RGBA(); cornerA != 0 {
		t.Fatalf("expected corner pixel alpha=0, got %d", cornerA)
	}

	alphaWebP, err := TransformImage(alphaOrig, 320, DefaultQuality, true)
	if err != nil {
		t.Fatalf("TransformImage alpha webp: %v", err)
	}
	decWebP, _, err := image.Decode(bytes.NewReader(alphaWebP.Data))
	if err != nil {
		t.Fatalf("decode resized alpha webp (%s): %v", alphaWebP.ContentType, err)
	}
	if !HasTransparency(decWebP) {
		t.Fatal("expected resized transparent webp/png to preserve alpha")
	}
	t.Logf("BENCHMARK transparent 600x400 PNG -> 320x213: orig=%dB, png=%dB, acceptWebP=(%s,%dB)",
		len(alphaOrig), len(alphaPNG.Data), alphaWebP.ContentType, len(alphaWebP.Data))

	// 5. Never upscale past source width.
	smallOrig := makeRealisticPhotoJPEG(t, 200, 150, 82)
	noUpscale, err := TransformImage(smallOrig, 800, DefaultQuality, false)
	if err != nil {
		t.Fatalf("TransformImage small: %v", err)
	}
	if noUpscale.Width != 200 || noUpscale.Height != 150 {
		t.Fatalf("upscaled image unexpectedly: got %dx%d, want 200x150", noUpscale.Width, noUpscale.Height)
	}

	// 6. Active SVG / HTML rejected.
	if _, err := TransformImage([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), 96, 82, true); err == nil {
		t.Fatal("expected SVG markup to be rejected by TransformImage")
	}
}

func TestCapAvatarUpload(t *testing.T) {
	// 2048x2048 opaque avatar -> capped to 512x512 JPEG.
	bigAvatar := makeRealisticPhotoJPEG(t, 2048, 2048, 90)
	capped, ct, ext, resized := CapAvatarUpload(bigAvatar, MaxAvatarUploadDimension)
	if !resized || ct != "image/jpeg" || ext != "jpg" {
		t.Fatalf("CapAvatarUpload big = (resized=%v, ct=%q, ext=%q)", resized, ct, ext)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(capped))
	if err != nil || cfg.Width != 512 || cfg.Height != 512 {
		t.Fatalf("capped dims = (%dx%d, err=%v), want 512x512", cfg.Width, cfg.Height, err)
	}
	if len(capped) >= len(bigAvatar)/3 {
		t.Fatalf("expected big avatar size reduction: orig=%d capped=%d", len(bigAvatar), len(capped))
	}

	// 1024x640 transparent PNG -> capped to 512x320 PNG preserving alpha.
	bigAlpha := makeTransparentPNG(t, 1024, 640)
	cappedAlpha, ctA, extA, resizedA := CapAvatarUpload(bigAlpha, MaxAvatarUploadDimension)
	if !resizedA || ctA != "image/png" || extA != "png" {
		t.Fatalf("CapAvatarUpload alpha = (resized=%v, ct=%q, ext=%q)", resizedA, ctA, extA)
	}
	imgA, _, err := image.Decode(bytes.NewReader(cappedAlpha))
	if err != nil || imgA.Bounds().Dx() != 512 || imgA.Bounds().Dy() != 320 || !HasTransparency(imgA) {
		t.Fatalf("capped alpha = (%v, err=%v)", imgA.Bounds(), err)
	}

	// Already <= 512x512 -> untouched.
	smallAvatar := makeRealisticPhotoJPEG(t, 256, 256, 85)
	outSmall, _, _, resizedSmall := CapAvatarUpload(smallAvatar, MaxAvatarUploadDimension)
	if resizedSmall || !bytes.Equal(outSmall, smallAvatar) {
		t.Fatal("expected <=512x512 avatar to remain untouched")
	}

	// Non-decodable bytes -> untouched safely.
	raw := []byte("not-an-image")
	outRaw, _, _, resizedRaw := CapAvatarUpload(raw, MaxAvatarUploadDimension)
	if resizedRaw || !bytes.Equal(outRaw, raw) {
		t.Fatal("expected non-image bytes to remain untouched")
	}
}

func TestVariantLRUAndBinaryCodec(t *testing.T) {
	v := CachedVariant{
		Data:        []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3, 4},
		ContentType: "image/jpeg",
		ETag:        `W/"8-test"`,
	}
	enc, ok := EncodeCachedVariant(v)
	if !ok {
		t.Fatal("EncodeCachedVariant failed")
	}
	dec, ok := DecodeCachedVariant(enc)
	if !ok || dec.ContentType != v.ContentType || !bytes.Equal(dec.Data, v.Data) || !strings.HasPrefix(dec.ETag, `W/"`) {
		t.Fatalf("DecodeCachedVariant = (%+v, %v)", dec, ok)
	}

	// Oversized (> 256 KiB) refuses encoding/caching.
	tooBig := CachedVariant{
		Data:        bytes.Repeat([]byte{1}, MaxCachedVariantBytes+1),
		ContentType: "image/jpeg",
	}
	if _, ok := EncodeCachedVariant(tooBig); ok {
		t.Fatal("expected oversized variant rejected by EncodeCachedVariant")
	}

	// LRU evicts oldest when byte or entry cap is exceeded.
	lru := NewVariantLRU(20, 2, 10)
	lru.Put("k1", CachedVariant{Data: bytes.Repeat([]byte{'a'}, 8), ContentType: "image/jpeg", ETag: "e1"})
	lru.Put("k2", CachedVariant{Data: bytes.Repeat([]byte{'b'}, 8), ContentType: "image/jpeg", ETag: "e2"})
	// Touch k1 so k2 becomes oldest.
	if _, ok := lru.Get("k1"); !ok {
		t.Fatal("expected k1 hit")
	}
	lru.Put("k3", CachedVariant{Data: bytes.Repeat([]byte{'c'}, 8), ContentType: "image/jpeg", ETag: "e3"})
	if _, ok := lru.Get("k2"); ok {
		t.Fatal("expected k2 evicted as LRU")
	}
	if _, ok := lru.Get("k1"); !ok {
		t.Fatal("expected k1 retained")
	}
	if _, ok := lru.Get("k3"); !ok {
		t.Fatal("expected k3 retained")
	}
	if lru.Len() != 2 || lru.TotalBytes() != 16 {
		t.Fatalf("LRU state len=%d bytes=%d, want 2, 16", lru.Len(), lru.TotalBytes())
	}
}

func TestFlatWebPHeuristicAndVariantCacheSingleflightSourceReuse(t *testing.T) {
	// 1. Flat diagram PNG triggers lossless WebP trial; photographic JPEG/PNG skips wasted VP8L encoding.
	flatImg, _, err := image.Decode(bytes.NewReader(makeFlatDiagramPNG(t, 480, 300)))
	if err != nil {
		t.Fatal(err)
	}
	if !shouldTryLosslessWebP(flatImg, "png") {
		t.Fatal("expected flat diagram PNG to qualify for lossless WebP trial")
	}
	photoImg, _, err := image.Decode(bytes.NewReader(makeRealisticPhotoJPEG(t, 480, 300, 85)))
	if err != nil {
		t.Fatal(err)
	}
	if shouldTryLosslessWebP(photoImg, "jpeg") {
		t.Fatal("expected decoded JPEG photo to skip lossless VP8L trial")
	}
	coverImg, _, err := image.Decode(bytes.NewReader(makeOpaqueBlogCoverPNG(t, 480, 300)))
	if err != nil {
		t.Fatal(err)
	}
	if shouldTryLosslessWebP(coverImg, "png") {
		t.Fatal("expected noisy gradient cover PNG to skip lossless VP8L trial")
	}

	// 2. GetOrFetchSource coalesces concurrent S3 downloads and caches across widths.
	vc := NewVariantCache()
	var sourceFetches int
	var mu sync.Mutex
	started := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, fetchErr := vc.GetOrFetchSource(context.Background(), "s3-src:cover.png", func(_ context.Context) ([]byte, error) {
				mu.Lock()
				sourceFetches++
				first := sourceFetches == 1
				mu.Unlock()
				if first {
					close(started)
				}
				<-release
				return []byte("raw-cover-bytes"), nil
			})
			if fetchErr != nil || string(raw) != "raw-cover-bytes" {
				t.Errorf("GetOrFetchSource = (%q, %v)", string(raw), fetchErr)
			}
		}()
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	// Subsequent call for another width hits sourceLRU without invoking fetchFn again.
	raw2, err := vc.GetOrFetchSource(context.Background(), "s3-src:cover.png", func(_ context.Context) ([]byte, error) {
		mu.Lock()
		sourceFetches++
		mu.Unlock()
		return []byte("should-not-run"), nil
	})
	if err != nil || string(raw2) != "raw-cover-bytes" || sourceFetches != 1 {
		t.Fatalf("expected exactly 1 source fetch across concurrent + subsequent calls, got %d (%q, %v)", sourceFetches, string(raw2), err)
	}

	// 3. DoVariant coalesces concurrent variant transforms for the same cacheKey.
	var variantRuns int
	vStarted := make(chan struct{})
	vRelease := make(chan struct{})
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, vErr := vc.DoVariant(context.Background(), "k-480", func(_ context.Context) (CachedVariant, error) {
				mu.Lock()
				variantRuns++
				first := variantRuns == 1
				mu.Unlock()
				if first {
					close(vStarted)
				}
				<-vRelease
				out := CachedVariant{Data: []byte("img480"), ContentType: "image/jpeg", ETag: `W/"6-ok"`}
				vc.SetAsync(nil, "k-480", out)
				return out, nil
			})
			if vErr != nil || string(v.Data) != "img480" {
				t.Errorf("DoVariant = (%+v, %v)", v, vErr)
			}
		}()
	}
	<-vStarted
	time.Sleep(15 * time.Millisecond)
	close(vRelease)
	wg.Wait()

	if variantRuns != 1 {
		t.Fatalf("expected exactly 1 variant transform under concurrent DoVariant, got %d", variantRuns)
	}
	if cached, ok := vc.Get(context.Background(), nil, "k-480"); !ok || string(cached.Data) != "img480" {
		t.Fatalf("expected SetAsync to populate LRU immediately, got (%+v, %v)", cached, ok)
	}
}

func TestTransformImageContextRespectsSemaphoreCancellation(t *testing.T) {
	// Fill all global semaphore slots temporarily.
	slots := cap(mediaTransformSem)
	for i := 0; i < slots; i++ {
		mediaTransformSem <- struct{}{}
	}
	defer func() {
		for i := 0; i < slots; i++ {
			<-mediaTransformSem
		}
	}()

	src := makeTransparentPNG(t, 120, 80)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := TransformImageContext(ctx, src, 96, DefaultQuality, true); err == nil {
		t.Fatal("expected TransformImageContext to fail when context cancels waiting for semaphore")
	}
}

func BenchmarkTransformTransparentPNG800w(b *testing.B) {
	img := image.NewNRGBA(image.Rect(0, 0, 1920, 1080))
	for y := 0; y < 1080; y++ {
		for x := 0; x < 1920; x++ {
			if x > 300 && x < 1620 && y > 180 && y < 900 {
				img.SetNRGBA(x, y, color.NRGBA{R: uint8((x * 255) / 1920), G: uint8((y * 255) / 1080), B: 200, A: 255})
			} else {
				img.SetNRGBA(x, y, color.NRGBA{R: 0, G: 0, B: 0, A: 0})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		b.Fatal(err)
	}
	src := buf.Bytes()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := TransformImage(src, 800, DefaultQuality, true)
		if err != nil || out.Width != 800 || len(out.Data) == 0 {
			b.Fatalf("TransformImage failed: %v", err)
		}
	}
}
