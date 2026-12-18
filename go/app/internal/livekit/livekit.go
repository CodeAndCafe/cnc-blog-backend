// Package livekit implements LiveKit SFU HS256 access-token minting and
// constant-time SHA-256 webhook verification matching rust/app/src/units/util/livekit.rs.
package livekit

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

const (
	// TokenTTLSecs is the default LiveKit access token TTL: 6 hours (21,600 seconds).
	TokenTTLSecs int64 = 6 * 3600

	// WebhookLeewaySecs is the clock-skew leeway accepted on LiveKit webhook JWTs (seconds).
	WebhookLeewaySecs = 60

	// RoomPrefix is the canonical LiveKit room name prefix for CNC Blog chat calls.
	RoomPrefix = "cnc-call-"
)

// RoomNameForCall builds the canonical LiveKit room name (cnc-call-{callID}).
func RoomNameForCall(callID uuid.UUID) string {
	return RoomPrefix + callID.String()
}

// TokenUser holds the minimal user fields required to mint a LiveKit access token
// (decoupled from internal/models to avoid import cycles).
type TokenUser struct {
	ID        uuid.UUID
	Username  string
	FullName  string
	AvatarURL string
}

// VideoGrant is embedded inside a LiveKit HS256 Access Token ("video" claim).
type VideoGrant struct {
	RoomJoin       bool   `json:"roomJoin"`
	Room           string `json:"room"`
	CanPublish     bool   `json:"canPublish"`
	CanSubscribe   bool   `json:"canSubscribe"`
	CanPublishData bool   `json:"canPublishData"`
}

// ParticipantMetadata is embedded as a JSON string in the LiveKit "metadata" claim.
type ParticipantMetadata struct {
	UserID    string `json:"userId"`
	Username  string `json:"username"`
	FullName  string `json:"fullName"`
	AvatarURL string `json:"avatarUrl"`
}

// AccessTokenClaims are the top-level LiveKit HS256 Access Token JWT claims.
type AccessTokenClaims struct {
	Iss      string     `json:"iss"`
	Sub      string     `json:"sub"`
	Jti      string     `json:"jti"`
	Name     string     `json:"name"`
	Metadata string     `json:"metadata"`
	Nbf      int64      `json:"nbf"`
	Exp      int64      `json:"exp"`
	Video    VideoGrant `json:"video"`
}

func (c AccessTokenClaims) GetExpirationTime() (*jwt.NumericDate, error) {
	return jwt.NewNumericDate(time.Unix(c.Exp, 0)), nil
}

func (c AccessTokenClaims) GetIssuedAt() (*jwt.NumericDate, error) {
	return nil, nil
}

func (c AccessTokenClaims) GetNotBefore() (*jwt.NumericDate, error) {
	return jwt.NewNumericDate(time.Unix(c.Nbf, 0)), nil
}

func (c AccessTokenClaims) GetIssuer() (string, error) {
	return c.Iss, nil
}

func (c AccessTokenClaims) GetSubject() (string, error) {
	return c.Sub, nil
}

func (c AccessTokenClaims) GetAudience() (jwt.ClaimStrings, error) {
	return nil, nil
}

// WebhookClaims are the verified JWT claims from a LiveKit webhook Authorization header.
type WebhookClaims struct {
	Iss    string `json:"iss"`
	SHA256 string `json:"sha256"`
	Nbf    *int64 `json:"nbf,omitempty"`
	Exp    *int64 `json:"exp,omitempty"`
}

func (c WebhookClaims) GetExpirationTime() (*jwt.NumericDate, error) {
	if c.Exp == nil {
		return nil, nil
	}
	return jwt.NewNumericDate(time.Unix(*c.Exp, 0)), nil
}

func (c WebhookClaims) GetIssuedAt() (*jwt.NumericDate, error) {
	return nil, nil
}

func (c WebhookClaims) GetNotBefore() (*jwt.NumericDate, error) {
	if c.Nbf == nil {
		return nil, nil
	}
	return jwt.NewNumericDate(time.Unix(*c.Nbf, 0)), nil
}

func (c WebhookClaims) GetIssuer() (string, error) {
	return c.Iss, nil
}

func (c WebhookClaims) GetSubject() (string, error) {
	return "", nil
}

func (c WebhookClaims) GetAudience() (jwt.ClaimStrings, error) {
	return nil, nil
}

// WebhookRoom represents the room object inside a LiveKit webhook JSON payload.
type WebhookRoom struct {
	Name string `json:"name"`
}

// WebhookParticipant represents the participant object inside a LiveKit webhook JSON payload.
type WebhookParticipant struct {
	Identity string `json:"identity"`
}

// WebhookEvent represents a decoded LiveKit webhook event body (application/webhook+json).
type WebhookEvent struct {
	ID          string              `json:"id,omitempty"`
	Event       string              `json:"event"`
	Room        *WebhookRoom        `json:"room,omitempty"`
	Participant *WebhookParticipant `json:"participant,omitempty"`
}

// MintAccessToken mints a signed LiveKit HS256 Access Token for user to join roomName.
func MintAccessToken(cfg *config.LiveKitConfig, user TokenUser, roomName string) (string, *apperr.AppError) {
	return MintAccessTokenAt(cfg, user, roomName, time.Now().Unix())
}

// MintAccessTokenAt is the deterministic variant of MintAccessToken using caller-supplied nowSecs.
func MintAccessTokenAt(cfg *config.LiveKitConfig, user TokenUser, roomName string, nowSecs int64) (string, *apperr.AppError) {
	displayName := user.FullName
	if strings.TrimSpace(displayName) == "" {
		displayName = user.Username
	}
	metaBytes, err := apperr.MarshalJSONNoEscape(ParticipantMetadata{
		UserID:    user.ID.String(),
		Username:  user.Username,
		FullName:  displayName,
		AvatarURL: user.AvatarURL,
	})
	if err != nil {
		return "", apperr.Internal(fmt.Sprintf("failed to serialize LiveKit metadata: %v", err))
	}

	nbf := nowSecs - 5
	if nbf < 0 {
		nbf = 0
	}
	claims := AccessTokenClaims{
		Iss:      cfg.APIKey,
		Sub:      user.ID.String(),
		Jti:      uuid.Must(uuid.NewV7()).String(),
		Name:     displayName,
		Metadata: string(metaBytes),
		Nbf:      nbf,
		Exp:      nowSecs + TokenTTLSecs,
		Video: VideoGrant{
			RoomJoin:       true,
			Room:           roomName,
			CanPublish:     true,
			CanSubscribe:   true,
			CanPublishData: true,
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(cfg.APISecret))
	if err != nil {
		return "", apperr.Internal(fmt.Sprintf("failed to sign LiveKit access token: %v", err))
	}
	return signed, nil
}

// ExtractWebhookJWT strips an optional case-insensitive "Bearer " prefix from a webhook Authorization header.
func ExtractWebhookJWT(authHeader string) (string, bool) {
	trimmed := strings.TrimSpace(authHeader)
	if trimmed == "" {
		return "", false
	}
	if len(trimmed) > 7 && strings.EqualFold(trimmed[:7], "bearer ") {
		token := strings.TrimSpace(trimmed[7:])
		if token == "" {
			return "", false
		}
		return token, true
	}
	return trimmed, true
}

// VerifyWebhookRequest verifies a LiveKit webhook Authorization HS256 JWT and constant-time SHA-256 digest of rawBody.
func VerifyWebhookRequest(cfg *config.LiveKitConfig, authHeader string, rawBody []byte) (*WebhookClaims, *apperr.AppError) {
	tokenStr, ok := ExtractWebhookJWT(authHeader)
	if !ok {
		return nil, apperr.StatusMessage(http.StatusUnauthorized, "Missing LiveKit webhook authorization token")
	}

	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithExpirationRequired(),
		jwt.WithIssuer(cfg.APIKey),
		jwt.WithLeeway(WebhookLeewaySecs*time.Second),
	)

	var claims WebhookClaims
	_, err := parser.ParseWithClaims(tokenStr, &claims, func(tok *jwt.Token) (any, error) {
		return []byte(cfg.APISecret), nil
	})
	if err != nil {
		return nil, apperr.StatusMessage(http.StatusUnauthorized, "Invalid or expired LiveKit webhook token")
	}

	if claims.Iss != cfg.APIKey {
		return nil, apperr.StatusMessage(http.StatusUnauthorized, "Invalid LiveKit webhook issuer")
	}

	sum := sha256.Sum256(rawBody)
	computedB64 := base64.StdEncoding.EncodeToString(sum[:])
	claimedB64 := strings.TrimSpace(claims.SHA256)
	if subtle.ConstantTimeCompare([]byte(computedB64), []byte(claimedB64)) != 1 {
		return nil, apperr.StatusMessage(http.StatusUnauthorized, "LiveKit webhook body digest mismatch")
	}

	return &claims, nil
}
