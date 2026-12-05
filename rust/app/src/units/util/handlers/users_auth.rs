//! `/api/Users*` and `/auth/*` (Authentik OIDC) HTTP handlers.

use axum::Router;
use axum::extract::rejection::QueryRejection;
use axum::extract::{Query, State};
use axum::http::{HeaderValue, StatusCode, header};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use axum_extra::extract::cookie::{Cookie, CookieJar, SameSite, SignedCookieJar};
use base64::Engine as _;
use base64::alphabet::URL_SAFE;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig};
use chrono::Utc;
use rand::Rng;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use subtle::ConstantTimeEq;
use time::{Duration as TimeDuration, OffsetDateTime};
use url::Url;
use uuid::Uuid;

use super::super::error::{AppError, AppJson, express_json};
use super::super::middleware::auth::{AuthUser, JwtUser, hash_password, sign_jwt, verify_password};
use super::super::models::generate_uuid;
use super::super::models::user::UserDoc;
use super::super::state::AppState;

const STATE_COOKIE_NAME: &str = "oidc_state";
const STATE_TTL_SECS: i64 = 86_400; // Matches express-session cookie.maxAge (24 hours)

/// Base64url decoder tolerant of optional trailing `=` padding (matching Node `Buffer(..., 'base64')`).
const JWT_B64: GeneralPurpose = GeneralPurpose::new(
    &URL_SAFE,
    GeneralPurposeConfig::new().with_decode_padding_mode(DecodePaddingMode::Indifferent),
);

pub fn routes() -> Router<AppState> {
    Router::new()
        .route("/api/users", post(register))
        .route("/api/users/login", post(login))
        .route("/api/users/profile", get(profile))
        .route("/auth/authentik", get(authentik_login))
        .route("/auth/authentik/callback", get(authentik_callback))
        .route("/auth/sso-callback", get(sso_callback))
        .route("/auth/logout", get(logout))
}

/// Evaluate JavaScript truthiness on an optional JSON value (`undefined`, `null`, `false`, `0`, `""` are falsy).
fn is_js_truthy(val: Option<&Value>) -> bool {
    match val {
        None | Some(Value::Null) => false,
        Some(Value::Bool(b)) => *b,
        Some(Value::Number(n)) => n.as_f64().is_some_and(|f| f != 0.0 && !f.is_nan()),
        Some(Value::String(s)) => !s.is_empty(),
        Some(Value::Array(_) | Value::Object(_)) => true,
    }
}

/// Convert a truthy JSON value to a string matching Mongoose `String` schema casting for scalar values.
fn value_to_mongoose_string(val: Option<Value>, field: &str) -> Result<String, AppError> {
    match val {
        Some(Value::String(s)) => Ok(s),
        Some(Value::Number(n)) => Ok(n.to_string()),
        Some(Value::Bool(b)) => Ok(b.to_string()),
        _ => Err(AppError::Internal(format!(
            "Cast to string failed for path \"{field}\""
        ))),
    }
}

/// Require a JSON string value for `bcrypt.hash` / `bcrypt.compare` parity.
fn value_to_bcrypt_string(val: Option<Value>) -> Result<String, AppError> {
    match val {
        Some(Value::String(s)) => Ok(s),
        _ => Err(AppError::Internal("data must be a string".to_string())),
    }
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
struct RegisterBody {
    username: Option<Value>,
    email: Option<Value>,
    password: Option<Value>,
    confirm_password: Option<Value>,
    full_name: Option<Value>,
    date_of_birth: Option<Value>,
    avatar_image_url: Option<Value>,
}

#[derive(Debug, Default, Deserialize)]
struct LoginBody {
    username: Option<Value>,
    password: Option<Value>,
}

#[derive(Debug, Serialize)]
struct MessageResponse {
    message: &'static str,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct LoginResponse {
    token: String,
    user_id: Uuid,
}

/// `POST /api/Users` (`UserController.register`).
async fn register(
    State(state): State<AppState>,
    AppJson(body): AppJson<RegisterBody>,
) -> Result<Response, AppError> {
    if !is_js_truthy(body.username.as_ref())
        || !is_js_truthy(body.email.as_ref())
        || !is_js_truthy(body.password.as_ref())
        || !is_js_truthy(body.confirm_password.as_ref())
        || !is_js_truthy(body.full_name.as_ref())
        || !is_js_truthy(body.date_of_birth.as_ref())
        || !is_js_truthy(body.avatar_image_url.as_ref())
    {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "All fields are mandatory!".to_string(),
        ));
    }

    let username = value_to_mongoose_string(body.username, "username")?;
    let email = value_to_mongoose_string(body.email, "email")?;
    let password = value_to_bcrypt_string(body.password)?;
    let full_name = value_to_mongoose_string(body.full_name, "fullName")?;
    let date_of_birth = value_to_mongoose_string(body.date_of_birth, "dateOfBirth")?;
    let avatar_image_url = value_to_mongoose_string(body.avatar_image_url, "avatarImageUrl")?;

    if UserDoc::find_by_username(&state.db, &username)
        .await?
        .is_some()
    {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "User already registered!".to_string(),
        ));
    }

    let hashed_password = hash_password(password).await?;
    let now = Utc::now();

    let user_doc = UserDoc {
        id: generate_uuid(),
        username,
        email,
        password: Some(hashed_password),
        full_name,
        date_of_birth: Some(date_of_birth),
        avatar_image_url: Some(avatar_image_url),
        auth_provider: Some("local".to_string()),
        auth_provider_id: None,
        is_sso_user: false,
        created_at: now,
        updated_at: now,
        version: 0,
    };

    user_doc.insert(&state.db).await?;

    Ok(express_json(
        StatusCode::CREATED,
        &MessageResponse {
            message: "User registered successfully",
        },
    ))
}

/// `POST /api/Users/Login` (`UserController.login`).
async fn login(
    State(state): State<AppState>,
    AppJson(body): AppJson<LoginBody>,
) -> Result<Response, AppError> {
    if !is_js_truthy(body.username.as_ref()) || !is_js_truthy(body.password.as_ref()) {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "All fields are mandatory!".to_string(),
        ));
    }

    let username = value_to_mongoose_string(body.username, "username")?;
    let password = value_to_bcrypt_string(body.password)?;

    let Some(user) = UserDoc::find_by_username(&state.db, &username).await? else {
        return Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "Username or password is not valid".to_string(),
        ));
    };

    let Some(password_hash) = user.password.as_deref().filter(|h| !h.is_empty()) else {
        return Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "This account uses SSO login. Please use Authentik SSO to sign in.".to_string(),
        ));
    };

    if verify_password(password, password_hash.to_string()).await {
        let token = sign_jwt(
            JwtUser {
                username: user.username,
                email: user.email,
                id: user.id,
            },
            &state.config.access_token_secret,
        )?;
        Ok(express_json(
            StatusCode::OK,
            &LoginResponse {
                token,
                user_id: user.id,
            },
        ))
    } else {
        Err(AppError::StatusMessage(
            StatusCode::UNAUTHORIZED,
            "Username or password is not valid".to_string(),
        ))
    }
}

/// `GET /api/Users/Profile` (`validateTokenHandler` + `UserController.profile`).
async fn profile(AuthUser(user): AuthUser) -> Response {
    express_json(StatusCode::OK, &user)
}

fn unconfigured_authentik_err() -> AppError {
    AppError::AuthError(
        StatusCode::SERVICE_UNAVAILABLE,
        "Authentik SSO is not configured on this server".to_string(),
    )
}

/// Generate 24 CSPRNG bytes -> 32 URL-safe chars. Synchronous so `!Send` `ThreadRng` never crosses `.await`.
fn generate_csrf_state() -> String {
    let mut bytes = [0_u8; 24];
    rand::rng().fill_bytes(&mut bytes);
    URL_SAFE_NO_PAD.encode(bytes)
}

/// Generate a CSPRNG placeholder password for new SSO users. Synchronous so `!Send` `ThreadRng` never crosses `.await`.
fn generate_sso_placeholder_password() -> String {
    let mut bytes = [0_u8; 24];
    rand::rng().fill_bytes(&mut bytes);
    format!("{}!", URL_SAFE_NO_PAD.encode(bytes))
}

fn build_state_cookie(value: String, is_production: bool) -> Cookie<'static> {
    Cookie::build((STATE_COOKIE_NAME, value))
        .path("/")
        .http_only(true)
        .secure(is_production)
        .same_site(SameSite::Lax)
        .max_age(TimeDuration::seconds(STATE_TTL_SECS))
        .build()
}

fn clear_state_cookie(is_production: bool) -> Cookie<'static> {
    Cookie::build((STATE_COOKIE_NAME, ""))
        .path("/")
        .http_only(true)
        .secure(is_production)
        .same_site(SameSite::Lax)
        .max_age(TimeDuration::ZERO)
        .build()
}

/// Build an exact `302 Found` redirect response (`axum::response::Redirect::to` emits `303`).
fn redirect_302(location: &str) -> Result<Response, AppError> {
    let val = HeaderValue::from_str(location)
        .map_err(|e| AppError::Internal(format!("Invalid redirect URL: {e}")))?;
    Ok((StatusCode::FOUND, [(header::LOCATION, val)]).into_response())
}

/// `GET /auth/authentik` — initiates Authentik OIDC Authorization Code flow.
async fn authentik_login(
    State(state): State<AppState>,
    jar: SignedCookieJar,
) -> Result<Response, AppError> {
    let Some(cfg) = state.config.authentik.as_ref() else {
        return Err(unconfigured_authentik_err());
    };

    let csrf_state = generate_csrf_state();
    let exp = OffsetDateTime::now_utc()
        .unix_timestamp()
        .saturating_add(STATE_TTL_SECS);
    let cookie_payload = format!("{csrf_state}:{exp}");

    let mut auth_url = Url::parse(&cfg.authorization_url)
        .map_err(|e| AppError::Internal(format!("Invalid Authentik authorization URL: {e}")))?;
    {
        let mut qp = auth_url.query_pairs_mut();
        qp.append_pair("response_type", "code")
            .append_pair("client_id", &cfg.client_id);
        if let Some(ref cb) = cfg.callback_url {
            qp.append_pair("redirect_uri", cb);
        }
        qp.append_pair("scope", "openid profile email")
            .append_pair("state", &csrf_state);
    }

    let jar = jar.add(build_state_cookie(
        cookie_payload,
        state.config.is_production,
    ));
    let redirect = redirect_302(auth_url.as_str())?;
    Ok((jar, redirect).into_response())
}

#[derive(Debug, Default, Deserialize)]
struct CallbackQuery {
    code: Option<String>,
    state: Option<String>,
    error: Option<String>,
    error_description: Option<String>,
}

#[derive(Debug, Deserialize)]
struct TokenResponse {
    id_token: Option<String>,
}

#[derive(Debug, Deserialize)]
#[serde(untagged)]
enum Audience {
    Single(String),
    Multiple(Vec<String>),
}

#[derive(Debug, Deserialize)]
struct IdTokenClaims {
    iss: Option<String>,
    sub: Option<String>,
    aud: Option<Audience>,
    azp: Option<String>,
    exp: Option<f64>,
    iat: Option<f64>,
    name: Option<String>,
    preferred_username: Option<String>,
    email: Option<String>,
}

#[derive(Debug, PartialEq, Eq)]
struct SsoProfile {
    profile_id: String,
    email: String,
    username: String,
    full_name: String,
}

#[derive(Debug, PartialEq, Eq)]
enum IdTokenValidation {
    Valid { sub: String },
    MissingRequired(&'static str),
    Failed,
}

fn verify_csrf_state(jar: &SignedCookieJar, provided_state: Option<&str>, now_unix: i64) -> bool {
    let Some(provided) = provided_state.filter(|s| !s.is_empty()) else {
        return false;
    };
    let Some(cookie) = jar.get(STATE_COOKIE_NAME) else {
        return false;
    };
    let Some((expected, exp_str)) = cookie.value().split_once(':') else {
        return false;
    };
    let Ok(exp) = exp_str.parse::<i64>() else {
        return false;
    };
    if now_unix > exp {
        return false;
    }
    expected.len() == provided.len() && bool::from(expected.as_bytes().ct_eq(provided.as_bytes()))
}

fn parse_token_response(bytes: &[u8]) -> Result<TokenResponse, String> {
    match serde_json::from_slice::<TokenResponse>(bytes) {
        Ok(parsed) => Ok(parsed),
        Err(json_err) => {
            let mut id_token = None;
            let mut has_access_token = false;
            for (k, v) in url::form_urlencoded::parse(bytes) {
                if k == "id_token" && !v.is_empty() {
                    id_token = Some(v.into_owned());
                } else if k == "access_token" && !v.is_empty() {
                    has_access_token = true;
                }
            }
            if id_token.is_some() || has_access_token {
                Ok(TokenResponse { id_token })
            } else {
                Err(format!("Invalid token response: {json_err}"))
            }
        }
    }
}

fn decode_id_token_claims(id_token: &str) -> Result<IdTokenClaims, &'static str> {
    let payload_b64 = id_token.split('.').nth(1).ok_or("malformed id_token")?;
    let payload_bytes = JWT_B64.decode(payload_b64).map_err(|_| "invalid base64")?;
    serde_json::from_slice(&payload_bytes).map_err(|_| "invalid claims json")
}

/// Validate ID token claims per `passport-openidconnect@0.1.2/lib/strategy.js:160-195`.
fn validate_id_token_claims(
    claims: &IdTokenClaims,
    raw_issuer: &str,
    client_id: &str,
    now_secs: f64,
) -> IdTokenValidation {
    let Some(iss) = claims.iss.as_deref().filter(|s| !s.is_empty()) else {
        return IdTokenValidation::MissingRequired("ID token missing iss claim");
    };
    let Some(sub) = claims.sub.as_deref().filter(|s| !s.is_empty()) else {
        return IdTokenValidation::MissingRequired("ID token missing sub claim");
    };
    let Some(aud) = claims.aud.as_ref() else {
        return IdTokenValidation::MissingRequired("ID token missing aud claim");
    };
    if matches!(aud, Audience::Single(s) if s.is_empty()) {
        return IdTokenValidation::MissingRequired("ID token missing aud claim");
    }
    let Some(exp) = claims.exp.filter(|&v| v.is_finite() && v != 0.0) else {
        return IdTokenValidation::MissingRequired("ID token missing exp claim");
    };
    let Some(_iat) = claims.iat.filter(|&v| v.is_finite() && v != 0.0) else {
        return IdTokenValidation::MissingRequired("ID token missing iat claim");
    };

    if iss != raw_issuer {
        return IdTokenValidation::Failed;
    }

    let azp = claims.azp.as_deref().filter(|s| !s.is_empty());
    let aud_valid = match aud {
        Audience::Single(a) => a == client_id,
        Audience::Multiple(list) => {
            list.iter().any(|a| a == client_id) && (list.len() <= 1 || azp.is_some())
        }
    };
    let azp_valid = azp.is_none_or(|val| val == client_id);

    if !aud_valid || !azp_valid || exp <= now_secs {
        return IdTokenValidation::Failed;
    }

    IdTokenValidation::Valid {
        sub: sub.to_string(),
    }
}

/// Extract profile strictly from ID token claims (Node `passport-openidconnect@0.1.2` skips `/userinfo`).
fn extract_sso_profile(claims: &IdTokenClaims, profile_id: String) -> Result<SsoProfile, AppError> {
    let Some(email) = claims.email.as_deref().filter(|s| !s.is_empty()) else {
        return Err(AppError::Internal(
            "ID token missing email claim".to_string(),
        ));
    };
    let display_name = claims.name.as_deref().filter(|s| !s.is_empty());
    let preferred_username = claims
        .preferred_username
        .as_deref()
        .filter(|s| !s.is_empty());

    let username = display_name
        .or(preferred_username)
        .unwrap_or_else(|| email.split('@').next().unwrap_or(email))
        .to_string();
    let full_name = display_name
        .map(str::to_string)
        .unwrap_or_else(|| username.clone());

    Ok(SsoProfile {
        profile_id,
        email: email.to_string(),
        username,
        full_name,
    })
}

/// `GET /auth/authentik/callback` — completes Authentik OIDC login and redirects with JWT.
async fn authentik_callback(
    State(state): State<AppState>,
    jar: SignedCookieJar,
    query: Result<Query<CallbackQuery>, QueryRejection>,
) -> Result<Response, AppError> {
    let Some(cfg) = state.config.authentik.as_ref() else {
        return Err(unconfigured_authentik_err());
    };
    let q = query.map(|Query(inner)| inner).unwrap_or_default();

    let failure_redirect = format!("{}/login?error=auth_failed", state.config.app_url);
    let cleared_jar = CookieJar::new().add(clear_state_cookie(state.config.is_production));

    // 1. Provider error parameter (`strategy.js:95-101`).
    if let Some(err_code) = q.error.as_deref().filter(|s| !s.is_empty()) {
        if err_code == "access_denied" {
            return Ok((cleared_jar, redirect_302(&failure_redirect)?).into_response());
        }
        let msg = q
            .error_description
            .as_deref()
            .filter(|s| !s.is_empty())
            .unwrap_or(err_code)
            .to_string();
        return Ok((cleared_jar, AppError::Internal(msg).into_response()).into_response());
    }

    // 2. Missing `code` re-initiates authorization redirect (`strategy.js:121, 284`).
    let Some(code) = q.code.filter(|s| !s.is_empty()) else {
        return authentik_login(State(state), jar).await;
    };

    // 3. Verify HMAC-signed CSRF state cookie with expiry & constant-time comparison.
    let now_unix = OffsetDateTime::now_utc().unix_timestamp();
    if !verify_csrf_state(&jar, q.state.as_deref(), now_unix) {
        return Ok((cleared_jar, redirect_302(&failure_redirect)?).into_response());
    }

    // 4. Token exchange via `client_secret_post` (no Basic Auth, no redirect following).
    let mut form_params: Vec<(&str, &str)> = vec![
        ("grant_type", "authorization_code"),
        ("client_id", &cfg.client_id),
        ("client_secret", &cfg.client_secret),
        ("code", &code),
    ];
    if let Some(ref cb) = cfg.callback_url {
        form_params.push(("redirect_uri", cb));
    }

    let token_res = match state
        .http_client
        .post(&cfg.token_url)
        .form(&form_params)
        .send()
        .await
    {
        Ok(r) if r.status().is_success() => r,
        Ok(r) => {
            let status = r.status();
            let body = r.text().await.unwrap_or_default();
            tracing::error!(%status, %body, "OIDC token endpoint returned error");
            return Ok((
                cleared_jar,
                AppError::Internal("Failed to obtain access token".to_string()).into_response(),
            )
                .into_response());
        }
        Err(err) => {
            tracing::error!(%err, "OIDC token exchange network error");
            return Ok((
                cleared_jar,
                AppError::Internal("Failed to obtain access token".to_string()).into_response(),
            )
                .into_response());
        }
    };

    let raw_token_bytes = match token_res.bytes().await {
        Ok(b) => b,
        Err(err) => {
            return Ok((
                cleared_jar,
                AppError::Internal(format!("Invalid token response: {err}")).into_response(),
            )
                .into_response());
        }
    };
    let token_body = match parse_token_response(&raw_token_bytes) {
        Ok(t) => t,
        Err(msg) => {
            return Ok((cleared_jar, AppError::Internal(msg).into_response()).into_response());
        }
    };

    // 5. Decode and verify ID token claims without calling `/userinfo`.
    let Some(id_token) = token_body.id_token.filter(|s| !s.is_empty()) else {
        return Ok((
            cleared_jar,
            AppError::Internal("ID token not present in token response".to_string())
                .into_response(),
        )
            .into_response());
    };

    let claims = match decode_id_token_claims(&id_token) {
        Ok(c) => c,
        Err(msg) => {
            return Ok((
                cleared_jar,
                AppError::Internal(msg.to_string()).into_response(),
            )
                .into_response());
        }
    };

    let now_secs = OffsetDateTime::now_utc().unix_timestamp_nanos() as f64 / 1e9;
    let sub = match validate_id_token_claims(&claims, &cfg.raw_issuer, &cfg.client_id, now_secs) {
        IdTokenValidation::Valid { sub } => sub,
        IdTokenValidation::MissingRequired(msg) => {
            return Ok((
                cleared_jar,
                AppError::Internal(msg.to_string()).into_response(),
            )
                .into_response());
        }
        IdTokenValidation::Failed => {
            return Ok((cleared_jar, redirect_302(&failure_redirect)?).into_response());
        }
    };

    // 6. Map profile and upsert user by email (`src/config/passport.js:34-69`).
    let profile = match extract_sso_profile(&claims, sub) {
        Ok(p) => p,
        Err(err) => return Ok((cleared_jar, err.into_response()).into_response()),
    };

    let existing = match UserDoc::find_by_email(&state.db, &profile.email).await {
        Ok(user) => user,
        Err(err) => {
            tracing::error!(?err, "Authentik SSO user lookup failed");
            return Ok((cleared_jar, err.into_response()).into_response());
        }
    };

    let jwt_user = match existing {
        None => {
            let placeholder_pw = generate_sso_placeholder_password();
            let hashed_password = match hash_password(placeholder_pw).await {
                Ok(h) => h,
                Err(err) => return Ok((cleared_jar, err.into_response()).into_response()),
            };
            let now = Utc::now();
            let avatar_url = format!(
                "https://api.dicebear.com/7.x/avataaars/svg?seed={}",
                profile.username
            );
            let new_user = UserDoc {
                id: generate_uuid(),
                username: profile.username,
                email: profile.email,
                password: Some(hashed_password),
                full_name: profile.full_name,
                date_of_birth: Some("2000-01-01".to_string()),
                avatar_image_url: Some(avatar_url),
                auth_provider: Some("authentik".to_string()),
                auth_provider_id: Some(profile.profile_id),
                is_sso_user: false,
                created_at: now,
                updated_at: now,
                version: 0,
            };

            if let Err(err) = new_user.insert(&state.db).await {
                tracing::error!(?err, "Authentik SSO user insert failed");
                return Ok((cleared_jar, err.into_response()).into_response());
            }

            JwtUser {
                username: new_user.username,
                email: new_user.email,
                id: new_user.id,
            }
        }
        Some(existing_user) => {
            let set_provider = if existing_user
                .auth_provider
                .as_deref()
                .is_none_or(str::is_empty)
            {
                Some(("authentik", profile.profile_id.as_str()))
            } else {
                None
            };
            if let Err(err) = UserDoc::update_sso_login(
                &state.db,
                existing_user.id,
                &profile.full_name,
                set_provider,
            )
            .await
            {
                tracing::error!(?err, "Authentik SSO user update failed");
                return Ok((cleared_jar, err.into_response()).into_response());
            }

            JwtUser {
                username: existing_user.username,
                email: existing_user.email,
                id: existing_user.id,
            }
        }
    };

    // 7. Sign 30-day JWT and redirect `302 Found` to frontend SSO callback.
    let user_id = jwt_user.id;
    let token = match sign_jwt(jwt_user, &state.config.access_token_secret) {
        Ok(tok) => tok,
        Err(err) => return Ok((cleared_jar, err.into_response()).into_response()),
    };

    let success_url = format!(
        "{}/auth/sso-callback?token={token}&userId={user_id}",
        state.config.app_url
    );
    Ok((cleared_jar, redirect_302(&success_url)?).into_response())
}

#[derive(Debug, Default, Deserialize)]
struct SsoCallbackQuery {
    token: Option<String>,
    #[serde(rename = "userId")]
    user_id: Option<String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
struct SsoCallbackResponse {
    token: String,
    user_id: String,
    success: bool,
}

/// `GET /auth/sso-callback` (`src/routes/auth.js:52-58`).
async fn sso_callback(
    query: Result<Query<SsoCallbackQuery>, QueryRejection>,
) -> Result<Response, AppError> {
    let q = query.map(|Query(inner)| inner).unwrap_or_default();
    let (Some(token), Some(user_id)) = (
        q.token.filter(|s| !s.is_empty()),
        q.user_id.filter(|s| !s.is_empty()),
    ) else {
        return Err(AppError::AuthError(
            StatusCode::BAD_REQUEST,
            "Missing token or userId".to_string(),
        ));
    };

    Ok(express_json(
        StatusCode::OK,
        &SsoCallbackResponse {
            token,
            user_id,
            success: true,
        },
    ))
}

/// `GET /auth/logout` (`src/routes/auth.js:65-73` & replay contract Set E / case `012-auth-logout`).
async fn logout(State(state): State<AppState>, raw_jar: CookieJar) -> Response {
    let mut res = express_json(
        StatusCode::OK,
        &MessageResponse {
            message: "Logged out successfully",
        },
    );

    let connect_sid_cookie = if state.config.is_production {
        HeaderValue::from_static(
            "connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly; Secure",
        )
    } else {
        HeaderValue::from_static(
            "connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly",
        )
    };
    res.headers_mut()
        .append(header::SET_COOKIE, connect_sid_cookie);

    if raw_jar.get(STATE_COOKIE_NAME).is_some()
        && let Ok(clear_oidc) =
            HeaderValue::from_str(&clear_state_cookie(state.config.is_production).to_string())
    {
        res.headers_mut().append(header::SET_COOKIE, clear_oidc);
    }

    res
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
    use crate::units::util::config::{AppConfig, AuthentikConfig};
    use crate::units::util::db::create_lazy_pool;
    use crate::units::util::state::{build_oidc_http_client, derive_cookie_key};

    const RECORDING_SECRET: &str = "test-recording-secret-key";
    const LEGACY_INT_JWT: &str = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJ1c2VyIjp7InVzZXJuYW1lIjoidGVzdHVzZXIiLCJlbWFpbCI6InRlc3RAZXhhbXBsZS5jb20iLCJpZCI6MX0sImlhdCI6MTcwMDAwMDAwMCwiZXhwIjo0MTAyNDQ0ODAwfQ.MCaa0BZXZCqT0MR8YdjxZ0Qb7tBPNylJFS38RqfTkBg";

    fn test_state(authentik: Option<AuthentikConfig>, is_production: bool) -> Option<AppState> {
        let database_url = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test";
        let db = create_lazy_pool(database_url).ok()?;
        let http_client = build_oidc_http_client().ok()?;
        let session_secret = "test-session-secret".to_string();
        let cookie_key = derive_cookie_key(&session_secret);
        let config = Arc::new(AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url: database_url.to_string(),
            access_token_secret: RECORDING_SECRET.to_string(),
            session_secret,
            is_production,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: PathBuf::from("src/images"),
            authentik,
        });
        Some(AppState {
            config,
            db,
            http_client,
            cookie_key,
            start_time: Instant::now(),
            images_dir: PathBuf::from("src/images"),
            realtime: crate::units::util::realtime::RealtimeHub::new(),
        })
    }

    fn sample_authentik_config() -> AuthentikConfig {
        AuthentikConfig {
            raw_issuer: "https://authentik.example.com/application/o/local-cnc/".to_string(),
            authorization_url: "https://authentik.example.com/application/o/local-cnc/authorize"
                .to_string(),
            token_url: "https://authentik.example.com/application/o/local-cnc/token".to_string(),
            userinfo_url: "https://authentik.example.com/application/o/local-cnc/userinfo"
                .to_string(),
            client_id: "cnc-client-id".to_string(),
            client_secret: "cnc-client-secret".to_string(),
            callback_url: Some("http://localhost:3001/auth/authentik/callback".to_string()),
        }
    }

    async fn read_body_str(res: Response) -> String {
        let bytes = to_bytes(res.into_body(), 64 * 1024)
            .await
            .ok()
            .unwrap_or_default();
        String::from_utf8(bytes.to_vec()).unwrap_or_default()
    }

    #[test]
    fn js_truthiness_matches_ecmascript() {
        assert!(!is_js_truthy(None));
        assert!(!is_js_truthy(Some(&json!(null))));
        assert!(!is_js_truthy(Some(&json!(false))));
        assert!(!is_js_truthy(Some(&json!(0))));
        assert!(!is_js_truthy(Some(&json!(0.0))));
        assert!(!is_js_truthy(Some(&json!(""))));

        assert!(is_js_truthy(Some(&json!(true))));
        assert!(is_js_truthy(Some(&json!(1))));
        assert!(is_js_truthy(Some(&json!(-1))));
        assert!(is_js_truthy(Some(&json!("x"))));
        assert!(is_js_truthy(Some(&json!([]))));
        assert!(is_js_truthy(Some(&json!({}))));
    }

    #[test]
    fn login_response_preserves_exact_key_order() {
        let payload = LoginResponse {
            token: "eyJhbGciOiJIUzI1NiJ9.e30.sig".to_string(),
            user_id: Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0000),
        };
        assert_eq!(
            serde_json::to_string(&payload).ok().as_deref(),
            Some(
                r#"{"token":"eyJhbGciOiJIUzI1NiJ9.e30.sig","userId":"550e8400-e29b-41d4-a716-446655440000"}"#
            )
        );
    }

    #[test]
    fn id_token_decode_and_validation_enforces_raw_issuer_aud_azp_and_zero_skew() {
        let raw_iss = "https://authentik.example.com/application/o/local-cnc/";
        let stripped_iss = "https://authentik.example.com/application/o/local-cnc";
        let client_id = "cnc-client-id";

        let raw_payload = json!({
            "iss": raw_iss,
            "sub": "sub-123",
            "aud": client_id,
            "exp": 2000.0,
            "iat": 1000.0,
            "name": "Alice",
            "email": "alice@example.com"
        });
        let payload_b64 = URL_SAFE_NO_PAD.encode(raw_payload.to_string().as_bytes());
        let jwt = format!("eyJhbGciOiJSUzI1NiJ9.{payload_b64}.sig");
        let claims = decode_id_token_claims(&jwt).ok();
        assert!(claims.is_some());
        if let Some(claims) = claims {
            assert_eq!(
                validate_id_token_claims(&claims, raw_iss, client_id, 1999.5),
                IdTokenValidation::Valid {
                    sub: "sub-123".to_string()
                }
            );
            // Stripped issuer without trailing slash must fail!
            assert_eq!(
                validate_id_token_claims(&claims, stripped_iss, client_id, 1999.5),
                IdTokenValidation::Failed
            );
            // Zero clock skew: exp == now must fail!
            assert_eq!(
                validate_id_token_claims(&claims, raw_iss, client_id, 2000.0),
                IdTokenValidation::Failed
            );

            let profile = extract_sso_profile(&claims, "sub-123".to_string()).ok();
            assert_eq!(
                profile,
                Some(SsoProfile {
                    profile_id: "sub-123".to_string(),
                    email: "alice@example.com".to_string(),
                    username: "Alice".to_string(),
                    full_name: "Alice".to_string(),
                })
            );
        }

        // Polymorphic multi-audience requires matching azp
        let multi_aud_no_azp = IdTokenClaims {
            iss: Some(raw_iss.to_string()),
            sub: Some("sub-1".to_string()),
            aud: Some(Audience::Multiple(vec![
                client_id.to_string(),
                "other-aud".to_string(),
            ])),
            azp: None,
            exp: Some(2000.0),
            iat: Some(1000.0),
            name: None,
            preferred_username: Some("alice_pref".to_string()),
            email: Some("alice@example.com".to_string()),
        };
        assert_eq!(
            validate_id_token_claims(&multi_aud_no_azp, raw_iss, client_id, 1500.0),
            IdTokenValidation::Failed
        );

        let multi_aud_ok = IdTokenClaims {
            azp: Some(client_id.to_string()),
            ..multi_aud_no_azp
        };
        assert_eq!(
            validate_id_token_claims(&multi_aud_ok, raw_iss, client_id, 1500.0),
            IdTokenValidation::Valid {
                sub: "sub-1".to_string()
            }
        );

        // Zero exp/iat treated as missing required claim (500)
        let zero_exp = IdTokenClaims {
            exp: Some(0.0),
            ..multi_aud_ok
        };
        assert!(matches!(
            validate_id_token_claims(&zero_exp, raw_iss, client_id, 1500.0),
            IdTokenValidation::MissingRequired(_)
        ));
    }

    #[test]
    fn parse_token_response_handles_json_and_form_urlencoded() {
        let json_res = parse_token_response(br#"{"id_token":"a.b.c","access_token":"tok"}"#);
        assert_eq!(
            json_res.ok().and_then(|t| t.id_token).as_deref(),
            Some("a.b.c")
        );

        let form_res = parse_token_response(b"access_token=tok&id_token=x.y.z");
        assert_eq!(
            form_res.ok().and_then(|t| t.id_token).as_deref(),
            Some("x.y.z")
        );

        assert!(parse_token_response(b"not-valid-anything").is_err());
    }

    #[test]
    fn extract_sso_profile_fallbacks_match_passport_js() {
        let claims = IdTokenClaims {
            iss: None,
            sub: None,
            aud: None,
            azp: None,
            exp: None,
            iat: None,
            name: None,
            preferred_username: None,
            email: Some("dev@example.com".to_string()),
        };
        assert_eq!(
            extract_sso_profile(&claims, "sub-7".to_string()).ok(),
            Some(SsoProfile {
                profile_id: "sub-7".to_string(),
                email: "dev@example.com".to_string(),
                username: "dev".to_string(),
                full_name: "dev".to_string(),
            })
        );
    }

    #[tokio::test]
    async fn register_and_login_return_400_on_missing_or_falsy_fields() {
        let state = test_state(None, false);
        assert!(state.is_some());
        let Some(state) = state else {
            return;
        };
        let app = routes().with_state(state);

        // Register missing fields (case 018)
        let req = Request::builder()
            .method(Method::POST)
            .uri("/api/users")
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(r#"{"username":"incomplete_user"}"#))
            .ok();
        assert!(req.is_some());
        if let Some(req) = req
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::BAD_REQUEST);
            assert_eq!(
                res.headers()
                    .get(header::CONTENT_TYPE)
                    .and_then(|v| v.to_str().ok()),
                Some("application/json; charset=utf-8")
            );
            assert!(res.headers().get(header::ETAG).is_some());
            assert_eq!(
                read_body_str(res).await,
                r#"{"status":400,"message":"All fields are mandatory!"}"#
            );
        }

        // Register with empty string / falsy value
        let req = Request::builder()
            .method(Method::POST)
            .uri("/api/users")
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(
                r#"{"username":"u","email":"e","password":"","confirmPassword":"p","fullName":"f","dateOfBirth":"d","avatarImageUrl":"a"}"#,
            ))
            .ok();
        assert!(req.is_some());
        if let Some(req) = req
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::BAD_REQUEST);
            assert_eq!(
                read_body_str(res).await,
                r#"{"status":400,"message":"All fields are mandatory!"}"#
            );
        }

        // Login missing password (case 014)
        let req = Request::builder()
            .method(Method::POST)
            .uri("/api/users/login")
            .header(header::CONTENT_TYPE, "application/json")
            .body(Body::from(r#"{"username":"testuser"}"#))
            .ok();
        assert!(req.is_some());
        if let Some(req) = req
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::BAD_REQUEST);
            assert_eq!(
                read_body_str(res).await,
                r#"{"status":400,"message":"All fields are mandatory!"}"#
            );
        }

        // Login empty body -> treated as `{}` by AppJson -> 400 (not 422)
        let req = Request::builder()
            .method(Method::POST)
            .uri("/api/users/login")
            .body(Body::empty())
            .ok();
        assert!(req.is_some());
        if let Some(req) = req
            && let Ok(res) = app.oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::BAD_REQUEST);
            assert_eq!(
                read_body_str(res).await,
                r#"{"status":400,"message":"All fields are mandatory!"}"#
            );
        }
    }

    #[tokio::test]
    async fn profile_matches_cases_020_021_022() {
        let state = test_state(None, false);
        assert!(state.is_some());
        let Some(state) = state else {
            return;
        };
        let app = routes().with_state(state);

        // Case 020: missing Authorization header
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/api/users/profile")
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::UNAUTHORIZED);
            assert_eq!(
                read_body_str(res).await,
                r#"{"status":401,"message":"User is not authorized or token is missing"}"#
            );
        }

        // Case 021: invalid JWT
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/api/users/profile")
            .header(header::AUTHORIZATION, "Bearer invalid.jwt.token")
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::UNAUTHORIZED);
            assert_eq!(
                read_body_str(res).await,
                r#"{"status":401,"message":"User is not authorized or token is expired"}"#
            );
        }

        // Legacy integer-ID JWT must be rejected with 401
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/api/users/profile")
            .header(header::AUTHORIZATION, format!("Bearer {LEGACY_INT_JWT}"))
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::UNAUTHORIZED);
            assert_eq!(
                read_body_str(res).await,
                r#"{"status":401,"message":"User is not authorized or token is expired"}"#
            );
        }

        // Valid UUID-claim JWT -> 200 OK with exact UUID string id
        let uuid_id = Uuid::from_u128(0x550e_8400_e29b_41d4_a716_4466_5544_0000);
        let valid_jwt = sign_jwt(
            JwtUser {
                username: "testuser".to_string(),
                email: "test@example.com".to_string(),
                id: uuid_id,
            },
            RECORDING_SECRET,
        )
        .ok()
        .unwrap_or_default();
        assert!(!valid_jwt.is_empty());

        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/api/users/profile")
            .header(header::AUTHORIZATION, format!("Bearer {valid_jwt}"))
            .body(Body::empty())
            && let Ok(res) = app.oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::OK);
            assert_eq!(
                res.headers()
                    .get(header::CONTENT_TYPE)
                    .and_then(|v| v.to_str().ok()),
                Some("application/json; charset=utf-8")
            );
            assert!(res.headers().get(header::ETAG).is_some());
            assert_eq!(
                read_body_str(res).await,
                r#"{"username":"testuser","email":"test@example.com","id":"550e8400-e29b-41d4-a716-446655440000"}"#
            );
        }
    }

    #[tokio::test]
    async fn authentik_unconfigured_503_and_sso_callback_match_cases_008_to_011() {
        let state = test_state(None, false);
        assert!(state.is_some());
        let Some(state) = state else {
            return;
        };
        let app = routes().with_state(state);

        // Cases 008 & 009
        for uri in ["/auth/authentik", "/auth/authentik/callback"] {
            if let Ok(req) = Request::builder()
                .method(Method::GET)
                .uri(uri)
                .body(Body::empty())
                && let Ok(res) = app.clone().oneshot(req).await
            {
                assert_eq!(res.status(), StatusCode::SERVICE_UNAVAILABLE);
                assert_eq!(
                    read_body_str(res).await,
                    r#"{"error":"Authentik SSO is not configured on this server"}"#
                );
            }
        }

        // Case 010: missing params
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/sso-callback")
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::BAD_REQUEST);
            assert_eq!(
                read_body_str(res).await,
                r#"{"error":"Missing token or userId"}"#
            );
        }

        // Empty query values must also return 400
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/sso-callback?token=&userId=1")
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::BAD_REQUEST);
            assert_eq!(
                read_body_str(res).await,
                r#"{"error":"Missing token or userId"}"#
            );
        }

        // Case 011: valid params + exact key order
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/sso-callback?token=demo-tok&userId=1")
            .body(Body::empty())
            && let Ok(res) = app.oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::OK);
            assert_eq!(
                read_body_str(res).await,
                r#"{"token":"demo-tok","userId":"1","success":true}"#
            );
        }
    }

    #[tokio::test]
    async fn authentik_configured_login_and_callback_error_and_state_checks() {
        let state = test_state(Some(sample_authentik_config()), false);
        assert!(state.is_some());
        let Some(state) = state else {
            return;
        };
        let app = routes().with_state(state);

        // Initiate login -> 302 Found + Location + signed oidc_state cookie
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/authentik")
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::FOUND);
            let loc = res
                .headers()
                .get(header::LOCATION)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("");
            assert!(
                loc.starts_with("https://authentik.example.com/application/o/local-cnc/authorize?"),
                "unexpected Location: {loc}"
            );
            assert!(loc.contains("response_type=code"));
            assert!(loc.contains("client_id=cnc-client-id"));
            assert!(loc.contains("state="));

            let set_cookie = res
                .headers()
                .get(header::SET_COOKIE)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("");
            assert!(set_cookie.starts_with("oidc_state="));
            assert!(set_cookie.contains("HttpOnly"));
            assert!(set_cookie.contains("SameSite=Lax"));
            assert!(set_cookie.contains("Path=/"));
        }

        // Callback without code -> re-initiates 302 authorize redirect
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/authentik/callback")
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::FOUND);
            let loc = res
                .headers()
                .get(header::LOCATION)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("");
            assert!(
                loc.starts_with("https://authentik.example.com/application/o/local-cnc/authorize?")
            );
        }

        // Callback with access_denied -> 302 to failure redirect + clear cookie
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/authentik/callback?error=access_denied")
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::FOUND);
            assert_eq!(
                res.headers()
                    .get(header::LOCATION)
                    .and_then(|v| v.to_str().ok()),
                Some("http://localhost:3000/login?error=auth_failed")
            );
            let sc = res
                .headers()
                .get(header::SET_COOKIE)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("");
            assert!(sc.contains("oidc_state="));
            assert!(sc.contains("Max-Age=0"));
        }

        // Callback with non-access_denied error -> 500 JSON + clear cookie
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/authentik/callback?error=server_error&error_description=IdP+down")
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::INTERNAL_SERVER_ERROR);
            let sc = res
                .headers()
                .get(header::SET_COOKIE)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("");
            assert!(sc.contains("Max-Age=0"));
            assert!(read_body_str(res).await.contains("IdP down"));
        }

        // Callback with bad/missing state cookie -> 302 to failure redirect
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/authentik/callback?code=abc&state=wrong")
            .body(Body::empty())
            && let Ok(res) = app.oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::FOUND);
            assert_eq!(
                res.headers()
                    .get(header::LOCATION)
                    .and_then(|v| v.to_str().ok()),
                Some("http://localhost:3000/login?error=auth_failed")
            );
        }
    }

    #[tokio::test]
    async fn authentik_callback_exchanges_code_via_client_secret_post_without_calling_userinfo() {
        use std::sync::atomic::{AtomicBool, Ordering};

        use axum::http::HeaderMap;
        use tokio::net::TcpListener;

        let got_form = Arc::new(tokio::sync::Mutex::new(String::new()));
        let got_auth_header = Arc::new(AtomicBool::new(false));
        let userinfo_called = Arc::new(AtomicBool::new(false));

        let form_capture = Arc::clone(&got_form);
        let auth_capture = Arc::clone(&got_auth_header);
        let userinfo_capture = Arc::clone(&userinfo_called);

        let mock_idp = Router::new()
            .route(
                "/application/o/local-cnc/token",
                post(move |headers: HeaderMap, body: String| {
                    let form_capture = Arc::clone(&form_capture);
                    let auth_capture = Arc::clone(&auth_capture);
                    async move {
                        if headers.contains_key(header::AUTHORIZATION) {
                            auth_capture.store(true, Ordering::SeqCst);
                        }
                        *form_capture.lock().await = body;
                        // Return an ID token with mismatched `iss` (missing trailing `/`) so
                        // callback rejects with 302 failureRedirect without hitting PostgreSQL.
                        let payload = json!({
                            "iss": "http://wrong-issuer",
                            "sub": "sub-1",
                            "aud": "cnc-client-id",
                            "exp": 4_102_444_800.0,
                            "iat": 1_700_000_000.0,
                            "email": "user@example.com"
                        });
                        let b64 = URL_SAFE_NO_PAD.encode(payload.to_string().as_bytes());
                        let id_token = format!("eyJhbGciOiJSUzI1NiJ9.{b64}.sig");
                        express_json(
                            StatusCode::OK,
                            &json!({ "access_token": "at", "id_token": id_token }),
                        )
                    }
                }),
            )
            .route(
                "/application/o/local-cnc/userinfo",
                get(move || {
                    let userinfo_capture = Arc::clone(&userinfo_capture);
                    async move {
                        userinfo_capture.store(true, Ordering::SeqCst);
                        StatusCode::OK
                    }
                }),
            );

        let listener = TcpListener::bind("127.0.0.1:0").await.ok();
        assert!(listener.is_some());
        let Some(listener) = listener else {
            return;
        };
        let addr = listener.local_addr().ok();
        assert!(addr.is_some());
        let Some(addr) = addr else {
            return;
        };
        let server_handle = tokio::spawn(async move {
            let _ = axum::serve(listener, mock_idp).await;
        });

        let base = format!("http://{addr}/application/o/local-cnc");
        let cfg = AuthentikConfig {
            raw_issuer: format!("{base}/"),
            authorization_url: format!("{base}/authorize"),
            token_url: format!("{base}/token"),
            userinfo_url: format!("{base}/userinfo"),
            client_id: "cnc-client-id".to_string(),
            client_secret: "cnc-client-secret".to_string(),
            callback_url: Some("http://localhost:3001/auth/authentik/callback".to_string()),
        };

        let state = test_state(Some(cfg), false);
        assert!(state.is_some());
        let Some(state) = state else {
            server_handle.abort();
            return;
        };
        let app = routes().with_state(state);

        // Step 1: initiate login to get signed state cookie + state param
        let init_req = Request::builder()
            .method(Method::GET)
            .uri("/auth/authentik")
            .body(Body::empty())
            .ok();
        assert!(init_req.is_some());
        if let Some(init_req) = init_req
            && let Ok(init_res) = app.clone().oneshot(init_req).await
        {
            assert_eq!(init_res.status(), StatusCode::FOUND);
            let loc = init_res
                .headers()
                .get(header::LOCATION)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("")
                .to_string();
            let set_cookie = init_res
                .headers()
                .get(header::SET_COOKIE)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("")
                .to_string();
            let cookie_pair = set_cookie.split(';').next().unwrap_or("");
            let parsed_loc = Url::parse(&loc).ok();
            let state_param = parsed_loc
                .as_ref()
                .and_then(|u| u.query_pairs().find(|(k, _)| k == "state"))
                .map(|(_, v)| v.into_owned())
                .unwrap_or_default();
            assert!(!state_param.is_empty());

            // Step 2: invoke callback with matching signed cookie & state
            let cb_uri = format!("/auth/authentik/callback?code=authcode123&state={state_param}");
            if let Ok(cb_req) = Request::builder()
                .method(Method::GET)
                .uri(&cb_uri)
                .header(header::COOKIE, cookie_pair)
                .body(Body::empty())
                && let Ok(cb_res) = app.oneshot(cb_req).await
            {
                assert_eq!(cb_res.status(), StatusCode::FOUND);
                assert_eq!(
                    cb_res
                        .headers()
                        .get(header::LOCATION)
                        .and_then(|v| v.to_str().ok()),
                    Some("http://localhost:3000/login?error=auth_failed")
                );
                let body = got_form.lock().await.clone();
                assert!(
                    body.contains("grant_type=authorization_code"),
                    "body={body}"
                );
                assert!(body.contains("client_id=cnc-client-id"), "body={body}");
                assert!(
                    body.contains("client_secret=cnc-client-secret"),
                    "body={body}"
                );
                assert!(body.contains("code=authcode123"), "body={body}");
                assert!(
                    !got_auth_header.load(Ordering::SeqCst),
                    "must use client_secret_post, not Basic Auth"
                );
                assert!(
                    !userinfo_called.load(Ordering::SeqCst),
                    "must NOT call /userinfo"
                );
            }
        }

        server_handle.abort();
    }

    #[tokio::test]
    async fn logout_matches_case_012_cookie_contract_and_production_flag() {
        // Non-production without oidc_state -> exact single Set-Cookie matching case 012
        let state = test_state(None, false);
        assert!(state.is_some());
        let Some(state) = state else {
            return;
        };
        let app = routes().with_state(state);
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/logout")
            .body(Body::empty())
            && let Ok(res) = app.clone().oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::OK);
            let cookies: Vec<&str> = res
                .headers()
                .get_all(header::SET_COOKIE)
                .iter()
                .filter_map(|v| v.to_str().ok())
                .collect();
            assert_eq!(
                cookies,
                vec![
                    "connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly"
                ]
            );
            assert_eq!(
                read_body_str(res).await,
                r#"{"message":"Logged out successfully"}"#
            );
        }

        // When oidc_state cookie is present, also clears oidc_state
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/logout")
            .header(header::COOKIE, "oidc_state=stale")
            .body(Body::empty())
            && let Ok(res) = app.oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::OK);
            let cookies: Vec<&str> = res
                .headers()
                .get_all(header::SET_COOKIE)
                .iter()
                .filter_map(|v| v.to_str().ok())
                .collect();
            assert_eq!(cookies.len(), 2);
            assert!(cookies[1].contains("oidc_state="));
            assert!(cookies[1].contains("Max-Age=0"));
        }

        // Production adds `; Secure`
        let prod_state = test_state(None, true);
        assert!(prod_state.is_some());
        let Some(prod_state) = prod_state else {
            return;
        };
        let prod_app = routes().with_state(prod_state);
        if let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/auth/logout")
            .body(Body::empty())
            && let Ok(res) = prod_app.oneshot(req).await
        {
            assert_eq!(res.status(), StatusCode::OK);
            assert_eq!(
                res.headers()
                    .get(header::SET_COOKIE)
                    .and_then(|v| v.to_str().ok()),
                Some(
                    "connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly; Secure"
                )
            );
        }
    }
}
