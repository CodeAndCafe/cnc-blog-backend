# Migrating Multer 2.0.2 + `express.static` → `axum::extract::Multipart` + `tokio::fs` + `tower-http::services::ServeDir`

Primary-source migration research for `d:\NFCNCProjects\cnc-blog\cnc-blog-backend`, verified against the repository source files, installed `node_modules/` implementations, `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`, and official crate documentation (`docs.rs` / GitHub).

Target Rust toolchain verified locally: **`rustc 1.100.1`** (`cargo 1.100.1`), compatible with **Rust 2024** or **Rust 2021** edition.

---

## 1. Installed Node.js Stack & Exact Current Behavior

Verified from `cnc-blog-backend/node_modules/*/package.json`:

| npm Package | Exact Installed Version | Role in `cnc-blog-backend` |
|---|---|---|
| `multer` | `2.0.2` | Multipart form-data parsing & disk storage (`upload.single("file")`) |
| `busboy` | `1.6.0` | Underlying streaming multipart parser used by `multer@2.0.2` |
| `express` | `5.1.0` | HTTP routing, `req.protocol`, `req.get("host")`, `express.static` |
| `serve-static` | `2.2.0` | Underlying implementation of `express.static` |
| `send` | `1.2.0` | File streaming, MIME types, `ETag`, `Last-Modified`, `Range`, dotfiles |

### 1.1 Upload Route & Multer Disk Storage (`src/routes/upload.js`, `src/routes/index.js`)

- Mounted at **`POST /api/Upload/Images`** (`src/routes/index.js:15` → `app.use("/api/Upload", uploadRouter)`, `src/routes/upload.js:20` → `router.post("/Images", upload.single("file"), uploadController.image)`).
  - Note: `validateToken` is imported on `src/routes/upload.js:6` but is **not** passed to `router.post(...)` — the endpoint is currently public/unauthenticated.
  - Note: Express routing is case-insensitive by default (`node_modules/express/lib/application.js:75`).
- Storage configuration (`src/routes/upload.js:9-18`):
  ```js
  const storage = multer.diskStorage({
    destination: function (req, file, cb) {
      cb(null, path.join(__dirname, "../images")); // resolves to <repo>/src/images
    },
    filename: function (req, file, cb) {
      cb(null, Date.now() + "-" + file.originalname);
    },
  });
  const upload = multer({ storage: storage });
  ```
- Exact `multer@2.0.2` + `busboy@1.6.0` runtime behavior verified from `node_modules/multer/` and `node_modules/busboy/`:
  1. **Body & File Size Limits**: `upload.js:18` passes **no `limits` option**, so `busboy@1.6.0` applies its defaults (`node_modules/busboy/lib/types/multipart.js:251-265`):
     - `fileSize`: **`Infinity`** (unlimited!)
     - `files`: `Infinity`, `fields`: `Infinity`, `parts`: `Infinity`
     - `fieldSize` (non-file text fields): `1 MiB` (`1 * 1024 * 1024`)
     - Per-part header cap: `16 KiB` / `2000` header pairs (`multipart.js:21-22`).
  2. **Non-`multipart/*` Requests**: `node_modules/multer/lib/make-middleware.js:19` executes `if (!is(req, ['multipart'])) return next()`. Multer does **not** reject non-multipart requests; it leaves `req.file` as `undefined`, so `UploadController.image` returns **`400 { "status": 400, "message": "No file uploaded" }`**.
  3. **Missing File or Empty Filename**: If no `"file"` part is sent, or if a file part has an empty filename (`filename=""`), `make-middleware.js:116` drains the stream (`if (!filename) return fileStream.resume()`) and leaves `req.file` undefined → **`400 { "status": 400, "message": "No file uploaded" }`**.
  4. **Wrong Field Name or >1 File**: `upload.single("file")` sets `filesLeft["file"] = 1` (`node_modules/multer/index.js:30-44, 59-61`). Any file with `fieldname !== "file"` or a second file under `"file"` triggers `MulterError('LIMIT_UNEXPECTED_FILE', fieldname)` (`message: "Unexpected field"`, `multer-error.js:10`) → `next(err)` → `src/app/middleware/errorHandle.js:4,13-19`, which has no `err.statusCode` and returns **`500 { "title": "Not Found", "message": "Unexpected field", "stack": ... }`**.
  5. **Filename Sanitization (`preservePath: false`)**: `busboy@1.6.0` defaults `preservePath = false` (`node_modules/busboy/lib/index.js:24`). In `multipart.js:321-322`, `filename = basename(filename)` (`node_modules/busboy/lib/utils.js:479-491`), which strips everything up to the last `/` or `\` and turns `.` or `..` into `""` (which then causes Multer line 116 to ignore the file as empty!). Thus path traversal in `file.originalname` is blocked by `busboy`.
  6. **Filename Character Encoding (`latin1` vs `filename*`)**: `busboy@1.6.0` leaves `defParamCharset` undefined (`busboy/lib/index.js:23`, `multipart.js:236-239`) and `HeaderParser` decodes raw header bytes with `chunk.latin1Slice(...)` (`multipart.js:112`). RFC 5987 `filename*` takes precedence over `filename` (`multipart.js:316-319`) and decodes according to its declared charset (e.g. UTF-8), whereas bare non-ASCII UTF-8 bytes in `filename="..."` become latin1 mojibake in Node Multer 2.0.2.
  7. **Directory Creation & Disk Write**: Because `destination` in `upload.js:10` is a function (not a string), `DiskStorage` (`node_modules/multer/storage/disk.js:20-25`) does **not** call `mkdirp.sync` per request; instead `src/server.js:55-58` runs `fs.mkdirSync(path.join(__dirname, "images"), { recursive: true })` once at startup (and `Dockerfile:27` runs `mkdir -p src/images && chmod 755 src/images`). `DiskStorage._handleFile` (`storage/disk.js:37-49`) streams `file.stream.pipe(fs.createWriteStream(finalPath))` directly to disk without buffering the whole file in RAM.
  8. **Partial-Write Cleanup on Error**: If an error occurs (stream abort, unexpected 2nd file, etc.), `make-middleware.js:66-82` waits for pending writes and invokes `storage._removeFile` → `fs.unlink(path)` (`storage/disk.js:54-62`).

### 1.2 Upload Response & `BACKEND_URL` vs `Host`/Scheme Fallback (`src/app/controllers/UploadController.js`)

Exact logic (`src/app/controllers/UploadController.js:1-20`):
```js
if (!req.file) {
  return res.status(400).json({ status: 400, message: "No file uploaded" });
}
let baseUrl =
  process.env.BACKEND_URL ||
  `${req.protocol}://${req.get("host")}`;
baseUrl = baseUrl.trim().replace(/\/+$/, "");
const fileUrl = `${baseUrl}/images/${req.file.filename}`;
res.json({
  message: "Upload success",
  filePath: fileUrl,
});
```

Verified primary-source nuances:
- **Env precedence**: `process.env.BACKEND_URL` wins if truthy (an unset or empty `""` env var falls back to request headers; `.env.example:21` sets `BACKEND_URL=https://api.codeandcafe.com`). Note a whitespace-only `BACKEND_URL="   "` is truthy in JS, gets trimmed to `""`, and produces `"/images/<filename>"`!
- **Trailing slash normalization**: `.trim().replace(/\/+$/, "")` trims surrounding whitespace and strips **all** trailing `/` characters.
- **`req.protocol` (`node_modules/express/lib/request.js:285-303`)**:
  - Express initializes `trust proxy` to **`false`** (`node_modules/express/lib/application.js:99`), and `src/server.js` never enables `trust proxy`.
  - Therefore `trust(remoteAddress, 0)` returns `false`, so **`req.protocol` ignores `X-Forwarded-Proto`** and always returns `"http"` (since `src/server.js:87` listens on plain HTTP, `this.connection.encrypted` is falsy).
- **`req.get("host")` (`node_modules/express/lib/request.js:63-83`)**:
  - Reads `req.headers["host"]` directly (preserving port, e.g. `localhost:3001` or `api.codeandcafe.com`). Does **not** read `X-Forwarded-Host` (that would be `req.host` with `trust proxy` enabled).
- **No percent-encoding of `filename`**: `fileUrl` interpolates `req.file.filename` raw (`${baseUrl}/images/${req.file.filename}`).
- **Response status & JSON**: `200 OK` with `{ "message": "Upload success", "filePath": "<fileUrl>" }`.

### 1.3 Static Serving (`src/server.js:54-61`)

- Mounted at `app.use("/images", express.static(imagesDir))` before `express.json()` and API routes (`src/server.js:61`).
- Exact `serve-static@2.2.0` + `send@1.2.0` defaults (`node_modules/serve-static/index.js:47-125`, `node_modules/send/index.js:102-149, 580-768`):
  - **Methods**: `GET` and `HEAD` only; other methods fall through (`fallthrough: true`, `serve-static/index.js:50,72-75`).
  - **MIME `Content-Type`**: Derived from file extension via `mime-types` (`send/index.js:715-725`); unknown extensions fall back to `application/octet-stream`.
  - **Caching & Validators** (`send/index.js:736-768`):
    - `Accept-Ranges: bytes` (byte-range `206 Partial Content` supported)
    - `Cache-Control: public, max-age=0` (`maxAge: 0` default)
    - `Last-Modified: <stat.mtime.toUTCString()>` + `304 Not Modified` on `If-Modified-Since`
    - `ETag: W/"<size>-<mtime_ms>"` (weak ETag via `etag` package) + `304 Not Modified` on `If-None-Match`
  - **Dotfiles (`dotfiles: 'ignore'`)** (`send/index.js:114-116, 807-816`): Any path segment starting with `.` (length > 1, e.g. `/images/.env`) is treated as `404` and falls through.
  - **Directories (`redirect: true`, `index: ['index.html']`)**: `GET /images` redirects `301` → `/images/`; `GET /images/` tries `index.html` → `404` fallthrough.
  - **Path traversal**: Rejects `..` (`UP_PATH_REGEXP`), NUL bytes, and escapes above `root`.

---

## 2. Recommended Rust Crates, Exact Versions & Feature Flags

Verified against `crates.io` / `docs.rs` and compatible with `rustc 1.100.1` (Rust 2024 or 2021 edition):

```toml
[dependencies]
# Web framework + streaming multipart extractor (powered internally by `multer`)
# Source: https://docs.rs/axum/0.8.9/axum/
axum = { version = "0.8.9", features = ["multipart"] }

# Static file serving (ServeDir), body limit layer, and response header layer
# Source: https://docs.rs/tower-http/0.7.1/tower_http/
tower-http = { version = "0.7.1", features = ["fs", "limit", "set-header"] }

# Async runtime + async file I/O (tokio::fs, AsyncWriteExt, BufWriter)
tokio = { version = "1", features = ["rt-multi-thread", "macros", "fs", "io-util"] }

serde = { version = "1.0", features = ["derive"] }
serde_json = "1.0"
```

> **Version & feature notes**:
> - **`axum` 0.8.9 `multipart`**: Enables `axum::extract::Multipart`, `Field`, `MultipartError`, and `MultipartRejection`. Note that **`axum-extra::extract::Host` was removed in Axum 0.8** (`docs.rs/axum/0.8.9`), so extract `HeaderMap` + `Uri` directly instead.
> - **`tower-http` 0.7.1 `fs`**: Includes strong **`ETag`** support with RFC 9110 `If-Match`/`If-None-Match` and `304 Not Modified` carrying both `ETag` and `Last-Modified` (added in `tower-http` 0.7.0, PR #691, `github.com/tower-rs/tower-http/releases`), `Accept-Ranges: bytes`, `HEAD` support, `mime_guess`, and Windows/POSIX path-traversal hardening (`build_and_validate_path`).
> - **`tower-http` `limit` + `set-header`**: `RequestBodyLimitLayer` pairs with `DefaultBodyLimit::disable()` on upload routes, and `SetResponseHeaderLayer` optionally adds `Cache-Control: public, max-age=0` parity on `/images`.

---

## 3. Concrete Code Mapping & Patterns

### 3.1 Router Setup: `DefaultBodyLimit` + `ServeDir` Mounting

Matches `src/server.js:54-61`, `src/routes/index.js:15`, and `src/routes/upload.js:20`:

```rust
use axum::{
    extract::DefaultBodyLimit,
    http::{header, HeaderValue},
    routing::post,
    Router,
};
use std::path::PathBuf;
use tower_http::{
    limit::RequestBodyLimitLayer,
    services::ServeDir,
    set_header::SetResponseHeaderLayer,
};

#[derive(Clone)]
pub struct UploadState {
    pub images_dir: PathBuf,
    pub backend_url: Option<String>,
}

pub async fn build_upload_and_static_router(
    images_dir: PathBuf,
    backend_url: Option<String>,
) -> std::io::Result<Router> {
    // Parity with src/server.js:55-58
    tokio::fs::create_dir_all(&images_dir).await?;

    let state = UploadState {
        images_dir: images_dir.clone(),
        backend_url,
    };

    // Scope body-limit override ONLY to the upload route so JSON/form routes keep Axum's 2 MiB guard.
    // To mirror Multer 2.0's unlimited fileSize, omit RequestBodyLimitLayer; in production,
    // prefer an explicit cap (e.g. 25–100 MiB) to mitigate upload DoS.
    let upload_router = Router::new()
        .route("/Images", post(upload_image))
        .layer(DefaultBodyLimit::disable())
        .layer(RequestBodyLimitLayer::new(50 * 1024 * 1024)) // e.g. 50 MiB (or omit for exact Infinity parity)
        .with_state(state);

    // Parity with src/server.js:61: app.use("/images", express.static(imagesDir))
    // Add Cache-Control: public, max-age=0 to match send@1.2.0 default (send/index.js:746-755).
    let static_images = tower::ServiceBuilder::new()
        .layer(SetResponseHeaderLayer::if_not_present(
            header::CACHE_CONTROL,
            HeaderValue::from_static("public, max-age=0"),
        ))
        .service(ServeDir::new(&images_dir));

    let app = Router::new()
        .nest("/api/Upload", upload_router)
        // Note: In Axum 0.8, nest_service works for non-root prefixes like "/images"
        // (nesting at "/" panics; use fallback_service for root).
        .nest_service("/images", static_images);

    Ok(app)
}
```

### 3.2 Streaming `Multipart` Handler with `tokio::fs`, Sanitization, Cleanup & URL Resolution

Matches `src/routes/upload.js:9-20` + `src/app/controllers/UploadController.js:1-20`:

```rust
use axum::{
    extract::{
        multipart::{Multipart, MultipartRejection},
        State,
    },
    http::{header, HeaderMap, StatusCode, Uri},
    response::IntoResponse,
    Json,
};
use serde::Serialize;
use std::time::{SystemTime, UNIX_EPOCH};
use tokio::io::{AsyncWriteExt, BufWriter};

#[derive(Serialize)]
struct UploadSuccess {
    message: &'static str,
    #[serde(rename = "filePath")]
    file_path: String,
}

#[derive(Serialize)]
struct ErrorBody {
    status: u16,
    message: String,
}

/// Exact parity with busboy@1.6.0 `basename()` (`node_modules/busboy/lib/utils.js:479-491`):
/// strips anything before the last `/` or `\`, rejects `.` / `..`, and strips NUL bytes.
fn sanitize_basename(raw: &str) -> &str {
    let trimmed = raw
        .rsplit_once(|c| c == '/' || c == '\\')
        .map_or(raw, |(_, name)| name);
    if trimmed.is_empty() || trimmed == "." || trimmed == ".." || trimmed.contains('\0') {
        ""
    } else {
        trimmed
    }
}

/// Parity with UploadController.js:7-10:
///   process.env.BACKEND_URL || `${req.protocol}://${req.get("host")}`
///   .trim().replace(/\/+$/, "")
fn resolve_base_url(
    configured_backend_url: Option<&str>,
    headers: &HeaderMap,
    uri: &Uri,
    trust_proxy: bool,
) -> String {
    let raw = match configured_backend_url {
        Some(url) if !url.is_empty() => url.to_string(),
        _ => {
            // Express default has `trust proxy = false` (always "http" on plain HTTP socket).
            // Only honor X-Forwarded-Proto when explicitly running behind a trusted proxy.
            let scheme = if trust_proxy {
                headers
                    .get("x-forwarded-proto")
                    .and_then(|v| v.to_str().ok())
                    .and_then(|v| v.split(',').next())
                    .map(str::trim)
                    .filter(|s| !s.is_empty())
                    .unwrap_or("http")
            } else {
                uri.scheme_str().unwrap_or("http")
            };

            let host = headers
                .get(header::HOST)
                .and_then(|v| v.to_str().ok())
                .or_else(|| uri.authority().map(|a| a.as_str()))
                .unwrap_or("localhost:3001");

            format!("{scheme}://{host}")
        }
    };

    raw.trim().trim_end_matches('/').to_string()
}

/// Note: `Multipart` MUST be the LAST extractor parameter because it consumes the request body.
/// Wrapping in `Result<Multipart, MultipartRejection>` replicates Multer's behavior of returning
/// 400 JSON `{ status: 400, message: "No file uploaded" }` when Content-Type is not multipart.
async fn upload_image(
    State(state): State<UploadState>,
    headers: HeaderMap,
    uri: Uri,
    multipart: Result<Multipart, MultipartRejection>,
) -> impl IntoResponse {
    let mut multipart = match multipart {
        Ok(mp) => mp,
        Err(_) => {
            return (
                StatusCode::BAD_REQUEST,
                Json(serde_json::json!({
                    "status": 400,
                    "message": "No file uploaded",
                })),
            )
                .into_response();
        }
    };

    let mut saved_filename: Option<String> = None;
    let mut saved_path: Option<std::path::PathBuf> = None;

    while let Some(mut field) = match multipart.next_field().await {
        Ok(f) => f,
        Err(err) => {
            if let Some(p) = saved_path.take() {
                let _ = tokio::fs::remove_file(p).await;
            }
            return (
                err.status(), // 413 Payload Too Large or 400 Bad Request
                Json(ErrorBody {
                    status: err.status().as_u16(),
                    message: err.body_text(),
                }),
            )
                .into_response();
        }
    } {
        let Some(field_name) = field.name().map(str::to_owned) else {
            continue;
        };
        let Some(raw_file_name) = field.file_name().map(str::to_owned) else {
            // Non-file text field: drain & ignore (matching Multer single("file"))
            continue;
        };

        let original_name = sanitize_basename(&raw_file_name);
        if original_name.is_empty() {
            // Parity with multer/lib/make-middleware.js:116 (`if (!filename) return fileStream.resume()`)
            continue;
        }

        // Parity with upload.single("file") (`multer/index.js:39-43`):
        // reject unexpected field names or >1 file and unlink any already-written file.
        if field_name != "file" || saved_filename.is_some() {
            if let Some(p) = saved_path.take() {
                let _ = tokio::fs::remove_file(p).await;
            }
            return (
                StatusCode::INTERNAL_SERVER_ERROR, // or 400 if fixing Node's errorHandle.js 500 bug
                Json(serde_json::json!({
                    "title": "Not Found",
                    "message": "Unexpected field",
                })),
            )
                .into_response();
        }

        let now_ms = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .expect("system clock before UNIX_EPOCH")
            .as_millis();
        let filename = format!("{now_ms}-{original_name}");
        let dest_path = state.images_dir.join(&filename);

        let write_result: Result<(), std::io::Error> = async {
            let file = tokio::fs::File::create(&dest_path).await?;
            let mut writer = BufWriter::new(file);
            // Stream chunk-by-chunk (NEVER call `field.bytes().await` on unbounded uploads!)
            while let Some(chunk) = field
                .chunk()
                .await
                .map_err(|e| std::io::Error::new(std::io::ErrorKind::InvalidData, e))?
            {
                writer.write_all(&chunk).await?;
            }
            writer.flush().await?;
            Ok(())
        }
        .await;

        if let Err(err) = write_result {
            let _ = tokio::fs::remove_file(&dest_path).await;
            return (
                StatusCode::INTERNAL_SERVER_ERROR,
                Json(ErrorBody {
                    status: 500,
                    message: err.to_string(),
                }),
            )
                .into_response();
        }

        saved_filename = Some(filename);
        saved_path = Some(dest_path);
    }

    let Some(filename) = saved_filename else {
        return (
            StatusCode::BAD_REQUEST,
            Json(ErrorBody {
                status: 400,
                message: "No file uploaded".to_string(),
            }),
        )
            .into_response();
    };

    let base_url = resolve_base_url(state.backend_url.as_deref(), &headers, &uri, false);
    let file_url = format!("{base_url}/images/{filename}");

    (
        StatusCode::OK,
        Json(UploadSuccess {
            message: "Upload success",
            file_path: file_url,
        }),
    )
        .into_response()
}
```

### 3.3 Blocking Dotfiles Under `/images` (Optional Strict Parity with `express.static`)

Because `tower-http::services::ServeDir` serves dotfiles (e.g. `.env`, `.DS_Store`) by default whereas `express.static` (`send@1.2.0`, `dotfiles: 'ignore'`) hides them, wrap `ServeDir` with a tiny Tower/Axum middleware if `images/` could ever contain hidden files:

```rust
use axum::{extract::Request, http::StatusCode, middleware::Next, response::Response};

pub async fn reject_dotfiles(req: Request, next: Next) -> Response {
    let has_dotfile = req
        .uri()
        .path()
        .split('/')
        .any(|seg| seg.len() > 1 && seg.starts_with('.'));
    if has_dotfile {
        return StatusCode::NOT_FOUND.into_response();
    }
    next.run(req).await
}
```

---

## 4. Semantic Traps (Where Naive Rust Differs from Node.js / Multer / Express)

1. **Axum's Default 2 MiB `DefaultBodyLimit` Silently Breaks Image Uploads**:
   - Multer 2.0.2 (`src/routes/upload.js:18`) sets **no** `limits.fileSize` (`busboy` defaults to `Infinity`, `busboy/lib/types/multipart.js:254-256`).
   - Axum enforces a hard **2 MiB (`2 * 1024 * 1024`) default body limit** on `Multipart` (`docs.rs/axum/latest/axum/extract/struct.DefaultBodyLimit.html`). Any photo >2 MiB fails mid-stream with `MultipartError` (`413 Payload Too Large` / `length limit exceeded`).
   - **Fix**: Apply `.layer(DefaultBodyLimit::disable())` (plus an explicit `RequestBodyLimitLayer::new(...)` if capping uploads) **only** to the upload route, preserving the 2 MiB limit on JSON/form routes.
2. **CRITICAL Security Trap: `axum::extract::multipart::Field::file_name()` Does NOT Strip Paths**:
   - `busboy@1.6.0` defaults `preservePath: false` and runs `basename()` (`node_modules/busboy/lib/utils.js:479-491`), stripping `/` and `\` and rejecting `.` / `..`.
   - Axum's `field.file_name()` (backed by Rust `multer`) returns the **raw client-supplied `filename`** from `Content-Disposition`. Naive `images_dir.join(format!("{now_ms}-{file_name}"))` allows path traversal (e.g. `filename="/../../etc/cron.d/evil"` or `filename="..\\..\\outside.png"` on Windows — note `Path::join` on a prefixed string like `1700000000-../../evil` still traverses upward because `..` components are evaluated by the OS!). Always run `sanitize_basename` before joining.
3. **Buffering with `field.bytes().await` Causes OOM**:
   - `multer.diskStorage` streams directly from the HTTP socket into `fs.createWriteStream` (`node_modules/multer/storage/disk.js:40`) with constant memory usage.
   - Calling `field.bytes().await` loads the entire file into a contiguous `Bytes` buffer in RAM; combined with `DefaultBodyLimit::disable()`, a single large upload can OOM-kill the container. Always stream with `while let Some(chunk) = field.chunk().await?` into `BufWriter<tokio::fs::File>`.
4. **Non-`multipart/form-data` Requests Return Plain Text Instead of JSON 400**:
   - In Node, `multer` calls `next()` on non-multipart requests (`make-middleware.js:19`), so `UploadController.js:4-6` returns `400 { "status": 400, "message": "No file uploaded" }`.
   - In Axum, a bare `mut multipart: Multipart` parameter fails with `MultipartRejection` (`400 Bad Request`, `text/plain` body) before entering the handler. Accept `Result<Multipart, MultipartRejection>` to match the JSON 400 response.
5. **Partial-File Leaks on Mid-Stream Failure or Unexpected Extra Files**:
   - `multer@2.0.2` tracks `uploadedFiles` and automatically unlinks them on any abort (`make-middleware.js:66-82`, `storage/disk.js:54-62`).
   - In Rust, if `field.chunk().await` errors (client disconnect or `413` body limit exceeded mid-stream) or a second unexpected file arrives, an uncleaned file stays in `src/images/` forever unless you explicitly `tokio::fs::remove_file(&dest_path).await` in every error branch.
6. **Filename Encoding: UTF-8 vs Latin-1 & RFC 5987 `filename*`**:
   - Node `busboy@1.6.0` decodes `filename="..."` as **latin1** (causing mojibake for raw UTF-8 Vietnamese filenames like `ảnh.png`) while honoring RFC 5987 `filename*=UTF-8''...` (`busboy/lib/types/multipart.js:316-319`).
   - Rust `multer` treats `filename="..."` as UTF-8 natively (actually *better* for modern browsers sending UTF-8 in `filename`), but has limited/missing `filename*` RFC 5987 decoding (`github.com/rousan/multer-rs`). Verify client upload behavior (browser `FormData` sends `filename="..."` in UTF-8; `curl --form` may use `filename*` for non-ASCII).
7. **Concurrent Same-Millisecond Uploads Overwrite Each Other**:
   - Both Node (`Date.now() + "-" + file.originalname`, `src/routes/upload.js:14`) and Rust (`as_millis()`) collide if two requests upload the same `originalname` within the same millisecond (`fs.createWriteStream` / `File::create` truncates/overwrites!). Preserve `${ms}-${originalname}` for parity, and note `typescript.md:49-50` regarding clock pinning (`Date.now()`) during deterministic parity testing.
8. **`Host` / Scheme Extraction Changed in Axum 0.8 & `trust proxy` Default**:
   - `axum_extra::extract::Host` was **removed in Axum 0.8** (`docs.rs/axum/0.8.9`). Use `HeaderMap::get(HOST)` (and HTTP/2 `:authority` via `Uri::authority()`).
   - `src/server.js` leaves Express's `trust proxy = false` (`application.js:99`), so `req.protocol` is always `"http"` even behind a TLS-terminating proxy unless `BACKEND_URL` is configured (`.env.example:21`). Do **not** blindly trust `X-Forwarded-Proto` from untrusted internet clients; gate it behind explicit configuration.
   - `UploadController.js:8` checks truthiness (`process.env.BACKEND_URL || ...`), so an empty env var `BACKEND_URL=""` must fall back (treat `Some("")` the same as `None` in Rust!).
9. **Relative Working Directory Trap (`path.join(__dirname, "../images")` vs Relative `"src/images"`)**:
   - Node resolves `imagesDir` relative to `__dirname` (`src/server.js:55`, `src/routes/upload.js:11`) — independent of the process working directory (`cwd`).
   - Naive Rust `ServeDir::new("src/images")` resolves relative to `std::env::current_dir()`, which breaks if the binary is launched from `rust/` or `/usr/local/bin` in Docker! Make `IMAGES_DIR` configurable via env var with a well-defined default relative to deployment `WORKDIR /app` (`Dockerfile:8,27`).
10. **Route Case Sensitivity (`POST /api/Upload/Images` and `/images`)**:
    - Express matches `/api/Upload/Images`, `/api/upload/images`, and `/IMAGES/foo.png` case-insensitively by default (`express/lib/application.js:75`).
    - Axum routing (`matchit`) and `nest_service("/images", ...)` are strictly **case-sensitive**. Match the exact canonical casings (`/api/Upload/Images` and `/images`) and audit frontend callers for casing mismatches.
11. **`ServeDir` vs `express.static` Subtle Differences**:
    - **Dotfiles**: `express.static` hides dotfiles (`dotfiles: 'ignore'`, `send/index.js:114-116`); `tower-http::services::ServeDir` **serves dotfiles by default** (`github.com/tower-rs/tower-http` `build_and_validate_path`). Add `reject_dotfiles` middleware if parity is required.
    - **`Cache-Control`**: `express.static` always sends `Cache-Control: public, max-age=0` (`send/index.js:746-755`); `ServeDir` omits `Cache-Control` by default unless wrapped in `SetResponseHeaderLayer`.
    - **`ETag` strength**: `express.static` emits **weak** ETags (`W/"..."`), whereas `tower-http` 0.7.1 `ServeDir` emits **strong** ETags (`github.com/tower-rs/tower-http/releases` v0.7.0, PR #691). Both properly return `304 Not Modified` on `If-None-Match`.
    - **Directory trailing slash & `index.html`**: Both `ServeDir` (default `append_index_html_on_directories(true)`) and `express.static` redirect `/images` → `/images/` and return `404` when `index.html` is absent (note `ServeDir` redirects with `307 Temporary Redirect` vs `serve-static`'s `301 Moved Permanently`).
    - **Axum 0.8 `nest_service` panic on `"/"`**: `nest_service("/images", ...)` is valid in Axum 0.8, whereas `nest_service("/", ...)` panics (`docs.rs/axum/0.8.9`).
    - **MIME types**: `send@1.2.0` uses `mime-types` (adds `; charset=utf-8` on text types), whereas `ServeDir` uses `mime_guess` (no charset parameter by default); for image extensions (`.png`, `.jpg`, `.jpeg`, `.webp`, `.gif`, `.svg`) both return standard `image/*` MIME types (`image/svg+xml`, `image/png`, etc.).

---

## 5. Primary Sources Cited

- Repository sources: `src/routes/upload.js:1-22`, `src/app/controllers/UploadController.js:1-22`, `src/routes/index.js:1-19`, `src/server.js:54-65,85-90`, `src/app/middleware/errorHandle.js:1-38`, `.env.example:19-21`, `Dockerfile:8,26-28`.
- Installed `node_modules` sources: `multer@2.0.2` (`index.js:11-104`, `lib/make-middleware.js:17-192`, `lib/multer-error.js:1-24`, `storage/disk.js:17-66`), `busboy@1.6.0` (`lib/index.js:5-57`, `lib/types/multipart.js:21-22,112,236-265,305-338`, `lib/utils.js:479-491`), `express@5.1.0` (`lib/application.js:75,90-100`, `lib/request.js:63-83,285-303,406-419`), `serve-static@2.2.0` (`index.js:37-208`), `send@1.2.0` (`index.js:93-149,580-816`).
- Rust-anything TS/JS guide: `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`.
- Rust primary docs:
  - `axum` v0.8.9: https://docs.rs/axum/0.8.9/axum/ (`extract::Multipart`, `extract::multipart::Field`, `extract::multipart::MultipartError`, `extract::multipart::MultipartRejection`, `extract::DefaultBodyLimit`, `Router::nest_service`)
  - `tower-http` v0.7.1: https://docs.rs/tower-http/0.7.1/tower_http/services/fs/struct.ServeDir.html, `limit::RequestBodyLimitLayer`, `set_header::SetResponseHeaderLayer`, and https://github.com/tower-rs/tower-http/releases (v0.7.0 ETag PR #691; `build_and_validate_path`)
  - `multer-rs`: https://github.com/rousan/multer-rs (`Field::file_name`)
  - `tokio`: https://docs.rs/tokio/latest/tokio/fs/ (`File`, `create_dir_all`, `remove_file`) & `tokio::io::BufWriter`
