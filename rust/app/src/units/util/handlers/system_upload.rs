//! System endpoints (`/health`, `ALL /api/About*`), multipart image upload (`POST /api/Upload/Images`),
//! and static `/images/*` file serving (`express.static` parity).

use std::time::{SystemTime, UNIX_EPOCH};

use axum::Router;
use axum::extract::multipart::{Multipart, MultipartError, MultipartRejection};
use axum::extract::{Request, State};
use axum::http::{HeaderMap, HeaderValue, StatusCode, Uri, header};
use axum::middleware::Next;
use axum::response::{IntoResponse, Response};
use axum::routing::{any, get, post};
use chrono::{SecondsFormat, Utc};
use serde::Serialize;
use tokio::io::{AsyncWriteExt, BufWriter};
use tower_http::services::ServeDir;
use util_rs::port::is_js_whitespace;

use super::super::error::{AppError, express_json};
use super::super::middleware::routing::static_images_middleware;
use super::super::state::AppState;

/// Sub-millisecond uptime threshold below which `serde_json` (`ryu`) may switch to scientific
/// notation (e.g. `1e-5`), which would not match plain decimal replay normalizers (`[0-9]+(\.[0-9]+)?`).
const MIN_DECIMAL_UPTIME_SECS: f64 = 0.0001;

/// Maximum blog/CV/avatar image upload size when backed by S3 (20 MB).
const MAX_BLOG_IMAGE_UPLOAD_BYTES: usize = 20 * 1024 * 1024;

#[derive(Serialize)]
struct HealthResponse {
    status: &'static str,
    uptime: f64,
}

#[derive(Serialize)]
struct AboutResponse {
    status: &'static str,
    name: &'static str,
    timestamp: String,
}

#[derive(Serialize)]
struct UploadSuccessResponse {
    message: &'static str,
    #[serde(rename = "filePath")]
    file_path: String,
}

enum UploadWriteError {
    Io(std::io::Error),
    Multipart(MultipartError),
}

/// Sniff common image magic bytes, falling back to declared MIME or filename extension.
pub(crate) fn sniff_or_fallback_content_type(
    bytes: &[u8],
    declared: Option<&str>,
    filename: &str,
) -> String {
    if bytes.starts_with(&[0xFF, 0xD8, 0xFF]) {
        return "image/jpeg".to_string();
    }
    if bytes.starts_with(&[0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A]) {
        return "image/png".to_string();
    }
    if bytes.starts_with(b"GIF87a") || bytes.starts_with(b"GIF89a") {
        return "image/gif".to_string();
    }
    if bytes.len() >= 12 && &bytes[0..4] == b"RIFF" && &bytes[8..12] == b"WEBP" {
        return "image/webp".to_string();
    }
    if bytes.len() >= 12 && &bytes[4..8] == b"ftyp" && matches!(&bytes[8..12], b"avif" | b"avis") {
        return "image/avif".to_string();
    }

    if let Some(raw_ct) = declared {
        let base = raw_ct.split(';').next().unwrap_or("").trim();
        if !base.is_empty()
            && base.contains('/')
            && !base.eq_ignore_ascii_case("application/octet-stream")
        {
            return base.to_ascii_lowercase();
        }
    }

    let ext = filename
        .rsplit_once('.')
        .map(|(_, e)| e.to_ascii_lowercase())
        .unwrap_or_default();
    match ext.as_str() {
        "jpg" | "jpeg" => "image/jpeg",
        "png" => "image/png",
        "gif" => "image/gif",
        "webp" => "image/webp",
        "avif" => "image/avif",
        "svg" => "image/svg+xml",
        "txt" => "text/plain",
        _ => "application/octet-stream",
    }
    .to_string()
}

/// Logged JSON endpoints (`/health`, `ALL /api/About*`).
pub fn json_routes() -> Router<AppState> {
    Router::new()
        .route("/health", get(health_check))
        .route("/api/about", any(about_index))
        .route("/api/about/{*rest}", any(about_index))
}

/// Logged multipart upload endpoint (`POST /api/Upload/Images`, mounted with `DefaultBodyLimit::disable()`).
pub fn upload_routes() -> Router<AppState> {
    Router::new().route("/api/upload/images", post(upload_image))
}

/// Unlogged static file router nested under `/images` (outside `morgan_combined_middleware`).
pub fn static_images_router(state: &AppState) -> Router<AppState> {
    let serve_dir = ServeDir::new(&state.images_dir)
        .redirect_path_prefix("/images")
        .call_fallback_on_method_not_allowed(true);
    Router::new()
        .fallback_service(serve_dir)
        .layer(axum::middleware::from_fn(static_images_parity_middleware))
        .layer(axum::middleware::from_fn(static_images_middleware))
}

/// `GET /health` (and auto `HEAD /health`): returns `{"status":"ok","uptime":<f64>}`.
async fn health_check(State(state): State<AppState>) -> Response {
    let uptime = format_uptime_secs(state.start_time.elapsed().as_secs_f64());
    express_json(
        StatusCode::OK,
        &HealthResponse {
            status: "ok",
            uptime,
        },
    )
}

fn format_uptime_secs(raw_secs: f64) -> f64 {
    if !raw_secs.is_finite() || raw_secs < MIN_DECIMAL_UPTIME_SECS {
        0.0
    } else {
        raw_secs
    }
}

/// `ANY /api/About` & `ANY /api/About/{*rest}`: returns API identity and ISO-8601 `.000Z` timestamp.
async fn about_index() -> Response {
    let timestamp = Utc::now().to_rfc3339_opts(SecondsFormat::Millis, true);
    express_json(
        StatusCode::OK,
        &AboutResponse {
            status: "ok",
            name: "CNC Blog Backend API",
            timestamp,
        },
    )
}

/// `POST /api/Upload/Images` (public): uploads multipart `"file"` part to S3 (`blog/images/...`)
/// when `state.s3` is configured (20 MB cap -> `413`), or falls back to local `state.images_dir`.
async fn upload_image(
    State(state): State<AppState>,
    headers: HeaderMap,
    uri: Uri,
    multipart: Result<Multipart, MultipartRejection>,
) -> Result<Response, AppError> {
    let mut multipart = match multipart {
        Ok(mp) => mp,
        Err(_) => {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "No file uploaded".to_string(),
            ));
        }
    };

    if let Some(ref s3) = state.s3 {
        let mut uploaded_key: Option<String> = None;

        while let Some(mut field) = match multipart.next_field().await {
            Ok(field) => field,
            Err(err) => {
                if let Some(key) = uploaded_key.take() {
                    let _ = s3.delete_object(s3.blog_bucket(), &key).await;
                }
                return Err(AppError::StatusMessage(err.status(), err.body_text()));
            }
        } {
            let Some(field_name) = field.name().map(str::to_owned) else {
                continue;
            };
            let Some(raw_file_name) = field.file_name().map(str::to_owned) else {
                continue;
            };

            let original_name = sanitize_basename(&raw_file_name);
            if original_name.is_empty() {
                continue;
            }

            if field_name != "file" || uploaded_key.is_some() {
                if let Some(key) = uploaded_key.take() {
                    let _ = s3.delete_object(s3.blog_bucket(), &key).await;
                }
                return Err(AppError::Internal("Unexpected field".to_string()));
            }

            let declared_ct = field.content_type().map(str::to_owned);
            let mut buf: Vec<u8> = Vec::new();
            while let Some(chunk) = match field.chunk().await {
                Ok(chunk) => chunk,
                Err(mp_err) => {
                    return Err(AppError::StatusMessage(mp_err.status(), mp_err.body_text()));
                }
            } {
                if buf.len().saturating_add(chunk.len()) > MAX_BLOG_IMAGE_UPLOAD_BYTES {
                    return Err(AppError::PayloadTooLarge(
                        "Uploaded image exceeds 20 MB limit".to_string(),
                    ));
                }
                buf.extend_from_slice(&chunk);
            }

            let content_type =
                sniff_or_fallback_content_type(&buf, declared_ct.as_deref(), original_name);
            let now_ms = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .map(|d| d.as_millis())
                .unwrap_or(0);
            let key = format!("blog/images/{now_ms}-{original_name}");

            s3.put_object(s3.blog_bucket(), &key, buf, &content_type)
                .await
                .map_err(AppError::Internal)?;

            uploaded_key = Some(key);
        }

        let Some(key) = uploaded_key else {
            return Err(AppError::StatusMessage(
                StatusCode::BAD_REQUEST,
                "No file uploaded".to_string(),
            ));
        };

        return Ok(express_json(
            StatusCode::OK,
            &UploadSuccessResponse {
                message: "Upload success",
                file_path: s3.public_blog_url(&key),
            },
        ));
    }

    let mut saved_filename: Option<String> = None;
    let mut saved_path: Option<std::path::PathBuf> = None;

    while let Some(mut field) = match multipart.next_field().await {
        Ok(field) => field,
        Err(err) => {
            if let Some(path) = saved_path.take() {
                let _ = tokio::fs::remove_file(path).await;
            }
            return Err(AppError::StatusMessage(err.status(), err.body_text()));
        }
    } {
        let Some(field_name) = field.name().map(str::to_owned) else {
            continue;
        };
        let Some(raw_file_name) = field.file_name().map(str::to_owned) else {
            // Non-file text field: skip & drain (matching Multer `upload.single("file")`).
            continue;
        };

        let original_name = sanitize_basename(&raw_file_name);
        if original_name.is_empty() {
            // Parity with `multer/lib/make-middleware.js:116` (`if (!filename) return fileStream.resume()`).
            continue;
        }

        // Parity with `upload.single("file")` (`multer/index.js:39-43`):
        // reject unexpected field names or >1 file and unlink any already-written file.
        if field_name != "file" || saved_filename.is_some() {
            if let Some(path) = saved_path.take() {
                let _ = tokio::fs::remove_file(path).await;
            }
            return Err(AppError::Internal("Unexpected field".to_string()));
        }

        tokio::fs::create_dir_all(&state.images_dir)
            .await
            .map_err(|err| AppError::Internal(err.to_string()))?;

        let now_ms = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_millis())
            .unwrap_or(0);
        let filename = format!("{now_ms}-{original_name}");
        let dest_path = state.images_dir.join(&filename);

        let write_result: Result<(), UploadWriteError> = async {
            let file = tokio::fs::File::create(&dest_path)
                .await
                .map_err(UploadWriteError::Io)?;
            let mut writer = BufWriter::new(file);
            while let Some(chunk) = field.chunk().await.map_err(UploadWriteError::Multipart)? {
                writer
                    .write_all(&chunk)
                    .await
                    .map_err(UploadWriteError::Io)?;
            }
            writer.flush().await.map_err(UploadWriteError::Io)?;
            Ok(())
        }
        .await;

        if let Err(err) = write_result {
            let _ = tokio::fs::remove_file(&dest_path).await;
            return match err {
                UploadWriteError::Io(io_err) => Err(AppError::Internal(io_err.to_string())),
                UploadWriteError::Multipart(mp_err) => {
                    Err(AppError::StatusMessage(mp_err.status(), mp_err.body_text()))
                }
            };
        }

        saved_filename = Some(filename);
        saved_path = Some(dest_path);
    }

    let Some(filename) = saved_filename else {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "No file uploaded".to_string(),
        ));
    };

    let base_url = resolve_base_url(
        state.config.backend_url.as_deref(),
        &headers,
        &uri,
        state.config.port,
    );
    let file_path = format!("{base_url}/images/{filename}");

    Ok(express_json(
        StatusCode::OK,
        &UploadSuccessResponse {
            message: "Upload success",
            file_path,
        },
    ))
}

/// Inner static-file parity layer running beneath `static_images_middleware`:
/// - Rejects percent-encoded dotfiles, parent-directory traversal (`..`), and NUL bytes.
/// - Converts `tower-http` `ServeDir`'s strong ETag (`"..."`) into a weak Express-style ETag
///   (`W/"..."`) while remaining compatible with `ServeDir`'s RFC 9110 weak `If-None-Match` check.
/// - Adds `; charset=utf-8` to `application/json` and `application/javascript` responses.
async fn static_images_parity_middleware(req: Request, next: Next) -> Response {
    if has_forbidden_static_segment(req.uri().path()) {
        return StatusCode::NOT_FOUND.into_response();
    }

    let mut res = next.run(req).await;
    if res.status().is_success() || res.status() == StatusCode::NOT_MODIFIED {
        ensure_weak_etag(&mut res);
        ensure_utf8_charset_for_script_or_json(&mut res);
    }
    res
}

fn ensure_weak_etag(res: &mut Response) {
    if let Some(etag_str) = res
        .headers()
        .get(header::ETAG)
        .and_then(|v| v.to_str().ok())
        .map(str::to_owned)
        && !etag_str.starts_with("W/")
        && let Ok(weak) = HeaderValue::from_str(&format!("W/{etag_str}"))
    {
        res.headers_mut().insert(header::ETAG, weak);
    }
}

fn ensure_utf8_charset_for_script_or_json(res: &mut Response) {
    if let Some(ct) = res
        .headers()
        .get(header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        && (ct == "application/json" || ct == "application/javascript")
        && let Ok(upgraded) = HeaderValue::from_str(&format!("{ct}; charset=utf-8"))
    {
        res.headers_mut().insert(header::CONTENT_TYPE, upgraded);
    }
}

/// Exact parity with `busboy@1.6.0` `basename()` (`node_modules/busboy/lib/utils.js:479-491`):
/// strips everything up to the last `/` or `\` and rejects empty, `.`, `..`, or NUL-containing names.
fn sanitize_basename(raw: &str) -> &str {
    let trimmed = raw.rsplit_once(['/', '\\']).map_or(raw, |(_, name)| name);
    if trimmed.is_empty() || trimmed == "." || trimmed == ".." || trimmed.contains('\0') {
        ""
    } else {
        trimmed
    }
}

/// Parity with `UploadController.js:7-10`:
/// `process.env.BACKEND_URL || \`${req.protocol}://${req.get("host")}\`` trimmed with all trailing `/` stripped.
pub(crate) fn resolve_base_url(
    configured_backend_url: Option<&str>,
    headers: &HeaderMap,
    uri: &Uri,
    default_port: u16,
) -> String {
    let raw = match configured_backend_url {
        Some(url) if !url.is_empty() => url.to_string(),
        _ => {
            // Express leaves `trust proxy = false`, so `req.protocol` ignores `X-Forwarded-Proto`.
            let scheme = uri.scheme_str().unwrap_or("http");
            let host = headers
                .get(header::HOST)
                .and_then(|v| v.to_str().ok())
                .filter(|h| !h.is_empty())
                .or_else(|| uri.authority().map(axum::http::uri::Authority::as_str))
                .map(str::to_owned)
                .unwrap_or_else(|| format!("localhost:{default_port}"));
            format!("{scheme}://{host}")
        }
    };

    raw.trim_matches(is_js_whitespace)
        .trim_end_matches('/')
        .to_string()
}

fn decode_percent_lossy(input: &str) -> String {
    let bytes = input.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%'
            && i + 2 < bytes.len()
            && let (Some(hi), Some(lo)) = (hex_val(bytes[i + 1]), hex_val(bytes[i + 2]))
        {
            out.push((hi << 4) | lo);
            i += 3;
            continue;
        }
        out.push(bytes[i]);
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

fn hex_val(b: u8) -> Option<u8> {
    match b {
        b'0'..=b'9' => Some(b - b'0'),
        b'a'..=b'f' => Some(b - b'a' + 10),
        b'A'..=b'F' => Some(b - b'A' + 10),
        _ => None,
    }
}

fn has_forbidden_static_segment(raw_path: &str) -> bool {
    let decoded = decode_percent_lossy(raw_path);
    if decoded.contains('\0') {
        return true;
    }
    decoded
        .split(['/', '\\'])
        .any(|seg| seg == ".." || (seg.len() > 1 && seg.starts_with('.')))
}

#[cfg(test)]
mod tests {
    use std::path::PathBuf;
    use std::sync::Arc;
    use std::sync::atomic::{AtomicU64, Ordering};
    use std::time::{Duration, Instant};

    use axum::body::{Body, to_bytes};
    use axum::http::Method;

    use super::*;
    use crate::units::util::build_app_router;
    use crate::units::util::config::AppConfig;
    use crate::units::util::db::create_lazy_pool;
    use crate::units::util::middleware::routing::ExpressApp;
    use crate::units::util::state::{build_oidc_http_client, derive_cookie_key};

    static TEST_DIR_COUNTER: AtomicU64 = AtomicU64::new(1);

    struct TempDirGuard {
        path: PathBuf,
    }

    impl TempDirGuard {
        fn new(prefix: &str) -> Self {
            let seq = TEST_DIR_COUNTER.fetch_add(1, Ordering::Relaxed);
            let pid = std::process::id();
            let nanos = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .map(|d| d.as_nanos())
                .unwrap_or(0);
            let path = std::env::temp_dir().join(format!("cnc-blog-{prefix}-{pid}-{nanos}-{seq}"));
            let _ = std::fs::create_dir_all(&path);
            Self { path }
        }
    }

    impl Drop for TempDirGuard {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.path);
        }
    }

    fn build_test_app(images_dir: PathBuf, backend_url: Option<String>) -> Option<ExpressApp> {
        let database_url =
            "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test".to_string();
        let db = create_lazy_pool(&database_url).ok()?;
        let http_client = build_oidc_http_client().ok()?;
        let cookie_key = derive_cookie_key("test-session-secret");
        let config = Arc::new(AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url,
            access_token_secret: "test-recording-secret-key".to_string(),
            session_secret: "test-session-secret".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url,
            app_url: "http://localhost:3000".to_string(),
            images_dir: images_dir.clone(),
            rauthy: None,
            livekit: None,
            s3: None,
        });
        let start_time = Instant::now()
            .checked_sub(Duration::from_millis(250))
            .unwrap_or_else(Instant::now);
        let state = AppState {
            config,
            db,
            http_client,
            cookie_key,
            start_time,
            images_dir,
            realtime: crate::units::util::realtime::RealtimeHub::new(),
            presence: crate::units::util::presence::PresenceHub::new(),
            s3: None,
            sticker_rate_limiter: crate::units::util::stickers::StickerRateLimiter::new(),
        };
        let router = build_app_router(state);
        Some(ExpressApp::new(router, "http://localhost:3000".to_string()))
    }

    fn header_str<'a>(res: &'a Response, name: &header::HeaderName) -> Option<&'a str> {
        res.headers().get(name).and_then(|v| v.to_str().ok())
    }

    fn assert_set_a_headers(res: &Response) {
        assert_eq!(
            header_str(res, &header::ACCESS_CONTROL_ALLOW_ORIGIN),
            Some("http://localhost:3000")
        );
        assert_eq!(
            header_str(res, &header::ACCESS_CONTROL_ALLOW_CREDENTIALS),
            Some("true")
        );
        assert_eq!(
            header_str(res, &header::CONTENT_TYPE),
            Some("application/json; charset=utf-8")
        );
        let vary = header_str(res, &header::VARY).unwrap_or("");
        assert!(
            vary.split(',')
                .any(|tok| tok.trim().eq_ignore_ascii_case("Origin")),
            "expected Vary header to include Origin, got {vary:?}"
        );
        let etag = header_str(res, &header::ETAG).unwrap_or("");
        assert!(etag.starts_with("W/\""), "expected weak etag, got {etag}");
    }

    #[test]
    fn sanitize_basename_matches_busboy_and_blocks_traversal() {
        assert_eq!(sanitize_basename("sample.txt"), "sample.txt");
        assert_eq!(sanitize_basename("../../etc/passwd"), "passwd");
        assert_eq!(
            sanitize_basename(r"C:\Users\alice\Pictures\photo.PNG"),
            "photo.PNG"
        );
        assert_eq!(sanitize_basename("foo/bar/"), "");
        assert_eq!(sanitize_basename(""), "");
        assert_eq!(sanitize_basename("."), "");
        assert_eq!(sanitize_basename(".."), "");
        assert_eq!(sanitize_basename("bad\0name.png"), "");
    }

    #[test]
    fn resolve_base_url_prefers_backend_url_and_strips_trailing_slashes() {
        let mut headers = HeaderMap::new();
        if let Ok(host) = HeaderValue::from_str("127.0.0.1:4567") {
            headers.insert(header::HOST, host);
        }
        if let Ok(proto) = HeaderValue::from_str("https") {
            headers.insert("x-forwarded-proto", proto);
        }
        let uri: Uri = "/api/upload/images".parse().unwrap_or_default();

        assert_eq!(
            resolve_base_url(
                Some("  https://api.codeandcafe.com///  "),
                &headers,
                &uri,
                3001
            ),
            "https://api.codeandcafe.com"
        );
        // Empty BACKEND_URL falls back to Host header, ignoring X-Forwarded-Proto (`trust proxy = false`).
        assert_eq!(
            resolve_base_url(Some(""), &headers, &uri, 3001),
            "http://127.0.0.1:4567"
        );
        assert_eq!(
            resolve_base_url(None, &headers, &uri, 3001),
            "http://127.0.0.1:4567"
        );
    }

    #[test]
    fn forbidden_static_segment_rejects_raw_and_percent_encoded_dotfiles_and_traversal() {
        assert!(!has_forbidden_static_segment("/test-fixture.txt"));
        assert!(!has_forbidden_static_segment("/1710000000-my..img.png"));
        assert!(has_forbidden_static_segment("/.env"));
        assert!(has_forbidden_static_segment("/%2eenv"));
        assert!(has_forbidden_static_segment("/sub/%2Ehidden"));
        assert!(has_forbidden_static_segment("/%2e%2e/Cargo.toml"));
        assert!(has_forbidden_static_segment("/..%5cCargo.toml"));
        assert!(has_forbidden_static_segment("/evil%00.txt"));
    }

    #[test]
    fn format_uptime_avoids_scientific_notation() {
        for raw in [0.0, 1e-8, 5e-5, 0.0001, 0.025432, 12.345678, 99999.5] {
            let formatted = format_uptime_secs(raw);
            let json = serde_json::to_string(&formatted).unwrap_or_default();
            assert!(
                !json.contains('e') && !json.contains('E'),
                "uptime {raw} serialized with scientific notation: {json}"
            );
        }
    }

    #[tokio::test]
    async fn health_get_and_head_match_replay_contract() {
        let tmp = TempDirGuard::new("health");
        let Some(app) = build_test_app(tmp.path.clone(), None) else {
            panic!("failed to construct test app");
        };

        let Ok(req) = Request::builder()
            .method(Method::GET)
            .uri("/health")
            .body(Body::empty())
        else {
            panic!("failed to build GET /health request");
        };
        let res = app.call(req).await;
        assert_eq!(res.status(), StatusCode::OK);
        assert_set_a_headers(&res);
        let body = to_bytes(res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        let text = String::from_utf8_lossy(&body);
        assert!(
            text.starts_with(r#"{"status":"ok","uptime":"#) && text.ends_with('}'),
            "unexpected /health body: {text}"
        );
        assert!(!text.ends_with('\n'));
        let num_str = text
            .strip_prefix(r#"{"status":"ok","uptime":"#)
            .and_then(|s| s.strip_suffix('}'))
            .unwrap_or("");
        assert!(!num_str.is_empty());
        assert!(
            num_str.bytes().all(|b| b.is_ascii_digit() || b == b'.'),
            "expected plain decimal uptime, got {num_str}"
        );

        let Ok(head_req) = Request::builder()
            .method(Method::HEAD)
            .uri("/health")
            .body(Body::empty())
        else {
            panic!("failed to build HEAD /health request");
        };
        let head_res = app.call(head_req).await;
        assert_eq!(head_res.status(), StatusCode::OK);
        assert_set_a_headers(&head_res);
        let head_body = to_bytes(head_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        assert!(head_body.is_empty());
    }

    #[tokio::test]
    async fn about_matches_pascal_lower_subpath_and_any_method() {
        let tmp = TempDirGuard::new("about");
        let Some(app) = build_test_app(tmp.path.clone(), None) else {
            panic!("failed to construct test app");
        };

        for (method, path) in [
            (Method::GET, "/api/About"),
            (Method::GET, "/api/about"),
            (Method::POST, "/api/About/extra/segment"),
        ] {
            let Ok(req) = Request::builder()
                .method(method)
                .uri(path)
                .body(Body::empty())
            else {
                panic!("failed to build about request for {path}");
            };
            let res = app.call(req).await;
            assert_eq!(res.status(), StatusCode::OK);
            assert_set_a_headers(&res);
            let body = to_bytes(res.into_body(), 4096)
                .await
                .ok()
                .unwrap_or_default();
            let text = String::from_utf8_lossy(&body);
            assert!(
                text.starts_with(r#"{"status":"ok","name":"CNC Blog Backend API","timestamp":""#)
                    && text.ends_with(r#"Z"}"#),
                "unexpected /api/about body: {text}"
            );
            // Verify exact `.sssZ` millisecond precision (`YYYY-MM-DDTHH:MM:SS.sssZ` = 24 chars).
            let parsed: serde_json::Value =
                serde_json::from_slice(&body).unwrap_or(serde_json::Value::Null);
            let ts = parsed
                .get("timestamp")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            assert_eq!(
                ts.len(),
                24,
                "expected 24-char ISO-8601 millis timestamp, got {ts}"
            );
            assert_eq!(&ts[19..20], ".");
            assert!(ts.ends_with('Z'));
        }
    }

    #[tokio::test]
    async fn upload_no_file_and_multipart_success_and_unexpected_field_cleanup() {
        let tmp = TempDirGuard::new("upload");
        let Some(app) = build_test_app(tmp.path.clone(), None) else {
            panic!("failed to construct test app");
        };

        // Case 042: POST /api/Upload/Images with no multipart body -> 400 JSON
        let Ok(no_file_req) = Request::builder()
            .method(Method::POST)
            .uri("/api/Upload/Images")
            .header(header::HOST, "127.0.0.1:4321")
            .body(Body::empty())
        else {
            panic!("failed to build no-file request");
        };
        let no_file_res = app.call(no_file_req).await;
        assert_eq!(no_file_res.status(), StatusCode::BAD_REQUEST);
        assert_set_a_headers(&no_file_res);
        let no_file_body = to_bytes(no_file_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        assert_eq!(
            no_file_body.as_ref(),
            br#"{"status":400,"message":"No file uploaded"}"#
        );

        // Case 043: POST /api/upload/images with valid multipart field "file"
        let boundary = "----cncBlogTestBoundary7MA4YWxkTrZu0gW";
        let payload = format!(
            "--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"sample.txt\"\r\nContent-Type: text/plain\r\n\r\ncnc-blog-upload-sample-content\r\n--{boundary}--\r\n"
        );
        let Ok(upload_req) = Request::builder()
            .method(Method::POST)
            .uri("/api/upload/images")
            .header(header::HOST, "127.0.0.1:4321")
            .header(
                header::CONTENT_TYPE,
                format!("multipart/form-data; boundary={boundary}"),
            )
            .body(Body::from(payload))
        else {
            panic!("failed to build upload request");
        };
        let upload_res = app.call(upload_req).await;
        assert_eq!(upload_res.status(), StatusCode::OK);
        assert_set_a_headers(&upload_res);
        let upload_body = to_bytes(upload_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        let upload_text = String::from_utf8_lossy(&upload_body);
        assert!(
            upload_text.starts_with(
                r#"{"message":"Upload success","filePath":"http://127.0.0.1:4321/images/"#
            ) && upload_text.ends_with(r#"-sample.txt"}"#),
            "unexpected upload response: {upload_text}"
        );

        let parsed: serde_json::Value =
            serde_json::from_slice(&upload_body).unwrap_or(serde_json::Value::Null);
        let file_url = parsed
            .get("filePath")
            .and_then(|v| v.as_str())
            .unwrap_or("");
        let saved_name = file_url
            .strip_prefix("http://127.0.0.1:4321/images/")
            .unwrap_or("");
        let disk_contents = std::fs::read_to_string(tmp.path.join(saved_name)).unwrap_or_default();
        assert_eq!(disk_contents, "cnc-blog-upload-sample-content");

        // Round-trip: uploaded file is immediately served via GET /images/<filename>
        let Ok(fetch_req) = Request::builder()
            .method(Method::GET)
            .uri(format!("/images/{saved_name}"))
            .body(Body::empty())
        else {
            panic!("failed to build GET uploaded file request");
        };
        let fetch_res = app.call(fetch_req).await;
        assert_eq!(fetch_res.status(), StatusCode::OK);
        let fetch_body = to_bytes(fetch_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        assert_eq!(fetch_body.as_ref(), b"cnc-blog-upload-sample-content");

        // Path-traversal filename is sanitized to basename inside images_dir (never escapes).
        let traversal_payload = format!(
            "--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"../../safe-name.txt\"\r\nContent-Type: text/plain\r\n\r\nsafe\r\n--{boundary}--\r\n"
        );
        let Ok(traversal_req) = Request::builder()
            .method(Method::POST)
            .uri("/api/Upload/Images")
            .header(header::HOST, "127.0.0.1:4321")
            .header(
                header::CONTENT_TYPE,
                format!("multipart/form-data; boundary={boundary}"),
            )
            .body(Body::from(traversal_payload))
        else {
            panic!("failed to build traversal request");
        };
        let traversal_res = app.call(traversal_req).await;
        assert_eq!(traversal_res.status(), StatusCode::OK);
        let traversal_body = to_bytes(traversal_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        let traversal_text = String::from_utf8_lossy(&traversal_body);
        assert!(
            traversal_text.ends_with(r#"-safe-name.txt"}"#),
            "expected sanitized basename, got {traversal_text}"
        );
        assert!(!traversal_text.contains(".."));

        // Empty filename or text-only multipart -> 400 No file uploaded
        let empty_name_payload = format!(
            "--{boundary}\r\nContent-Disposition: form-data; name=\"note\"\r\n\r\nhello\r\n--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"\"\r\nContent-Type: application/octet-stream\r\n\r\nignored\r\n--{boundary}--\r\n"
        );
        let Ok(empty_name_req) = Request::builder()
            .method(Method::POST)
            .uri("/api/upload/images")
            .header(header::HOST, "127.0.0.1:4321")
            .header(
                header::CONTENT_TYPE,
                format!("multipart/form-data; boundary={boundary}"),
            )
            .body(Body::from(empty_name_payload))
        else {
            panic!("failed to build empty-filename request");
        };
        let empty_name_res = app.call(empty_name_req).await;
        assert_eq!(empty_name_res.status(), StatusCode::BAD_REQUEST);
        let empty_name_body = to_bytes(empty_name_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        assert_eq!(
            empty_name_body.as_ref(),
            br#"{"status":400,"message":"No file uploaded"}"#
        );

        // Second file in same request -> 500 Unexpected field and unlinks the first uploaded file!
        let two_files_payload = format!(
            "--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"first-cleanup.txt\"\r\nContent-Type: text/plain\r\n\r\nhello\r\n--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"second.txt\"\r\nContent-Type: text/plain\r\n\r\nworld\r\n--{boundary}--\r\n"
        );
        let Ok(two_files_req) = Request::builder()
            .method(Method::POST)
            .uri("/api/upload/images")
            .header(header::HOST, "127.0.0.1:4321")
            .header(
                header::CONTENT_TYPE,
                format!("multipart/form-data; boundary={boundary}"),
            )
            .body(Body::from(two_files_payload))
        else {
            panic!("failed to build two-files request");
        };
        let two_files_res = app.call(two_files_req).await;
        assert_eq!(two_files_res.status(), StatusCode::INTERNAL_SERVER_ERROR);
        let remaining: Vec<String> = std::fs::read_dir(&tmp.path)
            .into_iter()
            .flatten()
            .filter_map(|e| e.ok())
            .map(|e| e.file_name().to_string_lossy().into_owned())
            .collect();
        assert!(
            !remaining.iter().any(|n| n.ends_with("first-cleanup.txt")),
            "expected first file to be unlinked after unexpected second file, found: {remaining:?}"
        );
    }

    #[tokio::test]
    async fn upload_uses_backend_url_and_creates_missing_images_dir() {
        let tmp = TempDirGuard::new("upload-backend-url");
        let nested_images_dir = tmp.path.join("nested").join("images");
        assert!(!nested_images_dir.exists());

        let Some(app) = build_test_app(
            nested_images_dir.clone(),
            Some("  https://api.codeandcafe.com///  ".to_string()),
        ) else {
            panic!("failed to construct test app");
        };

        let boundary = "----cncBlogBackendUrlBoundary";
        let payload = format!(
            "--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"banner.png\"\r\nContent-Type: image/png\r\n\r\nPNGDATA\r\n--{boundary}--\r\n"
        );
        let Ok(req) = Request::builder()
            .method(Method::POST)
            .uri("/api/Upload/Images")
            .header(header::HOST, "127.0.0.1:4321")
            .header(
                header::CONTENT_TYPE,
                format!("multipart/form-data; boundary={boundary}"),
            )
            .body(Body::from(payload))
        else {
            panic!("failed to build upload request");
        };
        let res = app.call(req).await;
        assert_eq!(res.status(), StatusCode::OK);
        assert_set_a_headers(&res);
        let body = to_bytes(res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        let text = String::from_utf8_lossy(&body);
        assert!(
            text.starts_with(
                r#"{"message":"Upload success","filePath":"https://api.codeandcafe.com/images/"#
            ) && text.ends_with(r#"-banner.png"}"#),
            "unexpected upload response: {text}"
        );
        assert!(nested_images_dir.is_dir());
    }

    #[tokio::test]
    async fn static_images_hit_head_304_miss_and_dotfile_blocking() {
        let tmp = TempDirGuard::new("static");
        let fixture_path = tmp.path.join("test-fixture.txt");
        let _ = std::fs::write(&fixture_path, "cnc-blog static image fixture\n");
        let _ = std::fs::write(tmp.path.join("MixedCase.txt"), "mixed\n");
        let _ = std::fs::write(tmp.path.join(".env"), "SECRET=1\n");

        let Some(app) = build_test_app(tmp.path.clone(), None) else {
            panic!("failed to construct test app");
        };

        // Case 005: GET /images/test-fixture.txt
        let Ok(get_req) = Request::builder()
            .method(Method::GET)
            .uri("/images/test-fixture.txt")
            .body(Body::empty())
        else {
            panic!("failed to build GET static request");
        };
        let get_res = app.call(get_req).await;
        assert_eq!(get_res.status(), StatusCode::OK);
        assert_eq!(header_str(&get_res, &header::ACCEPT_RANGES), Some("bytes"));
        assert_eq!(
            header_str(&get_res, &header::ACCESS_CONTROL_ALLOW_CREDENTIALS),
            Some("true")
        );
        assert_eq!(
            header_str(&get_res, &header::ACCESS_CONTROL_ALLOW_ORIGIN),
            Some("http://localhost:3000")
        );
        assert_eq!(
            header_str(&get_res, &header::CACHE_CONTROL),
            Some("public, max-age=31536000, immutable")
        );
        assert_eq!(
            header_str(&get_res, &header::CONTENT_TYPE),
            Some("text/plain; charset=utf-8")
        );
        assert_eq!(header_str(&get_res, &header::VARY), Some("Origin"));
        assert!(header_str(&get_res, &header::LAST_MODIFIED).is_some());
        let etag = header_str(&get_res, &header::ETAG)
            .unwrap_or("")
            .to_string();
        assert!(
            etag.starts_with("W/\""),
            "expected weak ETag on static hit, got {etag}"
        );
        let get_body = to_bytes(get_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        assert_eq!(get_body.as_ref(), b"cnc-blog static image fixture\n");

        // Case 006: HEAD /images/test-fixture.txt
        let Ok(head_req) = Request::builder()
            .method(Method::HEAD)
            .uri("/images/test-fixture.txt")
            .body(Body::empty())
        else {
            panic!("failed to build HEAD static request");
        };
        let head_res = app.call(head_req).await;
        assert_eq!(head_res.status(), StatusCode::OK);
        assert_eq!(header_str(&head_res, &header::ACCEPT_RANGES), Some("bytes"));
        assert_eq!(
            header_str(&head_res, &header::CACHE_CONTROL),
            Some("public, max-age=31536000, immutable")
        );
        assert_eq!(
            header_str(&head_res, &header::CONTENT_TYPE),
            Some("text/plain; charset=utf-8")
        );
        assert!(header_str(&head_res, &header::LAST_MODIFIED).is_some());
        assert_eq!(header_str(&head_res, &header::ETAG), Some(etag.as_str()));
        let head_body = to_bytes(head_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        assert!(head_body.is_empty());

        // Conditional If-None-Match with returned weak ETag -> 304 Not Modified with weak ETag
        let Ok(inm_req) = Request::builder()
            .method(Method::GET)
            .uri("/images/test-fixture.txt")
            .header(header::IF_NONE_MATCH, etag.as_str())
            .body(Body::empty())
        else {
            panic!("failed to build conditional request");
        };
        let inm_res = app.call(inm_req).await;
        assert_eq!(inm_res.status(), StatusCode::NOT_MODIFIED);
        assert_eq!(header_str(&inm_res, &header::ETAG), Some(etag.as_str()));

        // Uppercase `/IMAGES/` prefix preserves exact filename casing.
        let Ok(mixed_req) = Request::builder()
            .method(Method::GET)
            .uri("/IMAGES/MixedCase.txt")
            .body(Body::empty())
        else {
            panic!("failed to build mixed-case static request");
        };
        let mixed_res = app.call(mixed_req).await;
        assert_eq!(mixed_res.status(), StatusCode::OK);
        let mixed_body = to_bytes(mixed_res.into_body(), 4096)
            .await
            .ok()
            .unwrap_or_default();
        assert_eq!(mixed_body.as_ref(), b"mixed\n");

        // Case 007: GET /images/does-not-exist.png -> Express 404 HTML (Set D)
        for (method, path) in [
            (Method::GET, "/images/does-not-exist.png"),
            (Method::GET, "/images/.env"),
            (Method::GET, "/images/%2eenv"),
            (Method::GET, "/images/%2e%2e/Cargo.toml"),
            (Method::POST, "/images/test-fixture.txt"),
        ] {
            let Ok(miss_req) = Request::builder()
                .method(method.clone())
                .uri(path)
                .body(Body::empty())
            else {
                panic!("failed to build miss request for {path}");
            };
            let miss_res = app.call(miss_req).await;
            assert_eq!(miss_res.status(), StatusCode::NOT_FOUND, "path {path}");
            assert_eq!(
                header_str(&miss_res, &header::CONTENT_TYPE),
                Some("text/html; charset=utf-8")
            );
            assert_eq!(
                header_str(&miss_res, &header::CONTENT_SECURITY_POLICY),
                Some("default-src 'none'")
            );
            assert_eq!(
                header_str(&miss_res, &header::X_CONTENT_TYPE_OPTIONS),
                Some("nosniff")
            );
            assert!(miss_res.headers().get(header::ETAG).is_none());
            let miss_body = to_bytes(miss_res.into_body(), 4096)
                .await
                .ok()
                .unwrap_or_default();
            let expected = format!(
                "<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>Cannot {} {}</pre>\n</body>\n</html>\n",
                method.as_str(),
                path
            );
            assert_eq!(miss_body.as_ref(), expected.as_bytes(), "path {path}");
        }
    }

    #[tokio::test]
    async fn json_routes_compress_with_gzip_and_br_when_accepted() {
        let tmp = TempDirGuard::new("compression");
        let Some(app) = build_test_app(tmp.path.clone(), None) else {
            panic!("failed to construct test app");
        };

        for (accept, expected_encoding) in [("gzip", "gzip"), ("br", "br")] {
            let Ok(req) = Request::builder()
                .method(Method::GET)
                .uri("/api/about")
                .header(header::ACCEPT_ENCODING, accept)
                .body(Body::empty())
            else {
                panic!("failed to build compressed request for {accept}");
            };
            let res = app.call(req).await;
            assert_eq!(res.status(), StatusCode::OK);
            assert_eq!(
                header_str(&res, &header::CONTENT_ENCODING),
                Some(expected_encoding)
            );
            let vary = header_str(&res, &header::VARY).unwrap_or("");
            assert!(
                vary.to_ascii_lowercase().contains("accept-encoding"),
                "expected Vary to include accept-encoding, got {vary:?}"
            );
            assert!(
                vary.to_ascii_lowercase().contains("origin"),
                "expected Vary to include Origin, got {vary:?}"
            );
        }
    }

    #[tokio::test]
    async fn upload_image_uses_s3_blog_bucket_and_enforces_20mb_cap_when_configured() {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        use tokio::net::TcpListener;

        use crate::units::util::config::S3Config;
        use crate::units::util::s3::S3Client;

        let listener = TcpListener::bind("127.0.0.1:0")
            .await
            .expect("bind mock s3");
        let addr = listener.local_addr().expect("local addr");

        let server = tokio::spawn(async move {
            let (mut sock, _) = listener.accept().await.expect("accept");
            let mut buf = vec![0u8; 4096];
            let n = sock.read(&mut buf).await.expect("read req");
            sock.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
                .await
                .expect("write resp");
            String::from_utf8_lossy(&buf[..n]).into_owned()
        });

        let tmp = TempDirGuard::new("upload-s3");
        let database_url =
            "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_unit_test".to_string();
        let db = create_lazy_pool(&database_url).expect("lazy pool");
        let http_client = build_oidc_http_client().expect("oidc client");
        let s3_cfg = S3Config {
            endpoint: format!("http://{addr}"),
            public_url: "https://s3.codeandcafe.com/cnc-blog".to_string(),
            bucket: "cnc-blog".to_string(),
            chat_bucket: "cnc-blog-chat".to_string(),
            region: "us-east-1".to_string(),
            access_key_id: "AKIAIOSFODNN7EXAMPLE".to_string(),
            secret_access_key: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY".to_string(),
        };
        let s3_client = S3Client::new(s3_cfg.clone()).expect("build S3Client");
        let config = Arc::new(AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url,
            access_token_secret: "test-recording-secret-key".to_string(),
            session_secret: "test-session-secret".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: tmp.path.clone(),
            rauthy: None,
            livekit: None,
            s3: Some(s3_cfg),
        });
        let state = AppState {
            cookie_key: derive_cookie_key(&config.session_secret),
            config,
            db,
            http_client,
            start_time: Instant::now(),
            images_dir: tmp.path.clone(),
            realtime: crate::units::util::realtime::RealtimeHub::new(),
            presence: crate::units::util::presence::PresenceHub::new(),
            s3: Some(s3_client),
            sticker_rate_limiter: crate::units::util::stickers::StickerRateLimiter::new(),
        };
        let app = ExpressApp::new(build_app_router(state), "http://localhost:3000".to_string());

        let boundary = "----cncBlogS3UploadBoundary";
        let mut png_part = Vec::new();
        png_part.extend_from_slice(
            format!(
                "--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"my cover.png\"\r\nContent-Type: application/octet-stream\r\n\r\n"
            )
            .as_bytes(),
        );
        png_part.extend_from_slice(&[0x89, b'P', b'N', b'G', 0x0D, 0x0A, 0x1A, 0x0A, 1, 2, 3]);
        png_part.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());

        let req = Request::builder()
            .method(Method::POST)
            .uri("/api/upload/images")
            .header(
                header::CONTENT_TYPE,
                format!("multipart/form-data; boundary={boundary}"),
            )
            .body(Body::from(png_part))
            .expect("build s3 upload req");
        let res = app.call(req).await;
        assert_eq!(res.status(), StatusCode::OK);
        let body = to_bytes(res.into_body(), 4096).await.expect("read body");
        let parsed: serde_json::Value = serde_json::from_slice(&body).expect("json");
        assert_eq!(parsed["message"], "Upload success");
        let file_path = parsed["filePath"].as_str().unwrap_or("");
        assert!(
            file_path.starts_with("https://s3.codeandcafe.com/cnc-blog/blog/images/")
                && file_path.ends_with("-my%20cover.png"),
            "unexpected S3 filePath: {file_path}"
        );

        let captured = server.await.expect("mock s3 join");
        assert!(
            captured.starts_with("PUT /cnc-blog/blog/images/"),
            "expected blog bucket path-style PUT, got:\n{captured}"
        );
        assert!(
            captured
                .to_ascii_lowercase()
                .contains("content-type: image/png"),
            "expected magic-byte sniffed image/png Content-Type, got:\n{captured}"
        );
        assert!(
            captured
                .to_ascii_lowercase()
                .contains("user-agent: cnc-blog-api/1.0"),
            "expected Cloudflare-safe User-Agent, got:\n{captured}"
        );

        // Oversized (> 20 MB) upload returns 413 Payload Too Large without hitting S3.
        let mut big_part = Vec::with_capacity(MAX_BLOG_IMAGE_UPLOAD_BYTES + 1024);
        big_part.extend_from_slice(
            format!(
                "--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"huge.png\"\r\nContent-Type: image/png\r\n\r\n"
            )
            .as_bytes(),
        );
        big_part.resize(big_part.len() + MAX_BLOG_IMAGE_UPLOAD_BYTES + 1, b'A');
        big_part.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());

        let big_req = Request::builder()
            .method(Method::POST)
            .uri("/api/upload/images")
            .header(
                header::CONTENT_TYPE,
                format!("multipart/form-data; boundary={boundary}"),
            )
            .body(Body::from(big_part))
            .expect("build oversized req");
        let big_res = app.call(big_req).await;
        assert_eq!(big_res.status(), StatusCode::PAYLOAD_TOO_LARGE);
    }
}
