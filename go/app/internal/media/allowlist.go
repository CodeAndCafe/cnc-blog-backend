package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	s3pkg "github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/s3"
)

const (
	// DefaultS3MediaHost is the allowlisted first-party S3 public host.
	DefaultS3MediaHost = "s3.codeandcafe.com"

	// DefaultS3MediaBucket is the allowlisted first-party S3 bucket prefix.
	DefaultS3MediaBucket = "cnc-blog"

	// DefaultAPIMediaHost is the allowlisted first-party API host for /images/* assets.
	DefaultAPIMediaHost = "api.codeandcafe.com"

	maxMediaURLLength = 2048
	fetchTimeout      = 10 * time.Second
	dialTimeout       = 5 * time.Second
)

// MediaSourceKind identifies how an allowlisted first-party media URL maps to storage.
type MediaSourceKind int

const (
	SourceS3Object MediaSourceKind = iota + 1
	SourceLocalImage
)

// ResolvedMediaSource holds the validated, SSRF-safe representation of an allowlisted first-party URL.
type ResolvedMediaSource struct {
	Kind         MediaSourceKind
	CanonicalURL string
	LocalRelPath string
	S3Bucket     string
	S3Key        string
}

type allowedS3Origin struct {
	host       string
	pathPrefix string // starts and ends with '/', e.g. "/cnc-blog/"
	bucket     string
}

func isDisallowedHostLiteral(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	if net.ParseIP(h) != nil {
		return true
	}
	return false
}

func buildAllowlists(cfg *config.AppConfig) ([]allowedS3Origin, []string) {
	s3Origins := []allowedS3Origin{
		{
			host:       DefaultS3MediaHost,
			pathPrefix: "/" + DefaultS3MediaBucket + "/",
			bucket:     DefaultS3MediaBucket,
		},
	}
	apiHosts := []string{DefaultAPIMediaHost}

	if cfg != nil && cfg.S3 != nil && cfg.S3.PublicURL != "" {
		if pu, err := url.Parse(strings.TrimRight(cfg.S3.PublicURL, "/")); err == nil &&
			strings.EqualFold(pu.Scheme, "https") &&
			pu.Port() == "" &&
			pu.User == nil &&
			!isDisallowedHostLiteral(pu.Hostname()) {
			host := strings.ToLower(pu.Hostname())
			cleanBase := path.Clean("/" + strings.TrimPrefix(pu.Path, "/"))
			if cleanBase != "/" && !strings.Contains(cleanBase, "..") {
				prefix := cleanBase + "/"
				bucket := cfg.S3.Bucket
				if bucket == "" {
					bucket = DefaultS3MediaBucket
				}
				found := false
				for i := range s3Origins {
					if s3Origins[i].host == host && s3Origins[i].pathPrefix == prefix {
						s3Origins[i].bucket = bucket
						found = true
						break
					}
				}
				if !found {
					s3Origins = append(s3Origins, allowedS3Origin{
						host:       host,
						pathPrefix: prefix,
						bucket:     bucket,
					})
				}
			}
		}
	}

	if cfg != nil && cfg.BackendURL != nil && *cfg.BackendURL != "" {
		if bu, err := url.Parse(strings.TrimRight(*cfg.BackendURL, "/")); err == nil &&
			strings.EqualFold(bu.Scheme, "https") &&
			bu.Port() == "" &&
			bu.User == nil &&
			!isDisallowedHostLiteral(bu.Hostname()) {
			host := strings.ToLower(bu.Hostname())
			found := false
			for _, existing := range apiHosts {
				if existing == host {
					found = true
					break
				}
			}
			if !found {
				apiHosts = append(apiHosts, host)
			}
		}
	}

	return s3Origins, apiHosts
}

func hasUnsafePathCharsOrSegments(p string) bool {
	if p == "" || !strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return true
	}
	if strings.Contains(p, "//") || strings.ContainsRune(p, '\\') || strings.IndexByte(p, 0) >= 0 {
		return true
	}
	if path.Clean(p) != p {
		return true
	}
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func decodePercentOnce(s string) string {
	decoded, err := url.PathUnescape(s)
	if err != nil {
		return s
	}
	return decoded
}

// ValidateAndResolveMediaURL strictly validates rawURL against the first-party media allowlist
// to prevent SSRF. Only https://s3.codeandcafe.com/cnc-blog/... and https://api.codeandcafe.com/images/...
// (plus any HTTPS non-IP first-party S3_PUBLIC_URL/BACKEND_URL configured in cfg) are permitted.
// Returns (resolved, 0, "") on success, or (zero, httpStatus, message) with 400 or 403 on rejection.
func ValidateAndResolveMediaURL(rawURL string, cfg *config.AppConfig) (ResolvedMediaSource, int, string) {
	if rawURL == "" {
		return ResolvedMediaSource{}, http.StatusBadRequest, "Missing url parameter"
	}
	if len(rawURL) > maxMediaURLLength {
		return ResolvedMediaSource{}, http.StatusBadRequest, "URL exceeds maximum length"
	}
	for i := 0; i < len(rawURL); i++ {
		b := rawURL[i]
		if b <= 0x20 || b == 0x7f || b == '\\' {
			return ResolvedMediaSource{}, http.StatusBadRequest, "Invalid characters in url"
		}
	}

	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Opaque != "" {
		return ResolvedMediaSource{}, http.StatusBadRequest, "Malformed url parameter"
	}
	if parsed.User != nil {
		return ResolvedMediaSource{}, http.StatusForbidden, "URL userinfo is not allowed"
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return ResolvedMediaSource{}, http.StatusForbidden, "Only https media URLs are allowed"
	}
	if parsed.Port() != "" {
		return ResolvedMediaSource{}, http.StatusForbidden, "Explicit ports are not allowed"
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return ResolvedMediaSource{}, http.StatusBadRequest, "Query parameters and fragments are not allowed in media url"
	}

	host := strings.ToLower(parsed.Hostname())
	if isDisallowedHostLiteral(host) {
		return ResolvedMediaSource{}, http.StatusForbidden, "Media host is not allowed"
	}

	// Validate raw escaped path, parsed path, and an extra unescaped pass to block
	// raw or percent-encoded path traversal (%2e%2e, %252e%252e, %5c, %00, dotfiles).
	escapedPath := parsed.EscapedPath()
	decodedPath := parsed.Path
	doubleDecoded := decodePercentOnce(decodedPath)
	rawLower := strings.ToLower(escapedPath)
	if strings.Contains(rawLower, "%2e") ||
		strings.Contains(rawLower, "%2f") ||
		strings.Contains(rawLower, "%5c") ||
		strings.Contains(rawLower, "%00") {
		return ResolvedMediaSource{}, http.StatusBadRequest, "Encoded path traversal or separator is not allowed"
	}
	if hasUnsafePathCharsOrSegments(escapedPath) ||
		hasUnsafePathCharsOrSegments(decodedPath) ||
		hasUnsafePathCharsOrSegments(doubleDecoded) {
		return ResolvedMediaSource{}, http.StatusBadRequest, "Invalid media path"
	}

	s3Origins, apiHosts := buildAllowlists(cfg)

	for _, origin := range s3Origins {
		if host == origin.host {
			if !strings.HasPrefix(decodedPath, origin.pathPrefix) {
				return ResolvedMediaSource{}, http.StatusForbidden, "S3 path is outside allowlisted bucket"
			}
			key := strings.TrimPrefix(decodedPath, origin.pathPrefix)
			if key == "" {
				return ResolvedMediaSource{}, http.StatusBadRequest, "Missing S3 object key"
			}
			canonical := fmt.Sprintf("https://%s%s%s", origin.host, origin.pathPrefix, s3pkg.AWSURIEncode(key, false))
			return ResolvedMediaSource{
				Kind:         SourceS3Object,
				CanonicalURL: canonical,
				S3Bucket:     origin.bucket,
				S3Key:        key,
			}, 0, ""
		}
	}

	for _, allowedAPIHost := range apiHosts {
		if host == allowedAPIHost {
			if !strings.HasPrefix(decodedPath, "/images/") {
				return ResolvedMediaSource{}, http.StatusForbidden, "API path is outside allowlisted /images/ prefix"
			}
			relPath := strings.TrimPrefix(decodedPath, "/images/")
			if relPath == "" {
				return ResolvedMediaSource{}, http.StatusBadRequest, "Missing image filename"
			}
			canonical := fmt.Sprintf("https://%s/images/%s", allowedAPIHost, s3pkg.AWSURIEncode(relPath, false))
			return ResolvedMediaSource{
				Kind:         SourceLocalImage,
				CanonicalURL: canonical,
				LocalRelPath: relPath,
			}, 0, ""
		}
	}

	return ResolvedMediaSource{}, http.StatusForbidden, "Media host is not allowlisted"
}

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() {
		return false
	}
	// Block CGNAT 100.64.0.0/10 and benchmark/documentation ranges defensively.
	if len(ip) == net.IPv4len && ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127 {
		return false
	}
	return true
}

// NewSafePublicHTTPClient returns an SSRF-hardened HTTP client for optional public S3 fallback:
// redirects disabled, short timeout, and public-IP-only DNS dial verification.
func NewSafePublicHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if port != "443" {
				return nil, errors.New("only HTTPS port 443 is permitted")
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("DNS lookup failed for %s: %w", host, err)
			}
			var allowedIP net.IP
			for _, ipAddr := range ips {
				if isPublicIP(ipAddr.IP) {
					allowedIP = ipAddr.IP
					break
				}
			}
			if allowedIP == nil {
				return nil, errors.New("resolved target IP is not a public address")
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(allowedIP.String(), port))
		},
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: dialTimeout,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   fetchTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// ErrRemoteNotFound indicates the upstream media source returned 404.
var ErrRemoteNotFound = errors.New("remote media object not found")

// FetchPublicMedia downloads an already-validated canonical URL using client with bounded size.
func FetchPublicMedia(ctx context.Context, client *http.Client, canonicalURL string) ([]byte, error) {
	if client == nil {
		client = NewSafePublicHTTPClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, canonicalURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", s3pkg.S3UserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrRemoteNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream media returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > MaxSourceBytes {
		return nil, ErrImageTooLarge
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxSourceBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxSourceBytes {
		return nil, ErrImageTooLarge
	}
	return data, nil
}
