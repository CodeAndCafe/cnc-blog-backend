# `method-override("_method")` → Axum 0.8 / Tower Pre-Routing Layer (or Removal)

Primary-source migration research for `method-override@3.0.0` (`app.use(methodOverride("_method"))` at `cnc-blog-backend/src/server.js:67`) when migrating to Rust `axum@0.8.9` + `tower@0.5.3` + `http@1.6.0` (compatible with `rustc 1.100.1`, Rust 2024 or 2021 edition).

---

## 1. Is `method-override` Dead or Needed in `cnc-blog-backend`?

### Primary-Source Codebase Audit

Exhaustive search across both `cnc-blog-backend/src/**` and `cnc-blog-frontend/src/**`:
- **Only reference in the entire repository:** `cnc-blog-backend/src/server.js:7,66-67`:
  ```js
  const methodOverride = require("method-override");
  // ...
  // Override with POST having ?_method=DELETE or ?_method=PUT
  app.use(methodOverride("_method"));
  ```
- **Zero references** to `_method`, `originalMethod`, or `X-HTTP-Method-Override` anywhere in `cnc-blog-backend/src/app/**`, `cnc-blog-backend/src/routes/**`, or `cnc-blog-frontend/src/**`.
- **Historical origin:** `cnc-blog-backend/src/app/controllers/BlogController.js:11,77,87,97,107` contains commented-out Handlebars/SSR calls (`// res.render("home", ...)`, `// res.redirect("/me/stored/blogs")`, `// res.redirect("/me/trash/blogs")`). HTML `<form>` elements can only send `GET`/`POST`, so the original SSR tutorial app used `<form method="POST" action="/blogs/:id?_method=DELETE">` / `PUT` / `PATCH`. The app was subsequently converted into a JSON REST API consumed by Next.js + `axios` (`cnc-blog-frontend/src/lib/axios.ts`), which sends native HTTP verbs.

### Recommendation
- **For the repo's Next.js frontend:** `method-override` is **dead code** and can be omitted cleanly if strict legacy-form compatibility is not required.
- **For 100% wire-level parity / differential testing** (e.g. external scripts or parity tests calling `POST /api/Blogs/:id?_method=DELETE`, `POST /api/Blogs/:id?_method=PUT`, `POST /api/Blogs/:id/restore?_method=PATCH`, `POST /api/Blogs/:id/force?_method=DELETE`): implementing it in Tower is **trivial (~45 lines, zero new crates)** — **provided** it is placed **outside** `axum::Router` (pre-routing) and **after** `CorsLayer`!

---

## 2. Exact Current Node.js Behavior (`method-override@3.0.0`)

Verified line-by-line from `cnc-blog-backend/node_modules/method-override/index.js:1-144` and `node_modules/methods/index.js:1-69`:

1. **Query-string-only lookup (NOT `req.body`, NOT HTTP header!):**
   - `createGetter("_method")` (`method-override/index.js:87-94`) checks `str.substr(0, 2).toUpperCase() === 'X-'`. Because `"_method"` does **not** start with `"X-"`, it calls **`createQueryGetter("_method")`** (`index.js:93,100-106`).
   - **Misleading upstream JSDoc warning:** `method-override/index.js:30-31` says *"will look for the method in `req.body[getter]`"*, which is **false** in the actual code! `createQueryGetter` parses `parseurl(req).query || ''` via Node's `querystring.parse` and reads `query["_method"]` (`index.js:102-104`). It **never** reads `req.body._method` and **never** reads `X-HTTP-Method-Override` (and therefore **never** sets a `Vary` header — `vary(res, str)` is only inside `createHeaderGetter` at `index.js:117`).
2. **Source method gate (`opts.methods`):**
   - No `options` object is passed at `src/server.js:67`, so `methods` defaults to **`['POST']`** (`index.js:53-55`).
   - Saves `req.originalMethod = req.originalMethod || req.method` (`index.js:61`).
   - If `req.originalMethod !== 'POST'`, immediately calls `next()` without inspecting the query string (`index.js:64-66`). Thus `GET /api/Blogs/1?_method=DELETE` is **not** overridden.
3. **Duplicate query parameters:**
   - `querystring.parse("_method=DELETE&_method=PUT")` returns `['_method': ['DELETE', 'PUT']]`.
   - `index.js:69-71` takes **`val[0]`** (the **first** occurrence: `DELETE`).
4. **Target method validation (`supports(method)`):**
   - `index.js:74-77,140-144` checks `typeof method === 'string'` and `require('methods').indexOf(method.toLowerCase()) !== -1`.
   - `node_modules/methods/index.js:29-33` returns `http.METHODS.map(m => m.toLowerCase())` — the **35 methods** supported by Node's `llhttp` parser (verified on installed Node `v24.20.0`: `ACL`, `BIND`, `CHECKOUT`, `CONNECT`, `COPY`, `DELETE`, `GET`, `HEAD`, `LINK`, `LOCK`, `M-SEARCH`, `MERGE`, `MKACTIVITY`, `MKCALENDAR`, `MKCOL`, `MOVE`, `NOTIFY`, `OPTIONS`, `PATCH`, `POST`, `PROPFIND`, `PROPPATCH`, `PURGE`, `PUT`, `QUERY`, `REBIND`, `REPORT`, `SEARCH`, `SOURCE`, `SUBSCRIBE`, `TRACE`, `UNBIND`, `UNLINK`, `UNLOCK`, `UNSUBSCRIBE`).
   - If valid: sets `req.method = method.toUpperCase()` (`index.js:75`).
   - If empty (`?_method=`) or unrecognized (`?_method=FOOBAR`): **silently ignored** — `req.method` stays `POST`; no `400` error is thrown.
5. **Query string is NOT mutated:**
   - `?_method=...` remains in `req.url`, `req.originalUrl`, and `req.query`.
6. **Exact position in `src/server.js` pipeline:**
   - **After `cors` (`src/server.js:22`):** `POST /api/Posts?_method=OPTIONS` does **not** trigger CORS preflight.
   - **After `express.static("/images")` (`src/server.js:61`):** `POST /images/a.png?_method=GET` is **not** served by static middleware (static sees `POST`, falls through via `next()`, then `methodOverride` turns it into `GET`, which then 404s).
   - **After `express.urlencoded` and `express.json` (`src/server.js:63-64`):** Request body is already parsed (and 100 KiB limit checked) while `req.method === 'POST'`, **before** the method changes to `PUT`/`PATCH`/`DELETE`/`GET`.
   - **Before `morgan("combined")` (`src/server.js:70`):** `morgan` logs the **overridden** `req.method` (see `morgan.md` §1.2).
   - **Before route dispatch (`src/server.js:73-82`):** Express routes on the overridden method.

---

## 3. Recommended Rust Crates, Versions & Feature Flags

**No dedicated crate is needed.** Everything required is already in the Axum/Tower dependency tree (verified via `cargo info` against `rustc 1.100.1`):

```toml
[dependencies]
http = "1.6.0"            # Method, Request (Docs: https://docs.rs/http/1.6.0)
tower = "0.5.3"           # Layer, Service (Docs: https://docs.rs/tower/0.5.3)
form_urlencoded = "1.2.3" # Same percent/+-decoding semantics as Node querystring.parse (already transitive via axum `form`/`query`)
```

---

## 4. Concrete Code Mapping / Pattern

Because `axum::Router::layer` runs **after** route and method matching ([docs.rs/axum/0.8.9/axum/middleware](https://docs.rs/axum/0.8.9/axum/middleware/index.html#rewriting-request-uri-in-middleware)), `MethodOverrideLayer` **must wrap the `Router` externally** (`ServiceBuilder::new().layer(cors).layer(ExpressPathNormalizeLayer).layer(MethodOverrideLayer::default()).service(router)`).

```rust
use http::{Method, Request};
use std::task::{Context, Poll};
use tower::{Layer, Service};

/// Preserves the pre-override HTTP method (equivalent to Express `req.originalMethod`).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OriginalMethod(pub Method);

/// Allowed target methods matching Node.js `http.METHODS` (`node_modules/methods/index.js`).
/// For minimal REST-only surface, restrict to GET/HEAD/PUT/PATCH/DELETE/OPTIONS.
const NODE_HTTP_METHODS: &[&str] = &[
    "ACL", "BIND", "CHECKOUT", "CONNECT", "COPY", "DELETE", "GET", "HEAD", "LINK", "LOCK",
    "M-SEARCH", "MERGE", "MKACTIVITY", "MKCALENDAR", "MKCOL", "MOVE", "NOTIFY", "OPTIONS",
    "PATCH", "POST", "PROPFIND", "PROPPATCH", "PURGE", "PUT", "QUERY", "REBIND", "REPORT",
    "SEARCH", "SOURCE", "SUBSCRIBE", "TRACE", "UNBIND", "UNLINK", "UNLOCK", "UNSUBSCRIBE",
];

#[derive(Clone)]
pub struct MethodOverrideLayer {
    query_key: &'static str,
}

impl Default for MethodOverrideLayer {
    fn default() -> Self {
        Self {
            query_key: "_method",
        }
    }
}

impl<S> Layer<S> for MethodOverrideLayer {
    type Service = MethodOverride<S>;
    fn layer(&self, inner: S) -> Self::Service {
        MethodOverride {
            inner,
            query_key: self.query_key,
        }
    }
}

#[derive(Clone)]
pub struct MethodOverride<S> {
    inner: S,
    query_key: &'static str,
}

impl<S, ReqBody> Service<Request<ReqBody>> for MethodOverride<S>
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
        let orig = req.method().clone();
        req.extensions_mut()
            .entry::<OriginalMethod>()
            .or_insert_with(|| OriginalMethod(orig.clone()));

        // 1. Default `opts.methods = ['POST']` (method-override/index.js:53-55,64)
        // 2. Skip `/images` mount so `POST /images/a.png?_method=GET` is NOT served by ServeDir
        //    (matches `src/server.js:61` static middleware running before `src/server.js:67`).
        let path = req.uri().path();
        let is_images = path.eq_ignore_ascii_case("/images")
            || path
                .get(..8)
                .is_some_and(|p| p.eq_ignore_ascii_case("/images/"));

        if orig == Method::POST && !is_images {
            if let Some(query) = req.uri().query() {
                // Take FIRST matching `_method` param (method-override/index.js:69-71)
                let first_val = form_urlencoded::parse(query.as_bytes())
                    .find(|(k, _)| k == self.query_key)
                    .map(|(_, v)| v.into_owned());

                if let Some(raw) = first_val {
                    let upper = raw.to_ascii_uppercase();
                    if NODE_HTTP_METHODS.binary_search(&upper.as_str()).is_ok() {
                        if let Ok(parsed) = Method::from_bytes(upper.as_bytes()) {
                            *req.method_mut() = parsed;
                        }
                    }
                }
            }
        }

        self.inner.call(req)
    }
}
```

**Required Layer Ordering (outermost -> innermost on incoming request):**

```text
CorsLayer                          // Sees real POST; POST ?_method=OPTIONS does NOT trigger CORS preflight
  -> ExpressPathNormalizeLayer     // Stashes OriginalUri, normalizes static prefixes
    -> MethodOverrideLayer         // Rewrites POST -> PUT/PATCH/DELETE (skips /images) BEFORE routing
      -> Router
          ├─ /images -> ServeDir   // Unlogged static files (not bypassed by POST ?_method=GET)
          └─ logged_router         // morgan_combined_middleware sees overridden req.method!
               └─ routes           // Axum MethodRouter dispatches on overridden req.method!
```

---

## 5. Semantic Traps (`method-override@3.0.0` vs Naive Rust / Axum 0.8)

1. **Applying `MethodOverrideLayer` via `Router::layer(...)` completely breaks routing.**
   - Source: `axum-0.8.9/src/routing/mod.rs` (`Router::layer` runs **after** path & method matching).
   - Impact: `POST /api/blogs/123?_method=DELETE` matches `POST /api/blogs/{id}` (405 Method Not Allowed) **before** the middleware ever mutates `*req.method_mut()`.
   - Fix: Always apply `MethodOverrideLayer` externally around `Router` via `ServiceBuilder::new().layer(...).service(router)`.
2. **Placing `MethodOverrideLayer` OUTSIDE `CorsLayer` turns `POST ?_method=OPTIONS` into a CORS preflight.**
   - Source: `tower-http-0.7.1/src/cors/mod.rs:715` intercepts **all** `Method::OPTIONS` requests; in Express `cors` (`src/server.js:22`) runs **before** `methodOverride` (`src/server.js:67`).
   - Fix: Place `CorsLayer` strictly **outside** `MethodOverrideLayer`.
3. **Not excluding `/images` lets `POST /images/a.png?_method=GET` serve static files.**
   - Source: `src/server.js:61` (`express.static("/images")`) runs before `src/server.js:67` (`methodOverride`).
   - Fix: Guard `!is_images` inside `MethodOverride::call` (as shown in §4).
4. **Calling `http::Method::from_bytes` without uppercasing or whitelisting breaks lowercase overrides and permits arbitrary custom methods.**
   - Source: `http-1.5.0/src/method.rs:102-146` — `Method::from_bytes(b"delete")` returns `Ok(ExtensionInline("delete")) != Method::DELETE`, and `Method::from_bytes(b"FOOBAR")` succeeds! Meanwhile `method-override/index.js:75,140-144` uppercases and restricts to Node's `http.METHODS`.
   - Fix: Always `.to_ascii_uppercase()` and validate against `NODE_HTTP_METHODS` (or a strict REST subset) before calling `Method::from_bytes`.
5. **Misreading `method-override`'s JSDoc and checking `req.body._method` or `X-HTTP-Method-Override`.**
   - Source: `method-override/index.js:31` (stale comment) vs `method-override/index.js:87-106` (actual implementation: string `"_method"` ONLY reads the URL query string).
   - Impact: Checking `req.body._method` would buffer the request body before routing (breaking streaming/multipart and differing from Node.js).
6. **`POST ?_method=GET` or `?_method=HEAD` changes `axum::Form<T>` extraction source from body to query string.**
   - Source: `axum-0.8.9/src/form.rs:81-82` (`Form` reads query string for `GET`/`HEAD` and body for other methods) vs `src/server.js:63-67` (Express parses body **before** `methodOverride` runs).
   - Impact: Similarly, in Express a malformed JSON body on `POST /api/Posts?_method=GET` triggers a `body-parser` error before `methodOverride`, whereas in Axum a `GET` handler that doesn't extract `Json` never reads the body.
7. **Handlers using `axum::extract::Query<T>` with `#[serde(deny_unknown_fields)]` fail on `?_method=...`.**
   - Source: `method-override/index.js:100-106` never strips `_method` from the URL query string.
   - Fix: Do not put `#[serde(deny_unknown_fields)]` on `Query<T>` structs (e.g. `PostsController.Posts` pagination `pageNumber`/`pageSize`).
8. **Duplicate `_method` query params: first wins, not last.**
   - Source: `method-override/index.js:69-71` (`Array.isArray(val) ? val[0] : val`).
   - Impact: Collecting query params into a `HashMap` overwrites earlier entries (last-wins), diverging from Node.js on `?_method=DELETE&_method=PUT`. Use `.find(...)` on `form_urlencoded::parse` (first-wins).
9. **Empty `?_method` or `?_method=` must NOT fail with `400`.**
   - Source: `method-override/index.js:140-144` (`""` is falsy -> `supports("")` is falsy -> silently falls through as `POST`).
   - Fix: Leave `req.method` unchanged when the value is empty or unsupported.
