//! LiveKit 1-1 & group video/audio calling REST endpoints, signed webhook receiver,
//! SSE call event fan-out, and shutdown-aware stale-call reaper (`/api/chat/calls/*`, `/api/livekit/webhook`).

use std::collections::HashMap;
use std::time::Duration;

use axum::Router;
use axum::body::Bytes;
use axum::extract::{Path, State};
use axum::http::{HeaderMap, StatusCode, header};
use axum::response::Response;
use axum::routing::{get, post};
use deadpool_postgres::{GenericClient, Object};
use serde::{Deserialize, Serialize};
use uuid::Uuid;

use super::super::error::{
    AppError, AppJson, CACHE_CONTROL_PRIVATE_NO_STORE, express_json, with_cache_control,
};
use super::super::livekit::{LiveKitWebhookEvent, mint_access_token, verify_webhook_request};
use super::super::middleware::auth::AuthUser;
use super::super::models::call::{
    CallLeaveSource, CallMutationOutcome, ChatCallDoc, ChatCallViewJson, JoinCallOutcome,
    can_end_call, format_call_summary_message, parse_call_type,
};
use super::super::models::chat::{
    ChatConversationDoc, ChatMessageDoc, ChatUserDirectoryJson, make_message_preview,
};
use super::super::models::parse_uuid_id;
use super::super::models::user::UserDoc;
use super::super::realtime::ChatStreamEvent;
use super::super::state::AppState;
use super::chat::{
    broadcast_and_load_conversation_with_client, require_conversation_member_client,
    resolve_chat_user_client,
};

const REAPER_INTERVAL_SECS: u64 = 15;
const RINGING_TIMEOUT_SECS: i64 = 45;
const EMPTY_ACTIVE_TIMEOUT_SECS: i64 = 120;

const CODE_LIVEKIT_NOT_CONFIGURED: &str = "LIVEKIT_NOT_CONFIGURED";
const MSG_LIVEKIT_NOT_CONFIGURED: &str = "Video/audio calling is not configured on this server";

const CODE_CALL_ALREADY_ENDED: &str = "CALL_ALREADY_ENDED";
const MSG_CALL_ALREADY_ENDED: &str = "Call has already ended";

/// Authenticated JSON REST routes for calling (mounted under standard JSON body-limit layer).
pub fn json_routes() -> Router<AppState> {
    Router::new()
        .route("/api/chat/calls/config", get(get_call_config))
        .route("/api/chat/calls/active", get(list_active_calls))
        .route(
            "/api/chat/conversations/{id}/call/active",
            get(get_conversation_active_call),
        )
        .route(
            "/api/chat/conversations/{id}/call/start",
            post(start_or_join_call),
        )
        .route("/api/chat/calls/{call_id}/join", post(join_call))
        .route("/api/chat/calls/{call_id}/decline", post(decline_call))
        .route("/api/chat/calls/{call_id}/leave", post(leave_call))
        .route("/api/chat/calls/{call_id}/end", post(end_call))
}

/// Raw-body webhook route for LiveKit Server (`Content-Type: application/webhook+json`).
pub fn webhook_routes() -> Router<AppState> {
    Router::new().route("/api/livekit/webhook", post(livekit_webhook))
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct StartCallRequest {
    #[serde(default)]
    call_type: Option<String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct CodedErrorResponse {
    status: u16,
    code: &'static str,
    message: &'static str,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct CallConfigResponse {
    configured: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    livekit_url: Option<String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct ActiveCallsResponse {
    calls: Vec<ChatCallViewJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct OptionalCallResponse {
    call: Option<ChatCallViewJson>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct SingleCallResponse {
    call: ChatCallViewJson,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct CallTokenResponse {
    call: ChatCallViewJson,
    livekit_url: String,
    token: String,
    room_name: String,
    identity: String,
    joined_existing: bool,
}

#[derive(Debug, Serialize)]
struct WebhookOkResponse {
    ok: bool,
}

fn private_json<T: Serialize>(status: StatusCode, payload: &T) -> Response {
    with_cache_control(
        express_json(status, payload),
        CACHE_CONTROL_PRIVATE_NO_STORE,
    )
}

fn livekit_not_configured_response() -> Response {
    private_json(
        StatusCode::SERVICE_UNAVAILABLE,
        &CodedErrorResponse {
            status: StatusCode::SERVICE_UNAVAILABLE.as_u16(),
            code: CODE_LIVEKIT_NOT_CONFIGURED,
            message: MSG_LIVEKIT_NOT_CONFIGURED,
        },
    )
}

fn call_already_ended_response() -> Response {
    private_json(
        StatusCode::CONFLICT,
        &CodedErrorResponse {
            status: StatusCode::CONFLICT.as_u16(),
            code: CODE_CALL_ALREADY_ENDED,
            message: MSG_CALL_ALREADY_ENDED,
        },
    )
}

async fn resolve_initiator_fallback_if_missing(
    client: &impl GenericClient,
    initiator_id: Uuid,
    conv_members: &[super::super::models::chat::ChatParticipantJson],
    participants: &[super::super::models::call::ChatCallParticipantViewJson],
) -> Result<Option<ChatUserDirectoryJson>, AppError> {
    let found = conv_members.iter().any(|m| m.id == initiator_id)
        || participants.iter().any(|p| p.user_id == initiator_id);
    if found {
        return Ok(None);
    }
    Ok(UserDoc::find_by_id_client(client, initiator_id)
        .await?
        .as_ref()
        .map(ChatUserDirectoryJson::from_user))
}

async fn load_call_view_for_viewer_client(
    state: &AppState,
    client: &impl GenericClient,
    conv: &ChatConversationDoc,
    call: &ChatCallDoc,
    viewer_user_id: Uuid,
) -> Result<ChatCallViewJson, AppError> {
    let mut members_map =
        ChatConversationDoc::list_members_for_conversations_client(client, &[conv.id]).await?;
    state.presence.hydrate_participants_map(&mut members_map);
    let conv_members = members_map.get(&conv.id).map_or(&[][..], Vec::as_slice);
    let participants_map =
        ChatCallDoc::list_participants_for_calls_client(client, &[call.id]).await?;
    let participants = participants_map
        .get(&call.id)
        .map_or(&[][..], Vec::as_slice);
    let fallback = resolve_initiator_fallback_if_missing(
        client,
        call.initiator_id,
        conv_members,
        participants,
    )
    .await?;
    Ok(call.to_view_json(
        conv,
        viewer_user_id,
        conv_members,
        participants,
        fallback.as_ref(),
    ))
}

/// Broadcast a viewer-tailored SSE `call_started` / `call_updated` / `call_ended` event to every
/// member of `conv` (with accurate `totalUnread`) and return the caller's tailored `ChatCallViewJson`.
async fn broadcast_call_event_with_client(
    state: &AppState,
    client: &impl GenericClient,
    conv: &ChatConversationDoc,
    call: &ChatCallDoc,
    caller_id: Option<Uuid>,
    kind: &'static str,
) -> Result<ChatCallViewJson, AppError> {
    let mut members_map =
        ChatConversationDoc::list_members_for_conversations_client(client, &[conv.id]).await?;
    state.presence.hydrate_participants_map(&mut members_map);
    let conv_members = members_map.get(&conv.id).map_or(&[][..], Vec::as_slice);
    let participants_map =
        ChatCallDoc::list_participants_for_calls_client(client, &[call.id]).await?;
    let participants = participants_map
        .get(&call.id)
        .map_or(&[][..], Vec::as_slice);
    let fallback = resolve_initiator_fallback_if_missing(
        client,
        call.initiator_id,
        conv_members,
        participants,
    )
    .await?;

    let member_ids: Vec<Uuid> = conv_members.iter().map(|m| m.id).collect();
    let total_unread_map =
        ChatConversationDoc::count_total_unread_for_users_client(client, &member_ids).await?;

    let mut caller_view: Option<ChatCallViewJson> = None;

    for member in conv_members {
        let total_unread = total_unread_map.get(&member.id).copied().unwrap_or(0);
        let view = call.to_view_json(
            conv,
            member.id,
            conv_members,
            participants,
            fallback.as_ref(),
        );
        if caller_id == Some(member.id) {
            caller_view = Some(view.clone());
        }
        state.realtime.publish_chat(ChatStreamEvent {
            recipient_user_id: member.id,
            kind,
            total_unread,
            conversation: None,
            message: None,
            conversation_id: Some(conv.id),
            reader_user_id: None,
            last_read_at: None,
            call: Some(view),
            message_id: None,
            actor_user_id: None,
            emoji: None,
            reacted: None,
            reactions: None,
        });
    }

    let fallback_viewer = caller_id.unwrap_or(call.initiator_id);
    Ok(caller_view.unwrap_or_else(|| {
        call.to_view_json(
            conv,
            fallback_viewer,
            conv_members,
            participants,
            fallback.as_ref(),
        )
    }))
}

/// Persist the single idempotent Vietnamese call summary chat message, broadcast `message_created`,
/// and broadcast `call_ended` with up-to-date `totalUnread` to all members.
async fn finalize_and_broadcast_call(
    state: &AppState,
    client: &mut Object,
    conv: &ChatConversationDoc,
    finalized_call: &ChatCallDoc,
    caller_id: Option<Uuid>,
) -> ChatCallViewJson {
    let summary_text = format_call_summary_message(finalized_call);
    let preview = make_message_preview(&summary_text, None);

    match UserDoc::find_by_id_client(client, finalized_call.initiator_id).await {
        Ok(Some(initiator_doc)) => {
            let sender = ChatUserDirectoryJson::from_user(&initiator_doc);
            match ChatMessageDoc::insert_and_touch_conversation_client(
                client,
                finalized_call.conversation_id,
                &sender,
                &summary_text,
                None,
                None,
                &preview,
            )
            .await
            {
                Ok((msg_doc, updated_conv)) => {
                    let sender_nickname = ChatConversationDoc::get_member_nickname_client(
                        client,
                        finalized_call.conversation_id,
                        finalized_call.initiator_id,
                    )
                    .await
                    .ok()
                    .flatten();
                    let sticker_base_url = state.config.sticker_base_url();
                    let msg_view = msg_doc.to_view_json_full(
                        sender_nickname,
                        Vec::new(),
                        Vec::new(),
                        &sticker_base_url,
                    );
                    if let Err(err) = broadcast_and_load_conversation_with_client(
                        state,
                        client,
                        &updated_conv,
                        finalized_call.initiator_id,
                        "message_created",
                        Some(msg_view),
                    )
                    .await
                    {
                        tracing::warn!(
                            call_id = %finalized_call.id,
                            conversation_id = %finalized_call.conversation_id,
                            error = ?err,
                            "Post-commit call summary message broadcast failed"
                        );
                    }
                }
                Err(err) => {
                    tracing::warn!(
                        call_id = %finalized_call.id,
                        conversation_id = %finalized_call.conversation_id,
                        error = ?err,
                        "Failed to insert call summary message after atomic call finalization"
                    );
                }
            }
        }
        Ok(None) => {
            tracing::warn!(
                call_id = %finalized_call.id,
                initiator_id = %finalized_call.initiator_id,
                "Call initiator user missing; skipping summary message insert"
            );
        }
        Err(err) => {
            tracing::warn!(
                call_id = %finalized_call.id,
                error = ?err,
                "Failed loading initiator for call summary message"
            );
        }
    }

    match broadcast_call_event_with_client(
        state,
        client,
        conv,
        finalized_call,
        caller_id,
        "call_ended",
    )
    .await
    {
        Ok(view) => view,
        Err(err) => {
            tracing::warn!(
                call_id = %finalized_call.id,
                error = ?err,
                "Post-commit call_ended broadcast/reload failed; returning fallback view"
            );
            finalized_call.to_view_json(
                conv,
                caller_id.unwrap_or(finalized_call.initiator_id),
                &[],
                &[],
                None,
            )
        }
    }
}

/// `GET /api/chat/calls/config` — report whether LiveKit calling is configured (never exposes key/secret).
async fn get_call_config(
    State(state): State<AppState>,
    AuthUser(_auth_user): AuthUser,
) -> Response {
    let payload = match state.config.livekit.as_ref() {
        Some(lk) => CallConfigResponse {
            configured: true,
            livekit_url: Some(lk.url.clone()),
        },
        None => CallConfigResponse {
            configured: false,
            livekit_url: None,
        },
    };
    private_json(StatusCode::OK, &payload)
}

/// `GET /api/chat/calls/active` — list all live (`ringing` | `active`) calls in caller's conversations.
async fn list_active_calls(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
) -> Result<Response, AppError> {
    let client = state.db.get().await?;
    let live_rows = ChatCallDoc::list_live_for_user_client(&client, auth_user.id).await?;
    if live_rows.is_empty() {
        return Ok(private_json(
            StatusCode::OK,
            &ActiveCallsResponse { calls: Vec::new() },
        ));
    }

    let conv_ids: Vec<Uuid> = live_rows.iter().map(|(_, conv)| conv.id).collect();
    let call_ids: Vec<Uuid> = live_rows.iter().map(|(call, _)| call.id).collect();
    let mut members_map =
        ChatConversationDoc::list_members_for_conversations_client(&client, &conv_ids).await?;
    state.presence.hydrate_participants_map(&mut members_map);
    let participants_map =
        ChatCallDoc::list_participants_for_calls_client(&client, &call_ids).await?;

    let mut missing_initiators: Vec<Uuid> = Vec::new();
    for (call, conv) in &live_rows {
        let members = members_map.get(&conv.id).map_or(&[][..], Vec::as_slice);
        let participants = participants_map
            .get(&call.id)
            .map_or(&[][..], Vec::as_slice);
        let found = members.iter().any(|m| m.id == call.initiator_id)
            || participants.iter().any(|p| p.user_id == call.initiator_id);
        if !found && !missing_initiators.contains(&call.initiator_id) {
            missing_initiators.push(call.initiator_id);
        }
    }
    let fallback_map: HashMap<Uuid, ChatUserDirectoryJson> = if missing_initiators.is_empty() {
        HashMap::new()
    } else {
        UserDoc::find_by_ids(&state.db, &missing_initiators)
            .await?
            .iter()
            .map(|u| (u.id, ChatUserDirectoryJson::from_user(u)))
            .collect()
    };

    let calls: Vec<ChatCallViewJson> = live_rows
        .iter()
        .map(|(call, conv)| {
            let members = members_map.get(&conv.id).map_or(&[][..], Vec::as_slice);
            let participants = participants_map
                .get(&call.id)
                .map_or(&[][..], Vec::as_slice);
            call.to_view_json(
                conv,
                auth_user.id,
                members,
                participants,
                fallback_map.get(&call.initiator_id),
            )
        })
        .collect();

    Ok(private_json(StatusCode::OK, &ActiveCallsResponse { calls }))
}

/// `GET /api/chat/conversations/{id}/call/active` — fetch active/ringing call for a conversation, or `null`.
async fn get_conversation_active_call(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;
    let client = state.db.get().await?;
    let conv = require_conversation_member_client(&client, conv_id, auth_user.id).await?;

    let call_view = match ChatCallDoc::find_live_for_conversation_client(&client, conv_id).await? {
        Some(call) => Some(
            load_call_view_for_viewer_client(&state, &client, &conv, &call, auth_user.id).await?,
        ),
        None => None,
    };

    Ok(private_json(
        StatusCode::OK,
        &OptionalCallResponse { call: call_view },
    ))
}

/// `POST /api/chat/conversations/{id}/call/start` — idempotently start a new call (`201`) or join existing (`200`).
async fn start_or_join_call(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_id): Path<String>,
    AppJson(body): AppJson<StartCallRequest>,
) -> Result<Response, AppError> {
    let conv_id = parse_uuid_id(&raw_id, "Conversation")?;
    let call_type = parse_call_type(body.call_type.as_deref())?;

    let mut client = state.db.get().await?;
    let conv = require_conversation_member_client(&client, conv_id, auth_user.id).await?;

    let Some(lk_cfg) = state.config.livekit.as_ref() else {
        return Ok(livekit_not_configured_response());
    };

    let caller = resolve_chat_user_client(&client, auth_user.id).await?;

    let (call_doc, joined_existing) =
        ChatCallDoc::start_or_join_client(&mut client, conv_id, auth_user.id, call_type).await?;

    let token = mint_access_token(lk_cfg, &caller, &call_doc.room_name)?;
    let event_kind = if joined_existing {
        "call_updated"
    } else {
        "call_started"
    };

    let call_view = match broadcast_call_event_with_client(
        &state,
        &client,
        &conv,
        &call_doc,
        Some(auth_user.id),
        event_kind,
    )
    .await
    {
        Ok(view) => view,
        Err(err) => {
            tracing::warn!(
                call_id = %call_doc.id,
                conversation_id = %conv_id,
                error = ?err,
                "Post-commit call start/join broadcast failed; returning committed call"
            );
            call_doc.to_view_json(&conv, auth_user.id, &[], &[], Some(&caller))
        }
    };

    let status = if joined_existing {
        StatusCode::OK
    } else {
        StatusCode::CREATED
    };

    Ok(private_json(
        status,
        &CallTokenResponse {
            room_name: call_doc.room_name,
            livekit_url: lk_cfg.url.clone(),
            token,
            identity: auth_user.id.to_string(),
            joined_existing,
            call: call_view,
        },
    ))
}

/// `POST /api/chat/calls/{callId}/join` — join a live call and mint a LiveKit HS256 access token.
async fn join_call(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_call_id): Path<String>,
) -> Result<Response, AppError> {
    let call_id = parse_uuid_id(&raw_call_id, "Call")?;
    let mut client = state.db.get().await?;

    let Some(existing_call) = ChatCallDoc::find_by_id_client(&client, call_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Call not found".to_string(),
        ));
    };

    let conv =
        require_conversation_member_client(&client, existing_call.conversation_id, auth_user.id)
            .await?;

    let Some(lk_cfg) = state.config.livekit.as_ref() else {
        return Ok(livekit_not_configured_response());
    };

    let caller = resolve_chat_user_client(&client, auth_user.id).await?;

    let call_doc =
        match ChatCallDoc::join_existing_client(&mut client, call_id, auth_user.id).await? {
            JoinCallOutcome::Joined(doc) => *doc,
            JoinCallOutcome::AlreadyEnded => return Ok(call_already_ended_response()),
            JoinCallOutcome::NotFound => {
                return Err(AppError::StatusMessage(
                    StatusCode::NOT_FOUND,
                    "Call not found".to_string(),
                ));
            }
        };

    let token = mint_access_token(lk_cfg, &caller, &call_doc.room_name)?;
    let call_view = match broadcast_call_event_with_client(
        &state,
        &client,
        &conv,
        &call_doc,
        Some(auth_user.id),
        "call_updated",
    )
    .await
    {
        Ok(view) => view,
        Err(err) => {
            tracing::warn!(
                call_id = %call_doc.id,
                error = ?err,
                "Post-commit call join broadcast failed; returning committed call"
            );
            call_doc.to_view_json(&conv, auth_user.id, &[], &[], Some(&caller))
        }
    };

    Ok(private_json(
        StatusCode::OK,
        &CallTokenResponse {
            room_name: call_doc.room_name,
            livekit_url: lk_cfg.url.clone(),
            token,
            identity: auth_user.id.to_string(),
            joined_existing: true,
            call: call_view,
        },
    ))
}

/// `POST /api/chat/calls/{callId}/decline` — decline an incoming call (idempotent if already terminal).
async fn decline_call(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_call_id): Path<String>,
) -> Result<Response, AppError> {
    let call_id = parse_uuid_id(&raw_call_id, "Call")?;
    let mut client = state.db.get().await?;

    let Some(existing_call) = ChatCallDoc::find_by_id_client(&client, call_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Call not found".to_string(),
        ));
    };

    let conv =
        require_conversation_member_client(&client, existing_call.conversation_id, auth_user.id)
            .await?;

    let call_view = match ChatCallDoc::decline_client(
        &mut client,
        call_id,
        &conv.kind,
        auth_user.id,
    )
    .await?
    {
        CallMutationOutcome::NotFound => {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Call not found".to_string(),
            ));
        }
        CallMutationOutcome::AlreadyTerminal(call) | CallMutationOutcome::NoOp(call) => {
            load_call_view_for_viewer_client(&state, &client, &conv, &call, auth_user.id).await?
        }
        CallMutationOutcome::Updated(call) => match broadcast_call_event_with_client(
            &state,
            &client,
            &conv,
            &call,
            Some(auth_user.id),
            "call_updated",
        )
        .await
        {
            Ok(view) => view,
            Err(err) => {
                tracing::warn!(call_id = %call.id, error = ?err, "Decline call_updated broadcast failed");
                call.to_view_json(&conv, auth_user.id, &[], &[], None)
            }
        },
        CallMutationOutcome::Finalized(call) => {
            finalize_and_broadcast_call(&state, &mut client, &conv, &call, Some(auth_user.id)).await
        }
    };

    Ok(private_json(
        StatusCode::OK,
        &SingleCallResponse { call: call_view },
    ))
}

/// `POST /api/chat/calls/{callId}/leave` — leave a live call (idempotent if already terminal).
async fn leave_call(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_call_id): Path<String>,
) -> Result<Response, AppError> {
    let call_id = parse_uuid_id(&raw_call_id, "Call")?;
    let mut client = state.db.get().await?;

    let Some(existing_call) = ChatCallDoc::find_by_id_client(&client, call_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Call not found".to_string(),
        ));
    };

    let conv =
        require_conversation_member_client(&client, existing_call.conversation_id, auth_user.id)
            .await?;

    let call_view = match ChatCallDoc::leave_client(
        &mut client,
        call_id,
        &conv.kind,
        auth_user.id,
        CallLeaveSource::Explicit,
    )
    .await?
    {
        CallMutationOutcome::NotFound => {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Call not found".to_string(),
            ));
        }
        CallMutationOutcome::AlreadyTerminal(call) | CallMutationOutcome::NoOp(call) => {
            load_call_view_for_viewer_client(&state, &client, &conv, &call, auth_user.id).await?
        }
        CallMutationOutcome::Updated(call) => match broadcast_call_event_with_client(
            &state,
            &client,
            &conv,
            &call,
            Some(auth_user.id),
            "call_updated",
        )
        .await
        {
            Ok(view) => view,
            Err(err) => {
                tracing::warn!(call_id = %call.id, error = ?err, "Leave call_updated broadcast failed");
                call.to_view_json(&conv, auth_user.id, &[], &[], None)
            }
        },
        CallMutationOutcome::Finalized(call) => {
            finalize_and_broadcast_call(&state, &mut client, &conv, &call, Some(auth_user.id)).await
        }
    };

    Ok(private_json(
        StatusCode::OK,
        &SingleCallResponse { call: call_view },
    ))
}

/// `POST /api/chat/calls/{callId}/end` — end a call (initiator, group admin, or either direct member).
async fn end_call(
    State(state): State<AppState>,
    AuthUser(auth_user): AuthUser,
    Path(raw_call_id): Path<String>,
) -> Result<Response, AppError> {
    let call_id = parse_uuid_id(&raw_call_id, "Call")?;
    let mut client = state.db.get().await?;

    let Some(existing_call) = ChatCallDoc::find_by_id_client(&client, call_id).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::NOT_FOUND,
            "Call not found".to_string(),
        ));
    };

    let conv =
        require_conversation_member_client(&client, existing_call.conversation_id, auth_user.id)
            .await?;

    let Some(member_role) =
        ChatCallDoc::get_member_role_client(&client, conv.id, auth_user.id).await?
    else {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "You are not a member of this conversation".to_string(),
        ));
    };

    if !can_end_call(
        &conv.kind,
        existing_call.initiator_id,
        auth_user.id,
        &member_role,
    ) {
        return Err(AppError::StatusMessage(
            StatusCode::FORBIDDEN,
            "Only the call initiator or a group admin can end this call".to_string(),
        ));
    }

    let call_view = match ChatCallDoc::end_client(&mut client, call_id).await? {
        CallMutationOutcome::NotFound => {
            return Err(AppError::StatusMessage(
                StatusCode::NOT_FOUND,
                "Call not found".to_string(),
            ));
        }
        CallMutationOutcome::AlreadyTerminal(call)
        | CallMutationOutcome::NoOp(call)
        | CallMutationOutcome::Updated(call) => {
            load_call_view_for_viewer_client(&state, &client, &conv, &call, auth_user.id).await?
        }
        CallMutationOutcome::Finalized(call) => {
            finalize_and_broadcast_call(&state, &mut client, &conv, &call, Some(auth_user.id)).await
        }
    };

    Ok(private_json(
        StatusCode::OK,
        &SingleCallResponse { call: call_view },
    ))
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum WebhookCallAction<'a> {
    ParticipantJoined { room_name: &'a str, user_id: Uuid },
    ParticipantLeft { room_name: &'a str, user_id: Uuid },
    RoomFinished { room_name: &'a str },
}

fn parse_webhook_action(payload: &LiveKitWebhookEvent) -> Option<WebhookCallAction<'_>> {
    let room_name = payload
        .room
        .as_ref()
        .map(|r| r.name.trim())
        .filter(|s| !s.is_empty())?;
    let parse_participant_id = || {
        payload
            .participant
            .as_ref()
            .map(|p| p.identity.trim())
            .filter(|s| !s.is_empty())
            .and_then(|s| Uuid::parse_str(s).ok())
    };
    match payload.event.as_str() {
        "participant_joined" => Some(WebhookCallAction::ParticipantJoined {
            room_name,
            user_id: parse_participant_id()?,
        }),
        "participant_left" => Some(WebhookCallAction::ParticipantLeft {
            room_name,
            user_id: parse_participant_id()?,
        }),
        "room_finished" => Some(WebhookCallAction::RoomFinished { room_name }),
        _ => None,
    }
}

/// `POST /api/livekit/webhook` — verify LiveKit HS256 JWT + SHA-256 body digest and sync call state.
async fn livekit_webhook(
    State(state): State<AppState>,
    headers: HeaderMap,
    raw_body: Bytes,
) -> Result<Response, AppError> {
    let Some(lk_cfg) = state.config.livekit.as_ref() else {
        return Ok(livekit_not_configured_response());
    };

    let auth_header = headers
        .get(header::AUTHORIZATION)
        .and_then(|v| v.to_str().ok());
    verify_webhook_request(lk_cfg, auth_header, &raw_body)?;

    let payload: LiveKitWebhookEvent = serde_json::from_slice(&raw_body)
        .map_err(|e| AppError::BadRequest(format!("Invalid LiveKit webhook payload: {e}")))?;

    let Some(action) = parse_webhook_action(&payload) else {
        return Ok(express_json(
            StatusCode::OK,
            &WebhookOkResponse { ok: true },
        ));
    };

    let room_name = match action {
        WebhookCallAction::ParticipantJoined { room_name, .. }
        | WebhookCallAction::ParticipantLeft { room_name, .. }
        | WebhookCallAction::RoomFinished { room_name } => room_name,
    };

    let mut client = state.db.get().await?;
    let Some(call) = ChatCallDoc::find_by_room_name_client(&client, room_name).await? else {
        return Ok(express_json(
            StatusCode::OK,
            &WebhookOkResponse { ok: true },
        ));
    };
    let Some(conv) = ChatConversationDoc::find_by_id_client(&client, call.conversation_id).await?
    else {
        return Ok(express_json(
            StatusCode::OK,
            &WebhookOkResponse { ok: true },
        ));
    };

    match action {
        WebhookCallAction::ParticipantJoined { user_id, .. } => {
            if ChatConversationDoc::is_member_client(&client, conv.id, user_id).await?
                && let JoinCallOutcome::Joined(updated) =
                    ChatCallDoc::join_existing_client(&mut client, call.id, user_id).await?
                && let Err(err) = broadcast_call_event_with_client(
                    &state,
                    &client,
                    &conv,
                    &updated,
                    None,
                    "call_updated",
                )
                .await
            {
                tracing::warn!(call_id = %call.id, error = ?err, "Webhook participant_joined broadcast failed");
            }
        }
        WebhookCallAction::ParticipantLeft { user_id, .. } => {
            match ChatCallDoc::leave_client(
                &mut client,
                call.id,
                &conv.kind,
                user_id,
                CallLeaveSource::Webhook,
            )
            .await?
            {
                CallMutationOutcome::Updated(updated) => {
                    if let Err(err) = broadcast_call_event_with_client(
                        &state,
                        &client,
                        &conv,
                        &updated,
                        None,
                        "call_updated",
                    )
                    .await
                    {
                        tracing::warn!(call_id = %call.id, error = ?err, "Webhook participant_left broadcast failed");
                    }
                }
                CallMutationOutcome::Finalized(finalized) => {
                    let _ =
                        finalize_and_broadcast_call(&state, &mut client, &conv, &finalized, None)
                            .await;
                }
                CallMutationOutcome::NotFound
                | CallMutationOutcome::AlreadyTerminal(_)
                | CallMutationOutcome::NoOp(_) => {}
            }
        }
        WebhookCallAction::RoomFinished { .. } => {
            if let CallMutationOutcome::Finalized(finalized) =
                ChatCallDoc::finish_from_webhook_client(&mut client, call.id).await?
            {
                let _ =
                    finalize_and_broadcast_call(&state, &mut client, &conv, &finalized, None).await;
            }
        }
    }

    Ok(express_json(
        StatusCode::OK,
        &WebhookOkResponse { ok: true },
    ))
}

/// Sweep stale ringing calls (>45s -> `missed` / `timeout`) and zombie empty active calls (>120s -> `ended` / `empty_timeout`).
async fn reap_stale_calls(state: &AppState) {
    let mut client = match state.db.get().await {
        Ok(c) => c,
        Err(err) => {
            tracing::warn!(error = %err, "Call reaper failed to acquire DB connection");
            return;
        }
    };

    match ChatCallDoc::list_stale_ringing_ids_client(&client, RINGING_TIMEOUT_SECS).await {
        Ok(ids) => {
            for call_id in ids {
                match ChatCallDoc::reap_stale_ringing_client(
                    &mut client,
                    call_id,
                    RINGING_TIMEOUT_SECS,
                )
                .await
                {
                    Ok(Some(finalized)) => {
                        if let Ok(Some(conv)) = ChatConversationDoc::find_by_id_client(
                            &client,
                            finalized.conversation_id,
                        )
                        .await
                        {
                            let _ = finalize_and_broadcast_call(
                                state,
                                &mut client,
                                &conv,
                                &finalized,
                                None,
                            )
                            .await;
                        }
                    }
                    Ok(None) => {}
                    Err(err) => {
                        tracing::warn!(call_id = %call_id, error = ?err, "Call reaper failed to timeout ringing call");
                    }
                }
            }
        }
        Err(err) => {
            tracing::warn!(error = ?err, "Call reaper failed to query stale ringing calls");
        }
    }

    match ChatCallDoc::list_stale_empty_active_ids_client(&client, EMPTY_ACTIVE_TIMEOUT_SECS).await
    {
        Ok(ids) => {
            for call_id in ids {
                match ChatCallDoc::reap_stale_empty_active_client(
                    &mut client,
                    call_id,
                    EMPTY_ACTIVE_TIMEOUT_SECS,
                )
                .await
                {
                    Ok(Some(finalized)) => {
                        if let Ok(Some(conv)) = ChatConversationDoc::find_by_id_client(
                            &client,
                            finalized.conversation_id,
                        )
                        .await
                        {
                            let _ = finalize_and_broadcast_call(
                                state,
                                &mut client,
                                &conv,
                                &finalized,
                                None,
                            )
                            .await;
                        }
                    }
                    Ok(None) => {}
                    Err(err) => {
                        tracing::warn!(call_id = %call_id, error = ?err, "Call reaper failed to close empty active call");
                    }
                }
            }
        }
        Err(err) => {
            tracing::warn!(error = ?err, "Call reaper failed to query empty active calls");
        }
    }
}

/// Spawn the shutdown-aware background call reaper task (15s interval).
pub fn spawn_call_reaper(state: AppState) -> tokio::task::JoinHandle<()> {
    let mut shutdown_rx = state.realtime.subscribe_shutdown();
    tokio::spawn(async move {
        if *shutdown_rx.borrow_and_update() {
            return;
        }
        let interval_dur = Duration::from_secs(REAPER_INTERVAL_SECS);
        let mut ticker =
            tokio::time::interval_at(tokio::time::Instant::now() + interval_dur, interval_dur);
        ticker.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);

        loop {
            tokio::select! {
                biased;
                changed = shutdown_rx.changed() => {
                    if *shutdown_rx.borrow_and_update() || changed.is_err() {
                        break;
                    }
                }
                _ = ticker.tick() => {
                    if *shutdown_rx.borrow_and_update() {
                        break;
                    }
                    reap_stale_calls(&state).await;
                }
            }
        }
    })
}

#[cfg(test)]
mod tests {
    use std::path::PathBuf;
    use std::sync::Arc;
    use std::time::{Instant, SystemTime, UNIX_EPOCH};

    use axum::body::{Body, to_bytes};
    use axum::http::{Method, Request};
    use base64::Engine as _;
    use base64::engine::general_purpose::STANDARD;
    use jsonwebtoken::{Algorithm, EncodingKey, Header, encode};
    use serde_json::{Value, json};
    use sha2::{Digest, Sha256};

    use super::*;
    use crate::units::util::config::{AppConfig, LiveKitConfig};
    use crate::units::util::db::create_lazy_pool;
    use crate::units::util::livekit::LiveKitWebhookClaims;
    use crate::units::util::middleware::auth::{JwtUser, sign_jwt};
    use crate::units::util::middleware::routing::{ExpressApp, express_not_found_handler};
    use crate::units::util::realtime::RealtimeHub;
    use crate::units::util::state::{build_oidc_http_client, derive_cookie_key};

    const TEST_JWT_SECRET: &str = "calls-handler-test-jwt-secret";

    fn build_test_app(livekit: Option<LiveKitConfig>) -> (ExpressApp, AppState) {
        let database_url = "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1";
        let db = create_lazy_pool(database_url).expect("lazy pool");
        let http_client = build_oidc_http_client().expect("http client");
        let config = Arc::new(AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url: database_url.to_string(),
            access_token_secret: TEST_JWT_SECRET.to_string(),
            session_secret: "calls-handler-session-secret".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: PathBuf::from("src/images"),
            rauthy: None,
            livekit,
            s3: None,
        });
        let state = AppState {
            cookie_key: derive_cookie_key(&config.session_secret),
            config,
            db,
            http_client,
            start_time: Instant::now(),
            images_dir: PathBuf::from("src/images"),
            realtime: RealtimeHub::new(),
            presence: crate::units::util::presence::PresenceHub::new(),
            s3: None,
            sticker_rate_limiter: crate::units::util::stickers::StickerRateLimiter::new(),
        };
        let router = json_routes()
            .merge(webhook_routes())
            .method_not_allowed_fallback(express_not_found_handler)
            .fallback(express_not_found_handler)
            .with_state(state.clone());
        (
            ExpressApp::new(router, "http://localhost:3000".to_string()),
            state,
        )
    }

    fn bearer_for_test_user() -> String {
        let user = JwtUser {
            id: Uuid::new_v4(),
            username: "calltester".to_string(),
            email: "calltester@example.test".to_string(),
        };
        sign_jwt(user, TEST_JWT_SECRET).expect("sign test jwt")
    }

    #[tokio::test]
    async fn call_config_endpoint_requires_auth_and_never_exposes_secrets() {
        let (app_unconfigured, _) = build_test_app(None);
        let unauth_req = Request::builder()
            .method(Method::GET)
            .uri("/api/Chat/Calls/Config")
            .body(Body::empty())
            .expect("req");
        let unauth_res = app_unconfigured.call(unauth_req).await;
        assert_eq!(unauth_res.status(), StatusCode::UNAUTHORIZED);

        let token = bearer_for_test_user();
        let req = Request::builder()
            .method(Method::GET)
            .uri("/api/Chat/Calls/Config/")
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .body(Body::empty())
            .expect("req");
        let res = app_unconfigured.call(req).await;
        assert_eq!(res.status(), StatusCode::OK);
        assert_eq!(
            res.headers()
                .get(header::CACHE_CONTROL)
                .and_then(|v| v.to_str().ok()),
            Some(CACHE_CONTROL_PRIVATE_NO_STORE)
        );
        let bytes = to_bytes(res.into_body(), 4096).await.expect("body");
        let body: Value = serde_json::from_slice(&bytes).expect("json");
        assert_eq!(body, json!({ "configured": false }));

        let (app_configured, _) = build_test_app(Some(LiveKitConfig {
            url: "wss://livekit.codeandcafe.com".to_string(),
            api_key: "SECRET_API_KEY_VALUE".to_string(),
            api_secret: "SECRET_API_SECRET_VALUE".to_string(),
        }));
        let req2 = Request::builder()
            .method(Method::GET)
            .uri("/api/chat/calls/config")
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .body(Body::empty())
            .expect("req");
        let res2 = app_configured.call(req2).await;
        assert_eq!(res2.status(), StatusCode::OK);
        let bytes2 = to_bytes(res2.into_body(), 4096).await.expect("body");
        let raw_text = String::from_utf8_lossy(&bytes2);
        assert!(!raw_text.contains("SECRET_API_KEY_VALUE"));
        assert!(!raw_text.contains("SECRET_API_SECRET_VALUE"));
        let body2: Value = serde_json::from_slice(&bytes2).expect("json");
        assert_eq!(
            body2,
            json!({ "configured": true, "livekitUrl": "wss://livekit.codeandcafe.com" })
        );
    }

    #[tokio::test]
    async fn webhook_endpoint_returns_503_when_unconfigured_401_on_bad_sig_and_200_on_valid_unknown_room()
     {
        let (app_unconfigured, _) = build_test_app(None);
        let req_503 = Request::builder()
            .method(Method::POST)
            .uri("/api/LiveKit/Webhook/")
            .header(header::CONTENT_TYPE, "application/webhook+json")
            .body(Body::from(r#"{"event":"room_started"}"#))
            .expect("req");
        let res_503 = app_unconfigured.call(req_503).await;
        assert_eq!(res_503.status(), StatusCode::SERVICE_UNAVAILABLE);
        let bytes_503 = to_bytes(res_503.into_body(), 4096).await.expect("body");
        let json_503: Value = serde_json::from_slice(&bytes_503).expect("json");
        assert_eq!(json_503["code"], CODE_LIVEKIT_NOT_CONFIGURED);

        let lk = LiveKitConfig {
            url: "wss://livekit.codeandcafe.com".to_string(),
            api_key: "APILKTest".to_string(),
            api_secret: "super-secret-webhook-signing-key-123456".to_string(),
        };
        let (app_configured, _) = build_test_app(Some(lk.clone()));

        // Invalid signature -> 401.
        let req_401 = Request::builder()
            .method(Method::POST)
            .uri("/api/livekit/webhook")
            .header(header::CONTENT_TYPE, "application/webhook+json")
            .header(header::AUTHORIZATION, "not-a-valid-jwt")
            .body(Body::from(r#"{"event":"room_started"}"#))
            .expect("req");
        let res_401 = app_configured.call(req_401).await;
        assert_eq!(res_401.status(), StatusCode::UNAUTHORIZED);

        // Valid signed webhook with no room -> 200 {"ok":true} without hitting DB.
        let payload = br#"{"event":"track_published"}"#;
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_secs())
            .unwrap_or(0);
        let claims = LiveKitWebhookClaims {
            iss: lk.api_key.clone(),
            sha256: STANDARD.encode(Sha256::digest(payload)),
            nbf: Some(now.saturating_sub(5)),
            exp: Some(now.saturating_add(300)),
        };
        let key = EncodingKey::from_secret(lk.api_secret.as_bytes()).expect("key");
        let jwt = encode(&Header::new(Algorithm::HS256), &claims, &key).expect("encode");

        let req_200 = Request::builder()
            .method(Method::POST)
            .uri("/api/LiveKit/Webhook")
            .header(header::CONTENT_TYPE, "application/webhook+json")
            .header(header::AUTHORIZATION, jwt)
            .body(Body::from(payload.as_slice()))
            .expect("req");
        let res_200 = app_configured.call(req_200).await;
        assert_eq!(res_200.status(), StatusCode::OK);
        let bytes_200 = to_bytes(res_200.into_body(), 4096).await.expect("body");
        let json_200: Value = serde_json::from_slice(&bytes_200).expect("json");
        assert_eq!(json_200, json!({ "ok": true }));
    }

    #[tokio::test]
    async fn start_call_rejects_invalid_call_type_and_bad_uuid_before_db() {
        let (app, _) = build_test_app(None);
        let token = bearer_for_test_user();

        let bad_uuid_req = Request::builder()
            .method(Method::POST)
            .uri("/api/Chat/Conversations/not-a-uuid/Call/Start")
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(r#"{"callType":"audio"}"#))
            .expect("req");
        assert_eq!(
            app.call(bad_uuid_req).await.status(),
            StatusCode::BAD_REQUEST
        );

        let conv_id = Uuid::new_v4();
        let bad_type_req = Request::builder()
            .method(Method::POST)
            .uri(format!("/api/Chat/Conversations/{conv_id}/Call/Start"))
            .header(header::AUTHORIZATION, format!("Bearer {token}"))
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(r#"{"callType":"hologram"}"#))
            .expect("req");
        assert_eq!(
            app.call(bad_type_req).await.status(),
            StatusCode::BAD_REQUEST
        );
    }

    #[tokio::test]
    async fn call_reaper_exits_promptly_on_shutdown() {
        // Case 1: shutdown triggered immediately before spawned task polls.
        let (_, state_immediate) = build_test_app(None);
        let handle_immediate = spawn_call_reaper(state_immediate.clone());
        state_immediate.realtime.trigger_shutdown();
        let res_immediate = tokio::time::timeout(Duration::from_secs(2), handle_immediate).await;
        assert!(
            res_immediate.is_ok(),
            "reaper task hung on immediate shutdown"
        );

        // Case 2: shutdown triggered while reaper is parked in `tokio::select!`.
        let (_, state_parked) = build_test_app(None);
        let handle_parked = spawn_call_reaper(state_parked.clone());
        tokio::task::yield_now().await;
        state_parked.realtime.trigger_shutdown();
        let res_parked = tokio::time::timeout(Duration::from_secs(2), handle_parked).await;
        assert!(res_parked.is_ok(), "reaper task hung after parking");
    }

    #[test]
    fn coded_error_responses_match_contract_json() {
        let not_cfg = serde_json::to_value(CodedErrorResponse {
            status: 503,
            code: CODE_LIVEKIT_NOT_CONFIGURED,
            message: MSG_LIVEKIT_NOT_CONFIGURED,
        })
        .expect("serialize");
        assert_eq!(
            not_cfg,
            json!({
                "status": 503,
                "code": "LIVEKIT_NOT_CONFIGURED",
                "message": "Video/audio calling is not configured on this server"
            })
        );

        let ended = serde_json::to_value(CodedErrorResponse {
            status: 409,
            code: CODE_CALL_ALREADY_ENDED,
            message: MSG_CALL_ALREADY_ENDED,
        })
        .expect("serialize");
        assert_eq!(
            ended,
            json!({
                "status": 409,
                "code": "CALL_ALREADY_ENDED",
                "message": "Call has already ended"
            })
        );
    }

    fn sign_webhook_jwt(lk: &LiveKitConfig, payload: &[u8]) -> String {
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_secs())
            .unwrap_or(0);
        let claims = LiveKitWebhookClaims {
            iss: lk.api_key.clone(),
            sha256: STANDARD.encode(Sha256::digest(payload)),
            nbf: Some(now.saturating_sub(5)),
            exp: Some(now.saturating_add(300)),
        };
        let key = EncodingKey::from_secret(lk.api_secret.as_bytes()).expect("key");
        encode(&Header::new(Algorithm::HS256), &claims, &key).expect("encode")
    }

    #[test]
    fn parse_webhook_action_routes_call_events_and_skips_unrelated_or_malformed() {
        let uid = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0011);

        let left_event: LiveKitWebhookEvent = serde_json::from_value(json!({
            "event": "participant_left",
            "room": { "name": " cnc-call-123 " },
            "participant": { "identity": format!(" {uid} ") }
        }))
        .expect("parse participant_left");
        assert_eq!(
            parse_webhook_action(&left_event),
            Some(WebhookCallAction::ParticipantLeft {
                room_name: "cnc-call-123",
                user_id: uid,
            })
        );

        let joined_event: LiveKitWebhookEvent = serde_json::from_value(json!({
            "event": "participant_joined",
            "room": { "name": "cnc-call-123" },
            "participant": { "identity": uid.to_string() }
        }))
        .expect("parse participant_joined");
        assert_eq!(
            parse_webhook_action(&joined_event),
            Some(WebhookCallAction::ParticipantJoined {
                room_name: "cnc-call-123",
                user_id: uid,
            })
        );

        let finished_event: LiveKitWebhookEvent = serde_json::from_value(json!({
            "event": "room_finished",
            "room": { "name": "cnc-call-123" }
        }))
        .expect("parse room_finished");
        assert_eq!(
            parse_webhook_action(&finished_event),
            Some(WebhookCallAction::RoomFinished {
                room_name: "cnc-call-123",
            })
        );

        // Non-UUID participant identity, blank room, or non-call-lifecycle event -> None.
        let bad_identity: LiveKitWebhookEvent = serde_json::from_value(json!({
            "event": "participant_left",
            "room": { "name": "cnc-call-123" },
            "participant": { "identity": "egress-recorder" }
        }))
        .expect("parse bad identity");
        assert_eq!(parse_webhook_action(&bad_identity), None);

        let blank_room: LiveKitWebhookEvent = serde_json::from_value(json!({
            "event": "room_finished",
            "room": { "name": "   " }
        }))
        .expect("parse blank room");
        assert_eq!(parse_webhook_action(&blank_room), None);

        let track_published: LiveKitWebhookEvent = serde_json::from_value(json!({
            "event": "track_published",
            "room": { "name": "cnc-call-123" },
            "participant": { "identity": uid.to_string() }
        }))
        .expect("parse track_published");
        assert_eq!(parse_webhook_action(&track_published), None);
    }

    #[tokio::test]
    async fn webhook_endpoint_short_circuits_non_call_events_and_non_uuid_participant_left_before_db()
     {
        let lk = LiveKitConfig {
            url: "wss://livekit.codeandcafe.com".to_string(),
            api_key: "APILKTest".to_string(),
            api_secret: "super-secret-webhook-signing-key-123456".to_string(),
        };
        let (app, _) = build_test_app(Some(lk.clone()));

        for payload in [
            br#"{"event":"track_published","room":{"name":"cnc-call-abc"}}"#.as_slice(),
            br#"{"event":"room_started","room":{"name":"cnc-call-abc"}}"#.as_slice(),
            br#"{"event":"participant_left","room":{"name":"cnc-call-abc"},"participant":{"identity":"not-a-uuid"}}"#.as_slice(),
        ] {
            let jwt = sign_webhook_jwt(&lk, payload);
            let req = Request::builder()
                .method(Method::POST)
                .uri("/api/livekit/webhook")
                .header(header::CONTENT_TYPE, "application/webhook+json")
                .header(header::AUTHORIZATION, jwt)
                .body(Body::from(payload))
                .expect("req");
            let res = app.call(req).await;
            assert_eq!(res.status(), StatusCode::OK);
            let bytes = to_bytes(res.into_body(), 4096).await.expect("body");
            let body: Value = serde_json::from_slice(&bytes).expect("json");
            assert_eq!(body, json!({ "ok": true }));
        }
    }

    #[test]
    fn webhook_participant_left_vs_explicit_leave_handler_outcomes() {
        use crate::units::util::models::call::decide_leave_outcome_for_source;

        let init = Uuid::from_u128(101);
        let peer = Uuid::from_u128(202);

        // Parse an authentic LiveKit participant_left webhook body and verify handler routing.
        let raw_webhook = json!({
            "event": "participant_left",
            "room": { "name": "cnc-call-550e8400-e29b-41d4-a716-446655440099" },
            "participant": { "identity": peer.to_string() }
        });
        let event: LiveKitWebhookEvent = serde_json::from_value(raw_webhook).expect("webhook json");
        let Some(WebhookCallAction::ParticipantLeft { user_id, .. }) = parse_webhook_action(&event)
        else {
            panic!("expected WebhookCallAction::ParticipantLeft");
        };
        assert_eq!(user_id, peer);

        // Webhook participant_left on 1-1 active call with 1 peer still joined -> Updated (None), NOT Finalized.
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Webhook,
                "active",
                true,
                "direct",
                init,
                user_id,
                1,
            ),
            None
        );

        // Webhook participant_left on 1-1 active call when last peer drops (remaining_joined == 0) -> Finalized ("ended").
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Webhook,
                "active",
                true,
                "direct",
                init,
                init,
                0,
            ),
            Some(("ended", "completed"))
        );

        // Webhook participant_left during ringing (initiator transient reconnect) -> Updated (None), keeps ringing alive.
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Webhook,
                "ringing",
                false,
                "direct",
                init,
                init,
                0,
            ),
            None
        );

        // Explicit POST /api/chat/calls/{callId}/leave on 1-1 active call with 1 peer remaining -> Finalized immediately ("ended").
        assert_eq!(
            decide_leave_outcome_for_source(
                CallLeaveSource::Explicit,
                "active",
                true,
                "direct",
                init,
                user_id,
                1,
            ),
            Some(("ended", "completed"))
        );
    }
}
