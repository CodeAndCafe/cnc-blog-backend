//! PostgreSQL `chat_conversations`, `chat_members`, and `chat_messages` models,
//! plain-text sanitizers, camelCase JSON DTOs, and parameterized query helpers.

use std::collections::HashMap;

use axum::http::StatusCode;
use chrono::{DateTime, Utc};
use deadpool_postgres::{GenericClient, Object};
use serde::Serialize;
use tokio_postgres::Row;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::AppError;
#[cfg(test)]
use super::super::stickers::DEFAULT_STICKER_BASE_URL;
use super::super::stickers::{ChatStickerDto, StickerSpec, hydrate_chat_sticker};
use super::user::{UserDoc, sanitize_image_url};
use super::{format_js_iso, generate_uuid};

pub const MAX_CHAT_MESSAGE_CHARS: usize = 4_000;
pub const MAX_GROUP_TITLE_CHARS: usize = 80;
pub const MAX_MEMBER_NICKNAME_CHARS: usize = 64;
pub const MAX_GROUP_MEMBERS: usize = 50;
pub const MAX_EMOJI_SCALARS: usize = 16;
pub const MAX_EMOJI_UTF8_BYTES: usize = 32;
pub const MAX_DISTINCT_REACTIONS_PER_MESSAGE: usize = 20;
const MAX_ATTACHMENT_FILENAME_CHARS: usize = 180;
const MAX_PREVIEW_CHARS: usize = 140;

const CONVERSATION_SELECT_COLUMNS: &str = "id, kind, title, avatar_url, last_message_preview, \
    last_message_sender_id, last_message_at, created_at, updated_at";

const MESSAGE_SELECT_COLUMNS: &str = "id, conversation_id, sender_id, sender_username, \
    sender_full_name, sender_avatar_url, content, shared_post_id, shared_post_slug, \
    shared_post_title, shared_post_description, shared_post_image, shared_post_categories, \
    shared_post_author_username, shared_post_author_full_name, sticker_pack_id, sticker_id, \
    created_at";

const ATTACHMENT_SELECT_COLUMNS: &str = "id, conversation_id, message_id, uploader_id, \
    storage_backend, storage_bucket, storage_key, file_name, mime_type, size_bytes, kind, created_at";

/// Member entry inside a direct or group conversation.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatParticipantJson {
    pub id: Uuid,
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
    pub role: String,
    pub nickname: Option<String>,
    pub is_online: bool,
    pub last_seen_at: Option<String>,
    pub online_clients: Vec<String>,
}

/// Sender profile embedded inside a `ChatMessageViewJson` (hydrated with conversation-scoped `nickname`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatMessageSenderJson {
    pub id: Uuid,
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
    pub nickname: Option<String>,
}

/// Compact user profile for the chat directory, DM `peerUser`, and message `sender`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatUserDirectoryJson {
    pub id: Uuid,
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
    pub is_online: bool,
    pub last_seen_at: Option<String>,
    pub online_clients: Vec<String>,
}

impl ChatUserDirectoryJson {
    /// Convert a `UserDoc` into a safe public directory/sender DTO.
    pub fn from_user(user: &UserDoc) -> Self {
        let full_name = if user.full_name.trim().is_empty() {
            user.username.clone()
        } else {
            user.full_name.clone()
        };
        Self {
            id: user.id,
            username: user.username.clone(),
            full_name,
            avatar_url: sanitize_image_url(user.avatar_image_url.as_deref().unwrap_or("")),
            is_online: false,
            last_seen_at: user.last_seen_at.map(format_js_iso),
            online_clients: Vec::new(),
        }
    }
}

/// Embedded shared blog post preview card attached to a forwarded chat message.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct SharedPostPreviewJson {
    pub id: Uuid,
    pub slug: String,
    pub title: String,
    pub description: String,
    pub image: String,
    pub categories: Vec<String>,
    pub author_username: String,
    pub author_full_name: String,
}

/// Private chat file attachment metadata returned by REST and SSE (never exposes raw S3 URLs).
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatAttachmentViewJson {
    pub id: Uuid,
    pub file_name: String,
    pub mime_type: String,
    pub size_bytes: i64,
    pub kind: String,
    pub download_url: String,
}

/// Aggregated emoji reaction pill on a chat message (ordered by earliest `MIN(created_at) ASC, emoji ASC`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatReactionSummaryJson {
    pub emoji: String,
    pub count: usize,
    pub user_ids: Vec<Uuid>,
    pub reacted_by_me: bool,
}

/// JSON DTO for a single chat message returned by REST and SSE.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatMessageViewJson {
    pub id: Uuid,
    pub conversation_id: Uuid,
    pub sender: ChatMessageSenderJson,
    pub content: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub shared_post: Option<SharedPostPreviewJson>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub sticker: Option<ChatStickerDto>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub attachments: Vec<ChatAttachmentViewJson>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub reactions: Vec<ChatReactionSummaryJson>,
    pub created_at: String,
}

/// Viewer-tailored JSON DTO for a direct or group chat conversation.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatConversationViewJson {
    pub id: Uuid,
    pub kind: String,
    pub title: String,
    pub avatar_url: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub peer_user: Option<ChatUserDirectoryJson>,
    pub members: Vec<ChatParticipantJson>,
    pub member_count: usize,
    pub unread_count: u64,
    pub last_message_preview: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_message_sender_id: Option<Uuid>,
    pub last_message_at: String,
    pub created_at: String,
    pub updated_at: String,
}

/// Persistent row inside PostgreSQL `chat_conversations`.
#[derive(Debug, Clone)]
pub struct ChatConversationDoc {
    pub id: Uuid,
    pub kind: String,
    pub title: String,
    pub avatar_url: String,
    pub last_message_preview: String,
    pub last_message_sender_id: Option<Uuid>,
    pub last_message_at: DateTime<Utc>,
    pub created_at: DateTime<Utc>,
    pub updated_at: DateTime<Utc>,
}

/// Persistent row inside PostgreSQL `chat_messages`.
#[derive(Debug, Clone)]
pub struct ChatMessageDoc {
    pub id: Uuid,
    pub conversation_id: Uuid,
    pub sender_id: Uuid,
    pub sender_username: String,
    pub sender_full_name: String,
    pub sender_avatar_url: String,
    pub content: String,
    pub shared_post_id: Option<Uuid>,
    pub shared_post_slug: Option<String>,
    pub shared_post_title: Option<String>,
    pub shared_post_description: Option<String>,
    pub shared_post_image: Option<String>,
    pub shared_post_categories: Vec<String>,
    pub shared_post_author_username: Option<String>,
    pub shared_post_author_full_name: Option<String>,
    pub sticker_pack_id: Option<String>,
    pub sticker_id: Option<String>,
    pub created_at: DateTime<Utc>,
}

/// Snapshot of a blog post persisted alongside a forwarded chat message.
#[derive(Debug, Clone)]
pub struct SharedPostInsert {
    pub id: Uuid,
    pub slug: String,
    pub title: String,
    pub description: String,
    pub image: String,
    pub categories: Vec<String>,
    pub author_username: String,
    pub author_full_name: String,
}

/// Persistent row inside PostgreSQL `chat_attachments`.
#[derive(Debug, Clone)]
pub struct ChatAttachmentDoc {
    pub id: Uuid,
    pub conversation_id: Uuid,
    pub message_id: Uuid,
    #[allow(dead_code)]
    pub uploader_id: Uuid,
    pub storage_backend: String,
    pub storage_bucket: String,
    pub storage_key: String,
    pub file_name: String,
    pub mime_type: String,
    pub size_bytes: i64,
    pub kind: String,
    #[allow(dead_code)]
    pub created_at: DateTime<Utc>,
}

/// Staged attachment record to insert atomically alongside a `chat_messages` row.
#[derive(Debug, Clone)]
pub struct ChatAttachmentInsert {
    pub id: Uuid,
    pub storage_backend: String,
    pub storage_bucket: String,
    pub storage_key: String,
    pub file_name: String,
    pub mime_type: String,
    pub size_bytes: i64,
    pub kind: String,
}

/// Build the canonical `"<min_uuid>:<max_uuid>"` uniqueness key for direct conversations.
pub fn direct_pair_key(a: Uuid, b: Uuid) -> String {
    if a <= b {
        format!("{a}:{b}")
    } else {
        format!("{b}:{a}")
    }
}

/// Convert a stored DB text string into `None` when empty/whitespace-only or `Some(trimmed)`.
fn non_empty_trimmed_option(raw: &str) -> Option<String> {
    let trimmed = raw.trim();
    (!trimmed.is_empty()).then(|| trimmed.to_string())
}

/// Sanitize a group chat member nickname: strip control characters, trim whitespace, treat
/// `None` / empty as clear (`""`), and reject inputs exceeding `MAX_MEMBER_NICKNAME_CHARS` (64).
pub fn sanitize_member_nickname(raw: Option<&str>) -> Result<String, AppError> {
    let Some(raw_str) = raw else {
        return Ok(String::new());
    };
    let cleaned: String = raw_str.chars().filter(|ch| !ch.is_control()).collect();
    let trimmed = cleaned.trim();
    if trimmed.is_empty() {
        return Ok(String::new());
    }
    if trimmed.chars().count() > MAX_MEMBER_NICKNAME_CHARS {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            format!("Member nickname must be at most {MAX_MEMBER_NICKNAME_CHARS} characters"),
        ));
    }
    Ok(trimmed.to_string())
}

/// Sanitize a plain-text group chat title (strip control chars, collapse whitespace, `1..=80` chars).
pub fn sanitize_group_title(raw: &str) -> Result<String, AppError> {
    let cleaned: String = raw
        .chars()
        .map(|ch| match ch {
            '\r' | '\n' | '\t' => ' ',
            other => other,
        })
        .filter(|ch| !ch.is_control())
        .collect();
    let collapsed = cleaned.split_whitespace().collect::<Vec<_>>().join(" ");
    let bounded: String = collapsed.chars().take(MAX_GROUP_TITLE_CHARS).collect();
    let final_title = bounded.trim().to_string();
    if final_title.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Group title is required".to_string(),
        ));
    }
    Ok(final_title)
}

/// Sanitize plain-text chat message content: normalize CRLF/CR, strip control chars except `\n`,
/// trim, and cap at `MAX_CHAT_MESSAGE_CHARS` (4,000 Unicode characters).
pub fn sanitize_message_content(raw: &str) -> String {
    let normalized = raw.replace("\r\n", "\n").replace('\r', "\n");
    let stripped: String = normalized
        .chars()
        .filter(|&ch| !ch.is_control() || ch == '\n')
        .collect();
    let trimmed = stripped.trim();
    let bounded: String = trimmed.chars().take(MAX_CHAT_MESSAGE_CHARS).collect();
    bounded.trim().to_string()
}

fn truncate_preview(raw: &str) -> String {
    let collapsed = raw.split_whitespace().collect::<Vec<_>>().join(" ");
    let mut chars = collapsed.chars();
    let head: String = chars.by_ref().take(MAX_PREVIEW_CHARS).collect();
    if chars.next().is_some() {
        format!("{head}…")
    } else {
        head
    }
}

/// Build `last_message_preview`: truncated `content` if non-empty, otherwise sticker or shared-post preview.
pub fn make_message_preview_with_sticker(
    content: &str,
    shared_post_title: Option<&str>,
    sticker_label_vi: Option<&str>,
) -> String {
    if !content.trim().is_empty() {
        truncate_preview(content)
    } else if let Some(label_vi) = sticker_label_vi {
        let trimmed = label_vi.trim();
        if trimmed.is_empty() {
            "Nhãn dán".to_string()
        } else {
            truncate_preview(&format!("Nhãn dán: {trimmed}"))
        }
    } else if let Some(title) = shared_post_title {
        truncate_preview(&format!("Đã chia sẻ bài viết: {}", title.trim()))
    } else {
        String::new()
    }
}

/// Build `last_message_preview`: truncated `content` if non-empty, otherwise `"Đã chia sẻ bài viết: <title>"`.
pub fn make_message_preview(content: &str, shared_post_title: Option<&str>) -> String {
    make_message_preview_with_sticker(content, shared_post_title, None)
}

/// Sanitize a display/storage attachment filename: extract basename, strip control chars/quotes/slashes,
/// avoid dotfile/traversal names, and bound length while preserving extension.
pub fn sanitize_attachment_filename(raw: &str) -> String {
    let base = raw.rsplit_once(['/', '\\']).map_or(raw, |(_, name)| name);
    let cleaned: String = base
        .chars()
        .filter(|&ch| !ch.is_control() && ch != '"' && ch != '\\' && ch != '/')
        .collect();
    let trimmed = cleaned.trim().trim_start_matches('.').trim();
    if trimmed.is_empty() {
        return "attachment".to_string();
    }
    if trimmed.chars().count() <= MAX_ATTACHMENT_FILENAME_CHARS {
        return trimmed.to_string();
    }
    if let Some((stem, ext)) = trimmed.rsplit_once('.')
        && !ext.is_empty()
        && ext.chars().count() <= 16
        && !stem.is_empty()
    {
        let max_stem = MAX_ATTACHMENT_FILENAME_CHARS.saturating_sub(ext.chars().count() + 1);
        let truncated_stem: String = stem.chars().take(max_stem).collect();
        let truncated_stem = truncated_stem.trim_end();
        if !truncated_stem.is_empty() {
            return format!("{truncated_stem}.{ext}");
        }
    }
    let bounded: String = trimmed
        .chars()
        .take(MAX_ATTACHMENT_FILENAME_CHARS)
        .collect();
    let final_name = bounded.trim();
    if final_name.is_empty() {
        "attachment".to_string()
    } else {
        final_name.to_string()
    }
}

/// Classify an attachment MIME type into `'image' | 'video' | 'audio' | 'file'`.
/// Note: `image/svg+xml` is deliberately classified as `'file'` (never `'image'`).
pub fn classify_attachment_kind(mime_type: &str) -> &'static str {
    let base = mime_type
        .split(';')
        .next()
        .unwrap_or("")
        .trim()
        .to_ascii_lowercase();
    match base.as_str() {
        "image/jpeg" | "image/png" | "image/gif" | "image/webp" | "image/avif" => "image",
        "video/mp4" | "video/webm" | "video/quicktime" | "video/ogg" | "video/x-m4v" => "video",
        "audio/mpeg" | "audio/mp4" | "audio/ogg" | "audio/wav" | "audio/webm" => "audio",
        _ => "file",
    }
}

/// Build `last_message_preview` for attachment messages when caption `content` is empty.
/// Uses Vietnamese previews with zero em-dashes or en-dashes.
pub fn make_attachment_message_preview(
    content: &str,
    attachments: &[ChatAttachmentInsert],
) -> String {
    if !content.trim().is_empty() {
        return truncate_preview(content);
    }
    let count = attachments.len();
    if count == 0 {
        return String::new();
    }
    let all_images = attachments.iter().all(|att| att.kind == "image");
    let all_videos = attachments.iter().all(|att| att.kind == "video");
    if all_images {
        if count == 1 {
            truncate_preview(&format!("Đã gửi hình ảnh: {}", attachments[0].file_name))
        } else {
            format!("Đã gửi {count} hình ảnh")
        }
    } else if all_videos {
        if count == 1 {
            "Đã gửi một video".to_string()
        } else {
            format!("Đã gửi {count} video")
        }
    } else if count == 1 {
        truncate_preview(&format!("Đã gửi tệp: {}", attachments[0].file_name))
    } else {
        format!("Đã gửi {count} tệp")
    }
}

/// Validate and normalize a chat reaction emoji: reject control characters anywhere in the input,
/// trim leading/trailing spaces, require non-empty, reject internal whitespace, and cap at
/// `MAX_EMOJI_SCALARS` (16 Unicode scalars) and `MAX_EMOJI_UTF8_BYTES` (32 UTF-8 bytes).
pub fn validate_reaction_emoji(raw: &str) -> Result<String, AppError> {
    if raw.chars().any(char::is_control) {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Emoji must not contain control characters".to_string(),
        ));
    }
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Emoji is required".to_string(),
        ));
    }
    if trimmed.chars().any(char::is_whitespace) {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Emoji must not contain whitespace".to_string(),
        ));
    }
    if trimmed.chars().count() > MAX_EMOJI_SCALARS || trimmed.len() > MAX_EMOJI_UTF8_BYTES {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Emoji exceeds maximum allowed length".to_string(),
        ));
    }
    Ok(trimmed.to_string())
}

/// Aggregate raw `(user_id, emoji, created_at)` reaction rows into ordered `ChatReactionSummaryJson`
/// entries sorted by earliest `MIN(created_at) ASC, emoji ASC`.
pub fn build_reaction_summaries(
    rows: &[(Uuid, String, DateTime<Utc>)],
    viewer_id: Uuid,
) -> Vec<ChatReactionSummaryJson> {
    if rows.is_empty() {
        return Vec::new();
    }
    let mut grouped: HashMap<&str, (DateTime<Utc>, Vec<Uuid>)> = HashMap::new();
    for (uid, emoji, created_at) in rows {
        let entry = grouped
            .entry(emoji.as_str())
            .or_insert_with(|| (*created_at, Vec::new()));
        if *created_at < entry.0 {
            entry.0 = *created_at;
        }
        if !entry.1.contains(uid) {
            entry.1.push(*uid);
        }
    }
    let mut entries: Vec<(&str, DateTime<Utc>, Vec<Uuid>)> = grouped
        .into_iter()
        .map(|(emoji, (earliest, user_ids))| (emoji, earliest, user_ids))
        .collect();
    entries.sort_by(|a, b| a.1.cmp(&b.1).then_with(|| a.0.cmp(b.0)));

    entries
        .into_iter()
        .map(|(emoji, _, user_ids)| {
            let count = user_ids.len();
            let reacted_by_me = user_ids.contains(&viewer_id);
            ChatReactionSummaryJson {
                emoji: emoji.to_string(),
                count,
                user_ids,
                reacted_by_me,
            }
        })
        .collect()
}

/// Recompute `reacted_by_me` for a specific SSE recipient without re-querying PostgreSQL.
pub fn personalize_reaction_summaries(
    summaries: &[ChatReactionSummaryJson],
    viewer_id: Uuid,
) -> Vec<ChatReactionSummaryJson> {
    summaries
        .iter()
        .map(|item| ChatReactionSummaryJson {
            emoji: item.emoji.clone(),
            count: item.count,
            user_ids: item.user_ids.clone(),
            reacted_by_me: item.user_ids.contains(&viewer_id),
        })
        .collect()
}

impl ChatConversationDoc {
    /// Decode a PostgreSQL `chat_conversations` row without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get("id").unwrap_or_else(|_| Uuid::nil()),
            kind: row.try_get("kind").unwrap_or_default(),
            title: row.try_get("title").unwrap_or_default(),
            avatar_url: row.try_get("avatar_url").unwrap_or_default(),
            last_message_preview: row.try_get("last_message_preview").unwrap_or_default(),
            last_message_sender_id: row.try_get("last_message_sender_id").ok().flatten(),
            last_message_at: row
                .try_get("last_message_at")
                .unwrap_or(DateTime::UNIX_EPOCH),
            created_at: row.try_get("created_at").unwrap_or(DateTime::UNIX_EPOCH),
            updated_at: row.try_get("updated_at").unwrap_or(DateTime::UNIX_EPOCH),
        }
    }

    /// Decode a prefixed PostgreSQL `chat_conversations` row (`conv_*`) from a joined CTE without panicking.
    fn from_prefixed_row(row: &Row) -> Self {
        Self {
            id: row.try_get("conv_id").unwrap_or_else(|_| Uuid::nil()),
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
        }
    }

    /// Build a viewer-tailored JSON DTO (`peerUser` and `title` resolved for `'direct'` threads).
    pub fn to_view_json(
        &self,
        viewer_user_id: Uuid,
        members: &[ChatParticipantJson],
        unread_count: u64,
    ) -> ChatConversationViewJson {
        let peer_user = if self.kind == "direct" {
            members
                .iter()
                .find(|m| m.id != viewer_user_id)
                .map(|m| ChatUserDirectoryJson {
                    id: m.id,
                    username: m.username.clone(),
                    full_name: m.full_name.clone(),
                    avatar_url: sanitize_image_url(&m.avatar_url),
                    is_online: m.is_online,
                    last_seen_at: m.last_seen_at.clone(),
                    online_clients: m.online_clients.clone(),
                })
        } else {
            None
        };

        let title = if self.kind == "direct" {
            peer_user
                .as_ref()
                .map(|p| {
                    if p.full_name.trim().is_empty() {
                        p.username.clone()
                    } else {
                        p.full_name.clone()
                    }
                })
                .unwrap_or_else(|| self.title.clone())
        } else {
            self.title.clone()
        };

        let avatar_url = if self.kind == "group" {
            let sanitized = sanitize_image_url(&self.avatar_url);
            if sanitized.is_empty() {
                None
            } else {
                Some(sanitized)
            }
        } else {
            None
        };

        ChatConversationViewJson {
            id: self.id,
            kind: self.kind.clone(),
            title,
            avatar_url,
            peer_user,
            members: members.to_vec(),
            member_count: members.len(),
            unread_count,
            last_message_preview: self.last_message_preview.clone(),
            last_message_sender_id: self.last_message_sender_id,
            last_message_at: format_js_iso(self.last_message_at),
            created_at: format_js_iso(self.created_at),
            updated_at: format_js_iso(self.updated_at),
        }
    }

    /// Find a single conversation by UUID `id` using an existing client.
    pub async fn find_by_id_client(
        client: &impl GenericClient,
        id: Uuid,
    ) -> Result<Option<Self>, AppError> {
        let sql = format!(
            "SELECT {CONVERSATION_SELECT_COLUMNS} FROM chat_conversations WHERE id = $1 LIMIT 1"
        );
        let row = client.query_opt(&sql, &[&id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find a single conversation by UUID `id`.
    pub async fn find_by_id(pool: &PgPool, id: Uuid) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        Self::find_by_id_client(&client, id).await
    }

    /// Check whether `user_id` is a member of `conversation_id` using an existing client.
    pub async fn is_member_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
        user_id: Uuid,
    ) -> Result<bool, AppError> {
        let row = client
            .query_one(
                "SELECT EXISTS ( \
                    SELECT 1 FROM chat_members \
                    WHERE conversation_id = $1 AND user_id = $2 \
                 )",
                &[&conversation_id, &user_id],
            )
            .await?;
        Ok(row.try_get(0).unwrap_or(false))
    }

    /// Check whether `user_id` is a member of `conversation_id`.
    #[allow(dead_code)]
    pub async fn is_member(
        pool: &PgPool,
        conversation_id: Uuid,
        user_id: Uuid,
    ) -> Result<bool, AppError> {
        let client = pool.get().await?;
        Self::is_member_client(&client, conversation_id, user_id).await
    }

    /// Batch-fetch all members (joined with `users`) for a slice of conversation IDs using an existing client.
    pub async fn list_members_for_conversations_client(
        client: &impl GenericClient,
        conversation_ids: &[Uuid],
    ) -> Result<HashMap<Uuid, Vec<ChatParticipantJson>>, AppError> {
        if conversation_ids.is_empty() {
            return Ok(HashMap::new());
        }
        let rows = client
            .query(
                "SELECT cm.conversation_id, cm.user_id, cm.role, cm.nickname, \
                        u.username, u.full_name, u.avatar_image_url, u.last_seen_at \
                 FROM chat_members cm \
                 JOIN users u ON u.id = cm.user_id \
                 WHERE cm.conversation_id = ANY($1) \
                 ORDER BY (cm.role = 'admin') DESC, cm.joined_at ASC, cm.user_id ASC",
                &[&conversation_ids],
            )
            .await?;

        let mut grouped: HashMap<Uuid, Vec<ChatParticipantJson>> = HashMap::new();
        for row in rows {
            let conv_id: Uuid = row
                .try_get("conversation_id")
                .unwrap_or_else(|_| Uuid::nil());
            let user_id: Uuid = row.try_get("user_id").unwrap_or_else(|_| Uuid::nil());
            let role: String = row.try_get("role").unwrap_or_else(|_| "member".to_string());
            let raw_nickname: String = row.try_get("nickname").unwrap_or_default();
            let nickname = non_empty_trimmed_option(&raw_nickname);
            let username: String = row.try_get("username").unwrap_or_default();
            let raw_full_name: String = row.try_get("full_name").unwrap_or_default();
            let full_name = if raw_full_name.trim().is_empty() {
                username.clone()
            } else {
                raw_full_name
            };
            let raw_avatar: Option<String> = row.try_get("avatar_image_url").ok().flatten();
            let last_seen_at: Option<DateTime<Utc>> = row.try_get("last_seen_at").ok().flatten();
            grouped
                .entry(conv_id)
                .or_default()
                .push(ChatParticipantJson {
                    id: user_id,
                    username,
                    full_name,
                    avatar_url: sanitize_image_url(raw_avatar.as_deref().unwrap_or("")),
                    role,
                    nickname,
                    is_online: false,
                    last_seen_at: last_seen_at.map(format_js_iso),
                    online_clients: Vec::new(),
                });
        }
        Ok(grouped)
    }

    /// Verify that `conversation_id` exists (`404`) and `caller_id` is a member (`403`) with a
    /// valid user profile (`401`), while returning the full ordered participant list and sender DTO
    /// in a single roundtrip.
    pub async fn load_members_and_verify_sender_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
        caller_id: Uuid,
    ) -> Result<(Vec<ChatParticipantJson>, ChatUserDirectoryJson), AppError> {
        let rows = client
            .query(
                "SELECT c.id AS conv_id, \
                        cm.user_id, \
                        cm.role, \
                        cm.nickname, \
                        u.id AS resolved_user_id, \
                        u.username, \
                        u.full_name, \
                        u.avatar_image_url, \
                        u.last_seen_at \
                 FROM chat_conversations c \
                 LEFT JOIN chat_members cm ON cm.conversation_id = c.id \
                 LEFT JOIN users u ON u.id = cm.user_id \
                 WHERE c.id = $1 \
                 ORDER BY (cm.role = 'admin') DESC NULLS LAST, cm.joined_at ASC, cm.user_id ASC",
                &[&conversation_id],
            )
            .await?;

        if rows.is_empty() {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Conversation not found".to_string(),
            ));
        }

        let mut members = Vec::with_capacity(rows.len());
        let mut caller_is_member = false;
        let mut sender: Option<ChatUserDirectoryJson> = None;

        for row in rows {
            let Some(user_id) = row.try_get::<_, Option<Uuid>>("user_id").ok().flatten() else {
                continue;
            };
            if user_id == caller_id {
                caller_is_member = true;
            }
            if row
                .try_get::<_, Option<Uuid>>("resolved_user_id")
                .ok()
                .flatten()
                .is_none()
            {
                continue;
            }
            let role = row
                .try_get::<_, Option<String>>("role")
                .ok()
                .flatten()
                .unwrap_or_else(|| "member".to_string());
            let raw_nickname = row
                .try_get::<_, Option<String>>("nickname")
                .ok()
                .flatten()
                .unwrap_or_default();
            let nickname = non_empty_trimmed_option(&raw_nickname);
            let username = row
                .try_get::<_, Option<String>>("username")
                .ok()
                .flatten()
                .unwrap_or_default();
            let raw_full_name = row
                .try_get::<_, Option<String>>("full_name")
                .ok()
                .flatten()
                .unwrap_or_default();
            let full_name = if raw_full_name.trim().is_empty() {
                username.clone()
            } else {
                raw_full_name
            };
            let raw_avatar = row
                .try_get::<_, Option<String>>("avatar_image_url")
                .ok()
                .flatten();
            let avatar_url = sanitize_image_url(raw_avatar.as_deref().unwrap_or(""));
            let last_seen_at = row
                .try_get::<_, Option<DateTime<Utc>>>("last_seen_at")
                .ok()
                .flatten()
                .map(format_js_iso);

            if user_id == caller_id {
                sender = Some(ChatUserDirectoryJson {
                    id: user_id,
                    username: username.clone(),
                    full_name: full_name.clone(),
                    avatar_url: avatar_url.clone(),
                    is_online: false,
                    last_seen_at: last_seen_at.clone(),
                    online_clients: Vec::new(),
                });
            }
            members.push(ChatParticipantJson {
                id: user_id,
                username,
                full_name,
                avatar_url,
                role,
                nickname,
                is_online: false,
                last_seen_at,
                online_clients: Vec::new(),
            });
        }

        if !caller_is_member {
            return Err(AppError::StatusMessage(
                StatusCode::FORBIDDEN,
                "You are not a member of this conversation".to_string(),
            ));
        }

        let Some(sender) = sender else {
            return Err(AppError::StatusMessage(
                StatusCode::UNAUTHORIZED,
                "User account not found".to_string(),
            ));
        };

        Ok((members, sender))
    }

    /// Batch-fetch all members (joined with `users`) for a slice of conversation IDs.
    pub async fn list_members_for_conversations(
        pool: &PgPool,
        conversation_ids: &[Uuid],
    ) -> Result<HashMap<Uuid, Vec<ChatParticipantJson>>, AppError> {
        if conversation_ids.is_empty() {
            return Ok(HashMap::new());
        }
        let client = pool.get().await?;
        Self::list_members_for_conversations_client(&client, conversation_ids).await
    }

    /// Return every distinct user ID that shares at least one chat conversation with `user_id`
    /// (always including `user_id` itself for multi-device fan-out and self-presence queries).
    pub async fn list_conversation_peer_ids_client(
        client: &impl GenericClient,
        user_id: Uuid,
    ) -> Result<Vec<Uuid>, AppError> {
        let rows = client
            .query(
                "SELECT DISTINCT cm2.user_id \
                 FROM chat_members cm1 \
                 JOIN chat_members cm2 ON cm2.conversation_id = cm1.conversation_id \
                 WHERE cm1.user_id = $1",
                &[&user_id],
            )
            .await?;
        let mut ids: Vec<Uuid> = Vec::with_capacity(rows.len() + 1);
        let mut has_self = false;
        for row in rows {
            if let Ok(uid) = row.try_get::<_, Uuid>("user_id") {
                if uid == user_id {
                    has_self = true;
                }
                ids.push(uid);
            }
        }
        if !has_self {
            ids.push(user_id);
        }
        Ok(ids)
    }

    /// Return every distinct user ID that shares at least one chat conversation with `user_id`
    /// (plus `user_id` itself) using the pool.
    pub async fn list_conversation_peer_ids(
        pool: &PgPool,
        user_id: Uuid,
    ) -> Result<Vec<Uuid>, AppError> {
        let client = pool.get().await?;
        Self::list_conversation_peer_ids_client(&client, user_id).await
    }

    /// List up to `limit` conversations for `user_id` sorted newest-activity-first using an existing client.
    pub async fn list_for_user_client(
        client: &impl GenericClient,
        user_id: Uuid,
        limit: i64,
    ) -> Result<Vec<(Self, u64)>, AppError> {
        let clamped_limit = limit.clamp(1, 100);
        let rows = client
            .query(
                "SELECT c.id, c.kind, c.title, c.avatar_url, c.last_message_preview, c.last_message_sender_id, \
                        c.last_message_at, c.created_at, c.updated_at, \
                        ( \
                            SELECT COUNT(*)::BIGINT \
                            FROM chat_messages msg \
                            WHERE msg.conversation_id = c.id \
                              AND msg.created_at > my_m.last_read_at \
                              AND msg.sender_id <> $1 \
                        ) AS unread_count \
                 FROM chat_conversations c \
                 JOIN chat_members my_m \
                   ON my_m.conversation_id = c.id AND my_m.user_id = $1 \
                 ORDER BY c.last_message_at DESC, c.id DESC \
                 LIMIT $2",
                &[&user_id, &clamped_limit],
            )
            .await?;

        let mut results = Vec::with_capacity(rows.len());
        for row in rows {
            let doc = Self::from_row(&row);
            let unread_i64: i64 = row.try_get("unread_count").unwrap_or(0);
            let unread = u64::try_from(unread_i64).unwrap_or(0);
            results.push((doc, unread));
        }
        Ok(results)
    }

    /// List up to `limit` conversations for `user_id` sorted newest-activity-first,
    /// returning each `(ChatConversationDoc, unread_count)`.
    #[allow(dead_code)]
    pub async fn list_for_user(
        pool: &PgPool,
        user_id: Uuid,
        limit: i64,
    ) -> Result<Vec<(Self, u64)>, AppError> {
        let client = pool.get().await?;
        Self::list_for_user_client(&client, user_id, limit).await
    }

    /// Count total unread messages across ALL conversations for `user_id` using an existing client.
    pub async fn count_total_unread_client(
        client: &impl GenericClient,
        user_id: Uuid,
    ) -> Result<u64, AppError> {
        let row = client
            .query_one(
                "SELECT COUNT(msg.id)::BIGINT \
                 FROM chat_members m \
                 JOIN chat_messages msg \
                   ON msg.conversation_id = m.conversation_id \
                  AND msg.created_at > m.last_read_at \
                  AND msg.sender_id <> m.user_id \
                 WHERE m.user_id = $1",
                &[&user_id],
            )
            .await?;
        let count: i64 = row.try_get(0).unwrap_or(0);
        Ok(u64::try_from(count).unwrap_or(0))
    }

    /// Count total unread messages across ALL conversations for `user_id`.
    pub async fn count_total_unread(pool: &PgPool, user_id: Uuid) -> Result<u64, AppError> {
        let client = pool.get().await?;
        Self::count_total_unread_client(&client, user_id).await
    }

    /// Batch-compute total unread messages across all conversations for each user in `user_ids`
    /// using an existing client.
    pub async fn count_total_unread_for_users_client(
        client: &impl GenericClient,
        user_ids: &[Uuid],
    ) -> Result<HashMap<Uuid, u64>, AppError> {
        if user_ids.is_empty() {
            return Ok(HashMap::new());
        }
        let rows = client
            .query(
                "SELECT m.user_id, COUNT(msg.id)::BIGINT AS unread_count \
                 FROM chat_members m \
                 JOIN chat_messages msg \
                   ON msg.conversation_id = m.conversation_id \
                  AND msg.created_at > m.last_read_at \
                  AND msg.sender_id <> m.user_id \
                 WHERE m.user_id = ANY($1) \
                 GROUP BY m.user_id",
                &[&user_ids],
            )
            .await?;
        let mut counts = HashMap::with_capacity(rows.len());
        for row in rows {
            let uid: Uuid = row.try_get("user_id").unwrap_or_else(|_| Uuid::nil());
            let cnt: i64 = row.try_get("unread_count").unwrap_or(0);
            counts.insert(uid, u64::try_from(cnt).unwrap_or(0));
        }
        Ok(counts)
    }

    /// Batch-compute total unread messages across all conversations for each user in `user_ids`.
    #[allow(dead_code)]
    pub async fn count_total_unread_for_users(
        pool: &PgPool,
        user_ids: &[Uuid],
    ) -> Result<HashMap<Uuid, u64>, AppError> {
        if user_ids.is_empty() {
            return Ok(HashMap::new());
        }
        let client = pool.get().await?;
        Self::count_total_unread_for_users_client(&client, user_ids).await
    }

    /// Batch-compute `(conversation_unread, total_unread)` for each user in `user_ids` in a single
    /// roundtrip (replacing separate per-conversation and cross-conversation unread queries).
    pub async fn count_conv_and_total_unread_for_users_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
        user_ids: &[Uuid],
    ) -> Result<HashMap<Uuid, (u64, u64)>, AppError> {
        if user_ids.is_empty() {
            return Ok(HashMap::new());
        }
        let rows = client
            .query(
                "SELECT m.user_id, \
                        COUNT(msg.id) FILTER (WHERE m.conversation_id = $1)::BIGINT AS conv_unread, \
                        COUNT(msg.id)::BIGINT AS total_unread \
                 FROM chat_members m \
                 JOIN chat_messages msg \
                   ON msg.conversation_id = m.conversation_id \
                  AND msg.created_at > m.last_read_at \
                  AND msg.sender_id <> m.user_id \
                 WHERE m.user_id = ANY($2) \
                 GROUP BY m.user_id",
                &[&conversation_id, &user_ids],
            )
            .await?;
        let mut counts = HashMap::with_capacity(rows.len());
        for row in rows {
            let uid: Uuid = row.try_get("user_id").unwrap_or_else(|_| Uuid::nil());
            let conv_cnt: i64 = row.try_get("conv_unread").unwrap_or(0);
            let total_cnt: i64 = row.try_get("total_unread").unwrap_or(0);
            counts.insert(
                uid,
                (
                    u64::try_from(conv_cnt).unwrap_or(0),
                    u64::try_from(total_cnt).unwrap_or(0),
                ),
            );
        }
        Ok(counts)
    }

    /// Compute unread message count within `conversation_id` for each member using an existing client.
    pub async fn count_unread_per_member_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
    ) -> Result<HashMap<Uuid, u64>, AppError> {
        let rows = client
            .query(
                "SELECT m.user_id, COUNT(msg.id)::BIGINT AS unread_count \
                 FROM chat_members m \
                 JOIN chat_messages msg \
                   ON msg.conversation_id = m.conversation_id \
                  AND msg.created_at > m.last_read_at \
                  AND msg.sender_id <> m.user_id \
                 WHERE m.conversation_id = $1 \
                 GROUP BY m.user_id",
                &[&conversation_id],
            )
            .await?;
        let mut counts = HashMap::with_capacity(rows.len());
        for row in rows {
            let uid: Uuid = row.try_get("user_id").unwrap_or_else(|_| Uuid::nil());
            let cnt: i64 = row.try_get("unread_count").unwrap_or(0);
            counts.insert(uid, u64::try_from(cnt).unwrap_or(0));
        }
        Ok(counts)
    }

    /// Compute unread message count within `conversation_id` for each member of that conversation.
    #[allow(dead_code)]
    pub async fn count_unread_per_member(
        pool: &PgPool,
        conversation_id: Uuid,
    ) -> Result<HashMap<Uuid, u64>, AppError> {
        let client = pool.get().await?;
        Self::count_unread_per_member_client(&client, conversation_id).await
    }

    /// Atomically find or create the unique direct conversation between `caller_id` and `peer_id`.
    /// Returns `(conversation_id, created_now)`.
    pub async fn find_or_create_direct(
        pool: &PgPool,
        caller_id: Uuid,
        peer_id: Uuid,
    ) -> Result<(Uuid, bool), AppError> {
        let pair_key = direct_pair_key(caller_id, peer_id);
        let candidate_id = generate_uuid();
        let mut client = pool.get().await?;
        let tx = client.transaction().await?;

        let inserted = tx
            .query_opt(
                "INSERT INTO chat_conversations ( \
                    id, kind, title, direct_pair_key, creator_id, last_message_preview, \
                    last_message_at, created_at, updated_at \
                 ) VALUES ( \
                    $1, 'direct', '', $2, $3, '', \
                    clock_timestamp(), clock_timestamp(), clock_timestamp() \
                 ) \
                 ON CONFLICT (direct_pair_key) WHERE direct_pair_key IS NOT NULL DO NOTHING \
                 RETURNING id",
                &[&candidate_id, &pair_key, &caller_id],
            )
            .await?;

        if let Some(row) = inserted {
            let conv_id: Uuid = row.try_get(0)?;
            tx.execute(
                "INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) \
                 VALUES \
                    ($1, $2, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond'), \
                    ($1, $3, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond') \
                 ON CONFLICT (conversation_id, user_id) DO NOTHING",
                &[&conv_id, &caller_id, &peer_id],
            )
            .await?;
            tx.commit().await?;
            return Ok((conv_id, true));
        }

        let existing = tx
            .query_opt(
                "SELECT id FROM chat_conversations WHERE direct_pair_key = $1 LIMIT 1",
                &[&pair_key],
            )
            .await?;
        let Some(row) = existing else {
            return Err(AppError::Internal(
                "Direct conversation lookup failed after unique conflict".to_string(),
            ));
        };
        let conv_id: Uuid = row.try_get(0)?;
        tx.commit().await?;
        Ok((conv_id, false))
    }

    /// Atomically create a new group conversation with `creator_id` (`admin`) and `other_member_ids` (`member`).
    pub async fn create_group(
        pool: &PgPool,
        creator_id: Uuid,
        title: &str,
        other_member_ids: &[Uuid],
    ) -> Result<Uuid, AppError> {
        let conv_id = generate_uuid();
        let mut client = pool.get().await?;
        let tx = client.transaction().await?;

        tx.execute(
            "INSERT INTO chat_conversations ( \
                id, kind, title, direct_pair_key, creator_id, last_message_preview, \
                last_message_at, created_at, updated_at \
             ) VALUES ( \
                $1, 'group', $2, NULL, $3, '', \
                clock_timestamp(), clock_timestamp(), clock_timestamp() \
             )",
            &[&conv_id, &title, &creator_id],
        )
        .await?;

        tx.execute(
            "INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) \
             VALUES ($1, $2, 'admin', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond') \
             ON CONFLICT (conversation_id, user_id) DO NOTHING",
            &[&conv_id, &creator_id],
        )
        .await?;

        for &member_id in other_member_ids {
            tx.execute(
                "INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) \
                 VALUES ($1, $2, 'member', clock_timestamp(), clock_timestamp() - INTERVAL '1 millisecond') \
                 ON CONFLICT (conversation_id, user_id) DO NOTHING",
                &[&conv_id, &member_id],
            )
            .await?;
        }

        tx.commit().await?;
        Ok(conv_id)
    }

    /// Add one or more users to an existing group conversation atomically.
    pub async fn add_members(
        pool: &PgPool,
        conversation_id: Uuid,
        user_ids: &[Uuid],
    ) -> Result<(), AppError> {
        let mut client = pool.get().await?;
        let tx = client.transaction().await?;

        for &uid in user_ids {
            tx.execute(
                "INSERT INTO chat_members (conversation_id, user_id, role, joined_at, last_read_at) \
                 VALUES ($1, $2, 'member', clock_timestamp(), clock_timestamp()) \
                 ON CONFLICT (conversation_id, user_id) DO NOTHING",
                &[&conversation_id, &uid],
            )
            .await?;
        }

        tx.execute(
            "UPDATE chat_conversations SET updated_at = clock_timestamp() WHERE id = $1",
            &[&conversation_id],
        )
        .await?;

        tx.commit().await?;
        Ok(())
    }

    /// Update a group conversation's `avatar_url` (use `""` to clear) and bump `updated_at = NOW()`.
    /// Returns `Ok(None)` if the conversation does not exist or is not a `'group'`.
    pub async fn update_group_avatar_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
        avatar_url: &str,
    ) -> Result<Option<Self>, AppError> {
        let sql = format!(
            "UPDATE chat_conversations \
             SET avatar_url = $2, updated_at = NOW() \
             WHERE id = $1 AND kind = 'group' \
             RETURNING {CONVERSATION_SELECT_COLUMNS}"
        );
        let row = client
            .query_opt(&sql, &[&conversation_id, &avatar_url])
            .await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Atomically update `member_user_id`'s `nickname` inside a group conversation and bump
    /// `chat_conversations.updated_at = NOW()`. Returns `Ok(None)` if `member_user_id` is not a
    /// member of `conversation_id` (or the conversation is not a `'group'`).
    pub async fn update_member_nickname_client(
        client: &mut Object,
        conversation_id: Uuid,
        member_user_id: Uuid,
        nickname: &str,
    ) -> Result<Option<Self>, AppError> {
        let tx = client.transaction().await?;
        let updated_member = tx
            .query_opt(
                "UPDATE chat_members \
                 SET nickname = $3 \
                 WHERE conversation_id = $1 AND user_id = $2 \
                 RETURNING user_id",
                &[&conversation_id, &member_user_id, &nickname],
            )
            .await?;
        if updated_member.is_none() {
            return Ok(None);
        }
        let conv_sql = format!(
            "UPDATE chat_conversations \
             SET updated_at = NOW() \
             WHERE id = $1 AND kind = 'group' \
             RETURNING {CONVERSATION_SELECT_COLUMNS}"
        );
        let Some(conv_row) = tx.query_opt(&conv_sql, &[&conversation_id]).await? else {
            return Ok(None);
        };
        tx.commit().await?;
        Ok(Some(Self::from_row(&conv_row)))
    }

    /// Fetch a member's non-empty nickname within `conversation_id`, or `None` if unset / not a member.
    pub async fn get_member_nickname_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
        user_id: Uuid,
    ) -> Result<Option<String>, AppError> {
        let row = client
            .query_opt(
                "SELECT nickname FROM chat_members WHERE conversation_id = $1 AND user_id = $2 LIMIT 1",
                &[&conversation_id, &user_id],
            )
            .await?;
        Ok(row
            .and_then(|r| r.try_get::<_, String>("nickname").ok())
            .and_then(|raw| non_empty_trimmed_option(&raw)))
    }

    /// Mark all messages in `conversation_id` as read for `user_id` using an existing client.
    pub async fn mark_read_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
        user_id: Uuid,
    ) -> Result<Option<DateTime<Utc>>, AppError> {
        let row = client
            .query_opt(
                "UPDATE chat_members \
                 SET last_read_at = GREATEST( \
                     clock_timestamp(), \
                     COALESCE( \
                         (SELECT MAX(created_at) FROM chat_messages WHERE conversation_id = $1), \
                         clock_timestamp() \
                     ) \
                 ) \
                 WHERE conversation_id = $1 AND user_id = $2 \
                 RETURNING last_read_at",
                &[&conversation_id, &user_id],
            )
            .await?;
        Ok(row.and_then(|r| r.try_get::<_, DateTime<Utc>>(0).ok()))
    }

    /// Mark all messages in `conversation_id` as read for `user_id` and return the new `last_read_at`.
    #[allow(dead_code)]
    pub async fn mark_read(
        pool: &PgPool,
        conversation_id: Uuid,
        user_id: Uuid,
    ) -> Result<Option<DateTime<Utc>>, AppError> {
        let client = pool.get().await?;
        Self::mark_read_client(&client, conversation_id, user_id).await
    }
}

impl ChatMessageDoc {
    /// Decode a PostgreSQL `chat_messages` row without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get("id").unwrap_or_else(|_| Uuid::nil()),
            conversation_id: row
                .try_get("conversation_id")
                .unwrap_or_else(|_| Uuid::nil()),
            sender_id: row.try_get("sender_id").unwrap_or_else(|_| Uuid::nil()),
            sender_username: row.try_get("sender_username").unwrap_or_default(),
            sender_full_name: row.try_get("sender_full_name").unwrap_or_default(),
            sender_avatar_url: row.try_get("sender_avatar_url").unwrap_or_default(),
            content: row.try_get("content").unwrap_or_default(),
            shared_post_id: row.try_get("shared_post_id").ok().flatten(),
            shared_post_slug: row.try_get("shared_post_slug").ok().flatten(),
            shared_post_title: row.try_get("shared_post_title").ok().flatten(),
            shared_post_description: row.try_get("shared_post_description").ok().flatten(),
            shared_post_image: row.try_get("shared_post_image").ok().flatten(),
            shared_post_categories: row.try_get("shared_post_categories").unwrap_or_default(),
            shared_post_author_username: row.try_get("shared_post_author_username").ok().flatten(),
            shared_post_author_full_name: row
                .try_get("shared_post_author_full_name")
                .ok()
                .flatten(),
            sticker_pack_id: row.try_get("sticker_pack_id").ok().flatten(),
            sticker_id: row.try_get("sticker_id").ok().flatten(),
            created_at: row.try_get("created_at").unwrap_or(DateTime::UNIX_EPOCH),
        }
    }

    /// Build the REST / SSE JSON DTO for this chat message (using default sticker CDN base URL).
    #[cfg(test)]
    pub fn to_view_json(&self) -> ChatMessageViewJson {
        self.to_view_json_with_sticker_base(DEFAULT_STICKER_BASE_URL)
    }

    /// Build the REST / SSE JSON DTO for this chat message with an explicit sticker CDN base URL.
    #[cfg(test)]
    pub fn to_view_json_with_sticker_base(&self, sticker_base_url: &str) -> ChatMessageViewJson {
        self.to_view_json_with_extras(Vec::new(), Vec::new(), sticker_base_url)
    }

    /// Build the REST / SSE JSON DTO for this chat message with attached files, reaction summaries,
    /// and in-memory sticker hydration (zero extra SQL joins).
    #[cfg(test)]
    pub fn to_view_json_with_extras(
        &self,
        attachments: Vec<ChatAttachmentViewJson>,
        reactions: Vec<ChatReactionSummaryJson>,
        sticker_base_url: &str,
    ) -> ChatMessageViewJson {
        self.to_view_json_full(None, attachments, reactions, sticker_base_url)
    }

    /// Build the REST / SSE JSON DTO for this chat message with hydrated conversation-scoped
    /// `sender_nickname`, attached files, reaction summaries, and in-memory sticker hydration.
    pub fn to_view_json_full(
        &self,
        sender_nickname: Option<String>,
        attachments: Vec<ChatAttachmentViewJson>,
        reactions: Vec<ChatReactionSummaryJson>,
        sticker_base_url: &str,
    ) -> ChatMessageViewJson {
        let sender_full_name = if self.sender_full_name.trim().is_empty() {
            self.sender_username.clone()
        } else {
            self.sender_full_name.clone()
        };
        let normalized_nickname = sender_nickname.and_then(|raw| non_empty_trimmed_option(&raw));

        let has_shared_post = self.shared_post_id.is_some()
            || self
                .shared_post_slug
                .as_deref()
                .is_some_and(|s| !s.is_empty());

        let shared_post = if has_shared_post {
            let author_username = self.shared_post_author_username.clone().unwrap_or_default();
            let raw_author_full_name = self
                .shared_post_author_full_name
                .clone()
                .unwrap_or_default();
            let author_full_name = if raw_author_full_name.trim().is_empty() {
                author_username.clone()
            } else {
                raw_author_full_name
            };
            Some(SharedPostPreviewJson {
                id: self.shared_post_id.unwrap_or_else(Uuid::nil),
                slug: self.shared_post_slug.clone().unwrap_or_default(),
                title: self.shared_post_title.clone().unwrap_or_default(),
                description: self.shared_post_description.clone().unwrap_or_default(),
                image: sanitize_image_url(self.shared_post_image.as_deref().unwrap_or("")),
                categories: self.shared_post_categories.clone(),
                author_username,
                author_full_name,
            })
        } else {
            None
        };

        let sticker = hydrate_chat_sticker(
            self.sticker_pack_id.as_deref(),
            self.sticker_id.as_deref(),
            sticker_base_url,
        );

        ChatMessageViewJson {
            id: self.id,
            conversation_id: self.conversation_id,
            sender: ChatMessageSenderJson {
                id: self.sender_id,
                username: self.sender_username.clone(),
                full_name: sender_full_name,
                avatar_url: sanitize_image_url(&self.sender_avatar_url),
                nickname: normalized_nickname,
            },
            content: self.content.clone(),
            shared_post,
            sticker,
            attachments,
            reactions,
            created_at: format_js_iso(self.created_at),
        }
    }

    /// Find a single chat message by UUID `id` using an existing client.
    pub async fn find_by_id_client(
        client: &impl GenericClient,
        message_id: Uuid,
    ) -> Result<Option<Self>, AppError> {
        let sql =
            format!("SELECT {MESSAGE_SELECT_COLUMNS} FROM chat_messages WHERE id = $1 LIMIT 1");
        let row = client.query_opt(&sql, &[&message_id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Fetch the latest `limit` messages for `conversation_id` ordered chronologically using an existing client.
    pub async fn list_recent_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
        limit: i64,
    ) -> Result<Vec<Self>, AppError> {
        let clamped_limit = limit.clamp(1, 200);
        let sql = format!(
            "SELECT * FROM ( \
                SELECT {MESSAGE_SELECT_COLUMNS} \
                FROM chat_messages \
                WHERE conversation_id = $1 \
                ORDER BY created_at DESC, id DESC \
                LIMIT $2 \
             ) recent \
             ORDER BY created_at ASC, id ASC"
        );
        let rows = client
            .query(&sql, &[&conversation_id, &clamped_limit])
            .await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// Fetch the latest `limit` messages for `conversation_id` ordered chronologically (`created_at ASC, id ASC`).
    #[allow(dead_code)]
    pub async fn list_recent(
        pool: &PgPool,
        conversation_id: Uuid,
        limit: i64,
    ) -> Result<Vec<Self>, AppError> {
        let client = pool.get().await?;
        Self::list_recent_client(&client, conversation_id, limit).await
    }

    /// Insert a new chat message, lock and update `chat_conversations.last_message_*`, and bump
    /// sender's `last_read_at` atomically inside a single writable CTE statement (1 DB roundtrip).
    pub async fn insert_and_touch_conversation_client(
        client: &impl GenericClient,
        conversation_id: Uuid,
        sender: &ChatUserDirectoryJson,
        content: &str,
        shared_post: Option<&SharedPostInsert>,
        sticker: Option<&StickerSpec>,
        preview: &str,
    ) -> Result<(Self, ChatConversationDoc), AppError> {
        let msg_id = generate_uuid();
        let shared_post_id = shared_post.map(|p| p.id);
        let shared_post_slug = shared_post.map(|p| p.slug.as_str());
        let shared_post_title = shared_post.map(|p| p.title.as_str());
        let shared_post_description = shared_post.map(|p| p.description.as_str());
        let shared_post_image = shared_post.map(|p| p.image.as_str());
        let shared_post_categories: Vec<String> = shared_post
            .map(|p| p.categories.clone())
            .unwrap_or_default();
        let shared_post_author_username = shared_post.map(|p| p.author_username.as_str());
        let shared_post_author_full_name = shared_post.map(|p| p.author_full_name.as_str());
        let sticker_pack_id = sticker.map(|s| s.pack_id);
        let sticker_id = sticker.map(|s| s.id);

        let sql = format!(
            "WITH prev_max AS ( \
                SELECT MAX(created_at) AS max_created_at \
                FROM chat_messages \
                WHERE conversation_id = $2::uuid \
             ), \
             updated_conv AS ( \
                UPDATE chat_conversations c \
                SET last_message_id = $1::uuid, \
                    last_message_preview = $18::text, \
                    last_message_sender_id = $3::uuid, \
                    last_message_at = GREATEST( \
                        statement_timestamp(), \
                        COALESCE(c.last_message_at + INTERVAL '1 microsecond', statement_timestamp()), \
                        COALESCE(pm.max_created_at + INTERVAL '1 microsecond', statement_timestamp()) \
                    ), \
                    updated_at = GREATEST( \
                        statement_timestamp(), \
                        COALESCE(c.last_message_at + INTERVAL '1 microsecond', statement_timestamp()), \
                        COALESCE(pm.max_created_at + INTERVAL '1 microsecond', statement_timestamp()) \
                    ) \
                FROM prev_max pm \
                WHERE c.id = $2::uuid \
                RETURNING c.id AS conv_id, \
                          c.kind AS conv_kind, \
                          c.title AS conv_title, \
                          c.avatar_url AS conv_avatar_url, \
                          c.last_message_preview AS conv_last_message_preview, \
                          c.last_message_sender_id AS conv_last_message_sender_id, \
                          c.last_message_at AS conv_last_message_at, \
                          c.created_at AS conv_created_at, \
                          c.updated_at AS conv_updated_at \
             ), \
             inserted_msg AS ( \
                INSERT INTO chat_messages ( \
                    id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url, \
                    content, shared_post_id, shared_post_slug, shared_post_title, shared_post_description, \
                    shared_post_image, shared_post_categories, shared_post_author_username, \
                    shared_post_author_full_name, sticker_pack_id, sticker_id, created_at \
                ) \
                SELECT \
                    $1::uuid, uc.conv_id, $3::uuid, $4::text, $5::text, $6::text, \
                    $7::text, $8::uuid, $9::text, $10::text, $11::text, \
                    $12::text, $13::text[], $14::text, \
                    $15::text, $16::text, $17::text, \
                    uc.conv_last_message_at \
                FROM updated_conv uc \
                RETURNING {MESSAGE_SELECT_COLUMNS} \
             ), \
             updated_member AS ( \
                UPDATE chat_members cm \
                SET last_read_at = GREATEST(cm.last_read_at, uc.conv_last_message_at) \
                FROM updated_conv uc \
                WHERE cm.conversation_id = uc.conv_id AND cm.user_id = $3::uuid \
                RETURNING cm.last_read_at \
             ) \
             SELECT im.id, im.conversation_id, im.sender_id, im.sender_username, \
                    im.sender_full_name, im.sender_avatar_url, im.content, \
                    im.shared_post_id, im.shared_post_slug, im.shared_post_title, \
                    im.shared_post_description, im.shared_post_image, im.shared_post_categories, \
                    im.shared_post_author_username, im.shared_post_author_full_name, \
                    im.sticker_pack_id, im.sticker_id, im.created_at, \
                    uc.conv_id, uc.conv_kind, uc.conv_title, uc.conv_avatar_url, \
                    uc.conv_last_message_preview, uc.conv_last_message_sender_id, \
                    uc.conv_last_message_at, uc.conv_created_at, uc.conv_updated_at \
             FROM inserted_msg im \
             JOIN updated_conv uc ON uc.conv_id = im.conversation_id"
        );

        let Some(row) = client
            .query_opt(
                &sql,
                &[
                    &msg_id,
                    &conversation_id,
                    &sender.id,
                    &sender.username,
                    &sender.full_name,
                    &sender.avatar_url,
                    &content,
                    &shared_post_id,
                    &shared_post_slug,
                    &shared_post_title,
                    &shared_post_description,
                    &shared_post_image,
                    &shared_post_categories,
                    &shared_post_author_username,
                    &shared_post_author_full_name,
                    &sticker_pack_id,
                    &sticker_id,
                    &preview,
                ],
            )
            .await?
        else {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Conversation not found".to_string(),
            ));
        };

        let doc = Self::from_row(&row);
        let updated_conv = ChatConversationDoc::from_prefixed_row(&row);
        Ok((doc, updated_conv))
    }

    /// Atomically insert a chat message together with 1..=5 `chat_attachments`, update
    /// `chat_conversations.last_message_*`, and bump sender's `last_read_at` inside one transaction.
    pub async fn insert_with_attachments_and_touch_conversation_client(
        client: &mut Object,
        conversation_id: Uuid,
        sender: &ChatUserDirectoryJson,
        content: &str,
        preview: &str,
        attachments: &[ChatAttachmentInsert],
    ) -> Result<(Self, ChatConversationDoc, Vec<ChatAttachmentDoc>), AppError> {
        let msg_id = generate_uuid();
        let empty_categories: Vec<String> = Vec::new();
        let none_uuid: Option<Uuid> = None;
        let none_str: Option<&str> = None;

        let tx = client.transaction().await?;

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

        let sql = format!(
            "INSERT INTO chat_messages ( \
                id, conversation_id, sender_id, sender_username, sender_full_name, sender_avatar_url, \
                content, shared_post_id, shared_post_slug, shared_post_title, shared_post_description, \
                shared_post_image, shared_post_categories, shared_post_author_username, \
                shared_post_author_full_name, created_at \
             ) VALUES ( \
                $1, $2, $3, $4, $5, $6, \
                $7, $8, $9, $10, $11, \
                $12, $13, $14, \
                $15, \
                GREATEST( \
                    clock_timestamp(), \
                    COALESCE( \
                        (SELECT MAX(created_at) + INTERVAL '1 microsecond' FROM chat_messages WHERE conversation_id = $2), \
                        clock_timestamp() \
                    ) \
                ) \
             ) \
             RETURNING {MESSAGE_SELECT_COLUMNS}"
        );

        let row = tx
            .query_one(
                &sql,
                &[
                    &msg_id,
                    &conversation_id,
                    &sender.id,
                    &sender.username,
                    &sender.full_name,
                    &sender.avatar_url,
                    &content,
                    &none_uuid,
                    &none_str,
                    &none_str,
                    &none_str,
                    &none_str,
                    &empty_categories,
                    &none_str,
                    &none_str,
                ],
            )
            .await?;
        let doc = Self::from_row(&row);

        let att_sql = format!(
            "INSERT INTO chat_attachments ( \
                id, conversation_id, message_id, uploader_id, storage_backend, storage_bucket, \
                storage_key, file_name, mime_type, size_bytes, kind, created_at \
             ) VALUES ( \
                $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, clock_timestamp() \
             ) \
             RETURNING {ATTACHMENT_SELECT_COLUMNS}"
        );
        let mut inserted_attachments = Vec::with_capacity(attachments.len());
        for att in attachments {
            let att_row = tx
                .query_one(
                    &att_sql,
                    &[
                        &att.id,
                        &conversation_id,
                        &doc.id,
                        &sender.id,
                        &att.storage_backend,
                        &att.storage_bucket,
                        &att.storage_key,
                        &att.file_name,
                        &att.mime_type,
                        &att.size_bytes,
                        &att.kind,
                    ],
                )
                .await?;
            inserted_attachments.push(ChatAttachmentDoc::from_row(&att_row));
        }

        let update_conv_sql = format!(
            "UPDATE chat_conversations \
             SET last_message_id = $2, \
                 last_message_preview = $3, \
                 last_message_sender_id = $4, \
                 last_message_at = $5, \
                 updated_at = $5 \
             WHERE id = $1 \
             RETURNING {CONVERSATION_SELECT_COLUMNS}"
        );
        let conv_row = tx
            .query_one(
                &update_conv_sql,
                &[
                    &conversation_id,
                    &doc.id,
                    &preview,
                    &sender.id,
                    &doc.created_at,
                ],
            )
            .await?;
        let updated_conv = ChatConversationDoc::from_row(&conv_row);

        tx.execute(
            "UPDATE chat_members \
             SET last_read_at = GREATEST(last_read_at, $3) \
             WHERE conversation_id = $1 AND user_id = $2",
            &[&conversation_id, &sender.id, &doc.created_at],
        )
        .await?;

        tx.commit().await?;
        Ok((doc, updated_conv, inserted_attachments))
    }

    /// Insert a new chat message, update `chat_conversations.last_message_*`, and bump sender's `last_read_at`
    /// atomically inside a single PostgreSQL transaction.
    #[allow(dead_code)]
    pub async fn insert_and_touch_conversation(
        pool: &PgPool,
        conversation_id: Uuid,
        sender: &ChatUserDirectoryJson,
        content: &str,
        shared_post: Option<&SharedPostInsert>,
        preview: &str,
    ) -> Result<Self, AppError> {
        let client = pool.get().await?;
        let (doc, _) = Self::insert_and_touch_conversation_client(
            &client,
            conversation_id,
            sender,
            content,
            shared_post,
            None,
            preview,
        )
        .await?;
        Ok(doc)
    }
}

impl ChatAttachmentDoc {
    /// Decode a PostgreSQL `chat_attachments` row without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get("id").unwrap_or_else(|_| Uuid::nil()),
            conversation_id: row
                .try_get("conversation_id")
                .unwrap_or_else(|_| Uuid::nil()),
            message_id: row.try_get("message_id").unwrap_or_else(|_| Uuid::nil()),
            uploader_id: row.try_get("uploader_id").unwrap_or_else(|_| Uuid::nil()),
            storage_backend: row
                .try_get("storage_backend")
                .unwrap_or_else(|_| "s3".to_string()),
            storage_bucket: row.try_get("storage_bucket").unwrap_or_default(),
            storage_key: row.try_get("storage_key").unwrap_or_default(),
            file_name: row.try_get("file_name").unwrap_or_default(),
            mime_type: row.try_get("mime_type").unwrap_or_default(),
            size_bytes: row.try_get("size_bytes").unwrap_or(0),
            kind: row.try_get("kind").unwrap_or_else(|_| "file".to_string()),
            created_at: row.try_get("created_at").unwrap_or(DateTime::UNIX_EPOCH),
        }
    }

    /// Convert to canonical camelCase REST / SSE DTO pointing to `/api/chat/attachments/{id}/download`.
    pub fn to_view_json(&self) -> ChatAttachmentViewJson {
        ChatAttachmentViewJson {
            id: self.id,
            file_name: self.file_name.clone(),
            mime_type: self.mime_type.clone(),
            size_bytes: self.size_bytes,
            kind: self.kind.clone(),
            download_url: format!("/api/chat/attachments/{}/download", self.id),
        }
    }

    /// Lookup a single attachment by UUID `id`.
    pub async fn find_by_id_client(
        client: &impl GenericClient,
        attachment_id: Uuid,
    ) -> Result<Option<Self>, AppError> {
        let sql = format!(
            "SELECT {ATTACHMENT_SELECT_COLUMNS} FROM chat_attachments WHERE id = $1 LIMIT 1"
        );
        let row = client.query_opt(&sql, &[&attachment_id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Batch-fetch all attachments for a slice of `message_ids` in a single flat `ANY($1)` query.
    pub async fn list_for_messages_client(
        client: &impl GenericClient,
        message_ids: &[Uuid],
    ) -> Result<HashMap<Uuid, Vec<ChatAttachmentViewJson>>, AppError> {
        if message_ids.is_empty() {
            return Ok(HashMap::new());
        }
        let sql = format!(
            "SELECT {ATTACHMENT_SELECT_COLUMNS} \
             FROM chat_attachments \
             WHERE message_id = ANY($1) \
             ORDER BY created_at ASC, id ASC"
        );
        let rows = client.query(&sql, &[&message_ids]).await?;
        let mut grouped: HashMap<Uuid, Vec<ChatAttachmentViewJson>> = HashMap::new();
        for row in rows {
            let doc = Self::from_row(&row);
            grouped
                .entry(doc.message_id)
                .or_default()
                .push(doc.to_view_json());
        }
        Ok(grouped)
    }
}

/// Batch-fetch all reactions for a slice of `message_ids` in a single flat `ANY($1)` query and
/// aggregate them into `ChatReactionSummaryJson` lists tailored to `viewer_id`.
pub async fn list_reactions_for_messages_client(
    client: &impl GenericClient,
    message_ids: &[Uuid],
    viewer_id: Uuid,
) -> Result<HashMap<Uuid, Vec<ChatReactionSummaryJson>>, AppError> {
    if message_ids.is_empty() {
        return Ok(HashMap::new());
    }
    let rows = client
        .query(
            "SELECT message_id, user_id, emoji, created_at \
             FROM chat_message_reactions \
             WHERE message_id = ANY($1) \
             ORDER BY created_at ASC, emoji ASC, user_id ASC",
            &[&message_ids],
        )
        .await?;

    let mut raw_by_msg: HashMap<Uuid, Vec<(Uuid, String, DateTime<Utc>)>> = HashMap::new();
    for row in rows {
        let message_id: Uuid = row.try_get("message_id").unwrap_or_else(|_| Uuid::nil());
        let user_id: Uuid = row.try_get("user_id").unwrap_or_else(|_| Uuid::nil());
        let emoji: String = row.try_get("emoji").unwrap_or_default();
        let created_at: DateTime<Utc> = row.try_get("created_at").unwrap_or(DateTime::UNIX_EPOCH);
        raw_by_msg
            .entry(message_id)
            .or_default()
            .push((user_id, emoji, created_at));
    }

    let mut grouped = HashMap::with_capacity(raw_by_msg.len());
    for (msg_id, raw_rows) in raw_by_msg {
        grouped.insert(msg_id, build_reaction_summaries(&raw_rows, viewer_id));
    }
    Ok(grouped)
}

/// Atomically toggle `(message_id, user_id, emoji)` inside a PostgreSQL transaction, enforcing the
/// maximum distinct emoji cap (`MAX_DISTINCT_REACTIONS_PER_MESSAGE = 20`) on new emojis.
pub async fn toggle_message_reaction_client(
    client: &mut Object,
    message_id: Uuid,
    user_id: Uuid,
    emoji: &str,
) -> Result<(bool, Vec<ChatReactionSummaryJson>), AppError> {
    let tx = client.transaction().await?;

    let locked = tx
        .query_opt(
            "SELECT id FROM chat_messages WHERE id = $1 FOR UPDATE",
            &[&message_id],
        )
        .await?;
    if locked.is_none() {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Message not found".to_string(),
        ));
    }

    let deleted = tx
        .query_opt(
            "DELETE FROM chat_message_reactions \
             WHERE message_id = $1 AND user_id = $2 AND emoji = $3 \
             RETURNING emoji",
            &[&message_id, &user_id, &emoji],
        )
        .await?;

    let reacted = if deleted.is_some() {
        false
    } else {
        let stats = tx
            .query_one(
                "SELECT COUNT(DISTINCT emoji)::BIGINT AS distinct_count, \
                        COALESCE(BOOL_OR(emoji = $2), FALSE) AS emoji_exists \
                 FROM chat_message_reactions \
                 WHERE message_id = $1",
                &[&message_id, &emoji],
            )
            .await?;
        let distinct_count: i64 = stats.try_get("distinct_count").unwrap_or(0);
        let emoji_exists: bool = stats.try_get("emoji_exists").unwrap_or(false);
        if !emoji_exists && distinct_count >= MAX_DISTINCT_REACTIONS_PER_MESSAGE as i64 {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                format!(
                    "Message supports at most {MAX_DISTINCT_REACTIONS_PER_MESSAGE} distinct reactions"
                ),
            ));
        }

        tx.execute(
            "INSERT INTO chat_message_reactions (message_id, user_id, emoji, created_at) \
             VALUES ($1, $2, $3, clock_timestamp()) \
             ON CONFLICT (message_id, user_id, emoji) DO NOTHING",
            &[&message_id, &user_id, &emoji],
        )
        .await?;
        true
    };

    let mut grouped = list_reactions_for_messages_client(&tx, &[message_id], user_id).await?;
    let summaries = grouped.remove(&message_id).unwrap_or_default();

    tx.commit().await?;
    Ok((reacted, summaries))
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::response::IntoResponse;

    #[test]
    fn direct_pair_key_is_symmetric_and_canonical() {
        let a = Uuid::from_u128(0x0000_0000_0000_4000_8000_0000_0000_0001);
        let b = Uuid::from_u128(0x0000_0000_0000_4000_8000_0000_0000_0009);
        assert_eq!(direct_pair_key(a, b), direct_pair_key(b, a));
        assert_eq!(direct_pair_key(b, a), format!("{a}:{b}"));
    }

    #[test]
    fn sanitize_group_title_strips_controls_collapses_spaces_and_bounds_length() {
        assert_eq!(
            sanitize_group_title("  Cộng đồng\t\nCNC   Tech \x00 ")
                .ok()
                .as_deref(),
            Some("Cộng đồng CNC Tech")
        );

        let long = "a".repeat(120);
        let capped = sanitize_group_title(&long).ok().unwrap_or_default();
        assert_eq!(capped.chars().count(), MAX_GROUP_TITLE_CHARS);

        for empty in ["", "   \n\t  ", "\x00\x07"] {
            let err = sanitize_group_title(empty);
            assert!(err.is_err(), "expected 400 for {empty:?}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }
    }

    #[test]
    fn sanitize_message_content_preserves_newlines_and_strips_other_controls() {
        let cleaned = sanitize_message_content("  Xin chào\r\nVec<String>\x00\x07\nDòng 2  ");
        assert_eq!(cleaned, "Xin chào\nVec<String>\nDòng 2");

        let long = "ệ".repeat(4_500);
        assert_eq!(
            sanitize_message_content(&long).chars().count(),
            MAX_CHAT_MESSAGE_CHARS
        );
    }

    #[test]
    fn make_message_preview_handles_text_and_shared_post_fallback() {
        assert_eq!(
            make_message_preview("  Chào\n  nhóm!  ", Some("Ignored")),
            "Chào nhóm!"
        );
        assert_eq!(
            make_message_preview("   ", Some("Rust Async Deep Dive")),
            "Đã chia sẻ bài viết: Rust Async Deep Dive"
        );
        let long = "x".repeat(200);
        let preview = make_message_preview(&long, None);
        assert_eq!(preview.chars().count(), MAX_PREVIEW_CHARS + 1);
        assert!(preview.ends_with('…'));
    }

    #[test]
    fn direct_conversation_view_resolves_peer_user_and_title_for_viewer() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let u_hieu = Uuid::from_u128(1);
        let u_minh = Uuid::from_u128(2);
        let members = vec![
            ChatParticipantJson {
                id: u_hieu,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: "https://example.com/hieu.png".to_string(),
                role: "member".to_string(),
                nickname: None,
                is_online: true,
                last_seen_at: Some("2026-12-16T16:48:00.000Z".to_string()),
                online_clients: vec!["web".to_string()],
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
        let conv = ChatConversationDoc {
            id: Uuid::from_u128(10),
            kind: "direct".to_string(),
            title: String::new(),
            avatar_url: String::new(),
            last_message_preview: "Xin chào".to_string(),
            last_message_sender_id: Some(u_minh),
            last_message_at: dt,
            created_at: dt,
            updated_at: dt,
        };

        let view_for_hieu = conv.to_view_json(u_hieu, &members, 2);
        assert_eq!(view_for_hieu.title, "Minh Nguyễn");
        assert_eq!(view_for_hieu.unread_count, 2);
        assert_eq!(view_for_hieu.member_count, 2);
        assert_eq!(
            view_for_hieu
                .peer_user
                .as_ref()
                .map(|p| p.avatar_url.as_str()),
            Some("")
        );

        let view_for_minh = conv.to_view_json(u_minh, &members, 0);
        assert_eq!(view_for_minh.title, "Hiếu Lương Minh");
        assert_eq!(
            view_for_minh
                .peer_user
                .as_ref()
                .map(|p| p.username.as_str()),
            Some("hieulm")
        );
    }

    #[test]
    fn message_view_json_omits_shared_post_when_none_and_sanitizes_urls_when_present() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let plain = ChatMessageDoc {
            id: Uuid::from_u128(100),
            conversation_id: Uuid::from_u128(10),
            sender_id: Uuid::from_u128(1),
            sender_username: "hieulm".to_string(),
            sender_full_name: "Hiếu Lương Minh".to_string(),
            sender_avatar_url: "//evil.com/a.png".to_string(),
            content: "Hello!".to_string(),
            shared_post_id: None,
            shared_post_slug: None,
            shared_post_title: None,
            shared_post_description: None,
            shared_post_image: None,
            shared_post_categories: Vec::new(),
            shared_post_author_username: None,
            shared_post_author_full_name: None,
            sticker_pack_id: None,
            sticker_id: None,
            created_at: dt,
        };
        let plain_val = serde_json::to_value(plain.to_view_json())
            .ok()
            .unwrap_or_default();
        assert!(plain_val.get("sharedPost").is_none());
        assert!(plain_val.get("sticker").is_none());
        assert_eq!(plain_val["sender"]["avatarUrl"], "");
        assert_eq!(plain_val["sender"]["fullName"], "Hiếu Lương Minh");

        let shared = ChatMessageDoc {
            shared_post_id: Some(Uuid::from_u128(200)),
            shared_post_slug: Some("rust-guide".to_string()),
            shared_post_title: Some("Rust Guide".to_string()),
            shared_post_description: Some("Deep dive".to_string()),
            shared_post_image: Some("data:image/svg+xml,<svg/>".to_string()),
            shared_post_categories: vec!["Rust".to_string()],
            shared_post_author_username: Some("hieulm".to_string()),
            shared_post_author_full_name: Some("Hiếu Lương Minh".to_string()),
            ..plain
        };
        let shared_val = serde_json::to_value(shared.to_view_json())
            .ok()
            .unwrap_or_default();
        assert_eq!(shared_val["sharedPost"]["slug"], "rust-guide");
        assert_eq!(shared_val["sharedPost"]["image"], "");
        assert_eq!(
            shared_val["sharedPost"]["authorFullName"],
            "Hiếu Lương Minh"
        );
        assert!(plain_val.get("attachments").is_none());
        assert!(plain_val.get("reactions").is_none());
    }

    #[test]
    fn message_view_json_hydrates_sticker_from_catalog_and_formats_preview() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let doc = ChatMessageDoc {
            id: Uuid::from_u128(101),
            conversation_id: Uuid::from_u128(10),
            sender_id: Uuid::from_u128(1),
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
            sticker_id: Some("coffee".to_string()),
            created_at: dt,
        };

        let val = serde_json::to_value(
            doc.to_view_json_with_sticker_base("https://s3.codeandcafe.com/cnc-blog"),
        )
        .expect("serialize sticker message");
        assert_eq!(val["content"], "");
        assert_eq!(val["sticker"]["packId"], "capybara");
        assert_eq!(val["sticker"]["id"], "coffee");
        assert_eq!(
            val["sticker"]["url"],
            "https://s3.codeandcafe.com/cnc-blog/stickers/capybara/coffee.webp"
        );
        assert_eq!(val["sticker"]["label"]["vi"], "Cà phê code");
        assert_eq!(val["sticker"]["label"]["en"], "Coffee & Code");
        assert_eq!(val["sticker"]["label"]["ja"], "コーヒータイム");
        assert_eq!(val["sticker"]["width"], 512);
        assert_eq!(val["sticker"]["height"], 512);

        let unknown = ChatMessageDoc {
            sticker_id: Some("does-not-exist".to_string()),
            ..doc
        };
        let unknown_val =
            serde_json::to_value(unknown.to_view_json()).expect("serialize unknown sticker");
        assert!(unknown_val.get("sticker").is_none());

        let preview = make_message_preview_with_sticker("", None, Some("Cà phê code"));
        assert_eq!(preview, "Nhãn dán: Cà phê code");
        assert!(!preview.contains('—') && !preview.contains('–'));
    }

    #[test]
    fn sanitize_attachment_filename_and_classify_kind_enforce_safety() {
        assert_eq!(sanitize_attachment_filename("../../etc/passwd"), "passwd");
        assert_eq!(
            sanitize_attachment_filename(r"C:\Users\alice\Báo cáo\final\report.pdf"),
            "report.pdf"
        );
        assert_eq!(
            sanitize_attachment_filename("bad\"\r\n\0name.png"),
            "badname.png"
        );
        assert_eq!(sanitize_attachment_filename(".env"), "env");
        assert_eq!(sanitize_attachment_filename("..."), "attachment");
        assert_eq!(sanitize_attachment_filename(""), "attachment");

        let long_name = format!("{}.pdf", "a".repeat(250));
        let bounded = sanitize_attachment_filename(&long_name);
        assert!(bounded.chars().count() <= MAX_ATTACHMENT_FILENAME_CHARS);
        assert!(bounded.ends_with(".pdf"));

        assert_eq!(classify_attachment_kind("image/jpeg"), "image");
        assert_eq!(
            classify_attachment_kind("IMAGE/PNG; charset=binary"),
            "image"
        );
        assert_eq!(classify_attachment_kind("image/avif"), "image");
        // SVG must NEVER be classified as image!
        assert_eq!(classify_attachment_kind("image/svg+xml"), "file");
        assert_eq!(classify_attachment_kind("video/mp4"), "video");
        assert_eq!(
            classify_attachment_kind("VIDEO/WEBM; codecs=\"vp9\""),
            "video"
        );
        assert_eq!(classify_attachment_kind("video/quicktime"), "video");
        assert_eq!(classify_attachment_kind("video/ogg"), "video");
        assert_eq!(classify_attachment_kind("video/x-m4v"), "video");
        // Non-browser-safe video containers stay "file" for download-only handling.
        assert_eq!(classify_attachment_kind("video/x-msvideo"), "file");
        assert_eq!(classify_attachment_kind("video/x-matroska"), "file");
        assert_eq!(classify_attachment_kind("audio/mpeg"), "audio");
        assert_eq!(classify_attachment_kind("audio/wav"), "audio");
        assert_eq!(classify_attachment_kind("application/pdf"), "file");
        assert_eq!(classify_attachment_kind("text/html"), "file");
    }

    #[test]
    fn validate_reaction_emoji_enforces_bounds_and_rejects_control_or_whitespace() {
        assert_eq!(
            validate_reaction_emoji("  👍  ").ok().as_deref(),
            Some("👍")
        );
        assert_eq!(validate_reaction_emoji("❤️").ok().as_deref(), Some("❤️"));
        // Family ZWJ sequence (7 scalars, 25 UTF-8 bytes) is valid.
        assert_eq!(validate_reaction_emoji("👨‍👩‍👧‍👦").ok().as_deref(), Some("👨‍👩‍👧‍👦"));

        for invalid in [
            "",
            "   ",
            "👍 ❤️",
            "👍\n",
            "👍\x00",
            "\x1b[31m",
            "12345678901234567",  // 17 scalars
            "👍👍👍👍👍👍👍👍👍", // 9 * 4 = 36 UTF-8 bytes
        ] {
            let err = validate_reaction_emoji(invalid);
            assert!(err.is_err(), "expected 400 for {invalid:?}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }
    }

    #[test]
    fn attachment_message_preview_uses_vietnamese_without_em_or_en_dashes() {
        let img = |name: &str| ChatAttachmentInsert {
            id: Uuid::new_v4(),
            storage_backend: "s3".to_string(),
            storage_bucket: "cnc-blog".to_string(),
            storage_key: "chat/1/2/a.png".to_string(),
            file_name: name.to_string(),
            mime_type: "image/png".to_string(),
            size_bytes: 128,
            kind: "image".to_string(),
        };
        let vid = |name: &str| ChatAttachmentInsert {
            kind: "video".to_string(),
            mime_type: "video/mp4".to_string(),
            ..img(name)
        };
        let pdf = |name: &str| ChatAttachmentInsert {
            kind: "file".to_string(),
            mime_type: "application/pdf".to_string(),
            ..img(name)
        };

        let cases = [
            (
                make_attachment_message_preview("", &[img("cover.png")]),
                "Đã gửi hình ảnh: cover.png",
            ),
            (
                make_attachment_message_preview("", &[img("a.png"), img("b.png")]),
                "Đã gửi 2 hình ảnh",
            ),
            (
                make_attachment_message_preview("", &[vid("demo.mp4")]),
                "Đã gửi một video",
            ),
            (
                make_attachment_message_preview("", &[vid("clip1.mp4"), vid("clip2.webm")]),
                "Đã gửi 2 video",
            ),
            (
                make_attachment_message_preview("Xem clip này nhé", &[vid("demo.mp4")]),
                "Xem clip này nhé",
            ),
            (
                make_attachment_message_preview("", &[pdf("spec.pdf")]),
                "Đã gửi tệp: spec.pdf",
            ),
            (
                make_attachment_message_preview("", &[img("a.png"), pdf("spec.pdf")]),
                "Đã gửi 2 tệp",
            ),
            (
                make_attachment_message_preview("Xem file này nhé", &[pdf("spec.pdf")]),
                "Xem file này nhé",
            ),
        ];

        for (actual, expected) in cases {
            assert_eq!(actual, expected);
            assert!(!actual.contains('—') && !actual.contains('–'));
        }
    }

    #[test]
    fn build_and_personalize_reaction_summaries_orders_by_earliest_timestamp_then_emoji() {
        let u1 = Uuid::from_u128(1);
        let u2 = Uuid::from_u128(2);
        let t1 = DateTime::from_timestamp(1_700_000_001, 0).unwrap_or(DateTime::UNIX_EPOCH);
        let t2 = DateTime::from_timestamp(1_700_000_002, 0).unwrap_or(DateTime::UNIX_EPOCH);

        let rows = vec![
            (u1, "🔥".to_string(), t2),
            (u2, "👍".to_string(), t1),
            (u1, "👍".to_string(), t2),
        ];
        let for_u1 = build_reaction_summaries(&rows, u1);
        assert_eq!(for_u1.len(), 2);
        assert_eq!(for_u1[0].emoji, "👍");
        assert_eq!(for_u1[0].count, 2);
        assert!(for_u1[0].reacted_by_me);
        assert_eq!(for_u1[1].emoji, "🔥");
        assert_eq!(for_u1[1].count, 1);
        assert!(for_u1[1].reacted_by_me);

        let for_u2 = personalize_reaction_summaries(&for_u1, u2);
        assert!(for_u2[0].reacted_by_me);
        assert!(!for_u2[1].reacted_by_me);
    }

    #[test]
    fn sanitize_member_nickname_trims_strips_controls_allows_clear_and_enforces_64_char_limit() {
        assert_eq!(sanitize_member_nickname(None).ok().as_deref(), Some(""));
        assert_eq!(sanitize_member_nickname(Some("")).ok().as_deref(), Some(""));
        assert_eq!(
            sanitize_member_nickname(Some("   \t\r\n\x00  "))
                .ok()
                .as_deref(),
            Some("")
        );
        assert_eq!(
            sanitize_member_nickname(Some("  Sếp\x00 Hiếu\x07\n  "))
                .ok()
                .as_deref(),
            Some("Sếp Hiếu")
        );

        let exact_64 = "ệ".repeat(MAX_MEMBER_NICKNAME_CHARS);
        assert_eq!(
            sanitize_member_nickname(Some(&format!("  {exact_64}  ")))
                .ok()
                .as_deref(),
            Some(exact_64.as_str())
        );

        let over_65 = "ệ".repeat(MAX_MEMBER_NICKNAME_CHARS + 1);
        let err = sanitize_member_nickname(Some(&over_65));
        assert!(err.is_err(), "expected 400 for 65-char nickname");
        if let Err(e) = err {
            assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
        }
    }

    #[test]
    fn group_conversation_and_message_dtos_serialize_avatar_url_and_member_nicknames() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let u_hieu = Uuid::from_u128(1);
        let u_minh = Uuid::from_u128(2);
        let members = vec![
            ChatParticipantJson {
                id: u_hieu,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: "https://s3.codeandcafe.com/cnc-blog/hieu.png".to_string(),
                role: "admin".to_string(),
                nickname: Some("Sếp Hiếu".to_string()),
                is_online: true,
                last_seen_at: Some("2026-12-16T16:48:00.000Z".to_string()),
                online_clients: vec!["mobile".to_string(), "web".to_string()],
            },
            ChatParticipantJson {
                id: u_minh,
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

        let group_with_avatar = ChatConversationDoc {
            id: Uuid::from_u128(99),
            kind: "group".to_string(),
            title: "Cộng đồng CNC Tech".to_string(),
            avatar_url:
                "https://s3.codeandcafe.com/cnc-blog/blog/images/chat-avatars/99/avatar.webp"
                    .to_string(),
            last_message_preview: "Chào nhóm".to_string(),
            last_message_sender_id: Some(u_hieu),
            last_message_at: dt,
            created_at: dt,
            updated_at: dt,
        };
        let group_json = serde_json::to_value(group_with_avatar.to_view_json(u_hieu, &members, 0))
            .expect("serialize group conversation");
        assert_eq!(
            group_json["avatarUrl"],
            "https://s3.codeandcafe.com/cnc-blog/blog/images/chat-avatars/99/avatar.webp"
        );
        assert_eq!(group_json["members"][0]["nickname"], "Sếp Hiếu");
        assert!(group_json["members"][1]["nickname"].is_null());

        // Empty or unsafe avatar_url serializes as JSON null.
        let group_cleared = ChatConversationDoc {
            avatar_url: String::new(),
            ..group_with_avatar.clone()
        };
        let cleared_json = serde_json::to_value(group_cleared.to_view_json(u_hieu, &members, 0))
            .expect("serialize cleared group");
        assert!(cleared_json["avatarUrl"].is_null());

        let group_unsafe = ChatConversationDoc {
            avatar_url: "javascript:alert(1)".to_string(),
            ..group_with_avatar
        };
        let unsafe_json = serde_json::to_value(group_unsafe.to_view_json(u_hieu, &members, 0))
            .expect("serialize unsafe avatar group");
        assert!(unsafe_json["avatarUrl"].is_null());

        // Message sender nickname hydrates cleanly when set and serializes null when absent.
        let msg = ChatMessageDoc {
            id: Uuid::from_u128(100),
            conversation_id: Uuid::from_u128(99),
            sender_id: u_hieu,
            sender_username: "hieulm".to_string(),
            sender_full_name: "Hiếu Lương Minh".to_string(),
            sender_avatar_url: "https://s3.codeandcafe.com/cnc-blog/hieu.png".to_string(),
            content: "Hello team!".to_string(),
            shared_post_id: None,
            shared_post_slug: None,
            shared_post_title: None,
            shared_post_description: None,
            shared_post_image: None,
            shared_post_categories: Vec::new(),
            shared_post_author_username: None,
            shared_post_author_full_name: None,
            sticker_pack_id: None,
            sticker_id: None,
            created_at: dt,
        };
        let msg_with_nick = serde_json::to_value(msg.to_view_json_full(
            Some("Sếp Hiếu".to_string()),
            Vec::new(),
            Vec::new(),
            DEFAULT_STICKER_BASE_URL,
        ))
        .expect("serialize message with nickname");
        assert_eq!(msg_with_nick["sender"]["nickname"], "Sếp Hiếu");

        let msg_no_nick = serde_json::to_value(msg.to_view_json_full(
            Some("   ".to_string()),
            Vec::new(),
            Vec::new(),
            DEFAULT_STICKER_BASE_URL,
        ))
        .expect("serialize message without nickname");
        assert!(msg_no_nick["sender"]["nickname"].is_null());
    }

    #[test]
    fn presence_fields_serialize_on_participants_peer_user_and_directory_dtos() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let u_hieu = Uuid::from_u128(1);
        let u_minh = Uuid::from_u128(2);
        let members = vec![
            ChatParticipantJson {
                id: u_hieu,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: String::new(),
                role: "member".to_string(),
                nickname: None,
                is_online: true,
                last_seen_at: Some("2026-12-16T16:48:00.000Z".to_string()),
                online_clients: vec!["mobile".to_string(), "web".to_string()],
            },
            ChatParticipantJson {
                id: u_minh,
                username: "minhnguyen".to_string(),
                full_name: "Minh Nguyễn".to_string(),
                avatar_url: String::new(),
                role: "member".to_string(),
                nickname: None,
                is_online: false,
                last_seen_at: Some("2026-12-16T15:00:00.000Z".to_string()),
                online_clients: Vec::new(),
            },
        ];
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

        let val = serde_json::to_value(conv.to_view_json(u_minh, &members, 0))
            .expect("serialize direct conversation with presence");
        assert_eq!(val["peerUser"]["isOnline"], true);
        assert_eq!(val["peerUser"]["lastSeenAt"], "2026-12-16T16:48:00.000Z");
        assert_eq!(
            val["peerUser"]["onlineClients"],
            serde_json::json!(["mobile", "web"])
        );
        assert_eq!(val["members"][0]["isOnline"], true);
        assert_eq!(
            val["members"][0]["onlineClients"],
            serde_json::json!(["mobile", "web"])
        );
        assert_eq!(val["members"][1]["isOnline"], false);
        assert_eq!(val["members"][1]["lastSeenAt"], "2026-12-16T15:00:00.000Z");
        assert_eq!(val["members"][1]["onlineClients"], serde_json::json!([]));
    }
}
