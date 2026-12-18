// Package presence implements the in-memory foreground Online Presence tracker
// matching rust/app/src/units/util/presence.rs.
package presence

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

const (
	// PresenceTTLSecs is the foreground heartbeat expiry TTL (45 seconds).
	PresenceTTLSecs = 45

	// PresenceTTL is PresenceTTLSecs as a time.Duration.
	PresenceTTL = PresenceTTLSecs * time.Second

	// PresenceSweepIntervalSecs is the background sweeper cadence (15 seconds).
	PresenceSweepIntervalSecs = 15

	// PresenceSweepInterval is PresenceSweepIntervalSecs as a time.Duration.
	PresenceSweepInterval = PresenceSweepIntervalSecs * time.Second

	// MaxSessionIDChars is the maximum length (in Unicode scalar values) of a client sessionId.
	MaxSessionIDChars = 64

	maxSessionsPerUser = 32
)

// PresenceClient is a validated foreground client kind ("web" or "mobile").
type PresenceClient string

const (
	ClientMobile PresenceClient = "mobile"
	ClientWeb    PresenceClient = "web"
)

// ParsePresenceClientOption strictly parses "web" or "mobile" (trimmed).
func ParsePresenceClientOption(raw string) (PresenceClient, bool) {
	switch strings.TrimSpace(raw) {
	case "web":
		return ClientWeb, true
	case "mobile":
		return ClientMobile, true
	default:
		return "", false
	}
}

// String returns the canonical lowercase wire string ("web" or "mobile").
func (c PresenceClient) String() string {
	return string(c)
}

// ParsePresenceClient validates a heartbeat client field ("web" | "mobile"), returning 400 otherwise.
func ParsePresenceClient(raw string) (PresenceClient, *apperr.AppError) {
	c, ok := ParsePresenceClientOption(raw)
	if !ok {
		return "", apperr.StatusMessage(http.StatusBadRequest, "client must be 'web' or 'mobile'")
	}
	return c, nil
}

// ValidateSessionID rejects control characters, trims whitespace, and enforces 1..=64 Unicode chars.
func ValidateSessionID(raw string) (string, *apperr.AppError) {
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", apperr.StatusMessage(http.StatusBadRequest, "sessionId must not contain control characters")
		}
	}
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n == 0 || n > MaxSessionIDChars {
		return "", apperr.StatusMessage(
			http.StatusBadRequest,
			fmt.Sprintf("sessionId must be between 1 and %d characters", MaxSessionIDChars),
		)
	}
	return trimmed, nil
}

type presenceSession struct {
	client        PresenceClient
	lastHeartbeat time.Time
}

// PresenceSnapshot is the effective presence state for a single user (OnlineClients is sorted & deduplicated).
type PresenceSnapshot struct {
	IsOnline      bool
	OnlineClients []string
}

// Equal reports whether two PresenceSnapshots have identical online state and client lists.
func (s PresenceSnapshot) Equal(other PresenceSnapshot) bool {
	return s.IsOnline == other.IsOnline && slices.Equal(s.OnlineClients, other.OnlineClients)
}

// PresenceTransition captures a state change produced by heartbeat, disconnect cleanup, or TTL sweep.
type PresenceTransition struct {
	UserID      uuid.UUID
	Prev        PresenceSnapshot
	Next        PresenceSnapshot
	Changed     bool
	WentOffline bool
}

func saturatingSub(now, earlier time.Time) time.Duration {
	d := now.Sub(earlier)
	if d < 0 {
		return 0
	}
	return d
}

func snapshotFromSessions(userSessions map[string]presenceSession, checkCutoff bool, now time.Time, ttl time.Duration) PresenceSnapshot {
	if len(userSessions) == 0 {
		return PresenceSnapshot{IsOnline: false, OnlineClients: []string{}}
	}
	var hasMobile, hasWeb bool
	for _, s := range userSessions {
		if checkCutoff && saturatingSub(now, s.lastHeartbeat) > ttl {
			continue
		}
		if s.client == ClientMobile {
			hasMobile = true
		} else if s.client == ClientWeb {
			hasWeb = true
		}
	}
	clients := make([]string, 0, 2)
	// Sorted lexicographically ("mobile" < "web") matching Rust BTreeSet.
	if hasMobile {
		clients = append(clients, string(ClientMobile))
	}
	if hasWeb {
		clients = append(clients, string(ClientWeb))
	}
	return PresenceSnapshot{
		IsOnline:      len(clients) > 0,
		OnlineClients: clients,
	}
}

// PresenceHub is a thread-safe store of active foreground presence sessions per user,
// backed by Valkey when attached with automatic fallback to local memory.
type PresenceHub struct {
	mu       sync.RWMutex
	sessions map[uuid.UUID]map[string]presenceSession
	ttl      time.Duration
	redis    *redisclient.Client
}

// PresenceStore aliases PresenceHub for callers referring to the store by either name.
type PresenceStore = PresenceHub

// NewPresenceHub constructs a PresenceHub with the standard 45-second TTL.
func NewPresenceHub() *PresenceHub {
	return NewPresenceHubWithTTL(PresenceTTL)
}

// NewPresenceHubWithTTL constructs a PresenceHub with an explicit TTL.
func NewPresenceHubWithTTL(ttl time.Duration) *PresenceHub {
	return &PresenceHub{
		sessions: make(map[uuid.UUID]map[string]presenceSession),
		ttl:      ttl,
	}
}

// Heartbeat records a foreground heartbeat (active=true) or immediate session removal (active=false).
func (h *PresenceHub) Heartbeat(userID uuid.UUID, sessionID string, client PresenceClient, active bool) PresenceTransition {
	return h.HeartbeatAt(userID, sessionID, client, active, time.Now())
}

// HeartbeatAt is the deterministic variant of Heartbeat using caller-supplied now.
func (h *PresenceHub) HeartbeatAt(userID uuid.UUID, sessionID string, client PresenceClient, active bool, now time.Time) PresenceTransition {
	if rc := h.getRedis(); rc != nil {
		if tr, ok := h.redisHeartbeatAt(rc, userID, sessionID, client, active, now); ok {
			return tr
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.sessions == nil {
		h.sessions = make(map[uuid.UUID]map[string]presenceSession)
	}

	prev := snapshotFromSessions(h.sessions[userID], false, time.Time{}, 0)

	if active {
		userSessions := h.sessions[userID]
		if userSessions == nil {
			userSessions = make(map[string]presenceSession)
			h.sessions[userID] = userSessions
		}
		for sid, s := range userSessions {
			if saturatingSub(now, s.lastHeartbeat) > h.ttl {
				delete(userSessions, sid)
			}
		}
		if _, exists := userSessions[sessionID]; !exists && len(userSessions) >= maxSessionsPerUser {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for sid, s := range userSessions {
				if first || s.lastHeartbeat.Before(oldestTime) {
					oldestKey = sid
					oldestTime = s.lastHeartbeat
					first = false
				}
			}
			if !first {
				delete(userSessions, oldestKey)
			}
		}
		userSessions[sessionID] = presenceSession{
			client:        client,
			lastHeartbeat: now,
		}
	} else if userSessions, ok := h.sessions[userID]; ok {
		for sid, s := range userSessions {
			if saturatingSub(now, s.lastHeartbeat) > h.ttl {
				delete(userSessions, sid)
			}
		}
		delete(userSessions, sessionID)
		if len(userSessions) == 0 {
			delete(h.sessions, userID)
		}
	}

	next := snapshotFromSessions(h.sessions[userID], false, time.Time{}, 0)
	return PresenceTransition{
		UserID:      userID,
		Prev:        prev,
		Next:        next,
		Changed:     !prev.Equal(next),
		WentOffline: prev.IsOnline && !next.IsOnline,
	}
}

// RemoveSession removes a specific sessionID (e.g., when a foreground SSE stream drops).
func (h *PresenceHub) RemoveSession(userID uuid.UUID, sessionID string) PresenceTransition {
	return h.RemoveSessionAt(userID, sessionID, time.Now())
}

// RemoveSessionAt is the deterministic variant of RemoveSession using caller-supplied now.
func (h *PresenceHub) RemoveSessionAt(userID uuid.UUID, sessionID string, now time.Time) PresenceTransition {
	if rc := h.getRedis(); rc != nil {
		if tr, ok := h.redisHeartbeatAt(rc, userID, sessionID, ClientWeb, false, now); ok {
			return tr
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	prev := snapshotFromSessions(h.sessions[userID], false, time.Time{}, 0)

	if userSessions, ok := h.sessions[userID]; ok {
		for sid, s := range userSessions {
			if saturatingSub(now, s.lastHeartbeat) > h.ttl {
				delete(userSessions, sid)
			}
		}
		delete(userSessions, sessionID)
		if len(userSessions) == 0 {
			delete(h.sessions, userID)
		}
	}

	next := snapshotFromSessions(h.sessions[userID], false, time.Time{}, 0)
	return PresenceTransition{
		UserID:      userID,
		Prev:        prev,
		Next:        next,
		Changed:     !prev.Equal(next),
		WentOffline: prev.IsOnline && !next.IsOnline,
	}
}

// Snapshot reads the current effective presence state for userID (filtering expired sessions on read).
func (h *PresenceHub) Snapshot(userID uuid.UUID) PresenceSnapshot {
	return h.SnapshotAt(userID, time.Now())
}

// SnapshotAt is the deterministic variant of Snapshot using caller-supplied now.
func (h *PresenceHub) SnapshotAt(userID uuid.UUID, now time.Time) PresenceSnapshot {
	if rc := h.getRedis(); rc != nil {
		if snap, ok := h.redisSnapshotAt(rc, userID, now); ok {
			return snap
		}
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	return snapshotFromSessions(h.sessions[userID], true, now, h.ttl)
}

// Snapshots reads current effective presence snapshots for userIDs in a single batch when backed by Redis.
func (h *PresenceHub) Snapshots(userIDs []uuid.UUID) map[uuid.UUID]PresenceSnapshot {
	return h.SnapshotsAt(userIDs, time.Now())
}

// SnapshotsAt is the deterministic variant of Snapshots using caller-supplied now.
func (h *PresenceHub) SnapshotsAt(userIDs []uuid.UUID, now time.Time) map[uuid.UUID]PresenceSnapshot {
	out := make(map[uuid.UUID]PresenceSnapshot, len(userIDs))
	if h == nil || len(userIDs) == 0 {
		return out
	}

	seen := make(map[uuid.UUID]struct{}, len(userIDs))
	uniqueIDs := make([]uuid.UUID, 0, len(userIDs))
	for _, uid := range userIDs {
		if uid == uuid.Nil {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		uniqueIDs = append(uniqueIDs, uid)
	}
	if len(uniqueIDs) == 0 {
		return out
	}

	if rc := h.getRedis(); rc != nil {
		if res, ok := h.redisSnapshotsAt(rc, uniqueIDs, now); ok {
			return res
		}
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, uid := range uniqueIDs {
		out[uid] = snapshotFromSessions(h.sessions[uid], true, now, h.ttl)
	}
	return out
}

// SweepExpired expires all sessions older than ttl and returns every user whose presence changed.
func (h *PresenceHub) SweepExpired() []PresenceTransition {
	return h.SweepExpiredAt(time.Now())
}

// SweepExpiredAt is the deterministic variant of SweepExpired using caller-supplied now.
func (h *PresenceHub) SweepExpiredAt(now time.Time) []PresenceTransition {
	if rc := h.getRedis(); rc != nil {
		if transitions, ok := h.redisSweepExpiredAt(rc, now); ok {
			return transitions
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	var transitions []PresenceTransition
	var emptyUsers []uuid.UUID

	for userID, userSessions := range h.sessions {
		prev := snapshotFromSessions(userSessions, false, time.Time{}, 0)
		beforeLen := len(userSessions)
		for sid, s := range userSessions {
			if saturatingSub(now, s.lastHeartbeat) > h.ttl {
				delete(userSessions, sid)
			}
		}
		if len(userSessions) == 0 {
			emptyUsers = append(emptyUsers, userID)
		}
		if len(userSessions) != beforeLen {
			next := snapshotFromSessions(userSessions, false, time.Time{}, 0)
			if !prev.Equal(next) {
				transitions = append(transitions, PresenceTransition{
					UserID:      userID,
					Prev:        prev,
					Next:        next,
					Changed:     true,
					WentOffline: prev.IsOnline && !next.IsOnline,
				})
			}
		}
	}

	for _, uid := range emptyUsers {
		delete(h.sessions, uid)
	}

	return transitions
}

// WithSnapshotReader provides a callback to hydrate any user/participant slice cleanly
// without introducing a package import cycle between presence and models.
func (h *PresenceHub) WithSnapshotReader(fn func(lookup func(uuid.UUID) PresenceSnapshot, nowISO string)) {
	now := time.Now()
	nowISO := utilrs.FormatJSISO(now)
	if h.getRedis() != nil {
		memo := make(map[uuid.UUID]PresenceSnapshot)
		fn(func(userID uuid.UUID) PresenceSnapshot {
			if snap, ok := memo[userID]; ok {
				return snap
			}
			snap := h.SnapshotAt(userID, now)
			memo[userID] = snap
			return snap
		}, nowISO)
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	fn(func(userID uuid.UUID) PresenceSnapshot {
		return snapshotFromSessions(h.sessions[userID], true, now, h.ttl)
	}, nowISO)
}

// StartSweeper launches a background goroutine calling onTransitions every PresenceSweepInterval
// until stopCh is closed.
func (h *PresenceHub) StartSweeper(stopCh <-chan struct{}, onTransitions func([]PresenceTransition)) {
	ticker := time.NewTicker(PresenceSweepInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				if transitions := h.SweepExpired(); len(transitions) > 0 && onTransitions != nil {
					onTransitions(transitions)
				}
			}
		}
	}()
}
