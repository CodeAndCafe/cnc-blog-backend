//! PostgreSQL `comments` table model, plain-text XSS sanitization, `@mention` extraction,
//! 2-level Facebook-style thread builder, and parameterized SQL repository helpers.

use std::collections::{HashMap, HashSet};

use axum::http::StatusCode;
use chrono::{DateTime, Utc};
use serde::Serialize;
use tokio_postgres::Row;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::AppError;
use super::cv::sanitize_url;
use super::format_js_iso;

pub const MAX_COMMENT_CHARS: usize = 4_000;
const MAX_MENTION_LEN: usize = 40;
const MAX_MENTIONS: usize = 20;

const COMMENT_SELECT_COLUMNS: &str = "id, post_id, post_slug, user_id, author_username, \
    author_full_name, author_avatar_url, parent_id, reply_to_comment_id, reply_to_user_id, \
    reply_to_username, reply_to_full_name, mentioned_usernames, content, like_user_ids, \
    deleted, created_at, updated_at";

/// Persistent row inside the PostgreSQL `comments` table.
#[derive(Debug, Clone)]
pub struct CommentDoc {
    pub id: Uuid,
    pub post_id: Uuid,
    pub post_slug: String,
    pub user_id: Uuid,
    pub author_username: String,
    pub author_full_name: String,
    pub author_avatar_url: String,
    pub parent_id: Option<Uuid>,
    pub reply_to_comment_id: Option<Uuid>,
    pub reply_to_user_id: Option<Uuid>,
    pub reply_to_username: Option<String>,
    pub reply_to_full_name: Option<String>,
    pub mentioned_usernames: Vec<String>,
    pub content: String,
    pub like_user_ids: Vec<Uuid>,
    pub deleted: bool,
    pub created_at: DateTime<Utc>,
    pub updated_at: DateTime<Utc>,
}

/// Comment author summary exposed in REST and SSE JSON responses.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CommentAuthorView {
    pub id: Uuid,
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
}

/// Target user summary for threaded replies (`replyToUser`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ReplyToUserView {
    pub id: Uuid,
    pub username: String,
    pub full_name: String,
}

/// Viewer-aware JSON DTO for a comment or threaded reply (`ICommentItem`).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CommentViewJson {
    pub id: Uuid,
    pub post_id: Uuid,
    pub post_slug: String,
    pub parent_id: Option<Uuid>,
    pub reply_to_comment_id: Option<Uuid>,
    pub reply_to_user: Option<ReplyToUserView>,
    pub author: CommentAuthorView,
    pub content: String,
    pub mentioned_usernames: Vec<String>,
    pub like_count: usize,
    pub has_liked: bool,
    pub is_owner: bool,
    pub created_at: String,
    pub updated_at: String,
    pub replies: Vec<CommentViewJson>,
}

/// Plain-text XSS-safe sanitizer for comment bodies:
/// - normalizes `\r\n` / `\r` to `\n`,
/// - strips `<`, `>`, and all control chars except `\n`,
/// - trims and caps at `MAX_COMMENT_CHARS` (4,000 Unicode chars),
/// - rejects empty strings with `400 Bad Request`.
pub fn sanitize_comment_content(raw: &str) -> Result<String, AppError> {
    let normalized = raw.replace("\r\n", "\n").replace('\r', "\n");
    let stripped: String = normalized
        .chars()
        .filter(|&ch| ch != '<' && ch != '>' && (!ch.is_control() || ch == '\n'))
        .collect();
    let trimmed = stripped.trim();
    let bounded: String = trimmed.chars().take(MAX_COMMENT_CHARS).collect();
    let final_content = bounded.trim().to_string();
    if final_content.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Comment content cannot be empty".to_string(),
        ));
    }
    Ok(final_content)
}

#[inline]
fn is_mention_char(ch: char) -> bool {
    ch.is_ascii_alphanumeric() || matches!(ch, '_' | '.' | '-')
}

/// Extract unique `@([A-Za-z0-9_.-]{1,40})` mentions with case-insensitive deduplication (max 20).
/// Ignores email addresses like `alice@example.com` where `@` is preceded by an identifier character.
pub fn extract_mentioned_usernames(content: &str) -> Vec<String> {
    let mut mentions = Vec::new();
    let mut seen_lower: HashSet<String> = HashSet::new();
    let chars: Vec<char> = content.chars().collect();
    let mut idx = 0;

    while idx < chars.len() {
        if chars[idx] == '@' {
            let valid_boundary =
                idx == 0 || (!chars[idx - 1].is_ascii_alphanumeric() && chars[idx - 1] != '_');
            if valid_boundary {
                let start = idx + 1;
                let mut end = start;
                while end < chars.len()
                    && (end - start) < MAX_MENTION_LEN
                    && is_mention_char(chars[end])
                {
                    end += 1;
                }
                if end > start {
                    let raw_handle: String = chars[start..end].iter().collect();
                    let cleaned = raw_handle.trim_end_matches('.');
                    if !cleaned.is_empty() {
                        let lower = cleaned.to_ascii_lowercase();
                        if seen_lower.insert(lower) {
                            mentions.push(cleaned.to_string());
                            if mentions.len() >= MAX_MENTIONS {
                                break;
                            }
                        }
                    }
                    idx = end;
                    continue;
                }
            }
        }
        idx += 1;
    }

    mentions
}

/// Group flat active comments into a deterministic 2-level chronological tree (`created_at ASC, id ASC`).
pub fn build_comment_tree(docs: &[CommentDoc], viewer_id: Option<Uuid>) -> Vec<CommentViewJson> {
    let mut sorted: Vec<&CommentDoc> = docs.iter().filter(|d| !d.deleted).collect();
    sorted.sort_by(|a, b| {
        a.created_at
            .cmp(&b.created_at)
            .then_with(|| a.id.cmp(&b.id))
    });

    let mut roots: Vec<&CommentDoc> = Vec::new();
    let mut replies_by_parent: HashMap<Uuid, Vec<CommentViewJson>> = HashMap::new();

    for doc in sorted {
        match doc.parent_id {
            None => roots.push(doc),
            Some(parent_id) => {
                replies_by_parent
                    .entry(parent_id)
                    .or_default()
                    .push(doc.to_view_json(viewer_id, Vec::new()));
            }
        }
    }

    roots
        .into_iter()
        .map(|root| {
            let replies = replies_by_parent.remove(&root.id).unwrap_or_default();
            root.to_view_json(viewer_id, replies)
        })
        .collect()
}

impl CommentDoc {
    /// Decode a PostgreSQL `comments` row into `CommentDoc` without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get("id").unwrap_or_else(|_| Uuid::nil()),
            post_id: row.try_get("post_id").unwrap_or_else(|_| Uuid::nil()),
            post_slug: row.try_get("post_slug").unwrap_or_default(),
            user_id: row.try_get("user_id").unwrap_or_else(|_| Uuid::nil()),
            author_username: row.try_get("author_username").unwrap_or_default(),
            author_full_name: row.try_get("author_full_name").unwrap_or_default(),
            author_avatar_url: row.try_get("author_avatar_url").unwrap_or_default(),
            parent_id: row.try_get("parent_id").ok().flatten(),
            reply_to_comment_id: row.try_get("reply_to_comment_id").ok().flatten(),
            reply_to_user_id: row.try_get("reply_to_user_id").ok().flatten(),
            reply_to_username: row.try_get("reply_to_username").ok().flatten(),
            reply_to_full_name: row.try_get("reply_to_full_name").ok().flatten(),
            mentioned_usernames: row.try_get("mentioned_usernames").unwrap_or_default(),
            content: row.try_get("content").unwrap_or_default(),
            like_user_ids: row.try_get("like_user_ids").unwrap_or_default(),
            deleted: row.try_get("deleted").unwrap_or(false),
            created_at: row.try_get("created_at").unwrap_or(DateTime::UNIX_EPOCH),
            updated_at: row.try_get("updated_at").unwrap_or(DateTime::UNIX_EPOCH),
        }
    }

    /// Build a viewer-aware JSON DTO for REST or SSE delivery.
    pub fn to_view_json(
        &self,
        viewer_id: Option<Uuid>,
        replies: Vec<CommentViewJson>,
    ) -> CommentViewJson {
        let display_name = if self.author_full_name.trim().is_empty() {
            self.author_username.clone()
        } else {
            self.author_full_name.clone()
        };

        let reply_to_user = match (self.reply_to_user_id, self.reply_to_username.as_deref()) {
            (Some(uid), Some(uname)) if !uname.trim().is_empty() => {
                let target_full_name = self
                    .reply_to_full_name
                    .as_deref()
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .unwrap_or(uname)
                    .to_string();
                Some(ReplyToUserView {
                    id: uid,
                    username: uname.to_string(),
                    full_name: target_full_name,
                })
            }
            _ => None,
        };

        let has_liked = viewer_id.is_some_and(|vid| self.like_user_ids.contains(&vid));
        let is_owner = viewer_id == Some(self.user_id);

        CommentViewJson {
            id: self.id,
            post_id: self.post_id,
            post_slug: self.post_slug.clone(),
            parent_id: self.parent_id,
            reply_to_comment_id: self.reply_to_comment_id,
            reply_to_user,
            author: CommentAuthorView {
                id: self.user_id,
                username: self.author_username.clone(),
                full_name: display_name,
                avatar_url: sanitize_url(&self.author_avatar_url),
            },
            content: self.content.clone(),
            mentioned_usernames: self.mentioned_usernames.clone(),
            like_count: self.like_user_ids.len(),
            has_liked,
            is_owner,
            created_at: format_js_iso(self.created_at),
            updated_at: format_js_iso(self.updated_at),
            replies,
        }
    }

    /// Fetch all active comments for `post_id` ordered chronologically (`created_at ASC, id ASC`).
    pub async fn list_active_by_post(pool: &PgPool, post_id: Uuid) -> Result<Vec<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {COMMENT_SELECT_COLUMNS} FROM comments \
             WHERE post_id = $1 AND deleted = FALSE \
             ORDER BY created_at ASC, id ASC"
        );
        let rows = client.query(&sql, &[&post_id]).await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// Find an active (non-deleted) comment by UUID `id`.
    pub async fn find_active_by_id(pool: &PgPool, id: Uuid) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {COMMENT_SELECT_COLUMNS} FROM comments \
             WHERE id = $1 AND deleted = FALSE \
             LIMIT 1"
        );
        let row = client.query_opt(&sql, &[&id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Insert a new comment into PostgreSQL `comments`.
    pub async fn insert(&self, pool: &PgPool) -> Result<(), AppError> {
        let client = pool.get().await?;
        client
            .execute(
                "INSERT INTO comments ( \
                    id, post_id, post_slug, user_id, author_username, author_full_name, \
                    author_avatar_url, parent_id, reply_to_comment_id, reply_to_user_id, \
                    reply_to_username, reply_to_full_name, mentioned_usernames, content, \
                    like_user_ids, deleted, created_at, updated_at \
                 ) VALUES ( \
                    $1, $2, $3, $4, $5, $6, \
                    $7, $8, $9, $10, \
                    $11, $12, $13, $14, \
                    $15, $16, $17, $18 \
                 )",
                &[
                    &self.id,
                    &self.post_id,
                    &self.post_slug,
                    &self.user_id,
                    &self.author_username,
                    &self.author_full_name,
                    &self.author_avatar_url,
                    &self.parent_id,
                    &self.reply_to_comment_id,
                    &self.reply_to_user_id,
                    &self.reply_to_username,
                    &self.reply_to_full_name,
                    &self.mentioned_usernames,
                    &self.content,
                    &self.like_user_ids,
                    &self.deleted,
                    &self.created_at,
                    &self.updated_at,
                ],
            )
            .await?;
        Ok(())
    }

    /// Update an active comment's content and mentioned usernames, returning the updated record.
    pub async fn update_content(
        pool: &PgPool,
        id: Uuid,
        content: &str,
        mentioned_usernames: &[String],
    ) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "UPDATE comments SET \
                content = $2, mentioned_usernames = $3, updated_at = NOW() \
             WHERE id = $1 AND deleted = FALSE \
             RETURNING {COMMENT_SELECT_COLUMNS}"
        );
        let row = client
            .query_opt(&sql, &[&id, &content, &mentioned_usernames])
            .await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Soft-delete a comment and all its direct replies, returning every deleted UUID.
    pub async fn soft_delete_with_children(pool: &PgPool, id: Uuid) -> Result<Vec<Uuid>, AppError> {
        let client = pool.get().await?;
        let rows = client
            .query(
                "UPDATE comments SET deleted = TRUE, updated_at = NOW() \
                 WHERE (id = $1 OR parent_id = $1) AND deleted = FALSE \
                 RETURNING id",
                &[&id],
            )
            .await?;
        let mut deleted_ids = Vec::with_capacity(rows.len());
        for row in rows {
            if let Ok(cid) = row.try_get::<_, Uuid>(0) {
                deleted_ids.push(cid);
            }
        }
        Ok(deleted_ids)
    }

    /// Atomically toggle `user_id` inside `like_user_ids` and return `(like_count, has_liked)`.
    pub async fn toggle_like(
        pool: &PgPool,
        id: Uuid,
        user_id: Uuid,
    ) -> Result<Option<(usize, bool)>, AppError> {
        let client = pool.get().await?;
        let row = client
            .query_opt(
                "UPDATE comments SET \
                    like_user_ids = CASE \
                        WHEN $2 = ANY(like_user_ids) THEN array_remove(like_user_ids, $2) \
                        ELSE array_append(like_user_ids, $2) \
                    END \
                 WHERE id = $1 AND deleted = FALSE \
                 RETURNING like_user_ids",
                &[&id, &user_id],
            )
            .await?;
        let Some(row) = row else {
            return Ok(None);
        };
        let ids: Vec<Uuid> = row.try_get(0).unwrap_or_default();
        let has_liked = ids.contains(&user_id);
        Ok(Some((ids.len(), has_liked)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::response::IntoResponse;

    fn make_comment(
        id: Uuid,
        post_id: Uuid,
        user_id: Uuid,
        parent_id: Option<Uuid>,
        reply_to_comment_id: Option<Uuid>,
        reply_to_user: Option<(Uuid, &str, &str)>,
        ts_millis: i64,
    ) -> CommentDoc {
        let dt = DateTime::from_timestamp_millis(ts_millis).unwrap_or(DateTime::UNIX_EPOCH);
        CommentDoc {
            id,
            post_id,
            post_slug: "rust-realtime-guide".to_string(),
            user_id,
            author_username: "hieulm".to_string(),
            author_full_name: "Hiếu Lương Minh".to_string(),
            author_avatar_url: "https://example.com/hieulm.png".to_string(),
            parent_id,
            reply_to_comment_id,
            reply_to_user_id: reply_to_user.map(|(u, _, _)| u),
            reply_to_username: reply_to_user.map(|(_, n, _)| n.to_string()),
            reply_to_full_name: reply_to_user.map(|(_, _, f)| f.to_string()),
            mentioned_usernames: Vec::new(),
            content: "Hello comment".to_string(),
            like_user_ids: Vec::new(),
            deleted: false,
            created_at: dt,
            updated_at: dt,
        }
    }

    #[test]
    fn sanitize_comment_content_strips_html_angles_and_control_chars_while_keeping_newlines() {
        let cleaned = sanitize_comment_content(
            "  <script>alert(1)</script>\r\nXin chào @hieulm!\x00\x07\nDòng 2  ",
        );
        assert!(cleaned.is_ok());
        if let Ok(text) = cleaned {
            assert!(!text.contains('<'));
            assert!(!text.contains('>'));
            assert!(!text.contains('\0'));
            assert!(!text.contains('\x07'));
            assert!(text.contains("\nXin chào @hieulm!\nDòng 2"));
        }

        // Empty or angle-bracket-only input must fail with 400 Bad Request.
        for bad in ["", "   \n\t  ", "<<<>>>", "\x00\x01\x02"] {
            let res = sanitize_comment_content(bad);
            assert!(res.is_err(), "expected 400 for {bad:?}");
            if let Err(err) = res {
                assert_eq!(err.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }

        // Long strings are safely capped at 4,000 Unicode chars.
        let long = "ệ".repeat(4_500);
        let capped = sanitize_comment_content(&long).ok().unwrap_or_default();
        assert_eq!(capped.chars().count(), MAX_COMMENT_CHARS);
    }

    #[test]
    fn extract_mentioned_usernames_handles_dedup_boundaries_and_limit() {
        let found = extract_mentioned_usernames(
            "Chào @hieulm, cảm ơn @HieuLM và @alice.dev-1! Liên hệ test@example.com hoặc (@bob_99).",
        );
        assert_eq!(
            found,
            vec![
                "hieulm".to_string(),
                "alice.dev-1".to_string(),
                "bob_99".to_string()
            ]
        );

        assert!(extract_mentioned_usernames("No mentions here @ or @.").is_empty());

        let many = (1..=30)
            .map(|i| format!("@user{i}"))
            .collect::<Vec<_>>()
            .join(" ");
        let limited = extract_mentioned_usernames(&many);
        assert_eq!(limited.len(), MAX_MENTIONS);
        assert_eq!(limited.first().map(String::as_str), Some("user1"));
        assert_eq!(limited.last().map(String::as_str), Some("user20"));
    }

    #[test]
    fn build_comment_tree_groups_two_level_replies_chronologically() {
        let post_id = Uuid::from_u128(10);
        let u1 = Uuid::from_u128(101);
        let u2 = Uuid::from_u128(102);

        let root_a = Uuid::from_u128(1001);
        let root_b = Uuid::from_u128(1002);
        let reply_1 = Uuid::from_u128(2001);
        let reply_2 = Uuid::from_u128(2002);

        // Provide out-of-order docs to verify chronological sorting.
        let mut r2 = make_comment(
            reply_2,
            post_id,
            u1,
            Some(root_a),
            Some(reply_1),
            Some((u2, "alice", "Alice Nguyen")),
            4_000,
        );
        r2.like_user_ids = vec![u2];

        let r1 = make_comment(
            reply_1,
            post_id,
            u2,
            Some(root_a),
            Some(root_a),
            Some((u1, "hieulm", "Hiếu Lương Minh")),
            3_000,
        );
        let b = make_comment(root_b, post_id, u2, None, None, None, 2_000);
        let a = make_comment(root_a, post_id, u1, None, None, None, 1_000);

        let tree = build_comment_tree(&[r2, b, r1, a], Some(u2));
        assert_eq!(tree.len(), 2);
        assert_eq!(tree[0].id, root_a);
        assert!(!tree[0].is_owner);
        assert_eq!(tree[0].replies.len(), 2);
        assert_eq!(tree[0].replies[0].id, reply_1);
        assert!(tree[0].replies[0].is_owner);
        assert_eq!(
            tree[0].replies[0]
                .reply_to_user
                .as_ref()
                .map(|u| u.username.as_str()),
            Some("hieulm")
        );
        assert_eq!(tree[0].replies[1].id, reply_2);
        assert!(tree[0].replies[1].has_liked);
        assert_eq!(tree[0].replies[1].like_count, 1);
        assert_eq!(tree[0].replies[1].reply_to_comment_id, Some(reply_1));
        assert_eq!(tree[1].id, root_b);
        assert!(tree[1].replies.is_empty());
    }
}
