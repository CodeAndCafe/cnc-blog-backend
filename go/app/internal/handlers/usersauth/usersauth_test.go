package usersauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/mailer"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

const (
	recordingSecret = "test-recording-secret-key"
	legacyIntJWT    = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJ1c2VyIjp7InVzZXJuYW1lIjoidGVzdHVzZXIiLCJlbWFpbCI6InRlc3RAZXhhbXBsZS5jb20iLCJpZCI6MX0sImlhdCI6MTcwMDAwMDAwMCwiZXhwIjo0MTAyNDQ0ODAwfQ.MCaa0BZXZCqT0MR8YdjxZ0Qb7tBPNylJFS38RqfTkBg"
)

func strPtr(s string) *string      { return &s }
func f64Ptr(v float64) *float64    { return &v }
func singleAud(s string) *audience { return &audience{values: []string{s}, isMulti: false} }
func multiAud(vs ...string) *audience {
	return &audience{values: vs, isMulti: true}
}

func testState(t *testing.T, rauthy *config.RauthyConfig, isProduction bool) *state.AppState {
	t.Helper()
	databaseURL := "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test"
	pool, err := db.CreateLazyPool(context.Background(), databaseURL)
	if err != nil {
		t.Fatalf("CreateLazyPool failed: %v", err)
	}
	t.Cleanup(pool.Close)

	sessionSecret := "test-session-secret"
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       databaseURL,
		AccessTokenSecret: recordingSecret,
		SessionSecret:     sessionSecret,
		IsProduction:      isProduction,
		CorsOrigin:        "http://localhost:3000",
		BackendURL:        nil,
		AppURL:            "http://localhost:3000",
		ImagesDir:         "src/images",
		Rauthy:            rauthy,
		LiveKit:           nil,
		S3:                nil,
	}
	return &state.AppState{
		Config:             cfg,
		DB:                 pool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       state.DeriveCookieKey(sessionSecret),
		StartTime:          time.Now(),
		ImagesDir:          "src/images",
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		S3:                 nil,
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
}

func sampleRauthyConfig() *config.RauthyConfig {
	return &config.RauthyConfig{
		IssuerBase:       "https://sso.example.com/auth/v1",
		RawIssuer:        "https://sso.example.com/auth/v1/",
		AuthorizationURL: "https://sso.example.com/auth/v1/oidc/authorize",
		TokenURL:         "https://sso.example.com/auth/v1/oidc/token",
		UserinfoURL:      "https://sso.example.com/auth/v1/oidc/userinfo",
		LogoutURL:        "https://sso.example.com/auth/v1/oidc/logout",
		ClientID:         "cnc-blog",
		ClientSecret:     "cnc-client-secret",
		CallbackURL:      strPtr("http://localhost:3001/auth/rauthy/callback"),
	}
}

func TestRegisterRoutesNoPanic(t *testing.T) {
	st := testState(t, nil, false)
	mux := http.NewServeMux()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("RegisterRoutes panicked: %v", r)
		}
	}()
	RegisterRoutes(mux, st)

	expected := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/users"},
		{http.MethodPost, "/api/users/login"},
		{http.MethodPost, "/api/users/verify-email"},
		{http.MethodPost, "/api/auth/verify-email"},
		{http.MethodPost, "/api/users/resend-verification"},
		{http.MethodPost, "/api/auth/resend-verification"},
		{http.MethodPost, "/api/users/forgot-password"},
		{http.MethodPost, "/api/auth/forgot-password"},
		{http.MethodPost, "/api/users/reset-password"},
		{http.MethodPost, "/api/auth/reset-password"},
		{http.MethodGet, "/api/users/profile"},
		{http.MethodGet, "/auth/rauthy"},
		{http.MethodGet, "/auth/rauthy/callback"},
		{http.MethodGet, "/auth/sso-callback"},
		{http.MethodGet, "/auth/logout"},
	}
	for _, tc := range expected {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		_, pattern := mux.Handler(req)
		want := tc.method + " " + tc.path
		if pattern != want {
			t.Errorf("%s %s matched pattern %q, want %q", tc.method, tc.path, pattern, want)
		}
	}
}

func TestJSTruthinessMatchesECMAScript(t *testing.T) {
	if isJSTruthy(nil, false) {
		t.Fatal("missing value must be falsy")
	}
	falsy := []any{nil, false, 0, 0.0, json.Number("0"), json.Number("0.0"), ""}
	for _, v := range falsy {
		if isJSTruthy(v, true) {
			t.Errorf("expected %#v to be falsy", v)
		}
	}

	truthy := []any{true, 1, -1, json.Number("1"), json.Number("-1"), "x", []any{}, map[string]any{}}
	for _, v := range truthy {
		if !isJSTruthy(v, true) {
			t.Errorf("expected %#v to be truthy", v)
		}
	}
}

func TestLoginResponsePreservesExactKeyOrder(t *testing.T) {
	id := uuid.MustParse("550e8400-e29b-41d4-a716-446655440000")
	payload := loginResponse{
		Token:  "eyJhbGciOiJIUzI1NiJ9.e30.sig",
		UserID: id,
	}
	got, err := apperr.MarshalJSONNoEscape(payload)
	if err != nil {
		t.Fatalf("MarshalJSONNoEscape failed: %v", err)
	}
	want := `{"token":"eyJhbGciOiJIUzI1NiJ9.e30.sig","userId":"550e8400-e29b-41d4-a716-446655440000"}`
	if string(got) != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestIDTokenDecodeAndValidationEnforcesIssuerAudAzpAndRauthyNames(t *testing.T) {
	rawIss := "https://sso.example.com/auth/v1/"
	strippedIss := "https://sso.example.com/auth/v1"
	clientID := "cnc-blog"

	rawPayload, err := json.Marshal(map[string]any{
		"iss":         rawIss,
		"sub":         "sub-123",
		"aud":         clientID,
		"exp":         2000.0,
		"iat":         1000.0,
		"given_name":  "Hiếu",
		"family_name": "Lương Minh",
		"email":       "minhhieudn98@gmail.com",
	})
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(rawPayload)
	jwtStr := "eyJhbGciOiJFZERTQSJ9." + payloadB64 + ".sig"

	claims, errMsg, ok := decodeIDTokenClaims(jwtStr)
	if !ok {
		t.Fatalf("decodeIDTokenClaims failed: %s", errMsg)
	}
	wantValid := idTokenValidation{kind: idTokenValid, sub: "sub-123"}
	if got := validateIDTokenClaims(&claims, strippedIss, clientID, 1999.5); got != wantValid {
		t.Errorf("stripped iss: got %+v, want %+v", got, wantValid)
	}
	if got := validateIDTokenClaims(&claims, rawIss, clientID, 1999.5); got != wantValid {
		t.Errorf("raw iss: got %+v, want %+v", got, wantValid)
	}
	// Mismatched issuer must fail
	if got := validateIDTokenClaims(&claims, "https://other.example.com/auth/v1", clientID, 1999.5); got.kind != idTokenFailed {
		t.Errorf("mismatched iss: got %+v, want idTokenFailed", got)
	}
	// Zero clock skew: exp == now must fail!
	if got := validateIDTokenClaims(&claims, rawIss, clientID, 2000.0); got.kind != idTokenFailed {
		t.Errorf("exp == now: got %+v, want idTokenFailed", got)
	}

	prof, appErr := extractSSOProfile(&claims, "sub-123")
	if appErr != nil {
		t.Fatalf("extractSSOProfile failed: %v", appErr)
	}
	wantProf := ssoProfile{
		profileID: "sub-123",
		email:     "minhhieudn98@gmail.com",
		username:  "minhhieudn98",
		fullName:  "Hiếu Lương Minh",
	}
	if prof != wantProf {
		t.Errorf("profile: got %+v, want %+v", prof, wantProf)
	}

	// Polymorphic multi-audience requires matching azp
	multiAudNoAZP := idTokenClaims{
		Iss:               strPtr(rawIss),
		Sub:               strPtr("sub-1"),
		Aud:               multiAud(clientID, "other-aud"),
		Azp:               nil,
		Exp:               f64Ptr(2000.0),
		Iat:               f64Ptr(1000.0),
		PreferredUsername: strPtr("alice_pref"),
		Email:             strPtr("alice@example.com"),
	}
	if got := validateIDTokenClaims(&multiAudNoAZP, rawIss, clientID, 1500.0); got.kind != idTokenFailed {
		t.Errorf("multi-aud without azp: got %+v, want idTokenFailed", got)
	}

	multiAudOK := multiAudNoAZP
	multiAudOK.Azp = strPtr(clientID)
	wantSub1 := idTokenValidation{kind: idTokenValid, sub: "sub-1"}
	if got := validateIDTokenClaims(&multiAudOK, rawIss, clientID, 1500.0); got != wantSub1 {
		t.Errorf("multi-aud with azp: got %+v, want %+v", got, wantSub1)
	}

	// Zero exp/iat treated as missing required claim (500)
	zeroExp := multiAudOK
	zeroExp.Exp = f64Ptr(0.0)
	if got := validateIDTokenClaims(&zeroExp, rawIss, clientID, 1500.0); got.kind != idTokenMissingRequired {
		t.Errorf("zero exp: got %+v, want idTokenMissingRequired", got)
	}

	// Empty multi-aud returns Failed (not MissingRequired), matching Rust
	emptyMulti := multiAudOK
	emptyMulti.Aud = multiAud()
	if got := validateIDTokenClaims(&emptyMulti, rawIss, clientID, 1500.0); got.kind != idTokenFailed {
		t.Errorf("empty multi aud: got %+v, want idTokenFailed", got)
	}

	// Empty single aud returns MissingRequired
	emptySingle := multiAudOK
	emptySingle.Aud = singleAud("")
	if got := validateIDTokenClaims(&emptySingle, rawIss, clientID, 1500.0); got.kind != idTokenMissingRequired {
		t.Errorf("empty single aud: got %+v, want idTokenMissingRequired", got)
	}

	// Padded base64url JWT payload decodes identically
	paddedB64 := base64.URLEncoding.EncodeToString(rawPayload)
	if _, msg, ok := decodeIDTokenClaims("hdr." + paddedB64 + ".sig"); !ok {
		t.Errorf("padded base64url decode failed: %s", msg)
	}
}

func TestParseTokenResponseHandlesJSONAndFormURLEncoded(t *testing.T) {
	jsonRes, err := parseTokenResponse([]byte(`{"id_token":"a.b.c","access_token":"tok"}`))
	if err != nil || jsonRes.IDToken == nil || *jsonRes.IDToken != "a.b.c" {
		t.Fatalf("json token response: got (%+v, %v), want id_token=a.b.c", jsonRes, err)
	}

	formRes, err := parseTokenResponse([]byte(`access_token=tok&id_token=x.y.z`))
	if err != nil || formRes.IDToken == nil || *formRes.IDToken != "x.y.z" {
		t.Fatalf("form token response: got (%+v, %v), want id_token=x.y.z", formRes, err)
	}

	if _, err := parseTokenResponse([]byte(`not-valid-anything`)); err == nil {
		t.Fatal("expected error for invalid token response")
	}
	if _, err := parseTokenResponse([]byte(`null`)); err == nil {
		t.Fatal("expected error for null token response")
	}
}

func TestExtractSSOProfileFallbacksHandleMissingNames(t *testing.T) {
	claims := idTokenClaims{
		Email: strPtr("dev@example.com"),
	}
	prof, appErr := extractSSOProfile(&claims, "sub-7")
	if appErr != nil {
		t.Fatalf("extractSSOProfile failed: %v", appErr)
	}
	want := ssoProfile{
		profileID: "sub-7",
		email:     "dev@example.com",
		username:  "dev",
		fullName:  "dev",
	}
	if prof != want {
		t.Fatalf("got %+v, want %+v", prof, want)
	}
}

func TestMergeUserinfoClaimsAndStateVerification(t *testing.T) {
	claims := idTokenClaims{
		Email: strPtr("   "),
		Name:  strPtr("Existing Name"),
	}
	mergeUserinfoClaims(&claims, userInfoClaims{
		Email:             strPtr("enriched@example.com"),
		Name:              strPtr("Should Not Overwrite"),
		GivenName:         strPtr("An"),
		FamilyName:        strPtr("Nguyen"),
		PreferredUsername: strPtr("an_ng"),
	})
	if claims.Email == nil || *claims.Email != "enriched@example.com" {
		t.Errorf("expected email merged, got %v", claims.Email)
	}
	if claims.Name == nil || *claims.Name != "Existing Name" {
		t.Errorf("expected existing name preserved, got %v", claims.Name)
	}
	if claims.PreferredUsername == nil || *claims.PreferredUsername != "an_ng" {
		t.Errorf("expected preferred_username merged, got %v", claims.PreferredUsername)
	}

	signer := middleware.DeriveCookieKey("secret")
	signed := signer.Sign("state123:verifier456:2000")
	makeReq := func(val string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/auth/rauthy/callback", nil)
		if val != "" {
			r.AddCookie(&http.Cookie{Name: stateCookieName, Value: val})
		}
		return r
	}
	if v, ok := verifyCSRFStateAndPKCE(signer, makeReq(signed), "state123", 2000); !ok || v != "verifier456" {
		t.Errorf("expected valid at exact exp boundary, got (%q, %v)", v, ok)
	}
	// Rust axum-extra percent-encoded form (encodes '/', ':', '=', leaves '+' literal) must verify too.
	if encoded := encodeCookieValue(signed); encoded == signed || strings.Contains(encoded, ":") {
		t.Errorf("expected ':' in signed cookie to be percent-encoded, got %q", encoded)
	} else if v, ok := verifyCSRFStateAndPKCE(signer, makeReq(encoded), "state123", 2000); !ok || v != "verifier456" {
		t.Errorf("expected percent-encoded cookie to verify, got (%q, %v)", v, ok)
	}
	if got := encodeCookieValue("a+b/c:d=e-f_g"); got != "a+b%2Fc%3Ad%3De-f_g" {
		t.Errorf("encodeCookieValue: got %q, want %q", got, "a+b%2Fc%3Ad%3De-f_g")
	}
	if _, ok := verifyCSRFStateAndPKCE(signer, makeReq(signed), "state123", 2001); ok {
		t.Error("expected expired cookie to fail")
	}
	if _, ok := verifyCSRFStateAndPKCE(signer, makeReq(signed), "wrong", 1500); ok {
		t.Error("expected mismatched state to fail")
	}
	if _, ok := verifyCSRFStateAndPKCE(signer, makeReq(signer.Sign("state123::2000")), "state123", 1500); ok {
		t.Error("expected empty pkce verifier to fail")
	}
	if _, ok := verifyCSRFStateAndPKCE(signer, makeReq(signed+"tamper"), "state123", 1500); ok {
		t.Error("expected tampered cookie to fail")
	}
}

func TestRegisterAndLoginReturn400OnMissingOrFalsyFields(t *testing.T) {
	app := Routes(testState(t, nil, false))

	// Register missing fields (case 018)
	{
		req := httptest.NewRequest(http.MethodPost, "/api/users", strings.NewReader(`{"username":"incomplete_user"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("case 018 status: got %d, want 400", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Errorf("Content-Type: got %q", ct)
		}
		if rec.Header().Get("ETag") == "" {
			t.Error("expected ETag header")
		}
		if got, want := rec.Body.String(), `{"status":400,"message":"All fields are mandatory!"}`; got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}

	// Register with empty string / falsy value
	{
		body := `{"username":"u","email":"e","password":"","confirmPassword":"p","fullName":"f","dateOfBirth":"d","avatarImageUrl":"a"}`
		req := httptest.NewRequest(http.MethodPost, "/api/users", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("falsy password status: got %d, want 400", rec.Code)
		}
		if got, want := rec.Body.String(), `{"status":400,"message":"All fields are mandatory!"}`; got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}

	// Register with non-string password -> 500 "data must be a string"
	{
		body := `{"username":"u","email":"e","password":123,"confirmPassword":"p","fullName":"f","dateOfBirth":"d","avatarImageUrl":"a"}`
		req := httptest.NewRequest(http.MethodPost, "/api/users", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("non-string password status: got %d, want 500", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "data must be a string") {
			t.Errorf("unexpected body: %s", rec.Body.String())
		}
	}

	// Login missing password (case 014)
	{
		req := httptest.NewRequest(http.MethodPost, "/api/users/login", strings.NewReader(`{"username":"testuser"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("case 014 status: got %d, want 400", rec.Code)
		}
		if got, want := rec.Body.String(), `{"status":400,"message":"All fields are mandatory!"}`; got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}

	// Login empty body -> treated as {} by DecodeAppJSON -> 400
	{
		req := httptest.NewRequest(http.MethodPost, "/api/users/login", nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("empty login status: got %d, want 400", rec.Code)
		}
		if got, want := rec.Body.String(), `{"status":400,"message":"All fields are mandatory!"}`; got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}

	// Login null body -> 400 (non-object JSON rejected like serde)
	{
		req := httptest.NewRequest(http.MethodPost, "/api/users/login", strings.NewReader(`null`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("null login status: got %d, want 400", rec.Code)
		}
	}
}

func TestProfileMatchesCases020021022(t *testing.T) {
	app := Routes(testState(t, nil, false))

	// Case 020: missing Authorization header
	{
		req := httptest.NewRequest(http.MethodGet, "/api/users/profile", nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("case 020 status: got %d, want 401", rec.Code)
		}
		if got, want := rec.Body.String(), `{"status":401,"message":"User is not authorized or token is missing"}`; got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}

	// Case 021: invalid JWT
	{
		req := httptest.NewRequest(http.MethodGet, "/api/users/profile", nil)
		req.Header.Set("Authorization", "Bearer invalid.jwt.token")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("case 021 status: got %d, want 401", rec.Code)
		}
		if got, want := rec.Body.String(), `{"status":401,"message":"User is not authorized or token is expired"}`; got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}

	// Legacy integer-ID JWT must be rejected with 401
	{
		req := httptest.NewRequest(http.MethodGet, "/api/users/profile", nil)
		req.Header.Set("Authorization", "Bearer "+legacyIntJWT)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("legacy int jwt status: got %d, want 401", rec.Code)
		}
		if got, want := rec.Body.String(), `{"status":401,"message":"User is not authorized or token is expired"}`; got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}

	// Stale pre-migration UUID v4 JWT must be rejected with 401.
	{
		v4JWT, appErr := middleware.SignJWT(middleware.JwtUser{
			Username: "testuser",
			Email:    "test@example.com",
			ID:       uuid.MustParse("550e8400-e29b-41d4-a716-446655440000"),
		}, recordingSecret)
		if appErr != nil || v4JWT == "" {
			t.Fatalf("SignJWT v4 failed: %v", appErr)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/users/profile", nil)
		req.Header.Set("Authorization", "Bearer "+v4JWT)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("v4 jwt status: got %d, want 401", rec.Code)
		}
	}

	// Valid UUID v7-claim JWT -> 200 OK with exact UUID string id
	uuidID := uuid.MustParse("019450e8-4000-71d4-a716-446655440000")
	validJWT, appErr := middleware.SignJWT(middleware.JwtUser{
		Username: "testuser",
		Email:    "test@example.com",
		ID:       uuidID,
	}, recordingSecret)
	if appErr != nil || validJWT == "" {
		t.Fatalf("SignJWT failed: %v", appErr)
	}

	{
		req := httptest.NewRequest(http.MethodGet, "/api/users/profile", nil)
		req.Header.Set("Authorization", "Bearer "+validJWT)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("case 022 status: got %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Errorf("Content-Type: got %q", ct)
		}
		if rec.Header().Get("ETag") == "" {
			t.Error("expected ETag header")
		}
		want := `{"username":"testuser","email":"test@example.com","id":"019450e8-4000-71d4-a716-446655440000","emailVerified":false}`
		if got := rec.Body.String(); got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}
}

func TestRauthyUnconfigured503AndSSOCallbackMatchContract(t *testing.T) {
	app := Routes(testState(t, nil, false))

	for _, uri := range []string{"/auth/rauthy", "/auth/rauthy/callback"} {
		req := httptest.NewRequest(http.MethodGet, uri, nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s status: got %d, want 503", uri, rec.Code)
		}
		if got, want := rec.Body.String(), `{"error":"CNC SSO is not configured on this server"}`; got != want {
			t.Errorf("%s body: got %s, want %s", uri, got, want)
		}
	}

	// Case 010: missing params
	for _, uri := range []string{"/auth/sso-callback", "/auth/sso-callback?token=&userId=1"} {
		req := httptest.NewRequest(http.MethodGet, uri, nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status: got %d, want 400", uri, rec.Code)
		}
		if got, want := rec.Body.String(), `{"error":"Missing token or userId"}`; got != want {
			t.Errorf("%s body: got %s, want %s", uri, got, want)
		}
	}

	// Case 011: valid params + exact key order
	req := httptest.NewRequest(http.MethodGet, "/auth/sso-callback?token=demo-tok&userId=1", nil)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("case 011 status: got %d, want 200", rec.Code)
	}
	if got, want := rec.Body.String(), `{"token":"demo-tok","userId":"1","success":true}`; got != want {
		t.Errorf("case 011 body: got %s, want %s", got, want)
	}
}

func TestRauthyConfiguredLoginEmitsPKCES256AndHandlesCallbackErrors(t *testing.T) {
	app := Routes(testState(t, sampleRauthyConfig(), false))

	// Initiate login -> 302 Found + Location with PKCE S256 + signed oidc_state cookie
	{
		req := httptest.NewRequest(http.MethodGet, "/auth/rauthy", nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("status: got %d, want 302", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("expected empty 302 body, got %q", rec.Body.String())
		}
		loc := rec.Header().Get("Location")
		if !strings.HasPrefix(loc, "https://sso.example.com/auth/v1/oidc/authorize?") {
			t.Fatalf("unexpected Location: %s", loc)
		}
		for _, sub := range []string{
			"response_type=code",
			"client_id=cnc-blog",
			"state=",
			"code_challenge=",
			"code_challenge_method=S256",
		} {
			if !strings.Contains(loc, sub) {
				t.Errorf("Location missing %q: %s", sub, loc)
			}
		}

		setCookie := rec.Header().Get("Set-Cookie")
		const wantDevSuffix = "; HttpOnly; SameSite=Lax; Path=/; Max-Age=86400"
		if !strings.HasPrefix(setCookie, "oidc_state=") || !strings.HasSuffix(setCookie, wantDevSuffix) {
			t.Errorf("unexpected Set-Cookie attribute order: got %q, want prefix oidc_state= and suffix %q", setCookie, wantDevSuffix)
		}
		encodedVal := strings.TrimSuffix(strings.TrimPrefix(setCookie, "oidc_state="), wantDevSuffix)
		if encodedVal == "" || strings.ContainsAny(encodedVal, "/:=") {
			t.Errorf("expected percent-encoded cookie value without raw / : =, got %q", encodedVal)
		}
	}

	// Production login adds "; Secure" between SameSite=Lax and Path=/ (matching cookie 0.18.3)
	{
		prodApp := Routes(testState(t, sampleRauthyConfig(), true))
		req := httptest.NewRequest(http.MethodGet, "/auth/rauthy", nil)
		rec := httptest.NewRecorder()
		prodApp.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("prod status: got %d, want 302", rec.Code)
		}
		setCookie := rec.Header().Get("Set-Cookie")
		const wantProdSuffix = "; HttpOnly; SameSite=Lax; Secure; Path=/; Max-Age=86400"
		if !strings.HasPrefix(setCookie, "oidc_state=") || !strings.HasSuffix(setCookie, wantProdSuffix) {
			t.Errorf("unexpected prod Set-Cookie: got %q, want suffix %q", setCookie, wantProdSuffix)
		}
	}

	// Callback without code -> re-initiates 302 authorize redirect
	{
		req := httptest.NewRequest(http.MethodGet, "/auth/rauthy/callback", nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("missing code status: got %d, want 302", rec.Code)
		}
		if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "https://sso.example.com/auth/v1/oidc/authorize?") {
			t.Errorf("unexpected Location: %s", loc)
		}
	}

	// Callback with access_denied -> 302 to failure redirect + clear cookie
	{
		req := httptest.NewRequest(http.MethodGet, "/auth/rauthy/callback?error=access_denied", nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("access_denied status: got %d, want 302", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "http://localhost:3000/login?error=auth_failed" {
			t.Errorf("unexpected Location: %s", loc)
		}
		wantClear := "oidc_state=; HttpOnly; SameSite=Lax; Path=/; Max-Age=0"
		if sc := rec.Header().Get("Set-Cookie"); sc != wantClear {
			t.Errorf("expected exact clear cookie %q, got %q", wantClear, sc)
		}
	}

	// Callback with non-access_denied error -> 500 JSON + clear cookie
	{
		req := httptest.NewRequest(http.MethodGet, "/auth/rauthy/callback?error=server_error&error_description=IdP+down", nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("server_error status: got %d, want 500", rec.Code)
		}
		sc := rec.Header().Get("Set-Cookie")
		if !strings.Contains(sc, "Max-Age=0") {
			t.Errorf("expected clear cookie with Max-Age=0, got %q", sc)
		}
		if !strings.Contains(rec.Body.String(), "IdP down") {
			t.Errorf("expected IdP down in body, got %s", rec.Body.String())
		}
	}

	// Callback with bad/missing state cookie -> 302 to failure redirect
	{
		req := httptest.NewRequest(http.MethodGet, "/auth/rauthy/callback?code=abc&state=wrong", nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("bad state status: got %d, want 302", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "http://localhost:3000/login?error=auth_failed" {
			t.Errorf("unexpected Location: %s", loc)
		}
	}
}

func TestRauthyCallbackExchangesCodeWithPKCEVerifierViaClientSecretPost(t *testing.T) {
	var mu sync.Mutex
	var gotForm string
	var gotAuthHeader atomic.Bool

	mockIDP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/auth/v1/oidc/token" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "" {
			gotAuthHeader.Store(true)
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotForm = string(bodyBytes)
		mu.Unlock()

		// Return an ID token with mismatched iss so callback rejects cleanly
		// without requiring a live PostgreSQL instance in unit tests.
		payload, _ := json.Marshal(map[string]any{
			"iss":   "http://wrong-issuer",
			"sub":   "sub-1",
			"aud":   "cnc-blog",
			"exp":   4_102_444_800.0,
			"iat":   1_700_000_000.0,
			"email": "user@example.com",
		})
		b64 := base64.RawURLEncoding.EncodeToString(payload)
		idToken := "eyJhbGciOiJFZERTQSJ9." + b64 + ".sig"
		apperr.WriteExpressJSON(w, http.StatusOK, map[string]string{
			"access_token": "at",
			"id_token":     idToken,
		})
	}))
	defer mockIDP.Close()

	baseURL := mockIDP.URL + "/auth/v1"
	cfg := &config.RauthyConfig{
		IssuerBase:       baseURL,
		RawIssuer:        baseURL + "/",
		AuthorizationURL: baseURL + "/oidc/authorize",
		TokenURL:         baseURL + "/oidc/token",
		UserinfoURL:      baseURL + "/oidc/userinfo",
		LogoutURL:        baseURL + "/oidc/logout",
		ClientID:         "cnc-blog",
		ClientSecret:     "cnc-client-secret",
		CallbackURL:      strPtr("http://localhost:3001/auth/rauthy/callback"),
	}

	app := Routes(testState(t, cfg, false))

	// Step 1: initiate login to get signed state+pkce cookie, state param, and code_challenge
	initReq := httptest.NewRequest(http.MethodGet, "/auth/rauthy", nil)
	initRec := httptest.NewRecorder()
	app.ServeHTTP(initRec, initReq)
	if initRec.Code != http.StatusFound {
		t.Fatalf("init status: got %d, want 302", initRec.Code)
	}
	loc := initRec.Header().Get("Location")
	setCookie := initRec.Header().Get("Set-Cookie")
	cookiePair, _, _ := strings.Cut(setCookie, ";")
	parsedLoc, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("url.Parse(Location) failed: %v", err)
	}
	stateParam := parsedLoc.Query().Get("state")
	challengeParam := parsedLoc.Query().Get("code_challenge")
	if stateParam == "" || challengeParam == "" {
		t.Fatalf("expected non-empty state and code_challenge in %s", loc)
	}

	// Step 2: invoke callback with matching signed cookie & state
	cbURI := fmt.Sprintf("/auth/rauthy/callback?code=authcode123&state=%s", url.QueryEscape(stateParam))
	cbReq := httptest.NewRequest(http.MethodGet, cbURI, nil)
	cbReq.Header.Set("Cookie", cookiePair)
	cbRec := httptest.NewRecorder()
	app.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound {
		t.Fatalf("callback status: got %d, want 302 (body=%s)", cbRec.Code, cbRec.Body.String())
	}
	if cbLoc := cbRec.Header().Get("Location"); cbLoc != "http://localhost:3000/login?error=auth_failed" {
		t.Errorf("callback Location: got %q", cbLoc)
	}

	mu.Lock()
	body := gotForm
	mu.Unlock()
	for _, want := range []string{
		"grant_type=authorization_code",
		"client_id=cnc-blog",
		"client_secret=cnc-client-secret",
		"code=authcode123",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("token request body missing %q: %s", want, body)
		}
	}
	formVals, err := url.ParseQuery(body)
	if err != nil {
		t.Fatalf("ParseQuery(body) failed: %v", err)
	}
	verifier := formVals.Get("code_verifier")
	if verifier == "" {
		t.Fatal("PKCE code_verifier must be sent")
	}
	if got := computePKCEChallenge(verifier); got != challengeParam {
		t.Errorf("PKCE S256 challenge mismatch: got %q, want %q", got, challengeParam)
	}
	if gotAuthHeader.Load() {
		t.Error("must use client_secret_post, not Basic Auth")
	}
}

func TestLogoutMatchesCase012CookieContractAndProductionFlag(t *testing.T) {
	// Non-production without oidc_state -> exact single Set-Cookie matching case 012
	app := Routes(testState(t, nil, false))
	{
		req := httptest.NewRequest(http.MethodGet, "/auth/logout", nil)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("logout status: got %d, want 200", rec.Code)
		}
		cookies := rec.Header().Values("Set-Cookie")
		wantCookies := []string{
			"connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly",
		}
		if !reflect.DeepEqual(cookies, wantCookies) {
			t.Errorf("cookies: got %#v, want %#v", cookies, wantCookies)
		}
		if got, want := rec.Body.String(), `{"message":"Logged out successfully"}`; got != want {
			t.Errorf("body: got %s, want %s", got, want)
		}
	}

	// When oidc_state cookie is present, also clears oidc_state
	{
		req := httptest.NewRequest(http.MethodGet, "/auth/logout", nil)
		req.Header.Set("Cookie", "oidc_state=stale")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("logout with oidc_state status: got %d, want 200", rec.Code)
		}
		cookies := rec.Header().Values("Set-Cookie")
		wantCookies := []string{
			"connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly",
			"oidc_state=; HttpOnly; SameSite=Lax; Path=/; Max-Age=0",
		}
		if !reflect.DeepEqual(cookies, wantCookies) {
			t.Errorf("cookies: got %#v, want %#v", cookies, wantCookies)
		}
	}

	// Production adds "; Secure"
	prodApp := Routes(testState(t, nil, true))
	{
		req := httptest.NewRequest(http.MethodGet, "/auth/logout", nil)
		rec := httptest.NewRecorder()
		prodApp.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("prod logout status: got %d, want 200", rec.Code)
		}
		want := "connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly; Secure"
		if got := rec.Header().Get("Set-Cookie"); got != want {
			t.Errorf("prod Set-Cookie: got %q, want %q", got, want)
		}
	}

	// Production with oidc_state present emits exact Rust cookie 0.18.3 attribute order with Secure
	{
		req := httptest.NewRequest(http.MethodGet, "/auth/logout", nil)
		req.Header.Set("Cookie", "oidc_state=stale")
		rec := httptest.NewRecorder()
		prodApp.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("prod logout with oidc_state status: got %d, want 200", rec.Code)
		}
		wantCookies := []string{
			"connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly; Secure",
			"oidc_state=; HttpOnly; SameSite=Lax; Secure; Path=/; Max-Age=0",
		}
		if got := rec.Header().Values("Set-Cookie"); !reflect.DeepEqual(got, wantCookies) {
			t.Errorf("prod cookies: got %#v, want %#v", got, wantCookies)
		}
	}
}

type capturedEmail struct {
	To             []string
	Subject        string
	HTML           string
	Text           string
	IdempotencyKey string
	Category       string
}

type mockResendServer struct {
	server  *httptest.Server
	client  *mailer.Client
	mu      sync.Mutex
	sent    []capturedEmail
	failNow atomic.Bool
}

func newMockResendServer(t *testing.T) *mockResendServer {
	t.Helper()
	m := &mockResendServer{}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.failNow.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"statusCode":500,"message":"Resend temporary outage"}`))
			return
		}
		var payload struct {
			To      []string `json:"to"`
			Subject string   `json:"subject"`
			HTML    string   `json:"html"`
			Text    string   `json:"text"`
			Tags    []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"tags"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		cat := ""
		for _, tag := range payload.Tags {
			if tag.Name == "category" {
				cat = tag.Value
			}
		}
		m.mu.Lock()
		m.sent = append(m.sent, capturedEmail{
			To:             payload.To,
			Subject:        payload.Subject,
			HTML:           payload.HTML,
			Text:           payload.Text,
			IdempotencyKey: r.Header.Get("Idempotency-Key"),
			Category:       cat,
		})
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"re_test_ok"}`))
	}))
	t.Cleanup(m.server.Close)
	m.client = mailer.NewClientWithHTTPClient(config.ResendConfig{
		APIKey:  "re_test_key",
		From:    "Code & Cafe <no-reply@codeandcafe.com>",
		BaseURL: m.server.URL,
	}, m.server.Client())
	return m
}

func (m *mockResendServer) emails() []capturedEmail {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]capturedEmail, len(m.sent))
	copy(out, m.sent)
	return out
}

func (m *mockResendServer) waitForCount(t *testing.T, want int) []capturedEmail {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got := m.emails()
		if len(got) >= want {
			return got
		}
		time.Sleep(15 * time.Millisecond)
	}
	return m.emails()
}

var verifyTokenExtractRegex = regexp.MustCompile(`/verify-email\?token=([A-Za-z0-9_%-]+)`)

func extractActivationTokenFromEmail(t *testing.T, em capturedEmail) string {
	t.Helper()
	matches := verifyTokenExtractRegex.FindStringSubmatch(em.Text)
	if len(matches) < 2 {
		t.Fatalf("could not extract verify-email token from email text: %q", em.Text)
	}
	decoded, err := url.QueryUnescape(matches[1])
	if err != nil {
		t.Fatalf("QueryUnescape token: %v", err)
	}
	return decoded
}

func openIsolatedAuthState(t *testing.T, rauthy *config.RauthyConfig, mc *mailer.Client) (*state.AppState, *pgxpool.Pool) {
	t.Helper()
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live PostgreSQL usersauth test (pool config): %v", err)
	}
	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping live PostgreSQL usersauth test (DB unreachable): %v", err)
	}

	tmpSchema := fmt.Sprintf("test_usersauth_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		conn.Release()
		adminPool.Close()
		t.Fatalf("create temp schema: %v", err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		conn.Release()
		adminPool.Close()
		t.Fatalf("set search_path: %v", err)
	}
	if err := db.EnsureSchema(ctx, conn); err != nil {
		conn.Release()
		adminPool.Close()
		t.Fatalf("EnsureSchema failed: %v", err)
	}
	conn.Release()

	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	scopedPool, err := db.CreateLazyPool(ctx, dbURL+sep+"search_path="+tmpSchema)
	if err != nil {
		adminPool.Close()
		t.Fatalf("scoped pool failed: %v", err)
	}

	t.Cleanup(func() {
		scopedPool.Close()
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = adminPool.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		adminPool.Close()
	})

	sessionSecret := "test-session-secret"
	cfg := &config.AppConfig{
		Port:              3001,
		HostName:          "127.0.0.1",
		DatabaseURL:       dbURL + sep + "search_path=" + tmpSchema,
		AccessTokenSecret: recordingSecret,
		SessionSecret:     sessionSecret,
		IsProduction:      false,
		CorsOrigin:        "http://localhost:3000",
		AppURL:            "https://codeandcafe.com",
		ImagesDir:         t.TempDir(),
		Rauthy:            rauthy,
	}
	st := &state.AppState{
		Config:             cfg,
		DB:                 scopedPool,
		HTTPClient:         state.BuildOIDCHTTPClient(),
		CookieSigner:       state.DeriveCookieKey(sessionSecret),
		StartTime:          time.Now(),
		ImagesDir:          cfg.ImagesDir,
		Realtime:           realtime.NewRealtimeHub(),
		Presence:           presence.NewPresenceHub(),
		Mailer:             mc,
		StickerRateLimiter: stickers.NewStickerRateLimiter(),
	}
	return st, scopedPool
}

func postJSON(app http.Handler, path string, payload map[string]any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	return rec
}

func validRegisterPayload(username, email string) map[string]any {
	return map[string]any{
		"username":        username,
		"email":           email,
		"password":        "StrongPass123!",
		"confirmPassword": "StrongPass123!",
		"fullName":        "Alice Developer",
		"dateOfBirth":     "1998-05-20",
		"avatarImageUrl":  "https://api.dicebear.com/7.x/avataaars/svg?seed=" + username,
		"locale":          "en",
	}
}

func TestRegistrationValidationRules(t *testing.T) {
	app := Routes(testState(t, nil, false))

	cases := []struct {
		name    string
		mutate  func(p map[string]any)
		wantMsg string
	}{
		{
			name: "password mismatch",
			mutate: func(p map[string]any) {
				p["confirmPassword"] = "DifferentPass123!"
			},
			wantMsg: "Passwords do not match",
		},
		{
			name: "short password",
			mutate: func(p map[string]any) {
				p["password"] = "12345"
				p["confirmPassword"] = "12345"
			},
			wantMsg: "Password must be at least 6 characters",
		},
		{
			name: "too long password",
			mutate: func(p map[string]any) {
				longPW := strings.Repeat("x", 129)
				p["password"] = longPW
				p["confirmPassword"] = longPW
			},
			wantMsg: "Password is too long",
		},
		{
			name: "invalid email no dot",
			mutate: func(p map[string]any) {
				p["email"] = "alice@localhost"
			},
			wantMsg: "Please enter a valid email address",
		},
		{
			name: "invalid email display name format",
			mutate: func(p map[string]any) {
				p["email"] = "Alice <alice@example.com>"
			},
			wantMsg: "Please enter a valid email address",
		},
		{
			name: "reserved username verify-email",
			mutate: func(p map[string]any) {
				p["username"] = "verify-email"
			},
			wantMsg: "This username is reserved",
		},
		{
			name: "reserved username activate",
			mutate: func(p map[string]any) {
				p["username"] = "ACTIVATE"
			},
			wantMsg: "This username is reserved",
		},
		{
			name: "reserved username admin",
			mutate: func(p map[string]any) {
				p["username"] = "admin"
			},
			wantMsg: "This username is reserved",
		},
		{
			name: "invalid username single char",
			mutate: func(p map[string]any) {
				p["username"] = "a"
			},
			wantMsg: "Username must be 2 to 32 characters",
		},
		{
			name: "invalid username leading dot",
			mutate: func(p map[string]any) {
				p["username"] = ".alice"
			},
			wantMsg: "Username must be 2 to 32 characters",
		},
		{
			name: "unsafe avatar javascript scheme",
			mutate: func(p map[string]any) {
				p["avatarImageUrl"] = "javascript:alert(1)"
			},
			wantMsg: "Invalid avatar image URL",
		},
		{
			name: "unsafe avatar protocol relative",
			mutate: func(p map[string]any) {
				p["avatarImageUrl"] = "//evil.example/avatar.png"
			},
			wantMsg: "Invalid avatar image URL",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validRegisterPayload("alice_dev", "alice@example.com")
			tc.mutate(p)
			rec := postJSON(app, "/api/users", p)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantMsg) {
				t.Fatalf("%s: body %s missing %q", tc.name, rec.Body.String(), tc.wantMsg)
			}
		})
	}

	if got := maskEmail("alice.smith@example.com"); got != "al***@example.com" {
		t.Fatalf("maskEmail = %q", got)
	}
	if got := maskEmail("a@example.com"); got != "a***@example.com" {
		t.Fatalf("maskEmail single = %q", got)
	}
}

func TestEmailVerificationEndToEndLifecycle(t *testing.T) {
	mockResend := newMockResendServer(t)
	st, pool := openIsolatedAuthState(t, nil, mockResend.client)
	app := Routes(st)

	// 1. Register new local user -> 201 Created, requiresVerification: true, activation email sent (no welcome email yet).
	regPayload := validRegisterPayload("alice_dev", "Alice.Dev@Example.COM")
	regRec := postJSON(app, "/api/users", regPayload)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, want 201 (body=%s)", regRec.Code, regRec.Body.String())
	}
	var regResp registerResponse
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("decode registerResponse: %v", err)
	}
	if !regResp.RequiresVerification || !regResp.VerificationSent || regResp.ExpiresInHours != 24 || regResp.Email != "alice.dev@example.com" {
		t.Fatalf("unexpected registerResponse: %+v", regResp)
	}

	emails := mockResend.emails()
	if len(emails) != 1 || emails[0].Category != "account_activation" || !strings.HasPrefix(emails[0].IdempotencyKey, "verify-") {
		t.Fatalf("expected 1 account_activation email on register, got %+v", emails)
	}
	rawToken1 := extractActivationTokenFromEmail(t, emails[0])

	// Verify DB stores ONLY SHA-256 hash, never plaintext token.
	var storedHash string
	if err := pool.QueryRow(context.Background(), `SELECT token_hash FROM email_verification_tokens LIMIT 1`).Scan(&storedHash); err != nil {
		t.Fatalf("query token_hash: %v", err)
	}
	if storedHash == rawToken1 || storedHash != hashResetToken(rawToken1) {
		t.Fatalf("stored token hash mismatch: got=%q want=%q", storedHash, hashResetToken(rawToken1))
	}

	// 2. Duplicate registration with same unverified email (<24h) -> 409 EMAIL_NOT_VERIFIED with masked email.
	dupUnverifiedRec := postJSON(app, "/api/users", validRegisterPayload("alice_alt", "alice.dev@example.com"))
	if dupUnverifiedRec.Code != http.StatusConflict {
		t.Fatalf("dup unverified email status = %d, want 409 (body=%s)", dupUnverifiedRec.Code, dupUnverifiedRec.Body.String())
	}
	var dupResp verificationRequiredErrorResponse
	if err := json.Unmarshal(dupUnverifiedRec.Body.Bytes(), &dupResp); err != nil {
		t.Fatalf("decode 409 response: %v", err)
	}
	if dupResp.Code != codeEmailNotVerified || !dupResp.RequiresVerification || dupResp.Email != "al***@example.com" {
		t.Fatalf("unexpected 409 payload: %+v", dupResp)
	}

	// Duplicate username (case-insensitive) -> 400 "User already registered!"
	dupUserRec := postJSON(app, "/api/users", validRegisterPayload("ALICE_DEV", "other.person@example.com"))
	if dupUserRec.Code != http.StatusBadRequest {
		t.Fatalf("dup username status = %d, want 400 (body=%s)", dupUserRec.Code, dupUserRec.Body.String())
	}

	// 3. Login with WRONG password on unverified account -> 401 (NEVER leaks EMAIL_NOT_VERIFIED).
	wrongPWRec := postJSON(app, "/api/users/login", map[string]any{
		"username": "alice_dev",
		"password": "WrongPassword!",
	})
	if wrongPWRec.Code != http.StatusUnauthorized || strings.Contains(wrongPWRec.Body.String(), codeEmailNotVerified) {
		t.Fatalf("wrong password login must return 401 without EMAIL_NOT_VERIFIED, got %d (%s)", wrongPWRec.Code, wrongPWRec.Body.String())
	}

	// 4. Login with CORRECT password on unverified account -> 403 EMAIL_NOT_VERIFIED with masked email and NO token.
	unverifiedLoginRec := postJSON(app, "/api/users/login", map[string]any{
		"username": "alice_dev",
		"password": "StrongPass123!",
	})
	if unverifiedLoginRec.Code != http.StatusForbidden {
		t.Fatalf("unverified login status = %d, want 403 (body=%s)", unverifiedLoginRec.Code, unverifiedLoginRec.Body.String())
	}
	var unverifiedLoginResp verificationRequiredErrorResponse
	if err := json.Unmarshal(unverifiedLoginRec.Body.Bytes(), &unverifiedLoginResp); err != nil {
		t.Fatalf("decode 403 response: %v", err)
	}
	if unverifiedLoginResp.Status != 403 || unverifiedLoginResp.Code != codeEmailNotVerified || !unverifiedLoginResp.RequiresVerification || unverifiedLoginResp.Email != "al***@example.com" {
		t.Fatalf("unexpected 403 payload: %+v", unverifiedLoginResp)
	}
	if strings.Contains(unverifiedLoginRec.Body.String(), `"token"`) {
		t.Fatalf("unverified login must never return JWT: %s", unverifiedLoginRec.Body.String())
	}

	// 5. Resend verification by identifier (username) invalidates token #1 and issues token #2.
	resendRec := postJSON(app, "/api/auth/resend-verification", map[string]any{
		"identifier": "alice_dev",
		"locale":     "vi",
	})
	if resendRec.Code != http.StatusOK || !strings.Contains(resendRec.Body.String(), `"sent":true`) {
		t.Fatalf("resend-verification status = %d (%s)", resendRec.Code, resendRec.Body.String())
	}
	emails = mockResend.emails()
	if len(emails) != 2 || emails[1].Category != "account_activation" {
		t.Fatalf("expected 2nd account_activation email after resend, got %d emails", len(emails))
	}
	rawToken2 := extractActivationTokenFromEmail(t, emails[1])

	// Old token #1 must fail with 400 INVALID_OR_EXPIRED_VERIFICATION_TOKEN.
	oldVerifyRec := postJSON(app, "/api/auth/verify-email", map[string]any{"token": rawToken1, "locale": "en"})
	if oldVerifyRec.Code != http.StatusBadRequest || !strings.Contains(oldVerifyRec.Body.String(), codeInvalidOrExpiredVerificationToken) {
		t.Fatalf("superseded token must fail with 400 INVALID_OR_EXPIRED_VERIFICATION_TOKEN, got %d (%s)", oldVerifyRec.Code, oldVerifyRec.Body.String())
	}

	// 6. Verify with fresh token #2 -> 200 OK, account activated, async Welcome email sent.
	verifyRec := postJSON(app, "/api/auth/verify-email", map[string]any{"token": rawToken2, "locale": "en"})
	if verifyRec.Code != http.StatusOK {
		t.Fatalf("verify-email status = %d, want 200 (body=%s)", verifyRec.Code, verifyRec.Body.String())
	}
	var verifyResp verifyEmailResponse
	if err := json.Unmarshal(verifyRec.Body.Bytes(), &verifyResp); err != nil {
		t.Fatalf("decode verify response: %v", err)
	}
	if !verifyResp.Verified || verifyResp.Username != "alice_dev" || verifyResp.Email != "alice.dev@example.com" {
		t.Fatalf("unexpected verifyResp: %+v", verifyResp)
	}

	// Wait for async welcome email.
	emails = mockResend.waitForCount(t, 3)
	if len(emails) != 3 || emails[2].Category != "welcome" {
		t.Fatalf("expected async welcome email after activation, got %+v", emails)
	}

	// 7. Single-use token: second verify with rawToken2 returns 400 INVALID_OR_EXPIRED_VERIFICATION_TOKEN.
	reuseRec := postJSON(app, "/api/users/verify-email", map[string]any{"token": rawToken2})
	if reuseRec.Code != http.StatusBadRequest || !strings.Contains(reuseRec.Body.String(), codeInvalidOrExpiredVerificationToken) {
		t.Fatalf("reused token must fail with 400 INVALID_OR_EXPIRED_VERIFICATION_TOKEN, got %d (%s)", reuseRec.Code, reuseRec.Body.String())
	}

	// 8. Resend verification anti-enumeration: verified user and non-existent user both return 200 and send ZERO emails.
	for _, body := range []map[string]any{
		{"email": "alice.dev@example.com"},
		{"email": "nobody@example.com"},
		{"username": "ghost_user"},
	} {
		rec := postJSON(app, "/api/users/resend-verification", body)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"sent":true`) {
			t.Fatalf("anti-enumeration resend failed for %v: %d (%s)", body, rec.Code, rec.Body.String())
		}
	}
	if len(mockResend.emails()) != 3 {
		t.Fatalf("expected no extra emails for verified/missing users, got %d", len(mockResend.emails()))
	}

	// 9. Duplicate registration with verified email returns 409 (not EMAIL_NOT_VERIFIED).
	dupVerifiedRec := postJSON(app, "/api/users", validRegisterPayload("alice_other", "alice.dev@example.com"))
	if dupVerifiedRec.Code != http.StatusConflict || strings.Contains(dupVerifiedRec.Body.String(), codeEmailNotVerified) {
		t.Fatalf("dup verified email status = %d (%s)", dupVerifiedRec.Code, dupVerifiedRec.Body.String())
	}

	// 10. Login now succeeds with 200 JWT, and GET /api/users/profile returns emailVerified: true.
	loginRec := postJSON(app, "/api/users/login", map[string]any{
		"username": "alice_dev",
		"password": "StrongPass123!",
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("verified login status = %d, want 200 (body=%s)", loginRec.Code, loginRec.Body.String())
	}
	var loginResp loginResponse
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginResp); err != nil || loginResp.Token == "" {
		t.Fatalf("decode loginResp: %+v err=%v", loginResp, err)
	}

	profReq := httptest.NewRequest(http.MethodGet, "/api/users/profile", nil)
	profReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	profRec := httptest.NewRecorder()
	app.ServeHTTP(profRec, profReq)
	if profRec.Code != http.StatusOK {
		t.Fatalf("profile status = %d (%s)", profRec.Code, profRec.Body.String())
	}
	var profResp profileResponse
	if err := json.Unmarshal(profRec.Body.Bytes(), &profResp); err != nil {
		t.Fatalf("decode profile: %v", err)
	}
	if !profResp.EmailVerified || profResp.Username != "alice_dev" {
		t.Fatalf("expected profile emailVerified=true, got %+v", profResp)
	}
}

func TestRegisterRollbackOnResendFailureAndExpiredTokenAndAntiSquatting(t *testing.T) {
	mockResend := newMockResendServer(t)
	st, pool := openIsolatedAuthState(t, nil, mockResend.client)
	app := Routes(st)
	ctx := context.Background()

	// 1. Fail-closed rollback: when Resend fails, POST /api/users returns 502 and deletes unverified user.
	mockResend.failNow.Store(true)
	failRec := postJSON(app, "/api/users", validRegisterPayload("rollback_user", "rollback@example.com"))
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on Resend failure, got %d (%s)", failRec.Code, failRec.Body.String())
	}
	if existing, err := user.FindByUsername(ctx, pool, "rollback_user"); err != nil || existing != nil {
		t.Fatalf("unverified user must be rolled back on Resend failure, got (%+v, %v)", existing, err)
	}
	mockResend.failNow.Store(false)

	// 2. Expired verification token rejected with 400 INVALID_OR_EXPIRED_VERIFICATION_TOKEN.
	regRec := postJSON(app, "/api/users", validRegisterPayload("expire_user", "expire@example.com"))
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register expire_user: %d (%s)", regRec.Code, regRec.Body.String())
	}
	emails := mockResend.emails()
	expToken := extractActivationTokenFromEmail(t, emails[len(emails)-1])
	if _, err := pool.Exec(ctx, `UPDATE email_verification_tokens SET expires_at = NOW() - INTERVAL '1 minute'`); err != nil {
		t.Fatalf("expire token in DB: %v", err)
	}
	expVerifyRec := postJSON(app, "/api/auth/verify-email", map[string]any{"token": expToken})
	if expVerifyRec.Code != http.StatusBadRequest || !strings.Contains(expVerifyRec.Body.String(), codeInvalidOrExpiredVerificationToken) {
		t.Fatalf("expired token expected 400 INVALID_OR_EXPIRED_VERIFICATION_TOKEN, got %d (%s)", expVerifyRec.Code, expVerifyRec.Body.String())
	}

	// 3. Anti-squatting: backdate unverified user >24h -> new registration reclaims username & email cleanly.
	if _, err := pool.Exec(ctx, `UPDATE users SET created_at = NOW() - INTERVAL '25 hours' WHERE username = 'expire_user'`); err != nil {
		t.Fatalf("backdate expire_user: %v", err)
	}
	reclaimRec := postJSON(app, "/api/users", validRegisterPayload("expire_user", "expire@example.com"))
	if reclaimRec.Code != http.StatusCreated {
		t.Fatalf("reclaim expired unverified account expected 201, got %d (%s)", reclaimRec.Code, reclaimRec.Body.String())
	}
}

func TestRauthySSOPreAccountTakeoverDefenseClearsUnverifiedLocalPassword(t *testing.T) {
	mockResend := newMockResendServer(t)

	// Mock OIDC IdP returning a valid ID token for victim@example.com.
	var mockIDP *httptest.Server
	mockIDP = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/auth/v1/oidc/token" {
			http.NotFound(w, r)
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"iss":   mockIDP.URL + "/auth/v1",
			"sub":   "rauthy-victim-sub-999",
			"aud":   "cnc-blog",
			"exp":   float64(time.Now().Add(1 * time.Hour).Unix()),
			"iat":   float64(time.Now().Add(-1 * time.Minute).Unix()),
			"name":  "Real Victim",
			"email": "victim@example.com",
		})
		b64 := base64.RawURLEncoding.EncodeToString(payload)
		apperr.WriteExpressJSON(w, http.StatusOK, map[string]string{
			"access_token": "sso-at",
			"id_token":     "eyJhbGciOiJFZERTQSJ9." + b64 + ".sig",
		})
	}))
	defer mockIDP.Close()

	baseURL := mockIDP.URL + "/auth/v1"
	rauthyCfg := &config.RauthyConfig{
		IssuerBase:       baseURL,
		RawIssuer:        baseURL + "/",
		AuthorizationURL: baseURL + "/oidc/authorize",
		TokenURL:         baseURL + "/oidc/token",
		UserinfoURL:      baseURL + "/oidc/userinfo",
		LogoutURL:        baseURL + "/oidc/logout",
		ClientID:         "cnc-blog",
		ClientSecret:     "cnc-client-secret",
		CallbackURL:      strPtr("http://localhost:3001/auth/rauthy/callback"),
	}

	st, pool := openIsolatedAuthState(t, rauthyCfg, mockResend.client)
	app := Routes(st)

	// Attacker pre-registers unverified local account with victim@example.com and attacker's password.
	regRec := postJSON(app, "/api/users", validRegisterPayload("victim_handle", "victim@example.com"))
	if regRec.Code != http.StatusCreated {
		t.Fatalf("attacker pre-register: %d (%s)", regRec.Code, regRec.Body.String())
	}
	attackerToken := extractActivationTokenFromEmail(t, mockResend.emails()[0])

	// Real victim signs in via Rauthy SSO.
	initReq := httptest.NewRequest(http.MethodGet, "/auth/rauthy", nil)
	initRec := httptest.NewRecorder()
	app.ServeHTTP(initRec, initReq)
	cookiePair, _, _ := strings.Cut(initRec.Header().Get("Set-Cookie"), ";")
	parsedLoc, _ := url.Parse(initRec.Header().Get("Location"))
	stateParam := parsedLoc.Query().Get("state")

	cbReq := httptest.NewRequest(http.MethodGet, "/auth/rauthy/callback?code=validcode&state="+url.QueryEscape(stateParam), nil)
	cbReq.Header.Set("Cookie", cookiePair)
	cbRec := httptest.NewRecorder()
	app.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound || !strings.Contains(cbRec.Header().Get("Location"), "/auth/sso-callback?token=") {
		t.Fatalf("expected SSO success redirect, got %d loc=%q body=%s", cbRec.Code, cbRec.Header().Get("Location"), cbRec.Body.String())
	}

	// Verify DB row: email_verified=true, is_sso_user=true, password IS NULL.
	upgraded, appErr := user.FindByEmailCaseInsensitive(context.Background(), pool, "victim@example.com")
	if appErr != nil || upgraded == nil {
		t.Fatalf("FindByEmailCaseInsensitive: (%+v, %v)", upgraded, appErr)
	}
	if !upgraded.EmailVerified || !upgraded.IsSSOUser || upgraded.Password != nil {
		t.Fatalf("expected verified SSO user with nil password, got %+v", upgraded)
	}

	// Attacker attempting local password login MUST fail with 401 SSO-only message.
	attackerLogin := postJSON(app, "/api/users/login", map[string]any{
		"username": "victim_handle",
		"password": "StrongPass123!",
	})
	if attackerLogin.Code != http.StatusUnauthorized || !strings.Contains(attackerLogin.Body.String(), "SSO login") {
		t.Fatalf("attacker password login must be blocked after SSO upgrade, got %d (%s)", attackerLogin.Code, attackerLogin.Body.String())
	}

	// Attacker's old verification token must also be invalidated.
	verifyOld := postJSON(app, "/api/auth/verify-email", map[string]any{"token": attackerToken})
	if verifyOld.Code != http.StatusBadRequest {
		t.Fatalf("old activation token must be invalidated after SSO upgrade, got %d (%s)", verifyOld.Code, verifyOld.Body.String())
	}
}

func TestUsersProfileL1CacheHitAndLogoutImmediateRevocation(t *testing.T) {
	middleware.ResetRevokedJTICache()
	t.Cleanup(middleware.ResetRevokedJTICache)

	// Unreachable DB proves GET /api/Users/Profile serves strictly from L1 PostCache when warm.
	pool, err := db.CreateLazyPool(context.Background(), "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1")
	if err != nil {
		t.Fatalf("CreateLazyPool: %v", err)
	}
	defer pool.Close()

	uid := base.GenerateUUID()
	verified := true
	cache := postcache.New()
	cache.PutUserProfile(redisclient.CachedUserProfile{
		ID:             uid,
		Username:       "cached_alice",
		Email:          "alice@example.com",
		FullName:       "Alice Cached",
		AvatarImageURL: "https://s3.codeandcafe.com/cnc-blog/blog/images/avatar.png",
		EmailVerified:  &verified,
	})

	st := &state.AppState{
		Config: &config.AppConfig{
			Port:              3001,
			HostName:          "127.0.0.1",
			AccessTokenSecret: "profile-cache-test-secret",
			SessionSecret:     "profile-cache-session",
			CorsOrigin:        "http://localhost:3000",
			AppURL:            "http://localhost:3000",
			ImagesDir:         t.TempDir(),
		},
		DB:           pool,
		CookieSigner: state.DeriveCookieKey("profile-cache-session"),
		Realtime:     realtime.NewRealtimeHub(),
		PostCache:    cache,
	}
	app := middleware.NewExpressApp(middleware.WrapServeMux(Routes(st)), st.Config.CorsOrigin)

	tok, appErr := middleware.SignJWT(middleware.JwtUser{
		ID:       uid,
		Username: "cached_alice",
		Email:    "alice@example.com",
	}, st.Config.AccessTokenSecret)
	if appErr != nil {
		t.Fatalf("SignJWT: %v", appErr)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/Users/Profile", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/Users/Profile = %d (%s)", rec.Code, rec.Body.String())
	}
	var got profileResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal profile: %v", err)
	}
	if !got.EmailVerified || got.FullName != "Alice Cached" || got.AvatarImageURL != "https://s3.codeandcafe.com/cnc-blog/blog/images/avatar.png" {
		t.Fatalf("unexpected L1 cached profile response: %+v", got)
	}

	// GET /auth/logout immediately revokes token in-process even without Redis.
	logoutReq := httptest.NewRequest(http.MethodGet, "/auth/logout", nil)
	logoutReq.Header.Set("Authorization", "Bearer "+tok)
	logoutRec := httptest.NewRecorder()
	app.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("GET /auth/logout = %d (%s)", logoutRec.Code, logoutRec.Body.String())
	}

	// Subsequent GET /api/Users/Profile with logged-out token must return 401 immediately.
	afterReq := httptest.NewRequest(http.MethodGet, "/api/Users/Profile", nil)
	afterReq.Header.Set("Authorization", "Bearer "+tok)
	afterRec := httptest.NewRecorder()
	app.ServeHTTP(afterRec, afterReq)
	if afterRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout revocation, got %d (%s)", afterRec.Code, afterRec.Body.String())
	}
}
