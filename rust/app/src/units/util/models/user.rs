//! PostgreSQL `users` table model and parameterized query helpers.

use std::collections::HashMap;

use chrono::{DateTime, Utc};
use deadpool_postgres::GenericClient;
use serde::{Deserialize, Serialize};
use tokio_postgres::Row;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::AppError;

const USER_SELECT_COLUMNS: &str = "id, username, email, password, full_name, date_of_birth, \
    avatar_image_url, auth_provider, auth_provider_id, is_sso_user, last_seen_at, created_at, updated_at, version";

const MAX_IMAGE_URL_CHARS: usize = 2_048;

/// Sanitize avatar and shared-post image URLs by allowing ONLY `https://`, `http://`, or
/// single leading `/` relative paths (rejecting `//`, `/\`, `mailto:`, `tel:`, `javascript:`, `data:`).
pub fn sanitize_image_url(raw: &str) -> String {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.chars().any(char::is_control) {
        return String::new();
    }
    let lower = trimmed.to_ascii_lowercase();
    if lower.starts_with("https://") || lower.starts_with("http://") {
        if url::Url::parse(trimmed)
            .ok()
            .is_some_and(|u| matches!(u.scheme(), "http" | "https") && u.has_host())
        {
            return trimmed.chars().take(MAX_IMAGE_URL_CHARS).collect();
        }
        return String::new();
    }
    if trimmed.starts_with('/') && !trimmed.starts_with("//") && !trimmed.starts_with("/\\") {
        return trimmed.chars().take(MAX_IMAGE_URL_CHARS).collect();
    }
    String::new()
}

fn escape_like_pattern(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for ch in raw.chars() {
        match ch {
            '\\' | '%' | '_' => {
                out.push('\\');
                out.push(ch);
            }
            other => out.push(other),
        }
    }
    out
}

/// Persistent `users` record backed by native PostgreSQL `UUID`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct UserDoc {
    pub id: Uuid,
    #[serde(default)]
    pub username: String,
    #[serde(default)]
    pub email: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub password: Option<String>,
    #[serde(rename = "fullName", default)]
    pub full_name: String,
    #[serde(
        rename = "dateOfBirth",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub date_of_birth: Option<String>,
    #[serde(
        rename = "avatarImageUrl",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub avatar_image_url: Option<String>,
    #[serde(rename = "authProvider", default)]
    pub auth_provider: Option<String>,
    #[serde(
        rename = "authProviderId",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub auth_provider_id: Option<String>,
    #[serde(rename = "isSSOUser", default)]
    pub is_sso_user: bool,
    #[serde(
        rename = "lastSeenAt",
        default,
        skip_serializing_if = "Option::is_none"
    )]
    pub last_seen_at: Option<DateTime<Utc>>,
    #[serde(rename = "createdAt", default)]
    pub created_at: DateTime<Utc>,
    #[serde(rename = "updatedAt", default)]
    pub updated_at: DateTime<Utc>,
    #[serde(rename = "__v", default)]
    pub version: i32,
}

impl UserDoc {
    /// Decode a PostgreSQL `users` row into `UserDoc` without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get::<_, Uuid>("id").unwrap_or_else(|_| Uuid::nil()),
            username: row.try_get::<_, String>("username").unwrap_or_default(),
            email: row.try_get::<_, String>("email").unwrap_or_default(),
            password: row.try_get::<_, Option<String>>("password").ok().flatten(),
            full_name: row.try_get::<_, String>("full_name").unwrap_or_default(),
            date_of_birth: row
                .try_get::<_, Option<String>>("date_of_birth")
                .ok()
                .flatten(),
            avatar_image_url: row
                .try_get::<_, Option<String>>("avatar_image_url")
                .ok()
                .flatten(),
            auth_provider: row
                .try_get::<_, Option<String>>("auth_provider")
                .ok()
                .flatten(),
            auth_provider_id: row
                .try_get::<_, Option<String>>("auth_provider_id")
                .ok()
                .flatten(),
            is_sso_user: row.try_get::<_, bool>("is_sso_user").unwrap_or(false),
            last_seen_at: row
                .try_get::<_, Option<DateTime<Utc>>>("last_seen_at")
                .ok()
                .flatten(),
            created_at: row
                .try_get::<_, DateTime<Utc>>("created_at")
                .unwrap_or(DateTime::UNIX_EPOCH),
            updated_at: row
                .try_get::<_, DateTime<Utc>>("updated_at")
                .unwrap_or(DateTime::UNIX_EPOCH),
            version: row.try_get::<_, i32>("version").unwrap_or(0),
        }
    }

    /// Find a user by UUID `id` using an existing pooled client or transaction.
    pub async fn find_by_id_client(
        client: &impl GenericClient,
        id: Uuid,
    ) -> Result<Option<Self>, AppError> {
        let sql = format!("SELECT {USER_SELECT_COLUMNS} FROM users WHERE id = $1 LIMIT 1");
        let row = client.query_opt(&sql, &[&id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find a user by UUID `id`.
    pub async fn find_by_id(pool: &PgPool, id: Uuid) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        Self::find_by_id_client(&client, id).await
    }

    /// Batch-load users by UUID list (`WHERE id = ANY($1)`).
    pub async fn find_by_ids(pool: &PgPool, ids: &[Uuid]) -> Result<Vec<Self>, AppError> {
        if ids.is_empty() {
            return Ok(Vec::new());
        }
        let client = pool.get().await?;
        let sql = format!("SELECT {USER_SELECT_COLUMNS} FROM users WHERE id = ANY($1)");
        let rows = client.query(&sql, &[&ids]).await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// Search the user directory for chat (excluding `exclude_user_id`), matching `username` or `full_name`.
    pub async fn search_directory(
        pool: &PgPool,
        exclude_user_id: Uuid,
        query: Option<&str>,
        limit: i64,
    ) -> Result<Vec<Self>, AppError> {
        let clamped_limit = limit.clamp(1, 100);
        let client = pool.get().await?;
        let trimmed_query = query.map(str::trim).filter(|q| !q.is_empty());
        let rows = if let Some(q) = trimmed_query {
            let escaped = escape_like_pattern(q);
            let contains_pattern = format!("%{escaped}%");
            let prefix_pattern = format!("{escaped}%");
            let sql = format!(
                "SELECT {USER_SELECT_COLUMNS} FROM users \
                 WHERE id <> $1 \
                   AND (username ILIKE $2 ESCAPE '\\' OR full_name ILIKE $2 ESCAPE '\\') \
                 ORDER BY (LOWER(username) = LOWER($3)) DESC, \
                          (username ILIKE $4 ESCAPE '\\') DESC, \
                          LOWER(CASE WHEN full_name <> '' THEN full_name ELSE username END) ASC, \
                          username ASC \
                 LIMIT $5"
            );
            client
                .query(
                    &sql,
                    &[
                        &exclude_user_id,
                        &contains_pattern,
                        &q,
                        &prefix_pattern,
                        &clamped_limit,
                    ],
                )
                .await?
        } else {
            let sql = format!(
                "SELECT {USER_SELECT_COLUMNS} FROM users \
                 WHERE id <> $1 \
                 ORDER BY LOWER(CASE WHEN full_name <> '' THEN full_name ELSE username END) ASC, \
                          username ASC \
                 LIMIT $2"
            );
            client
                .query(&sql, &[&exclude_user_id, &clamped_limit])
                .await?
        };
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// Find a user by exact `username` match.
    pub async fn find_by_username(pool: &PgPool, username: &str) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!("SELECT {USER_SELECT_COLUMNS} FROM users WHERE username = $1 LIMIT 1");
        let row = client.query_opt(&sql, &[&username]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find a user by `username`, preferring an exact-case match before falling back to case-insensitive match.
    pub async fn find_by_username_case_insensitive(
        pool: &PgPool,
        username: &str,
    ) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {USER_SELECT_COLUMNS} FROM users \
             WHERE LOWER(username) = LOWER($1) \
             ORDER BY (username = $1) DESC LIMIT 1"
        );
        let row = client.query_opt(&sql, &[&username]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find all users whose `LOWER(username)` matches any entry in `usernames`.
    pub async fn find_by_usernames_case_insensitive(
        pool: &PgPool,
        usernames: &[String],
    ) -> Result<Vec<Self>, AppError> {
        if usernames.is_empty() {
            return Ok(Vec::new());
        }
        let lowered: Vec<String> = usernames
            .iter()
            .map(|u| u.trim().to_ascii_lowercase())
            .filter(|u| !u.is_empty())
            .collect();
        if lowered.is_empty() {
            return Ok(Vec::new());
        }
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {USER_SELECT_COLUMNS} FROM users \
             WHERE LOWER(username) = ANY($1)"
        );
        let rows = client.query(&sql, &[&lowered]).await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// Find a user by exact `email`.
    #[allow(dead_code)]
    pub async fn find_by_email(pool: &PgPool, email: &str) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!("SELECT {USER_SELECT_COLUMNS} FROM users WHERE email = $1 LIMIT 1");
        let row = client.query_opt(&sql, &[&email]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find a user by `email`, preferring an exact-case match before falling back to case-insensitive match.
    pub async fn find_by_email_case_insensitive(
        pool: &PgPool,
        email: &str,
    ) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {USER_SELECT_COLUMNS} FROM users \
             WHERE LOWER(email) = LOWER($1) \
             ORDER BY (email = $1) DESC LIMIT 1"
        );
        let row = client.query_opt(&sql, &[&email]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Insert a new user record into PostgreSQL `users`.
    pub async fn insert(&self, pool: &PgPool) -> Result<(), AppError> {
        let client = pool.get().await?;
        client
            .execute(
                "INSERT INTO users ( \
                    id, username, email, password, full_name, date_of_birth, \
                    avatar_image_url, auth_provider, auth_provider_id, is_sso_user, \
                    created_at, updated_at, version \
                 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)",
                &[
                    &self.id,
                    &self.username,
                    &self.email,
                    &self.password,
                    &self.full_name,
                    &self.date_of_birth,
                    &self.avatar_image_url,
                    &self.auth_provider,
                    &self.auth_provider_id,
                    &self.is_sso_user,
                    &self.created_at,
                    &self.updated_at,
                    &self.version,
                ],
            )
            .await?;
        Ok(())
    }

    /// Update an existing user's `full_name` (and optionally SSO provider link) during OIDC login.
    pub async fn update_sso_login(
        pool: &PgPool,
        id: Uuid,
        full_name: &str,
        set_provider: Option<(&str, &str)>,
    ) -> Result<(), AppError> {
        let client = pool.get().await?;
        match set_provider {
            Some((provider, provider_id)) => {
                client
                    .execute(
                        "UPDATE users \
                         SET full_name = $1, auth_provider = $2, auth_provider_id = $3, updated_at = NOW() \
                         WHERE id = $4",
                        &[&full_name, &provider, &provider_id, &id],
                    )
                    .await?;
            }
            None => {
                client
                    .execute(
                        "UPDATE users SET full_name = $1, updated_at = NOW() WHERE id = $2",
                        &[&full_name, &id],
                    )
                    .await?;
            }
        }
        Ok(())
    }

    /// Sync optional `full_name` and/or `avatar_image_url` updates from CV studio back to `users`
    /// using an existing pooled client or transaction.
    pub async fn update_profile_sync_client(
        client: &impl GenericClient,
        id: Uuid,
        full_name: Option<&str>,
        avatar_url: Option<&str>,
    ) -> Result<(), AppError> {
        match (full_name, avatar_url) {
            (Some(name), Some(avatar)) => {
                client
                    .execute(
                        "UPDATE users SET full_name = $1, avatar_image_url = $2, updated_at = NOW() WHERE id = $3",
                        &[&name, &avatar, &id],
                    )
                    .await?;
            }
            (Some(name), None) => {
                client
                    .execute(
                        "UPDATE users SET full_name = $1, updated_at = NOW() WHERE id = $2",
                        &[&name, &id],
                    )
                    .await?;
            }
            (None, Some(avatar)) => {
                client
                    .execute(
                        "UPDATE users SET avatar_image_url = $1, updated_at = NOW() WHERE id = $2",
                        &[&avatar, &id],
                    )
                    .await?;
            }
            (None, None) => {
                client
                    .execute("UPDATE users SET updated_at = NOW() WHERE id = $1", &[&id])
                    .await?;
            }
        }
        Ok(())
    }

    /// Sync optional `full_name` and/or `avatar_image_url` updates from CV studio back to `users`.
    #[allow(dead_code)]
    pub async fn update_profile_sync(
        pool: &PgPool,
        id: Uuid,
        full_name: Option<&str>,
        avatar_url: Option<&str>,
    ) -> Result<(), AppError> {
        let client = pool.get().await?;
        Self::update_profile_sync_client(&client, id, full_name, avatar_url).await
    }

    /// Update `users.last_seen_at = NOW()` for a single user and return the persisted timestamp.
    pub async fn touch_last_seen_at_client(
        client: &impl GenericClient,
        user_id: Uuid,
    ) -> Result<Option<DateTime<Utc>>, AppError> {
        let row = client
            .query_opt(
                "UPDATE users SET last_seen_at = NOW() WHERE id = $1 RETURNING last_seen_at",
                &[&user_id],
            )
            .await?;
        Ok(row.and_then(|r| r.try_get::<_, Option<DateTime<Utc>>>(0).ok().flatten()))
    }

    /// Update `users.last_seen_at = NOW()` for a single user using the pool.
    pub async fn touch_last_seen_at(
        pool: &PgPool,
        user_id: Uuid,
    ) -> Result<Option<DateTime<Utc>>, AppError> {
        let client = pool.get().await?;
        Self::touch_last_seen_at_client(&client, user_id).await
    }

    /// Batch-update `users.last_seen_at = NOW()` for multiple users (used by the presence sweeper).
    pub async fn touch_last_seen_at_batch_client(
        client: &impl GenericClient,
        user_ids: &[Uuid],
    ) -> Result<HashMap<Uuid, DateTime<Utc>>, AppError> {
        if user_ids.is_empty() {
            return Ok(HashMap::new());
        }
        let rows = client
            .query(
                "UPDATE users SET last_seen_at = NOW() WHERE id = ANY($1) RETURNING id, last_seen_at",
                &[&user_ids],
            )
            .await?;
        let mut updated = HashMap::with_capacity(rows.len());
        for row in rows {
            if let (Ok(id), Ok(Some(ts))) = (
                row.try_get::<_, Uuid>("id"),
                row.try_get::<_, Option<DateTime<Utc>>>("last_seen_at"),
            ) {
                updated.insert(id, ts);
            }
        }
        Ok(updated)
    }

    /// Fetch `users.last_seen_at` for a single user.
    pub async fn find_last_seen_at(
        pool: &PgPool,
        user_id: Uuid,
    ) -> Result<Option<DateTime<Utc>>, AppError> {
        let client = pool.get().await?;
        let row = client
            .query_opt(
                "SELECT last_seen_at FROM users WHERE id = $1 LIMIT 1",
                &[&user_id],
            )
            .await?;
        Ok(row.and_then(|r| r.try_get::<_, Option<DateTime<Utc>>>(0).ok().flatten()))
    }

    /// Batch-fetch `users.last_seen_at` for a slice of user UUIDs.
    pub async fn list_last_seen_at_client(
        client: &impl GenericClient,
        user_ids: &[Uuid],
    ) -> Result<HashMap<Uuid, Option<DateTime<Utc>>>, AppError> {
        if user_ids.is_empty() {
            return Ok(HashMap::new());
        }
        let rows = client
            .query(
                "SELECT id, last_seen_at FROM users WHERE id = ANY($1)",
                &[&user_ids],
            )
            .await?;
        let mut out = HashMap::with_capacity(rows.len());
        for row in rows {
            if let Ok(id) = row.try_get::<_, Uuid>("id") {
                let ts = row
                    .try_get::<_, Option<DateTime<Utc>>>("last_seen_at")
                    .ok()
                    .flatten();
                out.insert(id, ts);
            }
        }
        Ok(out)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sanitize_image_url_allows_only_http_https_and_single_leading_slash() {
        assert_eq!(
            sanitize_image_url("https://example.com/avatar.png"),
            "https://example.com/avatar.png"
        );
        assert_eq!(
            sanitize_image_url("  http://localhost:3001/images/pic.jpg  "),
            "http://localhost:3001/images/pic.jpg"
        );
        assert_eq!(
            sanitize_image_url("/images/hieulm.webp"),
            "/images/hieulm.webp"
        );

        for rejected in [
            "",
            "   ",
            "//evil.com/x.png",
            "/\\evil.com/x.png",
            "mailto:hieulm@example.com",
            "tel:+84901234567",
            "javascript:alert(1)",
            "JAVASCRIPT:alert(1)",
            "data:image/svg+xml,<svg/>",
            "ftp://example.com/a.png",
            "relative/path.png",
            "https://",
            "https://example.com/a.png\r\nX-Inject: 1",
        ] {
            assert_eq!(
                sanitize_image_url(rejected),
                "",
                "expected rejection for {rejected:?}"
            );
        }
    }

    #[test]
    fn escape_like_pattern_escapes_sql_wildcards() {
        assert_eq!(escape_like_pattern("hieu_lm%\\1"), "hieu\\_lm\\%\\\\1");
    }
}
