package middleware

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func TestJWTSignVerifyAndZeroLeeway(t *testing.T) {
	secret := "test-recording-secret-key"
	user := JwtUser{
		Username: "testuser",
		Email:    "test@example.com",
		ID:       uuid.Must(uuid.NewV7()),
	}
	tok, appErr := SignJWT(user, secret)
	if appErr != nil || tok == "" {
		t.Fatalf("SignJWT = (%q, %v)", tok, appErr)
	}
	got, appErr := VerifyJWT(tok, secret)
	if appErr != nil || got != user {
		t.Fatalf("VerifyJWT = (%+v, %v)", got, appErr)
	}
	if _, appErr := VerifyJWT(tok, "wrong-secret"); appErr == nil || appErr.StatusCode() != 401 {
		t.Fatalf("expected 401 on wrong secret, got %v", appErr)
	}

	// Legacy integer ID JWT must be rejected.
	legacyTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"user": map[string]any{"username": "testuser", "email": "test@example.com", "id": 1},
		"iat":  1700000000,
		"exp":  4102444800,
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	if _, appErr := VerifyJWT(legacyTok, secret); appErr == nil {
		t.Fatal("expected legacy integer ID JWT rejected")
	}

	// Stale pre-migration UUID v4 JWT must be rejected with 401.
	v4User := JwtUser{
		Username: "testuser",
		Email:    "test@example.com",
		ID:       uuid.MustParse("550e8400-e29b-41d4-a716-446655440000"),
	}
	v4Tok, appErr := SignJWT(v4User, secret)
	if appErr != nil || v4Tok == "" {
		t.Fatalf("SignJWT v4 failed: %v", appErr)
	}
	if _, appErr := VerifyJWT(v4Tok, secret); appErr == nil || appErr.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("expected 401 on UUID v4 JWT, got %v", appErr)
	}

	// Token expired by 1 second must fail (leeway = 0).
	expiredExp := time.Now().Unix() - 1
	iat := int64(1000000)
	expTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, TokenClaims{
		User: &user,
		Iat:  &iat,
		Exp:  &expiredExp,
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	if _, appErr := VerifyJWT(expTok, secret); appErr == nil {
		t.Fatal("expected expired JWT rejected")
	}
}

func TestExtractBearerAndBcryptAndCookieSigner(t *testing.T) {
	if tok, ok := ExtractBearerToken("Bearer abc.def.ghi"); !ok || tok != "abc.def.ghi" {
		t.Fatalf("got (%q, %v)", tok, ok)
	}
	for _, bad := range []string{"Bearer ", "Basic xyz", ""} {
		if _, ok := ExtractBearerToken(bad); ok {
			t.Errorf("expected reject for %q", bad)
		}
	}

	hash, appErr := HashPassword("Secret123!")
	if appErr != nil || !strings.HasPrefix(hash, "$2b$10$") {
		t.Fatalf("HashPassword = (%q, %v)", hash, appErr)
	}
	if !VerifyPassword("Secret123!", hash) {
		t.Fatal("expected password verify true")
	}
	if VerifyPassword("WrongPass", hash) || VerifyPassword("Secret123!", "not-a-hash") {
		t.Fatal("expected invalid password/hash false")
	}

	signer := DeriveCookieKey("default-session-secret")
	// Cross-check against manual RFC 5869 HKDF-Expand(from_prk=SHA256(secret), info=COOKIE_KEYS_INFO) T(1).
	master := sha256.Sum256([]byte("default-session-secret"))
	mac := hmac.New(sha256.New, master[:])
	mac.Write([]byte("COOKIE;SIGNED:HMAC-SHA256;PRIVATE:AEAD-AES-256-GCM"))
	mac.Write([]byte{0x01})
	wantSignKey := mac.Sum(nil)
	if !bytes.Equal(signer.SigningKey(), wantSignKey) {
		t.Fatal("Derived signing key does not match Rust cookie::Key::derive_from HKDF-Expand T(1)")
	}
	if bytes.Equal(signer.SigningKey(), signer.EncryptionKey()) {
		t.Fatal("signing and encryption keys must differ")
	}

	signed := signer.Sign("state:verifier:123456")
	if len(signed) != 44+len("state:verifier:123456") {
		t.Fatalf("unexpected signed len %d", len(signed))
	}
	if _, err := base64.StdEncoding.DecodeString(signed[:44]); err != nil {
		t.Fatalf("prefix not standard base64: %v", err)
	}
	if raw, ok := signer.Verify(signed); !ok || raw != "state:verifier:123456" {
		t.Fatalf("Verify = (%q, %v)", raw, ok)
	}
	if _, ok := signer.Verify(signed[:44] + "tampered"); ok {
		t.Fatal("expected tampered cookie rejected")
	}
	if _, ok := DeriveCookieKey("other").Verify(signed); ok {
		t.Fatal("expected wrong-key cookie rejected")
	}
}

func TestNormalizeExpressPathAndRedact(t *testing.T) {
	cases := [][2]string{
		{"/api/Posts", "/api/posts"},
		{"/api/PoStS/", "/api/posts"},
		{"/api/Posts//", "/api/posts/"},
		{"/api/Posts/Caf%C3%A9%20Rust", "/api/posts/Caf%C3%A9%20Rust"},
		{"/api/Categories/RustLang", "/api/categories/RustLang"},
		{"/api/Blogs/650000000000000000000001/ReStOrE", "/api/blogs/650000000000000000000001/restore"},
		{"/api/Users/Profile/", "/api/users/profile"},
		{"/api/Upload/Images", "/api/upload/images"},
		{"/api/Media/Image/", "/api/media/image"},
		{"/api/Me/Stored/Blogs", "/api/me/stored/blogs"},
		{"/api/Me/Posts/", "/api/me/posts"},
		{"/api/Me/CV/", "/api/me/cv"},
		{"/api/CV/HieuLM/", "/api/cv/HieuLM"},
		{"/api/Interviews/My-Slug-1/", "/api/interviews/My-Slug-1"},
		{"/api/Interviews/670000000000000000000101/HeLpFuL", "/api/interviews/670000000000000000000101/helpful"},
		{"/api/Posts/My-Post-Slug/CoMmEnTs/StReAm", "/api/posts/My-Post-Slug/comments/stream"},
		{"/api/Comments/550E8400-E29B-41D4-A716-446655440000/LiKe/", "/api/comments/550E8400-E29B-41D4-A716-446655440000/like"},
		{"/api/Notifications/StReAm/", "/api/notifications/stream"},
		{"/api/Notifications/ReAd-AlL/", "/api/notifications/read-all"},
		{"/api/Notifications/550E8400-E29B-41D4-A716-446655440000/ReAd", "/api/notifications/550E8400-E29B-41D4-A716-446655440000/read"},
		{"/api/Chat/Presence/Heartbeat/", "/api/chat/presence/heartbeat"},
		{"/api/Chat/Calls/Config/", "/api/chat/calls/config"},
		{"/api/Chat/Calls/Active/", "/api/chat/calls/active"},
		{"/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Members/550E8400-E29B-41D4-A716-446655440001/Nickname/", "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/members/550E8400-E29B-41D4-A716-446655440001/nickname"},
		{"/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Call/Start/", "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/call/start"},
		{"/api/LiveKit/Webhook/", "/api/livekit/webhook"},
		{"/IMAGES/MyFile.PNG", "/images/MyFile.PNG"},
		{"/HeAlTh", "/health"},
		{"/Auth/Rauthy/Callback", "/auth/rauthy/callback"},
	}
	for _, tc := range cases {
		if got := NormalizeExpressPath(tc[0]); got != tc[1] {
			t.Errorf("NormalizeExpressPath(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}

	if got := RedactURIToken("/api/notifications/stream?%74oken=secret-jwt&x=1#c"); got != "/api/notifications/stream?%74oken=[REDACTED]&x=1#c" {
		t.Fatalf("RedactURIToken = %q", got)
	}
	if got := RedactURIToken("/api/posts?pageNumber=1"); got != "/api/posts?pageNumber=1" {
		t.Fatalf("RedactURIToken unchanged = %q", got)
	}
}

func TestExpressAppCORSAnd404And405(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/posts", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/", ExpressNotFoundHandler)

	app := NewExpressApp(WrapServeMux(mux), "https://codeandcafe.com, https://www.codeandcafe.com")

	// Preflight 204
	pre := httptest.NewRequest(http.MethodOptions, "/api/Posts", nil)
	pre.Header.Set("Origin", "https://www.codeandcafe.com")
	pre.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, pre)
	if rec.Code != http.StatusNoContent ||
		rec.Header().Get("Access-Control-Allow-Origin") != "https://www.codeandcafe.com" ||
		rec.Header().Get("Access-Control-Allow-Headers") != "authorization,content-type" ||
		rec.Header().Get("Vary") != "Origin, Access-Control-Request-Headers" ||
		rec.Header().Get("Content-Length") != "" {
		t.Fatalf("preflight = %d %v", rec.Code, rec.Header())
	}

	// Case-insensitive GET without Origin -> unconditional first origin
	req := httptest.NewRequest(http.MethodGet, "/api/PoStS/", nil)
	rec2 := httptest.NewRecorder()
	app.ServeHTTP(rec2, req)
	if rec2.Code != 200 || rec2.Header().Get("Access-Control-Allow-Origin") != "https://codeandcafe.com" || rec2.Body.String() != "ok" {
		t.Fatalf("get = %d %v %q", rec2.Code, rec2.Header(), rec2.Body.String())
	}

	// Wrong method -> Express 404 HTML (not ServeMux 405)
	badMethod := httptest.NewRequest(http.MethodDelete, "/api/Posts", nil)
	rec3 := httptest.NewRecorder()
	app.ServeHTTP(rec3, badMethod)
	if rec3.Code != 404 || !strings.Contains(rec3.Body.String(), "Cannot DELETE /api/Posts") {
		t.Fatalf("405->404 got %d %q", rec3.Code, rec3.Body.String())
	}

	// Double trailing slash -> 404 HTML (not 301 redirect)
	dbl := httptest.NewRequest(http.MethodGet, "/api/Posts//", nil)
	rec4 := httptest.NewRecorder()
	app.ServeHTTP(rec4, dbl)
	if rec4.Code != 404 || !strings.Contains(rec4.Body.String(), "Cannot GET /api/Posts//") {
		t.Fatalf("double slash got %d %q", rec4.Code, rec4.Body.String())
	}
}

func TestCompressionAndDecompressionMiddleware(t *testing.T) {
	echo := RequestDecompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		_, _ = w.Write(b)
	}))

	payload := []byte(strings.Repeat("hello-cnc-blog-", 20))

	// gzip
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(payload)
	_ = gw.Close()
	rGz := httptest.NewRequest(http.MethodPost, "/", &gzBuf)
	rGz.Header.Set("Content-Encoding", "gzip")
	wGz := httptest.NewRecorder()
	echo.ServeHTTP(wGz, rGz)
	if wGz.Code != 200 || !bytes.Equal(wGz.Body.Bytes(), payload) {
		t.Fatalf("gzip got %d len=%d", wGz.Code, wGz.Body.Len())
	}

	// zlib deflate
	var zBuf bytes.Buffer
	zw := zlib.NewWriter(&zBuf)
	_, _ = zw.Write(payload)
	_ = zw.Close()
	rZ := httptest.NewRequest(http.MethodPost, "/", &zBuf)
	rZ.Header.Set("Content-Encoding", "deflate")
	wZ := httptest.NewRecorder()
	echo.ServeHTTP(wZ, rZ)
	if wZ.Code != 200 || !bytes.Equal(wZ.Body.Bytes(), payload) {
		t.Fatalf("zlib deflate got %d len=%d", wZ.Code, wZ.Body.Len())
	}

	// raw deflate (RFC 1951, not zlib RFC 1950) is rejected with 400 (matching tower-http ZlibDecoder)
	var fBuf bytes.Buffer
	fw, _ := flate.NewWriter(&fBuf, flate.DefaultCompression)
	_, _ = fw.Write(payload)
	_ = fw.Close()
	rF := httptest.NewRequest(http.MethodPost, "/", &fBuf)
	rF.Header.Set("Content-Encoding", "deflate")
	wF := httptest.NewRecorder()
	echo.ServeHTTP(wF, rF)
	if wF.Code != http.StatusBadRequest {
		t.Fatalf("raw deflate expected 400, got %d", wF.Code)
	}

	// brotli
	var brBuf bytes.Buffer
	bw := brotli.NewWriter(&brBuf)
	_, _ = bw.Write(payload)
	_ = bw.Close()
	rBr := httptest.NewRequest(http.MethodPost, "/", &brBuf)
	rBr.Header.Set("Content-Encoding", "br")
	wBr := httptest.NewRecorder()
	echo.ServeHTTP(wBr, rBr)
	if wBr.Code != 200 || !bytes.Equal(wBr.Body.Bytes(), payload) {
		t.Fatalf("br got %d len=%d", wBr.Code, wBr.Body.Len())
	}

	// unsupported -> 415 with empty body and Accept-Encoding: gzip,deflate,br
	rBad := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x"))
	rBad.Header.Set("Content-Encoding", "zstd")
	wBad := httptest.NewRecorder()
	echo.ServeHTTP(wBad, rBad)
	if wBad.Code != http.StatusUnsupportedMediaType || wBad.Body.Len() != 0 || wBad.Header().Get("Accept-Encoding") != "gzip,deflate,br" {
		t.Fatalf("expected 415 empty + Accept-Encoding, got %d body=%q ae=%q", wBad.Code, wBad.Body.String(), wBad.Header().Get("Accept-Encoding"))
	}

	// Response compression (br preferred over gzip)
	comp := CompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(payload)
	}))
	rOut := httptest.NewRequest(http.MethodGet, "/", nil)
	rOut.Header.Set("Accept-Encoding", "gzip, br")
	wOut := httptest.NewRecorder()
	comp.ServeHTTP(wOut, rOut)
	if wOut.Header().Get("Content-Encoding") != "br" || wOut.Header().Get("Vary") != "accept-encoding" {
		t.Fatalf("expected br + Vary: accept-encoding, got ce=%q vary=%q", wOut.Header().Get("Content-Encoding"), wOut.Header().Get("Vary"))
	}
	dec, _ := io.ReadAll(brotli.NewReader(wOut.Body))
	if !bytes.Equal(dec, payload) {
		t.Fatalf("decompressed br mismatch")
	}

	// Identity response >= 32B still emits lowercase Vary: accept-encoding (then ExpressApp appends ", Origin").
	wrapped := NewExpressApp(comp, "http://localhost:3000")
	rID := httptest.NewRequest(http.MethodGet, "/", nil)
	wID := httptest.NewRecorder()
	wrapped.ServeHTTP(wID, rID)
	if wID.Header().Get("Content-Encoding") != "" || wID.Header().Get("Vary") != "accept-encoding, Origin" {
		t.Fatalf("identity >=32B got ce=%q vary=%q", wID.Header().Get("Content-Encoding"), wID.Header().Get("Vary"))
	}

	// Small response (< 32B) emits only Vary: Origin (no accept-encoding).
	small := NewExpressApp(CompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"configured":false}`))
	})), "http://localhost:3000")
	rSmall := httptest.NewRequest(http.MethodGet, "/", nil)
	wSmall := httptest.NewRecorder()
	small.ServeHTTP(wSmall, rSmall)
	if wSmall.Header().Get("Vary") != "Origin" {
		t.Fatalf("small <32B got vary=%q", wSmall.Header().Get("Vary"))
	}
}

func TestStaticImagesHandler(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".secret"), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := NewStaticImagesHandler(dir)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/images/note.txt", nil))
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec.Header().Get("Cross-Origin-Resource-Policy") != "cross-origin" ||
		!strings.Contains(rec.Header().Get("Content-Type"), "charset=utf-8") ||
		!strings.HasPrefix(rec.Header().Get("ETag"), `W/"`) {
		t.Fatalf("static ok = %d %v", rec.Code, rec.Header())
	}

	recDot := httptest.NewRecorder()
	h.ServeHTTP(recDot, httptest.NewRequest(http.MethodGet, "/images/.secret", nil))
	if recDot.Code != 404 {
		t.Fatalf("dotfile should 404, got %d", recDot.Code)
	}

	recPost := httptest.NewRecorder()
	h.ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, "/images/note.txt", nil))
	if recPost.Code != 404 {
		t.Fatalf("POST static should 404, got %d", recPost.Code)
	}
}

func TestCompressionMiddlewarePoolReuseAndETag304(t *testing.T) {
	payload := []byte(`{"status":"ok","items":["alpha","beta","gamma","delta","epsilon"]}`)
	etag := `W/"43-abc123"`
	handler := NewExpressApp(CompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=60")
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	})), "http://localhost:3000")

	// Sequential & concurrent pool reuse for br and gzip.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				enc := "br"
				if (idx+i)%2 == 1 {
					enc = "gzip"
				}
				req := httptest.NewRequest(http.MethodGet, "/api/posts", nil)
				req.Header.Set("Accept-Encoding", enc)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != enc {
					t.Errorf("%s got status=%d ce=%q", enc, rec.Code, rec.Header().Get("Content-Encoding"))
					return
				}
				var decoded []byte
				if enc == "br" {
					decoded, _ = io.ReadAll(brotli.NewReader(rec.Body))
				} else {
					gr, err := gzip.NewReader(rec.Body)
					if err != nil {
						t.Errorf("gzip reader err: %v", err)
						return
					}
					decoded, _ = io.ReadAll(gr)
					_ = gr.Close()
				}
				if !bytes.Equal(decoded, payload) {
					t.Errorf("%s payload mismatch: got %q", enc, string(decoded))
				}
			}
		}(g)
	}
	wg.Wait()

	// Weak ETag exact match -> 304 Not Modified, empty body, preserves ETag + Cache-Control.
	for _, inm := range []string{etag, `"43-abc123"`, `W/"other", W/"43-abc123"`, `*`} {
		req := httptest.NewRequest(http.MethodGet, "/api/posts", nil)
		req.Header.Set("Accept-Encoding", "br")
		req.Header.Set("If-None-Match", inm)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("If-None-Match=%q expected 304, got %d", inm, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("If-None-Match=%q expected empty body, got %d bytes", inm, rec.Body.Len())
		}
		if rec.Header().Get("ETag") != etag || rec.Header().Get("Cache-Control") == "" || rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("If-None-Match=%q unexpected headers: %v", inm, rec.Header())
		}
	}

	// ETag mismatch -> 200 compressed.
	reqMiss := httptest.NewRequest(http.MethodGet, "/api/posts", nil)
	reqMiss.Header.Set("Accept-Encoding", "gzip")
	reqMiss.Header.Set("If-None-Match", `W/"999-zzz"`)
	recMiss := httptest.NewRecorder()
	handler.ServeHTTP(recMiss, reqMiss)
	if recMiss.Code != http.StatusOK || recMiss.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("mismatch expected 200 gzip, got %d %q", recMiss.Code, recMiss.Header().Get("Content-Encoding"))
	}

	// Non-GET/HEAD (POST) ignores If-None-Match -> 200.
	reqPost := httptest.NewRequest(http.MethodPost, "/api/posts", nil)
	reqPost.Header.Set("Accept-Encoding", "br")
	reqPost.Header.Set("If-None-Match", etag)
	recPost := httptest.NewRecorder()
	handler.ServeHTTP(recPost, reqPost)
	if recPost.Code != http.StatusOK {
		t.Fatalf("POST with If-None-Match expected 200, got %d", recPost.Code)
	}
}

func benchmarkCompression(b *testing.B, acceptEncoding string) {
	payload := bytes.Repeat([]byte(`{"id":"200dd765-e50c-4fc8-8b40-d7c8a2a9ad07","title":"Code and Cafe Benchmark","categories":["Go","Rust"]},`), 25)
	h := CompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/posts", nil)
	req.Header.Set("Accept-Encoding", acceptEncoding)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func BenchmarkCompressionMiddlewareBrotli(b *testing.B) {
	benchmarkCompression(b, "br")
}

func BenchmarkCompressionMiddlewareGzip(b *testing.B) {
	benchmarkCompression(b, "gzip")
}

func TestJWTJtiRevocationAndLegacyCompatibility(t *testing.T) {
	SetTokenRevocationChecker(nil)
	t.Cleanup(func() {
		SetTokenRevocationChecker(nil)
	})

	secret := "test-jti-secret-key"
	user := JwtUser{
		Username: "jtiuser",
		Email:    "jti@example.com",
		ID:       uuid.Must(uuid.NewV7()),
	}
	tok, appErr := SignJWT(user, secret)
	if appErr != nil {
		t.Fatalf("SignJWT failed: %v", appErr)
	}
	claims, appErr := VerifyJWTClaims(tok, secret)
	if appErr != nil {
		t.Fatalf("VerifyJWTClaims failed: %v", appErr)
	}
	parsedJti, err := uuid.Parse(claims.Jti)
	if err != nil || parsedJti.Version() != 7 {
		t.Fatalf("expected UUID v7 jti claim, got %q (err=%v)", claims.Jti, err)
	}

	revokedSet := map[string]bool{claims.Jti: true}
	SetTokenRevocationChecker(func(_ context.Context, jti string) bool {
		return revokedSet[jti]
	})
	if _, appErr := VerifyJWT(tok, secret); appErr == nil || appErr.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked jti, got %v", appErr)
	}

	// Non-revoked jti token still passes.
	tok2, appErr := SignJWT(user, secret)
	if appErr != nil {
		t.Fatalf("SignJWT #2 failed: %v", appErr)
	}
	if got, appErr := VerifyJWT(tok2, secret); appErr != nil || got.ID != user.ID {
		t.Fatalf("expected non-revoked JWT to pass, got (%+v, %v)", got, appErr)
	}

	// Legacy token without jti remains valid.
	now := time.Now().Unix()
	exp := now + 3600
	legacyTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, TokenClaims{
		User: &user,
		Iat:  &now,
		Exp:  &exp,
	}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	if got, appErr := VerifyJWT(legacyTok, secret); appErr != nil || got.ID != user.ID {
		t.Fatalf("expected legacy JWT without jti to remain valid, got (%+v, %v)", got, appErr)
	}
}

func TestExpressAppSecurityHeadersHSTSAndNosniff(t *testing.T) {
	app := NewExpressApp(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}), "https://codeandcafe.com")

	// Plain HTTP: sets X-Content-Type-Options: nosniff, omits HSTS.
	recHTTP := httptest.NewRecorder()
	app.ServeHTTP(recHTTP, httptest.NewRequest(http.MethodGet, "http://api.codeandcafe.com/health", nil))
	if got := recHTTP.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("HTTP X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := recHTTP.Header().Get("Strict-Transport-Security"); got != "" {
		t.Fatalf("HTTP should not emit HSTS, got %q", got)
	}

	// X-Forwarded-Proto: https -> emits HSTS + nosniff.
	reqXFP := httptest.NewRequest(http.MethodGet, "http://api.codeandcafe.com/health", nil)
	reqXFP.Header.Set("X-Forwarded-Proto", "https, http")
	recXFP := httptest.NewRecorder()
	app.ServeHTTP(recXFP, reqXFP)
	if got := recXFP.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("XFP X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := recXFP.Header().Get("Strict-Transport-Security"); got != StrictTransportSecurityValue {
		t.Fatalf("XFP HSTS = %q, want %q", got, StrictTransportSecurityValue)
	}

	// Direct TLS connection -> emits HSTS + nosniff.
	reqTLS := httptest.NewRequest(http.MethodGet, "http://api.codeandcafe.com/health", nil)
	reqTLS.TLS = &tls.ConnectionState{}
	recTLS := httptest.NewRecorder()
	app.ServeHTTP(recTLS, reqTLS)
	if got := recTLS.Header().Get("Strict-Transport-Security"); got != StrictTransportSecurityValue {
		t.Fatalf("TLS HSTS = %q, want %q", got, StrictTransportSecurityValue)
	}

	// OPTIONS preflight over X-Forwarded-Proto: https -> emits HSTS + nosniff.
	reqOpt := httptest.NewRequest(http.MethodOptions, "http://api.codeandcafe.com/api/posts", nil)
	reqOpt.Header.Set("X-Forwarded-Proto", "https")
	recOpt := httptest.NewRecorder()
	app.ServeHTTP(recOpt, reqOpt)
	if recOpt.Code != http.StatusNoContent ||
		recOpt.Header().Get("X-Content-Type-Options") != "nosniff" ||
		recOpt.Header().Get("Strict-Transport-Security") != StrictTransportSecurityValue {
		t.Fatalf("OPTIONS HTTPS headers = %d %v", recOpt.Code, recOpt.Header())
	}
}

func TestWritePrecompressedJSONBypassesRecompressionAndPreserves304AndVary(t *testing.T) {
	raw := []byte(strings.Repeat(`{"slug":"cnc-blog-fast-cache"},`, 10))
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(raw)
	_ = gw.Close()
	gzBytes := gzBuf.Bytes()

	var brBuf bytes.Buffer
	bw := brotli.NewWriterLevel(&brBuf, 4)
	_, _ = bw.Write(raw)
	_ = bw.Close()
	brBytes := brBuf.Bytes()

	etag := `W/"136-precomp"`
	h := NewExpressApp(CompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WritePrecompressedJSON(w, r, http.StatusOK, raw, etag, func() []byte { return gzBytes }, func() []byte { return brBytes })
	})), "http://localhost:3000")

	// br served directly with exact pre-compressed bytes and Content-Length.
	reqBr := httptest.NewRequest(http.MethodGet, "/api/posts", nil)
	reqBr.Header.Set("Accept-Encoding", "gzip, br")
	recBr := httptest.NewRecorder()
	h.ServeHTTP(recBr, reqBr)
	if recBr.Code != http.StatusOK || recBr.Header().Get("Content-Encoding") != "br" ||
		recBr.Header().Get("Vary") != "accept-encoding, Origin" || !bytes.Equal(recBr.Body.Bytes(), brBytes) {
		t.Fatalf("br precompressed = %d hdr=%v len=%d", recBr.Code, recBr.Header(), recBr.Body.Len())
	}

	// gzip served directly with exact pre-compressed bytes.
	reqGz := httptest.NewRequest(http.MethodGet, "/api/posts", nil)
	reqGz.Header.Set("Accept-Encoding", "gzip")
	recGz := httptest.NewRecorder()
	h.ServeHTTP(recGz, reqGz)
	if recGz.Code != http.StatusOK || recGz.Header().Get("Content-Encoding") != "gzip" ||
		recGz.Header().Get("Vary") != "accept-encoding, Origin" || !bytes.Equal(recGz.Body.Bytes(), gzBytes) {
		t.Fatalf("gzip precompressed = %d hdr=%v len=%d", recGz.Code, recGz.Header(), recGz.Body.Len())
	}

	// Matching If-None-Match short-circuits to 304 without body or Content-Encoding.
	req304 := httptest.NewRequest(http.MethodGet, "/api/posts", nil)
	req304.Header.Set("Accept-Encoding", "br")
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 || rec304.Header().Get("Content-Encoding") != "" {
		t.Fatalf("304 precompressed = %d len=%d hdr=%v", rec304.Code, rec304.Body.Len(), rec304.Header())
	}
}

func BenchmarkPrecompressedJSONBrotli(b *testing.B) {
	raw := bytes.Repeat([]byte(`{"id":"200dd765-e50c-4fc8-8b40-d7c8a2a9ad07","title":"Code and Cafe Benchmark","categories":["Go","Rust"]},`), 25)
	var brBuf bytes.Buffer
	bw := brotli.NewWriterLevel(&brBuf, 4)
	_, _ = bw.Write(raw)
	_ = bw.Close()
	brBytes := brBuf.Bytes()
	etag := `W/"bench-br"`

	h := NewExpressApp(CompressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WritePrecompressedJSON(w, r, http.StatusOK, raw, etag, nil, func() []byte { return brBytes })
	})), "http://localhost:3000")
	req := httptest.NewRequest(http.MethodGet, "/api/posts", nil)
	req.Header.Set("Accept-Encoding", "br")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func TestInProcessRevokedJTICacheExpiryAndSync(t *testing.T) {
	ResetRevokedJTICache()
	SetTokenRevocationChecker(nil)
	t.Cleanup(func() {
		ResetRevokedJTICache()
		SetTokenRevocationChecker(nil)
	})

	secret := "in-process-revoked-secret"
	u := JwtUser{
		Username: "fastauth",
		Email:    "fastauth@example.com",
		ID:       uuid.Must(uuid.NewV7()),
	}
	tok, appErr := SignJWT(u, secret)
	if appErr != nil {
		t.Fatalf("SignJWT failed: %v", appErr)
	}
	claims, appErr := VerifyJWTClaims(tok, secret)
	if appErr != nil {
		t.Fatalf("VerifyJWTClaims failed: %v", appErr)
	}

	// Load startup snapshot with an expired entry and an active entry.
	LoadRevokedJTIs(map[string]int64{
		"expired-jti": time.Now().Add(-time.Minute).Unix(),
		"active-jti":  time.Now().Add(time.Hour).Unix(),
	})
	if !IsRevokedJTISynced() {
		t.Fatal("expected IsRevokedJTISynced=true after LoadRevokedJTIs")
	}
	if IsJTIRevokedLocal("expired-jti") {
		t.Fatal("expired jti must not be treated as revoked")
	}
	if !IsJTIRevokedLocal("active-jti") {
		t.Fatal("active jti must be treated as revoked")
	}

	// Non-revoked token verifies cleanly.
	if got, vErr := VerifyJWT(tok, secret); vErr != nil || got.ID != u.ID {
		t.Fatalf("VerifyJWT valid = (%+v, %v)", got, vErr)
	}

	// Revoking claims.Jti locally rejects immediately with 401 without calling any remote checker.
	remoteCalls := 0
	SetTokenRevocationChecker(func(_ context.Context, _ string) bool {
		remoteCalls++
		return false
	})
	MarkJTIRevoked(claims.Jti, time.Now().Add(time.Hour).Unix())
	if _, vErr := VerifyJWT(tok, secret); vErr == nil || vErr.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("expected 401 after MarkJTIRevoked, got %v", vErr)
	}
	if remoteCalls != 0 {
		t.Fatalf("expected local revocation short-circuit without calling remote checker, got %d calls", remoteCalls)
	}
}

func BenchmarkVerifyJWTInProcess(b *testing.B) {
	ResetRevokedJTICache()
	SetTokenRevocationChecker(nil)
	b.Cleanup(func() {
		ResetRevokedJTICache()
		SetTokenRevocationChecker(nil)
	})

	secret := "bench-jwt-secret-key-2026"
	u := JwtUser{
		Username: "benchuser",
		Email:    "bench@example.com",
		ID:       uuid.Must(uuid.NewV7()),
	}
	tok, appErr := SignJWT(u, secret)
	if appErr != nil {
		b.Fatalf("SignJWT: %v", appErr)
	}

	// Populate realistic revoked JTI set (1,000 entries) and mark synced.
	snapshot := make(map[string]int64, 1000)
	exp := time.Now().Add(24 * time.Hour).Unix()
	for i := 0; i < 1000; i++ {
		snapshot[uuid.Must(uuid.NewV7()).String()] = exp
	}
	LoadRevokedJTIs(snapshot)
	SetTokenRevocationChecker(func(_ context.Context, _ string) bool {
		if IsRevokedJTISynced() {
			return false
		}
		return false
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := VerifyJWT(tok, secret)
		if err != nil || got.ID != u.ID {
			b.Fatalf("VerifyJWT failed: %v", err)
		}
	}
}
