# `morgan("combined")` → Rust `tracing` + `tracing-subscriber` + `tower-http` / Axum Middleware

Primary-source migration research for replacing `morgan@1.10.0` (`app.use(morgan("combined"))` at `cnc-blog-backend/src/server.js:70`) with Rust `tracing@0.1.44` + `tracing-subscriber@0.3.23` + `tower-http@0.7.1` / `axum@0.8.9` (compatible with `rustc 1.100.1`, Rust 2024 or 2021 edition).

---

## 1. Exact Current Node.js Behavior in `cnc-blog-backend`

### 1.1 Configuration & Installed Versions

- `cnc-blog-backend/src/server.js:6,70`:
  ```js
  const morgan = require("morgan");
  // ...
  app.use(morgan("combined"));
  ```
- Installed versions: `morgan@1.10.0`, `basic-auth@2.0.1`, `on-finished@2.4.1`, `on-headers@1.0.2` (`cnc-blog-backend/node_modules/*/package.json`).
- No `options` object is passed, so defaults apply (`node_modules/morgan/index.js:61,76-88,130`):
  - `immediate`: `undefined` (falsy) — logs on **response finish** via `onFinished(res, logRequest)` (`index.js:138-141`).
  - `skip`: `false` — logs every request that reaches `morgan`.
  - `stream`: `process.stdout` — writes `line + "\n"` to **`stdout`**, not `stderr` (`index.js:88,130`).
  - `buffer`: `undefined` (unbuffered).

### 1.2 Exact Apache Combined Format & Token Semantics

Format string (`node_modules/morgan/index.js:152`):

```text
:remote-addr - :remote-user [:date[clf]] ":method :url HTTP/:http-version" :status :res[content-length] ":referrer" ":user-agent"
```

Every token is compiled by `compile()` (`node_modules/morgan/index.js:393-412`) into `(tokens[name](req, res[, arg]) || "-")`, meaning **any falsy return (`undefined`, `null`, `""`, `0`) becomes `"-"`** (`index.js:407`).

| Token | Exact Node.js Implementation | Primary Source | Behavior in `cnc-blog-backend` |
| --- | --- | --- | --- |
| `:remote-addr` | `req.ip \|\| req._remoteAddress \|\| (req.connection && req.connection.remoteAddress)` | `morgan/index.js:107,301,485-490`; `express/lib/request.js:328-331` | Because `trust proxy` is `false` (`express/lib/application.js:99`), logs the raw TCP peer IP (e.g. `127.0.0.1` on IPv4 `0.0.0.0` bind; **never** `X-Forwarded-For` / `CF-Connecting-IP` behind Cloudflare Tunnel, and **never** includes `:port`). |
| `:remote-user` | `basic-auth(req)?.name` — parses `Authorization: Basic <base64>` (case-insensitive scheme) matching `^([^:]*):(.*)$` | `morgan/index.js:307-315`; `basic-auth/index.js:35,46,102-123` | `cnc-blog-backend` uses JWT `Authorization: Bearer ...` (`validateTokenHandler.js:7`), so `:remote-user` is `"-"` for all normal API calls unless a client sends HTTP Basic Auth (empty user `Basic :pass` is `""` -> falsy -> `"-"`). |
| `:date[clf]` | `clfdate(new Date())` — evaluated **at log time (response finish)**, **always UTC (`+0000`)**, English 3-letter months `Jan`..`Dec`: `DD/Mon/YYYY:HH:MM:SS +0000` | `morgan/index.js:38-41,266-277,371-383` | Example: `[02/Dec/2026:16:59:26 +0000]`. Never uses local timezone offset. |
| `:method` | `req.method` | `morgan/index.js:220-222` | Runs **after** `methodOverride("_method")` (`src/server.js:67 vs 70`), so logs the **overridden** method (e.g. `DELETE`), not `req.originalMethod` (`POST`). |
| `:url` | `req.originalUrl \|\| req.url` | `morgan/index.js:212-214` | Full raw request target (path + query string) **before** Express `trimPrefix` and with **original casing & trailing slash**. |
| `:http-version` | `req.httpVersionMajor + '.' + req.httpVersionMinor` | `morgan/index.js:321-323` | Rendered as `HTTP/1.1` (or `HTTP/1.0`, `HTTP/2.0`). |
| `:status` | `headersSent(res) ? String(res.statusCode) : undefined` | `morgan/index.js:283-287,500-505` | 3-digit status code, or `"-"` if client disconnected / handler hung before sending headers. |
| `:res[content-length]` | `headersSent(res) ? res.getHeader('content-length') : undefined` (joined with `", "` if array) | `morgan/index.js:350-361` | Reads the **`Content-Length` header** (not bytes actually written). Express `res.json()`/`res.send()` sets string `Content-Length` via `res.set('Content-Length', len)` (`express/lib/response.js:185,674`), so `0` is `'0'` (truthy -> `"0"`). Chunked responses, `204`/`304` (where Express deletes `Content-Length` at `response.js:200-203`), and aborted pre-header responses log `"-"`. |
| `:referrer` | `req.headers.referer \|\| req.headers.referrer` | `morgan/index.js:293-295` | Checks **both** RFC `Referer` and misspelled `Referrer`. Absent -> `"-"` (inside quotes: `"-"`). |
| `:user-agent` | `req.headers['user-agent']` | `morgan/index.js:329-331` | Absent -> `"-"` (inside quotes: `"-"`). |

### 1.3 What `morgan("combined")` Logs vs Skips in `src/server.js`

Because `app.use(morgan("combined"))` sits at **`src/server.js:70`**:
- **NOT logged (terminated before line 70):**
  1. CORS `OPTIONS` preflight requests (`src/server.js:22-27`, `cors/lib/index.js:163-181`).
  2. Static `/images/*` **file hits** and `/images` -> `/images/` **`301` directory redirects** (`src/server.js:61`, `serve-static/index.js:95-124,181-207`).
  3. `express.urlencoded` / `express.json` parse/limit/charset errors (`400`, `413`, `415`) (`src/server.js:63-64`) — Express skips normal middleware on `next(err)` and jumps straight to 4-arg `errorHandle` (`router/index.js:339-343`).
- **LOGGED:**
  1. `/images/*` **404 misses** and non-`GET`/`HEAD` requests to `/images/*` (because `serve-static` defaults to `fallthrough: true`, calling `next()` at `serve-static/index.js:74,120`).
  2. `/health` (including Docker `HEAD /health` every 30s from `Dockerfile:33-34`), `/auth/*`, `/api/*`, and all unmatched 404 routes.

---

## 2. Recommended Rust Crates, Versions & Feature Flags

Verified via `cargo info` against crates.io index and `rustc 1.100.1` (Rust 2024 or 2021 edition):

```toml
[dependencies]
axum = "0.8.9"
# Default features include `original-uri`, `tokio` (for ConnectInfo & ServiceExt::into_make_service_with_connect_info), `tracing`
# MSRV: 1.80 | Docs: https://docs.rs/axum/0.8.9

tower-http = { version = "0.7.1", features = ["trace"] }
# MSRV: 1.65 | Docs: https://docs.rs/tower-http/0.7.1
# Note: 0.7.0+ fixes `on_eos` firing on bodies with exact Content-Length (PR #687)
# and explicit request span parenting for DefaultOn* callbacks (PR #690).

tracing = "0.1.44"
# Docs: https://docs.rs/tracing/0.1.44

tracing-subscriber = { version = "0.3.23", features = ["env-filter", "fmt"] }
# MSRV: 1.65 | Docs: https://docs.rs/tracing-subscriber/0.3.23
# Optional: add "json" for structured JSON logs in Coolify/log aggregators.

http = "1.6.0"
# Docs: https://docs.rs/http/1.6.0

# Only needed if emitting exact Apache Combined CLF timestamps (`DD/Mon/YYYY:HH:MM:SS +0000`):
time = { version = "0.3.55", features = ["formatting", "macros"] }
# (Alternatively `chrono = "0.4.45"` if chrono is already in Cargo.toml for Mongo/JWT dates.)

# Only needed if reproducing `:remote-user` Basic Auth decoding:
base64 = "0.23.1"
```

---

## 3. Concrete Code Mapping / Pattern

There are two complementary patterns; pick based on whether downstream tooling parses Apache Combined Log Format or modern structured logs (or run both via `tracing_subscriber` layer filtering).

### 3.1 Pattern A: Exact `morgan("combined")` Parity Middleware (Recommended for Drop-In Parity)

Why a small custom Axum middleware (`from_fn`) instead of trying to force `TraceLayer` into Apache Combined format?
In `tower_http::trace`, `OnResponse::on_response(&self, response, latency, span)` (`tower-http-0.7.1/src/trace/on_response.rs:26`) does **not** receive `&Request` — only `&Response` and `&Span`. Accessing `:remote-addr`, `:remote-user`, `:method`, `:url`, `:http-version`, `:referrer`, and `:user-agent` together with `:status` and `:res[content-length]` in one line is far cleaner, zero-duplication, and type-safe with `axum::middleware::from_fn`:

```rust
use axum::{
    extract::{ConnectInfo, OriginalUri, Request},
    middleware::Next,
    response::Response,
};
use base64::{engine::general_purpose::STANDARD, Engine as _};
use http::{header, HeaderMap};
use std::net::SocketAddr;
use time::{format_description::FormatItem, macros::format_description, OffsetDateTime};

// Exact morgan CLF UTC format: DD/Mon/YYYY:HH:MM:SS +0000 (morgan/index.js:371-383)
const CLF_DATE_FMT: &[FormatItem<'static>] = format_description!(
    "[day padding:zero]/[month repr:short]/[year]:[hour padding:zero]:[minute padding:zero]:[second padding:zero] +0000"
);

pub async fn morgan_combined_middleware(req: Request, next: Next) -> Response {
    // 1. Capture request metadata BEFORE calling inner handler (in case handler mutates/consumes req)
    //    `ConnectInfo<SocketAddr>` is populated by `into_make_service_with_connect_info::<SocketAddr>()`.
    let remote_addr = req
        .extensions()
        .get::<ConnectInfo<SocketAddr>>()
        .map(|ci| ci.0.ip().to_string()) // IP only — NOT SocketAddr (no `:port`)!
        .unwrap_or_else(|| "-".to_owned());

    let remote_user = extract_basic_auth_user(req.headers());
    let method = req.method().clone(); // Post-methodOverride method (matches morgan/index.js:221)

    // Pre-normalization & pre-nesting raw URI (saved by ExpressPathNormalizeLayer before rewriting)
    let url = req
        .extensions()
        .get::<OriginalUri>()
        .map(|u| u.0.clone())
        .unwrap_or_else(|| req.uri().clone());

    // `http::Version` Debug prints "HTTP/1.1", "HTTP/2.0", etc. (http-1.5.0/src/version.rs:62-74)
    let http_version = req.version();

    // morgan checks BOTH `referer` and `referrer` (morgan/index.js:294)
    let referrer = req
        .headers()
        .get(header::REFERER)
        .or_else(|| req.headers().get("referrer"))
        .and_then(|v| v.to_str().ok())
        .filter(|s| !s.is_empty())
        .unwrap_or("-")
        .to_owned();

    let user_agent = req
        .headers()
        .get(header::USER_AGENT)
        .and_then(|v| v.to_str().ok())
        .filter(|s| !s.is_empty())
        .unwrap_or("-")
        .to_owned();

    // 2. Run downstream handler
    let response = next.run(req).await;

    // 3. Capture response metadata (timestamp evaluated at response time, UTC +0000)
    let clf_date = OffsetDateTime::now_utc()
        .format(CLF_DATE_FMT)
        .unwrap_or_else(|_| "-".to_owned());

    let status = response.status().as_u16();

    // `:res[content-length]` reads the Content-Length header; falls back to "-" for chunked/204/304.
    // Note: axum::Json sets Content-Length via Bytes -> hyper sets Content-Length on Full bodies;
    // for handlers returning `Body` directly without a Content-Length header, check body size_hint().exact().
    let content_length = response
        .headers()
        .get(header::CONTENT_LENGTH)
        .and_then(|v| v.to_str().ok())
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .or_else(|| {
            // Hyper adds Content-Length *after* middleware returns for sized bodies (like Json/String/Bytes).
            // Checking `http_body::Body::size_hint().exact()` recovers the exact length morgan sees!
            use http_body::Body as _;
            let status_code = response.status();
            if status_code == http::StatusCode::NO_CONTENT
                || status_code == http::StatusCode::NOT_MODIFIED
            {
                None
            } else {
                response.body().size_hint().exact().map(|n| n.to_string())
            }
        })
        .unwrap_or_else(|| "-".to_owned());

    tracing::info!(
        target: "http_access",
        "{remote_addr} - {remote_user} [{clf_date}] \"{method} {url} {http_version:?}\" {status} {content_length} \"{referrer}\" \"{user_agent}\""
    );

    response
}

fn extract_basic_auth_user(headers: &HeaderMap) -> String {
    let Some(val) = headers.get(header::AUTHORIZATION).and_then(|v| v.to_str().ok()) else {
        return "-".to_owned();
    };
    let trimmed = val.trim();
    if trimmed.len() < 6 || !trimmed[..5].eq_ignore_ascii_case("basic") {
        return "-".to_owned();
    }
    let rest = trimmed[5..].trim_start();
    if rest.is_empty() || rest.len() == trimmed[5..].len() {
        return "-".to_owned(); // requires at least 1 space after "Basic" (basic-auth/index.js:35)
    }
    let Ok(decoded) = STANDARD.decode(rest) else {
        return "-".to_owned();
    };
    let Ok(creds) = String::from_utf8(decoded) else {
        return "-".to_owned();
    };
    match creds.split_once(':') {
        Some((user, _)) if !user.is_empty() => user.to_owned(),
        _ => "-".to_owned(), // empty user is falsy in morgan/index.js:407 -> "-"
    }
}
```

#### Wiring `tracing-subscriber` + `ConnectInfo` with Outer Tower Layers

```rust
use axum::ServiceExt; // Blanket impl for ALL tower::Service (axum-0.8.9/src/service_ext.rs:33,56)
use std::net::SocketAddr;
use tracing_subscriber::{filter, fmt, layer::SubscriberExt, util::SubscriberInitExt, EnvFilter, Layer};

pub fn init_tracing() {
    // 1. Bare Apache Combined lines on stdout for target "http_access" (matches morgan stdout)
    let access_layer = fmt::layer()
        .with_writer(std::io::stdout)
        .without_time()
        .with_level(false)
        .with_target(false)
        .with_ansi(false)
        .with_filter(filter::filter_fn(|meta| meta.target() == "http_access"));

    // 2. Standard structured application logs for everything else (controlled by RUST_LOG)
    let app_filter = EnvFilter::try_from_default_env()
        .unwrap_or_else(|_| EnvFilter::new("info,tower_http=info"));
    let app_layer = fmt::layer()
        .with_filter(filter::filter_fn(|meta| meta.target() != "http_access"))
        .with_filter(app_filter);

    tracing_subscriber::registry()
        .with(access_layer)
        .with(app_layer)
        .init();
}

pub async fn serve(app_service: impl tower::Service<http::Request<axum::body::Body>, Response = axum::response::Response, Error = std::convert::Infallible, Future: Send + 'static> + Clone + Send + 'static, addr: SocketAddr) {
    let listener = tokio::net::TcpListener::bind(addr).await.unwrap();
    // Works EVEN WHEN `app_service` is wrapped in outer Tower layers (CorsLayer, ExpressPathNormalizeLayer)!
    axum::serve(
        listener,
        app_service.into_make_service_with_connect_info::<SocketAddr>(),
    )
    .await
    .unwrap();
}
```

### 3.2 Pattern B: Idiomatic `tower_http::trace::TraceLayer` (Structured Rust Observability)

If bare Apache CLF lines are **not** required by an external log parser, `TraceLayer` integrates cleanly with `tracing` spans (attaching request fields to all inner handler logs and DB queries):

```rust
use axum::extract::{ConnectInfo, OriginalUri};
use http::Request;
use std::net::SocketAddr;
use tower_http::{
    trace::{DefaultOnFailure, DefaultOnResponse, TraceLayer},
    LatencyUnit,
};
use tracing::Level;

let trace_layer = TraceLayer::new_for_http()
    .make_span_with(|req: &Request<_>| {
        let uri = req
            .extensions()
            .get::<OriginalUri>()
            .map(|u| u.0.to_string())
            .unwrap_or_else(|| req.uri().to_string());
        let remote_addr = req
            .extensions()
            .get::<ConnectInfo<SocketAddr>>()
            .map(|ci| ci.0.ip().to_string())
            .unwrap_or_else(|| "-".to_owned());
        tracing::info_span!(
            "http_request",
            method = %req.method(),
            uri = %uri,
            version = ?req.version(),
            remote_addr = %remote_addr,
        )
    })
    .on_response(
        DefaultOnResponse::new()
            .level(Level::INFO) // CRITICAL: default is Level::DEBUG!
            .latency_unit(LatencyUnit::Millis),
    )
    .on_failure(DefaultOnFailure::new().level(Level::ERROR));
```

---

## 4. Semantic Traps (`morgan("combined")` vs Naive Rust / `tower-http`)

1. **`TraceLayer` defaults to `Level::DEBUG` — completely silent under standard `RUST_LOG=info`!**
   - Source: `tower-http-0.7.1/src/trace/on_response.rs:76` (`DEFAULT_MESSAGE_LEVEL = Level::DEBUG`), `make_span.rs`.
   - Fix: Always set `.level(Level::INFO)` on `DefaultMakeSpan` / `DefaultOnResponse` (or use `tracing::info_span!` / `tracing::info!`).
2. **Hyper sets `Content-Length` AFTER Axum middleware returns — `response.headers().get(CONTENT_LENGTH)` is `None` for `Json<T>` / `String`!**
   - Source: `axum-0.8.9/src/json.rs:213-220` (`Json::into_response` sets `Content-Type` and `Bytes` body, **not** the `Content-Length` header; hyper computes `Content-Length` from `Body::size_hint().exact()` when writing the wire response).
   - Impact: A naive middleware reading only `response.headers().get(header::CONTENT_LENGTH)` will log `"-"` for **every JSON endpoint**, whereas `morgan` logs the exact byte length (Express `res.send` sets `Content-Length` explicitly at `express/lib/response.js:185`).
   - Fix: Fall back to `response.body().size_hint().exact()` (skipping `204` and `304`) as shown in §3.1!
3. **`ConnectInfo<SocketAddr>` displays `IP:port`, whereas `morgan` `:remote-addr` logs IP only — and panics/fails with 500 without `into_make_service_with_connect_info`.**
   - Source: `morgan/index.js:485-490`, `axum-0.8.9/src/service_ext.rs:33,56`.
   - Fix: Always format `ci.0.ip()` (not `ci.0`), read via `req.extensions().get::<ConnectInfo<SocketAddr>>()` (never fail the request in unit tests where `ConnectInfo` isn't injected!), and serve with `.into_make_service_with_connect_info::<SocketAddr>()`.
4. **`http::Version` `Debug` ALREADY includes `"HTTP/"`.**
   - Source: `http-1.5.0/src/version.rs:62-74` (`Version::HTTP_11` formats as `"HTTP/1.1"`).
   - Impact: Writing `HTTP/{http_version:?}` produces `"HTTP/HTTP/1.1"`! Write `{http_version:?}` directly.
5. **`OriginalUri` is lost if an outer URI normalizer rewrites `req.uri()` before stashing it.**
   - Source: `axum-0.8.9/src/routing/path_router.rs:380-383`, `morgan/index.js:213` (`req.originalUrl || req.url`).
   - Fix: Stash `OriginalUri(req.uri().clone())` in `ExpressPathNormalizeLayer` **before** rewriting the path, and read `req.extensions().get::<OriginalUri>()` in the logger.
6. **Log timing: `morgan` logs on `onFinished` (body fully sent or client aborted), while `from_fn` / `TraceLayer::on_response` logs when headers are ready.**
   - Source: `morgan/index.js:141` (`onFinished(res, logRequest)`), `tower-http-0.7.1/src/trace/future.rs:68-71` (`on_response` runs before `ResponseBody` frames are polled).
   - Impact: For fast JSON responses (`cnc-blog-backend`), the difference is negligible (~microseconds). For slow/streaming responses or mid-stream client disconnects, `from_fn` logs status `200` before streaming ends, whereas `morgan` logs after body completion (or logs `"-"` if aborted before headers). For streaming-end or client-abort parity, `tower-http@0.7.1` provides `OnEos` (`tower-http-0.7.1/src/trace/body.rs:83-94`) and the `on-early-drop` feature (`tower-http-0.7.1/CHANGELOG.md:153-154`).
7. **Middleware scope: logging CORS preflight & `/images` static hits inflates logs compared to Node.js.**
   - Source: `src/server.js:22` (`cors`), `src/server.js:61` (`express.static`), `src/server.js:70` (`morgan`).
   - Fix: Attach the access-log layer **only** to `logged_router` (and optionally the `/images` 404 fallback), **inside** `CorsLayer` and **outside** `/images` `ServeDir` hits (see `axum-express.md` §3.2.2).
8. **`BODY` parse / `413` rejections in Axum vs Express `morgan`.**
   - In Express, `express.json()`/`express.urlencoded()` (`src/server.js:63-64`) run **before** `morgan` (`src/server.js:70`), so body-parser `400`/`413`/`415` errors bypass `morgan`. In Axum, `Json<T>`/`AppJson<T>` runs inside the handler (after middleware), so `400`/`413`/`415`/`422` rejections **will** be logged by Axum's access logger — strictly better operationally, but worth noting in log-diff parity tests.
9. **Local timezone vs UTC `+0000` in `:date[clf]`.**
   - Source: `morgan/index.js:371-383` uses `getUTC*()` and hardcodes `' +0000'`.
   - Fix: Always use `OffsetDateTime::now_utc()` (or `chrono::Utc::now()`), never local time.
10. **ANSI color escapes and `tracing-subscriber` prefix metadata.**
    - Source: `morgan/index.js:88,130` writes bare uncolored ASCII lines to `stdout`; `tracing_subscriber::fmt` enables ANSI colors, ISO timestamps, level, and target by default.
    - Fix: If log parsers expect exact Apache Combined format, configure a dedicated `http_access` subscriber layer with `.without_time().with_level(false).with_target(false).with_ansi(false)` writing to `std::io::stdout`.
11. **Dual-stack IPv4-mapped IPv6 (`::ffff:127.0.0.1`) vs IPv4 (`127.0.0.1`).**
    - Binding `0.0.0.0:3001` (`src/server.js:5`) yields IPv4 `IpAddr::V4` in both Node and Tokio; binding `[::]:3001` on Linux dual-stack sockets yields `::ffff:x.x.x.x` in both unless `.to_canonical()` is called. Match the bind family (`0.0.0.0`).
