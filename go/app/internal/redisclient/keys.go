package redisclient

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// TTLPosts caps cached public post feeds and detail responses at strictly 1 week.
	TTLPosts = 7 * 24 * time.Hour

	// TTLCategories caps cached category autocomplete queries.
	TTLCategories = 24 * time.Hour

	// TTLCV caps public CV caches at 24 hours so Valkey volatile-lru can evict entries safely under memory pressure.
	TTLCV = 24 * time.Hour

	// TTLUserProfile caches user profile / avatar metadata briefly across posts, profile, and chat.
	TTLUserProfile = 10 * time.Minute

	// TTLChatPeers caches conversation peer IDs used on foreground presence broadcasts.
	TTLChatPeers = 2 * time.Minute

	// TTLUnread caches per-user chat and notification unread counters between mutations.
	TTLUnread = 60 * time.Second

	// TTLLiveKitEvent deduplicates retried LiveKit webhook events.
	TTLLiveKitEvent = 10 * time.Minute

	// TTLOIDCState bounds short-lived server-side PKCE verification entries.
	TTLOIDCState = 10 * time.Minute

	// TTLMobileRelease caps the cached Android release manifest (matches S3 max-age=300).
	TTLMobileRelease = 5 * time.Minute

	// TTLMediaVariant caps cached resized/optimized image variants at 7 days.
	TTLMediaVariant = 7 * 24 * time.Hour

	// TTLPostComments caps cached public post comment threads (well under 7-day post policy).
	TTLPostComments = 10 * time.Minute

	// DefaultOpTimeout bounds short cache, lock, and rate-limit Redis operations.
	DefaultOpTimeout = 1 * time.Second

	// CacheReadOpTimeout bounds non-critical hot-path cache reads so Valkey slowness fails fast.
	CacheReadOpTimeout = 250 * time.Millisecond

	// KeyPostsVersion tracks post list and category cache epoch (no TTL so volatile-lru never evicts it).
	KeyPostsVersion = "cnc:v1:posts:ver"

	// KeyPostDetailVersion tracks post detail cache epoch (bumped only on global author profile syncs).
	KeyPostDetailVersion = "cnc:v1:posts:detail:ver"

	// KeyCommentsVersion tracks global comment cache epoch (bumped on author profile syncs).
	KeyCommentsVersion = "cnc:v1:comments:ver"

	// KeyCVIndex caches GET /api/cv indefinitely until any public CV changes.
	KeyCVIndex = "cnc:v1:cv:idx"

	// KeyMobileReleaseAndroid caches GET /api/mobile-app/release JSON fetched from S3.
	KeyMobileReleaseAndroid = "cnc:v1:mobile:release:android"

	// KeyPresenceActive indexes users currently holding foreground presence sessions.
	KeyPresenceActive = "cnc:v1:presence:active"

	// KeyCallsActiveHint marks recent live-call activity across instances so idle call reapers skip PG scans.
	KeyCallsActiveHint = "cnc:v1:calls:active"

	// KeyJWTRevokedPrefix is the key prefix for revoked JWT jti entries.
	KeyJWTRevokedPrefix = "cnc:v1:jwt:revoked:"

	// TTLCallsActiveHint bounds the cross-instance active-call hint key.
	TTLCallsActiveHint = 10 * time.Minute

	// TTLMinigameLeaderboard caps cached public minigame leaderboard query pages.
	TTLMinigameLeaderboard = 60 * time.Second

	// KeyMinigameLeaderboardVersion tracks Monopoly leaderboard cache epoch.
	KeyMinigameLeaderboardVersion = "cnc:v1:minigame:lb:ver"

	// KeyMinigameGunnyLeaderboardVersion tracks Gunny II leaderboard cache epoch.
	KeyMinigameGunnyLeaderboardVersion = "cnc:v1:minigame:gunny:lb:ver"

	// KeyMinigameUnoLeaderboardVersion tracks UNO Studio-HD leaderboard cache epoch.
	KeyMinigameUnoLeaderboardVersion = "cnc:v1:minigame:uno:lb:ver"

	// KeyMinigameKittensLeaderboardVersion tracks Exploding Kittens Studio-HD leaderboard cache epoch.
	KeyMinigameKittensLeaderboardVersion = "cnc:v1:minigame:kittens:lb:ver"
)

// CachedUserProfile stores non-sensitive user profile and avatar fields in Valkey (never password hashes).
type CachedUserProfile struct {
	ID             uuid.UUID `json:"id"`
	Username       string    `json:"username"`
	Email          string    `json:"email"`
	FullName       string    `json:"fullName"`
	AvatarImageURL string    `json:"avatarImageUrl"`
	EmailVerified  *bool     `json:"emailVerified,omitempty"`
}

func hashSegment(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// KeyPostsList builds the versioned cache key for GET /api/posts queries.
func KeyPostsList(ver uint64, rawQuery string) string {
	return fmt.Sprintf("cnc:v1:posts:v%d:list:%s", ver, hashSegment(rawQuery))
}

// KeyPostDetail builds the versioned cache key for GET /api/posts/{slug}.
func KeyPostDetail(ver uint64, slug string) string {
	return fmt.Sprintf("cnc:v1:posts:v%d:slug:%s", ver, hashSegment(strings.TrimSpace(slug)))
}

// KeyCategories builds the versioned cache key for GET /api/categories/{slug}.
func KeyCategories(ver uint64, pattern string) string {
	return fmt.Sprintf("cnc:v1:cats:v%d:%s", ver, hashSegment(pattern))
}

// KeyPostComments builds the versioned cache key for GET /api/posts/{slug}/comments.
func KeyPostComments(ver uint64, postRef string) string {
	return fmt.Sprintf("cnc:v1:comments:v%d:%s", ver, hashSegment(strings.TrimSpace(postRef)))
}

// KeyCVDetail builds the fixed cache key for public GET /api/cv/{username} without incrementing version keys.
func KeyCVDetail(username string, includePosts bool) string {
	p := 0
	if includePosts {
		p = 1
	}
	norm := strings.ToLower(strings.TrimSpace(username))
	return fmt.Sprintf("cnc:v1:cv:u:%s:p%d", hashSegment(norm), p)
}

// KeyUserProfile builds the cache key for user profile / avatar metadata.
func KeyUserProfile(userID uuid.UUID) string {
	return "cnc:v1:user:" + userID.String()
}

// KeyChatPeers builds the cache key for a user's conversation peer IDs.
func KeyChatPeers(userID uuid.UUID) string {
	return "cnc:v1:chat:peers:" + userID.String()
}

// KeyChatUnread builds the cache key for a user's total unread chat count.
func KeyChatUnread(userID uuid.UUID) string {
	return "cnc:v1:chat:unread:" + userID.String()
}

// KeyNotifUnread builds the cache key for a user's unread notification count.
func KeyNotifUnread(userID uuid.UUID) string {
	return "cnc:v1:notif:unread:" + userID.String()
}

// KeyRateLimit builds a sliding-window rate-limit key for a route and subject.
func KeyRateLimit(route, subject string) string {
	return "cnc:v1:rl:" + route + ":" + hashSegment(subject)
}

// KeyStickerRateLimit builds the per-(userID, conversationID) sticker rate-limit key.
func KeyStickerRateLimit(userID, convID string) string {
	return "cnc:v1:rl:sticker:" + userID + ":" + convID
}

// KeyPresenceUser builds the per-user foreground presence hash key.
func KeyPresenceUser(userID uuid.UUID) string {
	return "cnc:v1:presence:u:" + userID.String()
}

// KeyLock builds a distributed lock key for background sweepers.
func KeyLock(name string) string {
	return "cnc:v1:lock:" + name
}

// KeyLiveKitEvent builds the idempotency key for processed LiveKit webhook events.
func KeyLiveKitEvent(eventID string) string {
	return "cnc:v1:lk:evt:" + hashSegment(eventID)
}

// KeyJWTRevoked builds the revocation key for a logged-out JWT jti.
func KeyJWTRevoked(jti string) string {
	return KeyJWTRevokedPrefix + jti
}

// KeyOIDCState builds the short-lived server-side PKCE state key.
func KeyOIDCState(csrfState string) string {
	return "cnc:v1:oidc:state:" + csrfState
}

// KeyMediaVariant builds the cache key for a transformed media image variant.
func KeyMediaVariant(variantID string) string {
	return "cnc:v1:media:img:" + hashSegment(variantID)
}

// KeyMinigameLeaderboard builds the versioned cache key for Monopoly leaderboard queries.
func KeyMinigameLeaderboard(ver uint64, querySignature string) string {
	return fmt.Sprintf("cnc:v1:minigame:lb:v%d:%s", ver, hashSegment(querySignature))
}

// KeyMinigameGunnyLeaderboard builds the versioned cache key for Gunny II leaderboard queries.
func KeyMinigameGunnyLeaderboard(ver uint64, querySignature string) string {
	return fmt.Sprintf("cnc:v1:minigame:gunny:lb:v%d:%s", ver, hashSegment(querySignature))
}

// KeyMinigameUnoLeaderboard builds the versioned cache key for UNO Studio-HD leaderboard queries.
func KeyMinigameUnoLeaderboard(ver uint64, querySignature string) string {
	return fmt.Sprintf("cnc:v1:minigame:uno:lb:v%d:%s", ver, hashSegment(querySignature))
}

// KeyMinigameKittensLeaderboard builds the versioned cache key for Exploding Kittens Studio-HD leaderboard queries.
func KeyMinigameKittensLeaderboard(ver uint64, querySignature string) string {
	return fmt.Sprintf("cnc:v1:minigame:kittens:lb:v%d:%s", ver, hashSegment(querySignature))
}
