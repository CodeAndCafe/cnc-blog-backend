# Rust Migration Research: `passport-openidconnect`

## 1. Metadata & Primary Sources

- **npm package (`package.json:29`)**: `"passport-openidconnect": "^0.1.1"`
- **Locked version (`package-lock.json`)**: `passport-openidconnect@0.1.2` (`https://registry.npmjs.org/passport-openidconnect/-/passport-openidconnect-0.1.2.tgz`)
  - Direct dependencies: `oauth@0.10.2` (`https://registry.npmjs.org/oauth/-/oauth-0.10.2.tgz`), `passport-strategy@1.0.0`
- **Target toolchain**: `rustc 1.100.1` (Rust 2024 / 2021 edition)
- **Primary sources inspected**:
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\config\passport.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\routes\auth.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\app\models\User.js`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\.env.example`
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\Dockerfile`
  - `passport-openidconnect@0.1.2` source: `lib/strategy.js`, `lib/profile.js`, `lib/context.js`, `lib/utils.js`, `lib/state/session.js`, `lib/errors/{authorizationerror,tokenerror,internaloautherror}.js` (verified from locked npm tarball)
  - `oauth@0.10.2` source: `lib/oauth2.js` (verified from locked npm tarball)
  - OpenID Connect Core 1.0 §3.1.2, §3.1.3.7 (`https://openid.net/specs/openid-connect-core-1_0.html`)
  - RFC 6749 OAuth 2.0 §2.3.1, §4.1.2 (`https://datatracker.ietf.org/doc/html/rfc6749`) & RFC 7519 JWT §4.1.3 (`https://datatracker.ietf.org/doc/html/rfc7519`)
  - `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`
  - Crate sources/docs: `reqwest 0.13.5`, `url 2.5.9`, `rand 0.10.4`, `base64 0.23.1`, `subtle 2.6.1`, `axum-extra 0.12.6`, `openidconnect 4.1.0`

---

## 2. Exact Current Node.js Behavior in `cnc-blog-backend`

### 2.1 Strategy Configuration & Exact URL Concatenation (`src/config/passport.js:9-30`)

```js
if (!process.env.AUTHENTIK_ISSUER || !process.env.AUTHENTIK_CLIENT_ID) {
  console.log('Authentik SSO is not configured (missing AUTHENTIK_ISSUER or AUTHENTIK_CLIENT_ID)');
  return;
}

const issuerUrl = process.env.AUTHENTIK_ISSUER.trim().replace(/\/+$/, "");

passport.use(
  'authentik',
  new OpenIdConnectStrategy(
    {
      issuer: process.env.AUTHENTIK_ISSUER,
      authorizationURL: `${issuerUrl}/authorize`,
      tokenURL: `${issuerUrl}/token`,
      userInfoURL: `${issuerUrl}/userinfo`,
      clientID: process.env.AUTHENTIK_CLIENT_ID,
      clientSecret: process.env.AUTHENTIK_CLIENT_SECRET,
      callbackURL: process.env.AUTHENTIK_CALLBACK_URL,
      scope: ['openid', 'profile', 'email'],
      passReqToCallback: true,
    },
    async (req, issuer, profile, cb) => { /* arity === 4 */ }
  )
);
```

- **Exact endpoint URL construction** (`src/config/passport.js:15, 21-24`):
  - `issuerUrl` trims surrounding whitespace and strips **all** trailing `/` characters (`trim().replace(/\/+$/, "")`).
  - `authorizationURL`: `` `${issuerUrl}/authorize` ``
  - `tokenURL`: `` `${issuerUrl}/token` ``
  - `userInfoURL`: `` `${issuerUrl}/userinfo` `` (**configured, but NEVER called at runtime** — see §2.4 below)
  - **`issuer`**: passed **raw** as `process.env.AUTHENTIK_ISSUER` (NOT trimmed, trailing `/` preserved! Compare `.env.example:33`: `AUTHENTIK_ISSUER=https://authentik.codeandcafe.com/application/o/local-cnc/`).
- **No OIDC Discovery**: `passport-openidconnect@0.1.2` never fetches `/.well-known/openid-configuration` or JWKS.
- **Session state key** (`passport-openidconnect@0.1.2/lib/strategy.js:37, 66-67`):
  - Default `this.name = 'openidconnect'` (unaffected by `passport.use('authentik', ...)`).
  - Key in `req.session`: `'openidconnect:' + url.parse(options.authorizationURL).hostname` (e.g., `openidconnect:authentik.codeandcafe.com`).

### 2.2 Step 1 — Authorization Request (`GET /auth/authentik`)

Traced through `src/routes/auth.js:19-25` → `passport-openidconnect@0.1.2/lib/strategy.js:284-362` → `lib/state/session.js:38-54`:

1. Generates 24-character CSRF `state` handle: `utils.uid(24)` = `crypto.randomBytes(18).toString('base64').slice(0, 24)` (`lib/utils.js:71-75`, standard Base64 containing `+` and `/`, 144 bits of entropy).
2. Stores `{ handle }` at `req.session['openidconnect:<hostname>'].state` (`lib/state/session.js:44-51`).
3. Builds query parameters (`strategy.js:285-298, 349-354`):
   - `response_type=code`
   - `client_id=<AUTHENTIK_CLIENT_ID>`
   - `redirect_uri=<AUTHENTIK_CALLBACK_URL>` (omitted only if `callbackURL` is falsy; relative URLs resolved against `utils.originalURL(req)`, `strategy.js:104-111`)
   - `scope=openid openid profile email` — **note**: `strategy.js:294-295` unconditionally prepends `'openid '` to `scope.join(' ')`, duplicating `openid`!
   - `state=<24-char handle>`
   - Does **not** send `nonce`, `code_challenge` (PKCE), `max_age`, or `prompt`.
4. Serializes via Node's legacy `url.parse(authorizeUrl, true)` + `url.format(parsed)` (`strategy.js:350-353`), which percent-encodes spaces as **`%20`** (not `+`).
5. Sends `302 Found` (`Location: ...`, `Content-Length: 0`, empty body) with `Set-Cookie: connect.sid=...` (attached via `express-session`'s `onHeaders` hook).

### 2.3 Step 2 — Callback, State Verification & Token Exchange (`GET /auth/authentik/callback`)

Traced through `src/routes/auth.js:32-45` → `passport-openidconnect@0.1.2/lib/strategy.js:95-284` → `oauth@0.10.2/lib/oauth2.js:182-217`:

1. **Provider error query param (`req.query.error`)** (`strategy.js:95-101`):
   - `error === 'access_denied'` → `this.fail({ message: req.query.error_description })` → `302` redirect to `${APP_URL}/login?error=auth_failed`.
   - Any other `req.query.error` → `this.error(new AuthorizationError(...))` → `next(err)` → `errorHandle.js` (`500` JSON, **bypasses `failureRedirect`**!).
2. **Missing `code` (and no `error`)** (`strategy.js:121, 284`):
   - Falls into the `else` branch and **re-initiates the OIDC redirect** to Authentik.
3. **CSRF `state` verification** (`strategy.js:122-126, 278-283`, `lib/state/session.js:67-100`):
   - Requires `req.session` (otherwise `this.error(...)`).
   - Looks up `req.session[key].state`, **immediately deletes it** (and deletes `req.session[key]` if empty) for single-use replay protection (`lib/state/session.js:80-83`).
   - Checks `state.handle !== req.query.state` (non-constant-time `!==`).
   - Missing or mismatched state → `this.fail(state, 403)` → `302` redirect to `${APP_URL}/login?error=auth_failed`.
4. **Token Endpoint Exchange** (`strategy.js:128-144`, `oauth@0.10.2/lib/oauth2.js:182-217`):
   - `POST ${issuerUrl}/token`
   - Headers: `Content-Type: application/x-www-form-urlencoded`, `User-Agent: Node-oauth`, `Host`, `Content-Length`.
   - Authentication method: **`client_secret_post`** (form body, **no** `Authorization: Basic` header):
     `grant_type=authorization_code&redirect_uri=<callbackURL>&client_id=<clientID>&client_secret=<clientSecret>&code=<code>`.
   - Does **not** follow HTTP redirects; treats `200..=299`, `301`, `302` as success (`oauth2.js:131`).
   - On non-2xx error: attempts `JSON.parse(err.data)` for `{ error, error_description, error_uri }` → `TokenError`, else `InternalOAuthError` → `this.error(...)` → `next(err)` (**bypasses `failureRedirect`**!).
   - Parses response body with `JSON.parse`, falling back to `querystring.parse` (`oauth2.js:199-210`).

### 2.4 ID Token Validation & Why `/userinfo` Is NEVER Called

1. **ID Token decode & claim validation** (`strategy.js:146-196`):
   - Extracts `params['id_token']`; missing → `this.error(...)`.
   - **NO JWS cryptographic signature verification!** Splits on `.`, runs `new Buffer(components[1], 'base64').toString()` and `JSON.parse(payload)` (`strategy.js:149-158`). This relies on OIDC Core 1.0 §3.1.3.7 Rule 6 ("If the ID Token is received via direct communication between the Client and the Token Endpoint... TLS server validation MAY be used to validate the issuer in place of checking the token signature").
   - Required presence (`strategy.js:160-168`, falsy checks → `this.error` → `next(err)`): `iss`, `sub`, `aud` (must be `string` or `Array`), `exp`, `iat`.
   - Validation failures (`strategy.js:171-195` → `this.fail(..., 403)` → `failureRedirect`):
     - `claims.iss !== process.env.AUTHENTIK_ISSUER` (strict equality against raw env var!)
     - `claims.aud` string: `claims.aud !== clientID`; array: `!claims.aud.includes(clientID)` or `(claims.aud.length > 1 && !claims.azp)`
     - `claims.azp && claims.azp !== clientID`
     - `claims.exp <= Date.now() / 1000` (zero clock skew tolerance; strict `<=`)

2. **UserInfo endpoint (`${issuerUrl}/userinfo`) is NEVER invoked at runtime**:
   - Look at `passport-openidconnect@0.1.2/lib/strategy.js:70-73, 197, 259, 390-403`:
     ```js
     this._skipUserProfile = (options.skipUserProfile === undefined) ? function() {
       if ((options.passReqToCallback && verify.length >= 10) || (!options.passReqToCallback && verify.length >= 9)) { return false; }
       return true;
     } : options.skipUserProfile;
     ```
   - In `src/config/passport.js:29-31`, `skipUserProfile` is omitted (`undefined`), `passReqToCallback` is `true`, and `verify` is `async (req, issuer, profile, cb) => ...` whose `verify.length` is **`4`** (`< 10`).
   - Therefore `_skipUserProfile()` returns **`true`**, `_shouldLoadUserProfile` returns `load = false`, and line 259 executes `if (!load) { return loaded(); }` — **completely skipping `self._oauth2.get(self._userInfoURL, ...)`**!

3. **Profile parsing (`lib/profile.js:1-22`) & User upsert (`src/config/passport.js:34-89`)**:
   - `Profile.parse(claims)` builds `profile` **exclusively from ID Token claims**:
     - `profile.id = claims.sub || claims.user_id`
     - `profile.displayName = claims.name` (if truthy)
     - `profile.username = claims.preferred_username` (if truthy)
     - `profile.name = { familyName, givenName, middleName }` (if any of those 3 exist — **never** sets `profile.name.formatted`!)
     - `profile.emails = [{ value: claims.email }]` (if `claims.email` truthy — **never** sets `profile.email`!)
     - **Never** parses `claims.picture` into `profile.photos`!
   - `src/config/passport.js:34-69`:
     - `email = profile.emails?.[0]?.value || profile.email` → effectively `claims.email`
     - `username = profile.displayName || profile.username || email.split('@')[0]`
     - `fullName = profile.displayName || profile.name?.formatted || username` → effectively `claims.name || username`
     - `avatarImageUrl = profile.photos?.[0]?.value || ''` → **always `""`** in Node!
     - Queries `User.findOne({ email })`.
       - If not found: hashes a random password (`bcrypt`, cost 10), creates user with `dateOfBirth: '2000-01-01'`, `avatarImageUrl: 'https://api.dicebear.com/7.x/avataaars/svg?seed=' + username`, `authProvider: 'authentik'`, `authProviderId: profile.id` (`isSSOUser` is omitted so schema default `false` applies, `User.js:48-51`).
       - If found: updates `user.fullName = fullName`; `if (avatarImageUrl)` never runs; `if (!user.authProvider)` only sets `authProvider`/`authProviderId` if falsy (existing `'local'` users keep `authProvider: 'local'`, `User.js:41`).
   - Signs 30-day HS256 JWT (`{ user: { username, email, id } }` with `ACCESS_TOKEN_SECRET`, `passport.js:72-82`) and redirects `302` to `${APP_URL}/auth/sso-callback?token=${token}&userId=${user.id}` (`src/routes/auth.js:41-43`).

---

## 3. Recommended Rust Crate(s) & Exact Versions / Feature Flags

**Recommendation: Implement the OIDC Authorization Code client directly with `reqwest` + `url` + `base64` + `rand` + `subtle` + signed `HttpOnly` cookie (`axum-extra`).**

All versions verified against crates.io and compatible with `rustc 1.100.1`:

```toml
[dependencies]
reqwest = { version = "0.13.5", features = ["json", "form"] }                       # MSRV 1.85.0; default enables rustls (aws-lc-rs + platform-verifier)
url = "2.5.9"                                                                       # MSRV 1.63; WHATWG URL parser/builder
base64 = "0.23.1"                                                                   # MSRV 1.71.0; Base64url state encoding & ID token payload decoding
rand = "0.10.4"                                                                     # MSRV 1.85; CSPRNG for state generation
subtle = "2.6.1"                                                                    # Constant-time state equality check
axum-extra = { version = "0.12.6", features = ["cookie", "cookie-signed", "cookie-key-expansion"] } # MSRV 1.80
serde = { version = "1.0", features = ["derive"] }
serde_json = "1.0"
time = "0.3.55"                                                                     # MSRV 1.88
```

### Why Not `openidconnect = "4.1.0"`?
- `openidconnect 4.1.0` (MSRV 1.88, `https://docs.rs/openidconnect/4.1.0/openidconnect/`) is designed around OIDC Discovery (`/.well-known/openid-configuration`), JWKS cryptographic signature verification, mandatory `nonce`, and `oauth2`'s default `AuthType::BasicAuth`.
- `cnc-blog-backend` explicitly concatenates `${issuerUrl}/{authorize,token,userinfo}`, never performs discovery or JWKS fetch, uses `client_secret_post`, omits `nonce`/PKCE, and never calls `/userinfo`. A direct `reqwest` + `url` implementation is ~130 lines, matches Node's wire protocol faithfully, and avoids pulling ~40 transitive crates (`oauth2`, `ed25519-dalek`, `p256`, `rsa`, etc.).
- *(Optional security enhancement)*: If migrating off TLS-only trust is later desired, JWKS verification can be layered on with `jsonwebtoken` (already required for the app's own JWTs) without changing the route or state-cookie architecture.

---

## 4. Concrete Code Mapping / Pattern

```rust
use axum::{
    Json,
    extract::{Query, State},
    http::{HeaderValue, StatusCode, header},
    response::{IntoResponse, Response},
};
use axum_extra::extract::cookie::{Cookie, CookieJar, SameSite, SignedCookieJar};
use base64::{
    Engine as _,
    alphabet::URL_SAFE,
    engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig, general_purpose::URL_SAFE_NO_PAD},
};
use rand::Rng; // rand 0.10 re-exports rand_core::Rng (provides `fill_bytes`)
use serde::Deserialize;
use serde_json::json;
use subtle::ConstantTimeEq;
use time::{Duration, OffsetDateTime};
use url::Url;

const STATE_COOKIE_NAME: &str = "oidc_state";
const STATE_TTL_SECS: i64 = 86_400; // Matches express-session cookie.maxAge (24h)

/// Base64url decoder tolerant of optional trailing `=` padding (matching Node Buffer('base64')).
const JWT_B64: GeneralPurpose = GeneralPurpose::new(
    &URL_SAFE,
    GeneralPurposeConfig::new().with_decode_padding_mode(DecodePaddingMode::Indifferent),
);

#[derive(Clone)]
pub struct OidcConfig {
    /// Raw `AUTHENTIK_ISSUER` (untrimmed, trailing slash preserved) for exact `claims.iss` comparison.
    pub raw_issuer: String,
    pub authorization_url: String, // `${issuerUrl}/authorize`
    pub token_url: String,         // `${issuerUrl}/token`
    pub userinfo_url: String,      // `${issuerUrl}/userinfo` (retained for parity; not called by default)
    pub client_id: String,
    pub client_secret: String,
    pub callback_url: Option<String>,
}

impl OidcConfig {
    /// Matches `src/config/passport.js:10-28` exact URL concatenation and env checks.
    pub fn from_env() -> Option<Self> {
        let raw_issuer = std::env::var("AUTHENTIK_ISSUER").ok().filter(|s| !s.is_empty())?;
        let client_id = std::env::var("AUTHENTIK_CLIENT_ID").ok().filter(|s| !s.is_empty())?;
        let client_secret = std::env::var("AUTHENTIK_CLIENT_SECRET").unwrap_or_default();
        let callback_url = std::env::var("AUTHENTIK_CALLBACK_URL").ok().filter(|s| !s.is_empty());

        // Exact equivalent of: process.env.AUTHENTIK_ISSUER.trim().replace(/\/+$/, "")
        let issuer_url = raw_issuer.trim().trim_end_matches('/');

        Some(Self {
            authorization_url: format!("{issuer_url}/authorize"),
            token_url: format!("{issuer_url}/token"),
            userinfo_url: format!("{issuer_url}/userinfo"),
            raw_issuer,
            client_id,
            client_secret,
            callback_url,
        })
    }
}

/// Build `reqwest::Client` with redirects disabled (prevents POST->GET downgrade on 301/302
/// and SSRF, matching `oauth@0.10.2` non-redirecting behavior).
pub fn build_oidc_http_client() -> Result<reqwest::Client, reqwest::Error> {
    reqwest::Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .timeout(std::time::Duration::from_secs(15))
        .build()
}

/// Generate 24 random bytes (192 bits) -> 32 URL-safe chars.
/// IMPORTANT: Do not hold `rand::rng()` (`ThreadRng`, `!Send`) across `.await` points.
fn generate_state() -> String {
    let mut bytes = [0u8; 24];
    rand::rng().fill_bytes(&mut bytes);
    URL_SAFE_NO_PAD.encode(bytes)
}

fn build_state_cookie(value: String, is_production: bool) -> Cookie<'static> {
    Cookie::build((STATE_COOKIE_NAME, value))
        .path("/")
        .http_only(true)
        .secure(is_production) // NODE_ENV === "production"
        .same_site(SameSite::Lax) // MUST be Lax (NOT Strict) for cross-site OIDC GET redirects
        .max_age(Duration::seconds(STATE_TTL_SECS))
        .build()
}

fn clear_state_cookie(is_production: bool) -> Cookie<'static> {
    Cookie::build((STATE_COOKIE_NAME, ""))
        .path("/")
        .http_only(true)
        .secure(is_production)
        .same_site(SameSite::Lax)
        .max_age(Duration::ZERO)
        .build()
}

/// `GET /auth/authentik` — initiates OIDC Authorization Code flow.
pub async fn authentik_login(
    State(state): State<AppState>,
    jar: SignedCookieJar,
) -> Response {
    let Some(cfg) = state.oidc.as_ref() else {
        return (
            StatusCode::SERVICE_UNAVAILABLE,
            Json(json!({ "error": "Authentik SSO is not configured on this server" })),
        )
            .into_response();
    };

    let csrf_state = generate_state();
    let exp = OffsetDateTime::now_utc().unix_timestamp() + STATE_TTL_SECS;
    let cookie_payload = format!("{csrf_state}:{exp}");

    let mut auth_url = match Url::parse(&cfg.authorization_url) {
        Ok(u) => u,
        Err(e) => {
            return (StatusCode::INTERNAL_SERVER_ERROR, Json(json!({ "message": e.to_string() })))
                .into_response();
        }
    };
    {
        let mut qp = auth_url.query_pairs_mut();
        qp.append_pair("response_type", "code")
            .append_pair("client_id", &cfg.client_id);
        if let Some(cb) = &cfg.callback_url {
            qp.append_pair("redirect_uri", cb);
        }
        qp.append_pair("scope", "openid profile email")
            .append_pair("state", &csrf_state);
    }

    let jar = jar.add(build_state_cookie(cookie_payload, state.is_production));
    let loc = HeaderValue::from_str(auth_url.as_str()).expect("valid URL header");
    (jar, StatusCode::FOUND, [(header::LOCATION, loc)]).into_response()
}

#[derive(Deserialize)]
pub struct CallbackQuery {
    pub code: Option<String>,
    pub state: Option<String>,
    pub error: Option<String>,
    pub error_description: Option<String>,
}

#[derive(Deserialize)]
struct TokenResponse {
    access_token: Option<String>,
    id_token: Option<String>,
}

#[derive(Deserialize)]
#[serde(untagged)]
enum Audience {
    Single(String),
    Multiple(Vec<String>),
}

#[derive(Deserialize)]
struct IdTokenClaims {
    iss: Option<String>,
    sub: Option<String>,
    user_id: Option<String>, // Fallback in passport-openidconnect@0.1.2/lib/profile.js:7-9
    aud: Option<Audience>,
    azp: Option<String>,
    exp: Option<f64>, // JS timestamps & JSON numbers are f64 (`languages/typescript.md`)
    iat: Option<f64>,
    name: Option<String>,
    preferred_username: Option<String>,
    email: Option<String>,
}

/// `GET /auth/authentik/callback`
pub async fn authentik_callback(
    State(app): State<AppState>,
    jar: SignedCookieJar,
    Query(q): Query<CallbackQuery>,
) -> Response {
    let Some(cfg) = app.oidc.as_ref() else {
        return (
            StatusCode::SERVICE_UNAVAILABLE,
            Json(json!({ "error": "Authentik SSO is not configured on this server" })),
        )
            .into_response();
    };

    let failure_redirect = format!("{}/login?error=auth_failed", app.app_url);
    // Plain `CookieJar` emits `oidc_state=; Path=/; Max-Age=0; ...` unconditionally,
    // clearing both valid and tampered/rotated-key cookies without wasting a signature on `""`.
    let cleared_jar = CookieJar::new().add(clear_state_cookie(app.is_production));

    // 1. Provider error param (`strategy.js:95-101`)
    if let Some(err_code) = q.error.as_deref().filter(|s| !s.is_empty()) {
        if err_code == "access_denied" {
            return (cleared_jar, redirect_302(&failure_redirect)).into_response();
        }
        let msg = q.error_description.unwrap_or_else(|| err_code.to_string());
        return (cleared_jar, StatusCode::INTERNAL_SERVER_ERROR, Json(json!({ "message": msg })))
            .into_response();
    }

    // 2. Missing `code` -> matches `strategy.js:121, 284` (re-initiates auth redirect)
    let Some(code) = q.code.filter(|s| !s.is_empty()) else {
        return authentik_login(State(app), jar).await;
    };

    // 3. Verify HMAC-signed CSRF state cookie + expiry + constant-time match
    let state_ok = (|| -> bool {
        let provided = q.state.as_deref()?;
        let cookie = jar.get(STATE_COOKIE_NAME)?;
        let (expected, exp_str) = cookie.value().split_once(':')?;
        let exp: i64 = exp_str.parse().ok()?;
        if OffsetDateTime::now_utc().unix_timestamp() > exp {
            return false;
        }
        expected.as_bytes().len() == provided.as_bytes().len()
            && bool::from(expected.as_bytes().ct_eq(provided.as_bytes()))
    })();

    if !state_ok {
        return (cleared_jar, redirect_302(&failure_redirect)).into_response();
    }

    // 4. Token exchange using `client_secret_post` (`oauth@0.10.2/lib/oauth2.js:182-195`)
    let mut form_params: Vec<(&str, &str)> = vec![
        ("grant_type", "authorization_code"),
        ("client_id", &cfg.client_id),
        ("client_secret", &cfg.client_secret),
        ("code", &code),
    ];
    if let Some(cb) = &cfg.callback_url {
        form_params.push(("redirect_uri", cb));
    }

    let token_res = match app.http_client.post(&cfg.token_url).form(&form_params).send().await {
        Ok(r) if r.status().is_success() => r,
        Ok(r) => {
            let status = r.status();
            let body = r.text().await.unwrap_or_default();
            tracing::error!(%status, %body, "OIDC token endpoint returned error");
            return (
                cleared_jar,
                StatusCode::INTERNAL_SERVER_ERROR,
                Json(json!({ "message": "Failed to obtain access token" })),
            )
                .into_response();
        }
        Err(err) => {
            tracing::error!(%err, "OIDC token exchange network error");
            return (
                cleared_jar,
                StatusCode::INTERNAL_SERVER_ERROR,
                Json(json!({ "message": "Failed to obtain access token" })),
            )
                .into_response();
        }
    };

    let token_body: TokenResponse = match token_res.json().await {
        Ok(t) => t,
        Err(err) => {
            return (
                cleared_jar,
                StatusCode::INTERNAL_SERVER_ERROR,
                Json(json!({ "message": format!("Invalid token response: {err}") })),
            )
                .into_response();
        }
    };

    // 5. Decode ID token payload (no JWKS check; relies on direct TLS to token endpoint per OIDC Core §3.1.3.7)
    let Some(id_token) = token_body.id_token else {
        return (
            cleared_jar,
            StatusCode::INTERNAL_SERVER_ERROR,
            Json(json!({ "message": "ID token not present in token response" })),
        )
            .into_response();
    };

    let claims: IdTokenClaims = match id_token
        .split('.')
        .nth(1)
        .ok_or("malformed id_token")
        .and_then(|p| JWT_B64.decode(p).map_err(|_| "invalid base64"))
        .and_then(|bytes| serde_json::from_slice(&bytes).map_err(|_| "invalid claims json"))
    {
        Ok(c) => c,
        Err(msg) => {
            return (
                cleared_jar,
                StatusCode::INTERNAL_SERVER_ERROR,
                Json(json!({ "message": msg })),
            )
                .into_response();
        }
    };

    // 6. Required claim presence (`strategy.js:160-168` -> `this.error`)
    let (Some(iss), Some(sub), Some(aud), Some(exp), Some(iat)) = (
        claims.iss.filter(|s| !s.is_empty()),
        claims.sub.filter(|s| !s.is_empty()),
        claims.aud,
        claims.exp.filter(|&v| v != 0.0),
        claims.iat.filter(|&v| v != 0.0),
    ) else {
        return (
            cleared_jar,
            StatusCode::INTERNAL_SERVER_ERROR,
            Json(json!({ "message": "ID token missing required claim" })),
        )
            .into_response();
    };
    let _ = iat;

    // 7. Claim validation (`strategy.js:171-186` -> `this.fail` -> `failureRedirect`)
    let now_secs = OffsetDateTime::now_utc().unix_timestamp_nanos() as f64 / 1e9;
    let aud_valid = match &aud {
        Audience::Single(a) => a == &cfg.client_id,
        Audience::Multiple(list) => {
            list.iter().any(|a| a == &cfg.client_id) && (list.len() <= 1 || claims.azp.is_some())
        }
    };
    let azp_valid = claims.azp.as_deref().map_or(true, |azp| azp == cfg.client_id);

    if iss != cfg.raw_issuer || !aud_valid || !azp_valid || exp <= now_secs {
        return (cleared_jar, redirect_302(&failure_redirect)).into_response();
    }

    // 8. Map profile from ID Token claims ONLY (matches `skipUserProfile = true` & `Profile.parse`)
    let profile_id = if !sub.is_empty() { sub } else { claims.user_id.unwrap_or_default() };
    let Some(email) = claims.email.filter(|s| !s.is_empty()) else {
        return (
            cleared_jar,
            StatusCode::INTERNAL_SERVER_ERROR,
            Json(json!({ "message": "ID token missing email claim" })),
        )
            .into_response();
    };
    let username = claims
        .name
        .as_deref()
        .filter(|s| !s.is_empty())
        .or(claims.preferred_username.as_deref().filter(|s| !s.is_empty()))
        .unwrap_or_else(|| email.split('@').next().unwrap_or(&email))
        .to_string();
    let full_name = claims
        .name
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| username.clone());

    // 9. Upsert MongoDB User, sign 30-day JWT, redirect 302 to `${APP_URL}/auth/sso-callback?token=...&userId=...`
    // (MongoDB upsert & JWT signing follow the mongodb / jsonwebtoken migration modules)
    let _ = (profile_id, full_name, token_body.access_token);
    todo!("Upsert user, sign JWT, and return (cleared_jar, redirect_302(&success_url))")
}
```

---

## 5. Semantic Traps

1. **`userInfoURL` (`${issuerUrl}/userinfo`) is NEVER called in Node.js**:
   - Despite `src/config/passport.js:24` configuring `userInfoURL: `${issuerUrl}/userinfo``, `passport-openidconnect@0.1.2/lib/strategy.js:70-73` sets `_skipUserProfile` to `true` whenever `passReqToCallback: true` and `verify.length < 10` (`verify.length` is `4`).
   - Naive Rust code that calls `GET ${issuerUrl}/userinfo` changes runtime behavior: it adds an extra network round-trip, can fail if Authentik rejects the access token or `/userinfo` URL (e.g., missing trailing slash), and may return extra claims (`picture`) that Node never saw.

2. **`Profile.parse` never sets `profile.photos`, `profile.email`, or `profile.name.formatted`**:
   - `passport-openidconnect@0.1.2/lib/profile.js:1-22` ignores `picture` and `formatted` completely.
   - Consequently, in `src/config/passport.js:37, 54, 61`, `avatarImageUrl` is **always `""`** in Node: new users always get `'https://api.dicebear.com/7.x/avataaars/svg?seed=' + username`, and existing users never have `avatarImageUrl` overwritten.

3. **Raw `AUTHENTIK_ISSUER` vs stripped `issuerUrl` trailing-slash trap**:
   - `src/config/passport.js:15` strips trailing slashes only for `authorizationURL`/`tokenURL`/`userInfoURL`, while line 21 passes **raw** `process.env.AUTHENTIK_ISSUER` as `issuer`.
   - `.env.example:33` sets `AUTHENTIK_ISSUER=https://authentik.codeandcafe.com/application/o/local-cnc/` (with trailing `/`), matching Authentik's `iss` claim in ID tokens. Comparing `claims.iss` against the stripped `issuer_url` in Rust will reject **every** Authentik login with a `failureRedirect`!

4. **`url::Url::join` breaks `${issuerUrl}/authorize` path concatenation**:
   - In `url 2.5.9`, `Url::parse("https://host/application/o/local-cnc")?.join("authorize")` follows RFC 3986 relative resolution and **replaces** the last path segment → `https://host/application/o/authorize` (dropping `local-cnc/`!).
   - Calling `.join("/authorize")` replaces the entire path → `https://host/authorize`.
   - Always concatenate `format!("{issuer_url}/authorize")` on the stripped string first, then pass to `Url::parse`.

5. **Query string encoding (`+` vs `%20`) & duplicated `openid` scope**:
   - `passport-openidconnect@0.1.2/lib/strategy.js:294-295` unconditionally prepends `'openid '` to `['openid', 'profile', 'email'].join(' ')`, producing `scope=openid%20openid%20profile%20email` (`%20` from Node's `url.format`).
   - Rust's `url::Url::query_pairs_mut()` uses `form_urlencoded` (WHATWG URL Standard, `languages/typescript.md`), encoding spaces as `+` (`scope=openid+profile+email`). Both are valid per RFC 6749 §4.1.1 / OIDC Core §3.1.2.1, but differential tests asserting exact `Location` strings must normalize query parameters rather than comparing raw strings.

6. **Token endpoint auth method: `client_secret_post` vs `client_secret_basic`**:
   - `oauth@0.10.2/lib/oauth2.js:184-192` sends `client_id` and `client_secret` in the `application/x-www-form-urlencoded` body (`client_secret_post`), **not** via HTTP Basic Auth.
   - Standard Rust OAuth2/OIDC crates (`oauth2`, `openidconnect`) default to `AuthType::BasicAuth` (`client_secret_basic`), which fails if the Authentik provider is configured strictly for `client_secret_post`. Using `reqwest::RequestBuilder::form(&[...])` matches Node directly.

7. **`reqwest` default redirect policy downgrades `POST` → `GET` on `301`/`302`**:
   - `oauth@0.10.2/lib/oauth2.js:131` does **not** follow redirects.
   - `reqwest 0.13.5` (`src/redirect.rs:3-5, 58`) follows up to 10 redirects by default and converts `POST` to `GET` (dropping the form body!) on `301`/`302`/`303`. Always build the OIDC client with `.redirect(reqwest::redirect::Policy::none())`.

8. **`reqwest 0.13.5` `rustls` TLS certificates in Alpine/minimal Docker images**:
   - `reqwest 0.13.5` (`Cargo.toml:113-119, 169-173`) defaults to `rustls` backed by `aws-lc-rs` + `rustls-platform-verifier` (which reads the OS CA bundle, not bundled `webpki-roots`).
   - Because `cnc-blog-backend/Dockerfile:6` deploys on Alpine (`node:20-alpine`), a Rust Alpine/distroless container **must** install `ca-certificates` or TLS handshakes to `https://authentik.codeandcafe.com` will fail.

9. **Base64url JWT decoding strictness (`base64 0.23.1` vs Node `Buffer`)**:
   - Node's `new Buffer(components[1], 'base64')` (`strategy.js:154`) silently accepts standard `+`/`/`, URL-safe `-`/`_`, and padded or unpadded strings.
   - In `base64 0.23.1` (`src/lib.rs:106-114`), `STANDARD` rejects `-`/`_` and missing padding, and `URL_SAFE_NO_PAD` rejects trailing `=` padding. Use `GeneralPurpose` with `alphabet::URL_SAFE` and `DecodePaddingMode::Indifferent` (as shown in §4).

10. **Polymorphic `aud` claim & `f64` timestamps (`typescript.md`)**:
    - Per RFC 7519 §4.1.3 and `strategy.js:166-179`, `claims.aud` may be either a single JSON string or an array of strings; typing it as `String` alone fails on multi-audience ID tokens.
    - Per `languages/typescript.md`, JS numbers are `f64`; `strategy.js:186` compares `claims.exp <= (Date.now() / 1000)` in floating-point seconds with zero clock skew, and `if (!claims.exp)` rejects `0` as missing.

11. **`ThreadRng` (`rand 0.10.4`) is `!Send` across `.await` points**:
    - `rand-0.10.4/src/rngs/thread.rs:80` explicitly marks `ThreadRng` as `!Send + !Sync`. Obtain `rand::rng()` inside a synchronous helper function (`generate_state()`) so the handle is dropped before any `.await` in Axum handlers.

12. **User upsert subtle quirks in `src/config/passport.js:42-69`**:
    - `User.js:41` sets `authProvider` default to `'local'`, so `if (!user.authProvider)` (`passport.js:64`) is **false** for existing local accounts — signing in with Authentik using an existing local user's email updates `fullName` only and does **not** link `authProvider`/`authProviderId`.
    - New SSO users get `isSSOUser: false` (schema default, `User.js:48-51`) and a random bcrypt password hash (in Node generated with non-cryptographic `Math.random()`; use CSPRNG in Rust).
    - If `claims.email` is missing and `name`/`preferred_username` are absent, `email.split('@')[0]` (`passport.js:35`) throws a `TypeError` caught at line 89 → `cb(error)` → `next(err)` (`500` JSON, NOT `failureRedirect`).
