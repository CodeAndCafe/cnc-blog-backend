//! `/api/me/cv` (authenticated owner CRUD), `/api/cv` (public CV index), and `/api/cv/{username}` (public CV lookup) handlers.

use axum::Router;
use axum::extract::{Path, Query, State};
use axum::http::{HeaderMap, HeaderValue, StatusCode, header};
use axum::response::Response;
use axum::routing::get;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use uuid::Uuid;

use super::super::error::{
    AppError, AppJson, CACHE_CONTROL_PRIVATE_NO_STORE, CACHE_CONTROL_PUBLIC_SWR, express_json,
    with_cache_control,
};
use super::super::middleware::auth::{AuthUser, extract_bearer_token, verify_jwt};
use super::super::models::cv::{
    CvEnvelopeResponse, CvProfile, PublicCvIndexEntry, PublicUserSummary, is_reserved_username,
    list_published_cv_index, load_cv_for_user, sanitize_and_validate_cv, upsert_cv_for_user_client,
};
use super::super::models::format_js_iso;
use super::super::models::post::PostDoc;
use super::super::models::user::UserDoc;
use super::super::state::AppState;

const MAX_CV_POSTS: i64 = 12;

/// Register `/api/me/cv`, `/api/cv`, and `/api/cv/{username}` routes.
pub fn routes() -> Router<AppState> {
    Router::new()
        .route("/api/me/cv", get(get_my_cv).put(upsert_my_cv))
        .route("/api/cv", get(list_public_cvs))
        .route("/api/cv/{username}", get(get_public_cv))
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct PublicCvIndexResponse {
    cvs: Vec<PublicCvIndexEntry>,
}

#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct CvUpdateRequest {
    #[serde(flatten)]
    cv: CvProfile,
    #[serde(default)]
    sync_account_profile: Option<bool>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct CvSaveResponse {
    message: &'static str,
    user: PublicUserSummary,
    cv: CvProfile,
    posts: Vec<Value>,
    is_customized: bool,
    is_owner: bool,
    updated_at: String,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct PublicCvQuery {
    include_posts: Option<String>,
}

fn should_include_posts(raw: Option<&str>) -> bool {
    !raw.map(str::trim)
        .is_some_and(|v| v.eq_ignore_ascii_case("false") || v == "0")
}

async fn fetch_user_posts(
    state: &AppState,
    user_id: Uuid,
    is_owner: bool,
) -> Result<Vec<Value>, AppError> {
    let posts = PostDoc::list_active_summaries_by_user(&state.db, user_id, MAX_CV_POSTS).await?;
    Ok(posts
        .iter()
        .map(|post| {
            let mut val = post.to_list_json();
            if let Value::Object(ref mut map) = val {
                map.insert("isOwner".to_string(), Value::Bool(is_owner));
                map.insert("canEdit".to_string(), Value::Bool(is_owner));
            }
            val
        })
        .collect())
}

/// `GET /api/me/cv` — fetch the authenticated user's CV studio state + authored blog posts.
async fn get_my_cv(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
) -> Result<Response, AppError> {
    let Some(user) = UserDoc::find_by_id(&state.db, auth_user.id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "User account not found".to_string(),
        ));
    };

    let ((cv, is_customized, updated_at), posts) = tokio::try_join!(
        load_cv_for_user(&state.db, &user),
        fetch_user_posts(&state, user.id, true),
    )?;

    let resp = CvEnvelopeResponse {
        user: PublicUserSummary::from_user(&user),
        cv,
        posts,
        is_customized,
        is_owner: true,
        updated_at,
    };
    Ok(with_cache_control(
        express_json(StatusCode::OK, &resp),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    ))
}

/// `PUT /api/me/cv` — validate, sanitize, and upsert the authenticated user's customizable CV.
async fn upsert_my_cv(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    AppJson(req): AppJson<CvUpdateRequest>,
) -> Result<Response, AppError> {
    let Some(mut user) = UserDoc::find_by_id(&state.db, auth_user.id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "User account not found".to_string(),
        ));
    };

    let clean_cv = sanitize_and_validate_cv(req.cv, &user)?;
    let sync_account_profile = req.sync_account_profile.unwrap_or(false);

    let updated_at = {
        let mut client = state.db.get().await?;
        let tx = client.transaction().await?;
        let updated_at = upsert_cv_for_user_client(&tx, &user, &clean_cv).await?;

        if sync_account_profile {
            let sync_full_name =
                (!clean_cv.full_name.is_empty()).then_some(clean_cv.full_name.as_str());
            let sync_avatar_url =
                (!clean_cv.avatar_url.is_empty()).then_some(clean_cv.avatar_url.as_str());
            UserDoc::update_profile_sync_client(&tx, user.id, sync_full_name, sync_avatar_url)
                .await?;
        }

        tx.commit().await?;
        updated_at
    };

    if sync_account_profile {
        if !clean_cv.full_name.is_empty() {
            user.full_name = clean_cv.full_name.clone();
        }
        if !clean_cv.avatar_url.is_empty() {
            user.avatar_image_url = Some(clean_cv.avatar_url.clone());
        }
    }

    let posts = fetch_user_posts(&state, user.id, true).await?;
    let resp = CvSaveResponse {
        message: "CV saved successfully",
        user: PublicUserSummary::from_user(&user),
        cv: clean_cv,
        posts,
        is_customized: true,
        is_owner: true,
        updated_at: format_js_iso(updated_at),
    };
    Ok(express_json(StatusCode::OK, &resp))
}

fn build_public_cv_index_response(cvs: Vec<PublicCvIndexEntry>) -> Response {
    let mut res = express_json(StatusCode::OK, &PublicCvIndexResponse { cvs });
    res.headers_mut().insert(
        header::CACHE_CONTROL,
        HeaderValue::from_static("public, max-age=60"),
    );
    res
}

/// `GET /api/cv` — unauthenticated, read-only index of published public CV usernames for sitemap discovery.
async fn list_public_cvs(State(state): State<AppState>) -> Result<Response, AppError> {
    let cvs = list_published_cv_index(&state.db).await?;
    Ok(build_public_cv_index_response(cvs))
}

/// `GET /api/cv/{username}` — public CV endpoint powering `<domain>/<username>`.
async fn get_public_cv(
    State(state): State<AppState>,
    Path(raw_username): Path<String>,
    Query(query): Query<PublicCvQuery>,
    headers: HeaderMap,
) -> Result<Response, AppError> {
    let username = raw_username.trim();
    if username.is_empty() || is_reserved_username(username) {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "CV not found".to_string(),
        ));
    }

    let Some(user) = UserDoc::find_by_username_case_insensitive(&state.db, username).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "User CV not found".to_string(),
        ));
    };

    let viewer_id = headers
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok())
        .and_then(|raw| extract_bearer_token(Some(raw)))
        .and_then(|tok| verify_jwt(tok, &state.config.access_token_secret).ok())
        .map(|u| u.id);
    let is_owner = viewer_id == Some(user.id);
    let include_posts = should_include_posts(query.include_posts.as_deref());

    let ((cv, is_customized, updated_at), fetched_posts) = if include_posts {
        tokio::try_join!(
            load_cv_for_user(&state.db, &user),
            fetch_user_posts(&state, user.id, is_owner),
        )?
    } else {
        (load_cv_for_user(&state.db, &user).await?, Vec::new())
    };

    if !cv.is_published && !is_owner {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "This CV is currently private".to_string(),
        ));
    }

    let posts = if include_posts && cv.theme.show_posts {
        fetched_posts
    } else {
        Vec::new()
    };

    let resp = CvEnvelopeResponse {
        user: PublicUserSummary::from_user(&user),
        cv,
        posts,
        is_customized,
        is_owner,
        updated_at,
    };
    let cache_control = if viewer_id.is_some() || headers.contains_key(header::AUTHORIZATION) {
        CACHE_CONTROL_PRIVATE_NO_STORE
    } else {
        CACHE_CONTROL_PUBLIC_SWR
    };
    Ok(with_cache_control(
        express_json(StatusCode::OK, &resp),
        cache_control,
    ))
}

#[cfg(test)]
mod tests {
    use std::path::PathBuf;
    use std::sync::Arc;
    use std::time::Instant;

    use axum::body::{Body, to_bytes};
    use axum::http::{Method, Request};
    use serde_json::json;
    use tower::ServiceExt;

    use super::*;
    use crate::units::util::config::AppConfig;
    use crate::units::util::db::create_lazy_pool;
    use crate::units::util::realtime::RealtimeHub;
    use crate::units::util::state::{build_oidc_http_client, derive_cookie_key};

    fn lazy_test_state() -> Option<AppState> {
        let cfg = AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url: "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1"
                .to_string(),
            access_token_secret: "cv-handler-test-secret".to_string(),
            session_secret: "cv-handler-test-session".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: PathBuf::from("src/images"),
            rauthy: None,
            livekit: None,
            s3: None,
        };
        let db = create_lazy_pool(&cfg.database_url).ok()?;
        let http_client = build_oidc_http_client().ok()?;
        let cookie_key = derive_cookie_key(&cfg.session_secret);
        Some(AppState {
            config: Arc::new(cfg),
            db,
            http_client,
            cookie_key,
            start_time: Instant::now(),
            images_dir: PathBuf::from("src/images"),
            realtime: RealtimeHub::new(),
            presence: crate::units::util::presence::PresenceHub::new(),
            s3: None,
            sticker_rate_limiter: crate::units::util::stickers::StickerRateLimiter::new(),
        })
    }

    #[tokio::test]
    async fn public_cv_index_response_sets_cache_control_and_camel_case_json() {
        let res = build_public_cv_index_response(vec![PublicCvIndexEntry {
            username: "alex.rivera".to_string(),
            updated_at: "2025-12-02T16:59:26.000Z".to_string(),
        }]);
        assert_eq!(res.status(), StatusCode::OK);
        assert_eq!(
            res.headers()
                .get(header::CONTENT_TYPE)
                .and_then(|v| v.to_str().ok()),
            Some("application/json; charset=utf-8")
        );
        assert_eq!(
            res.headers()
                .get(header::CACHE_CONTROL)
                .and_then(|v| v.to_str().ok()),
            Some("public, max-age=60")
        );
        assert!(res.headers().get(header::ETAG).is_some());

        let bytes = to_bytes(res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        let parsed: Option<Value> = serde_json::from_slice(&bytes).ok();
        assert_eq!(
            parsed,
            Some(json!({
                "cvs": [
                    {
                        "username": "alex.rivera",
                        "updatedAt": "2025-12-02T16:59:26.000Z"
                    }
                ]
            }))
        );

        let empty_res = build_public_cv_index_response(Vec::new());
        assert_eq!(empty_res.status(), StatusCode::OK);
        assert_eq!(
            empty_res
                .headers()
                .get(header::CACHE_CONTROL)
                .and_then(|v| v.to_str().ok()),
            Some("public, max-age=60")
        );
        let empty_bytes = to_bytes(empty_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        assert_eq!(empty_bytes.as_ref(), br#"{"cvs":[]}"#);
    }

    #[tokio::test]
    async fn cv_routes_coexist_and_protect_owner_and_reserved_slugs() {
        let Some(state) = lazy_test_state() else {
            panic!("failed to build lazy AppState for cv router test");
        };
        let router = routes().with_state(state);

        // `/api/cv` is strictly read-only (`GET` only).
        for method in [Method::POST, Method::PUT, Method::DELETE] {
            let req = Request::builder()
                .method(method)
                .uri("/api/cv")
                .body(Body::empty())
                .ok();
            assert!(req.is_some());
            if let Some(req) = req {
                let res = router.clone().oneshot(req).await.ok();
                assert_eq!(
                    res.map(|r| r.status()),
                    Some(StatusCode::METHOD_NOT_ALLOWED)
                );
            }
        }

        // `/api/me/cv` remains strictly authenticated for both GET and PUT.
        for method in [Method::GET, Method::PUT] {
            let req = Request::builder()
                .method(method)
                .uri("/api/me/cv")
                .body(Body::empty())
                .ok();
            assert!(req.is_some());
            if let Some(req) = req {
                let res = router.clone().oneshot(req).await.ok();
                assert_eq!(res.map(|r| r.status()), Some(StatusCode::UNAUTHORIZED));
            }
        }

        // `/api/cv/{username}` rejects all reserved system/metadata paths with 404 before DB lookup.
        for reserved in [
            "manifest.webmanifest",
            "manifest.json",
            "icon.png",
            "apple-icon.png",
            "OPENGRAPH-IMAGE",
            "twitter-image",
            "messenger",
            "runtime-env.js",
            "brand",
            "ICONS",
            "me",
        ] {
            let req = Request::builder()
                .method(Method::GET)
                .uri(format!("/api/cv/{reserved}"))
                .body(Body::empty())
                .ok();
            assert!(req.is_some());
            if let Some(req) = req {
                let res = router.clone().oneshot(req).await.ok();
                assert_eq!(
                    res.map(|r| r.status()),
                    Some(StatusCode::NOT_FOUND),
                    "expected 404 for reserved CV slug {reserved:?}"
                );
            }
        }
    }

    #[test]
    fn should_include_posts_defaults_true_and_honors_false_variants() {
        assert!(should_include_posts(None));
        assert!(should_include_posts(Some("")));
        assert!(should_include_posts(Some("true")));
        assert!(should_include_posts(Some("1")));
        assert!(!should_include_posts(Some("false")));
        assert!(!should_include_posts(Some("FALSE")));
        assert!(!should_include_posts(Some(" false ")));
        assert!(!should_include_posts(Some("0")));
    }
}
