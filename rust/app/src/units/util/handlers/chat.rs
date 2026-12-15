//! Real-time Facebook-style 1-on-1 direct messaging, group chat, post forwarding,
//! DM-author, unread counters, and live SSE chat stream (`/api/chat/*`).

use std::collections::HashSet;
use std::convert::Infallible;
use std::path::{Component, Path as StdPath, PathBuf};
use std::time::Duration;

use axum::Router;
use axum::body::{Body, Bytes};
use axum::extract::multipart::{Multipart, MultipartRejection};
use axum::extract::{Path, Query, State};
use axum::http::header::HeaderName;
use axum::http::{HeaderMap, HeaderValue, StatusCode, header};
use axum::response::sse::{Event, KeepAlive, Sse};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use deadpool_postgres::GenericClient;
use futures_util::stream;
use serde::{Deserialize, Serialize};
use tokio::io::AsyncReadExt;
use tokio::sync::{broadcast, watch};
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::{
    AppError, AppJson, CACHE_CONTROL_PRIVATE_NO_STORE, express_json, with_cache_control,
};
use super::super::middleware::auth::{AuthUser, JwtUser, extract_bearer_token, verify_jwt};
use super::super::models::chat::{
    ChatAttachmentDoc, ChatAttachmentInsert, ChatAttachmentViewJson, ChatConversationDoc,
    ChatConversationViewJson, ChatMessageDoc, ChatMessageViewJson, ChatReactionSummaryJson,
    ChatUserDirectoryJson, MAX_GROUP_MEMBERS, SharedPostInsert, classify_attachment_kind,
    list_reactions_for_messages_client, make_attachment_message_preview, make_message_preview,
    personalize_reaction_summaries, sanitize_attachment_filename, sanitize_group_title,
    sanitize_message_content, toggle_message_reaction_client, validate_reaction_emoji,
};
use super::super::models::post::PostDoc;
use super::super::models::user::{UserDoc, sanitize_image_url};
use super::super::models::{format_js_iso, generate_uuid, parse_uuid_id};
use super::super::realtime::{ChatStreamEvent, SSE_RESYNC_DATA, SSE_RESYNC_EVENT};
use super::super::s3::S3GetError;
use super::super::state::AppState;

const DEFAULT_USERS_LIMIT: i64 = 20;
const MAX_USERS_LIMIT: i64 = 50;
const DEFAULT_CONVERSATIONS_LIMIT: i64 = 50;
const MAX_CONVERSATIONS_LIMIT: i64 = 100;
const DEFAULT_MESSAGES_LIMIT: i64 = 50;
const MAX_MESSAGES_LIMIT: i64 = 100;
const MAX_FORWARD_TARGETS: usize = 50;
const SSE_KEEPALIVE_SECS: u64 = 15;
const MAX_CHAT_ATTACHMENTS_PER_MESSAGE: usize = 5;
const MAX_CHAT_ATTACHMENT_FILE_BYTES: usize = 25 * 1024 * 1024;
const MAX_CHAT_ATTACHMENT_TOTAL_BYTES: usize = 50 * 1024 * 1024;
const MAX_CHAT_ATTACHMENT_CONTENT_PART_BYTES: usize = 32 * 1024;
const LOCAL_STREAM_CHUNK_BYTES: usize = 64 * 1024;

/// JSON REST routes mounted under the standard JSON body-limit layer.
pub fn json_routes() -> Router<AppState> {
    Router::new()
        .route("/api/chat/users", get(search_users))
        .route("/api/chat/conversations", get(list_conversations))
        .route("/api/chat/direct", post(create_or_get_direct))
        .route("/api/chat/groups", post(create_group))
        .route(
            "/api/chat/conversations/{id}/members",
            post(add_group_members),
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

/// Multipart chat attachment upload route mounted with `DefaultBodyLimit::disable()`
/// and explicit streaming byte caps (25 MB/file, 50 MB total -> `413`).
pub fn upload_routes() -> Router<AppState> {
    Router::new().route(
        "/api/chat/conversations/{id}/attachments",
        post(upload_chat_attachments),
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
pub fn sse_routes() -> Router<AppState> {
    Router::new().route("/api/chat/stream", get(stream_chat))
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
struct SendMessageRequest {
    #[serde(default)]
    content: Option<String>,
    #[serde(default)]
    shared_post_ref: Option<String>,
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

enum ChatSseState {
    Initial {
        user_id: Uuid,
        total_unread: u64,
        rx: broadcast::Receiver<ChatStreamEvent>,
        shutdown_rx: watch::Receiver<bool>,
    },
    Subscribed {
        user_id: Uuid,
        rx: broadcast::Receiver<ChatStreamEvent>,
        shutdown_rx: watch::Receiver<bool>,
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
    conv: &ChatConversationDoc,
    viewer_user_id: Uuid,
) -> Result<ChatConversationViewJson, AppError> {
    let members_map =
        ChatConversationDoc::list_members_for_conversations_client(client, &[conv.id]).await?;
    let members = members_map.get(&conv.id).map_or(&[][..], Vec::as_slice);
    let unread_map = ChatConversationDoc::count_unread_per_member_client(client, conv.id).await?;
    let unread = unread_map.get(&viewer_user_id).copied().unwrap_or(0);
    Ok(conv.to_view_json(viewer_user_id, members, unread))
}

async fn load_conversation_view_for_viewer(
    pool: &PgPool,
    conv: &ChatConversationDoc,
    viewer_user_id: Uuid,
) -> Result<ChatConversationViewJson, AppError> {
    let client = pool.get().await?;
    load_conversation_view_for_viewer_client(&client, conv, viewer_user_id).await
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
    let members_map =
        ChatConversationDoc::list_members_for_conversations_client(client, &[conv_id]).await?;
    let members = members_map.get(&conv_id).map_or(&[][..], Vec::as_slice);
    let unread_per_member =
        ChatConversationDoc::count_unread_per_member_client(client, conv_id).await?;
    let member_ids: Vec<Uuid> = members.iter().map(|m| m.id).collect();
    let total_unread_map =
        ChatConversationDoc::count_total_unread_for_users_client(client, &member_ids).await?;

    let mut caller_view: Option<ChatConversationViewJson> = None;

    for member in members {
        let conv_unread = unread_per_member.get(&member.id).copied().unwrap_or(0);
        let total_unread = total_unread_map.get(&member.id).copied().unwrap_or(0);
        let view = conv.to_view_json(member.id, members, conv_unread);

        if member.id == caller_id {
            caller_view = Some(view.clone());
        }

        state.realtime.publish_chat(ChatStreamEvent {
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

    Ok(caller_view.unwrap_or_else(|| {
        let conv_unread = unread_per_member.get(&caller_id).copied().unwrap_or(0);
        conv.to_view_json(caller_id, members, conv_unread)
    }))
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
    let users = UserDoc::search_directory(&state.db, auth_user.id, query.q.as_deref(), limit)
        .await?
        .iter()
        .map(ChatUserDirectoryJson::from_user)
        .collect();

    Ok(with_cache_control(
        express_json(StatusCode::OK, &ChatUsersResponse { users }),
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
    let members_map =
        ChatConversationDoc::list_members_for_conversations_client(&client, &conv_ids).await?;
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
        load_conversation_view_for_viewer(&state.db, &conv, auth_user.id).await?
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
        load_conversation_view_for_viewer_client(&client, &conv, auth_user.id).await?;
    let message_docs = ChatMessageDoc::list_recent_client(&client, conv_id, limit).await?;
    let message_ids: Vec<Uuid> = message_docs.iter().map(|m| m.id).collect();
    let mut attachments_map =
        ChatAttachmentDoc::list_for_messages_client(&client, &message_ids).await?;
    let mut reactions_map =
        list_reactions_for_messages_client(&client, &message_ids, auth_user.id).await?;
    let messages = message_docs
        .iter()
        .map(|doc| {
            let attachments = attachments_map.remove(&doc.id).unwrap_or_default();
            let reactions = reactions_map.remove(&doc.id).unwrap_or_default();
            doc.to_view_json_with_extras(attachments, reactions)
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

/// `POST /api/chat/conversations/{id}/messages` — send plain-text and/or shared-post message.
async fn send_message(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
    AppJson(body): AppJson<SendMessageRequest>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;
    let content = sanitize_message_content(body.content.as_deref().unwrap_or(""));

    // Reuse a single checked-out connection across membership verification, lookup,
    // transactional insert, and post-commit reload/broadcast.
    let mut client = state.db.get().await?;
    let _conv = require_conversation_member_client(&client, conv_id, auth_user.id).await?;

    let shared_post = if let Some(post_ref) = body
        .shared_post_ref
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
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

    if content.is_empty() && shared_post.is_none() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Message content or sharedPostRef is required".to_string(),
        ));
    }

    let sender = resolve_chat_user_client(&client, auth_user.id).await?;
    let preview = make_message_preview(&content, shared_post.as_ref().map(|p| p.title.as_str()));

    let (msg_doc, updated_conv) = ChatMessageDoc::insert_and_touch_conversation_client(
        &mut client,
        conv_id,
        &sender,
        &content,
        shared_post.as_ref(),
        &preview,
    )
    .await?;

    let msg_view = msg_doc.to_view_json();
    // Once `tx.commit()` has succeeded, never return HTTP 500 for transient post-commit broadcast failures.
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
                "Post-commit chat broadcast/reload failed; returning committed message"
            );
            updated_conv.to_view_json(auth_user.id, &[], 0)
        }
    };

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

    let mut client = state.db.get().await?;
    for conv_id in target_conv_ids {
        let (msg_doc, updated_conv) = ChatMessageDoc::insert_and_touch_conversation_client(
            &mut client,
            conv_id,
            &sender,
            &content,
            Some(&shared_post),
            &preview,
        )
        .await?;
        let msg_view = msg_doc.to_view_json();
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
    if bytes.len() >= 12 && &bytes[4..8] == b"ftyp" && matches!(&bytes[8..12], b"avif" | b"avis") {
        return "image/avif".to_string();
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
            | "application/pdf"
    )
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

fn build_attachment_download_response(
    body: Body,
    raw_mime: &str,
    raw_file_name: &str,
    content_length: Option<u64>,
    inline_requested: bool,
) -> Response {
    let base_mime = raw_mime
        .split(';')
        .next()
        .unwrap_or("")
        .trim()
        .to_ascii_lowercase();
    let effective_inline = inline_requested && is_inline_allowed_mime(&base_mime);
    let effective_content_type = if is_active_web_mime(&base_mime) || base_mime.is_empty() {
        "application/octet-stream"
    } else {
        base_mime.as_str()
    };

    let clean_name = sanitize_attachment_filename(raw_file_name);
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

    let mut res = (StatusCode::OK, body).into_response();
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
    headers.insert(
        header::X_CONTENT_TYPE_OPTIONS,
        HeaderValue::from_static("nosniff"),
    );
    headers.insert(
        header::CACHE_CONTROL,
        HeaderValue::from_static("private, max-age=300"),
    );
    headers.insert(
        header::ACCESS_CONTROL_EXPOSE_HEADERS,
        HeaderValue::from_static("Content-Disposition, Content-Length"),
    );
    if let Some(len) = content_length
        && let Ok(val) = HeaderValue::from_str(&len.to_string())
    {
        headers.insert(header::CONTENT_LENGTH, val);
    }
    if effective_inline {
        headers.insert(
            header::CONTENT_SECURITY_POLICY,
            HeaderValue::from_static("sandbox"),
        );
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
/// optional `"content"` caption; 25 MB/file & 50 MB total cap -> `413`; S3 rollback on PG failure).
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
                    "Attachment file exceeds 25 MB limit".to_string(),
                ));
            }
            if total_bytes.saturating_add(chunk.len()) > MAX_CHAT_ATTACHMENT_TOTAL_BYTES {
                return Err(AppError::PayloadTooLarge(
                    "Total attachment upload exceeds 50 MB limit".to_string(),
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
    let msg_view = msg_doc.to_view_json_with_extras(attachments.clone(), Vec::new());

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

    let (body, content_length) = match att.storage_backend.as_str() {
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
            match s3.get_object_stream(bucket, &att.storage_key).await {
                Ok(stream) => (stream.body, stream.content_length.or(expected_len)),
                Err(S3GetError::NotFound) => {
                    return Err(AppError::StatusMessage(
                        StatusCode::NOT_FOUND,
                        "Attachment file not found".to_string(),
                    ));
                }
                Err(S3GetError::Upstream(err)) => return Err(AppError::Internal(err)),
            }
        }
        "local" => {
            let path = resolve_safe_local_attachment_path(&state.images_dir, &att.storage_key)?;
            let file = match tokio::fs::File::open(&path).await {
                Ok(f) => f,
                Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
                    return Err(AppError::StatusMessage(
                        StatusCode::NOT_FOUND,
                        "Attachment file not found".to_string(),
                    ));
                }
                Err(err) => return Err(AppError::Internal(err.to_string())),
            };
            let len = file.metadata().await.ok().map(|m| m.len()).or(expected_len);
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
            (Body::from_stream(file_stream), len)
        }
        _ => {
            return Err(AppError::Internal(
                "Unsupported attachment storage backend".to_string(),
            ));
        }
    };

    Ok(build_attachment_download_response(
        body,
        &att.mime_type,
        &att.file_name,
        content_length,
        inline_requested,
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

/// `GET /api/chat/stream` — live SSE chat stream authenticated via `Authorization: Bearer <jwt>`
/// OR `?token=<jwt>` query param (for browser `EventSource`).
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

    let rx = state.realtime.subscribe_chat();
    let shutdown_rx = state.realtime.subscribe_shutdown();
    let total_unread = ChatConversationDoc::count_total_unread(&state.db, auth_user.id).await?;

    let event_stream = build_chat_sse_stream(auth_user.id, total_unread, rx, shutdown_rx);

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
    shutdown_rx: watch::Receiver<bool>,
) -> impl futures_util::Stream<Item = Result<Event, Infallible>> {
    let initial_state = ChatSseState::Initial {
        user_id,
        total_unread,
        rx,
        shutdown_rx,
    };

    stream::unfold(initial_state, |state| async move {
        match state {
            ChatSseState::Initial {
                user_id,
                total_unread,
                rx,
                shutdown_rx,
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
                        shutdown_rx,
                    },
                ))
            }
            ChatSseState::Subscribed {
                user_id,
                mut rx,
                mut shutdown_rx,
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
                                            shutdown_rx,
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
                                        shutdown_rx,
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
        let shutdown_rx = hub.subscribe_shutdown();
        let sse = Sse::new(build_chat_sse_stream(uid, 3, rx, shutdown_rx)).into_response();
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
    }

    #[test]
    fn attachment_download_response_enforces_mime_disposition_and_csp_security_headers() {
        let header_val = |res: &Response, name: &HeaderName| -> Option<String> {
            res.headers()
                .get(name)
                .and_then(|v| v.to_str().ok())
                .map(str::to_string)
        };

        // 1. Inline allowed image with ?inline=1 -> inline + CSP sandbox + nosniff + expose headers
        let img_res = build_attachment_download_response(
            Body::from("img"),
            "image/png",
            "ảnh bìa.png",
            Some(3),
            true,
        );
        assert_eq!(
            header_val(&img_res, &header::CONTENT_TYPE).as_deref(),
            Some("image/png")
        );
        assert_eq!(
            header_val(&img_res, &header::X_CONTENT_TYPE_OPTIONS).as_deref(),
            Some("nosniff")
        );
        assert_eq!(
            header_val(&img_res, &header::CACHE_CONTROL).as_deref(),
            Some("private, max-age=300")
        );
        assert_eq!(
            header_val(&img_res, &header::CONTENT_LENGTH).as_deref(),
            Some("3")
        );
        assert_eq!(
            header_val(&img_res, &header::ACCESS_CONTROL_EXPOSE_HEADERS).as_deref(),
            Some("Content-Disposition, Content-Length")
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

        // 2. Same image WITHOUT ?inline=1 -> attachment and no CSP sandbox required
        let dl_res = build_attachment_download_response(
            Body::from("img"),
            "image/png",
            "photo.png",
            Some(3),
            false,
        );
        let dl_cd = header_val(&dl_res, &header::CONTENT_DISPOSITION).unwrap_or_default();
        assert!(
            dl_cd.starts_with("attachment; filename=\"photo.png\""),
            "{dl_cd}"
        );
        assert!(header_val(&dl_res, &header::CONTENT_SECURITY_POLICY).is_none());

        // 3. Active web types (SVG, HTML, JS, XHTML) ALWAYS forced to application/octet-stream + attachment even with ?inline=1!
        for active_mime in [
            "text/html",
            "application/xhtml+xml",
            "image/svg+xml",
            "application/javascript",
            "text/javascript",
        ] {
            let active_res = build_attachment_download_response(
                Body::from("<svg/>"),
                active_mime,
                "evil\"\r\n.svg",
                Some(6),
                true,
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

        // 4. PDF allowed inline with ?inline=1 + CSP sandbox
        let pdf_res = build_attachment_download_response(
            Body::from("%PDF-1.7"),
            "application/pdf",
            "spec.pdf",
            Some(8),
            true,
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
}
