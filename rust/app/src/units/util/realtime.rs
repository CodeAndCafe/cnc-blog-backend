//! In-process broadcast hub (`tokio::sync::broadcast`) powering real-time SSE streams
//! for post comments, per-user notifications, and direct/group chat.

use serde::Serialize;
use tokio::sync::{broadcast, watch};
use uuid::Uuid;

use super::models::call::ChatCallViewJson;
use super::models::chat::{ChatConversationViewJson, ChatMessageViewJson, ChatReactionSummaryJson};
use super::models::comment::CommentViewJson;
use super::models::notification::NotificationViewJson;

const STREAM_CHANNEL_CAPACITY: usize = 512;

/// SSE event name emitted when a broadcast subscriber lags behind and should resync via REST.
pub const SSE_RESYNC_EVENT: &str = "resync";

/// SSE data payload emitted for `SSE_RESYNC_EVENT`.
pub const SSE_RESYNC_DATA: &str = r#"{"resync":true}"#;

/// Broadcast payload sent over `GET /api/posts/{slug}/comments/stream` (`event: comment`).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CommentStreamEvent {
    pub kind: &'static str,
    pub post_id: Uuid,
    pub post_slug: String,
    pub comment_id: Uuid,
    pub parent_id: Option<Uuid>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub comment: Option<CommentViewJson>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub deleted_ids: Vec<Uuid>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub like_count: Option<usize>,
    pub actor_user_id: Uuid,
}

/// Broadcast payload sent over `GET /api/notifications/stream` (`event: notification`).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct NotificationStreamEvent {
    #[serde(skip_serializing)]
    pub recipient_user_id: Uuid,
    pub kind: &'static str,
    pub unread_count: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub notification: Option<NotificationViewJson>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub notification_id: Option<Uuid>,
}

/// Broadcast payload sent over `GET /api/chat/stream` (`event: chat`).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatStreamEvent {
    #[serde(skip_serializing)]
    pub recipient_user_id: Uuid,
    pub kind: &'static str,
    pub total_unread: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub conversation: Option<ChatConversationViewJson>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub message: Option<ChatMessageViewJson>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub conversation_id: Option<Uuid>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reader_user_id: Option<Uuid>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_read_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub call: Option<ChatCallViewJson>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub message_id: Option<Uuid>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub actor_user_id: Option<Uuid>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub emoji: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reacted: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reactions: Option<Vec<ChatReactionSummaryJson>>,
}

/// Broadcast payload sent over `GET /api/chat/stream` / `GET /api/chat/events` (`event: presence_updated`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PresenceStreamEvent {
    #[serde(skip_serializing)]
    pub recipient_user_id: Uuid,
    pub kind: &'static str,
    pub user_id: Uuid,
    pub is_online: bool,
    pub online_clients: Vec<String>,
    pub last_seen_at: Option<String>,
}

/// Shared fan-out pub/sub hub injected into `AppState`.
#[derive(Debug, Clone)]
pub struct RealtimeHub {
    comment_tx: broadcast::Sender<CommentStreamEvent>,
    notification_tx: broadcast::Sender<NotificationStreamEvent>,
    chat_tx: broadcast::Sender<ChatStreamEvent>,
    presence_tx: broadcast::Sender<PresenceStreamEvent>,
    shutdown_tx: watch::Sender<bool>,
}

impl Default for RealtimeHub {
    fn default() -> Self {
        Self::new()
    }
}

impl RealtimeHub {
    /// Construct a fresh broadcast hub with capacity 512 per channel.
    pub fn new() -> Self {
        let (comment_tx, _) = broadcast::channel(STREAM_CHANNEL_CAPACITY);
        let (notification_tx, _) = broadcast::channel(STREAM_CHANNEL_CAPACITY);
        let (chat_tx, _) = broadcast::channel(STREAM_CHANNEL_CAPACITY);
        let (presence_tx, _) = broadcast::channel(STREAM_CHANNEL_CAPACITY);
        let (shutdown_tx, _) = watch::channel(false);
        Self {
            comment_tx,
            notification_tx,
            chat_tx,
            presence_tx,
            shutdown_tx,
        }
    }

    /// Subscribe to the graceful-shutdown signal (`true` means close open SSE streams promptly).
    pub fn subscribe_shutdown(&self) -> watch::Receiver<bool> {
        self.shutdown_tx.subscribe()
    }

    /// Signal all active SSE streams and background tasks to terminate promptly during graceful server shutdown.
    pub fn trigger_shutdown(&self) {
        self.shutdown_tx.send_replace(true);
    }

    /// Check whether graceful shutdown has already been triggered.
    #[cfg(test)]
    pub fn is_shutting_down(&self) -> bool {
        *self.shutdown_tx.borrow()
    }

    /// Publish a comment mutation event to all active comment SSE subscribers.
    pub fn publish_comment(&self, event: CommentStreamEvent) {
        let _ = self.comment_tx.send(event);
    }

    /// Subscribe to the live comment broadcast channel.
    pub fn subscribe_comments(&self) -> broadcast::Receiver<CommentStreamEvent> {
        self.comment_tx.subscribe()
    }

    /// Publish a notification event to all active notification SSE subscribers.
    pub fn publish_notification(&self, event: NotificationStreamEvent) {
        let _ = self.notification_tx.send(event);
    }

    /// Subscribe to the live notification broadcast channel.
    pub fn subscribe_notifications(&self) -> broadcast::Receiver<NotificationStreamEvent> {
        self.notification_tx.subscribe()
    }

    /// Publish a chat event to all active chat SSE subscribers.
    pub fn publish_chat(&self, event: ChatStreamEvent) {
        let _ = self.chat_tx.send(event);
    }

    /// Subscribe to the live chat broadcast channel.
    pub fn subscribe_chat(&self) -> broadcast::Receiver<ChatStreamEvent> {
        self.chat_tx.subscribe()
    }

    /// Return `true` if at least one live chat SSE stream is subscribed.
    pub fn has_chat_subscribers(&self) -> bool {
        self.chat_tx.receiver_count() > 0
    }

    /// Publish a presence transition event to active chat SSE subscribers.
    pub fn publish_presence(&self, event: PresenceStreamEvent) {
        let _ = self.presence_tx.send(event);
    }

    /// Subscribe to the live presence broadcast channel.
    pub fn subscribe_presence(&self) -> broadcast::Receiver<PresenceStreamEvent> {
        self.presence_tx.subscribe()
    }

    /// Return `true` if at least one live SSE stream is listening for presence updates.
    pub fn has_presence_subscribers(&self) -> bool {
        self.presence_tx.receiver_count() > 0
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn realtime_hub_broadcasts_and_omits_recipient_id_from_notification_json() {
        let hub = RealtimeHub::new();
        let mut comment_rx = hub.subscribe_comments();
        let mut notif_rx = hub.subscribe_notifications();

        let post_id = Uuid::new_v4();
        let comment_id = Uuid::new_v4();
        let actor_id = Uuid::new_v4();
        let recipient_id = Uuid::new_v4();
        let notif_id = Uuid::new_v4();

        hub.publish_comment(CommentStreamEvent {
            kind: "comment_liked",
            post_id,
            post_slug: "rust-sse".to_string(),
            comment_id,
            parent_id: None,
            comment: None,
            deleted_ids: Vec::new(),
            like_count: Some(3),
            actor_user_id: actor_id,
        });

        let received_comment = comment_rx.try_recv().ok();
        assert!(received_comment.is_some());
        if let Some(ev) = received_comment {
            let val = serde_json::to_value(&ev).ok().unwrap_or_default();
            assert_eq!(val["kind"], "comment_liked");
            assert_eq!(val["likeCount"], 3);
            assert!(val.get("comment").is_none());
            assert!(val.get("deletedIds").is_none());
        }

        hub.publish_notification(NotificationStreamEvent {
            recipient_user_id: recipient_id,
            kind: "notification_read",
            unread_count: 2,
            notification: None,
            notification_id: Some(notif_id),
        });

        let received_notif = notif_rx.try_recv().ok();
        assert!(received_notif.is_some());
        if let Some(ev) = received_notif {
            assert_eq!(ev.recipient_user_id, recipient_id);
            let val = serde_json::to_value(&ev).ok().unwrap_or_default();
            assert_eq!(val["kind"], "notification_read");
            assert_eq!(val["unreadCount"], 2);
            assert!(val.get("recipientUserId").is_none());
        }

        assert!(!hub.has_chat_subscribers());
        let mut chat_rx = hub.subscribe_chat();
        assert!(hub.has_chat_subscribers());
        let conv_id = Uuid::new_v4();
        hub.publish_chat(ChatStreamEvent {
            recipient_user_id: recipient_id,
            kind: "conversation_read",
            total_unread: 1,
            conversation: None,
            message: None,
            conversation_id: Some(conv_id),
            reader_user_id: Some(actor_id),
            last_read_at: Some("2026-12-04T08:00:00.000Z".to_string()),
            call: None,
            message_id: None,
            actor_user_id: None,
            emoji: None,
            reacted: None,
            reactions: None,
        });

        let received_chat = chat_rx.try_recv().ok();
        assert!(received_chat.is_some());
        if let Some(ev) = received_chat {
            assert_eq!(ev.recipient_user_id, recipient_id);
            let val = serde_json::to_value(&ev).ok().unwrap_or_default();
            assert_eq!(val["kind"], "conversation_read");
            assert_eq!(val["totalUnread"], 1);
            assert_eq!(val["conversationId"], conv_id.to_string());
            assert_eq!(val["readerUserId"], actor_id.to_string());
            assert!(val.get("recipientUserId").is_none());
            assert!(val.get("conversation").is_none());
            assert!(val.get("message").is_none());
            assert!(val.get("call").is_none());
        }
    }

    #[tokio::test]
    async fn realtime_hub_shutdown_wakes_subscribers_and_lag_is_detectable() {
        let hub = RealtimeHub::new();
        assert!(!hub.is_shutting_down());
        let mut shutdown_rx = hub.subscribe_shutdown();
        assert!(!*shutdown_rx.borrow());

        hub.trigger_shutdown();
        assert!(hub.is_shutting_down());
        assert!(shutdown_rx.changed().await.is_ok());
        assert!(*shutdown_rx.borrow());

        // Overflowing STREAM_CHANNEL_CAPACITY produces RecvError::Lagged so SSE emits `event: resync`.
        let mut lagged_rx = hub.subscribe_chat();
        let uid = Uuid::new_v4();
        for _ in 0..=STREAM_CHANNEL_CAPACITY {
            hub.publish_chat(ChatStreamEvent {
                recipient_user_id: uid,
                kind: "conversation_read",
                total_unread: 0,
                conversation: None,
                message: None,
                conversation_id: None,
                reader_user_id: None,
                last_read_at: None,
                call: None,
                message_id: None,
                actor_user_id: None,
                emoji: None,
                reacted: None,
                reactions: None,
            });
        }
        assert!(matches!(
            lagged_rx.recv().await,
            Err(broadcast::error::RecvError::Lagged(_))
        ));
        assert_eq!(SSE_RESYNC_EVENT, "resync");
        assert_eq!(SSE_RESYNC_DATA, r#"{"resync":true}"#);
    }

    #[test]
    fn realtime_hub_serializes_call_stream_event_with_camel_case_call_payload() {
        use super::super::models::call::ChatCallParticipantViewJson;
        use super::super::models::chat::ChatUserDirectoryJson;

        let hub = RealtimeHub::new();
        let mut chat_rx = hub.subscribe_chat();
        let recipient_id = Uuid::from_u128(2);
        let conv_id = Uuid::from_u128(10);
        let call_id = Uuid::from_u128(99);
        let init_id = Uuid::from_u128(1);

        let call_view = ChatCallViewJson {
            id: call_id,
            conversation_id: conv_id,
            conversation_kind: "direct".to_string(),
            conversation_title: "Hiếu Lương Minh".to_string(),
            room_name: format!("cnc-call-{call_id}"),
            call_type: "video".to_string(),
            status: "ringing".to_string(),
            initiator: ChatUserDirectoryJson {
                id: init_id,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: String::new(),
                is_online: false,
                last_seen_at: None,
                online_clients: Vec::new(),
            },
            participants: vec![ChatCallParticipantViewJson {
                user_id: init_id,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: String::new(),
                state: "joined".to_string(),
                joined_at: Some("2026-12-15T10:00:00.000Z".to_string()),
                left_at: None,
            }],
            active_participant_count: 1,
            started_at: "2026-12-15T10:00:00.000Z".to_string(),
            answered_at: None,
            ended_at: None,
            end_reason: None,
        };

        hub.publish_chat(ChatStreamEvent {
            recipient_user_id: recipient_id,
            kind: "call_started",
            total_unread: 4,
            conversation: None,
            message: None,
            conversation_id: Some(conv_id),
            reader_user_id: None,
            last_read_at: None,
            call: Some(call_view),
            message_id: None,
            actor_user_id: None,
            emoji: None,
            reacted: None,
            reactions: None,
        });

        let ev = chat_rx.try_recv().expect("received call_started event");
        let val = serde_json::to_value(&ev).expect("serialize event");
        assert_eq!(val["kind"], "call_started");
        assert_eq!(val["totalUnread"], 4);
        assert_eq!(val["conversationId"], conv_id.to_string());
        assert_eq!(val["call"]["id"], call_id.to_string());
        assert_eq!(val["call"]["callType"], "video");
        assert_eq!(val["call"]["status"], "ringing");
        assert_eq!(val["call"]["activeParticipantCount"], 1);
        assert!(val.get("recipientUserId").is_none());
        assert!(val.get("conversation").is_none());
        assert!(val.get("message").is_none());
    }

    #[test]
    fn realtime_hub_serializes_presence_updated_payload_and_omits_recipient_id() {
        let hub = RealtimeHub::new();
        assert!(!hub.has_presence_subscribers());
        let mut presence_rx = hub.subscribe_presence();
        assert!(hub.has_presence_subscribers());

        let recipient_id = Uuid::from_u128(0x2001);
        let subject_id = Uuid::from_u128(0x2002);

        hub.publish_presence(PresenceStreamEvent {
            recipient_user_id: recipient_id,
            kind: "presence_updated",
            user_id: subject_id,
            is_online: true,
            online_clients: vec!["mobile".to_string(), "web".to_string()],
            last_seen_at: Some("2026-12-16T16:48:00.000Z".to_string()),
        });

        let ev = presence_rx.try_recv().expect("received presence event");
        assert_eq!(ev.recipient_user_id, recipient_id);
        let val = serde_json::to_value(&ev).expect("serialize presence event");
        assert_eq!(val["kind"], "presence_updated");
        assert_eq!(val["userId"], subject_id.to_string());
        assert_eq!(val["isOnline"], true);
        assert_eq!(val["onlineClients"], serde_json::json!(["mobile", "web"]));
        assert_eq!(val["lastSeenAt"], "2026-12-16T16:48:00.000Z");
        assert!(val.get("recipientUserId").is_none());

        // Offline payload with no prior last_seen_at serializes explicit null for lastSeenAt.
        let offline = PresenceStreamEvent {
            is_online: false,
            online_clients: Vec::new(),
            last_seen_at: None,
            ..ev
        };
        let offline_val = serde_json::to_value(&offline).expect("serialize offline event");
        assert_eq!(offline_val["isOnline"], false);
        assert_eq!(offline_val["onlineClients"], serde_json::json!([]));
        assert!(
            offline_val
                .get("lastSeenAt")
                .is_some_and(serde_json::Value::is_null)
        );
    }
}
