package usersauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

func unconfiguredRauthyErr() *apperr.AppError {
	return apperr.AuthError(http.StatusServiceUnavailable, "CNC SSO is not configured on this server")
}

// generateCSRFState generates 24 CSPRNG bytes -> 32 URL-safe unpadded base64 chars.
func generateCSRFState() (string, error) {
	var buf [24]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// generatePKCEVerifier generates 32 CSPRNG bytes -> 43-char RFC 7636 PKCE code_verifier.
func generatePKCEVerifier() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// computePKCEChallenge computes RFC 7636 S256 PKCE code_challenge = BASE64URL(SHA256(verifier)).
func computePKCEChallenge(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// generateSSOPlaceholderPassword generates a CSPRNG placeholder password for new SSO users.
func generateSSOPlaceholderPassword() (string, error) {
	var buf [24]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]) + "!", nil
}

const hexUpper = "0123456789ABCDEF"

func shouldPercentEncodeCookieByte(b byte) bool {
	// Matches Rust cookie 0.18.3 COOKIE AsciiSet (CONTROLS | FRAGMENT | PATH | USERINFO | '(', ')', ',').
	if b <= 0x20 || b >= 0x7f {
		return true
	}
	switch b {
	case '"', '<', '>', '`',
		'#', '?', '{', '}',
		'/', ':', ';', '=', '@', '[', '\\', ']', '^', '|', '%',
		'(', ')', ',':
		return true
	}
	return false
}

// encodeCookieValue percent-encodes a cookie value identically to axum-extra / cookie 0.18.3 Cookie::encoded().
func encodeCookieValue(raw string) string {
	needsEncode := false
	for i := 0; i < len(raw); i++ {
		if shouldPercentEncodeCookieByte(raw[i]) {
			needsEncode = true
			break
		}
	}
	if !needsEncode {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw) + 16)
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if shouldPercentEncodeCookieByte(ch) {
			b.WriteByte('%')
			b.WriteByte(hexUpper[ch>>4])
			b.WriteByte(hexUpper[ch&0x0f])
		} else {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// formatStateCookieHeader formats oidc_state's Set-Cookie header in exact Rust cookie 0.18.3 attribute order:
// HttpOnly; SameSite=Lax; [Secure; ]Path=/; Max-Age=<secs>.
func formatStateCookieHeader(encodedValue string, isProduction bool, maxAge int) string {
	if isProduction {
		return fmt.Sprintf("%s=%s; HttpOnly; SameSite=Lax; Secure; Path=/; Max-Age=%d", stateCookieName, encodedValue, maxAge)
	}
	return fmt.Sprintf("%s=%s; HttpOnly; SameSite=Lax; Path=/; Max-Age=%d", stateCookieName, encodedValue, maxAge)
}

func formatClearStateCookie(isProduction bool) string {
	return formatStateCookieHeader("", isProduction, 0)
}

func isValidHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}

func validateRedirectLocation(location string) *apperr.AppError {
	if !isValidHeaderValue(location) {
		return apperr.Internal("Invalid redirect URL: failed to parse header value")
	}
	return nil
}

type queryPair struct {
	key string
	val string
}

func encodeFormPairs(pairs []queryPair) string {
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(p.key))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(p.val))
	}
	return b.String()
}

func parseQueryOrEmpty(r *http.Request) url.Values {
	if r == nil || r.URL == nil || r.URL.RawQuery == "" {
		return url.Values{}
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return url.Values{}
	}
	return q
}

type tokenResponse struct {
	IDToken     *string `json:"id_token"`
	AccessToken *string `json:"access_token"`
}

type audience struct {
	values  []string
	isMulti bool
}

func (a *audience) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("empty audience")
	}
	switch trimmed[0] {
	case '"':
		var single string
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return err
		}
		a.values = []string{single}
		a.isMulti = false
		return nil
	case '[':
		var multi []string
		if err := json.Unmarshal(trimmed, &multi); err != nil {
			return err
		}
		a.values = multi
		a.isMulti = true
		return nil
	default:
		return errors.New("invalid audience type")
	}
}

type idTokenClaims struct {
	Iss               *string   `json:"iss"`
	Sub               *string   `json:"sub"`
	Aud               *audience `json:"aud"`
	Azp               *string   `json:"azp"`
	Exp               *float64  `json:"exp"`
	Iat               *float64  `json:"iat"`
	Name              *string   `json:"name"`
	GivenName         *string   `json:"given_name"`
	FamilyName        *string   `json:"family_name"`
	PreferredUsername *string   `json:"preferred_username"`
	Email             *string   `json:"email"`
}

type userInfoClaims struct {
	Email             *string `json:"email"`
	Name              *string `json:"name"`
	GivenName         *string `json:"given_name"`
	FamilyName        *string `json:"family_name"`
	PreferredUsername *string `json:"preferred_username"`
}

type ssoProfile struct {
	profileID string
	email     string
	username  string
	fullName  string
}

type idTokenValidationKind int

const (
	idTokenValid idTokenValidationKind = iota
	idTokenMissingRequired
	idTokenFailed
)

type idTokenValidation struct {
	kind    idTokenValidationKind
	sub     string
	message string
}

// verifyCSRFStateAndPKCE validates the HMAC-signed oidc_state cookie ({state}:{pkce_verifier}:{exp})
// with expiry and constant-time state comparison, returning pkce_verifier on success.
func verifyCSRFStateAndPKCE(signer *middleware.CookieSigner, r *http.Request, providedState string, nowUnix int64) (string, bool) {
	return verifyCSRFStateAndPKCEWithRedis(context.Background(), nil, signer, r, providedState, nowUnix)
}

func verifyCSRFStateAndPKCEWithRedis(
	ctx context.Context,
	rc *redisclient.Client,
	signer *middleware.CookieSigner,
	r *http.Request,
	providedState string,
	nowUnix int64,
) (string, bool) {
	if signer == nil || r == nil || providedState == "" {
		return "", false
	}
	c, err := r.Cookie(stateCookieName)
	if err != nil {
		return "", false
	}
	// Decode percent-encoded cookie values emitted by axum-extra / Cookie::encoded() (preserving literal '+').
	decoded, err := url.PathUnescape(c.Value)
	if err != nil {
		return "", false
	}
	raw, ok := signer.Verify(decoded)
	if !ok {
		return "", false
	}
	parts := strings.SplitN(raw, ":", 3)
	if len(parts) != 3 {
		return "", false
	}
	expected, pkceVerifier, expStr := parts[0], parts[1], parts[2]
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || nowUnix > exp {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(providedState)) != 1 {
		return "", false
	}
	if pkceVerifier == "" {
		if rc == nil {
			return "", false
		}
		storedVerifier, ok := redisclient.GetDelString(ctx, rc, redisclient.KeyOIDCState(expected))
		if !ok || storedVerifier == "" {
			return "", false
		}
		return storedVerifier, true
	}
	return pkceVerifier, true
}

func parseTokenResponse(raw []byte) (tokenResponse, error) {
	trimmed := bytes.TrimSpace(raw)
	var jsonErr error
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var parsed tokenResponse
		if err := json.Unmarshal(trimmed, &parsed); err == nil {
			return parsed, nil
		} else {
			jsonErr = err
		}
	} else {
		var probe map[string]any
		jsonErr = json.Unmarshal(trimmed, &probe)
		if jsonErr == nil {
			jsonErr = errors.New("expected JSON object")
		}
	}

	var idToken *string
	var accessToken *string
	query := string(raw)
	for query != "" {
		var part string
		part, query, _ = strings.Cut(query, "&")
		if part == "" {
			continue
		}
		rawK, rawV, _ := strings.Cut(part, "=")
		k, errK := url.QueryUnescape(rawK)
		if errK != nil {
			k = rawK
		}
		v, errV := url.QueryUnescape(rawV)
		if errV != nil {
			v = rawV
		}
		if k == "id_token" && v != "" {
			cp := v
			idToken = &cp
		} else if k == "access_token" && v != "" {
			cp := v
			accessToken = &cp
		}
	}
	if idToken != nil || accessToken != nil {
		return tokenResponse{
			IDToken:     idToken,
			AccessToken: accessToken,
		}, nil
	}
	return tokenResponse{}, fmt.Errorf("Invalid token response: %w", jsonErr)
}

func decodeBase64URLIndifferent(encoded string) ([]byte, error) {
	if strings.ContainsRune(encoded, '=') {
		return base64.URLEncoding.DecodeString(encoded)
	}
	return base64.RawURLEncoding.DecodeString(encoded)
}

func decodeIDTokenClaims(idToken string) (idTokenClaims, string, bool) {
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return idTokenClaims{}, "malformed id_token", false
	}
	payloadBytes, err := decodeBase64URLIndifferent(parts[1])
	if err != nil {
		return idTokenClaims{}, "invalid base64", false
	}
	trimmed := bytes.TrimSpace(payloadBytes)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return idTokenClaims{}, "invalid claims json", false
	}
	var claims idTokenClaims
	if err := json.Unmarshal(trimmed, &claims); err != nil {
		return idTokenClaims{}, "invalid claims json", false
	}
	return claims, "", true
}

// validateIDTokenClaims validates OIDC ID token claims (iss, sub, aud/azp, exp, iat),
// tolerant of trailing '/' on iss, with zero clock skew leeway (exp <= now fails).
func validateIDTokenClaims(claims *idTokenClaims, expectedIssuer, clientID string, nowSecs float64) idTokenValidation {
	if claims.Iss == nil || *claims.Iss == "" {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing iss claim"}
	}
	if claims.Sub == nil || *claims.Sub == "" {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing sub claim"}
	}
	if claims.Aud == nil || (!claims.Aud.isMulti && (len(claims.Aud.values) == 0 || claims.Aud.values[0] == "")) {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing aud claim"}
	}
	if claims.Exp == nil || math.IsNaN(*claims.Exp) || math.IsInf(*claims.Exp, 0) || *claims.Exp == 0 {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing exp claim"}
	}
	if claims.Iat == nil || math.IsNaN(*claims.Iat) || math.IsInf(*claims.Iat, 0) || *claims.Iat == 0 {
		return idTokenValidation{kind: idTokenMissingRequired, message: "ID token missing iat claim"}
	}

	if strings.TrimRight(*claims.Iss, "/") != strings.TrimRight(expectedIssuer, "/") {
		return idTokenValidation{kind: idTokenFailed}
	}

	azp := ""
	hasAZP := false
	if claims.Azp != nil && *claims.Azp != "" {
		azp = *claims.Azp
		hasAZP = true
	}

	audValid := false
	if !claims.Aud.isMulti {
		audValid = claims.Aud.values[0] == clientID
	} else {
		containsClient := false
		for _, a := range claims.Aud.values {
			if a == clientID {
				containsClient = true
				break
			}
		}
		audValid = containsClient && (len(claims.Aud.values) <= 1 || hasAZP)
	}
	azpValid := !hasAZP || azp == clientID

	if !audValid || !azpValid || *claims.Exp <= nowSecs {
		return idTokenValidation{kind: idTokenFailed}
	}

	return idTokenValidation{kind: idTokenValid, sub: *claims.Sub}
}

func isBlankPtr(p *string) bool {
	return p == nil || strings.TrimSpace(*p) == ""
}

func trimmedPtr(p *string) (string, bool) {
	if p == nil {
		return "", false
	}
	t := strings.TrimSpace(*p)
	if t == "" {
		return "", false
	}
	return t, true
}

func sanitizeSSOUsername(raw string) string {
	trimmed := strings.TrimSpace(raw)
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteByte(byte(r + ('a' - 'A')))
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.':
			b.WriteByte(byte(r))
		}
	}
	return b.String()
}

// extractSSOProfile maps Rauthy OIDC claims (name, given_name + family_name, preferred_username, email).
func extractSSOProfile(claims *idTokenClaims, profileID string) (ssoProfile, *apperr.AppError) {
	email, ok := trimmedPtr(claims.Email)
	if !ok {
		return ssoProfile{}, apperr.Internal("ID token missing email claim")
	}

	displayName, hasDisplay := trimmedPtr(claims.Name)
	if !hasDisplay {
		given, hasGiven := trimmedPtr(claims.GivenName)
		family, hasFamily := trimmedPtr(claims.FamilyName)
		switch {
		case hasGiven && hasFamily:
			displayName = given + " " + family
			hasDisplay = true
		case hasGiven:
			displayName = given
			hasDisplay = true
		case hasFamily:
			displayName = family
			hasDisplay = true
		}
	}

	candidateUsername := ""
	if pref, hasPref := trimmedPtr(claims.PreferredUsername); hasPref &&
		!strings.ContainsRune(pref, '@') &&
		!strings.ContainsFunc(pref, unicode.IsSpace) {
		candidateUsername = sanitizeSSOUsername(pref)
	}
	if candidateUsername == "" {
		emailLocal, _, _ := strings.Cut(email, "@")
		candidateUsername = sanitizeSSOUsername(emailLocal)
	}
	if candidateUsername == "" {
		candidateUsername = "cncuser"
	}

	fullName := candidateUsername
	if hasDisplay {
		fullName = displayName
	}

	return ssoProfile{
		profileID: profileID,
		email:     email,
		username:  candidateUsername,
		fullName:  fullName,
	}, nil
}

// mergeUserinfoClaims fills missing or blank profile fields on claims from Rauthy's /oidc/userinfo response.
func mergeUserinfoClaims(claims *idTokenClaims, info userInfoClaims) {
	if isBlankPtr(claims.Email) {
		claims.Email = info.Email
	}
	if isBlankPtr(claims.Name) {
		claims.Name = info.Name
	}
	if isBlankPtr(claims.GivenName) {
		claims.GivenName = info.GivenName
	}
	if isBlankPtr(claims.FamilyName) {
		claims.FamilyName = info.FamilyName
	}
	if isBlankPtr(claims.PreferredUsername) {
		claims.PreferredUsername = info.PreferredUsername
	}
}
