# Rust Migration Research: `express-session`

## 1. Metadata & Primary Sources

- **npm package (`package.json:19`)**: `"express-session": "^1.18.1"`
- **Locked version (`package-lock.json`)**: `express-session@1.19.0` (`https://registry.npmjs.org/express-session/-/express-session-1.19.0.tgz`)
  - Direct dependencies: `cookie@0.7.2`, `cookie-signature@1.0.7` (nested), `uid-safe@2.1.5`, `on-headers@1.1.0` (nested), `parseurl@1.3.3`, `safe-buffer@5.2.1`, `depd@2.0.0`, `debug@2.6.9`
- **Target toolchain**: `rustc 1.100.1` (Rust 2024 / 2021 edition)
- **Primary sources inspected**:
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\server.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\config\passport.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\routes\auth.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\app\middleware\validateTokenHandler.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\.env.example`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\Dockerfile`
  - Full-repo recursive search across all 27 files under `src/`
  - `express-session@1.19.0` source: `index.js`, `session/cookie.js`, `session/memory.js`, `session/session.js`, `session/store.js` (verified from locked npm tarball)
  - `cookie-signature@1.0.7` (`index.js`), `cookie@0.7.2` (`index.js`), `passport-openidconnect@0.1.2` (`lib/state/session.js`), `passport@0.7.0` (`lib/sessionmanager.js`)
  - RFC 6265 (`https://datatracker.ietf.org/doc/html/rfc6265`) & RFC 6265bis (`SameSite`), RFC 6749 §4.1.2
  - `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`
  - Crate sources/docs: `axum-extra 0.12.6`, `cookie 0.18.3`, `hmac 0.13.0`, `sha2 0.11.3`, `rand 0.10.4`, `base64 0.23.1`, `subtle 2.6.1`, `time 0.3.55`, `tower-sessions 0.15.0`, `tower-sessions-memory-store 0.15.0`

---

## 2. Exact Current Node.js Behavior in `cnc-blog-backend`

### 2.1 Configuration (`src/server.js:8, 33-44`)

```js
const session = require("express-session");
// ...
app.use(
  session({
    secret: process.env.SESSION_SECRET || "default-session-secret",
    resave: false,
    saveUninitialized: false,
    cookie: {
      secure: process.env.NODE_ENV === "production",
      httpOnly: true,
      maxAge: 24 * 60 * 60 * 1000, // 24 hours
    },
  })
);
```

Resolved defaults in `express-session@1.19.0/index.js:87-172` and `session/cookie.js:25-44`:
- **Cookie name**: `'connect.sid'` (`index.js:97`).
- **Session ID generator**: `uid-safe.sync(24)` (`index.js:24, 533-535`) — 24 random bytes encoded as 32 URL-safe Base64 characters (`-`, `_`, unpadded).
- **Store**: `new MemoryStore()` (`index.js:100`, `session/memory.js:40-43`) — plain `Object.create(null)` in RAM; logs production memory-leak warning when `NODE_ENV === 'production'` (`index.js:55-57, 153-155`).
- **Trust proxy**: `opts.proxy` is `undefined` (`index.js:103`) and `app.set('trust proxy', ...)` is **never** called in `src/server.js`.
- **Cookie options**: `path: '/'` (`session/cookie.js:26`), `httpOnly: true`, `secure: process.env.NODE_ENV === "production"`, `sameSite: undefined` (attribute **omitted** from `Set-Cookie`), `domain: undefined`, `maxAge: 86_400_000` ms.
- **Signing wire format** (`index.js:670-672`, `cookie-signature@1.0.7/index.js:19-23`):
  - Value before percent-encoding: `s:<sid>.<base64_no_pad(HMAC-SHA256(secret, sid))>`
  - Serialized via `cookie.serialize` (`encodeURIComponent`), producing `connect.sid=s%3A<sid>.<mac>; Path=/; Expires=<HTTP-date>; HttpOnly` (plus `; Secure` when `secure && issecure(req, trustProxy)`).

### 2.2 Scope Proof: `express-session` Is ONLY Used for OIDC `state`

A complete recursive scan of all 27 files under `src/` confirms:
1. **Zero direct application accesses**: `req.session` does not appear anywhere in `src/`.
2. **All authenticated API routes are stateless Bearer JWT**: `src/app/middleware/validateTokenHandler.js:3-25` verifies `Authorization: Bearer <token>` and never reads sessions or cookies.
3. **Passport login sessions are disabled**: `GET /auth/authentik/callback` explicitly passes `{ session: false }` (`src/routes/auth.js:37`), so Passport never writes `req.session.passport.user`.
4. **The SOLE real consumer of `req.session`** is `passport-openidconnect@0.1.2`'s `SessionStateStore` (`lib/state/session.js:38-100`) bridging the two-step OIDC redirect:
   - **`GET /auth/authentik`**: writes `req.session['openidconnect:<hostname>'].state = { handle }`. Because `isModified(req.session)` becomes `true` (`express-session@1.19.0/index.js:440-442, 485-487`), `express-session` saves the entry to `MemoryStore` and emits `Set-Cookie: connect.sid=...` on the `302` redirect to Authentik.
   - **`GET /auth/authentik/callback`**: reads `connect.sid`, loads the session from `MemoryStore`, verifies `state.handle === req.query.state`, and deletes `req.session['openidconnect:<hostname>']` (one-time consumption, `lib/state/session.js:80-83`).
   - *(Incidental side effect)*: `GET /auth/logout` (`src/routes/auth.js:65-73`) calls `req.logout(cb)`, which invokes `req.session.save()` + `req.session.regenerate()` (`passport@0.7.0/lib/sessionmanager.js:76-92`), leaking an empty session into `MemoryStore` and emitting a fresh `connect.sid` cookie (see Semantic Trap #9).
   - **All other routes** (`/api/*`, `/health`, `/auth/sso-callback`, `/images/*`): never mutate `req.session`; because `saveUninitialized: false` and `resave: false`, `express-session` emits **no `Set-Cookie`** and stores nothing.

---

## 3. Recommended Rust Crate(s) & Exact Versions / Feature Flags

Because `express-session` is only used to carry a short-lived OIDC CSRF `state` token between `GET /auth/authentik` and `GET /auth/authentik/callback`, **do NOT introduce global session middleware on all routes**. Replace it with an **HMAC-signed `HttpOnly` CSRF state cookie** scoped exclusively to the OIDC auth handlers.

### Option 1A (Recommended): `axum-extra` `SignedCookieJar` + SHA-256 Key Derivation

Compatible with `rustc 1.100.1` (Rust 2021 / 2024 edition):

```toml
[dependencies]
axum-extra = { version = "0.12.6", features = ["cookie", "cookie-signed", "cookie-key-expansion"] } # MSRV 1.80
cookie = { version = "0.18.3", features = ["signed", "key-expansion", "percent-encode"] }          # MSRV 1.56
sha2 = "0.11.3"                                                                                    # MSRV 1.88; normalizes arbitrary-length SESSION_SECRET -> 32 bytes
rand = "0.10.4"                                                                                    # MSRV 1.85; CSPRNG for OIDC state
base64 = "0.23.1"                                                                                  # MSRV 1.71.0
subtle = "2.6.1"                                                                                   # Constant-time equality
time = "0.3.55"                                                                                    # MSRV 1.88; Cookie max_age(Duration::seconds(86_400))
```

- Uses `cookie 0.18.3`'s `SignedJar` (HMAC-SHA256 via `hmac` + `sha2` + `subtle`, `cookie-0.18.3/src/secure/signed.rs:37-66`).
- Zero server-side memory storage (eliminates `MemoryStore` leak and enables multi-instance scaling).
- If strict server-side single-use consumption prior to hitting `/token` is also desired (beyond cookie clearing + OAuth2 single-use `code` per RFC 6749 §4.1.2), pair with a small bounded in-memory TTL map (`tokio::sync::RwLock<HashMap<String, i64>>` with opportunistic expired-entry pruning).

### Option 1B (Minimal Crypto / Direct HMAC): `cookie` + `hmac` + `sha2`

```toml
[dependencies]
cookie = { version = "0.18.3", features = ["percent-encode"] } # MSRV 1.56
hmac = "0.13.0"                                                # MSRV 1.85 (Rust 2024 edition); accepts arbitrary-length secret per RFC 2104
sha2 = "0.11.3"                                                # MSRV 1.88 (pairs with hmac 0.13 / digest 0.11)
rand = "0.10.4"                                                # MSRV 1.85
base64 = "0.23.1"                                              # MSRV 1.71.0
time = "0.3.55"                                                # MSRV 1.88
```

- Advantage: accepts arbitrary-length `SESSION_SECRET` directly (no 32/64-byte key length panic) and lets you emit/verify custom formats (even `cookie-signature`-compatible `s:<val>.<unpadded_b64_hmac>` if cross-runtime cutover were ever required).

### Option 2 (Drop-In Session Middleware Alternative — Only If Stateful Sessions Are Planned Later): `tower-sessions`

```toml
[dependencies]
tower-sessions = { version = "0.15.0", features = ["axum-core", "memory-store", "signed"] }
time = "0.3.55"
```

- Wraps `tower-cookies 0.11.0` + `MemoryStore` (`tower-sessions-memory-store 0.15.0`).
- Heavier than needed for `cnc-blog-backend` and shares `MemoryStore`'s memory-leak & single-instance caveats (see Semantic Trap #7).

---

## 4. Concrete Code Mapping / Pattern

### Option 1A: Safe `cookie::Key` Initialization + Signed `HttpOnly` State Cookie (`axum-extra 0.12.6`)

```rust
use axum_extra::extract::cookie::{Cookie, Key, SameSite};
use sha2::{Digest, Sha256};
use time::Duration;

/// Safely derive a 64-byte `cookie::Key` from `SESSION_SECRET` of ANY length.
/// Matches `process.env.SESSION_SECRET || "default-session-secret"` (`src/server.js:35`),
/// avoiding `Key::derive_from`'s panic on secrets < 32 bytes (default fallback is 22 bytes!).
pub fn cookie_key_from_env() -> Key {
    let raw_secret = std::env::var("SESSION_SECRET")
        .ok()
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| "default-session-secret".to_string());

    // SHA-256 always outputs 32 bytes -> HKDF-SHA256 expands to 64-byte signing + encryption keys.
    let digest = Sha256::digest(raw_secret.as_bytes());
    Key::derive_from(&digest)
}

pub fn make_oidc_state_cookie(payload: String, is_production: bool) -> Cookie<'static> {
    Cookie::build(("oidc_state", payload))
        .path("/")
        .http_only(true)
        .secure(is_production)                 // `NODE_ENV === "production"` (`src/server.js:39`)
        .same_site(SameSite::Lax)              // Allows cookie on cross-site OIDC GET redirect
        .max_age(Duration::seconds(86_400))    // Emits `Max-Age=86400` (24 hours)
        .build()
}

/// Explicitly overwrites and clears the cookie even if the incoming signature was invalid/rotated.
pub fn clear_oidc_state_cookie(is_production: bool) -> Cookie<'static> {
    Cookie::build(("oidc_state", ""))
        .path("/")
        .http_only(true)
        .secure(is_production)
        .same_site(SameSite::Lax)
        .max_age(Duration::ZERO)
        .build()
}
```

### Option 1B: Direct `hmac 0.13.0` + `sha2 0.11.3` Signing Helper

```rust
use base64::{Engine as _, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, KeyInit, Mac};
use sha2::Sha256;

type HmacSha256 = Hmac<Sha256>;

/// Produces `<payload>.<base64url_hmac_sha256>`.
pub fn sign_state(payload: &str, secret: &[u8]) -> String {
    let mut mac = HmacSha256::new_from_slice(secret).expect("HMAC accepts keys of any length");
    mac.update(payload.as_bytes());
    let sig = URL_SAFE_NO_PAD.encode(mac.finalize().into_bytes());
    format!("{payload}.{sig}")
}

/// Verifies HMAC-SHA256 in constant time (`Mac::verify_slice` uses `subtle::ConstantTimeEq`).
pub fn verify_state<'a>(signed: &'a str, secret: &[u8]) -> Option<&'a str> {
    let (payload, sig_b64) = signed.rsplit_once('.')?;
    let sig_bytes = URL_SAFE_NO_PAD.decode(sig_b64).ok()?;
    let mut mac = HmacSha256::new_from_slice(secret).expect("HMAC accepts keys of any length");
    mac.update(payload.as_bytes());
    mac.verify_slice(&sig_bytes).ok()?;
    Some(payload)
}
```

### Option 2: `tower-sessions 0.15.0` Equivalent Configuration (Reference)

```rust
use time::Duration;
use tower_sessions::{Expiry, MemoryStore, SessionManagerLayer, cookie::SameSite};

pub fn build_session_layer(is_production: bool) -> SessionManagerLayer<MemoryStore, tower_sessions::service::SignedCookie> {
    let key = cookie_key_from_env();
    SessionManagerLayer::new(MemoryStore::default())
        .with_name("connect.sid")                                // Default in tower-sessions is `"id"`
        .with_http_only(true)                                    // Default: true
        .with_same_site(SameSite::Lax)                           // CRITICAL: default is `SameSite::Strict`!
        .with_secure(is_production)                              // CRITICAL: default is `true`!
        .with_path("/")                                          // Default: "/"
        .with_expiry(Expiry::OnInactivity(Duration::seconds(86_400))) // Default: None (session cookie)
        .with_signed(key)                                        // Requires `features = ["signed"]`
}
```

---

## 5. Semantic Traps

1. **Production `Secure` Cookie Bug in Node (`express-session` drops `Set-Cookie` behind Cloudflare Tunnel / Coolify without `trust proxy`)**:
   - `src/server.js:39` sets `cookie.secure: process.env.NODE_ENV === "production"`, and `Dockerfile:3` deploys behind Coolify + Cloudflare Tunnel (TLS terminated at proxy; backend receives plain HTTP on `:3001`), yet `src/server.js` **never** calls `app.set('trust proxy', 1)` or passes `proxy: true`.
   - Look at `express-session@1.19.0/index.js:242-245, 638-662`: when `cookie.secure` is `true` and `issecure(req, trustProxy)` is `false`, `express-session` **silently refuses to send the `Set-Cookie` header at all**!
   - By contrast, Rust `cookie` / `axum-extra` / `tower-sessions` **always** emit `; Secure` on the HTTP response whenever `.secure(true)` is set, even over plain HTTP to the reverse proxy. That **fixes** production OIDC behind Cloudflare Tunnel/Coolify — **but** note that testing locally with `NODE_ENV=production` over non-localhost plain HTTP (`http://127.0.0.1:3001` or LAN IP) will cause clients/curl/Safari to withhold the `Secure` cookie.

2. **`tower-sessions 0.15.0` defaults break OIDC login unless overridden**:
   - `tower-sessions-0.15.0/src/service.rs:129-142` defaults to:
     - `same_site: SameSite::Strict` — **breaks cross-site OIDC redirect callbacks** (`Authentik` → `GET /auth/authentik/callback`) because browsers withhold `SameSite=Strict` cookies on cross-site top-level navigations! Must explicitly set **`SameSite::Lax`**.
     - `secure: true` — breaks non-HTTPS local dev unless gated on `NODE_ENV == "production"`.
     - `expiry: None` — emits a browser-session cookie rather than 24h (`Max-Age=86400`).
     - `name: "id"` — differs from `"connect.sid"`.

3. **`Expires` (Node) vs `Max-Age=86400` (Rust)**:
   - Even though `src/server.js:41` configures `cookie: { maxAge: 24 * 60 * 60 * 1000 }`, `express-session@1.19.0/session/cookie.js:83-95, 117-129` converts `maxAge` into `this._expires = new Date(Date.now() + ms)` and omits `maxAge` from `cookie.data`. Therefore Node emits **`Expires=<HTTP-date>`** and **no `Max-Age`**.
   - Rust's `CookieBuilder::max_age(Duration::seconds(86_400))` (and `tower-sessions`, `service.rs:114`) emits **`Max-Age=86400`** (RFC 6265 §4.1.2.2). Modern browsers accept both (and give `Max-Age` precedence if both exist), but differential tests inspecting raw `Set-Cookie` headers will see `Max-Age=86400` instead of `Expires=...`.

4. **`cookie::Key` panics at startup on short `SESSION_SECRET`**:
   - `src/server.js:35` falls back to `"default-session-secret"` (**22 bytes**).
   - `cookie-0.18.3/src/secure/key.rs:68-70, 96-99` panics if `Key::from` receives `< 64` bytes or `Key::derive_from` receives `< 32` bytes! Always hash `SESSION_SECRET` with SHA-256 first (Option 1A) or use `hmac::Hmac::<Sha256>::new_from_slice` directly (Option 1B).

5. **Empty `SESSION_SECRET=""` fallback difference**:
   - In JS (`src/server.js:35`), `"" || "default-session-secret"` falls back to `"default-session-secret"` because `""` is falsy.
   - In Rust, `std::env::var("SESSION_SECRET")` returns `Ok("")` when `SESSION_SECRET=` is empty in `.env`. Always `.filter(|s| !s.is_empty())`.

6. **`SignedCookieJar::remove` edge cases (`axum-extra 0.12.6` / `cookie 0.18.3`)**:
   - **Must match `Path` & `Domain`**: `cookie-0.18.3/src/jar.rs:179-181` requires the removal cookie to specify `.path("/")` matching the set cookie; calling `jar.remove(Cookie::from("oidc_state"))` on `/auth/authentik/callback` omits `Path=/` and fails to clear the cookie in browsers.
   - **Silently skips invalid-signature cookies**: `axum-extra-0.12.6/src/extract/cookie/signed.rs:177-181` only inserts verified cookies into `original_cookies`; if a client sends a tampered or rotated-key cookie, `jar.remove(...)` emits **no** `Set-Cookie` clearing header (`jar.rs:232-237`). Adding an explicit `Max-Age=0` cookie (as in `clear_oidc_state_cookie` above) clears it unconditionally.
   - **`#[must_use]`**: Mutating `SignedCookieJar` returns a new jar; forgetting to include it in the handler's response tuple silently drops all `Set-Cookie` headers (`signed.rs:124`).

7. **Memory leak in BOTH `express-session` `MemoryStore` and `tower-sessions` `MemoryStore`**:
   - `express-session@1.19.0/session/memory.js:164-187` has no background reaper; expired entries are only deleted lazily if that exact `sid` is requested again.
   - `tower-sessions-memory-store-0.15.0/src/lib.rs:41-50` does **not** even delete expired entries on `load()` (it only `.filter()`s them out) and does not implement `ExpiredDeletion`!
   - Replacing `express-session` with a stateless HMAC-signed `HttpOnly` cookie eliminates this leak completely.

8. **Wire format incompatibility & single-use replay semantics**:
   - `express-session` signs as `s:<val>.<unpadded_b64_hmac>` (`cookie-signature@1.0.7/index.js:19-23`); `cookie 0.18.3` `SignedJar` prepends a 44-char padded Base64 HMAC (`<44_b64_hmac><val>`, `signed.rs:42-45`). They are not wire-compatible across a mixed Node/Rust fleet (only relevant for in-flight logins during cutover).
   - `SessionStateStore.verify` deletes the stored state immediately on first callback (`passport-openidconnect@0.1.2/lib/state/session.js:80-83`). A purely stateless signed cookie clears the browser cookie via `Max-Age=0` and relies on the IdP enforcing single-use authorization codes (RFC 6749 §4.1.2). If you want identical pre-IdP single-use rejection on intercepted cookie+URL replays within the TTL, add a small bounded in-memory `consumed` / `pending` map with expiry pruning.

9. **`GET /auth/logout` in Node emits an unexpected `Set-Cookie: connect.sid`**:
   - Calling `req.logout(cb)` runs `SessionManager.logOut` → `req.session.save()` + `req.session.regenerate()` (`passport@0.7.0/lib/sessionmanager.js:76-83`), changing `req.sessionID` without resetting `originalId` (`express-session@1.19.0/index.js:220, 440-442, 485-487`). As a result, `GET /auth/logout` in Node unexpectedly sets a new `connect.sid` cookie and leaks an empty session into `MemoryStore`. In Rust, `/auth/logout` simply clears `oidc_state` (if present) and returns `200` JSON.

10. **Crate version pairing (`hmac 0.13` + `sha2 0.11` vs `cookie 0.18`'s internal `hmac 0.12` + `sha2 0.10`)**:
    - `hmac 0.13.0` depends on `digest 0.11.2` and pairs with `sha2 0.11.3` (`hmac-0.13.0/Cargo.toml:54-75`, importing `use hmac::{Hmac, KeyInit, Mac};`).
    - `cookie 0.18.3` internally uses `hmac 0.12` + `sha2 0.10` (`cookie-0.18.3/Cargo.toml:80-94`). Cargo compiles both majors cleanly in parallel, but in your own code do **not** mix `hmac 0.13` with `sha2 0.10` (traits from `digest 0.11` vs `digest 0.10` will fail to compile).
