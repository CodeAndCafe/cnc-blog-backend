//! PostgreSQL `posts` table model, JSON renderers, and parameterized query helpers.

use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use tokio_postgres::Row;
use util_rs::port::format_slug_str;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::AppError;
use super::format_js_iso;

const POST_SELECT_COLUMNS: &str = "id, user_id, title, content, description, image, \
    categories, slug, deleted, deleted_at, created_at, updated_at, version";

/// Persistent `posts` record backed by native PostgreSQL `UUID`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PostDoc {
    pub id: Uuid,
    #[serde(default)]
    pub user_id: Option<Uuid>,
    pub title: String,
    pub content: String,
    pub description: String,
    pub image: String,
    pub categories: Vec<String>,
    pub slug: String,
    #[serde(default)]
    pub deleted: bool,
    #[serde(rename = "deletedAt", skip_serializing_if = "Option::is_none")]
    pub deleted_at: Option<DateTime<Utc>>,
    #[serde(rename = "createdAt")]
    pub created_at: DateTime<Utc>,
    #[serde(rename = "updatedAt")]
    pub updated_at: DateTime<Utc>,
    #[serde(rename = "__v", default)]
    pub version: i32,
}

/// Validated update payload for `PUT`/`PATCH /api/posts/{id_or_slug}`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PostUpdateInput {
    pub title: String,
    pub content: String,
    pub description: String,
    pub image: String,
    pub categories: Vec<String>,
}

const MAX_MY_POSTS_LIMIT: i64 = 500;

/// `POST /api/Posts` (`201`) response JSON payload with canonical UUID strings.
#[derive(Debug, Clone, Serialize)]
pub struct PostCreateJson {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub user_id: Option<Uuid>,
    pub title: String,
    pub content: String,
    pub description: String,
    pub image: String,
    pub categories: Vec<String>,
    pub id: Uuid,
    #[serde(rename = "_id")]
    pub oid: Uuid,
    pub deleted: bool,
    #[serde(rename = "createdAt")]
    pub created_at: String,
    #[serde(rename = "updatedAt")]
    pub updated_at: String,
    pub slug: String,
    pub post_id: Uuid,
    #[serde(rename = "__v")]
    pub version: i32,
}

impl PostDoc {
    /// Decode a PostgreSQL `posts` row into `PostDoc` without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get::<_, Uuid>("id").unwrap_or_else(|_| Uuid::nil()),
            user_id: row.try_get::<_, Option<Uuid>>("user_id").ok().flatten(),
            title: row.try_get::<_, String>("title").unwrap_or_default(),
            content: row.try_get::<_, String>("content").unwrap_or_default(),
            description: row.try_get::<_, String>("description").unwrap_or_default(),
            image: row.try_get::<_, String>("image").unwrap_or_default(),
            categories: row
                .try_get::<_, Vec<String>>("categories")
                .unwrap_or_default(),
            slug: row.try_get::<_, String>("slug").unwrap_or_default(),
            deleted: row.try_get::<_, bool>("deleted").unwrap_or(false),
            deleted_at: row
                .try_get::<_, Option<DateTime<Utc>>>("deleted_at")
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

    /// Build the `POST /api/Posts` (`201`) response JSON struct emitting UUID on `id`, `_id`, and `post_id`.
    pub fn to_create_json(&self) -> PostCreateJson {
        PostCreateJson {
            user_id: self.user_id,
            title: self.title.clone(),
            content: self.content.clone(),
            description: self.description.clone(),
            image: self.image.clone(),
            categories: self.categories.clone(),
            id: self.id,
            oid: self.id,
            deleted: self.deleted,
            created_at: format_js_iso(self.created_at),
            updated_at: format_js_iso(self.updated_at),
            slug: self.slug.clone(),
            post_id: self.id,
            version: self.version,
        }
    }

    /// Build the `GET /api/Posts*` read JSON object emitting UUID strings for `id`, `_id`, `post_id`, and `user_id`.
    pub fn to_read_json(&self) -> Value {
        let id_str = self.id.to_string();
        let mut map = Map::new();
        map.insert("id".to_string(), Value::String(id_str.clone()));
        map.insert("_id".to_string(), Value::String(id_str.clone()));
        if let Some(uid) = self.user_id {
            map.insert("user_id".to_string(), Value::String(uid.to_string()));
        }
        map.insert("title".to_string(), Value::String(self.title.clone()));
        map.insert("content".to_string(), Value::String(self.content.clone()));
        map.insert(
            "description".to_string(),
            Value::String(self.description.clone()),
        );
        map.insert("image".to_string(), Value::String(self.image.clone()));
        map.insert(
            "categories".to_string(),
            Value::Array(
                self.categories
                    .iter()
                    .map(|c| Value::String(c.clone()))
                    .collect(),
            ),
        );
        map.insert("deleted".to_string(), Value::Bool(self.deleted));
        if let Some(dt) = self.deleted_at {
            map.insert("deletedAt".to_string(), Value::String(format_js_iso(dt)));
        }
        map.insert(
            "createdAt".to_string(),
            Value::String(format_js_iso(self.created_at)),
        );
        map.insert(
            "updatedAt".to_string(),
            Value::String(format_js_iso(self.updated_at)),
        );
        map.insert("slug".to_string(), Value::String(self.slug.clone()));
        map.insert("post_id".to_string(), Value::String(id_str));
        map.insert("__v".to_string(), Value::from(self.version));
        Value::Object(map)
    }

    /// Insert a new post record into PostgreSQL `posts`.
    pub async fn insert(&self, pool: &PgPool) -> Result<(), AppError> {
        let client = pool.get().await?;
        client
            .execute(
                "INSERT INTO posts ( \
                    id, user_id, title, content, description, image, \
                    categories, slug, deleted, deleted_at, created_at, updated_at, version \
                 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)",
                &[
                    &self.id,
                    &self.user_id,
                    &self.title,
                    &self.content,
                    &self.description,
                    &self.image,
                    &self.categories,
                    &self.slug,
                    &self.deleted,
                    &self.deleted_at,
                    &self.created_at,
                    &self.updated_at,
                    &self.version,
                ],
            )
            .await?;
        Ok(())
    }

    /// List all active (non-deleted) posts sorted newest-first (`created_at DESC, id DESC`).
    pub async fn list_active(pool: &PgPool) -> Result<Vec<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {POST_SELECT_COLUMNS} FROM posts \
             WHERE deleted = FALSE \
             ORDER BY created_at DESC, id DESC"
        );
        let rows = client.query(&sql, &[]).await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// Find a single active (non-deleted) post by normalized `slug`.
    #[allow(dead_code)]
    pub async fn find_active_by_slug(pool: &PgPool, slug: &str) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {POST_SELECT_COLUMNS} FROM posts \
             WHERE slug = $1 AND deleted = FALSE \
             LIMIT 1"
        );
        let row = client.query_opt(&sql, &[&slug]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find an active (non-deleted) post by UUID `id`, exact `slug`, or normalized `slug`.
    pub async fn find_active_by_id_or_slug(
        pool: &PgPool,
        raw: &str,
    ) -> Result<Option<Self>, AppError> {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return Ok(None);
        }
        let parsed_uuid: Option<Uuid> = Uuid::parse_str(trimmed).ok();
        let formatted_slug = format_slug_str(trimmed);
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {POST_SELECT_COLUMNS} FROM posts \
             WHERE deleted = FALSE \
               AND (($1::UUID IS NOT NULL AND id = $1) OR slug = $2 OR slug = $3) \
             LIMIT 1"
        );
        let row = client
            .query_opt(&sql, &[&parsed_uuid, &trimmed, &formatted_slug])
            .await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find a single post by UUID `id` (regardless of soft-delete status).
    pub async fn find_by_id(pool: &PgPool, id: Uuid) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {POST_SELECT_COLUMNS} FROM posts \
             WHERE id = $1 \
             LIMIT 1"
        );
        let row = client.query_opt(&sql, &[&id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// List up to `limit` active (non-deleted) posts authored by `user_id`, newest-first.
    pub async fn list_active_by_user(
        pool: &PgPool,
        user_id: Uuid,
        limit: i64,
    ) -> Result<Vec<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {POST_SELECT_COLUMNS} FROM posts \
             WHERE user_id = $1 AND deleted = FALSE \
             ORDER BY created_at DESC, id DESC \
             LIMIT $2"
        );
        let rows = client.query(&sql, &[&user_id, &limit]).await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// List all active (non-deleted) posts authored by `user_id` (capped at `MAX_MY_POSTS_LIMIT`), newest-first.
    pub async fn list_all_active_by_user(
        pool: &PgPool,
        user_id: Uuid,
    ) -> Result<Vec<Self>, AppError> {
        Self::list_active_by_user(pool, user_id, MAX_MY_POSTS_LIMIT).await
    }

    /// Update an active post owned by `user_id` (`slug`, `id`, `user_id`, `created_at` stay immutable).
    /// Returns the updated `PostDoc`, or `None` if not found / not owned / soft-deleted.
    pub async fn update_active_by_id_and_user(
        pool: &PgPool,
        id: Uuid,
        user_id: Uuid,
        input: &PostUpdateInput,
    ) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "UPDATE posts SET \
                title = $3, \
                content = $4, \
                description = $5, \
                image = $6, \
                categories = $7, \
                updated_at = NOW(), \
                version = version + 1 \
             WHERE id = $1 AND user_id = $2 AND deleted = FALSE \
             RETURNING {POST_SELECT_COLUMNS}"
        );
        let row = client
            .query_opt(
                &sql,
                &[
                    &id,
                    &user_id,
                    &input.title,
                    &input.content,
                    &input.description,
                    &input.image,
                    &input.categories,
                ],
            )
            .await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Return distinct categories from all posts that have at least one category matching `pattern`
    /// case-insensitively (matching Mongoose `Post.distinct("categories", { categories: { $regex, $options: "i" } })`).
    pub async fn distinct_matching_categories(
        pool: &PgPool,
        pattern: &str,
    ) -> Result<Vec<String>, AppError> {
        let client = pool.get().await?;
        let rows = client
            .query(
                "SELECT DISTINCT unnest(p.categories) AS cat \
                 FROM posts p \
                 WHERE EXISTS (SELECT 1 FROM unnest(p.categories) AS c WHERE c ~* $1) \
                 ORDER BY cat ASC",
                &[&pattern],
            )
            .await?;
        let mut categories = Vec::with_capacity(rows.len());
        for row in rows {
            categories.push(row.try_get::<_, String>(0)?);
        }
        Ok(categories)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn post_create_and_read_json_emit_canonical_uuids() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000);
        let post_uuid = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0011);
        let user_uuid = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0001);
        assert!(dt.is_some());
        if let Some(dt) = dt {
            let doc = PostDoc {
                id: post_uuid,
                user_id: Some(user_uuid),
                title: "T".into(),
                content: "C".into(),
                description: "D".into(),
                image: "I".into(),
                categories: vec!["Rust".into()],
                slug: "t".into(),
                deleted: false,
                deleted_at: None,
                created_at: dt,
                updated_at: dt,
                version: 0,
            };
            assert_eq!(
                serde_json::to_string(&doc.to_create_json()).ok().as_deref(),
                Some(
                    r#"{"user_id":"550e8400-e29b-41d4-a716-446655440001","title":"T","content":"C","description":"D","image":"I","categories":["Rust"],"id":"550e8400-e29b-41d4-a716-446655440011","_id":"550e8400-e29b-41d4-a716-446655440011","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"t","post_id":"550e8400-e29b-41d4-a716-446655440011","__v":0}"#
                )
            );
            assert_eq!(
                serde_json::to_string(&doc.to_read_json()).ok().as_deref(),
                Some(
                    r#"{"id":"550e8400-e29b-41d4-a716-446655440011","_id":"550e8400-e29b-41d4-a716-446655440011","user_id":"550e8400-e29b-41d4-a716-446655440001","title":"T","content":"C","description":"D","image":"I","categories":["Rust"],"deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"t","post_id":"550e8400-e29b-41d4-a716-446655440011","__v":0}"#
                )
            );

            let deleted_doc = PostDoc {
                deleted: true,
                deleted_at: Some(dt),
                ..doc
            };
            assert_eq!(
                serde_json::to_string(&deleted_doc.to_read_json())
                    .ok()
                    .as_deref(),
                Some(
                    r#"{"id":"550e8400-e29b-41d4-a716-446655440011","_id":"550e8400-e29b-41d4-a716-446655440011","user_id":"550e8400-e29b-41d4-a716-446655440001","title":"T","content":"C","description":"D","image":"I","categories":["Rust"],"deleted":true,"deletedAt":"2025-12-02T16:59:26.000Z","createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"t","post_id":"550e8400-e29b-41d4-a716-446655440011","__v":0}"#
                )
            );
        }
    }
}
