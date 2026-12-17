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
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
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
		want := `{"username":"testuser","email":"test@example.com","id":"019450e8-4000-71d4-a716-446655440000"}`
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
