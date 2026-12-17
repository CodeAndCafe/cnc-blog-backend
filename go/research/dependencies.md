# Rust-to-Go Dependency Parity Notes

Primary-source parity guide mapping the resolved crates in `cnc-blog-backend/rust/app/Cargo.toml` (plus `rust/util-rs/Cargo.toml`, verified against `Cargo.lock` and local crate sources) to the Go packages in `cnc-blog-backend/go/app/go.mod` (`go 1.26.0`, pure Go: no `unsafe`, no `cgo`, no `os/exec`).

## Quick Mapping Table

| Rust Crate (resolved) | Used For | Go Package (pinned) | Fit | Critical Parity Hazard |
|---|---|---|---|---|
| `axum` 0.8.9 (`multipart`, `http2`) | Routing, extractors, SSE, multipart, body limits, `HEAD` | `net/http` (`http.ServeMux`), `mime/multipart` | Good | Axum maps `405` via `method_not_allowed_fallback` to Express 404 HTML; Go `ServeMux` auto-cleans/redirects paths (`//`, trailing `/`, `..`) unless wrapped outside the mux. |
| `tower-http` 0.7.1 (`compression-gzip/br`, `decompression-gzip/deflate/br`, `fs`) | Gzip/Brotli response compression, gzip/deflate/br request decompression, `ServeDir` | `compress/gzip`, `compress/zlib`, `github.com/andybalholm/brotli` v1.3.0, `net/http.FileServer` | Partial (manual glue) | `decompression-deflate` uses **RFC 1950 zlib** (`ZlibDecoder`), **not** raw RFC 1951 `compress/flate`! Min size is **`>= 32`** bytes (`SizeAbove` in `predicate.rs:184`, despite doc wording). `br` beats `gzip` on equal `q`. `Vary: accept-encoding` is appended whenever `should_compress` is true, even on uncompressed (`identity`) responses! |
| `axum-extra` 0.12.6 + `cookie` 0.18.3 (`signed`, `key-expansion`) | HMAC-SHA256 signed `oidc_state` cookie | `crypto/hmac`, `crypto/sha256`, `encoding/base64`, `golang.org/x/crypto/hkdf` (or stdlib `crypto/hkdf`) | Exact (manual) | Uses `HKDF-Expand` (not Extract!) over `SHA256(SESSION_SECRET)` with literal info `COOKIE;SIGNED:HMAC-SHA256;PRIVATE:AEAD-AES-256-GCM`; wire value is `base64.StdEncoding(hmac32) || plaintext` (44-char prefix, percent-encoded in `Set-Cookie`). |
| `tokio-postgres` 0.7.19 + `deadpool-postgres` 0.14.2 | Pooled PostgreSQL 18 driver, `NoTls`, advisory-locked DDL batch | `github.com/jackc/pgx/v5` v5.13.0 (`pgxpool`) | Good | `deadpool-postgres` uses LIFO queue, `max_size=16`, `RecyclingMethod::Verified`, TCP keepalives (30s/10s/3), and `NoTls`. `pgx` defaults `prefer` TLS, and scanning SQL `NULL`/empty `TEXT[]` differs from Rust `Vec<String>`. |
| `serde` 1.0.229 + `serde_json` 1.0.154 (`preserve_order`, `indexmap` 2.14.2) | Compact JSON encoding/decoding with insertion-order maps | `encoding/json` + ordered struct/slice fields | Partial | Go `encoding/json` HTML-escapes `<`, `>`, `&` by default (`SetEscapeHTML(false)` required!), sorts `map[string]any` alphabetically, and encodes `nil` slices as `null` instead of `[]`. |
| `jsonwebtoken` 12.0.0 (`rust_crypto`) | App Bearer JWT (HS256 sign; HS256/384/512 verify) & LiveKit HS256 JWT | `github.com/golang-jwt/jwt/v5` v5.4.0 | Exact | App JWT has `leeway = 0` and accepts HS256/HS384/HS512 with optional `exp`; LiveKit webhook JWT has `leeway = 60s`, strictly HS256, requires `exp` + `iss`, and validates `nbf`. |
| `bcrypt` 0.19.3 | Password hashing & verification (cost 10) | `golang.org/x/crypto/bcrypt` v0.62.0 | Exact (with prefix/len quirk) | Rust emits `$2b$10$...`; Go emits `$2a$10$...` (both verify `$2a$`, `$2b$`, `$2y$`). Go's `GenerateFromPassword` returns `ErrPasswordTooLong` for `> 72` bytes; Rust `bcrypt` also truncates/rejects consistently at 72 bytes. |
| `reqwest` 0.13.5 (`oidc_http`) + `rustls` 0.23.47 (`ring`) | Rauthy OIDC token/userinfo calls & S3 SigV4 HTTP client | `net/http.Client` | Exact | Both clients disable redirects (`CheckRedirect` returning `http.ErrUseLastResponse`). OIDC timeout is 15s; S3 timeout is 10s connect / 120s request with `User-Agent: cnc-blog-api/1.0` excluded from SigV4 `SignedHeaders`. |
| `chrono` 0.4.45 + `time` 0.3.55 | UTC ISO-8601 `.000Z` timestamps, CLF log timestamps, cookie expiry, SigV4 dates | `time` | Exact | `format_js_iso` ALWAYS emits 3 millisecond digits (`2006-01-02T15:04:05.000Z`), never `time.RFC3339Nano` (which omits trailing zeros or `.000`). |
| `unicode-normalization` 0.1.26 (`util-rs`) | NFD decomposition in `format_slug_str` | `golang.org/x/text/unicode/norm` v0.45.0 | Exact | `norm.NFD.String(s)` followed by stripping `U+0300..=U+036F` and mapping `'đ'\|'Đ'` to `'d'` (do not drop non-ASCII combining marks outside that range). |
| `uuid` 1.29.3 (`v4`, `serde`) | Entity IDs, path param parsing | `github.com/google/uuid` v1.6.0 | Exact | `uuid.Parse` accepts hyphenated, 32-hex, URN, and braced forms like Rust `Uuid::parse_str`; trim whitespace before parsing and serialize lowercase hyphenated. |
| `dotenvy` 0.15.7 | Non-overriding `.env` load at startup | `github.com/joho/godotenv` v1.5.1 | Minor diff | `dotenvy::dotenv()` walks parent directories if `.env` is absent in cwd; `godotenv.Load()` only reads `./.env`. Both leave already-set process env vars intact; ignore missing-file errors. |
| `url` 2.5.9 | URL validation & `application/x-www-form-urlencoded` parsing | `net/url` | Minor diff | `url::form_urlencoded::parse` decodes `+` as space and is lossy UTF-8. Go's `url.ParseQuery` treats `;` as error/invalid in older versions (fixed in Go 1.17+) and rejects invalid `%` sequences; preserve insertion order when decoding into JSON objects. |
| `subtle` 2.6.1 | Constant-time CSRF state & LiveKit SHA-256 digest compare | `crypto/subtle` | Exact | Use `subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1`. |
| `tracing` 0.1.44 + `tracing-subscriber` 0.3.23 | Structured logs + Morgan `combined` access log | `log/slog` / stdout | Good | Keep Morgan `combined` CLF format on non-`/images` routes and redact `?token=` (case-insensitive, including percent-encoded keys like `%74oken=`) in both URI and `Referer`. |

---

## Detailed Crate-by-Crate Parity Notes

### 1. `axum` 0.8.9 & `tower-http` 0.7.1 -> `net/http` + Compression

- **Pre-routing Express wrapper (`middleware/routing.rs`)**:
  - Must execute **outside** `http.ServeMux`! Go 1.22+ `ServeMux` automatically issues `301 Moved Permanently` redirects for double slashes (`//`), `.`/`..`, and trailing-slash mismatches on subtree patterns, whereas `ExpressApp` never redirects:
    - `OPTIONS` requests on **any** path immediately return `204 No Content` with CORS headers (no `Content-Length`, no `ETag`), even before route matching or auth.
    - `OriginalPath` and `OriginalRawUri` (path + query) are saved before normalization so 404 HTML and Morgan logs print the raw unnormalized path.
    - `normalize_express_path` strips **at most one** trailing `/` (so `/api/Posts/` -> `/api/posts`, while `/api/Posts//` stays `/api/posts/` and returns 404 HTML).
    - `/images/*` (case-insensitive first segment) lowercases only `/images` and preserves exact filename casing and trailing slashes.
    - Static segments are lowercased per route family while preserving dynamic parameters (`{slug}`, `{id}`, `{username}`, `{*rest}`, `{member_id}`, `{call_id}`).
  - **405 -> 404 mapping**: `build_app_router` sets both `.fallback(express_not_found_handler)` and `.method_not_allowed_fallback(express_not_found_handler)`. Wrong HTTP methods (e.g., `POST /health`, `DELETE /api/cv`) return **`404 Not Found`** HTML (`<pre>Cannot POST /health</pre>`), **not** `405 Method Not Allowed`.
  - **Automatic `HEAD`**: Axum `get(...)` automatically handles `HEAD` with empty body and matching headers (`Content-Length`, `ETag`, `Content-Type`, etc.). Go 1.22+ `ServeMux` `"GET /path"` also matches `HEAD` automatically; avoid sending body bytes on `HEAD` in custom wrappers (especially compression).
  - **No automatic `422` on body parse failure**: `AppJson<T>` reads raw bytes, treats an empty body as `{}`, converts `application/x-www-form-urlencoded` (supporting repeated keys, `key[]`, and numeric `key[0]`) to a JSON object, and maps malformed JSON / type mismatch to `400 Bad Request` (`{"status":400,"message":"..."}`) and body limit overflow to `413 Payload Too Large` (`{"status":413,"message":"..."}`).

- **Body limits (`util.rs:28-80`)**:
  - `json_api_routes` (`users_auth`, `blogs_me`, `comments::json`, `notifications::json`, `chat::json`, `calls::json`, `system_upload::json`): `100 KiB` (`102,400` bytes).
  - `rich_content_routes` (`cv`, `interviews`, `posts_categories`): `4 MiB` (`4,194,304` bytes).
  - `webhook_routes` (`/api/livekit/webhook`): `256 KiB` (`262,144` bytes).
  - `upload_routes` (`/api/upload/images`, `/api/chat/conversations/{id}/attachments`, `/api/chat/conversations/{id}/avatar`): `DefaultBodyLimit::disable()` (enforced manually per handler: 20 MB for blog image on S3 / unlimited on local disk; 50 MB/file, 100 MB total, 32 KiB `content` part, max 5 files for chat attachments; 5 MB for group avatar).
  - `sse_routes` & `download_routes`: no compression, no request decompression, no body limit wrapper.

- **Response compression (`tower-http` `CompressionLayer::new()`, `compression/predicate.rs`, `compression/future.rs`, `content_encoding.rs`)**:
  - Enabled features: `compression-gzip`, `compression-br` (no response `deflate` or `zstd`).
  - `DefaultPredicate` compresses only when:
    1. Exact size is **`>= 32` bytes** (`SizeAbove::DEFAULT_MIN_SIZE = 32`, `size >= self.0` at `predicate.rs:184`), or unknown (streaming).
    2. Response `Content-Type` does not start with `application/grpc`, `image/`, or `text/event-stream`.
    3. Response has no existing `Content-Encoding` and no `Content-Range`.
  - **Encoding tie-breaking**: `Encoding` enum ordering is `Identity < Deflate < Gzip < Brotli < Zstd`. With `Accept-Encoding: gzip, br` (equal `q=1`), Rust picks **`br`**.
  - **Headers when compressed (or eligible)**: When `should_compress` is true (`>= 32` bytes), `tower-http` **always** appends `Vary: accept-encoding` even when the client omits `Accept-Encoding` (`identity` fallback), which `attach_cors_headers` turns into `Vary: accept-encoding, Origin` (verified live on `/health` and `/api/Posts`, whereas 20-byte `{"configured":false}` emits only `Vary: Origin`). Note: `Vary` uses lowercase `accept-encoding`. When actually compressed, `Content-Length` and `Accept-Ranges` are removed and `Content-Encoding: gzip` or `br` is set.
  - **Malformed HTTP/1.1 request targets**: `hyper`/`httparse` rejects unencoded `<`/`>` in the request-target (e.g. `GET /api/nope/<tag>`) with `400 Bad Request`, **empty body**, and no CORS headers before Axum runs. Go `net/http` also returns `400`, with a plain-text body (`400 Bad Request`).
  - **Weak ETag is preserved** when `tower-http` compresses (it does not strip `ETag`).

- **Request decompression (`RequestDecompressionLayer::new().gzip(true).deflate(true).br(true).pass_through_unaccepted(false)`)**:
  - Applied only to `json_api_routes` and `rich_content_routes` (runs *before* body reading, so `DefaultBodyLimit` bounds the **decompressed** payload!).
  - `decompression-deflate` in `tower-http-0.7.1/src/decompression/body.rs:13` wraps `async_compression::tokio::bufread::ZlibDecoder` (RFC 1950 zlib), **not** raw RFC 1951 deflate. Use Go's `compress/zlib.NewReader` (optionally falling back to `compress/flate` only if desired, though `ZlibDecoder` is strict zlib).
  - Unsupported `Content-Encoding` (e.g., `zstd`, `compress`, `bogus`): returns **`415 Unsupported Media Type`** with empty body and header `Accept-Encoding: gzip,deflate,br` (`decompression/request/future.rs:79-91`).
  - `Content-Encoding: identity` or missing passes through unchanged.

- **Static `/images` (`ServeDir` + `static_images_middleware` + `static_images_parity_middleware`)**:
  - Mounted **outside** `morgan_combined_middleware` (never logged) and outside compression.
  - Only `GET` and `HEAD` allowed; other methods return Express 404 HTML.
  - Rejects dotfiles (`seg.len() > 1 && seg.starts_with('.')`), `..`, and NUL bytes both before and after lossy percent-decoding (splitting on `/` and `\`).
  - On `404`/`405` -> Express 404 HTML (`Cannot GET /images/...`).
  - On `2xx`: sets `Cache-Control: public, max-age=31536000, immutable`, `Accept-Ranges: bytes`, upgrades `text/*`, `application/json`, and `application/javascript` to include `; charset=utf-8`, and ensures a weak `ETag` (`W/"..."`). On `304 Not Modified`, preserves weak `ETag` and UTF-8 charset suffix.
  - `ServeDir` receives `.redirect_path_prefix("/images")` for directory redirects; beware Go `http.FileServer` redirecting `/images/dir` and `/images/index.html`.

### 2. `axum-extra` 0.12.6 + `cookie` 0.18.3 Signed Cookies

Verified directly from `rust/app/src/units/util/state.rs:40-43`, `cookie-0.18.3/src/secure/key.rs:96-107,159-161`, `cookie-0.18.3/src/secure/signed.rs:12-66`, and `cookie-0.18.3/src/secure/mod.rs`:

1. **Master key**: `prk = SHA256([]byte(SESSION_SECRET))` (32 bytes; default secret is `"default-session-secret"`).
2. **Key expansion (`Key::derive_from`)**: Uses `HKDF-SHA256` **`Expand` directly with `prk` as the PRK** (NO `HKDF-Extract` step!), `info = []byte("COOKIE;SIGNED:HMAC-SHA256;PRIVATE:AEAD-AES-256-GCM")`, output length 64 bytes. The **signing key** is the **first 32 bytes** (`bothKeys[:32]`).
   - In Go 1.24+ stdlib `crypto/hkdf`: `hkdf.Expand(sha256.New, prk[:], info, 64)` (or single-block HMAC-SHA256 since 32 bytes fits in T(1): `HMAC(prk, info || 0x01)`!).
3. **Signing**: `mac = HMAC-SHA256(signingKey, []byte(value))` (32 bytes). Encoded with **standard padded Base64** (`base64.StdEncoding`, always exactly 44 ASCII chars). Signed value = `b64(mac) + value` (no separator!).
4. **Percent-encoding**: `axum-extra` `SignedCookieJar` percent-encodes cookie values on write (`Set-Cookie`) and percent-decodes on read (`Cookie`), so `=`, `+`, `/`, `:` in `oidc_state` are percent-encoded by `cookie::Cookie::encoded()`.
5. **Verification**: Requires `len(decoded) >= 44`, splits at byte 44 (must be valid UTF-8 boundary), base64-decodes first 44 chars, verifies HMAC-SHA256 of the remainder in constant time.
6. **Cookie payload & `Set-Cookie` attribute order for `oidc_state`**: `"{csrf_state}:{pkce_verifier}:{exp_unix_secs}"`, TTL `86400`s. `cookie` 0.18 formats the clear cookie as `oidc_state=; HttpOnly; SameSite=Lax; Path=/; Max-Age=0` (note: Go `http.Cookie.String()` emits `oidc_state=; Path=/; Max-Age=0; HttpOnly; SameSite=Lax`, a different attribute order!).

### 3. `tokio-postgres` 0.7.19 / `deadpool-postgres` 0.14.2 -> `pgx/v5` v5.13.0

- **Connection & pool config (`db.rs:14-21,353-386`)**:
  - `DATABASE_URL` fallback `POSTGRES_URL` fallback `postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog`.
  - Rust uses `NoTls` (no SSL negotiation). In `pgxpool`, default `sslmode=prefer` probes TLS first (adds a round-trip or works fine, or use `sslmode=disable` when matching `NoTls` unless URL specifies TLS).
  - Pool settings: `MaxConns = 16`, `connect_timeout = 5s` (if unset in URL), TCP keepalive idle 30s / interval 10s / retries 3, wait timeout 5s, create timeout 5s, recycle timeout 3s, `RecyclingMethod::Verified` (health-check before reuse).
- **Startup sequence**: `SELECT 1` fail-fast, then `ensure_schema` wraps the entire `SCHEMA_SQL` in `BEGIN; SELECT pg_advisory_xact_lock(738291045); ... COMMIT;` using `batch_execute` (simple query protocol). In `pgx/v5`, execute multi-statement DDL using `conn.Exec(ctx, sql)` (which uses simple protocol when no args are passed) or inside a `pgx.Tx` with `SELECT pg_advisory_xact_lock(738291045)`.
- **Nullable columns & empty arrays**:
  - PostgreSQL `TEXT[]` / `UUID[]` columns default to `'{}'`. When scanning into `[]string` / `[]uuid.UUID` in `pgx`, normalize `nil` to `[]string{}` / `[]uuid.UUID{}` so JSON encodes `[]`, never `null`.
  - Nullable `TIMESTAMPTZ` / `TEXT` / `UUID`: scan into pointers (`*time.Time`, `*string`, `*uuid.UUID`) or `pgtype.*`.
  - PostgreSQL regex operator `~*` in `GET /api/categories/{slug}` (`WHERE EXISTS (SELECT 1 FROM unnest(p.categories) AS c WHERE c ~* $1)`) passes the raw `{slug}` directly to Postgres (invalid regex returns Postgres error -> `AppError::Internal` `500`, preserving Rust behavior).
- **JSONB & timestamps**: `pgx` returns `time.Time` in local or DB session timezone — **always call `.UTC()`** before formatting timestamps!

### 4. `serde_json` 1.0.154 (`preserve_order`) -> `encoding/json`

- **HTML escaping (HIGH RISK)**: Go's `json.Marshal` escapes `<`, `>`, and `&` as `\u003c`, `\u003e`, `\u0026`! This breaks rich-HTML `posts.content`, `interviews.content`, `cv.blocks[].data.html`, and URLs with `&` query params. Always serialize with `json.NewEncoder(&buf)` + `enc.SetEscapeHTML(false)`, and **strip the trailing `\n`** that `Encoder.Encode` appends (Rust `express_json` writes compact JSON with **no** trailing newline!).
- **Key ordering**:
  - Rust structs serialize in declaration order; `serde_json::Map` uses `indexmap::IndexMap` (`preserve_order` feature), so dynamic objects (`PostDoc::to_read_json`, `BlogDoc::to_read_json`, `decode_form_urlencoded`) preserve exact insertion order.
  - Note: `PostDoc::to_read_json` puts `"id"` *before* `"_id"`, whereas `BlogDoc::to_read_json` puts `"_id"` *before* `"id"`, and `PostCreateJson` / `BlogCreateJson` put `"user_id"` first, `"id"`/`"_id"` mid-object, and `"post_id"` / `"blogId"` near the end!
  - In Go, use typed structs (not `map[string]any`) wherever field order matters, and use an ordered-map type for dynamic `translations` / `cv.data` / `form_urlencoded` maps. Note: `PostTranslations` is a `BTreeMap<String, PostTranslation>` (alphabetical by locale: `"en"`, `"ja"`, `"vi"`), and `PresenceMapResponse.presence` is a `HashMap` (non-deterministic order in Rust — sorted in Go `map[string]PresenceItemJson`!).
- **Empty slice `[]` vs `null` vs omitted**:
  - Rust `Vec<T>` without `skip_serializing_if` always renders `[]`. Go `nil` slices render `null` unless initialized to `[]T{}` (or empty non-nil slice).
  - Fields *with* `#[serde(skip_serializing_if = "Vec::is_empty")]` (e.g. `ChatMessageViewJson.attachments`, `ChatMessageViewJson.reactions`, `CommentStreamEvent.deleted_ids`) must use `omitempty` in Go!
- **`js_f64_to_json` / `health.uptime`**:
  - `NaN` / `±Inf` -> `null`, `-0.0` -> `0`, integral floats in `[-(2^53-1), 2^53-1]` -> integer (no `.0`).
  - `/health` clamps `uptime < 0.0001` (or non-finite) to `0.0` (so `serde_json` avoids scientific notation like `1e-5`). Note: in Rust `serde_json`, `0.0_f64` serializes as `0.0`, whereas Go `encoding/json` serializes `float64(0)` as `0` — watch out if uptime is `< 0.0001`s!
- **Case sensitivity on decoding**: Go `encoding/json` matches JSON struct tags **case-insensitively** by default; Rust `serde` is strictly **case-sensitive** (unless `alias` is explicitly specified, e.g. `stickerPackId`/`sticker_pack_id`, `stickerId`/`sticker_id`).
- **JS truthiness in `register`, `login`, `create_blog`, `create_post`**: `null`, `false`, `0`, `""`, and missing are falsy; `[]` and `{}` are truthy. Numbers and booleans are cast to strings on Mongoose-legacy fields (`username`, `email`, `fullName`, `name`, etc.), except `password` which must be a JSON string (else `500` `"data must be a string"`).

### 5. `jsonwebtoken` 12.0.0 -> `golang-jwt/jwt/v5` v5.4.0

- **App Bearer JWT (`middleware/auth.rs`)**:
  - Sign: `HS256`, payload `{"user":{"username":"...","email":"...","id":"<uuid>"},"iat":<u64>,"exp":<iat+2592000>}` (30 days = `2,592,000`s). Empty `ACCESS_TOKEN_SECRET` returns `500` `"ACCESS_TOKEN_SECRET is not configured"`.
  - Verify: allows **`HS256`, `HS384`, `HS512`** (`jwt.WithValidMethods([]string{"HS256", "HS384", "HS512"})`), **`leeway = 0`**, `exp` validated if present, **no required spec claims** (do **not** pass `jwt.WithExpirationRequired()`). `user.id` must be a valid UUID (legacy integer IDs fail -> `401`).
  - Header extraction: strictly case-sensitive prefix `"Bearer "` (note space) and splits on `' '`, taking token index 1; missing/malformed -> `401` `"User is not authorized or token is missing"`; invalid/expired -> `401` `"User is not authorized or token is expired"`.
- **LiveKit JWT (`livekit.rs`)**:
  - Access token: `HS256`, TTL 6h (`21,600`s), `nbf = now - 5`, `iss = api_key`, `sub = user.id`, `jti = uuid.NewString()`, `name`, `metadata` (compact JSON string of `{userId,username,fullName,avatarUrl}`), `video: {roomJoin,room,canPublish,canSubscribe,canPublishData}`.
  - Webhook verify: strips optional **case-insensitive** `"bearer "` prefix (or accepts raw JWT with no prefix!). Strictly `HS256` only, `leeway = 60s`, validates `exp` and `nbf`, requires `exp` and `iss` matching `cfg.api_key`, then constant-time compares `base64.StdEncoding.EncodeToString(sha256(rawBody))` against `strings.TrimSpace(claims.SHA256)`.
- **OIDC ID token (`users_auth.rs:449-501`)**:
  - Decodes middle JWT segment directly via base64url (padding-indifferent) without JWKS signature verification (since received directly over TLS from token endpoint); validates `iss` (ignoring trailing `/`), `sub`, `aud` (string or array; if array len > 1 requires `azp`), `azp` (if present must equal `client_id`), `exp > now`, and finite non-zero `exp`/`iat`.

### 6. `bcrypt` 0.19.3 -> `golang.org/x/crypto/bcrypt` v0.62.0

- Cost factor `10` (`BCRYPT_COST = 10`).
- Rust `bcrypt` outputs `$2b$10$...`; Go `x/crypto/bcrypt` outputs `$2a$10$...`. Both verify existing `$2a$`, `$2b$`, and `$2y$` hashes identically (note: if any test checks `strings.HasPrefix(hash, "$2b$")`, it would fail on Go's `$2a$`, though login verification across Rust/Go is 100% compatible).
- Go's `CompareHashAndPassword` returns an error on corrupt hashes; treat any error as `false` (never `500`), matching Rust's `.unwrap_or(false)`.
- Note: Go's `GenerateFromPassword` rejects passwords `> 72` bytes with `ErrPasswordTooLong` (returns `500` in Rust too if `bcrypt::hash` fails; `CompareHashAndPassword` returns `ErrMismatchedHashAndPassword` -> `false` for `> 72` bytes in Go).

### 7. `reqwest` 0.13.5 / `rustls` 0.23.47 -> `net/http.Client`

- **OIDC client (`state.rs:46-53`)**: timeout `15s`, redirects disabled (`CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }`).
- **S3 client (`s3.rs:17-19,243-260`)**: connect timeout `10s` (`net.Dialer{Timeout: 10 * time.Second}`), total request timeout `120s` (watch out: `http.Client.Timeout` also cancels reading streaming `GET` response bodies after 120s, matching `reqwest`'s total timeout), redirects disabled.
  - **Cloudflare WAF / SigV4**: MUST send header `User-Agent: cnc-blog-api/1.0` on every S3 request, and MUST **exclude** `user-agent` (and `range`) from SigV4 `SignedHeaders` (`content-type;host;x-amz-content-sha256;x-amz-date` when `Content-Type` is present, else `host;x-amz-content-sha256;x-amz-date`).
  - Note: Go `net/http.Client` strips/rewrites `Host` header via `req.Host`, and `req.URL.RawPath` must be set to the AWS RFC 3986 encoded `canonical_uri` so Go doesn't re-encode or unescape `%2F` / spaces differently from the signature!

### 8. `chrono` 0.4.45 & `time` 0.3.55 -> `time`

- **JS ISO-8601 (`models/mod.rs:22-24`)**: `dt.to_rfc3339_opts(SecondsFormat::Millis, true)` -> always `YYYY-MM-DDTHH:MM:SS.sssZ` (Go layout: `t.UTC().Format("2006-01-02T15:04:05.000Z")`). Note: `chrono` **truncates** sub-millisecond nanoseconds toward zero (same as Go `time.Format`!).
- **Morgan CLF (`middleware/routing.rs:391-395`)**: `t.UTC().Format("02/Jan/2006:15:04:05 +0000")`.
- **S3 SigV4 (`s3.rs:183-184`)**: `amzDate = t.UTC().Format("20060102T150405Z")`, `dateStamp = t.UTC().Format("20060102")`.
- **Cookie `Expires` (`users_auth.rs:924`)**: hardcoded literal `Thu, 01 Jan 1970 00:00:00 GMT` (RFC 1123 with `GMT`, matching `http.TimeFormat`).

### 9. `unicode-normalization` 0.1.26 -> `golang.org/x/text/unicode/norm` v0.45.0

- Used in `rust/util-rs/src/port.rs:22-24` (`format_slug_str`):
  - ASCII fast path skips normalization.
  - Non-ASCII: `norm.NFD.String(input)`, drop runes in `'\u0300'..='\u036F'` (Combining Diacritical Marks block only), map `'đ'` and `'Đ'` -> `'d'`, trim ECMA-262 whitespace (25 chars: includes `U+FEFF`, **excludes** `U+0085` — do **not** use `strings.TrimSpace` alone since Go `unicode.IsSpace` includes `U+0085` and excludes `U+FEFF`!), ASCII-lowercase, emit `[a-z0-9]`, collapse `'-'` and JS whitespace to single `'-'` (note: leading/trailing `'-'` handling matches loop flag `hy` starting `false`!).
- `models/slug.rs` implements `speakingurl@7.0.0` (custom lookup tables, not `unicode-normalization`): Post uses `lang: false, symbols: false, truncate: 120`; Blog uses `lang: "en", symbols: true, truncate: 120`.

### 10. SSE Headers & Framing (`axum-0.8.9/src/response/sse.rs`)

- **Content-Type**: `text/event-stream` (no `; charset=utf-8`).
- **Headers**:
  - Comments SSE (`/api/posts/{slug}/comments/stream`): `Cache-Control: no-cache, no-transform`, `X-Accel-Buffering: no`.
  - Notifications & Chat SSE (`/api/notifications/stream`, `/api/chat/stream`, `/api/chat/events`): `Cache-Control: private, no-store, no-cache, no-transform`, `X-Accel-Buffering: no`.
  - Plus outer unconditional CORS headers (`Access-Control-Allow-Origin`, `Access-Control-Allow-Credentials: true`, `Vary: Origin`).
  - No `ETag`, no `Content-Length`, no `CompressionLayer`!
- **Wire framing** (verified in `axum-0.8.9/src/response/sse.rs:397-468`):
  - Named event: `event: <name>\ndata: <json>\n\n` (single space after colon, LF endings, blank line terminator).
  - Multi-line `data` splits on `\n` and `\r`, prefixing each continuation with `data: `.
  - Keep-alive comment every **15 seconds** (`.text("ping")`): `: ping\n\n` (empty field name -> `:` + ` ` + `ping` + `\n` + finalize `\n`).
  - Flush via `http.ResponseController.Flush()` (or `http.Flusher`) after every event and keep-alive!
- **Lag & shutdown**:
  - Broadcast capacity is `512` per channel; if a subscriber lags, emit `event: resync\ndata: {"resync":true}\n\n` and continue streaming.
  - On graceful shutdown (or `req.Context().Done()`), close the SSE stream promptly (on chat foreground streams with `sessionId` and `presence != background`, unregister the presence session and touch `users.last_seen_at` when dropping, unless shutdown is already in progress).
