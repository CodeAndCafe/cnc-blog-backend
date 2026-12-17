package realtime

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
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
