//! Members-only `/api/interviews*` HTTP handlers (every route enforces `AuthUser` Bearer JWT).

use std::collections::HashSet;

use axum::Router;
use axum::extract::{Path, Query, State};
use axum::http::StatusCode;
use axum::response::Response;
use axum::routing::{get, post};
use chrono::Utc;
use serde::{Deserialize, Serialize};

use super::super::error::{AppError, AppJson, express_json};
use super::super::middleware::auth::AuthUser;
use super::super::models::generate_uuid;
use super::super::models::interview::{
    CreateInterviewInput, InterviewDoc, InterviewViewJson, validate_and_sanitize_input,
};
use super::super::models::slug::generate_post_slug;
use super::super::models::user::UserDoc;
use super::super::state::AppState;

/// Register all members-only `/api/interviews*` routes (every handler extracts `AuthUser`).
pub fn routes() -> Router<AppState> {
    Router::new()
        .route(
            "/api/interviews",
            get(list_interviews).post(create_interview),
        )
        .route(
            "/api/interviews/{id}",
            get(get_interview_detail)
                .put(update_interview)
                .delete(delete_interview),
        )
        .route("/api/interviews/{id}/helpful", post(toggle_helpful))
}

#[derive(Debug, Default, Deserialize)]
struct InterviewListQuery {
    search: Option<String>,
    difficulty: Option<String>,
    outcome: Option<String>,
    tag: Option<String>,
    sort: Option<String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct InterviewStats {
    total: usize,
    companies_count: usize,
    offer_rate: u64,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct InterviewListResponse {
    interviews: Vec<InterviewViewJson>,
    stats: InterviewStats,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct InterviewMutationResponse {
    message: &'static str,
    interview: InterviewViewJson,
}

#[derive(Debug, Serialize)]
struct MessageResponse {
    message: &'static str,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct HelpfulResponse {
    helpful_count: usize,
    has_marked_helpful: bool,
}

fn compute_stats(docs: &[InterviewDoc]) -> InterviewStats {
    let total = docs.len();
    let companies: HashSet<String> = docs
        .iter()
        .map(|d| d.company.trim().to_ascii_lowercase())
        .filter(|c| !c.is_empty())
        .collect();
    let offers = docs
        .iter()
        .filter(|d| {
            d.outcome.eq_ignore_ascii_case("Offer") || d.outcome.eq_ignore_ascii_case("Passed")
        })
        .count();
    let offer_rate = if total == 0 {
        0
    } else {
        ((offers as u64).saturating_mul(100)) / (total as u64)
    };
    InterviewStats {
        total,
        companies_count: companies.len(),
        offer_rate,
    }
}

/// `GET /api/interviews` (authenticated members only): list, filter, and sort shared experiences.
async fn list_interviews(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Query(query): Query<InterviewListQuery>,
) -> Result<Response, AppError> {
    let all_docs = InterviewDoc::list_active(&state.db).await?;
    let stats = compute_stats(&all_docs);

    let search_q = query
        .search
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_lowercase);
    let diff_q = query
        .difficulty
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty() && !s.eq_ignore_ascii_case("all"));
    let outcome_q = query
        .outcome
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty() && !s.eq_ignore_ascii_case("all"));
    let tag_q = query
        .tag
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty() && !s.eq_ignore_ascii_case("all"));
    let sort_mode = query.sort.as_deref().unwrap_or("newest");

    let mut filtered: Vec<InterviewDoc> = all_docs
        .into_iter()
        .filter(|doc| {
            if sort_mode.eq_ignore_ascii_case("mine") && doc.user_id != Some(auth_user.id) {
                return false;
            }
            if let Some(diff) = diff_q
                && !doc.difficulty.eq_ignore_ascii_case(diff)
            {
                return false;
            }
            if let Some(outcome) = outcome_q
                && !doc.outcome.eq_ignore_ascii_case(outcome)
            {
                return false;
            }
            if let Some(tag) = tag_q
                && !doc.tags.iter().any(|t| t.eq_ignore_ascii_case(tag))
            {
                return false;
            }
            if let Some(ref needle) = search_q {
                let in_meta = doc.company.to_lowercase().contains(needle)
                    || doc.role.to_lowercase().contains(needle)
                    || doc.level.to_lowercase().contains(needle)
                    || doc.location.to_lowercase().contains(needle)
                    || doc.rounds_summary.to_lowercase().contains(needle)
                    || doc.content.to_lowercase().contains(needle)
                    || doc.tips.to_lowercase().contains(needle)
                    || doc.tags.iter().any(|t| t.to_lowercase().contains(needle))
                    || doc
                        .questions
                        .iter()
                        .any(|q| q.question.to_lowercase().contains(needle));
                if !in_meta {
                    return false;
                }
            }
            true
        })
        .collect();

    if sort_mode.eq_ignore_ascii_case("helpful") {
        filtered.sort_by(|a, b| {
            b.helpful_user_ids
                .len()
                .cmp(&a.helpful_user_ids.len())
                .then_with(|| b.created_at.cmp(&a.created_at))
        });
    }

    let interviews = filtered
        .iter()
        .map(|doc| doc.to_view_json(auth_user.id))
        .collect();

    Ok(express_json(
        StatusCode::OK,
        &InterviewListResponse { interviews, stats },
    ))
}

/// `GET /api/interviews/{id}` (authenticated members only): fetch a single experience by oid/slug/id.
async fn get_interview_detail(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(id_or_slug): Path<String>,
) -> Result<Response, AppError> {
    let Some(doc) = InterviewDoc::find_active_by_id_or_slug(&state.db, &id_or_slug).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Interview experience not found".to_string(),
        ));
    };

    Ok(express_json(
        StatusCode::OK,
        &doc.to_view_json(auth_user.id),
    ))
}

/// `POST /api/interviews` (authenticated members only): share a new interview experience.
async fn create_interview(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    AppJson(body): AppJson<CreateInterviewInput>,
) -> Result<Response, AppError> {
    let valid = validate_and_sanitize_input(body)?;

    let user_opt = UserDoc::find_by_id(&state.db, auth_user.id).await?;
    let (author_username, author_full_name, author_avatar_url) = match user_opt {
        Some(u) => (
            u.username,
            u.full_name,
            u.avatar_image_url.unwrap_or_default(),
        ),
        None => (
            auth_user.username.clone(),
            auth_user.username.clone(),
            String::new(),
        ),
    };

    let id = generate_uuid();
    let simple_hex = id.simple().to_string();
    let short_id = simple_hex.get(..8).unwrap_or(&simple_hex);
    let base_slug = generate_post_slug(&format!("{} {}", valid.company, valid.role));
    let slug = if base_slug.is_empty() {
        format!("interview-{short_id}")
    } else {
        format!("{base_slug}-{short_id}")
    };
    let now = Utc::now();

    let doc = InterviewDoc {
        id,
        user_id: Some(auth_user.id),
        author_username,
        author_full_name,
        author_avatar_url,
        is_anonymous: valid.is_anonymous,
        company: valid.company,
        role: valid.role,
        level: valid.level,
        location: valid.location,
        interview_date: valid.interview_date,
        difficulty: valid.difficulty,
        outcome: valid.outcome,
        rounds_summary: valid.rounds_summary,
        questions: valid.questions,
        content: valid.content,
        tips: valid.tips,
        salary_range: valid.salary_range,
        tags: valid.tags,
        slug,
        helpful_user_ids: Vec::new(),
        deleted: false,
        created_at: now,
        updated_at: now,
    };

    doc.insert(&state.db).await?;
    let view = doc.to_view_json(auth_user.id);
    Ok(express_json(
        StatusCode::CREATED,
        &InterviewMutationResponse {
            message: "Interview experience shared successfully",
            interview: view,
        },
    ))
}

/// `PUT /api/interviews/{id}` (authenticated owner only): edit an existing experience.
async fn update_interview(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(id_or_slug): Path<String>,
    AppJson(body): AppJson<CreateInterviewInput>,
) -> Result<Response, AppError> {
    let Some(existing) = InterviewDoc::find_active_by_id_or_slug(&state.db, &id_or_slug).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Interview experience not found".to_string(),
        ));
    };

    if existing.user_id != Some(auth_user.id) {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You are not authorized to edit this interview experience".to_string(),
        ));
    }

    let valid = validate_and_sanitize_input(body)?;
    let Some(updated) = InterviewDoc::update_by_id(&state.db, existing.id, &valid).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Interview experience not found".to_string(),
        ));
    };

    Ok(express_json(
        StatusCode::OK,
        &InterviewMutationResponse {
            message: "Interview experience updated successfully",
            interview: updated.to_view_json(auth_user.id),
        },
    ))
}

/// `DELETE /api/interviews/{id}` (authenticated owner only): soft-delete an interview experience.
async fn delete_interview(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(id_or_slug): Path<String>,
) -> Result<Response, AppError> {
    let Some(existing) = InterviewDoc::find_active_by_id_or_slug(&state.db, &id_or_slug).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Interview experience not found".to_string(),
        ));
    };

    if existing.user_id != Some(auth_user.id) {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You are not authorized to delete this interview experience".to_string(),
        ));
    }

    InterviewDoc::soft_delete_by_id(&state.db, existing.id).await?;
    Ok(express_json(
        StatusCode::OK,
        &MessageResponse {
            message: "Interview experience deleted successfully",
        },
    ))
}

/// `POST /api/interviews/{id}/helpful` (authenticated members only): toggle helpful vote.
async fn toggle_helpful(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(id_or_slug): Path<String>,
) -> Result<Response, AppError> {
    let Some(existing) = InterviewDoc::find_active_by_id_or_slug(&state.db, &id_or_slug).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Interview experience not found".to_string(),
        ));
    };

    let Some((helpful_count, has_marked_helpful)) =
        InterviewDoc::toggle_helpful(&state.db, existing.id, auth_user.id).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Interview experience not found".to_string(),
        ));
    };

    Ok(express_json(
        StatusCode::OK,
        &HelpfulResponse {
            helpful_count,
            has_marked_helpful,
        },
    ))
}
