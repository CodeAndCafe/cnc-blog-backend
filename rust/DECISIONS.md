# Architectural Decision Records — `cnc-blog-backend` Rust Port

Source of truth for the whole-app port of `d:\NFCNCProjects\cnc-blog\cnc-blog-backend` from Node.js (Express 5 / Mongoose 8) to standalone Rust. ADRs are numbered in order and never renumbered; changed decisions append a new ADR that supersedes the prior one.

---

## ADR-001: Whole-App Shape, Rust Stack, and Port Workflow
Status: accepted (2026-12-02)
Context: `rust-anything analyze --whole-app` (`rust-anything/analyze@1`) identifies `cnc-blog-backend` as a single-package HTTP server (`shape: "server"`, entry point `src/server.js`, 28 files, 876 LOC, 9 units across Waves 0–3, 0 tests, 0 UI files, 0 `keep` units, 0 `blocked` units). It flags 16 declared npm dependencies: 4 `good` (`jsonwebtoken`, `bcrypt`, `cors`, `dotenv`), 3 `partial` (`express` -> `axum`, `mongoose` -> `mongodb`, `multer` -> `multer` / Axum `Multipart`), and 9 `unknown` (`passport`, `cookie-parser`, `express-session`, `method-override`, `mongoose-delete`, `mongoose-sequence`, `mongoose-slug-generator`, `morgan`, `passport-openidconnect`), producing analyzer decisions `D1`–`D13`.
Decision: Port `src/server.js` as a standalone HTTP server using `axum` + `tokio` + `mongodb` + `tower-http` + `jsonwebtoken` + `bcrypt` + `dotenvy` + `reqwest` + `axum::extract::Multipart` (`multer`) + `tracing`/`tracing-subscriber` (covering `D1` and `D11`–`D13`). Follow the `rust-anything` whole-app workflow: record golden HTTP cases (`app record --http`), stand up the Axum proxy front door (`app front-door`), port units in wave order with `--end-state scaffold` and wire them incrementally (`app wire`), and remove the Node fallback at the end (`app lift`). Research all 9 `unknown` dependencies (`D2`–`D10`) against primary sources into `rust/research/<dep>.md` before porting any unit that depends on them.
Consequences: The app stays runnable and replay-verified at every step with a monotonically decreasing fallback rate. No Mongoose ODM exists in Rust, so schemas, soft-delete filters, auto-increment counters, and slug generation are implemented explicitly in Rust on top of `mongodb`.

---

## ADR-002: Route Scope and Dead Code Handling
Status: accepted (2026-12-02)
Context: Auditing all 28 files under `src/` found 24 explicit HTTP route definitions plus 1 static mount (`/images`), of which 1 route (`GET /api/Blogs/:slug` at `src/routes/blogs.js:15`) is permanently shadowed and unreachable behind `GET /api/Blogs/:id` (`src/routes/blogs.js:10`). The audit also identified genuinely unused/dead artifacts left over from an earlier Handlebars MVC scaffold: `src/util/mongoose.js` (`.toObject()` helpers), `src/util/validate.js` (never imported), `cookie-parser` (`req.cookies` never read), `method-override` (never used by JSON clients), `devDependencies.node-sass`, and `validateToken` imported-but-unused in `src/routes/upload.js:6`. While `cnc-blog-frontend` does not call `/api/Blogs/*`, `/api/Me/*`, `/api/About*`, `GET /api/Users/Profile`, `GET /auth/sso-callback`, or `GET /auth/logout`, those routes remain live in the backend.
Decision: Port all 23 reachable HTTP routes plus the `/images/*` static mount (24 reachable endpoints total) for full backend parity: `GET /health`, `GET`/`HEAD /images/*`, `/auth` (4 routes), `/api/Posts` (3 routes), `/api/Categories/:slug` (1 route), `/api/Users` (3 routes), `/api/Upload/Images` (1 route), `/api/Blogs` (7 reachable routes), `/api/Me` (2 routes), and `ALL /api/About*` (1 route). Drop genuinely dead code (`src/util/mongoose.js`, `cookie-parser`, `method-override` unless recorded tests require it, and the unreachable `GET /api/Blogs/:slug` handler `BlogController.detail`). Keep `src/util/validate.js` out of the final Axum runtime unless bridged temporarily as part of the Wave 0 `src/util/` unit gate before lift.
Consequences: Full backend API surface parity is preserved without carrying dead Handlebars-era dependencies or unreachable routes into the final Rust server.

---

## ADR-003: Case-Insensitive Routing and Express Contract Freeze
Status: accepted (2026-12-02)
Context: Express 5 defaults to case-insensitive and trailing-slash-insensitive routing (`case sensitive routing = false`, `strict routing = false`). Backend routers register PascalCase paths (`/api/Posts`, `/api/Users/Login`, `/api/Users/Profile`, `/api/Upload/Images`, `/api/Categories/:slug`, `/api/Blogs`, `/api/Me`, `/api/About`), whereas `cnc-blog-frontend` exclusively calls lowercase paths (`/api/posts`, `/api/users/login`, `/api/users`, `/api/upload/images`, `/api/categories/:slug`). Meanwhile, `cnc-blog-frontend` exhibits contract drift against the current Express backend (referencing non-existent `POST /api/users/log-out` and `POST /api/users/refresh-token`, expecting `refreshToken`/`isLoggedIn` cookies and `userRole` in login responses, commenting out its `Authorization` header interceptor, reading `post.id` instead of `post_id`, using undefined `process.env.baseApi`, and expecting SSO callback on `/login` rather than `/auth/sso-callback`). `cnc-blog-mobile` is an empty repository.
Decision: Implement case-insensitive (and trailing-slash-tolerant) route path matching in the Axum front door/router so both PascalCase Express paths and lowercase frontend paths resolve identically, while strictly preserving case for dynamic path parameter values (`:slug`, `:id`), query parameters, and static file paths under `/images/*`. Freeze the current Express API contract throughout the port: Bearer JWT authentication via `Authorization: Bearer <jwt>` only, no auth cookies issued by the backend, `{ token, userId }` login response, and no new frontend-drift endpoints added until after `app lift`.
Consequences: Existing Express callers and all currently working `cnc-blog-frontend` calls continue to match identically under Axum, and `app replay` remains a strict oracle against the original Node.js server without conflating migration with API redesign.

---

## ADR-004: Behavioral Equivalence First, Security and Logic Hardening Post-Lift
Status: accepted (2026-12-02)
Context: The audit uncovered several bugs and security gaps in the Express backend: (a) `src/app/middleware/errorHandle.js` hangs forever on `400` (`ERROR_STATUS.VALIDATE_ERROR`, including malformed JSON) via `default: break;`, swaps `404` (`'Validateion Failed'`) and `500` (`'Not Found'`) titles, and leaks `err.stack`; (b) missing `return` statements after `res.status(404)` in `PostsController.PostDetail` and `res.status(400)` in `UserController.register` cause double-send `ERR_HTTP_HEADERS_SENT` crashes and duplicate-username writes; (c) security/logic gaps include unauthenticated `POST /api/Upload/Images` (also used by frontend `/create-account` before login) and `/api/Me/*`, no upload size/MIME/filename sanitization, missing ownership checks and raw `req.body` mass-assignment on `PUT`/`PATCH`/`DELETE /api/Blogs/:id*`, unescaped `$regex` in `GET /api/Categories/:slug` plus a stray `Post.find()` + `console.log`, unchecked `confirmPassword`, missing unique index on `User.username`, `require` typo instead of `required` on `Post`/`Blog`, and `passport.js` never setting `isSSOUser: true`.
Decision: Preserve original Express externally observable behavior first so `rust-anything app replay` achieves 100% pass rate, avoiding only server-crashing hangs and double-response faults (return cleanly on 400/404 without hanging the socket or sending a second response). Defer all intentional security and logic hardening changes (`errorHandle.js` cleanup/stack removal, `confirmPassword` comparison, regex escaping, upload validation/limits, Blog ownership enforcement, `isSSOUser: true`, schema `required` fixes) to a separate user-approved pass after `app lift`.
Consequences: Replay verification stays unambiguous ("mismatch = bug in port, never in cases") and every hardening change after lift will be explicitly approved and reflected in updated tests/ADRs.

---

## ADR-005: Drop-In MongoDB, Auth, Upload, and Environment Compatibility
Status: accepted (2026-12-02)
Context: The Rust server must be a drop-in replacement for existing deployments of `cnc-blog-backend`, able to read and write the exact MongoDB collections, password hashes, JWT tokens, uploaded files, and environment configuration produced by the Node.js server without requiring a data migration or invalidating user sessions. At the same time, automated recording and replay must never mutate the user's configured `.env` database (`MONGO_URI`) or pre-existing files.
Decision: Maintain 100% on-disk, database, wire, and environment compatibility:
- **MongoDB collections & plugins:** Use `users`, `posts`, `blogs`, and `counters`. Match `mongoose-sequence` v6 counter documents (`{ id: "id" | "post_id" | "blogId", reference_value: null, seq: <i64> }`, unique compound index `{ id: 1, reference_value: 1 }`) via atomic `find_one_and_update` with `$inc: { seq: 1 }` and `upsert: true`. Match `mongoose-delete` fields (`deleted: bool`, `deletedAt: Option<DateTime>`) with default `{ deleted: { $ne: true } }` filtering and `*WithDeleted` equivalents for `MeController`. Match `mongoose-slug-generator` (`{ separator: "-", lang: false, truncate: 120, symbols: false }`) for `Post.slug` (from `title`) and `Blog.slug` (from `["name", "description"]`) alongside the Vietnamese diacritic-stripping `formatSlug` on `GET /api/Posts/:slug`.
- **Auth & tokens:** `bcrypt` cost 10 (`$2b$10$...`), HS256 JWT signed with `ACCESS_TOKEN_SECRET`, 30-day expiry (`2,592,000` s), claims `{ user: { username, email, id }, iat, exp }`.
- **Uploads & static files:** Store multipart field `"file"` under `src/images` as `${unix_millis}-${originalname}`, serve at `/images/*` (before access logging middleware), construct returned `filePath` from trimmed `BACKEND_URL` or `${proto}://${host}`.
- **Environment variables:** Honor all 12 variables in `.env.example` (`MONGO_URI`, `ACCESS_TOKEN_SECRET`, `SESSION_SECRET`, `PORT`, `HOST_NAME`, `BACKEND_URL`, `CORS_ORIGIN`, `AUTHENTIK_ISSUER`, `AUTHENTIK_CLIENT_ID`, `AUTHENTIK_CLIENT_SECRET`, `AUTHENTIK_CALLBACK_URL`, `APP_URL`) plus `NODE_ENV` with identical defaults (`PORT=3001`, `HOST_NAME=0.0.0.0`, `CORS_ORIGIN=http://localhost:3000`, `MONGO_URI=mongodb://localhost:27017/blog_express`).
- **Isolated test database:** Run `app record` and `app replay` exclusively against an ephemeral Docker MongoDB container (separate port & DB name, reset before each run via a `db-reset` script that also cleans only test-created upload files), never touching the user's configured `MONGO_URI`.
Consequences: Zero-downtime rollback and side-by-side operation against the same MongoDB database and `src/images` volume remain safe, while local verification is completely isolated and reproducible.

---

## ADR-006: Authentik OIDC SSO and Minimal CSRF State Handling
Status: accepted (2026-12-02)
Context: Authentik SSO is implemented across `src/config/passport.js` and `src/routes/auth.js` (`GET /auth/authentik`, `GET /auth/authentik/callback`, `GET /auth/sso-callback`, `GET /auth/logout`). `express-session` (`MemoryStore`, `connect.sid`, 24h `HttpOnly`, `Secure` in production) is used solely to store OIDC CSRF `state` between `/auth/authentik` and `/auth/authentik/callback`; the callback passes `session: false`, upserts the user by `email`, signs a 30-day JWT, and redirects to `${APP_URL}/auth/sso-callback?token=<jwt>&userId=<user.id>` (or `${APP_URL}/login?error=auth_failed` on failure). Endpoints are built directly as `${issuerUrl}/{authorize,token,userinfo}` without `.well-known` discovery, and return `503` JSON when `AUTHENTIK_ISSUER` or `AUTHENTIK_CLIENT_ID` is unset.
Decision: Keep all four `/auth` endpoints in Rust. Replace `express-session`, `passport`, and `passport-openidconnect` with an in-memory TTL CSRF state map paired with an `HttpOnly` cookie (`Secure` when `NODE_ENV=production`, 24h max-age) and direct `reqwest` HTTP calls to `${issuerUrl}/authorize`, `${issuerUrl}/token`, and `${issuerUrl}/userinfo` (trimming trailing slashes on `AUTHENTIK_ISSUER`). Return `503` `{ "error": "Authentik SSO is not configured on this server" }` when unconfigured, preserve user upsert semantics and JWT issuance, and keep `/auth/sso-callback` and `/auth/logout` behaviors verbatim.
Consequences: Eliminates heavy session/passport framework emulation while matching Authentik OIDC runtime behavior, error codes, and redirect targets.

---

## ADR-007: Equivalence Bar and Dynamic Noise Normalization
Status: accepted (2026-12-02)
Context: Several endpoints emit non-deterministic values across runs: MongoDB `_id` ObjectIds, `createdAt`/`updatedAt`/`deletedAt`/`timestamp` ISO dates, `GET /health` `uptime`, HS256 JWTs (`iat`/`exp`), and Multer `${Date.now()}-` upload filename prefixes. `rust-anything app record` classifies run-to-run variance into `values`, `order`, and `lines`.
Decision: Hold the Rust server to exact HTTP status codes, exact semantically significant headers (`Content-Type`, `Location`, `Access-Control-*`, and `Set-Cookie` attributes where set), and JSON-equivalent response bodies. Normalize dynamic noise (`_id`, timestamps, `uptime`, JWTs, upload timestamp prefixes) strictly in the recorded cases (`rust/app-cases/`), never by altering production code to suppress real values. Never silently accept `lines` (`...`) wildcards or unexplained `order` variance; stabilize inputs or inspect and document every noisy case.
Consequences: Replay catches real regressions in schema, status, headers, and sorting while tolerating unavoidable per-run identifiers and timestamps.

---

## ADR-008: Target Platforms, Toolchain, and Deployment Packaging
Status: accepted (2026-12-02)
Context: Local development and verification run on Windows (`x86_64-pc-windows-msvc`, `rustc 1.100.1`, VS 2022 Build Tools available; Docker daemon running). Production runs in Docker on Linux via Coolify behind Cloudflare Tunnel (`Dockerfile` exposes `3001`, creates `src/images`, and defines `HEALTHCHECK` on `http://localhost:3001/health`).
Decision: Target native Windows (`x86_64-pc-windows-msvc`, `rustc 1.100.1`) for local builds, unit gates, and `app record`/`app replay` verification, and ship a multi-stage Linux `Dockerfile.rust` producing a lean runtime container that creates `src/images`, exposes port `3001`, and runs `HEALTHCHECK` against `http://localhost:3001/health` for Coolify deployment.
Consequences: Developers get fast native verification without cross-compilation blockers, and production deployment remains a drop-in container swap alongside the original Node `Dockerfile`.

---

## ADR-009: Checkpoints, Reference Preservation, and Cutover
Status: accepted (2026-12-02)
Context: A whole-app port requires explicit human approval gates before major transitions and a safe, reversible cutover path. The user chose to keep the original Node.js backend untouched as a reference until production switch-over succeeds.
Decision: Leave all original Node.js files (`src/`, `package.json`, `Dockerfile`) untouched as reference throughout the port. Pause for explicit user approval at two checkpoints:
1. **Checkpoint 1:** After the Axum front door (`rust/app`) passes 100% `app replay` and Wave 0 (`src/util/` gated) is complete.
2. **Checkpoint 2:** Before `rust-anything app lift`, reviewing `obligations --check` (0 blockers), 0% fallback rate, gate & replay results, and cutover readiness.
At cutover, generate an interactive `rust/cutover.sh` script covering deployment, health verification, traffic switch, and step-by-step rollback to the Node.js backend.
Consequences: The user retains full visibility and control at each major milestone, and production cutover is reversible at every step.

## ADR-010: Waive 3 obligations
Status: accepted (2026-12-02)
Context: no recorded case exercises 3 obligations: `export:src/util/mongoose.js#mongooseToObject`, `export:src/util/mongoose.js#multiplemongooseToObject`, `route:src/routes/blogs.js#GET /:slug`
Decision: waived, because Dead/unreachable original code explicitly dropped per ADR-002 (GET /api/Blogs/:slug is permanently shadowed by GET /:id; mongoose.js helpers are unused Handlebars leftovers).
Consequences: `app lift` no longer stops on them, and nothing proves the lifted program reproduces them; delete the entry from the decisions file to make them block again

## ADR-011: Waive 2 obligations
Status: accepted (2026-12-02)
Context: no recorded case exercises 2 obligations: `export:src/app/middleware/errorHandle.js#default`, `export:src/constant/error.js#ERROR_STATUS`
Decision: waived, because Original errorHandle.js hangs sockets on 400 and leaks Node V8 stack traces on 500, so HTTP 500 cases were omitted per ADR-004; ERROR_STATUS is imported only by errorHandle.js and ported with unit tests in rust/app.
Consequences: `app lift` no longer stops on them, and nothing proves the lifted program reproduces them; delete the entry from the decisions file to make them block again

## ADR-012: Waive 5 obligations
Status: accepted (2026-12-02)
Context: no recorded case exercises 5 obligations: `env:APP_URL`, `env:AUTHENTIK_CALLBACK_URL`, `env:AUTHENTIK_CLIENT_ID`, `env:AUTHENTIK_CLIENT_SECRET`, `env:AUTHENTIK_ISSUER`
Decision: waived, because Authentik OIDC is intentionally unconfigured in single-env HTTP replay (503 guard verified by cases 008-009) to avoid external IdP calls; configured OIDC URL/redirect/callback behavior is verified by Rust unit tests in rust/app.
Consequences: `app lift` no longer stops on them, and nothing proves the lifted program reproduces them; delete the entry from the decisions file to make them block again

## ADR-013: Waive 3 obligations
Status: accepted (2026-12-02)
Context: no recorded case exercises 3 obligations: `env:BACKEND_URL`, `env:HOST_NAME`, `env:NODE_ENV`
Decision: waived, because HTTP replay runs under one non-prod process env (matching local .env defaults, exercising Host fallback in case 043 and non-Secure cookies in case 012); non-default values are verified by Rust unit tests in rust/app.
Consequences: `app lift` no longer stops on them, and nothing proves the lifted program reproduces them; delete the entry from the decisions file to make them block again

## ADR-014: Waive 1 obligation
Status: accepted (2026-12-02)
Context: no recorded case exercises 1 obligation: `error:src/config/db/index.js#connect:process.exit(1)`
Decision: waived, because Fatal process exit on unreachable MongoDB at boot cannot run inside HTTP server replay (--ready GET /health); fail-fast startup error handling is verified by Rust unit tests.
Consequences: `app lift` no longer stops on them, and nothing proves the lifted program reproduces them; delete the entry from the decisions file to make them block again

## ADR-015: Attest 6 families: export, command, flag, route, env, error-path
Status: accepted (2026-12-02)
Context: the ledger cannot prove these families complete (`export`: partial, 30 listed, 1 not listed; `command`: unknown, 0 listed, 13 not listed; `flag`: unknown, 0 listed, 13 not listed; `route`: partial, 23 listed, 24 not listed; `env`: partial, 13 listed, 14 not listed; `error-path`: partial, 1 listed, 1 not listed)
Decision: attested by a person, because Complete manual audit of all 28 JS files under src/ (api-audit.md) confirmed this HTTP server has no CLI commands/flags, reads exactly these 13 env vars, exposes exactly these 23 reachable routes plus /images static mount and /api/About (all recorded in 57 HTTP cases), and all exports/error paths are accounted for.
Consequences: `app lift` accepts the family as it is listed today; the attestation stops holding as soon as the ledger of the family changes, and a new one is then needed
