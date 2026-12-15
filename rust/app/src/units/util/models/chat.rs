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
use super::user::{UserDoc, sanitize_image_url};
use super::{format_js_iso, generate_uuid};

pub const MAX_CHAT_MESSAGE_CHARS: usize = 4_000;
pub const MAX_GROUP_TITLE_CHARS: usize = 80;
pub const MAX_GROUP_MEMBERS: usize = 50;
const MAX_PREVIEW_CHARS: usize = 140;

const CONVERSATION_SELECT_COLUMNS: &str = "id, kind, title, last_message_preview, \
    last_message_sender_id, last_message_at, created_at, updated_at";

const MESSAGE_SELECT_COLUMNS: &str = "id, conversation_id, sender_id, sender_username, \
    sender_full_name, sender_avatar_url, content, shared_post_id, shared_post_slug, \
    shared_post_title, shared_post_description, shared_post_image, shared_post_categories, \
    shared_post_author_username, shared_post_author_full_name, created_at";

/// Member entry inside a direct or group conversation.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatParticipantJson {
    pub id: Uuid,
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
    pub role: String,
}

/// Compact user profile for the chat directory, DM `peerUser`, and message `sender`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatUserDirectoryJson {
    pub id: Uuid,
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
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

/// JSON DTO for a single chat message returned by REST and SSE.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatMessageViewJson {
    pub id: Uuid,
    pub conversation_id: Uuid,
    pub sender: ChatUserDirectoryJson,
    pub content: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub shared_post: Option<SharedPostPreviewJson>,
    pub created_at: String,
}

/// Viewer-tailored JSON DTO for a direct or group chat conversation.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatConversationViewJson {
    pub id: Uuid,
    pub kind: String,
    pub title: String,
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

/// Build the canonical `"<min_uuid>:<max_uuid>"` uniqueness key for direct conversations.
pub fn direct_pair_key(a: Uuid, b: Uuid) -> String {
    if a <= b {
        format!("{a}:{b}")
    } else {
        format!("{b}:{a}")
    }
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

/// Build `last_message_preview`: truncated `content` if non-empty, otherwise `"Đã chia sẻ bài viết: <title>"`.
pub fn make_message_preview(content: &str, shared_post_title: Option<&str>) -> String {
    if !content.trim().is_empty() {
        truncate_preview(content)
    } else if let Some(title) = shared_post_title {
        truncate_preview(&format!("Đã chia sẻ bài viết: {}", title.trim()))
    } else {
        String::new()
    }
}

impl ChatConversationDoc {
    /// Decode a PostgreSQL `chat_conversations` row without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get("id").unwrap_or_else(|_| Uuid::nil()),
            kind: row.try_get("kind").unwrap_or_default(),
            title: row.try_get("title").unwrap_or_default(),
            last_message_preview: row.try_get("last_message_preview").unwrap_or_default(),
            last_message_sender_id: row.try_get("last_message_sender_id").ok().flatten(),
            last_message_at: row
                .try_get("last_message_at")
                .unwrap_or(DateTime::UNIX_EPOCH),
            created_at: row.try_get("created_at").unwrap_or(DateTime::UNIX_EPOCH),
            updated_at: row.try_get("updated_at").unwrap_or(DateTime::UNIX_EPOCH),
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

        ChatConversationViewJson {
            id: self.id,
            kind: self.kind.clone(),
            title,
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
                "SELECT cm.conversation_id, cm.user_id, cm.role, \
                        u.username, u.full_name, u.avatar_image_url \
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
            let username: String = row.try_get("username").unwrap_or_default();
            let raw_full_name: String = row.try_get("full_name").unwrap_or_default();
            let full_name = if raw_full_name.trim().is_empty() {
                username.clone()
            } else {
                raw_full_name
            };
            let raw_avatar: Option<String> = row.try_get("avatar_image_url").ok().flatten();
            grouped
                .entry(conv_id)
                .or_default()
                .push(ChatParticipantJson {
                    id: user_id,
                    username,
                    full_name,
                    avatar_url: sanitize_image_url(raw_avatar.as_deref().unwrap_or("")),
                    role,
                });
        }
        Ok(grouped)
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

    /// List up to `limit` conversations for `user_id` sorted newest-activity-first using an existing client.
    pub async fn list_for_user_client(
        client: &impl GenericClient,
        user_id: Uuid,
        limit: i64,
    ) -> Result<Vec<(Self, u64)>, AppError> {
        let clamped_limit = limit.clamp(1, 100);
        let rows = client
            .query(
                "SELECT c.id, c.kind, c.title, c.last_message_preview, c.last_message_sender_id, \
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
            created_at: row.try_get("created_at").unwrap_or(DateTime::UNIX_EPOCH),
        }
    }

    /// Build the REST / SSE JSON DTO for this chat message.
    pub fn to_view_json(&self) -> ChatMessageViewJson {
        let sender_full_name = if self.sender_full_name.trim().is_empty() {
            self.sender_username.clone()
        } else {
            self.sender_full_name.clone()
        };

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

        ChatMessageViewJson {
            id: self.id,
            conversation_id: self.conversation_id,
            sender: ChatUserDirectoryJson {
                id: self.sender_id,
                username: self.sender_username.clone(),
                full_name: sender_full_name,
                avatar_url: sanitize_image_url(&self.sender_avatar_url),
            },
            content: self.content.clone(),
            shared_post,
            created_at: format_js_iso(self.created_at),
        }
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
    /// sender's `last_read_at` atomically inside a single transaction on an existing checked-out client.
    pub async fn insert_and_touch_conversation_client(
        client: &mut Object,
        conversation_id: Uuid,
        sender: &ChatUserDirectoryJson,
        content: &str,
        shared_post: Option<&SharedPostInsert>,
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

        let tx = client.transaction().await?;

        // Lock the conversation row so concurrent sends serialize `MAX(created_at)` and `last_message_*`.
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
                    &shared_post_id,
                    &shared_post_slug,
                    &shared_post_title,
                    &shared_post_description,
                    &shared_post_image,
                    &shared_post_categories,
                    &shared_post_author_username,
                    &shared_post_author_full_name,
                ],
            )
            .await?;

        let doc = Self::from_row(&row);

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
        Ok((doc, updated_conv))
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
        let mut client = pool.get().await?;
        let (doc, _) = Self::insert_and_touch_conversation_client(
            &mut client,
            conversation_id,
            sender,
            content,
            shared_post,
            preview,
        )
        .await?;
        Ok(doc)
    }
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
            },
            ChatParticipantJson {
                id: u_minh,
                username: "minhnguyen".to_string(),
                full_name: "Minh Nguyễn".to_string(),
                avatar_url: "javascript:alert(1)".to_string(),
                role: "member".to_string(),
            },
        ];
        let conv = ChatConversationDoc {
            id: Uuid::from_u128(10),
            kind: "direct".to_string(),
            title: String::new(),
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
            created_at: dt,
        };
        let plain_val = serde_json::to_value(plain.to_view_json())
            .ok()
            .unwrap_or_default();
        assert!(plain_val.get("sharedPost").is_none());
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
    }
}
