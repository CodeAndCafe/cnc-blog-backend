# Express 5.1 + CORS + Static Files + Error Handling → Axum 0.8 + `tower-http`

Primary-source migration research for replacing `express@5.1.0` (`router@2.2.0`, `path-to-regexp@8.2.0`, `body-parser@2.2.0`, `serve-static@2.2.0`, `finalhandler@2.1.0`) and `cors@2.8.6` in `cnc-blog-backend` with Rust `axum@0.8.9` + `tower-http@0.7.1` + `tower@0.5.3` + `http@1.6.0` (compatible with `rustc 1.100.1`, Rust 2024 or 2021 edition).

---

## 1. Exact Current Node.js Behavior in `cnc-blog-backend`

### 1.1 Installed Package Versions & Defaults

Verified from `cnc-blog-backend/package.json` and installed `cnc-blog-backend/node_modules/*/package.json`:

| npm package | `package.json` range | Installed version | Primary source |
| --- | --- | --- | --- |
| `express` | `^5.1.0` | `5.1.0` | `node_modules/express/lib/application.js`, `response.js`, `request.js` |
| `router` | transitive | `2.2.0` | `node_modules/router/index.js`, `lib/layer.js`, `lib/route.js` |
| `path-to-regexp` | transitive | `8.2.0` | `node_modules/path-to-regexp/dist/index.js` |
| `cors` | `^2.8.5` | `2.8.6` | `node_modules/cors/lib/index.js` |
| `body-parser` | transitive | `2.2.0` | `node_modules/body-parser/lib/types/{json,urlencoded}.js`, `lib/read.js`, `lib/utils.js` |
| `serve-static` | transitive | `2.2.0` | `node_modules/serve-static/index.js` |
| `finalhandler` | transitive | `2.1.0` | `node_modules/finalhandler/index.js` |

Express defaults active in `src/server.js:12` (none are overridden via `app.set()` / `app.enable()` / `app.disable()`):
- `case sensitive routing`: **`false`** (`node_modules/express/lib/application.js:75`).
- `strict routing` (trailing-slash sensitivity): **`false`** (`node_modules/express/lib/application.js:76`).
- `trust proxy`: **`false`** (`node_modules/express/lib/application.js:99`).
- `x-powered-by`: **`true`** (`X-Powered-By: Express`, `node_modules/express/lib/application.js:94,160-162`).
- `etag`: **`'weak'`** (`W/"..."` + conditional `304` on `res.send`/`res.json`, `node_modules/express/lib/application.js:95`, `response.js:166-197`).
- `query parser`: **`'simple'`** (`node:querystring`, `node_modules/express/lib/application.js:97`).
- `env`: `process.env.NODE_ENV || 'development'` (`node_modules/express/lib/application.js:91,96`).
- Bind address: `hostName = process.env.HOST_NAME || "0.0.0.0"`, `port = process.env.PORT || 3001` (`src/server.js:4-5,87`).

### 1.2 Exact Middleware Pipeline Order (`src/server.js`)

| # | `src/server.js` line | Middleware / Mount | Short-circuits? |
| --- | --- | --- | --- |
| 1 | `22-27` | `cors({ origin: process.env.CORS_ORIGIN \|\| "http://localhost:3000", credentials: true })` | **Yes on `OPTIONS`** (`204 No Content`, `Content-Length: 0`, `node_modules/cors/lib/index.js:163-181`) — **never reaches `morgan` or routes**. |
| 2 | `30` | `cookieParser()` | No. |
| 3 | `33-44` | `session({ secret, resave: false, saveUninitialized: false, cookie: { secure: NODE_ENV === "production", httpOnly: true, maxAge: 86400000 } })` | No (defers session save to response end). |
| 4 | `47-48` | `passport.initialize()`, `passport.session()` | No. |
| 5 | `61` | `app.use("/images", express.static(imagesDir))` (`imagesDir = path.join(__dirname, "images")`, `src/server.js:55`) | **Yes on static file hit & `301` directory redirect** (`node_modules/serve-static/index.js:95-124,181-207`) — **never logged by `morgan`**. **Falls through (`next()`)** on `404` or non-`GET`/`HEAD` (`fallthrough: true`, `serve-static/index.js:50,72-75,114-121`) — so `/images` misses **are** logged by `morgan` and reach `finalhandler`. |
| 6 | `63` | `express.urlencoded({ extended: true })` | Calls `next(err)` on `400`/`413`/`415` — **skips `methodOverride` and `morgan`**, jumps to `errorHandle`. |
| 7 | `64` | `express.json()` | Same as above (skips if body already parsed or non-JSON `Content-Type`). |
| 8 | `67` | `methodOverride("_method")` | No; rewrites `req.method` for `POST` with `?_method=...` (see `method-override.md`). |
| 9 | `70` | `morgan("combined")` | No; registers `onHeaders`/`onFinished` hooks to log to `stdout` (see `morgan.md`). |
| 10 | `73-75` | `app.get("/health", ...)` | Responds `200` `{ status: "ok", uptime }`. Also handles `HEAD` (`Dockerfile:34` runs `wget --spider`). |
| 11 | `79` | `app.use("/auth", authRoutes)` | Matches `/auth/*` (`src/routes/auth.js`). |
| 12 | `82` | `route(app)` | Mounts 7 routers under `/api/*` (`src/routes/index.js:9-17`). |
| 13 | `85` | `app.use(errorHandle)` | 4-arg error handler (`src/app/middleware/errorHandle.js`). |
| 14 | implicit | `finalhandler` | 404 HTML `Cannot <METHOD> <PATH>` (`node_modules/finalhandler/index.js:106-108,244-280`). |

### 1.3 Complete Route Inventory & Active Frontend Callers

All routes defined across `src/server.js`, `src/routes/index.js`, and `src/routes/*.js`:

| Mount (`src/server.js` / `src/routes/index.js`) | Sub-route & Method | Source | Handler / Auth | Actual Frontend Path (`cnc-blog-frontend`) |
| --- | --- | --- | --- | --- |
| `/images` | `GET`/`HEAD` static files | `src/server.js:61` | `express.static(src/images)` | Returned URL `${baseUrl}/images/${Date.now()}-${originalname}` (`src/routes/upload.js:14`, `UploadController.js:11`) |
| `/health` | `GET` (and auto `HEAD`) | `src/server.js:73` | inline (`Dockerfile:34` `wget --spider`) | Healthcheck |
| `/auth` | `GET /authentik` | `src/routes/auth.js:19-25` | `checkAuthentikConfigured` + passport | `${API_URL}/auth/authentik` (`cnc-blog-frontend/src/app/(auth)/login/page.tsx:169`) |
| `/auth` | `GET /authentik/callback` | `src/routes/auth.js:32-45` | `checkAuthentikConfigured` + passport | OIDC callback |
| `/auth` | `GET /sso-callback` | `src/routes/auth.js:52-58` | inline | OIDC frontend callback |
| `/auth` | `GET /logout` | `src/routes/auth.js:65-73` | inline (`req.logout`) | — |
| `/api/Posts` | `GET /`, `POST /`, `GET /:slug` | `src/routes/index.js:10`, `posts.js:6-8` | `POST` uses `validateToken` | **`/api/posts`**, **`/api/posts/${slug}`** (`cnc-blog-frontend/src/constants/api-config.ts:5`, `requests/posts.ts:16`) |
| `/api/Me` | `GET /stored/blogs`, `GET /trash/blogs` | `src/routes/index.js:11`, `me.js:5-6` | public | — |
| `/api/About` | **`router.use('/', ...)` (ALL methods & ALL subpaths!)** | `src/routes/index.js:12`, `about.js:7` | `AboutController.index` | — |
| `/api/Blogs` | `GET /`, `POST /`, `GET /:id`, `PUT /:id`, `PATCH /:id/restore`, `DELETE /:id`, `DELETE /:id/force`, ~~`GET /:slug`~~ (**shadowed/dead!**) | `src/routes/index.js:13`, `blogs.js:8-15` | all except `GET /` use `validateToken` | — |
| `/api/Users` | `POST /`, `POST /Login`, `GET /Profile` | `src/routes/index.js:14`, `users.js:6-8` | `Profile` uses `validateToken` | **`/api/users`**, **`/api/users/login`** (`api-config.ts:2,6`) |
| `/api/Upload` | `POST /Images` | `src/routes/index.js:15`, `upload.js:20` | `multer.single("file")` (unauthenticated; `validateToken` imported but unused) | **`/api/upload/images`** (`api-config.ts:7`) |
| `/api/Categories` | `GET /:slug` | `src/routes/index.js:16`, `category.js:7` | public | **`/api/categories/${category}`** (`api-config.ts:8`, `requests/common/categories.ts:6`) |

**Proof that case-insensitive routing is mandatory:** Every single API constant in `cnc-blog-frontend/src/constants/api-config.ts:2-8` uses all-lowercase (`/api/users/login`, `/api/posts`, `/api/users`, `/api/upload/images`, `/api/categories`), while `cnc-blog-backend/src/routes/index.js:10-16`, `users.js:7-8`, and `upload.js:20` register PascalCase (`/api/Users/Login`, `/api/Posts`, `/api/Upload/Images`, `/api/Categories`). Case-sensitive Axum routing would return `404` for every frontend request.

### 1.4 Exact Express 5 Routing Mechanics (`router@2.2.0` + `path-to-regexp@8.2.0`)

1. **Case-insensitive static literals, case-preserved parameters:**
   - `Layer` compiles each path with `pathRegexp.match(loosen(_path), { sensitive: false, end: opts.end, trailing: true, decode: decodeParam })` (`node_modules/router/lib/layer.js:86-91`).
   - `path-to-regexp@8.2.0` constructs `new RegExp(pattern, "i")` (`node_modules/path-to-regexp/dist/index.js:292,305`) — JS `/i` **without** the `u` flag (so only standard JS non-Unicode case folding applies; see `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md:37-38`).
   - On `app.use("/api/Posts", postsRouter)`, `trimPrefix` (`node_modules/router/index.js:304-335`) strips only the matched prefix slice (`match.path`) from `req.url`, leaving the remainder (`/:slug`, `/:id`, or `/<filename>`) in its **exact original case**.
   - On `app.use("/images", express.static(imagesDir))`, `/IMAGES/1710000000000-MyPhoto.PNG` strips `/IMAGES` case-insensitively and passes `/1710000000000-MyPhoto.PNG` untouched to `send` (`node_modules/serve-static/index.js:87,95`). Because `Dockerfile:6` runs `node:20-alpine` (Linux case-sensitive FS), preserving filename case is essential.
2. **Trailing-slash insensitivity (single trailing slash only):**
   - `loosen(_path)` strips trailing slashes from the registered pattern (`node_modules/router/lib/layer.js:239-247`), and `path-to-regexp` appends `(?:\/$)?` when `trailing: true` (`node_modules/path-to-regexp/dist/index.js:302-303`).
   - Therefore `/api/Posts` and `/api/Posts/` both match `router.get("/")`, and `/api/Posts/my-slug` and `/api/Posts/my-slug/` both match `router.get("/:slug")` with `req.params.slug === "my-slug"`.
   - **Double trailing slashes** (`/api/Posts//` or `/api/Posts/my-slug//`) do **not** match (`404`), except under `router.use('/', ...)` (`/api/About//` still matches because `end: false`).
3. **Method mismatch returns `404`, not `405`:**
   - `router/index.js:269` skips routes whose `_handlesMethod(method)` is false (`match = false`), so `DELETE /health` falls through to `finalhandler` and returns **`404 Not Found`** (`Cannot DELETE /health`), not `405 Method Not Allowed`.
4. **Automatic `HEAD` on `GET`:**
   - `router/lib/route.js:64-66,111-113` dispatches `HEAD` to `GET` handlers if no explicit `HEAD` handler exists, and `express/lib/response.js:214-216` omits the body.

### 1.5 Exact `cors@2.8.6` Behavior (`src/server.js:22-27`)

From `node_modules/cors/lib/index.js`:
- `options.origin` is always a non-empty string (`process.env.CORS_ORIGIN || "http://localhost:3000"`).
- `configureOrigin` (`lib/index.js:47-56`): For a fixed string origin (not `'*'`), **unconditionally** emits `Access-Control-Allow-Origin: <origin>` AND `Vary: Origin` on **every** response — even when the request has no `Origin` header or a different `Origin` header.
- `configureCredentials` (`lib/index.js:84-92`): Since `credentials === true`, **unconditionally** emits `Access-Control-Allow-Credentials: true` on all responses.
- `configureMethods` (`lib/index.js:8-13,73-82`): Preflight emits default `Access-Control-Allow-Methods: GET,HEAD,PUT,PATCH,POST,DELETE`.
- `configureAllowedHeaders` (`lib/index.js:94-115`): Since `allowedHeaders` is omitted, **reflects** `req.headers['access-control-request-headers']` into `Access-Control-Allow-Headers` (if present and non-empty) and appends `Vary: Access-Control-Request-Headers`.
- Preflight handling (`lib/index.js:163-181`): Intercepts **every** `OPTIONS` request (regardless of whether `Origin` or `Access-Control-Request-Method` is present), responds **`204 No Content`** with `Content-Length: 0`, and ends the response (`preflightContinue: false`).

### 1.6 Exact `body-parser@2.2.0` Behavior (`src/server.js:63-64`)

From `node_modules/body-parser/lib/utils.js`, `lib/read.js`, `lib/types/json.js`, `lib/types/urlencoded.js`, and `node_modules/raw-body/index.js`:
- **Default body limit:** `bytes.parse('100kb')` = **`102,400` bytes** (`100 * 1024`, NOT `100,000` bytes; `body-parser/lib/utils.js:63`). Enforced on **decompressed** bytes (`raw-body/index.js:162,259`).
- **Decompression (`inflate: true` default):** Transparently decompresses `Content-Encoding: gzip | deflate | br`; any other non-`identity` encoding throws `415` (`body-parser/lib/read.js:146-193`).
- **Empty / unparsed body (Express 5 breaking change):** `req.body` starts as `undefined` (`json.js:94`, `urlencoded.js:62`; [Express 5 migration guide](https://expressjs.com/en/guide/migrating-5.html)). Empty body with matching `Content-Type` and `Content-Length: 0` (or `Transfer-Encoding`) parses to `{}` (`json.js:60-64`, `urlencoded.js:49-51`).
- **`express.json()` specifics:** Matches `application/json` (and `+json` via `type-is`); `strict: true` rejects top-level primitives (`"str"`, `123`, `true`, `null`) with `400` (`json.js:57,66-73`); accepts only `utf-*` charsets (`415` otherwise, `json.js:114-122`).
- **`express.urlencoded({ extended: true })` specifics:** Uses `qs@6.14.0` with `parameterLimit: 1000` (`413` if exceeded), `depth: 32` (`strictDepth: true`, `400` if exceeded), `arrayLimit: Math.max(100, paramCount)`, charsets `utf-8` or `iso-8859-1` (`urlencoded.js:40,82-90,108-163`).
- **Does NOT limit `multipart/form-data`:** Both middlewares call `shouldParse(req)` -> `false` and `next()`, leaving `POST /api/Upload/Images` (`multer@2.0.2`, `src/routes/upload.js:18-20`) completely uncapped by the 100 KiB limit.

### 1.7 Exact `errorHandle.js` Behavior (`src/app/middleware/errorHandle.js` & `src/constant/error.js`)

Reading `src/app/middleware/errorHandle.js:3-37` and `src/constant/error.js:1-7` reveals **four severe bugs** in the live Node.js backend:

```js
// src/app/middleware/errorHandle.js:3-37
const errorHandle = (err, req, res, next) => {
    const statusCode = err.statusCode || 500;
    switch (statusCode) {
        case ERROR_STATUS.NOT_FOUND:       // 404 -> sends title: 'Validateion Failed' (typo + swapped!)
        case ERROR_STATUS.INTERNAL_SERVER: // 500 -> sends title: 'Not Found' (swapped!)
        case ERROR_STATUS.UNAUTHORIZED:    // 401 -> sends title: 'Unauthorized'
        case ERROR_STATUS.FORBIDDEN:       // 403 -> sends title: 'Forbidden'
        default:
            break; // BUG: neither sends a response nor calls next() -> HANGS FOREVER!
    }
}
```

1. **Request hang on `400`, `413`, `415`:** `body-parser` + `http-errors` (`node_modules/http-errors/index.js:58-60,95`) sets `err.status = err.statusCode = 400` (malformed JSON / strict violation / depth exceeded), `413` (body > `102,400` bytes / > 1000 form params), or `415` (unsupported charset / `Content-Encoding`). `ERROR_STATUS.VALIDATE_ERROR` (`400`) is defined in `src/constant/error.js:2` but missing from the `switch`, so `400`, `413`, and `415` all hit `default: break;` and **hang the HTTP connection** until Node's `requestTimeout` (300 s).
2. **`err.status` vs `err.statusCode` mismatch:** `router/lib/layer.js:229` sets `err.status = 400` (without `err.statusCode`) on malformed percent-encoding in `:slug`/`:id`. Because `errorHandle.js:4` only checks `err.statusCode || 500`, it becomes `500` `{ title: "Not Found", ... }`.
3. **Swapped/misspelled titles + production stack-trace leak:** `404` emits `title: "Validateion Failed"`, `500` emits `title: "Not Found"`, and all 4 handled branches unconditionally emit `stack: err.stack` even when `NODE_ENV === "production"`.
4. **Express 5 async rejection forwarding on `req.body` destructuring:** In `BlogController.create` (`BlogController.js:33`) and `PostsController.Create` (`PostsController.js:52`), `const { ... } = req.body` executes outside `try/catch`. When `req.body` is `undefined` (missing/wrong `Content-Type`), the rejected Promise is caught by `router/lib/layer.js:155-162` and routed to `errorHandle.js`, returning `500` `{ title: "Not Found", message: "Cannot destructure ...", stack }`.
5. **Contrast with controller-level responses:** Controllers explicitly return `{ status: 400|401|403|404, message: "..." }` (`BlogController.js:22-25,35-37,57-66`, `PostsController.js:43,54-56`, `UserController.js:29-37,69-82,103-105`, `validateTokenHandler.js:11-23`), while `src/routes/auth.js:7-9,55,69` returns `{ error: "..." }`.

---

## 2. Recommended Rust Crates, Versions & Feature Flags

Verified via `cargo info` against crates.io index and `rustc 1.100.1` (Rust 2024 or 2021 edition):

```toml
[dependencies]
axum = { version = "0.8.9", features = ["multipart"] }
# Default features already include: form, http1, json, matched-path, original-uri, query, tokio, tower-log, tracing
# MSRV: 1.80 | Docs: https://docs.rs/axum/0.8.9

tower = { version = "0.5.3", features = ["util"] }
# MSRV: 1.64 | Docs: https://docs.rs/tower/0.5.3

tower-http = { version = "0.7.1", features = [
    "cors",
    "fs",
    "trace",
    "decompression-gzip",
    "decompression-deflate",
    "decompression-br",
] }
# MSRV: 1.65 | Uses http 1.x, http-body 1.0, tower 0.5 (fully compatible with axum 0.8.9)
# Docs: https://docs.rs/tower-http/0.7.1
# Note: 0.7.0+ adds ServeDir ETag/If-None-Match/304, redirect_path_prefix(),
# trailing-slash 404 for files, and on_eos fix for exact Content-Length.

http = "1.6.0"
# Docs: https://docs.rs/http/1.6.0

tokio = { version = "1", features = ["rt-multi-thread", "macros", "net", "fs", "signal"] }
serde = { version = "1", features = ["derive"] }
serde_json = "1"
serde_qs = { version = "1.1.3", features = ["axum"] } # Only needed if supporting extended: true nested urlencoded forms
# MSRV: 1.85 | Docs: https://docs.rs/serde_qs/1.1.3
```

---

## 3. Architectural Analysis: Case- & Trailing-Slash-Insensitive Routing in Axum

### 3.1 Comparing the Three Strategies

| Strategy | Preserves `/images/<File.PNG>`? | Preserves `:slug`/`:id` case? | Matches `/API/Users/LOGIN/`? | Matches `path-to-regexp` single `/`? | Verdict |
| --- | --- | --- | --- | --- | --- |
| **A. Blanket lowercasing + `NormalizePathLayer::trim_trailing_slash()`** | **NO** — breaks Linux FS lookups (`1710-MyImg.PNG` -> `404`) & causes **`/images` 307 redirect loop**! | **NO** — corrupts `:slug` / `:id` | Yes | **NO** — `trim_matches('/')` strips `////` (`tower-http-0.7.1/src/normalize_path.rs:151`) | **Reject** |
| **B. Route-aware pre-routing Tower layer + canonical lowercase routes** | **YES** — stops after lowercasing segment 0 (`images`), never trims `/images` trailing `/` | **YES** — leaves `:slug`/`:id` segment untouched, only ASCII-lowercases static segments (incl. segment 3 `restore`/`force` under `/api/blogs/{id}/...`) | **YES** (any ASCII casing + optional single trailing `/`) | **YES** — strips at most one trailing `/` | **Recommended** |
| **C. Dual route registration** (`/api/Posts` + `/api/posts`, etc.) | **YES** | **YES** | **NO** — fails on `/API/posts` or `/api/Users/login`, and doubles/quadruples routes for trailing `/` | Only if every route is registered twice (`foo` & `foo/`) | Fallback only if arbitrary casing is non-goal |

### 3.2 Concrete Code Mapping

#### 3.2.1 Pre-Routing Route-Aware URI Normalizer (Wraps `Router` Externally!)

Per Axum docs ([Rewriting request URI in middleware](https://docs.rs/axum/0.8.9/axum/middleware/index.html#rewriting-request-uri-in-middleware)), `Router::layer` executes **after** routing. URI normalization **must** wrap the `Router` via `tower::Layer::layer(router)`, and **must** stash `OriginalUri` into `req.extensions_mut()` **before** rewriting so `axum-0.8.9/src/routing/path_router.rs:380-383` preserves the raw client URI for access logging.

```rust
use axum::extract::OriginalUri;
use http::{uri::PathAndQuery, Request, Uri};
use std::task::{Context, Poll};
use tower::{Layer, Service};

#[derive(Clone, Copy, Default)]
pub struct ExpressPathNormalizeLayer;

impl<S> Layer<S> for ExpressPathNormalizeLayer {
    type Service = ExpressPathNormalize<S>;
    fn layer(&self, inner: S) -> Self::Service {
        ExpressPathNormalize { inner }
    }
}

#[derive(Clone)]
pub struct ExpressPathNormalize<S> {
    inner: S,
}

impl<S, ReqBody> Service<Request<ReqBody>> for ExpressPathNormalize<S>
where
    S: Service<Request<ReqBody>>,
{
    type Response = S::Response;
    type Error = S::Error;
    type Future = S::Future;

    fn poll_ready(&mut self, cx: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        self.inner.poll_ready(cx)
    }

    fn call(&mut self, mut req: Request<ReqBody>) -> Self::Future {
        // Save true client URI before mutation so axum::routing::path_router preserves it
        // (axum-0.8.9/src/routing/path_router.rs:380-383 checks `get::<OriginalUri>().is_none()`).
        if req.extensions().get::<OriginalUri>().is_none() {
            let orig = req.uri().clone();
            req.extensions_mut().insert(OriginalUri(orig));
        }

        if let Some(new_uri) = normalize_express_uri(req.uri()) {
            *req.uri_mut() = new_uri;
        }
        self.inner.call(req)
    }
}

/// ASCII-lowercases ONLY static route segments known to `cnc-blog-backend`,
/// preserving `/images/*` filenames and `:slug` / `:id` parameter values verbatim,
/// and trims at most ONE trailing slash (matching path-to-regexp@8.2.0 `(?:\/$)?`)
/// except on `/` and `/images*`.
fn normalize_express_uri(uri: &Uri) -> Option<Uri> {
    let path = uri.path();
    if path == "/" || !path.starts_with('/') {
        return None;
    }

    // Split leading '/' + segments (preserving empty trailing segment if trailing '/')
    let raw_segs: Vec<&str> = path[1..].split('/').collect();
    let seg0_lower = raw_segs[0].to_ascii_lowercase();

    // 1. `/images` mount: ONLY lowercase segment 0 (`images`); NEVER touch filename segments
    //    or trailing slash (avoids Linux case-sensitive FS 404s and ServeDir 307 redirect loops).
    if seg0_lower == "images" {
        if raw_segs[0] == "images" {
            return None;
        }
        let rest = &path[1 + raw_segs[0].len()..];
        let new_path = format!("/images{rest}");
        return rebuild_uri(uri, &new_path);
    }

    // 2. Trim AT MOST ONE trailing slash (e.g. `/api/Posts/` -> `/api/Posts`,
    //    while `/api/Posts//` stays `/api/Posts//` -> 404, matching Express 5).
    //    Exception: `/api/About/...` uses `router.use('/', ...)`, handled cleanly either way.
    let mut segs: Vec<String> = raw_segs.iter().map(|s| (*s).to_owned()).collect();
    if segs.len() > 1 && segs.last().is_some_and(|s| s.is_empty()) {
        segs.pop();
    }

    // 3. Selective ASCII-only lowercasing (matches JS RegExp `/i` without `/u` flag).
    match seg0_lower.as_str() {
        "health" if segs.len() == 1 => {
            segs[0] = "health".into();
        }
        "auth" => {
            // /auth/authentik, /auth/authentik/callback, /auth/sso-callback, /auth/logout
            for s in &mut segs {
                s.make_ascii_lowercase();
            }
        }
        "api" if segs.len() >= 2 => {
            segs[0] = "api".into();
            segs[1].make_ascii_lowercase();
            match segs[1].as_str() {
                // Static sub-trees: lowercase all segments
                "users" | "upload" | "me" => {
                    for s in &mut segs[2..] {
                        s.make_ascii_lowercase();
                    }
                }
                // /api/blogs/{id}/restore and /api/blogs/{id}/force:
                // preserve segs[2] (`:id`), lowercase static suffix segs[3]
                "blogs" => {
                    if segs.len() >= 4 {
                        segs[3].make_ascii_lowercase();
                    }
                }
                // /api/posts/{slug}, /api/categories/{slug}, /api/about/*:
                // leave segs[2..] untouched!
                "posts" | "categories" | "about" => {}
                _ => {}
            }
        }
        _ => {}
    }

    let new_path = format!("/{}", segs.join("/"));
    if new_path == path {
        return None;
    }
    rebuild_uri(uri, &new_path)
}

fn rebuild_uri(uri: &Uri, new_path: &str) -> Option<Uri> {
    let mut parts = uri.clone().into_parts();
    let pq = match parts.path_and_query.as_ref().and_then(|p| p.query()) {
        Some(q) => format!("{new_path}?{q}"),
        None => new_path.to_owned(),
    };
    parts.path_and_query = Some(pq.parse::<PathAndQuery>().ok()?);
    Uri::from_parts(parts).ok()
}
```

#### 3.2.2 Middleware Ordering, CORS, `/images` Before Logging, 100 KiB Limit & Route Registration

In Tower/Axum, **`ServiceBuilder` executes layers top-to-bottom on requests** (outermost first), whereas **chained `Router::layer(A).layer(B)` executes `B` before `A`** (`B` wraps `A`), and **`Router::layer` runs AFTER routing** (docs.rs: [`axum::middleware#ordering`](https://docs.rs/axum/0.8.9/axum/middleware/index.html#ordering)).

```rust
use axum::{
    extract::DefaultBodyLimit,
    routing::{any, delete, get, patch, post, put},
    Router, ServiceExt,
};
use http::{header, HeaderValue, Method};
use std::net::SocketAddr;
use tower::{Layer, ServiceBuilder};
use tower_http::{
    cors::{AllowHeaders, AllowOrigin, CorsLayer},
    decompression::RequestDecompressionLayer,
    services::ServeDir,
};

const EXPRESS_BODY_LIMIT: usize = 100 * 1024; // 102_400 bytes (bytes.parse('100kb'))

pub fn build_app(
    state: AppState,
    cors_origin: &str,
    images_dir: &std::path::Path,
) -> impl tower::Service<
    http::Request<axum::body::Body>,
    Response = axum::response::Response,
    Error = std::convert::Infallible,
    Future = impl std::future::Future<
        Output = Result<axum::response::Response, std::convert::Infallible>,
    > + Send,
> + Clone {
    // 1. CORS matching `cors({ origin: CORS_ORIGIN || "http://localhost:3000", credentials: true })`
    let origin = cors_origin
        .parse::<HeaderValue>()
        .expect("CORS_ORIGIN must be a valid HTTP header value");

    let cors = CorsLayer::new()
        .allow_origin(AllowOrigin::exact(origin))
        .allow_credentials(true)
        // Explicit list avoids tower-http panic with `allow_credentials(true)` + `Any`
        // (tower-http-0.7.1/src/cors/mod.rs:820-846) and matches cors@2.8.6 default methods.
        .allow_methods([
            Method::GET,
            Method::HEAD,
            Method::PUT,
            Method::PATCH,
            Method::POST,
            Method::DELETE,
        ])
        // Mirrors Access-Control-Request-Headers (matches cors@2.8.6 default without panicking).
        .allow_headers(AllowHeaders::mirror_request())
        // Restore Vary: Origin (tower-http 0.7 omits Origin from Vary for AllowOrigin::exact).
        .vary([header::ORIGIN, header::ACCESS_CONTROL_REQUEST_HEADERS]);

    // 2. Upload route: MUST NOT inherit 100 KiB limit (multer has no 100 KiB cap).
    let upload_routes = Router::new()
        .route("/api/upload/images", post(upload_image))
        .layer(DefaultBodyLimit::disable()); // or DefaultBodyLimit::max(10 * 1024 * 1024)

    // 3. JSON / form API routes: 100 KiB cap + gzip/deflate/br decompression (inflate: true).
    //    NOTE: Axum 0.8 uses `{param}` syntax (matchit 0.8), NOT `:param`!
    let json_api_routes = Router::new()
        .route("/health", get(health)) // auto-handles HEAD for Dockerfile wget --spider
        .route("/auth/authentik", get(auth_authentik))
        .route("/auth/authentik/callback", get(auth_authentik_callback))
        .route("/auth/sso-callback", get(auth_sso_callback))
        .route("/auth/logout", get(auth_logout))
        .route("/api/posts", get(posts_list).post(posts_create))
        .route("/api/posts/{slug}", get(posts_detail))
        .route("/api/me/stored/blogs", get(me_stored_blogs))
        .route("/api/me/trash/blogs", get(me_trash_blogs))
        // `router.use('/', aboutController.index)` matches ALL methods & ALL subpaths:
        .route("/api/about", any(about_index))
        .route("/api/about/{*rest}", any(about_index))
        .route("/api/blogs", get(blogs_list).post(blogs_create))
        // Note: `blogs.js:15` (`GET /:slug`) is shadowed by `blogs.js:10` (`GET /:id`) in Node.js;
        // registering both in Axum panics at startup.
        .route(
            "/api/blogs/{id}",
            get(blogs_edit).put(blogs_update).delete(blogs_delete),
        )
        .route("/api/blogs/{id}/restore", patch(blogs_restore))
        .route("/api/blogs/{id}/force", delete(blogs_force_delete))
        .route("/api/users", post(users_register))
        .route("/api/users/login", post(users_login))
        .route("/api/users/profile", get(users_profile))
        .route("/api/categories/{slug}", get(categories_get))
        // Enforce 102,400-byte limit AFTER decompression (matches raw-body on decompressed stream)
        .layer(DefaultBodyLimit::max(EXPRESS_BODY_LIMIT))
        .layer(
            RequestDecompressionLayer::new()
                .gzip(true)
                .deflate(true)
                .br(true)
                .pass_through_unaccepted(false),
        );

    // 4. Combine logged routes and attach morgan-equivalent access logging here
    //    so `/images` static hits bypass access logging just like `src/server.js:61 vs 70`.
    let logged_router = json_api_routes
        .merge(upload_routes)
        .fallback(not_found_handler)
        .layer(axum::middleware::from_fn(morgan_combined_middleware));

    // 5. Static `/images` mounted WITHOUT morgan layer (served before logging).
    //    `redirect_path_prefix("/images")` (tower-http 0.7.0+) fixes subdir redirect Location.
    //    Attach `.fallback(...)` wrapped in `morgan_combined_middleware` if 404 misses under
    //    `/images/*` must also be logged to match `serve-static`'s `fallthrough: true`.
    let serve_images = ServeDir::new(images_dir)
        .redirect_path_prefix("/images")
        .call_fallback_on_method_not_allowed(true)
        .fallback(
            tower::service_fn(|req| async move {
                Ok::<_, std::convert::Infallible>(not_found_response(&req))
            }),
        );

    let router = Router::new()
        .nest_service("/images", serve_images)
        .merge(logged_router)
        .with_state(state);

    // 6. Outer pre-routing stack (top-to-bottom on incoming request):
    //    CorsLayer -> ExpressPathNormalizeLayer -> MethodOverrideLayer (optional) -> Router
    ServiceBuilder::new()
        .layer(cors)
        .layer(ExpressPathNormalizeLayer)
        // .layer(MethodOverrideLayer::query_param("_method")) // see method-override.md
        .service(router)
}
```

#### 3.2.3 `errorHandle.js` + `JsonRejection` Mapping (`AppJson<T>` & `AppError`)

Because Axum's built-in `axum::Json<T>` returns plain-text `text/plain; charset=utf-8` bodies on rejection (`axum-0.8.9/src/extract/rejection.rs:10-40`) and `422 Unprocessable Entity` on missing struct fields, wrap it in a custom `AppJson<T>` extractor:

```rust
use axum::{
    extract::{
        rejection::{BytesRejection, JsonRejection},
        FromRequest, Request,
    },
    http::StatusCode,
    response::{IntoResponse, Response},
    Json,
};
use serde::{de::DeserializeOwned, Serialize};

#[derive(Debug, Serialize)]
pub struct ErrorBody {
    pub title: &'static str,
    pub message: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub stack: Option<String>,
}

pub enum AppError {
    BadRequest(String),         // 400
    Unauthorized(String),       // 401
    Forbidden(String),          // 403
    NotFound(String),           // 404
    PayloadTooLarge(String),    // 413
    UnsupportedMedia(String),   // 415
    Unprocessable(String),      // 422
    Internal(String),           // 500
}

impl IntoResponse for AppError {
    fn into_response(self) -> Response {
        let (status, title, message) = match self {
            Self::BadRequest(m) => (StatusCode::BAD_REQUEST, "Validation Failed", m),
            Self::Unauthorized(m) => (StatusCode::UNAUTHORIZED, "Unauthorized", m),
            Self::Forbidden(m) => (StatusCode::FORBIDDEN, "Forbidden", m),
            Self::NotFound(m) => (StatusCode::NOT_FOUND, "Not Found", m),
            Self::PayloadTooLarge(m) => (StatusCode::PAYLOAD_TOO_LARGE, "Payload Too Large", m),
            Self::UnsupportedMedia(m) => (StatusCode::UNSUPPORTED_MEDIA_TYPE, "Unsupported Media Type", m),
            Self::Unprocessable(m) => (StatusCode::UNPROCESSABLE_ENTITY, "Unprocessable Entity", m),
            Self::Internal(m) => (StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error", m),
        };
        // Recommended: omit stack traces in production (unlike errorHandle.js which leaks err.stack).
        (status, Json(ErrorBody { title, message, stack: None })).into_response()
    }
}

/// Drop-in replacement for `axum::Json<T>` that converts `JsonRejection` into JSON `AppError`.
pub struct AppJson<T>(pub T);

impl<S, T> FromRequest<S> for AppJson<T>
where
    T: DeserializeOwned,
    S: Send + Sync,
{
    type Rejection = AppError;

    async fn from_request(req: Request, state: &S) -> Result<Self, Self::Rejection> {
        match Json::<T>::from_request(req, state).await {
            Ok(Json(val)) => Ok(AppJson(val)),
            Err(JsonRejection::JsonSyntaxError(e)) => Err(AppError::BadRequest(e.body_text())),
            Err(JsonRejection::JsonDataError(e)) => Err(AppError::Unprocessable(e.body_text())),
            Err(JsonRejection::MissingJsonContentType(e)) => {
                Err(AppError::UnsupportedMedia(e.body_text()))
            }
            Err(JsonRejection::BytesRejection(BytesRejection::FailedToBufferBody(e)))
                if e.status() == StatusCode::PAYLOAD_TOO_LARGE =>
            {
                Err(AppError::PayloadTooLarge("request entity too large".into()))
            }
            Err(JsonRejection::BytesRejection(e)) => Err(AppError::BadRequest(e.body_text())),
            Err(other) => Err(AppError::BadRequest(other.body_text())),
        }
    }
}
```

**DTO Validation Pattern (Crucial for `400` vs `422` Parity):** For handlers whose controllers perform manual required-field checks returning `400 { status: 400, message: "All fields are required!" }` (`PostsController.js:52-57`, `BlogController.js:33-38`, `UserController.js:11-32,67-72`), define fields as `Option<String>` on the input struct and validate inside the handler — otherwise `JsonDataError` rejects `{}` with `422` before the handler runs.

---

## 4. Semantic Traps (Node.js / Express 5.1 vs Naive Rust / Axum 0.8)

1. **`Router::layer` runs POST-routing — URI normalization & method override silently do nothing inside it.**
   - Source: `axum-0.8.9/src/routing/mod.rs`, [docs.rs/axum/0.8.9/axum/middleware](https://docs.rs/axum/0.8.9/axum/middleware/index.html#rewriting-request-uri-in-middleware).
   - Fix: Wrap the finished `Router` with `ServiceBuilder::new().layer(...).service(router)` and serve via `axum::ServiceExt::into_make_service_with_connect_info::<SocketAddr>()` (`axum-0.8.9/src/service_ext.rs:33,56`).
2. **Blanket lowercasing corrupts `/images/<filename>` (Linux case-sensitive FS) and `:slug`/`:id` params.**
   - Source: `Dockerfile:6` (`node:20-alpine`), `src/routes/upload.js:14` (`Date.now() + "-" + file.originalname`), `router/index.js:304-335` (`trimPrefix` preserves suffix case).
   - Fix: Use `ExpressPathNormalizeLayer` with ASCII-only (`make_ascii_lowercase`) selective lowercasing on static route segments only.
3. **`NormalizePathLayer::trim_trailing_slash()` + `ServeDir` causes an infinite `307` redirect loop on `/images` AND over-strips `////`.**
   - Source: `tower-http-0.7.1/src/normalize_path.rs:151` (`trim_matches('/')`), `tower-http-0.7.1/src/services/fs/serve_dir/future.rs:102-106` (`307` redirect `/images` -> `/images/`), `path-to-regexp@8.2.0/dist/index.js:303` (optional single `/` only).
   - Fix: Never trim `/` on `/images*`, and strip at most one trailing `/` on non-static routes.
4. **Rewriting `req.uri()` before `Router::call` overwrites `OriginalUri` unless pre-inserted.**
   - Source: `axum-0.8.9/src/routing/path_router.rs:380-383`.
   - Fix: Insert `OriginalUri(req.uri().clone())` before mutating `req.uri_mut()`.
5. **`CorsLayer::allow_credentials(true)` PANICS with `Any` (`*`) for origin, methods, headers, or expose-headers.**
   - Source: `tower-http-0.7.1/src/cors/mod.rs:820-846` (`ensure_usable_cors_rules`).
   - Fix: Use `AllowOrigin::exact(...)`, explicit `Method` array, and `AllowHeaders::mirror_request()`.
6. **`CorsLayer` preflight returns `200 OK` and omits `Vary: Origin` for `AllowOrigin::exact`.**
   - Source: `tower-http-0.7.1/src/cors/mod.rs:811` (`Response::new` -> `200 OK`), `allow_origin.rs:114-116` (`varies_with_origin() == false`), `cors/mod.rs:460-482,710` vs `node_modules/cors/lib/index.js:12,53-56,178-180` (`204 No Content`, `Content-Length: 0`, `Vary: Origin` on all responses).
   - Fix: Explicitly pass `.vary([header::ORIGIN, header::ACCESS_CONTROL_REQUEST_HEADERS])` if `Vary: Origin` is required; note browsers accept both `200` and `204` for preflight per Fetch spec.
7. **Global `DefaultBodyLimit::max(102_400)` breaks `POST /api/Upload/Images` multipart uploads.**
   - Source: `axum-0.8.9/src/extract/multipart.rs:58-59` (`Multipart` enforces `DefaultBodyLimit`, default 2 MiB) vs `body-parser/lib/types/{json,urlencoded}.js:75,107` (skips `multipart/form-data`).
   - Fix: Apply `DefaultBodyLimit::disable()` (or an upload-specific limit) on `/api/upload/images`, and note `100kb` = `102_400` bytes (`bytes.parse('100kb')`), not `100_000`.
8. **Shadowed route `GET /api/Blogs/:slug` panics Axum at startup.**
   - Source: `src/routes/blogs.js:10,15` (`/:id` shadows `/:slug`, `BlogController.js:53-72` never calls `next()` without error); `matchit@0.8.4` rejects conflicting dynamic parameters at the same level.
   - Fix: Register only `/api/blogs/{id}` (or explicitly disambiguate ObjectId vs slug in one handler if intentionally fixing the Node.js bug).
9. **`router.use('/', aboutController.index)` matches all methods and all subpaths under `/api/About`.**
   - Source: `src/routes/about.js:7`, `node_modules/router/index.js:398-402` (`end: false`, all methods).
   - Fix: Register both `/api/about` and `/api/about/{*rest}` with `axum::routing::any`.
10. **Wrong HTTP method returns `405 Method Not Allowed` in Axum vs `404 Not Found` in Express 5.**
    - Source: `axum-0.8.9/src/routing/method_routing.rs:754` (`405` + `Allow` header) vs `node_modules/router/index.js:269` + `finalhandler/index.js:106-108` (`404 Cannot <METHOD> <PATH>`).
    - Fix: Accept standard `405` (recommended) or attach `Router::method_not_allowed_fallback` if strict `404` parity is required.
11. **`ServeDir` returns `307` (not `301`) on `/images` redirect, `405` on `POST /images/*`, and does not fall through to logging on `404`.**
    - Source: `tower-http-0.7.1/src/services/fs/serve_dir/future.rs:103,108-114,173-178` vs `node_modules/serve-static/index.js:50,72-75,114-121,200`.
    - Fix: Use `.redirect_path_prefix("/images").call_fallback_on_method_not_allowed(true).fallback(...)` in `tower-http 0.7.1`.
12. **`axum::Json` vs `express.json()` content-type, empty body, strictness, and `urlencoded` dual support.**
    - Express accepts **both** `application/json` and `application/x-www-form-urlencoded` (with `qs` nested objects) on every route (`src/server.js:63-64`), parses empty JSON body (`""`) as `{}`, rejects top-level JSON primitives (`strict: true`), and emits `Content-Type: application/json; charset=utf-8` (`express/lib/response.js:681`).
    - Axum `Json<T>` rejects `application/x-www-form-urlencoded` with `415`, rejects empty body `""` with `400` (`JsonSyntaxError`), accepts top-level JSON primitives if `T` allows them, emits `Content-Type: application/json` (`axum-0.8.9/src/json.rs:216`), and `axum::Form<T>` uses flat `serde_urlencoded` (`axum-0.8.9/src/form.rs:86-87`), not nested `qs` (use `serde_qs` if nested form bodies are needed).
13. **Unicode case folding vs JS `/i` without `u` flag & percent-decoding differences.**
    - Source: `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md:37-38`, `axum-0.8.9/src/util.rs:20-24` vs `router/lib/layer.js:219-234`.
    - Use `.make_ascii_lowercase()` (never `.to_lowercase()`). Note Axum leaves malformed `%ZZ` literal while Express throws `URIError` -> `500` via `errorHandle.js`; invalid UTF-8 `%FF` returns `400` in Axum vs `500` in Express.
14. **`errorHandle.js` bugs: intentionally fix vs strictly preserve.**
    - Node.js hangs forever on `400`/`413`/`415`, swaps `404`/`500` titles (`'Validateion Failed'` / `'Not Found'`), and leaks stack traces in production (`src/app/middleware/errorHandle.js:6-35`). Axum's `AppError` + `AppJson` fixes all three by returning structured JSON errors with accurate HTTP status codes.
15. **Axum 0.8 breaking changes vs older Axum 0.7 tutorials.**
    - Path params MUST use `/{slug}`, `/{id}`, `/{*rest}` (`matchit@0.8.4`), NOT `/:slug` or `/*rest`; `Router::nest("/", ...)` panics (`axum-0.8.9/src/routing/path_router.rs:518-520` — use `.merge()` instead).
