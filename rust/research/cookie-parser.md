# Rust Migration Research: `cookie-parser`

## 1. Metadata & Primary Sources

- **npm package (`package.json:15`)**: `"cookie-parser": "^1.4.7"`
- **Locked version (`package-lock.json`)**: `cookie-parser@1.4.7` (`https://registry.npmjs.org/cookie-parser/-/cookie-parser-1.4.7.tgz`)
  - Direct dependencies: `cookie@0.7.2`, `cookie-signature@1.0.6` (nested under `node_modules/cookie-parser/node_modules/cookie-signature`)
- **Target toolchain**: `rustc 1.100.1` (Rust 2024 / 2021 edition)
- **Primary sources inspected**:
  - `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\server.js`
  - Full-repo recursive search across all 27 files under `d:\NFCNCProjects\cnc-blog\cnc-blog-backend\src\`
  - `cookie-parser@1.4.7` source: `index.js` (verified from locked npm tarball)
  - `cookie@0.7.2` source: `index.js` (verified from locked npm tarball)
  - `express-session@1.19.0` source: `index.js` lines 544-601 (verifying independence from `cookie-parser`)
  - RFC 6265 §4.1.1, §5.4 (`https://datatracker.ietf.org/doc/html/rfc6265`) & RFC 9113 §8.2.3 (HTTP/2 multiple `Cookie` headers)
  - `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`
  - Crate sources/docs: `axum-extra 0.12.6` (`src/extract/cookie/mod.rs`, `Cargo.toml`), `cookie 0.18.3` (`src/parse.rs`, `src/jar.rs`, `Cargo.toml`)

---

## 2. Exact Current Node.js Behavior in `cnc-blog-backend`

### 2.1 Registration (`src/server.js:10, 29-30`)

```js
const cookieParser = require("cookie-parser");
// ...
app.use(cookieParser());
```

Called with **no arguments** (`secret = undefined`, `options = undefined`).

### 2.2 Per-Request Runtime Execution (`cookie-parser@1.4.7/index.js:39-73`)

On every incoming HTTP request:
1. Guards against double-parsing: `if (req.cookies) return next();` (`index.js:45-47`).
2. Sets `req.secret = undefined`, `req.cookies = Object.create(null)`, and `req.signedCookies = Object.create(null)` (`index.js:51-53`).
3. If `req.headers.cookie` is absent/empty, calls `next()` immediately (`index.js:56-58`).
4. Otherwise parses `req.headers.cookie` using `cookie.parse(cookies, undefined)` (`cookie@0.7.2/index.js:100-151`):
   - Splits on `;` and `=`, trims ASCII space (`0x20`) and tab (`0x09`).
   - Keeps **first** occurrence for duplicate cookie names (`if (!__hasOwnProperty.call(obj, key))`, `cookie@0.7.2/index.js:134`).
   - Strips surrounding double quotes `"..."` (`cookie@0.7.2/index.js:138-141`).
   - Runs `decodeURIComponent` wrapped in `tryDecode` (falls back to raw string on `URIError`, `cookie@0.7.2/index.js:304-308, 329-335`).
5. **Skips** `signedCookies(...)` because `secrets.length === 0` (`cookie-parser@1.4.7/index.js:63`).
6. Runs `JSONCookies(req.cookies)` (`cookie-parser@1.4.7/index.js:69, 83-118`), replacing any string starting with `"j:"` with `JSON.parse(str.slice(2))` if valid JSON.

### 2.3 Complete Codebase Audit: `cookie-parser` Is Completely Unused

Recursive inspection of all 27 files in `src/` proves:
- **`req.cookies`**: **0 occurrences** across the entire repository.
- **`req.signedCookies`**: **0 occurrences** across the entire repository.
- **`res.cookie` / `res.clearCookie`**: **0 occurrences** across the entire repository.
- **`express-session@1.19.0` does NOT rely on `cookie-parser`**: `express-session@1.19.0/index.js:544-567` reads `req.headers.cookie` directly via its own `cookie.parse(header)` call (since `express-session` 1.5.0+). Its fallback reads of `req.signedCookies` / `req.cookies` (`index.js:570-598`) only execute if `req.headers.cookie` yielded no valid signed session cookie (and emit a deprecation warning if ever hit). Because `src/server.js:35` explicitly passes `secret` to `session(...)`, `req.secret = undefined` set by `cookieParser()` is also ignored (`express-session@1.19.0/index.js:217`).
- **Observable HTTP effect**: **None.** `cookie-parser` never rejects malformed `Cookie` headers (it silently ignores unparseable segments and falls back on bad `%` escapes) and never mutates any response header.

---

## 3. Recommended Rust Crate(s) & Exact Versions / Feature Flags

**Recommendation: Drop `cookie-parser` completely — do NOT add global cookie-parsing middleware to the Axum router.**

Only the OIDC routes (`GET /auth/authentik`, `GET /auth/authentik/callback`, optionally `GET /auth/logout`) interact with cookies, and Axum extracts cookies **lazily per handler** via `axum-extra`'s infallible `FromRequestParts` extractors (`CookieJar` / `SignedCookieJar`) with zero per-request overhead on `/api/*`, `/images/*`, and `/health`.

When per-handler cookie parsing is needed (for OIDC state or future routes), use:

```toml
[dependencies]
# Already used for OIDC CSRF state (see express-session.md); pulls `cookie = "0.18"` with `percent-encode` enabled (`axum-extra-0.12.6/Cargo.toml:163-167`)
axum-extra = { version = "0.12.6", features = ["cookie", "cookie-signed", "cookie-key-expansion"] } # MSRV 1.80

# Or standalone when parsing raw `http::HeaderMap` manually without Axum extractors:
cookie = { version = "0.18.3", features = ["percent-encode"] }                                      # MSRV 1.56
```

Compatible with `rustc 1.100.1` (Rust 2021 / 2024 edition).

---

## 4. Concrete Code Mapping / Pattern

### Removing Dead Global Middleware

```rust
// Node (`src/server.js:30`):
// app.use(cookieParser());

// Rust (`axum 0.8.9`):
// Nothing added to `Router::layer(...)`.
// Cookies are only extracted in handlers that actually declare `CookieJar` or `SignedCookieJar`.
```

### On-Demand Plaintext Cookie Extraction (If Needed by Future Routes)

```rust
use axum::{Json, response::IntoResponse};
use axum_extra::extract::cookie::CookieJar;
use serde_json::{Value, json};

/// `CookieJar` has `Rejection = Infallible` (`axum-extra-0.12.6/src/extract/cookie/mod.rs:97`),
/// matching `cookie-parser`'s behavior of never rejecting requests on missing/malformed cookies.
pub async fn read_cookie_example(jar: CookieJar) -> impl IntoResponse {
    let raw = jar.get("example").map(|c| c.value().to_owned());

    // Optional parity helper if a future route ever reads Express `j:{...}` JSON cookies:
    let parsed_json: Option<Value> = raw
        .as_deref()
        .and_then(|s| s.strip_prefix("j:"))
        .and_then(|json_str| serde_json::from_str(json_str).ok());

    Json(json!({ "raw": raw, "json": parsed_json }))
}
```

### Node-Identical First-Wins Raw `HeaderMap` Parsing (Only If Exact `cookie@0.7.2` Edge-Case Parity Is Needed)

```rust
use axum::http::{HeaderMap, header::COOKIE};
use cookie::Cookie;
use std::collections::HashMap;

/// Parses all `Cookie` headers with first-wins semantics (matching `cookie@0.7.2/index.js:134`)
/// and tolerates invalid UTF-8 percent-escapes by falling back to the raw value.
pub fn parse_cookies_first_wins(headers: &HeaderMap) -> HashMap<String, String> {
    let mut map = HashMap::new();
    for header_val in headers.get_all(COOKIE) {
        let Ok(raw_header) = header_val.to_str() else {
            continue;
        };
        for part in raw_header.split(';') {
            let parsed = Cookie::parse_encoded(part).or_else(|_| Cookie::parse(part));
            if let Ok(c) = parsed {
                let val = c.value();
                // Strip surrounding double quotes like `cookie@0.7.2/index.js:138-141`
                let unquoted = val
                    .strip_prefix('"')
                    .and_then(|s| s.strip_suffix('"'))
                    .unwrap_or(val);
                map.entry(c.name().to_owned())
                    .or_insert_with(|| unquoted.to_owned());
            }
        }
    }
    map
}
```

---

## 5. Semantic Traps

Although `cookie-parser` is unused in `cnc-blog-backend` today, the underlying `cookie@0.7.2` parser (shared by `cookie-parser@1.4.7` and `express-session@1.19.0`) differs from Rust's `axum-extra 0.12.6` / `cookie 0.18.3` in several subtle ways that matter for any cookie-reading route (including OIDC callbacks):

1. **Duplicate cookie names — First-Wins (Node) vs Last-Wins (Rust `axum-extra` / `cookie`)**:
   - `cookie@0.7.2/index.js:134` checks `if (!__hasOwnProperty.call(obj, key))`, retaining the **first** cookie with a given name. (Browsers per RFC 6265 §5.4 typically list cookies with more-specific `Path` attributes first.)
   - `axum-extra-0.12.6/src/extract/cookie/mod.rs:124-126` iterates `cookies_from_request(headers)` and calls `jar.add_original(cookie)`, which calls `self.original_cookies.replace(...)` (`cookie-0.18.3/src/jar.rs:153`) — retaining the **last** occurrence! If a browser ever sends two cookies with the same name (e.g., one scoped to `/auth` and a stale one scoped to `/`), Node picks the first and `axum-extra` picks the last. Always set cookies consistently with `Path=/` (and matching `Path=/` on removal) to prevent shadowing duplicates.

2. **Double-quoted cookie values (`name="value"`)**:
   - `cookie@0.7.2/index.js:138-141` strips a matching leading and trailing `"` before `decodeURIComponent`.
   - `cookie-0.18.3/src/parse.rs:114-140` leaves surrounding `"` characters intact as part of `cookie.value()`.

3. **Invalid percent-encoding / non-UTF-8 escapes**:
   - `cookie@0.7.2/index.js:329-335` catches `URIError` in `tryDecode` and keeps the raw un-decoded cookie value.
   - `cookie-0.18.3/src/parse.rs:85-86` returns `Err(ParseError::Utf8Error)` if percent-decoding produces invalid UTF-8, and `axum-extra-0.12.6/src/extract/cookie/mod.rs:110` applies `.filter_map(|c| Cookie::parse_encoded(...).ok())`, **silently dropping** that cookie.

4. **Non-ASCII bytes anywhere in a `Cookie` header**:
   - `axum-extra-0.12.6/src/extract/cookie/mod.rs:108` calls `value.to_str().ok()` on each `Cookie` `HeaderValue`. Because `http::HeaderValue::to_str()` rejects any byte outside visible ASCII (`0x20..=0x7E`) and `\t`, a single non-ASCII byte in an unrelated third-party cookie on the same domain causes `axum-extra` to **silently drop the entire `Cookie` header** (including `oidc_state`!). If unrelated cookies on the parent domain (`codeandcafe.com`) can contain raw UTF-8/Latin-1 bytes, parse `header_val.as_bytes()` manually (scanning `;`-separated slices with `std::str::from_utf8` per cookie) instead of calling `HeaderValue::to_str()` on the whole header.

5. **Multiple `Cookie` headers under HTTP/2**:
   - RFC 9113 §8.2.3 allows HTTP/2 clients/proxies (such as Cloudflare Tunnel) to split cookies across multiple `cookie` header frames. Both Node's HTTP parser and `axum-extra` (`headers.get_all(COOKIE)`, `mod.rs:106`) handle multiple `Cookie` headers; any custom manual Rust parser **must** use `headers.get_all(COOKIE)`, never `headers.get(COOKIE)` (which silently ignores all headers after the first).

6. **Automatic `j:` JSON cookie parsing & `s:` signed-cookie separation**:
   - `cookie-parser@1.4.7/index.js:63-69` automatically converts `j:`-prefixed values into JS objects and (when given a secret) moves `s:`-prefixed cookies into `req.signedCookies`. `axum-extra`'s `CookieJar` never auto-parses JSON and never auto-unsigns; signed cookies require `SignedCookieJar` explicitly.

7. **Response propagation (`#[must_use]`)**:
   - Unlike Express where `res.cookie(...)` mutates the response in place, `axum-extra`'s `CookieJar::add` and `CookieJar::remove` consume and return a new `CookieJar` that **must** be returned in the handler's response tuple `(jar, body)` (`axum-extra-0.12.6/src/extract/cookie/mod.rs:87, 174-197, 205-212`).
