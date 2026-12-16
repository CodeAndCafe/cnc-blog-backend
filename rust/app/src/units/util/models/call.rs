//! PostgreSQL `chat_calls` and `chat_call_participants` models, viewer-tailored camelCase JSON DTOs,
//! atomic state transitions, and Vietnamese call summary formatting.

use std::collections::HashMap;

use axum::http::StatusCode;
use chrono::{DateTime, Utc};
use deadpool_postgres::{GenericClient, Object};
use serde::Serialize;
use tokio_postgres::{Row, Transaction};
use uuid::Uuid;

use super::super::error::AppError;
use super::super::livekit::room_name_for_call;
use super::chat::{ChatConversationDoc, ChatParticipantJson, ChatUserDirectoryJson};
use super::user::sanitize_image_url;
use super::{format_js_iso, generate_uuid};

const CALL_SELECT_COLUMNS: &str = "id, conversation_id, room_name, call_type, status, \
    initiator_id, started_at, answered_at, ended_at, end_reason";

/// Participant entry inside a `ChatCallViewJson` payload.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatCallParticipantViewJson {
    pub user_id: Uuid,
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
    pub state: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub joined_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub left_at: Option<String>,
}

/// Viewer-tailored JSON DTO for a 1-1 or group LiveKit call returned by REST and SSE.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatCallViewJson {
    pub id: Uuid,
    pub conversation_id: Uuid,
    pub conversation_kind: String,
    pub conversation_title: String,
    pub room_name: String,
    pub call_type: String,
    pub status: String,
    pub initiator: ChatUserDirectoryJson,
    pub participants: Vec<ChatCallParticipantViewJson>,
    pub active_participant_count: usize,
    pub started_at: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub answered_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ended_at: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub end_reason: Option<String>,
}

/// Persistent row inside PostgreSQL `chat_calls`.
#[derive(Debug, Clone)]
pub struct ChatCallDoc {
    pub id: Uuid,
    pub conversation_id: Uuid,
    pub room_name: String,
    pub call_type: String,
    pub status: String,
    pub initiator_id: Uuid,
    pub started_at: DateTime<Utc>,
    pub answered_at: Option<DateTime<Utc>>,
    pub ended_at: Option<DateTime<Utc>>,
    pub end_reason: Option<String>,
}

/// Result of attempting to join an existing call by ID.
#[derive(Debug, Clone)]
pub enum JoinCallOutcome {
    Joined(Box<ChatCallDoc>),
    AlreadyEnded,
    NotFound,
}

/// Result of a state-mutating call transition (decline, leave, end, webhook).
#[derive(Debug, Clone)]
pub enum CallMutationOutcome {
    NotFound,
    AlreadyTerminal(ChatCallDoc),
    NoOp(ChatCallDoc),
    Updated(ChatCallDoc),
    Finalized(ChatCallDoc),
}

/// Origin of a participant leave transition (`POST /leave` vs LiveKit `participant_left` webhook).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CallLeaveSource {
    /// Explicit user hang-up via `POST /api/chat/calls/{callId}/leave`.
    Explicit,
    /// Passive LiveKit Server `participant_left` webhook (may reflect a transient network drop).
    Webhook,
}

/// Validate and normalize `callType` (`"audio"` or `"video"`, defaulting to `"audio"` when omitted).
pub fn parse_call_type(raw: Option<&str>) -> Result<&'static str, AppError> {
    match raw {
        None => Ok("audio"),
        Some(val) => match val.trim() {
            "audio" => Ok("audio"),
            "video" => Ok("video"),
            _ => Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "callType must be 'audio' or 'video'".to_string(),
            )),
        },
    }
}

/// Check whether a call status is still live (`'ringing'` or `'active'`).
pub fn is_live_call_status(status: &str) -> bool {
    matches!(status, "ringing" | "active")
}

/// Determine whether a joining participant should promote a `'ringing'` call to `'active'`.
pub fn should_promote_to_active(
    call_status: &str,
    initiator_id: Uuid,
    joining_user_id: Uuid,
    joined_count: usize,
) -> bool {
    call_status == "ringing" && (joining_user_id != initiator_id || joined_count >= 2)
}

/// Pure decision function for declining a call.
/// Returns `Some((new_status, end_reason))` if the call should transition to terminal, or `None` if it stays live.
pub fn decide_decline_outcome(
    call_status: &str,
    conv_kind: &str,
    remaining_invited: usize,
    remaining_joined: usize,
) -> Option<(&'static str, &'static str)> {
    if call_status != "ringing" {
        return None;
    }
    if conv_kind == "direct" {
        return Some(("declined", "declined"));
    }
    if remaining_invited == 0 && remaining_joined <= 1 {
        return Some(("declined", "declined"));
    }
    None
}

/// Pure decision function for explicit user leave (`POST /api/chat/calls/{callId}/leave`).
/// Returns `Some((new_status, end_reason))` if the call should transition to terminal, or `None` if it stays live.
pub fn decide_leave_outcome(
    call_status: &str,
    answered: bool,
    conv_kind: &str,
    initiator_id: Uuid,
    leaving_user_id: Uuid,
    remaining_joined: usize,
) -> Option<(&'static str, &'static str)> {
    if call_status == "ringing" && leaving_user_id == initiator_id {
        return Some(("missed", "cancelled"));
    }
    if conv_kind == "direct" && remaining_joined <= 1 {
        if answered || call_status == "active" {
            return Some(("ended", "completed"));
        }
        if remaining_joined == 0 {
            return Some(("missed", "cancelled"));
        }
        return None;
    }
    if remaining_joined == 0 {
        if answered || call_status == "active" {
            return Some(("ended", "completed"));
        }
        return Some(("missed", "cancelled"));
    }
    None
}

/// Pure decision function for a LiveKit `participant_left` webhook.
///
/// Transient mobile/network drops must NOT tear down a live 1-1 or group call while another
/// participant is still joined, nor kill a `'ringing'` call if the initiator briefly reconnects
/// before the callee answers (the 45s ringing reaper or LiveKit `room_finished` handles timeouts).
/// Finalizes only when an `'active'` call drops to zero remaining `'joined'` participants.
pub fn decide_webhook_leave_outcome(
    call_status: &str,
    remaining_joined: usize,
) -> Option<(&'static str, &'static str)> {
    if call_status == "active" && remaining_joined == 0 {
        return Some(("ended", "completed"));
    }
    None
}

/// Dispatch leave finalization decision based on `source` (`Explicit` hang-up vs LiveKit `Webhook`).
pub fn decide_leave_outcome_for_source(
    source: CallLeaveSource,
    call_status: &str,
    answered: bool,
    conv_kind: &str,
    initiator_id: Uuid,
    leaving_user_id: Uuid,
    remaining_joined: usize,
) -> Option<(&'static str, &'static str)> {
    match source {
        CallLeaveSource::Explicit => decide_leave_outcome(
            call_status,
            answered,
            conv_kind,
            initiator_id,
            leaving_user_id,
            remaining_joined,
        ),
        CallLeaveSource::Webhook => decide_webhook_leave_outcome(call_status, remaining_joined),
    }
}

/// Guard check for the ringing-timeout reaper after locking the call row.
/// Prevents overwriting a call that was concurrently promoted to `'active'` or already finalized.
pub fn should_reap_ringing_call(call_status: &str) -> bool {
    call_status == "ringing"
}

/// Guard check for the empty-active reaper after locking the call row.
/// Prevents closing a call that already ended or where a participant has since rejoined.
pub fn should_reap_empty_active_call(call_status: &str, joined_count: usize) -> bool {
    call_status == "active" && joined_count == 0
}

/// Pure decision function for explicitly ending a call via `POST /api/chat/calls/{callId}/end`.
pub fn decide_end_outcome(call_status: &str, answered: bool) -> (&'static str, &'static str) {
    if answered || call_status == "active" {
        ("ended", "completed")
    } else {
        ("missed", "cancelled")
    }
}

/// Pure authorization check for `POST /api/chat/calls/{callId}/end`.
/// Allowed for the call initiator, a group admin, or either member of a direct conversation.
pub fn can_end_call(
    conv_kind: &str,
    initiator_id: Uuid,
    caller_id: Uuid,
    caller_role: &str,
) -> bool {
    caller_id == initiator_id || conv_kind == "direct" || caller_role == "admin"
}

/// Format elapsed call duration as `MM:SS` (or `HH:MM:SS` if at least 1 hour).
pub fn format_call_duration(answered_at: DateTime<Utc>, ended_at: DateTime<Utc>) -> String {
    let total_secs = ended_at
        .signed_duration_since(answered_at)
        .num_seconds()
        .max(0);
    let hours = total_secs / 3600;
    let mins = (total_secs % 3600) / 60;
    let secs = total_secs % 60;
    if hours > 0 {
        format!("{hours:02}:{mins:02}:{secs:02}")
    } else {
        format!("{mins:02}:{secs:02}")
    }
}

/// Build the Vietnamese summary message persisted into `chat_messages` when a call ends.
pub fn format_call_summary_message(call: &ChatCallDoc) -> String {
    let prefix = if call.call_type == "video" {
        "📹 Cuộc gọi video"
    } else {
        "📞 Cuộc gọi thoại"
    };
    match call.status.as_str() {
        "ended" => match (call.answered_at, call.ended_at) {
            (Some(answered), Some(ended)) => {
                format!("{prefix} · {}", format_call_duration(answered, ended))
            }
            _ => format!("{prefix} đã kết thúc"),
        },
        "declined" => format!("{prefix} bị từ chối"),
        "missed" => format!("{prefix} nhỡ"),
        _ => format!("{prefix} đã kết thúc"),
    }
}

/// Resolve viewer-tailored `conversationTitle` identically to `ChatConversationDoc::to_view_json`.
pub fn resolve_viewer_conversation_title(
    conv: &ChatConversationDoc,
    viewer_user_id: Uuid,
    members: &[ChatParticipantJson],
) -> String {
    if conv.kind == "direct" {
        members
            .iter()
            .find(|m| m.id != viewer_user_id)
            .map(|p| {
                if p.full_name.trim().is_empty() {
                    p.username.clone()
                } else {
                    p.full_name.clone()
                }
            })
            .unwrap_or_else(|| conv.title.clone())
    } else {
        conv.title.clone()
    }
}

async fn count_participants_by_state_tx(
    tx: &Transaction<'_>,
    call_id: Uuid,
) -> Result<(usize, usize), AppError> {
    let row = tx
        .query_one(
            "SELECT \
                COUNT(*) FILTER (WHERE state = 'joined')::BIGINT AS joined_cnt, \
                COUNT(*) FILTER (WHERE state = 'invited')::BIGINT AS invited_cnt \
             FROM chat_call_participants \
             WHERE call_id = $1",
            &[&call_id],
        )
        .await?;
    let joined_i64: i64 = row.try_get("joined_cnt").unwrap_or(0);
    let invited_i64: i64 = row.try_get("invited_cnt").unwrap_or(0);
    Ok((
        usize::try_from(joined_i64).unwrap_or(0),
        usize::try_from(invited_i64).unwrap_or(0),
    ))
}

async fn upsert_participant_joined_tx(
    tx: &Transaction<'_>,
    call_id: Uuid,
    user_id: Uuid,
) -> Result<(), AppError> {
    tx.execute(
        "INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, left_at, updated_at) \
         VALUES ($1, $2, 'joined', clock_timestamp(), NULL, clock_timestamp()) \
         ON CONFLICT (call_id, user_id) DO UPDATE \
         SET state = 'joined', \
             joined_at = COALESCE(chat_call_participants.joined_at, clock_timestamp()), \
             left_at = NULL, \
             updated_at = clock_timestamp()",
        &[&call_id, &user_id],
    )
    .await?;
    Ok(())
}

async fn maybe_promote_call_tx(
    tx: &Transaction<'_>,
    call: ChatCallDoc,
    joining_user_id: Uuid,
) -> Result<ChatCallDoc, AppError> {
    let (joined_cnt, _) = count_participants_by_state_tx(tx, call.id).await?;
    if !should_promote_to_active(&call.status, call.initiator_id, joining_user_id, joined_cnt) {
        let touch_sql = format!(
            "UPDATE chat_calls SET updated_at = clock_timestamp() WHERE id = $1 RETURNING {CALL_SELECT_COLUMNS}"
        );
        let row = tx.query_opt(&touch_sql, &[&call.id]).await?;
        return Ok(row.as_ref().map(ChatCallDoc::from_row).unwrap_or(call));
    }

    let sql = format!(
        "UPDATE chat_calls \
         SET status = 'active', \
             answered_at = COALESCE(answered_at, clock_timestamp()), \
             updated_at = clock_timestamp() \
         WHERE id = $1 AND status = 'ringing' \
         RETURNING {CALL_SELECT_COLUMNS}"
    );
    let row = tx.query_opt(&sql, &[&call.id]).await?;
    Ok(row.as_ref().map(ChatCallDoc::from_row).unwrap_or(call))
}

async fn finalize_call_in_tx(
    tx: &Transaction<'_>,
    call_id: Uuid,
    target_status: &str,
    end_reason: &str,
) -> Result<Option<ChatCallDoc>, AppError> {
    let sql = format!(
        "UPDATE chat_calls \
         SET status = $2, \
             ended_at = clock_timestamp(), \
             end_reason = $3, \
             updated_at = clock_timestamp() \
         WHERE id = $1 \
           AND status IN ('ringing', 'active') \
         RETURNING {CALL_SELECT_COLUMNS}"
    );
    let row = tx
        .query_opt(&sql, &[&call_id, &target_status, &end_reason])
        .await?;
    let Some(row) = row else {
        return Ok(None);
    };
    let doc = ChatCallDoc::from_row(&row);

    tx.execute(
        "UPDATE chat_call_participants \
         SET state = 'left', \
             left_at = COALESCE(left_at, clock_timestamp()), \
             updated_at = clock_timestamp() \
         WHERE call_id = $1 AND state = 'joined'",
        &[&call_id],
    )
    .await?;

    tx.execute(
        "UPDATE chat_call_participants \
         SET state = 'missed', \
             updated_at = clock_timestamp() \
         WHERE call_id = $1 AND state = 'invited'",
        &[&call_id],
    )
    .await?;

    Ok(Some(doc))
}

impl ChatCallDoc {
    /// Decode a PostgreSQL `chat_calls` row without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get("id").unwrap_or_else(|_| Uuid::nil()),
            conversation_id: row
                .try_get("conversation_id")
                .unwrap_or_else(|_| Uuid::nil()),
            room_name: row.try_get("room_name").unwrap_or_default(),
            call_type: row
                .try_get("call_type")
                .unwrap_or_else(|_| "audio".to_string()),
            status: row
                .try_get("status")
                .unwrap_or_else(|_| "ended".to_string()),
            initiator_id: row.try_get("initiator_id").unwrap_or_else(|_| Uuid::nil()),
            started_at: row.try_get("started_at").unwrap_or(DateTime::UNIX_EPOCH),
            answered_at: row.try_get("answered_at").ok().flatten(),
            ended_at: row.try_get("ended_at").ok().flatten(),
            end_reason: row.try_get("end_reason").ok().flatten(),
        }
    }

    /// Build a viewer-tailored `ChatCallViewJson` DTO.
    pub fn to_view_json(
        &self,
        conv: &ChatConversationDoc,
        viewer_user_id: Uuid,
        conv_members: &[ChatParticipantJson],
        participants: &[ChatCallParticipantViewJson],
        initiator_fallback: Option<&ChatUserDirectoryJson>,
    ) -> ChatCallViewJson {
        let conversation_title =
            resolve_viewer_conversation_title(conv, viewer_user_id, conv_members);

        let initiator = conv_members
            .iter()
            .find(|m| m.id == self.initiator_id)
            .map(|m| ChatUserDirectoryJson {
                id: m.id,
                username: m.username.clone(),
                full_name: m.full_name.clone(),
                avatar_url: sanitize_image_url(&m.avatar_url),
                is_online: m.is_online,
                last_seen_at: m.last_seen_at.clone(),
                online_clients: m.online_clients.clone(),
            })
            .or_else(|| {
                participants
                    .iter()
                    .find(|p| p.user_id == self.initiator_id)
                    .map(|p| ChatUserDirectoryJson {
                        id: p.user_id,
                        username: p.username.clone(),
                        full_name: p.full_name.clone(),
                        avatar_url: sanitize_image_url(&p.avatar_url),
                        is_online: false,
                        last_seen_at: None,
                        online_clients: Vec::new(),
                    })
            })
            .or_else(|| initiator_fallback.cloned())
            .unwrap_or_else(|| ChatUserDirectoryJson {
                id: self.initiator_id,
                username: String::new(),
                full_name: String::new(),
                avatar_url: String::new(),
                is_online: false,
                last_seen_at: None,
                online_clients: Vec::new(),
            });

        let active_participant_count = participants.iter().filter(|p| p.state == "joined").count();

        ChatCallViewJson {
            id: self.id,
            conversation_id: self.conversation_id,
            conversation_kind: conv.kind.clone(),
            conversation_title,
            room_name: self.room_name.clone(),
            call_type: self.call_type.clone(),
            status: self.status.clone(),
            initiator,
            participants: participants.to_vec(),
            active_participant_count,
            started_at: format_js_iso(self.started_at),
            answered_at: self.answered_at.map(format_js_iso),
            ended_at: self.ended_at.map(format_js_iso),
            end_reason: self.end_reason.clone(),
        }
    }

    /// Find a call by UUID `id` using an existing DB client.
    pub async fn find_by_id_client(
        client: &impl GenericClient,
        call_id: Uuid,
    ) -> Result<Option<Self>, AppError> {
        let sql = format!("SELECT {CALL_SELECT_COLUMNS} FROM chat_calls WHERE id = $1 LIMIT 1");
        let row = client.query_opt(&sql, &[&call_id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find a call by LiveKit `room_name` using an existing DB client.
    pub async fn find_by_room_name_client(
        client: &impl GenericClient,
        room_name: &str,
    ) -> Result<Option<Self>, AppError> {
        let sql =
            format!("SELECT {CALL_SELECT_COLUMNS} FROM chat_calls WHERE room_name = $1 LIMIT 1");
        let row = client.query_opt(&sql, &[&room_name]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find the live (`'ringing'` or `'active'`) call in `conversation_id`, if any.
    pub async fn find_live_for_conversation_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
    ) -> Result<Option<Self>, AppError> {
        let sql = format!(
            "SELECT {CALL_SELECT_COLUMNS} \
             FROM chat_calls \
             WHERE conversation_id = $1 AND status IN ('ringing', 'active') \
             ORDER BY started_at DESC, id DESC \
             LIMIT 1"
        );
        let row = client.query_opt(&sql, &[&conversation_id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// List all live (`'ringing'` or `'active'`) calls across conversations where `user_id` is a member.
    pub async fn list_live_for_user_client(
        client: &impl GenericClient,
        user_id: Uuid,
    ) -> Result<Vec<(Self, ChatConversationDoc)>, AppError> {
        let rows = client
            .query(
                "SELECT \
                    cc.id, cc.conversation_id, cc.room_name, cc.call_type, cc.status, \
                    cc.initiator_id, cc.started_at, cc.answered_at, cc.ended_at, cc.end_reason, \
                    conv.kind AS conv_kind, conv.title AS conv_title, \
                    conv.avatar_url AS conv_avatar_url, \
                    conv.last_message_preview AS conv_last_message_preview, \
                    conv.last_message_sender_id AS conv_last_message_sender_id, \
                    conv.last_message_at AS conv_last_message_at, \
                    conv.created_at AS conv_created_at, \
                    conv.updated_at AS conv_updated_at \
                 FROM chat_calls cc \
                 JOIN chat_conversations conv ON conv.id = cc.conversation_id \
                 JOIN chat_members cm ON cm.conversation_id = cc.conversation_id AND cm.user_id = $1 \
                 WHERE cc.status IN ('ringing', 'active') \
                 ORDER BY cc.started_at DESC, cc.id DESC",
                &[&user_id],
            )
            .await?;

        let mut results = Vec::with_capacity(rows.len());
        for row in rows {
            let call = Self::from_row(&row);
            let conv = ChatConversationDoc {
                id: call.conversation_id,
                kind: row.try_get("conv_kind").unwrap_or_default(),
                title: row.try_get("conv_title").unwrap_or_default(),
                avatar_url: row.try_get("conv_avatar_url").unwrap_or_default(),
                last_message_preview: row.try_get("conv_last_message_preview").unwrap_or_default(),
                last_message_sender_id: row.try_get("conv_last_message_sender_id").ok().flatten(),
                last_message_at: row
                    .try_get("conv_last_message_at")
                    .unwrap_or(DateTime::UNIX_EPOCH),
                created_at: row
                    .try_get("conv_created_at")
                    .unwrap_or(DateTime::UNIX_EPOCH),
                updated_at: row
                    .try_get("conv_updated_at")
                    .unwrap_or(DateTime::UNIX_EPOCH),
            };
            results.push((call, conv));
        }
        Ok(results)
    }

    /// Batch-fetch participants (joined with `users`) for a slice of call IDs.
    pub async fn list_participants_for_calls_client(
        client: &impl GenericClient,
        call_ids: &[Uuid],
    ) -> Result<HashMap<Uuid, Vec<ChatCallParticipantViewJson>>, AppError> {
        if call_ids.is_empty() {
            return Ok(HashMap::new());
        }
        let rows = client
            .query(
                "SELECT p.call_id, p.user_id, p.state, p.joined_at, p.left_at, \
                        u.username, u.full_name, u.avatar_image_url \
                 FROM chat_call_participants p \
                 JOIN users u ON u.id = p.user_id \
                 WHERE p.call_id = ANY($1) \
                 ORDER BY (p.state = 'joined') DESC, p.joined_at ASC NULLS LAST, p.updated_at ASC, p.user_id ASC",
                &[&call_ids],
            )
            .await?;

        let mut grouped: HashMap<Uuid, Vec<ChatCallParticipantViewJson>> = HashMap::new();
        for row in rows {
            let call_id: Uuid = row.try_get("call_id").unwrap_or_else(|_| Uuid::nil());
            let user_id: Uuid = row.try_get("user_id").unwrap_or_else(|_| Uuid::nil());
            let state: String = row
                .try_get("state")
                .unwrap_or_else(|_| "invited".to_string());
            let joined_at: Option<DateTime<Utc>> = row.try_get("joined_at").ok().flatten();
            let left_at: Option<DateTime<Utc>> = row.try_get("left_at").ok().flatten();
            let username: String = row.try_get("username").unwrap_or_default();
            let raw_full_name: String = row.try_get("full_name").unwrap_or_default();
            let full_name = if raw_full_name.trim().is_empty() {
                username.clone()
            } else {
                raw_full_name
            };
            let raw_avatar: Option<String> = row.try_get("avatar_image_url").ok().flatten();

            grouped
                .entry(call_id)
                .or_default()
                .push(ChatCallParticipantViewJson {
                    user_id,
                    username,
                    full_name,
                    avatar_url: sanitize_image_url(raw_avatar.as_deref().unwrap_or("")),
                    state,
                    joined_at: joined_at.map(format_js_iso),
                    left_at: left_at.map(format_js_iso),
                });
        }
        Ok(grouped)
    }

    /// Look up a user's membership role in `conversation_id` (`None` if not a member).
    pub async fn get_member_role_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
        user_id: Uuid,
    ) -> Result<Option<String>, AppError> {
        let row = client
            .query_opt(
                "SELECT role FROM chat_members WHERE conversation_id = $1 AND user_id = $2 LIMIT 1",
                &[&conversation_id, &user_id],
            )
            .await?;
        Ok(row.map(|r| r.try_get("role").unwrap_or_else(|_| "member".to_string())))
    }

    /// Atomically start a new ringing call or join an existing live call in `conversation_id`.
    /// Returns `(call, joined_existing)`.
    pub async fn start_or_join_client(
        client: &mut Object,
        conversation_id: Uuid,
        caller_id: Uuid,
        call_type: &str,
    ) -> Result<(Self, bool), AppError> {
        let tx = client.transaction().await?;

        // Lock conversation row to serialize concurrent start requests on the same conversation.
        let locked = tx
            .query_opt(
                "SELECT id FROM chat_conversations WHERE id = $1 FOR UPDATE",
                &[&conversation_id],
            )
            .await?;
        if locked.is_none() {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Conversation not found".to_string(),
            ));
        }

        let live_sql = format!(
            "SELECT {CALL_SELECT_COLUMNS} \
             FROM chat_calls \
             WHERE conversation_id = $1 AND status IN ('ringing', 'active') \
             LIMIT 1 \
             FOR UPDATE"
        );
        if let Some(existing_row) = tx.query_opt(&live_sql, &[&conversation_id]).await? {
            let existing = Self::from_row(&existing_row);
            upsert_participant_joined_tx(&tx, existing.id, caller_id).await?;
            let updated = maybe_promote_call_tx(&tx, existing, caller_id).await?;
            tx.commit().await?;
            return Ok((updated, true));
        }

        let call_id = generate_uuid();
        let room_name = room_name_for_call(call_id);
        let insert_sql = format!(
            "INSERT INTO chat_calls ( \
                id, conversation_id, room_name, call_type, status, initiator_id, \
                started_at, created_at, updated_at \
             ) VALUES ( \
                $1, $2, $3, $4, 'ringing', $5, \
                clock_timestamp(), clock_timestamp(), clock_timestamp() \
             ) \
             ON CONFLICT (conversation_id) WHERE status IN ('ringing', 'active') DO NOTHING \
             RETURNING {CALL_SELECT_COLUMNS}"
        );
        let inserted = tx
            .query_opt(
                &insert_sql,
                &[
                    &call_id,
                    &conversation_id,
                    &room_name,
                    &call_type,
                    &caller_id,
                ],
            )
            .await?;

        if let Some(row) = inserted {
            let created = Self::from_row(&row);
            upsert_participant_joined_tx(&tx, created.id, caller_id).await?;
            tx.execute(
                "INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, left_at, updated_at) \
                 SELECT $1, cm.user_id, 'invited', NULL, NULL, clock_timestamp() \
                 FROM chat_members cm \
                 WHERE cm.conversation_id = $2 AND cm.user_id <> $3 \
                 ON CONFLICT (call_id, user_id) DO NOTHING",
                &[&created.id, &conversation_id, &caller_id],
            )
            .await?;
            tx.commit().await?;
            return Ok((created, false));
        }

        // Defense-in-depth fallback if partial unique index caught a concurrent insert.
        let Some(existing_row) = tx.query_opt(&live_sql, &[&conversation_id]).await? else {
            return Err(AppError::Internal(
                "Live call lookup failed after partial unique conflict".to_string(),
            ));
        };
        let existing = Self::from_row(&existing_row);
        upsert_participant_joined_tx(&tx, existing.id, caller_id).await?;
        let updated = maybe_promote_call_tx(&tx, existing, caller_id).await?;
        tx.commit().await?;
        Ok((updated, true))
    }

    /// Atomically mark `caller_id` joined on an existing live call (or return `AlreadyEnded`).
    pub async fn join_existing_client(
        client: &mut Object,
        call_id: Uuid,
        caller_id: Uuid,
    ) -> Result<JoinCallOutcome, AppError> {
        let tx = client.transaction().await?;
        let lock_sql =
            format!("SELECT {CALL_SELECT_COLUMNS} FROM chat_calls WHERE id = $1 FOR UPDATE");
        let Some(row) = tx.query_opt(&lock_sql, &[&call_id]).await? else {
            return Ok(JoinCallOutcome::NotFound);
        };
        let call = Self::from_row(&row);
        if !is_live_call_status(&call.status) {
            return Ok(JoinCallOutcome::AlreadyEnded);
        }

        upsert_participant_joined_tx(&tx, call.id, caller_id).await?;
        let updated = maybe_promote_call_tx(&tx, call, caller_id).await?;
        tx.commit().await?;
        Ok(JoinCallOutcome::Joined(Box::new(updated)))
    }

    /// Atomically record `caller_id` declining `call_id` and finalize the call when appropriate.
    pub async fn decline_client(
        client: &mut Object,
        call_id: Uuid,
        conv_kind: &str,
        caller_id: Uuid,
    ) -> Result<CallMutationOutcome, AppError> {
        let tx = client.transaction().await?;
        let lock_sql =
            format!("SELECT {CALL_SELECT_COLUMNS} FROM chat_calls WHERE id = $1 FOR UPDATE");
        let Some(row) = tx.query_opt(&lock_sql, &[&call_id]).await? else {
            return Ok(CallMutationOutcome::NotFound);
        };
        let call = Self::from_row(&row);
        if !is_live_call_status(&call.status) {
            return Ok(CallMutationOutcome::AlreadyTerminal(call));
        }

        tx.execute(
            "INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, left_at, updated_at) \
             VALUES ($1, $2, 'declined', NULL, NULL, clock_timestamp()) \
             ON CONFLICT (call_id, user_id) DO UPDATE \
             SET state = 'declined', \
                 left_at = CASE \
                     WHEN chat_call_participants.state = 'joined' THEN clock_timestamp() \
                     ELSE chat_call_participants.left_at \
                 END, \
                 updated_at = clock_timestamp()",
            &[&call.id, &caller_id],
        )
        .await?;

        let (joined_cnt, invited_cnt) = count_participants_by_state_tx(&tx, call.id).await?;
        if let Some((new_status, end_reason)) =
            decide_decline_outcome(&call.status, conv_kind, invited_cnt, joined_cnt)
            && let Some(finalized) =
                finalize_call_in_tx(&tx, call.id, new_status, end_reason).await?
        {
            tx.commit().await?;
            return Ok(CallMutationOutcome::Finalized(finalized));
        }

        let touch_sql = format!(
            "UPDATE chat_calls SET updated_at = clock_timestamp() WHERE id = $1 RETURNING {CALL_SELECT_COLUMNS}"
        );
        let updated_row = tx.query_opt(&touch_sql, &[&call.id]).await?;
        let updated = updated_row.as_ref().map(Self::from_row).unwrap_or(call);
        tx.commit().await?;
        Ok(CallMutationOutcome::Updated(updated))
    }

    /// Atomically record `user_id` leaving `call_id` and finalize the call when appropriate.
    ///
    /// - `CallLeaveSource::Explicit` (`POST /api/chat/calls/{callId}/leave`): upserts `'left'`
    ///   and applies `decide_leave_outcome` (immediately ends direct calls when `remaining_joined <= 1`
    ///   and cancels ringing calls when the initiator hangs up).
    /// - `CallLeaveSource::Webhook` (LiveKit `participant_left`): updates `'left'` only if the user
    ///   was currently `'joined'` (otherwise `NoOp`) and applies `decide_webhook_leave_outcome` so
    ///   transient disconnects keep ringing and 1-1/group active calls alive while peers can reconnect.
    pub async fn leave_client(
        client: &mut Object,
        call_id: Uuid,
        conv_kind: &str,
        user_id: Uuid,
        source: CallLeaveSource,
    ) -> Result<CallMutationOutcome, AppError> {
        let tx = client.transaction().await?;
        let lock_sql =
            format!("SELECT {CALL_SELECT_COLUMNS} FROM chat_calls WHERE id = $1 FOR UPDATE");
        let Some(row) = tx.query_opt(&lock_sql, &[&call_id]).await? else {
            return Ok(CallMutationOutcome::NotFound);
        };
        let call = Self::from_row(&row);
        if !is_live_call_status(&call.status) {
            return Ok(CallMutationOutcome::AlreadyTerminal(call));
        }

        match source {
            CallLeaveSource::Webhook => {
                let affected = tx
                    .execute(
                        "UPDATE chat_call_participants \
                         SET state = 'left', \
                             left_at = clock_timestamp(), \
                             updated_at = clock_timestamp() \
                         WHERE call_id = $1 AND user_id = $2 AND state = 'joined'",
                        &[&call.id, &user_id],
                    )
                    .await?;
                if affected == 0 {
                    tx.commit().await?;
                    return Ok(CallMutationOutcome::NoOp(call));
                }
            }
            CallLeaveSource::Explicit => {
                tx.execute(
                    "INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, left_at, updated_at) \
                     VALUES ($1, $2, 'left', NULL, clock_timestamp(), clock_timestamp()) \
                     ON CONFLICT (call_id, user_id) DO UPDATE \
                     SET state = 'left', \
                         left_at = clock_timestamp(), \
                         updated_at = clock_timestamp()",
                    &[&call.id, &user_id],
                )
                .await?;
            }
        }

        let (remaining_joined, _) = count_participants_by_state_tx(&tx, call.id).await?;
        if let Some((new_status, end_reason)) = decide_leave_outcome_for_source(
            source,
            &call.status,
            call.answered_at.is_some(),
            conv_kind,
            call.initiator_id,
            user_id,
            remaining_joined,
        ) && let Some(finalized) =
            finalize_call_in_tx(&tx, call.id, new_status, end_reason).await?
        {
            tx.commit().await?;
            return Ok(CallMutationOutcome::Finalized(finalized));
        }

        let touch_sql = format!(
            "UPDATE chat_calls SET updated_at = clock_timestamp() WHERE id = $1 RETURNING {CALL_SELECT_COLUMNS}"
        );
        let updated_row = tx.query_opt(&touch_sql, &[&call.id]).await?;
        let updated = updated_row.as_ref().map(Self::from_row).unwrap_or(call);
        tx.commit().await?;
        Ok(CallMutationOutcome::Updated(updated))
    }

    /// Atomically end a live call on explicit user request (`POST /api/chat/calls/{callId}/end`).
    pub async fn end_client(
        client: &mut Object,
        call_id: Uuid,
    ) -> Result<CallMutationOutcome, AppError> {
        let tx = client.transaction().await?;
        let lock_sql =
            format!("SELECT {CALL_SELECT_COLUMNS} FROM chat_calls WHERE id = $1 FOR UPDATE");
        let Some(row) = tx.query_opt(&lock_sql, &[&call_id]).await? else {
            return Ok(CallMutationOutcome::NotFound);
        };
        let call = Self::from_row(&row);
        if !is_live_call_status(&call.status) {
            return Ok(CallMutationOutcome::AlreadyTerminal(call));
        }

        let (new_status, end_reason) = decide_end_outcome(&call.status, call.answered_at.is_some());
        if let Some(finalized) = finalize_call_in_tx(&tx, call.id, new_status, end_reason).await? {
            tx.commit().await?;
            return Ok(CallMutationOutcome::Finalized(finalized));
        }

        tx.commit().await?;
        Ok(CallMutationOutcome::AlreadyTerminal(call))
    }

    /// Atomically finish a live call when LiveKit emits a `room_finished` webhook.
    pub async fn finish_from_webhook_client(
        client: &mut Object,
        call_id: Uuid,
    ) -> Result<CallMutationOutcome, AppError> {
        let tx = client.transaction().await?;
        let lock_sql =
            format!("SELECT {CALL_SELECT_COLUMNS} FROM chat_calls WHERE id = $1 FOR UPDATE");
        let Some(row) = tx.query_opt(&lock_sql, &[&call_id]).await? else {
            return Ok(CallMutationOutcome::NotFound);
        };
        let call = Self::from_row(&row);
        if !is_live_call_status(&call.status) {
            return Ok(CallMutationOutcome::AlreadyTerminal(call));
        }

        let (new_status, end_reason) = if call.answered_at.is_some() || call.status == "active" {
            ("ended", "completed")
        } else {
            ("missed", "timeout")
        };

        if let Some(finalized) = finalize_call_in_tx(&tx, call.id, new_status, end_reason).await? {
            tx.commit().await?;
            return Ok(CallMutationOutcome::Finalized(finalized));
        }

        tx.commit().await?;
        Ok(CallMutationOutcome::AlreadyTerminal(call))
    }

    /// Atomically reap a stale `'ringing'` call only if, after locking the row `FOR UPDATE`,
    /// it is still `'ringing'` and older than `ringing_timeout_secs`.
    /// Prevents racing with a concurrent answer (`POST /join`) promoting the call to `'active'`.
    pub async fn reap_stale_ringing_client(
        client: &mut Object,
        call_id: Uuid,
        ringing_timeout_secs: i64,
    ) -> Result<Option<Self>, AppError> {
        let tx = client.transaction().await?;
        let lock_sql =
            format!("SELECT {CALL_SELECT_COLUMNS} FROM chat_calls WHERE id = $1 FOR UPDATE");
        let Some(row) = tx.query_opt(&lock_sql, &[&call_id]).await? else {
            return Ok(None);
        };
        let call = Self::from_row(&row);
        if !should_reap_ringing_call(&call.status) {
            return Ok(None);
        }
        let still_stale = tx
            .query_opt(
                "SELECT 1 FROM chat_calls \
                 WHERE id = $1 \
                   AND status = 'ringing' \
                   AND started_at < clock_timestamp() - make_interval(secs => $2::double precision)",
                &[&call.id, &(ringing_timeout_secs as f64)],
            )
            .await?
            .is_some();
        if !still_stale {
            return Ok(None);
        }
        let finalized = finalize_call_in_tx(&tx, call.id, "missed", "timeout").await?;
        tx.commit().await?;
        Ok(finalized)
    }

    /// Atomically reap a zombie empty `'active'` call only if, after locking the row `FOR UPDATE`,
    /// it is still `'active'`, has zero `'joined'` participants, and remains older than `empty_timeout_secs`.
    /// Prevents closing a call when a dropped peer reconnects right as the reaper sweeps.
    pub async fn reap_stale_empty_active_client(
        client: &mut Object,
        call_id: Uuid,
        empty_timeout_secs: i64,
    ) -> Result<Option<Self>, AppError> {
        let tx = client.transaction().await?;
        let lock_sql =
            format!("SELECT {CALL_SELECT_COLUMNS} FROM chat_calls WHERE id = $1 FOR UPDATE");
        let Some(row) = tx.query_opt(&lock_sql, &[&call_id]).await? else {
            return Ok(None);
        };
        let call = Self::from_row(&row);
        let (joined_cnt, _) = count_participants_by_state_tx(&tx, call.id).await?;
        if !should_reap_empty_active_call(&call.status, joined_cnt) {
            return Ok(None);
        }
        let still_stale = tx
            .query_opt(
                "SELECT 1 FROM chat_calls cc \
                 WHERE cc.id = $1 \
                   AND cc.status = 'active' \
                   AND COALESCE( \
                       (SELECT MAX(p.left_at) FROM chat_call_participants p WHERE p.call_id = cc.id), \
                       cc.updated_at \
                   ) < clock_timestamp() - make_interval(secs => $2::double precision)",
                &[&call.id, &(empty_timeout_secs as f64)],
            )
            .await?
            .is_some();
        if !still_stale {
            return Ok(None);
        }
        let finalized = finalize_call_in_tx(&tx, call.id, "ended", "empty_timeout").await?;
        tx.commit().await?;
        Ok(finalized)
    }

    /// Find `'ringing'` calls older than `ringing_timeout_secs` seconds.
    pub async fn list_stale_ringing_ids_client(
        client: &impl GenericClient,
        ringing_timeout_secs: i64,
    ) -> Result<Vec<Uuid>, AppError> {
        let rows = client
            .query(
                "SELECT id FROM chat_calls \
                 WHERE status = 'ringing' \
                   AND started_at < clock_timestamp() - make_interval(secs => $1::double precision) \
                 ORDER BY started_at ASC \
                 LIMIT 50",
                &[&(ringing_timeout_secs as f64)],
            )
            .await?;
        Ok(rows
            .into_iter()
            .filter_map(|r| r.try_get::<_, Uuid>("id").ok())
            .collect())
    }

    /// Find zombie `'active'` calls with zero `'joined'` participants for longer than `empty_timeout_secs`.
    pub async fn list_stale_empty_active_ids_client(
        client: &impl GenericClient,
        empty_timeout_secs: i64,
    ) -> Result<Vec<Uuid>, AppError> {
        let rows = client
            .query(
                "SELECT cc.id FROM chat_calls cc \
                 WHERE cc.status = 'active' \
                   AND NOT EXISTS ( \
                       SELECT 1 FROM chat_call_participants p \
                       WHERE p.call_id = cc.id AND p.state = 'joined' \
                   ) \
                   AND COALESCE( \
                       (SELECT MAX(p.left_at) FROM chat_call_participants p WHERE p.call_id = cc.id), \
                       cc.updated_at \
                   ) < clock_timestamp() - make_interval(secs => $1::double precision) \
                 ORDER BY cc.updated_at ASC \
                 LIMIT 50",
                &[&(empty_timeout_secs as f64)],
            )
            .await?;
        Ok(rows
            .into_iter()
            .filter_map(|r| r.try_get::<_, Uuid>("id").ok())
            .collect())
    }
}

#[cfg(test)]
mod tests {
    use axum::response::IntoResponse;

    use super::*;

    fn sample_call_doc(
        call_type: &str,
        status: &str,
        answered_at: Option<DateTime<Utc>>,
        ended_at: Option<DateTime<Utc>>,
        end_reason: Option<&str>,
    ) -> ChatCallDoc {
        let base =
            DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_00aa);
        ChatCallDoc {
            id,
            conversation_id: Uuid::from_u128(10),
            room_name: room_name_for_call(id),
            call_type: call_type.to_string(),
            status: status.to_string(),
            initiator_id: Uuid::from_u128(1),
            started_at: base,
            answered_at,
            ended_at,
            end_reason: end_reason.map(str::to_string),
        }
    }

    #[test]
    fn parse_call_type_defaults_to_audio_and_rejects_invalid() {
        assert_eq!(parse_call_type(None).ok(), Some("audio"));
        assert_eq!(parse_call_type(Some("audio")).ok(), Some("audio"));
        assert_eq!(parse_call_type(Some(" video ")).ok(), Some("video"));

        for invalid in ["", "screen", "AUDIO", "voice"] {
            let err = parse_call_type(Some(invalid));
            assert!(err.is_err(), "expected 400 for {invalid:?}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }
    }

    #[test]
    fn call_state_machine_decisions_match_contract() {
        let init = Uuid::from_u128(1);
        let peer = Uuid::from_u128(2);

        // Promotion: ringing -> active when non-initiator joins or >=2 joined.
        assert!(!should_promote_to_active("ringing", init, init, 1));
        assert!(should_promote_to_active("ringing", init, peer, 1));
        assert!(should_promote_to_active("ringing", init, init, 2));
        assert!(!should_promote_to_active("active", init, peer, 2));

        // Decline: direct while ringing -> declined; active stays live.
        assert_eq!(
            decide_decline_outcome("ringing", "direct", 0, 1),
            Some(("declined", "declined"))
        );
        assert_eq!(decide_decline_outcome("active", "direct", 0, 1), None);

        // Decline: group while ringing stays live while other invitees remain; declines when none remain.
        assert_eq!(decide_decline_outcome("ringing", "group", 1, 1), None);
        assert_eq!(decide_decline_outcome("ringing", "group", 0, 2), None);
        assert_eq!(
            decide_decline_outcome("ringing", "group", 0, 1),
            Some(("declined", "declined"))
        );

        // Leave: initiator cancels ringing call -> missed/cancelled.
        assert_eq!(
            decide_leave_outcome("ringing", false, "direct", init, init, 0),
            Some(("missed", "cancelled"))
        );
        assert_eq!(
            decide_leave_outcome("ringing", false, "group", init, init, 0),
            Some(("missed", "cancelled"))
        );

        // Leave: direct active with <= 1 remaining -> ended/completed.
        assert_eq!(
            decide_leave_outcome("active", true, "direct", init, peer, 1),
            Some(("ended", "completed"))
        );
        assert_eq!(
            decide_leave_outcome("active", true, "direct", init, init, 1),
            Some(("ended", "completed"))
        );

        // Leave: group stays live while >= 1 joined; ends when 0 joined.
        assert_eq!(
            decide_leave_outcome("active", true, "group", init, peer, 2),
            None
        );
        assert_eq!(
            decide_leave_outcome("active", true, "group", init, peer, 1),
            None
        );
        assert_eq!(
            decide_leave_outcome("active", true, "group", init, init, 0),
            Some(("ended", "completed"))
        );
        assert_eq!(
            decide_leave_outcome("ringing", false, "group", init, peer, 0),
            Some(("missed", "cancelled"))
        );

        // Explicit end authorization & outcomes.
        assert!(can_end_call("direct", init, peer, "member"));
        assert!(can_end_call("group", init, init, "member"));
        assert!(can_end_call("group", init, peer, "admin"));
        assert!(!can_end_call("group", init, peer, "member"));
        assert_eq!(decide_end_outcome("active", true), ("ended", "completed"));
        assert_eq!(
            decide_end_outcome("ringing", false),
            ("missed", "cancelled")
        );
    }

    #[test]
    fn explicit_leave_vs_webhook_participant_left_resilience_contract() {
        let init = Uuid::from_u128(1);
        let peer = Uuid::from_u128(2);

        // 1. Explicit POST /leave on 1-1 active call finalizes immediately ("ended").
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Explicit,
                "active",
                true,
                "direct",
                init,
                peer,
                1,
            ),
            Some(("ended", "completed"))
        );
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Explicit,
                "active",
                true,
                "direct",
                init,
                init,
                1,
            ),
            Some(("ended", "completed"))
        );
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Explicit,
                "active",
                true,
                "direct",
                init,
                init,
                0,
            ),
            Some(("ended", "completed"))
        );
        // Explicit initiator hang-up during ringing cancels immediately.
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Explicit,
                "ringing",
                false,
                "direct",
                init,
                init,
                0,
            ),
            Some(("missed", "cancelled"))
        );

        // 2. LiveKit participant_left webhook on 1-1 active call with remaining_joined == 1
        // returns None (so leave_client yields Updated, keeping call live for seamless reconnect!).
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Webhook,
                "active",
                true,
                "direct",
                init,
                peer,
                1,
            ),
            None
        );
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Webhook,
                "active",
                true,
                "direct",
                init,
                init,
                1,
            ),
            None
        );
        // Same for group active call while >= 1 participant remains joined.
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Webhook,
                "active",
                true,
                "group",
                init,
                peer,
                2,
            ),
            None
        );
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Webhook,
                "active",
                true,
                "group",
                init,
                peer,
                1,
            ),
            None
        );

        // 3. LiveKit participant_left webhook when remaining_joined == 0 on an active call
        // finalizes cleanly ("ended" / "completed") for both direct and group calls.
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Webhook,
                "active",
                true,
                "direct",
                init,
                peer,
                0,
            ),
            Some(("ended", "completed"))
        );
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Webhook,
                "active",
                true,
                "group",
                init,
                init,
                0,
            ),
            Some(("ended", "completed"))
        );

        // 4. LiveKit participant_left webhook during ringing NEVER prematurely kills the call
        // (even if initiator drops to remaining_joined == 0 while reconnecting).
        for conv_kind in ["direct", "group"] {
            for leaving in [init, peer] {
                for remaining in [0usize, 1, 2] {
                    assert_eq!(
                        decide_leave_outcome_for_source(
                            CallLeaveSource::Webhook,
                            "ringing",
                            false,
                            conv_kind,
                            init,
                            leaving,
                            remaining,
                        ),
                        None,
                        "webhook participant_left must not kill ringing call \
                         (kind={conv_kind}, remaining={remaining})"
                    );
                }
            }
        }

        // Terminal statuses never produce a new finalization decision.
        for terminal in ["ended", "missed", "declined"] {
            assert_eq!(decide_webhook_leave_outcome(terminal, 0), None);
        }
    }

    #[test]
    fn reaper_guards_and_rejoin_promotion_prevent_race_conditions() {
        let init = Uuid::from_u128(1);
        let peer = Uuid::from_u128(2);

        // Ringing reaper only finalizes if call is still ringing after locking FOR UPDATE.
        assert!(should_reap_ringing_call("ringing"));
        assert!(!should_reap_ringing_call("active"));
        assert!(!should_reap_ringing_call("ended"));
        assert!(!should_reap_ringing_call("missed"));
        assert!(!should_reap_ringing_call("declined"));

        // Empty active reaper only finalizes if still active AND zero participants are joined.
        assert!(should_reap_empty_active_call("active", 0));
        assert!(!should_reap_empty_active_call("active", 1));
        assert!(!should_reap_empty_active_call("active", 2));
        assert!(!should_reap_empty_active_call("ringing", 0));
        assert!(!should_reap_empty_active_call("ended", 0));

        // Initiator reconnecting after transient drop during ringing does not falsely answer call;
        // callee answering while initiator is momentarily dropped still promotes to active.
        assert!(!should_promote_to_active("ringing", init, init, 1));
        assert!(should_promote_to_active("ringing", init, peer, 1));
        assert!(!should_promote_to_active("active", init, peer, 2));
    }

    #[test]
    fn format_call_summary_messages_have_no_dashes_and_exact_vietnamese_copy() {
        let t0 = DateTime::from_timestamp(1_764_694_766, 0).unwrap_or(DateTime::UNIX_EPOCH);
        let t1 = DateTime::from_timestamp(1_764_694_766 + 135, 0).unwrap_or(DateTime::UNIX_EPOCH);
        let t_hour =
            DateTime::from_timestamp(1_764_694_766 + 3665, 0).unwrap_or(DateTime::UNIX_EPOCH);

        let video_ended = sample_call_doc("video", "ended", Some(t0), Some(t1), Some("completed"));
        let audio_ended =
            sample_call_doc("audio", "ended", Some(t0), Some(t_hour), Some("completed"));
        let video_declined = sample_call_doc("video", "declined", None, Some(t1), Some("declined"));
        let audio_declined = sample_call_doc("audio", "declined", None, Some(t1), Some("declined"));
        let video_missed = sample_call_doc("video", "missed", None, Some(t1), Some("timeout"));
        let audio_missed = sample_call_doc("audio", "missed", None, Some(t1), Some("cancelled"));

        let s_ve = format_call_summary_message(&video_ended);
        let s_ae = format_call_summary_message(&audio_ended);
        let s_vd = format_call_summary_message(&video_declined);
        let s_ad = format_call_summary_message(&audio_declined);
        let s_vm = format_call_summary_message(&video_missed);
        let s_am = format_call_summary_message(&audio_missed);

        assert_eq!(s_ve, "📹 Cuộc gọi video · 02:15");
        assert_eq!(s_ae, "📞 Cuộc gọi thoại · 01:01:05");
        assert_eq!(s_vd, "📹 Cuộc gọi video bị từ chối");
        assert_eq!(s_ad, "📞 Cuộc gọi thoại bị từ chối");
        assert_eq!(s_vm, "📹 Cuộc gọi video nhỡ");
        assert_eq!(s_am, "📞 Cuộc gọi thoại nhỡ");

        for text in [&s_ve, &s_ae, &s_vd, &s_ad, &s_vm, &s_am] {
            assert!(!text.contains('—'), "em-dash forbidden: {text}");
            assert!(!text.contains('–'), "en-dash forbidden: {text}");
        }
    }

    #[test]
    fn call_view_json_tailors_conversation_title_and_omits_null_optional_fields() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let u_hieu = Uuid::from_u128(1);
        let u_minh = Uuid::from_u128(2);
        let conv = ChatConversationDoc {
            id: Uuid::from_u128(10),
            kind: "direct".to_string(),
            title: String::new(),
            avatar_url: String::new(),
            last_message_preview: String::new(),
            last_message_sender_id: None,
            last_message_at: dt,
            created_at: dt,
            updated_at: dt,
        };
        let members = vec![
            ChatParticipantJson {
                id: u_hieu,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: "https://example.com/hieu.png".to_string(),
                role: "member".to_string(),
                nickname: None,
                is_online: false,
                last_seen_at: None,
                online_clients: Vec::new(),
            },
            ChatParticipantJson {
                id: u_minh,
                username: "minhnguyen".to_string(),
                full_name: "Minh Nguyễn".to_string(),
                avatar_url: "javascript:alert(1)".to_string(),
                role: "member".to_string(),
                nickname: None,
                is_online: false,
                last_seen_at: None,
                online_clients: Vec::new(),
            },
        ];
        let participants = vec![
            ChatCallParticipantViewJson {
                user_id: u_hieu,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: "https://example.com/hieu.png".to_string(),
                state: "joined".to_string(),
                joined_at: Some(format_js_iso(dt)),
                left_at: None,
            },
            ChatCallParticipantViewJson {
                user_id: u_minh,
                username: "minhnguyen".to_string(),
                full_name: "Minh Nguyễn".to_string(),
                avatar_url: String::new(),
                state: "invited".to_string(),
                joined_at: None,
                left_at: None,
            },
        ];

        let call = sample_call_doc("video", "ringing", None, None, None);
        let view_for_hieu = call.to_view_json(&conv, u_hieu, &members, &participants, None);
        let view_for_minh = call.to_view_json(&conv, u_minh, &members, &participants, None);

        assert_eq!(view_for_hieu.conversation_title, "Minh Nguyễn");
        assert_eq!(view_for_minh.conversation_title, "Hiếu Lương Minh");
        assert_eq!(view_for_hieu.active_participant_count, 1);

        let val = serde_json::to_value(&view_for_hieu).expect("serialize call view");
        assert_eq!(val["conversationKind"], "direct");
        assert_eq!(val["conversationTitle"], "Minh Nguyễn");
        assert_eq!(val["callType"], "video");
        assert_eq!(val["status"], "ringing");
        assert_eq!(val["activeParticipantCount"], 1);
        assert_eq!(val["initiator"]["username"], "hieulm");
        assert!(val.get("answeredAt").is_none());
        assert!(val.get("endedAt").is_none());
        assert!(val.get("endReason").is_none());
        assert!(val["participants"][0].get("leftAt").is_none());
        assert!(val["participants"][1].get("joinedAt").is_none());
    }
}
