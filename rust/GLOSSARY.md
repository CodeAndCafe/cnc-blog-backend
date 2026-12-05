# Domain & Architecture Glossary — `cnc-blog-backend` Rust Port

Canonical mapping from the Node.js/Express/Mongoose codebase (`src/`) to Rust modules, types, functions, and wire names. Every ported unit and subagent must use these exact names so crates compose cleanly into `rust/app`.

---

## 1. Workspace & Module Layout

| Original Concept / Path | Meaning | Canonical Rust Location / Name |
|---|---|---|
| `src/server.js` | HTTP server entrypoint, middleware stack, route mounting | `rust/app/src/main.rs`, `rust/app/src/server.rs` (`build_router`) |
| `src/config/db/index.js` | MongoDB connection bootstrap | `cnc_blog_db` / `rust/app/src/db.rs` (`connect_db`) |
| `src/config/passport.js` | Authentik OIDC client, user upsert, JWT issuance | `cnc_blog_auth` / `rust/app/src/oidc.rs` (`AuthentikOidc`, `OidcStateStore`) |
| `src/constant/error.js` | HTTP error status constants | `cnc_blog_constant` / `ErrorStatus` |
| `src/util/format.js` | Vietnamese diacritic-stripping slug normalizer | `cnc_blog_util` (`format_slug`) |
| `src/app/models/*` | Mongoose schemas + plugin hooks | `cnc_blog_models` (`user`, `post`, `blog`, `counter`, `soft_delete`, `slug`) |
| `src/app/middleware/*` | JWT auth guard & global error handler | `cnc_blog_middleware` (`AuthUser`, `validate_token`, `ApiError`) |
| `src/app/controllers/*` | Route business logic | `cnc_blog_controllers` (`about`, `blog`, `category`, `me`, `posts`, `upload`, `user`) |
| `src/routes/*` | Axum route tree & case-insensitive path layer | `rust/app/src/routes/` (`about`, `auth`, `blogs`, `category`, `me`, `posts`, `upload`, `users`) |

---

## 2. MongoDB Collections & Document Types

All MongoDB collection names and BSON/JSON field names MUST match the existing Mongoose documents verbatim (ADR-005).

### 2.1 Collection `users` (`src/app/models/User.js` -> `UserDoc`)

| Mongo / JSON Field | Original Type / Constraints | Canonical Rust Field & Serde Mapping |
|---|---|---|
| `_id` | `ObjectId` | `#[serde(rename = "_id", skip_serializing_if = "Option::is_none")] pub oid: Option<ObjectId>` |
| `id` | `Number` (auto-increment via `mongoose-sequence`, unique index) | `pub id: i64` |
| `username` | `String` (`maxLength: 255`, required, **not** unique) | `pub username: String` |
| `email` | `String` (`maxLength: 255`, required, unique index) | `pub email: String` |
| `password` | `String` (`maxLength: 255`, optional, bcrypt `$2b$10$`) | `#[serde(skip_serializing_if = "Option::is_none")] pub password: Option<String>` |
| `fullName` | `String` (`maxLength: 255`, required) | `#[serde(rename = "fullName")] pub full_name: String` |
| `dateOfBirth` | `String` (`maxLength: 255`, optional; SSO default `"2000-01-01"`) | `#[serde(rename = "dateOfBirth", skip_serializing_if = "Option::is_none")] pub date_of_birth: Option<String>` |
| `avatarImageUrl` | `String` (`maxLength: 255`, optional) | `#[serde(rename = "avatarImageUrl", skip_serializing_if = "Option::is_none")] pub avatar_image_url: Option<String>` |
| `authProvider` | `enum ['local','authentik','google','github',null]`, default `'local'` | `#[serde(rename = "authProvider")] pub auth_provider: Option<AuthProvider>` |
| `authProviderId` | `String` (`maxLength: 255`, optional; sparse index with `authProvider`) | `#[serde(rename = "authProviderId", skip_serializing_if = "Option::is_none")] pub auth_provider_id: Option<String>` |
| `isSSOUser` | `Boolean`, default `false` | `#[serde(rename = "isSSOUser")] pub is_sso_user: bool` |
| `createdAt` / `updatedAt` | `Date` (`timestamps: true`) | `#[serde(rename = "createdAt")] pub created_at: DateTime`, `#[serde(rename = "updatedAt")] pub updated_at: DateTime` |
| `__v` | `Number` (Mongoose version key, `0`) | `#[serde(rename = "__v")] pub version: i32` |

### 2.2 Collection `posts` (`src/app/models/Post.js` -> `PostDoc`)

| Mongo / JSON Field | Original Type / Constraints | Canonical Rust Field & Serde Mapping |
|---|---|---|
| `_id` | `ObjectId` | `#[serde(rename = "_id", skip_serializing_if = "Option::is_none")] pub oid: Option<ObjectId>` |
| `user_id` | `Number`, ref `"User"` (optional due to `require` typo) | `#[serde(skip_serializing_if = "Option::is_none")] pub user_id: Option<i64>` |
| `post_id` | `Number` (auto-increment via `mongoose-sequence`) | `pub post_id: i64` |
| `title` | `String` | `pub title: String` |
| `content` | `String` (ReactQuill HTML, required) | `pub content: String` |
| `description` | `String` (required) | `pub description: String` |
| `image` | `String` (image URL, required) | `pub image: String` |
| `categories` | `String[]` (required) | `pub categories: Vec<String>` |
| `slug` | `String` (`mongoose-slug-generator` from `title`, not unique) | `pub slug: String` |
| `deleted` | `Boolean` (`mongoose-delete`, default `false`) | `pub deleted: bool` |
| `deletedAt` | `Date` (`mongoose-delete`, optional) | `#[serde(rename = "deletedAt", skip_serializing_if = "Option::is_none")] pub deleted_at: Option<DateTime>` |
| `createdAt` / `updatedAt` | `Date` (`timestamps: true`) | `#[serde(rename = "createdAt")] pub created_at: DateTime`, `#[serde(rename = "updatedAt")] pub updated_at: DateTime` |
| `__v` | `Number` (`0`) | `#[serde(rename = "__v")] pub version: i32` |

### 2.3 Collection `blogs` (`src/app/models/Blog.js` -> `BlogDoc`)

| Mongo / JSON Field | Original Type / Constraints | Canonical Rust Field & Serde Mapping |
|---|---|---|
| `_id` | `ObjectId` | `#[serde(rename = "_id", skip_serializing_if = "Option::is_none")] pub oid: Option<ObjectId>` |
| `user_id` | `Number`, ref `"User"` | `#[serde(skip_serializing_if = "Option::is_none")] pub user_id: Option<i64>` |
| `blogId` | `Number` (auto-increment via `mongoose-sequence`) | `#[serde(rename = "blogId")] pub blog_id: i64` |
| `name` | `String` (`maxLength: 255`, required) | `pub name: String` |
| `description` | `String` (optional in schema, required in `create`) | `#[serde(skip_serializing_if = "Option::is_none")] pub description: Option<String>` |
| `image` | `String` (optional, never set by `create`) | `#[serde(skip_serializing_if = "Option::is_none")] pub image: Option<String>` |
| `level` | `String` (optional in schema, required in `create`) | `#[serde(skip_serializing_if = "Option::is_none")] pub level: Option<String>` |
| `slug` | `String` (`mongoose-slug-generator` from `["name", "description"]`) | `pub slug: String` |
| `deleted` / `deletedAt` | `Boolean` / `Option<Date>` (`mongoose-delete`) | `pub deleted: bool`, `#[serde(rename = "deletedAt", skip_serializing_if = "Option::is_none")] pub deleted_at: Option<DateTime>` |
| `createdAt` / `updatedAt` | `Date` (`timestamps: true`) | `#[serde(rename = "createdAt")] pub created_at: DateTime`, `#[serde(rename = "updatedAt")] pub updated_at: DateTime` |
| `__v` | `Number` (`0`) | `#[serde(rename = "__v")] pub version: i32` |

### 2.4 Collection `counters` (`mongoose-sequence` v6 -> `CounterDoc`)

| Mongo Field | Meaning | Canonical Rust Field |
|---|---|---|
| `_id` | `ObjectId` | `#[serde(rename = "_id", skip_serializing_if = "Option::is_none")] pub oid: Option<ObjectId>` |
| `id` | Sequence identifier (`"id"`, `"post_id"`, `"blogId"`) | `pub id: String` |
| `reference_value` | Sequence partition key (always `null` here) | `pub reference_value: Bson` (`Bson::Null`) |
| `seq` | Monotonically increasing 1-based counter | `pub seq: i64` |

---

## 3. Mongoose Plugin Equivalents & Utilities

| Original Plugin / Helper | Original Behavior | Canonical Rust Symbol |
|---|---|---|
| `mongoose-sequence` (`autoIncrement`) | Atomic increment of `counters` doc `{ id: inc_field, reference_value: null }` (`$inc: { seq: 1 }`, `upsert: true`) | `cnc_blog_models::counter::next_sequence(db, inc_field)` |
| `mongoose-delete` (`overrideMethods: "all"`) | Injects `{ deleted: { $ne: true } }` on standard reads/updates | `cnc_blog_models::soft_delete::not_deleted_filter(filter)` |
| `Model.delete(query)` | Sets `{ deleted: true, deletedAt: now }` | `cnc_blog_models::soft_delete::soft_delete_many(coll, filter)` |
| `Model.restore(query)` | Sets `{ deleted: false }` and clears `deletedAt` | `cnc_blog_models::soft_delete::restore_many(coll, filter)` |
| `Model.findWithDeleted(query)` | Queries collection without `deleted != true` guard | `cnc_blog_models::soft_delete::find_with_deleted(coll, filter)` |
| `Model.countDocumentsWithDeleted(query)` | Counts documents without `deleted != true` guard | `cnc_blog_models::soft_delete::count_with_deleted(coll, filter)` |
| `mongoose-slug-generator` (`speakingurl`) | Generates slug (`separator: "-"`, `lang: false`, `truncate: 120`, `symbols: false`) from `Post.title` or `Blog.[name, description]` | `cnc_blog_models::slug::generate_slug(parts, &SlugOptions)` |
| `formatSlug(str)` (`src/util/format.js`) | NFD normalize, strip combining marks `U+0300..=U+036F`, `đ`/`Đ` -> `d`, lowercase, trim, strip `[^a-z0-9\s-]`, whitespace -> `-`, collapse `-+` | `cnc_blog_util::format_slug(&str) -> String` |

---

## 4. Auth, Session, Middleware & Error Terms

| Original Name | Meaning | Canonical Rust Name |
|---|---|---|
| `validateToken` (`validateTokenHandler.js`) | Verifies `Authorization: Bearer <jwt>` with `ACCESS_TOKEN_SECRET`, injects `req.user` | `AuthUser` (Axum `FromRequestParts` extractor) / `validate_token` |
| `req.user` / `decoded.user` | JWT user sub-claim `{ username, email, id }` | `JwtUser { pub username: String, pub email: String, pub id: i64 }` |
| Signed JWT payload (`jsonwebtoken`) | HS256 token, 30-day TTL (`2_592_000` s) | `JwtClaims { pub user: JwtUser, pub iat: usize, pub exp: usize }` |
| `bcrypt.hash(..., 10)` / `bcrypt.compare` | Password hashing & verification (`$2b$10$...`) | `bcrypt::hash(password, 10)` / `bcrypt::verify(password, hash)` |
| `configurePassport` / `'authentik'` strategy | Authentik OIDC flow using `${issuerUrl}/{authorize,token,userinfo}` | `AuthentikConfig` + `AuthentikOidc` (`authorize_url`, `exchange_code`, `fetch_userinfo`, `upsert_sso_user`) |
| `express-session` OIDC `state` store | Ephemeral 24h CSRF `state` bound to `HttpOnly` cookie (`Secure` in prod) | `OidcStateStore` (`Arc<RwLock<HashMap<String, OidcPendingState>>>`) |
| `checkAuthentikConfigured` | Guard returning `503` if `AUTHENTIK_ISSUER` or `AUTHENTIK_CLIENT_ID` missing | `AuthentikConfig::is_enabled()` -> `503` JSON `{ "error": "..." }` |
| `ERROR_STATUS` (`src/constant/error.js`) | `VALIDATE_ERROR=400`, `UNAUTHORIZED=401`, `FORBIDDEN=403`, `NOT_FOUND=404`, `INTERNAL_SERVER=500` | `ErrorStatus` constants / `ApiError` enum |
| Standard API error JSON | `{ "status": <u16>, "message": "<str>" }` (used by controllers & `validateToken`) | `StatusMessageError { pub status: u16, pub message: String }` |
| Auth route error JSON | `{ "error": "<str>" }` (used by `/auth/*` routes) | `AuthErrorBody { pub error: String }` |
| `errorHandle` (`errorHandle.js`) | Fallback error serializer (returns `{ title, message, stack }` on uncaught errors; never hangs on 400 per ADR-004) | `ApiError::into_response` |
| Case-insensitive Express path routing | Matches `/api/Posts` and `/api/posts` identically while keeping `:slug`/`:id`/`/images/*` case intact | `CaseInsensitivePathLayer` (Tower/Axum middleware normalizing static route prefixes) |

---

## 5. Route Groups & Handler Mapping

| Route Group (Express Mount) | Reachable Endpoints | Canonical Rust Module & Handlers |
|---|---|---|
| Static `/images` | `GET`/`HEAD /images/*` | `tower_http::services::ServeDir` mounted on `images_dir` (`src/images`) |
| Health `/health` | `GET /health` | `routes::health::health_check` -> `HealthResponse { status, uptime }` |
| Auth `/auth` | `GET /authentik`, `GET /authentik/callback`, `GET /sso-callback`, `GET /logout` | `routes::auth::{authentik_login, authentik_callback, sso_callback, logout}` |
| Posts `/api/Posts` | `GET /`, `GET /:slug`, `POST /` | `controllers::posts::{list_posts, post_detail, create_post}` |
| Categories `/api/Categories` | `GET /:slug` | `controllers::category::list_categories` |
| Users `/api/Users` | `POST /`, `POST /Login`, `GET /Profile` | `controllers::user::{register, login, profile}` |
| Upload `/api/Upload` | `POST /Images` | `controllers::upload::upload_image` |
| Blogs `/api/Blogs` | `GET /`, `POST /`, `GET /:id`, `PUT /:id`, `PATCH /:id/restore`, `DELETE /:id`, `DELETE /:id/force` | `controllers::blog::{list_blogs, create_blog, edit_blog, update_blog, restore_blog, soft_delete_blog, force_delete_blog}` |
| Me `/api/Me` | `GET /stored/blogs`, `GET /trash/blogs` | `controllers::me::{stored_blogs, trash_blogs}` |
| About `/api/About` | `ALL /api/About*` | `controllers::about::index` |

---

## 6. Environment Configuration (`AppConfig`)

| Env Var | Rust Field on `AppConfig` | Type & Default |
|---|---|---|
| `PORT` | `port` | `u16` (`3001`) |
| `HOST_NAME` | `host_name` | `String` (`"0.0.0.0"`) |
| `MONGO_URI` | `mongo_uri` | `String` (`"mongodb://localhost:27017/blog_express"`) |
| `ACCESS_TOKEN_SECRET` | `access_token_secret` | `String` (required for signing/verifying JWTs) |
| `SESSION_SECRET` | `session_secret` | `String` (`"default-session-secret"`) |
| `NODE_ENV` | `is_production` | `bool` (`NODE_ENV == "production"`) |
| `CORS_ORIGIN` | `cors_origin` | `String` (`"http://localhost:3000"`) |
| `BACKEND_URL` | `backend_url` | `Option<String>` (trimmed of trailing `/`) |
| `AUTHENTIK_ISSUER` | `authentik_issuer` | `Option<String>` |
| `AUTHENTIK_CLIENT_ID` | `authentik_client_id` | `Option<String>` |
| `AUTHENTIK_CLIENT_SECRET` | `authentik_client_secret` | `Option<String>` |
| `AUTHENTIK_CALLBACK_URL` | `authentik_callback_url` | `Option<String>` |
| `APP_URL` | `app_url` | `Option<String>` |

---

## 7. Dropped / Out-of-Scope Terms

| Original Term | Disposition | Reference |
|---|---|---|
| `mongooseToObject` / `multiplemongooseToObject` (`src/util/mongoose.js`) | Dropped — Handlebars-era no-op in Rust (`serde` serializes structs directly) | ADR-002 |
| `validateEmail`, `validatePassword`, `validateConfirmPassword` (`src/util/validate.js`) | Unused by backend runtime; only ported if bridged for Wave 0 `src/util/` gate | ADR-002 |
| `BlogController.detail` (`GET /api/Blogs/:slug`) | Dropped — permanently shadowed by `GET /api/Blogs/:id` | ADR-002 |
| `cookie-parser`, `method-override` | Dropped from final Rust runtime unless recorded cases require `_method` | ADR-002 |
| `refreshToken`, `isLoggedIn`, `userRole`, `/api/users/log-out`, `/api/users/refresh-token` | Out of scope — `cnc-blog-frontend` contract drift deferred past `app lift` | ADR-003 |
