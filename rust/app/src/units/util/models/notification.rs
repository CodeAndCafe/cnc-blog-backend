//! PostgreSQL `notifications` table model, preview formatting, and parameterized query helpers.

use chrono::{DateTime, Utc};
use serde::Serialize;
use tokio_postgres::Row;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::AppError;
use super::cv::sanitize_url;
use super::format_js_iso;

const MAX_PREVIEW_CHARS: usize = 140;

const NOTIFICATION_SELECT_COLUMNS: &str = "id, recipient_user_id, actor_user_id, actor_username, \
    actor_full_name, actor_avatar_url, kind, post_id, post_slug, post_title, comment_id, \
    preview, is_read, created_at";

/// Persistent row inside the PostgreSQL `notifications` table.
#[derive(Debug, Clone)]
pub struct NotificationDoc {
    pub id: Uuid,
    pub recipient_user_id: Uuid,
    pub actor_user_id: Uuid,
    pub actor_username: String,
    pub actor_full_name: String,
    pub actor_avatar_url: String,
    pub kind: String,
    pub post_id: Uuid,
    pub post_slug: String,
    pub post_title: String,
    pub comment_id: Uuid,
    pub preview: String,
    pub is_read: bool,
    pub created_at: DateTime<Utc>,
}

/// Actor metadata rendered inside notification cards and toasts.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct NotificationActorView {
    pub id: Uuid,
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
}

/// JSON DTO for a single notification (`INotificationItem`).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct NotificationViewJson {
    pub id: Uuid,
    pub kind: String,
    pub actor: NotificationActorView,
    pub post_id: Uuid,
    pub post_slug: String,
    pub post_title: String,
    pub comment_id: Uuid,
    pub preview: String,
    pub is_read: bool,
    pub created_at: String,
}

/// Collapse whitespace and truncate a comment excerpt to at most 140 characters for notifications.
pub fn make_notification_preview(content: &str) -> String {
    let collapsed = content.split_whitespace().collect::<Vec<_>>().join(" ");
    let mut chars = collapsed.chars();
    let head: String = chars.by_ref().take(MAX_PREVIEW_CHARS).collect();
    if chars.next().is_some() {
        format!("{head}…")
    } else {
        head
    }
}

impl NotificationDoc {
    /// Decode a PostgreSQL `notifications` row into `NotificationDoc` without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get("id").unwrap_or_else(|_| Uuid::nil()),
            recipient_user_id: row
                .try_get("recipient_user_id")
                .unwrap_or_else(|_| Uuid::nil()),
            actor_user_id: row.try_get("actor_user_id").unwrap_or_else(|_| Uuid::nil()),
            actor_username: row.try_get("actor_username").unwrap_or_default(),
            actor_full_name: row.try_get("actor_full_name").unwrap_or_default(),
            actor_avatar_url: row.try_get("actor_avatar_url").unwrap_or_default(),
            kind: row.try_get("kind").unwrap_or_default(),
            post_id: row.try_get("post_id").unwrap_or_else(|_| Uuid::nil()),
            post_slug: row.try_get("post_slug").unwrap_or_default(),
            post_title: row.try_get("post_title").unwrap_or_default(),
            comment_id: row.try_get("comment_id").unwrap_or_else(|_| Uuid::nil()),
            preview: row.try_get("preview").unwrap_or_default(),
            is_read: row.try_get("is_read").unwrap_or(false),
            created_at: row.try_get("created_at").unwrap_or(DateTime::UNIX_EPOCH),
        }
    }

    /// Build the REST / SSE JSON DTO for this notification.
    pub fn to_view_json(&self) -> NotificationViewJson {
        let display_name = if self.actor_full_name.trim().is_empty() {
            self.actor_username.clone()
        } else {
            self.actor_full_name.clone()
        };

        NotificationViewJson {
            id: self.id,
            kind: self.kind.clone(),
            actor: NotificationActorView {
                id: self.actor_user_id,
                username: self.actor_username.clone(),
                full_name: display_name,
                avatar_url: sanitize_url(&self.actor_avatar_url),
            },
            post_id: self.post_id,
            post_slug: self.post_slug.clone(),
            post_title: self.post_title.clone(),
            comment_id: self.comment_id,
            preview: self.preview.clone(),
            is_read: self.is_read,
            created_at: format_js_iso(self.created_at),
        }
    }

    /// Insert a new notification record into PostgreSQL `notifications`.
    pub async fn insert(&self, pool: &PgPool) -> Result<(), AppError> {
        let client = pool.get().await?;
        client
            .execute(
                "INSERT INTO notifications ( \
                    id, recipient_user_id, actor_user_id, actor_username, actor_full_name, \
                    actor_avatar_url, kind, post_id, post_slug, post_title, comment_id, \
                    preview, is_read, created_at \
                 ) VALUES ( \
                    $1, $2, $3, $4, $5, \
                    $6, $7, $8, $9, $10, $11, \
                    $12, $13, $14 \
                 )",
                &[
                    &self.id,
                    &self.recipient_user_id,
                    &self.actor_user_id,
                    &self.actor_username,
                    &self.actor_full_name,
                    &self.actor_avatar_url,
                    &self.kind,
                    &self.post_id,
                    &self.post_slug,
                    &self.post_title,
                    &self.comment_id,
                    &self.preview,
                    &self.is_read,
                    &self.created_at,
                ],
            )
            .await?;
        Ok(())
    }

    /// List up to `limit` newest notifications for `user_id` (`created_at DESC, id DESC`).
    pub async fn list_for_recipient(
        pool: &PgPool,
        user_id: Uuid,
        limit: i64,
    ) -> Result<Vec<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {NOTIFICATION_SELECT_COLUMNS} FROM notifications \
             WHERE recipient_user_id = $1 \
             ORDER BY created_at DESC, id DESC \
             LIMIT $2"
        );
        let rows = client.query(&sql, &[&user_id, &limit]).await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// Count unread notifications for `user_id`.
    pub async fn count_unread(pool: &PgPool, user_id: Uuid) -> Result<u64, AppError> {
        let client = pool.get().await?;
        let row = client
            .query_one(
                "SELECT COUNT(*) FROM notifications \
                 WHERE recipient_user_id = $1 AND is_read = FALSE",
                &[&user_id],
            )
            .await?;
        let count: i64 = row.try_get(0).unwrap_or(0);
        Ok(u64::try_from(count).unwrap_or(0))
    }

    /// Check whether an unread `comment_like` notification already exists for `(recipient, actor, comment_id)`.
    pub async fn has_unread_like_notification(
        pool: &PgPool,
        recipient: Uuid,
        actor: Uuid,
        comment_id: Uuid,
    ) -> Result<bool, AppError> {
        let client = pool.get().await?;
        let row = client
            .query_one(
                "SELECT EXISTS ( \
                    SELECT 1 FROM notifications \
                    WHERE recipient_user_id = $1 \
                      AND actor_user_id = $2 \
                      AND comment_id = $3 \
                      AND kind = 'comment_like' \
                      AND is_read = FALSE \
                 )",
                &[&recipient, &actor, &comment_id],
            )
            .await?;
        Ok(row.try_get(0).unwrap_or(false))
    }

    /// Mark a single notification as read (idempotent if already read). Returns `true` if owned & found.
    pub async fn mark_read(pool: &PgPool, id: Uuid, user_id: Uuid) -> Result<bool, AppError> {
        let client = pool.get().await?;
        let row = client
            .query_opt(
                "UPDATE notifications SET is_read = TRUE \
                 WHERE id = $1 AND recipient_user_id = $2 \
                 RETURNING id",
                &[&id, &user_id],
            )
            .await?;
        Ok(row.is_some())
    }

    /// Mark all unread notifications for `user_id` as read and return the updated row count.
    pub async fn mark_all_read(pool: &PgPool, user_id: Uuid) -> Result<u64, AppError> {
        let client = pool.get().await?;
        let affected = client
            .execute(
                "UPDATE notifications SET is_read = TRUE \
                 WHERE recipient_user_id = $1 AND is_read = FALSE",
                &[&user_id],
            )
            .await?;
        Ok(affected)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn make_notification_preview_collapses_whitespace_and_truncates() {
        assert_eq!(
            make_notification_preview("  Chào   @hieulm\n\nBài viết rất hay!  "),
            "Chào @hieulm Bài viết rất hay!"
        );
        let long = "a".repeat(200);
        let preview = make_notification_preview(&long);
        assert_eq!(preview.chars().count(), MAX_PREVIEW_CHARS + 1);
        assert!(preview.ends_with('…'));
    }

    #[test]
    fn notification_view_json_emits_expected_camel_case_shape() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let doc = NotificationDoc {
            id: Uuid::from_u128(1),
            recipient_user_id: Uuid::from_u128(2),
            actor_user_id: Uuid::from_u128(3),
            actor_username: "hieulm".to_string(),
            actor_full_name: "Hiếu Lương Minh".to_string(),
            actor_avatar_url: "javascript:alert(1)".to_string(),
            kind: "reply".to_string(),
            post_id: Uuid::from_u128(4),
            post_slug: "rust-sse".to_string(),
            post_title: "Rust SSE".to_string(),
            comment_id: Uuid::from_u128(5),
            preview: "@alice thanks!".to_string(),
            is_read: false,
            created_at: dt,
        };
        let view = doc.to_view_json();
        assert_eq!(view.actor.full_name, "Hiếu Lương Minh");
        assert_eq!(view.actor.avatar_url, "");
        let json = serde_json::to_value(&view).ok().unwrap_or_default();
        assert_eq!(json["postSlug"], "rust-sse");
        assert_eq!(json["postTitle"], "Rust SSE");
        assert_eq!(json["isRead"], false);
        assert_eq!(json["createdAt"], "2025-12-02T16:59:26.000Z");
    }
}
