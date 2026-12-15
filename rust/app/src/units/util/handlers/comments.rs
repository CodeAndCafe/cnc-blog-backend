//! Real-time Facebook-style post comments, 2-level threaded replies with `@Author` tagging,
//! likes, and SSE live comment stream (`/api/posts/{slug}/comments*`, `/api/comments/{id}*`).

use std::collections::HashSet;
use std::convert::Infallible;
use std::time::Duration;

use axum::Router;
use axum::extract::{Path, State};
use axum::http::header::HeaderName;
use axum::http::{HeaderMap, HeaderValue, StatusCode, header};
use axum::response::sse::{Event, KeepAlive, Sse};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post, put};
use chrono::Utc;
use futures_util::stream;
use serde::{Deserialize, Serialize};
use tokio::sync::{broadcast, watch};
use uuid::Uuid;

use super::super::error::{AppError, AppJson, express_json};
use super::super::middleware::auth::{AuthUser, extract_bearer_token, verify_jwt};
use super::super::models::comment::{
    CommentDoc, CommentViewJson, build_comment_tree, extract_mentioned_usernames,
    sanitize_comment_content,
};
use super::super::models::cv::sanitize_url;
use super::super::models::notification::{NotificationDoc, make_notification_preview};
use super::super::models::post::PostMeta;
use super::super::models::user::UserDoc;
use super::super::models::{generate_uuid, parse_uuid_id};
use super::super::realtime::{
    CommentStreamEvent, NotificationStreamEvent, SSE_RESYNC_DATA, SSE_RESYNC_EVENT,
};
use super::super::state::AppState;

const SSE_KEEPALIVE_SECS: u64 = 15;

/// JSON CRUD & like routes mounted under the standard JSON body-limit layer.
pub fn json_routes() -> Router<AppState> {
    Router::new()
        .route(
            "/api/posts/{slug}/comments",
            get(list_post_comments).post(create_post_comment),
        )
        .route(
            "/api/comments/{id}",
            put(update_comment).delete(delete_comment),
        )
        .route("/api/comments/{id}/like", post(toggle_comment_like))
}

/// Long-lived SSE stream route mounted without JSON body-limit or decompression wrappers.
pub fn sse_routes() -> Router<AppState> {
    Router::new().route(
        "/api/posts/{slug}/comments/stream",
        get(stream_post_comments),
    )
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct CreateCommentRequest {
    #[serde(default)]
    content: String,
    #[serde(default)]
    parent_id: Option<String>,
    #[serde(default)]
    reply_to_comment_id: Option<String>,
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct UpdateCommentRequest {
    #[serde(default)]
    content: String,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct CommentListResponse {
    post_id: Uuid,
    post_slug: String,
    total_count: usize,
    comments: Vec<CommentViewJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct CommentMutationResponse {
    message: &'static str,
    comment: CommentViewJson,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct CommentDeleteResponse {
    message: &'static str,
    deleted_ids: Vec<Uuid>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct CommentLikeResponse {
    comment_id: Uuid,
    like_count: usize,
    has_liked: bool,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct CommentConnectedEvent {
    post_id: Uuid,
    post_slug: String,
}

enum CommentSseState {
    Initial {
        post_id: Uuid,
        post_slug: String,
        rx: broadcast::Receiver<CommentStreamEvent>,
        shutdown_rx: watch::Receiver<bool>,
    },
    Subscribed {
        post_id: Uuid,
        rx: broadcast::Receiver<CommentStreamEvent>,
        shutdown_rx: watch::Receiver<bool>,
    },
}

fn parse_optional_comment_uuid(raw: Option<&str>) -> Result<Option<Uuid>, AppError> {
    match raw.map(str::trim).filter(|s| !s.is_empty()) {
        Some(value) => parse_uuid_id(value, "Comment").map(Some),
        None => Ok(None),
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

async fn resolve_author_profile(
    state: &AppState,
    user_id: Uuid,
) -> Result<(String, String, String), AppError> {
    let Some(user) = UserDoc::find_by_id(&state.db, user_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "User account not found".to_string(),
        ));
    };
    let full_name = if user.full_name.trim().is_empty() {
        user.username.clone()
    } else {
        user.full_name
    };
    let avatar_url = sanitize_url(user.avatar_image_url.as_deref().unwrap_or(""));
    Ok((user.username, full_name, avatar_url))
}

/// `GET /api/posts/{slug}/comments` — fetch the 2-level threaded comment tree for a post.
async fn list_post_comments(
    State(state): State<AppState>,
    Path(post_ref): Path<String>,
    headers: HeaderMap,
) -> Result<Response, AppError> {
    let Some(post) = PostMeta::find_active_by_id_or_slug(&state.db, &post_ref).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found".to_string(),
        ));
    };

    let viewer_id = optional_viewer_id(&headers, &state.config.access_token_secret);
    let docs = CommentDoc::list_active_by_post(&state.db, post.id).await?;
    let comments = build_comment_tree(&docs, viewer_id);
    let total_count: usize = comments.iter().map(|c| 1 + c.replies.len()).sum();

    Ok(express_json(
        StatusCode::OK,
        &CommentListResponse {
            post_id: post.id,
            post_slug: post.slug,
            total_count,
            comments,
        },
    ))
}

/// `GET /api/posts/{slug}/comments/stream` — live SSE feed filtered to `post.id`.
async fn stream_post_comments(
    State(state): State<AppState>,
    Path(post_ref): Path<String>,
) -> Result<Response, AppError> {
    let Some(post) = PostMeta::find_active_by_id_or_slug(&state.db, &post_ref).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found".to_string(),
        ));
    };

    let rx = state.realtime.subscribe_comments();
    let shutdown_rx = state.realtime.subscribe_shutdown();
    let initial_state = CommentSseState::Initial {
        post_id: post.id,
        post_slug: post.slug,
        rx,
        shutdown_rx,
    };

    let event_stream = stream::unfold(initial_state, |state| async move {
        match state {
            CommentSseState::Initial {
                post_id,
                post_slug,
                rx,
                shutdown_rx,
            } => {
                if *shutdown_rx.borrow() {
                    return None;
                }
                let connected = CommentConnectedEvent { post_id, post_slug };
                let payload = serde_json::to_string(&connected).unwrap_or_else(|_| "{}".into());
                let event = Event::default().event("connected").data(payload);
                Some((
                    Ok::<Event, Infallible>(event),
                    CommentSseState::Subscribed {
                        post_id,
                        rx,
                        shutdown_rx,
                    },
                ))
            }
            CommentSseState::Subscribed {
                post_id,
                mut rx,
                mut shutdown_rx,
            } => loop {
                if *shutdown_rx.borrow() {
                    return None;
                }
                tokio::select! {
                    biased;
                    changed = shutdown_rx.changed() => {
                        match changed {
                            Ok(()) if *shutdown_rx.borrow() => return None,
                            Ok(()) => {}
                            Err(_) => return None,
                        }
                    }
                    recv = rx.recv() => {
                        match recv {
                            Ok(ev) if ev.post_id == post_id => {
                                if let Ok(payload) = serde_json::to_string(&ev) {
                                    let event = Event::default().event("comment").data(payload);
                                    return Some((
                                        Ok::<Event, Infallible>(event),
                                        CommentSseState::Subscribed {
                                            post_id,
                                            rx,
                                            shutdown_rx,
                                        },
                                    ));
                                }
                            }
                            Ok(_) => {}
                            Err(broadcast::error::RecvError::Lagged(_)) => {
                                let event = Event::default()
                                    .event(SSE_RESYNC_EVENT)
                                    .data(SSE_RESYNC_DATA);
                                return Some((
                                    Ok::<Event, Infallible>(event),
                                    CommentSseState::Subscribed {
                                        post_id,
                                        rx,
                                        shutdown_rx,
                                    },
                                ));
                            }
                            Err(broadcast::error::RecvError::Closed) => return None,
                        }
                    }
                }
            },
        }
    });

    let mut res = Sse::new(event_stream)
        .keep_alive(
            KeepAlive::new()
                .interval(Duration::from_secs(SSE_KEEPALIVE_SECS))
                .text("ping"),
        )
        .into_response();

    let headers = res.headers_mut();
    headers.insert(
        header::CACHE_CONTROL,
        HeaderValue::from_static("no-cache, no-transform"),
    );
    headers.insert(
        HeaderName::from_static("x-accel-buffering"),
        HeaderValue::from_static("no"),
    );
    Ok(res)
}

/// `POST /api/posts/{slug}/comments` — create a top-level comment or 2-level flattened reply,
/// auto-tag replied authors, persist deduplicated notifications, and broadcast SSE events.
async fn create_post_comment(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(post_ref): Path<String>,
    AppJson(body): AppJson<CreateCommentRequest>,
) -> Result<Response, AppError> {
    let Some(post) = PostMeta::find_active_by_id_or_slug(&state.db, &post_ref).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Post not found".to_string(),
        ));
    };

    let content = sanitize_comment_content(&body.content)?;
    let mut mentioned_usernames = extract_mentioned_usernames(&content);

    let reply_to_param = parse_optional_comment_uuid(body.reply_to_comment_id.as_deref())?;
    let parent_param = parse_optional_comment_uuid(body.parent_id.as_deref())?;
    let target_lookup_id = reply_to_param.or(parent_param);

    let target_comment = if let Some(target_id) = target_lookup_id {
        let Some(found) = CommentDoc::find_active_by_id(&state.db, target_id).await? else {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Target comment not found".to_string(),
            ));
        };
        if found.post_id != post.id {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Target comment not found".to_string(),
            ));
        }
        Some(found)
    } else {
        None
    };

    let (parent_id, reply_to_comment_id, reply_to_user_id, reply_to_username, reply_to_full_name) =
        if let Some(ref target) = target_comment {
            if target.user_id != auth_user.id
                && !target.author_username.trim().is_empty()
                && !mentioned_usernames
                    .iter()
                    .any(|u| u.eq_ignore_ascii_case(&target.author_username))
            {
                mentioned_usernames.push(target.author_username.clone());
            }
            (
                Some(target.parent_id.unwrap_or(target.id)),
                Some(target.id),
                Some(target.user_id),
                Some(target.author_username.clone()),
                Some(target.author_full_name.clone()),
            )
        } else {
            (None, None, None, None, None)
        };

    let (author_username, author_full_name, author_avatar_url) =
        resolve_author_profile(&state, auth_user.id).await?;

    let now = Utc::now();
    let doc = CommentDoc {
        id: generate_uuid(),
        post_id: post.id,
        post_slug: post.slug.clone(),
        user_id: auth_user.id,
        author_username: author_username.clone(),
        author_full_name: author_full_name.clone(),
        author_avatar_url: author_avatar_url.clone(),
        parent_id,
        reply_to_comment_id,
        reply_to_user_id,
        reply_to_username,
        reply_to_full_name,
        mentioned_usernames: mentioned_usernames.clone(),
        content: content.clone(),
        like_user_ids: Vec::new(),
        deleted: false,
        created_at: now,
        updated_at: now,
    };

    doc.insert(&state.db).await?;

    // Deduplicated notifications (never notify the acting user).
    let mut notified_users: HashSet<Uuid> = HashSet::new();
    notified_users.insert(auth_user.id);
    let preview = make_notification_preview(&content);

    let mut pending_notifications: Vec<NotificationDoc> = Vec::new();

    // 1. Reply notification to replied comment's author.
    if let Some(ref target) = target_comment
        && notified_users.insert(target.user_id)
    {
        pending_notifications.push(NotificationDoc {
            id: generate_uuid(),
            recipient_user_id: target.user_id,
            actor_user_id: auth_user.id,
            actor_username: author_username.clone(),
            actor_full_name: author_full_name.clone(),
            actor_avatar_url: author_avatar_url.clone(),
            kind: "reply".to_string(),
            post_id: post.id,
            post_slug: post.slug.clone(),
            post_title: post.title.clone(),
            comment_id: doc.id,
            preview: preview.clone(),
            is_read: false,
            created_at: now,
        });
    }

    // 2. Mention notifications to users matching `@username` tokens (case-insensitive).
    if !mentioned_usernames.is_empty() {
        let mentioned_users =
            UserDoc::find_by_usernames_case_insensitive(&state.db, &mentioned_usernames).await?;
        for user in mentioned_users {
            if notified_users.insert(user.id) {
                pending_notifications.push(NotificationDoc {
                    id: generate_uuid(),
                    recipient_user_id: user.id,
                    actor_user_id: auth_user.id,
                    actor_username: author_username.clone(),
                    actor_full_name: author_full_name.clone(),
                    actor_avatar_url: author_avatar_url.clone(),
                    kind: "mention".to_string(),
                    post_id: post.id,
                    post_slug: post.slug.clone(),
                    post_title: post.title.clone(),
                    comment_id: doc.id,
                    preview: preview.clone(),
                    is_read: false,
                    created_at: now,
                });
            }
        }
    }

    // 3. Post-comment notification to post author if not yet notified.
    if let Some(post_author_id) = post.user_id
        && notified_users.insert(post_author_id)
    {
        pending_notifications.push(NotificationDoc {
            id: generate_uuid(),
            recipient_user_id: post_author_id,
            actor_user_id: auth_user.id,
            actor_username: author_username,
            actor_full_name: author_full_name,
            actor_avatar_url: author_avatar_url,
            kind: "post_comment".to_string(),
            post_id: post.id,
            post_slug: post.slug.clone(),
            post_title: post.title.clone(),
            comment_id: doc.id,
            preview,
            is_read: false,
            created_at: now,
        });
    }

    for notif in pending_notifications {
        notif.insert(&state.db).await?;
        let unread_count =
            NotificationDoc::count_unread(&state.db, notif.recipient_user_id).await?;
        state
            .realtime
            .publish_notification(NotificationStreamEvent {
                recipient_user_id: notif.recipient_user_id,
                kind: "notification_created",
                unread_count,
                notification: Some(notif.to_view_json()),
                notification_id: Some(notif.id),
            });
    }

    state.realtime.publish_comment(CommentStreamEvent {
        kind: "comment_created",
        post_id: post.id,
        post_slug: post.slug,
        comment_id: doc.id,
        parent_id: doc.parent_id,
        comment: Some(doc.to_view_json(None, Vec::new())),
        deleted_ids: Vec::new(),
        like_count: Some(0),
        actor_user_id: auth_user.id,
    });

    Ok(express_json(
        StatusCode::CREATED,
        &CommentMutationResponse {
            message: "Comment posted successfully",
            comment: doc.to_view_json(Some(auth_user.id), Vec::new()),
        },
    ))
}

/// `PUT /api/comments/{id}` — edit a comment (author only) and broadcast `comment_updated`.
async fn update_comment(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
    AppJson(body): AppJson<UpdateCommentRequest>,
) -> Result<Response, AppError> {
    let comment_id = parse_uuid_id(&raw_id, "Comment")?;
    let Some(existing) = CommentDoc::find_active_by_id(&state.db, comment_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Comment not found".to_string(),
        ));
    };

    if existing.user_id != auth_user.id {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You are not authorized to edit this comment".to_string(),
        ));
    }

    let content = sanitize_comment_content(&body.content)?;
    let mentioned_usernames = extract_mentioned_usernames(&content);

    let Some(updated) =
        CommentDoc::update_content(&state.db, existing.id, &content, &mentioned_usernames).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Comment not found".to_string(),
        ));
    };

    state.realtime.publish_comment(CommentStreamEvent {
        kind: "comment_updated",
        post_id: updated.post_id,
        post_slug: updated.post_slug.clone(),
        comment_id: updated.id,
        parent_id: updated.parent_id,
        comment: Some(updated.to_view_json(None, Vec::new())),
        deleted_ids: Vec::new(),
        like_count: Some(updated.like_user_ids.len()),
        actor_user_id: auth_user.id,
    });

    Ok(express_json(
        StatusCode::OK,
        &CommentMutationResponse {
            message: "Comment updated successfully",
            comment: updated.to_view_json(Some(auth_user.id), Vec::new()),
        },
    ))
}

/// `DELETE /api/comments/{id}` — soft-delete a comment and its replies (comment author or post owner).
async fn delete_comment(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
) -> Result<Response, AppError> {
    let comment_id = parse_uuid_id(&raw_id, "Comment")?;
    let Some(existing) = CommentDoc::find_active_by_id(&state.db, comment_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Comment not found".to_string(),
        ));
    };

    let is_comment_owner = existing.user_id == auth_user.id;
    let is_post_owner = if is_comment_owner {
        false
    } else {
        PostMeta::find_by_id(&state.db, existing.post_id)
            .await?
            .and_then(|p| p.user_id)
            == Some(auth_user.id)
    };

    if !is_comment_owner && !is_post_owner {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You are not authorized to delete this comment".to_string(),
        ));
    }

    let deleted_ids = CommentDoc::soft_delete_with_children(&state.db, existing.id).await?;

    state.realtime.publish_comment(CommentStreamEvent {
        kind: "comment_deleted",
        post_id: existing.post_id,
        post_slug: existing.post_slug,
        comment_id: existing.id,
        parent_id: existing.parent_id,
        comment: None,
        deleted_ids: deleted_ids.clone(),
        like_count: None,
        actor_user_id: auth_user.id,
    });

    Ok(express_json(
        StatusCode::OK,
        &CommentDeleteResponse {
            message: "Comment deleted successfully",
            deleted_ids,
        },
    ))
}

/// `POST /api/comments/{id}/like` — atomically toggle a like, notify author if newly liked, and broadcast.
async fn toggle_comment_like(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
) -> Result<Response, AppError> {
    let comment_id = parse_uuid_id(&raw_id, "Comment")?;
    let Some(existing) = CommentDoc::find_active_by_id(&state.db, comment_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Comment not found".to_string(),
        ));
    };

    let Some((like_count, has_liked)) =
        CommentDoc::toggle_like(&state.db, existing.id, auth_user.id).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Comment not found".to_string(),
        ));
    };

    if has_liked && existing.user_id != auth_user.id {
        let already_unread = NotificationDoc::has_unread_like_notification(
            &state.db,
            existing.user_id,
            auth_user.id,
            existing.id,
        )
        .await?;
        if !already_unread
            && let Some(actor_user) = UserDoc::find_by_id(&state.db, auth_user.id).await?
        {
            let post_title = PostMeta::find_by_id(&state.db, existing.post_id)
                .await?
                .map(|p| p.title)
                .unwrap_or_default();
            let actor_full_name = if actor_user.full_name.trim().is_empty() {
                actor_user.username.clone()
            } else {
                actor_user.full_name
            };
            let notif = NotificationDoc {
                id: generate_uuid(),
                recipient_user_id: existing.user_id,
                actor_user_id: auth_user.id,
                actor_username: actor_user.username,
                actor_full_name,
                actor_avatar_url: sanitize_url(
                    actor_user.avatar_image_url.as_deref().unwrap_or(""),
                ),
                kind: "comment_like".to_string(),
                post_id: existing.post_id,
                post_slug: existing.post_slug.clone(),
                post_title,
                comment_id: existing.id,
                preview: make_notification_preview(&existing.content),
                is_read: false,
                created_at: Utc::now(),
            };
            notif.insert(&state.db).await?;
            let unread_count =
                NotificationDoc::count_unread(&state.db, notif.recipient_user_id).await?;
            state
                .realtime
                .publish_notification(NotificationStreamEvent {
                    recipient_user_id: notif.recipient_user_id,
                    kind: "notification_created",
                    unread_count,
                    notification: Some(notif.to_view_json()),
                    notification_id: Some(notif.id),
                });
        }
    }

    state.realtime.publish_comment(CommentStreamEvent {
        kind: "comment_liked",
        post_id: existing.post_id,
        post_slug: existing.post_slug,
        comment_id: existing.id,
        parent_id: existing.parent_id,
        comment: None,
        deleted_ids: Vec::new(),
        like_count: Some(like_count),
        actor_user_id: auth_user.id,
    });

    Ok(express_json(
        StatusCode::OK,
        &CommentLikeResponse {
            comment_id: existing.id,
            like_count,
            has_liked,
        },
    ))
}
