package realtime

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
)

func TestRealtimeHubBroadcastsAndOmitsRecipientID(t *testing.T) {
	hub := NewRealtimeHub()
	commentSub := hub.SubscribeComments()
	defer commentSub.Close()
	notifSub := hub.SubscribeNotifications()
	defer notifSub.Close()

	postID := uuid.Must(uuid.NewV7())
	commentID := uuid.Must(uuid.NewV7())
	actorID := uuid.Must(uuid.NewV7())
	recipientID := uuid.Must(uuid.NewV7())
	notifID := uuid.Must(uuid.NewV7())
	likes := 3

	hub.PublishComment(CommentStreamEvent{
		Kind:        "comment_liked",
		PostID:      postID,
		PostSlug:    "rust-sse",
		CommentID:   commentID,
		LikeCount:   &likes,
		ActorUserID: actorID,
	})

	evC, lag, ok := commentSub.TryRecv()
	if !ok || lag != 0 {
		t.Fatalf("comment recv = (%v, %d, %v)", evC, lag, ok)
	}
	rawC, _ := json.Marshal(evC)
	var mC map[string]any
	_ = json.Unmarshal(rawC, &mC)
	if mC["kind"] != "comment_liked" || mC["likeCount"] != float64(3) {
		t.Fatalf("unexpected comment json: %s", rawC)
	}
	if _, exists := mC["comment"]; exists {
		t.Fatalf("expected comment omitted: %s", rawC)
	}
	if _, exists := mC["deletedIds"]; exists {
		t.Fatalf("expected deletedIds omitted: %s", rawC)
	}

	hub.PublishNotification(NotificationStreamEvent{
		RecipientUserID: recipientID,
		Kind:            "notification_read",
		UnreadCount:     2,
		NotificationID:  &notifID,
	})
	evN, _, ok := notifSub.TryRecv()
	if !ok || evN.RecipientUserID != recipientID {
		t.Fatalf("notif recv failed")
	}
	rawN, _ := json.Marshal(evN)
	var mN map[string]any
	_ = json.Unmarshal(rawN, &mN)
	if _, exists := mN["recipientUserId"]; exists {
		t.Fatalf("recipientUserId leaked: %s", rawN)
	}

	if hub.HasChatSubscribers() {
		t.Fatal("expected no chat subscribers")
	}
	chatSub := hub.SubscribeChat()
	if !hub.HasChatSubscribers() {
		t.Fatal("expected chat subscriber")
	}
	convID := uuid.Must(uuid.NewV7())
	lastRead := "2026-12-04T08:00:00.000Z"
	hub.PublishChat(ChatStreamEvent{
		RecipientUserID: recipientID,
		Kind:            "conversation_read",
		TotalUnread:     1,
		ConversationID:  &convID,
		ReaderUserID:    &actorID,
		LastReadAt:      &lastRead,
	})
	evChat, _, ok := chatSub.TryRecv()
	if !ok || evChat.RecipientUserID != recipientID {
		t.Fatal("chat recv failed")
	}
	rawChat, _ := json.Marshal(evChat)
	var mChat map[string]any
	_ = json.Unmarshal(rawChat, &mChat)
	if _, exists := mChat["recipientUserId"]; exists {
		t.Fatalf("recipientUserId leaked: %s", rawChat)
	}
	chatSub.Close()
	if hub.HasChatSubscribers() {
		t.Fatal("expected chat subscriber removed after Close")
	}
}

func TestRealtimeHubShutdownLagAndPresence(t *testing.T) {
	hub := NewRealtimeHub()
	if hub.IsShuttingDown() {
		t.Fatal("expected not shutting down")
	}
	ch := hub.ShutdownChan()
	hub.TriggerShutdown()
	hub.TriggerShutdown() // idempotent
	if !hub.IsShuttingDown() {
		t.Fatal("expected shutting down")
	}
	select {
	case <-ch:
	default:
		t.Fatal("expected shutdown channel closed")
	}

	sub := hub.SubscribeChat()
	defer sub.Close()
	uid := uuid.Must(uuid.NewV7())
	for i := 0; i <= StreamChannelCapacity; i++ {
		hub.PublishChat(ChatStreamEvent{
			RecipientUserID: uid,
			Kind:            "conversation_read",
		})
	}
	_, lagged, ok := sub.TryRecv()
	if ok || lagged == 0 {
		t.Fatalf("expected lag, got (lagged=%d, ok=%v)", lagged, ok)
	}

	presSub := hub.SubscribePresence()
	defer presSub.Close()
	if !hub.HasPresenceSubscribers() {
		t.Fatal("expected presence subscriber")
	}
	hub.PublishPresence(PresenceStreamEvent{
		RecipientUserID: uid,
		Kind:            "presence_updated",
		UserID:          uid,
		IsOnline:        false,
		OnlineClients:   nil, // normalized to []
		LastSeenAt:      nil, // explicit JSON null
	})
	evP, _, ok := presSub.TryRecv()
	if !ok {
		t.Fatal("expected presence event")
	}
	rawP, _ := json.Marshal(evP)
	var mP map[string]any
	_ = json.Unmarshal(rawP, &mP)
	if _, exists := mP["recipientUserId"]; exists {
		t.Fatalf("recipientUserId leaked: %s", rawP)
	}
	if val, exists := mP["lastSeenAt"]; !exists || val != nil {
		t.Fatalf("expected explicit lastSeenAt:null, got %s", rawP)
	}
	if clients, ok := mP["onlineClients"].([]any); !ok || len(clients) != 0 {
		t.Fatalf("expected empty array onlineClients, got %s", rawP)
	}

	rec := httptest.NewRecorder()
	SetSSEHeaders(rec)
	if rec.Header().Get("Content-Type") != "text/event-stream" || rec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("unexpected SSE headers: %v", rec.Header())
	}
	if err := WriteSSEEvent(rec, SSEResyncEvent, SSEResyncData); err != nil {
		t.Fatal(err)
	}
	if err := WriteSSEKeepAlive(rec); err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != "event: resync\ndata: {\"resync\":true}\n\n: keep-alive\n\n" {
		t.Fatalf("unexpected SSE body: %q", rec.Body.String())
	}
}

func TestRedisPubSubBridgePreservesRecipientsAndSuppressesEcho(t *testing.T) {
	redisURL := strings.TrimSpace(os.Getenv("TEST_REDIS_URL"))
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL not set; skipping Redis Pub/Sub test")
	}
	rc, err := redisclient.New(config.RedisConfig{URL: redisURL})
	if err != nil {
		t.Fatalf("redisclient.New failed: %v", err)
	}
	t.Cleanup(func() {
		_ = rc.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hubA := NewRealtimeHub()
	hubB := NewRealtimeHub()
	hubA.StartRedisBridge(ctx, rc)
	hubB.StartRedisBridge(ctx, rc)
	t.Cleanup(func() {
		hubA.TriggerShutdown()
		hubB.TriggerShutdown()
	})

	if !hubA.HasChatSubscribers() || !hubA.HasPresenceSubscribers() {
		t.Fatal("expected HasChatSubscribers and HasPresenceSubscribers to be true when Redis bridge is active")
	}

	// Wait for both subscribers to register on Redis Pub/Sub channels.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		counts, subErr := rc.Raw().PubSubNumSub(ctx, ChannelChat, ChannelPresence).Result()
		if subErr == nil && counts[ChannelChat] >= 2 && counts[ChannelPresence] >= 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	subChatA := hubA.SubscribeChat()
	defer subChatA.Close()
	subChatB := hubB.SubscribeChat()
	defer subChatB.Close()
	subPresB := hubB.SubscribePresence()
	defer subPresB.Close()

	recipID := uuid.Must(uuid.NewV7())
	convID := uuid.Must(uuid.NewV7())
	hubA.PublishChat(ChatStreamEvent{
		RecipientUserID: recipID,
		Kind:            "message_created",
		TotalUnread:     3,
		ConversationID:  &convID,
	})
	hubA.PublishPresence(PresenceStreamEvent{
		RecipientUserID: recipID,
		Kind:            "presence_updated",
		UserID:          uuid.Must(uuid.NewV7()),
		IsOnline:        true,
		OnlineClients:   []string{"web"},
	})

	waitChat := func(sub *Subscription[ChatStreamEvent]) (ChatStreamEvent, bool) {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		for {
			if ev, _, ok := sub.TryRecv(); ok {
				return ev, true
			}
			select {
			case <-sub.Notify():
			case <-timer.C:
				return ChatStreamEvent{}, false
			}
		}
	}
	waitPres := func(sub *Subscription[PresenceStreamEvent]) (PresenceStreamEvent, bool) {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		for {
			if ev, _, ok := sub.TryRecv(); ok {
				return ev, true
			}
			select {
			case <-sub.Notify():
			case <-timer.C:
				return PresenceStreamEvent{}, false
			}
		}
	}

	evB, ok := waitChat(subChatB)
	if !ok || evB.RecipientUserID != recipID || evB.Kind != "message_created" || evB.TotalUnread != 3 {
		t.Fatalf("hubB chat recv = (%+v, %v)", evB, ok)
	}
	evPresB, ok := waitPres(subPresB)
	if !ok || evPresB.RecipientUserID != recipID || !evPresB.IsOnline {
		t.Fatalf("hubB presence recv = (%+v, %v)", evPresB, ok)
	}

	// hubA must receive its local event once and suppress echo from Redis.
	evA, ok := waitChat(subChatA)
	if !ok || evA.RecipientUserID != recipID {
		t.Fatalf("hubA chat recv = (%+v, %v)", evA, ok)
	}
	time.Sleep(150 * time.Millisecond)
	if echoEv, _, gotEcho := subChatA.TryRecv(); gotEcho {
		t.Fatalf("unexpected echoed event on hubA: %+v", echoEv)
	}
}

func TestHandlePubSubCacheInvalidationDispatchesAndSuppressesSelfEcho(t *testing.T) {
	hub := NewRealtimeHub()
	var got []CacheInvalidationEvent
	hub.RegisterCacheInvalidator(func(ev CacheInvalidationEvent) {
		got = append(got, ev)
	})

	// Self-echo must be ignored.
	selfPayload, _ := json.Marshal(CacheInvalidationEvent{Scope: "posts_lists"})
	selfEnv, _ := json.Marshal(pubsubEnvelope{
		InstanceID: hub.InstanceID(),
		Payload:    selfPayload,
	})
	hub.handlePubSubMessage(ChannelCacheInvalidate, string(selfEnv))
	if len(got) != 0 {
		t.Fatalf("expected self-echo ignored, got %+v", got)
	}

	// Remote instance invalidation must be dispatched cleanly.
	remotePayload, _ := json.Marshal(CacheInvalidationEvent{
		Scope: "post_detail",
		Keys:  []string{"slug-a", "uuid-a"},
	})
	remoteEnv, _ := json.Marshal(pubsubEnvelope{
		InstanceID: "peer-instance-1",
		Payload:    remotePayload,
	})
	hub.handlePubSubMessage(ChannelCacheInvalidate, string(remoteEnv))
	if len(got) != 1 || got[0].Scope != "post_detail" || len(got[0].Keys) != 2 || got[0].Keys[0] != "slug-a" {
		t.Fatalf("unexpected remote cache invalidation: %+v", got)
	}
}

func TestPartitionedSubscriptionsIsolateDeliveryAndCleanup(t *testing.T) {
	hub := NewRealtimeHub()
	userA := uuid.Must(uuid.NewV7())
	userB := uuid.Must(uuid.NewV7())
	postA := uuid.Must(uuid.NewV7())
	postB := uuid.Must(uuid.NewV7())

	chatA := hub.SubscribeChatForUser(userA)
	chatB := hub.SubscribeChatForUser(userB)
	presA := hub.SubscribePresenceForUser(userA)
	presB := hub.SubscribePresenceForUser(userB)
	notifA := hub.SubscribeNotificationsForUser(userA)
	notifB := hub.SubscribeNotificationsForUser(userB)
	commA := hub.SubscribeCommentsForPost(postA)
	commB := hub.SubscribeCommentsForPost(postB)

	hub.PublishChat(ChatStreamEvent{RecipientUserID: userA, Kind: "message_created", TotalUnread: 5})
	if ev, _, ok := chatA.TryRecv(); !ok || ev.TotalUnread != 5 {
		t.Fatalf("chatA recv = (%+v, %v)", ev, ok)
	}
	if _, _, ok := chatB.TryRecv(); ok {
		t.Fatal("chatB must not receive chat events addressed to userA")
	}

	hub.PublishPresence(PresenceStreamEvent{RecipientUserID: userB, Kind: "presence_updated", UserID: userA, IsOnline: true})
	if ev, _, ok := presB.TryRecv(); !ok || !ev.IsOnline {
		t.Fatalf("presB recv = (%+v, %v)", ev, ok)
	}
	if _, _, ok := presA.TryRecv(); ok {
		t.Fatal("presA must not receive presence events addressed to userB")
	}

	hub.PublishNotification(NotificationStreamEvent{RecipientUserID: userA, Kind: "notification_created", UnreadCount: 2})
	if ev, _, ok := notifA.TryRecv(); !ok || ev.UnreadCount != 2 {
		t.Fatalf("notifA recv = (%+v, %v)", ev, ok)
	}
	if _, _, ok := notifB.TryRecv(); ok {
		t.Fatal("notifB must not receive notification events addressed to userA")
	}

	hub.PublishComment(CommentStreamEvent{PostID: postA, Kind: "comment_created", CommentID: uuid.Must(uuid.NewV7())})
	if ev, _, ok := commA.TryRecv(); !ok || ev.PostID != postA {
		t.Fatalf("commA recv = (%+v, %v)", ev, ok)
	}
	if _, _, ok := commB.TryRecv(); ok {
		t.Fatal("commB must not receive comment events addressed to postA")
	}

	// Closing subscriptions cleans up partitioned buckets and decrements counts to 0.
	chatA.Close()
	chatB.Close()
	presA.Close()
	presB.Close()
	notifA.Close()
	notifB.Close()
	commA.Close()
	commB.Close()
	if hub.HasChatSubscribers() || hub.HasPresenceSubscribers() {
		t.Fatal("expected 0 chat and presence subscribers after Close")
	}
	if len(hub.chat.byKey) != 0 || len(hub.presence.byKey) != 0 || len(hub.notifications.byKey) != 0 || len(hub.comments.byKey) != 0 {
		t.Fatalf("expected empty partitioned maps after Close, got chat=%d pres=%d notif=%d comm=%d",
			len(hub.chat.byKey), len(hub.presence.byKey), len(hub.notifications.byKey), len(hub.comments.byKey))
	}

	roomA := uuid.Must(uuid.NewV7())
	roomB := uuid.Must(uuid.NewV7())
	mgA := hub.SubscribeMinigameRoom(roomA)
	mgB := hub.SubscribeMinigameRoom(roomB)
	hub.PublishMinigameRoom(MinigameRoomEvent{RoomID: roomA, Kind: "state_update", Version: 7})
	if ev, _, ok := mgA.TryRecv(); !ok || ev.RoomID != roomA || ev.Version != 7 {
		t.Fatalf("mgA recv = (%+v, %v)", ev, ok)
	}
	if _, _, ok := mgB.TryRecv(); ok {
		t.Fatal("mgB must not receive events for roomA")
	}
	mgA.Close()
	mgB.Close()
	if len(hub.minigame.byKey) != 0 {
		t.Fatalf("expected empty minigame map after Close, got %d", len(hub.minigame.byKey))
	}
}

func TestHandlePubSubJWTRevocationSyncAndEchoSuppression(t *testing.T) {
	hub := NewRealtimeHub()
	var got []JWTRevocationEvent
	hub.RegisterJWTRevoker(func(ev JWTRevocationEvent) {
		got = append(got, ev)
	})

	exp := time.Now().Add(time.Hour).Unix()
	selfEnv, _ := json.Marshal(pubsubOutboundEnvelope{
		InstanceID: hub.InstanceID(),
		Payload:    JWTRevocationEvent{Jti: "jti-self", ExpUnix: exp},
	})
	hub.handlePubSubMessage(ChannelJWTRevoked, string(selfEnv))
	if len(got) != 0 {
		t.Fatalf("expected self-echo JWT revocation ignored, got %+v", got)
	}

	peerEnv, _ := json.Marshal(pubsubOutboundEnvelope{
		InstanceID: "peer-instance-2",
		Payload:    JWTRevocationEvent{Jti: "jti-peer-1", ExpUnix: exp},
	})
	hub.handlePubSubMessage(ChannelJWTRevoked, string(peerEnv))
	if len(got) != 1 || got[0].Jti != "jti-peer-1" || got[0].ExpUnix != exp {
		t.Fatalf("unexpected peer JWT revocation dispatch: %+v", got)
	}
}

func TestRealtimeHub1000SubscribersMemoryUnder25MiB(t *testing.T) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	hub := NewRealtimeHub()
	chatSubs := make([]*Subscription[ChatStreamEvent], 1000)
	presSubs := make([]*Subscription[PresenceStreamEvent], 1000)
	for i := 0; i < 1000; i++ {
		uid := uuid.Must(uuid.NewV7())
		chatSubs[i] = hub.SubscribeChatForUser(uid)
		presSubs[i] = hub.SubscribePresenceForUser(uid)
	}

	runtime.GC()
	runtime.ReadMemStats(&after)

	var deltaBytes uint64
	if after.HeapAlloc > before.HeapAlloc {
		deltaBytes = after.HeapAlloc - before.HeapAlloc
	}
	deltaMiB := float64(deltaBytes) / (1024 * 1024)
	t.Logf("1,000 /api/chat/stream subscribers (chat+presence, cap=%d): %.2f MiB HeapAlloc", StreamChannelCapacity, deltaMiB)
	if deltaMiB > 25.0 {
		t.Fatalf("1,000 subscribers HeapAlloc = %.2f MiB, want <= 25 MiB", deltaMiB)
	}

	for i := 0; i < 1000; i++ {
		chatSubs[i].Close()
		presSubs[i].Close()
	}
}

func BenchmarkPublishChatPartitioned(b *testing.B) {
	hub := NewRealtimeHub()
	const totalSubs = 1000
	const groupSize = 50

	users := make([]uuid.UUID, totalSubs)
	subs := make([]*Subscription[ChatStreamEvent], totalSubs)
	for i := 0; i < totalSubs; i++ {
		users[i] = uuid.Must(uuid.NewV7())
		subs[i] = hub.SubscribeChatForUser(users[i])
	}
	b.Cleanup(func() {
		for _, s := range subs {
			s.Close()
		}
	})

	convID := uuid.Must(uuid.NewV7())
	events := make([]ChatStreamEvent, groupSize)
	for i := 0; i < groupSize; i++ {
		cid := convID
		events[i] = ChatStreamEvent{
			RecipientUserID: users[i],
			Kind:            "message_created",
			TotalUnread:     1,
			ConversationID:  &cid,
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for m := 0; m < groupSize; m++ {
			hub.PublishChat(events[m])
		}
		// Drain the 50 group members so ring buffers don't overflow during steady-state measurement.
		for m := 0; m < groupSize; m++ {
			subs[m].TryRecv()
		}
	}
}
