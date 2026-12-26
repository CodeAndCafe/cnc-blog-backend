// Package config loads and validates runtime configuration from environment variables
// and non-overriding .env files, matching rust/app/src/units/util/config.rs.
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joho/godotenv"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

// LookupFunc resolves an environment variable value (empty string counts as unset).
type LookupFunc func(key string) (string, bool)

func envNonEmpty(key string) (string, bool) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

func loadDotenvNonOverriding() {
	// Walk upward from CWD like dotenvy::dotenv() without overriding existing process env vars.
	dir, err := os.Getwd()
	if err != nil {
		_ = godotenv.Load()
		return
	}
	for {
		candidate := filepath.Join(dir, ".env")
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			_ = godotenv.Load(candidate)
			return
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}

func trimJSWhitespace(s string) string {
	return strings.TrimFunc(s, utilrs.IsJSWhitespace)
}

// RauthyConfig holds Rauthy OIDC client settings.
type RauthyConfig struct {
	IssuerBase       string
	RawIssuer        string
	AuthorizationURL string
	TokenURL         string
	UserinfoURL      string
	LogoutURL        string
	ClientID         string
	ClientSecret     string
	CallbackURL      *string
}

func (r RauthyConfig) String() string {
	cb := "<nil>"
	if r.CallbackURL != nil {
		cb = strconv.Quote(*r.CallbackURL)
	}
	return fmt.Sprintf(
		"RauthyConfig{IssuerBase:%q RawIssuer:%q AuthorizationURL:%q TokenURL:%q UserinfoURL:%q LogoutURL:%q ClientID:%q ClientSecret:[REDACTED] CallbackURL:%s}",
		r.IssuerBase, r.RawIssuer, r.AuthorizationURL, r.TokenURL, r.UserinfoURL, r.LogoutURL, r.ClientID, cb,
	)
}

func (r RauthyConfig) GoString() string { return r.String() }

func (r RauthyConfig) LogValue() slog.Value {
	return slog.StringValue(r.String())
}

// LiveKitConfig holds LiveKit SFU video/audio calling settings.
type LiveKitConfig struct {
	URL       string
	APIKey    string
	APISecret string
}

func (l LiveKitConfig) String() string {
	return fmt.Sprintf(
		"LiveKitConfig{URL:%q APIKey:%q APISecret:[REDACTED]}",
		l.URL, l.APIKey,
	)
}

func (l LiveKitConfig) GoString() string { return l.String() }

func (l LiveKitConfig) LogValue() slog.Value {
	return slog.StringValue(l.String())
}

// NormalizeLiveKitURL validates and normalizes a ws:// or wss:// WebSocket URL with a host,
// stripping surrounding JS whitespace and trailing slashes.
func NormalizeLiveKitURL(raw string) (string, bool) {
	trimmed := strings.TrimRight(trimJSWhitespace(raw), "/")
	if !strings.HasPrefix(trimmed, "ws://") && !strings.HasPrefix(trimmed, "wss://") {
		return "", false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	if (parsed.Scheme != "ws" && parsed.Scheme != "wss") || parsed.Hostname() == "" {
		return "", false
	}
	return trimmed, true
}

// NormalizeHTTPURL validates and normalizes an http:// or https:// URL with a host,
// stripping surrounding JS whitespace and trailing slashes.
func NormalizeHTTPURL(raw string) (string, bool) {
	trimmed := strings.TrimRight(trimJSWhitespace(raw), "/")
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		return "", false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return "", false
	}
	return trimmed, true
}

// S3Config holds SeaweedFS / S3-compatible object storage configuration (path-style addressing).
type S3Config struct {
	Endpoint        string
	PublicURL       string
	Bucket          string
	ChatBucket      string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
}

func (s S3Config) String() string {
	return fmt.Sprintf(
		"S3Config{Endpoint:%q PublicURL:%q Bucket:%q ChatBucket:%q Region:%q AccessKeyID:%q SecretAccessKey:[REDACTED]}",
		s.Endpoint, s.PublicURL, s.Bucket, s.ChatBucket, s.Region, s.AccessKeyID,
	)
}

func (s S3Config) GoString() string { return s.String() }

func (s S3Config) LogValue() slog.Value {
	return slog.StringValue(s.String())
}

// ParseS3Config parses optional S3Config from lookup. Returns non-nil only when all 6 core S3_*
// variables are present and valid; S3_CHAT_BUCKET defaults to S3_BUCKET when unset or empty.
func ParseS3Config(lookup LookupFunc) *S3Config {
	trimmedNonEmpty := func(key string) (string, bool) {
		v, ok := lookup(key)
		if !ok {
			return "", false
		}
		t := trimJSWhitespace(v)
		if t == "" {
			return "", false
		}
		return t, true
	}

	rawEndpoint, ok := lookup("S3_ENDPOINT")
	if !ok {
		return nil
	}
	endpoint, ok := NormalizeHTTPURL(rawEndpoint)
	if !ok {
		return nil
	}

	rawPublicURL, ok := lookup("S3_PUBLIC_URL")
	if !ok {
		return nil
	}
	publicURL, ok := NormalizeHTTPURL(rawPublicURL)
	if !ok {
		return nil
	}

	bucket, ok := trimmedNonEmpty("S3_BUCKET")
	if !ok {
		return nil
	}
	chatBucket, ok := trimmedNonEmpty("S3_CHAT_BUCKET")
	if !ok {
		chatBucket = bucket
	}
	region, ok := trimmedNonEmpty("S3_REGION")
	if !ok {
		return nil
	}
	accessKeyID, ok := trimmedNonEmpty("S3_ACCESS_KEY_ID")
	if !ok {
		return nil
	}
	secretAccessKey, ok := trimmedNonEmpty("S3_SECRET_ACCESS_KEY")
	if !ok {
		return nil
	}

	return &S3Config{
		Endpoint:        endpoint,
		PublicURL:       publicURL,
		Bucket:          bucket,
		ChatBucket:      chatBucket,
		Region:          region,
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
	}
}

// RedisConfig holds optional Redis / Valkey connection settings.
type RedisConfig struct {
	URL string
}

// Host returns the parsed host[:port] without userinfo, or "" if unavailable.
func (r RedisConfig) Host() string {
	norm, ok := NormalizeRedisURL(r.URL)
	if !ok {
		return ""
	}
	parsed, err := url.Parse(norm)
	if err != nil {
		return ""
	}
	return parsed.Host
}

func (r RedisConfig) String() string {
	if host := r.Host(); host != "" {
		return fmt.Sprintf("RedisConfig{URL:[REDACTED] Host:%q}", host)
	}
	return "RedisConfig{URL:[REDACTED]}"
}

func (r RedisConfig) GoString() string { return r.String() }

func (r RedisConfig) LogValue() slog.Value {
	return slog.StringValue(r.String())
}

// NormalizeRedisURL validates and normalizes a redis://, rediss://, valkey://, or valkeys:// URL with a host,
// stripping surrounding JS whitespace and rewriting valkey schemes to redis for go-redis compatibility.
func NormalizeRedisURL(raw string) (string, bool) {
	trimmed := trimJSWhitespace(raw)
	if strings.HasPrefix(trimmed, "valkey://") {
		trimmed = "redis://" + strings.TrimPrefix(trimmed, "valkey://")
	} else if strings.HasPrefix(trimmed, "valkeys://") {
		trimmed = "rediss://" + strings.TrimPrefix(trimmed, "valkeys://")
	} else if !strings.HasPrefix(trimmed, "redis://") && !strings.HasPrefix(trimmed, "rediss://") {
		return "", false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	if (parsed.Scheme != "redis" && parsed.Scheme != "rediss") || parsed.Hostname() == "" {
		return "", false
	}
	return trimmed, true
}

// ParseRedisConfig parses optional RedisConfig from REDIS_URL, falling back to VALKEY_URL.
func ParseRedisConfig(lookup LookupFunc) *RedisConfig {
	if lookup == nil {
		return nil
	}
	raw, ok := lookup("REDIS_URL")
	if !ok {
		raw, ok = lookup("VALKEY_URL")
	}
	if !ok {
		return nil
	}
	norm, valid := NormalizeRedisURL(raw)
	if !valid {
		return nil
	}
	return &RedisConfig{URL: norm}
}

const (
	// DefaultResendFrom is the default verified Code & Cafe sender address.
	DefaultResendFrom = "Code & Cafe <no-reply@codeandcafe.com>"
	// DefaultResendBaseURL is the official Resend REST API base URL.
	DefaultResendBaseURL = "https://api.resend.com"
)

// ResendConfig holds optional Resend transactional email configuration.
type ResendConfig struct {
	APIKey  string
	From    string
	ReplyTo string
	BaseURL string
}

func (r ResendConfig) String() string {
	return fmt.Sprintf(
		"ResendConfig{APIKey:[REDACTED] From:%q ReplyTo:%q BaseURL:%q}",
		r.From, r.ReplyTo, r.BaseURL,
	)
}

func (r ResendConfig) GoString() string { return r.String() }

func (r ResendConfig) LogValue() slog.Value {
	return slog.StringValue(r.String())
}

// ParseResendConfig parses optional ResendConfig from RESEND_API_KEY, RESEND_FROM,
// RESEND_REPLY_TO, and optional RESEND_BASE_URL. Returns nil if RESEND_API_KEY is unset.
func ParseResendConfig(lookup LookupFunc) *ResendConfig {
	if lookup == nil {
		return nil
	}
	rawKey, ok := lookup("RESEND_API_KEY")
	if !ok {
		return nil
	}
	apiKey := trimJSWhitespace(rawKey)
	if apiKey == "" {
		return nil
	}
	from := DefaultResendFrom
	if rawFrom, ok := lookup("RESEND_FROM"); ok {
		if trimmed := trimJSWhitespace(rawFrom); trimmed != "" {
			from = trimmed
		}
	}
	replyTo := ""
	if rawReply, ok := lookup("RESEND_REPLY_TO"); ok {
		replyTo = trimJSWhitespace(rawReply)
	}
	baseURL := DefaultResendBaseURL
	if rawBase, ok := lookup("RESEND_BASE_URL"); ok {
		if norm, valid := NormalizeHTTPURL(rawBase); valid {
			baseURL = norm
		}
	}
	return &ResendConfig{
		APIKey:  apiKey,
		From:    from,
		ReplyTo: replyTo,
		BaseURL: baseURL,
	}
}

// AppConfig holds runtime application configuration.
type AppConfig struct {
	Port              uint16
	HostName          string
	DatabaseURL       string
	AccessTokenSecret string
	SessionSecret     string
	IsProduction      bool
	CorsOrigin        string
	BackendURL        *string
	AppURL            string
	ImagesDir         string
	Rauthy            *RauthyConfig
	LiveKit           *LiveKitConfig
	S3                *S3Config
	Redis             *RedisConfig
	Resend            *ResendConfig
}

func (c AppConfig) String() string {
	backendURL := "<nil>"
	if c.BackendURL != nil {
		backendURL = strconv.Quote(*c.BackendURL)
	}
	rauthyStr := "<nil>"
	if c.Rauthy != nil {
		rauthyStr = c.Rauthy.String()
	}
	livekitStr := "<nil>"
	if c.LiveKit != nil {
		livekitStr = c.LiveKit.String()
	}
	s3Str := "<nil>"
	if c.S3 != nil {
		s3Str = c.S3.String()
	}
	redisStr := "<nil>"
	if c.Redis != nil {
		redisStr = c.Redis.String()
	}
	resendStr := "<nil>"
	if c.Resend != nil {
		resendStr = c.Resend.String()
	}
	return fmt.Sprintf(
		"AppConfig{Port:%d HostName:%q DatabaseURL:[REDACTED] AccessTokenSecret:[REDACTED] SessionSecret:[REDACTED] IsProduction:%t CorsOrigin:%q BackendURL:%s AppURL:%q ImagesDir:%q Rauthy:%s LiveKit:%s S3:%s Redis:%s Resend:%s}",
		c.Port, c.HostName, c.IsProduction, c.CorsOrigin, backendURL, c.AppURL, c.ImagesDir, rauthyStr, livekitStr, s3Str, redisStr, resendStr,
	)
}

func (c AppConfig) GoString() string { return c.String() }

func (c AppConfig) LogValue() slog.Value {
	return slog.StringValue(c.String())
}

// StickerBaseURL resolves the canonical CDN base URL for shared sticker assets (no trailing '/').
func (c *AppConfig) StickerBaseURL() string {
	if c != nil && c.S3 != nil {
		return stickers.ResolveStickerBaseURL(c.S3.PublicURL)
	}
	return stickers.ResolveStickerBaseURL("")
}

// FromEnvWithLookup builds an AppConfig from an explicit environment lookup function.
func FromEnvWithLookup(lookup LookupFunc) *AppConfig {
	var port uint16 = 3001
	if rawPort, ok := lookup("PORT"); ok {
		if parsed, err := strconv.ParseUint(rawPort, 10, 16); err == nil {
			port = uint16(parsed)
		}
	}

	hostName := "0.0.0.0"
	if v, ok := lookup("HOST_NAME"); ok {
		hostName = v
	}

	databaseURL := "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog"
	if v, ok := lookup("DATABASE_URL"); ok {
		databaseURL = v
	} else if v, ok := lookup("POSTGRES_URL"); ok {
		databaseURL = v
	}

	accessTokenSecret, _ := lookup("ACCESS_TOKEN_SECRET")

	sessionSecret := "default-session-secret"
	if v, ok := lookup("SESSION_SECRET"); ok {
		sessionSecret = v
	}

	nodeEnv, _ := lookup("NODE_ENV")
	isProduction := nodeEnv == "production"

	corsOrigin := "http://localhost:3000"
	if v, ok := lookup("CORS_ORIGIN"); ok {
		corsOrigin = v
	}

	var backendURL *string
	if v, ok := lookup("BACKEND_URL"); ok {
		cp := v
		backendURL = &cp
	}

	appURL := "undefined"
	if v, ok := lookup("APP_URL"); ok {
		appURL = v
	}

	imagesDir := "src/images"
	if v, ok := lookup("IMAGES_DIR"); ok {
		imagesDir = v
	}

	var rauthy *RauthyConfig
	rawIssuerIn, hasIssuer := lookup("RAUTHY_ISSUER")
	clientID, hasClientID := lookup("RAUTHY_CLIENT_ID")
	if hasIssuer && hasClientID {
		issuerTrimmed := strings.TrimRight(trimJSWhitespace(rawIssuerIn), "/")
		clientSecret, _ := lookup("RAUTHY_CLIENT_SECRET")
		var callbackURL *string
		if cb, ok := lookup("RAUTHY_CALLBACK_URL"); ok {
			cp := cb
			callbackURL = &cp
		}
		rauthy = &RauthyConfig{
			IssuerBase:       issuerTrimmed,
			RawIssuer:        issuerTrimmed + "/",
			AuthorizationURL: issuerTrimmed + "/oidc/authorize",
			TokenURL:         issuerTrimmed + "/oidc/token",
			UserinfoURL:      issuerTrimmed + "/oidc/userinfo",
			LogoutURL:        issuerTrimmed + "/oidc/logout",
			ClientID:         clientID,
			ClientSecret:     clientSecret,
			CallbackURL:      callbackURL,
		}
	}

	var livekit *LiveKitConfig
	if rawLKURL, ok := lookup("LIVEKIT_URL"); ok {
		if normURL, validURL := NormalizeLiveKitURL(rawLKURL); validURL {
			rawKey, hasKey := lookup("LIVEKIT_API_KEY")
			rawSecret, hasSecret := lookup("LIVEKIT_API_SECRET")
			apiKey := trimJSWhitespace(rawKey)
			apiSecret := trimJSWhitespace(rawSecret)
			if hasKey && hasSecret && apiKey != "" && apiSecret != "" {
				livekit = &LiveKitConfig{
					URL:       normURL,
					APIKey:    apiKey,
					APISecret: apiSecret,
				}
			}
		}
	}

	s3Cfg := ParseS3Config(lookup)
	redisCfg := ParseRedisConfig(lookup)
	resendCfg := ParseResendConfig(lookup)

	return &AppConfig{
		Port:              port,
		HostName:          hostName,
		DatabaseURL:       databaseURL,
		AccessTokenSecret: accessTokenSecret,
		SessionSecret:     sessionSecret,
		IsProduction:      isProduction,
		CorsOrigin:        corsOrigin,
		BackendURL:        backendURL,
		AppURL:            appURL,
		ImagesDir:         imagesDir,
		Rauthy:            rauthy,
		LiveKit:           livekit,
		S3:                s3Cfg,
		Redis:             redisCfg,
		Resend:            resendCfg,
	}
}

// FromEnv loads configuration from process environment variables, falling back to non-overriding .env.
func FromEnv() *AppConfig {
	loadDotenvNonOverriding()
	return FromEnvWithLookup(envNonEmpty)
}

// FromEnvValidated loads configuration and enforces strict explicit env vars when NODE_ENV=production.
func FromEnvValidated() (*AppConfig, error) {
	loadDotenvNonOverriding()
	if err := ValidateProductionLookup(envNonEmpty); err != nil {
		return nil, err
	}
	return FromEnvWithLookup(envNonEmpty), nil
}

// ValidateProductionLookup verifies all mandatory production env vars are explicitly configured.
func ValidateProductionLookup(lookup LookupFunc) error {
	nodeEnv, _ := lookup("NODE_ENV")
	if nodeEnv != "production" {
		return nil
	}

	var missing []string
	if portRaw, ok := lookup("PORT"); !ok {
		missing = append(missing, "PORT")
	} else if _, err := strconv.ParseUint(portRaw, 10, 16); err != nil {
		missing = append(missing, "PORT")
	}
	if _, ok := lookup("HOST_NAME"); !ok {
		missing = append(missing, "HOST_NAME")
	}
	_, hasDB := lookup("DATABASE_URL")
	_, hasPG := lookup("POSTGRES_URL")
	if !hasDB && !hasPG {
		missing = append(missing, "DATABASE_URL")
	}
	for _, key := range []string{
		"ACCESS_TOKEN_SECRET",
		"SESSION_SECRET",
		"CORS_ORIGIN",
		"APP_URL",
		"BACKEND_URL",
		"IMAGES_DIR",
	} {
		if _, ok := lookup(key); !ok {
			missing = append(missing, key)
		}
	}

	rauthyKeys := []string{
		"RAUTHY_ISSUER",
		"RAUTHY_CLIENT_ID",
		"RAUTHY_CLIENT_SECRET",
		"RAUTHY_CALLBACK_URL",
	}
	hasAnyRauthy := false
	for _, key := range rauthyKeys {
		if _, ok := lookup(key); ok {
			hasAnyRauthy = true
			break
		}
	}
	if hasAnyRauthy {
		for _, key := range rauthyKeys {
			if _, ok := lookup(key); !ok {
				missing = append(missing, key)
			}
		}
	}

	livekitKeys := []string{"LIVEKIT_URL", "LIVEKIT_API_KEY", "LIVEKIT_API_SECRET"}
	hasAnyLiveKit := false
	for _, key := range livekitKeys {
		if _, ok := lookup(key); ok {
			hasAnyLiveKit = true
			break
		}
	}
	if hasAnyLiveKit {
		for _, key := range livekitKeys {
			v, ok := lookup(key)
			if !ok || trimJSWhitespace(v) == "" {
				missing = append(missing, key)
			}
		}
	}

	s3TriggerKeys := []string{
		"S3_ENDPOINT",
		"S3_PUBLIC_URL",
		"S3_BUCKET",
		"S3_CHAT_BUCKET",
		"S3_REGION",
		"S3_ACCESS_KEY_ID",
		"S3_SECRET_ACCESS_KEY",
	}
	hasAnyS3 := false
	for _, key := range s3TriggerKeys {
		if _, ok := lookup(key); ok {
			hasAnyS3 = true
			break
		}
	}
	if hasAnyS3 {
		for _, key := range []string{
			"S3_ENDPOINT",
			"S3_PUBLIC_URL",
			"S3_BUCKET",
			"S3_REGION",
			"S3_ACCESS_KEY_ID",
			"S3_SECRET_ACCESS_KEY",
		} {
			v, ok := lookup(key)
			if !ok || trimJSWhitespace(v) == "" {
				missing = append(missing, key)
			}
		}
	}

	if len(missing) > 0 {
		return fmt.Errorf(
			"NODE_ENV=production requires explicit environment variables (no hidden defaults): %s",
			strings.Join(missing, ", "),
		)
	}

	if rawLKURL, ok := lookup("LIVEKIT_URL"); ok {
		if _, valid := NormalizeLiveKitURL(rawLKURL); !valid {
			return fmt.Errorf("LIVEKIT_URL must be a valid ws:// or wss:// WebSocket URL with a host")
		}
	}
	if rawS3Endpoint, ok := lookup("S3_ENDPOINT"); ok {
		if _, valid := NormalizeHTTPURL(rawS3Endpoint); !valid {
			return fmt.Errorf("S3_ENDPOINT must be a valid http:// or https:// URL with a host")
		}
	}
	if rawS3PublicURL, ok := lookup("S3_PUBLIC_URL"); ok {
		if _, valid := NormalizeHTTPURL(rawS3PublicURL); !valid {
			return fmt.Errorf("S3_PUBLIC_URL must be a valid http:// or https:// URL with a host")
		}
	}
	if rawRedisURL, ok := lookup("REDIS_URL"); ok {
		if _, valid := NormalizeRedisURL(rawRedisURL); !valid {
			return fmt.Errorf("REDIS_URL must be a valid redis://, rediss://, valkey://, or valkeys:// URL with a host")
		}
	} else if rawValkeyURL, ok := lookup("VALKEY_URL"); ok {
		if _, valid := NormalizeRedisURL(rawValkeyURL); !valid {
			return fmt.Errorf("VALKEY_URL must be a valid redis://, rediss://, valkey://, or valkeys:// URL with a host")
		}
	}

	if rawResendBase, ok := lookup("RESEND_BASE_URL"); ok {
		if _, valid := NormalizeHTTPURL(rawResendBase); !valid {
			return fmt.Errorf("RESEND_BASE_URL must be a valid http:// or https:// URL with a host")
		}
	}

	return nil
}
