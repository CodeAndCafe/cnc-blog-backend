//! `/api/Blogs*` (7 reachable routes) and `/api/Me/*` (2 routes) HTTP handlers.

use axum::Router;
use axum::extract::{Path, State};
use axum::http::StatusCode;
use axum::response::Response;
use axum::routing::{delete, get, patch};
use chrono::Utc;
use serde::Serialize;
use serde_json::Value;
use uuid::Uuid;

use super::super::error::{
    AppError, AppJson, DeleteResultJson, UpdateWriteOpResultJson, express_json,
};
use super::super::middleware::auth::AuthUser;
use super::super::models::blog::{BlogDoc, BlogUpdatePatch};
use super::super::models::slug::generate_blog_slug;
use super::super::models::{generate_uuid, parse_uuid_id};
use super::super::state::AppState;

/// Register all 9 `/api/blogs*` and `/api/me/*` routes (normalized to lowercase by `ExpressApp`).
///
/// Note: Express's `GET /api/Blogs/:slug` (`src/routes/blogs.js:15`) is permanently shadowed by
/// `GET /api/Blogs/:id` (`src/routes/blogs.js:10`) and intentionally omitted here.
pub fn routes() -> Router<AppState> {
    Router::new()
        .route("/api/blogs", get(list_blogs).post(create_blog))
        .route(
            "/api/blogs/{id}",
            get(edit_blog).put(update_blog).delete(soft_delete_blog),
        )
        .route("/api/blogs/{id}/restore", patch(restore_blog))
        .route("/api/blogs/{id}/force", delete(force_delete_blog))
        .route("/api/me/stored/blogs", get(stored_blogs))
        .route("/api/me/trash/blogs", get(trash_blogs))
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct StoredBlogsResponse {
    deleted_count: u64,
    blogs: Vec<Value>,
}

#[derive(Debug, Serialize)]
struct TrashBlogsResponse {
    blogs: Vec<Value>,
}

#[derive(Debug, PartialEq, Eq)]
struct CreateBlogFields {
    name: String,
    description: String,
    level: String,
}

fn is_js_truthy(val: &Value) -> bool {
    match val {
        Value::Null => false,
        Value::Bool(b) => *b,
        Value::Number(n) => n.as_f64().is_some_and(|f| f != 0.0 && !f.is_nan()),
        Value::String(s) => !s.is_empty(),
        Value::Array(_) | Value::Object(_) => true,
    }
}

fn cast_json_to_string(val: &Value, field: &str) -> Result<String, AppError> {
    match val {
        Value::String(s) => Ok(s.clone()),
        Value::Bool(b) => Ok(b.to_string()),
        Value::Number(n) => Ok(n.to_string()),
        Value::Null => Ok(String::new()),
        Value::Array(_) | Value::Object(_) => Err(AppError::Internal(format!(
            "Cast to string failed at path \"{field}\" for model \"Blog\""
        ))),
    }
}

fn cast_json_to_opt_string(val: &Value, field: &str) -> Result<Option<String>, AppError> {
    match val {
        Value::Null => Ok(None),
        other => cast_json_to_string(other, field).map(Some),
    }
}

fn cast_json_to_opt_uuid(val: &Value, key: &str) -> Result<Option<Uuid>, AppError> {
    match val {
        Value::Null => Ok(None),
        Value::String(s) => {
            let trimmed = s.trim();
            if trimmed.is_empty() {
                Ok(None)
            } else {
                Uuid::parse_str(trimmed).map(Some).map_err(|_| {
                    AppError::StatusMessage(
                        StatusCode::BAD_REQUEST,
                        format!("Invalid UUID for {key}"),
                    )
                })
            }
        }
        _ => Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            format!("Invalid UUID for {key}"),
        )),
    }
}

fn extract_required_blog_fields(body: &Value) -> Result<CreateBlogFields, AppError> {
    let Some(map) = body.as_object() else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "All fields are required!".to_string(),
        ));
    };

    let raw_name = map.get("name").filter(|v| is_js_truthy(v));
    let raw_description = map.get("description").filter(|v| is_js_truthy(v));
    let raw_level = map.get("level").filter(|v| is_js_truthy(v));

    let (Some(name_val), Some(desc_val), Some(level_val)) = (raw_name, raw_description, raw_level)
    else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "All fields are required!".to_string(),
        ));
    };

    Ok(CreateBlogFields {
        name: cast_json_to_string(name_val, "name")?,
        description: cast_json_to_string(desc_val, "description")?,
        level: cast_json_to_string(level_val, "level")?,
    })
}

/// Check blog ownership against the authenticated UUID user.
fn is_unauthorized_owner(blog_user_id: Option<Uuid>, auth_user_id: Uuid) -> bool {
    blog_user_id.is_some_and(|uid| uid != auth_user_id)
}

/// Sanitize `PUT /api/Blogs/:id` request body into a whitelisted `BlogUpdatePatch`
/// (excluding immutable `id`/`_id`/`blogId`, `createdAt`, soft-delete internals, and `$`-prefixed operators).
fn sanitize_blog_update_body(body: &Value) -> Result<BlogUpdatePatch, AppError> {
    let Some(map) = body.as_object() else {
        return Err(AppError::BadRequest(
            "Request body must be a JSON object".to_string(),
        ));
    };

    let mut patch = BlogUpdatePatch::default();
    for (key, val) in map {
        if key.starts_with('$') {
            continue;
        }
        match key.as_str() {
            "name" => patch.name = Some(cast_json_to_opt_string(val, "name")?),
            "description" => patch.description = Some(cast_json_to_opt_string(val, "description")?),
            "image" => patch.image = Some(cast_json_to_opt_string(val, "image")?),
            "level" => patch.level = Some(cast_json_to_opt_string(val, "level")?),
            "slug" => patch.slug = Some(cast_json_to_opt_string(val, "slug")?),
            "user_id" => patch.user_id = Some(cast_json_to_opt_uuid(val, "user_id")?),
            _ => {}
        }
    }

    Ok(patch)
}

fn render_blog_docs(docs: &[BlogDoc]) -> Vec<Value> {
    docs.iter().map(BlogDoc::to_read_json).collect()
}

/// `GET /api/Blogs` (public): list all active (non-deleted) blogs in exact read JSON key order.
async fn list_blogs(State(state): State<AppState>) -> Result<Response, AppError> {
    let docs = BlogDoc::list_active(&state.db).await?;
    let payload = render_blog_docs(&docs);
    Ok(express_json(StatusCode::OK, &payload))
}

/// `POST /api/Blogs` (authenticated): validate fields, allocate UUID v4, generate Hook #2 slug,
/// insert into PostgreSQL `blogs`, and return `201`.
async fn create_blog(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    AppJson(body): AppJson<Value>,
) -> Result<Response, AppError> {
    let fields = extract_required_blog_fields(&body)?;
    let slug = generate_blog_slug(&fields.name, Some(&fields.description));
    let now = Utc::now();

    let blog_doc = BlogDoc {
        id: generate_uuid(),
        user_id: Some(auth_user.id),
        name: fields.name,
        description: Some(fields.description),
        image: None,
        level: Some(fields.level),
        slug,
        deleted: false,
        deleted_at: None,
        created_at: now,
        updated_at: now,
        version: 0,
    };

    BlogDoc::insert(&blog_doc, &state.db).await?;

    Ok(express_json(
        StatusCode::CREATED,
        &blog_doc.to_create_json(),
    ))
}

/// `GET /api/Blogs/:id` (authenticated): fetch an active blog by UUID and enforce owner check.
async fn edit_blog(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(id): Path<String>,
) -> Result<Response, AppError> {
    let blog_uuid = parse_uuid_id(&id, "Blog")?;
    let Some(blog) = BlogDoc::find_active_by_id(&state.db, blog_uuid).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Blog not found".to_string(),
        ));
    };

    if is_unauthorized_owner(blog.user_id, auth_user.id) {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "User is not authorized to edit this blog".to_string(),
        ));
    }

    let payload = blog.to_read_json();
    Ok(express_json(StatusCode::OK, &payload))
}

/// `PUT /api/Blogs/:id` (authenticated): update an active blog via sanitized patch + `updated_at`.
async fn update_blog(
    State(state): State<AppState>,
    AuthUser(_auth_user): AuthUser,
    Path(id): Path<String>,
    AppJson(body): AppJson<Value>,
) -> Result<Response, AppError> {
    let blog_uuid = parse_uuid_id(&id, "Blog")?;
    let patch = sanitize_blog_update_body(&body)?;
    let rows = BlogDoc::update_active_by_id(&state.db, blog_uuid, &patch).await?;
    let payload = UpdateWriteOpResultJson::from_counts(rows, rows);
    Ok(express_json(StatusCode::OK, &payload))
}

/// `DELETE /api/Blogs/:id` (authenticated): soft-delete a blog.
async fn soft_delete_blog(
    State(state): State<AppState>,
    AuthUser(_auth_user): AuthUser,
    Path(id): Path<String>,
) -> Result<Response, AppError> {
    let blog_uuid = parse_uuid_id(&id, "Blog")?;
    let rows = BlogDoc::soft_delete_by_id(&state.db, blog_uuid).await?;
    let payload = UpdateWriteOpResultJson::from_counts(rows, rows);
    Ok(express_json(StatusCode::OK, &payload))
}

/// `PATCH /api/Blogs/:id/restore` (authenticated): restore a soft-deleted blog.
async fn restore_blog(
    State(state): State<AppState>,
    AuthUser(_auth_user): AuthUser,
    Path(id): Path<String>,
) -> Result<Response, AppError> {
    let blog_uuid = parse_uuid_id(&id, "Blog")?;
    let rows = BlogDoc::restore_by_id(&state.db, blog_uuid).await?;
    let payload = UpdateWriteOpResultJson::from_counts(rows, rows);
    Ok(express_json(StatusCode::OK, &payload))
}

/// `DELETE /api/Blogs/:id/force` (authenticated): permanently delete a blog.
async fn force_delete_blog(
    State(state): State<AppState>,
    AuthUser(_auth_user): AuthUser,
    Path(id): Path<String>,
) -> Result<Response, AppError> {
    let blog_uuid = parse_uuid_id(&id, "Blog")?;
    let rows = BlogDoc::force_delete_by_id(&state.db, blog_uuid).await?;
    let payload = DeleteResultJson::from_count(rows);
    Ok(express_json(StatusCode::OK, &payload))
}

/// `GET /api/Me/stored/blogs` (public): active blogs + count of soft-deleted blogs (`deleted = TRUE`).
async fn stored_blogs(State(state): State<AppState>) -> Result<Response, AppError> {
    let (docs, deleted_count) = tokio::try_join!(
        BlogDoc::list_active(&state.db),
        BlogDoc::count_deleted(&state.db),
    )?;
    let payload = StoredBlogsResponse {
        deleted_count,
        blogs: render_blog_docs(&docs),
    };
    Ok(express_json(StatusCode::OK, &payload))
}

/// `GET /api/Me/trash/blogs` (public): soft-deleted blogs (`deleted = TRUE`).
async fn trash_blogs(State(state): State<AppState>) -> Result<Response, AppError> {
    let docs = BlogDoc::list_deleted(&state.db).await?;
    let payload = TrashBlogsResponse {
        blogs: render_blog_docs(&docs),
    };
    Ok(express_json(StatusCode::OK, &payload))
}

#[cfg(test)]
mod tests {
    use std::path::PathBuf;
    use std::sync::Arc;
    use std::time::Instant;

    use axum::body::{Body, to_bytes};
    use axum::http::{Method, Request, header};
    use axum::response::IntoResponse;
    use chrono::DateTime;
    use serde_json::json;

    use super::*;
    use crate::units::util::config::AppConfig;
    use crate::units::util::db::create_lazy_pool;
    use crate::units::util::middleware::auth::{JwtUser, sign_jwt};
    use crate::units::util::middleware::routing::{ExpressApp, express_not_found_handler};
    use crate::units::util::state::{build_oidc_http_client, derive_cookie_key};

    fn test_express_app(secret: &str) -> Option<ExpressApp> {
        let database_url =
            "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test".to_string();
        let db = create_lazy_pool(&database_url).ok()?;
        let http_client = build_oidc_http_client().ok()?;
        let config = Arc::new(AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url,
            access_token_secret: secret.to_string(),
            session_secret: "test-session-secret".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: PathBuf::from("src/images"),
            rauthy: None,
            livekit: None,
            s3: None,
        });
        let state = AppState {
            cookie_key: derive_cookie_key(&config.session_secret),
            config,
            db,
            http_client,
            start_time: Instant::now(),
            images_dir: PathBuf::from("src/images"),
            realtime: crate::units::util::realtime::RealtimeHub::new(),
            presence: crate::units::util::presence::PresenceHub::new(),
            s3: None,
            sticker_rate_limiter: crate::units::util::stickers::StickerRateLimiter::new(),
        };
        let router = routes()
            .method_not_allowed_fallback(express_not_found_handler)
            .fallback(express_not_found_handler)
            .with_state(state);
        Some(ExpressApp::new(router, "http://localhost:3000".to_string()))
    }

    #[test]
    fn extract_required_blog_fields_enforces_js_truthiness_and_casting() {
        let ok_body = json!({
            "name": "New Rust Blog",
            "description": "Migrating Express to Axum",
            "level": "intermediate"
        });
        assert_eq!(
            extract_required_blog_fields(&ok_body).ok(),
            Some(CreateBlogFields {
                name: "New Rust Blog".to_string(),
                description: "Migrating Express to Axum".to_string(),
                level: "intermediate".to_string(),
            })
        );

        // Numeric and whitespace-only values are JS-truthy; numeric casts to string.
        let coerced = json!({
            "name": " ",
            "description": true,
            "level": 1
        });
        assert_eq!(
            extract_required_blog_fields(&coerced).ok(),
            Some(CreateBlogFields {
                name: " ".to_string(),
                description: "true".to_string(),
                level: "1".to_string(),
            })
        );

        // Missing or JS-falsy values (empty string, null, false, 0) return 400.
        for bad in [
            json!({}),
            json!({"name": "X"}),
            json!({"name": "", "description": "Y", "level": "1"}),
            json!({"name": "X", "description": null, "level": "1"}),
            json!({"name": "X", "description": "Y", "level": false}),
            json!({"name": "X", "description": "Y", "level": 0}),
            json!(null),
        ] {
            let err = extract_required_blog_fields(&bad);
            assert!(err.is_err(), "expected 400 error for {bad}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }
    }

    #[test]
    fn ownership_check_compares_user_uuids() {
        let owner = Uuid::from_u128(1);
        let other = Uuid::from_u128(99);

        assert!(!is_unauthorized_owner(Some(owner), owner));
        assert!(is_unauthorized_owner(Some(other), owner));
        assert!(!is_unauthorized_owner(None, owner));
    }

    #[test]
    fn sanitize_blog_update_body_whitelists_fields_and_blocks_injection() {
        let target_uid = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0042);
        let payload = json!({
            "name": "Updated Seeded Blog",
            "level": "intermediate",
            "user_id": target_uid.to_string(),
            "blogId": "ignored-immutable",
            "image": null,
            "_id": "550e8400-e29b-41d4-a716-446655440099",
            "createdAt": "2020-01-01T00:00:00.000Z",
            "updatedAt": "2020-01-01T00:00:00.000Z",
            "deleted": true,
            "deletedAt": "2020-01-01T00:00:00.000Z",
            "__v": 99,
            "$unset": { "name": 1 },
            "unknownField": "ignored"
        });
        assert_eq!(
            sanitize_blog_update_body(&payload).ok(),
            Some(BlogUpdatePatch {
                name: Some(Some("Updated Seeded Blog".to_string())),
                description: None,
                image: Some(None),
                level: Some(Some("intermediate".to_string())),
                slug: None,
                user_id: Some(Some(target_uid)),
            })
        );

        assert_eq!(
            sanitize_blog_update_body(&json!({
                "user_id": "",
                "description": "",
                "slug": 123
            }))
            .ok(),
            Some(BlogUpdatePatch {
                name: None,
                description: Some(Some(String::new())),
                image: None,
                level: None,
                slug: Some(Some("123".to_string())),
                user_id: Some(None),
            })
        );

        let empty = sanitize_blog_update_body(&json!({})).ok();
        assert_eq!(empty, Some(BlogUpdatePatch::default()));
        assert!(empty.is_some_and(|p| p.is_empty()));

        let non_obj = sanitize_blog_update_body(&json!(["not-an-object"]));
        assert!(non_obj.is_err());
        if let Err(err) = non_obj {
            assert_eq!(err.into_response().status(), StatusCode::BAD_REQUEST);
        }

        // Invalid UUID for user_id returns 400 Bad Request
        let bad_uid = sanitize_blog_update_body(&json!({ "user_id": "not-a-uuid" }));
        assert!(bad_uid.is_err());
        if let Err(err) = bad_uid {
            assert_eq!(err.into_response().status(), StatusCode::BAD_REQUEST);
        }
        assert!(sanitize_blog_update_body(&json!({ "user_id": 42 })).is_err());
    }

    #[test]
    fn me_response_envelopes_preserve_exact_key_order_and_restored_deleted_default() {
        let dt = DateTime::from_timestamp_millis(1_764_694_766_000);
        let b1 = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0001);
        let b2 = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0002);
        let u1 = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0101);
        let u2 = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0199);
        assert!(dt.is_some());
        if let Some(dt) = dt {
            let restored_doc = BlogDoc {
                id: b2,
                user_id: Some(u2),
                name: "Other User Blog".to_string(),
                description: None,
                image: None,
                level: None,
                slug: "other-user-blog".to_string(),
                deleted: false,
                deleted_at: None,
                created_at: dt,
                updated_at: dt,
                version: 0,
            };
            let stored = StoredBlogsResponse {
                deleted_count: 1,
                blogs: render_blog_docs(&[restored_doc]),
            };
            assert_eq!(
                serde_json::to_string(&stored).ok().as_deref(),
                Some(
                    r#"{"deletedCount":1,"blogs":[{"_id":"550e8400-e29b-41d4-a716-446655440002","id":"550e8400-e29b-41d4-a716-446655440002","user_id":"550e8400-e29b-41d4-a716-446655440199","name":"Other User Blog","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"other-user-blog","blogId":"550e8400-e29b-41d4-a716-446655440002","__v":0}]}"#
                )
            );

            let trashed_doc = BlogDoc {
                id: b1,
                user_id: Some(u1),
                name: "Updated Seeded Blog".to_string(),
                description: Some("First seeded blog".to_string()),
                image: None,
                level: Some("intermediate".to_string()),
                slug: "seeded-blog-one-first-seeded-blog".to_string(),
                deleted: true,
                deleted_at: Some(dt),
                created_at: dt,
                updated_at: dt,
                version: 0,
            };
            let trash = TrashBlogsResponse {
                blogs: render_blog_docs(&[trashed_doc]),
            };
            assert_eq!(
                serde_json::to_string(&trash).ok().as_deref(),
                Some(
                    r#"{"blogs":[{"_id":"550e8400-e29b-41d4-a716-446655440001","id":"550e8400-e29b-41d4-a716-446655440001","user_id":"550e8400-e29b-41d4-a716-446655440101","name":"Updated Seeded Blog","description":"First seeded blog","level":"intermediate","deleted":true,"deletedAt":"2025-12-02T16:59:26.000Z","createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"seeded-blog-one-first-seeded-blog","blogId":"550e8400-e29b-41d4-a716-446655440001","__v":0}]}"#
                )
            );
        }
    }

    #[tokio::test]
    async fn authenticated_routes_enforce_jwt_validation_and_uuid_validation() {
        let secret = "test-recording-secret-key";
        let app = test_express_app(secret);
        assert!(app.is_some());
        let Some(app) = app else {
            return;
        };

        // POST /api/Blogs without Authorization -> 401
        let no_auth_req = Request::builder()
            .method(Method::POST)
            .uri("/api/Blogs")
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(r#"{"name":"X","description":"Y","level":"1"}"#))
            .ok();
        assert!(no_auth_req.is_some());
        if let Some(req) = no_auth_req {
            let res = app.call(req).await;
            assert_eq!(res.status(), StatusCode::UNAUTHORIZED);
            assert_eq!(
                res.headers()
                    .get(header::CONTENT_TYPE)
                    .and_then(|v| v.to_str().ok()),
                Some("application/json; charset=utf-8")
            );
            assert!(res.headers().get(header::ETAG).is_some());
            assert_eq!(
                res.headers()
                    .get(header::ACCESS_CONTROL_ALLOW_ORIGIN)
                    .and_then(|v| v.to_str().ok()),
                Some("http://localhost:3000")
            );
            let body = to_bytes(res.into_body(), 4096)
                .await
                .ok()
                .unwrap_or_default();
            assert_eq!(
                body.as_ref(),
                br#"{"status":401,"message":"User is not authorized or token is missing"}"#
            );
        }

        // All remaining 5 protected /api/Blogs/{id}* routes reject missing Authorization with 401.
        let sample_uuid = "550e8400-e29b-41d4-a716-446655440001";
        for (method, path) in [
            (Method::GET, format!("/api/Blogs/{sample_uuid}")),
            (Method::PUT, format!("/api/Blogs/{sample_uuid}")),
            (Method::DELETE, format!("/api/Blogs/{sample_uuid}")),
            (Method::PATCH, format!("/api/Blogs/{sample_uuid}/restore")),
            (Method::DELETE, format!("/api/Blogs/{sample_uuid}/force")),
        ] {
            if let Ok(req) = Request::builder()
                .method(method)
                .uri(&path)
                .body(Body::empty())
            {
                let res = app.call(req).await;
                assert_eq!(
                    res.status(),
                    StatusCode::UNAUTHORIZED,
                    "expected 401 for {path}"
                );
            }
        }

        let token = sign_jwt(
            JwtUser {
                username: "testuser".to_string(),
                email: "test@example.com".to_string(),
                id: Uuid::new_v4(),
            },
            secret,
        )
        .ok()
        .unwrap_or_default();
        assert!(!token.is_empty());
        let auth_header = format!("Bearer {token}");

        // POST /api/Blogs with auth + missing fields (or empty body) -> 400 exact JSON.
        for body_payload in [r#"{"name":"X"}"#, ""] {
            if let Ok(req) = Request::builder()
                .method(Method::POST)
                .uri("/api/Blogs")
                .header(header::AUTHORIZATION, &auth_header)
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(body_payload))
            {
                let res = app.call(req).await;
                assert_eq!(res.status(), StatusCode::BAD_REQUEST);
                let body = to_bytes(res.into_body(), 4096)
                    .await
                    .ok()
                    .unwrap_or_default();
                assert_eq!(
                    body.as_ref(),
                    br#"{"status":400,"message":"All fields are required!"}"#
                );
            }
        }

        // Invalid UUID on all 5 /:id* routes returns 400 Bad Request.
        for (method, path) in [
            (Method::GET, "/api/Blogs/not-a-valid-uuid"),
            (Method::PUT, "/api/Blogs/not-a-valid-uuid"),
            (Method::DELETE, "/api/Blogs/not-a-valid-uuid"),
            (Method::PATCH, "/api/Blogs/not-a-valid-uuid/restore"),
            (Method::DELETE, "/api/Blogs/not-a-valid-uuid/force"),
        ] {
            if let Ok(req) = Request::builder()
                .method(method)
                .uri(path)
                .header(header::AUTHORIZATION, &auth_header)
                .body(Body::empty())
            {
                let res = app.call(req).await;
                assert_eq!(
                    res.status(),
                    StatusCode::BAD_REQUEST,
                    "expected 400 Invalid UUID for {path}"
                );
                let body = to_bytes(res.into_body(), 4096)
                    .await
                    .ok()
                    .unwrap_or_default();
                let text = String::from_utf8_lossy(&body);
                assert!(
                    text.contains("Invalid Blog UUID: not-a-valid-uuid"),
                    "unexpected error body for {path}: {text}"
                );
            }
        }
    }
}
