package livekit

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

func testLKConfig() *config.LiveKitConfig {
	return &config.LiveKitConfig{
		URL:       "wss://livekit.codeandcafe.com",
		APIKey:    "APILiveKitKey01",
		APISecret: "super-strong-livekit-api-secret-for-tests-123456",
	}
}

func signTestWebhookJWT(t *testing.T, secret, iss string, body []byte, exp int64, shaOverride *string) string {
	t.Helper()
	var digest string
	if shaOverride != nil {
		digest = *shaOverride
	} else {
		sum := sha256.Sum256(body)
		digest = base64.StdEncoding.EncodeToString(sum[:])
	}
	nbf := time.Now().Unix() - 5
	claims := WebhookClaims{
		Iss:    iss,
		SHA256: digest,
		Nbf:    &nbf,
		Exp:    &exp,
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("sign webhook jwt: %v", err)
	}
	return tok
}

func TestMintAccessToken(t *testing.T) {
	cfg := testLKConfig()
	uid := uuid.MustParse("550e8400-e29b-41d4-a716-446655440011")
	callID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440099")
	room := RoomNameForCall(callID)
	if room != "cnc-call-550e8400-e29b-41d4-a716-446655440099" {
		t.Fatalf("room = %q", room)
	}

	now := time.Now().Unix()
	tok, appErr := MintAccessTokenAt(cfg, TokenUser{
		ID:        uid,
		Username:  "hieulm",
		FullName:  "Hiếu Lương Minh",
		AvatarURL: "https://codeandcafe.com/avatar.png",
	}, room, now)
	if appErr != nil {
		t.Fatalf("MintAccessTokenAt: %v", appErr)
	}

	var decoded AccessTokenClaims
	parsed, err := jwt.ParseWithClaims(tok, &decoded, func(_ *jwt.Token) (any, error) {
		return []byte(cfg.APISecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(cfg.APIKey))
	if err != nil || !parsed.Valid {
		t.Fatalf("parse failed: %v", err)
	}
	if decoded.Sub != uid.String() || decoded.Name != "Hiếu Lương Minh" || decoded.Nbf != now-5 || decoded.Exp != now+TokenTTLSecs {
		t.Fatalf("decoded = %+v", decoded)
	}
	jtiUUID, err := uuid.Parse(decoded.Jti)
	if err != nil {
		t.Fatalf("jti not uuid: %s", decoded.Jti)
	}
	if jtiUUID.Version() != 7 {
		t.Fatalf("jti expected uuid v7, got v%d (%s)", jtiUUID.Version(), decoded.Jti)
	}
	if !decoded.Video.RoomJoin || decoded.Video.Room != room || !decoded.Video.CanPublish || !decoded.Video.CanSubscribe || !decoded.Video.CanPublishData {
		t.Fatalf("video = %+v", decoded.Video)
	}
	var meta map[string]string
	if err := json.Unmarshal([]byte(decoded.Metadata), &meta); err != nil {
		t.Fatalf("meta json: %v", err)
	}
	if meta["userId"] != uid.String() || meta["username"] != "hieulm" || meta["fullName"] != "Hiếu Lương Minh" {
		t.Fatalf("meta = %v", meta)
	}

	// Blank fullName falls back to username.
	fbTok, appErr := MintAccessTokenAt(cfg, TokenUser{ID: uid, Username: "minhnguyen", FullName: "   "}, room, now)
	if appErr != nil {
		t.Fatal(appErr)
	}
	var fbClaims AccessTokenClaims
	if _, err := jwt.ParseWithClaims(fbTok, &fbClaims, func(_ *jwt.Token) (any, error) {
		return []byte(cfg.APISecret), nil
	}); err != nil {
		t.Fatal(err)
	}
	if fbClaims.Name != "minhnguyen" {
		t.Fatalf("fallback name = %q", fbClaims.Name)
	}
}

func TestVerifyWebhookRequest(t *testing.T) {
	cfg := testLKConfig()
	body := []byte(`{"event":"participant_joined","room":{"name":"cnc-call-550e8400-e29b-41d4-a716-446655440099"},"participant":{"identity":"550e8400-e29b-41d4-a716-446655440011"}}`)
	validExp := time.Now().Unix() + 300

	tok := signTestWebhookJWT(t, cfg.APISecret, cfg.APIKey, body, validExp, nil)
	if _, err := VerifyWebhookRequest(cfg, tok, body); err != nil {
		t.Fatalf("raw jwt failed: %v", err)
	}
	if _, err := VerifyWebhookRequest(cfg, "Bearer "+tok, body); err != nil {
		t.Fatalf("bearer jwt failed: %v", err)
	}

	if _, err := VerifyWebhookRequest(cfg, "", body); err == nil || err.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("missing header got %v", err)
	}
	badSig := signTestWebhookJWT(t, "wrong-secret", cfg.APIKey, body, validExp, nil)
	if _, err := VerifyWebhookRequest(cfg, badSig, body); err == nil || err.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("bad sig got %v", err)
	}
	badIss := signTestWebhookJWT(t, cfg.APISecret, "WrongKey", body, validExp, nil)
	if _, err := VerifyWebhookRequest(cfg, badIss, body); err == nil || err.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("bad iss got %v", err)
	}
	if _, err := VerifyWebhookRequest(cfg, tok, []byte(`{"event":"room_finished"}`)); err == nil || err.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("tampered body got %v", err)
	}
	wrongSHA := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	badClaim := signTestWebhookJWT(t, cfg.APISecret, cfg.APIKey, body, validExp, &wrongSHA)
	if _, err := VerifyWebhookRequest(cfg, badClaim, body); err == nil || err.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("wrong sha got %v", err)
	}
	expired := signTestWebhookJWT(t, cfg.APISecret, cfg.APIKey, body, time.Now().Unix()-WebhookLeewaySecs-10, nil)
	if _, err := VerifyWebhookRequest(cfg, expired, body); err == nil || err.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("expired got %v", err)
	}
}
