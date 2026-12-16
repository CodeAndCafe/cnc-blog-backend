//! LiveKit SFU HS256 access-token minting and constant-time SHA-256 webhook verification.

use std::time::{SystemTime, UNIX_EPOCH};

use axum::http::StatusCode;
use base64::Engine as _;
use base64::engine::general_purpose::STANDARD;
use jsonwebtoken::{Algorithm, DecodingKey, EncodingKey, Header, Validation, decode, encode};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use subtle::ConstantTimeEq;
use uuid::Uuid;

use super::config::LiveKitConfig;
use super::error::AppError;
use super::models::chat::ChatUserDirectoryJson;

/// Default LiveKit access token TTL: 6 hours (21,600 seconds).
pub const LIVEKIT_TOKEN_TTL_SECS: u64 = 6 * 3600;

/// Clock-skew leeway accepted on LiveKit webhook JWTs (seconds).
pub const LIVEKIT_WEBHOOK_LEEWAY_SECS: u64 = 60;

/// Canonical LiveKit room name prefix for CNC Blog chat calls.
pub const LIVEKIT_ROOM_PREFIX: &str = "cnc-call-";

/// Build the canonical LiveKit room name for a call (`cnc-call-{call_id}`).
pub fn room_name_for_call(call_id: Uuid) -> String {
    format!("{LIVEKIT_ROOM_PREFIX}{call_id}")
}

/// Video grant embedded inside a LiveKit HS256 Access Token (`video` claim).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct LiveKitVideoGrant {
    pub room_join: bool,
    pub room: String,
    pub can_publish: bool,
    pub can_subscribe: bool,
    pub can_publish_data: bool,
}

/// Compact participant metadata embedded as a JSON string in the LiveKit `metadata` claim.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct LiveKitParticipantMetadata {
    pub user_id: String,
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
}

/// Top-level LiveKit HS256 Access Token JWT claims.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct LiveKitAccessTokenClaims {
    pub iss: String,
    pub sub: String,
    pub jti: String,
    pub name: String,
    pub metadata: String,
    pub nbf: u64,
    pub exp: u64,
    pub video: LiveKitVideoGrant,
}

/// Verified JWT claims from a LiveKit webhook `Authorization` header.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct LiveKitWebhookClaims {
    pub iss: String,
    pub sha256: String,
    #[serde(default)]
    pub nbf: Option<u64>,
    #[serde(default)]
    pub exp: Option<u64>,
}

/// Room object inside a LiveKit webhook JSON payload.
#[derive(Debug, Clone, Default, Deserialize)]
pub struct LiveKitWebhookRoom {
    #[serde(default)]
    pub name: String,
}

/// Participant object inside a LiveKit webhook JSON payload.
#[derive(Debug, Clone, Default, Deserialize)]
pub struct LiveKitWebhookParticipant {
    #[serde(default)]
    pub identity: String,
}

/// Decoded LiveKit webhook event body (`application/webhook+json`).
#[derive(Debug, Clone, Default, Deserialize)]
pub struct LiveKitWebhookEvent {
    #[serde(default)]
    pub event: String,
    #[serde(default)]
    pub room: Option<LiveKitWebhookRoom>,
    #[serde(default)]
    pub participant: Option<LiveKitWebhookParticipant>,
}

fn unix_now_secs() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

/// Mint a signed LiveKit HS256 Access Token for `user` to join `room_name`.
pub fn mint_access_token(
    cfg: &LiveKitConfig,
    user: &ChatUserDirectoryJson,
    room_name: &str,
) -> Result<String, AppError> {
    let now = unix_now_secs();
    mint_access_token_at(cfg, user, room_name, now)
}

fn mint_access_token_at(
    cfg: &LiveKitConfig,
    user: &ChatUserDirectoryJson,
    room_name: &str,
    now_secs: u64,
) -> Result<String, AppError> {
    let display_name = if user.full_name.trim().is_empty() {
        user.username.clone()
    } else {
        user.full_name.clone()
    };
    let metadata_struct = LiveKitParticipantMetadata {
        user_id: user.id.to_string(),
        username: user.username.clone(),
        full_name: display_name.clone(),
        avatar_url: user.avatar_url.clone(),
    };
    let metadata = serde_json::to_string(&metadata_struct)
        .map_err(|e| AppError::Internal(format!("failed to serialize LiveKit metadata: {e}")))?;

    let claims = LiveKitAccessTokenClaims {
        iss: cfg.api_key.clone(),
        sub: user.id.to_string(),
        jti: Uuid::new_v4().to_string(),
        name: display_name,
        metadata,
        nbf: now_secs.saturating_sub(5),
        exp: now_secs.saturating_add(LIVEKIT_TOKEN_TTL_SECS),
        video: LiveKitVideoGrant {
            room_join: true,
            room: room_name.to_string(),
            can_publish: true,
            can_subscribe: true,
            can_publish_data: true,
        },
    };

    let key = EncodingKey::from_secret(cfg.api_secret.as_bytes())
        .map_err(|e| AppError::Internal(format!("invalid LiveKit signing secret: {e}")))?;
    encode(&Header::new(Algorithm::HS256), &claims, &key)
        .map_err(|e| AppError::Internal(format!("failed to sign LiveKit access token: {e}")))
}

/// Strip an optional `"Bearer "` prefix (case-insensitive) from a webhook `Authorization` header.
pub fn extract_webhook_jwt(auth_header: Option<&str>) -> Option<&str> {
    let trimmed = auth_header?.trim();
    if trimmed.is_empty() {
        return None;
    }
    if trimmed.len() > 7 && trimmed[..7].eq_ignore_ascii_case("bearer ") {
        let token = trimmed[7..].trim();
        return (!token.is_empty()).then_some(token);
    }
    Some(trimmed)
}

/// Verify a LiveKit webhook `Authorization` HS256 JWT and constant-time SHA-256 digest of `raw_body`.
pub fn verify_webhook_request(
    cfg: &LiveKitConfig,
    auth_header: Option<&str>,
    raw_body: &[u8],
) -> Result<LiveKitWebhookClaims, AppError> {
    let Some(token) = extract_webhook_jwt(auth_header) else {
        return Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "Missing LiveKit webhook authorization token".to_string(),
        ));
    };

    let mut validation = Validation::new(Algorithm::HS256);
    validation.algorithms = vec![Algorithm::HS256];
    validation.validate_exp = true;
    validation.validate_nbf = true;
    validation.leeway = LIVEKIT_WEBHOOK_LEEWAY_SECS;
    validation.set_issuer(&[cfg.api_key.as_str()]);
    validation.set_required_spec_claims(&["exp", "iss"]);

    let key = DecodingKey::from_secret(cfg.api_secret.as_bytes()).map_err(|_| {
        AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "Invalid LiveKit webhook signature".to_string(),
        )
    })?;

    let token_data = decode::<LiveKitWebhookClaims>(token, &key, &validation).map_err(|_| {
        AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "Invalid or expired LiveKit webhook token".to_string(),
        )
    })?;

    if token_data.claims.iss != cfg.api_key {
        return Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "Invalid LiveKit webhook issuer".to_string(),
        ));
    }

    let computed_b64 = STANDARD.encode(Sha256::digest(raw_body));
    let claimed_b64 = token_data.claims.sha256.trim();
    if !bool::from(computed_b64.as_bytes().ct_eq(claimed_b64.as_bytes())) {
        return Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "LiveKit webhook body digest mismatch".to_string(),
        ));
    }

    Ok(token_data.claims)
}

#[cfg(test)]
mod tests {
    use axum::response::IntoResponse;

    use super::*;

    fn test_livekit_cfg() -> LiveKitConfig {
        LiveKitConfig {
            url: "wss://livekit.codeandcafe.com".to_string(),
            api_key: "APILiveKitKey01".to_string(),
            api_secret: "super-strong-livekit-api-secret-for-tests-123456".to_string(),
        }
    }

    fn sign_test_webhook_jwt(
        secret: &str,
        iss: &str,
        body: &[u8],
        exp: u64,
        sha256_override: Option<&str>,
    ) -> String {
        let digest = sha256_override
            .map(str::to_string)
            .unwrap_or_else(|| STANDARD.encode(Sha256::digest(body)));
        let claims = LiveKitWebhookClaims {
            iss: iss.to_string(),
            sha256: digest,
            nbf: Some(unix_now_secs().saturating_sub(5)),
            exp: Some(exp),
        };
        let key = EncodingKey::from_secret(secret.as_bytes()).expect("valid test secret");
        encode(&Header::new(Algorithm::HS256), &claims, &key).expect("encode test webhook jwt")
    }

    #[test]
    fn mint_access_token_contains_expected_hs256_claims_and_metadata() {
        let cfg = test_livekit_cfg();
        let uid = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0011);
        let call_id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0099);
        let room = room_name_for_call(call_id);
        assert_eq!(room, format!("cnc-call-{call_id}"));

        let user = ChatUserDirectoryJson {
            id: uid,
            username: "hieulm".to_string(),
            full_name: "Hiếu Lương Minh".to_string(),
            avatar_url: "https://codeandcafe.com/avatar.png".to_string(),
            is_online: false,
            last_seen_at: None,
            online_clients: Vec::new(),
        };

        let now = unix_now_secs();
        let token = mint_access_token_at(&cfg, &user, &room, now).expect("mint token");

        let mut validation = Validation::new(Algorithm::HS256);
        validation.set_issuer(&[cfg.api_key.as_str()]);
        let decoding_key = DecodingKey::from_secret(cfg.api_secret.as_bytes()).expect("key");
        let decoded = decode::<LiveKitAccessTokenClaims>(&token, &decoding_key, &validation)
            .expect("decode minted LiveKit JWT");

        assert_eq!(decoded.header.alg, Algorithm::HS256);
        assert_eq!(decoded.claims.iss, cfg.api_key);
        assert_eq!(decoded.claims.sub, uid.to_string());
        assert!(Uuid::parse_str(&decoded.claims.jti).is_ok());
        assert_eq!(decoded.claims.name, "Hiếu Lương Minh");
        assert_eq!(decoded.claims.nbf, now.saturating_sub(5));
        assert_eq!(
            decoded.claims.exp,
            now.saturating_add(LIVEKIT_TOKEN_TTL_SECS)
        );
        assert_eq!(
            decoded.claims.video,
            LiveKitVideoGrant {
                room_join: true,
                room: room.clone(),
                can_publish: true,
                can_subscribe: true,
                can_publish_data: true,
            }
        );

        let meta: serde_json::Value =
            serde_json::from_str(&decoded.claims.metadata).expect("valid metadata JSON");
        assert_eq!(meta["userId"], uid.to_string());
        assert_eq!(meta["username"], "hieulm");
        assert_eq!(meta["fullName"], "Hiếu Lương Minh");
        assert_eq!(meta["avatarUrl"], "https://codeandcafe.com/avatar.png");

        // Blank full_name falls back to username.
        let fallback_user = ChatUserDirectoryJson {
            id: uid,
            username: "minhnguyen".to_string(),
            full_name: "   ".to_string(),
            avatar_url: String::new(),
            is_online: false,
            last_seen_at: None,
            online_clients: Vec::new(),
        };
        let fallback_tok = mint_access_token_at(&cfg, &fallback_user, &room, now).expect("mint");
        let fallback_decoded =
            decode::<LiveKitAccessTokenClaims>(&fallback_tok, &decoding_key, &validation)
                .expect("decode");
        assert_eq!(fallback_decoded.claims.name, "minhnguyen");
        let fallback_meta: serde_json::Value =
            serde_json::from_str(&fallback_decoded.claims.metadata).expect("meta");
        assert_eq!(fallback_meta["fullName"], "minhnguyen");
    }

    #[test]
    fn verify_webhook_request_accepts_valid_raw_and_bearer_headers_and_rejects_tampering() {
        let cfg = test_livekit_cfg();
        let body = br#"{"event":"participant_joined","room":{"name":"cnc-call-550e8400-e29b-41d4-a716-446655440099"},"participant":{"identity":"550e8400-e29b-41d4-a716-446655440011"}}"#;
        let valid_exp = unix_now_secs().saturating_add(300);

        // 1. Valid raw Authorization JWT (LiveKit server default).
        let jwt = sign_test_webhook_jwt(&cfg.api_secret, &cfg.api_key, body, valid_exp, None);
        assert!(verify_webhook_request(&cfg, Some(&jwt), body).is_ok());

        // 2. Valid Authorization with Bearer prefix.
        let bearer = format!("Bearer {jwt}");
        assert!(verify_webhook_request(&cfg, Some(&bearer), body).is_ok());

        // 3. Missing header -> 401.
        let missing = verify_webhook_request(&cfg, None, body);
        assert!(missing.is_err());
        if let Err(err) = missing {
            assert_eq!(err.into_response().status(), StatusCode::UNAUTHORIZED);
        }

        // 4. Wrong signing secret -> 401.
        let bad_sig_jwt = sign_test_webhook_jwt(
            "completely-wrong-secret",
            &cfg.api_key,
            body,
            valid_exp,
            None,
        );
        let bad_sig = verify_webhook_request(&cfg, Some(&bad_sig_jwt), body);
        assert!(bad_sig.is_err());
        if let Err(err) = bad_sig {
            assert_eq!(err.into_response().status(), StatusCode::UNAUTHORIZED);
        }

        // 5. Wrong issuer (`iss`) -> 401.
        let bad_iss_jwt =
            sign_test_webhook_jwt(&cfg.api_secret, "WrongApiKey", body, valid_exp, None);
        let bad_iss = verify_webhook_request(&cfg, Some(&bad_iss_jwt), body);
        assert!(bad_iss.is_err());
        if let Err(err) = bad_iss {
            assert_eq!(err.into_response().status(), StatusCode::UNAUTHORIZED);
        }

        // 6. Tampered body (SHA-256 mismatch) -> 401.
        let tampered_body = br#"{"event":"room_finished","room":{"name":"cnc-call-550e8400-e29b-41d4-a716-446655440099"}}"#;
        let bad_hash = verify_webhook_request(&cfg, Some(&jwt), tampered_body);
        assert!(bad_hash.is_err());
        if let Err(err) = bad_hash {
            assert_eq!(err.into_response().status(), StatusCode::UNAUTHORIZED);
        }

        // 7. Explicitly mismatched sha256 claim -> 401.
        let wrong_claim_jwt = sign_test_webhook_jwt(
            &cfg.api_secret,
            &cfg.api_key,
            body,
            valid_exp,
            Some("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="),
        );
        let wrong_claim = verify_webhook_request(&cfg, Some(&wrong_claim_jwt), body);
        assert!(wrong_claim.is_err());
        if let Err(err) = wrong_claim {
            assert_eq!(err.into_response().status(), StatusCode::UNAUTHORIZED);
        }

        // 8. Expired beyond 60s leeway -> 401.
        let expired_jwt = sign_test_webhook_jwt(
            &cfg.api_secret,
            &cfg.api_key,
            body,
            unix_now_secs().saturating_sub(LIVEKIT_WEBHOOK_LEEWAY_SECS + 10),
            None,
        );
        let expired = verify_webhook_request(&cfg, Some(&expired_jwt), body);
        assert!(expired.is_err());
        if let Err(err) = expired {
            assert_eq!(err.into_response().status(), StatusCode::UNAUTHORIZED);
        }
    }
}
