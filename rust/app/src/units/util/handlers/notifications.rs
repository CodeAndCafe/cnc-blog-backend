//! Real-time per-user notifications REST endpoints and SSE stream (`/api/notifications*`).

use std::convert::Infallible;
use std::time::Duration;

use axum::Router;
use axum::extract::{Path, Query, State};
use axum::http::header::HeaderName;
use axum::http::{HeaderMap, HeaderValue, StatusCode, header};
use axum::response::sse::{Event, KeepAlive, Sse};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, patch, post};
use futures_util::stream;
use serde::{Deserialize, Serialize};
use tokio::sync::{broadcast, watch};
use uuid::Uuid;

use super::super::error::{AppError, express_json};
use super::super::middleware::auth::{AuthUser, extract_bearer_token, verify_jwt};
use super::super::models::notification::{NotificationDoc, NotificationViewJson};
use super::super::models::parse_uuid_id;
use super::super::realtime::{NotificationStreamEvent, SSE_RESYNC_DATA, SSE_RESYNC_EVENT};
use super::super::state::AppState;

const DEFAULT_NOTIFICATIONS_LIMIT: i64 = 30;
const MAX_NOTIFICATIONS_LIMIT: i64 = 100;
const SSE_KEEPALIVE_SECS: u64 = 15;

/// JSON REST routes mounted under the standard JSON body-limit layer.
pub fn json_routes() -> Router<AppState> {
    Router::new()
        .route("/api/notifications", get(list_notifications))
        .route(
            "/api/notifications/read-all",
            post(mark_all_notifications_read),
        )
        .route(
            "/api/notifications/{id}/read",
            patch(mark_notification_read),
        )
}

/// Long-lived SSE notification stream mounted without JSON body-limit or decompression wrappers.
pub fn sse_routes() -> Router<AppState> {
    Router::new().route("/api/notifications/stream", get(stream_notifications))
}

#[derive(Debug, Default, Deserialize)]
struct NotificationListQuery {
    limit: Option<i64>,
}

#[derive(Debug, Default, Deserialize)]
struct NotificationStreamQuery {
    token: Option<String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct NotificationListResponse {
    unread_count: u64,
    notifications: Vec<NotificationViewJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct NotificationReadResponse {
    id: Uuid,
    is_read: bool,
    unread_count: u64,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct NotificationReadAllResponse {
    unread_count: u64,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct NotificationConnectedEvent {
    unread_count: u64,
}

enum NotificationSseState {
    Initial {
        user_id: Uuid,
        unread_count: u64,
        rx: broadcast::Receiver<NotificationStreamEvent>,
        shutdown_rx: watch::Receiver<bool>,
    },
    Subscribed {
        user_id: Uuid,
        rx: broadcast::Receiver<NotificationStreamEvent>,
        shutdown_rx: watch::Receiver<bool>,
    },
}

/// `GET /api/notifications?limit=30` — list recent notifications and unread badge count.
async fn list_notifications(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Query(query): Query<NotificationListQuery>,
) -> Result<Response, AppError> {
    let limit = query
        .limit
        .unwrap_or(DEFAULT_NOTIFICATIONS_LIMIT)
        .clamp(1, MAX_NOTIFICATIONS_LIMIT);

    let docs = NotificationDoc::list_for_recipient(&state.db, auth_user.id, limit).await?;
    let unread_count = NotificationDoc::count_unread(&state.db, auth_user.id).await?;
    let notifications = docs.iter().map(NotificationDoc::to_view_json).collect();

    Ok(express_json(
        StatusCode::OK,
        &NotificationListResponse {
            unread_count,
            notifications,
        },
    ))
}

/// `GET /api/notifications/stream` — live SSE notification stream authenticated via
/// `Authorization: Bearer <jwt>` OR `?token=<jwt>` query param (for browser `EventSource`).
async fn stream_notifications(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(query): Query<NotificationStreamQuery>,
) -> Result<Response, AppError> {
    let header_token = headers
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok())
        .and_then(|raw| extract_bearer_token(Some(raw)));
    let query_token = query
        .token
        .as_deref()
        .map(str::trim)
        .filter(|tok| !tok.is_empty());

    let Some(token) = header_token.or(query_token) else {
        return Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "User is not authorized or token is missing".to_string(),
        ));
    };

    let auth_user = verify_jwt(token, &state.config.access_token_secret)?;

    let rx = state.realtime.subscribe_notifications();
    let shutdown_rx = state.realtime.subscribe_shutdown();
    let unread_count = NotificationDoc::count_unread(&state.db, auth_user.id).await?;

    let initial_state = NotificationSseState::Initial {
        user_id: auth_user.id,
        unread_count,
        rx,
        shutdown_rx,
    };

    let event_stream = stream::unfold(initial_state, |state| async move {
        match state {
            NotificationSseState::Initial {
                user_id,
                unread_count,
                rx,
                shutdown_rx,
            } => {
                if *shutdown_rx.borrow() {
                    return None;
                }
                let connected = NotificationConnectedEvent { unread_count };
                let payload = serde_json::to_string(&connected).unwrap_or_else(|_| "{}".into());
                let event = Event::default().event("connected").data(payload);
                Some((
                    Ok::<Event, Infallible>(event),
                    NotificationSseState::Subscribed {
                        user_id,
                        rx,
                        shutdown_rx,
                    },
                ))
            }
            NotificationSseState::Subscribed {
                user_id,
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
                            Ok(ev) if ev.recipient_user_id == user_id => {
                                if let Ok(payload) = serde_json::to_string(&ev) {
                                    let event = Event::default().event("notification").data(payload);
                                    return Some((
                                        Ok::<Event, Infallible>(event),
                                        NotificationSseState::Subscribed {
                                            user_id,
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
                                    NotificationSseState::Subscribed {
                                        user_id,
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
        HeaderValue::from_static("private, no-store, no-cache, no-transform"),
    );
    headers.insert(
        HeaderName::from_static("x-accel-buffering"),
        HeaderValue::from_static("no"),
    );
    Ok(res)
}

/// `PATCH /api/notifications/{id}/read` — mark one notification read and sync other tabs via SSE.
async fn mark_notification_read(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
) -> Result<Response, AppError> {
    let notif_id = parse_uuid_id(&raw_id, "Notification")?;
    let found = NotificationDoc::mark_read(&state.db, notif_id, auth_user.id).await?;
    if !found {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Notification not found".to_string(),
        ));
    }

    let unread_count = NotificationDoc::count_unread(&state.db, auth_user.id).await?;

    state
        .realtime
        .publish_notification(NotificationStreamEvent {
            recipient_user_id: auth_user.id,
            kind: "notification_read",
            unread_count,
            notification: None,
            notification_id: Some(notif_id),
        });

    Ok(express_json(
        StatusCode::OK,
        &NotificationReadResponse {
            id: notif_id,
            is_read: true,
            unread_count,
        },
    ))
}

/// `POST /api/notifications/read-all` — mark every unread notification read and broadcast to user tabs.
async fn mark_all_notifications_read(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
) -> Result<Response, AppError> {
    NotificationDoc::mark_all_read(&state.db, auth_user.id).await?;

    state
        .realtime
        .publish_notification(NotificationStreamEvent {
            recipient_user_id: auth_user.id,
            kind: "notifications_read_all",
            unread_count: 0,
            notification: None,
            notification_id: None,
        });

    Ok(express_json(
        StatusCode::OK,
        &NotificationReadAllResponse { unread_count: 0 },
    ))
}
