// Package realtime implements the thread-safe in-process broadcast hub powering
// SSE streams for post comments, per-user notifications, chat, and presence updates.
package realtime

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

const (
	// StreamChannelCapacity is the ring-buffer capacity per subscriber channel.
	// Partitioned per-user/per-post delivery ensures subscribers only receive their own events,
	// keeping 1,000 concurrent SSE connections well below 25 MiB heap.
	StreamChannelCapacity = 48

	// SSEResyncEvent is the SSE event name emitted when a slow subscriber lags and should resync via REST.
	SSEResyncEvent = "resync"

	// SSEResyncData is the SSE data payload emitted for SSEResyncEvent.
	SSEResyncData = `{"resync":true}`
)

// CommentStreamEvent is the broadcast payload sent over GET /api/posts/{slug}/comments/stream (event: comment).
// Comment holds the model DTO (serialized directly by encoding/json) to keep internal/realtime cycle-free.
type CommentStreamEvent struct {
	Kind        string      `json:"kind"`
	PostID      uuid.UUID   `json:"postId"`
	PostSlug    string      `json:"postSlug"`
	CommentID   uuid.UUID   `json:"commentId"`
	ParentID    *uuid.UUID  `json:"parentId"`
	Comment     any         `json:"comment,omitempty"`
	DeletedIDs  []uuid.UUID `json:"deletedIds,omitempty"`
	LikeCount   *int        `json:"likeCount,omitempty"`
	ActorUserID uuid.UUID   `json:"actorUserId"`
}

// NotificationStreamEvent is the broadcast payload sent over GET /api/notifications/stream (event: notification).
type NotificationStreamEvent struct {
	RecipientUserID uuid.UUID  `json:"-"`
	Kind            string     `json:"kind"`
	UnreadCount     uint64     `json:"unreadCount"`
	Notification    any        `json:"notification,omitempty"`
	NotificationID  *uuid.UUID `json:"notificationId,omitempty"`
}

// ChatStreamEvent is the broadcast payload sent over GET /api/chat/stream (event: chat).
type ChatStreamEvent struct {
	RecipientUserID uuid.UUID  `json:"-"`
	Kind            string     `json:"kind"`
	TotalUnread     uint64     `json:"totalUnread"`
	Conversation    any        `json:"conversation,omitempty"`
	Message         any        `json:"message,omitempty"`
	ConversationID  *uuid.UUID `json:"conversationId,omitempty"`
	ReaderUserID    *uuid.UUID `json:"readerUserId,omitempty"`
	LastReadAt      *string    `json:"lastReadAt,omitempty"`
	Call            any        `json:"call,omitempty"`
	MessageID       *uuid.UUID `json:"messageId,omitempty"`
	ActorUserID     *uuid.UUID `json:"actorUserId,omitempty"`
	Emoji           *string    `json:"emoji,omitempty"`
	Reacted         *bool      `json:"reacted,omitempty"`
	Reactions       any        `json:"reactions,omitempty"`
}

// PresenceStreamEvent is the broadcast payload sent over GET /api/chat/stream / /api/chat/events (event: presence_updated).
type PresenceStreamEvent struct {
	RecipientUserID uuid.UUID `json:"-"`
	Kind            string    `json:"kind"`
	UserID          uuid.UUID `json:"userId"`
	IsOnline        bool      `json:"isOnline"`
	OnlineClients   []string  `json:"onlineClients"`
	LastSeenAt      *string   `json:"lastSeenAt"`
}

// CacheInvalidationEvent notifies peer API instances to evict stale in-process L1 cache entries.
type CacheInvalidationEvent struct {
	Scope string   `json:"scope"`
	Keys  []string `json:"keys,omitempty"`
}

// JWTRevocationEvent notifies peer API instances of a newly revoked JWT jti and its expiration timestamp.
type JWTRevocationEvent struct {
	Jti     string `json:"jti"`
	ExpUnix int64  `json:"expUnix"`
}

// MinigameRoomEvent is the broadcast payload sent over GET /api/minigames/monopoly/rooms/{id}/stream.
type MinigameRoomEvent struct {
	RoomID  uuid.UUID `json:"roomId"`
	Kind    string    `json:"kind"`
	Version int64     `json:"version"`
	Room    any       `json:"room,omitempty"`
}

// Subscription delivers broadcast events for a single subscriber and signals lag if
// more than StreamChannelCapacity events are published before the subscriber drains them.
type Subscription[T any] struct {
	mu       sync.Mutex
	events   chan T
	lagged   atomic.Uint64
	notify   chan struct{}
	closed   bool
	onClose  func()
	capacity int
}

// Events returns the buffered event channel. Call TakeLagged after receiving or waking on Notify.
func (s *Subscription[T]) Events() <-chan T {
	return s.events
}

// Notify returns a channel signaled whenever an event is enqueued or a lag occurs.
func (s *Subscription[T]) Notify() <-chan struct{} {
	return s.notify
}

// TakeLagged atomically clears and returns the count of dropped events since the previous check.
func (s *Subscription[T]) TakeLagged() uint64 {
	return s.lagged.Swap(0)
}

// TryRecv attempts a non-blocking receive, reporting (event, laggedCount, ok).
// If laggedCount > 0, the caller should emit SSEResyncEvent (matching tokio broadcast::RecvError::Lagged).
func (s *Subscription[T]) TryRecv() (T, uint64, bool) {
	if skipped := s.lagged.Swap(0); skipped > 0 {
		var zero T
		return zero, skipped, false
	}
	select {
	case ev := <-s.events:
		return ev, 0, true
	default:
		var zero T
		return zero, 0, false
	}
}

// Close unsubscribes from the hub and releases resources. Safe to call multiple times.
func (s *Subscription[T]) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	cb := s.onClose
	s.onClose = nil
	s.mu.Unlock()

	if cb != nil {
		cb()
	}
}

func (s *Subscription[T]) push(ev T) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.events <- ev:
	default:
		// Buffer full: evict oldest item and mark subscriber as lagged.
		select {
		case <-s.events:
		default:
		}
		s.events <- ev
		s.lagged.Add(1)
	}
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

type topic[T any] struct {
	mu         sync.RWMutex
	nextID     uint64
	global     map[uint64]*Subscription[T]
	byKey      map[uuid.UUID]map[uint64]*Subscription[T]
	totalCount atomic.Int64
	capacity   int
}

func newTopic[T any](capacity int) *topic[T] {
	return &topic[T]{
		global:   make(map[uint64]*Subscription[T]),
		byKey:    make(map[uuid.UUID]map[uint64]*Subscription[T]),
		capacity: capacity,
	}
}

func (t *topic[T]) subscribeGlobal() *Subscription[T] {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextID++
	id := t.nextID
	sub := &Subscription[T]{
		events:   make(chan T, t.capacity),
		notify:   make(chan struct{}, 1),
		capacity: t.capacity,
	}
	sub.onClose = func() {
		t.mu.Lock()
		if _, exists := t.global[id]; exists {
			delete(t.global, id)
			t.totalCount.Add(-1)
		}
		t.mu.Unlock()
	}
	t.global[id] = sub
	t.totalCount.Add(1)
	return sub
}

func (t *topic[T]) subscribeKey(key uuid.UUID) *Subscription[T] {
	if key == uuid.Nil {
		return t.subscribeGlobal()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextID++
	id := t.nextID
	sub := &Subscription[T]{
		events:   make(chan T, t.capacity),
		notify:   make(chan struct{}, 1),
		capacity: t.capacity,
	}
	bucket := t.byKey[key]
	if bucket == nil {
		bucket = make(map[uint64]*Subscription[T], 1)
		t.byKey[key] = bucket
	}
	bucket[id] = sub
	t.totalCount.Add(1)

	sub.onClose = func() {
		t.mu.Lock()
		if b := t.byKey[key]; b != nil {
			if _, exists := b[id]; exists {
				delete(b, id)
				t.totalCount.Add(-1)
				if len(b) == 0 {
					delete(t.byKey, key)
				}
			}
		}
		t.mu.Unlock()
	}
	return sub
}

func (t *topic[T]) publishKey(key uuid.UUID, ev T) {
	if t.totalCount.Load() == 0 {
		return
	}
	var stack [8]*Subscription[T]
	t.mu.RLock()
	keyBucket := t.byKey[key]
	total := len(keyBucket) + len(t.global)
	if total == 0 {
		t.mu.RUnlock()
		return
	}
	if total <= len(stack) {
		n := 0
		for _, sub := range keyBucket {
			stack[n] = sub
			n++
		}
		for _, sub := range t.global {
			stack[n] = sub
			n++
		}
		t.mu.RUnlock()
		for i := 0; i < n; i++ {
			stack[i].push(ev)
		}
		return
	}
	subs := make([]*Subscription[T], 0, total)
	for _, sub := range keyBucket {
		subs = append(subs, sub)
	}
	for _, sub := range t.global {
		subs = append(subs, sub)
	}
	t.mu.RUnlock()
	for _, sub := range subs {
		sub.push(ev)
	}
}

func (t *topic[T]) count() int {
	n := t.totalCount.Load()
	if n < 0 {
		return 0
	}
	return int(n)
}

// RealtimeHub is the shared partitioned fan-out pub/sub hub injected into AppState.
type RealtimeHub struct {
	instanceID    string
	comments      *topic[CommentStreamEvent]
	notifications *topic[NotificationStreamEvent]
	chat          *topic[ChatStreamEvent]
	presence      *topic[PresenceStreamEvent]
	minigame      *topic[MinigameRoomEvent]

	redis           *redisclient.Client
	bridgeActive    atomic.Bool
	pubsubConnected atomic.Bool
	bridgeOnce      sync.Once
	outbox          chan pubsubOutbound

	cacheInvMu   sync.RWMutex
	cacheInvSubs []func(CacheInvalidationEvent)

	jwtRevMu   sync.RWMutex
	jwtRevSubs []func(JWTRevocationEvent)

	reconnectMu   sync.RWMutex
	reconnectSubs []func()

	callActivitySeq atomic.Uint64

	shutdownOnce sync.Once
	shutdownCh   chan struct{}
	shuttingDown atomic.Bool
}

// NewRealtimeHub constructs a fresh partitioned broadcast hub.
func NewRealtimeHub() *RealtimeHub {
	instID := ""
	if v7, err := uuid.NewV7(); err == nil {
		instID = v7.String()
	} else {
		instID = uuid.NewString()
	}
	return &RealtimeHub{
		instanceID:    instID,
		comments:      newTopic[CommentStreamEvent](StreamChannelCapacity),
		notifications: newTopic[NotificationStreamEvent](StreamChannelCapacity),
		chat:          newTopic[ChatStreamEvent](StreamChannelCapacity),
		presence:      newTopic[PresenceStreamEvent](StreamChannelCapacity),
		minigame:      newTopic[MinigameRoomEvent](StreamChannelCapacity),
		shutdownCh:    make(chan struct{}),
	}
}

// ShutdownChan returns a channel closed when TriggerShutdown is called.
func (h *RealtimeHub) ShutdownChan() <-chan struct{} {
	return h.shutdownCh
}

// TriggerShutdown signals all active SSE streams and background tasks to exit promptly.
func (h *RealtimeHub) TriggerShutdown() {
	h.shutdownOnce.Do(func() {
		h.shuttingDown.Store(true)
		close(h.shutdownCh)
	})
}

// IsShuttingDown reports whether graceful shutdown has already been triggered.
func (h *RealtimeHub) IsShuttingDown() bool {
	return h.shuttingDown.Load()
}

// IsPubSubConnected reports whether the Redis Pub/Sub subscriber loop is currently connected.
func (h *RealtimeHub) IsPubSubConnected() bool {
	if h == nil {
		return false
	}
	return h.pubsubConnected.Load()
}

// CallActivitySeq returns a monotonic counter incremented on local and remote call start/update events.
func (h *RealtimeHub) CallActivitySeq() uint64 {
	if h == nil {
		return 0
	}
	return h.callActivitySeq.Load()
}

func (h *RealtimeHub) recordCallActivityIfRelevant(kind string) {
	if kind == "call_started" || kind == "call_updated" {
		h.callActivitySeq.Add(1)
	}
}

// PublishComment broadcasts a comment mutation event to subscribers of event.PostID (plus wildcard subscribers).
func (h *RealtimeHub) PublishComment(event CommentStreamEvent) {
	h.comments.publishKey(event.PostID, event)
	if h.bridgeActive.Load() {
		h.enqueuePubSub(ChannelComments, nil, event)
	}
}

// SubscribeComments subscribes to all live comment broadcast events (wildcard).
func (h *RealtimeHub) SubscribeComments() *Subscription[CommentStreamEvent] {
	return h.comments.subscribeGlobal()
}

// SubscribeCommentsForPost subscribes only to live comment events for postID in O(1).
func (h *RealtimeHub) SubscribeCommentsForPost(postID uuid.UUID) *Subscription[CommentStreamEvent] {
	return h.comments.subscribeKey(postID)
}

// PublishNotification broadcasts a notification event to subscribers of event.RecipientUserID.
func (h *RealtimeHub) PublishNotification(event NotificationStreamEvent) {
	h.notifications.publishKey(event.RecipientUserID, event)
	if h.bridgeActive.Load() {
		recip := event.RecipientUserID
		h.enqueuePubSub(ChannelNotifications, &recip, event)
	}
}

// SubscribeNotifications subscribes to all live notification broadcast events (wildcard).
func (h *RealtimeHub) SubscribeNotifications() *Subscription[NotificationStreamEvent] {
	return h.notifications.subscribeGlobal()
}

// SubscribeNotificationsForUser subscribes only to live notification events for userID in O(1).
func (h *RealtimeHub) SubscribeNotificationsForUser(userID uuid.UUID) *Subscription[NotificationStreamEvent] {
	return h.notifications.subscribeKey(userID)
}

// PublishChat broadcasts a chat event to subscribers of event.RecipientUserID.
func (h *RealtimeHub) PublishChat(event ChatStreamEvent) {
	h.recordCallActivityIfRelevant(event.Kind)
	h.chat.publishKey(event.RecipientUserID, event)
	if h.bridgeActive.Load() {
		recip := event.RecipientUserID
		h.enqueuePubSub(ChannelChat, &recip, event)
	}
}

// SubscribeChat subscribes to all live chat broadcast events (wildcard).
func (h *RealtimeHub) SubscribeChat() *Subscription[ChatStreamEvent] {
	return h.chat.subscribeGlobal()
}

// SubscribeChatForUser subscribes only to live chat events for userID in O(1).
func (h *RealtimeHub) SubscribeChatForUser(userID uuid.UUID) *Subscription[ChatStreamEvent] {
	return h.chat.subscribeKey(userID)
}

// HasChatSubscribers reports whether at least one live chat SSE stream is subscribed
// or cross-instance Pub/Sub bridging is active.
func (h *RealtimeHub) HasChatSubscribers() bool {
	return h.bridgeActive.Load() || h.chat.count() > 0
}

// PublishPresence broadcasts a presence transition event to subscribers of event.RecipientUserID.
func (h *RealtimeHub) PublishPresence(event PresenceStreamEvent) {
	if event.OnlineClients == nil {
		event.OnlineClients = []string{}
	}
	h.presence.publishKey(event.RecipientUserID, event)
	if h.bridgeActive.Load() {
		recip := event.RecipientUserID
		h.enqueuePubSub(ChannelPresence, &recip, event)
	}
}

// SubscribePresence subscribes to all live presence broadcast events (wildcard).
func (h *RealtimeHub) SubscribePresence() *Subscription[PresenceStreamEvent] {
	return h.presence.subscribeGlobal()
}

// SubscribePresenceForUser subscribes only to live presence events for userID in O(1).
func (h *RealtimeHub) SubscribePresenceForUser(userID uuid.UUID) *Subscription[PresenceStreamEvent] {
	return h.presence.subscribeKey(userID)
}

// HasPresenceSubscribers reports whether at least one live SSE stream listens for presence updates
// or cross-instance Pub/Sub bridging is active.
func (h *RealtimeHub) HasPresenceSubscribers() bool {
	return h.bridgeActive.Load() || h.presence.count() > 0
}

// PublishMinigameRoom broadcasts a Monopoly room state update to subscribers of event.RoomID.
func (h *RealtimeHub) PublishMinigameRoom(event MinigameRoomEvent) {
	if h == nil {
		return
	}
	h.minigame.publishKey(event.RoomID, event)
	if h.bridgeActive.Load() {
		h.enqueuePubSub(ChannelMinigame, nil, event)
	}
}

// SubscribeMinigameRoom subscribes to live Monopoly room events for roomID in O(1).
func (h *RealtimeHub) SubscribeMinigameRoom(roomID uuid.UUID) *Subscription[MinigameRoomEvent] {
	return h.minigame.subscribeKey(roomID)
}

// RegisterCacheInvalidator registers a callback invoked when a peer instance publishes a cache invalidation.
func (h *RealtimeHub) RegisterCacheInvalidator(fn func(CacheInvalidationEvent)) {
	if h == nil || fn == nil {
		return
	}
	h.cacheInvMu.Lock()
	h.cacheInvSubs = append(h.cacheInvSubs, fn)
	h.cacheInvMu.Unlock()
}

// PublishCacheInvalidation broadcasts a cache invalidation event to peer instances over Redis Pub/Sub.
func (h *RealtimeHub) PublishCacheInvalidation(event CacheInvalidationEvent) {
	if h == nil {
		return
	}
	h.enqueuePubSub(ChannelCacheInvalidate, nil, event)
}

func (h *RealtimeHub) dispatchCacheInvalidation(event CacheInvalidationEvent) {
	h.cacheInvMu.RLock()
	subs := make([]func(CacheInvalidationEvent), len(h.cacheInvSubs))
	copy(subs, h.cacheInvSubs)
	h.cacheInvMu.RUnlock()
	for _, fn := range subs {
		fn(event)
	}
}

// RegisterJWTRevoker registers a callback invoked when a peer instance broadcasts a revoked JWT jti.
func (h *RealtimeHub) RegisterJWTRevoker(fn func(JWTRevocationEvent)) {
	if h == nil || fn == nil {
		return
	}
	h.jwtRevMu.Lock()
	h.jwtRevSubs = append(h.jwtRevSubs, fn)
	h.jwtRevMu.Unlock()
}

// PublishJWTRevocation broadcasts a revoked JWT jti and expiry to peer instances over Redis Pub/Sub.
func (h *RealtimeHub) PublishJWTRevocation(event JWTRevocationEvent) {
	if h == nil || event.Jti == "" {
		return
	}
	h.enqueuePubSub(ChannelJWTRevoked, nil, event)
}

func (h *RealtimeHub) dispatchJWTRevocation(event JWTRevocationEvent) {
	if event.Jti == "" {
		return
	}
	h.jwtRevMu.RLock()
	subs := make([]func(JWTRevocationEvent), len(h.jwtRevSubs))
	copy(subs, h.jwtRevSubs)
	h.jwtRevMu.RUnlock()
	for _, fn := range subs {
		fn(event)
	}
}

// RegisterPubSubReconnectHook registers a callback invoked whenever the Redis Pub/Sub subscriber connects or reconnects.
func (h *RealtimeHub) RegisterPubSubReconnectHook(fn func()) {
	if h == nil || fn == nil {
		return
	}
	h.reconnectMu.Lock()
	h.reconnectSubs = append(h.reconnectSubs, fn)
	h.reconnectMu.Unlock()
}

func (h *RealtimeHub) dispatchPubSubReconnect() {
	h.reconnectMu.RLock()
	subs := make([]func(), len(h.reconnectSubs))
	copy(subs, h.reconnectSubs)
	h.reconnectMu.RUnlock()
	for _, fn := range subs {
		fn()
	}
}

// SetSSEHeaders applies standard Server-Sent Events headers (matching Axum Sse + nginx buffering off).
func SetSSEHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
}

// WriteSSEEvent writes a formatted SSE event frame and flushes if supported.
func WriteSSEEvent(w http.ResponseWriter, eventName, data string) error {
	if eventName != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", eventName); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// WriteSSEKeepAlive writes a comment keep-alive frame and flushes if supported.
func WriteSSEKeepAlive(w http.ResponseWriter) error {
	if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}
