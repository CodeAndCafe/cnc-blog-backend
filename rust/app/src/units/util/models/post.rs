//! PostgreSQL `posts` table model, JSON renderers, and parameterized query helpers.

use std::collections::BTreeMap;

use chrono::{DateTime, Utc};
use deadpool_postgres::GenericClient;
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use tokio_postgres::Row;
use tokio_postgres::types::Json;
use util_rs::port::format_slug_str;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::AppError;
use super::format_js_iso;

pub const SUPPORTED_POST_LOCALES: [&str; 3] = ["vi", "en", "ja"];
pub const DEFAULT_POST_LOCALE: &str = "vi";

/// Normalize an arbitrary locale string to one of `"vi"`, `"en"`, or `"ja"`.
pub fn normalize_post_locale(raw: &str) -> Option<&'static str> {
    match raw.trim().to_ascii_lowercase().as_str() {
        "vi" => Some("vi"),
        "en" => Some("en"),
        "ja" => Some("ja"),
        _ => None,
    }
}

fn default_post_locale() -> String {
    DEFAULT_POST_LOCALE.to_string()
}

/// Localized title, summary description, and rich-HTML content for a single post locale.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct PostTranslation {
    pub title: String,
    pub description: String,
    pub content: String,
}

/// Map of canonical locale code (`"vi" | "en" | "ja"`) to its localized post content.
pub type PostTranslations = BTreeMap<String, PostTranslation>;

const POST_SELECT_COLUMNS: &str = "id, user_id, title, content, description, image, \
    categories, slug, default_locale, translations, deleted, deleted_at, created_at, updated_at, version";

const POST_SUMMARY_SELECT_COLUMNS: &str = "id, user_id, title, ''::text AS content, description, image, \
    categories, slug, default_locale, \
    (SELECT COALESCE( \
        jsonb_object_agg( \
            kv.k, \
            jsonb_build_object( \
                'title', COALESCE(kv.v->>'title', ''), \
                'description', COALESCE(kv.v->>'description', '') \
            ) \
        ), \
        '{}'::jsonb \
    ) \
    FROM jsonb_each( \
        CASE WHEN jsonb_typeof(translations) = 'object' THEN translations ELSE '{}'::jsonb END \
    ) AS kv(k, v) \
    WHERE jsonb_typeof(kv.v) = 'object' \
      AND btrim(COALESCE(kv.v->>'title', '')) <> '' \
      AND btrim(COALESCE(kv.v->>'content', '')) <> '' \
    ) AS translations, \
    deleted, deleted_at, created_at, updated_at, version";

const POST_META_SELECT_COLUMNS: &str = "id, slug, user_id, title";

/// Lightweight post metadata projection omitting `content` and `translations` JSONB.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PostMeta {
    pub id: Uuid,
    pub slug: String,
    pub user_id: Option<Uuid>,
    pub title: String,
}

async fn query_active_post_row_by_id_or_slug(
    client: &impl GenericClient,
    columns: &str,
    raw: &str,
) -> Result<Option<Row>, AppError> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Ok(None);
    }
    if let Ok(uuid) = Uuid::parse_str(trimmed) {
        let sql = format!("SELECT {columns} FROM posts WHERE id = $1 AND deleted = FALSE LIMIT 1");
        if let Some(row) = client.query_opt(&sql, &[&uuid]).await? {
            return Ok(Some(row));
        }
    }
    let formatted_slug = format_slug_str(trimmed);
    if formatted_slug == trimmed {
        let sql =
            format!("SELECT {columns} FROM posts WHERE slug = $1 AND deleted = FALSE LIMIT 1");
        Ok(client.query_opt(&sql, &[&trimmed]).await?)
    } else {
        let sql = format!(
            "SELECT {columns} FROM posts WHERE deleted = FALSE AND slug IN ($1, $2) LIMIT 1"
        );
        Ok(client.query_opt(&sql, &[&trimmed, &formatted_slug]).await?)
    }
}

impl PostMeta {
    /// Decode a lightweight PostgreSQL `posts` metadata row without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self {
            id: row.try_get::<_, Uuid>("id").unwrap_or_else(|_| Uuid::nil()),
            slug: row.try_get::<_, String>("slug").unwrap_or_default(),
            user_id: row.try_get::<_, Option<Uuid>>("user_id").ok().flatten(),
            title: row.try_get::<_, String>("title").unwrap_or_default(),
        }
    }

    /// Find active post metadata by UUID `id`, exact `slug`, or normalized `slug`.
    pub async fn find_active_by_id_or_slug(
        pool: &PgPool,
        raw: &str,
    ) -> Result<Option<Self>, AppError> {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return Ok(None);
        }
        let client = pool.get().await?;
        let row =
            query_active_post_row_by_id_or_slug(&client, POST_META_SELECT_COLUMNS, trimmed).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find post metadata by UUID `id` (regardless of soft-delete status).
    pub async fn find_by_id(pool: &PgPool, id: Uuid) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!("SELECT {POST_META_SELECT_COLUMNS} FROM posts WHERE id = $1 LIMIT 1");
        let row = client.query_opt(&sql, &[&id]).await?;
        Ok(row.as_ref().map(Self::from_row))
    }
}

fn decode_translations_json_with_options(raw: &Value, require_content: bool) -> PostTranslations {
    let mut map = PostTranslations::new();
    let Some(obj) = raw.as_object() else {
        return map;
    };
    for (raw_locale, entry) in obj {
        let Some(locale) = normalize_post_locale(raw_locale) else {
            continue;
        };
        let Some(entry_obj) = entry.as_object() else {
            continue;
        };
        let title = entry_obj
            .get("title")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string();
        let description = entry_obj
            .get("description")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_string();
        let content = if require_content {
            entry_obj
                .get("content")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string()
        } else {
            String::new()
        };
        if !title.trim().is_empty() && (!require_content || !content.trim().is_empty()) {
            map.insert(
                locale.to_string(),
                PostTranslation {
                    title,
                    description,
                    content,
                },
            );
        }
    }
    map
}

/// Gracefully decode a raw JSONB `translations` value into a normalized `PostTranslations` map
/// without panicking on empty objects, unknown locales, or malformed legacy shapes.
pub fn decode_translations_json(raw: &Value) -> PostTranslations {
    decode_translations_json_with_options(raw, true)
}

/// Decode a summary JSONB `translations` projection (`{ title, description }` without `content`).
pub fn decode_summary_translations_json(raw: &Value) -> PostTranslations {
    decode_translations_json_with_options(raw, false)
}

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
    #[serde(rename = "defaultLocale", default = "default_post_locale")]
    pub default_locale: String,
    #[serde(default)]
    pub translations: PostTranslations,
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
    pub default_locale: String,
    pub translations: PostTranslations,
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
    #[serde(rename = "defaultLocale")]
    pub default_locale: String,
    #[serde(rename = "availableLocales")]
    pub available_locales: Vec<String>,
    pub translations: PostTranslations,
    #[serde(rename = "__v")]
    pub version: i32,
}

impl PostDoc {
    fn from_row_with_options(row: &Row, require_translation_content: bool) -> Self {
        let default_locale = row
            .try_get::<_, String>("default_locale")
            .ok()
            .and_then(|raw| normalize_post_locale(&raw))
            .unwrap_or(DEFAULT_POST_LOCALE)
            .to_string();
        let translations = row
            .try_get::<_, Json<Value>>("translations")
            .map(|json| {
                if require_translation_content {
                    decode_translations_json(&json.0)
                } else {
                    decode_summary_translations_json(&json.0)
                }
            })
            .unwrap_or_default();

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
            default_locale,
            translations,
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

    /// Decode a PostgreSQL `posts` row into `PostDoc` without panicking.
    pub fn from_row(row: &Row) -> Self {
        Self::from_row_with_options(row, true)
    }

    /// Decode a lightweight summary PostgreSQL `posts` row (omitting `content`) without panicking.
    pub fn from_summary_row(row: &Row) -> Self {
        Self::from_row_with_options(row, false)
    }

    /// Return the normalized default locale (`"vi" | "en" | "ja"`), falling back to `"vi"`.
    pub fn effective_default_locale(&self) -> &'static str {
        normalize_post_locale(&self.default_locale).unwrap_or(DEFAULT_POST_LOCALE)
    }

    /// Return normalized supported translations, synthesizing the default locale entry from
    /// top-level `title`/`description`/`content` when absent (backward compatibility on legacy rows).
    pub fn effective_translations(&self) -> PostTranslations {
        let mut effective = PostTranslations::new();
        for (raw_locale, tr) in &self.translations {
            let Some(locale) = normalize_post_locale(raw_locale) else {
                continue;
            };
            if !tr.title.trim().is_empty() && !tr.content.trim().is_empty() {
                effective.insert(locale.to_string(), tr.clone());
            }
        }
        let default_locale = self.effective_default_locale();
        effective
            .entry(default_locale.to_string())
            .or_insert_with(|| PostTranslation {
                title: self.title.clone(),
                description: self.description.clone(),
                content: self.content.clone(),
            });
        effective
    }

    /// Return the canonically ordered (`["vi", "en", "ja"]`) subset of available locales.
    pub fn available_locales(&self) -> Vec<String> {
        let effective = self.effective_translations();
        SUPPORTED_POST_LOCALES
            .iter()
            .filter(|&&loc| effective.contains_key(loc))
            .map(|&loc| loc.to_string())
            .collect()
    }

    /// Build the `POST /api/Posts` (`201`) response JSON struct emitting UUID on `id`, `_id`, and `post_id`.
    pub fn to_create_json(&self) -> PostCreateJson {
        let default_locale = self.effective_default_locale().to_string();
        let available_locales = self.available_locales();
        let translations = self.effective_translations();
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
            default_locale,
            available_locales,
            translations,
            version: self.version,
        }
    }

    fn effective_summary_translations(&self) -> PostTranslations {
        let mut effective = PostTranslations::new();
        for (raw_locale, tr) in &self.translations {
            let Some(locale) = normalize_post_locale(raw_locale) else {
                continue;
            };
            if !tr.title.trim().is_empty() {
                effective.insert(
                    locale.to_string(),
                    PostTranslation {
                        title: tr.title.clone(),
                        description: tr.description.clone(),
                        content: String::new(),
                    },
                );
            }
        }
        let default_locale = self.effective_default_locale();
        effective
            .entry(default_locale.to_string())
            .or_insert_with(|| PostTranslation {
                title: self.title.clone(),
                description: self.description.clone(),
                content: String::new(),
            });
        effective
    }

    /// Build a `GET /api/Posts*` read JSON object with configurable content inclusion.
    ///
    /// - `include_content == true`: top-level `content` and each locale's `{ title, description, content }` are included.
    /// - `include_content == false`: top-level `content` is `""` and each locale entry has `{ title, description }`.
    pub fn to_read_json_with_options(&self, include_content: bool) -> Value {
        let id_str = self.id.to_string();
        let default_locale = self.effective_default_locale().to_string();
        let effective = if include_content {
            self.effective_translations()
        } else {
            self.effective_summary_translations()
        };
        let available_locales: Vec<Value> = SUPPORTED_POST_LOCALES
            .iter()
            .filter(|&&loc| effective.contains_key(loc))
            .map(|&loc| Value::String(loc.to_string()))
            .collect();

        let mut translations_map = Map::new();
        for (locale, tr) in &effective {
            let mut tr_map = Map::new();
            tr_map.insert("title".to_string(), Value::String(tr.title.clone()));
            tr_map.insert(
                "description".to_string(),
                Value::String(tr.description.clone()),
            );
            if include_content {
                tr_map.insert("content".to_string(), Value::String(tr.content.clone()));
            }
            translations_map.insert(locale.clone(), Value::Object(tr_map));
        }

        let mut map = Map::new();
        map.insert("id".to_string(), Value::String(id_str.clone()));
        map.insert("_id".to_string(), Value::String(id_str.clone()));
        if let Some(uid) = self.user_id {
            map.insert("user_id".to_string(), Value::String(uid.to_string()));
        }
        map.insert("title".to_string(), Value::String(self.title.clone()));
        let top_content = if include_content {
            self.content.clone()
        } else {
            String::new()
        };
        map.insert("content".to_string(), Value::String(top_content));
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
        map.insert("defaultLocale".to_string(), Value::String(default_locale));
        map.insert(
            "availableLocales".to_string(),
            Value::Array(available_locales),
        );
        map.insert("translations".to_string(), Value::Object(translations_map));
        map.insert("__v".to_string(), Value::from(self.version));
        Value::Object(map)
    }

    /// Build the full `GET /api/Posts/:slug` read JSON object (including `content` in each translation).
    pub fn to_read_json(&self) -> Value {
        self.to_read_json_with_options(true)
    }

    /// Build the compact list JSON object (`translations` carries `{ title, description }` without `content`).
    pub fn to_list_json(&self) -> Value {
        self.to_read_json_with_options(false)
    }

    /// Insert a new post record into PostgreSQL `posts`.
    pub async fn insert(&self, pool: &PgPool) -> Result<(), AppError> {
        let client = pool.get().await?;
        let default_locale = self.effective_default_locale();
        let translations = self.effective_translations();
        let translations_json = Json(&translations);
        client
            .execute(
                "INSERT INTO posts ( \
                    id, user_id, title, content, description, image, \
                    categories, slug, default_locale, translations, \
                    deleted, deleted_at, created_at, updated_at, version \
                 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)",
                &[
                    &self.id,
                    &self.user_id,
                    &self.title,
                    &self.content,
                    &self.description,
                    &self.image,
                    &self.categories,
                    &self.slug,
                    &default_locale,
                    &translations_json,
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

    /// Count active (non-deleted) posts via the partial index.
    async fn count_active_client(client: &impl GenericClient) -> Result<usize, AppError> {
        let row = client
            .query_one(
                "SELECT COUNT(*)::BIGINT FROM posts WHERE deleted = FALSE",
                &[],
            )
            .await?;
        let count: i64 = row.try_get(0).unwrap_or(0);
        Ok(usize::try_from(count).unwrap_or(0))
    }

    /// Count active (non-deleted) posts.
    pub async fn count_active(pool: &PgPool) -> Result<usize, AppError> {
        let client = pool.get().await?;
        Self::count_active_client(&client).await
    }

    /// List active (non-deleted) post summaries (omitting giant `content` and stripping `translations.*.content`),
    /// optionally bounded by SQL `LIMIT` and `OFFSET`.
    pub async fn list_active_summaries(
        pool: &PgPool,
        limit_offset: Option<(i64, i64)>,
    ) -> Result<Vec<Self>, AppError> {
        let rows = match limit_offset {
            Some((limit, _)) if limit <= 0 => return Ok(Vec::new()),
            Some((limit, offset)) => {
                let clamped_offset = offset.max(0);
                let client = pool.get().await?;
                let sql = format!(
                    "SELECT {POST_SUMMARY_SELECT_COLUMNS} FROM posts \
                     WHERE deleted = FALSE \
                     ORDER BY created_at DESC, id DESC \
                     LIMIT $1 OFFSET $2"
                );
                client.query(&sql, &[&limit, &clamped_offset]).await?
            }
            None => {
                let client = pool.get().await?;
                let sql = format!(
                    "SELECT {POST_SUMMARY_SELECT_COLUMNS} FROM posts \
                     WHERE deleted = FALSE \
                     ORDER BY created_at DESC, id DESC"
                );
                client.query(&sql, &[]).await?
            }
        };
        Ok(rows.iter().map(Self::from_summary_row).collect())
    }

    /// List one SQL-paginated page of active post summaries together with exact `total_posts`
    /// using `COUNT(*) OVER()` (1 query on non-empty pages, single-client count fallback when out-of-range).
    pub async fn list_active_summaries_page(
        pool: &PgPool,
        limit: i64,
        offset: i64,
    ) -> Result<(Vec<Self>, usize), AppError> {
        let client = pool.get().await?;
        if limit <= 0 {
            let total = Self::count_active_client(&client).await?;
            return Ok((Vec::new(), total));
        }
        let clamped_offset = offset.max(0);
        let sql = format!(
            "SELECT {POST_SUMMARY_SELECT_COLUMNS}, COUNT(*) OVER()::BIGINT AS total_count \
             FROM posts \
             WHERE deleted = FALSE \
             ORDER BY created_at DESC, id DESC \
             LIMIT $1 OFFSET $2"
        );
        let rows = client.query(&sql, &[&limit, &clamped_offset]).await?;
        if let Some(first) = rows.first() {
            let total_i64: i64 = first.try_get("total_count").unwrap_or(0);
            let total = usize::try_from(total_i64).unwrap_or(rows.len());
            let docs = rows.iter().map(Self::from_summary_row).collect();
            Ok((docs, total))
        } else {
            let total = Self::count_active_client(&client).await?;
            Ok((Vec::new(), total))
        }
    }

    /// List all active (non-deleted) posts sorted newest-first (`created_at DESC, id DESC`).
    #[allow(dead_code)]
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

    /// Find an active (non-deleted) post summary by UUID `id`, exact `slug`, or normalized `slug`
    /// using an existing checked-out client (omits `content` and strips `translations.*.content`).
    pub async fn find_active_summary_by_id_or_slug_client(
        client: &impl GenericClient,
        raw: &str,
    ) -> Result<Option<Self>, AppError> {
        let row =
            query_active_post_row_by_id_or_slug(client, POST_SUMMARY_SELECT_COLUMNS, raw).await?;
        Ok(row.as_ref().map(Self::from_summary_row))
    }

    /// Find an active (non-deleted) post summary by UUID `id`, exact `slug`, or normalized `slug`.
    pub async fn find_active_summary_by_id_or_slug(
        pool: &PgPool,
        raw: &str,
    ) -> Result<Option<Self>, AppError> {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return Ok(None);
        }
        let client = pool.get().await?;
        Self::find_active_summary_by_id_or_slug_client(&client, trimmed).await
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
        let client = pool.get().await?;
        let row =
            query_active_post_row_by_id_or_slug(&client, POST_SELECT_COLUMNS, trimmed).await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Find a single post by UUID `id` (regardless of soft-delete status).
    #[allow(dead_code)]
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

    /// List up to `limit` active (non-deleted) post summaries authored by `user_id`, newest-first.
    pub async fn list_active_summaries_by_user(
        pool: &PgPool,
        user_id: Uuid,
        limit: i64,
    ) -> Result<Vec<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {POST_SUMMARY_SELECT_COLUMNS} FROM posts \
             WHERE user_id = $1 AND deleted = FALSE \
             ORDER BY created_at DESC, id DESC \
             LIMIT $2"
        );
        let rows = client.query(&sql, &[&user_id, &limit]).await?;
        Ok(rows.iter().map(Self::from_summary_row).collect())
    }

    /// List all active (non-deleted) post summaries authored by `user_id` (capped at `MAX_MY_POSTS_LIMIT`).
    pub async fn list_all_active_summaries_by_user(
        pool: &PgPool,
        user_id: Uuid,
    ) -> Result<Vec<Self>, AppError> {
        Self::list_active_summaries_by_user(pool, user_id, MAX_MY_POSTS_LIMIT).await
    }

    /// List up to `limit` active (non-deleted) posts authored by `user_id`, newest-first.
    #[allow(dead_code)]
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
    #[allow(dead_code)]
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
        let default_locale =
            normalize_post_locale(&input.default_locale).unwrap_or(DEFAULT_POST_LOCALE);
        let translations_json = Json(&input.translations);
        let sql = format!(
            "UPDATE posts SET \
                title = $3, \
                content = $4, \
                description = $5, \
                image = $6, \
                categories = $7, \
                default_locale = $8, \
                translations = $9, \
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
                    &default_locale,
                    &translations_json,
                ],
            )
            .await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Soft-delete an active post owned by `user_id`.
    /// Returns the updated (deleted) `PostDoc`, or `None` if not found / not owned / already deleted.
    pub async fn soft_delete_by_id_and_user(
        pool: &PgPool,
        id: Uuid,
        user_id: Uuid,
    ) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "UPDATE posts SET \
                deleted = TRUE, \
                deleted_at = NOW(), \
                updated_at = NOW(), \
                version = version + 1 \
             WHERE id = $1 AND user_id = $2 AND deleted = FALSE \
             RETURNING {POST_SELECT_COLUMNS}"
        );
        let row = client.query_opt(&sql, &[&id, &user_id]).await?;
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
    use serde_json::json;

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
                default_locale: DEFAULT_POST_LOCALE.into(),
                translations: PostTranslations::new(),
                deleted: false,
                deleted_at: None,
                created_at: dt,
                updated_at: dt,
                version: 0,
            };
            assert_eq!(
                serde_json::to_string(&doc.to_create_json()).ok().as_deref(),
                Some(
                    r#"{"user_id":"550e8400-e29b-41d4-a716-446655440001","title":"T","content":"C","description":"D","image":"I","categories":["Rust"],"id":"550e8400-e29b-41d4-a716-446655440011","_id":"550e8400-e29b-41d4-a716-446655440011","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"t","post_id":"550e8400-e29b-41d4-a716-446655440011","defaultLocale":"vi","availableLocales":["vi"],"translations":{"vi":{"title":"T","description":"D","content":"C"}},"__v":0}"#
                )
            );
            assert_eq!(
                serde_json::to_string(&doc.to_read_json()).ok().as_deref(),
                Some(
                    r#"{"id":"550e8400-e29b-41d4-a716-446655440011","_id":"550e8400-e29b-41d4-a716-446655440011","user_id":"550e8400-e29b-41d4-a716-446655440001","title":"T","content":"C","description":"D","image":"I","categories":["Rust"],"deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"t","post_id":"550e8400-e29b-41d4-a716-446655440011","defaultLocale":"vi","availableLocales":["vi"],"translations":{"vi":{"title":"T","description":"D","content":"C"}},"__v":0}"#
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
                    r#"{"id":"550e8400-e29b-41d4-a716-446655440011","_id":"550e8400-e29b-41d4-a716-446655440011","user_id":"550e8400-e29b-41d4-a716-446655440001","title":"T","content":"C","description":"D","image":"I","categories":["Rust"],"deleted":true,"deletedAt":"2025-12-02T16:59:26.000Z","createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"t","post_id":"550e8400-e29b-41d4-a716-446655440011","defaultLocale":"vi","availableLocales":["vi"],"translations":{"vi":{"title":"T","description":"D","content":"C"}},"__v":0}"#
                )
            );
        }
    }

    #[test]
    fn list_json_omits_translation_content_while_read_json_includes_it() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let mut translations = PostTranslations::new();
        translations.insert(
            "ja".to_string(),
            PostTranslation {
                title: "Rust入門".into(),
                description: "初心者向けガイド".into(),
                content: "<p>日本語の本文</p>".into(),
            },
        );
        translations.insert(
            "en".to_string(),
            PostTranslation {
                title: "Rust Intro".into(),
                description: "Beginner guide".into(),
                content: "<p>English body</p>".into(),
            },
        );
        translations.insert(
            "vi".to_string(),
            PostTranslation {
                title: "Nhập môn Rust".into(),
                description: "Hướng dẫn cơ bản".into(),
                content: "<p>Nội dung tiếng Việt</p>".into(),
            },
        );

        let doc = PostDoc {
            id: Uuid::from_u128(0x1111),
            user_id: Some(Uuid::from_u128(0x2222)),
            title: "Nhập môn Rust".into(),
            content: "<p>Nội dung tiếng Việt</p>".into(),
            description: "Hướng dẫn cơ bản".into(),
            image: "https://example.com/rust.png".into(),
            categories: vec!["Rust".into()],
            slug: "nhap-mon-rust".into(),
            default_locale: "vi".into(),
            translations,
            deleted: false,
            deleted_at: None,
            created_at: dt,
            updated_at: dt,
            version: 1,
        };

        assert_eq!(doc.available_locales(), vec!["vi", "en", "ja"]);

        let read_val = doc.to_read_json();
        assert_eq!(read_val.get("defaultLocale"), Some(&json!("vi")));
        assert_eq!(
            read_val.get("availableLocales"),
            Some(&json!(["vi", "en", "ja"]))
        );
        assert_eq!(
            read_val.pointer("/translations/en/content"),
            Some(&json!("<p>English body</p>"))
        );
        assert_eq!(
            read_val.pointer("/translations/ja/content"),
            Some(&json!("<p>日本語の本文</p>"))
        );

        let list_val = doc.to_list_json();
        assert_eq!(list_val.get("content"), Some(&json!("")));
        assert_eq!(list_val.get("defaultLocale"), Some(&json!("vi")));
        assert_eq!(
            list_val.get("availableLocales"),
            Some(&json!(["vi", "en", "ja"]))
        );
        assert_eq!(
            list_val.pointer("/translations/en"),
            Some(&json!({
                "title": "Rust Intro",
                "description": "Beginner guide"
            }))
        );
        assert_eq!(
            list_val.pointer("/translations/ja"),
            Some(&json!({
                "title": "Rust入門",
                "description": "初心者向けガイド"
            }))
        );
        assert!(list_val.pointer("/translations/vi/content").is_none());
        assert!(list_val.pointer("/translations/en/content").is_none());
        assert!(list_val.pointer("/translations/ja/content").is_none());

        // Summary-projected rows (with empty `content` and SQL-stripped `translations.*.content`)
        // must still preserve all available locales and emit `"content": ""`.
        let summary_translations = decode_summary_translations_json(&json!({
            "vi": { "title": "Nhập môn Rust", "description": "Hướng dẫn cơ bản" },
            "en": { "title": "Rust Intro", "description": "Beginner guide" },
            "ja": { "title": "Rust入門", "description": "初心者向けガイド" }
        }));
        let summary_doc = PostDoc {
            content: String::new(),
            translations: summary_translations,
            ..doc
        };
        let summary_list_val = summary_doc.to_list_json();
        assert_eq!(summary_list_val.get("content"), Some(&json!("")));
        assert_eq!(
            summary_list_val.get("availableLocales"),
            Some(&json!(["vi", "en", "ja"]))
        );
        assert_eq!(
            summary_list_val.pointer("/translations/en"),
            Some(&json!({
                "title": "Rust Intro",
                "description": "Beginner guide"
            }))
        );
    }

    #[test]
    fn decode_translations_and_legacy_synthesis_handle_malformed_or_empty_jsonb() {
        // Empty, non-object, unknown locales, and malformed entries never panic.
        assert!(decode_translations_json(&json!({})).is_empty());
        assert!(decode_translations_json(&json!(null)).is_empty());
        assert!(decode_translations_json(&json!(["unexpected"])).is_empty());

        let decoded = decode_translations_json(&json!({
            "EN": { "title": "English", "description": "Summary", "content": "<p>Body</p>" },
            "fr": { "title": "French", "description": "Ignored", "content": "<p>Ignored</p>" },
            "ja": "malformed-string",
            "vi": { "title": "", "description": "Empty", "content": "" }
        }));
        assert_eq!(decoded.len(), 1);
        assert_eq!(
            decoded.get("en"),
            Some(&PostTranslation {
                title: "English".into(),
                description: "Summary".into(),
                content: "<p>Body</p>".into(),
            })
        );

        // Legacy PostDoc with unknown default_locale and empty translations synthesizes `vi`.
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let legacy = PostDoc {
            id: Uuid::from_u128(0x3333),
            user_id: None,
            title: "Legacy Title".into(),
            content: "<p>Legacy Content</p>".into(),
            description: "Legacy Desc".into(),
            image: String::new(),
            categories: vec![],
            slug: "legacy-title".into(),
            default_locale: "unknown".into(),
            translations: PostTranslations::new(),
            deleted: false,
            deleted_at: None,
            created_at: dt,
            updated_at: dt,
            version: 0,
        };
        assert_eq!(legacy.effective_default_locale(), "vi");
        assert_eq!(legacy.available_locales(), vec!["vi"]);
        assert_eq!(
            legacy.effective_translations().get("vi"),
            Some(&PostTranslation {
                title: "Legacy Title".into(),
                description: "Legacy Desc".into(),
                content: "<p>Legacy Content</p>".into(),
            })
        );
    }

    #[tokio::test]
    async fn post_meta_projection_and_empty_lookup_short_circuit() {
        let meta = PostMeta {
            id: Uuid::from_u128(0x4444),
            slug: "lightweight-post".to_string(),
            user_id: Some(Uuid::from_u128(0x5555)),
            title: "Lightweight Post".to_string(),
        };
        assert_eq!(meta.slug, "lightweight-post");
        assert_eq!(meta.title, "Lightweight Post");
        assert_eq!(meta.user_id, Some(Uuid::from_u128(0x5555)));

        // Empty or whitespace-only post refs must return Ok(None) without touching PostgreSQL.
        let pool = crate::units::util::db::create_lazy_pool(
            "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1",
        );
        assert!(pool.is_ok());
        if let Ok(pool) = pool {
            assert_eq!(
                PostMeta::find_active_by_id_or_slug(&pool, "   ").await.ok(),
                Some(None)
            );
            assert_eq!(
                PostDoc::list_active_summaries(&pool, Some((0, 0)))
                    .await
                    .ok()
                    .map(|v| v.len()),
                Some(0)
            );
        }
    }
}
