package systemupload

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/s3"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

func strPtr(s string) *string { return &s }

func newTestState(t *testing.T, imagesDir string, backendURL *string, s3Client *s3.S3Client) *state.AppState {
	t.Helper()
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test",
		AccessTokenSecret: "test-recording-secret-key",
		SessionSecret:     "test-session-secret",
		IsProduction:      false,
		CorsOrigin:        "http://localhost:3000",
		BackendURL:        backendURL,
		AppURL:            "http://localhost:3000",
		ImagesDir:         imagesDir,
	}
	return &state.AppState{
		Config:       cfg,
		CookieSigner: state.DeriveCookieKey(cfg.SessionSecret),
		StartTime:    time.Now().Add(-250 * time.Millisecond),
		ImagesDir:    imagesDir,
		S3:           s3Client,
	}
}

func buildTestApp(t *testing.T, st *state.AppState) *middleware.ExpressApp {
	t.Helper()
	mux := http.NewServeMux()

	jsonMux := JSONRoutes(st)
	jsonHandler := middleware.MorganCombinedMiddleware(
		middleware.RequestDecompressionMiddleware(
			middleware.BodyLimitMiddleware(middleware.JSONBodyLimitBytes)(
				middleware.CompressionMiddleware(jsonMux),
			),
		),
	)
	mux.Handle("GET /health", jsonHandler)
	mux.Handle("GET /health/ready", jsonHandler)
	mux.Handle("GET /api/mobile-app/release", jsonHandler)
	mux.Handle("/api/about", jsonHandler)
	mux.Handle("/api/about/{rest...}", jsonHandler)

	uploadMux := UploadRoutes(st)
	uploadHandler := middleware.MorganCombinedMiddleware(uploadMux)
	mux.Handle("POST /api/upload/images", uploadHandler)

	mux.HandleFunc("/", middleware.ExpressNotFoundHandler)

	wrappedMux := middleware.WrapServeMux(mux)
	staticHandler := StaticImagesHandler(st)

	// Dispatch /images outside MorganCombinedMiddleware and before http.ServeMux so
	// ServeMux does not emit a 301 redirect for percent-encoded ".." segments like
	// /images/%2e%2e/Cargo.toml.
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/images" || strings.HasPrefix(r.URL.Path, "/images/") {
			staticHandler.ServeHTTP(w, r)
			return
		}
		wrappedMux.ServeHTTP(w, r)
	})
	return middleware.NewExpressApp(root, st.Config.CorsOrigin)
}

func assertSetAHeaders(t *testing.T, h http.Header) {
	t.Helper()
	if got := h.Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
		t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, "http://localhost:3000")
	}
	if got := h.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("Access-Control-Allow-Credentials = %q, want %q", got, "true")
	}
	if got := h.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", got, "application/json; charset=utf-8")
	}
	vary := h.Get("Vary")
	hasOrigin := false
	for _, tok := range strings.Split(vary, ",") {
		if strings.EqualFold(strings.TrimSpace(tok), "Origin") {
			hasOrigin = true
			break
		}
	}
	if !hasOrigin {
		t.Errorf("expected Vary header to include Origin, got %q", vary)
	}
	etag := h.Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) {
		t.Errorf("expected weak etag, got %q", etag)
	}
}

func TestSniffOrFallbackContentType(t *testing.T) {
	cases := []struct {
		name     string
		data     []byte
		declared string
		filename string
		want     string
	}{
		{"jpeg magic overrides declared", []byte{0xFF, 0xD8, 0xFF, 0xE0}, "application/octet-stream", "x.bin", "image/jpeg"},
		{"png magic overrides declared", []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0}, "text/plain", "x.txt", "image/png"},
		{"gif87a magic", []byte("GIF87a..."), "", "x.bin", "image/gif"},
		{"gif89a magic", []byte("GIF89a..."), "", "x.bin", "image/gif"},
		{"webp magic", []byte("RIFF1234WEBP...."), "", "x.bin", "image/webp"},
		{"webp short", []byte("RIFF1234WEB"), "", "x.bin", "application/octet-stream"},
		{"avif magic", []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f'}, "", "x.bin", "image/avif"},
		{"avis magic", []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'a', 'v', 'i', 's'}, "", "x.bin", "image/avif"},
		{"declared trimmed and lowercased", []byte("plain"), "  Image/PNG ; charset=binary ", "x.bin", "image/png"},
		{"declared octet-stream ignored", []byte("plain"), "application/octet-stream", "photo.JPG", "image/jpeg"},
		{"declared missing slash ignored", []byte("plain"), "notamime", "photo.jpeg", "image/jpeg"},
		{"declared empty before semicolon ignored", []byte("plain"), "; charset=utf-8", "anim.gif", "image/gif"},
		{"ext png", []byte("plain"), "", "a.png", "image/png"},
		{"ext webp", []byte("plain"), "", "a.WEBP", "image/webp"},
		{"ext avif", []byte("plain"), "", "a.avif", "image/avif"},
		{"ext svg", []byte("<svg></svg>"), "", "icon.svg", "image/svg+xml"},
		{"ext txt", []byte("hello"), "", "note.txt", "text/plain"},
		{"ext unknown", []byte("hello"), "", "archive.bin", "application/octet-stream"},
		{"no extension", []byte("hello"), "", "README", "application/octet-stream"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SniffOrFallbackContentType(tc.data, tc.declared, tc.filename); got != tc.want {
				t.Errorf("SniffOrFallbackContentType = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSanitizeBasenameMatchesBusboyAndBlocksTraversal(t *testing.T) {
	cases := [][2]string{
		{"sample.txt", "sample.txt"},
		{"../../etc/passwd", "passwd"},
		{`C:\Users\alice\Pictures\photo.PNG`, "photo.PNG"},
		{"foo/bar/", ""},
		{"", ""},
		{".", ""},
		{"..", ""},
		{"bad\x00name.png", ""},
	}
	for _, tc := range cases {
		if got := sanitizeBasename(tc[0]); got != tc[1] {
			t.Errorf("sanitizeBasename(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

func TestResolveBaseURLPrefersBackendURLAndStripsTrailingSlashes(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/upload/images", nil)
	req.Header.Set("Host", "127.0.0.1:4567")
	req.Header.Set("X-Forwarded-Proto", "https")

	cfgWithURL := &config.AppConfig{Port: 3001, BackendURL: strPtr("  https://api.codeandcafe.com///  ")}
	if got := ResolveBaseURL(req, cfgWithURL); got != "https://api.codeandcafe.com" {
		t.Fatalf("with BackendURL = %q, want %q", got, "https://api.codeandcafe.com")
	}

	// Empty BACKEND_URL falls back to Host header, ignoring X-Forwarded-Proto (trust proxy = false).
	cfgEmpty := &config.AppConfig{Port: 3001, BackendURL: strPtr("")}
	if got := ResolveBaseURL(req, cfgEmpty); got != "http://127.0.0.1:4567" {
		t.Fatalf("with empty BackendURL = %q, want %q", got, "http://127.0.0.1:4567")
	}

	cfgNil := &config.AppConfig{Port: 3001, BackendURL: nil}
	if got := ResolveBaseURL(req, cfgNil); got != "http://127.0.0.1:4567" {
		t.Fatalf("with nil BackendURL = %q, want %q", got, "http://127.0.0.1:4567")
	}

	// JS whitespace trimming (including U+00A0 and U+FEFF).
	cfgJSWS := &config.AppConfig{Port: 3001, BackendURL: strPtr("\uFEFF\u00A0https://api.codeandcafe.com//\t")}
	if got := ResolveBaseURL(req, cfgJSWS); got != "https://api.codeandcafe.com" {
		t.Fatalf("with JS whitespace BackendURL = %q, want %q", got, "https://api.codeandcafe.com")
	}

	// When net/http.Server promotes Host header to r.Host.
	reqPromoted := httptest.NewRequest(http.MethodPost, "/api/upload/images", nil)
	reqPromoted.Host = "api.internal:8080"
	if got := ResolveBaseURL(reqPromoted, cfgNil); got != "http://api.internal:8080" {
		t.Fatalf("with r.Host = %q, want %q", got, "http://api.internal:8080")
	}

	// Fallback to localhost:<port> when no host is supplied.
	reqNoHost, _ := http.NewRequest(http.MethodPost, "/api/upload/images", nil)
	if got := ResolveBaseURL(reqNoHost, &config.AppConfig{Port: 4040}); got != "http://localhost:4040" {
		t.Fatalf("with no host = %q, want %q", got, "http://localhost:4040")
	}

	// Absolute URL with https scheme.
	reqHTTPS, _ := http.NewRequest(http.MethodPost, "https://example.org/api/upload/images", nil)
	if got := ResolveBaseURL(reqHTTPS, cfgNil); got != "https://example.org" {
		t.Fatalf("with https URL = %q, want %q", got, "https://example.org")
	}
}

func TestForbiddenStaticSegmentRejectsRawAndPercentEncodedDotfilesAndTraversal(t *testing.T) {
	allowed := []string{
		"/test-fixture.txt",
		"/1710000000-my..img.png",
		"/sub/file.png",
	}
	for _, p := range allowed {
		if hasForbiddenStaticSegment(p) {
			t.Errorf("expected %q allowed", p)
		}
	}
	forbidden := []string{
		"/.env",
		"/%2eenv",
		"/sub/%2Ehidden",
		"/%2e%2e/Cargo.toml",
		"/..%5cCargo.toml",
		"/sub\\.secret",
		"/evil%00.txt",
		"/evil\x00.txt",
	}
	for _, p := range forbidden {
		if !hasForbiddenStaticSegment(p) {
			t.Errorf("expected %q forbidden", p)
		}
	}
}

func TestFormatUptimeAvoidsScientificNotation(t *testing.T) {
	for _, raw := range []float64{
		0.0, -1.0, math.NaN(), math.Inf(1), math.Inf(-1),
		1e-8, 5e-5, 0.0001, 0.025432, 12.345678, 99999.5,
	} {
		formatted := formatUptimeSecs(raw)
		data, err := apperr.MarshalJSONNoEscape(formatted)
		if err != nil {
			t.Fatalf("marshal(%v) error: %v", raw, err)
		}
		text := string(data)
		if strings.ContainsAny(text, "eE") {
			t.Errorf("uptime %v serialized with scientific notation: %s", raw, text)
		}
	}
}

func TestHealthGetAndHeadMatchReplayContract(t *testing.T) {
	app := buildTestApp(t, newTestState(t, t.TempDir(), nil, nil))

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health status = %d, want 200", rec.Code)
	}
	assertSetAHeaders(t, rec.Header())
	text := rec.Body.String()
	const prefix = `{"status":"ok","uptime":`
	if !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, "}") {
		t.Fatalf("unexpected /health body: %q", text)
	}
	if strings.HasSuffix(text, "\n") {
		t.Fatalf("/health body must not end with newline: %q", text)
	}
	numStr := text[len(prefix) : len(text)-1]
	if numStr == "" {
		t.Fatalf("empty uptime number in %q", text)
	}
	for i := 0; i < len(numStr); i++ {
		if (numStr[i] < '0' || numStr[i] > '9') && numStr[i] != '.' {
			t.Fatalf("expected plain decimal uptime, got %q", numStr)
		}
	}

	headReq := httptest.NewRequest(http.MethodHead, "/health", nil)
	headRec := httptest.NewRecorder()
	app.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD /health status = %d, want 200", headRec.Code)
	}
	assertSetAHeaders(t, headRec.Header())
	if headRec.Body.Len() != 0 {
		t.Fatalf("HEAD /health expected empty body, got %q", headRec.Body.String())
	}

	postReq := httptest.NewRequest(http.MethodPost, "/health", nil)
	postRec := httptest.NewRecorder()
	app.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusNotFound || !strings.Contains(postRec.Body.String(), "Cannot POST /health") {
		t.Fatalf("POST /health = %d %q, want Express 404", postRec.Code, postRec.Body.String())
	}
}

func TestAboutMatchesPascalLowerSubpathAndAnyMethod(t *testing.T) {
	app := buildTestApp(t, newTestState(t, t.TempDir(), nil, nil))

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/About"},
		{http.MethodGet, "/api/about"},
		{http.MethodGet, "/api/About/"},
		{http.MethodPost, "/api/About/extra/segment"},
		{http.MethodDelete, "/api/about/sub"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status = %d, want 200 (body=%q)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		assertSetAHeaders(t, rec.Header())
		text := rec.Body.String()
		if !strings.HasPrefix(text, `{"status":"ok","name":"CNC Blog Backend API","timestamp":"`) || !strings.HasSuffix(text, `Z"}`) {
			t.Fatalf("%s %s unexpected body: %q", tc.method, tc.path, text)
		}
		var parsed map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal %s %s: %v", tc.method, tc.path, err)
		}
		ts := parsed["timestamp"]
		if len(ts) != 24 || ts[19] != '.' || !strings.HasSuffix(ts, "Z") {
			t.Fatalf("%s %s expected 24-char ISO-8601 millis timestamp, got %q", tc.method, tc.path, ts)
		}
	}

	// HEAD /api/about yields empty body with JSON headers + weak ETag.
	headRec := httptest.NewRecorder()
	app.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/api/about", nil))
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD /api/about = %d len=%d", headRec.Code, headRec.Body.Len())
	}
	assertSetAHeaders(t, headRec.Header())

	// Double trailing slash normalizes to /api/about/ (empty rest) -> Express 404 HTML.
	dblRec := httptest.NewRecorder()
	app.ServeHTTP(dblRec, httptest.NewRequest(http.MethodGet, "/api/About//", nil))
	if dblRec.Code != http.StatusNotFound || !strings.Contains(dblRec.Body.String(), "Cannot GET /api/About//") {
		t.Fatalf("GET /api/About// = %d %q, want Express 404", dblRec.Code, dblRec.Body.String())
	}
}

func TestUploadNoFileAndMultipartSuccessAndUnexpectedFieldCleanup(t *testing.T) {
	dir := t.TempDir()
	app := buildTestApp(t, newTestState(t, dir, nil, nil))

	// Case 042: POST /api/Upload/Images with no multipart body -> 400 JSON
	noFileReq := httptest.NewRequest(http.MethodPost, "/api/Upload/Images", nil)
	noFileReq.Header.Set("Host", "127.0.0.1:4321")
	noFileRec := httptest.NewRecorder()
	app.ServeHTTP(noFileRec, noFileReq)
	if noFileRec.Code != http.StatusBadRequest {
		t.Fatalf("no-file status = %d, want 400", noFileRec.Code)
	}
	assertSetAHeaders(t, noFileRec.Header())
	if got := noFileRec.Body.String(); got != `{"status":400,"message":"No file uploaded"}` {
		t.Fatalf("no-file body = %q", got)
	}

	const boundary = "----cncBlogTestBoundary7MA4YWxkTrZu0gW"
	postMultipart := func(target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
		req.Header.Set("Host", "127.0.0.1:4321")
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}

	// Case 043: POST /api/upload/images with valid multipart field "file"
	payload := fmt.Sprintf(
		"--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"sample.txt\"\r\nContent-Type: text/plain\r\n\r\ncnc-blog-upload-sample-content\r\n--%s--\r\n",
		boundary, boundary,
	)
	uploadRec := postMultipart("/api/upload/images", payload)
	if uploadRec.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body = %q", uploadRec.Code, uploadRec.Body.String())
	}
	assertSetAHeaders(t, uploadRec.Header())
	uploadText := uploadRec.Body.String()
	if !strings.HasPrefix(uploadText, `{"message":"Upload success","filePath":"http://127.0.0.1:4321/images/`) ||
		!strings.HasSuffix(uploadText, `-sample.txt"}`) {
		t.Fatalf("unexpected upload response: %q", uploadText)
	}
	var parsed map[string]string
	if err := json.Unmarshal(uploadRec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	savedName := strings.TrimPrefix(parsed["filePath"], "http://127.0.0.1:4321/images/")
	diskBytes, err := os.ReadFile(filepath.Join(dir, savedName))
	if err != nil || string(diskBytes) != "cnc-blog-upload-sample-content" {
		t.Fatalf("disk read = (%q, %v)", string(diskBytes), err)
	}

	// Round-trip: uploaded file is immediately served via GET /images/<filename>
	fetchRec := httptest.NewRecorder()
	app.ServeHTTP(fetchRec, httptest.NewRequest(http.MethodGet, "/images/"+savedName, nil))
	if fetchRec.Code != http.StatusOK || fetchRec.Body.String() != "cnc-blog-upload-sample-content" {
		t.Fatalf("round-trip GET = %d %q", fetchRec.Code, fetchRec.Body.String())
	}

	// Path-traversal filename is sanitized to basename inside images_dir (never escapes).
	traversalPayload := fmt.Sprintf(
		"--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"../../safe-name.txt\"\r\nContent-Type: text/plain\r\n\r\nsafe\r\n--%s--\r\n",
		boundary, boundary,
	)
	traversalRec := postMultipart("/api/Upload/Images", traversalPayload)
	if traversalRec.Code != http.StatusOK ||
		!strings.HasSuffix(traversalRec.Body.String(), `-safe-name.txt"}`) ||
		strings.Contains(traversalRec.Body.String(), "..") {
		t.Fatalf("unexpected traversal response: %d %q", traversalRec.Code, traversalRec.Body.String())
	}

	// Trailing-slash filename ("foo/bar/") must be treated as empty (busboy parity, unlike filepath.Base).
	trailingSlashPayload := fmt.Sprintf(
		"--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"foo/bar/\"\r\nContent-Type: text/plain\r\n\r\nignored\r\n--%s--\r\n",
		boundary, boundary,
	)
	trailingSlashRec := postMultipart("/api/upload/images", trailingSlashPayload)
	if trailingSlashRec.Code != http.StatusBadRequest ||
		trailingSlashRec.Body.String() != `{"status":400,"message":"No file uploaded"}` {
		t.Fatalf("trailing-slash filename = %d %q, want 400 No file uploaded", trailingSlashRec.Code, trailingSlashRec.Body.String())
	}

	// Empty filename or text-only multipart -> 400 No file uploaded
	emptyNamePayload := fmt.Sprintf(
		"--%s\r\nContent-Disposition: form-data; name=\"note\"\r\n\r\nhello\r\n--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"\"\r\nContent-Type: application/octet-stream\r\n\r\nignored\r\n--%s--\r\n",
		boundary, boundary, boundary,
	)
	emptyNameRec := postMultipart("/api/upload/images", emptyNamePayload)
	if emptyNameRec.Code != http.StatusBadRequest ||
		emptyNameRec.Body.String() != `{"status":400,"message":"No file uploaded"}` {
		t.Fatalf("empty filename = %d %q", emptyNameRec.Code, emptyNameRec.Body.String())
	}

	// Unexpected field name -> 500 Unexpected field
	wrongFieldPayload := fmt.Sprintf(
		"--%s\r\nContent-Disposition: form-data; name=\"avatar\"; filename=\"pic.png\"\r\nContent-Type: image/png\r\n\r\nhi\r\n--%s--\r\n",
		boundary, boundary,
	)
	wrongFieldRec := postMultipart("/api/upload/images", wrongFieldPayload)
	if wrongFieldRec.Code != http.StatusInternalServerError ||
		wrongFieldRec.Body.String() != `{"title":"Not Found","message":"Unexpected field"}` {
		t.Fatalf("wrong field = %d %q", wrongFieldRec.Code, wrongFieldRec.Body.String())
	}

	// Second file in same request -> 500 Unexpected field and unlinks the first uploaded file.
	twoFilesPayload := fmt.Sprintf(
		"--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"first-cleanup.txt\"\r\nContent-Type: text/plain\r\n\r\nhello\r\n--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"second.txt\"\r\nContent-Type: text/plain\r\n\r\nworld\r\n--%s--\r\n",
		boundary, boundary, boundary,
	)
	twoFilesRec := postMultipart("/api/upload/images", twoFilesPayload)
	if twoFilesRec.Code != http.StatusInternalServerError {
		t.Fatalf("two files status = %d, want 500", twoFilesRec.Code)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), "first-cleanup.txt") {
			t.Fatalf("expected first file to be unlinked after unexpected second file, found %q", entry.Name())
		}
	}
}

func TestUploadUsesBackendURLAndCreatesMissingImagesDir(t *testing.T) {
	nestedDir := filepath.Join(t.TempDir(), "nested", "images")
	if _, err := os.Stat(nestedDir); !os.IsNotExist(err) {
		t.Fatalf("expected nested dir not to exist yet")
	}
	app := buildTestApp(t, newTestState(t, nestedDir, strPtr("  https://api.codeandcafe.com///  "), nil))

	const boundary = "----cncBlogBackendUrlBoundary"
	payload := fmt.Sprintf(
		"--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"banner.png\"\r\nContent-Type: image/png\r\n\r\nPNGDATA\r\n--%s--\r\n",
		boundary, boundary,
	)
	req := httptest.NewRequest(http.MethodPost, "/api/Upload/Images", strings.NewReader(payload))
	req.Header.Set("Host", "127.0.0.1:4321")
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	assertSetAHeaders(t, rec.Header())
	text := rec.Body.String()
	if !strings.HasPrefix(text, `{"message":"Upload success","filePath":"https://api.codeandcafe.com/images/`) ||
		!strings.HasSuffix(text, `-banner.png"}`) {
		t.Fatalf("unexpected upload response: %q", text)
	}
	info, err := os.Stat(nestedDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected nested images dir created, err=%v", err)
	}
}

func TestStaticImagesHitHead304MissAndDotfileBlocking(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "test-fixture.txt"), []byte("cnc-blog static image fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "MixedCase.txt"), []byte("mixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "imagesfoo.txt"), []byte("prefix-check"), 0o644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "nested.txt"), []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}

	st := newTestState(t, dir, nil, nil)
	app := buildTestApp(t, st)

	// Case 005: GET /images/test-fixture.txt
	getRec := httptest.NewRecorder()
	app.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/images/test-fixture.txt", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET static status = %d", getRec.Code)
	}
	if got := getRec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("Accept-Ranges = %q, want bytes", got)
	}
	if got := getRec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("ACAC = %q, want true", got)
	}
	if got := getRec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
		t.Errorf("ACAO = %q, want http://localhost:3000", got)
	}
	if got := getRec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("Cache-Control = %q", got)
	}
	if got := getRec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := getRec.Header().Get("Vary"); got != "Origin" {
		t.Errorf("Vary = %q, want Origin", got)
	}
	if getRec.Header().Get("Last-Modified") == "" {
		t.Errorf("expected Last-Modified header")
	}
	etag := getRec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("expected weak ETag on static hit, got %q", etag)
	}
	if getRec.Body.String() != "cnc-blog static image fixture\n" {
		t.Fatalf("GET static body = %q", getRec.Body.String())
	}

	// Case 006: HEAD /images/test-fixture.txt
	headRec := httptest.NewRecorder()
	app.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/images/test-fixture.txt", nil))
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD static status = %d", headRec.Code)
	}
	if got := headRec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("HEAD Accept-Ranges = %q", got)
	}
	if got := headRec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("HEAD Cache-Control = %q", got)
	}
	if got := headRec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("HEAD Content-Type = %q", got)
	}
	if headRec.Header().Get("Last-Modified") == "" {
		t.Errorf("HEAD expected Last-Modified")
	}
	if got := headRec.Header().Get("ETag"); got != etag {
		t.Errorf("HEAD ETag = %q, want %q", got, etag)
	}
	if headRec.Body.Len() != 0 {
		t.Errorf("HEAD expected empty body, got %q", headRec.Body.String())
	}

	// Conditional If-None-Match with returned weak ETag -> 304 Not Modified with weak ETag
	inmReq := httptest.NewRequest(http.MethodGet, "/images/test-fixture.txt", nil)
	inmReq.Header.Set("If-None-Match", etag)
	inmRec := httptest.NewRecorder()
	app.ServeHTTP(inmRec, inmReq)
	if inmRec.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", inmRec.Code)
	}
	if got := inmRec.Header().Get("ETag"); got != etag {
		t.Fatalf("304 ETag = %q, want %q", got, etag)
	}
	if inmRec.Body.Len() != 0 {
		t.Fatalf("304 expected empty body, got %q", inmRec.Body.String())
	}

	// Range request -> 206 Partial Content with Cache-Control preserved
	rangeReq := httptest.NewRequest(http.MethodGet, "/images/test-fixture.txt", nil)
	rangeReq.Header.Set("Range", "bytes=0-7")
	rangeRec := httptest.NewRecorder()
	app.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent || rangeRec.Body.String() != "cnc-blog" {
		t.Fatalf("Range GET = %d %q", rangeRec.Code, rangeRec.Body.String())
	}

	// JSON static file gets "; charset=utf-8"
	jsonRec := httptest.NewRecorder()
	app.ServeHTTP(jsonRec, httptest.NewRequest(http.MethodGet, "/images/meta.json", nil))
	if jsonRec.Code != http.StatusOK || jsonRec.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("JSON static = %d ct=%q", jsonRec.Code, jsonRec.Header().Get("Content-Type"))
	}

	// Parity helper upgrades strong ETag and application/javascript to UTF-8.
	hdr := http.Header{}
	hdr.Set("ETag", `"abc123"`)
	hdr.Set("Content-Type", "application/javascript")
	ensureWeakETag(hdr)
	ensureUTF8CharsetForScriptOrJSON(hdr)
	if hdr.Get("ETag") != `W/"abc123"` {
		t.Errorf("ensureWeakETag = %q", hdr.Get("ETag"))
	}
	if hdr.Get("Content-Type") != "application/javascript; charset=utf-8" {
		t.Errorf("ensureUTF8CharsetForScriptOrJSON = %q", hdr.Get("Content-Type"))
	}

	// Uppercase /IMAGES/ prefix preserves exact filename casing.
	mixedRec := httptest.NewRecorder()
	app.ServeHTTP(mixedRec, httptest.NewRequest(http.MethodGet, "/IMAGES/MixedCase.txt", nil))
	if mixedRec.Code != http.StatusOK || mixedRec.Body.String() != "mixed\n" {
		t.Fatalf("mixed-case static = %d %q", mixedRec.Code, mixedRec.Body.String())
	}

	// Nested file works; stripped-prefix mount serves /imagesfoo.txt without double-stripping "/images".
	nestedRec := httptest.NewRecorder()
	app.ServeHTTP(nestedRec, httptest.NewRequest(http.MethodGet, "/images/sub/nested.txt", nil))
	if nestedRec.Code != http.StatusOK || nestedRec.Body.String() != "nested" {
		t.Fatalf("nested static = %d %q", nestedRec.Code, nestedRec.Body.String())
	}
	stripped := http.StripPrefix("/images", StaticImagesHandler(st))
	prefixRec := httptest.NewRecorder()
	stripped.ServeHTTP(prefixRec, httptest.NewRequest(http.MethodGet, "/images/imagesfoo.txt", nil))
	if prefixRec.Code != http.StatusOK || prefixRec.Body.String() != "prefix-check" {
		t.Fatalf("stripped prefix imagesfoo.txt = %d %q", prefixRec.Code, prefixRec.Body.String())
	}

	// Case 007: misses, dotfiles, traversal, NUL, directory, trailing slash, non-GET/HEAD -> Express 404 HTML
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/images/does-not-exist.png"},
		{http.MethodGet, "/images/.env"},
		{http.MethodGet, "/images/%2eenv"},
		{http.MethodGet, "/images/%2e%2e/Cargo.toml"},
		{http.MethodGet, "/images/..%5cCargo.toml"},
		{http.MethodGet, "/images/evil%00.txt"},
		{http.MethodGet, "/images/sub"},
		{http.MethodGet, "/images/test-fixture.txt/"},
		{http.MethodGet, "/images/"},
		{http.MethodPost, "/images/test-fixture.txt"},
	} {
		missRec := httptest.NewRecorder()
		app.ServeHTTP(missRec, httptest.NewRequest(tc.method, tc.path, nil))
		if missRec.Code != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404", tc.method, tc.path, missRec.Code)
			continue
		}
		if got := missRec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Errorf("%s %s Content-Type = %q", tc.method, tc.path, got)
		}
		if got := missRec.Header().Get("Content-Security-Policy"); got != "default-src 'none'" {
			t.Errorf("%s %s CSP = %q", tc.method, tc.path, got)
		}
		if got := missRec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s %s XCTO = %q", tc.method, tc.path, got)
		}
		if got := missRec.Header().Get("ETag"); got != "" {
			t.Errorf("%s %s expected no ETag, got %q", tc.method, tc.path, got)
		}
		want := fmt.Sprintf(
			"<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>Cannot %s %s</pre>\n</body>\n</html>\n",
			tc.method,
			tc.path,
		)
		if missRec.Body.String() != want {
			t.Errorf("%s %s body = %q, want %q", tc.method, tc.path, missRec.Body.String(), want)
		}
	}
}

func TestJSONRoutesCompressWithGzipAndBrWhenAccepted(t *testing.T) {
	app := buildTestApp(t, newTestState(t, t.TempDir(), nil, nil))

	for _, enc := range []string{"gzip", "br"} {
		req := httptest.NewRequest(http.MethodGet, "/api/about", nil)
		req.Header.Set("Accept-Encoding", enc)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", enc, rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != enc {
			t.Fatalf("%s Content-Encoding = %q, want %q", enc, got, enc)
		}
		varyLower := strings.ToLower(rec.Header().Get("Vary"))
		if !strings.Contains(varyLower, "accept-encoding") {
			t.Errorf("%s expected Vary to include accept-encoding, got %q", enc, rec.Header().Get("Vary"))
		}
		if !strings.Contains(varyLower, "origin") {
			t.Errorf("%s expected Vary to include origin, got %q", enc, rec.Header().Get("Vary"))
		}
	}
}

func TestUploadImageUsesS3BlogBucketAndEnforces20MBCapWhenConfigured(t *testing.T) {
	type capturedReq struct {
		method      string
		requestURI  string
		contentType string
		userAgent   string
		bodyLen     int
	}
	var mu sync.Mutex
	var captured []capturedReq

	mockS3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, capturedReq{
			method:      r.Method,
			requestURI:  r.RequestURI,
			contentType: r.Header.Get("Content-Type"),
			userAgent:   r.Header.Get("User-Agent"),
			bodyLen:     len(body),
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer mockS3.Close()

	s3Cfg := config.S3Config{
		Endpoint:        mockS3.URL,
		PublicURL:       "https://s3.codeandcafe.com/cnc-blog",
		Bucket:          "cnc-blog",
		ChatBucket:      "cnc-blog-chat",
		Region:          "us-east-1",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	s3Client, err := s3.NewS3Client(s3Cfg)
	if err != nil {
		t.Fatalf("NewS3Client: %v", err)
	}
	st := newTestState(t, t.TempDir(), nil, s3Client)
	st.Config.S3 = &s3Cfg
	app := buildTestApp(t, st)

	const boundary = "----cncBlogS3UploadBoundary"
	var pngPart bytes.Buffer
	fmt.Fprintf(&pngPart, "--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"my cover.png\"\r\nContent-Type: application/octet-stream\r\n\r\n", boundary)
	pngPart.Write([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 1, 2, 3})
	fmt.Fprintf(&pngPart, "\r\n--%s--\r\n", boundary)

	req := httptest.NewRequest(http.MethodPost, "/api/upload/images", &pngPart)
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("S3 upload status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var parsed map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["message"] != "Upload success" {
		t.Fatalf("message = %q", parsed["message"])
	}
	filePath := parsed["filePath"]
	if !strings.HasPrefix(filePath, "https://s3.codeandcafe.com/cnc-blog/blog/images/") ||
		!strings.HasSuffix(filePath, "-my%20cover.png") {
		t.Fatalf("unexpected S3 filePath: %q", filePath)
	}

	mu.Lock()
	if len(captured) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 S3 request, got %d", len(captured))
	}
	first := captured[0]
	mu.Unlock()
	if first.method != http.MethodPut || !strings.HasPrefix(first.requestURI, "/cnc-blog/blog/images/") {
		t.Fatalf("expected blog bucket path-style PUT, got %s %s", first.method, first.requestURI)
	}
	if first.contentType != "image/png" {
		t.Fatalf("expected magic-byte sniffed image/png Content-Type, got %q", first.contentType)
	}
	if first.userAgent != "cnc-blog-api/1.0" {
		t.Fatalf("expected Cloudflare-safe User-Agent, got %q", first.userAgent)
	}
	if first.bodyLen != 11 {
		t.Fatalf("expected 11 uploaded bytes, got %d", first.bodyLen)
	}

	// Second file in same request -> 500 Unexpected field and DELETEs the already-uploaded first key.
	twoFiles := fmt.Sprintf(
		"--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"one.txt\"\r\nContent-Type: text/plain\r\n\r\n1\r\n--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"two.txt\"\r\nContent-Type: text/plain\r\n\r\n2\r\n--%s--\r\n",
		boundary, boundary, boundary,
	)
	twoReq := httptest.NewRequest(http.MethodPost, "/api/upload/images", strings.NewReader(twoFiles))
	twoReq.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	twoRec := httptest.NewRecorder()
	app.ServeHTTP(twoRec, twoReq)
	if twoRec.Code != http.StatusInternalServerError {
		t.Fatalf("S3 two files status = %d, want 500", twoRec.Code)
	}
	mu.Lock()
	if len(captured) != 3 || captured[1].method != http.MethodPut || captured[2].method != http.MethodDelete ||
		captured[1].requestURI != captured[2].requestURI {
		mu.Unlock()
		t.Fatalf("expected PUT then rollback DELETE of same key, got %+v", captured)
	}
	beforeBig := len(captured)
	mu.Unlock()

	// Oversized (> 20 MB) upload returns 413 Payload Too Large without hitting S3.
	var bigPart bytes.Buffer
	bigPart.Grow(MaxBlogImageUploadBytes + 1024)
	fmt.Fprintf(&bigPart, "--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"huge.png\"\r\nContent-Type: image/png\r\n\r\n", boundary)
	bigPart.Write(bytes.Repeat([]byte{'A'}, MaxBlogImageUploadBytes+1))
	fmt.Fprintf(&bigPart, "\r\n--%s--\r\n", boundary)

	bigReq := httptest.NewRequest(http.MethodPost, "/api/upload/images", &bigPart)
	bigReq.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	bigRec := httptest.NewRecorder()
	app.ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413 (body=%q)", bigRec.Code, bigRec.Body.String())
	}
	if bigRec.Body.String() != `{"status":413,"message":"Uploaded image exceeds 20 MB limit"}` {
		t.Fatalf("oversized body = %q", bigRec.Body.String())
	}
	mu.Lock()
	afterBig := len(captured)
	mu.Unlock()
	if afterBig != beforeBig {
		t.Fatalf("expected oversized upload not to hit S3, saw %d new requests", afterBig-beforeBig)
	}
}

func TestHealthReadyEndpoint(t *testing.T) {
	st := newTestState(t, t.TempDir(), nil, nil)
	app := buildTestApp(t, st)

	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health/ready status = %d, want 200", rec.Code)
	}
	if gotCC := rec.Header().Get("Cache-Control"); gotCC != apperr.CacheControlPrivateNoStore {
		t.Fatalf("GET /health/ready Cache-Control = %q, want %q", gotCC, apperr.CacheControlPrivateNoStore)
	}
	const wantDisabled = `{"status":"ok","postgres":"disabled","redis":"disabled"}`
	if rec.Body.String() != wantDisabled {
		t.Fatalf("GET /health/ready body = %q, want %q", rec.Body.String(), wantDisabled)
	}

	headRec := httptest.NewRecorder()
	app.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/health/ready", nil))
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD /health/ready = %d len=%d, want 200 empty body", headRec.Code, headRec.Body.Len())
	}

	rc, err := redisclient.New(config.RedisConfig{URL: "redis://default:secret@127.0.0.1:1/0"})
	if err != nil {
		t.Fatalf("redisclient.New failed: %v", err)
	}
	t.Cleanup(func() {
		_ = rc.Close()
	})
	st.Redis = rc

	degRec := httptest.NewRecorder()
	app.ServeHTTP(degRec, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if degRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("degraded GET /health/ready status = %d, want 503", degRec.Code)
	}
	if gotCC := degRec.Header().Get("Cache-Control"); gotCC != apperr.CacheControlPrivateNoStore {
		t.Fatalf("degraded GET /health/ready Cache-Control = %q, want %q", gotCC, apperr.CacheControlPrivateNoStore)
	}
	var payload readyResponse
	if unmarshalErr := json.Unmarshal(degRec.Body.Bytes(), &payload); unmarshalErr != nil {
		t.Fatalf("invalid degraded JSON %q: %v", degRec.Body.String(), unmarshalErr)
	}
	if payload.Status != "degraded" || payload.Redis != "error" || payload.Postgres != "disabled" {
		t.Fatalf("unexpected degraded payload: %+v", payload)
	}
	if strings.Contains(degRec.Body.String(), "127.0.0.1") || strings.Contains(degRec.Body.String(), "secret") {
		t.Fatalf("degraded body leaked internal host or secret: %q", degRec.Body.String())
	}
}

func TestMobileAppReleaseEndpoint(t *testing.T) {
	// 1. S3 disabled -> 404
	stNoS3 := newTestState(t, t.TempDir(), nil, nil)
	appNoS3 := buildTestApp(t, stNoS3)
	recNoS3 := httptest.NewRecorder()
	appNoS3.ServeHTTP(recNoS3, httptest.NewRequest(http.MethodGet, "/api/mobile-app/release", nil))
	if recNoS3.Code != http.StatusNotFound {
		t.Fatalf("S3 disabled status = %d, want 404", recNoS3.Code)
	}

	// 2. Mock S3 server scenarios
	var mu sync.Mutex
	s3Requests := 0
	s3Mode := "ok"
	const prettyManifest = "{\n  \"versionName\": \"1.2.2\",\n  \"versionCode\": 8\n}"
	const wantCompacted = `{"versionName":"1.2.2","versionCode":8}`

	mockS3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s3Requests++
		mode := s3Mode
		mu.Unlock()

		if r.Method != http.MethodGet || r.RequestURI != "/cnc-blog/releases/android/latest.json" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch mode {
		case "not_found":
			w.WriteHeader(http.StatusNotFound)
		case "invalid":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "not-json")
		default:
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, prettyManifest)
		}
	}))
	defer mockS3.Close()

	s3Cfg := config.S3Config{
		Endpoint:        mockS3.URL,
		PublicURL:       "https://s3.codeandcafe.com/cnc-blog",
		Bucket:          "cnc-blog",
		ChatBucket:      "cnc-blog-chat",
		Region:          "us-east-1",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	s3Client, err := s3.NewS3Client(s3Cfg)
	if err != nil {
		t.Fatalf("NewS3Client: %v", err)
	}

	// Without Redis attached: test GET 200, Cache-Control, ETag, 304, HEAD, 404, 502
	st := newTestState(t, t.TempDir(), nil, s3Client)
	app := buildTestApp(t, st)

	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/mobile-app/release", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/mobile-app/release status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != wantCompacted {
		t.Fatalf("body = %q, want %q", rec.Body.String(), wantCompacted)
	}
	if gotCC := rec.Header().Get("Cache-Control"); gotCC != mobileReleaseCacheControl {
		t.Fatalf("Cache-Control = %q, want %q", gotCC, mobileReleaseCacheControl)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected non-empty ETag on GET /api/mobile-app/release")
	}

	condReq := httptest.NewRequest(http.MethodGet, "/api/mobile-app/release", nil)
	condReq.Header.Set("If-None-Match", etag)
	condRec := httptest.NewRecorder()
	app.ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified || condRec.Body.Len() != 0 {
		t.Fatalf("If-None-Match = %d len=%d, want 304 empty body", condRec.Code, condRec.Body.Len())
	}

	headRec := httptest.NewRecorder()
	app.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/api/mobile-app/release", nil))
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD = %d len=%d, want 200 empty body", headRec.Code, headRec.Body.Len())
	}
	if headRec.Header().Get("ETag") != etag {
		t.Fatalf("HEAD ETag = %q, want %q", headRec.Header().Get("ETag"), etag)
	}
	if headRec.Header().Get("Content-Length") != fmt.Sprintf("%d", len(wantCompacted)) {
		t.Fatalf("HEAD Content-Length = %q, want %d", headRec.Header().Get("Content-Length"), len(wantCompacted))
	}

	// S3 404 -> 404; S3 invalid JSON -> 502
	mu.Lock()
	s3Mode = "not_found"
	mu.Unlock()
	nfRec := httptest.NewRecorder()
	app.ServeHTTP(nfRec, httptest.NewRequest(http.MethodGet, "/api/mobile-app/release", nil))
	if nfRec.Code != http.StatusNotFound {
		t.Fatalf("S3 404 status = %d, want 404", nfRec.Code)
	}

	mu.Lock()
	s3Mode = "invalid"
	mu.Unlock()
	badRec := httptest.NewRecorder()
	app.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/api/mobile-app/release", nil))
	if badRec.Code != http.StatusBadGateway {
		t.Fatalf("S3 invalid JSON status = %d, want 502", badRec.Code)
	}

	// 3. Redis-backed caching check (when TEST_REDIS_URL is configured)
	testRedisURL := strings.TrimSpace(os.Getenv("TEST_REDIS_URL"))
	if testRedisURL == "" {
		return
	}
	rc, rErr := redisclient.New(config.RedisConfig{URL: testRedisURL})
	if rErr != nil {
		t.Fatalf("redisclient.New failed: %v", rErr)
	}
	t.Cleanup(func() {
		_ = rc.Close()
	})

	bgCtx := context.Background()
	redisclient.Delete(bgCtx, rc, redisclient.KeyMobileReleaseAndroid)
	t.Cleanup(func() {
		redisclient.Delete(bgCtx, rc, redisclient.KeyMobileReleaseAndroid)
	})

	mu.Lock()
	s3Mode = "ok"
	s3Requests = 0
	mu.Unlock()

	stRedis := newTestState(t, t.TempDir(), nil, s3Client)
	stRedis.Redis = rc
	appRedis := buildTestApp(t, stRedis)

	firstRec := httptest.NewRecorder()
	appRedis.ServeHTTP(firstRec, httptest.NewRequest(http.MethodGet, "/api/mobile-app/release", nil))
	if firstRec.Code != http.StatusOK || firstRec.Body.String() != wantCompacted {
		t.Fatalf("first Redis GET = %d body=%q, want 200 %q", firstRec.Code, firstRec.Body.String(), wantCompacted)
	}
	mu.Lock()
	afterFirst := s3Requests
	mu.Unlock()
	if afterFirst != 1 {
		t.Fatalf("after first GET, s3Requests = %d, want 1", afterFirst)
	}

	ttl, ttlErr := rc.Raw().TTL(bgCtx, redisclient.KeyMobileReleaseAndroid).Result()
	if ttlErr != nil {
		t.Fatalf("Redis TTL check failed: %v", ttlErr)
	}
	if ttl < time.Second || ttl > redisclient.TTLMobileRelease {
		t.Fatalf("cached TTL = %v, want between 1s and %v", ttl, redisclient.TTLMobileRelease)
	}

	secondRec := httptest.NewRecorder()
	appRedis.ServeHTTP(secondRec, httptest.NewRequest(http.MethodGet, "/api/mobile-app/release", nil))
	if secondRec.Code != http.StatusOK || secondRec.Body.String() != wantCompacted {
		t.Fatalf("second Redis GET = %d body=%q, want 200 %q", secondRec.Code, secondRec.Body.String(), wantCompacted)
	}
	mu.Lock()
	afterSecond := s3Requests
	mu.Unlock()
	if afterSecond != 1 {
		t.Fatalf("second GET hit S3 (s3Requests = %d, want 1)", afterSecond)
	}
}
