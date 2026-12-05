//! PostgreSQL `blogs` table model, JSON renderers, and soft-delete / CRUD query helpers.

use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use tokio_postgres::Row;
use tokio_postgres::types::ToSql;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::AppError;
use super::format_js_iso;

const BLOG_SELECT_COLUMNS: &str = "id, user_id, name, description, image, level, slug, \
    deleted, deleted_at, created_at, updated_at, version";

/// Persistent `blogs` record backed by native PostgreSQL `UUID`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct BlogDoc {
    pub id: Uuid,
    #[serde(default)]
    pub user_id: Option<Uuid>,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub image: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub level: Option<String>,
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

/// `POST /api/Blogs` (`201`) response JSON payload with canonical UUID strings.
#[derive(Debug, Clone, Serialize)]
pub struct BlogCreateJson {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub user_id: Option<Uuid>,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub image: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub level: Option<String>,
    pub id: Uuid,
    #[serde(rename = "_id")]
    pub oid: Uuid,
    pub deleted: bool,
    #[serde(rename = "createdAt")]
    pub created_at: String,
    #[serde(rename = "updatedAt")]
    pub updated_at: String,
    pub slug: String,
    #[serde(rename = "blogId")]
    pub blog_id: Uuid,
    #[serde(rename = "__v")]
    pub version: i32,
}

/// Whitelisted tri-state update patch for `PUT /api/Blogs/:id`:
/// `None` omits the column from `SET`, `Some(None)` clears it (`NULL` / empty for `NOT NULL` cols),
/// `Some(Some(v))` sets it to `v`.
#[derive(Debug, Default, Clone, PartialEq, Eq)]
pub struct BlogUpdatePatch {
    pub name: Option<Option<String>>,
    pub description: Option<Option<String>>,
    pub image: Option<Option<String>>,
    pub level: Option<Option<String>>,
    pub slug: Option<Option<String>>,
    pub user_id: Option<Option<Uuid>>,
}

impl BlogUpdatePatch {
    #[cfg(test)]
    pub fn is_empty(&self) -> bool {
        self.name.is_none()
            && self.description.is_none()
            && self.image.is_none()
            && self.level.is_none()
            && self.slug.is_none()
            && self.user_id.is_none()
    }
}

impl BlogDoc {
    /// Decode a PostgreSQL `blogs` row into `BlogDoc` without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get::<_, Uuid>("id").unwrap_or_else(|_| Uuid::nil()),
            user_id: row.try_get::<_, Option<Uuid>>("user_id").ok().flatten(),
            name: row.try_get::<_, String>("name").unwrap_or_default(),
            description: row
                .try_get::<_, Option<String>>("description")
                .ok()
                .flatten(),
            image: row.try_get::<_, Option<String>>("image").ok().flatten(),
            level: row.try_get::<_, Option<String>>("level").ok().flatten(),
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

    /// Build the `POST /api/Blogs` (`201`) response JSON struct emitting UUID on `id`, `_id`, and `blogId`.
    pub fn to_create_json(&self) -> BlogCreateJson {
        BlogCreateJson {
            user_id: self.user_id,
            name: self.name.clone(),
            description: self.description.clone(),
            image: self.image.clone(),
            level: self.level.clone(),
            id: self.id,
            oid: self.id,
            deleted: self.deleted,
            created_at: format_js_iso(self.created_at),
            updated_at: format_js_iso(self.updated_at),
            slug: self.slug.clone(),
            blog_id: self.id,
            version: self.version,
        }
    }

    /// Build the `GET /api/Blogs*` / `/api/Me/*/blogs` read JSON object emitting UUID strings.
    pub fn to_read_json(&self) -> Value {
        let id_str = self.id.to_string();
        let mut map = Map::new();
        map.insert("_id".to_string(), Value::String(id_str.clone()));
        map.insert("id".to_string(), Value::String(id_str.clone()));
        if let Some(uid) = self.user_id {
            map.insert("user_id".to_string(), Value::String(uid.to_string()));
        }
        map.insert("name".to_string(), Value::String(self.name.clone()));
        if let Some(ref desc) = self.description {
            map.insert("description".to_string(), Value::String(desc.clone()));
        }
        if let Some(ref img) = self.image {
            map.insert("image".to_string(), Value::String(img.clone()));
        }
        if let Some(ref lvl) = self.level {
            map.insert("level".to_string(), Value::String(lvl.clone()));
        }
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
        map.insert("blogId".to_string(), Value::String(id_str));
        map.insert("__v".to_string(), Value::from(self.version));
        Value::Object(map)
    }

    /// Insert a new blog record into PostgreSQL `blogs`.
    pub async fn insert(&self, pool: &PgPool) -> Result<(), AppError> {
        let client = pool.get().await?;
        client
            .execute(
                "INSERT INTO blogs ( \
                    id, user_id, name, description, image, level, slug, \
                    deleted, deleted_at, created_at, updated_at, version \
                 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)",
                &[
                    &self.id,
                    &self.user_id,
                    &self.name,
                    &self.description,
                    &self.image,
                    &self.level,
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

    /// List all active (non-deleted) blogs in deterministic insertion order.
    pub async fn list_active(pool: &PgPool) -> Result<Vec<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {BLOG_SELECT_COLUMNS} FROM blogs \
             WHERE deleted = FALSE \
             ORDER BY created_at ASC, id ASC"
        );
        let rows = client.query(&sql, &[]).await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// List all soft-deleted blogs (`deleted = TRUE`) in deterministic insertion order.
    pub async fn list_deleted(pool: &PgPool) -> Result<Vec<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {BLOG_SELECT_COLUMNS} FROM blogs \
             WHERE deleted = TRUE \
             ORDER BY created_at ASC, id ASC"
        );
        let rows = client.query(&sql, &[]).await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// Count soft-deleted blogs (`deleted = TRUE`).
    pub async fn count_deleted(pool: &PgPool) -> Result<u64, AppError> {
        let client = pool.get().await?;
        let row = client
            .query_one("SELECT COUNT(*) FROM blogs WHERE deleted = TRUE", &[])
            .await?;
        let count: i64 = row.try_get(0)?;
        Ok(u64::try_from(count).unwrap_or(0))
    }

    /// Find an active (non-deleted) blog by its UUID `id`.
    pub async fn find_active_by_id(pool: &PgPool, id: Uuid) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {BLOG_SELECT_COLUMNS} FROM blogs \
             WHERE id = $1 AND deleted = FALSE \
             LIMIT 1"
        );
        let row = client.query_opt(&sql, &[&id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Update an active blog by `id` using parameterized `SET` clauses for provided patch fields + `updated_at = NOW()`.
    /// Returns the number of matched/modified rows (`0` or `1`).
    pub async fn update_active_by_id(
        pool: &PgPool,
        id: Uuid,
        patch: &BlogUpdatePatch,
    ) -> Result<u64, AppError> {
        static EMPTY_STR: &str = "";

        let mut sets: Vec<String> = Vec::with_capacity(7);
        let mut params: Vec<&(dyn ToSql + Sync)> = Vec::with_capacity(7);
        let mut idx: usize = 1;

        if let Some(ref val) = patch.name {
            sets.push(format!("name = ${idx}"));
            match val {
                Some(s) => params.push(s),
                None => params.push(&EMPTY_STR),
            }
            idx += 1;
        }
        if let Some(ref val) = patch.description {
            sets.push(format!("description = ${idx}"));
            params.push(val);
            idx += 1;
        }
        if let Some(ref val) = patch.image {
            sets.push(format!("image = ${idx}"));
            params.push(val);
            idx += 1;
        }
        if let Some(ref val) = patch.level {
            sets.push(format!("level = ${idx}"));
            params.push(val);
            idx += 1;
        }
        if let Some(ref val) = patch.slug {
            sets.push(format!("slug = ${idx}"));
            match val {
                Some(s) => params.push(s),
                None => params.push(&EMPTY_STR),
            }
            idx += 1;
        }
        if let Some(ref val) = patch.user_id {
            sets.push(format!("user_id = ${idx}"));
            params.push(val);
            idx += 1;
        }

        sets.push("updated_at = NOW()".to_string());
        params.push(&id);

        let sql = format!(
            "UPDATE blogs SET {} WHERE id = ${idx} AND deleted = FALSE",
            sets.join(", ")
        );
        let client = pool.get().await?;
        let modified = client.execute(&sql, &params).await?;
        Ok(modified)
    }

    /// Soft-delete a blog by `id`.
    pub async fn soft_delete_by_id(pool: &PgPool, id: Uuid) -> Result<u64, AppError> {
        let client = pool.get().await?;
        let modified = client
            .execute(
                "UPDATE blogs SET deleted = TRUE, deleted_at = NOW(), updated_at = NOW() WHERE id = $1",
                &[&id],
            )
            .await?;
        Ok(modified)
    }

    /// Restore a soft-deleted blog by `id`.
    pub async fn restore_by_id(pool: &PgPool, id: Uuid) -> Result<u64, AppError> {
        let client = pool.get().await?;
        let modified = client
            .execute(
                "UPDATE blogs SET deleted = FALSE, deleted_at = NULL, updated_at = NOW() WHERE id = $1",
                &[&id],
            )
            .await?;
        Ok(modified)
    }

    /// Permanently delete a blog by `id`.
    pub async fn force_delete_by_id(pool: &PgPool, id: Uuid) -> Result<u64, AppError> {
        let client = pool.get().await?;
        let deleted = client
            .execute("DELETE FROM blogs WHERE id = $1", &[&id])
            .await?;
        Ok(deleted)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn blog_create_and_read_json_emit_canonical_uuids() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000);
        let blog_uuid = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0022);
        let user_uuid = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0001);
        assert!(dt.is_some());
        if let Some(dt) = dt {
            let doc = BlogDoc {
                id: blog_uuid,
                user_id: Some(user_uuid),
                name: "New Rust Blog".into(),
                description: Some("Migrating Express to Axum".into()),
                image: None,
                level: Some("intermediate".into()),
                slug: "new-rust-blog-migrating-express-to-axum".into(),
                deleted: false,
                deleted_at: None,
                created_at: dt,
                updated_at: dt,
                version: 0,
            };
            assert_eq!(
                serde_json::to_string(&doc.to_create_json()).ok().as_deref(),
                Some(
                    r#"{"user_id":"550e8400-e29b-41d4-a716-446655440001","name":"New Rust Blog","description":"Migrating Express to Axum","level":"intermediate","id":"550e8400-e29b-41d4-a716-446655440022","_id":"550e8400-e29b-41d4-a716-446655440022","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"new-rust-blog-migrating-express-to-axum","blogId":"550e8400-e29b-41d4-a716-446655440022","__v":0}"#
                )
            );
            assert_eq!(
                serde_json::to_string(&doc.to_read_json()).ok().as_deref(),
                Some(
                    r#"{"_id":"550e8400-e29b-41d4-a716-446655440022","id":"550e8400-e29b-41d4-a716-446655440022","user_id":"550e8400-e29b-41d4-a716-446655440001","name":"New Rust Blog","description":"Migrating Express to Axum","level":"intermediate","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"new-rust-blog-migrating-express-to-axum","blogId":"550e8400-e29b-41d4-a716-446655440022","__v":0}"#
                )
            );

            let deleted_doc = BlogDoc {
                image: Some("cover.png".into()),
                deleted: true,
                deleted_at: Some(dt),
                ..doc
            };
            assert_eq!(
                serde_json::to_string(&deleted_doc.to_read_json())
                    .ok()
                    .as_deref(),
                Some(
                    r#"{"_id":"550e8400-e29b-41d4-a716-446655440022","id":"550e8400-e29b-41d4-a716-446655440022","user_id":"550e8400-e29b-41d4-a716-446655440001","name":"New Rust Blog","description":"Migrating Express to Axum","image":"cover.png","level":"intermediate","deleted":true,"deletedAt":"2025-12-02T16:59:26.000Z","createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"new-rust-blog-migrating-express-to-axum","blogId":"550e8400-e29b-41d4-a716-446655440022","__v":0}"#
                )
            );
        }
    }

    #[test]
    fn blog_update_patch_is_empty_reflects_provided_fields() {
        let mut patch = BlogUpdatePatch::default();
        assert!(patch.is_empty());
        patch.image = Some(None);
        assert!(!patch.is_empty());
    }
}
