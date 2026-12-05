//! Bearer JWT authentication (`validateTokenHandler.js`) and `bcrypt` password hashing (cost 10).

use std::time::{SystemTime, UNIX_EPOCH};

use axum::extract::FromRequestParts;
use axum::http::request::Parts;
use axum::http::{StatusCode, header};
use jsonwebtoken::{Algorithm, DecodingKey, EncodingKey, Header, Validation, decode, encode};
use serde::{Deserialize, Serialize};
use uuid::Uuid;

use super::super::error::AppError;
use super::super::state::AppState;

/// 30-day JWT expiration (`expiresIn: "30d"` in `UserController.js` & `passport.js`).
pub const JWT_EXPIRY_SECS: u64 = 30 * 24 * 60 * 60;

/// Bcrypt cost factor (`bcrypt.hash(password, 10)` in `UserController.js` & `passport.js`).
pub const BCRYPT_COST: u32 = 10;

/// Embedded `user` claim inside the HS256 JWT (exact key order for `GET /api/Users/Profile`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct JwtUser {
    pub username: String,
    pub email: String,
    pub id: Uuid,
}

/// Top-level JWT payload `{ user: { username, email, id }, iat, exp }`.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TokenClaims {
    pub user: JwtUser,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub iat: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exp: Option<u64>,
}

fn unix_now_secs() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

/// Sign a 30-day HS256 JWT compatible with Node `jsonwebtoken@9.0.2`.
pub fn sign_jwt(user: JwtUser, secret: &str) -> Result<String, AppError> {
    if secret.is_empty() {
        return Err(AppError::Internal(
            "ACCESS_TOKEN_SECRET is not configured".to_string(),
        ));
    }
    let iat = unix_now_secs();
    let claims = TokenClaims {
        user,
        iat: Some(iat),
        exp: Some(iat.saturating_add(JWT_EXPIRY_SECS)),
    };
    let key = EncodingKey::from_secret(secret.as_bytes())
        .map_err(|e| AppError::Internal(format!("invalid JWT signing secret: {e}")))?;
    encode(&Header::new(Algorithm::HS256), &claims, &key)
        .map_err(|e| AppError::Internal(format!("failed to sign JWT: {e}")))
}

/// Verify a Bearer JWT with zero clock leeway (matching Node `jsonwebtoken@9.0.2`).
pub fn verify_jwt(token: &str, secret: &str) -> Result<JwtUser, AppError> {
    let mut validation = Validation::new(Algorithm::HS256);
    validation.algorithms = vec![Algorithm::HS256, Algorithm::HS384, Algorithm::HS512];
    validation.leeway = 0;
    validation.required_spec_claims.clear();
    validation.validate_exp = true;

    let key = DecodingKey::from_secret(secret.as_bytes()).map_err(|_| {
        AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "User is not authorized or token is expired".to_string(),
        )
    })?;
    decode::<TokenClaims>(token, &key, &validation)
        .map(|data| data.claims.user)
        .map_err(|_| {
            AppError::StatusMessage(
                StatusCode::UNAUTHORIZED,
                "User is not authorized or token is expired".to_string(),
            )
        })
}

/// Extract the raw token string from an `Authorization: Bearer <token>` header value.
pub fn extract_bearer_token(auth_header: Option<&str>) -> Option<&str> {
    let header_val = auth_header?;
    if !header_val.starts_with("Bearer ") {
        return None;
    }
    header_val.split(' ').nth(1).filter(|tok| !tok.is_empty())
}

/// Axum extractor enforcing `Authorization: Bearer <jwt>` (`src/app/middleware/validateTokenHandler.js`).
#[derive(Debug, Clone)]
pub struct AuthUser(pub JwtUser);

impl FromRequestParts<AppState> for AuthUser {
    type Rejection = AppError;

    async fn from_request_parts(
        parts: &mut Parts,
        state: &AppState,
    ) -> Result<Self, Self::Rejection> {
        let raw_header = parts
            .headers
            .get(header::AUTHORIZATION)
            .and_then(|v| v.to_str().ok());
        let Some(token) = extract_bearer_token(raw_header) else {
            return Err(AppError::StatusMessage(
                StatusCode::UNAUTHORIZED,
                "User is not authorized or token is missing".to_string(),
            ));
        };
        let user = verify_jwt(token, &state.config.access_token_secret)?;
        Ok(Self(user))
    }
}

/// Hash a password with bcrypt cost 10 on a blocking thread pool (`$2b$10$...`).
pub async fn hash_password(password: String) -> Result<String, AppError> {
    tokio::task::spawn_blocking(move || bcrypt::hash(password, BCRYPT_COST))
        .await
        .map_err(|e| AppError::Internal(format!("bcrypt task failed: {e}")))?
        .map_err(|e| AppError::Internal(format!("bcrypt hash error: {e}")))
}

/// Verify a plaintext password against a bcrypt hash on a blocking thread pool.
/// Corrupt hashes safely return `false` (matching Node `bcrypt.compare`).
pub async fn verify_password(password: String, hash: String) -> bool {
    tokio::task::spawn_blocking(move || bcrypt::verify(password, &hash).unwrap_or(false))
        .await
        .unwrap_or(false)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn jwt_sign_verify_and_zero_leeway_expiry() {
        let secret = "test-recording-secret-key";
        let user = JwtUser {
            username: "testuser".to_string(),
            email: "test@example.com".to_string(),
            id: Uuid::new_v4(),
        };
        let token = sign_jwt(user.clone(), secret).ok().unwrap_or_default();
        assert!(!token.is_empty());
        assert_eq!(verify_jwt(&token, secret).ok(), Some(user.clone()));
        assert!(verify_jwt(&token, "wrong-secret").is_err());

        // Legacy integer-ID JWTs must be rejected cleanly now that `id` is UUID.
        #[derive(Serialize)]
        struct LegacyJwtUser {
            username: &'static str,
            email: &'static str,
            id: i64,
        }
        #[derive(Serialize)]
        struct LegacyClaims {
            user: LegacyJwtUser,
            iat: u64,
            exp: u64,
        }
        let legacy_key = EncodingKey::from_secret(secret.as_bytes()).ok();
        assert!(legacy_key.is_some());
        if let Some(ref key) = legacy_key {
            let legacy_tok = encode(
                &Header::new(Algorithm::HS256),
                &LegacyClaims {
                    user: LegacyJwtUser {
                        username: "testuser",
                        email: "test@example.com",
                        id: 1,
                    },
                    iat: 1_700_000_000,
                    exp: 4_102_444_800,
                },
                key,
            )
            .ok()
            .unwrap_or_default();
            assert!(!legacy_tok.is_empty());
            assert!(verify_jwt(&legacy_tok, secret).is_err());
        }

        // Token expired by 1 second must fail because leeway = 0 (Node parity).
        let expired_claims = TokenClaims {
            user,
            iat: Some(1_000_000),
            exp: Some(unix_now_secs().saturating_sub(1)),
        };
        if let Some(key) = legacy_key {
            let expired_tok = encode(&Header::new(Algorithm::HS256), &expired_claims, &key)
                .ok()
                .unwrap_or_default();
            assert!(verify_jwt(&expired_tok, secret).is_err());
        }
    }

    #[test]
    fn extract_bearer_token_handles_missing_and_malformed_headers() {
        assert_eq!(
            extract_bearer_token(Some("Bearer abc.def.ghi")),
            Some("abc.def.ghi")
        );
        assert_eq!(extract_bearer_token(Some("Bearer ")), None);
        assert_eq!(extract_bearer_token(Some("Basic xyz")), None);
        assert_eq!(extract_bearer_token(None), None);
    }

    #[tokio::test]
    async fn bcrypt_cost_10_round_trip_and_corrupt_hash_safety() {
        let hash = hash_password("Secret123!".to_string())
            .await
            .ok()
            .unwrap_or_default();
        assert!(
            hash.starts_with("$2b$10$"),
            "expected $2b$10$ prefix, got {hash}"
        );
        assert!(verify_password("Secret123!".to_string(), hash.clone()).await);
        assert!(!verify_password("WrongPass".to_string(), hash).await);
        assert!(!verify_password("Secret123!".to_string(), "not-a-hash".to_string()).await);
    }
}
