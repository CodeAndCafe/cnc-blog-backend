# CNC Blog Backend — Exhaustive API Contract

Ground-truth HTTP contract derived from `cnc-blog-backend/rust/app/src/main.rs`, `units/util.rs`, `units/util/error.rs`, `units/util/config.rs`, `units/util/middleware/{auth,routing}.rs`, `units/util/models/*.rs`, and all 10 handler modules in `units/util/handlers/`.

## Summary Counts

| Layer / Handler Module | `.route()` Paths | Method+Path Bindings | Body Limit / Middleware Group |
|---|---:|---:|---|
| `users_auth.rs` | 7 | 7 | `json_api_routes` (100 KiB, compress+decomp, morgan) |
| `blogs_me.rs` | 6 | 9 | `json_api_routes` (100 KiB, compress+decomp, morgan) |
| `posts_categories.rs` | 4 | 8 | `rich_content_routes` (4 MiB, compress+decomp, morgan) |
| `comments.rs` | 4 | 6 (5 JSON + 1 SSE) | `json_api_routes` / `sse_routes` (morgan) |
| `notifications.rs` | 4 | 4 (3 JSON + 1 SSE) | `json_api_routes` / `sse_routes` (morgan) |
| `cv.rs` | 3 | 4 | `rich_content_routes` (4 MiB, compress+decomp, morgan) |
| `interviews.rs` | 3 | 6 | `rich_content_routes` (4 MiB, compress+decomp, morgan) |
| `chat.rs` | 18 | 20 (14 JSON + 3 upload + 1 download + 2 SSE) | `json_api` / `upload` / `download` / `sse` (morgan) |
| `calls.rs` | 9 | 9 (8 JSON + 1 webhook) | `json_api_routes` / `webhook_routes` (256 KiB, morgan) |
| `system_upload.rs` | 4 | 4 (3 JSON + 1 upload) | `json_api_routes` / `upload_routes` (morgan) |
| **Handler Total** | **62** | **77** | All 34 `GET` routes also serve `HEAD` automatically |
| Nested static `ServeDir` | 1 (`/images`) | `GET`/`HEAD` `/images/*` | Unlogged, no compression, dotfile/traversal filter |
| Outer preflight & fallbacks | — | `OPTIONS *`, fallback, method-not-allowed | `ExpressApp` + `express_not_found_html` (404 HTML) |

CLI flag: `--version` or `-V` prints `cnc-blog-backend 0.1.0` and exits `0`.
Bind address: `HOST_NAME` (default `0.0.0.0`; `"localhost"` -> `127.0.0.1`; invalid IP -> `0.0.0.0`) + `PORT` (default `3001`), `TCP_NODELAY = true`.

---

## Global Middleware, Headers & Error Envelopes

### 1. Outer `ExpressApp` (`middleware/routing.rs`)
1. **`OPTIONS *` short-circuit**: Before normalization or routing, every `OPTIONS` request returns **`204 No Content`** with empty body, **no** `Content-Length`, **no** `ETag`, and:
   - `Access-Control-Allow-Origin: <matched entry from comma-separated CORS_ORIGIN, or first entry if absent/unmatched>`
   - `Access-Control-Allow-Credentials: true`
   - `Access-Control-Allow-Methods: GET,HEAD,PUT,PATCH,POST,DELETE`
   - `Access-Control-Max-Age: 86400`
   - If `Access-Control-Request-Headers` is present: echoes `Access-Control-Allow-Headers: <exact value>` and sets `Vary: Origin, Access-Control-Request-Headers`.
   - Else: `Vary: Origin`.
2. **URI normalization (`normalize_express_path`)**:
   - Captures `OriginalPath` and `OriginalRawUri` (path + query) first; query string is preserved untouched.
   - `/images` (case-insensitive first segment): lowercases only segment 0; preserves filename case and trailing `/`.
   - All other paths: strips **at most ONE** trailing `/` (so `/api/Posts/` -> `/api/posts`, while `/api/Posts//` -> `/api/posts/` -> 404).
   - Lowercases static ASCII segments per family while preserving dynamic params:
     - `health`: seg 0.
     - `auth`: all segments.
     - `api/users`, `api/upload`, `api/me`, `api/livekit`: all segments.
     - `api/blogs`, `api/interviews`, `api/comments`: seg 1 + seg 3 (`restore`, `force`, `helpful`, `like`); preserves seg 2 (`{id}`/`{slug}`).
     - `api/posts`: seg 1 + seg 3 if `comments` + seg 4 (`stream`); preserves seg 2.
     - `api/notifications`: seg 1 + seg 2 if `len==3` and (`stream` | `read-all`) else seg 3 (`read`); preserves `{id}`.
     - `api/chat`: seg 1, seg 2; seg 3 only if `len==4` and (`calls/config`, `calls/active`, `presence/heartbeat`); seg 4; seg 5 if seg 4 == `call`; seg 6 if seg 4 == `members`.
     - `api/categories`, `api/about`, `api/cv`: seg 1 only; preserves seg 2+.
3. **Unconditional CORS on all non-preflight responses** (including 404 HTML, errors, static `/images`, SSE):
   - Always sets `Access-Control-Allow-Origin: <resolved>` (even when request omits `Origin`!), `Access-Control-Allow-Credentials: true`, and ensures `Origin` is in `Vary` (appending `", Origin"` if `Vary` exists without `Origin`, else setting `"Origin"`).
   - Verified live on Rust server: `CompressionLayer` appends lowercase `Vary: accept-encoding` for every eligible response `>= 32` bytes even when the request omits `Accept-Encoding`, yielding `Vary: accept-encoding, Origin`. Responses `< 32` bytes (e.g. `{"configured":false}`, `{"call":null}`) or outside `CompressionLayer` emit `Vary: Origin`.
4. **404 / Method-Not-Allowed Fallback**:
   - Both unmatched routes and wrong HTTP methods return **`404 Not Found`** (never `405`!).
   - Headers: `Content-Type: text/html; charset=utf-8`, `Content-Security-Policy: default-src 'none'`, `X-Content-Type-Options: nosniff`, **no** `ETag`.
   - Body (LF endings + trailing `\n`, HTML-escaping `&`, `<`, `>`, `"`, `'` in `OriginalPath`):
     ```html
     <!DOCTYPE html>
     <html lang="en">
     <head>
     <meta charset="utf-8">
     <title>Error</title>
     </head>
     <body>
     <pre>Cannot <METHOD> <original_path></pre>
     </body>
     </html>
     ```
5. **Morgan `combined` logger**: Applied to `logged_router` only (**not** `/images` and **not** `OPTIONS` preflight). Redacts `?token=` query values (case-insensitive after form-url-decoding key, e.g. `%74oken=`) to `[REDACTED]` in both URI and `Referer`.

### 2. Body Limits & Compression Groups (`util.rs:28-90`)
- **`json_api_routes`**: `CompressionLayer` (gzip/br, `>= 32` bytes), `DefaultBodyLimit::max(102400)` (100 KiB), `RequestDecompressionLayer` (gzip/deflate-zlib/br, rejects unknown `Content-Encoding` with `415 Unsupported Media Type` + `Accept-Encoding: gzip,deflate,br`).
- **`rich_content_routes`**: Same layers, `DefaultBodyLimit::max(4194304)` (4 MiB).
- **`webhook_routes`**: `DefaultBodyLimit::max(262144)` (256 KiB), no compression, no decompression.
- **`upload_routes`**: `DefaultBodyLimit::disable()`, no compression, no decompression.
- **`download_routes`**: No compression, no decompression, no body limit.
- **`sse_routes`**: No compression, no decompression, no body limit.

### 3. Standard JSON & Error Envelopes (`error.rs`)
- Every JSON response via `express_json`:
  - `Content-Type: application/json; charset=utf-8`
  - Weak `ETag: W/"<hex-len>-<base64url-nopad(sha256(bytes)[:18])>"`
  - Compact JSON, **no** HTML escaping (`<`, `>`, `&` literal), **no** trailing `\n`.
- **`AppError::StatusMessage(code, msg)`** / **`BadRequest`** (400) / **`PayloadTooLarge`** (413): `{"status":<code>,"message":"<msg>"}`
- **`AppError::AuthError(code, err)`** (`/auth/*`): `{"error":"<err>"}`
- **`AppError::Internal(msg)`** (500): **`{"title":"Not Found","message":"<msg>"}`** (literal `"title":"Not Found"` preserved from legacy Express `errorHandle.js`!; `stack` omitted when `None`).
- **Calls coded error** (503/409): `{"status":<code>,"code":"<CODE>","message":"<msg>"}` + `Cache-Control: private, no-store`.
- **Sticker rate limit** (429): `{"error":"STICKER_RATE_LIMITED","message":"Bạn gửi sticker hơi nhanh, chờ một chút nhé","retryAfterMs":<u64>}` + `Retry-After: <ceil(ms/1000).max(1)>` + `Access-Control-Expose-Headers: Retry-After`.
- **`AppJson<T>` extractor**: If `Content-Type` base MIME is `application/x-www-form-urlencoded`, decodes to JSON object (repeated keys, `key[]`, numeric `key[0]` become arrays). Otherwise empty body is treated as `{}`. Invalid JSON or type mismatch -> `400` (`StatusMessage`); limit exceeded -> `413` (`StatusMessage`).

### 4. Auth Extractors
- **`AuthUser`** (Bearer only): `Authorization: Bearer <jwt>` (case-sensitive `"Bearer "`, splits on `' '`, takes index 1).
  - Missing/malformed -> `401` `{"status":401,"message":"User is not authorized or token is missing"}`.
  - Invalid/expired/non-UUID `user.id` -> `401` `{"status":401,"message":"User is not authorized or token is expired"}`.
- **`HeaderOrQueryAuth`** (used by `POST /api/chat/presence/heartbeat`, `GET /api/chat/stream`, `GET /api/chat/events`, `GET /api/chat/attachments/{id}/download`, `GET /api/notifications/stream`): Checks `Authorization: Bearer <jwt>` first, then `?token=<jwt>` (trimmed, non-empty). Same `401` messages.
- **Optional Bearer** (`GET /api/posts`, `GET /api/posts/{slug}`, `GET /api/posts/{slug}/comments`, `GET /api/cv/{username}`): Invalid/expired Bearer is silently ignored (treated as anonymous), **but** presence of any `Authorization` header switches `Cache-Control` from `public, max-age=30, stale-while-revalidate=60` to `private, no-store`!

---

## Route Inventory (All 10 Handler Files)

### 1. `users_auth.rs` (7 routes — `json_api_routes`, 100 KiB)

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 1 | `POST` | `/api/users` | Public | 201, 400, 413, 500 | Body (`AppJson`, JSON or form): `username`, `email`, `password`, `confirmPassword`, `fullName`, `dateOfBirth`, `avatarImageUrl` (all must be JS-truthy; **does NOT check `password == confirmPassword`**!). Duplicate `username` -> `400` `"User already registered!"` (duplicate `email` hits PG UNIQUE -> `500`!). Non-string `password` -> `500` `"data must be a string"`. 201: `{"message":"User registered successfully"}`. |
| 2 | `POST` | `/api/users/login` | Public | 200, 400, 401, 413, 500 | Body (`AppJson`): `username`, `password` (JS-truthy). Missing -> `400` `"All fields are mandatory!"`. Unknown user or bad pw -> `401` `"Username or password is not valid"`. Empty/null `user.password` -> `401` `"This account uses SSO login. Please use CNC SSO to sign in."`. 200: `{"token":"<jwt>","userId":"<uuid>"}`. |
| 3 | `GET` | `/api/users/profile` | Bearer | 200, 401 | Returns JWT `user` claim directly (no DB hit): `{"username":"...","email":"...","id":"<uuid>"}`. |
| 4 | `GET` | `/auth/rauthy` | Public | 302, 500, 503 | Unconfigured (`RAUTHY_ISSUER`/`RAUTHY_CLIENT_ID` unset) -> `503` `{"error":"CNC SSO is not configured on this server"}`. Configured -> sets HMAC-signed `oidc_state` cookie (`Path=/; HttpOnly; SameSite=Lax; Max-Age=86400` + `Secure` in prod) and returns `302 Found` (not 303!) to Rauthy authorize URL with PKCE S256. (Note: old `/auth/authentik` routes no longer exist.) |
| 5 | `GET` | `/auth/rauthy/callback` | Public | 302, 500, 503 | Unconfigured -> `503` `AuthError`. `?error=access_denied` -> clears `oidc_state`, `302` to `{APP_URL}/login?error=auth_failed`. Other `?error` -> clears `oidc_state`, `500` `FallbackErrorBody`. Missing `code` -> delegates to `rauthy_login`. Bad/expired `oidc_state` or failed ID token claim validation -> clears cookie, `302` failure redirect. Success -> upserts user (suffix `_<6hex>` on username clash), clears `oidc_state`, `302` to `{APP_URL}/auth/sso-callback?token=<jwt>&userId=<uuid>`. |
| 6 | `GET` | `/auth/sso-callback` | Public | 200, 400 | Query: `token`, `userId` (both non-empty). Missing -> `400` `{"error":"Missing token or userId"}`. 200: `{"token":"...","userId":"...","success":true}`. |
| 7 | `GET` | `/auth/logout` | Public | 200 | Always appends `Set-Cookie: connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly` (+ `; Secure` in prod). Conditionally appends `oidc_state=; HttpOnly; SameSite=Lax; Path=/; Max-Age=0` (+ `; Secure` in prod; note `cookie` 0.18 attribute order vs Go `http.Cookie.String()`!) **only if** `oidc_state` cookie was sent in the request. 200: `{"message":"Logged out successfully"}`. |

### 2. `blogs_me.rs` (9 routes — `json_api_routes`, 100 KiB)

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 8 | `GET` | `/api/blogs` | Public | 200 | Bare JSON array `[...]` of `BlogDoc::to_read_json()` (ordered `created_at ASC, id ASC`). Empty -> `[]`. Key order: `_id`, `id`, `user_id`?, `name`, `description`?, `image`?, `level`?, `deleted`, `deletedAt`?, `createdAt`, `updatedAt`, `slug`, `blogId`, `__v`. (Note mixed casing: `user_id` snake_case, `blogId` camelCase, `_id`/`id`/`blogId` all equal UUID string.) |
| 9 | `POST` | `/api/blogs` | Bearer | 201, 400, 401, 413, 500 | Body (`AppJson`): `name`, `description`, `level` (all JS-truthy; missing -> `400` `"All fields are required!"`). 201: `BlogCreateJson` (key order differs from read: `user_id`?, `name`, `description`?, `image`?, `level`?, `id`, `_id`, `deleted`, `createdAt`, `updatedAt`, `slug`, `blogId`, `__v`). |
| 10 | `GET` | `/api/blogs/{id}` | Bearer (owner) | 200, 400, 401, 403, 404 | `{id}` must be UUID (`400` `"Invalid Blog UUID: {id}"`). Shadows legacy Express `:slug`. Not found / deleted -> `404` `"Blog not found"`. If `blog.user_id.is_some()` and `!= auth_user.id` -> `403` `"User is not authorized to edit this blog"`. 200: `to_read_json()`. |
| 11 | `PUT` | `/api/blogs/{id}` | Bearer (**no owner check!**) | 200, 400, 401, 413, 500 | Whitelisted fields: `name`, `description`, `image`, `level`, `slug`, `user_id` (`$`-prefixed & unknown keys ignored). **Preserves Rust/Express quirk: does NOT check blog ownership or return 404 on missing ID.** 200: `{"acknowledged":true,"modifiedCount":N,"upsertedId":null,"upsertedCount":0,"matchedCount":N}` (`N` is 0 or 1). |
| 12 | `DELETE` | `/api/blogs/{id}` | Bearer (**no owner check!**) | 200, 400, 401 | Soft-deletes blog. 200: `UpdateWriteOpResultJson` (`N` = 0 or 1). |
| 13 | `PATCH` | `/api/blogs/{id}/restore` | Bearer (**no owner check!**) | 200, 400, 401 | Restores soft-deleted blog. 200: `UpdateWriteOpResultJson`. |
| 14 | `DELETE` | `/api/blogs/{id}/force` | Bearer (**no owner check!**) | 200, 400, 401 | Permanently deletes blog. 200: `{"acknowledged":true,"deletedCount":N}`. |
| 15 | `GET` | `/api/me/stored/blogs` | **Public** | 200 | Unauthenticated! 200: `{"deletedCount":<u64>,"blogs":[...]}` (active blogs + count of `deleted = TRUE`). |
| 16 | `GET` | `/api/me/trash/blogs` | **Public** | 200 | Unauthenticated! 200: `{"blogs":[...]}` (soft-deleted blogs). |

### 3. `posts_categories.rs` (8 routes — `rich_content_routes`, 4 MiB)

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 17 | `GET` | `/api/posts` | Public (opt Bearer) | 200 | Query: `pageNumber`, `pageSize` (ECMA-262 truthiness & `Array.prototype.slice` semantics via `RawQuery`!). Unpaginated: `{"posts":[...]}`. Paginated (both truthy): `{"posts":[...],"totalPosts":N,"totalPage":<num|null>,"currentPage":<num|null>}` (note singular `totalPage`!). Each item is `to_list_json()` (top-level `content: ""`, `translations` entries omit `content`, key order starts `id`, `_id`, `user_id`?, ..., `post_id` snake_case, `defaultLocale`, `availableLocales`, `translations`, `__v`) + appended `authorProfile`? (if user exists), `isOwner`, `canEdit`. `Cache-Control`: `public, max-age=30, stale-while-revalidate=60` (or `private, no-store` if `Authorization` header present). |
| 18 | `POST` | `/api/posts` | Bearer | 201, 400, 401, 413, 500 | Supports legacy flat (`title`, `content`, `description`, `image`, `categories`) and multilingual (`defaultLocale` in `vi|en|ja`, `translations`). Missing -> `400` `"All fields are required!"` (or `"Translation for '<loc>' requires title, description, and content"`). 201: `{"message":"Post created successfully","post":<PostCreateJson>}` (no `authorProfile`/`isOwner`/`canEdit`; `user_id` first, then `title`..`categories`, `id`, `_id`, `deleted`, `createdAt`, `updatedAt`, `slug`, `post_id`, `defaultLocale`, `availableLocales`, `translations`, `__v`). |
| 19 | `GET` | `/api/posts/{slug}` | Public (opt Bearer) | 200, 404 | Resolves active post by UUID `id`, exact `slug`, or `format_slug_str(slug)`. Missing -> `404` `"Post not found!"`. 200: full `to_read_json()` (includes `content` & `translations.*.content`) + `authorProfile`?, `isOwner`, `canEdit`. Same `Cache-Control` rule as `GET /api/posts`. |
| 20 | `PUT` | `/api/posts/{slug}` | Bearer (owner) | 200, 400, 401, 403, 404, 413 | `slug` stays immutable. Not owner -> `403` `"You are not authorized to edit this post"`. Missing -> `404` `"Post not found!"`. 200: `{"message":"Post updated successfully","post":<enriched full read json>}`. |
| 21 | `PATCH` | `/api/posts/{slug}` | Bearer (owner) | 200, 400, 401, 403, 404, 413 | Same handler (`is_patch = true` for partial translation/field semantics). |
| 22 | `DELETE` | `/api/posts/{slug}` | Bearer (owner) | 200, 401, 403, 404 | Soft-deletes post. Not owner -> `403` `"You can only delete your own posts"`. 200: `{"message":"Post deleted successfully","deleted":true,"postId":"<uuid>","slug":"<slug>"}`. |
| 23 | `GET` | `/api/me/posts` | Bearer | 200, 401 | Up to 500 active post summaries authored by caller (`isOwner: true`, `canEdit: true`). 200: `{"posts":[...]}` + `Cache-Control: private, no-store`. |
| 24 | `GET` | `/api/categories/{slug}` | Public | 200, 500 | Bare JSON array `["cat1","cat2"]` (sorted ASC). Uses PostgreSQL `~*` (case-insensitive regex) and returns **all sibling categories** from matching posts, **including soft-deleted posts** (`mongoose-delete` parity). Invalid PG regex -> `500`. |

### 4. `comments.rs` (6 routes — 5 `json_api_routes` 100 KiB + 1 `sse_routes`)

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 25 | `GET` | `/api/posts/{slug}/comments` | Public (opt Bearer) | 200, 404 | Missing post -> `404` `"Post not found"` (no `!`, unlike `posts_categories.rs`!). 200: `{"postId":"...","postSlug":"...","totalCount":N,"comments":[<CommentViewJson>]}`. 2-level tree; `parentId`, `replyToCommentId`, `replyToUser` are `null` when absent; `mentionedUsernames` and `replies` are `[]` when empty. |
| 26 | `POST` | `/api/posts/{slug}/comments` | Bearer | 201, 400, 401, 404, 413 | Body: `content` (stripped of `<`/`>`/control except `\n`, max 4000 chars), optional `parentId`, `replyToCommentId` (flattened to 2 levels via `target.parent_id.unwrap_or(target.id)`). Empty -> `400` `"Comment content cannot be empty"`. Creates deduplicated notifications (`reply`, `mention`, `post_comment`) and broadcasts SSE. 201: `{"message":"Comment posted successfully","comment":<CommentViewJson>}`. |
| 27 | `PUT` | `/api/comments/{id}` | Bearer (author) | 200, 400, 401, 403, 404, 413 | Body: `content`. Not author -> `403` `"You are not authorized to edit this comment"`. 200: `{"message":"Comment updated successfully","comment":<CommentViewJson>}` (`replies: []`). |
| 28 | `DELETE` | `/api/comments/{id}` | Bearer (author or post owner) | 200, 400, 401, 403, 404 | Soft-deletes comment and replies. 200: `{"message":"Comment deleted successfully","deletedIds":["<uuid>",...]}`. |
| 29 | `POST` | `/api/comments/{id}/like` | Bearer | 200, 400, 401, 404 | Atomically toggles like; sends `comment_like` notification if newly liked, not self, and no existing unread like notif. 200: `{"commentId":"<uuid>","likeCount":N,"hasLiked":bool}`. |
| 30 | `GET` | `/api/posts/{slug}/comments/stream` | Public | 200 (SSE), 404 | Missing post -> `404` JSON `"Post not found"`. 200: `Content-Type: text/event-stream`, `Cache-Control: no-cache, no-transform`, `X-Accel-Buffering: no`. Initial event: `event: connected`, `data: {"postId":"...","postSlug":"..."}`. Live events: `event: comment` (`kind`: `comment_created`, `comment_updated`, `comment_deleted`, `comment_liked`). Lag: `event: resync`, `data: {"resync":true}`. Keep-alive: `: ping` every 15s. |

### 5. `notifications.rs` (4 routes — 3 `json_api_routes` 100 KiB + 1 `sse_routes`)

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 31 | `GET` | `/api/notifications` | Bearer | 200, 401 | Query: `limit` (default 30, clamped `1..=100`). 200: `{"unreadCount":N,"notifications":[<NotificationViewJson>]}`. |
| 32 | `POST` | `/api/notifications/read-all` | Bearer | 200, 401 | Marks all read, emits `notifications_read_all` SSE. 200: `{"unreadCount":0}`. |
| 33 | `PATCH` | `/api/notifications/{id}/read` | Bearer | 200, 400, 401, 404 | Marks one read (scoped to `recipient_user_id`). Missing -> `404` `"Notification not found"`. 200: `{"id":"<uuid>","isRead":true,"unreadCount":N}`. |
| 34 | `GET` | `/api/notifications/stream` | Bearer or `?token=` | 200 (SSE), 401 | `Content-Type: text/event-stream`, `Cache-Control: private, no-store, no-cache, no-transform`, `X-Accel-Buffering: no`. Initial: `event: connected`, `data: {"unreadCount":N}`. Live: `event: notification` (`recipientUserId` omitted from JSON; `kind`: `notification_created`, `notification_read`, `notifications_read_all`). Lag: `event: resync`. Keep-alive: `: ping` every 15s. |

### 6. `cv.rs` (4 routes — `rich_content_routes`, 4 MiB)

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 35 | `GET` | `/api/me/cv` | Bearer | 200, 401, 404 | Missing user row -> `404` `"User account not found"`. Synthesizes starter `CvProfile` if not yet customized (`isCustomized: false`). Up to 12 posts (`isOwner: true, canEdit: true`). 200: `{"user":<PublicUserSummary>,"cv":<CvProfile>,"posts":[...],"isCustomized":bool,"isOwner":true,"updatedAt":"<iso>"}` + `Cache-Control: private, no-store`. (Note: Rust starter CV Vietnamese copy in `models/cv.rs` contains em-dash `—` — confirm whether to preserve verbatim for byte parity.) |
| 36 | `PUT` | `/api/me/cv` | Bearer | 200, 400, 401, 404, 413 | Body: flattened `CvProfile` + optional `syncAccountProfile: bool`. Validated & sanitized (max 50 blocks, 20 social links; 15 valid presets, 5 layouts, 5 cover styles, 15 block types). Upserts in transaction. 200: `{"message":"CV saved successfully","user":...,"cv":...,"posts":[...],"isCustomized":true,"isOwner":true,"updatedAt":"<iso>"}` (no explicit `Cache-Control`). |
| 37 | `GET` | `/api/cv` | Public | 200 | Sitemap index (max 50,000 published CVs). 200: `{"cvs":[{"username":"...","updatedAt":"<iso>"}]}` + `Cache-Control: public, max-age=60`. |
| 38 | `GET` | `/api/cv/{username}` | Public (opt Bearer) | 200, 404 | Query: `includePosts` (defaults true; `"false"` or `"0"` -> `false`). Reserved username (32 slugs, case-insensitive) -> `404` `"CV not found"`. Unknown user -> `404` `"User CV not found"`. Private & non-owner -> `404` `"This CV is currently private"`. `posts` is `[]` if `!includePosts || !cv.theme.showPosts`. `Cache-Control`: `public, max-age=30, stale-while-revalidate=60` (or `private, no-store` if `Authorization` header present). |

### 7. `interviews.rs` (6 routes — `rich_content_routes`, 4 MiB)

Every route enforces `AuthUser` Bearer JWT (members-only).

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 39 | `GET` | `/api/interviews` | Bearer | 200, 401 | Query: `search`, `difficulty`, `outcome`, `tag` (`"all"` disables filter), `sort` (`"newest"` | `"helpful"` | `"mine"`). `stats` is computed over **all** active interviews (before filtering!). 200: `{"interviews":[<InterviewViewJson>],"stats":{"total":N,"companiesCount":N,"offerRate":<0..100 int floor>}}`. Anonymous author renders `{"username":"","fullName":"Thành viên ẩn danh","avatarUrl":"","isAnonymous":true}`. |
| 40 | `POST` | `/api/interviews` | Bearer | 201, 400, 401, 413 | Body: `company`, `role`, `content` required (else `400` `"Company, role, and experience content are mandatory!"`); optional `level`, `location`, `interviewDate`, `difficulty`, `outcome`, `roundsSummary`, `questions` (max 30), `tips`, `salaryRange`, `tags` (max 12), `isAnonymous`. 201: `{"message":"Interview experience shared successfully","interview":<InterviewViewJson>}`. |
| 41 | `GET` | `/api/interviews/{id}` | Bearer | 200, 401, 404 | Resolves by UUID or slug. Missing -> `404` `"Interview experience not found"`. 200: bare `InterviewViewJson`. |
| 42 | `PUT` | `/api/interviews/{id}` | Bearer (owner) | 200, 400, 401, 403, 404, 413 | Not owner -> `403` `"You are not authorized to edit this interview experience"`. 200: `{"message":"Interview experience updated successfully","interview":<InterviewViewJson>}`. |
| 43 | `DELETE` | `/api/interviews/{id}` | Bearer (owner) | 200, 401, 403, 404 | Soft-deletes. Not owner -> `403` `"You are not authorized to delete this interview experience"`. 200: `{"message":"Interview experience deleted successfully"}`. |
| 44 | `POST` | `/api/interviews/{id}/helpful` | Bearer | 200, 401, 404 | Toggles caller's helpful vote. 200: `{"helpfulCount":N,"hasMarkedHelpful":bool}`. |

### 8. `chat.rs` (20 routes)

#### JSON Routes (14 — `json_api_routes`, 100 KiB)

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 45 | `GET` | `/api/chat/stickers` | **Public** | 200 | Unauthenticated! Static catalog (3 packs: `capybara`, `cat_meme`, `husky`; base URL from `S3_PUBLIC_URL` or `https://s3.codeandcafe.com/cnc-blog`). 200: `{"packs":[...]}` + `Cache-Control: public, max-age=3600`. |
| 46 | `GET` | `/api/chat/users` | Bearer | 200, 401 | Query: `q`, `limit` (default 20, clamped `1..=50`). Excludes caller; hydrates live presence (`isOnline`, `lastSeenAt`, `onlineClients`). 200: `{"users":[<ChatUserDirectoryJson>]}` + `Cache-Control: private, no-store`. |
| 47 | `GET` | `/api/chat/presence` | Bearer | 200, 400, 401 | Query: `userIds` (alias `user_ids`), comma-separated UUIDs (deduped, capped at 100; omits -> all conversation peers + caller). Empty `userIds=,,,` -> `{"presence":{}}`. 200: `{"presence":{"<uuid>":{"userId":"...","isOnline":bool,"onlineClients":[...],"lastSeenAt":<iso|null>}}}` + `Cache-Control: private, no-store`. |
| 48 | `POST` | `/api/chat/presence/heartbeat` | Bearer or `?token=` (before JSON!) | 200, 400, 401, 413 | `HeaderOrQueryAuth` runs **before** `AppJson` so unauth always returns `401`. Body: `sessionId` (no control chars, trimmed `1..=64` Unicode chars), `client` (`"web"` | `"mobile"`), `active` (bool, required). 45s TTL, max 32 sessions/user (evicts oldest). 15s background sweeper persists `users.last_seen_at = NOW()` on offline transition. 200: `{"ok":true,"userId":"...","isOnline":bool,"onlineClients":[...],"lastSeenAt":<iso|null>}` + `Cache-Control: private, no-store`. |
| 49 | `GET` | `/api/chat/conversations` | Bearer | 200, 401 | Query: `limit` (default 50, clamped `1..=100`). 200: `{"totalUnread":N,"conversations":[<ChatConversationViewJson>]}` + `Cache-Control: private, no-store`. |
| 50 | `POST` | `/api/chat/direct` | Bearer | 200, 201, 400, 401, 404, 413 | Body: `recipientUserId` or `recipientUsername`. Missing both -> `400` `"recipientUserId or recipientUsername is required"`. Self-DM -> `400` `"Cannot start a direct conversation with yourself"`. Unknown -> `404` `"Recipient user not found"`. `201` if newly created, `200` if existing: `{"conversation":<ChatConversationViewJson>}`. |
| 51 | `POST` | `/api/chat/groups` | Bearer | 201, 400, 401, 413 | Body: `title` (sanitized, max 80 chars), `memberIds` (UUID list; requires >= 1 other valid user, total <= 50). 201: `{"conversation":<ChatConversationViewJson>}`. |
| 52 | `POST` | `/api/chat/conversations/{id}/members` | Bearer (member) | 200, 400, 401, 403, 404, 413 | Group only (`400` `"Cannot add members to a direct conversation"`). Body: `memberIds`. Non-member -> `403`. Missing conv -> `404`. 200: `{"conversation":<ChatConversationViewJson>}`. |
| 53 | `PATCH` | `/api/chat/conversations/{id}/members/{member_id}/nickname` | Bearer (member) | 200, 400, 401, 403, 404, 413 | Group only (`400` `"This action is only supported for group conversations"`). Body: `nickname` (optional/null/empty clears, max 64 chars). Target not in group -> `404` `"Member not found in this conversation"`. 200: `{"conversation":...}` + `Cache-Control: private, no-store`. |
| 54 | `GET` | `/api/chat/conversations/{id}/messages` | Bearer (member) | 200, 400, 401, 403, 404 | Query: `limit` (default 50, clamped `1..=100`). 200: `{"conversation":...,"messages":[<ChatMessageViewJson>]}` + `Cache-Control: private, no-store`. |
| 55 | `POST` | `/api/chat/conversations/{id}/messages` | Bearer (member) | 201, 400, 401, 403, 404, 413, 429 | Body: `content`?, `sharedPostRef`?, `stickerPackId`? (alias `sticker_pack_id`), `stickerId`? (alias `sticker_id`). Rejects sticker + sharedPostRef, partial sticker pair, unknown sticker, or all empty. Sticker rate limit: 400ms cooldown, 8/10s per `(user, conv)` -> `429` (`StickerRateLimitedResponse` + `Retry-After` + `Access-Control-Expose-Headers: Retry-After`). 201: `{"message":...,"conversation":...}`. |
| 56 | `POST` | `/api/chat/conversations/{id}/read` | Bearer (member) | 200, 400, 401, 403, 404 | Updates `last_read_at`, emits `conversation_read` SSE to caller only. 200: `{"conversationId":"<uuid>","unreadCount":0,"totalUnread":N}`. |
| 57 | `POST` | `/api/chat/messages/{id}/reactions` | Bearer (member) | 200, 400, 401, 403, 404, 413 | Body: `emoji` (validated: max 16 scalars, 32 UTF-8 bytes, max 20 distinct per message). 200: `{"conversationId":"...","messageId":"...","emoji":"...","reacted":bool,"reactions":[<ChatReactionSummaryJson>]}`. |
| 58 | `POST` | `/api/chat/forward-post` | Bearer | 201, 400, 401, 403, 404, 413 | Body: `postRef`, `conversationIds`?, `dmAuthor`?, `recipientUserIds`?, `content`? (1..=50 unique targets; validates all targets before writing). 201: `{"forwardedCount":N,"conversations":[...],"messages":[...]}`. |

#### Upload / Download / SSE Routes (6)

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 59 | `POST` | `/api/chat/conversations/{id}/attachments` | Bearer (member) | 201, 400, 401, 403, 404, 413, 500 | `upload_routes` (no outer limit). Checks membership before reading multipart. 1..=5 `"file"` parts + optional `"content"` part (<= 32 KiB). Caps: 50 MB/file, 100 MB total -> `413`. Empty file -> `400` `"Empty files are not allowed"`. Stores in S3 (`S3_CHAT_BUCKET` / `S3_BUCKET`) or local `{IMAGES_DIR}/chat-attachments/{conv_id}/{att_id}`; rolls back uploads on PG failure. 201: `{"message":...,"conversation":...,"attachments":[<ChatAttachmentViewJson>]}`. |
| 60 | `POST` | `/api/chat/conversations/{id}/avatar` | Bearer (member) | 200, 400, 401, 403, 404, 413, 500 | `upload_routes`. Group only. Multipart `"file"` or fallback `"avatar"`, <= 5 MB -> `413`. Strict magic bytes **AND** declared `Content-Type` in `image/jpeg|png|webp|gif` (rejects SVG/HTML/XML). 200: `{"conversation":...}` + `Cache-Control: private, no-store`. |
| 61 | `DELETE` | `/api/chat/conversations/{id}/avatar` | Bearer (member) | 200, 400, 401, 403, 404 | Group only. Clears `avatar_url = ""`. 200: `{"conversation":...}` + `Cache-Control: private, no-store`. |
| 62 | `GET` | `/api/chat/attachments/{id}/download` | Bearer or `?token=` (member) | 200, 206, 400, 401, 403, 404, 416, 500, 503 | `download_routes` (no compression; auto `HEAD`). Query: `token`, `inline` (`"1"` or `"true"`). Supports `Range` header -> `206`/`416`. Active web MIME forced to `application/octet-stream`. Headers: `Content-Disposition: (inline|attachment); filename="<ascii>"; filename*=UTF-8''<rfc5987>`, `Accept-Ranges: bytes`, `X-Content-Type-Options: nosniff`, `Cache-Control: private, max-age=3600`, `Access-Control-Expose-Headers: Content-Disposition, Content-Length, Content-Range, Accept-Ranges`, `Content-Length`, optional `Content-Range`, and `Content-Security-Policy: sandbox` when served inline. S3 backend without `state.s3` -> `503`. |
| 63 | `GET` | `/api/chat/stream` | Bearer or `?token=` | 200 (SSE), 401 | `sse_routes`. Query: `token`, `presence` (`"background"` suppresses drop cleanup), `sessionId` (alias `session_id`). **Never passively marks user online on connect!** On drop of non-background stream with valid `sessionId` (unless shutting down), removes session & touches `last_seen_at`. Headers: `Content-Type: text/event-stream`, `Cache-Control: private, no-store, no-cache, no-transform`, `X-Accel-Buffering: no`. Initial: `event: connected`, `data: {"totalUnread":N}`. Live: `event: chat` and `event: presence_updated`. Lag: `event: resync`. Keep-alive: `: ping` every 15s. |
| 64 | `GET` | `/api/chat/events` | Bearer or `?token=` | 200 (SSE), 401 | Compatibility alias for `GET /api/chat/stream` (identical handler). |

### 9. `calls.rs` (9 routes — 8 `json_api_routes` 100 KiB + 1 `webhook_routes` 256 KiB)

All 8 `/api/chat/calls*` endpoints emit `Cache-Control: private, no-store`. Background reaper runs every 15s (ringing > 45s -> `missed`/`timeout`; empty active > 120s -> `ended`/`empty_timeout`).

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 65 | `GET` | `/api/chat/calls/config` | Bearer | 200, 401 | 200: `{"configured":false}` (omits `livekitUrl` when unconfigured!) or `{"configured":true,"livekitUrl":"wss://..."}`. Never exposes key/secret. |
| 66 | `GET` | `/api/chat/calls/active` | Bearer | 200, 401 | Lists all `ringing`/`active` calls in caller's conversations. 200: `{"calls":[<ChatCallViewJson>]}`. |
| 67 | `GET` | `/api/chat/conversations/{id}/call/active` | Bearer (member) | 200, 400, 401, 403, 404 | 200: `{"call":<ChatCallViewJson | null>}` (always includes `"call":null` when none!). |
| 68 | `POST` | `/api/chat/conversations/{id}/call/start` | Bearer (member) | 200, 201, 400, 401, 403, 404, 413, 503 | Body: optional `callType` (`"audio"` default, or `"video"`; else `400` `"callType must be 'audio' or 'video'"`). Validates UUID, `callType`, and membership **before** checking LiveKit config (`503` `{"status":503,"code":"LIVEKIT_NOT_CONFIGURED","message":"Video/audio calling is not configured on this server"}`). `201` if new call, `200` if joined existing: `{"call":...,"livekitUrl":"...","token":"<lk-jwt>","roomName":"cnc-call-<uuid>","identity":"<user-uuid>","joinedExisting":bool}`. |
| 69 | `POST` | `/api/chat/calls/{call_id}/join` | Bearer (member) | 200, 400, 401, 403, 404, 409, 503 | Already ended -> `409` `{"status":409,"code":"CALL_ALREADY_ENDED","message":"Call has already ended"}`. 200: `CallTokenResponse` (`joinedExisting: true`). |
| 70 | `POST` | `/api/chat/calls/{call_id}/decline` | Bearer (member) | 200, 400, 401, 403, 404 | Idempotent if already terminal. 200: `{"call":<ChatCallViewJson>}`. |
| 71 | `POST` | `/api/chat/calls/{call_id}/leave` | Bearer (member) | 200, 400, 401, 403, 404 | Idempotent if already terminal. 200: `{"call":<ChatCallViewJson>}`. |
| 72 | `POST` | `/api/chat/calls/{call_id}/end` | Bearer (initiator / group admin / either direct member) | 200, 400, 401, 403, 404 | Unauthorized member -> `403` `"Only the call initiator or a group admin can end this call"`. 200: `{"call":<ChatCallViewJson>}`. |
| 73 | `POST` | `/api/livekit/webhook` | LiveKit HS256 JWT + SHA-256 body | 200, 400, 401, 413, 503 | `webhook_routes` (256 KiB raw body, accepts `application/webhook+json`). Unconfigured -> `503` `LIVEKIT_NOT_CONFIGURED` (with `Cache-Control: private, no-store`). Bad/missing auth or digest -> `401`. Handles `participant_joined`, `participant_left`, `room_finished`; unknown events or unknown rooms return `200` `{"ok":true}` (no `Cache-Control`). |

### 10. `system_upload.rs` (4 handler routes + static `/images`)

| # | Method | Path Pattern | Auth | Status Codes | Request / Response Envelope & Quirks |
|---|---|---|---|---|---|
| 74 | `GET` | `/health` | Public | 200 | 200: `{"status":"ok","uptime":<f64>}` (`uptime < 0.0001` clamped to `0.0`). |
| 75 | `ANY` | `/api/about` | Public | 200 | Any method except `OPTIONS` (preflight -> 204). 200: `{"status":"ok","name":"CNC Blog Backend API","timestamp":"<YYYY-MM-DDTHH:MM:SS.sssZ>"}`. |
| 76 | `ANY` | `/api/about/{*rest}` | Public | 200 | Same handler & response for any subpath. |
| 77 | `POST` | `/api/upload/images` | **Public** | 200, 400, 413, 500 | `upload_routes` (no outer limit). Unauthenticated! Expects single multipart `"file"` part. Non-multipart or no file -> `400` `"No file uploaded"`. Unexpected file field name or > 1 file -> deletes already-written file and returns **`500`** `AppError::Internal("Unexpected field")` (`{"title":"Not Found","message":"Unexpected field"}`). S3 mode enforces 20 MB cap (`413` `"Uploaded image exceeds 20 MB limit"`) and writes `blog/images/{now_ms}-{basename}`; local mode writes `{IMAGES_DIR}/{now_ms}-{basename}` (no size cap) and builds URL from `BACKEND_URL` or `{scheme}://{Host}` (ignores `X-Forwarded-Proto`). 200: `{"message":"Upload success","filePath":"<url>"}`. |
| S1 | `GET`/`HEAD` | `/images/{*path}` | Public | 200, 206, 304, 404 | Nested `ServeDir` (unlogged, no compression). Rejects dotfiles, `..`, NUL (raw & percent-decoded, `/` & `\`) and non-GET/HEAD -> Express 404 HTML. 2xx: `Cache-Control: public, max-age=31536000, immutable`, `Accept-Ranges: bytes`, weak `ETag: W/"..."`, `; charset=utf-8` appended to `text/*`, `application/json`, `application/javascript`. |

---

## Subtle Rust Behaviors Go Workers MUST Match (Checklist)

1. **`AppError::Internal` 500 JSON shape** has literal `"title":"Not Found"` (not `"Internal Server Error"`).
2. **Wrong HTTP method returns `404` HTML**, never `405`, and preserves the **raw unnormalized** `OriginalPath` in `<pre>Cannot METHOD /path</pre>`.
3. **JSON key ordering & mixed casing**:
   - `BlogDoc`: `_id`, `id`, `user_id` (snake_case), `blogId` (camelCase), `__v`. Create puts `user_id` first; read puts `_id`, `id` first.
   - `PostDoc`: `id`, `_id` (reversed vs Blog!), `user_id` (snake_case), `post_id` (snake_case), `defaultLocale`, `availableLocales`, `translations` (alphabetical locale keys: `en`, `ja`, `vi`), `__v`. List endpoint sets `content: ""` and omits `translations.*.content`.
   - `PaginatedPostsResponse`: singular `totalPage` (not `totalPages`).
4. **Null vs Empty Array vs Omitted**:
   - Always `[]` (never `null`): `blogs`, `posts`, `categories`, `availableLocales`, `comments`, `mentionedUsernames`, `replies`, `notifications`, `cvs`, `interviews`, `questions`, `tags`, `packs`, `users`, `onlineClients`, `conversations`, `members`, `messages`, `reactions` (on `ToggleReactionResponse`), `calls`, `participants`, `userIds`, `deletedIds` (on `CommentDeleteResponse`).
   - **Omitted when empty** (`skip_serializing_if = "Vec::is_empty"`): `ChatMessageViewJson.attachments`, `ChatMessageViewJson.reactions`, `CommentStreamEvent.deletedIds`.
   - **Explicit `null` when absent** (NOT omitted): `UpdateWriteOpResultJson.upsertedId`, `OptionalCallResponse.call`, `ChatConversationViewJson.avatarUrl`, `ChatParticipantJson.nickname`, `ChatParticipantJson.lastSeenAt`, `ChatMessageSenderJson.nickname`, `ChatUserDirectoryJson.lastSeenAt`, `PresenceHeartbeatResponse.lastSeenAt`, `PresenceItemJson.lastSeenAt`, `PresenceStreamEvent.lastSeenAt`, `CommentViewJson.{parentId,replyToCommentId,replyToUser}`, `CommentStreamEvent.parentId`.
   - **Omitted when absent** (`skip_serializing_if = "Option::is_none"`): `CallConfigResponse.livekitUrl`, `ChatConversationViewJson.{peerUser,lastMessageSenderId}`, `ChatMessageViewJson.{sharedPost,sticker}`, `ChatCallViewJson.{answeredAt,endedAt,endReason}`, `ChatCallParticipantViewJson.{joinedAt,leftAt}`, optional fields on SSE event structs, `user_id`/`deletedAt` on Post/Blog, `authorProfile` on Post, `FallbackErrorBody.stack`.
5. **No HTML escaping & no trailing newline** in JSON responses (`<`, `>`, `&` must stay raw).
6. **Exact punctuation & legacy auth gaps**:
   - `"Post not found!"` (with `!`) in `posts_categories.rs` vs `"Post not found"` (no `!`) in `comments.rs` and `chat.rs` `forward-post`.
   - `POST /api/users` ignores `password != confirmPassword`.
   - `PUT/DELETE/PATCH /api/blogs/{id}` do not verify ownership; `GET /api/me/stored/blogs`, `GET /api/me/trash/blogs`, `GET /api/chat/stickers`, and `POST /api/upload/images` are all **public**.
   - `GET /api/categories/{slug}` includes soft-deleted posts and returns all sibling categories of matching posts.
   - `GET /auth/logout` clears `connect.sid=cleared; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly` (+ `; Secure` in prod), and only emits the `oidc_state` clear cookie when `oidc_state` is in the request.
7. **Unconditional CORS**: `Access-Control-Allow-Origin` and `Access-Control-Allow-Credentials: true` are sent even when the request has no `Origin` header (falling back to the first entry of `CORS_ORIGIN`). `OPTIONS` always returns `204` with `Access-Control-Max-Age: 86400` and no `Content-Length`.
8. **Auth before body parse** on `POST /api/chat/presence/heartbeat` (and all `AuthUser` routes), so invalid/empty JSON without a valid JWT returns `401`, not `400`.
9. **SSE framing**: `text/event-stream` (no charset), `event: <name>\ndata: <json>\n\n`, keep-alive `: ping\n\n` every 15s, `X-Accel-Buffering: no`, `event: resync\ndata: {"resync":true}\n\n` on lag, distinct `Cache-Control` for public comments SSE vs private notifications/chat SSE.
10. **Production startup validation (`NODE_ENV=production`)**: Requires explicit `PORT`, `HOST_NAME`, `DATABASE_URL` (or `POSTGRES_URL`), `ACCESS_TOKEN_SECRET`, `SESSION_SECRET`, `CORS_ORIGIN`, `APP_URL`, `BACKEND_URL`, `IMAGES_DIR`; plus all-or-nothing groups for `RAUTHY_*` (4 vars), `LIVEKIT_*` (3 vars), and `S3_*` (6 core vars; `S3_CHAT_BUCKET` optional, defaults to `S3_BUCKET`).
