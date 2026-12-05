# Rust Migration Research: `passport`

## 1. Metadata & Primary Sources

- **npm package (`package.json:28`)**: `"passport": "^0.7.0"`
- **Locked version (`package-lock.json`)**: `passport@0.7.0` (`https://registry.npmjs.org/passport/-/passport-0.7.0.tgz`)
  - Direct dependencies: `passport-strategy@1.0.0`, `pause@0.0.1`, `utils-merge@1.0.1`
- **Target toolchain**: `rustc 1.100.1` (Rust 2024 / 2021 edition)
- **Primary sources inspected**:
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\server.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\config\passport.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\routes\auth.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\app\middleware\validateTokenHandler.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\app\middleware\errorHandle.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\constant\error.js`
  - `passport@0.7.0` source: `lib/authenticator.js`, `lib/middleware/initialize.js`, `lib/middleware/authenticate.js`, `lib/http/request.js`, `lib/sessionmanager.js`, `lib/strategies/session.js`, `lib/framework/connect.js` (note: `node_modules/` is not checked into the repository; sources were verified directly from the locked `registry.npmjs.org` tarball)
  - `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`
  - Axum `0.8.9` (`https://docs.rs/axum/0.8.9/axum/`) & `axum-extra` `0.12.6` (`https://docs.rs/axum-extra/0.12.6/axum_extra/`)

---

## 2. Exact Current Node.js Behavior in `cnc-blog-backend`

### 2.1 Global Middleware Initialization (`src/server.js`)

In `src/server.js:9, 16, 46-49`:

```js
const passport = require("passport");
const { configurePassport } = require("./config/passport");
// ... after cookieParser() and express-session ...
app.use(passport.initialize());
app.use(passport.session());
configurePassport();
```

1. **`passport.initialize()`** (`src/server.js:47`, `passport@0.7.0/lib/middleware/initialize.js:48-100`):
   - Attaches `req.login` / `req.logIn`, `req.logout` / `req.logOut`, `req.isAuthenticated`, `req.isUnauthenticated`, and `req._sessionManager = passport._sm` on every incoming request (`initialize.js:52-59`).
   - With default `compat: true` (`initialize.js:65-96`), sets `passport._userProperty = 'user'` and `req._passport = { instance: passport }`.
   - Note from `passport@0.7.0/lib/authenticator.js:108-116`: `passport.initialize()` is largely legacy compat in `0.6+`, though in `cnc-blog-backend` it is the middleware that makes `req.logout()` available on `GET /auth/logout` (which does not pass through `passport.authenticate(...)`).

2. **`passport.session()`** (`src/server.js:48`, `passport@0.7.0/lib/authenticator.js:247-249`, `lib/strategies/session.js:96-128`):
   - Runs the built-in `'session'` strategy on every HTTP request.
   - Checks `req.session['passport'].user` (`strategies/session.js:102-104`).
   - Because **no route in `cnc-blog-backend` ever establishes a Passport login session** (the only `passport.authenticate` callback passes `{ session: false }`, `src/routes/auth.js:37`), `su` is always `undefined`, so `passport.session()` always calls `self.pass()` (`strategies/session.js:126`) and **never invokes `deserializeUser`**.

3. **`configurePassport()`** (`src/server.js:49`, `src/config/passport.js:9-106`):
   - Guards on `!process.env.AUTHENTIK_ISSUER || !process.env.AUTHENTIK_CLIENT_ID` (`passport.js:10-13`). If either is unset or empty string `""`, logs a message and returns early without registering `'authentik'` or `serializeUser`/`deserializeUser`.
   - Registers one strategy named `'authentik'` (`passport.js:17-95`, see `passport-openidconnect.md`).
   - Registers identity `passport.serializeUser((user, done) => done(null, user))` and `passport.deserializeUser((user, done) => done(null, user))` (`passport.js:98-105`). **Both are dead code at runtime** because `{ session: false }` disables `SessionManager.logIn` (`passport@0.7.0/lib/http/request.js:32-35`).

### 2.2 Route-Level Usage (`src/routes/auth.js`)

Mounted at `/auth` (`src/server.js:78-79`):

| Route | Source | Passport Calls | Exact HTTP Behavior |
|---|---|---|---|
| `GET /auth/authentik` | `src/routes/auth.js:19-25` | `checkAuthentikConfigured` → `passport.authenticate('authentik', { scope: ['openid', 'profile', 'email'] })` | If unconfigured: `503` JSON `{"error":"Authentik SSO is not configured on this server"}` (`auth.js:7-9`). Otherwise delegates to `OpenIdConnectStrategy` → `strategy.redirect(url)` (`authenticate.js:339-342`): `302 Found`, `Location: <authorize URL>`, `Content-Length: 0`, empty body, plus `Set-Cookie: connect.sid=...` from `express-session`. |
| `GET /auth/authentik/callback` | `src/routes/auth.js:32-45` | `checkAuthentikConfigured` → `passport.authenticate('authentik', { failureRedirect: `${process.env.APP_URL}/login?error=auth_failed`, session: false })` | On `strategy.success({ user, token })`: `req.logIn(user, { session: false }, cb)` sets `req.user = { user, token }` without touching `req._sessionManager` (`request.js:34-45`), calls `next()` (`authenticate.js:280`), then route handler runs `res.redirect(`${process.env.APP_URL}/auth/sso-callback?token=${token}&userId=${user.id}`)` (`302 Found`, `auth.js:41-43`). On `strategy.fail(...)`: `allFailed()` calls `res.redirect(options.failureRedirect)` (`302 Found`, `authenticate.js:147-149`). On `strategy.error(err)`: calls `next(err)` (`authenticate.js:368-374`), **bypassing `failureRedirect`** and reaching `errorHandle` (`src/app/middleware/errorHandle.js:3-37`). |
| `GET /auth/sso-callback` | `src/routes/auth.js:52-58` | None | Validates `req.query.token` and `req.query.userId`. Missing either → `400` `{"error":"Missing token or userId"}`. Present → `200` `{"token":...,"userId":...,"success":true}`. |
| `GET /auth/logout` | `src/routes/auth.js:65-73` | `req.logout((err) => ...)` | `request.js:54-71` sets `req.user = null` and calls `SessionManager.logOut` (`sessionmanager.js:57-93`): deletes `req.session.passport?.user` (no-op), calls `req.session.save()` then `req.session.regenerate()`. Returns `200` `{"message":"Logged out successfully"}` (or `500` `{"error":"Logout failed"}` on error). |

### 2.3 Non-Passport Authentication for Protected API Routes

All protected `/api/*` routes (e.g., `/api/Blogs`, `/api/Posts`, `/api/Users/current`) do **not** use Passport. They use `src/app/middleware/validateTokenHandler.js:3-25`, which verifies `Authorization: Bearer <jwt>` with `jsonwebtoken` and sets `req.user = decoded.user` (`{ username, email, id }`).

---

## 3. Recommended Rust Crate(s) & Exact Versions / Feature Flags

**Recommendation: Do not use a Passport-style authentication framework crate.** In `cnc-blog-backend`, `passport` is only Connect/Express glue wrapping a single OIDC flow (`authentik`) and a no-op `/auth/logout` endpoint. Replace it directly with typed Axum route handlers and application state.

Compatible with `rustc 1.100.1` (Rust 2021 or 2024 edition):

```toml
[dependencies]
axum = "0.8.9"                                                                      # MSRV 1.80; routing, State, Query, Json, IntoResponse
axum-extra = { version = "0.12.6", features = ["cookie", "cookie-signed", "cookie-key-expansion"] } # MSRV 1.80; HMAC-signed OIDC CSRF state cookie
serde = { version = "1.0", features = ["derive"] }
serde_json = "1.0"
```

- **Why not `axum-login`?** `axum-login` is designed for stateful session-backed user authentication (`AuthSession`, `AuthnBackend`, `tower-sessions`), which corresponds to Passport's `session: true` + `serializeUser`/`deserializeUser` flow — the exact parts of Passport that `cnc-blog-backend` **never uses** (`src/routes/auth.js:37`).
- **Companion crates**: OIDC HTTP/URL handling (`reqwest = "0.13.5"`, `url = "2.5.9"`, `rand = "0.10.4"`, `base64 = "0.23.1"`, `subtle = "2.6.1"`) is detailed in `passport-openidconnect.md`; signed cookie/session handling is detailed in `express-session.md`.

---

## 4. Concrete Code Mapping / Pattern

### Concept Mapping

| Node.js (`passport@0.7.0`) | Rust (`axum 0.8.9` + `axum-extra 0.12.6`) |
|---|---|
| `app.use(passport.initialize())` | **Removed** (no request monkey-patching needed) |
| `app.use(passport.session())` | **Removed** (dead middleware; API uses Bearer JWT extractor) |
| `passport.serializeUser` / `deserializeUser` | **Removed** (never invoked because `session: false`) |
| `configurePassport()` + `checkAuthentikConfigured` | `Option<OidcConfig>` in `AppState`; helper returns `503` if `None` |
| `passport.authenticate('authentik', ...)` (initiate) | `GET /auth/authentik` handler → `302 Found` + `Location` + signed state cookie |
| `passport.authenticate('authentik', { failureRedirect, session: false })` (callback) | `GET /auth/authentik/callback` handler → validates state & ID token, upserts user, mints JWT, redirects `302` |
| `req.logout(cb)` on `GET /auth/logout` | `GET /auth/logout` handler → clears optional OIDC state cookie & returns `200` JSON `{"message":"Logged out successfully"}` |

### Router & Auth Handlers Skeleton (`axum 0.8.9`)

```rust
use axum::{
    Json, Router,
    extract::{FromRef, Query, State},
    http::{HeaderValue, StatusCode, header},
    response::{IntoResponse, Response},
    routing::get,
};
use axum_extra::extract::cookie::{Cookie, Key, SignedCookieJar};
use serde::{Deserialize, Serialize};
use serde_json::json;
use std::sync::Arc;

#[derive(Clone)]
pub struct AppState {
    pub oidc: Option<Arc<OidcConfig>>,
    pub app_url: String, // e.g. std::env::var("APP_URL")
    pub cookie_key: Key,
    pub http_client: reqwest::Client,
    pub is_production: bool,
    // ... db pool, jwt secret, etc.
}

impl FromRef<AppState> for Key {
    fn from_ref(state: &AppState) -> Self {
        state.cookie_key.clone()
    }
}

pub fn auth_router() -> Router<AppState> {
    Router::new()
        .route("/authentik", get(authentik_login))
        .route("/authentik/callback", get(authentik_callback))
        .route("/sso-callback", get(sso_callback))
        .route("/logout", get(logout))
}

/// Exact 302 Found redirect matching Express `res.redirect` & Passport `strategy.redirect`.
/// NOTE: `axum::response::Redirect::to` emits 303 See Other, NOT 302 Found.
pub fn redirect_302(location: &str) -> Response {
    match HeaderValue::from_str(location) {
        Ok(val) => (StatusCode::FOUND, [(header::LOCATION, val)]).into_response(),
        Err(_) => (
            StatusCode::INTERNAL_SERVER_ERROR,
            Json(json!({ "error": "Invalid redirect URL" })),
        )
            .into_response(),
    }
}

fn unconfigured_503() -> Response {
    (
        StatusCode::SERVICE_UNAVAILABLE,
        Json(json!({ "error": "Authentik SSO is not configured on this server" })),
    )
        .into_response()
}

#[derive(Deserialize)]
struct SsoCallbackQuery {
    token: Option<String>,
    #[serde(rename = "userId")]
    user_id: Option<String>,
}

/// Matches `GET /auth/sso-callback` (`src/routes/auth.js:52-58`).
async fn sso_callback(Query(q): Query<SsoCallbackQuery>) -> Response {
    let (Some(token), Some(user_id)) = (
        q.token.filter(|s| !s.is_empty()),
        q.user_id.filter(|s| !s.is_empty()),
    ) else {
        return (
            StatusCode::BAD_REQUEST,
            Json(json!({ "error": "Missing token or userId" })),
        )
            .into_response();
    };
    Json(json!({ "token": token, "userId": user_id, "success": true })).into_response()
}

/// Matches `GET /auth/logout` (`src/routes/auth.js:65-73`).
async fn logout(jar: SignedCookieJar) -> impl IntoResponse {
    // Clear any leftover OIDC CSRF state cookie without leaking a new MemoryStore session.
    let jar = jar.remove(Cookie::build("oidc_state").path("/"));
    (jar, Json(json!({ "message": "Logged out successfully" })))
}
```

---

## 5. Semantic Traps

1. **`axum::response::Redirect::to` returns `303 See Other`, NOT `302 Found`**:
   - Passport's `strategy.redirect` (`passport@0.7.0/lib/middleware/authenticate.js:339-342`) sets `res.statusCode = 302`, `Location`, `Content-Length: 0`, and an empty body; Express's `res.redirect` (`src/routes/auth.js:43`, `authenticate.js:148`) also defaults to `302 Found`.
   - In `axum 0.8.9` (`https://docs.rs/axum/0.8.9/axum/response/struct.Redirect.html`), `Redirect::to` emits **`303 See Other`**, `Redirect::temporary` emits **`307 Temporary Redirect`**, and `Redirect::permanent` emits **`308 Permanent Redirect`**. None emits `302`. Use `(StatusCode::FOUND, [(header::LOCATION, ...)])` for strict `302` status parity.

2. **`strategy.fail(...)` vs `strategy.error(err)` asymmetry on `failureRedirect`**:
   - In `passport@0.7.0/lib/middleware/authenticate.js:147-149, 368-374`, `options.failureRedirect` (`${APP_URL}/login?error=auth_failed`) is **only** triggered when the strategy calls `this.fail(...)` (e.g., `access_denied`, bad/missing `state`, `iss`/`aud`/`azp`/`exp` mismatch).
   - When the strategy calls `this.error(err)` (e.g., non-`access_denied` provider error, token endpoint HTTP/network failure, missing `id_token`, DB error, or `cb(error)` from `src/config/passport.js:91`), Passport calls `next(err)` and **does NOT redirect** — it falls through to `src/app/middleware/errorHandle.js:3-37`.
   - Worse, `errorHandle.js:4-36` has two bugs: (a) `statusCode = err.statusCode || 500` produces `{ title: 'Not Found', message, stack }` on HTTP `500` (copy-paste typo at line 15), and (b) if `err.statusCode` is anything other than `404`/`500`/`401`/`403` (for example `400` or `502`), the `switch` hits `default: break;` and **hangs the HTTP response indefinitely**. (Note: `AuthorizationError` and `TokenError` set `this.status`, not `this.statusCode`, so they default to `500` in `errorHandle.js`.) In Rust, decide explicitly whether to preserve `500` JSON on internal errors (fixing the hang) or unify all callback failures onto `failureRedirect`.

3. **Empty environment variables vs JavaScript falsiness**:
   - `checkAuthentikConfigured` (`src/routes/auth.js:6`) and `configurePassport` (`src/config/passport.js:10`) use `!process.env.AUTHENTIK_ISSUER || !process.env.AUTHENTIK_CLIENT_ID`, which treats both unset variables and empty string `""` as unconfigured (while whitespace `"   "` is truthy).
   - In Rust, `std::env::var("AUTHENTIK_ISSUER")` returns `Ok("")` when `AUTHENTIK_ISSUER=` is set in `.env`. Always apply `.ok().filter(|v| !v.is_empty())`.
   - Also note `src/server.js:89` logs `Authentik SSO enabled: ${!!process.env.AUTHENTIK_ISSUER}` (checking only `AUTHENTIK_ISSUER`, omitting `AUTHENTIK_CLIENT_ID`).

4. **`undefined` `APP_URL` interpolation at module load time (`typescript.md`)**:
   - `src/routes/auth.js:36` evaluates `` `${process.env.APP_URL}/login?error=auth_failed` `` once when `routes/auth.js` is required (after `dotenv.config()` at `src/server.js:3`). If `APP_URL` is unset, JS stringifies `undefined` to `"undefined/login?error=auth_failed"`. Per `languages/typescript.md`, `undefined` becomes `Option<String>` in Rust — require `APP_URL` or explicitly default it at startup rather than silently emitting `"undefined/..."`.

5. **`GET /auth/logout` session side effect & HTTP method mismatch with frontend**:
   - In `passport@0.7.0/lib/sessionmanager.js:76-92`, `req.logout(cb)` unconditionally calls `req.session.save()` followed by `req.session.regenerate()`. Because `regenerate()` replaces `req.sessionID` without resetting `express-session`'s closure variable `originalId` (`express-session@1.19.0/index.js:220, 440-442, 485-487`), every `GET /auth/logout` request in Node emits a **brand-new `Set-Cookie: connect.sid=...`** and leaks an empty session into `MemoryStore`. Rust's stateless handler avoids this leak while returning the exact same `200` JSON body `{"message":"Logged out successfully"}`.
   - Also note that `GET /auth/sso-callback` (`src/routes/auth.js:53-54`) uses JS falsiness `!token || !userId`, so empty query values `?token=&userId=` return `400` — hence `.filter(|s| !s.is_empty())` in Rust above.

6. **Overloaded `req.user` shape across middlewares**:
   - On `/auth/authentik/callback`, Passport sets `req.user = { user: MongooseUserDoc, token: jwtString }` (`src/config/passport.js:85-88`, `src/routes/auth.js:41`).
   - On `/api/*`, `validateTokenHandler` sets `req.user = { username, email, id }` (`src/app/middleware/validateTokenHandler.js:16`).
   - In Rust, keep these as two distinct types (e.g., `OidcCallbackResult` returned directly inside the callback handler vs `JwtUserClaims` extracted by the Bearer auth extractor).
