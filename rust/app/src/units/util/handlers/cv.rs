//! `/api/me/cv` (authenticated owner CRUD) and `/api/cv/{username}` (public CV lookup) handlers.

use axum::Router;
use axum::extract::{Path, State};
use axum::http::{HeaderMap, StatusCode, header};
use axum::response::Response;
use axum::routing::get;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use uuid::Uuid;

use super::super::error::{AppError, AppJson, express_json};
use super::super::middleware::auth::{AuthUser, extract_bearer_token, verify_jwt};
use super::super::models::cv::{
    CvEnvelopeResponse, CvProfile, PublicUserSummary, is_reserved_username, load_cv_for_user,
    sanitize_and_validate_cv, upsert_cv_for_user_client,
};
use super::super::models::format_js_iso;
use super::super::models::post::PostDoc;
use super::super::models::user::UserDoc;
use super::super::state::AppState;

const MAX_CV_POSTS: i64 = 12;

/// Register `/api/me/cv` and `/api/cv/{username}` routes.
pub fn routes() -> Router<AppState> {
    Router::new()
        .route("/api/me/cv", get(get_my_cv).put(upsert_my_cv))
        .route("/api/cv/{username}", get(get_public_cv))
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

async fn fetch_user_posts(state: &AppState, user_id: Uuid) -> Result<Vec<Value>, AppError> {
    let posts = PostDoc::list_active_by_user(&state.db, user_id, MAX_CV_POSTS).await?;
    Ok(posts.iter().map(PostDoc::to_read_json).collect())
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

    let (cv, is_customized, updated_at) = load_cv_for_user(&state.db, &user).await?;
    let posts = fetch_user_posts(&state, user.id).await?;

    let resp = CvEnvelopeResponse {
        user: PublicUserSummary::from_user(&user),
        cv,
        posts,
        is_customized,
        is_owner: true,
        updated_at,
    };
    Ok(express_json(StatusCode::OK, &resp))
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

    let posts = fetch_user_posts(&state, user.id).await?;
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

/// `GET /api/cv/{username}` — public CV endpoint powering `<domain>/<username>`.
async fn get_public_cv(
    State(state): State<AppState>,
    Path(raw_username): Path<String>,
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

    let (cv, is_customized, updated_at) = load_cv_for_user(&state.db, &user).await?;

    if !cv.is_published && !is_owner {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "This CV is currently private".to_string(),
        ));
    }

    let posts = if cv.theme.show_posts {
        fetch_user_posts(&state, user.id).await?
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
    Ok(express_json(StatusCode::OK, &resp))
}
