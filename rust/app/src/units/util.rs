//! Pure Rust `cnc-blog-backend` application router composition and eager startup bootstrap.

#![forbid(unsafe_code)]

pub mod config;
pub mod db;
pub mod error;
pub mod handlers;
pub mod livekit;
pub mod middleware;
pub mod models;
pub mod presence;
pub mod realtime;
pub mod s3;
pub mod state;
pub mod stickers;

use axum::Router;
use axum::extract::DefaultBodyLimit;
use tower_http::compression::CompressionLayer;
use tower_http::decompression::RequestDecompressionLayer;

use self::middleware::routing::{
    ExpressApp, express_not_found_handler, morgan_combined_middleware,
};
use self::state::AppState;

/// Express `express.json()` / `express.urlencoded()` default limit: `100kb` = `102,400` bytes.
const JSON_BODY_LIMIT_BYTES: usize = 100 * 1024;

/// Dedicated body limit for customizable multi-block CV, interview, and multilingual rich-HTML post payloads (`4 MB`).
const RICH_CONTENT_BODY_LIMIT_BYTES: usize = 4 * 1024 * 1024;

/// Dedicated raw-body limit for LiveKit webhook deliveries (`256 KB`).
const LIVEKIT_WEBHOOK_BODY_LIMIT_BYTES: usize = 256 * 1024;

/// Compose all handler modules + Express middleware scoping into an Axum `Router`.
pub fn build_app_router(state: AppState) -> Router {
    let json_api_routes = Router::new()
        .merge(handlers::users_auth::routes())
        .merge(handlers::blogs_me::routes())
        .merge(handlers::comments::json_routes())
        .merge(handlers::notifications::json_routes())
        .merge(handlers::chat::json_routes())
        .merge(handlers::calls::json_routes())
        .merge(handlers::system_upload::json_routes())
        .layer(CompressionLayer::new())
        .layer(DefaultBodyLimit::max(JSON_BODY_LIMIT_BYTES))
        .layer(
            RequestDecompressionLayer::new()
                .gzip(true)
                .deflate(true)
                .br(true)
                .pass_through_unaccepted(false),
        );

    let sse_routes = Router::new()
        .merge(handlers::comments::sse_routes())
        .merge(handlers::notifications::sse_routes())
        .merge(handlers::chat::sse_routes());

    let rich_content_routes = handlers::cv::routes()
        .merge(handlers::interviews::routes())
        .merge(handlers::posts_categories::routes())
        .layer(CompressionLayer::new())
        .layer(DefaultBodyLimit::max(RICH_CONTENT_BODY_LIMIT_BYTES))
        .layer(
            RequestDecompressionLayer::new()
                .gzip(true)
                .deflate(true)
                .br(true)
                .pass_through_unaccepted(false),
        );

    let upload_routes = handlers::system_upload::upload_routes()
        .merge(handlers::chat::upload_routes())
        .layer(DefaultBodyLimit::disable());

    let webhook_routes = handlers::calls::webhook_routes()
        .layer(DefaultBodyLimit::max(LIVEKIT_WEBHOOK_BODY_LIMIT_BYTES));

    let logged_router = Router::new()
        .merge(json_api_routes)
        .merge(sse_routes)
        .merge(handlers::chat::download_routes())
        .merge(rich_content_routes)
        .merge(upload_routes)
        .merge(webhook_routes)
        .layer(axum::middleware::from_fn(morgan_combined_middleware));

    let static_images = handlers::system_upload::static_images_router(&state);

    Router::new()
        .merge(logged_router)
        .nest("/images", static_images)
        .method_not_allowed_fallback(express_not_found_handler)
        .fallback(express_not_found_handler)
        .with_state(state)
}

/// Eagerly initialize `AppState` (PostgreSQL connect/health-check/schema + `images_dir`) and build `ExpressApp`.
pub async fn init_express_app() -> Result<(ExpressApp, realtime::RealtimeHub), String> {
    let app_state = state::build_state().await?;
    let realtime = app_state.realtime.clone();
    let cors_origin = app_state.config.cors_origin.clone();
    let _reaper = handlers::calls::spawn_call_reaper(app_state.clone());
    let _presence_sweeper = handlers::chat::spawn_presence_sweeper(app_state.clone());
    let router = build_app_router(app_state);
    Ok((ExpressApp::new(router, cors_origin), realtime))
}

#[cfg(test)]
mod live_pg_tests {
    use axum::body::{Body, to_bytes};
    use axum::http::{Method, Request, StatusCode, header};
    use serde_json::{Value, json};
    use uuid::Uuid;

    use super::*;
    use crate::units::util::config::AppConfig;
    use crate::units::util::db::PgPool;
    use crate::units::util::models::generate_uuid;

    const DEFAULT_LIVE_DATABASE_URL: &str =
        "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog";
    const TEST_JWT_SECRET: &str = "live-pg-e2e-jwt-secret-key";

    async fn send_json(
        app: &ExpressApp,
        method: Method,
        uri: &str,
        bearer: Option<&str>,
        body: Option<Value>,
    ) -> Result<(StatusCode, Value), String> {
        let mut builder = Request::builder().method(method).uri(uri);
        if let Some(tok) = bearer {
            builder = builder.header(header::AUTHORIZATION, format!("Bearer {tok}"));
        }
        let req_body = if let Some(payload) = body {
            builder = builder.header(header::CONTENT_TYPE, "application/json");
            let bytes = serde_json::to_vec(&payload)
                .map_err(|e| format!("failed to serialize request body: {e}"))?;
            Body::from(bytes)
        } else {
            Body::empty()
        };
        let req = builder
            .body(req_body)
            .map_err(|e| format!("failed to build request {uri}: {e}"))?;
        let res = app.call(req).await;
        let status = res.status();
        let bytes = to_bytes(res.into_body(), 1024 * 1024)
            .await
            .map_err(|e| format!("failed to read response body for {uri}: {e}"))?;
        let json_val = if bytes.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice::<Value>(&bytes).map_err(|e| {
                format!(
                    "failed to decode JSON for {uri} (status {status}): {e}; body={}",
                    String::from_utf8_lossy(&bytes)
                )
            })?
        };
        Ok((status, json_val))
    }

    async fn cleanup_synthetic_data(
        pool: &PgPool,
        usernames: &[&str],
        post_ids: &[Uuid],
        blog_ids: &[Uuid],
        interview_ids: &[Uuid],
        conversation_ids: &[Uuid],
    ) -> Result<(), String> {
        let client = pool
            .get()
            .await
            .map_err(|e| format!("cleanup pool error: {e}"))?;

        if !conversation_ids.is_empty() {
            client
                .execute(
                    "DELETE FROM chat_conversations WHERE id = ANY($1)",
                    &[&conversation_ids],
                )
                .await
                .map_err(|e| format!("failed cleaning chat_conversations: {e}"))?;
        }
        if !usernames.is_empty() {
            let username_vec: Vec<String> = usernames.iter().map(|u| (*u).to_string()).collect();
            client
                .execute(
                    "DELETE FROM chat_conversations \
                     WHERE id IN ( \
                         SELECT cm.conversation_id \
                         FROM chat_members cm \
                         JOIN users u ON u.id = cm.user_id \
                         WHERE u.username = ANY($1) \
                     ) \
                        OR creator_id IN (SELECT id FROM users WHERE username = ANY($1))",
                    &[&username_vec],
                )
                .await
                .map_err(|e| format!("failed cleaning user chat_conversations: {e}"))?;
        }
        if !interview_ids.is_empty() {
            client
                .execute(
                    "DELETE FROM interviews WHERE id = ANY($1)",
                    &[&interview_ids],
                )
                .await
                .map_err(|e| format!("failed cleaning interviews: {e}"))?;
        }
        if !post_ids.is_empty() {
            client
                .execute("DELETE FROM posts WHERE id = ANY($1)", &[&post_ids])
                .await
                .map_err(|e| format!("failed cleaning posts: {e}"))?;
        }
        if !blog_ids.is_empty() {
            client
                .execute("DELETE FROM blogs WHERE id = ANY($1)", &[&blog_ids])
                .await
                .map_err(|e| format!("failed cleaning blogs: {e}"))?;
        }
        for &uname in usernames {
            client
                .execute("DELETE FROM cvs WHERE username = $1", &[&uname])
                .await
                .map_err(|e| format!("failed cleaning cvs: {e}"))?;
            client
                .execute("DELETE FROM users WHERE username = $1", &[&uname])
                .await
                .map_err(|e| format!("failed cleaning users: {e}"))?;
        }

        Ok(())
    }

    #[tokio::test]
    #[ignore = "requires live PostgreSQL"]
    async fn live_postgres_full_http_round_trip() {
        let database_url = std::env::var("DATABASE_URL")
            .ok()
            .filter(|v| !v.is_empty())
            .unwrap_or_else(|| DEFAULT_LIVE_DATABASE_URL.to_string());
        let run_tag = generate_uuid().simple().to_string();
        let suffix = run_tag.get(..8).unwrap_or(&run_tag);
        let images_dir = std::env::temp_dir().join(format!("cnc_blog_pg_e2e_{suffix}"));

        let cfg = AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url,
            access_token_secret: TEST_JWT_SECRET.to_string(),
            session_secret: "live-pg-e2e-session-secret".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: images_dir.clone(),
            rauthy: None,
            livekit: None,
            s3: None,
        };

        let state = match state::build_state_with_config(cfg).await {
            Ok(s) => s,
            Err(err) => panic!("failed to initialize live PostgreSQL AppState: {err}"),
        };
        let pool = state.db.clone();
        let app = ExpressApp::new(build_app_router(state), "http://localhost:3000".to_string());

        let username = format!("pge2e_{suffix}");
        let email = format!("pge2e_{suffix}@example.test");
        let peer_username = format!("pge2e_peer_{suffix}");
        let peer_email = format!("pge2e_peer_{suffix}@example.test");
        let outsider_username = format!("pge2e_out_{suffix}");
        let outsider_email = format!("pge2e_out_{suffix}@example.test");
        let password = "PgE2ePassword123!";
        let mut post_ids: Vec<Uuid> = Vec::new();
        let mut blog_ids: Vec<Uuid> = Vec::new();
        let mut interview_ids: Vec<Uuid> = Vec::new();
        let mut conversation_ids: Vec<Uuid> = Vec::new();

        let outcome: Result<(), String> = async {
            // 1. Users: register -> login -> profile
            let (st, reg_json) = send_json(
                &app,
                Method::POST,
                "/api/Users",
                None,
                Some(json!({
                    "username": username,
                    "email": email,
                    "password": password,
                    "confirmPassword": password,
                    "fullName": "PG E2E Tester",
                    "dateOfBirth": "1999-01-01",
                    "avatarImageUrl": "https://example.com/avatar-initial.png"
                })),
            )
            .await?;
            if st != StatusCode::CREATED
                || reg_json.get("message").and_then(Value::as_str)
                    != Some("User registered successfully")
            {
                return Err(format!("register failed: status={st}, body={reg_json}"));
            }

            let (st, login_json) = send_json(
                &app,
                Method::POST,
                "/api/Users/Login",
                None,
                Some(json!({ "username": username, "password": password })),
            )
            .await?;
            if st != StatusCode::OK {
                return Err(format!("login failed: status={st}, body={login_json}"));
            }
            let token = login_json
                .get("token")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("login missing token: {login_json}"))?;
            let user_id_str = login_json
                .get("userId")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("login missing UUID userId: {login_json}"))?;
            let user_uuid = Uuid::parse_str(&user_id_str)
                .map_err(|e| format!("login userId is not valid UUID ({user_id_str}): {e}"))?;

            let (st, profile_json) =
                send_json(&app, Method::GET, "/api/Users/Profile", Some(&token), None).await?;
            let profile_id_str = profile_json.get("id").and_then(Value::as_str).unwrap_or("");
            if st != StatusCode::OK
                || profile_json.get("username").and_then(Value::as_str) != Some(username.as_str())
                || Uuid::parse_str(profile_id_str).ok() != Some(user_uuid)
            {
                return Err(format!("profile mismatch: status={st}, body={profile_json}"));
            }

            // 2. Posts & Categories (~*): create -> list -> detail -> categories
            let post_title = format!("PostgreSQL E2E Post {suffix}");
            let unique_cat = format!("PgE2eCategory{suffix}");
            let sibling_cat = format!("PgE2eSibling{suffix}");
            let (st, post_created) = send_json(
                &app,
                Method::POST,
                "/api/Posts",
                Some(&token),
                Some(json!({
                    "title": post_title,
                    "content": "<p>Pure PostgreSQL content</p>",
                    "description": "PG round-trip post",
                    "image": "https://example.com/post.png",
                    "categories": [unique_cat, sibling_cat]
                })),
            )
            .await?;
            if st != StatusCode::CREATED {
                return Err(format!("create post failed: status={st}, body={post_created}"));
            }
            let post_oid = post_created
                .pointer("/post/_id")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("create post missing post._id: {post_created}"))?;
            let post_id_field = post_created
                .pointer("/post/id")
                .and_then(Value::as_str)
                .unwrap_or("");
            let post_uuid = Uuid::parse_str(&post_oid)
                .map_err(|e| format!("post._id is not valid UUID ({post_oid}): {e}"))?;
            if Uuid::parse_str(post_id_field).ok() != Some(post_uuid) {
                return Err(format!("post.id mismatch with post._id: {post_created}"));
            }
            post_ids.push(post_uuid);
            let post_slug = post_created
                .pointer("/post/slug")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("create post missing post.slug: {post_created}"))?;

            let (st, list_json) =
                send_json(&app, Method::GET, "/api/Posts?pageNumber=1&pageSize=10", None, None)
                    .await?;
            let found_in_list = list_json
                .get("posts")
                .and_then(Value::as_array)
                .is_some_and(|arr| {
                    arr.iter().any(|p| {
                        p.get("_id").and_then(Value::as_str) == Some(post_oid.as_str())
                            && p.pointer("/authorProfile/username").and_then(Value::as_str)
                                == Some(username.as_str())
                            && p.pointer("/authorProfile/fullName").and_then(Value::as_str)
                                == Some("PG E2E Tester")
                    })
                });
            if st != StatusCode::OK || !found_in_list {
                return Err(format!("created post or authorProfile not in GET /api/Posts: status={st}, body={list_json}"));
            }

            let (st, detail_json) = send_json(
                &app,
                Method::GET,
                &format!("/api/Posts/{post_slug}"),
                None,
                None,
            )
            .await?;
            if st != StatusCode::OK
                || detail_json.get("_id").and_then(Value::as_str) != Some(post_oid.as_str())
                || detail_json
                    .pointer("/authorProfile/username")
                    .and_then(Value::as_str)
                    != Some(username.as_str())
            {
                return Err(format!("post detail or authorProfile mismatch: status={st}, body={detail_json}"));
            }

            let cat_query = format!("pge2ecategory{suffix}");
            let (st, cats_json) = send_json(
                &app,
                Method::GET,
                &format!("/api/Categories/{cat_query}"),
                None,
                None,
            )
            .await?;
            let cats_arr = cats_json
                .as_array()
                .ok_or_else(|| format!("categories response was not array: {cats_json}"))?;
            if st != StatusCode::OK
                || !cats_arr.iter().any(|v| v.as_str() == Some(unique_cat.as_str()))
                || !cats_arr.iter().any(|v| v.as_str() == Some(sibling_cat.as_str()))
            {
                return Err(format!(
                    "categories ~* mismatch: status={st}, body={cats_json}"
                ));
            }

            // 3. Blogs & Me: create -> edit -> update -> soft-delete -> stored/trash -> restore -> force-delete
            let (st, blog_created) = send_json(
                &app,
                Method::POST,
                "/api/Blogs",
                Some(&token),
                Some(json!({
                    "name": format!("PG E2E Blog {suffix}"),
                    "description": "Round-trip blog",
                    "level": "advanced"
                })),
            )
            .await?;
            if st != StatusCode::CREATED {
                return Err(format!("create blog failed: status={st}, body={blog_created}"));
            }
            let blog_oid = blog_created
                .get("_id")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("create blog missing _id: {blog_created}"))?;
            let blog_uuid = Uuid::parse_str(&blog_oid)
                .map_err(|e| format!("blog._id is not valid UUID ({blog_oid}): {e}"))?;
            blog_ids.push(blog_uuid);

            let (st, edit_json) = send_json(
                &app,
                Method::GET,
                &format!("/api/Blogs/{blog_oid}"),
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || edit_json.get("_id").and_then(Value::as_str) != Some(blog_oid.as_str())
            {
                return Err(format!("edit blog mismatch: status={st}, body={edit_json}"));
            }

            let (st, upd_json) = send_json(
                &app,
                Method::PUT,
                &format!("/api/Blogs/{blog_oid}"),
                Some(&token),
                Some(json!({
                    "name": format!("PG E2E Blog Updated {suffix}"),
                    "level": "expert"
                })),
            )
            .await?;
            if st != StatusCode::OK
                || upd_json.get("modifiedCount").and_then(Value::as_u64) != Some(1)
            {
                return Err(format!("update blog failed: status={st}, body={upd_json}"));
            }

            let (st, del_json) = send_json(
                &app,
                Method::DELETE,
                &format!("/api/Blogs/{blog_oid}"),
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || del_json.get("modifiedCount").and_then(Value::as_u64) != Some(1)
            {
                return Err(format!("soft delete blog failed: status={st}, body={del_json}"));
            }

            let (st, stored_json) =
                send_json(&app, Method::GET, "/api/Me/stored/blogs", None, None).await?;
            if st != StatusCode::OK
                || stored_json
                    .get("deletedCount")
                    .and_then(Value::as_u64)
                    .unwrap_or(0)
                    < 1
            {
                return Err(format!("stored blogs mismatch: status={st}, body={stored_json}"));
            }

            let (st, trash_json) =
                send_json(&app, Method::GET, "/api/Me/trash/blogs", None, None).await?;
            let in_trash = trash_json
                .get("blogs")
                .and_then(Value::as_array)
                .is_some_and(|arr| {
                    arr.iter()
                        .any(|b| b.get("_id").and_then(Value::as_str) == Some(blog_oid.as_str()))
                });
            if st != StatusCode::OK || !in_trash {
                return Err(format!("blog not in trash: status={st}, body={trash_json}"));
            }

            let (st, rest_json) = send_json(
                &app,
                Method::PATCH,
                &format!("/api/Blogs/{blog_oid}/restore"),
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || rest_json.get("modifiedCount").and_then(Value::as_u64) != Some(1)
            {
                return Err(format!("restore blog failed: status={st}, body={rest_json}"));
            }

            let (st, force_json) = send_json(
                &app,
                Method::DELETE,
                &format!("/api/Blogs/{blog_oid}/force"),
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || force_json.get("deletedCount").and_then(Value::as_u64) != Some(1)
            {
                return Err(format!("force delete blog failed: status={st}, body={force_json}"));
            }

            // 4. CV: default GET -> PUT upsert (with syncAccountProfile) -> owner GET -> public GET
            let (st, my_cv_default) =
                send_json(&app, Method::GET, "/api/me/cv", Some(&token), None).await?;
            if st != StatusCode::OK
                || my_cv_default.get("isCustomized").and_then(Value::as_bool) != Some(false)
                || my_cv_default.get("isOwner").and_then(Value::as_bool) != Some(true)
            {
                return Err(format!(
                    "default /api/me/cv mismatch: status={st}, body={my_cv_default}"
                ));
            }

            let (st, cv_saved) = send_json(
                &app,
                Method::PUT,
                "/api/me/cv",
                Some(&token),
                Some(json!({
                    "isPublished": true,
                    "fullName": "PG E2E Synced Name",
                    "headline": "PostgreSQL Rust Engineer",
                    "tagline": "Testing JSONB CV persistence",
                    "bio": "Clean bio",
                    "avatarUrl": "https://example.com/avatar-synced.png",
                    "theme": {
                        "layout": "bento",
                        "accentColor": "#026aa2",
                        "coverStyle": "grid",
                        "showPosts": true,
                        "compactMode": false
                    },
                    "socialLinks": [
                        { "id": "gh", "platform": "github", "label": "GitHub", "url": "https://github.com/example" }
                    ],
                    "blocks": [
                        {
                            "id": "blk-1",
                            "type": "rich_canvas",
                            "title": "About",
                            "visible": true,
                            "span": "full",
                            "styleVariant": "card",
                            "data": { "html": "<p>Verified on PG 18</p>" }
                        }
                    ],
                    "syncAccountProfile": true
                })),
            )
            .await?;
            if st != StatusCode::OK
                || cv_saved.get("isCustomized").and_then(Value::as_bool) != Some(true)
                || cv_saved.pointer("/user/fullName").and_then(Value::as_str)
                    != Some("PG E2E Synced Name")
            {
                return Err(format!("PUT /api/me/cv failed: status={st}, body={cv_saved}"));
            }

            let (st, my_cv_after) =
                send_json(&app, Method::GET, "/api/me/cv", Some(&token), None).await?;
            if st != StatusCode::OK
                || my_cv_after.get("isCustomized").and_then(Value::as_bool) != Some(true)
                || my_cv_after.pointer("/cv/theme/layout").and_then(Value::as_str) != Some("bento")
            {
                return Err(format!(
                    "customized /api/me/cv mismatch: status={st}, body={my_cv_after}"
                ));
            }

            // Case-insensitive public CV lookup (anonymous viewer -> isOwner: false)
            let public_path = format!("/api/cv/{}", username.to_ascii_uppercase());
            let (st, pub_cv) = send_json(&app, Method::GET, &public_path, None, None).await?;
            let pub_has_post = pub_cv
                .get("posts")
                .and_then(Value::as_array)
                .is_some_and(|arr| {
                    arr.iter()
                        .any(|p| p.get("_id").and_then(Value::as_str) == Some(post_oid.as_str()))
                });
            let pub_user_id_str = pub_cv
                .pointer("/user/id")
                .and_then(Value::as_str)
                .unwrap_or("");
            if st != StatusCode::OK
                || Uuid::parse_str(pub_user_id_str).ok() != Some(user_uuid)
                || pub_cv.get("isOwner").and_then(Value::as_bool) != Some(false)
                || pub_cv.get("isCustomized").and_then(Value::as_bool) != Some(true)
                || !pub_has_post
            {
                return Err(format!("public CV mismatch: status={st}, body={pub_cv}"));
            }

            // 5. Interviews (Members-Only): unauthenticated 401 -> list -> create anonymous -> detail -> helpful -> delete
            let (st_unauth, _) =
                send_json(&app, Method::GET, "/api/interviews", None, None).await?;
            if st_unauth != StatusCode::UNAUTHORIZED {
                return Err(format!(
                    "expected 401 for unauthenticated GET /api/interviews, got {st_unauth}"
                ));
            }
            let (st_unauth_post, _) = send_json(
                &app,
                Method::POST,
                "/api/interviews",
                None,
                Some(json!({ "company": "Blocked", "role": "Dev", "content": "Nope" })),
            )
            .await?;
            if st_unauth_post != StatusCode::UNAUTHORIZED {
                return Err(format!(
                    "expected 401 for unauthenticated POST /api/interviews, got {st_unauth_post}"
                ));
            }

            let (st, list_iv) =
                send_json(&app, Method::GET, "/api/interviews", Some(&token), None).await?;
            let initial_interviews = list_iv.get("interviews").and_then(Value::as_array);
            if st != StatusCode::OK || initial_interviews.is_none() {
                return Err(format!(
                    "GET /api/interviews failed: status={st}, body={list_iv}"
                ));
            }
            if initial_interviews.unwrap().iter().any(|item| {
                matches!(
                    item.get("id").and_then(Value::as_str),
                    Some(
                        "a1b2c3d4-0001-4000-8000-000000000101"
                            | "a1b2c3d4-0002-4000-8000-000000000102"
                            | "a1b2c3d4-0003-4000-8000-000000000103"
                    )
                )
            }) {
                return Err(format!(
                    "GET /api/interviews still contains removed sample seed items: body={list_iv}"
                ));
            }

            let (st, created_iv) = send_json(
                &app,
                Method::POST,
                "/api/interviews",
                Some(&token),
                Some(json!({
                    "company": format!("PG Interview Corp {suffix}"),
                    "role": "Senior Rust Engineer",
                    "level": "Senior",
                    "location": "Hà Nội",
                    "interviewDate": "2026-12",
                    "difficulty": "Hard",
                    "outcome": "Offer",
                    "roundsSummary": "HR -> Live Coding -> System Design",
                    "questions": [
                        { "question": "How does Tokio work?", "answerHint": "Work-stealing scheduler" }
                    ],
                    "content": "<p>Very thorough Rust interview</p><script>alert(1)</script>",
                    "tips": "Know PostgreSQL indexes",
                    "salaryRange": "60M+",
                    "tags": ["Rust", "PostgreSQL"],
                    "isAnonymous": true
                })),
            )
            .await?;
            if st != StatusCode::CREATED
                || created_iv.pointer("/interview/author/isAnonymous").and_then(Value::as_bool)
                    != Some(true)
                || created_iv.pointer("/interview/author/username").and_then(Value::as_str)
                    != Some("")
                || created_iv.pointer("/interview/isOwner").and_then(Value::as_bool) != Some(true)
            {
                return Err(format!(
                    "POST /api/interviews failed: status={st}, body={created_iv}"
                ));
            }
            let iv_oid = created_iv
                .pointer("/interview/id")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing interview.id: {created_iv}"))?;
            let iv_uuid = Uuid::parse_str(&iv_oid)
                .map_err(|e| format!("interview.id is not valid UUID ({iv_oid}): {e}"))?;
            let iv_slug = created_iv
                .pointer("/interview/slug")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing interview.slug: {created_iv}"))?;
            interview_ids.push(iv_uuid);

            let (st, iv_detail) = send_json(
                &app,
                Method::GET,
                &format!("/api/interviews/{iv_slug}"),
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || iv_detail.get("id").and_then(Value::as_str) != Some(iv_oid.as_str())
                || iv_detail
                    .get("content")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .contains("<script")
            {
                return Err(format!(
                    "GET /api/interviews/{{slug}} failed: status={st}, body={iv_detail}"
                ));
            }

            let (st, helpful_res) = send_json(
                &app,
                Method::POST,
                &format!("/api/interviews/{iv_oid}/helpful"),
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || helpful_res.get("helpfulCount").and_then(Value::as_u64) != Some(1)
                || helpful_res.get("hasMarkedHelpful").and_then(Value::as_bool) != Some(true)
            {
                return Err(format!(
                    "POST /api/interviews/{{id}}/helpful failed: status={st}, body={helpful_res}"
                ));
            }

            let (st, del_iv) = send_json(
                &app,
                Method::DELETE,
                &format!("/api/interviews/{iv_oid}"),
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK {
                return Err(format!(
                    "DELETE /api/interviews/{{id}} failed: status={st}, body={del_iv}"
                ));
            }

            // 6. Real-Time Comments, 2-Level Threaded Replies, @Author Tagging, Likes & Notifications
            let (st, peer_reg) = send_json(
                &app,
                Method::POST,
                "/api/Users",
                None,
                Some(json!({
                    "username": peer_username,
                    "email": peer_email,
                    "password": password,
                    "confirmPassword": password,
                    "fullName": "Peer Commenter",
                    "dateOfBirth": "1998-05-05",
                    "avatarImageUrl": "https://example.com/peer-avatar.png"
                })),
            )
            .await?;
            if st != StatusCode::CREATED {
                return Err(format!("peer register failed: status={st}, body={peer_reg}"));
            }
            let (st, peer_login) = send_json(
                &app,
                Method::POST,
                "/api/Users/Login",
                None,
                Some(json!({ "username": peer_username, "password": password })),
            )
            .await?;
            if st != StatusCode::OK {
                return Err(format!("peer login failed: status={st}, body={peer_login}"));
            }
            let peer_token = peer_login
                .get("token")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("peer login missing token: {peer_login}"))?;
            let peer_user_id_str = peer_login
                .get("userId")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("peer login missing userId: {peer_login}"))?;
            let peer_uuid = Uuid::parse_str(&peer_user_id_str)
                .map_err(|e| format!("peer userId invalid UUID ({peer_user_id_str}): {e}"))?;

            // Unauthenticated notifications stream must reject with 401
            let (st_unauth_stream, _) =
                send_json(&app, Method::GET, "/api/notifications/stream", None, None).await?;
            if st_unauth_stream != StatusCode::UNAUTHORIZED {
                return Err(format!(
                    "expected 401 for unauthenticated /api/notifications/stream, got {st_unauth_stream}"
                ));
            }

            // Open live SSE streams for post comments and User A notifications
            use futures_util::StreamExt as _;
            let comment_stream_req = Request::builder()
                .method(Method::GET)
                .uri(format!("/api/posts/{post_slug}/comments/stream"))
                .body(Body::empty())
                .map_err(|e| format!("failed to build comment stream req: {e}"))?;
            let comment_stream_res = app.call(comment_stream_req).await;
            if comment_stream_res.status() != StatusCode::OK
                || !comment_stream_res
                    .headers()
                    .get(header::CONTENT_TYPE)
                    .and_then(|v| v.to_str().ok())
                    .unwrap_or("")
                    .starts_with("text/event-stream")
                || comment_stream_res
                    .headers()
                    .get("x-accel-buffering")
                    .and_then(|v| v.to_str().ok())
                    != Some("no")
            {
                return Err(format!(
                    "comment SSE response headers invalid: status={}",
                    comment_stream_res.status()
                ));
            }
            let mut comment_sse = comment_stream_res.into_body().into_data_stream();
            let first_comment_chunk = tokio::time::timeout(
                std::time::Duration::from_secs(3),
                comment_sse.next(),
            )
            .await
            .map_err(|_| "timed out waiting for comment SSE connected event".to_string())?
            .and_then(Result::ok)
            .ok_or_else(|| "comment SSE stream closed before connected event".to_string())?;
            let first_comment_text = String::from_utf8_lossy(&first_comment_chunk);
            if !first_comment_text.contains("event: connected")
                || !first_comment_text.contains(&post_oid)
            {
                return Err(format!(
                    "unexpected comment SSE connected frame: {first_comment_text}"
                ));
            }

            let notif_stream_req = Request::builder()
                .method(Method::GET)
                .uri(format!("/api/notifications/stream?token={token}"))
                .body(Body::empty())
                .map_err(|e| format!("failed to build notification stream req: {e}"))?;
            let notif_stream_res = app.call(notif_stream_req).await;
            if notif_stream_res.status() != StatusCode::OK {
                return Err(format!(
                    "notification SSE status mismatch: {}",
                    notif_stream_res.status()
                ));
            }
            let mut notif_sse = notif_stream_res.into_body().into_data_stream();
            let first_notif_chunk = tokio::time::timeout(
                std::time::Duration::from_secs(3),
                notif_sse.next(),
            )
            .await
            .map_err(|_| "timed out waiting for notification SSE connected event".to_string())?
            .and_then(Result::ok)
            .ok_or_else(|| "notification SSE stream closed before connected event".to_string())?;
            let first_notif_text = String::from_utf8_lossy(&first_notif_chunk);
            if !first_notif_text.contains("event: connected")
                || !first_notif_text.contains("\"unreadCount\":0")
            {
                return Err(format!(
                    "unexpected notification SSE connected frame: {first_notif_text}"
                ));
            }

            // Peer comments on User A's post -> User A gets `post_comment` notification + SSE broadcasts
            let (st, root_created) = send_json(
                &app,
                Method::POST,
                &format!("/api/posts/{post_slug}/comments"),
                Some(&peer_token),
                Some(json!({ "content": "Bài viết tuyệt vời <script>alert(1)</script>!" })),
            )
            .await?;
            if st != StatusCode::CREATED {
                return Err(format!(
                    "POST root comment failed: status={st}, body={root_created}"
                ));
            }
            let root_id = root_created
                .pointer("/comment/id")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing comment.id: {root_created}"))?;
            if Uuid::parse_str(&root_id).is_err()
                || root_created
                    .pointer("/comment/content")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .contains('<')
            {
                return Err(format!(
                    "root comment UUID or XSS sanitization failed: {root_created}"
                ));
            }

            // Verify live SSE comment_created and notification_created frames arrived!
            let live_comment_frame = tokio::time::timeout(
                std::time::Duration::from_secs(3),
                comment_sse.next(),
            )
            .await
            .map_err(|_| "timed out waiting for live comment_created SSE frame".to_string())?
            .and_then(Result::ok)
            .ok_or_else(|| "comment SSE closed early".to_string())?;
            let live_comment_text = String::from_utf8_lossy(&live_comment_frame);
            if !live_comment_text.contains("comment_created") || !live_comment_text.contains(&root_id)
            {
                return Err(format!("unexpected comment SSE frame: {live_comment_text}"));
            }

            let live_notif_frame = tokio::time::timeout(
                std::time::Duration::from_secs(3),
                notif_sse.next(),
            )
            .await
            .map_err(|_| "timed out waiting for live notification_created SSE frame".to_string())?
            .and_then(Result::ok)
            .ok_or_else(|| "notification SSE closed early".to_string())?;
            let live_notif_text = String::from_utf8_lossy(&live_notif_frame);
            if !live_notif_text.contains("notification_created")
                || !live_notif_text.contains("post_comment")
            {
                return Err(format!("unexpected notification SSE frame: {live_notif_text}"));
            }

            // User A replies to Peer's root comment -> auto-tags Peer + sends `reply` notification to Peer
            let (st, reply1_created) = send_json(
                &app,
                Method::POST,
                &format!("/api/posts/{post_oid}/comments"),
                Some(&token),
                Some(json!({
                    "content": "Cảm ơn bạn đã đọc!",
                    "parentId": root_id,
                    "replyToCommentId": root_id
                })),
            )
            .await?;
            if st != StatusCode::CREATED
                || reply1_created.pointer("/comment/parentId").and_then(Value::as_str)
                    != Some(root_id.as_str())
                || reply1_created
                    .pointer("/comment/replyToUser/username")
                    .and_then(Value::as_str)
                    != Some(peer_username.as_str())
                || !reply1_created
                    .pointer("/comment/mentionedUsernames")
                    .and_then(Value::as_array)
                    .is_some_and(|arr| {
                        arr.iter()
                            .any(|m| m.as_str() == Some(peer_username.as_str()))
                    })
            {
                return Err(format!(
                    "reply1 auto-tag / threading mismatch: status={st}, body={reply1_created}"
                ));
            }
            let reply1_id = reply1_created
                .pointer("/comment/id")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing reply1 id: {reply1_created}"))?;

            // Peer replies to User A's reply (level 3 -> flattened to 2-level parentId == root_id!)
            let (st, reply2_created) = send_json(
                &app,
                Method::POST,
                &format!("/api/posts/{post_slug}/comments"),
                Some(&peer_token),
                Some(json!({
                    "content": format!("@{username} cảm ơn bạn nhiều!"),
                    "replyToCommentId": reply1_id
                })),
            )
            .await?;
            if st != StatusCode::CREATED
                || reply2_created.pointer("/comment/parentId").and_then(Value::as_str)
                    != Some(root_id.as_str())
                || reply2_created
                    .pointer("/comment/replyToCommentId")
                    .and_then(Value::as_str)
                    != Some(reply1_id.as_str())
                || reply2_created
                    .pointer("/comment/replyToUser/username")
                    .and_then(Value::as_str)
                    != Some(username.as_str())
            {
                return Err(format!(
                    "reply2 2-level flattening mismatch: status={st}, body={reply2_created}"
                ));
            }

            // Ownership check on PUT /api/comments/{id}
            let (st_forbidden, _) = send_json(
                &app,
                Method::PUT,
                &format!("/api/comments/{reply1_id}"),
                Some(&peer_token),
                Some(json!({ "content": "Attempted hijack" })),
            )
            .await?;
            if st_forbidden != StatusCode::FORBIDDEN {
                return Err(format!(
                    "expected 403 when non-owner edits comment, got {st_forbidden}"
                ));
            }

            let (st, edited_reply) = send_json(
                &app,
                Method::PUT,
                &format!("/api/comments/{reply1_id}"),
                Some(&token),
                Some(json!({ "content": format!("@{peer_username} đã chỉnh sửa phản hồi!") })),
            )
            .await?;
            if st != StatusCode::OK
                || edited_reply
                    .pointer("/comment/content")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .is_empty()
            {
                return Err(format!("PUT comment failed: status={st}, body={edited_reply}"));
            }

            // Peer likes User A's reply -> likeCount: 1, hasLiked: true, triggers `comment_like` notification
            let (st, liked_res) = send_json(
                &app,
                Method::POST,
                &format!("/api/comments/{reply1_id}/like"),
                Some(&peer_token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || liked_res.get("likeCount").and_then(Value::as_u64) != Some(1)
                || liked_res.get("hasLiked").and_then(Value::as_bool) != Some(true)
            {
                return Err(format!("POST comment like failed: status={st}, body={liked_res}"));
            }

            // Verify comment tree GET /api/posts/{slug}/comments
            let (st, tree_res) = send_json(
                &app,
                Method::GET,
                &format!("/api/posts/{post_slug}/comments"),
                Some(&peer_token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || tree_res.get("totalCount").and_then(Value::as_u64) != Some(3)
                || tree_res
                    .pointer("/comments/0/replies")
                    .and_then(Value::as_array)
                    .map_or(0, Vec::len)
                    != 2
            {
                return Err(format!(
                    "GET post comments tree mismatch: status={st}, body={tree_res}"
                ));
            }

            // Verify notifications list + mark one read + read-all for User A (expects 3 unread: post_comment, reply, comment_like)
            let (st, notif_list) = send_json(
                &app,
                Method::GET,
                "/api/notifications?limit=30",
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || notif_list.get("unreadCount").and_then(Value::as_u64) != Some(3)
            {
                return Err(format!(
                    "GET /api/notifications mismatch: status={st}, body={notif_list}"
                ));
            }
            let first_notif_id = notif_list
                .pointer("/notifications/0/id")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing notification id: {notif_list}"))?;

            let (st, read_one) = send_json(
                &app,
                Method::PATCH,
                &format!("/api/notifications/{first_notif_id}/read"),
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || read_one.get("isRead").and_then(Value::as_bool) != Some(true)
                || read_one.get("unreadCount").and_then(Value::as_u64) != Some(2)
            {
                return Err(format!(
                    "PATCH /api/notifications/{{id}}/read failed: status={st}, body={read_one}"
                ));
            }

            let (st, read_all) = send_json(
                &app,
                Method::POST,
                "/api/notifications/read-all",
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || read_all.get("unreadCount").and_then(Value::as_u64) != Some(0)
            {
                return Err(format!(
                    "POST /api/notifications/read-all failed: status={st}, body={read_all}"
                ));
            }

            // Post owner (User A) deletes Peer's root comment -> soft-deletes root + 2 replies (3 IDs)
            let (st, del_root) = send_json(
                &app,
                Method::DELETE,
                &format!("/api/comments/{root_id}"),
                Some(&token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || del_root
                    .get("deletedIds")
                    .and_then(Value::as_array)
                    .map_or(0, Vec::len)
                    != 3
            {
                return Err(format!(
                    "DELETE root comment failed: status={st}, body={del_root}"
                ));
            }

            let (st, empty_tree) = send_json(
                &app,
                Method::GET,
                &format!("/api/posts/{post_slug}/comments"),
                None,
                None,
            )
            .await?;
            if st != StatusCode::OK
                || empty_tree.get("totalCount").and_then(Value::as_u64) != Some(0)
            {
                return Err(format!(
                    "expected 0 comments after root delete: status={st}, body={empty_tree}"
                ));
            }

            drop(comment_sse);
            drop(notif_sse);

            // 7. Real-Time Chat: Directory, DM + Idempotency + Self-DM 400, Group + Add Members,
            //    Post Forwarding (dmAuthor + group), IDOR 403, Mark Read, and Live Chat SSE
            let (st, outsider_reg) = send_json(
                &app,
                Method::POST,
                "/api/Users",
                None,
                Some(json!({
                    "username": outsider_username,
                    "email": outsider_email,
                    "password": password,
                    "confirmPassword": password,
                    "fullName": "Outsider User",
                    "dateOfBirth": "1997-03-03",
                    "avatarImageUrl": "https://example.com/outsider.png"
                })),
            )
            .await?;
            if st != StatusCode::CREATED {
                return Err(format!(
                    "outsider register failed: status={st}, body={outsider_reg}"
                ));
            }
            let (st, outsider_login) = send_json(
                &app,
                Method::POST,
                "/api/Users/Login",
                None,
                Some(json!({ "username": outsider_username, "password": password })),
            )
            .await?;
            if st != StatusCode::OK {
                return Err(format!(
                    "outsider login failed: status={st}, body={outsider_login}"
                ));
            }
            let outsider_token = outsider_login
                .get("token")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("outsider login missing token: {outsider_login}"))?;
            let outsider_id_str = outsider_login
                .get("userId")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("outsider login missing userId: {outsider_login}"))?;
            let outsider_uuid = Uuid::parse_str(&outsider_id_str)
                .map_err(|e| format!("outsider userId invalid UUID ({outsider_id_str}): {e}"))?;

            // Unauthenticated chat stream must reject with 401
            let (st_unauth_chat_stream, _) =
                send_json(&app, Method::GET, "/api/chat/stream", None, None).await?;
            if st_unauth_chat_stream != StatusCode::UNAUTHORIZED {
                return Err(format!(
                    "expected 401 for unauthenticated /api/chat/stream, got {st_unauth_chat_stream}"
                ));
            }

            // Directory search returns peer and excludes caller
            let (st, dir_res) = send_json(
                &app,
                Method::GET,
                &format!("/api/chat/users?q={peer_username}&limit=10"),
                Some(&token),
                None,
            )
            .await?;
            let dir_users = dir_res
                .get("users")
                .and_then(Value::as_array)
                .ok_or_else(|| format!("GET /api/chat/users missing users array: {dir_res}"))?;
            if st != StatusCode::OK
                || !dir_users
                    .iter()
                    .any(|u| u.get("username").and_then(Value::as_str) == Some(peer_username.as_str()))
                || dir_users
                    .iter()
                    .any(|u| u.get("username").and_then(Value::as_str) == Some(username.as_str()))
            {
                return Err(format!(
                    "GET /api/chat/users mismatch: status={st}, body={dir_res}"
                ));
            }

            // Self-DM must reject with 400
            let (st_self_dm, _) = send_json(
                &app,
                Method::POST,
                "/api/chat/direct",
                Some(&token),
                Some(json!({ "recipientUserId": user_uuid.to_string() })),
            )
            .await?;
            if st_self_dm != StatusCode::BAD_REQUEST {
                return Err(format!("expected 400 for self-DM, got {st_self_dm}"));
            }

            // Open User A's live chat SSE stream before chat mutations
            let chat_stream_req = Request::builder()
                .method(Method::GET)
                .uri(format!("/api/chat/stream?token={token}"))
                .body(Body::empty())
                .map_err(|e| format!("failed to build chat stream req: {e}"))?;
            let chat_stream_res = app.call(chat_stream_req).await;
            if chat_stream_res.status() != StatusCode::OK
                || !chat_stream_res
                    .headers()
                    .get(header::CONTENT_TYPE)
                    .and_then(|v| v.to_str().ok())
                    .unwrap_or("")
                    .starts_with("text/event-stream")
                || chat_stream_res
                    .headers()
                    .get("x-accel-buffering")
                    .and_then(|v| v.to_str().ok())
                    != Some("no")
            {
                return Err(format!(
                    "chat SSE response headers invalid: status={}",
                    chat_stream_res.status()
                ));
            }
            let mut chat_sse = chat_stream_res.into_body().into_data_stream();
            let first_chat_chunk = tokio::time::timeout(
                std::time::Duration::from_secs(3),
                chat_sse.next(),
            )
            .await
            .map_err(|_| "timed out waiting for chat SSE connected event".to_string())?
            .and_then(Result::ok)
            .ok_or_else(|| "chat SSE stream closed before connected event".to_string())?;
            let first_chat_text = String::from_utf8_lossy(&first_chat_chunk);
            if !first_chat_text.contains("event: connected")
                || !first_chat_text.contains("\"totalUnread\":0")
            {
                return Err(format!(
                    "unexpected chat SSE connected frame: {first_chat_text}"
                ));
            }

            // Create DM (201) + idempotent repeat (200 with identical conversation.id)
            let (st_dm1, dm1) = send_json(
                &app,
                Method::POST,
                "/api/chat/direct",
                Some(&token),
                Some(json!({ "recipientUsername": peer_username })),
            )
            .await?;
            if st_dm1 != StatusCode::CREATED {
                return Err(format!("POST /api/chat/direct failed: status={st_dm1}, body={dm1}"));
            }
            let dm_id_str = dm1
                .pointer("/conversation/id")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("DM missing conversation.id: {dm1}"))?;
            let dm_uuid = Uuid::parse_str(&dm_id_str)
                .map_err(|e| format!("DM id invalid UUID ({dm_id_str}): {e}"))?;
            conversation_ids.push(dm_uuid);
            if dm1.pointer("/conversation/peerUser/username").and_then(Value::as_str)
                != Some(peer_username.as_str())
                || dm1.pointer("/conversation/title").and_then(Value::as_str)
                    != Some("Peer Commenter")
            {
                return Err(format!("DM peerUser/title mismatch: {dm1}"));
            }

            // Consume conversation_created SSE frame for DM
            let dm_created_frame = tokio::time::timeout(
                std::time::Duration::from_secs(3),
                chat_sse.next(),
            )
            .await
            .map_err(|_| "timed out waiting for DM conversation_created SSE frame".to_string())?
            .and_then(Result::ok)
            .ok_or_else(|| "chat SSE closed early on DM".to_string())?;
            let dm_created_text = String::from_utf8_lossy(&dm_created_frame);
            if !dm_created_text.contains("conversation_created")
                || !dm_created_text.contains(&dm_id_str)
            {
                return Err(format!("unexpected DM SSE frame: {dm_created_text}"));
            }

            // Idempotent DM lookup from peer side -> 200 OK with same conversation ID
            let (st_dm2, dm2) = send_json(
                &app,
                Method::POST,
                "/api/chat/direct",
                Some(&peer_token),
                Some(json!({ "recipientUserId": user_uuid.to_string() })),
            )
            .await?;
            if st_dm2 != StatusCode::OK
                || dm2.pointer("/conversation/id").and_then(Value::as_str)
                    != Some(dm_id_str.as_str())
            {
                return Err(format!(
                    "idempotent POST /api/chat/direct mismatch: status={st_dm2}, body={dm2}"
                ));
            }

            // Cannot add members to a direct conversation -> 400
            let (st_dm_add, _) = send_json(
                &app,
                Method::POST,
                &format!("/api/chat/conversations/{dm_id_str}/members"),
                Some(&token),
                Some(json!({ "memberIds": [outsider_uuid.to_string()] })),
            )
            .await?;
            if st_dm_add != StatusCode::BAD_REQUEST {
                return Err(format!(
                    "expected 400 when adding member to DM, got {st_dm_add}"
                ));
            }

            // Create group chat (User A + Peer) -> 201
            let (st_grp, grp_res) = send_json(
                &app,
                Method::POST,
                "/api/chat/groups",
                Some(&token),
                Some(json!({
                    "title": format!("Nhóm Rust E2E {suffix}"),
                    "memberIds": [peer_uuid.to_string()]
                })),
            )
            .await?;
            if st_grp != StatusCode::CREATED
                || grp_res.pointer("/conversation/kind").and_then(Value::as_str) != Some("group")
                || grp_res.pointer("/conversation/memberCount").and_then(Value::as_u64) != Some(2)
            {
                return Err(format!(
                    "POST /api/chat/groups failed: status={st_grp}, body={grp_res}"
                ));
            }
            let group_id_str = grp_res
                .pointer("/conversation/id")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("group missing conversation.id: {grp_res}"))?;
            let group_uuid = Uuid::parse_str(&group_id_str)
                .map_err(|e| format!("group id invalid UUID ({group_id_str}): {e}"))?;
            conversation_ids.push(group_uuid);

            // Consume group conversation_created SSE frame
            let _ = tokio::time::timeout(std::time::Duration::from_secs(3), chat_sse.next())
                .await
                .map_err(|_| "timed out waiting for group conversation_created SSE frame".to_string())?;

            // IDOR 403 checks: Outsider is NOT a member of DM or Group
            for (method, path, payload) in [
                (
                    Method::GET,
                    format!("/api/chat/conversations/{dm_id_str}/messages"),
                    None,
                ),
                (
                    Method::POST,
                    format!("/api/chat/conversations/{dm_id_str}/messages"),
                    Some(json!({ "content": "Intruder message" })),
                ),
                (
                    Method::POST,
                    format!("/api/chat/conversations/{dm_id_str}/read"),
                    None,
                ),
                (
                    Method::POST,
                    format!("/api/chat/conversations/{group_id_str}/members"),
                    Some(json!({ "memberIds": [outsider_uuid.to_string()] })),
                ),
                (
                    Method::POST,
                    "/api/chat/forward-post".to_string(),
                    Some(json!({ "postRef": post_slug, "conversationIds": [group_id_str] })),
                ),
            ] {
                let (st_idor, body_idor) =
                    send_json(&app, method, &path, Some(&outsider_token), payload).await?;
                if st_idor != StatusCode::FORBIDDEN {
                    return Err(format!(
                        "expected 403 IDOR on {path}, got {st_idor}: {body_idor}"
                    ));
                }
            }

            // Add Outsider to the group -> 200 with memberCount == 3
            let (st_add, add_res) = send_json(
                &app,
                Method::POST,
                &format!("/api/chat/conversations/{group_id_str}/members"),
                Some(&token),
                Some(json!({ "memberIds": [outsider_uuid.to_string()] })),
            )
            .await?;
            if st_add != StatusCode::OK
                || add_res.pointer("/conversation/memberCount").and_then(Value::as_u64) != Some(3)
            {
                return Err(format!(
                    "POST /api/chat/conversations/{{id}}/members failed: status={st_add}, body={add_res}"
                ));
            }
            // Consume conversation_updated SSE frame
            let upd_frame = tokio::time::timeout(std::time::Duration::from_secs(3), chat_sse.next())
                .await
                .map_err(|_| "timed out waiting for conversation_updated SSE frame".to_string())?
                .and_then(Result::ok)
                .ok_or_else(|| "chat SSE closed early on member add".to_string())?;
            if !String::from_utf8_lossy(&upd_frame).contains("conversation_updated") {
                return Err(format!(
                    "expected conversation_updated frame, got: {}",
                    String::from_utf8_lossy(&upd_frame)
                ));
            }

            // Oversized forward-post (>50 targets) must reject with 400 BEFORE DB lookups/mutations
            let oversized_convs: Vec<String> = (0..51)
                .map(|_| generate_uuid().to_string())
                .collect();
            let (st_oversized, oversized_body) = send_json(
                &app,
                Method::POST,
                "/api/chat/forward-post",
                Some(&peer_token),
                Some(json!({
                    "postRef": post_slug,
                    "conversationIds": oversized_convs
                })),
            )
            .await?;
            if st_oversized != StatusCode::BAD_REQUEST {
                return Err(format!(
                    "expected 400 for >50 forward-post targets, got {st_oversized}: {oversized_body}"
                ));
            }

            // Self dmAuthor on forward-post must reject with 400
            let (st_self_author, self_author_body) = send_json(
                &app,
                Method::POST,
                "/api/chat/forward-post",
                Some(&token),
                Some(json!({ "postRef": post_slug, "dmAuthor": true })),
            )
            .await?;
            if st_self_author != StatusCode::BAD_REQUEST
                || self_author_body.get("message").and_then(Value::as_str)
                    != Some("Cannot direct-message yourself as the post author")
            {
                return Err(format!(
                    "expected 400 self-dmAuthor error, got {st_self_author}: {self_author_body}"
                ));
            }

            // Peer forwards User A's post to BOTH post author DM (dmAuthor: true) AND the group!
            let (st_fwd, fwd_res) = send_json(
                &app,
                Method::POST,
                "/api/chat/forward-post",
                Some(&peer_token),
                Some(json!({
                    "postRef": post_slug,
                    "dmAuthor": true,
                    "conversationIds": [group_id_str],
                    "content": "Bài viết rất hay, mình muốn trao đổi thêm!"
                })),
            )
            .await?;
            if st_fwd != StatusCode::CREATED
                || fwd_res.get("forwardedCount").and_then(Value::as_u64) != Some(2)
                || fwd_res
                    .pointer("/messages/0/sharedPost/slug")
                    .and_then(Value::as_str)
                    != Some(post_slug.as_str())
                || fwd_res
                    .pointer("/messages/0/sharedPost/authorUsername")
                    .and_then(Value::as_str)
                    != Some(username.as_str())
            {
                return Err(format!(
                    "POST /api/chat/forward-post failed: status={st_fwd}, body={fwd_res}"
                ));
            }

            // Verify User A receives TWO live message_created SSE frames (DM + Group)
            let mut received_msg_events = 0usize;
            for _ in 0..2 {
                let frame = tokio::time::timeout(std::time::Duration::from_secs(3), chat_sse.next())
                    .await
                    .map_err(|_| "timed out waiting for forward-post message_created SSE frame".to_string())?
                    .and_then(Result::ok)
                    .ok_or_else(|| "chat SSE closed early on forward-post".to_string())?;
                let txt = String::from_utf8_lossy(&frame);
                if txt.contains("event: chat")
                    && txt.contains("message_created")
                    && txt.contains(&post_slug)
                {
                    received_msg_events += 1;
                } else {
                    return Err(format!("unexpected forward-post SSE frame: {txt}"));
                }
            }
            if received_msg_events != 2 {
                return Err(format!(
                    "expected 2 message_created SSE frames, got {received_msg_events}"
                ));
            }

            // Verify User A's conversation list reports totalUnread == 2
            let (st_convs, convs_res) = send_json(
                &app,
                Method::GET,
                "/api/chat/conversations?limit=50",
                Some(&token),
                None,
            )
            .await?;
            if st_convs != StatusCode::OK
                || convs_res.get("totalUnread").and_then(Value::as_u64) != Some(2)
            {
                return Err(format!(
                    "GET /api/chat/conversations unread mismatch: status={st_convs}, body={convs_res}"
                ));
            }

            // User A sends a direct text reply inside the DM -> 201 + live message_created SSE
            let (st_send, send_res) = send_json(
                &app,
                Method::POST,
                &format!("/api/chat/conversations/{dm_id_str}/messages"),
                Some(&token),
                Some(json!({ "content": "Cảm ơn bạn đã đọc bài viết nhé!" })),
            )
            .await?;
            if st_send != StatusCode::CREATED
                || send_res.pointer("/message/content").and_then(Value::as_str)
                    != Some("Cảm ơn bạn đã đọc bài viết nhé!")
                || send_res.pointer("/message/sharedPost").is_some()
            {
                return Err(format!(
                    "POST /api/chat/conversations/{{id}}/messages failed: status={st_send}, body={send_res}"
                ));
            }
            let own_msg_frame =
                tokio::time::timeout(std::time::Duration::from_secs(3), chat_sse.next())
                    .await
                    .map_err(|_| "timed out waiting for own message_created SSE frame".to_string())?
                    .and_then(Result::ok)
                    .ok_or_else(|| "chat SSE closed early on own message".to_string())?;
            if !String::from_utf8_lossy(&own_msg_frame).contains("message_created") {
                return Err(format!(
                    "expected own message_created frame, got: {}",
                    String::from_utf8_lossy(&own_msg_frame)
                ));
            }

            // Verify GET /api/chat/conversations/{dm_id}/messages returns both messages chronologically
            let (st_msgs, msgs_res) = send_json(
                &app,
                Method::GET,
                &format!("/api/chat/conversations/{dm_id_str}/messages?limit=50"),
                Some(&token),
                None,
            )
            .await?;
            if st_msgs != StatusCode::OK
                || msgs_res
                    .get("messages")
                    .and_then(Value::as_array)
                    .map_or(0, Vec::len)
                    != 2
                || msgs_res
                    .pointer("/messages/0/sharedPost/slug")
                    .and_then(Value::as_str)
                    != Some(post_slug.as_str())
                || msgs_res
                    .pointer("/messages/1/content")
                    .and_then(Value::as_str)
                    != Some("Cảm ơn bạn đã đọc bài viết nhé!")
            {
                return Err(format!(
                    "GET DM messages mismatch: status={st_msgs}, body={msgs_res}"
                ));
            }

            // Sending a message already bumped User A's last_read_at on the DM, so unreadCount is 0;
            // verify POST /api/chat/conversations/{group_id}/read drops totalUnread from 1 to 0 + SSE conversation_read!
            let (st_read, read_res) = send_json(
                &app,
                Method::POST,
                &format!("/api/chat/conversations/{group_id_str}/read"),
                Some(&token),
                None,
            )
            .await?;
            if st_read != StatusCode::OK
                || read_res.get("unreadCount").and_then(Value::as_u64) != Some(0)
                || read_res.get("totalUnread").and_then(Value::as_u64) != Some(0)
            {
                return Err(format!(
                    "POST /api/chat/conversations/{{id}}/read failed: status={st_read}, body={read_res}"
                ));
            }
            let read_frame = tokio::time::timeout(std::time::Duration::from_secs(3), chat_sse.next())
                .await
                .map_err(|_| "timed out waiting for conversation_read SSE frame".to_string())?
                .and_then(Result::ok)
                .ok_or_else(|| "chat SSE closed early on read".to_string())?;
            let read_text = String::from_utf8_lossy(&read_frame);
            if !read_text.contains("conversation_read") || !read_text.contains("\"totalUnread\":0") {
                return Err(format!("unexpected conversation_read SSE frame: {read_text}"));
            }

            drop(chat_sse);

            Ok(())
        }
        .await;

        let cleanup_res = cleanup_synthetic_data(
            &pool,
            &[
                username.as_str(),
                peer_username.as_str(),
                outsider_username.as_str(),
            ],
            &post_ids,
            &blog_ids,
            &interview_ids,
            &conversation_ids,
        )
        .await;
        let _ = std::fs::remove_dir_all(&images_dir);

        assert!(
            cleanup_res.is_ok(),
            "failed cleaning up synthetic PG rows: {cleanup_res:?}"
        );
        assert!(
            outcome.is_ok(),
            "live PostgreSQL HTTP round-trip failed: {outcome:?}"
        );
    }

    #[tokio::test]
    #[ignore = "requires live PostgreSQL"]
    async fn live_postgres_post_edit_round_trip() {
        let database_url = std::env::var("DATABASE_URL")
            .ok()
            .filter(|v| !v.is_empty())
            .unwrap_or_else(|| DEFAULT_LIVE_DATABASE_URL.to_string());
        let run_tag = generate_uuid().simple().to_string();
        let suffix = run_tag.get(..8).unwrap_or(&run_tag);
        let images_dir = std::env::temp_dir().join(format!("cnc_blog_post_edit_{suffix}"));

        let cfg = AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url,
            access_token_secret: TEST_JWT_SECRET.to_string(),
            session_secret: "live-pg-post-edit-session".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: images_dir.clone(),
            rauthy: None,
            livekit: None,
            s3: None,
        };

        let state = match state::build_state_with_config(cfg).await {
            Ok(s) => s,
            Err(err) => panic!("failed to initialize live PostgreSQL AppState: {err}"),
        };
        let pool = state.db.clone();
        let app = ExpressApp::new(build_app_router(state), "http://localhost:3000".to_string());

        let author_username = format!("edit_author_{suffix}");
        let author_email = format!("edit_author_{suffix}@example.test");
        let other_username = format!("edit_other_{suffix}");
        let other_email = format!("edit_other_{suffix}@example.test");
        let password = "EditPostTest123!";
        let mut post_ids: Vec<Uuid> = Vec::new();

        let outcome: Result<(), String> = async {
            // Register & log in Author and Other user
            for (uname, email, fname) in [
                (&author_username, &author_email, "Original Author"),
                (&other_username, &other_email, "Other Reader"),
            ] {
                let (st, reg) = send_json(
                    &app,
                    Method::POST,
                    "/api/Users",
                    None,
                    Some(json!({
                        "username": uname,
                        "email": email,
                        "password": password,
                        "confirmPassword": password,
                        "fullName": fname,
                        "dateOfBirth": "1999-01-01",
                        "avatarImageUrl": "https://example.com/avatar.png"
                    })),
                )
                .await?;
                if st != StatusCode::CREATED {
                    return Err(format!("register {uname} failed: {st} {reg}"));
                }
            }

            let (st, author_login) = send_json(
                &app,
                Method::POST,
                "/api/Users/Login",
                None,
                Some(json!({ "username": author_username, "password": password })),
            )
            .await?;
            if st != StatusCode::OK {
                return Err(format!("author login failed: {st} {author_login}"));
            }
            let author_token = author_login
                .get("token")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing author token: {author_login}"))?;
            let author_id = author_login
                .get("userId")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing author userId: {author_login}"))?;

            let (st, other_login) = send_json(
                &app,
                Method::POST,
                "/api/Users/Login",
                None,
                Some(json!({ "username": other_username, "password": password })),
            )
            .await?;
            if st != StatusCode::OK {
                return Err(format!("other login failed: {st} {other_login}"));
            }
            let other_token = other_login
                .get("token")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing other token: {other_login}"))?;

            // Create an article as Author
            let (st, created) = send_json(
                &app,
                Method::POST,
                "/api/Posts",
                Some(&author_token),
                Some(json!({
                    "title": format!("Old Post To Edit {suffix}"),
                    "content": "<p>Initial body</p>",
                    "description": "Initial summary",
                    "image": "https://example.com/initial-cover.png",
                    "categories": ["Rust", "Backend"]
                })),
            )
            .await?;
            if st != StatusCode::CREATED {
                return Err(format!("create post failed: {st} {created}"));
            }
            let post_id_str = created
                .pointer("/post/id")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing post.id: {created}"))?;
            let post_uuid = Uuid::parse_str(&post_id_str)
                .map_err(|e| format!("invalid post UUID: {e}"))?;
            post_ids.push(post_uuid);
            let orig_slug = created
                .pointer("/post/slug")
                .and_then(Value::as_str)
                .map(str::to_string)
                .ok_or_else(|| format!("missing post.slug: {created}"))?;

            // Viewer-aware isOwner / canEdit checks on GET /api/Posts/{slug} and GET /api/Posts/{uuid}
            let (st, anon_detail) = send_json(
                &app,
                Method::GET,
                &format!("/api/Posts/{orig_slug}"),
                None,
                None,
            )
            .await?;
            if st != StatusCode::OK
                || anon_detail.get("isOwner") != Some(&json!(false))
                || anon_detail.get("canEdit") != Some(&json!(false))
            {
                return Err(format!("anon detail mismatch: {st} {anon_detail}"));
            }

            let (st, owner_detail) = send_json(
                &app,
                Method::GET,
                &format!("/api/Posts/{post_id_str}"),
                Some(&author_token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || owner_detail.get("id").and_then(Value::as_str) != Some(post_id_str.as_str())
                || owner_detail.get("isOwner") != Some(&json!(true))
                || owner_detail.get("canEdit") != Some(&json!(true))
            {
                return Err(format!("owner UUID detail mismatch: {st} {owner_detail}"));
            }

            let (st, other_detail) = send_json(
                &app,
                Method::GET,
                &format!("/api/Posts/{orig_slug}"),
                Some(&other_token),
                None,
            )
            .await?;
            if st != StatusCode::OK
                || other_detail.get("isOwner") != Some(&json!(false))
                || other_detail.get("canEdit") != Some(&json!(false))
            {
                return Err(format!("other detail mismatch: {st} {other_detail}"));
            }

            // GET /api/Me/Posts returns only caller's posts
            let (st, my_posts) =
                send_json(&app, Method::GET, "/api/Me/Posts", Some(&author_token), None).await?;
            let found_mine = my_posts
                .get("posts")
                .and_then(Value::as_array)
                .is_some_and(|arr| {
                    arr.iter().any(|p| {
                        p.get("id").and_then(Value::as_str) == Some(post_id_str.as_str())
                            && p.get("canEdit") == Some(&json!(true))
                    })
                });
            if st != StatusCode::OK || !found_mine {
                return Err(format!("GET /api/Me/Posts missing author post: {st} {my_posts}"));
            }

            // Unauthenticated PUT -> 401
            let (st_unauth, _) = send_json(
                &app,
                Method::PUT,
                &format!("/api/Posts/{orig_slug}"),
                None,
                Some(json!({
                    "title": "No Auth",
                    "description": "No Auth",
                    "content": "<p>No Auth</p>"
                })),
            )
            .await?;
            if st_unauth != StatusCode::UNAUTHORIZED {
                return Err(format!("expected 401 on unauth PUT, got {st_unauth}"));
            }

            // Non-owner PUT -> 403
            let (st_forbid, _) = send_json(
                &app,
                Method::PUT,
                &format!("/api/Posts/{orig_slug}"),
                Some(&other_token),
                Some(json!({
                    "title": "Hijacked Title",
                    "description": "Hijacked Desc",
                    "content": "<p>Hijacked</p>"
                })),
            )
            .await?;
            if st_forbid != StatusCode::FORBIDDEN {
                return Err(format!("expected 403 on non-owner PUT, got {st_forbid}"));
            }

            // Owner PUT by slug: updates fields, strips XSS, keeps slug & user_id immutable
            let (st_put, put_res) = send_json(
                &app,
                Method::PUT,
                &format!("/api/Posts/{orig_slug}"),
                Some(&author_token),
                Some(json!({
                    "title": format!("Edited Old Post {suffix}"),
                    "description": "Edited summary",
                    "content": "<h2>Updated</h2><p>Clean body</p><script>alert(1)</script>",
                    "image": "https://example.com/updated-cover.png",
                    "categories": ["Rust", "Axum", "rust"],
                    "slug": "attempted-slug-change",
                    "user_id": Uuid::new_v4().to_string()
                })),
            )
            .await?;
            if st_put != StatusCode::OK
                || put_res.get("message").and_then(Value::as_str)
                    != Some("Post updated successfully")
                || put_res.pointer("/post/slug").and_then(Value::as_str)
                    != Some(orig_slug.as_str())
                || put_res.pointer("/post/user_id").and_then(Value::as_str)
                    != Some(author_id.as_str())
                || put_res.pointer("/post/title").and_then(Value::as_str)
                    != Some(format!("Edited Old Post {suffix}").as_str())
                || put_res.pointer("/post/categories") != Some(&json!(["Rust", "Axum"]))
                || put_res.pointer("/post/isOwner") != Some(&json!(true))
                || put_res.pointer("/post/canEdit") != Some(&json!(true))
                || put_res
                    .pointer("/post/content")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .contains("<script")
            {
                return Err(format!("owner PUT failed: {st_put} {put_res}"));
            }

            // Owner PATCH by UUID: partial update preserves existing content/description/image
            let (st_patch, patch_res) = send_json(
                &app,
                Method::PATCH,
                &format!("/api/Posts/{post_id_str}"),
                Some(&author_token),
                Some(json!({
                    "title": format!("Patched Title {suffix}")
                })),
            )
            .await?;
            if st_patch != StatusCode::OK
                || patch_res.pointer("/post/title").and_then(Value::as_str)
                    != Some(format!("Patched Title {suffix}").as_str())
                || patch_res.pointer("/post/description").and_then(Value::as_str)
                    != Some("Edited summary")
                || patch_res.pointer("/post/image").and_then(Value::as_str)
                    != Some("https://example.com/updated-cover.png")
                || patch_res.pointer("/post/slug").and_then(Value::as_str)
                    != Some(orig_slug.as_str())
            {
                return Err(format!("owner PATCH failed: {st_patch} {patch_res}"));
            }

            // NULL-owner orphaned post must reject edit with 403 and report isOwner/canEdit=false
            let orphan_id = generate_uuid();
            let orphan_slug = format!("orphan-legacy-post-{suffix}");
            post_ids.push(orphan_id);
            {
                let client = pool.get().await.map_err(|e| e.to_string())?;
                client
                    .execute(
                        "INSERT INTO posts (id, user_id, title, content, description, image, categories, slug) \
                         VALUES ($1, NULL, 'Orphan', '<p>Orphan</p>', 'Orphan', '', '{}', $2)",
                        &[&orphan_id, &orphan_slug],
                    )
                    .await
                    .map_err(|e| e.to_string())?;
            }
            let (st_orphan_get, orphan_get) = send_json(
                &app,
                Method::GET,
                &format!("/api/Posts/{orphan_slug}"),
                Some(&author_token),
                None,
            )
            .await?;
            if st_orphan_get != StatusCode::OK
                || orphan_get.get("isOwner") != Some(&json!(false))
                || orphan_get.get("canEdit") != Some(&json!(false))
            {
                return Err(format!("orphan GET mismatch: {st_orphan_get} {orphan_get}"));
            }
            let (st_orphan_put, _) = send_json(
                &app,
                Method::PUT,
                &format!("/api/Posts/{orphan_slug}"),
                Some(&author_token),
                Some(json!({
                    "title": "Steal Orphan",
                    "description": "Nope",
                    "content": "<p>Nope</p>"
                })),
            )
            .await?;
            if st_orphan_put != StatusCode::FORBIDDEN {
                return Err(format!(
                    "expected 403 on NULL-owner post PUT, got {st_orphan_put}"
                ));
            }

            // Missing post -> 404
            let (st_404, _) = send_json(
                &app,
                Method::PUT,
                &format!("/api/Posts/does-not-exist-{suffix}"),
                Some(&author_token),
                Some(json!({
                    "title": "Missing",
                    "description": "Missing",
                    "content": "<p>Missing</p>"
                })),
            )
            .await?;
            if st_404 != StatusCode::NOT_FOUND {
                return Err(format!("expected 404 on missing post PUT, got {st_404}"));
            }

            Ok(())
        }
        .await;

        let cleanup_res = cleanup_synthetic_data(
            &pool,
            &[author_username.as_str(), other_username.as_str()],
            &post_ids,
            &[],
            &[],
            &[],
        )
        .await;
        let _ = std::fs::remove_dir_all(&images_dir);

        assert!(
            cleanup_res.is_ok(),
            "failed cleaning up synthetic post-edit PG rows: {cleanup_res:?}"
        );
        assert!(
            outcome.is_ok(),
            "live PostgreSQL post-edit round-trip failed: {outcome:?}"
        );
    }
}
