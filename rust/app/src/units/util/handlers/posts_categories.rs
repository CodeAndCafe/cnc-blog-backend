//! `/api/Posts*` and `/api/Categories/:slug` handlers (`PostsController.js`, `CategoryController.js`).

use std::collections::{HashMap, HashSet};
use std::ops::Range;

use axum::Router;
use axum::extract::{Path, RawQuery, State};
use axum::http::{HeaderMap, Method, StatusCode, header};
use axum::response::Response;
use axum::routing::get;
use chrono::Utc;
use serde::Serialize;
use serde_json::{Map, Value};
use util_rs::port::is_js_whitespace;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::{
    AppError, AppJson, CACHE_CONTROL_PRIVATE_NO_STORE, CACHE_CONTROL_PUBLIC_SWR, express_json,
    with_cache_control,
};
use super::super::middleware::auth::{AuthUser, extract_bearer_token, verify_jwt};
use super::super::models::cv::sanitize_text_or_html;
use super::super::models::post::{
    DEFAULT_POST_LOCALE, PostCreateJson, PostDoc, PostTranslation, PostTranslations,
    PostUpdateInput, normalize_post_locale,
};
use super::super::models::slug::generate_post_slug;
use super::super::models::user::{UserDoc, sanitize_image_url};
use super::super::models::{generate_uuid, js_f64_to_json};
use super::super::state::AppState;

const MAX_POST_TITLE_CHARS: usize = 300;
const MAX_POST_DESCRIPTION_CHARS: usize = 1_000;
const MAX_POST_CONTENT_CHARS: usize = 500_000;
const MAX_POST_CATEGORIES: usize = 20;
const MAX_CATEGORY_CHARS: usize = 60;
const MAX_DATA_URI_IMAGE_BYTES: usize = 1_500_000;

/// Register `/api/posts`, `/api/posts/{slug}`, `/api/me/posts`, and `/api/categories/{slug}`.
pub fn routes() -> Router<AppState> {
    Router::new()
        .route("/api/posts", get(list_posts).post(create_post))
        .route(
            "/api/posts/{slug}",
            get(post_detail)
                .put(update_post)
                .patch(update_post)
                .delete(delete_post),
        )
        .route("/api/me/posts", get(list_my_posts))
        .route("/api/categories/{slug}", get(list_categories))
}

#[derive(Debug, Serialize)]
struct PostsListResponse {
    posts: Vec<Value>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct PaginatedPostsResponse {
    posts: Vec<Value>,
    total_posts: usize,
    total_page: Value,
    current_page: Value,
}

#[derive(Debug, Serialize)]
struct CreatePostResponse {
    message: &'static str,
    post: PostCreateJson,
}

#[derive(Debug, Serialize)]
struct UpdatePostResponse {
    message: &'static str,
    post: Value,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct DeletePostResponse {
    message: &'static str,
    deleted: bool,
    post_id: Uuid,
    slug: String,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct PostAuthorProfileJson {
    id: Uuid,
    username: String,
    full_name: String,
    avatar_url: String,
}

impl PostAuthorProfileJson {
    fn from_user(user: &UserDoc) -> Self {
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

fn optional_viewer_id(headers: &HeaderMap, secret: &str) -> Option<Uuid> {
    headers
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok())
        .and_then(|raw| extract_bearer_token(Some(raw)))
        .and_then(|tok| verify_jwt(tok, secret).ok())
        .map(|u| u.id)
}

fn public_or_private_cache_control(headers: &HeaderMap, viewer_id: Option<Uuid>) -> &'static str {
    if viewer_id.is_some() || headers.contains_key(header::AUTHORIZATION) {
        CACHE_CONTROL_PRIVATE_NO_STORE
    } else {
        CACHE_CONTROL_PUBLIC_SWR
    }
}

fn attach_author_profile_to_json_with_options(
    post: &PostDoc,
    authors: &HashMap<Uuid, PostAuthorProfileJson>,
    viewer_id: Option<Uuid>,
    include_translation_content: bool,
) -> Value {
    let mut val = if include_translation_content {
        post.to_read_json()
    } else {
        post.to_list_json()
    };
    let is_owner = viewer_id.is_some() && post.user_id == viewer_id;
    if let Value::Object(ref mut map) = val {
        if let Some(uid) = post.user_id
            && let Some(profile) = authors.get(&uid)
            && let Ok(profile_val) = serde_json::to_value(profile)
        {
            map.insert("authorProfile".to_string(), profile_val);
        }
        map.insert("isOwner".to_string(), Value::Bool(is_owner));
        map.insert("canEdit".to_string(), Value::Bool(is_owner));
    }
    val
}

#[cfg(test)]
fn attach_author_profile_to_json(
    post: &PostDoc,
    authors: &HashMap<Uuid, PostAuthorProfileJson>,
    viewer_id: Option<Uuid>,
) -> Value {
    attach_author_profile_to_json_with_options(post, authors, viewer_id, true)
}

async fn enrich_posts_with_authors(
    pool: &PgPool,
    docs: &[PostDoc],
    viewer_id: Option<Uuid>,
    include_translation_content: bool,
) -> Result<Vec<Value>, AppError> {
    let mut seen: HashSet<Uuid> = HashSet::new();
    let author_ids: Vec<Uuid> = docs
        .iter()
        .filter_map(|p| p.user_id)
        .filter(|id| seen.insert(*id))
        .collect();

    let users = UserDoc::find_by_ids(pool, &author_ids).await?;
    let authors: HashMap<Uuid, PostAuthorProfileJson> = users
        .iter()
        .map(|u| (u.id, PostAuthorProfileJson::from_user(u)))
        .collect();

    Ok(docs
        .iter()
        .map(|doc| {
            attach_author_profile_to_json_with_options(
                doc,
                &authors,
                viewer_id,
                include_translation_content,
            )
        })
        .collect())
}

/// Raw query parameter value matching Express 5 `querystring.parse` (`string | string[] | undefined`).
#[derive(Debug, Clone, PartialEq, Eq)]
enum JsQueryParam {
    Missing,
    Single(String),
    /// Duplicate query keys become a JS array (`len >= 2`), which is always truthy
    /// and coerces to `NaN` under `Number(arr)` (because `arr.join(",")` contains `,`).
    Multiple,
}

impl JsQueryParam {
    fn push(&mut self, value: String) {
        match self {
            Self::Missing => *self = Self::Single(value),
            Self::Single(_) | Self::Multiple => *self = Self::Multiple,
        }
    }

    fn is_truthy(&self) -> bool {
        match self {
            Self::Missing => false,
            Self::Single(s) => !s.is_empty(),
            Self::Multiple => true,
        }
    }

    fn to_js_number(&self) -> f64 {
        match self {
            Self::Missing | Self::Multiple => f64::NAN,
            Self::Single(s) => js_string_to_number(s),
        }
    }
}

#[derive(Debug, PartialEq)]
struct PaginationComputation {
    range: Range<usize>,
    total_posts: usize,
    total_page: Value,
    current_page: Value,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct CreatePostInput {
    title: String,
    content: String,
    description: String,
    image: String,
    categories: Vec<String>,
    default_locale: String,
    translations: PostTranslations,
}

/// Parse `pageNumber` and `pageSize` from the raw query string with Express 5 `querystring.parse` semantics.
fn parse_pagination_query(raw_query: Option<&str>) -> (JsQueryParam, JsQueryParam) {
    let mut page_number = JsQueryParam::Missing;
    let mut page_size = JsQueryParam::Missing;
    let Some(raw) = raw_query else {
        return (page_number, page_size);
    };
    for (key, value) in url::form_urlencoded::parse(raw.as_bytes()) {
        if key == "pageNumber" {
            page_number.push(value.into_owned());
        } else if key == "pageSize" {
            page_size.push(value.into_owned());
        }
    }
    (page_number, page_size)
}

fn parse_radix_int(digits: &str, radix: u32) -> f64 {
    if digits.is_empty() {
        return f64::NAN;
    }
    let valid = match radix {
        2 => digits.bytes().all(|b| matches!(b, b'0' | b'1')),
        8 => digits.bytes().all(|b| matches!(b, b'0'..=b'7')),
        16 => digits.bytes().all(|b| b.is_ascii_hexdigit()),
        _ => false,
    };
    if !valid {
        return f64::NAN;
    }
    if let Ok(v) = u128::from_str_radix(digits, radix) {
        return v as f64;
    }
    let base = f64::from(radix);
    let mut acc = 0.0_f64;
    for b in digits.bytes() {
        let digit = match b {
            b'0'..=b'9' => b - b'0',
            b'a'..=b'f' => b - b'a' + 10,
            b'A'..=b'F' => b - b'A' + 10,
            _ => return f64::NAN,
        };
        acc = acc * base + f64::from(digit);
    }
    acc
}

/// ECMA-262 `StringToNumber` (`Number(str)`) for query string pagination values.
fn js_string_to_number(s: &str) -> f64 {
    let trimmed = s.trim_matches(is_js_whitespace);
    if trimmed.is_empty() {
        return 0.0;
    }
    match trimmed {
        "Infinity" | "+Infinity" => return f64::INFINITY,
        "-Infinity" => return f64::NEG_INFINITY,
        _ => {}
    }
    if let Some(hex) = trimmed
        .strip_prefix("0x")
        .or_else(|| trimmed.strip_prefix("0X"))
    {
        return parse_radix_int(hex, 16);
    }
    if let Some(bin) = trimmed
        .strip_prefix("0b")
        .or_else(|| trimmed.strip_prefix("0B"))
    {
        return parse_radix_int(bin, 2);
    }
    if let Some(oct) = trimmed
        .strip_prefix("0o")
        .or_else(|| trimmed.strip_prefix("0O"))
    {
        return parse_radix_int(oct, 8);
    }
    // Reject Rust-only case-insensitive `"inf"`/`"infinity"`/`"nan"` spellings by restricting
    // decimal literals to ASCII digits, sign, decimal point, and exponent marker.
    if !trimmed
        .bytes()
        .all(|b| b.is_ascii_digit() || matches!(b, b'+' | b'-' | b'.' | b'e' | b'E'))
    {
        return f64::NAN;
    }
    trimmed.parse::<f64>().unwrap_or(f64::NAN)
}

/// ECMA-262 7.1.5 `ToIntegerOrInfinity` for an `f64` value (truncates toward zero, never `floor`).
fn js_to_integer_or_infinity(n: f64) -> f64 {
    if n.is_nan() || n == 0.0 {
        0.0
    } else if n.is_infinite() {
        n
    } else {
        n.trunc()
    }
}

/// ECMA-262 23.1.3.26 `Array.prototype.slice(start, end)` bounds on a slice of length `len`.
/// Never panics on negative, `NaN`, infinite, fractional, or inverted bounds.
fn js_slice_bounds(len: usize, start: f64, end: f64) -> Range<usize> {
    let len_f = len as f64;
    let resolve = |raw: f64| -> usize {
        let rel = js_to_integer_or_infinity(raw);
        if rel == f64::NEG_INFINITY {
            0
        } else if rel < 0.0 {
            let shifted = len_f + rel;
            if shifted <= 0.0 {
                0
            } else {
                (shifted as usize).min(len)
            }
        } else if rel >= len_f {
            len
        } else {
            (rel as usize).min(len)
        }
    };
    let k = resolve(start);
    let final_idx = resolve(end);
    if final_idx <= k { 0..0 } else { k..final_idx }
}

/// Compute `PostsController.js:11-25` pagination metadata if both `pageNumber` and `pageSize` are JS-truthy.
fn compute_pagination(
    total_items: usize,
    page_number: &JsQueryParam,
    page_size: &JsQueryParam,
) -> Option<PaginationComputation> {
    if !(page_number.is_truthy() && page_size.is_truthy()) {
        return None;
    }
    let current_page = page_number.to_js_number();
    let per_page = page_size.to_js_number();
    let total_page = (total_items as f64 / per_page).ceil();
    let start_index = (current_page - 1.0) * per_page;
    // CRITICAL parity: `startIndex + perPage` (NOT `currentPage * perPage`), which diverges on `1, Infinity`.
    let end_index = start_index + per_page;
    let range = js_slice_bounds(total_items, start_index, end_index);
    Some(PaginationComputation {
        range,
        total_posts: total_items,
        total_page: js_f64_to_json(total_page),
        current_page: js_f64_to_json(current_page),
    })
}

/// JS truthiness check for JSON request body values (`!title || !content || ...`).
fn is_js_truthy(val: &Value) -> bool {
    match val {
        Value::Null => false,
        Value::Bool(b) => *b,
        Value::Number(n) => {
            if let Some(i) = n.as_i64() {
                i != 0
            } else if let Some(u) = n.as_u64() {
                u != 0
            } else {
                n.as_f64().is_some_and(|f| f != 0.0 && !f.is_nan())
            }
        }
        Value::String(s) => !s.is_empty(),
        // Empty array `[]` and empty object `{}` are truthy in JavaScript.
        Value::Array(_) | Value::Object(_) => true,
    }
}

fn cast_mongoose_string(val: &Value, field: &str) -> Result<String, AppError> {
    match val {
        Value::String(s) => Ok(s.clone()),
        Value::Bool(b) => Ok(b.to_string()),
        Value::Number(n) => Ok(n.to_string()),
        other => Err(AppError::Internal(format!(
            "Post validation failed: {field}: Cast to string failed for value \"{other}\" at path \"{field}\""
        ))),
    }
}

fn cast_mongoose_string_array(val: &Value) -> Result<Vec<String>, AppError> {
    match val {
        Value::Array(items) => items
            .iter()
            .map(|item| cast_mongoose_string(item, "categories"))
            .collect(),
        Value::String(_) | Value::Bool(_) | Value::Number(_) => {
            Ok(vec![cast_mongoose_string(val, "categories")?])
        }
        other => Err(AppError::Internal(format!(
            "Post validation failed: categories: Cast to [string] failed for value \"{other}\" at path \"categories\""
        ))),
    }
}

fn parse_default_locale(map: &Map<String, Value>, fallback: &str) -> Result<String, AppError> {
    let raw_val = map
        .get("defaultLocale")
        .or_else(|| map.get("default_locale"))
        .filter(|v| !v.is_null());

    match raw_val {
        None => Ok(normalize_post_locale(fallback)
            .unwrap_or(DEFAULT_POST_LOCALE)
            .to_string()),
        Some(Value::String(s)) => match normalize_post_locale(s) {
            Some(loc) => Ok(loc.to_string()),
            None => Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "Invalid defaultLocale. Supported locales: vi, en, ja".to_string(),
            )),
        },
        Some(_) => Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Invalid defaultLocale. Supported locales: vi, en, ja".to_string(),
        )),
    }
}

fn extract_optional_translation_field(
    obj: &Map<String, Value>,
    locale: &str,
    field: &str,
) -> Result<String, AppError> {
    match obj.get(field) {
        None | Some(Value::Null) => Ok(String::new()),
        Some(val) => cast_update_string(val, &format!("translations.{locale}.{field}")),
    }
}

/// Validate and normalize an optional `translations` object for `vi`, `en`, and `ja`.
///
/// - Unknown locale keys are ignored.
/// - Completely empty locale entries (including Quill `<p><br></p>`) are omitted cleanly.
/// - Partially filled locale entries return `400 Bad Request`.
fn parse_translations_object(val: &Value) -> Result<PostTranslations, AppError> {
    let Some(map) = val.as_object() else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Invalid translations format".to_string(),
        ));
    };

    let mut parsed = PostTranslations::new();
    for (raw_locale, raw_entry) in map {
        let Some(locale) = normalize_post_locale(raw_locale) else {
            continue;
        };
        if raw_entry.is_null() {
            continue;
        }
        let Some(entry_obj) = raw_entry.as_object() else {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                format!("Invalid translation object for '{locale}'"),
            ));
        };

        let title: String = extract_optional_translation_field(entry_obj, locale, "title")?
            .trim()
            .chars()
            .take(MAX_POST_TITLE_CHARS)
            .collect();
        let description: String =
            extract_optional_translation_field(entry_obj, locale, "description")?
                .trim()
                .chars()
                .take(MAX_POST_DESCRIPTION_CHARS)
                .collect();
        let raw_content = extract_optional_translation_field(entry_obj, locale, "content")?;
        let content = sanitize_text_or_html(&raw_content, MAX_POST_CONTENT_CHARS);

        let title_empty = title.is_empty();
        let desc_empty = description.is_empty();
        let content_blank = is_blank_rich_html(&content);

        if title_empty && desc_empty && content_blank {
            continue;
        }
        if title_empty || desc_empty || content_blank {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                format!("Translation for '{locale}' requires title, description, and content"),
            ));
        }

        parsed.insert(
            locale.to_string(),
            PostTranslation {
                title,
                description,
                content,
            },
        );
    }

    Ok(parsed)
}

fn parse_create_post_input(body: &Value) -> Result<CreatePostInput, AppError> {
    let Some(map) = body.as_object() else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "All fields are required!".to_string(),
        ));
    };

    let default_locale = parse_default_locale(map, DEFAULT_POST_LOCALE)?;
    let has_translations = map.get("translations").is_some_and(|v| !v.is_null());
    let mut translations = match map.get("translations").filter(|v| !v.is_null()) {
        Some(val) => parse_translations_object(val)?,
        None => PostTranslations::new(),
    };

    let required = |field: &str| -> Option<&Value> { map.get(field).filter(|v| is_js_truthy(v)) };

    let (title, description, content) = if let Some(default_tr) = translations.get(&default_locale)
    {
        (
            default_tr.title.clone(),
            default_tr.description.clone(),
            default_tr.content.clone(),
        )
    } else {
        let (Some(title_val), Some(content_val), Some(desc_val)) = (
            required("title"),
            required("content"),
            required("description"),
        ) else {
            let msg = if has_translations {
                format!(
                    "Translation for '{default_locale}' requires title, description, and content"
                )
            } else {
                "All fields are required!".to_string()
            };
            return Err(AppError::StatusMessage(StatusCode::BAD_REQUEST, msg));
        };

        let title: String = cast_mongoose_string(title_val, "title")?
            .trim()
            .chars()
            .take(MAX_POST_TITLE_CHARS)
            .collect();
        let description: String = cast_mongoose_string(desc_val, "description")?
            .trim()
            .chars()
            .take(MAX_POST_DESCRIPTION_CHARS)
            .collect();
        let raw_content = cast_mongoose_string(content_val, "content")?;
        let content = sanitize_text_or_html(&raw_content, MAX_POST_CONTENT_CHARS);

        if title.is_empty() || description.is_empty() || is_blank_rich_html(&content) {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "All fields are required!".to_string(),
            ));
        }

        translations.insert(
            default_locale.clone(),
            PostTranslation {
                title: title.clone(),
                description: description.clone(),
                content: content.clone(),
            },
        );
        (title, description, content)
    };

    let (Some(image_val), Some(cats_val)) = (required("image"), required("categories")) else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "All fields are required!".to_string(),
        ));
    };

    Ok(CreatePostInput {
        title,
        content,
        description,
        image: cast_mongoose_string(image_val, "image")?,
        categories: cast_mongoose_string_array(cats_val)?,
        default_locale,
        translations,
    })
}

fn cast_update_string(val: &Value, field: &str) -> Result<String, AppError> {
    match val {
        Value::String(s) => Ok(s.clone()),
        Value::Bool(b) => Ok(b.to_string()),
        Value::Number(n) => Ok(n.to_string()),
        _ => Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            format!("Invalid value for {field}"),
        )),
    }
}

fn is_blank_rich_html(raw: &str) -> bool {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return true;
    }
    let compact: String = trimmed
        .chars()
        .filter(|c| !c.is_whitespace())
        .collect::<String>()
        .to_ascii_lowercase();
    matches!(
        compact.as_str(),
        "<p></p>" | "<p><br></p>" | "<p><br/></p>" | "<br>" | "<br/>" | "<p>&nbsp;</p>"
    )
}

fn has_dangerous_image_scheme(raw: &str) -> bool {
    let compact: String = raw
        .chars()
        .filter(|c| !c.is_ascii_whitespace() && !c.is_control())
        .collect::<String>()
        .to_ascii_lowercase();
    compact.starts_with("javascript:")
        || compact.starts_with("vbscript:")
        || compact.starts_with("data:text/html")
        || compact.starts_with("data:image/svg+xml")
}

fn is_safe_raster_data_uri(raw: &str) -> bool {
    if raw.len() > MAX_DATA_URI_IMAGE_BYTES || raw.chars().any(char::is_control) {
        return false;
    }
    let lower = raw.to_ascii_lowercase();
    let Some(prefix_len) = [
        "data:image/png;base64,",
        "data:image/jpeg;base64,",
        "data:image/jpg;base64,",
        "data:image/gif;base64,",
        "data:image/webp;base64,",
        "data:image/avif;base64,",
        "data:image/bmp;base64,",
    ]
    .iter()
    .find(|prefix| lower.starts_with(**prefix))
    .map(|prefix| prefix.len()) else {
        return false;
    };
    let payload = &raw[prefix_len..];
    !payload.trim().is_empty()
        && payload
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'+' | b'/' | b'=' | b' ' | b'\t'))
}

fn validate_post_image(raw: &str, existing_image: &str) -> Result<String, AppError> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Ok(String::new());
    }
    if trimmed.chars().any(char::is_control) || has_dangerous_image_scheme(trimmed) {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Invalid cover image URL".to_string(),
        ));
    }
    let sanitized = sanitize_image_url(trimmed);
    if !sanitized.is_empty() {
        return Ok(sanitized);
    }
    if is_safe_raster_data_uri(trimmed) {
        return Ok(trimmed.to_string());
    }
    // Preserve an unchanged legacy non-standard image string (e.g. relative filename) when editing text.
    if !existing_image.trim().is_empty() && trimmed == existing_image.trim() {
        return Ok(trimmed.to_string());
    }
    Err(AppError::StatusMessage(
        StatusCode::BAD_REQUEST,
        "Invalid cover image URL".to_string(),
    ))
}

fn parse_update_categories(val: &Value) -> Result<Vec<String>, AppError> {
    let raw_items: Vec<String> = match val {
        Value::Array(items) => {
            let mut out = Vec::with_capacity(items.len());
            for item in items {
                out.push(cast_update_string(item, "categories")?);
            }
            out
        }
        Value::String(_) | Value::Bool(_) | Value::Number(_) => {
            vec![cast_update_string(val, "categories")?]
        }
        _ => {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "Invalid categories format".to_string(),
            ));
        }
    };

    let mut cleaned: Vec<String> = Vec::with_capacity(raw_items.len().min(MAX_POST_CATEGORIES));
    for raw in raw_items {
        let tag: String = raw.trim().chars().take(MAX_CATEGORY_CHARS).collect();
        if !tag.is_empty() && !cleaned.iter().any(|c| c.eq_ignore_ascii_case(&tag)) {
            cleaned.push(tag);
            if cleaned.len() >= MAX_POST_CATEGORIES {
                break;
            }
        }
    }
    Ok(cleaned)
}

/// Validate and normalize `PUT`/`PATCH /api/posts/{id_or_slug}` body against `existing`.
/// Immutable fields (`id`, `_id`, `post_id`, `user_id`, `slug`, `createdAt`, `deleted`, `__v`) are ignored.
fn parse_update_post_input(
    body: &Value,
    existing: &PostDoc,
    is_patch: bool,
) -> Result<PostUpdateInput, AppError> {
    let Some(map) = body.as_object() else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Request body must be a JSON object".to_string(),
        ));
    };

    let existing_default_locale = existing.effective_default_locale();
    let default_locale = parse_default_locale(map, existing_default_locale)?;

    let (title, description, content, translations) =
        if let Some(translations_val) = map.get("translations").filter(|v| !v.is_null()) {
            let mut parsed_translations = parse_translations_object(translations_val)?;

            if !parsed_translations.contains_key(&default_locale) {
                let top_title = map.get("title").filter(|v| !v.is_null());
                let top_desc = map.get("description").filter(|v| !v.is_null());
                let top_content = map.get("content").filter(|v| !v.is_null());

                if top_title.is_some() || top_desc.is_some() || top_content.is_some() {
                    let (Some(title_val), Some(desc_val), Some(content_val)) =
                        (top_title, top_desc, top_content)
                    else {
                        return Err(AppError::StatusMessage(
                            StatusCode::BAD_REQUEST,
                            format!(
                                "Translation for '{default_locale}' requires title, description, and content"
                            ),
                        ));
                    };

                    let merged_title: String = cast_update_string(title_val, "title")?
                        .trim()
                        .chars()
                        .take(MAX_POST_TITLE_CHARS)
                        .collect();
                    let merged_desc: String = cast_update_string(desc_val, "description")?
                        .trim()
                        .chars()
                        .take(MAX_POST_DESCRIPTION_CHARS)
                        .collect();
                    let merged_content = sanitize_text_or_html(
                        &cast_update_string(content_val, "content")?,
                        MAX_POST_CONTENT_CHARS,
                    );

                    if merged_title.is_empty()
                        || merged_desc.is_empty()
                        || is_blank_rich_html(&merged_content)
                    {
                        return Err(AppError::StatusMessage(
                            StatusCode::BAD_REQUEST,
                            format!(
                                "Translation for '{default_locale}' requires title, description, and content"
                            ),
                        ));
                    }

                    parsed_translations.insert(
                        default_locale.clone(),
                        PostTranslation {
                            title: merged_title,
                            description: merged_desc,
                            content: merged_content,
                        },
                    );
                } else {
                    return Err(AppError::StatusMessage(
                        StatusCode::BAD_REQUEST,
                        format!(
                            "Translation for '{default_locale}' requires title, description, and content"
                        ),
                    ));
                }
            }

            let Some(default_tr) = parsed_translations.get(&default_locale) else {
                return Err(AppError::StatusMessage(
                    StatusCode::BAD_REQUEST,
                    format!(
                        "Translation for '{default_locale}' requires title, description, and content"
                    ),
                ));
            };
            (
                default_tr.title.clone(),
                default_tr.description.clone(),
                default_tr.content.clone(),
                parsed_translations,
            )
        } else {
            // Legacy update (no `translations` provided): preserve other existing locales and update
            // `translations[default_locale]` from the updated top-level fields.
            let mut preserved_translations = existing.effective_translations();
            let same_default = default_locale == existing_default_locale;
            let fallback_tr = if same_default {
                Some((
                    existing.title.as_str(),
                    existing.description.as_str(),
                    existing.content.as_str(),
                ))
            } else {
                preserved_translations.get(&default_locale).map(|tr| {
                    (
                        tr.title.as_str(),
                        tr.description.as_str(),
                        tr.content.as_str(),
                    )
                })
            };

            let title = match map.get("title").filter(|v| !v.is_null()) {
                Some(val) => {
                    let trimmed: String = cast_update_string(val, "title")?
                        .trim()
                        .chars()
                        .take(MAX_POST_TITLE_CHARS)
                        .collect();
                    if trimmed.is_empty() {
                        return Err(AppError::StatusMessage(
                            StatusCode::BAD_REQUEST,
                            "Title is required!".to_string(),
                        ));
                    }
                    trimmed
                }
                None if is_patch => match fallback_tr {
                    Some((t, _, _)) => t.to_string(),
                    None => {
                        return Err(AppError::StatusMessage(
                            StatusCode::BAD_REQUEST,
                            format!(
                                "Translation for '{default_locale}' requires title, description, and content"
                            ),
                        ));
                    }
                },
                None => {
                    return Err(AppError::StatusMessage(
                        StatusCode::BAD_REQUEST,
                        "Title, description, and content are required!".to_string(),
                    ));
                }
            };

            let description = match map.get("description").filter(|v| !v.is_null()) {
                Some(val) => {
                    let trimmed: String = cast_update_string(val, "description")?
                        .trim()
                        .chars()
                        .take(MAX_POST_DESCRIPTION_CHARS)
                        .collect();
                    if trimmed.is_empty() {
                        return Err(AppError::StatusMessage(
                            StatusCode::BAD_REQUEST,
                            "Description is required!".to_string(),
                        ));
                    }
                    trimmed
                }
                None if is_patch => match fallback_tr {
                    Some((_, d, _)) => d.to_string(),
                    None => {
                        return Err(AppError::StatusMessage(
                            StatusCode::BAD_REQUEST,
                            format!(
                                "Translation for '{default_locale}' requires title, description, and content"
                            ),
                        ));
                    }
                },
                None => {
                    return Err(AppError::StatusMessage(
                        StatusCode::BAD_REQUEST,
                        "Title, description, and content are required!".to_string(),
                    ));
                }
            };

            let content = match map.get("content").filter(|v| !v.is_null()) {
                Some(val) => {
                    let raw = cast_update_string(val, "content")?;
                    let sanitized = sanitize_text_or_html(&raw, MAX_POST_CONTENT_CHARS);
                    if is_blank_rich_html(&sanitized) {
                        return Err(AppError::StatusMessage(
                            StatusCode::BAD_REQUEST,
                            "Content is required!".to_string(),
                        ));
                    }
                    sanitized
                }
                None if is_patch => match fallback_tr {
                    Some((_, _, c)) => c.to_string(),
                    None => {
                        return Err(AppError::StatusMessage(
                            StatusCode::BAD_REQUEST,
                            format!(
                                "Translation for '{default_locale}' requires title, description, and content"
                            ),
                        ));
                    }
                },
                None => {
                    return Err(AppError::StatusMessage(
                        StatusCode::BAD_REQUEST,
                        "Title, description, and content are required!".to_string(),
                    ));
                }
            };

            preserved_translations.insert(
                default_locale.clone(),
                PostTranslation {
                    title: title.clone(),
                    description: description.clone(),
                    content: content.clone(),
                },
            );
            (title, description, content, preserved_translations)
        };

    let image = match map.get("image").filter(|v| !v.is_null()) {
        Some(val) => {
            let raw = cast_update_string(val, "image")?;
            validate_post_image(&raw, &existing.image)?
        }
        None => existing.image.clone(),
    };

    let categories = match map.get("categories").filter(|v| !v.is_null()) {
        Some(val) => parse_update_categories(val)?,
        None => existing.categories.clone(),
    };

    Ok(PostUpdateInput {
        title,
        content,
        description,
        image,
        categories,
        default_locale,
        translations,
    })
}

/// Fast-path SQL `LIMIT`/`OFFSET` extraction for standard positive finite pagination queries
/// (`current_page >= 1 && per_page > 0`), preserving exact ECMA-262 `Array.prototype.slice` semantics.
fn compute_fast_sql_page_bounds(
    page_number: &JsQueryParam,
    page_size: &JsQueryParam,
) -> Option<(i64, i64, f64, f64)> {
    if !(page_number.is_truthy() && page_size.is_truthy()) {
        return None;
    }
    let current_page = page_number.to_js_number();
    let per_page = page_size.to_js_number();
    if !(current_page.is_finite() && per_page.is_finite() && current_page >= 1.0 && per_page > 0.0)
    {
        return None;
    }
    let start_f = js_to_integer_or_infinity((current_page - 1.0) * per_page);
    let end_f = js_to_integer_or_infinity((current_page - 1.0) * per_page + per_page);
    if start_f.is_finite()
        && end_f.is_finite()
        && start_f >= 0.0
        && end_f >= start_f
        && end_f <= i64::MAX as f64
    {
        let offset = start_f as i64;
        let limit = (end_f as i64).saturating_sub(offset);
        Some((limit, offset, current_page, per_page))
    } else {
        None
    }
}

/// `GET /api/Posts` (`PostsController.js:7-34`).
async fn list_posts(
    State(state): State<AppState>,
    headers: HeaderMap,
    RawQuery(raw_query): RawQuery,
) -> Result<Response, AppError> {
    let (page_number, page_size) = parse_pagination_query(raw_query.as_deref());
    let viewer_id = optional_viewer_id(&headers, &state.config.access_token_secret);
    let cache_control = public_or_private_cache_control(&headers, viewer_id);

    if let Some((limit, offset, current_page, per_page)) =
        compute_fast_sql_page_bounds(&page_number, &page_size)
    {
        let (docs, total_posts) =
            PostDoc::list_active_summaries_page(&state.db, limit, offset).await?;
        let posts = enrich_posts_with_authors(&state.db, &docs, viewer_id, false).await?;
        let total_page = js_f64_to_json((total_posts as f64 / per_page).ceil());
        let resp = PaginatedPostsResponse {
            posts,
            total_posts,
            total_page,
            current_page: js_f64_to_json(current_page),
        };
        return Ok(with_cache_control(
            express_json(StatusCode::OK, &resp),
            cache_control,
        ));
    }

    if page_number.is_truthy() && page_size.is_truthy() {
        let total_posts = PostDoc::count_active(&state.db).await?;
        if let Some(page) = compute_pagination(total_posts, &page_number, &page_size) {
            let docs = if page.range.is_empty() {
                Vec::new()
            } else {
                let limit = i64::try_from(page.range.len()).unwrap_or(i64::MAX);
                let offset = i64::try_from(page.range.start).unwrap_or(i64::MAX);
                PostDoc::list_active_summaries(&state.db, Some((limit, offset))).await?
            };
            let posts = enrich_posts_with_authors(&state.db, &docs, viewer_id, false).await?;
            let resp = PaginatedPostsResponse {
                posts,
                total_posts: page.total_posts,
                total_page: page.total_page,
                current_page: page.current_page,
            };
            return Ok(with_cache_control(
                express_json(StatusCode::OK, &resp),
                cache_control,
            ));
        }
    }

    let docs = PostDoc::list_active_summaries(&state.db, None).await?;
    let posts = enrich_posts_with_authors(&state.db, &docs, viewer_id, false).await?;
    let resp = PostsListResponse { posts };
    Ok(with_cache_control(
        express_json(StatusCode::OK, &resp),
        cache_control,
    ))
}

/// `GET /api/Posts/:slug` (`PostsController.js:37-49`), resolving by UUID `id`, exact `slug`, or normalized `slug`.
async fn post_detail(
    State(state): State<AppState>,
    headers: HeaderMap,
    Path(slug): Path<String>,
) -> Result<Response, AppError> {
    let post_doc = PostDoc::find_active_by_id_or_slug(&state.db, &slug).await?;

    let Some(post) = post_doc else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found!".to_string(),
        ));
    };

    let viewer_id = optional_viewer_id(&headers, &state.config.access_token_secret);
    let cache_control = public_or_private_cache_control(&headers, viewer_id);
    let enriched = enrich_posts_with_authors(&state.db, &[post], viewer_id, true).await?;
    let json = enriched.into_iter().next().unwrap_or(Value::Null);
    Ok(with_cache_control(
        express_json(StatusCode::OK, &json),
        cache_control,
    ))
}

/// `GET /api/me/posts` (authenticated): list all active post summaries authored by the logged-in user.
async fn list_my_posts(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
) -> Result<Response, AppError> {
    let docs = PostDoc::list_all_active_summaries_by_user(&state.db, auth_user.id).await?;
    let posts = enrich_posts_with_authors(&state.db, &docs, Some(auth_user.id), false).await?;
    Ok(with_cache_control(
        express_json(StatusCode::OK, &PostsListResponse { posts }),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// `PUT`/`PATCH /api/Posts/:slug` (authenticated owner only): update an existing post while keeping `slug` immutable.
async fn update_post(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    method: Method,
    Path(post_ref): Path<String>,
    AppJson(body): AppJson<Value>,
) -> Result<Response, AppError> {
    let Some(existing) = PostDoc::find_active_by_id_or_slug(&state.db, &post_ref).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found!".to_string(),
        ));
    };

    if existing.user_id != Some(auth_user.id) {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You are not authorized to edit this post".to_string(),
        ));
    }

    let is_patch = method == Method::PATCH;
    let input = parse_update_post_input(&body, &existing, is_patch)?;

    let Some(updated) =
        PostDoc::update_active_by_id_and_user(&state.db, existing.id, auth_user.id, &input).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found!".to_string(),
        ));
    };

    let enriched = enrich_posts_with_authors(&state.db, &[updated], Some(auth_user.id), true)
        .await?;
    let post = enriched.into_iter().next().unwrap_or(Value::Null);
    Ok(express_json(
        StatusCode::OK,
        &UpdatePostResponse {
            message: "Post updated successfully",
            post,
        },
    ))
}

/// `DELETE /api/Posts/:slug` (authenticated owner only): soft-delete an active post by UUID or slug.
async fn delete_post(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(post_ref): Path<String>,
) -> Result<Response, AppError> {
    let Some(existing) = PostDoc::find_active_by_id_or_slug(&state.db, &post_ref).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found!".to_string(),
        ));
    };

    if existing.user_id != Some(auth_user.id) {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You can only delete your own posts".to_string(),
        ));
    }

    let Some(deleted) =
        PostDoc::soft_delete_by_id_and_user(&state.db, existing.id, auth_user.id).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found!".to_string(),
        ));
    };

    Ok(express_json(
        StatusCode::OK,
        &DeletePostResponse {
            message: "Post deleted successfully",
            deleted: true,
            post_id: deleted.id,
            slug: deleted.slug,
        },
    ))
}

/// `POST /api/Posts` (`PostsController.js:51-75`).
async fn create_post(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    AppJson(body): AppJson<Value>,
) -> Result<Response, AppError> {
    let input = parse_create_post_input(&body)?;
    let post_id = generate_uuid();
    let mut slug = generate_post_slug(&input.title);
    if slug.is_empty() {
        for fallback_loc in ["en", "vi", "ja"] {
            if let Some(tr) = input.translations.get(fallback_loc) {
                let candidate = generate_post_slug(&tr.title);
                if !candidate.is_empty() {
                    slug = candidate;
                    break;
                }
            }
        }
        if slug.is_empty() {
            let short = post_id.simple().to_string();
            slug = format!("post-{}", short.get(..8).unwrap_or(&short));
        }
    }
    let now = Utc::now();

    let post_doc = PostDoc {
        id: post_id,
        user_id: Some(auth_user.id),
        title: input.title,
        content: input.content,
        description: input.description,
        image: input.image,
        categories: input.categories,
        slug,
        default_locale: input.default_locale,
        translations: input.translations,
        deleted: false,
        deleted_at: None,
        created_at: now,
        updated_at: now,
        version: 0,
    };

    PostDoc::insert(&post_doc, &state.db).await?;

    let resp = CreatePostResponse {
        message: "Post created successfully",
        post: post_doc.to_create_json(),
    };
    Ok(express_json(StatusCode::CREATED, &resp))
}

/// `GET /api/Categories/:slug` (`CategoryController.js:5-15`).
///
/// Preserves exact `mongoose-delete` parity: `Model.distinct` is not overridden, so no
/// `deleted = FALSE` filter is applied, and all sibling categories from matching
/// posts are returned directly from PostgreSQL.
async fn list_categories(
    State(state): State<AppState>,
    Path(slug): Path<String>,
) -> Result<Response, AppError> {
    let categories = PostDoc::distinct_matching_categories(&state.db, &slug).await?;
    Ok(express_json(StatusCode::OK, &categories))
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::response::IntoResponse;
    use serde_json::json;

    #[test]
    fn parse_pagination_query_handles_single_empty_encoded_and_duplicate_keys() {
        assert_eq!(
            parse_pagination_query(None),
            (JsQueryParam::Missing, JsQueryParam::Missing)
        );
        assert_eq!(
            parse_pagination_query(Some("pageNumber=1&pageSize=2")),
            (
                JsQueryParam::Single("1".to_string()),
                JsQueryParam::Single("2".to_string())
            )
        );
        assert_eq!(
            parse_pagination_query(Some("pageNumber=&pageSize=2")),
            (
                JsQueryParam::Single(String::new()),
                JsQueryParam::Single("2".to_string())
            )
        );
        assert_eq!(
            parse_pagination_query(Some("pageNumber=+&pageSize=2")),
            (
                JsQueryParam::Single(" ".to_string()),
                JsQueryParam::Single("2".to_string())
            )
        );
        assert_eq!(
            parse_pagination_query(Some("pageNumber=1&pageNumber=2&pageSize=2")),
            (
                JsQueryParam::Multiple,
                JsQueryParam::Single("2".to_string())
            )
        );
        // Duplicate empty params still form a 2-element JS array (truthy, Number -> NaN).
        let (pn, ps) = parse_pagination_query(Some("pageNumber=&pageNumber=&pageSize=2"));
        assert!(pn.is_truthy());
        assert!(pn.to_js_number().is_nan());
        assert!(ps.is_truthy());
    }

    #[test]
    fn js_string_to_number_matches_ecma262_edge_cases() {
        assert_eq!(js_string_to_number(""), 0.0);
        assert_eq!(js_string_to_number("  \t\u{FEFF}\u{00A0} "), 0.0);
        assert_eq!(js_string_to_number("42"), 42.0);
        assert_eq!(js_string_to_number("-1.9"), -1.9);
        assert_eq!(js_string_to_number("1e3"), 1000.0);
        assert_eq!(js_string_to_number("Infinity"), f64::INFINITY);
        assert_eq!(js_string_to_number("+Infinity"), f64::INFINITY);
        assert_eq!(js_string_to_number("-Infinity"), f64::NEG_INFINITY);
        assert_eq!(js_string_to_number("0x10"), 16.0);
        assert_eq!(js_string_to_number("0Xff"), 255.0);
        assert_eq!(js_string_to_number("0b101"), 5.0);
        assert_eq!(js_string_to_number("0o10"), 8.0);

        // Spellings Rust parses or JS rejects MUST produce NaN.
        assert!(js_string_to_number("inf").is_nan());
        assert!(js_string_to_number("infinity").is_nan());
        assert!(js_string_to_number("-inf").is_nan());
        assert!(js_string_to_number("NaN").is_nan());
        assert!(js_string_to_number("nan").is_nan());
        assert!(js_string_to_number("-0x10").is_nan());
        assert!(js_string_to_number("+0x10").is_nan());
        assert!(js_string_to_number("0x").is_nan());
        assert!(js_string_to_number("0b2").is_nan());
        assert!(js_string_to_number("0o8").is_nan());
        assert!(js_string_to_number("abc").is_nan());
    }

    #[test]
    fn pagination_matches_all_node_empirical_parity_cases() {
        let items = ["p0", "p1", "p2", "p3", "p4"];

        // Unpaginated branches (missing or empty string).
        assert!(
            compute_pagination(items.len(), &JsQueryParam::Missing, &JsQueryParam::Missing)
                .is_none()
        );
        assert!(
            compute_pagination(
                items.len(),
                &JsQueryParam::Single(String::new()),
                &JsQueryParam::Single("2".to_string()),
            )
            .is_none()
        );

        let check = |len: usize,
                     pn: JsQueryParam,
                     ps: JsQueryParam,
                     expected_slice: &[&str],
                     expected_total_page: Value,
                     expected_current_page: Value| {
            let res = compute_pagination(len, &pn, &ps);
            assert!(
                res.is_some(),
                "expected paginated branch for {pn:?}, {ps:?}"
            );
            if let Some(p) = res {
                let slice: Vec<&str> = items[..len][p.range].to_vec();
                assert_eq!(slice, expected_slice, "slice mismatch for {pn:?}, {ps:?}");
                assert_eq!(p.total_posts, len);
                assert_eq!(
                    p.total_page, expected_total_page,
                    "totalPage mismatch for {pn:?}, {ps:?}"
                );
                assert_eq!(
                    p.current_page, expected_current_page,
                    "currentPage mismatch for {pn:?}, {ps:?}"
                );
            }
        };

        let s = |v: &str| JsQueryParam::Single(v.to_string());
        check(5, s("1"), s("2"), &["p0", "p1"], json!(3), json!(1));
        check(5, s("4"), s("2"), &[], json!(3), json!(4));
        check(5, s("0"), s("2"), &[], json!(3), json!(0));
        check(5, s("-1"), s("2"), &["p1", "p2"], json!(3), json!(-1));
        check(5, s("-2"), s("2"), &["p0"], json!(3), json!(-2));
        check(5, s("1"), s("-2"), &["p0", "p1", "p2"], json!(-2), json!(1));
        check(5, s("2"), s("-2"), &[], json!(-2), json!(2));
        check(5, s("1"), s("0"), &[], Value::Null, json!(1));
        check(0, s("1"), s("0"), &[], Value::Null, json!(1));
        check(5, s("abc"), s("2"), &[], json!(3), Value::Null);
        check(5, s(" "), s("2"), &[], json!(3), json!(0));
        check(5, s("1.9"), s("2"), &["p1", "p2"], json!(3), json!(1.9));
        check(5, s("0.5"), s("10"), &items, json!(1), json!(0.5));
        check(5, s("1"), s("Infinity"), &[], json!(0), json!(1));
        check(
            5,
            JsQueryParam::Multiple,
            s("2"),
            &[],
            json!(3),
            Value::Null,
        );
    }

    #[test]
    fn js_slice_bounds_truncates_negative_fractions_toward_zero() {
        // Verified Node: [0,1,2,3,4].slice(-1.9, 4) === [] (trunc(-1.9) == -1 -> index 4).
        assert_eq!(js_slice_bounds(5, -1.9, 4.0), 0..0);
        assert_eq!(js_slice_bounds(5, f64::NEG_INFINITY, f64::INFINITY), 0..5);
        assert_eq!(js_slice_bounds(0, -10.0, 10.0), 0..0);
    }

    #[test]
    fn paginated_and_unpaginated_responses_preserve_exact_key_order() {
        let paginated = PaginatedPostsResponse {
            posts: vec![],
            total_posts: 3,
            total_page: js_f64_to_json(1.0),
            current_page: js_f64_to_json(99.0),
        };
        assert_eq!(
            serde_json::to_string(&paginated).ok().as_deref(),
            Some(r#"{"posts":[],"totalPosts":3,"totalPage":1,"currentPage":99}"#)
        );

        let unpaginated = PostsListResponse { posts: vec![] };
        assert_eq!(
            serde_json::to_string(&unpaginated).ok().as_deref(),
            Some(r#"{"posts":[]}"#)
        );
    }

    #[test]
    fn parse_create_post_input_enforces_js_truthiness_and_casts_fields() {
        // Missing fields -> 400
        let err = parse_create_post_input(&json!({ "title": "Missing Content" }));
        assert!(err.is_err());
        if let Err(e) = err {
            assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
        }

        // Empty string / null / false / 0 are falsy in JS -> 400
        for falsy in [json!(""), Value::Null, json!(false), json!(0)] {
            let body = json!({
                "title": falsy,
                "content": "c",
                "description": "d",
                "image": "i",
                "categories": ["Rust"]
            });
            assert!(parse_create_post_input(&body).is_err());
        }

        // Empty array `[]` IS truthy in JS!
        let empty_cats = json!({
            "title": "T",
            "content": "C",
            "description": "D",
            "image": "I",
            "categories": []
        });
        assert_eq!(
            parse_create_post_input(&empty_cats).ok(),
            Some(CreatePostInput {
                title: "T".to_string(),
                content: "C".to_string(),
                description: "D".to_string(),
                image: "I".to_string(),
                categories: vec![],
                default_locale: "vi".to_string(),
                translations: PostTranslations::from([(
                    "vi".to_string(),
                    PostTranslation {
                        title: "T".to_string(),
                        description: "D".to_string(),
                        content: "C".to_string(),
                    },
                )]),
            })
        );

        // Full Vietnamese payload (case 026).
        let vi_body = json!({
            "title": "Học Lập Trình Rust Cơ Bản",
            "content": "<p>Nội dung bài viết Rust</p>",
            "description": "Hướng dẫn Rust cho người mới",
            "image": "https://example.com/rust.png",
            "categories": ["Rust", "Backend"]
        });
        assert_eq!(
            parse_create_post_input(&vi_body).ok(),
            Some(CreatePostInput {
                title: "Học Lập Trình Rust Cơ Bản".to_string(),
                content: "<p>Nội dung bài viết Rust</p>".to_string(),
                description: "Hướng dẫn Rust cho người mới".to_string(),
                image: "https://example.com/rust.png".to_string(),
                categories: vec!["Rust".to_string(), "Backend".to_string()],
                default_locale: "vi".to_string(),
                translations: PostTranslations::from([(
                    "vi".to_string(),
                    PostTranslation {
                        title: "Học Lập Trình Rust Cơ Bản".to_string(),
                        description: "Hướng dẫn Rust cho người mới".to_string(),
                        content: "<p>Nội dung bài viết Rust</p>".to_string(),
                    },
                )]),
            })
        );
    }

    #[test]
    fn create_post_response_matches_recorded_201_json_key_order_and_slugs() {
        use uuid::Uuid;

        let dt = chrono::DateTime::from_timestamp_millis(1_764_694_766_000);
        let post_uuid = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0026);
        let user_uuid = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0001);
        assert!(dt.is_some());
        if let Some(dt) = dt {
            let title = "Café & Rust 🚀 — 100% Fast!";
            let post_doc = PostDoc {
                id: post_uuid,
                user_id: Some(user_uuid),
                title: title.to_string(),
                content: "<p>Unicode & emoji trap</p>".to_string(),
                description: "Non-ASCII symbols test".to_string(),
                image: "https://example.com/cafe.png".to_string(),
                categories: vec!["Café".to_string(), "Performance".to_string()],
                slug: generate_post_slug(title),
                default_locale: DEFAULT_POST_LOCALE.to_string(),
                translations: PostTranslations::new(),
                deleted: false,
                deleted_at: None,
                created_at: dt,
                updated_at: dt,
                version: 0,
            };
            let resp = CreatePostResponse {
                message: "Post created successfully",
                post: post_doc.to_create_json(),
            };
            assert_eq!(
                serde_json::to_string(&resp).ok().as_deref(),
                Some(
                    r#"{"message":"Post created successfully","post":{"user_id":"550e8400-e29b-41d4-a716-446655440001","title":"Café & Rust 🚀 — 100% Fast!","content":"<p>Unicode & emoji trap</p>","description":"Non-ASCII symbols test","image":"https://example.com/cafe.png","categories":["Café","Performance"],"id":"550e8400-e29b-41d4-a716-446655440026","_id":"550e8400-e29b-41d4-a716-446655440026","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"cafe-rust-100-fast","post_id":"550e8400-e29b-41d4-a716-446655440026","defaultLocale":"vi","availableLocales":["vi"],"translations":{"vi":{"title":"Café & Rust 🚀 — 100% Fast!","description":"Non-ASCII symbols test","content":"<p>Unicode & emoji trap</p>"}},"__v":0}}"#
                )
            );
        }
    }

    #[test]
    fn detail_slug_normalization_uses_util_rs_port_and_matches_recorded_cases() {
        use util_rs::port::format_slug_str;

        assert_eq!(
            format_slug_str("Học Lập Trình Rust Cơ Bản"),
            "hoc-lap-trinh-rust-co-ban"
        );
        assert_eq!(
            format_slug_str("Bài Viết Đọc Ghi MongoDB"),
            "bai-viet-doc-ghi-mongodb"
        );
        assert_eq!(
            format_slug_str("Café & Rust 🚀 — 100% Fast!"),
            "cafe-rust-100-fast"
        );
    }

    fn sample_existing_post(owner: Option<Uuid>) -> PostDoc {
        let dt = chrono::DateTime::from_timestamp_millis(1_764_694_766_000)
            .unwrap_or(chrono::DateTime::UNIX_EPOCH);
        PostDoc {
            id: Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0099),
            user_id: owner,
            title: "Original Post Title".to_string(),
            content: "<p>Original body</p>".to_string(),
            description: "Original summary".to_string(),
            image: "https://api.codeandcafe.com/images/cover.png".to_string(),
            categories: vec!["Rust".to_string(), "Backend".to_string()],
            slug: "original-post-title".to_string(),
            default_locale: DEFAULT_POST_LOCALE.to_string(),
            translations: PostTranslations::new(),
            deleted: false,
            deleted_at: None,
            created_at: dt,
            updated_at: dt,
            version: 0,
        }
    }

    #[test]
    fn parse_update_post_input_handles_put_patch_sanitization_and_immutable_fields() {
        let owner = Uuid::from_u128(1);
        let existing = sample_existing_post(Some(owner));

        // 1. PUT requires title, description, content; preserves image/categories if omitted; strips XSS.
        let put_ok = parse_update_post_input(
            &json!({
                "title": "  Updated Post Title  ",
                "description": "  Updated description  ",
                "content": "<h2>Hello</h2><p>Body</p><script>alert(1)</script><img src=\"https://example.com/a.png\" onerror=\"alert(2)\">",
                "slug": "hijacked-slug",
                "user_id": Uuid::from_u128(999).to_string(),
                "deleted": true,
                "status": 1
            }),
            &existing,
            false,
        );
        assert!(put_ok.is_ok());
        if let Ok(parsed) = put_ok {
            assert_eq!(parsed.title, "Updated Post Title");
            assert_eq!(parsed.description, "Updated description");
            assert!(parsed.content.contains("<h2>Hello</h2>"));
            assert!(!parsed.content.to_ascii_lowercase().contains("<script"));
            assert!(!parsed.content.to_ascii_lowercase().contains("onerror"));
            assert_eq!(parsed.image, existing.image);
            assert_eq!(parsed.categories, existing.categories);
        }

        // 2. PUT rejects missing required fields or Quill empty placeholder `<p><br></p>`.
        for bad_put in [
            json!({ "title": "Only title" }),
            json!({ "title": "T", "description": "D", "content": "<p><br></p>" }),
            json!({ "title": "   ", "description": "D", "content": "<p>Body</p>" }),
            json!({ "title": "T", "description": "", "content": "<p>Body</p>" }),
            json!(["not-an-object"]),
        ] {
            let err = parse_update_post_input(&bad_put, &existing, false);
            assert!(err.is_err(), "expected PUT 400 for {bad_put}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }

        // 3. PATCH allows partial updates, keeping omitted fields from existing post, deduping categories.
        let patch_ok = parse_update_post_input(
            &json!({
                "title": "Patched Title",
                "categories": [" Rust ", "rust", "", "Axum", "AXUM"]
            }),
            &existing,
            true,
        );
        assert_eq!(
            patch_ok.ok(),
            Some(PostUpdateInput {
                title: "Patched Title".to_string(),
                content: existing.content.clone(),
                description: existing.description.clone(),
                image: existing.image.clone(),
                categories: vec!["Rust".to_string(), "Axum".to_string()],
                default_locale: "vi".to_string(),
                translations: PostTranslations::from([(
                    "vi".to_string(),
                    PostTranslation {
                        title: "Patched Title".to_string(),
                        description: existing.description.clone(),
                        content: existing.content.clone(),
                    },
                )]),
            })
        );

        // 4. PATCH still rejects explicitly empty title/content or dangerous image URLs.
        for bad_patch in [
            json!({ "title": "   " }),
            json!({ "content": "<p> <br /> </p>" }),
            json!({ "image": "javascript:alert(1)" }),
            json!({ "image": "data:image/svg+xml,<svg onload=alert(1)/>" }),
            json!({ "image": "//evil.example.com/x.png" }),
            json!({ "categories": { "bad": true } }),
        ] {
            let err = parse_update_post_input(&bad_patch, &existing, true);
            assert!(err.is_err(), "expected PATCH 400 for {bad_patch}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }

        // 5. Safe raster data URI and relative `/images/...` and empty string are accepted for `image`.
        for valid_img in [
            "https://api.codeandcafe.com/images/new.webp",
            "/images/local.png",
            "data:image/png;base64,iVBORw0KGgo=",
            "",
        ] {
            let ok = parse_update_post_input(&json!({ "image": valid_img }), &existing, true);
            assert!(ok.is_ok(), "expected valid image {valid_img:?}");
            assert_eq!(ok.ok().map(|p| p.image).as_deref(), Some(valid_img));
        }

        // 6. Legacy post with non-standard image string keeps it unchanged when editing text.
        let mut legacy = sample_existing_post(Some(owner));
        legacy.image = "legacy-cover.jpg".to_string();
        let legacy_ok = parse_update_post_input(
            &json!({
                "title": "Updated Legacy Title",
                "description": "Updated Legacy Desc",
                "content": "<p>Updated Legacy Content</p>",
                "image": "legacy-cover.jpg"
            }),
            &legacy,
            false,
        );
        assert!(legacy_ok.is_ok());
        assert_eq!(
            legacy_ok.ok().map(|p| p.image).as_deref(),
            Some("legacy-cover.jpg")
        );
    }

    #[test]
    fn attach_author_profile_sets_viewer_aware_is_owner_and_can_edit() {
        let owner = Uuid::from_u128(10);
        let other = Uuid::from_u128(20);
        let post = sample_existing_post(Some(owner));
        let orphan = sample_existing_post(None);
        let authors = HashMap::from([(
            owner,
            PostAuthorProfileJson {
                id: owner,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: "https://example.com/avatar.png".to_string(),
            },
        )]);

        let as_owner = attach_author_profile_to_json(&post, &authors, Some(owner));
        assert_eq!(as_owner.get("isOwner"), Some(&json!(true)));
        assert_eq!(as_owner.get("canEdit"), Some(&json!(true)));
        assert_eq!(
            as_owner.pointer("/authorProfile/username"),
            Some(&json!("hieulm"))
        );

        let as_other = attach_author_profile_to_json(&post, &authors, Some(other));
        assert_eq!(as_other.get("isOwner"), Some(&json!(false)));
        assert_eq!(as_other.get("canEdit"), Some(&json!(false)));

        let as_anon = attach_author_profile_to_json(&post, &authors, None);
        assert_eq!(as_anon.get("isOwner"), Some(&json!(false)));
        assert_eq!(as_anon.get("canEdit"), Some(&json!(false)));

        // NULL-owner posts must NEVER report isOwner/canEdit = true for any viewer.
        let orphan_view = attach_author_profile_to_json(&orphan, &authors, Some(owner));
        assert_eq!(orphan_view.get("isOwner"), Some(&json!(false)));
        assert_eq!(orphan_view.get("canEdit"), Some(&json!(false)));
    }

    #[test]
    fn multilingual_create_parses_1_2_3_locales_sanitizes_xss_and_omits_empty_tabs() {
        // 1-locale create omitting top-level title/description/content (mirrored from translations[defaultLocale]).
        let one_locale = parse_create_post_input(&json!({
            "defaultLocale": "en",
            "translations": {
                "en": {
                    "title": "  Building with Rust  ",
                    "description": "  Clean backend guide  ",
                    "content": "<h2>Intro</h2><p>Fast &amp; safe</p><script>alert(1)</script><img src=\"https://example.com/x.png\" onerror=\"alert(2)\">"
                },
                "ja": { "title": "", "description": "  ", "content": "<p><br></p>" },
                "fr": { "title": "Ignored", "description": "Ignored", "content": "<p>Ignored</p>" }
            },
            "image": "https://example.com/cover.png",
            "categories": ["Rust"]
        }));
        assert!(one_locale.is_ok(), "1-locale create failed: {one_locale:?}");
        if let Ok(parsed) = one_locale {
            assert_eq!(parsed.default_locale, "en");
            assert_eq!(parsed.title, "Building with Rust");
            assert_eq!(parsed.description, "Clean backend guide");
            assert!(parsed.content.contains("<h2>Intro</h2>"));
            assert!(!parsed.content.to_ascii_lowercase().contains("<script"));
            assert!(!parsed.content.to_ascii_lowercase().contains("onerror"));
            assert_eq!(parsed.translations.len(), 1);
            assert!(parsed.translations.contains_key("en"));
            assert!(!parsed.translations.contains_key("ja"));
            assert!(!parsed.translations.contains_key("fr"));
        }

        // 2-locale create merging top-level default locale with secondary translation.
        let two_locale = parse_create_post_input(&json!({
            "defaultLocale": "vi",
            "title": "Bài viết tiếng Việt",
            "description": "Mô tả tiếng Việt",
            "content": "<p>Nội dung tiếng Việt</p>",
            "translations": {
                "en": {
                    "title": "English Version",
                    "description": "English summary",
                    "content": "<p>English body</p>"
                }
            },
            "image": "https://example.com/cover.png",
            "categories": ["Rust"]
        }));
        assert!(two_locale.is_ok(), "2-locale create failed: {two_locale:?}");
        if let Ok(parsed) = two_locale {
            assert_eq!(parsed.default_locale, "vi");
            assert_eq!(parsed.translations.len(), 2);
            assert_eq!(
                parsed.translations.get("vi").map(|t| t.title.as_str()),
                Some("Bài viết tiếng Việt")
            );
            assert_eq!(
                parsed.translations.get("en").map(|t| t.title.as_str()),
                Some("English Version")
            );
        }

        // 3-locale create with all supported locales (`vi`, `en`, `ja`).
        let three_locale = parse_create_post_input(&json!({
            "defaultLocale": "ja",
            "translations": {
                "vi": {
                    "title": "Tiêu đề VI",
                    "description": "Mô tả VI",
                    "content": "<p>Nội dung VI</p>"
                },
                "en": {
                    "title": "Title EN",
                    "description": "Desc EN",
                    "content": "<p>Body EN</p>"
                },
                "ja": {
                    "title": "日本語タイトル",
                    "description": "日本語の概要",
                    "content": "<p>日本語の本文</p><script>evil()</script>"
                }
            },
            "image": "https://example.com/cover.png",
            "categories": ["Rust", "i18n"]
        }));
        assert!(
            three_locale.is_ok(),
            "3-locale create failed: {three_locale:?}"
        );
        if let Ok(parsed) = three_locale {
            assert_eq!(parsed.default_locale, "ja");
            assert_eq!(parsed.title, "日本語タイトル");
            assert_eq!(parsed.description, "日本語の概要");
            assert_eq!(parsed.content, "<p>日本語の本文</p>");
            assert_eq!(parsed.translations.len(), 3);
            assert_eq!(
                parsed.translations.get("ja").map(|t| t.content.as_str()),
                Some("<p>日本語の本文</p>")
            );
        }

        // Reject partial secondary locales, invalid defaultLocale, and XSS-only translation content with 400.
        for bad_payload in [
            json!({
                "defaultLocale": "vi",
                "translations": {
                    "vi": { "title": "VI", "description": "D", "content": "<p>C</p>" },
                    "en": { "title": "Half EN", "description": "", "content": "" }
                },
                "image": "https://example.com/cover.png",
                "categories": ["Rust"]
            }),
            json!({
                "defaultLocale": "vi",
                "translations": {
                    "vi": { "title": "VI", "description": "D", "content": "<p>C</p>" },
                    "ja": { "title": "JA", "description": "D", "content": "<p><br></p>" }
                },
                "image": "https://example.com/cover.png",
                "categories": ["Rust"]
            }),
            json!({
                "defaultLocale": "vi",
                "translations": {
                    "vi": { "title": "VI", "description": "D", "content": "<p>C</p>" },
                    "en": { "title": "EN", "description": "D", "content": "<script>alert(1)</script>" }
                },
                "image": "https://example.com/cover.png",
                "categories": ["Rust"]
            }),
            json!({
                "defaultLocale": "fr",
                "translations": {
                    "vi": { "title": "VI", "description": "D", "content": "<p>C</p>" }
                },
                "image": "https://example.com/cover.png",
                "categories": ["Rust"]
            }),
            json!({
                "defaultLocale": "en",
                "translations": {
                    "vi": { "title": "VI", "description": "D", "content": "<p>C</p>" }
                },
                "image": "https://example.com/cover.png",
                "categories": ["Rust"]
            }),
        ] {
            let err = parse_create_post_input(&bad_payload);
            assert!(err.is_err(), "expected 400 for {bad_payload}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }
    }

    #[test]
    fn multilingual_update_preserves_legacy_locales_and_validates_translations() {
        let owner = Uuid::from_u128(42);
        let mut existing = sample_existing_post(Some(owner));
        existing.default_locale = "vi".to_string();
        existing.translations = PostTranslations::from([
            (
                "vi".to_string(),
                PostTranslation {
                    title: "Original Post Title".to_string(),
                    description: "Original summary".to_string(),
                    content: "<p>Original body</p>".to_string(),
                },
            ),
            (
                "en".to_string(),
                PostTranslation {
                    title: "English Title".to_string(),
                    description: "English summary".to_string(),
                    content: "<p>English body</p>".to_string(),
                },
            ),
            (
                "ja".to_string(),
                PostTranslation {
                    title: "日本語タイトル".to_string(),
                    description: "日本語概要".to_string(),
                    content: "<p>日本語本文</p>".to_string(),
                },
            ),
        ]);

        // 1. Legacy PUT without `translations` updates default locale (`vi`) and preserves `en` & `ja`.
        let legacy_put = parse_update_post_input(
            &json!({
                "title": "Updated VI Title",
                "description": "Updated VI Desc",
                "content": "<p>Updated VI Body</p>"
            }),
            &existing,
            false,
        );
        assert!(legacy_put.is_ok(), "legacy PUT failed: {legacy_put:?}");
        if let Ok(parsed) = legacy_put {
            assert_eq!(parsed.default_locale, "vi");
            assert_eq!(parsed.title, "Updated VI Title");
            assert_eq!(parsed.translations.len(), 3);
            assert_eq!(
                parsed.translations.get("vi").map(|t| t.title.as_str()),
                Some("Updated VI Title")
            );
            assert_eq!(
                parsed.translations.get("en").map(|t| t.title.as_str()),
                Some("English Title")
            );
            assert_eq!(
                parsed.translations.get("ja").map(|t| t.title.as_str()),
                Some("日本語タイトル")
            );
        }

        // 2. Multilingual PUT switches defaultLocale to `en`, strips XSS in `ja`, and omits empty `vi`.
        let multi_put = parse_update_post_input(
            &json!({
                "defaultLocale": "en",
                "translations": {
                    "vi": { "title": "", "description": "", "content": "<p><br></p>" },
                    "en": {
                        "title": "New English Title",
                        "description": "New English Desc",
                        "content": "<p>Clean EN</p><img src=\"https://example.com/a.png\" onload=\"alert(1)\">"
                    },
                    "ja": {
                        "title": "新しいタイトル",
                        "description": "新しい概要",
                        "content": "<p>安全なHTML</p><script>alert('xss')</script>"
                    }
                }
            }),
            &existing,
            false,
        );
        assert!(multi_put.is_ok(), "multilingual PUT failed: {multi_put:?}");
        if let Ok(parsed) = multi_put {
            assert_eq!(parsed.default_locale, "en");
            assert_eq!(parsed.title, "New English Title");
            assert_eq!(parsed.description, "New English Desc");
            assert!(!parsed.content.to_ascii_lowercase().contains("onload"));
            assert_eq!(parsed.translations.len(), 2);
            assert!(!parsed.translations.contains_key("vi"));
            assert_eq!(
                parsed.translations.get("ja").map(|t| t.content.as_str()),
                Some("<p>安全なHTML</p>")
            );
        }

        // 3. PUT with `translations` missing `defaultLocale` merges top-level fields into `translations[defaultLocale]`.
        let merged_put = parse_update_post_input(
            &json!({
                "defaultLocale": "vi",
                "title": "Top VI Title",
                "description": "Top VI Desc",
                "content": "<p>Top VI Content</p>",
                "translations": {
                    "en": {
                        "title": "Secondary EN",
                        "description": "Secondary EN Desc",
                        "content": "<p>Secondary EN Body</p>"
                    }
                }
            }),
            &existing,
            false,
        );
        assert!(merged_put.is_ok(), "merged PUT failed: {merged_put:?}");
        if let Ok(parsed) = merged_put {
            assert_eq!(parsed.default_locale, "vi");
            assert_eq!(parsed.title, "Top VI Title");
            assert_eq!(parsed.translations.len(), 2);
            assert_eq!(
                parsed.translations.get("vi").map(|t| t.title.as_str()),
                Some("Top VI Title")
            );
            assert_eq!(
                parsed.translations.get("en").map(|t| t.title.as_str()),
                Some("Secondary EN")
            );
        }

        // 4. Reject partial secondary locale, invalid defaultLocale, or missing defaultLocale translation with 400.
        for bad_update in [
            json!({
                "defaultLocale": "vi",
                "translations": {
                    "vi": { "title": "VI", "description": "D", "content": "<p>C</p>" },
                    "en": { "title": "Partial EN", "description": "D", "content": "" }
                }
            }),
            json!({
                "defaultLocale": "de",
                "title": "T",
                "description": "D",
                "content": "<p>C</p>"
            }),
            json!({
                "defaultLocale": "ja",
                "translations": {
                    "vi": { "title": "VI", "description": "D", "content": "<p>C</p>" }
                }
            }),
        ] {
            let err = parse_update_post_input(&bad_update, &existing, false);
            assert!(err.is_err(), "expected 400 for {bad_update}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }

        // 5. List vs detail author-enriched JSON: list omits translation content, detail includes full content.
        let authors = HashMap::new();
        let list_json = attach_author_profile_to_json_with_options(&existing, &authors, None, false);
        assert_eq!(
            list_json.get("availableLocales"),
            Some(&json!(["vi", "en", "ja"]))
        );
        assert!(list_json.pointer("/translations/en/content").is_none());
        assert_eq!(
            list_json.pointer("/translations/en/title"),
            Some(&json!("English Title"))
        );

        let detail_json =
            attach_author_profile_to_json_with_options(&existing, &authors, None, true);
        assert_eq!(
            detail_json.pointer("/translations/en/content"),
            Some(&json!("<p>English body</p>"))
        );
        assert_eq!(
            detail_json.pointer("/translations/ja/content"),
            Some(&json!("<p>日本語本文</p>"))
        );
    }

    #[tokio::test]
    async fn post_edit_and_me_posts_routes_require_valid_jwt() {
        use std::path::PathBuf;
        use std::sync::Arc;
        use std::time::Instant;

        use axum::body::Body;
        use axum::http::Request;

        use crate::units::util::config::AppConfig;
        use crate::units::util::db::create_lazy_pool;
        use crate::units::util::middleware::routing::{ExpressApp, express_not_found_handler};
        use crate::units::util::realtime::RealtimeHub;
        use crate::units::util::state::{build_oidc_http_client, derive_cookie_key};

        let database_url =
            "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test".to_string();
        let Some(db) = create_lazy_pool(&database_url).ok() else {
            return;
        };
        let Some(http_client) = build_oidc_http_client().ok() else {
            return;
        };
        let config = Arc::new(AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url,
            access_token_secret: "post-edit-test-secret".to_string(),
            session_secret: "post-edit-session".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: PathBuf::from("src/images"),
            rauthy: None,
            livekit: None,
        });
        let state = AppState {
            cookie_key: derive_cookie_key(&config.session_secret),
            config,
            db,
            http_client,
            start_time: Instant::now(),
            images_dir: PathBuf::from("src/images"),
            realtime: RealtimeHub::new(),
        };
        let router = routes()
            .method_not_allowed_fallback(express_not_found_handler)
            .fallback(express_not_found_handler)
            .with_state(state);
        let app = ExpressApp::new(router, "http://localhost:3000".to_string());

        for (method, path) in [
            (Method::PUT, "/api/Posts/some-old-post"),
            (Method::PATCH, "/api/Posts/some-old-post"),
            (Method::DELETE, "/api/Posts/some-old-post"),
            (Method::GET, "/api/Me/Posts"),
        ] {
            if let Ok(req) = Request::builder()
                .method(method.clone())
                .uri(path)
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(
                    r#"{"title":"New","description":"D","content":"<p>C</p>"}"#,
                ))
            {
                let res = app.call(req).await;
                assert_eq!(
                    res.status(),
                    StatusCode::UNAUTHORIZED,
                    "expected 401 for unauthenticated {method} {path}"
                );
            }
        }
    }

    #[test]
    fn delete_post_response_serializes_exact_camel_case_json() {
        let post_id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_00ab);
        let resp = DeletePostResponse {
            message: "Post deleted successfully",
            deleted: true,
            post_id,
            slug: "rust-axum-guide".to_string(),
        };
        assert_eq!(
            serde_json::to_string(&resp).ok().as_deref(),
            Some(
                r#"{"message":"Post deleted successfully","deleted":true,"postId":"550e8400-e29b-41d4-a716-4466554400ab","slug":"rust-axum-guide"}"#
            )
        );
    }

    #[tokio::test]
    async fn delete_post_route_is_registered_case_insensitive_and_requires_jwt() {
        use std::path::PathBuf;
        use std::sync::Arc;
        use std::time::Instant;

        use axum::body::Body;
        use axum::http::Request;
        use tower::ServiceExt;

        use crate::units::util::config::AppConfig;
        use crate::units::util::db::create_lazy_pool;
        use crate::units::util::middleware::routing::{ExpressApp, express_not_found_handler};
        use crate::units::util::realtime::RealtimeHub;
        use crate::units::util::state::{build_oidc_http_client, derive_cookie_key};

        let database_url =
            "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test".to_string();
        let db = match create_lazy_pool(&database_url) {
            Ok(pool) => pool,
            Err(err) => panic!("failed to create lazy pool: {err}"),
        };
        let http_client = match build_oidc_http_client() {
            Ok(client) => client,
            Err(err) => panic!("failed to build OIDC HTTP client: {err}"),
        };
        let config = Arc::new(AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url,
            access_token_secret: "post-delete-test-secret".to_string(),
            session_secret: "post-delete-session".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: PathBuf::from("src/images"),
            rauthy: None,
            livekit: None,
        });
        let state = AppState {
            cookie_key: derive_cookie_key(&config.session_secret),
            config,
            db,
            http_client,
            start_time: Instant::now(),
            images_dir: PathBuf::from("src/images"),
            realtime: RealtimeHub::new(),
        };

        // Direct Axum router check (without Express fallback): unregistered method would return 405.
        let direct_router = routes().with_state(state.clone());
        let direct_req = match Request::builder()
            .method(Method::DELETE)
            .uri("/api/posts/my-article-slug")
            .body(Body::empty())
        {
            Ok(req) => req,
            Err(err) => panic!("failed to build direct DELETE request: {err}"),
        };
        let direct_res = match direct_router.oneshot(direct_req).await {
            Ok(res) => res,
            Err(err) => panic!("direct router oneshot failed: {err}"),
        };
        assert_eq!(
            direct_res.status(),
            StatusCode::UNAUTHORIZED,
            "expected 401 (not 405 Method Not Allowed) on DELETE /api/posts/{{slug}}"
        );

        // Full ExpressApp wrapper check: case-insensitive path + trailing slash + CORS preflight.
        let app = ExpressApp::new(
            routes()
                .method_not_allowed_fallback(express_not_found_handler)
                .fallback(express_not_found_handler)
                .with_state(state),
            "http://localhost:3000".to_string(),
        );

        for uri in [
            "/api/posts/My-Article-Slug",
            "/api/Posts/My-Article-Slug",
            "/api/POSTS/My-Article-Slug/",
        ] {
            let req = match Request::builder()
                .method(Method::DELETE)
                .uri(uri)
                .body(Body::empty())
            {
                Ok(r) => r,
                Err(err) => panic!("failed to build Express DELETE request for {uri}: {err}"),
            };
            let res = app.call(req).await;
            assert_eq!(
                res.status(),
                StatusCode::UNAUTHORIZED,
                "expected 401 on unauthenticated DELETE {uri}"
            );
        }

        let preflight = match Request::builder()
            .method(Method::OPTIONS)
            .uri("/api/Posts/My-Article-Slug")
            .header(header::ORIGIN, "http://localhost:3000")
            .header(header::ACCESS_CONTROL_REQUEST_METHOD, "DELETE")
            .header(header::ACCESS_CONTROL_REQUEST_HEADERS, "authorization")
            .body(Body::empty())
        {
            Ok(r) => r,
            Err(err) => panic!("failed to build OPTIONS preflight request: {err}"),
        };
        let preflight_res = app.call(preflight).await;
        assert_eq!(preflight_res.status(), StatusCode::NO_CONTENT);
        let allow_methods = preflight_res
            .headers()
            .get(header::ACCESS_CONTROL_ALLOW_METHODS)
            .and_then(|v| v.to_str().ok())
            .unwrap_or("");
        assert!(
            allow_methods.split(',').any(|m| m.trim() == "DELETE"),
            "expected DELETE in Access-Control-Allow-Methods, got {allow_methods:?}"
        );
    }

    #[test]
    fn fast_sql_pagination_bounds_match_js_pagination_and_cache_control_guards_auth() {
        let s = |v: &str| JsQueryParam::Single(v.to_string());
        assert_eq!(
            compute_fast_sql_page_bounds(&s("1"), &s("6")),
            Some((6, 0, 1.0, 6.0))
        );
        assert_eq!(
            compute_fast_sql_page_bounds(&s("2"), &s("6")),
            Some((6, 6, 2.0, 6.0))
        );
        assert_eq!(
            compute_fast_sql_page_bounds(&s("1.9"), &s("2")),
            Some((2, 1, 1.9, 2.0))
        );
        assert_eq!(
            compute_fast_sql_page_bounds(&s("1"), &s("0.5")),
            Some((0, 0, 1.0, 0.5))
        );
        // Non-positive, NaN, Infinity, or missing params fall back cleanly.
        assert!(compute_fast_sql_page_bounds(&s("0"), &s("6")).is_none());
        assert!(compute_fast_sql_page_bounds(&s("-1"), &s("6")).is_none());
        assert!(compute_fast_sql_page_bounds(&s("1"), &s("0")).is_none());
        assert!(compute_fast_sql_page_bounds(&s("1"), &s("Infinity")).is_none());
        assert!(compute_fast_sql_page_bounds(&s("abc"), &s("6")).is_none());
        assert!(compute_fast_sql_page_bounds(&JsQueryParam::Missing, &s("6")).is_none());

        let anon_headers = HeaderMap::new();
        assert_eq!(
            public_or_private_cache_control(&anon_headers, None),
            CACHE_CONTROL_PUBLIC_SWR
        );
        assert_eq!(
            public_or_private_cache_control(&anon_headers, Some(Uuid::from_u128(1))),
            CACHE_CONTROL_PRIVATE_NO_STORE
        );
        let mut auth_headers = HeaderMap::new();
        if let Ok(val) = axum::http::HeaderValue::from_str("Bearer fake.jwt") {
            auth_headers.insert(header::AUTHORIZATION, val);
        }
        assert_eq!(
            public_or_private_cache_control(&auth_headers, None),
            CACHE_CONTROL_PRIVATE_NO_STORE
        );
    }
}
