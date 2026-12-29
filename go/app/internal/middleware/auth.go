// Package middleware provides JWT/bcrypt authentication, signed cookie key derivation
// (wire-compatible with Rust cookie crate's Key::derive_from + SignedJar), Express-compatible
// URI normalization, unconditional CORS, Morgan combined logging, compression/decompression,
// and static /images serving.
package middleware

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
)

const (
	// JWTExpirySecs is the 30-day JWT expiration (matching expiresIn: "30d").
	JWTExpirySecs int64 = 30 * 24 * 60 * 60

	// BcryptCost is the bcrypt cost factor (10).
	BcryptCost = 10

	// Rust `cookie` crate 0.18 `Key::derive_from` HKDF-SHA256 constants:
	//   Hkdf::<Sha256>::from_prk(master_key).expand(KEYS_INFO, &mut both_keys)
	// where both_keys is 64 bytes: [0..32] signing || [32..64] encryption.
	cookieKeysInfo = "COOKIE;SIGNED:HMAC-SHA256;PRIVATE:AEAD-AES-256-GCM"
	cookieKeyLen   = 32
	base64MACLen   = 44 // base64.StdEncoding.EncodedLen(32)
)

// JwtUser is the embedded "user" claim inside the HS256 JWT (exact key order for GET /api/Users/Profile).
type JwtUser struct {
	Username string    `json:"username"`
	Email    string    `json:"email"`
	ID       uuid.UUID `json:"id"`
}

// TokenClaims is the top-level JWT payload { user: { username, email, id }, jti?, iat, exp }.
type TokenClaims struct {
	User *JwtUser `json:"user"`
	Jti  string   `json:"jti,omitempty"`
	Iat  *int64   `json:"iat,omitempty"`
	Exp  *int64   `json:"exp,omitempty"`
}

// TokenRevocationChecker reports whether a verified token jti has been revoked.
type TokenRevocationChecker func(ctx context.Context, jti string) bool

const (
	revokedJTIPruneIntervalSecs int64 = 300
	revokedJTIMaxEntries              = 100_000
)

// RevokedJTICache maintains an in-process set of revoked JWT jti values with expiry cleanup
// so authenticated requests check revocation in O(1) memory instead of a Valkey RTT.
type RevokedJTICache struct {
	mu        sync.RWMutex
	entries   map[string]int64
	count     atomic.Int64
	lastPrune atomic.Int64
	synced    atomic.Bool
}

func newRevokedJTICache() *RevokedJTICache {
	return &RevokedJTICache{
		entries: make(map[string]int64),
	}
}

// MarkRevoked inserts jti into the local set until expUnix (0 means indefinite until reset).
func (c *RevokedJTICache) MarkRevoked(jti string, expUnix int64) {
	if c == nil || jti == "" {
		return
	}
	now := time.Now().Unix()
	if expUnix > 0 && expUnix <= now {
		return
	}
	c.mu.Lock()
	if _, existed := c.entries[jti]; !existed {
		if len(c.entries) >= revokedJTIMaxEntries {
			c.pruneLocked(now)
		}
		if len(c.entries) < revokedJTIMaxEntries {
			c.entries[jti] = expUnix
			c.count.Store(int64(len(c.entries)))
		}
	} else if expUnix == 0 || expUnix > c.entries[jti] {
		c.entries[jti] = expUnix
	}
	c.maybePruneLocked(now)
	c.mu.Unlock()
}

// Load merges a snapshot of jti -> expUnix entries from startup/reconnect sync and marks synced=true.
func (c *RevokedJTICache) Load(snapshot map[string]int64) {
	if c == nil {
		return
	}
	now := time.Now().Unix()
	c.mu.Lock()
	c.pruneLocked(now)
	for jti, expUnix := range snapshot {
		if jti == "" || (expUnix > 0 && expUnix <= now) {
			continue
		}
		if len(c.entries) >= revokedJTIMaxEntries {
			break
		}
		if prev, ok := c.entries[jti]; !ok || expUnix == 0 || expUnix > prev {
			c.entries[jti] = expUnix
		}
	}
	c.count.Store(int64(len(c.entries)))
	c.lastPrune.Store(now)
	c.synced.Store(true)
	c.mu.Unlock()
}

// IsRevoked reports whether jti is currently present and unexpired in the in-process set.
func (c *RevokedJTICache) IsRevoked(jti string) bool {
	if c == nil || jti == "" || c.count.Load() == 0 {
		return false
	}
	c.mu.RLock()
	expUnix, ok := c.entries[jti]
	c.mu.RUnlock()
	if !ok {
		return false
	}
	if expUnix == 0 {
		return true
	}
	now := time.Now().Unix()
	if now < expUnix {
		return true
	}
	c.mu.Lock()
	if curExp, stillThere := c.entries[jti]; stillThere && curExp > 0 && now >= curExp {
		delete(c.entries, jti)
		c.count.Store(int64(len(c.entries)))
	}
	c.maybePruneLocked(now)
	c.mu.Unlock()
	return false
}

// Reset clears all in-process revoked entries and marks the cache unsynced.
func (c *RevokedJTICache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = make(map[string]int64)
	c.count.Store(0)
	c.synced.Store(false)
	c.lastPrune.Store(0)
	c.mu.Unlock()
}

func (c *RevokedJTICache) maybePruneLocked(now int64) {
	last := c.lastPrune.Load()
	if last != 0 && now-last < revokedJTIPruneIntervalSecs {
		return
	}
	c.pruneLocked(now)
}

func (c *RevokedJTICache) pruneLocked(now int64) {
	for k, exp := range c.entries {
		if exp > 0 && now >= exp {
			delete(c.entries, k)
		}
	}
	c.count.Store(int64(len(c.entries)))
	c.lastPrune.Store(now)
}

var (
	tokenRevocationChecker atomic.Pointer[TokenRevocationChecker]
	revokedJTICache        = newRevokedJTICache()

	// jwtTokenParser is a goroutine-safe package-level singleton avoiding per-request parser allocations.
	jwtTokenParser = jwt.NewParser(
		jwt.WithValidMethods([]string{
			jwt.SigningMethodHS256.Alg(),
			jwt.SigningMethodHS384.Alg(),
			jwt.SigningMethodHS512.Alg(),
		}),
		jwt.WithLeeway(0),
	)
)

// SetTokenRevocationChecker sets (or clears when nil) the process-wide JWT revocation check hook.
func SetTokenRevocationChecker(fn TokenRevocationChecker) {
	if fn == nil {
		tokenRevocationChecker.Store(nil)
		return
	}
	tokenRevocationChecker.Store(&fn)
}

// MarkJTIRevoked records a revoked JWT jti in the process-wide in-memory cache until expUnix.
func MarkJTIRevoked(jti string, expUnix int64) {
	revokedJTICache.MarkRevoked(jti, expUnix)
}

// IsJTIRevokedLocal checks whether jti is revoked in the process-wide in-memory cache.
func IsJTIRevokedLocal(jti string) bool {
	return revokedJTICache.IsRevoked(jti)
}

// LoadRevokedJTIs merges a startup/reconnect revoked-JTI snapshot into the in-memory cache and marks it synced.
func LoadRevokedJTIs(snapshot map[string]int64) {
	revokedJTICache.Load(snapshot)
}

// SetRevokedJTISynced updates whether the in-memory revoked-JTI cache is synchronized with Valkey.
func SetRevokedJTISynced(synced bool) {
	revokedJTICache.synced.Store(synced)
}

// IsRevokedJTISynced reports whether the in-memory revoked-JTI cache is synchronized with Valkey.
func IsRevokedJTISynced() bool {
	return revokedJTICache.synced.Load()
}

// ResetRevokedJTICache clears the process-wide in-memory revoked-JTI cache (used on init and in tests).
func ResetRevokedJTICache() {
	revokedJTICache.Reset()
}

func (c TokenClaims) GetExpirationTime() (*jwt.NumericDate, error) {
	if c.Exp == nil {
		return nil, nil
	}
	return jwt.NewNumericDate(time.Unix(*c.Exp, 0)), nil
}

func (c TokenClaims) GetIssuedAt() (*jwt.NumericDate, error) {
	if c.Iat == nil {
		return nil, nil
	}
	return jwt.NewNumericDate(time.Unix(*c.Iat, 0)), nil
}

func (c TokenClaims) GetNotBefore() (*jwt.NumericDate, error) { return nil, nil }
func (c TokenClaims) GetIssuer() (string, error)              { return "", nil }
func (c TokenClaims) GetSubject() (string, error)             { return "", nil }
func (c TokenClaims) GetAudience() (jwt.ClaimStrings, error)  { return nil, nil }

// SignJWT signs a 30-day HS256 JWT compatible with Node jsonwebtoken@9.0.2 and Rust jsonwebtoken.
func SignJWT(user JwtUser, secret string) (string, *apperr.AppError) {
	if secret == "" {
		return "", apperr.Internal("ACCESS_TOKEN_SECRET is not configured")
	}
	now := time.Now().Unix()
	exp := now + JWTExpirySecs
	jti := ""
	if v7, err := uuid.NewV7(); err == nil {
		jti = v7.String()
	} else {
		jti = uuid.NewString()
	}
	claims := TokenClaims{
		User: &user,
		Jti:  jti,
		Iat:  &now,
		Exp:  &exp,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := tok.SignedString([]byte(secret))
	if err != nil {
		return "", apperr.Internal(fmt.Sprintf("failed to sign JWT: %v", err))
	}
	return signed, nil
}

// VerifyJWTClaims verifies a Bearer JWT (HS256/HS384/HS512) with zero clock leeway
// and checks optional jti revocation, returning decoded TokenClaims on success.
func VerifyJWTClaims(tokenStr, secret string) (TokenClaims, *apperr.AppError) {
	if tokenStr == "" {
		return TokenClaims{}, apperr.StatusMessage(http.StatusUnauthorized, "User is not authorized or token is expired")
	}

	var claims TokenClaims
	_, err := jwtTokenParser.ParseWithClaims(tokenStr, &claims, func(_ *jwt.Token) (any, error) {
		return []byte(secret), nil
	})
	if err != nil || claims.User == nil {
		return TokenClaims{}, apperr.StatusMessage(http.StatusUnauthorized, "User is not authorized or token is expired")
	}
	// Reject legacy integer IDs, nil/missing IDs (Version 0), and pre-migration UUID v4 tokens directly:
	// uuid.UUID.UnmarshalText strictly requires a UUID string, and Version() == 7 enforces UUIDv7.
	if claims.User.ID.Version() != 7 {
		return TokenClaims{}, apperr.StatusMessage(http.StatusUnauthorized, "User is not authorized or token is expired")
	}
	if claims.Jti != "" {
		if revokedJTICache.IsRevoked(claims.Jti) {
			return TokenClaims{}, apperr.StatusMessage(http.StatusUnauthorized, "User is not authorized or token is expired")
		}
		if ptr := tokenRevocationChecker.Load(); ptr != nil && *ptr != nil {
			if (*ptr)(context.Background(), claims.Jti) {
				return TokenClaims{}, apperr.StatusMessage(http.StatusUnauthorized, "User is not authorized or token is expired")
			}
		}
	}
	return claims, nil
}

// VerifyJWT verifies a Bearer JWT (HS256/HS384/HS512) with zero clock leeway (matching Node jsonwebtoken).
func VerifyJWT(tokenStr, secret string) (JwtUser, *apperr.AppError) {
	claims, appErr := VerifyJWTClaims(tokenStr, secret)
	if appErr != nil {
		return JwtUser{}, appErr
	}
	return *claims.User, nil
}

// ExtractBearerToken extracts the raw token string from an "Authorization: Bearer <token>" header value.
func ExtractBearerToken(authHeader string) (string, bool) {
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return "", false
	}
	parts := strings.Split(authHeader, " ")
	if len(parts) < 2 || parts[1] == "" {
		return "", false
	}
	return parts[1], true
}

// AuthenticateRequest enforces Authorization: Bearer <jwt> matching Rust's AuthUser extractor.
func AuthenticateRequest(r *http.Request, secret string) (JwtUser, *apperr.AppError) {
	token, ok := ExtractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		return JwtUser{}, apperr.StatusMessage(http.StatusUnauthorized, "User is not authorized or token is missing")
	}
	return VerifyJWT(token, secret)
}

// ExtractCookieToken returns the raw value of cookieName if present and non-empty.
func ExtractCookieToken(r *http.Request, cookieName string) (string, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return "", false
	}
	return c.Value, true
}

// HashPassword hashes a plaintext password with bcrypt cost 10 ($2b$10$... prefix normalized for Node/Rust parity).
func HashPassword(password string) (string, *apperr.AppError) {
	if len(password) > 72 {
		// bcrypt truncates at 72 bytes in Node/Rust; Go returns ErrPasswordTooLong unless truncated.
		password = password[:72]
	}
	hashed, err := bcrypt.GenerateFromPassword([]byte(password), BcryptCost)
	if err != nil {
		return "", apperr.Internal(fmt.Sprintf("bcrypt hash error: %v", err))
	}
	// Go x/crypto/bcrypt emits "$2a$10$..." while Node bcrypt & Rust bcrypt emit "$2b$10$...".
	// For passwords <= 72 bytes (which x/crypto/bcrypt enforces), $2a$ and $2b$ hashes are identical.
	s := string(hashed)
	if strings.HasPrefix(s, "$2a$") {
		s = "$2b$" + s[4:]
	}
	return s, nil
}

// VerifyPassword verifies a plaintext password against a bcrypt hash ($2a$/$2b$/$2y$).
// Corrupt hashes safely return false (matching Node bcrypt.compare).
func VerifyPassword(password, hash string) bool {
	if hash == "" {
		return false
	}
	if len(password) > 72 {
		// bcrypt truncates at 72 bytes in Node/Rust; Go returns ErrPasswordTooLong unless truncated.
		password = password[:72]
	}
	err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password))
	return err == nil
}

// CookieSigner signs and verifies cookies with HMAC-SHA256 using the exact key expansion
// and value framing of Rust's `cookie` 0.18 crate (`Key::derive_from` + `SignedJar`):
//   - Master PRK: SHA-256(sessionSecret) (32 bytes, matching state.rs::derive_cookie_key)
//   - Key expansion: HKDF-Expand-SHA256(prk=master, info="COOKIE;SIGNED:HMAC-SHA256;PRIVATE:AEAD-AES-256-GCM", len=64)
//     -> [0..32] signingKey, [32..64] encryptionKey (note: `from_prk`, NO HKDF-Extract step)
//   - Signed value wire format: base64.StdEncoding(HMAC-SHA256(signingKey, rawValue)) + rawValue
type CookieSigner struct {
	signingKey    [cookieKeyLen]byte
	encryptionKey [cookieKeyLen]byte
}

// DeriveCookieKey derives a deterministic 64-byte (signing + encryption) CookieSigner from sessionSecret,
// byte-for-byte compatible with Rust state.rs::derive_cookie_key + cookie::Key::derive_from.
func DeriveCookieKey(sessionSecret string) *CookieSigner {
	master := sha256.Sum256([]byte(sessionSecret))
	both, err := hkdf.Expand(sha256.New, master[:], cookieKeysInfo, cookieKeyLen*2)
	if err != nil {
		// Unreachable: SHA-256 hash len 32 and requested length 64 <= 255*32.
		panic(fmt.Sprintf("hkdf expand failed: %v", err))
	}
	signer := &CookieSigner{}
	copy(signer.signingKey[:], both[:cookieKeyLen])
	copy(signer.encryptionKey[:], both[cookieKeyLen:])
	return signer
}

// SigningKey returns a copy of the 32-byte HMAC-SHA256 signing key.
func (s *CookieSigner) SigningKey() []byte {
	out := make([]byte, cookieKeyLen)
	copy(out, s.signingKey[:])
	return out
}

// EncryptionKey returns a copy of the 32-byte derived encryption key.
func (s *CookieSigner) EncryptionKey() []byte {
	out := make([]byte, cookieKeyLen)
	copy(out, s.encryptionKey[:])
	return out
}

func (s *CookieSigner) computeMAC(value string) []byte {
	mac := hmac.New(sha256.New, s.signingKey[:])
	_, _ = mac.Write([]byte(value))
	return mac.Sum(nil)
}

// Sign encodes rawValue as base64_std(HMAC-SHA256(signingKey, rawValue)) + rawValue,
// matching Rust cookie::SignedJar's exact framing.
func (s *CookieSigner) Sign(rawValue string) string {
	digest := s.computeMAC(rawValue)
	return base64.StdEncoding.EncodeToString(digest) + rawValue
}

// Verify checks a signed cookie value in constant time and returns the original raw value.
func (s *CookieSigner) Verify(signedValue string) (string, bool) {
	if s == nil || len(signedValue) < base64MACLen {
		return "", false
	}
	encodedMAC := signedValue[:base64MACLen]
	rawValue := signedValue[base64MACLen:]
	providedMAC, err := base64.StdEncoding.DecodeString(encodedMAC)
	if err != nil || len(providedMAC) != sha256.Size {
		return "", false
	}
	expectedMAC := s.computeMAC(rawValue)
	if subtle.ConstantTimeCompare(providedMAC, expectedMAC) != 1 {
		return "", false
	}
	return rawValue, true
}

// SetSignedCookie clones cookie, signs its Value, and writes the Set-Cookie header to w.
func (s *CookieSigner) SetSignedCookie(w http.ResponseWriter, cookie *http.Cookie) error {
	if s == nil || cookie == nil {
		return errors.New("nil cookie signer or cookie")
	}
	cp := *cookie
	cp.Value = s.Sign(cookie.Value)
	http.SetCookie(w, &cp)
	return nil
}

// GetSignedCookie reads cookieName from r and verifies its HMAC-SHA256 signature.
func (s *CookieSigner) GetSignedCookie(r *http.Request, cookieName string) (string, bool) {
	if s == nil || r == nil {
		return "", false
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return "", false
	}
	return s.Verify(c.Value)
}
