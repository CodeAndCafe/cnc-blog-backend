//! `/api/Posts*` and `/api/Categories/:slug` handlers (`PostsController.js`, `CategoryController.js`).

use std::collections::{HashMap, HashSet};
use std::ops::Range;

use axum::Router;
use axum::extract::{Path, RawQuery, State};
use axum::http::StatusCode;
use axum::response::Response;
use axum::routing::get;
use chrono::Utc;
use serde::Serialize;
use serde_json::Value;
use util_rs::port::{format_slug_str, is_js_whitespace};
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::{AppError, AppJson, express_json};
use super::super::middleware::auth::AuthUser;
use super::super::models::post::{PostCreateJson, PostDoc};
use super::super::models::slug::generate_post_slug;
use super::super::models::user::{UserDoc, sanitize_image_url};
use super::super::models::{generate_uuid, js_f64_to_json};
use super::super::state::AppState;

/// Register `/api/posts`, `/api/posts/{slug}`, and `/api/categories/{slug}`.
pub fn routes() -> Router<AppState> {
    Router::new()
        .route("/api/posts", get(list_posts).post(create_post))
        .route("/api/posts/{slug}", get(post_detail))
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

fn attach_author_profile_to_json(
    post: &PostDoc,
    authors: &HashMap<Uuid, PostAuthorProfileJson>,
) -> Value {
    let mut val = post.to_read_json();
    if let Some(uid) = post.user_id
        && let Some(profile) = authors.get(&uid)
        && let Ok(profile_val) = serde_json::to_value(profile)
        && let Value::Object(ref mut map) = val
    {
        map.insert("authorProfile".to_string(), profile_val);
    }
    val
}

async fn enrich_posts_with_authors(
    pool: &PgPool,
    docs: &[PostDoc],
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
        .map(|doc| attach_author_profile_to_json(doc, &authors))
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

fn parse_create_post_input(body: &Value) -> Result<CreatePostInput, AppError> {
    let required = |field: &str| -> Option<&Value> { body.get(field).filter(|v| is_js_truthy(v)) };

    let (Some(title_val), Some(content_val), Some(desc_val), Some(image_val), Some(cats_val)) = (
        required("title"),
        required("content"),
        required("description"),
        required("image"),
        required("categories"),
    ) else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "All fields are required!".to_string(),
        ));
    };

    Ok(CreatePostInput {
        title: cast_mongoose_string(title_val, "title")?,
        content: cast_mongoose_string(content_val, "content")?,
        description: cast_mongoose_string(desc_val, "description")?,
        image: cast_mongoose_string(image_val, "image")?,
        categories: cast_mongoose_string_array(cats_val)?,
    })
}

/// `GET /api/Posts` (`PostsController.js:7-34`).
async fn list_posts(
    State(state): State<AppState>,
    RawQuery(raw_query): RawQuery,
) -> Result<Response, AppError> {
    let (page_number, page_size) = parse_pagination_query(raw_query.as_deref());

    let docs = PostDoc::list_active(&state.db).await?;

    if let Some(page) = compute_pagination(docs.len(), &page_number, &page_size) {
        let posts = enrich_posts_with_authors(&state.db, &docs[page.range]).await?;
        let resp = PaginatedPostsResponse {
            posts,
            total_posts: page.total_posts,
            total_page: page.total_page,
            current_page: page.current_page,
        };
        Ok(express_json(StatusCode::OK, &resp))
    } else {
        let posts = enrich_posts_with_authors(&state.db, &docs).await?;
        let resp = PostsListResponse { posts };
        Ok(express_json(StatusCode::OK, &resp))
    }
}

/// `GET /api/Posts/:slug` (`PostsController.js:37-49`).
async fn post_detail(
    State(state): State<AppState>,
    Path(slug): Path<String>,
) -> Result<Response, AppError> {
    let formatted_slug = format_slug_str(&slug);
    let post_doc = PostDoc::find_active_by_slug(&state.db, &formatted_slug).await?;

    let Some(post) = post_doc else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found!".to_string(),
        ));
    };

    let enriched = enrich_posts_with_authors(&state.db, &[post]).await?;
    let json = enriched.into_iter().next().unwrap_or(Value::Null);
    Ok(express_json(StatusCode::OK, &json))
}

/// `POST /api/Posts` (`PostsController.js:51-75`).
async fn create_post(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    AppJson(body): AppJson<Value>,
) -> Result<Response, AppError> {
    let input = parse_create_post_input(&body)?;
    let slug = generate_post_slug(&input.title);
    let now = Utc::now();

    let post_doc = PostDoc {
        id: generate_uuid(),
        user_id: Some(auth_user.id),
        title: input.title,
        content: input.content,
        description: input.description,
        image: input.image,
        categories: input.categories,
        slug,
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
                    r#"{"message":"Post created successfully","post":{"user_id":"550e8400-e29b-41d4-a716-446655440001","title":"Café & Rust 🚀 — 100% Fast!","content":"<p>Unicode & emoji trap</p>","description":"Non-ASCII symbols test","image":"https://example.com/cafe.png","categories":["Café","Performance"],"id":"550e8400-e29b-41d4-a716-446655440026","_id":"550e8400-e29b-41d4-a716-446655440026","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"cafe-rust-100-fast","post_id":"550e8400-e29b-41d4-a716-446655440026","__v":0}}"#
                )
            );
        }
    }

    #[test]
    fn detail_slug_normalization_uses_util_rs_port_and_matches_recorded_cases() {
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
}
