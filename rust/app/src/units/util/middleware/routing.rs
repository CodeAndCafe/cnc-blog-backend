//! Express-compatible pre-routing URI normalization, unconditional CORS, Morgan logging, and static `/images` wrapper.

use std::net::SocketAddr;
use std::sync::Arc;

use axum::Router;
use axum::extract::{ConnectInfo, Request};
use axum::http::{HeaderValue, Method, StatusCode, Uri, header};
use axum::middleware::Next;
use axum::response::{IntoResponse, Response};
use http_body::Body as _;
use time::OffsetDateTime;
use time::macros::format_description;
use tower::ServiceExt;

use super::super::error::{compute_weak_etag, express_not_found_html};

/// Original unnormalized request path captured before URI rewriting and sub-router nesting.
#[derive(Debug, Clone)]
pub struct OriginalPath(pub String);

/// Original raw request URI (path + query) captured before URI rewriting.
#[derive(Debug, Clone)]
pub struct OriginalRawUri(pub Uri);

/// Selectively normalize an Express path (ASCII-only) before Axum route matching:
/// - `/images/*`: lowercases only segment 0 (`images`), preserving filename case & trailing `/`.
/// - Other routes: strips at most ONE trailing `/`, lowercases static route segments, and
///   strictly preserves dynamic parameter values (`{slug}`, `{id}`, `/api/about/{*rest}`).
pub fn normalize_express_path(path: &str) -> String {
    if path.is_empty() || path == "/" {
        return "/".to_string();
    }

    let trimmed_lead = path.strip_prefix('/').unwrap_or(path);
    let first_seg = trimmed_lead.split('/').next().unwrap_or("");
    if first_seg.eq_ignore_ascii_case("images") {
        let rest = trimmed_lead.strip_prefix(first_seg).unwrap_or("");
        return format!("/images{rest}");
    }

    // Strip at most ONE trailing `/` (so `/api/Posts/` -> `/api/posts`, while `/api/Posts//` stays 404).
    let stripped = if path.len() > 1 && path.ends_with('/') {
        &path[..path.len() - 1]
    } else {
        path
    };

    let mut segs: Vec<String> = stripped
        .strip_prefix('/')
        .unwrap_or(stripped)
        .split('/')
        .map(str::to_string)
        .collect();

    if segs.is_empty() {
        return "/".to_string();
    }

    if segs[0].eq_ignore_ascii_case("health") {
        segs[0].make_ascii_lowercase();
    } else if segs[0].eq_ignore_ascii_case("auth") {
        for seg in &mut segs {
            seg.make_ascii_lowercase();
        }
    } else if segs[0].eq_ignore_ascii_case("api") {
        segs[0].make_ascii_lowercase();
        if let Some(second) = segs.get(1).cloned() {
            if second.eq_ignore_ascii_case("users")
                || second.eq_ignore_ascii_case("upload")
                || second.eq_ignore_ascii_case("me")
            {
                for seg in segs.iter_mut().skip(1) {
                    seg.make_ascii_lowercase();
                }
            } else if second.eq_ignore_ascii_case("blogs")
                || second.eq_ignore_ascii_case("interviews")
                || second.eq_ignore_ascii_case("comments")
            {
                segs[1].make_ascii_lowercase();
                // Preserve segs[2] (`{id}` / `{slug}`), lowercase segs[3] (`restore` / `force` / `helpful` / `like`).
                if let Some(action) = segs.get_mut(3) {
                    action.make_ascii_lowercase();
                }
            } else if second.eq_ignore_ascii_case("chat") {
                segs[1].make_ascii_lowercase();
                // Lowercase segs[2] (`users` / `conversations` / `direct` / `groups` / `stream` / `events` / `presence` / `forward-post` / `stickers` / `calls` / `attachments` / `messages`),
                // preserve segs[3] (`{id}` / `{callId}`) EXCEPT static `/api/chat/calls/config|active` and `/api/chat/presence/heartbeat`,
                // lowercase segs[4] (`messages` / `attachments` / `avatar` / `download` / `reactions` / `read` / `members` / `call` / `join` / `decline` / `leave` / `end`),
                // lowercase segs[5] when segs[4] == `call` (`start` / `active`),
                // and lowercase segs[6] when segs[4] == `members` (`nickname`), preserving `{memberId}` in segs[5].
                if let Some(sub) = segs.get_mut(2) {
                    sub.make_ascii_lowercase();
                }
                if segs.len() == 4
                    && ((segs[2] == "calls"
                        && (segs[3].eq_ignore_ascii_case("config")
                            || segs[3].eq_ignore_ascii_case("active")))
                        || (segs[2] == "presence" && segs[3].eq_ignore_ascii_case("heartbeat")))
                {
                    segs[3].make_ascii_lowercase();
                }
                if let Some(action) = segs.get_mut(4) {
                    action.make_ascii_lowercase();
                }
                if segs.get(4).map(String::as_str) == Some("call")
                    && let Some(leaf) = segs.get_mut(5)
                {
                    leaf.make_ascii_lowercase();
                }
                if segs.get(4).map(String::as_str) == Some("members")
                    && let Some(leaf) = segs.get_mut(6)
                {
                    leaf.make_ascii_lowercase();
                }
            } else if second.eq_ignore_ascii_case("livekit") {
                for seg in segs.iter_mut().skip(1) {
                    seg.make_ascii_lowercase();
                }
            } else if second.eq_ignore_ascii_case("notifications") {
                segs[1].make_ascii_lowercase();
                // Lowercase static endpoints `/api/notifications/stream` and `/api/notifications/read-all`,
                // while preserving `{id}` in `/api/notifications/{id}/read`.
                if segs.len() == 3 {
                    if segs[2].eq_ignore_ascii_case("stream")
                        || segs[2].eq_ignore_ascii_case("read-all")
                    {
                        segs[2].make_ascii_lowercase();
                    }
                } else if let Some(action) = segs.get_mut(3) {
                    action.make_ascii_lowercase();
                }
            } else if second.eq_ignore_ascii_case("posts") {
                // Preserve segs[2] (`{slug}` / `{post_ref}`), lowercase `/comments` and `/comments/stream`.
                segs[1].make_ascii_lowercase();
                if let Some(sub) = segs.get_mut(3)
                    && sub.eq_ignore_ascii_case("comments")
                {
                    sub.make_ascii_lowercase();
                    if let Some(leaf) = segs.get_mut(4) {
                        leaf.make_ascii_lowercase();
                    }
                }
            } else if second.eq_ignore_ascii_case("categories")
                || second.eq_ignore_ascii_case("about")
                || second.eq_ignore_ascii_case("cv")
            {
                // Preserve segs[2..] (`{slug}` / `{*rest}` / `{username}`).
                segs[1].make_ascii_lowercase();
            }
        }
    }

    format!("/{}", segs.join("/"))
}

/// Apply `normalize_express_path` to `req.uri_mut()` while preserving the original query string.
pub fn normalize_express_uri(req: &mut Request) {
    let orig_uri = req.uri();
    let orig_path = orig_uri.path();
    let norm_path = normalize_express_path(orig_path);
    if norm_path == orig_path {
        return;
    }
    let path_and_query = match orig_uri.query() {
        Some(q) => format!("{norm_path}?{q}"),
        None => norm_path,
    };
    let mut parts = orig_uri.clone().into_parts();
    if let Ok(paq) = path_and_query.parse() {
        parts.path_and_query = Some(paq);
        if let Ok(new_uri) = Uri::from_parts(parts) {
            *req.uri_mut() = new_uri;
        }
    }
}

/// Resolve a single `Access-Control-Allow-Origin` value from a single or comma-separated `CORS_ORIGIN`.
fn resolve_allowed_origin<'a>(cors_origin: &'a str, request_origin: Option<&str>) -> &'a str {
    let mut allowed = cors_origin
        .split(',')
        .map(str::trim)
        .filter(|entry| !entry.is_empty());
    let Some(first) = allowed.next() else {
        return cors_origin;
    };
    if let Some(req_origin) = request_origin {
        let req_trimmed = req_origin.trim();
        if first == req_trimmed {
            return first;
        }
        for candidate in allowed {
            if candidate == req_trimmed {
                return candidate;
            }
        }
    }
    first
}

/// Express `cors({ origin: CORS_ORIGIN, credentials: true })` `OPTIONS` preflight response (Set B).
pub fn cors_preflight_response(req: &Request, cors_origin: &str) -> Response {
    let mut res = StatusCode::NO_CONTENT.into_response();
    let headers = res.headers_mut();
    let req_origin = req
        .headers()
        .get(header::ORIGIN)
        .and_then(|v| v.to_str().ok());
    let effective_origin = resolve_allowed_origin(cors_origin, req_origin);
    if let Ok(origin_val) = HeaderValue::from_str(effective_origin) {
        headers.insert(header::ACCESS_CONTROL_ALLOW_ORIGIN, origin_val);
    }
    headers.insert(
        header::ACCESS_CONTROL_ALLOW_CREDENTIALS,
        HeaderValue::from_static("true"),
    );
    headers.insert(
        header::ACCESS_CONTROL_ALLOW_METHODS,
        HeaderValue::from_static("GET,HEAD,PUT,PATCH,POST,DELETE"),
    );
    headers.insert(
        header::ACCESS_CONTROL_MAX_AGE,
        HeaderValue::from_static("86400"),
    );
    if let Some(req_headers) = req.headers().get(header::ACCESS_CONTROL_REQUEST_HEADERS) {
        headers.insert(header::ACCESS_CONTROL_ALLOW_HEADERS, req_headers.clone());
        headers.insert(
            header::VARY,
            HeaderValue::from_static("Origin, Access-Control-Request-Headers"),
        );
    } else {
        headers.insert(header::VARY, HeaderValue::from_static("Origin"));
    }
    res
}

/// Unconditionally attach Express `cors@2.8.6` headers to every non-preflight response (Sets A/C/D/E).
pub fn attach_cors_headers(res: &mut Response, cors_origin: &str) {
    let headers = res.headers_mut();
    if let Ok(origin_val) = HeaderValue::from_str(cors_origin) {
        headers.insert(header::ACCESS_CONTROL_ALLOW_ORIGIN, origin_val);
    }
    headers.insert(
        header::ACCESS_CONTROL_ALLOW_CREDENTIALS,
        HeaderValue::from_static("true"),
    );
    match headers.get(header::VARY).and_then(|v| v.to_str().ok()) {
        None => {
            headers.insert(header::VARY, HeaderValue::from_static("Origin"));
        }
        Some(existing)
            if existing
                .split(',')
                .any(|tok| tok.trim().eq_ignore_ascii_case("Origin")) => {}
        Some(existing) => {
            let combined = format!("{existing}, Origin");
            if let Ok(val) = HeaderValue::from_str(&combined) {
                headers.insert(header::VARY, val);
            }
        }
    }
}

/// Outer pre-routing Express compatibility wrapper (`Clone + Send + Sync`).
#[derive(Clone)]
pub struct ExpressApp {
    router: Router,
    cors_origin: Arc<str>,
}

impl ExpressApp {
    pub fn new(router: Router, cors_origin: String) -> Self {
        Self {
            router,
            cors_origin: Arc::from(cors_origin),
        }
    }

    pub async fn call(&self, mut req: Request) -> Response {
        if req.method() == Method::OPTIONS {
            return cors_preflight_response(&req, &self.cors_origin);
        }
        let req_origin = req
            .headers()
            .get(header::ORIGIN)
            .and_then(|v| v.to_str().ok())
            .map(str::to_string);
        let orig_path = req.uri().path().to_string();
        let orig_uri = req.uri().clone();
        req.extensions_mut().insert(OriginalPath(orig_path));
        req.extensions_mut().insert(OriginalRawUri(orig_uri));
        normalize_express_uri(&mut req);

        let mut res = self
            .router
            .clone()
            .oneshot(req)
            .await
            .unwrap_or_else(|e| match e {});
        let effective_origin = resolve_allowed_origin(&self.cors_origin, req_origin.as_deref());
        attach_cors_headers(&mut res, effective_origin);
        res
    }
}

/// Fallback & method-not-allowed handler returning Express's exact 404 HTML (`Set D`).
pub async fn express_not_found_handler(req: Request) -> Response {
    let path = req
        .extensions()
        .get::<OriginalPath>()
        .map(|p| p.0.as_str())
        .unwrap_or_else(|| req.uri().path());
    express_not_found_html(req.method(), path)
}

/// Redact `?token=...` query values (including percent-encoded keys like `?%74oken=<jwt>`)
/// before writing request URIs or `Referer` headers to access logs.
fn redact_uri_token(raw_uri: &str) -> String {
    let Some((path, rest)) = raw_uri.split_once('?') else {
        return raw_uri.to_string();
    };
    let (query, fragment) = match rest.split_once('#') {
        Some((q, f)) => (q, Some(f)),
        None => (rest, None),
    };
    let mut changed = false;
    let pairs: Vec<String> = query
        .split('&')
        .map(|part| {
            if let Some((k, _)) = part.split_once('=') {
                let decoded_key = url::form_urlencoded::parse(k.as_bytes())
                    .next()
                    .map(|(dk, _)| dk.into_owned())
                    .unwrap_or_else(|| k.to_string());
                if decoded_key.eq_ignore_ascii_case("token") {
                    changed = true;
                    return format!("{k}=[REDACTED]");
                }
            }
            part.to_string()
        })
        .collect();
    if changed {
        match fragment {
            Some(f) => format!("{path}?{}#{f}", pairs.join("&")),
            None => format!("{path}?{}", pairs.join("&")),
        }
    } else {
        raw_uri.to_string()
    }
}

/// Morgan `combined`-style access logger applied ONLY to non-`/images` routes (`src/server.js:70`).
pub async fn morgan_combined_middleware(req: Request, next: Next) -> Response {
    let method = req.method().clone();
    let version = req.version();
    let raw_uri = req
        .extensions()
        .get::<OriginalRawUri>()
        .map(|u| u.0.to_string())
        .unwrap_or_else(|| req.uri().to_string());
    let uri = redact_uri_token(&raw_uri);
    let remote_ip = req
        .extensions()
        .get::<ConnectInfo<SocketAddr>>()
        .map(|ci| ci.0.ip().to_string())
        .unwrap_or_else(|| "-".to_string());
    let referer = req
        .headers()
        .get(header::REFERER)
        .and_then(|v| v.to_str().ok())
        .map(redact_uri_token)
        .unwrap_or_else(|| "-".to_string());
    let user_agent = req
        .headers()
        .get(header::USER_AGENT)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("-")
        .to_string();

    let res = next.run(req).await;

    let status = res.status().as_u16();
    let content_len = res
        .headers()
        .get(header::CONTENT_LENGTH)
        .and_then(|v| v.to_str().ok())
        .map(str::to_string)
        .or_else(|| res.body().size_hint().exact().map(|n| n.to_string()))
        .unwrap_or_else(|| "-".to_string());
    let clf_fmt =
        format_description!("[day]/[month repr:short]/[year]:[hour]:[minute]:[second] +0000");
    let ts = OffsetDateTime::now_utc()
        .format(&clf_fmt)
        .unwrap_or_else(|_| "-".to_string());

    tracing::info!(
        "{remote_ip} - - [{ts}] \"{method} {uri} {version:?}\" {status} {content_len} \"{referer}\" \"{user_agent}\""
    );

    res
}

/// Reject dotfiles, enforce `GET`/`HEAD`, ensure Express static file headers (`Set C`), and return
/// Express 404 HTML (`Set D`) on misses inside `/images`.
pub async fn static_images_middleware(req: Request, next: Next) -> Response {
    let method = req.method().clone();
    let original_path = req
        .extensions()
        .get::<OriginalPath>()
        .map(|p| p.0.clone())
        .unwrap_or_else(|| req.uri().path().to_string());

    if method != Method::GET && method != Method::HEAD {
        return express_not_found_html(&method, &original_path);
    }

    let has_dotfile = req
        .uri()
        .path()
        .split('/')
        .any(|seg| seg.len() > 1 && seg.starts_with('.'));
    if has_dotfile {
        return express_not_found_html(&method, &original_path);
    }

    let mut res = next.run(req).await;
    if res.status() == StatusCode::NOT_FOUND || res.status() == StatusCode::METHOD_NOT_ALLOWED {
        return express_not_found_html(&method, &original_path);
    }

    if res.status().is_success() {
        let headers = res.headers_mut();
        headers.insert(
            header::CACHE_CONTROL,
            HeaderValue::from_static("public, max-age=31536000, immutable"),
        );
        if !headers.contains_key(header::ACCEPT_RANGES) {
            headers.insert(header::ACCEPT_RANGES, HeaderValue::from_static("bytes"));
        }
        // Upgrade `text/*` Content-Type to include `; charset=utf-8` (matching Express `send`).
        if let Some(ct) = headers
            .get(header::CONTENT_TYPE)
            .and_then(|v| v.to_str().ok())
            && ct.starts_with("text/")
            && !ct.contains("charset=")
            && let Ok(upgraded) = HeaderValue::from_str(&format!("{ct}; charset=utf-8"))
        {
            headers.insert(header::CONTENT_TYPE, upgraded);
        }
        // Emit deterministic weak ETag from metadata (`content-length` + `last-modified`) for GET & HEAD.
        if !headers.contains_key(header::ETAG) {
            let len_str = headers
                .get(header::CONTENT_LENGTH)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("0");
            let lm_str = headers
                .get(header::LAST_MODIFIED)
                .and_then(|v| v.to_str().ok())
                .unwrap_or("");
            let seed = format!("{original_path}:{len_str}:{lm_str}");
            headers.insert(header::ETAG, compute_weak_etag(seed.as_bytes()));
        }
    }

    res
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::routing::get;

    #[test]
    fn normalize_express_path_handles_casing_trailing_slash_and_preserves_params() {
        assert_eq!(normalize_express_path("/api/Posts"), "/api/posts");
        assert_eq!(normalize_express_path("/api/PoStS/"), "/api/posts");
        // Double trailing slash must NOT collapse to match `/api/posts`.
        assert_eq!(normalize_express_path("/api/Posts//"), "/api/posts/");
        assert_eq!(
            normalize_express_path("/api/Posts/Caf%C3%A9%20Rust"),
            "/api/posts/Caf%C3%A9%20Rust"
        );
        assert_eq!(
            normalize_express_path("/api/Categories/RustLang"),
            "/api/categories/RustLang"
        );
        assert_eq!(
            normalize_express_path("/api/Blogs/650000000000000000000001/ReStOrE"),
            "/api/blogs/650000000000000000000001/restore"
        );
        assert_eq!(
            normalize_express_path("/api/Users/Profile/"),
            "/api/users/profile"
        );
        assert_eq!(
            normalize_express_path("/api/Upload/Images"),
            "/api/upload/images"
        );
        assert_eq!(
            normalize_express_path("/api/Me/Stored/Blogs"),
            "/api/me/stored/blogs"
        );
        assert_eq!(normalize_express_path("/api/Me/Posts/"), "/api/me/posts");
        assert_eq!(normalize_express_path("/api/Me/CV/"), "/api/me/cv");
        assert_eq!(normalize_express_path("/api/CV/HieuLM/"), "/api/cv/HieuLM");
        assert_eq!(
            normalize_express_path("/api/Interviews/"),
            "/api/interviews"
        );
        assert_eq!(
            normalize_express_path("/api/Interviews/My-Slug-1/"),
            "/api/interviews/My-Slug-1"
        );
        assert_eq!(
            normalize_express_path("/api/Interviews/670000000000000000000101/HeLpFuL"),
            "/api/interviews/670000000000000000000101/helpful"
        );
        assert_eq!(
            normalize_express_path("/api/Posts/My-Post-Slug/CoMmEnTs/"),
            "/api/posts/My-Post-Slug/comments"
        );
        assert_eq!(
            normalize_express_path("/api/Posts/My-Post-Slug/CoMmEnTs/StReAm"),
            "/api/posts/My-Post-Slug/comments/stream"
        );
        assert_eq!(
            normalize_express_path("/api/Comments/550E8400-E29B-41D4-A716-446655440000/LiKe/"),
            "/api/comments/550E8400-E29B-41D4-A716-446655440000/like"
        );
        assert_eq!(
            normalize_express_path("/api/Notifications/StReAm/"),
            "/api/notifications/stream"
        );
        assert_eq!(
            normalize_express_path("/api/Notifications/ReAd-AlL/"),
            "/api/notifications/read-all"
        );
        assert_eq!(
            normalize_express_path("/api/Notifications/550E8400-E29B-41D4-A716-446655440000/ReAd"),
            "/api/notifications/550E8400-E29B-41D4-A716-446655440000/read"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Users/"),
            "/api/chat/users"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Conversations/"),
            "/api/chat/conversations"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Direct"),
            "/api/chat/direct"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Groups"),
            "/api/chat/groups"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Stream/"),
            "/api/chat/stream"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Events/"),
            "/api/chat/events"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Presence/"),
            "/api/chat/presence"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Presence/Heartbeat/"),
            "/api/chat/presence/heartbeat"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Forward-Post/"),
            "/api/chat/forward-post"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Stickers/"),
            "/api/chat/stickers"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Messages/"
            ),
            "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/messages"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Read"
            ),
            "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/read"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Members"
            ),
            "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/members"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Avatar/"
            ),
            "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/avatar"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Members/550E8400-E29B-41D4-A716-446655440001/Nickname/"
            ),
            "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/members/550E8400-E29B-41D4-A716-446655440001/nickname"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Attachments/"
            ),
            "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/attachments"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Attachments/550E8400-E29B-41D4-A716-446655440000/Download/"
            ),
            "/api/chat/attachments/550E8400-E29B-41D4-A716-446655440000/download"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Messages/550E8400-E29B-41D4-A716-446655440000/Reactions/"
            ),
            "/api/chat/messages/550E8400-E29B-41D4-A716-446655440000/reactions"
        );
        assert_eq!(
            redact_uri_token(
                "/api/chat/attachments/550E8400-E29B-41D4-A716-446655440000/download?inline=1&token=secret.jwt.token"
            ),
            "/api/chat/attachments/550E8400-E29B-41D4-A716-446655440000/download?inline=1&token=[REDACTED]"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Calls/Config/"),
            "/api/chat/calls/config"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Calls/Active/"),
            "/api/chat/calls/active"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Call/Start/"
            ),
            "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/call/start"
        );
        assert_eq!(
            normalize_express_path(
                "/api/Chat/Conversations/550E8400-E29B-41D4-A716-446655440000/Call/Active"
            ),
            "/api/chat/conversations/550E8400-E29B-41D4-A716-446655440000/call/active"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Calls/550E8400-E29B-41D4-A716-446655440000/Join/"),
            "/api/chat/calls/550E8400-E29B-41D4-A716-446655440000/join"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Calls/550E8400-E29B-41D4-A716-446655440000/Decline"),
            "/api/chat/calls/550E8400-E29B-41D4-A716-446655440000/decline"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Calls/550E8400-E29B-41D4-A716-446655440000/Leave"),
            "/api/chat/calls/550E8400-E29B-41D4-A716-446655440000/leave"
        );
        assert_eq!(
            normalize_express_path("/api/Chat/Calls/550E8400-E29B-41D4-A716-446655440000/End"),
            "/api/chat/calls/550E8400-E29B-41D4-A716-446655440000/end"
        );
        assert_eq!(
            normalize_express_path("/api/LiveKit/Webhook/"),
            "/api/livekit/webhook"
        );
        assert_eq!(
            redact_uri_token("/api/chat/stream?token=chat.jwt.secret"),
            "/api/chat/stream?token=[REDACTED]"
        );
        assert_eq!(normalize_express_path("/api/About"), "/api/about");
        // `/images/*` preserves exact filename casing and trailing slashes!
        assert_eq!(
            normalize_express_path("/IMAGES/MyFile.PNG"),
            "/images/MyFile.PNG"
        );
        assert_eq!(
            normalize_express_path("/images/test-fixture.txt"),
            "/images/test-fixture.txt"
        );
        assert_eq!(
            redact_uri_token("/api/notifications/stream?token=secret.jwt.here&foo=bar"),
            "/api/notifications/stream?token=[REDACTED]&foo=bar"
        );
        assert_eq!(
            redact_uri_token("/api/notifications/stream?%74oken=secret-jwt"),
            "/api/notifications/stream?%74oken=[REDACTED]"
        );
        assert_eq!(
            redact_uri_token("https://blog.local/post?%54%6f%6b%65%6e=secret-jwt&x=1#comment-1"),
            "https://blog.local/post?%54%6f%6b%65%6e=[REDACTED]&x=1#comment-1"
        );
        assert_eq!(
            redact_uri_token("/api/posts?pageNumber=1&pageSize=10"),
            "/api/posts?pageNumber=1&pageSize=10"
        );
    }

    #[tokio::test]
    async fn express_app_handles_cors_preflight_and_unconditional_cors_headers() {
        let router = Router::new()
            .route("/api/posts", get(|| async { "ok" }))
            .fallback(express_not_found_handler);
        let app = ExpressApp::new(router, "http://localhost:3000".to_string());

        // Set B: OPTIONS preflight -> 204, echoed request headers, no ETag
        let preflight = Request::builder()
            .method(Method::OPTIONS)
            .uri("/api/Posts")
            .header(header::ORIGIN, "http://localhost:3000")
            .header(
                header::ACCESS_CONTROL_REQUEST_HEADERS,
                "authorization,content-type",
            )
            .body(axum::body::Body::empty())
            .ok();
        if let Some(req) = preflight {
            let res = app.call(req).await;
            assert_eq!(res.status(), StatusCode::NO_CONTENT);
            assert_eq!(
                res.headers()
                    .get(header::ACCESS_CONTROL_ALLOW_ORIGIN)
                    .and_then(|v| v.to_str().ok()),
                Some("http://localhost:3000")
            );
            assert_eq!(
                res.headers()
                    .get(header::ACCESS_CONTROL_ALLOW_CREDENTIALS)
                    .and_then(|v| v.to_str().ok()),
                Some("true")
            );
            assert_eq!(
                res.headers()
                    .get(header::ACCESS_CONTROL_ALLOW_HEADERS)
                    .and_then(|v| v.to_str().ok()),
                Some("authorization,content-type")
            );
            assert_eq!(
                res.headers()
                    .get(header::ACCESS_CONTROL_ALLOW_METHODS)
                    .and_then(|v| v.to_str().ok()),
                Some("GET,HEAD,PUT,PATCH,POST,DELETE")
            );
            assert_eq!(
                res.headers()
                    .get(header::ACCESS_CONTROL_MAX_AGE)
                    .and_then(|v| v.to_str().ok()),
                Some("86400")
            );
            assert!(
                res.headers().get(header::CONTENT_LENGTH).is_none(),
                "204 No Content preflight must not emit RFC-invalid Content-Length header"
            );
            assert_eq!(
                res.headers()
                    .get(header::VARY)
                    .and_then(|v| v.to_str().ok()),
                Some("Origin, Access-Control-Request-Headers")
            );
            assert!(res.headers().get(header::ETAG).is_none());
        }

        // Unconditional CORS headers even WITHOUT Origin header + case-insensitive route match!
        let get_req = Request::builder()
            .method(Method::GET)
            .uri("/api/PoStS/")
            .body(axum::body::Body::empty())
            .ok();
        if let Some(req) = get_req {
            let res = app.call(req).await;
            assert_eq!(res.status(), StatusCode::OK);
            assert_eq!(
                res.headers()
                    .get(header::ACCESS_CONTROL_ALLOW_ORIGIN)
                    .and_then(|v| v.to_str().ok()),
                Some("http://localhost:3000")
            );
            assert_eq!(
                res.headers()
                    .get(header::ACCESS_CONTROL_ALLOW_CREDENTIALS)
                    .and_then(|v| v.to_str().ok()),
                Some("true")
            );
            assert_eq!(
                res.headers()
                    .get(header::VARY)
                    .and_then(|v| v.to_str().ok()),
                Some("Origin")
            );
        }
    }

    #[test]
    fn resolve_allowed_origin_supports_comma_separated_allowlist() {
        let allowlist = "https://codeandcafe.com, https://www.codeandcafe.com";
        assert_eq!(
            resolve_allowed_origin(allowlist, Some("https://www.codeandcafe.com")),
            "https://www.codeandcafe.com"
        );
        assert_eq!(
            resolve_allowed_origin(allowlist, Some("https://evil.example.com")),
            "https://codeandcafe.com"
        );
        assert_eq!(
            resolve_allowed_origin(allowlist, None),
            "https://codeandcafe.com"
        );
    }

    #[tokio::test]
    async fn express_app_preserves_connect_info_for_morgan_and_handlers() {
        let router =
            Router::new()
                .route(
                    "/health",
                    get(|ConnectInfo(addr): ConnectInfo<SocketAddr>| async move {
                        addr.ip().to_string()
                    }),
                )
                .layer(axum::middleware::from_fn(morgan_combined_middleware));
        let app = ExpressApp::new(router, "http://localhost:3000".to_string());

        let mut req_opt = Request::builder()
            .method(Method::GET)
            .uri("/HeAlTh")
            .body(axum::body::Body::empty())
            .ok();
        assert!(req_opt.is_some());
        if let Some(ref mut req) = req_opt {
            let peer: SocketAddr = "127.0.0.1:54321"
                .parse()
                .unwrap_or_else(|_| SocketAddr::from(([127, 0, 0, 1], 54321)));
            req.extensions_mut().insert(ConnectInfo(peer));
        }
        if let Some(req) = req_opt {
            let res = app.call(req).await;
            assert_eq!(res.status(), StatusCode::OK);
            let body = axum::body::to_bytes(res.into_body(), 1024)
                .await
                .ok()
                .unwrap_or_default();
            assert_eq!(body.as_ref(), b"127.0.0.1");
        }
    }

    #[tokio::test]
    async fn static_images_middleware_sets_immutable_cache_control() {
        let router = Router::new()
            .route("/photo.webp", get(|| async { "image-bytes" }))
            .layer(axum::middleware::from_fn(static_images_middleware));

        let req = Request::builder()
            .method(Method::GET)
            .uri("/photo.webp")
            .body(axum::body::Body::empty())
            .ok();
        assert!(req.is_some());
        if let Some(req) = req {
            let res = router.oneshot(req).await.ok();
            assert!(res.is_some());
            if let Some(res) = res {
                assert_eq!(res.status(), StatusCode::OK);
                assert_eq!(
                    res.headers()
                        .get(header::CACHE_CONTROL)
                        .and_then(|v| v.to_str().ok()),
                    Some("public, max-age=31536000, immutable")
                );
            }
        }
    }
}
