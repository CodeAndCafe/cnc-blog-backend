//! Error status constants, Express-compatible JSON/HTML responses, and JSON request extractor.

use axum::body::Bytes;
use axum::extract::{FromRequest, Request};
use axum::http::{HeaderValue, Method, StatusCode, header};
use axum::response::{IntoResponse, Response};
use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use serde::Serialize;
use serde::de::DeserializeOwned;
use sha2::{Digest, Sha256};

/// Standard controller / `validateToken` JSON error envelope: `{"status":400,"message":"..."}`.
#[derive(Debug, Serialize)]
pub struct StatusMessageError {
    pub status: u16,
    pub message: String,
}

/// `/auth/*` JSON error envelope: `{"error":"..."}`.
#[derive(Debug, Serialize)]
pub struct AuthErrorBody {
    pub error: String,
}

/// `errorHandle.js` fallback envelope (preserves Express 500 shape without hanging on 400).
#[derive(Debug, Serialize)]
pub struct FallbackErrorBody {
    pub title: &'static str,
    pub message: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub stack: Option<String>,
}

/// Exact MongoDB / Mongoose `UpdateWriteOpResult` JSON key order (replay contract §2.3).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct UpdateWriteOpResultJson {
    pub acknowledged: bool,
    pub modified_count: u64,
    pub upserted_id: Option<serde_json::Value>,
    pub upserted_count: u64,
    pub matched_count: u64,
}

impl UpdateWriteOpResultJson {
    pub fn from_counts(matched_count: u64, modified_count: u64) -> Self {
        Self {
            acknowledged: true,
            modified_count,
            upserted_id: None,
            upserted_count: 0,
            matched_count,
        }
    }
}

/// Exact MongoDB / Mongoose `DeleteResult` JSON key order (replay contract §2.3).
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct DeleteResultJson {
    pub acknowledged: bool,
    pub deleted_count: u64,
}

impl DeleteResultJson {
    pub fn from_count(deleted_count: u64) -> Self {
        Self {
            acknowledged: true,
            deleted_count,
        }
    }
}

/// Application error mapped to Express-compatible JSON responses (with `charset=utf-8` + weak ETag).
#[derive(Debug)]
pub enum AppError {
    StatusMessage(StatusCode, String),
    AuthError(StatusCode, String),
    Internal(String),
    BadRequest(String),
    PayloadTooLarge(String),
}

impl From<tokio_postgres::Error> for AppError {
    fn from(err: tokio_postgres::Error) -> Self {
        Self::Internal(err.to_string())
    }
}

impl From<deadpool_postgres::PoolError> for AppError {
    fn from(err: deadpool_postgres::PoolError) -> Self {
        Self::Internal(err.to_string())
    }
}

impl IntoResponse for AppError {
    fn into_response(self) -> Response {
        match self {
            Self::StatusMessage(status, message) => express_json(
                status,
                &StatusMessageError {
                    status: status.as_u16(),
                    message,
                },
            ),
            Self::AuthError(status, error) => express_json(status, &AuthErrorBody { error }),
            Self::Internal(message) => {
                tracing::error!(error = %message, "Internal server error");
                express_json(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    &FallbackErrorBody {
                        title: "Not Found",
                        message,
                        stack: None,
                    },
                )
            }
            Self::BadRequest(message) => express_json(
                StatusCode::BAD_REQUEST,
                &StatusMessageError {
                    status: StatusCode::BAD_REQUEST.as_u16(),
                    message,
                },
            ),
            Self::PayloadTooLarge(message) => express_json(
                StatusCode::PAYLOAD_TOO_LARGE,
                &StatusMessageError {
                    status: StatusCode::PAYLOAD_TOO_LARGE.as_u16(),
                    message,
                },
            ),
        }
    }
}

/// Compute a weak Express-style ETag (`W/"<hex-len>-<hash>"`) for response bytes.
pub fn compute_weak_etag(bytes: &[u8]) -> HeaderValue {
    let digest = Sha256::digest(bytes);
    let tag_hash = URL_SAFE_NO_PAD.encode(&digest[..18]);
    let raw = format!("W/\"{:x}-{tag_hash}\"", bytes.len());
    HeaderValue::from_str(&raw).unwrap_or_else(|_| HeaderValue::from_static("W/\"0-0\""))
}

/// Build an Express-compatible JSON response:
/// - `content-type: application/json; charset=utf-8`
/// - weak `etag`
/// - compact JSON body with no trailing newline
pub fn express_json<T: Serialize>(status: StatusCode, payload: &T) -> Response {
    match serde_json::to_vec(payload) {
        Ok(bytes) => express_json_bytes(status, bytes),
        Err(err) => {
            tracing::error!(error = %err, "Failed to serialize JSON response");
            let fallback = format!(
                "{{\"title\":\"Not Found\",\"message\":{}}}",
                serde_json::to_string(&err.to_string()).unwrap_or_else(|_| "\"internal\"".into())
            );
            express_json_bytes(StatusCode::INTERNAL_SERVER_ERROR, fallback.into_bytes())
        }
    }
}

/// Build an Express-compatible JSON response from pre-serialized bytes.
pub fn express_json_bytes(status: StatusCode, bytes: Vec<u8>) -> Response {
    let etag = compute_weak_etag(&bytes);
    let mut res = (status, bytes).into_response();
    let headers = res.headers_mut();
    headers.insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("application/json; charset=utf-8"),
    );
    headers.insert(header::ETAG, etag);
    res
}

pub const CACHE_CONTROL_PRIVATE_NO_STORE: &str = "private, no-store";
pub const CACHE_CONTROL_PUBLIC_SWR: &str = "public, max-age=30, stale-while-revalidate=60";

/// Attach a static `Cache-Control` header value to an existing response.
pub fn with_cache_control(mut res: Response, cache_control: &'static str) -> Response {
    res.headers_mut().insert(
        header::CACHE_CONTROL,
        HeaderValue::from_static(cache_control),
    );
    res
}

fn escape_html(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for ch in raw.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&#39;"),
            other => out.push(other),
        }
    }
    out
}

/// Exact Express `finalhandler@2.1.0` 404 HTML response (Set D in `replay-contract.md`):
/// - `content-type: text/html; charset=utf-8`
/// - `content-security-policy: default-src 'none'`
/// - `x-content-type-options: nosniff`
/// - NO `etag` header
/// - LF line endings with trailing `\n`
pub fn express_not_found_html(method: &Method, original_path: &str) -> Response {
    let body = format!(
        "<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>Cannot {} {}</pre>\n</body>\n</html>\n",
        method.as_str(),
        escape_html(original_path)
    );
    let mut res = (StatusCode::NOT_FOUND, body).into_response();
    let headers = res.headers_mut();
    headers.insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("text/html; charset=utf-8"),
    );
    headers.insert(
        header::CONTENT_SECURITY_POLICY,
        HeaderValue::from_static("default-src 'none'"),
    );
    headers.insert(
        header::X_CONTENT_TYPE_OPTIONS,
        HeaderValue::from_static("nosniff"),
    );
    res
}

fn is_form_urlencoded(req: &Request) -> bool {
    req.headers()
        .get(header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .map(|ct| ct.split(';').next().unwrap_or("").trim())
        .is_some_and(|mime| mime.eq_ignore_ascii_case("application/x-www-form-urlencoded"))
}

/// Normalize `key[]` and `key[0]` extended urlencoded array keys (`qs` / `express.urlencoded({ extended: true })`).
fn parse_form_key(raw_key: &str) -> (&str, bool) {
    if let Some(base) = raw_key.strip_suffix("[]")
        && !base.is_empty()
    {
        return (base, true);
    }
    if let Some(open) = raw_key.find('[')
        && open > 0
        && raw_key.ends_with(']')
    {
        let idx = &raw_key[open + 1..raw_key.len() - 1];
        if !idx.is_empty() && idx.bytes().all(|b| b.is_ascii_digit()) {
            return (&raw_key[..open], true);
        }
    }
    (raw_key, false)
}

/// Decode `application/x-www-form-urlencoded` bytes into a JSON object matching Express
/// `express.urlencoded({ extended: true })` for scalar fields, repeated keys, and `key[]`/`key[i]` arrays.
pub fn decode_form_urlencoded(bytes: &[u8]) -> serde_json::Value {
    let mut map = serde_json::Map::new();
    for (raw_key, raw_val) in url::form_urlencoded::parse(bytes) {
        let (key, is_array_key) = parse_form_key(&raw_key);
        let val = serde_json::Value::String(raw_val.into_owned());
        match map.get_mut(key) {
            None => {
                if is_array_key {
                    map.insert(key.to_string(), serde_json::Value::Array(vec![val]));
                } else {
                    map.insert(key.to_string(), val);
                }
            }
            Some(serde_json::Value::Array(arr)) => {
                arr.push(val);
            }
            Some(existing) => {
                let prev = std::mem::replace(existing, serde_json::Value::Null);
                *existing = serde_json::Value::Array(vec![prev, val]);
            }
        }
    }
    serde_json::Value::Object(map)
}

/// Express-style JSON & `application/x-www-form-urlencoded` body extractor:
/// - When `Content-Type` is `application/x-www-form-urlencoded` (case-insensitive, with optional params),
///   decodes form pairs (supporting repeated keys and `key[]`/`key[i]` arrays) into a JSON object.
/// - Otherwise treats an empty body as `{}` and parses JSON so missing-field checks return `400`
///   in handlers (not Axum `422`), mapping malformed JSON and payload-too-large errors to `AppError`.
#[derive(Debug)]
pub struct AppJson<T>(pub T);

impl<S, T> FromRequest<S> for AppJson<T>
where
    S: Send + Sync,
    T: DeserializeOwned,
{
    type Rejection = AppError;

    async fn from_request(req: Request, state: &S) -> Result<Self, Self::Rejection> {
        let form_encoded = is_form_urlencoded(&req);
        let bytes = Bytes::from_request(req, state).await.map_err(|err| {
            let status = err.status();
            let msg = err.body_text();
            if status == StatusCode::PAYLOAD_TOO_LARGE {
                AppError::PayloadTooLarge(msg)
            } else {
                AppError::BadRequest(msg)
            }
        })?;
        if form_encoded {
            let value = decode_form_urlencoded(&bytes);
            return serde_json::from_value::<T>(value)
                .map(Self)
                .map_err(|e| AppError::BadRequest(e.to_string()));
        }
        let slice = if bytes.is_empty() {
            b"{}".as_slice()
        } else {
            bytes.as_ref()
        };
        serde_json::from_slice::<T>(slice)
            .map(Self)
            .map_err(|e| AppError::BadRequest(e.to_string()))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::body::to_bytes;
    use serde::Deserialize;
    use serde_json::json;

    #[tokio::test]
    async fn express_json_sets_charset_etag_and_no_trailing_newline() {
        let res = express_json(StatusCode::OK, &json!({ "status": "ok", "count": 1 }));
        assert_eq!(res.status(), StatusCode::OK);
        assert_eq!(
            res.headers()
                .get(header::CONTENT_TYPE)
                .and_then(|v| v.to_str().ok()),
            Some("application/json; charset=utf-8")
        );
        let etag = res
            .headers()
            .get(header::ETAG)
            .and_then(|v| v.to_str().ok())
            .unwrap_or("");
        assert!(etag.starts_with("W/\""), "expected weak etag, got {etag}");
        let body = to_bytes(res.into_body(), 1024)
            .await
            .ok()
            .unwrap_or_default();
        assert_eq!(body.as_ref(), br#"{"status":"ok","count":1}"#);
    }

    #[tokio::test]
    async fn express_not_found_html_matches_finalhandler_exact_contract() {
        let res = express_not_found_html(&Method::GET, "/api/does-not-exist");
        assert_eq!(res.status(), StatusCode::NOT_FOUND);
        assert_eq!(
            res.headers()
                .get(header::CONTENT_TYPE)
                .and_then(|v| v.to_str().ok()),
            Some("text/html; charset=utf-8")
        );
        assert_eq!(
            res.headers()
                .get(header::CONTENT_SECURITY_POLICY)
                .and_then(|v| v.to_str().ok()),
            Some("default-src 'none'")
        );
        assert_eq!(
            res.headers()
                .get(header::X_CONTENT_TYPE_OPTIONS)
                .and_then(|v| v.to_str().ok()),
            Some("nosniff")
        );
        assert!(res.headers().get(header::ETAG).is_none());
        let body = to_bytes(res.into_body(), 1024)
            .await
            .ok()
            .unwrap_or_default();
        let expected = "<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>Cannot GET /api/does-not-exist</pre>\n</body>\n</html>\n";
        assert_eq!(body.as_ref(), expected.as_bytes());
        assert_eq!(body.len(), 157);
    }

    #[test]
    fn write_result_dtos_match_exact_key_order() {
        let update = UpdateWriteOpResultJson::from_counts(1, 1);
        assert_eq!(
            serde_json::to_string(&update).ok().as_deref(),
            Some(
                r#"{"acknowledged":true,"modifiedCount":1,"upsertedId":null,"upsertedCount":0,"matchedCount":1}"#
            )
        );
        let del = DeleteResultJson::from_count(1);
        assert_eq!(
            serde_json::to_string(&del).ok().as_deref(),
            Some(r#"{"acknowledged":true,"deletedCount":1}"#)
        );
    }

    #[tokio::test]
    async fn app_json_accepts_empty_body_and_rejects_malformed_json_as_400() {
        #[derive(Deserialize)]
        struct Body {
            name: Option<String>,
        }
        let empty_req = Request::builder()
            .method(Method::POST)
            .body(axum::body::Body::empty())
            .ok();
        assert!(empty_req.is_some());
        if let Some(req) = empty_req {
            let parsed = AppJson::<Body>::from_request(req, &()).await;
            assert!(parsed.is_ok());
            if let Ok(AppJson(b)) = parsed {
                assert!(b.name.is_none());
            }
        }
        let bad_req = Request::builder()
            .method(Method::POST)
            .body(axum::body::Body::from("{bad"))
            .ok();
        if let Some(req) = bad_req {
            let err = AppJson::<Body>::from_request(req, &()).await;
            assert!(err.is_err());
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }
    }

    #[tokio::test]
    async fn app_json_decodes_form_urlencoded_login_register_and_categories_arrays() {
        #[derive(Deserialize)]
        struct LoginPayload {
            username: Option<String>,
            password: Option<String>,
        }
        #[derive(Deserialize)]
        #[serde(rename_all = "camelCase")]
        struct RegisterPayload {
            username: Option<String>,
            email: Option<String>,
            password: Option<String>,
            confirm_password: Option<String>,
            full_name: Option<String>,
            date_of_birth: Option<String>,
            avatar_image_url: Option<String>,
        }

        // 1. Form-encoded login (case-insensitive Content-Type + charset parameter)
        let login_req = Request::builder()
            .method(Method::POST)
            .header(
                header::CONTENT_TYPE,
                "Application/X-WWW-Form-Urlencoded; charset=UTF-8",
            )
            .body(axum::body::Body::from("username=alice&password=Pass%21123"))
            .ok();
        assert!(login_req.is_some());
        if let Some(req) = login_req {
            let parsed = AppJson::<LoginPayload>::from_request(req, &()).await;
            assert!(parsed.is_ok());
            if let Ok(AppJson(body)) = parsed {
                assert_eq!(body.username.as_deref(), Some("alice"));
                assert_eq!(body.password.as_deref(), Some("Pass!123"));
            }
        }

        // 2. Form-encoded register (7 fields with '+' spaces and percent-encoded email/URL)
        let reg_req = Request::builder()
            .method(Method::POST)
            .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
            .body(axum::body::Body::from(
                "username=bob&email=bob%2B1%40example.com&password=Secret1!&confirmPassword=Secret1!&fullName=Nguy%E1%BB%85n+V%C4%83n+B&dateOfBirth=2000-01-01&avatarImageUrl=https%3A%2F%2Fexample.com%2Fa.png",
            ))
            .ok();
        assert!(reg_req.is_some());
        if let Some(req) = reg_req {
            let parsed = AppJson::<RegisterPayload>::from_request(req, &()).await;
            assert!(parsed.is_ok());
            if let Ok(AppJson(body)) = parsed {
                assert_eq!(body.username.as_deref(), Some("bob"));
                assert_eq!(body.email.as_deref(), Some("bob+1@example.com"));
                assert_eq!(body.password.as_deref(), Some("Secret1!"));
                assert_eq!(body.confirm_password.as_deref(), Some("Secret1!"));
                assert_eq!(body.full_name.as_deref(), Some("Nguyễn Văn B"));
                assert_eq!(body.date_of_birth.as_deref(), Some("2000-01-01"));
                assert_eq!(
                    body.avatar_image_url.as_deref(),
                    Some("https://example.com/a.png")
                );
            }
        }

        // 3. Form-encoded post creation with repeated keys, key[], and key[0] array syntax
        let repeated_req = Request::builder()
            .method(Method::POST)
            .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
            .body(axum::body::Body::from(
                "title=Rust+Post&content=Hello&description=Desc&image=img.png&categories=rust&categories=backend",
            ))
            .ok();
        if let Some(req) = repeated_req {
            let parsed = AppJson::<serde_json::Value>::from_request(req, &()).await;
            assert!(parsed.is_ok());
            if let Ok(AppJson(v)) = parsed {
                assert_eq!(v["title"], json!("Rust Post"));
                assert_eq!(v["categories"], json!(["rust", "backend"]));
            }
        }

        let bracket_req = Request::builder()
            .method(Method::POST)
            .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
            .body(axum::body::Body::from("title=Solo&categories[]=rust"))
            .ok();
        if let Some(req) = bracket_req {
            let parsed = AppJson::<serde_json::Value>::from_request(req, &()).await;
            assert!(parsed.is_ok());
            if let Ok(AppJson(v)) = parsed {
                assert_eq!(v["categories"], json!(["rust"]));
            }
        }

        let indexed_req = Request::builder()
            .method(Method::POST)
            .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
            .body(axum::body::Body::from(
                "title=Indexed&categories[0]=rust&categories[1]=axum",
            ))
            .ok();
        if let Some(req) = indexed_req {
            let parsed = AppJson::<serde_json::Value>::from_request(req, &()).await;
            assert!(parsed.is_ok());
            if let Ok(AppJson(v)) = parsed {
                assert_eq!(v["categories"], json!(["rust", "axum"]));
            }
        }

        // 4. Empty form-encoded body decodes to {}
        let empty_form = Request::builder()
            .method(Method::POST)
            .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
            .body(axum::body::Body::empty())
            .ok();
        if let Some(req) = empty_form {
            let parsed = AppJson::<LoginPayload>::from_request(req, &()).await;
            assert!(parsed.is_ok());
            if let Ok(AppJson(body)) = parsed {
                assert!(body.username.is_none());
                assert!(body.password.is_none());
            }
        }
    }
}
