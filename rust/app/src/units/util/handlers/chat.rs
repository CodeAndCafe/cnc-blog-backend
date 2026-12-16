//! Real-time Facebook-style 1-on-1 direct messaging, group chat, post forwarding,
//! DM-author, unread counters, and live SSE chat stream (`/api/chat/*`).

use std::collections::{HashMap, HashSet};
use std::convert::Infallible;
use std::path::{Component, Path as StdPath, PathBuf};
use std::time::Duration;

use axum::Router;
use axum::body::{Body, Bytes};
use axum::extract::multipart::{Multipart, MultipartRejection};
use axum::extract::{Path, Query, State};
use axum::http::header::HeaderName;
use axum::http::{HeaderMap, HeaderValue, StatusCode, Uri, header};
use axum::response::sse::{Event, KeepAlive, Sse};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, patch, post};
use chrono::Utc;
use deadpool_postgres::{GenericClient, Object};
use futures_util::stream;
use serde::{Deserialize, Serialize};
use tokio::io::{AsyncReadExt, AsyncSeekExt};
use tokio::sync::{broadcast, watch};
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::{
    AppError, AppJson, CACHE_CONTROL_PRIVATE_NO_STORE, express_json, with_cache_control,
};
use super::super::middleware::auth::{AuthUser, JwtUser, extract_bearer_token, verify_jwt};
use super::super::models::chat::{
    ChatAttachmentDoc, ChatAttachmentInsert, ChatAttachmentViewJson, ChatConversationDoc,
    ChatConversationViewJson, ChatMessageDoc, ChatMessageViewJson, ChatParticipantJson,
    ChatReactionSummaryJson, ChatUserDirectoryJson, MAX_GROUP_MEMBERS, SharedPostInsert,
    classify_attachment_kind, list_reactions_for_messages_client, make_attachment_message_preview,
    make_message_preview, make_message_preview_with_sticker, personalize_reaction_summaries,
    sanitize_attachment_filename, sanitize_group_title, sanitize_member_nickname,
    sanitize_message_content, toggle_message_reaction_client, validate_reaction_emoji,
};
use super::super::models::post::PostDoc;
use super::super::models::user::{UserDoc, sanitize_image_url};
use super::super::models::{format_js_iso, generate_uuid, parse_uuid_id};
use super::super::presence::{
    PRESENCE_SWEEP_INTERVAL_SECS, PresenceHub, parse_presence_client, validate_session_id,
};
use super::super::realtime::{
    ChatStreamEvent, PresenceStreamEvent, RealtimeHub, SSE_RESYNC_DATA, SSE_RESYNC_EVENT,
};
use super::super::s3::S3GetError;
use super::super::state::AppState;
use super::super::stickers::{StickerSpec, build_sticker_catalog_response, find_sticker};
use super::system_upload::resolve_base_url;

const DEFAULT_USERS_LIMIT: i64 = 20;
const MAX_USERS_LIMIT: i64 = 50;
const DEFAULT_CONVERSATIONS_LIMIT: i64 = 50;
const MAX_CONVERSATIONS_LIMIT: i64 = 100;
const DEFAULT_MESSAGES_LIMIT: i64 = 50;
const MAX_MESSAGES_LIMIT: i64 = 100;
const MAX_FORWARD_TARGETS: usize = 50;
const MAX_PRESENCE_QUERY_USER_IDS: usize = 100;
const SSE_KEEPALIVE_SECS: u64 = 15;
const MAX_CHAT_ATTACHMENTS_PER_MESSAGE: usize = 5;
const MAX_CHAT_ATTACHMENT_FILE_BYTES: usize = 50 * 1024 * 1024;
const MAX_CHAT_ATTACHMENT_TOTAL_BYTES: usize = 100 * 1024 * 1024;
const MAX_CHAT_ATTACHMENT_CONTENT_PART_BYTES: usize = 32 * 1024;
const MAX_GROUP_AVATAR_BYTES: usize = 5 * 1024 * 1024;
const LOCAL_STREAM_CHUNK_BYTES: usize = 64 * 1024;
const CACHE_CONTROL_STICKERS_PUBLIC: &str = "public, max-age=3600";
const STICKER_RATE_LIMITED_ERROR: &str = "STICKER_RATE_LIMITED";
const STICKER_RATE_LIMITED_MESSAGE: &str = "Bạn gửi sticker hơi nhanh, chờ một chút nhé";

/// JSON REST routes mounted under the standard JSON body-limit layer.
pub fn json_routes() -> Router<AppState> {
    Router::new()
        .route("/api/chat/stickers", get(list_stickers))
        .route("/api/chat/users", get(search_users))
        .route("/api/chat/presence", get(get_presence))
        .route("/api/chat/presence/heartbeat", post(presence_heartbeat))
        .route("/api/chat/conversations", get(list_conversations))
        .route("/api/chat/direct", post(create_or_get_direct))
        .route("/api/chat/groups", post(create_group))
        .route(
            "/api/chat/conversations/{id}/members",
            post(add_group_members),
        )
        .route(
            "/api/chat/conversations/{id}/members/{member_id}/nickname",
            patch(update_member_nickname),
        )
        .route(
            "/api/chat/conversations/{id}/messages",
            get(list_messages).post(send_message),
        )
        .route(
            "/api/chat/conversations/{id}/read",
            post(mark_conversation_read),
        )
        .route(
            "/api/chat/messages/{id}/reactions",
            post(toggle_message_reaction),
        )
        .route("/api/chat/forward-post", post(forward_post))
}

/// Multipart chat upload routes mounted with `DefaultBodyLimit::disable()`
/// and explicit streaming byte caps (attachments: 50 MB/file, 100 MB total; group avatar: 5 MB -> `413`).
pub fn upload_routes() -> Router<AppState> {
    Router::new()
        .route(
            "/api/chat/conversations/{id}/attachments",
            post(upload_chat_attachments),
        )
        .route(
            "/api/chat/conversations/{id}/avatar",
            post(upload_group_avatar).delete(delete_group_avatar),
        )
}

/// Authenticated streaming download proxy mounted outside `CompressionLayer` & `json_api_routes`
/// so binary payloads are not re-compressed and `Content-Length` is preserved.
pub fn download_routes() -> Router<AppState> {
    Router::new().route(
        "/api/chat/attachments/{id}/download",
        get(download_chat_attachment),
    )
}

/// Long-lived SSE chat stream mounted without JSON body-limit or decompression wrappers.
/// Mounted on both `/api/chat/stream` (canonical) and `/api/chat/events` (compatibility alias).
pub fn sse_routes() -> Router<AppState> {
    Router::new()
        .route("/api/chat/stream", get(stream_chat))
        .route("/api/chat/events", get(stream_chat))
}

#[derive(Debug, Default, Deserialize)]
struct SearchUsersQuery {
    q: Option<String>,
    limit: Option<i64>,
}

#[derive(Debug, Default, Deserialize)]
struct LimitQuery {
    limit: Option<i64>,
}

#[derive(Debug, Default, Deserialize)]
struct ChatStreamQuery {
    token: Option<String>,
    presence: Option<String>,
    #[serde(rename = "sessionId", alias = "session_id")]
    session_id: Option<String>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct PresenceHeartbeatRequest {
    session_id: String,
    client: String,
    active: bool,
}

/// Runs before `AppJson` body extraction so unauthenticated heartbeat calls always return `401`.
struct HeaderOrQueryAuth(JwtUser);

impl axum::extract::FromRequestParts<AppState> for HeaderOrQueryAuth {
    type Rejection = AppError;

    async fn from_request_parts(
        parts: &mut axum::http::request::Parts,
        state: &AppState,
    ) -> Result<Self, Self::Rejection> {
        let query_token = parts.uri.query().and_then(|q| {
            url::form_urlencoded::parse(q.as_bytes())
                .find(|(k, _)| k == "token")
                .map(|(_, v)| v.into_owned())
        });
        let user = authenticate_header_or_query_token(
            &parts.headers,
            query_token.as_deref(),
            &state.config.access_token_secret,
        )?;
        Ok(Self(user))
    }
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct PresenceHeartbeatResponse {
    ok: bool,
    user_id: Uuid,
    is_online: bool,
    online_clients: Vec<String>,
    last_seen_at: Option<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct PresenceQuery {
    #[serde(alias = "user_ids")]
    user_ids: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
struct PresenceItemJson {
    user_id: Uuid,
    is_online: bool,
    online_clients: Vec<String>,
    last_seen_at: Option<String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct PresenceMapResponse {
    presence: HashMap<String, PresenceItemJson>,
}

#[derive(Debug, Default, Deserialize)]
struct AttachmentDownloadQuery {
    token: Option<String>,
    inline: Option<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct ToggleReactionRequest {
    #[serde(default)]
    emoji: String,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct CreateDirectRequest {
    #[serde(default)]
    recipient_user_id: Option<String>,
    #[serde(default)]
    recipient_username: Option<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct CreateGroupRequest {
    #[serde(default)]
    title: String,
    #[serde(default)]
    member_ids: Vec<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct AddMembersRequest {
    #[serde(default)]
    member_ids: Vec<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct UpdateNicknameRequest {
    #[serde(default)]
    nickname: Option<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct SendMessageRequest {
    #[serde(default)]
    content: Option<String>,
    #[serde(default)]
    shared_post_ref: Option<String>,
    #[serde(default, alias = "sticker_pack_id")]
    sticker_pack_id: Option<String>,
    #[serde(default, alias = "sticker_id")]
    sticker_id: Option<String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct StickerRateLimitedResponse {
    error: &'static str,
    message: &'static str,
    retry_after_ms: u64,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct ForwardPostRequest {
    #[serde(default)]
    post_ref: String,
    #[serde(default)]
    conversation_ids: Vec<String>,
    #[serde(default)]
    dm_author: bool,
    #[serde(default)]
    recipient_user_ids: Vec<String>,
    #[serde(default)]
    content: Option<String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct ChatUsersResponse {
    users: Vec<ChatUserDirectoryJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct ChatConversationsResponse {
    total_unread: u64,
    conversations: Vec<ChatConversationViewJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct SingleConversationResponse {
    conversation: ChatConversationViewJson,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct ConversationMessagesResponse {
    conversation: ChatConversationViewJson,
    messages: Vec<ChatMessageViewJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct SendMessageResponse {
    message: ChatMessageViewJson,
    conversation: ChatConversationViewJson,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct UploadChatAttachmentsResponse {
    message: ChatMessageViewJson,
    conversation: ChatConversationViewJson,
    attachments: Vec<ChatAttachmentViewJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct ToggleReactionResponse {
    conversation_id: Uuid,
    message_id: Uuid,
    emoji: String,
    reacted: bool,
    reactions: Vec<ChatReactionSummaryJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct ForwardPostResponse {
    forwarded_count: usize,
    conversations: Vec<ChatConversationViewJson>,
    messages: Vec<ChatMessageViewJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct MarkReadResponse {
    conversation_id: Uuid,
    unread_count: u64,
    total_unread: u64,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct ChatConnectedEvent {
    total_unread: u64,
}

struct PresenceStreamGuard {
    state: AppState,
    user_id: Uuid,
    session_id: String,
    shutdown_rx: watch::Receiver<bool>,
}

impl Drop for PresenceStreamGuard {
    fn drop(&mut self) {
        if *self.shutdown_rx.borrow() {
            return;
        }
        let transition = self
            .state
            .presence
            .remove_session(self.user_id, &self.session_id);
        if !transition.changed {
            return;
        }
        let state = self.state.clone();
        if let Ok(handle) = tokio::runtime::Handle::try_current() {
            handle.spawn(async move {
                let last_seen_at = if transition.went_offline {
                    let ts = match UserDoc::touch_last_seen_at(&state.db, transition.user_id).await
                    {
                        Ok(Some(ts)) => ts,
                        Ok(None) => Utc::now(),
                        Err(err) => {
                            tracing::warn!(
                                user_id = %transition.user_id,
                                error = ?err,
                                "Failed updating users.last_seen_at after SSE drop"
                            );
                            Utc::now()
                        }
                    };
                    Some(format_js_iso(ts))
                } else if transition.next.is_online {
                    Some(format_js_iso(Utc::now()))
                } else {
                    None
                };
                broadcast_presence_update(
                    &state,
                    transition.user_id,
                    transition.next.is_online,
                    transition.next.online_clients,
                    last_seen_at,
                )
                .await;
            });
        }
    }
}

enum ChatSseState {
    Initial {
        user_id: Uuid,
        total_unread: u64,
        rx: broadcast::Receiver<ChatStreamEvent>,
        presence_rx: broadcast::Receiver<PresenceStreamEvent>,
        shutdown_rx: watch::Receiver<bool>,
        _presence_guard: Option<PresenceStreamGuard>,
    },
    Subscribed {
        user_id: Uuid,
        rx: broadcast::Receiver<ChatStreamEvent>,
        presence_rx: broadcast::Receiver<PresenceStreamEvent>,
        shutdown_rx: watch::Receiver<bool>,
        _presence_guard: Option<PresenceStreamGuard>,
    },
}

fn parse_unique_uuids(raw_ids: &[String], model: &str) -> Result<Vec<Uuid>, AppError> {
    let mut seen: HashSet<Uuid> = HashSet::new();
    let mut parsed = Vec::with_capacity(raw_ids.len());
    for raw in raw_ids {
        let id = parse_uuid_id(raw, model)?;
        if seen.insert(id) {
            parsed.push(id);
        }
    }
    Ok(parsed)
}

/// Parse, deduplicate (merging `author_dm_target` into DM recipients), exclude self, and enforce
/// `1..=MAX_FORWARD_TARGETS` bounds strictly BEFORE any membership queries or DM creation writes.
fn prepare_forward_targets(
    auth_user_id: Uuid,
    author_dm_target: Option<Uuid>,
    raw_conv_ids: &[String],
    raw_recipient_ids: &[String],
) -> Result<(Vec<Uuid>, Vec<Uuid>), AppError> {
    let explicit_conv_ids = parse_unique_uuids(raw_conv_ids, "Conversation")?;
    let parsed_recipient_ids = parse_unique_uuids(raw_recipient_ids, "User")?;

    let mut dm_recipient_ids: Vec<Uuid> =
        Vec::with_capacity(parsed_recipient_ids.len() + usize::from(author_dm_target.is_some()));
    let mut seen_dm_users: HashSet<Uuid> = HashSet::new();

    if let Some(author_id) = author_dm_target
        && author_id != auth_user_id
        && seen_dm_users.insert(author_id)
    {
        dm_recipient_ids.push(author_id);
    }
    for uid in parsed_recipient_ids {
        if uid != auth_user_id && seen_dm_users.insert(uid) {
            dm_recipient_ids.push(uid);
        }
    }

    let total_targets = explicit_conv_ids
        .len()
        .saturating_add(dm_recipient_ids.len());
    if total_targets == 0 {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "At least one target conversation or recipient is required".to_string(),
        ));
    }
    if total_targets > MAX_FORWARD_TARGETS {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            format!("Cannot forward to more than {MAX_FORWARD_TARGETS} conversations at once"),
        ));
    }

    Ok((explicit_conv_ids, dm_recipient_ids))
}

pub(crate) async fn resolve_chat_user_client(
    client: &impl GenericClient,
    user_id: Uuid,
) -> Result<ChatUserDirectoryJson, AppError> {
    let Some(user) = UserDoc::find_by_id_client(client, user_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "User account not found".to_string(),
        ));
    };
    Ok(ChatUserDirectoryJson::from_user(&user))
}

async fn resolve_chat_user(
    pool: &PgPool,
    user_id: Uuid,
) -> Result<ChatUserDirectoryJson, AppError> {
    let client = pool.get().await?;
    resolve_chat_user_client(&client, user_id).await
}

pub(crate) async fn require_conversation_member_client(
    client: &impl GenericClient,
    conv_id: Uuid,
    user_id: Uuid,
) -> Result<ChatConversationDoc, AppError> {
    let Some(conv) = ChatConversationDoc::find_by_id_client(client, conv_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Conversation not found".to_string(),
        ));
    };
    if !ChatConversationDoc::is_member_client(client, conv_id, user_id).await? {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You are not a member of this conversation".to_string(),
        ));
    }
    Ok(conv)
}

async fn require_conversation_member(
    pool: &PgPool,
    conv_id: Uuid,
    user_id: Uuid,
) -> Result<ChatConversationDoc, AppError> {
    let client = pool.get().await?;
    require_conversation_member_client(&client, conv_id, user_id).await
}

async fn build_shared_post_insert_client(
    client: &impl GenericClient,
    post: &PostDoc,
) -> Result<SharedPostInsert, AppError> {
    let (author_username, author_full_name) = if let Some(uid) = post.user_id {
        if let Some(author) = UserDoc::find_by_id_client(client, uid).await? {
            let full = if author.full_name.trim().is_empty() {
                author.username.clone()
            } else {
                author.full_name
            };
            (author.username, full)
        } else {
            (String::new(), String::new())
        }
    } else {
        (String::new(), String::new())
    };

    Ok(SharedPostInsert {
        id: post.id,
        slug: post.slug.clone(),
        title: post.title.clone(),
        description: post.description.clone(),
        image: sanitize_image_url(&post.image),
        categories: post.categories.clone(),
        author_username,
        author_full_name,
    })
}

async fn build_shared_post_insert(
    pool: &PgPool,
    post: &PostDoc,
) -> Result<SharedPostInsert, AppError> {
    let client = pool.get().await?;
    build_shared_post_insert_client(&client, post).await
}

async fn load_conversation_view_for_viewer_client(
    client: &impl GenericClient,
    presence: &PresenceHub,
    conv: &ChatConversationDoc,
    viewer_user_id: Uuid,
) -> Result<ChatConversationViewJson, AppError> {
    let mut members_map =
        ChatConversationDoc::list_members_for_conversations_client(client, &[conv.id]).await?;
    presence.hydrate_participants_map(&mut members_map);
    let members = members_map.get(&conv.id).map_or(&[][..], Vec::as_slice);
    let unread_map = ChatConversationDoc::count_unread_per_member_client(client, conv.id).await?;
    let unread = unread_map.get(&viewer_user_id).copied().unwrap_or(0);
    Ok(conv.to_view_json(viewer_user_id, members, unread))
}

async fn load_conversation_view_for_viewer(
    pool: &PgPool,
    presence: &PresenceHub,
    conv: &ChatConversationDoc,
    viewer_user_id: Uuid,
) -> Result<ChatConversationViewJson, AppError> {
    let client = pool.get().await?;
    load_conversation_view_for_viewer_client(&client, presence, conv, viewer_user_id).await
}

/// Publish a viewer-tailored SSE event (`kind`) for every member of `conv` and return the
/// caller's tailored `ChatConversationViewJson`.
fn publish_conversation_events(
    realtime: &RealtimeHub,
    conv: &ChatConversationDoc,
    members: &[ChatParticipantJson],
    unread_map: &HashMap<Uuid, (u64, u64)>,
    caller_id: Uuid,
    kind: &'static str,
    message: Option<ChatMessageViewJson>,
) -> ChatConversationViewJson {
    let conv_id = conv.id;
    let mut caller_view: Option<ChatConversationViewJson> = None;

    for member in members {
        let (conv_unread, total_unread) = unread_map.get(&member.id).copied().unwrap_or((0, 0));
        let view = conv.to_view_json(member.id, members, conv_unread);

        if member.id == caller_id {
            caller_view = Some(view.clone());
        }

        realtime.publish_chat(ChatStreamEvent {
            recipient_user_id: member.id,
            kind,
            total_unread,
            conversation: Some(view),
            message: message.clone(),
            conversation_id: Some(conv_id),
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

    caller_view.unwrap_or_else(|| {
        let (conv_unread, _) = unread_map.get(&caller_id).copied().unwrap_or((0, 0));
        conv.to_view_json(caller_id, members, conv_unread)
    })
}

/// Broadcast a viewer-tailored SSE event (`kind`) to every member of `conv` and return the
/// caller's tailored `ChatConversationViewJson`, reusing an already checked-out DB client.
pub(crate) async fn broadcast_and_load_conversation_with_client(
    state: &AppState,
    client: &impl GenericClient,
    conv: &ChatConversationDoc,
    caller_id: Uuid,
    kind: &'static str,
    message: Option<ChatMessageViewJson>,
) -> Result<ChatConversationViewJson, AppError> {
    let conv_id = conv.id;
    let mut members_map =
        ChatConversationDoc::list_members_for_conversations_client(client, &[conv_id]).await?;
    state.presence.hydrate_participants_map(&mut members_map);
    let members = members_map.get(&conv_id).map_or(&[][..], Vec::as_slice);
    let member_ids: Vec<Uuid> = members.iter().map(|m| m.id).collect();
    let unread_map = ChatConversationDoc::count_conv_and_total_unread_for_users_client(
        client,
        conv_id,
        &member_ids,
    )
    .await?;

    Ok(publish_conversation_events(
        &state.realtime,
        conv,
        members,
        &unread_map,
        caller_id,
        kind,
        message,
    ))
}

fn ensure_group_conversation(conv: &ChatConversationDoc) -> Result<(), AppError> {
    if conv.kind != "group" {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "This action is only supported for group conversations".to_string(),
        ));
    }
    Ok(())
}

async fn load_conversation_and_members_for_caller_client(
    client: &impl GenericClient,
    presence: &PresenceHub,
    conv: &ChatConversationDoc,
    caller_id: Uuid,
) -> Result<(Vec<ChatParticipantJson>, ChatConversationViewJson), AppError> {
    let mut members_map =
        ChatConversationDoc::list_members_for_conversations_client(client, &[conv.id]).await?;
    let mut members = members_map.remove(&conv.id).unwrap_or_default();
    presence.hydrate_participants(&mut members);
    let unread_map = ChatConversationDoc::count_unread_per_member_client(client, conv.id).await?;
    let caller_unread = unread_map.get(&caller_id).copied().unwrap_or(0);
    let view = conv.to_view_json(caller_id, &members, caller_unread);
    Ok((members, view))
}

/// Offload post-commit `conversation_updated` unread aggregation and SSE fanout for all members
/// onto a background task so group mutation endpoints return `200 OK` immediately after commit.
fn spawn_conversation_updated_broadcast(
    state: AppState,
    client: Object,
    conv: ChatConversationDoc,
    members: Vec<ChatParticipantJson>,
    caller_id: Uuid,
) {
    if !state.realtime.has_chat_subscribers() {
        return;
    }

    tokio::spawn(async move {
        let conv_id = conv.id;
        let member_ids: Vec<Uuid> = members.iter().map(|m| m.id).collect();
        match ChatConversationDoc::count_conv_and_total_unread_for_users_client(
            &client,
            conv_id,
            &member_ids,
        )
        .await
        {
            Ok(unread_map) => {
                let _ = publish_conversation_events(
                    &state.realtime,
                    &conv,
                    &members,
                    &unread_map,
                    caller_id,
                    "conversation_updated",
                    None,
                );
            }
            Err(err) => {
                tracing::warn!(
                    conversation_id = %conv_id,
                    error = ?err,
                    "Background post-commit conversation_updated SSE broadcast failed"
                );
            }
        }
    });
}

/// Offload post-commit `message_created` unread aggregation and SSE fanout for all conversation
/// members (sender + remote participants) onto a background task so `send_message` returns
/// `201 Created` immediately after the write CTE commits.
fn spawn_message_created_broadcast(
    state: AppState,
    client: Object,
    conv: ChatConversationDoc,
    members: Vec<ChatParticipantJson>,
    caller_id: Uuid,
    message: ChatMessageViewJson,
) {
    if !state.realtime.has_chat_subscribers() {
        return;
    }

    tokio::spawn(async move {
        let conv_id = conv.id;
        let msg_id = message.id;
        let member_ids: Vec<Uuid> = members.iter().map(|m| m.id).collect();
        match ChatConversationDoc::count_conv_and_total_unread_for_users_client(
            &client,
            conv_id,
            &member_ids,
        )
        .await
        {
            Ok(unread_map) => {
                let _ = publish_conversation_events(
                    &state.realtime,
                    &conv,
                    &members,
                    &unread_map,
                    caller_id,
                    "message_created",
                    Some(message),
                );
            }
            Err(err) => {
                tracing::warn!(
                    conversation_id = %conv_id,
                    message_id = %msg_id,
                    error = ?err,
                    "Background post-commit chat SSE broadcast failed"
                );
            }
        }
    });
}

/// Reload `conv_id`, broadcast a viewer-tailored SSE event (`kind`) to every member,
/// and return the caller's tailored `ChatConversationViewJson` on a single pool checkout.
async fn broadcast_and_load_conversation(
    state: &AppState,
    conv_id: Uuid,
    caller_id: Uuid,
    kind: &'static str,
    message: Option<ChatMessageViewJson>,
) -> Result<ChatConversationViewJson, AppError> {
    let client = state.db.get().await?;
    let Some(conv) = ChatConversationDoc::find_by_id_client(&client, conv_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Conversation not found".to_string(),
        ));
    };
    broadcast_and_load_conversation_with_client(state, &client, &conv, caller_id, kind, message)
        .await
}

/// Validate optional sticker fields against the static catalog.
fn validate_send_sticker_request(
    raw_pack_id: Option<&str>,
    raw_sticker_id: Option<&str>,
) -> Result<Option<&'static StickerSpec>, AppError> {
    let pack_id = raw_pack_id.map(str::trim).filter(|s| !s.is_empty());
    let sticker_id = raw_sticker_id.map(str::trim).filter(|s| !s.is_empty());

    match (pack_id, sticker_id) {
        (None, None) => Ok(None),
        (Some(_), None) | (None, Some(_)) => Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Both stickerPackId and stickerId are required".to_string(),
        )),
        (Some(pack), Some(id)) => find_sticker(pack, id).map(Some).ok_or_else(|| {
            AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "Invalid sticker packId or stickerId".to_string(),
            )
        }),
    }
}

/// Build the `429 Too Many Requests` anti-spam response for sticker rate limiting.
fn sticker_rate_limited_response(retry_after_ms: u64) -> Response {
    let retry_after_secs = retry_after_ms.div_ceil(1_000).max(1);
    let mut res = express_json(
        StatusCode::TOO_MANY_REQUESTS,
        &StickerRateLimitedResponse {
            error: STICKER_RATE_LIMITED_ERROR,
            message: STICKER_RATE_LIMITED_MESSAGE,
            retry_after_ms,
        },
    );
    let headers = res.headers_mut();
    if let Ok(val) = HeaderValue::from_str(&retry_after_secs.to_string()) {
        headers.insert(header::RETRY_AFTER, val);
    }
    headers.insert(
        header::ACCESS_CONTROL_EXPOSE_HEADERS,
        HeaderValue::from_static("Retry-After"),
    );
    res
}

/// `GET /api/chat/stickers` — static sticker pack catalog pointing to shared canonical CDN URLs.
async fn list_stickers(State(state): State<AppState>) -> Response {
    let base_url = state.config.sticker_base_url();
    let catalog = build_sticker_catalog_response(&base_url);
    with_cache_control(
        express_json(StatusCode::OK, &catalog),
        CACHE_CONTROL_STICKERS_PUBLIC,
    )
}

/// `GET /api/chat/users?q=&limit=20` — search community directory excluding caller.
async fn search_users(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Query(query): Query<SearchUsersQuery>,
) -> Result<Response, AppError> {
    let limit = query
        .limit
        .unwrap_or(DEFAULT_USERS_LIMIT)
        .clamp(1, MAX_USERS_LIMIT);
    let mut users: Vec<ChatUserDirectoryJson> =
        UserDoc::search_directory(&state.db, auth_user.id, query.q.as_deref(), limit)
            .await?
            .iter()
            .map(ChatUserDirectoryJson::from_user)
            .collect();
    state.presence.hydrate_directory_users(&mut users);

    Ok(with_cache_control(
        express_json(StatusCode::OK, &ChatUsersResponse { users }),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// Parse comma-separated UUIDs for `GET /api/chat/presence?userIds=...`, deduplicating and
/// capping at `MAX_PRESENCE_QUERY_USER_IDS` (100).
fn parse_presence_user_ids(raw: &str) -> Result<Vec<Uuid>, AppError> {
    let mut seen: HashSet<Uuid> = HashSet::new();
    let mut parsed = Vec::new();
    for part in raw.split(',').map(str::trim).filter(|s| !s.is_empty()) {
        if parsed.len() >= MAX_PRESENCE_QUERY_USER_IDS {
            break;
        }
        let uid = parse_uuid_id(part, "User")?;
        if seen.insert(uid) {
            parsed.push(uid);
        }
    }
    Ok(parsed)
}

fn publish_presence_to_recipients(
    realtime: &RealtimeHub,
    recipients: &[Uuid],
    subject_user_id: Uuid,
    is_online: bool,
    online_clients: &[String],
    last_seen_at: Option<&str>,
) {
    let mut delivered: HashSet<Uuid> = HashSet::with_capacity(recipients.len() + 1);
    for &recipient_id in recipients.iter().chain(std::iter::once(&subject_user_id)) {
        if !delivered.insert(recipient_id) {
            continue;
        }
        realtime.publish_presence(PresenceStreamEvent {
            recipient_user_id: recipient_id,
            kind: "presence_updated",
            user_id: subject_user_id,
            is_online,
            online_clients: online_clients.to_vec(),
            last_seen_at: last_seen_at.map(str::to_string),
        });
    }
}

async fn broadcast_presence_update(
    state: &AppState,
    subject_user_id: Uuid,
    is_online: bool,
    online_clients: Vec<String>,
    last_seen_at: Option<String>,
) {
    if !state.realtime.has_presence_subscribers() {
        return;
    }
    let recipients =
        match ChatConversationDoc::list_conversation_peer_ids(&state.db, subject_user_id).await {
            Ok(ids) => ids,
            Err(err) => {
                tracing::warn!(
                    user_id = %subject_user_id,
                    error = ?err,
                    "Failed resolving conversation peers for presence_updated broadcast"
                );
                vec![subject_user_id]
            }
        };
    publish_presence_to_recipients(
        &state.realtime,
        &recipients,
        subject_user_id,
        is_online,
        &online_clients,
        last_seen_at.as_deref(),
    );
}

/// Expire stale foreground presence sessions (> 45s), persist `users.last_seen_at = NOW()` for
/// accounts transitioning offline, and broadcast SSE `presence_updated` to conversation peers.
async fn sweep_expired_presence(state: &AppState) {
    let transitions = state.presence.sweep_expired();
    if transitions.is_empty() {
        return;
    }

    let offline_ids: Vec<Uuid> = transitions
        .iter()
        .filter(|t| t.went_offline)
        .map(|t| t.user_id)
        .collect();

    let persisted_last_seen = if offline_ids.is_empty() {
        HashMap::new()
    } else {
        match state.db.get().await {
            Ok(client) => {
                match UserDoc::touch_last_seen_at_batch_client(&client, &offline_ids).await {
                    Ok(map) => map,
                    Err(err) => {
                        tracing::warn!(
                            error = ?err,
                            "Presence sweeper failed batch updating users.last_seen_at"
                        );
                        HashMap::new()
                    }
                }
            }
            Err(err) => {
                tracing::warn!(
                    error = %err,
                    "Presence sweeper failed to acquire DB connection"
                );
                HashMap::new()
            }
        }
    };

    if !state.realtime.has_presence_subscribers() {
        return;
    }

    let fallback_now = Utc::now();
    for t in transitions {
        let last_seen_at = if t.went_offline {
            let ts = persisted_last_seen
                .get(&t.user_id)
                .copied()
                .unwrap_or(fallback_now);
            Some(format_js_iso(ts))
        } else if t.next.is_online {
            Some(format_js_iso(fallback_now))
        } else {
            None
        };
        broadcast_presence_update(
            state,
            t.user_id,
            t.next.is_online,
            t.next.online_clients,
            last_seen_at,
        )
        .await;
    }
}

/// Spawn the shutdown-aware background presence sweeper task (15s cadence, 45s TTL).
pub fn spawn_presence_sweeper(state: AppState) -> tokio::task::JoinHandle<()> {
    let mut shutdown_rx = state.realtime.subscribe_shutdown();
    tokio::spawn(async move {
        if *shutdown_rx.borrow_and_update() {
            return;
        }
        let interval_dur = Duration::from_secs(PRESENCE_SWEEP_INTERVAL_SECS);
        let mut ticker =
            tokio::time::interval_at(tokio::time::Instant::now() + interval_dur, interval_dur);
        ticker.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);

        loop {
            tokio::select! {
                biased;
                changed = shutdown_rx.changed() => {
                    if *shutdown_rx.borrow_and_update() || changed.is_err() {
                        break;
                    }
                }
                _ = ticker.tick() => {
                    if *shutdown_rx.borrow_and_update() {
                        break;
                    }
                    sweep_expired_presence(&state).await;
                }
            }
        }
    })
}

/// `POST /api/chat/presence/heartbeat` — register/refresh an active foreground web/mobile session
/// (`active: true`) or immediately unregister it (`active: false`).
async fn presence_heartbeat(
    State(state): State<AppState>,
    HeaderOrQueryAuth(auth_user): HeaderOrQueryAuth,
    AppJson(body): AppJson<PresenceHeartbeatRequest>,
) -> Result<Response, AppError> {
    let session_id = validate_session_id(&body.session_id)?;
    let client = parse_presence_client(&body.client)?;

    let transition = state
        .presence
        .heartbeat(auth_user.id, session_id, client, body.active);

    let last_seen_at = if transition.went_offline {
        let ts = match UserDoc::touch_last_seen_at(&state.db, auth_user.id).await {
            Ok(Some(ts)) => ts,
            Ok(None) => Utc::now(),
            Err(err) => {
                tracing::warn!(
                    user_id = %auth_user.id,
                    error = ?err,
                    "Failed updating users.last_seen_at on presence offline heartbeat"
                );
                Utc::now()
            }
        };
        Some(format_js_iso(ts))
    } else if transition.next.is_online {
        Some(format_js_iso(Utc::now()))
    } else {
        UserDoc::find_last_seen_at(&state.db, auth_user.id)
            .await
            .ok()
            .flatten()
            .map(format_js_iso)
    };

    if transition.changed {
        let bg_state = state.clone();
        let bg_uid = auth_user.id;
        let bg_online = transition.next.is_online;
        let bg_clients = transition.next.online_clients.clone();
        let bg_last_seen = last_seen_at.clone();
        tokio::spawn(async move {
            broadcast_presence_update(&bg_state, bg_uid, bg_online, bg_clients, bg_last_seen).await;
        });
    }

    Ok(with_cache_control(
        express_json(
            StatusCode::OK,
            &PresenceHeartbeatResponse {
                ok: true,
                user_id: auth_user.id,
                is_online: transition.next.is_online,
                online_clients: transition.next.online_clients,
                last_seen_at,
            },
        ),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// `GET /api/chat/presence` — fetch current online status and `lastSeenAt` for requested
/// `?userIds=id1,id2` (max 100) or all users sharing a chat conversation with caller (+ caller).
async fn get_presence(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Query(query): Query<PresenceQuery>,
) -> Result<Response, AppError> {
    let explicit_ids = match query
        .user_ids
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => Some(parse_presence_user_ids(raw)?),
        None => None,
    };

    if let Some(ref ids) = explicit_ids
        && ids.is_empty()
    {
        return Ok(with_cache_control(
            express_json(
                StatusCode::OK,
                &PresenceMapResponse {
                    presence: HashMap::new(),
                },
            ),
            CACHE_CONTROL_PRIVATE_NO_STORE,
        ));
    }

    let client = state.db.get().await?;
    let target_ids = match explicit_ids {
        Some(ids) => ids,
        None => {
            ChatConversationDoc::list_conversation_peer_ids_client(&client, auth_user.id).await?
        }
    };
    let last_seen_map = UserDoc::list_last_seen_at_client(&client, &target_ids).await?;
    let now_iso = format_js_iso(Utc::now());

    let mut presence = HashMap::with_capacity(target_ids.len());
    for uid in target_ids {
        let snap = state.presence.snapshot(uid);
        let last_seen_at = if snap.is_online {
            Some(now_iso.clone())
        } else {
            last_seen_map
                .get(&uid)
                .copied()
                .flatten()
                .map(format_js_iso)
        };
        presence.insert(
            uid.to_string(),
            PresenceItemJson {
                user_id: uid,
                is_online: snap.is_online,
                online_clients: snap.online_clients,
                last_seen_at,
            },
        );
    }

    Ok(with_cache_control(
        express_json(StatusCode::OK, &PresenceMapResponse { presence }),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// `GET /api/chat/conversations?limit=50` — list caller's direct & group threads with unread counts.
async fn list_conversations(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Query(query): Query<LimitQuery>,
) -> Result<Response, AppError> {
    let limit = query
        .limit
        .unwrap_or(DEFAULT_CONVERSATIONS_LIMIT)
        .clamp(1, MAX_CONVERSATIONS_LIMIT);

    let client = state.db.get().await?;
    let rows = ChatConversationDoc::list_for_user_client(&client, auth_user.id, limit).await?;
    let conv_ids: Vec<Uuid> = rows.iter().map(|(c, _)| c.id).collect();
    let mut members_map =
        ChatConversationDoc::list_members_for_conversations_client(&client, &conv_ids).await?;
    state.presence.hydrate_participants_map(&mut members_map);
    let total_unread =
        ChatConversationDoc::count_total_unread_client(&client, auth_user.id).await?;

    let conversations: Vec<ChatConversationViewJson> = rows
        .iter()
        .map(|(conv, unread)| {
            let members = members_map.get(&conv.id).map_or(&[][..], Vec::as_slice);
            conv.to_view_json(auth_user.id, members, *unread)
        })
        .collect();

    Ok(with_cache_control(
        express_json(
            StatusCode::OK,
            &ChatConversationsResponse {
                total_unread,
                conversations,
            },
        ),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// `POST /api/chat/direct` — idempotently find or create a 1-on-1 DM conversation.
async fn create_or_get_direct(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    AppJson(body): AppJson<CreateDirectRequest>,
) -> Result<Response, AppError> {
    let recipient_id_raw = body
        .recipient_user_id
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty());
    let recipient_username_raw = body
        .recipient_username
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty());

    let recipient = if let Some(raw_id) = recipient_id_raw {
        let target_id = parse_uuid_id(raw_id, "User")?;
        if target_id == auth_user.id {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "Cannot start a direct conversation with yourself".to_string(),
            ));
        }
        UserDoc::find_by_id(&state.db, target_id).await?
    } else if let Some(username) = recipient_username_raw {
        UserDoc::find_by_username_case_insensitive(&state.db, username).await?
    } else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "recipientUserId or recipientUsername is required".to_string(),
        ));
    };

    let Some(peer) = recipient else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Recipient user not found".to_string(),
        ));
    };

    if peer.id == auth_user.id {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Cannot start a direct conversation with yourself".to_string(),
        ));
    }

    // Ensure caller account exists before inserting foreign keys.
    let _caller = resolve_chat_user(&state.db, auth_user.id).await?;

    let (conv_id, created) =
        ChatConversationDoc::find_or_create_direct(&state.db, auth_user.id, peer.id).await?;

    let conversation = if created {
        broadcast_and_load_conversation(&state, conv_id, auth_user.id, "conversation_created", None)
            .await?
    } else {
        let Some(conv) = ChatConversationDoc::find_by_id(&state.db, conv_id).await? else {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Conversation not found".to_string(),
            ));
        };
        load_conversation_view_for_viewer(&state.db, &state.presence, &conv, auth_user.id).await?
    };

    let status = if created {
        StatusCode::CREATED
    } else {
        StatusCode::OK
    };
    Ok(express_json(
        status,
        &SingleConversationResponse { conversation },
    ))
}

/// `POST /api/chat/groups` — create a new group chat thread and broadcast `conversation_created`.
async fn create_group(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    AppJson(body): AppJson<CreateGroupRequest>,
) -> Result<Response, AppError> {
    let title = sanitize_group_title(&body.title)?;
    let parsed_ids = parse_unique_uuids(&body.member_ids, "User")?;
    let candidate_others: Vec<Uuid> = parsed_ids
        .into_iter()
        .filter(|&uid| uid != auth_user.id)
        .collect();

    if candidate_others.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Group chat requires at least one other member".to_string(),
        ));
    }

    let _caller = resolve_chat_user(&state.db, auth_user.id).await?;

    let found_users = UserDoc::find_by_ids(&state.db, &candidate_others).await?;
    let existing_set: HashSet<Uuid> = found_users.iter().map(|u| u.id).collect();
    let valid_others: Vec<Uuid> = candidate_others
        .into_iter()
        .filter(|uid| existing_set.contains(uid))
        .collect();

    if valid_others.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Group chat requires at least one other valid user".to_string(),
        ));
    }
    if 1 + valid_others.len() > MAX_GROUP_MEMBERS {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            format!("Group chat supports at most {MAX_GROUP_MEMBERS} members"),
        ));
    }

    let conv_id =
        ChatConversationDoc::create_group(&state.db, auth_user.id, &title, &valid_others).await?;

    let conversation = broadcast_and_load_conversation(
        &state,
        conv_id,
        auth_user.id,
        "conversation_created",
        None,
    )
    .await?;

    Ok(express_json(
        StatusCode::CREATED,
        &SingleConversationResponse { conversation },
    ))
}

/// `POST /api/chat/conversations/{id}/members` — add members to an existing group chat.
async fn add_group_members(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
    AppJson(body): AppJson<AddMembersRequest>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;
    let conv = require_conversation_member(&state.db, conv_id, auth_user.id).await?;

    if conv.kind != "group" {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Cannot add members to a direct conversation".to_string(),
        ));
    }

    let parsed_ids = parse_unique_uuids(&body.member_ids, "User")?;
    if parsed_ids.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "At least one memberId is required".to_string(),
        ));
    }

    let found_users = UserDoc::find_by_ids(&state.db, &parsed_ids).await?;
    let valid_set: HashSet<Uuid> = found_users.iter().map(|u| u.id).collect();
    let valid_ids: Vec<Uuid> = parsed_ids
        .into_iter()
        .filter(|uid| valid_set.contains(uid))
        .collect();

    if valid_ids.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "At least one valid user is required".to_string(),
        ));
    }

    let existing_members_map =
        ChatConversationDoc::list_members_for_conversations(&state.db, &[conv_id]).await?;
    let existing_members = existing_members_map
        .get(&conv_id)
        .map_or(&[][..], Vec::as_slice);
    let existing_ids: HashSet<Uuid> = existing_members.iter().map(|m| m.id).collect();

    let new_ids: Vec<Uuid> = valid_ids
        .into_iter()
        .filter(|uid| !existing_ids.contains(uid))
        .collect();

    if existing_ids.len() + new_ids.len() > MAX_GROUP_MEMBERS {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            format!("Group chat supports at most {MAX_GROUP_MEMBERS} members"),
        ));
    }

    if !new_ids.is_empty() {
        ChatConversationDoc::add_members(&state.db, conv_id, &new_ids).await?;
    }

    let conversation = broadcast_and_load_conversation(
        &state,
        conv_id,
        auth_user.id,
        "conversation_updated",
        None,
    )
    .await?;

    Ok(express_json(
        StatusCode::OK,
        &SingleConversationResponse { conversation },
    ))
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct ValidatedAvatarImage {
    mime_type: &'static str,
    extension: &'static str,
}

/// Strictly validate an uploaded group avatar image:
/// - Must be non-empty and at most `MAX_GROUP_AVATAR_BYTES` (5 MB -> `413`).
/// - Rejects SVG, HTML, XML, and other active markup payloads.
/// - Requires BOTH valid magic bytes AND a declared `Content-Type` in the strict whitelist
///   (`image/jpeg`, `image/png`, `image/webp`, `image/gif`).
fn validate_group_avatar_image(
    bytes: &[u8],
    declared_content_type: Option<&str>,
) -> Result<ValidatedAvatarImage, AppError> {
    if bytes.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Avatar image file is empty".to_string(),
        ));
    }
    if bytes.len() > MAX_GROUP_AVATAR_BYTES {
        return Err(AppError::PayloadTooLarge(
            "Group avatar exceeds 5 MB limit".to_string(),
        ));
    }
    if looks_like_active_markup(bytes).is_some() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Only JPEG, PNG, WebP, and GIF images are allowed".to_string(),
        ));
    }

    let sniffed = if bytes.starts_with(&[0xFF, 0xD8, 0xFF]) {
        ValidatedAvatarImage {
            mime_type: "image/jpeg",
            extension: "jpg",
        }
    } else if bytes.starts_with(&[0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A]) {
        ValidatedAvatarImage {
            mime_type: "image/png",
            extension: "png",
        }
    } else if bytes.len() >= 12 && &bytes[0..4] == b"RIFF" && &bytes[8..12] == b"WEBP" {
        ValidatedAvatarImage {
            mime_type: "image/webp",
            extension: "webp",
        }
    } else if bytes.starts_with(b"GIF87a") || bytes.starts_with(b"GIF89a") {
        ValidatedAvatarImage {
            mime_type: "image/gif",
            extension: "gif",
        }
    } else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Unsupported image format; only JPEG, PNG, WebP, and GIF are allowed".to_string(),
        ));
    };

    let declared_base = declared_content_type
        .map(|raw| {
            raw.split(';')
                .next()
                .unwrap_or("")
                .trim()
                .to_ascii_lowercase()
        })
        .filter(|s| !s.is_empty());

    match declared_base.as_deref() {
        Some("image/jpeg" | "image/png" | "image/webp" | "image/gif") => Ok(sniffed),
        _ => Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Unsupported Content-Type; only image/jpeg, image/png, image/webp, and image/gif are allowed"
                .to_string(),
        )),
    }
}

/// `POST /api/chat/conversations/{id}/avatar` — upload a custom avatar for a group chat
/// (multipart `"file"` or fallback `"avatar"`, JPEG/PNG/WebP/GIF <= 5 MB).
async fn upload_group_avatar(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
    headers: HeaderMap,
    uri: Uri,
    multipart: Result<Multipart, MultipartRejection>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;

    // Check membership and group type BEFORE reading multipart payload or uploading to S3/disk.
    let client = state.db.get().await?;
    let conv = require_conversation_member_client(&client, conv_id, auth_user.id).await?;
    ensure_group_conversation(&conv)?;
    drop(client);

    let mut multipart = match multipart {
        Ok(mp) => mp,
        Err(_) => {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "Multipart form-data with an image file is required".to_string(),
            ));
        }
    };

    let mut file_part: Option<(Option<String>, Vec<u8>)> = None;
    let mut avatar_part: Option<(Option<String>, Vec<u8>)> = None;

    while let Some(mut field) = multipart
        .next_field()
        .await
        .map_err(|err| AppError::StatusMessage(err.status(), err.body_text()))?
    {
        let Some(field_name) = field.name().map(str::to_owned) else {
            continue;
        };
        let is_file = field_name == "file";
        let is_avatar = field_name == "avatar";
        if (!is_file && !is_avatar)
            || (is_file && file_part.is_some())
            || (is_avatar && (file_part.is_some() || avatar_part.is_some()))
        {
            continue;
        }

        let declared_ct = field.content_type().map(str::to_owned);
        let mut buf = Vec::new();
        while let Some(chunk) = field
            .chunk()
            .await
            .map_err(|err| AppError::StatusMessage(err.status(), err.body_text()))?
        {
            if buf.len().saturating_add(chunk.len()) > MAX_GROUP_AVATAR_BYTES {
                return Err(AppError::PayloadTooLarge(
                    "Group avatar exceeds 5 MB limit".to_string(),
                ));
            }
            buf.extend_from_slice(&chunk);
        }

        if is_file {
            file_part = Some((declared_ct, buf));
        } else {
            avatar_part = Some((declared_ct, buf));
        }
    }

    let Some((declared_ct, file_bytes)) = file_part.or(avatar_part) else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Avatar image file is required".to_string(),
        ));
    };

    let validated = validate_group_avatar_image(&file_bytes, declared_ct.as_deref())?;
    let avatar_uuid = generate_uuid();

    let (public_url, uploaded_target) = if let Some(ref s3) = state.s3 {
        let bucket = s3.blog_bucket().to_string();
        let key = format!(
            "blog/images/chat-avatars/{conv_id}/{avatar_uuid}.{}",
            validated.extension
        );
        s3.put_object(&bucket, &key, file_bytes, validated.mime_type)
            .await
            .map_err(AppError::Internal)?;
        let url = s3.public_blog_url(&key);
        (url, UploadedObjectTarget::S3 { bucket, key })
    } else {
        let file_name = format!("{avatar_uuid}.{}", validated.extension);
        let dir = state
            .images_dir
            .join("chat-avatars")
            .join(conv_id.to_string());
        tokio::fs::create_dir_all(&dir)
            .await
            .map_err(|err| AppError::Internal(err.to_string()))?;
        let dest_path = dir.join(&file_name);
        tokio::fs::write(&dest_path, &file_bytes)
            .await
            .map_err(|err| AppError::Internal(err.to_string()))?;
        let base_url = resolve_base_url(
            state.config.backend_url.as_deref(),
            &headers,
            &uri,
            state.config.port,
        );
        let url = format!("{base_url}/images/chat-avatars/{conv_id}/{file_name}");
        (url, UploadedObjectTarget::Local(dest_path))
    };

    let uploaded_targets = [uploaded_target];
    let client = match state.db.get().await {
        Ok(c) => c,
        Err(err) => {
            rollback_uploaded_targets(&state, &uploaded_targets).await;
            return Err(err.into());
        }
    };

    if let Err(err) = require_conversation_member_client(&client, conv_id, auth_user.id).await {
        rollback_uploaded_targets(&state, &uploaded_targets).await;
        return Err(err);
    }

    let updated_conv = match ChatConversationDoc::update_group_avatar_client(
        &client,
        conv_id,
        &public_url,
    )
    .await
    {
        Ok(Some(conv)) => conv,
        Ok(None) => {
            rollback_uploaded_targets(&state, &uploaded_targets).await;
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "This action is only supported for group conversations".to_string(),
            ));
        }
        Err(err) => {
            rollback_uploaded_targets(&state, &uploaded_targets).await;
            return Err(err);
        }
    };

    let (members, conversation) = load_conversation_and_members_for_caller_client(
        &client,
        &state.presence,
        &updated_conv,
        auth_user.id,
    )
    .await?;

    spawn_conversation_updated_broadcast(state, client, updated_conv, members, auth_user.id);

    Ok(with_cache_control(
        express_json(StatusCode::OK, &SingleConversationResponse { conversation }),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// `DELETE /api/chat/conversations/{id}/avatar` — remove the custom avatar from a group chat.
async fn delete_group_avatar(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;
    let client = state.db.get().await?;
    let conv = require_conversation_member_client(&client, conv_id, auth_user.id).await?;
    ensure_group_conversation(&conv)?;

    let Some(updated_conv) =
        ChatConversationDoc::update_group_avatar_client(&client, conv_id, "").await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Conversation not found".to_string(),
        ));
    };

    let (members, conversation) = load_conversation_and_members_for_caller_client(
        &client,
        &state.presence,
        &updated_conv,
        auth_user.id,
    )
    .await?;

    spawn_conversation_updated_broadcast(state, client, updated_conv, members, auth_user.id);

    Ok(with_cache_control(
        express_json(StatusCode::OK, &SingleConversationResponse { conversation }),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// `PATCH /api/chat/conversations/{id}/members/{member_id}/nickname` — set, update, or clear
/// a member's nickname within a group conversation.
async fn update_member_nickname(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path((raw_id, raw_member_id)): Path<(String, String)>,
    AppJson(body): AppJson<UpdateNicknameRequest>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;
    let target_member_id = parse_uuid_id(&raw_member_id, "Member")?;
    let nickname = sanitize_member_nickname(body.nickname.as_deref())?;

    let mut client = state.db.get().await?;
    let conv = require_conversation_member_client(&client, conv_id, auth_user.id).await?;
    ensure_group_conversation(&conv)?;

    let Some(updated_conv) = ChatConversationDoc::update_member_nickname_client(
        &mut client,
        conv_id,
        target_member_id,
        &nickname,
    )
    .await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Member not found in this conversation".to_string(),
        ));
    };

    let (members, conversation) = load_conversation_and_members_for_caller_client(
        &client,
        &state.presence,
        &updated_conv,
        auth_user.id,
    )
    .await?;

    spawn_conversation_updated_broadcast(state, client, updated_conv, members, auth_user.id);

    Ok(with_cache_control(
        express_json(StatusCode::OK, &SingleConversationResponse { conversation }),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// `GET /api/chat/conversations/{id}/messages?limit=50` — fetch recent messages chronologically.
async fn list_messages(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
    Query(query): Query<LimitQuery>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;
    let limit = query
        .limit
        .unwrap_or(DEFAULT_MESSAGES_LIMIT)
        .clamp(1, MAX_MESSAGES_LIMIT);

    let client = state.db.get().await?;
    let conv = require_conversation_member_client(&client, conv_id, auth_user.id).await?;
    let conversation =
        load_conversation_view_for_viewer_client(&client, &state.presence, &conv, auth_user.id)
            .await?;
    let message_docs = ChatMessageDoc::list_recent_client(&client, conv_id, limit).await?;
    let message_ids: Vec<Uuid> = message_docs.iter().map(|m| m.id).collect();
    let mut attachments_map =
        ChatAttachmentDoc::list_for_messages_client(&client, &message_ids).await?;
    let mut reactions_map =
        list_reactions_for_messages_client(&client, &message_ids, auth_user.id).await?;
    let nickname_by_user: HashMap<Uuid, String> = conversation
        .members
        .iter()
        .filter_map(|m| m.nickname.as_ref().map(|n| (m.id, n.clone())))
        .collect();
    let sticker_base_url = state.config.sticker_base_url();
    let messages = message_docs
        .iter()
        .map(|doc| {
            let sender_nickname = nickname_by_user.get(&doc.sender_id).cloned();
            let attachments = attachments_map.remove(&doc.id).unwrap_or_default();
            let reactions = reactions_map.remove(&doc.id).unwrap_or_default();
            doc.to_view_json_full(sender_nickname, attachments, reactions, &sticker_base_url)
        })
        .collect();

    Ok(with_cache_control(
        express_json(
            StatusCode::OK,
            &ConversationMessagesResponse {
                conversation,
                messages,
            },
        ),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// `POST /api/chat/conversations/{id}/messages` — send plain-text, shared-post, or sticker message.
async fn send_message(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
    AppJson(body): AppJson<SendMessageRequest>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;
    let content = sanitize_message_content(body.content.as_deref().unwrap_or(""));
    let sticker =
        validate_send_sticker_request(body.sticker_pack_id.as_deref(), body.sticker_id.as_deref())?;
    let shared_post_ref = body
        .shared_post_ref
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty());

    if sticker.is_some() && shared_post_ref.is_some() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Cannot combine a sticker with a shared post".to_string(),
        ));
    }

    if content.is_empty() && shared_post_ref.is_none() && sticker.is_none() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Message content, sharedPostRef, or sticker is required".to_string(),
        ));
    }

    // Reuse a single checked-out connection for the 2 critical-path DB roundtrips:
    // 1) Verify conversation existence, membership, sender profile, and full participant list.
    // 2) Atomically insert message, update conversation metadata, and bump sender `last_read_at`.
    // Sender's unread count for this conversation is strictly 0 after commit; per-recipient
    // unread queries and SSE `message_created` fanout run asynchronously off the HTTP critical path.
    let client = state.db.get().await?;
    let (mut members, sender) =
        ChatConversationDoc::load_members_and_verify_sender_client(&client, conv_id, auth_user.id)
            .await?;
    state.presence.hydrate_participants(&mut members);

    let shared_post = if let Some(post_ref) = shared_post_ref {
        let Some(post) =
            PostDoc::find_active_summary_by_id_or_slug_client(&client, post_ref).await?
        else {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Shared post not found".to_string(),
            ));
        };
        Some(build_shared_post_insert_client(&client, &post).await?)
    } else {
        None
    };

    if sticker.is_some()
        && let Err(retry_after_ms) = state
            .sticker_rate_limiter
            .check_and_record(&auth_user.id.to_string(), &conv_id.to_string())
    {
        return Ok(sticker_rate_limited_response(retry_after_ms));
    }

    let preview = make_message_preview_with_sticker(
        &content,
        shared_post.as_ref().map(|p| p.title.as_str()),
        sticker.map(|s| s.label_vi),
    );

    let (msg_doc, updated_conv) = ChatMessageDoc::insert_and_touch_conversation_client(
        &client,
        conv_id,
        &sender,
        &content,
        shared_post.as_ref(),
        sticker,
        &preview,
    )
    .await?;

    let sender_nickname = members
        .iter()
        .find(|m| m.id == msg_doc.sender_id)
        .and_then(|m| m.nickname.clone());
    let sticker_base_url = state.config.sticker_base_url();
    let msg_view =
        msg_doc.to_view_json_full(sender_nickname, Vec::new(), Vec::new(), &sticker_base_url);
    let conversation = updated_conv.to_view_json(auth_user.id, &members, 0);

    spawn_message_created_broadcast(
        state,
        client,
        updated_conv,
        members,
        auth_user.id,
        msg_view.clone(),
    );

    Ok(express_json(
        StatusCode::CREATED,
        &SendMessageResponse {
            message: msg_view,
            conversation,
        },
    ))
}

/// `POST /api/chat/forward-post` — forward a blog post to DMs, groups, and/or directly to the post author.
async fn forward_post(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    AppJson(body): AppJson<ForwardPostRequest>,
) -> Result<Response, AppError> {
    let trimmed_ref = body.post_ref.trim();
    if trimmed_ref.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "postRef is required".to_string(),
        ));
    }

    let Some(post) = PostDoc::find_active_summary_by_id_or_slug(&state.db, trimmed_ref).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found".to_string(),
        ));
    };

    let author_dm_target = if body.dm_author {
        let Some(author_id) = post.user_id else {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "Post does not have a linked author".to_string(),
            ));
        };
        if author_id == auth_user.id {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "Cannot direct-message yourself as the post author".to_string(),
            ));
        }
        Some(author_id)
    } else {
        None
    };

    // Deduplicate author_dm_target into dm_recipient_ids and enforce 1..=MAX_FORWARD_TARGETS
    // BEFORE running any membership queries or find_or_create_direct writes.
    let (explicit_conv_ids, dm_recipient_ids) = prepare_forward_targets(
        auth_user.id,
        author_dm_target,
        &body.conversation_ids,
        &body.recipient_user_ids,
    )?;

    // Validate all explicit conversations & recipient users before mutating any state.
    for &cid in &explicit_conv_ids {
        let _ = require_conversation_member(&state.db, cid, auth_user.id).await?;
    }

    if !dm_recipient_ids.is_empty() {
        let found_users = UserDoc::find_by_ids(&state.db, &dm_recipient_ids).await?;
        let found_set: HashSet<Uuid> = found_users.iter().map(|u| u.id).collect();
        for &uid in &dm_recipient_ids {
            if !found_set.contains(&uid) {
                let msg = if author_dm_target == Some(uid) {
                    "Post author account not found"
                } else {
                    "Recipient user not found"
                };
                return Err(AppError::StatusMessage(
                    StatusCode::NOT_FOUND,
                    msg.to_string(),
                ));
            }
        }
    }

    let sender = resolve_chat_user(&state.db, auth_user.id).await?;
    let shared_post = build_shared_post_insert(&state.db, &post).await?;
    let content = sanitize_message_content(body.content.as_deref().unwrap_or(""));
    let preview = make_message_preview(&content, Some(&shared_post.title));

    let mut target_conv_ids: Vec<Uuid> = Vec::with_capacity(
        dm_recipient_ids
            .len()
            .saturating_add(explicit_conv_ids.len()),
    );
    let mut seen_convs: HashSet<Uuid> = HashSet::new();

    for uid in dm_recipient_ids {
        let (conv_id, _) =
            ChatConversationDoc::find_or_create_direct(&state.db, auth_user.id, uid).await?;
        if seen_convs.insert(conv_id) {
            target_conv_ids.push(conv_id);
        }
    }

    for cid in explicit_conv_ids {
        if seen_convs.insert(cid) {
            target_conv_ids.push(cid);
        }
    }

    let mut conversations = Vec::with_capacity(target_conv_ids.len());
    let mut messages = Vec::with_capacity(target_conv_ids.len());

    let client = state.db.get().await?;
    let sticker_base_url = state.config.sticker_base_url();
    for conv_id in target_conv_ids {
        let (msg_doc, updated_conv) = ChatMessageDoc::insert_and_touch_conversation_client(
            &client,
            conv_id,
            &sender,
            &content,
            Some(&shared_post),
            None,
            &preview,
        )
        .await?;
        let sender_nickname =
            ChatConversationDoc::get_member_nickname_client(&client, conv_id, auth_user.id)
                .await
                .ok()
                .flatten();
        let msg_view =
            msg_doc.to_view_json_full(sender_nickname, Vec::new(), Vec::new(), &sticker_base_url);
        let conv_view = match broadcast_and_load_conversation_with_client(
            &state,
            &client,
            &updated_conv,
            auth_user.id,
            "message_created",
            Some(msg_view.clone()),
        )
        .await
        {
            Ok(view) => view,
            Err(err) => {
                tracing::warn!(
                    conversation_id = %conv_id,
                    message_id = %msg_view.id,
                    error = ?err,
                    "Post-commit forward broadcast/reload failed; returning committed message"
                );
                updated_conv.to_view_json(auth_user.id, &[], 0)
            }
        };
        conversations.push(conv_view);
        messages.push(msg_view);
    }

    Ok(express_json(
        StatusCode::CREATED,
        &ForwardPostResponse {
            forwarded_count: messages.len(),
            conversations,
            messages,
        },
    ))
}

/// `POST /api/chat/conversations/{id}/read` — mark a conversation read and broadcast `conversation_read`.
async fn mark_conversation_read(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;
    let client = state.db.get().await?;
    let _conv = require_conversation_member_client(&client, conv_id, auth_user.id).await?;

    let Some(read_at) =
        ChatConversationDoc::mark_read_client(&client, conv_id, auth_user.id).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You are not a member of this conversation".to_string(),
        ));
    };

    // Only `auth_user.id`'s `last_read_at` changed; compute unread count exclusively for caller.
    let caller_total_unread =
        ChatConversationDoc::count_total_unread_client(&client, auth_user.id).await?;
    let last_read_iso = format_js_iso(read_at);

    state.realtime.publish_chat(ChatStreamEvent {
        recipient_user_id: auth_user.id,
        kind: "conversation_read",
        total_unread: caller_total_unread,
        conversation: None,
        message: None,
        conversation_id: Some(conv_id),
        reader_user_id: Some(auth_user.id),
        last_read_at: Some(last_read_iso),
        call: None,
        message_id: None,
        actor_user_id: None,
        emoji: None,
        reacted: None,
        reactions: None,
    });

    Ok(express_json(
        StatusCode::OK,
        &MarkReadResponse {
            conversation_id: conv_id,
            unread_count: 0,
            total_unread: caller_total_unread,
        },
    ))
}

struct StagedChatFile {
    id: Uuid,
    file_name: String,
    mime_type: String,
    kind: String,
    bytes: Vec<u8>,
}

enum UploadedObjectTarget {
    S3 { bucket: String, key: String },
    Local(PathBuf),
}

async fn rollback_uploaded_targets(state: &AppState, targets: &[UploadedObjectTarget]) {
    for target in targets {
        match target {
            UploadedObjectTarget::S3 { bucket, key } => {
                if let Some(ref s3) = state.s3
                    && let Err(err) = s3.delete_object(bucket, key).await
                {
                    tracing::warn!(bucket = %bucket, key = %key, error = %err, "S3 rollback delete failed");
                }
            }
            UploadedObjectTarget::Local(path) => {
                let _ = tokio::fs::remove_file(path).await;
            }
        }
    }
}

fn looks_like_active_markup(bytes: &[u8]) -> Option<&'static str> {
    let trimmed = bytes.strip_prefix(&[0xEF, 0xBB, 0xBF]).unwrap_or(bytes);
    let prefix_end = trimmed.len().min(512);
    let head = std::str::from_utf8(&trimmed[..prefix_end])
        .ok()?
        .trim_start()
        .to_ascii_lowercase();
    if head.starts_with("<svg") || (head.starts_with("<?xml") && head.contains("<svg")) {
        return Some("image/svg+xml");
    }
    if head.starts_with("<!doctype html")
        || head.starts_with("<html")
        || head.starts_with("<script")
    {
        return Some("text/html");
    }
    None
}

/// Detect safe MIME type for a chat attachment using magic bytes, markup sniffing (blocks SVG/HTML
/// masquerading as raster images), declared MIME, and filename extension fallback.
fn detect_chat_attachment_mime(bytes: &[u8], declared: Option<&str>, file_name: &str) -> String {
    if let Some(active) = looks_like_active_markup(bytes) {
        return active.to_string();
    }
    if bytes.starts_with(&[0xFF, 0xD8, 0xFF]) {
        return "image/jpeg".to_string();
    }
    if bytes.starts_with(&[0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A]) {
        return "image/png".to_string();
    }
    if bytes.starts_with(b"GIF87a") || bytes.starts_with(b"GIF89a") {
        return "image/gif".to_string();
    }
    if bytes.len() >= 12 && &bytes[0..4] == b"RIFF" && &bytes[8..12] == b"WEBP" {
        return "image/webp".to_string();
    }
    if bytes.len() >= 12 && &bytes[4..8] == b"ftyp" {
        match &bytes[8..12] {
            b"avif" | b"avis" => return "image/avif".to_string(),
            b"qt  " => return "video/quicktime".to_string(),
            b"M4V " => return "video/x-m4v".to_string(),
            b"isom" | b"iso2" | b"mp41" | b"mp42" | b"avc1" | b"mp4v" => {
                let declared_is_audio = declared.is_some_and(|ct| {
                    ct.split(';')
                        .next()
                        .unwrap_or("")
                        .trim()
                        .to_ascii_lowercase()
                        .starts_with("audio/")
                });
                let ext_is_m4a = file_name
                    .rsplit_once('.')
                    .is_some_and(|(_, ext)| ext.eq_ignore_ascii_case("m4a"));
                if !declared_is_audio && !ext_is_m4a {
                    return "video/mp4".to_string();
                }
            }
            _ => {}
        }
    }
    if bytes.starts_with(b"%PDF-") {
        return "application/pdf".to_string();
    }

    if let Some(raw_ct) = declared {
        let base = raw_ct.split(';').next().unwrap_or("").trim();
        if !base.is_empty()
            && base.contains('/')
            && !base.eq_ignore_ascii_case("application/octet-stream")
            && base
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'/' | b'-' | b'+' | b'.' | b'_'))
        {
            return base.to_ascii_lowercase();
        }
    }

    let ext = file_name
        .rsplit_once('.')
        .map(|(_, e)| e.to_ascii_lowercase())
        .unwrap_or_default();
    match ext.as_str() {
        "jpg" | "jpeg" => "image/jpeg",
        "png" => "image/png",
        "gif" => "image/gif",
        "webp" => "image/webp",
        "avif" => "image/avif",
        "svg" => "image/svg+xml",
        "mp4" => "video/mp4",
        "webm" => "video/webm",
        "mov" => "video/quicktime",
        "ogv" => "video/ogg",
        "m4v" => "video/x-m4v",
        "mp3" => "audio/mpeg",
        "m4a" => "audio/mp4",
        "ogg" => "audio/ogg",
        "wav" => "audio/wav",
        "pdf" => "application/pdf",
        "txt" | "md" => "text/plain",
        "csv" => "text/csv",
        "json" => "application/json",
        "zip" => "application/zip",
        "html" | "htm" => "text/html",
        "xhtml" => "application/xhtml+xml",
        "xml" => "application/xml",
        "js" | "mjs" => "text/javascript",
        _ => "application/octet-stream",
    }
    .to_string()
}

fn is_active_web_mime(base_mime: &str) -> bool {
    matches!(
        base_mime,
        "text/html"
            | "application/xhtml+xml"
            | "image/svg+xml"
            | "application/javascript"
            | "text/javascript"
            | "application/x-javascript"
            | "text/xml"
            | "application/xml"
    )
}

fn is_inline_allowed_mime(base_mime: &str) -> bool {
    matches!(
        base_mime,
        "image/jpeg"
            | "image/png"
            | "image/gif"
            | "image/webp"
            | "image/avif"
            | "audio/mpeg"
            | "audio/mp4"
            | "audio/ogg"
            | "audio/wav"
            | "audio/webm"
            | "video/mp4"
            | "video/webm"
            | "video/quicktime"
            | "video/ogg"
            | "video/x-m4v"
            | "application/pdf"
    )
}

/// Validated single HTTP byte range (`RFC 9110 §14.1.2`) for safe forwarding to S3 / local files.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ByteRangeSpec {
    /// `bytes=<start>-<end>` (inclusive, `start <= end`).
    Bounded { start: u64, end: u64 },
    /// `bytes=<start>-` (from `start` through EOF).
    FromStart { start: u64 },
    /// `bytes=-<suffix_len>` (last `suffix_len` bytes, `suffix_len > 0`).
    Suffix { suffix_len: u64 },
}

impl ByteRangeSpec {
    /// Parse a single HTTP `Range` header value (`bytes=<start>-<end>`, `bytes=<start>-`, or
    /// `bytes=-<suffix>`). Returns `None` for invalid syntax, multi-ranges, or unsupported units
    /// so the caller serves a standard `200 OK` per RFC 9110 §14.2.
    fn parse(raw: &str) -> Option<Self> {
        if raw.len() > 128 || raw.bytes().any(|b| b.is_ascii_control()) {
            return None;
        }
        let trimmed = raw.trim();
        let (unit, spec) = trimmed.split_once('=')?;
        if !unit.trim().eq_ignore_ascii_case("bytes") {
            return None;
        }
        let spec = spec.trim();
        if spec.is_empty() || spec.contains(',') {
            return None;
        }
        let (start_str, end_str) = spec.split_once('-')?;
        let parse_digits = |s: &str| -> Option<u64> {
            if s.is_empty() || !s.bytes().all(|b| b.is_ascii_digit()) {
                return None;
            }
            s.parse::<u64>().ok()
        };
        match (start_str, end_str) {
            ("", "") => None,
            ("", suffix_raw) => {
                let suffix_len = parse_digits(suffix_raw)?;
                if suffix_len == 0 {
                    return None;
                }
                Some(Self::Suffix { suffix_len })
            }
            (start_raw, "") => {
                let start = parse_digits(start_raw)?;
                Some(Self::FromStart { start })
            }
            (start_raw, end_raw) => {
                let start = parse_digits(start_raw)?;
                let end = parse_digits(end_raw)?;
                if start > end {
                    return None;
                }
                Some(Self::Bounded { start, end })
            }
        }
    }

    fn to_header_value(self) -> String {
        match self {
            Self::Bounded { start, end } => format!("bytes={start}-{end}"),
            Self::FromStart { start } => format!("bytes={start}-"),
            Self::Suffix { suffix_len } => format!("bytes=-{suffix_len}"),
        }
    }

    /// Resolve this byte range against a known `total_len` into an inclusive `(start, end)` pair.
    /// Returns `None` when the range is unsatisfiable (`416 Range Not Satisfiable`).
    fn resolve(self, total_len: u64) -> Option<(u64, u64)> {
        if total_len == 0 {
            return None;
        }
        let last_idx = total_len - 1;
        match self {
            Self::Bounded { start, end } => {
                if start >= total_len {
                    None
                } else {
                    Some((start, end.min(last_idx)))
                }
            }
            Self::FromStart { start } => {
                if start >= total_len {
                    None
                } else {
                    Some((start, last_idx))
                }
            }
            Self::Suffix { suffix_len } => {
                if suffix_len == 0 {
                    None
                } else {
                    Some((total_len.saturating_sub(suffix_len), last_idx))
                }
            }
        }
    }
}

/// Extract exact partial slice length from a `Content-Range: bytes <start>-<end>/<total|*>` header.
fn parse_content_range_length(content_range: &str) -> Option<u64> {
    let rest = content_range.trim().strip_prefix("bytes ")?;
    let (range_part, _total_part) = rest.split_once('/')?;
    let (start_str, end_str) = range_part.trim().split_once('-')?;
    let start: u64 = start_str.trim().parse().ok()?;
    let end: u64 = end_str.trim().parse().ok()?;
    end.checked_sub(start)?.checked_add(1)
}

struct AttachmentDownloadMeta<'a> {
    status: StatusCode,
    raw_mime: &'a str,
    raw_file_name: &'a str,
    content_length: Option<u64>,
    content_range: Option<&'a str>,
    inline_requested: bool,
}

fn encode_rfc5987_value(input: &str) -> String {
    const HEX_UPPER: &[u8; 16] = b"0123456789ABCDEF";
    let mut out = String::with_capacity(input.len());
    for &b in input.as_bytes() {
        let is_attr_char = b.is_ascii_alphanumeric()
            || matches!(
                b,
                b'!' | b'#' | b'$' | b'&' | b'+' | b'-' | b'.' | b'^' | b'_' | b'`' | b'|' | b'~'
            );
        if is_attr_char {
            out.push(b as char);
        } else {
            out.push('%');
            out.push(HEX_UPPER[(b >> 4) as usize] as char);
            out.push(HEX_UPPER[(b & 0x0f) as usize] as char);
        }
    }
    out
}

fn sanitize_ascii_disposition_filename(file_name: &str) -> String {
    let mut out = String::with_capacity(file_name.len());
    for ch in file_name.chars() {
        if matches!(ch, '\r' | '\n' | '"' | '\\' | '\0') || ch.is_control() {
            continue;
        }
        if ch.is_ascii_graphic() || ch == ' ' {
            out.push(ch);
        } else {
            out.push('_');
        }
    }
    let trimmed = out.trim();
    if trimmed.is_empty() {
        "attachment".to_string()
    } else {
        trimmed.to_string()
    }
}

fn build_attachment_download_response(body: Body, meta: AttachmentDownloadMeta<'_>) -> Response {
    let base_mime = meta
        .raw_mime
        .split(';')
        .next()
        .unwrap_or("")
        .trim()
        .to_ascii_lowercase();
    let effective_inline = meta.inline_requested && is_inline_allowed_mime(&base_mime);
    let effective_content_type = if is_active_web_mime(&base_mime) || base_mime.is_empty() {
        "application/octet-stream"
    } else {
        base_mime.as_str()
    };

    let clean_name = sanitize_attachment_filename(meta.raw_file_name);
    let ascii_fallback = sanitize_ascii_disposition_filename(&clean_name);
    let utf8_encoded = encode_rfc5987_value(&clean_name);
    let disposition_kind = if effective_inline {
        "inline"
    } else {
        "attachment"
    };
    let disposition_value = format!(
        "{disposition_kind}; filename=\"{ascii_fallback}\"; filename*=UTF-8''{utf8_encoded}"
    );

    let mut res = (meta.status, body).into_response();
    let headers = res.headers_mut();
    if let Ok(ct) = HeaderValue::from_str(effective_content_type) {
        headers.insert(header::CONTENT_TYPE, ct);
    } else {
        headers.insert(
            header::CONTENT_TYPE,
            HeaderValue::from_static("application/octet-stream"),
        );
    }
    if let Ok(cd) = HeaderValue::from_str(&disposition_value) {
        headers.insert(header::CONTENT_DISPOSITION, cd);
    }
    headers.insert(header::ACCEPT_RANGES, HeaderValue::from_static("bytes"));
    headers.insert(
        header::X_CONTENT_TYPE_OPTIONS,
        HeaderValue::from_static("nosniff"),
    );
    headers.insert(
        header::CACHE_CONTROL,
        HeaderValue::from_static("private, max-age=3600"),
    );
    headers.insert(
        header::ACCESS_CONTROL_EXPOSE_HEADERS,
        HeaderValue::from_static(
            "Content-Disposition, Content-Length, Content-Range, Accept-Ranges",
        ),
    );
    if let Some(len) = meta.content_length
        && let Ok(val) = HeaderValue::from_str(&len.to_string())
    {
        headers.insert(header::CONTENT_LENGTH, val);
    }
    if let Some(cr) = meta.content_range.map(str::trim).filter(|s| !s.is_empty())
        && let Ok(val) = HeaderValue::from_str(cr)
    {
        headers.insert(header::CONTENT_RANGE, val);
    }
    if effective_inline {
        headers.insert(
            header::CONTENT_SECURITY_POLICY,
            HeaderValue::from_static("sandbox"),
        );
    }
    res
}

fn build_range_not_satisfiable_response(content_range: Option<&str>) -> Response {
    let mut res = (StatusCode::RANGE_NOT_SATISFIABLE, Body::empty()).into_response();
    let headers = res.headers_mut();
    headers.insert(header::ACCEPT_RANGES, HeaderValue::from_static("bytes"));
    headers.insert(
        header::X_CONTENT_TYPE_OPTIONS,
        HeaderValue::from_static("nosniff"),
    );
    headers.insert(
        header::ACCESS_CONTROL_EXPOSE_HEADERS,
        HeaderValue::from_static(
            "Content-Disposition, Content-Length, Content-Range, Accept-Ranges",
        ),
    );
    if let Some(cr) = content_range.map(str::trim).filter(|s| !s.is_empty())
        && let Ok(val) = HeaderValue::from_str(cr)
    {
        headers.insert(header::CONTENT_RANGE, val);
    }
    res
}

fn resolve_safe_local_attachment_path(
    images_dir: &StdPath,
    storage_key: &str,
) -> Result<PathBuf, AppError> {
    let rel = StdPath::new(storage_key);
    if rel.is_absolute()
        || rel.as_os_str().is_empty()
        || rel.components().any(|c| !matches!(c, Component::Normal(_)))
    {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Attachment file not found".to_string(),
        ));
    }
    Ok(images_dir.join(rel))
}

fn authenticate_header_or_query_token(
    headers: &HeaderMap,
    query_token: Option<&str>,
    secret: &str,
) -> Result<JwtUser, AppError> {
    let header_token = headers
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok())
        .and_then(|raw| extract_bearer_token(Some(raw)));
    let trimmed_query = query_token.map(str::trim).filter(|tok| !tok.is_empty());

    let Some(token) = header_token.or(trimmed_query) else {
        return Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "User is not authorized or token is missing".to_string(),
        ));
    };
    verify_jwt(token, secret)
}

/// `POST /api/chat/conversations/{id}/attachments` — atomic upload & send (1..=5 `"file"` parts +
/// optional `"content"` caption; 50 MB/file & 100 MB total cap -> `413`; S3 rollback on PG failure).
async fn upload_chat_attachments(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
    multipart: Result<Multipart, MultipartRejection>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;

    // Check conversation membership & caller account BEFORE reading/uploading multipart payload.
    let client = state.db.get().await?;
    let _conv = require_conversation_member_client(&client, conv_id, auth_user.id).await?;
    let sender = resolve_chat_user_client(&client, auth_user.id).await?;
    // Release DB connection while reading multipart bytes and uploading to object storage.
    drop(client);

    let mut multipart = match multipart {
        Ok(mp) => mp,
        Err(_) => {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "Multipart form-data with at least one file is required".to_string(),
            ));
        }
    };

    let mut content = String::new();
    let mut staged: Vec<StagedChatFile> = Vec::new();
    let mut total_bytes: usize = 0;

    while let Some(mut field) = multipart
        .next_field()
        .await
        .map_err(|err| AppError::StatusMessage(err.status(), err.body_text()))?
    {
        let Some(field_name) = field.name().map(str::to_owned) else {
            continue;
        };

        if field_name == "content" && field.file_name().is_none() {
            let mut text_buf = Vec::new();
            while let Some(chunk) = field
                .chunk()
                .await
                .map_err(|err| AppError::StatusMessage(err.status(), err.body_text()))?
            {
                if text_buf.len().saturating_add(chunk.len())
                    > MAX_CHAT_ATTACHMENT_CONTENT_PART_BYTES
                {
                    return Err(AppError::PayloadTooLarge(
                        "Message caption exceeds maximum allowed size".to_string(),
                    ));
                }
                text_buf.extend_from_slice(&chunk);
            }
            if let Ok(raw_text) = String::from_utf8(text_buf) {
                content = sanitize_message_content(&raw_text);
            }
            continue;
        }

        if field_name != "file" {
            continue;
        }
        let Some(raw_file_name) = field.file_name().map(str::to_owned) else {
            continue;
        };

        if staged.len() >= MAX_CHAT_ATTACHMENTS_PER_MESSAGE {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                format!(
                    "At most {MAX_CHAT_ATTACHMENTS_PER_MESSAGE} files can be uploaded per message"
                ),
            ));
        }

        let declared_ct = field.content_type().map(str::to_owned);
        let mut file_bytes = Vec::new();
        while let Some(chunk) = field
            .chunk()
            .await
            .map_err(|err| AppError::StatusMessage(err.status(), err.body_text()))?
        {
            if file_bytes.len().saturating_add(chunk.len()) > MAX_CHAT_ATTACHMENT_FILE_BYTES {
                return Err(AppError::PayloadTooLarge(
                    "Attachment file exceeds 50 MB limit".to_string(),
                ));
            }
            if total_bytes.saturating_add(chunk.len()) > MAX_CHAT_ATTACHMENT_TOTAL_BYTES {
                return Err(AppError::PayloadTooLarge(
                    "Total attachment upload exceeds 100 MB limit".to_string(),
                ));
            }
            total_bytes = total_bytes.saturating_add(chunk.len());
            file_bytes.extend_from_slice(&chunk);
        }

        if file_bytes.is_empty() {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "Empty files are not allowed".to_string(),
            ));
        }

        let file_name = sanitize_attachment_filename(&raw_file_name);
        let mime_type =
            detect_chat_attachment_mime(&file_bytes, declared_ct.as_deref(), &file_name);
        let kind = classify_attachment_kind(&mime_type).to_string();

        staged.push(StagedChatFile {
            id: generate_uuid(),
            file_name,
            mime_type,
            kind,
            bytes: file_bytes,
        });
    }

    if staged.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "At least one file is required".to_string(),
        ));
    }

    let mut uploaded_targets: Vec<UploadedObjectTarget> = Vec::with_capacity(staged.len());
    let mut inserts: Vec<ChatAttachmentInsert> = Vec::with_capacity(staged.len());

    if let Some(ref s3) = state.s3 {
        let bucket = s3.chat_bucket().to_string();
        for file in staged {
            let size_bytes = i64::try_from(file.bytes.len()).unwrap_or(i64::MAX);
            let key = format!("chat/{conv_id}/{}/{}", file.id, file.file_name);
            if let Err(err) = s3
                .put_object(&bucket, &key, file.bytes, &file.mime_type)
                .await
            {
                rollback_uploaded_targets(&state, &uploaded_targets).await;
                return Err(AppError::Internal(err));
            }
            uploaded_targets.push(UploadedObjectTarget::S3 {
                bucket: bucket.clone(),
                key: key.clone(),
            });
            inserts.push(ChatAttachmentInsert {
                id: file.id,
                storage_backend: "s3".to_string(),
                storage_bucket: bucket.clone(),
                storage_key: key,
                file_name: file.file_name,
                mime_type: file.mime_type,
                size_bytes,
                kind: file.kind,
            });
        }
    } else {
        let conv_dir = state
            .images_dir
            .join("chat-attachments")
            .join(conv_id.to_string());
        tokio::fs::create_dir_all(&conv_dir)
            .await
            .map_err(|err| AppError::Internal(err.to_string()))?;
        for file in staged {
            let size_bytes = i64::try_from(file.bytes.len()).unwrap_or(i64::MAX);
            let rel_key = format!("chat-attachments/{conv_id}/{}", file.id);
            let dest_path = state.images_dir.join(&rel_key);
            if let Err(err) = tokio::fs::write(&dest_path, &file.bytes).await {
                rollback_uploaded_targets(&state, &uploaded_targets).await;
                return Err(AppError::Internal(err.to_string()));
            }
            uploaded_targets.push(UploadedObjectTarget::Local(dest_path));
            inserts.push(ChatAttachmentInsert {
                id: file.id,
                storage_backend: "local".to_string(),
                storage_bucket: String::new(),
                storage_key: rel_key,
                file_name: file.file_name,
                mime_type: file.mime_type,
                size_bytes,
                kind: file.kind,
            });
        }
    }

    let preview = make_attachment_message_preview(&content, &inserts);

    let mut client = match state.db.get().await {
        Ok(c) => c,
        Err(err) => {
            rollback_uploaded_targets(&state, &uploaded_targets).await;
            return Err(err.into());
        }
    };

    let (msg_doc, updated_conv, att_docs) =
        match ChatMessageDoc::insert_with_attachments_and_touch_conversation_client(
            &mut client,
            conv_id,
            &sender,
            &content,
            &preview,
            &inserts,
        )
        .await
        {
            Ok(result) => result,
            Err(err) => {
                rollback_uploaded_targets(&state, &uploaded_targets).await;
                return Err(err);
            }
        };

    let attachments: Vec<ChatAttachmentViewJson> = att_docs
        .iter()
        .map(ChatAttachmentDoc::to_view_json)
        .collect();
    let sender_nickname =
        ChatConversationDoc::get_member_nickname_client(&client, conv_id, auth_user.id)
            .await
            .ok()
            .flatten();
    let sticker_base_url = state.config.sticker_base_url();
    let msg_view = msg_doc.to_view_json_full(
        sender_nickname,
        attachments.clone(),
        Vec::new(),
        &sticker_base_url,
    );

    let conversation = match broadcast_and_load_conversation_with_client(
        &state,
        &client,
        &updated_conv,
        auth_user.id,
        "message_created",
        Some(msg_view.clone()),
    )
    .await
    {
        Ok(view) => view,
        Err(err) => {
            tracing::warn!(
                conversation_id = %conv_id,
                message_id = %msg_view.id,
                error = ?err,
                "Post-commit chat attachment broadcast/reload failed; returning committed message"
            );
            updated_conv.to_view_json(auth_user.id, &[], 0)
        }
    };

    Ok(express_json(
        StatusCode::CREATED,
        &UploadChatAttachmentsResponse {
            message: msg_view,
            conversation,
            attachments,
        },
    ))
}

/// `GET /api/chat/attachments/{id}/download` — authenticated streaming proxy (accepts Bearer or `?token=`).
async fn download_chat_attachment(
    State(state): State<AppState>,
    headers: HeaderMap,
    Path(raw_id): Path<String>,
    Query(query): Query<AttachmentDownloadQuery>,
) -> Result<Response, AppError> {
    let auth_user = authenticate_header_or_query_token(
        &headers,
        query.token.as_deref(),
        &state.config.access_token_secret,
    )?;
    let attachment_id = parse_uuid_id(&raw_id, "Attachment")?;

    let client = state.db.get().await?;
    let Some(att) = ChatAttachmentDoc::find_by_id_client(&client, attachment_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Attachment not found".to_string(),
        ));
    };
    if !ChatConversationDoc::is_member_client(&client, att.conversation_id, auth_user.id).await? {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You are not a member of this conversation".to_string(),
        ));
    }
    // Release DB connection before streaming file bytes.
    drop(client);

    let inline_requested = query
        .inline
        .as_deref()
        .is_some_and(|v| v == "1" || v.eq_ignore_ascii_case("true"));
    let expected_len = u64::try_from(att.size_bytes).ok();
    let requested_range = headers
        .get(header::RANGE)
        .and_then(|v| v.to_str().ok())
        .and_then(ByteRangeSpec::parse);

    let (status, body, content_length, content_range) = match att.storage_backend.as_str() {
        "s3" => {
            let Some(ref s3) = state.s3 else {
                return Err(AppError::StatusMessage(
                    StatusCode::SERVICE_UNAVAILABLE,
                    "Object storage is not configured".to_string(),
                ));
            };
            let bucket = if att.storage_bucket.is_empty() {
                s3.chat_bucket()
            } else {
                att.storage_bucket.as_str()
            };
            let range_header = requested_range.map(ByteRangeSpec::to_header_value);
            match s3
                .get_object_with_range(bucket, &att.storage_key, range_header.as_deref())
                .await
            {
                Ok(stream) => {
                    let len = if stream.status == StatusCode::PARTIAL_CONTENT {
                        stream.content_length.or_else(|| {
                            stream
                                .content_range
                                .as_deref()
                                .and_then(parse_content_range_length)
                        })
                    } else {
                        stream.content_length.or(expected_len)
                    };
                    (stream.status, stream.body, len, stream.content_range)
                }
                Err(S3GetError::NotFound) => {
                    return Err(AppError::StatusMessage(
                        StatusCode::NOT_FOUND,
                        "Attachment file not found".to_string(),
                    ));
                }
                Err(S3GetError::RangeNotSatisfiable { content_range }) => {
                    let fallback_cr =
                        content_range.or_else(|| expected_len.map(|n| format!("bytes */{n}")));
                    return Ok(build_range_not_satisfiable_response(fallback_cr.as_deref()));
                }
                Err(S3GetError::Upstream(err)) => return Err(AppError::Internal(err)),
            }
        }
        "local" => {
            let path = resolve_safe_local_attachment_path(&state.images_dir, &att.storage_key)?;
            let mut file = match tokio::fs::File::open(&path).await {
                Ok(f) => f,
                Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
                    return Err(AppError::StatusMessage(
                        StatusCode::NOT_FOUND,
                        "Attachment file not found".to_string(),
                    ));
                }
                Err(err) => return Err(AppError::Internal(err.to_string())),
            };
            let total_len = file.metadata().await.ok().map(|m| m.len()).or(expected_len);
            if let (Some(spec), Some(total)) = (requested_range, total_len) {
                let Some((start, end)) = spec.resolve(total) else {
                    return Ok(build_range_not_satisfiable_response(Some(&format!(
                        "bytes */{total}"
                    ))));
                };
                file.seek(std::io::SeekFrom::Start(start))
                    .await
                    .map_err(|err| AppError::Internal(err.to_string()))?;
                let slice_len = end - start + 1;
                let file_stream =
                    stream::try_unfold((file, slice_len), |(mut f, remaining)| async move {
                        if remaining == 0 {
                            return Ok(None);
                        }
                        let to_read =
                            usize::try_from(remaining.min(LOCAL_STREAM_CHUNK_BYTES as u64))
                                .unwrap_or(LOCAL_STREAM_CHUNK_BYTES);
                        let mut buf = vec![0u8; to_read];
                        match f.read(&mut buf).await {
                            Ok(0) => Ok(None),
                            Ok(n) => {
                                buf.truncate(n);
                                let next_remaining = remaining.saturating_sub(n as u64);
                                Ok(Some((Bytes::from(buf), (f, next_remaining))))
                            }
                            Err(err) => Err(err),
                        }
                    });
                (
                    StatusCode::PARTIAL_CONTENT,
                    Body::from_stream(file_stream),
                    Some(slice_len),
                    Some(format!("bytes {start}-{end}/{total}")),
                )
            } else {
                let file_stream = stream::try_unfold(file, |mut f| async move {
                    let mut buf = vec![0u8; LOCAL_STREAM_CHUNK_BYTES];
                    match f.read(&mut buf).await {
                        Ok(0) => Ok(None),
                        Ok(n) => {
                            buf.truncate(n);
                            Ok(Some((Bytes::from(buf), f)))
                        }
                        Err(err) => Err(err),
                    }
                });
                (
                    StatusCode::OK,
                    Body::from_stream(file_stream),
                    total_len,
                    None,
                )
            }
        }
        _ => {
            return Err(AppError::Internal(
                "Unsupported attachment storage backend".to_string(),
            ));
        }
    };

    Ok(build_attachment_download_response(
        body,
        AttachmentDownloadMeta {
            status,
            raw_mime: &att.mime_type,
            raw_file_name: &att.file_name,
            content_length,
            content_range: content_range.as_deref(),
            inline_requested,
        },
    ))
}

/// `POST /api/chat/messages/{id}/reactions` — toggle caller's emoji reaction on a chat message
/// and broadcast per-recipient `message_reaction_updated` over SSE.
async fn toggle_message_reaction(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
    AppJson(body): AppJson<ToggleReactionRequest>,
) -> Result<Response, AppError> {
    let message_id = parse_uuid_id(&raw_id, "Message")?;
    let emoji = validate_reaction_emoji(&body.emoji)?;

    let mut client = state.db.get().await?;
    let Some(msg) = ChatMessageDoc::find_by_id_client(&client, message_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Message not found".to_string(),
        ));
    };
    let _conv =
        require_conversation_member_client(&client, msg.conversation_id, auth_user.id).await?;

    let (reacted, caller_reactions) =
        toggle_message_reaction_client(&mut client, message_id, auth_user.id, &emoji).await?;

    // Post-commit SSE broadcast tailored per member (`reactedByMe` and `totalUnread`).
    let broadcast_res: Result<(), AppError> = async {
        let members_map = ChatConversationDoc::list_members_for_conversations_client(
            &client,
            &[msg.conversation_id],
        )
        .await?;
        let members = members_map
            .get(&msg.conversation_id)
            .map_or(&[][..], Vec::as_slice);
        let member_ids: Vec<Uuid> = members.iter().map(|m| m.id).collect();
        let total_unread_map =
            ChatConversationDoc::count_total_unread_for_users_client(&client, &member_ids).await?;

        for member in members {
            let total_unread = total_unread_map.get(&member.id).copied().unwrap_or(0);
            let member_reactions = if member.id == auth_user.id {
                caller_reactions.clone()
            } else {
                personalize_reaction_summaries(&caller_reactions, member.id)
            };
            state.realtime.publish_chat(ChatStreamEvent {
                recipient_user_id: member.id,
                kind: "message_reaction_updated",
                total_unread,
                conversation: None,
                message: None,
                conversation_id: Some(msg.conversation_id),
                reader_user_id: None,
                last_read_at: None,
                call: None,
                message_id: Some(message_id),
                actor_user_id: Some(auth_user.id),
                emoji: Some(emoji.clone()),
                reacted: Some(reacted),
                reactions: Some(member_reactions),
            });
        }
        Ok(())
    }
    .await;

    if let Err(err) = broadcast_res {
        tracing::warn!(
            conversation_id = %msg.conversation_id,
            message_id = %message_id,
            error = ?err,
            "Post-commit reaction SSE broadcast failed; returning committed toggle"
        );
    }

    Ok(express_json(
        StatusCode::OK,
        &ToggleReactionResponse {
            conversation_id: msg.conversation_id,
            message_id,
            emoji,
            reacted,
            reactions: caller_reactions,
        },
    ))
}

/// `GET /api/chat/stream` (and alias `GET /api/chat/events`) — live SSE chat & presence stream
/// authenticated via `Authorization: Bearer <jwt>` OR `?token=<jwt>` query param.
///
/// Accepts optional `?presence=active|background` and `?sessionId=<1..=64>`.
/// Connecting NEVER passively marks a user online (preventing Android `ChatBubbleSseService`
/// background streams from falsely marking users online); for non-background streams with a
/// valid `sessionId`, dropping the SSE stream unregisters that foreground session immediately.
async fn stream_chat(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(query): Query<ChatStreamQuery>,
) -> Result<Response, AppError> {
    let auth_user = authenticate_header_or_query_token(
        &headers,
        query.token.as_deref(),
        &state.config.access_token_secret,
    )?;

    let is_background = query
        .presence
        .as_deref()
        .is_some_and(|mode| mode.trim().eq_ignore_ascii_case("background"));

    let rx = state.realtime.subscribe_chat();
    let presence_rx = state.realtime.subscribe_presence();
    let shutdown_rx = state.realtime.subscribe_shutdown();
    let total_unread = ChatConversationDoc::count_total_unread(&state.db, auth_user.id).await?;

    let presence_guard = if is_background {
        None
    } else {
        query
            .session_id
            .as_deref()
            .and_then(|raw| validate_session_id(raw).ok())
            .map(|session_id| PresenceStreamGuard {
                state: state.clone(),
                user_id: auth_user.id,
                session_id,
                shutdown_rx: state.realtime.subscribe_shutdown(),
            })
    };

    let event_stream = build_chat_sse_stream(
        auth_user.id,
        total_unread,
        rx,
        presence_rx,
        shutdown_rx,
        presence_guard,
    );

    let mut res = Sse::new(event_stream)
        .keep_alive(
            KeepAlive::new()
                .interval(Duration::from_secs(SSE_KEEPALIVE_SECS))
                .text("ping"),
        )
        .into_response();

    let headers = res.headers_mut();
    headers.insert(
        header::CACHE_CONTROL,
        HeaderValue::from_static("private, no-store, no-cache, no-transform"),
    );
    headers.insert(
        HeaderName::from_static("x-accel-buffering"),
        HeaderValue::from_static("no"),
    );
    Ok(res)
}

fn build_chat_sse_stream(
    user_id: Uuid,
    total_unread: u64,
    rx: broadcast::Receiver<ChatStreamEvent>,
    presence_rx: broadcast::Receiver<PresenceStreamEvent>,
    shutdown_rx: watch::Receiver<bool>,
    presence_guard: Option<PresenceStreamGuard>,
) -> impl futures_util::Stream<Item = Result<Event, Infallible>> {
    let initial_state = ChatSseState::Initial {
        user_id,
        total_unread,
        rx,
        presence_rx,
        shutdown_rx,
        _presence_guard: presence_guard,
    };

    stream::unfold(initial_state, |state| async move {
        match state {
            ChatSseState::Initial {
                user_id,
                total_unread,
                rx,
                presence_rx,
                shutdown_rx,
                _presence_guard,
            } => {
                if *shutdown_rx.borrow() {
                    return None;
                }
                let connected = ChatConnectedEvent { total_unread };
                let payload = serde_json::to_string(&connected).unwrap_or_else(|_| "{}".into());
                let event = Event::default().event("connected").data(payload);
                Some((
                    Ok::<Event, Infallible>(event),
                    ChatSseState::Subscribed {
                        user_id,
                        rx,
                        presence_rx,
                        shutdown_rx,
                        _presence_guard,
                    },
                ))
            }
            ChatSseState::Subscribed {
                user_id,
                mut rx,
                mut presence_rx,
                mut shutdown_rx,
                _presence_guard,
            } => loop {
                if *shutdown_rx.borrow() {
                    return None;
                }
                tokio::select! {
                    biased;
                    changed = shutdown_rx.changed() => {
                        match changed {
                            Ok(()) if *shutdown_rx.borrow() => return None,
                            Ok(()) => {}
                            Err(_) => return None,
                        }
                    }
                    recv = rx.recv() => {
                        match recv {
                            Ok(ev) if ev.recipient_user_id == user_id => {
                                if let Ok(payload) = serde_json::to_string(&ev) {
                                    let event = Event::default().event("chat").data(payload);
                                    return Some((
                                        Ok::<Event, Infallible>(event),
                                        ChatSseState::Subscribed {
                                            user_id,
                                            rx,
                                            presence_rx,
                                            shutdown_rx,
                                            _presence_guard,
                                        },
                                    ));
                                }
                            }
                            Ok(_) => {}
                            Err(broadcast::error::RecvError::Lagged(_)) => {
                                let event = Event::default()
                                    .event(SSE_RESYNC_EVENT)
                                    .data(SSE_RESYNC_DATA);
                                return Some((
                                    Ok::<Event, Infallible>(event),
                                    ChatSseState::Subscribed {
                                        user_id,
                                        rx,
                                        presence_rx,
                                        shutdown_rx,
                                        _presence_guard,
                                    },
                                ));
                            }
                            Err(broadcast::error::RecvError::Closed) => return None,
                        }
                    }
                    pres = presence_rx.recv() => {
                        match pres {
                            Ok(ev) if ev.recipient_user_id == user_id => {
                                if let Ok(payload) = serde_json::to_string(&ev) {
                                    let event = Event::default()
                                        .event("presence_updated")
                                        .data(payload);
                                    return Some((
                                        Ok::<Event, Infallible>(event),
                                        ChatSseState::Subscribed {
                                            user_id,
                                            rx,
                                            presence_rx,
                                            shutdown_rx,
                                            _presence_guard,
                                        },
                                    ));
                                }
                            }
                            Ok(_) => {}
                            Err(broadcast::error::RecvError::Lagged(_)) => {
                                let event = Event::default()
                                    .event(SSE_RESYNC_EVENT)
                                    .data(SSE_RESYNC_DATA);
                                return Some((
                                    Ok::<Event, Infallible>(event),
                                    ChatSseState::Subscribed {
                                        user_id,
                                        rx,
                                        presence_rx,
                                        shutdown_rx,
                                        _presence_guard,
                                    },
                                ));
                            }
                            Err(broadcast::error::RecvError::Closed) => return None,
                        }
                    }
                }
            },
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_unique_uuids_deduplicates_preserving_order_and_rejects_invalid() {
        let u1 = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0001);
        let u2 = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0002);
        let raw = vec![
            u1.to_string(),
            u2.to_string().to_ascii_uppercase(),
            u1.to_string(),
        ];
        assert_eq!(parse_unique_uuids(&raw, "User").ok(), Some(vec![u1, u2]));

        let invalid = vec![u1.to_string(), "not-a-uuid".to_string()];
        let err = parse_unique_uuids(&invalid, "User");
        assert!(err.is_err());
        if let Err(e) = err {
            assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
        }
    }

    #[test]
    fn prepare_forward_targets_deduplicates_author_and_rejects_empty_or_oversized_before_db() {
        let caller = Uuid::from_u128(1);
        let author = Uuid::from_u128(2);
        let peer = Uuid::from_u128(3);
        let conv = Uuid::from_u128(10);

        // Deduplicates author_dm_target when also listed in recipient_user_ids, and filters caller.
        let prepared = prepare_forward_targets(
            caller,
            Some(author),
            &[conv.to_string()],
            &[caller.to_string(), author.to_string(), peer.to_string()],
        );
        assert_eq!(prepared.ok(), Some((vec![conv], vec![author, peer])));

        // Empty targets (including self-only recipient) must reject with 400.
        let empty_err = prepare_forward_targets(caller, None, &[], &[caller.to_string()]);
        assert!(empty_err.is_err());
        if let Err(e) = empty_err {
            assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
        }

        // Exactly MAX_FORWARD_TARGETS succeeds (author deduplicated into 50 total).
        let forty_nine_convs: Vec<String> = (100_u128..149_u128)
            .map(|n| Uuid::from_u128(n).to_string())
            .collect();
        let exact_ok = prepare_forward_targets(
            caller,
            Some(author),
            &forty_nine_convs,
            &[author.to_string()],
        );
        assert!(exact_ok.is_ok());

        // Exceeding MAX_FORWARD_TARGETS (50 convs + 1 author = 51) must reject immediately with 400.
        let fifty_convs: Vec<String> = (100_u128..150_u128)
            .map(|n| Uuid::from_u128(n).to_string())
            .collect();
        let over_err = prepare_forward_targets(caller, Some(author), &fifty_convs, &[]);
        assert!(over_err.is_err());
        if let Err(e) = over_err {
            assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
        }
    }

    #[test]
    fn chat_response_dtos_serialize_with_expected_camel_case_keys() {
        let connected = ChatConnectedEvent { total_unread: 4 };
        assert_eq!(
            serde_json::to_string(&connected).ok().as_deref(),
            Some(r#"{"totalUnread":4}"#)
        );

        let conv_id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0099);
        let read_resp = MarkReadResponse {
            conversation_id: conv_id,
            unread_count: 0,
            total_unread: 1,
        };
        assert_eq!(
            serde_json::to_string(&read_resp).ok().as_deref(),
            Some(
                r#"{"conversationId":"550e8400-e29b-41d4-a716-446655440099","unreadCount":0,"totalUnread":1}"#
            )
        );

        let fwd_resp = ForwardPostResponse {
            forwarded_count: 0,
            conversations: Vec::new(),
            messages: Vec::new(),
        };
        assert_eq!(
            serde_json::to_string(&fwd_resp).ok().as_deref(),
            Some(r#"{"forwardedCount":0,"conversations":[],"messages":[]}"#)
        );
    }

    #[tokio::test]
    async fn chat_sse_stream_emits_resync_on_lag_and_exits_promptly_on_shutdown() {
        use futures_util::StreamExt;

        let hub = crate::units::util::realtime::RealtimeHub::new();
        let uid = Uuid::from_u128(0x9999);
        let rx = hub.subscribe_chat();
        let presence_rx = hub.subscribe_presence();
        let shutdown_rx = hub.subscribe_shutdown();
        let sse = Sse::new(build_chat_sse_stream(
            uid,
            3,
            rx,
            presence_rx,
            shutdown_rx,
            None,
        ))
        .into_response();
        let mut body_stream = sse.into_body().into_data_stream();

        // 1. First frame is `event: connected` with totalUnread=3.
        let connected = tokio::time::timeout(Duration::from_secs(2), body_stream.next())
            .await
            .ok()
            .flatten()
            .and_then(Result::ok)
            .unwrap_or_default();
        let connected_txt = String::from_utf8_lossy(&connected);
        assert!(
            connected_txt.contains("event: connected"),
            "{connected_txt}"
        );
        assert!(
            connected_txt.contains(r#"{"totalUnread":3}"#),
            "{connected_txt}"
        );

        // 2. Overflow channel capacity -> SSE emits `event: resync` with `data: {"resync":true}`.
        for _ in 0..520 {
            hub.publish_chat(ChatStreamEvent {
                recipient_user_id: Uuid::from_u128(0x1111),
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
        let resync = tokio::time::timeout(Duration::from_secs(2), body_stream.next())
            .await
            .ok()
            .flatten()
            .and_then(Result::ok)
            .unwrap_or_default();
        let resync_txt = String::from_utf8_lossy(&resync);
        assert!(resync_txt.contains("event: resync"), "{resync_txt}");
        assert!(
            resync_txt.contains(r#"data: {"resync":true}"#),
            "{resync_txt}"
        );

        // 3. Triggering graceful shutdown terminates the open stream immediately.
        hub.trigger_shutdown();
        let next_after_shutdown = tokio::time::timeout(Duration::from_secs(2), body_stream.next())
            .await
            .expect("SSE stream hung instead of exiting on shutdown");
        assert!(
            next_after_shutdown.is_none(),
            "expected SSE stream to terminate on shutdown"
        );
    }

    #[test]
    fn detect_chat_attachment_mime_blocks_svg_and_html_spoofing() {
        // Real PNG magic bytes
        let png_bytes = [0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0];
        assert_eq!(
            detect_chat_attachment_mime(&png_bytes, Some("application/octet-stream"), "photo.bin"),
            "image/png"
        );

        // SVG spoofed as image/png must be sniffed as image/svg+xml -> classified as "file"!
        let svg = b"<svg xmlns=\"http://www.w3.org/2000/svg\"><script>alert(1)</script></svg>";
        let svg_mime = detect_chat_attachment_mime(svg, Some("image/png"), "innocent.png");
        assert_eq!(svg_mime, "image/svg+xml");
        assert_eq!(classify_attachment_kind(&svg_mime), "file");

        // HTML spoofed as image/jpeg must be sniffed as text/html -> classified as "file"!
        let html = b"  <!DOCTYPE html><html><script>alert(1)</script></html>";
        let html_mime = detect_chat_attachment_mime(html, Some("image/jpeg"), "pic.jpg");
        assert_eq!(html_mime, "text/html");
        assert_eq!(classify_attachment_kind(&html_mime), "file");

        // PDF magic bytes
        assert_eq!(
            detect_chat_attachment_mime(b"%PDF-1.7\n...", None, "doc.bin"),
            "application/pdf"
        );

        // Video magic bytes + extension fallbacks
        let mp4_ftyp = [
            0x00, 0x00, 0x00, 0x18, b'f', b't', b'y', b'p', b'm', b'p', b'4', b'2', 0, 0, 0, 0,
        ];
        let mp4_mime =
            detect_chat_attachment_mime(&mp4_ftyp, Some("application/octet-stream"), "clip.bin");
        assert_eq!(mp4_mime, "video/mp4");
        assert_eq!(classify_attachment_kind(&mp4_mime), "video");

        // M4A audio sharing ISO BMFF `isom` brand must NOT be misclassified as video/mp4
        let m4a_isom = [
            0x00, 0x00, 0x00, 0x18, b'f', b't', b'y', b'p', b'i', b's', b'o', b'm', 0, 0, 0, 0,
        ];
        assert_eq!(
            detect_chat_attachment_mime(&m4a_isom, Some("audio/mp4"), "voice.m4a"),
            "audio/mp4"
        );

        let qt_ftyp = [
            0x00, 0x00, 0x00, 0x14, b'f', b't', b'y', b'p', b'q', b't', b' ', b' ', 0, 0, 0, 0,
        ];
        let qt_mime = detect_chat_attachment_mime(&qt_ftyp, None, "iphone.mov");
        assert_eq!(qt_mime, "video/quicktime");
        assert_eq!(classify_attachment_kind(&qt_mime), "video");

        let m4v_ftyp = [
            0x00, 0x00, 0x00, 0x14, b'f', b't', b'y', b'p', b'M', b'4', b'V', b' ', 0, 0, 0, 0,
        ];
        let m4v_mime = detect_chat_attachment_mime(&m4v_ftyp, None, "clip.m4v");
        assert_eq!(m4v_mime, "video/x-m4v");
        assert_eq!(classify_attachment_kind(&m4v_mime), "video");

        assert_eq!(
            detect_chat_attachment_mime(b"OggS\x00\x02", None, "demo.ogv"),
            "video/ogg"
        );
        assert_eq!(
            detect_chat_attachment_mime(b"random", Some("video/webm"), "demo.webm"),
            "video/webm"
        );

        // SVG spoofed as video/mp4 must STILL be sniffed as image/svg+xml -> classified as "file"!
        let svg_as_video = detect_chat_attachment_mime(svg, Some("video/mp4"), "spoof.mp4");
        assert_eq!(svg_as_video, "image/svg+xml");
        assert_eq!(classify_attachment_kind(&svg_as_video), "file");
    }

    #[test]
    fn byte_range_spec_validates_formats_and_resolves_bounds() {
        assert_eq!(
            ByteRangeSpec::parse("bytes=0-1023"),
            Some(ByteRangeSpec::Bounded {
                start: 0,
                end: 1023
            })
        );
        assert_eq!(
            ByteRangeSpec::parse("  BYTES=1024-  "),
            Some(ByteRangeSpec::FromStart { start: 1024 })
        );
        assert_eq!(
            ByteRangeSpec::parse("bytes=-512"),
            Some(ByteRangeSpec::Suffix { suffix_len: 512 })
        );
        assert_eq!(
            ByteRangeSpec::Bounded { start: 0, end: 99 }.to_header_value(),
            "bytes=0-99"
        );
        assert_eq!(
            ByteRangeSpec::FromStart { start: 4096 }.to_header_value(),
            "bytes=4096-"
        );
        assert_eq!(
            ByteRangeSpec::Suffix { suffix_len: 256 }.to_header_value(),
            "bytes=-256"
        );

        // Resolution against total length
        assert_eq!(
            ByteRangeSpec::Bounded { start: 0, end: 99 }.resolve(50),
            Some((0, 49))
        );
        assert_eq!(
            ByteRangeSpec::Bounded { start: 50, end: 99 }.resolve(50),
            None
        );
        assert_eq!(
            ByteRangeSpec::FromStart { start: 10 }.resolve(50),
            Some((10, 49))
        );
        assert_eq!(ByteRangeSpec::FromStart { start: 50 }.resolve(50), None);
        assert_eq!(
            ByteRangeSpec::Suffix { suffix_len: 10 }.resolve(50),
            Some((40, 49))
        );
        assert_eq!(
            ByteRangeSpec::Suffix { suffix_len: 999 }.resolve(50),
            Some((0, 49))
        );
        assert_eq!(ByteRangeSpec::FromStart { start: 0 }.resolve(0), None);

        // Invalid / unsupported range syntax returns None (ignored per RFC 9110 §14.2)
        for invalid in [
            "",
            "items=0-10",
            "bytes=",
            "bytes=-",
            "bytes=-0",
            "bytes=10-5",
            "bytes=0-10, 20-30",
            "bytes=abc-def",
            "bytes=+0-10",
            "bytes=0-10\r\nX-Injected: 1",
        ] {
            assert_eq!(
                ByteRangeSpec::parse(invalid),
                None,
                "expected invalid Range to be rejected: {invalid:?}"
            );
        }

        assert_eq!(parse_content_range_length("bytes 0-4/11"), Some(5));
        assert_eq!(parse_content_range_length("bytes 100-199/*"), Some(100));
        assert_eq!(parse_content_range_length("bytes */11"), None);
    }

    #[test]
    fn attachment_download_response_enforces_mime_disposition_range_and_csp_security_headers() {
        let header_val = |res: &Response, name: &HeaderName| -> Option<String> {
            res.headers()
                .get(name)
                .and_then(|v| v.to_str().ok())
                .map(str::to_string)
        };

        // 1. Inline allowed image with ?inline=1 -> inline + Accept-Ranges + CSP sandbox + nosniff + max-age=3600
        let img_res = build_attachment_download_response(
            Body::from("img"),
            AttachmentDownloadMeta {
                status: StatusCode::OK,
                raw_mime: "image/png",
                raw_file_name: "ảnh bìa.png",
                content_length: Some(3),
                content_range: None,
                inline_requested: true,
            },
        );
        assert_eq!(img_res.status(), StatusCode::OK);
        assert_eq!(
            header_val(&img_res, &header::CONTENT_TYPE).as_deref(),
            Some("image/png")
        );
        assert_eq!(
            header_val(&img_res, &header::ACCEPT_RANGES).as_deref(),
            Some("bytes")
        );
        assert_eq!(
            header_val(&img_res, &header::X_CONTENT_TYPE_OPTIONS).as_deref(),
            Some("nosniff")
        );
        assert_eq!(
            header_val(&img_res, &header::CACHE_CONTROL).as_deref(),
            Some("private, max-age=3600")
        );
        assert_eq!(
            header_val(&img_res, &header::CONTENT_LENGTH).as_deref(),
            Some("3")
        );
        assert_eq!(
            header_val(&img_res, &header::ACCESS_CONTROL_EXPOSE_HEADERS).as_deref(),
            Some("Content-Disposition, Content-Length, Content-Range, Accept-Ranges")
        );
        assert_eq!(
            header_val(&img_res, &header::CONTENT_SECURITY_POLICY).as_deref(),
            Some("sandbox")
        );
        let img_cd = header_val(&img_res, &header::CONTENT_DISPOSITION).unwrap_or_default();
        assert!(img_cd.starts_with("inline; filename=\""), "{img_cd}");
        assert!(
            img_cd.contains("filename*=UTF-8''%E1%BA%A3nh%20b%C3%ACa.png"),
            "{img_cd}"
        );

        // 2. Safe inline videos with ?inline=1 + 206 Partial Content preserve Range & security headers
        for video_mime in [
            "video/mp4",
            "video/webm",
            "video/quicktime",
            "video/ogg",
            "video/x-m4v",
        ] {
            let vid_res = build_attachment_download_response(
                Body::from("01234"),
                AttachmentDownloadMeta {
                    status: StatusCode::PARTIAL_CONTENT,
                    raw_mime: video_mime,
                    raw_file_name: "demo clip.mp4",
                    content_length: Some(5),
                    content_range: Some("bytes 0-4/100"),
                    inline_requested: true,
                },
            );
            assert_eq!(vid_res.status(), StatusCode::PARTIAL_CONTENT);
            assert_eq!(
                header_val(&vid_res, &header::CONTENT_TYPE).as_deref(),
                Some(video_mime)
            );
            assert_eq!(
                header_val(&vid_res, &header::CONTENT_RANGE).as_deref(),
                Some("bytes 0-4/100")
            );
            assert_eq!(
                header_val(&vid_res, &header::CONTENT_LENGTH).as_deref(),
                Some("5")
            );
            assert_eq!(
                header_val(&vid_res, &header::ACCEPT_RANGES).as_deref(),
                Some("bytes")
            );
            assert_eq!(
                header_val(&vid_res, &header::CACHE_CONTROL).as_deref(),
                Some("private, max-age=3600")
            );
            assert_eq!(
                header_val(&vid_res, &header::X_CONTENT_TYPE_OPTIONS).as_deref(),
                Some("nosniff")
            );
            assert_eq!(
                header_val(&vid_res, &header::CONTENT_SECURITY_POLICY).as_deref(),
                Some("sandbox")
            );
            let cd = header_val(&vid_res, &header::CONTENT_DISPOSITION).unwrap_or_default();
            assert!(
                cd.starts_with("inline; filename=\"demo clip.mp4\""),
                "expected inline disposition for {video_mime}, got {cd}"
            );
        }

        // 3. Same image WITHOUT ?inline=1 -> attachment and no CSP sandbox required
        let dl_res = build_attachment_download_response(
            Body::from("img"),
            AttachmentDownloadMeta {
                status: StatusCode::OK,
                raw_mime: "image/png",
                raw_file_name: "photo.png",
                content_length: Some(3),
                content_range: None,
                inline_requested: false,
            },
        );
        let dl_cd = header_val(&dl_res, &header::CONTENT_DISPOSITION).unwrap_or_default();
        assert!(
            dl_cd.starts_with("attachment; filename=\"photo.png\""),
            "{dl_cd}"
        );
        assert!(header_val(&dl_res, &header::CONTENT_SECURITY_POLICY).is_none());

        // 4. Active web types (SVG, HTML, JS, XHTML, XML) ALWAYS forced to application/octet-stream + attachment even with ?inline=1!
        for active_mime in [
            "text/html",
            "application/xhtml+xml",
            "image/svg+xml",
            "application/javascript",
            "text/javascript",
            "application/xml",
            "text/xml",
        ] {
            let active_res = build_attachment_download_response(
                Body::from("<svg/>"),
                AttachmentDownloadMeta {
                    status: StatusCode::OK,
                    raw_mime: active_mime,
                    raw_file_name: "evil\"\r\n.svg",
                    content_length: Some(6),
                    content_range: None,
                    inline_requested: true,
                },
            );
            assert_eq!(
                header_val(&active_res, &header::CONTENT_TYPE).as_deref(),
                Some("application/octet-stream"),
                "expected octet-stream override for {active_mime}"
            );
            let cd = header_val(&active_res, &header::CONTENT_DISPOSITION).unwrap_or_default();
            assert!(
                cd.starts_with("attachment; "),
                "expected attachment disposition for {active_mime}, got {cd}"
            );
            assert!(
                !cd.contains('\r') && !cd.contains('\n'),
                "CRLF leaked: {cd}"
            );
            assert!(header_val(&active_res, &header::CONTENT_SECURITY_POLICY).is_none());
        }

        // 5. PDF allowed inline with ?inline=1 + CSP sandbox
        let pdf_res = build_attachment_download_response(
            Body::from("%PDF-1.7"),
            AttachmentDownloadMeta {
                status: StatusCode::OK,
                raw_mime: "application/pdf",
                raw_file_name: "spec.pdf",
                content_length: Some(8),
                content_range: None,
                inline_requested: true,
            },
        );
        assert_eq!(
            header_val(&pdf_res, &header::CONTENT_TYPE).as_deref(),
            Some("application/pdf")
        );
        assert!(
            header_val(&pdf_res, &header::CONTENT_DISPOSITION)
                .unwrap_or_default()
                .starts_with("inline; ")
        );
        assert_eq!(
            header_val(&pdf_res, &header::CONTENT_SECURITY_POLICY).as_deref(),
            Some("sandbox")
        );

        // 6. 416 Range Not Satisfiable preserves Content-Range + Accept-Ranges
        let r416 = build_range_not_satisfiable_response(Some("bytes */4096"));
        assert_eq!(r416.status(), StatusCode::RANGE_NOT_SATISFIABLE);
        assert_eq!(
            header_val(&r416, &header::CONTENT_RANGE).as_deref(),
            Some("bytes */4096")
        );
        assert_eq!(
            header_val(&r416, &header::ACCEPT_RANGES).as_deref(),
            Some("bytes")
        );
        assert_eq!(
            header_val(&r416, &header::X_CONTENT_TYPE_OPTIONS).as_deref(),
            Some("nosniff")
        );
    }

    #[test]
    fn resolve_safe_local_attachment_path_blocks_traversal_and_absolute_paths() {
        let base = StdPath::new("/app/data/images");
        assert!(resolve_safe_local_attachment_path(base, "chat-attachments/c1/a1").is_ok());
        assert!(resolve_safe_local_attachment_path(base, "../secret.txt").is_err());
        assert!(
            resolve_safe_local_attachment_path(base, "chat-attachments/../../etc/passwd").is_err()
        );
        assert!(resolve_safe_local_attachment_path(base, "").is_err());
    }

    #[test]
    fn reaction_sse_event_serializes_canonical_camel_case_fields_and_empty_array() {
        let conv_id = Uuid::from_u128(10);
        let msg_id = Uuid::from_u128(20);
        let actor_id = Uuid::from_u128(30);
        let peer_id = Uuid::from_u128(40);

        let ev = ChatStreamEvent {
            recipient_user_id: peer_id,
            kind: "message_reaction_updated",
            total_unread: 3,
            conversation: None,
            message: None,
            conversation_id: Some(conv_id),
            reader_user_id: None,
            last_read_at: None,
            call: None,
            message_id: Some(msg_id),
            actor_user_id: Some(actor_id),
            emoji: Some("👍".to_string()),
            reacted: Some(true),
            reactions: Some(vec![ChatReactionSummaryJson {
                emoji: "👍".to_string(),
                count: 2,
                user_ids: vec![actor_id, peer_id],
                reacted_by_me: true,
            }]),
        };

        let val = serde_json::to_value(&ev).expect("serialize reaction event");
        assert_eq!(val["kind"], "message_reaction_updated");
        assert_eq!(val["conversationId"], conv_id.to_string());
        assert_eq!(val["totalUnread"], 3);
        assert_eq!(val["messageId"], msg_id.to_string());
        assert_eq!(val["actorUserId"], actor_id.to_string());
        assert_eq!(val["emoji"], "👍");
        assert_eq!(val["reacted"], true);
        assert_eq!(val["reactions"][0]["emoji"], "👍");
        assert_eq!(val["reactions"][0]["count"], 2);
        assert_eq!(val["reactions"][0]["reactedByMe"], true);
        assert!(val.get("recipientUserId").is_none());

        // Empty reactions array is still serialized when `Some(vec![])` so clients clear removed pills.
        let cleared = ChatStreamEvent {
            reacted: Some(false),
            reactions: Some(Vec::new()),
            ..ev
        };
        let cleared_val = serde_json::to_value(&cleared).expect("serialize cleared event");
        assert_eq!(cleared_val["reacted"], false);
        assert_eq!(cleared_val["reactions"], serde_json::json!([]));
    }

    fn build_chat_test_app_with_state(
        s3_public_url: Option<&str>,
    ) -> (
        crate::units::util::middleware::routing::ExpressApp,
        AppState,
    ) {
        use std::sync::Arc;
        use std::time::Instant;

        use crate::units::util::config::{AppConfig, S3Config};
        use crate::units::util::db::create_lazy_pool;
        use crate::units::util::middleware::routing::{ExpressApp, express_not_found_handler};
        use crate::units::util::realtime::RealtimeHub;
        use crate::units::util::state::{build_oidc_http_client, derive_cookie_key};
        use crate::units::util::stickers::StickerRateLimiter;

        let database_url =
            "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test".to_string();
        let db = create_lazy_pool(&database_url).expect("create lazy pool");
        let http_client = build_oidc_http_client().expect("build http client");
        let s3 = s3_public_url.map(|public_url| S3Config {
            endpoint: "https://s3.example.test".to_string(),
            public_url: public_url.to_string(),
            bucket: "cnc-blog".to_string(),
            chat_bucket: "cnc-blog-chat".to_string(),
            region: "us-east-1".to_string(),
            access_key_id: "test-key".to_string(),
            secret_access_key: "test-secret".to_string(),
        });
        let config = Arc::new(AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url,
            access_token_secret: "chat-sticker-test-secret".to_string(),
            session_secret: "chat-sticker-test-session".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: PathBuf::from("src/images"),
            rauthy: None,
            livekit: None,
            s3,
        });
        let state = AppState {
            cookie_key: derive_cookie_key(&config.session_secret),
            config,
            db,
            http_client,
            start_time: Instant::now(),
            images_dir: PathBuf::from("src/images"),
            realtime: RealtimeHub::new(),
            presence: PresenceHub::new(),
            s3: None,
            sticker_rate_limiter: StickerRateLimiter::new(),
        };
        let router = json_routes()
            .merge(sse_routes())
            .merge(upload_routes())
            .merge(download_routes())
            .method_not_allowed_fallback(express_not_found_handler)
            .fallback(express_not_found_handler)
            .with_state(state.clone());
        (
            ExpressApp::new(router, "http://localhost:3000".to_string()),
            state,
        )
    }

    fn build_chat_test_app(
        s3_public_url: Option<&str>,
    ) -> crate::units::util::middleware::routing::ExpressApp {
        build_chat_test_app_with_state(s3_public_url).0
    }

    #[tokio::test]
    async fn head_chat_attachment_download_routes_to_handler_without_404_or_405() {
        use axum::http::{Method, Request};

        let app = build_chat_test_app(None);
        let att_id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_00bb);
        let req = Request::builder()
            .method(Method::HEAD)
            .uri(format!("/api/Chat/Attachments/{att_id}/Download?inline=1"))
            .body(Body::empty())
            .expect("build HEAD download request");
        let res = app.call(req).await;
        // Reaches `download_chat_attachment` auth check (401), confirming Axum handles HEAD natively.
        assert_eq!(res.status(), StatusCode::UNAUTHORIZED);
    }

    #[tokio::test]
    async fn get_chat_stickers_returns_catalog_with_cache_control_and_base_url_override() {
        use axum::body::to_bytes;
        use axum::http::{Method, Request};

        // 1. Default fallback CDN URL when S3 is not configured.
        let app_default = build_chat_test_app(None);
        let req = Request::builder()
            .method(Method::GET)
            .uri("/api/Chat/Stickers/")
            .body(Body::empty())
            .expect("build GET stickers request");
        let res = app_default.call(req).await;
        assert_eq!(res.status(), StatusCode::OK);
        assert_eq!(
            res.headers()
                .get(header::CACHE_CONTROL)
                .and_then(|v| v.to_str().ok()),
            Some("public, max-age=3600")
        );
        let bytes = to_bytes(res.into_body(), 1024 * 1024)
            .await
            .expect("read stickers body");
        let json: serde_json::Value =
            serde_json::from_slice(&bytes).expect("parse stickers response");
        assert_eq!(json["packs"].as_array().map(Vec::len), Some(3));
        assert_eq!(json["packs"][0]["id"], "capybara");
        assert_eq!(json["packs"][0]["name"], "Capybara Chill");
        assert_eq!(
            json["packs"][0]["iconUrl"],
            "https://s3.codeandcafe.com/cnc-blog/stickers/capybara/hi.webp"
        );
        assert_eq!(
            json["packs"][0]["stickers"].as_array().map(Vec::len),
            Some(20)
        );
        assert_eq!(json["packs"][1]["id"], "cat_meme");
        assert_eq!(
            json["packs"][1]["stickers"].as_array().map(Vec::len),
            Some(12)
        );
        assert_eq!(json["packs"][2]["id"], "husky");
        assert_eq!(
            json["packs"][2]["stickers"].as_array().map(Vec::len),
            Some(12)
        );

        // 2. Custom S3_PUBLIC_URL override (with trailing slash trimmed).
        let app_custom = build_chat_test_app(Some("https://cdn.custom.test/bucket/"));
        let req2 = Request::builder()
            .method(Method::GET)
            .uri("/api/chat/stickers")
            .body(Body::empty())
            .expect("build GET stickers request");
        let res2 = app_custom.call(req2).await;
        assert_eq!(res2.status(), StatusCode::OK);
        let bytes2 = to_bytes(res2.into_body(), 1024 * 1024)
            .await
            .expect("read custom stickers body");
        let json2: serde_json::Value =
            serde_json::from_slice(&bytes2).expect("parse custom stickers response");
        assert_eq!(
            json2["packs"][0]["iconUrl"],
            "https://cdn.custom.test/bucket/stickers/capybara/hi.webp"
        );
        assert_eq!(
            json2["packs"][0]["stickers"][3]["url"],
            "https://cdn.custom.test/bucket/stickers/capybara/coffee.webp"
        );
    }

    #[tokio::test]
    async fn send_message_rejects_invalid_and_partial_stickers_with_400_and_accepts_both_casings() {
        use axum::http::{Method, Request};

        // Deserialization accepts both camelCase and snake_case aliases.
        let camel: SendMessageRequest =
            serde_json::from_str(r#"{"stickerPackId":"capybara","stickerId":"party"}"#)
                .expect("decode camelCase");
        assert_eq!(camel.sticker_pack_id.as_deref(), Some("capybara"));
        assert_eq!(camel.sticker_id.as_deref(), Some("party"));

        let snake: SendMessageRequest =
            serde_json::from_str(r#"{"sticker_pack_id":"capybara","sticker_id":"shy"}"#)
                .expect("decode snake_case");
        assert_eq!(snake.sticker_pack_id.as_deref(), Some("capybara"));
        assert_eq!(snake.sticker_id.as_deref(), Some("shy"));

        // Direct validation helper checks.
        assert!(
            validate_send_sticker_request(None, None)
                .expect("empty ok")
                .is_none()
        );
        assert_eq!(
            validate_send_sticker_request(Some("capybara"), Some("hi"))
                .expect("valid sticker")
                .map(|s| s.id),
            Some("hi")
        );
        for (pack, id) in [
            (Some("capybara"), Some("nonexistent")),
            (Some("unknown_pack"), Some("hi")),
            (Some("capybara"), None),
            (None, Some("hi")),
            (Some("capybara"), Some("   ")),
        ] {
            let err = validate_send_sticker_request(pack, id);
            assert!(err.is_err(), "expected 400 for ({pack:?}, {id:?})");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }

        // End-to-end HTTP check with signed JWT against ExpressApp (rejects before DB call).
        let token = crate::units::util::middleware::auth::sign_jwt(
            JwtUser {
                id: Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0001),
                username: "tester".to_string(),
                email: "tester@example.test".to_string(),
            },
            "chat-sticker-test-secret",
        )
        .expect("sign jwt");
        let app = build_chat_test_app(None);
        let conv_id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_00aa);

        for invalid_body in [
            r#"{}"#,
            r#"{"content":"   "}"#,
            r#"{"stickerPackId":"capybara","stickerId":"does-not-exist"}"#,
            r#"{"stickerPackId":"fake","stickerId":"hi"}"#,
            r#"{"stickerPackId":"capybara"}"#,
            r#"{"stickerId":"hi"}"#,
            r#"{"stickerPackId":"capybara","stickerId":"hi","sharedPostRef":"some-slug"}"#,
        ] {
            let req = Request::builder()
                .method(Method::POST)
                .uri(format!("/api/chat/conversations/{conv_id}/messages"))
                .header(header::AUTHORIZATION, format!("Bearer {token}"))
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(invalid_body))
                .expect("build POST message request");
            let res = app.call(req).await;
            assert_eq!(
                res.status(),
                StatusCode::BAD_REQUEST,
                "expected 400 for payload {invalid_body}"
            );
        }
    }

    #[tokio::test]
    async fn sticker_rate_limited_response_emits_429_retry_after_and_vietnamese_copy() {
        use axum::body::to_bytes;

        let res = sticker_rate_limited_response(1_500);
        assert_eq!(res.status(), StatusCode::TOO_MANY_REQUESTS);
        assert_eq!(
            res.headers()
                .get(header::RETRY_AFTER)
                .and_then(|v| v.to_str().ok()),
            Some("2")
        );
        let bytes = to_bytes(res.into_body(), 1024)
            .await
            .expect("read 429 body");
        let json: serde_json::Value = serde_json::from_slice(&bytes).expect("parse 429 json");
        assert_eq!(json["error"], "STICKER_RATE_LIMITED");
        assert_eq!(
            json["message"],
            "Bạn gửi sticker hơi nhanh, chờ một chút nhé"
        );
        assert_eq!(json["retryAfterMs"], 1_500);
        let msg = json["message"].as_str().unwrap_or("");
        assert!(!msg.contains('—') && !msg.contains('–'));

        let res_sub_sec = sticker_rate_limited_response(400);
        assert_eq!(
            res_sub_sec
                .headers()
                .get(header::RETRY_AFTER)
                .and_then(|v| v.to_str().ok()),
            Some("1")
        );
        let sub_bytes = to_bytes(res_sub_sec.into_body(), 1024)
            .await
            .expect("read 400ms 429 body");
        let sub_json: serde_json::Value =
            serde_json::from_slice(&sub_bytes).expect("parse 400ms 429 json");
        assert_eq!(sub_json["retryAfterMs"], 400);
    }

    #[test]
    fn publish_conversation_events_broadcasts_tailored_message_created_to_all_members() {
        let hub = RealtimeHub::new();
        let mut rx = hub.subscribe_chat();
        let conv_id = Uuid::from_u128(0x10);
        let msg_id = Uuid::from_u128(0x20);
        let sender_id = Uuid::from_u128(0x30);
        let peer_id = Uuid::from_u128(0x40);
        let dt = chrono::DateTime::from_timestamp_millis(1_764_694_766_000)
            .unwrap_or(chrono::DateTime::UNIX_EPOCH);

        let members = vec![
            ChatParticipantJson {
                id: sender_id,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: String::new(),
                role: "member".to_string(),
                nickname: None,
                is_online: true,
                last_seen_at: Some("2026-12-16T16:48:00.000Z".to_string()),
                online_clients: vec!["web".to_string()],
            },
            ChatParticipantJson {
                id: peer_id,
                username: "minhnguyen".to_string(),
                full_name: "Minh Nguyễn".to_string(),
                avatar_url: String::new(),
                role: "member".to_string(),
                nickname: None,
                is_online: false,
                last_seen_at: None,
                online_clients: Vec::new(),
            },
        ];
        let conv = ChatConversationDoc {
            id: conv_id,
            kind: "direct".to_string(),
            title: String::new(),
            avatar_url: String::new(),
            last_message_preview: "Nhãn dán: Quẩy lên".to_string(),
            last_message_sender_id: Some(sender_id),
            last_message_at: dt,
            created_at: dt,
            updated_at: dt,
        };
        let msg_doc = ChatMessageDoc {
            id: msg_id,
            conversation_id: conv_id,
            sender_id,
            sender_username: "hieulm".to_string(),
            sender_full_name: "Hiếu Lương Minh".to_string(),
            sender_avatar_url: String::new(),
            content: String::new(),
            shared_post_id: None,
            shared_post_slug: None,
            shared_post_title: None,
            shared_post_description: None,
            shared_post_image: None,
            shared_post_categories: Vec::new(),
            shared_post_author_username: None,
            shared_post_author_full_name: None,
            sticker_pack_id: Some("capybara".to_string()),
            sticker_id: Some("party".to_string()),
            created_at: dt,
        };
        let msg_view =
            msg_doc.to_view_json_with_sticker_base("https://s3.codeandcafe.com/cnc-blog");

        let mut unread_map = HashMap::new();
        unread_map.insert(sender_id, (0, 2));
        unread_map.insert(peer_id, (1, 5));

        let caller_view = publish_conversation_events(
            &hub,
            &conv,
            &members,
            &unread_map,
            sender_id,
            "message_created",
            Some(msg_view.clone()),
        );
        assert_eq!(caller_view.unread_count, 0);
        assert_eq!(caller_view.title, "Minh Nguyễn");
        assert_eq!(caller_view.member_count, 2);
        assert_eq!(caller_view.peer_user.as_ref().map(|u| u.id), Some(peer_id));
        assert_eq!(caller_view.last_message_preview, "Nhãn dán: Quẩy lên");

        let ev_sender = rx.try_recv().expect("sender SSE event");
        assert_eq!(ev_sender.recipient_user_id, sender_id);
        assert_eq!(ev_sender.kind, "message_created");
        assert_eq!(ev_sender.total_unread, 2);
        assert_eq!(
            ev_sender.conversation.as_ref().map(|c| c.unread_count),
            Some(0)
        );
        assert_eq!(
            ev_sender
                .conversation
                .as_ref()
                .and_then(|c| c.peer_user.as_ref())
                .map(|u| u.id),
            Some(peer_id)
        );
        assert_eq!(ev_sender.message.as_ref().map(|m| m.id), Some(msg_id));

        let ev_peer = rx.try_recv().expect("peer SSE event");
        assert_eq!(ev_peer.recipient_user_id, peer_id);
        assert_eq!(ev_peer.kind, "message_created");
        assert_eq!(ev_peer.total_unread, 5);
        assert_eq!(
            ev_peer.conversation.as_ref().map(|c| c.unread_count),
            Some(1)
        );
        assert_eq!(
            ev_peer
                .conversation
                .as_ref()
                .and_then(|c| c.peer_user.as_ref())
                .map(|u| u.id),
            Some(sender_id)
        );
        assert_eq!(ev_peer.message.as_ref().map(|m| m.id), Some(msg_id));
        assert!(rx.try_recv().is_err());
    }

    #[test]
    fn sticker_message_created_sse_event_hydrates_camel_case_sticker_without_text() {
        let conv_id = Uuid::from_u128(0x10);
        let msg_id = Uuid::from_u128(0x20);
        let sender_id = Uuid::from_u128(0x30);
        let recipient_id = Uuid::from_u128(0x40);
        let dt = chrono::DateTime::from_timestamp_millis(1_764_694_766_000)
            .unwrap_or(chrono::DateTime::UNIX_EPOCH);

        let doc = ChatMessageDoc {
            id: msg_id,
            conversation_id: conv_id,
            sender_id,
            sender_username: "hieulm".to_string(),
            sender_full_name: "Hiếu Lương Minh".to_string(),
            sender_avatar_url: String::new(),
            content: String::new(),
            shared_post_id: None,
            shared_post_slug: None,
            shared_post_title: None,
            shared_post_description: None,
            shared_post_image: None,
            shared_post_categories: Vec::new(),
            shared_post_author_username: None,
            shared_post_author_full_name: None,
            sticker_pack_id: Some("capybara".to_string()),
            sticker_id: Some("party".to_string()),
            created_at: dt,
        };
        let msg_view = doc.to_view_json_with_sticker_base("https://s3.codeandcafe.com/cnc-blog");

        let ev = ChatStreamEvent {
            recipient_user_id: recipient_id,
            kind: "message_created",
            total_unread: 1,
            conversation: None,
            message: Some(msg_view),
            conversation_id: Some(conv_id),
            reader_user_id: None,
            last_read_at: None,
            call: None,
            message_id: None,
            actor_user_id: None,
            emoji: None,
            reacted: None,
            reactions: None,
        };

        let val = serde_json::to_value(&ev).expect("serialize sticker SSE event");
        assert_eq!(val["kind"], "message_created");
        assert_eq!(val["message"]["content"], "");
        assert_eq!(val["message"]["sticker"]["packId"], "capybara");
        assert_eq!(val["message"]["sticker"]["id"], "party");
        assert_eq!(
            val["message"]["sticker"]["url"],
            "https://s3.codeandcafe.com/cnc-blog/stickers/capybara/party.webp"
        );
        assert_eq!(val["message"]["sticker"]["label"]["vi"], "Quẩy lên");
        assert_eq!(val["message"]["sticker"]["label"]["en"], "Party!");
        assert_eq!(val["message"]["sticker"]["label"]["ja"], "やったー！");
        assert_eq!(val["message"]["sticker"]["width"], 512);
        assert_eq!(val["message"]["sticker"]["height"], 512);
        assert!(val["message"].get("attachments").is_none());
    }

    #[test]
    fn validate_group_avatar_image_enforces_magic_bytes_content_type_and_size_limit() {
        let jpeg = [0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10];
        let png = [0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0];
        let webp = [
            b'R', b'I', b'F', b'F', 0x10, 0x00, 0x00, 0x00, b'W', b'E', b'B', b'P',
        ];
        let gif89 = b"GIF89a\x01\x00\x01\x00";

        assert_eq!(
            validate_group_avatar_image(&jpeg, Some("image/jpeg")).ok(),
            Some(ValidatedAvatarImage {
                mime_type: "image/jpeg",
                extension: "jpg"
            })
        );
        assert_eq!(
            validate_group_avatar_image(&png, Some("IMAGE/PNG; charset=binary")).ok(),
            Some(ValidatedAvatarImage {
                mime_type: "image/png",
                extension: "png"
            })
        );
        assert_eq!(
            validate_group_avatar_image(&webp, Some("image/webp")).ok(),
            Some(ValidatedAvatarImage {
                mime_type: "image/webp",
                extension: "webp"
            })
        );
        assert_eq!(
            validate_group_avatar_image(gif89, Some("image/gif")).ok(),
            Some(ValidatedAvatarImage {
                mime_type: "image/gif",
                extension: "gif"
            })
        );

        // SVG / HTML spoofed as raster image must be rejected with 400.
        let svg = b"<svg xmlns=\"http://www.w3.org/2000/svg\"><script>alert(1)</script></svg>";
        let html = b"<!DOCTYPE html><html><script>alert(1)</script></html>";
        for (payload, ct) in [
            (svg.as_slice(), Some("image/png")),
            (svg.as_slice(), Some("image/svg+xml")),
            (html.as_slice(), Some("image/jpeg")),
            (html.as_slice(), Some("text/html")),
            (b"plain text bytes".as_slice(), Some("image/png")),
            (b"".as_slice(), Some("image/png")),
            // Valid PNG magic bytes with non-whitelisted or missing Content-Type must be rejected.
            (png.as_slice(), Some("image/svg+xml")),
            (png.as_slice(), Some("text/html")),
            (png.as_slice(), Some("application/octet-stream")),
            (png.as_slice(), Some("image/avif")),
            (png.as_slice(), None),
        ] {
            let err = validate_group_avatar_image(payload, ct);
            assert!(
                err.is_err(),
                "expected 400 rejection for ct={ct:?}, len={}",
                payload.len()
            );
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }

        // Exceeding 5 MB limit returns 413 Payload Too Large.
        let mut oversized = vec![0u8; MAX_GROUP_AVATAR_BYTES + 1];
        oversized[..png.len()].copy_from_slice(&png);
        let too_large = validate_group_avatar_image(&oversized, Some("image/png"));
        assert!(too_large.is_err());
        if let Err(e) = too_large {
            assert_eq!(e.into_response().status(), StatusCode::PAYLOAD_TOO_LARGE);
        }
    }

    #[test]
    fn ensure_group_conversation_rejects_direct_and_allows_group() {
        let dt = chrono::DateTime::UNIX_EPOCH;
        let direct = ChatConversationDoc {
            id: Uuid::from_u128(1),
            kind: "direct".to_string(),
            title: String::new(),
            avatar_url: String::new(),
            last_message_preview: String::new(),
            last_message_sender_id: None,
            last_message_at: dt,
            created_at: dt,
            updated_at: dt,
        };
        let err = ensure_group_conversation(&direct);
        assert!(err.is_err());
        if let Err(e) = err {
            assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
        }

        let group = ChatConversationDoc {
            kind: "group".to_string(),
            title: "Nhóm Dev".to_string(),
            ..direct
        };
        assert!(ensure_group_conversation(&group).is_ok());
    }

    #[test]
    fn conversation_updated_sse_event_hydrates_group_avatar_and_member_nicknames() {
        let hub = RealtimeHub::new();
        let mut rx = hub.subscribe_chat();
        let conv_id = Uuid::from_u128(0x55);
        let u1 = Uuid::from_u128(0x11);
        let u2 = Uuid::from_u128(0x22);
        let dt = chrono::DateTime::from_timestamp_millis(1_764_694_766_000)
            .unwrap_or(chrono::DateTime::UNIX_EPOCH);

        let members = vec![
            ChatParticipantJson {
                id: u1,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: "https://s3.codeandcafe.com/cnc-blog/hieu.png".to_string(),
                role: "admin".to_string(),
                nickname: Some("Trưởng nhóm".to_string()),
                is_online: true,
                last_seen_at: Some("2026-12-16T16:48:00.000Z".to_string()),
                online_clients: vec!["mobile".to_string()],
            },
            ChatParticipantJson {
                id: u2,
                username: "minhnguyen".to_string(),
                full_name: "Minh Nguyễn".to_string(),
                avatar_url: String::new(),
                role: "member".to_string(),
                nickname: None,
                is_online: false,
                last_seen_at: None,
                online_clients: Vec::new(),
            },
        ];
        let conv = ChatConversationDoc {
            id: conv_id,
            kind: "group".to_string(),
            title: "Cộng đồng CNC Tech".to_string(),
            avatar_url: "https://s3.codeandcafe.com/cnc-blog/blog/images/chat-avatars/55/icon.png"
                .to_string(),
            last_message_preview: String::new(),
            last_message_sender_id: None,
            last_message_at: dt,
            created_at: dt,
            updated_at: dt,
        };
        let unread_map = HashMap::from([(u1, (0, 0)), (u2, (2, 3))]);

        let view = publish_conversation_events(
            &hub,
            &conv,
            &members,
            &unread_map,
            u1,
            "conversation_updated",
            None,
        );
        assert_eq!(
            view.avatar_url.as_deref(),
            Some("https://s3.codeandcafe.com/cnc-blog/blog/images/chat-avatars/55/icon.png")
        );
        assert_eq!(view.members[0].nickname.as_deref(), Some("Trưởng nhóm"));
        assert_eq!(view.members[1].nickname, None);

        let ev1 = rx.try_recv().expect("u1 conversation_updated event");
        let ev1_json = serde_json::to_value(&ev1).expect("serialize ev1");
        assert_eq!(ev1_json["kind"], "conversation_updated");
        assert_eq!(
            ev1_json["conversation"]["avatarUrl"],
            "https://s3.codeandcafe.com/cnc-blog/blog/images/chat-avatars/55/icon.png"
        );
        assert_eq!(
            ev1_json["conversation"]["members"][0]["nickname"],
            "Trưởng nhóm"
        );
        assert!(ev1_json["conversation"]["members"][1]["nickname"].is_null());

        let ev2 = rx.try_recv().expect("u2 conversation_updated event");
        assert_eq!(ev2.recipient_user_id, u2);
        assert_eq!(ev2.total_unread, 3);
        assert_eq!(ev2.conversation.as_ref().map(|c| c.unread_count), Some(2));
    }

    #[tokio::test]
    async fn group_avatar_and_nickname_routes_enforce_auth_and_fast_validation() {
        use axum::http::{Method, Request};

        let app = build_chat_test_app(None);
        let conv_id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_00cc);
        let member_id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_00dd);

        // 1. Unauthenticated requests hit handlers (401, not 404/405), including mixed-case paths.
        for (method, path) in [
            (
                Method::POST,
                format!("/api/Chat/Conversations/{conv_id}/Avatar/"),
            ),
            (
                Method::DELETE,
                format!("/api/Chat/Conversations/{conv_id}/Avatar"),
            ),
            (
                Method::PATCH,
                format!("/api/Chat/Conversations/{conv_id}/Members/{member_id}/Nickname/"),
            ),
        ] {
            let req = Request::builder()
                .method(method.clone())
                .uri(&path)
                .body(Body::empty())
                .expect("build unauth request");
            let res = app.call(req).await;
            assert_eq!(
                res.status(),
                StatusCode::UNAUTHORIZED,
                "expected 401 for {method} {path}"
            );
        }

        let token = crate::units::util::middleware::auth::sign_jwt(
            JwtUser {
                id: Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0001),
                username: "tester".to_string(),
                email: "tester@example.test".to_string(),
            },
            "chat-sticker-test-secret",
        )
        .expect("sign jwt");

        // 2. PATCH nickname > 64 chars rejects with 400 before DB call.
        let overlong_body = format!(r#"{{"nickname":"{}"}}"#, "a".repeat(65));
        let req_overlong = Request::builder()
            .method(Method::PATCH)
            .uri(format!(
                "/api/chat/conversations/{conv_id}/members/{member_id}/nickname"
            ))
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(overlong_body))
            .expect("build overlong nickname request");
        assert_eq!(
            app.call(req_overlong).await.status(),
            StatusCode::BAD_REQUEST
        );

        // 3. Invalid memberId UUID rejects with 400 before DB call.
        let req_bad_member = Request::builder()
            .method(Method::PATCH)
            .uri(format!(
                "/api/chat/conversations/{conv_id}/members/not-a-uuid/nickname"
            ))
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(r#"{"nickname":"ok"}"#))
            .expect("build invalid member UUID request");
        assert_eq!(
            app.call(req_bad_member).await.status(),
            StatusCode::BAD_REQUEST
        );

        // 4. Invalid conversationId UUID on avatar routes rejects with 400 before DB call.
        for method in [Method::POST, Method::DELETE] {
            let req_bad_conv = Request::builder()
                .method(method)
                .uri("/api/chat/conversations/not-a-uuid/avatar")
                .header(header::AUTHORIZATION, format!("Bearer {token}"))
                .body(Body::empty())
                .expect("build invalid conv UUID request");
            assert_eq!(
                app.call(req_bad_conv).await.status(),
                StatusCode::BAD_REQUEST
            );
        }
    }

    #[test]
    fn parse_presence_user_ids_deduplicates_caps_at_100_and_rejects_malformed() {
        let u1 = Uuid::from_u128(1);
        let u2 = Uuid::from_u128(2);
        let parsed = parse_presence_user_ids(&format!(" {u1} , , {u2}, {u1} ")).expect("parse ok");
        assert_eq!(parsed, vec![u1, u2]);

        let over_100: String = (1_u128..=120_u128)
            .map(|n| Uuid::from_u128(n).to_string())
            .collect::<Vec<_>>()
            .join(",");
        let capped = parse_presence_user_ids(&over_100).expect("cap ok");
        assert_eq!(capped.len(), MAX_PRESENCE_QUERY_USER_IDS);
        assert_eq!(capped[0], Uuid::from_u128(1));
        assert_eq!(capped[99], Uuid::from_u128(100));

        let err = parse_presence_user_ids(&format!("{u1},not-a-uuid"));
        assert!(err.is_err());
        if let Err(e) = err {
            assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
        }
    }

    #[tokio::test]
    async fn presence_endpoints_enforce_auth_validation_cors_and_live_heartbeat_transitions() {
        use axum::body::to_bytes;
        use axum::http::{Method, Request};

        let (app, state) = build_chat_test_app_with_state(None);
        let user_id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0077);
        let token = crate::units::util::middleware::auth::sign_jwt(
            JwtUser {
                id: user_id,
                username: "presence_tester".to_string(),
                email: "presence@example.test".to_string(),
            },
            "chat-sticker-test-secret",
        )
        .expect("sign jwt");

        // 1. Unauthenticated requests -> 401 on heartbeat, presence query, and both SSE stream paths.
        for (method, uri) in [
            (Method::POST, "/api/Chat/Presence/Heartbeat/"),
            (Method::GET, "/api/Chat/Presence/"),
            (Method::GET, "/api/Chat/Stream/?presence=background"),
            (Method::GET, "/api/Chat/Events/?presence=background"),
        ] {
            let req = Request::builder()
                .method(method.clone())
                .uri(uri)
                .body(Body::empty())
                .expect("req");
            assert_eq!(
                app.call(req).await.status(),
                StatusCode::UNAUTHORIZED,
                "expected 401 for {method} {uri}"
            );
        }

        // 2. CORS preflight for keepalive browser fetch succeeds with credentials & echoed headers.
        let preflight = Request::builder()
            .method(Method::OPTIONS)
            .uri("/api/chat/presence/heartbeat")
            .header(header::ORIGIN, "http://localhost:3000")
            .header(
                header::ACCESS_CONTROL_REQUEST_HEADERS,
                "authorization,content-type",
            )
            .body(Body::empty())
            .expect("preflight");
        let preflight_res = app.call(preflight).await;
        assert_eq!(preflight_res.status(), StatusCode::NO_CONTENT);
        assert_eq!(
            preflight_res
                .headers()
                .get(header::ACCESS_CONTROL_ALLOW_CREDENTIALS)
                .and_then(|v| v.to_str().ok()),
            Some("true")
        );

        // 3. Invalid client / sessionId rejected with 400 before touching hub or DB.
        let long_sid = "x".repeat(65);
        for bad_body in [
            r#"{"sessionId":"","client":"web","active":true}"#.to_string(),
            format!(r#"{{"sessionId":"{long_sid}","client":"web","active":true}}"#),
            r#"{"sessionId":"tab-1","client":"desktop","active":true}"#.to_string(),
            r#"{"sessionId":"tab\n1","client":"mobile","active":true}"#.to_string(),
        ] {
            let req = Request::builder()
                .method(Method::POST)
                .uri("/api/chat/presence/heartbeat")
                .header(header::AUTHORIZATION, format!("Bearer {token}"))
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(bad_body.clone()))
                .expect("bad heartbeat req");
            assert_eq!(
                app.call(req).await.status(),
                StatusCode::BAD_REQUEST,
                "expected 400 for {bad_body}"
            );
        }

        // 4. Valid web + mobile heartbeats update PresenceHub and return exact 200 contract.
        let req_web = Request::builder()
            .method(Method::POST)
            .uri("/api/Chat/Presence/Heartbeat/")
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(
                r#"{"sessionId":"web-tab-1","client":"web","active":true}"#,
            ))
            .expect("web heartbeat");
        let res_web = app.call(req_web).await;
        assert_eq!(res_web.status(), StatusCode::OK);
        assert_eq!(
            res_web
                .headers()
                .get(header::CACHE_CONTROL)
                .and_then(|v| v.to_str().ok()),
            Some(CACHE_CONTROL_PRIVATE_NO_STORE)
        );
        let bytes_web = to_bytes(res_web.into_body(), 4096)
            .await
            .expect("read web heartbeat body");
        let json_web: serde_json::Value =
            serde_json::from_slice(&bytes_web).expect("parse web heartbeat");
        assert_eq!(json_web["ok"], true);
        assert_eq!(json_web["userId"], user_id.to_string());
        assert_eq!(json_web["isOnline"], true);
        assert_eq!(json_web["onlineClients"], serde_json::json!(["web"]));
        assert!(json_web["lastSeenAt"].is_string());

        let req_mob = Request::builder()
            .method(Method::POST)
            .uri("/api/chat/presence/heartbeat")
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(
                r#"{"sessionId":"mob-app-1","client":"mobile","active":true}"#,
            ))
            .expect("mob heartbeat");
        let res_mob = app.call(req_mob).await;
        assert_eq!(res_mob.status(), StatusCode::OK);
        let bytes_mob = to_bytes(res_mob.into_body(), 4096).await.expect("body");
        let json_mob: serde_json::Value = serde_json::from_slice(&bytes_mob).expect("json");
        assert_eq!(
            json_mob["onlineClients"],
            serde_json::json!(["mobile", "web"])
        );

        // Web closes -> still online on mobile (no DB offline write needed).
        let req_web_off = Request::builder()
            .method(Method::POST)
            .uri("/api/chat/presence/heartbeat")
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(
                r#"{"sessionId":"web-tab-1","client":"web","active":false}"#,
            ))
            .expect("web off heartbeat");
        let res_web_off = app.call(req_web_off).await;
        assert_eq!(res_web_off.status(), StatusCode::OK);
        let bytes_web_off = to_bytes(res_web_off.into_body(), 4096).await.expect("body");
        let json_web_off: serde_json::Value = serde_json::from_slice(&bytes_web_off).expect("json");
        assert_eq!(json_web_off["isOnline"], true);
        assert_eq!(json_web_off["onlineClients"], serde_json::json!(["mobile"]));
        assert!(state.presence.snapshot(user_id).is_online);

        // 5. GET /api/chat/presence rejects bad userIds with 400 before DB.
        let bad_query_req = Request::builder()
            .method(Method::GET)
            .uri("/api/chat/presence?userIds=not-a-uuid")
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .body(Body::empty())
            .expect("bad presence query");
        assert_eq!(
            app.call(bad_query_req).await.status(),
            StatusCode::BAD_REQUEST
        );
    }

    #[tokio::test]
    async fn chat_sse_stream_emits_presence_updated_and_unregisters_session_on_drop() {
        use futures_util::StreamExt;

        use crate::units::util::presence::PresenceClient;

        let (_, state) = build_chat_test_app_with_state(None);
        let peer_id = Uuid::from_u128(0x7001);
        let subject_id = Uuid::from_u128(0x7002);

        // Register a foreground session for subject_id.
        state.presence.heartbeat(
            subject_id,
            "tab-live".to_string(),
            PresenceClient::Web,
            true,
        );
        assert!(state.presence.snapshot(subject_id).is_online);

        // Open peer's SSE stream and subject's guarded SSE stream.
        let peer_sse = Sse::new(build_chat_sse_stream(
            peer_id,
            0,
            state.realtime.subscribe_chat(),
            state.realtime.subscribe_presence(),
            state.realtime.subscribe_shutdown(),
            None,
        ))
        .into_response();
        let mut peer_stream = peer_sse.into_body().into_data_stream();

        // Drain initial `event: connected` frame.
        let _ = tokio::time::timeout(Duration::from_secs(2), peer_stream.next())
            .await
            .expect("connected frame");

        // Publish presence_updated to peer_id and verify exact SSE event name & camelCase JSON.
        publish_presence_to_recipients(
            &state.realtime,
            &[peer_id],
            subject_id,
            true,
            &["web".to_string()],
            Some("2026-12-16T16:48:00.000Z"),
        );

        let pres_frame = tokio::time::timeout(Duration::from_secs(2), peer_stream.next())
            .await
            .expect("presence frame timeout")
            .expect("presence frame item")
            .expect("presence frame bytes");
        let pres_txt = String::from_utf8_lossy(&pres_frame);
        assert!(
            pres_txt.contains("event: presence_updated"),
            "expected presence_updated event, got: {pres_txt}"
        );
        assert!(
            pres_txt.contains(&format!(r#""userId":"{subject_id}""#)),
            "{pres_txt}"
        );
        assert!(pres_txt.contains(r#""isOnline":true"#), "{pres_txt}");
        assert!(
            pres_txt.contains(r#""onlineClients":["web"]"#),
            "{pres_txt}"
        );
        assert!(
            pres_txt.contains(r#""lastSeenAt":"2026-12-16T16:48:00.000Z""#),
            "{pres_txt}"
        );

        // Dropping a guarded foreground SSE stream immediately unregisters its sessionId.
        let guard = PresenceStreamGuard {
            state: state.clone(),
            user_id: subject_id,
            session_id: "tab-live".to_string(),
            shutdown_rx: state.realtime.subscribe_shutdown(),
        };
        drop(guard);
        assert!(
            !state.presence.snapshot(subject_id).is_online,
            "expected SSE drop guard to flip session offline immediately"
        );

        state.realtime.trigger_shutdown();
    }

    #[tokio::test]
    async fn presence_sweeper_exits_promptly_on_shutdown() {
        let (_, state_immediate) = build_chat_test_app_with_state(None);
        let h1 = spawn_presence_sweeper(state_immediate.clone());
        state_immediate.realtime.trigger_shutdown();
        assert!(
            tokio::time::timeout(Duration::from_secs(2), h1)
                .await
                .is_ok(),
            "presence sweeper hung on immediate shutdown"
        );

        let (_, state_parked) = build_chat_test_app_with_state(None);
        let h2 = spawn_presence_sweeper(state_parked.clone());
        tokio::task::yield_now().await;
        state_parked.realtime.trigger_shutdown();
        assert!(
            tokio::time::timeout(Duration::from_secs(2), h2)
                .await
                .is_ok(),
            "presence sweeper hung after parking"
        );
    }
}
