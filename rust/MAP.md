# Port Map — `cnc-blog-backend` to Pure Rust

## Goal

Port `d:\NFCNCProjects\cnc-blog\cnc-blog-backend` (`src/server.js`, Express 5.1 / Mongoose 8.15, 28 files, 876 LOC) into a standalone pure Rust HTTP server (`axum` + `tokio` + `mongodb`) with 100% `rust-anything app replay` parity and drop-in MongoDB, JWT/bcrypt, Authentik OIDC, upload, and environment compatibility. The original Node.js codebase stays untouched as reference until cutover.

## Key Documents

- **Decisions (ADRs):** [`DECISIONS.md`](./DECISIONS.md)
- **Canonical naming:** [`GLOSSARY.md`](./GLOSSARY.md)
- **Measured state (generated):** `PORT_MAP.md` (via `rust-anything map --write`)
- **Recorded cases:** `app-cases/`
- **Dependency research:** `research/<dep>.md`
- **Port rules:** `RULES.md` (managed via `rust-anything rules`)
- **Session handoff:** `HANDOFF.md` (updated at checkpoints)

---

## ADR Index

All ADRs live in [`DECISIONS.md`](./DECISIONS.md).

| ADR | Title | Covers | Status |
|---|---|---|---|
| [ADR-001](./DECISIONS.md#adr-001-whole-app-shape-rust-stack-and-port-workflow) | Whole-App Shape, Rust Stack, and Port Workflow | `D1`, `D2`–`D13` | accepted (2026-12-02) |
| [ADR-002](./DECISIONS.md#adr-002-route-scope-and-dead-code-handling) | Route Scope and Dead Code Handling | 23 reachable routes + `/images`, dead code | accepted (2026-12-02) |
| [ADR-003](./DECISIONS.md#adr-003-case-insensitive-routing-and-express-contract-freeze) | Case-Insensitive Routing and Express Contract Freeze | Axum casing + Express wire contract | accepted (2026-12-02) |
| [ADR-004](./DECISIONS.md#adr-004-behavioral-equivalence-first-security-and-logic-hardening-post-lift) | Behavioral Equivalence First, Security and Logic Hardening Post-Lift | Replay parity vs deferred fixes | accepted (2026-12-02) |
| [ADR-005](./DECISIONS.md#adr-005-drop-in-mongodb-auth-upload-and-environment-compatibility) | Drop-In MongoDB, Auth, Upload, and Environment Compatibility | Collections, plugins, JWT/bcrypt, Docker test DB | accepted (2026-12-02) |
| [ADR-006](./DECISIONS.md#adr-006-authentik-oidc-sso-and-minimal-csrf-state-handling) | Authentik OIDC SSO and Minimal CSRF State Handling | `/auth/*`, `reqwest`, in-memory CSRF cookie | accepted (2026-12-02) |
| [ADR-007](./DECISIONS.md#adr-007-equivalence-bar-and-dynamic-noise-normalization) | Equivalence Bar and Dynamic Noise Normalization | Status/header/JSON bar, noise policy | accepted (2026-12-02) |
| [ADR-008](./DECISIONS.md#adr-008-target-platforms-toolchain-and-deployment-packaging) | Target Platforms, Toolchain, and Deployment Packaging | Windows MSVC dev + Linux `Dockerfile.rust` | accepted (2026-12-02) |
| [ADR-009](./DECISIONS.md#adr-009-checkpoints-reference-preservation-and-cutover) | Checkpoints, Reference Preservation, and Cutover | 2 checkpoints + `rust/cutover.sh` | accepted (2026-12-02) |
| [ADR-010](./DECISIONS.md#adr-010-waive-3-obligations) | Waive 3 obligations | Dead/unreachable code (`mongoose.js`, shadowed `GET /:slug`) | accepted (2026-12-02) |
| [ADR-011](./DECISIONS.md#adr-011-waive-2-obligations) | Waive 2 obligations | `errorHandle.js`, `ERROR_STATUS` (unit-tested in `rust/app`) | accepted (2026-12-02) |
| [ADR-012](./DECISIONS.md#adr-012-waive-5-obligations) | Waive 5 obligations | Unconfigured OIDC env vars in single-env replay | accepted (2026-12-02) |
| [ADR-013](./DECISIONS.md#adr-013-waive-3-obligations) | Waive 3 obligations | Non-default `BACKEND_URL`, `HOST_NAME`, `NODE_ENV` | accepted (2026-12-02) |
| [ADR-014](./DECISIONS.md#adr-014-waive-1-obligation) | Waive 1 obligation | Fatal `process.exit(1)` on unreachable MongoDB at boot | accepted (2026-12-02) |
| [ADR-015](./DECISIONS.md#adr-015-attest-6-families-export-command-flag-route-env-error-path) | Attest 6 families (`export`, `command`, `flag`, `route`, `env`, `error-path`) | Complete manual audit of all 28 JS files under `src/` | accepted (2026-12-02) |

---

## Dependency Research Prerequisites (`D2`–`D10`)

Every `unknown` dependency from `analyze.json` gets a primary-source note under `rust/research/<dep>.md` before porting units that depend on it:

| Decision | Dependency | Research File | Blocking Units |
|---|---|---|---|
| `D2` | `passport` | `research/passport.md` | `src/config/`, `src/routes/`, `src/server.js` |
| `D3` | `cookie-parser` | `research/cookie-parser.md` | `src/server.js` |
| `D4` | `express-session` | `research/express-session.md` | `src/server.js` |
| `D5` | `method-override` | `research/method-override.md` | `src/server.js` |
| `D6` | `mongoose-delete` | `research/mongoose-delete.md` | `src/app/models/` |
| `D7` | `mongoose-sequence` | `research/mongoose-sequence.md` | `src/app/models/` |
| `D8` | `mongoose-slug-generator` | `research/mongoose-slug-generator.md` | `src/app/models/` |
| `D9` | `morgan` | `research/morgan.md` | `src/server.js` |
| `D10` | `passport-openidconnect` | `research/passport-openidconnect.md` | `src/config/` |

---

## Units by Wave (`analyze.json`)

Claim one unit before starting (`claimed by <session> <date>`), port with `--end-state scaffold`, wire into `rust/app`, verify `gate` and 100% `app replay`, then mark `done` with results.

### Wave 0 (Leaves — no internal dependencies)

| Unit ID | Files | LOC | Readiness / Analyzer | External Deps & High Risks | Status |
|---|---|---:|---|---|---|
| `src/util/` *(start_here)* | `format.js`, `mongoose.js`, `validate.js` | 44 | 84 (`ready`, 4/4 bridgeable) | None; high risks: `regex-syntax` (4), `intl` (1) | `done` (`rust/util-rs`, `--end-state scaffold`; diff 230/230 exact, gate 19/19 pass, 100% coverage, wired into `rust/app` via `app wire --route "*"`, verified 2026-12-03) |
| `src/constant/` | `error.js` | 8 | 98 (`ready`) | None | `done` (`rust/app/src/units/util/error.rs`; 53/53 unit tests, 57/57 `app replay` @ 0.0% fallback, 2026-12-03) |
| `src/config/db/` | `index.js` | 12 | 92 (`caution`) | `mongoose` (`partial` -> `mongodb`) | `done` (`rust/app/src/units/util/db.rs`; fail-fast ping + indexes, 57/57 `app replay` @ 0.0% fallback, 2026-12-03) |
| `src/app/models/` | `Blog.js`, `Post.js`, `User.js` | 124 | 82 (`ready`) | `mongoose`, `mongoose-delete`, `mongoose-sequence`, `mongoose-slug-generator` | `done` (`rust/app/src/units/util/models/*`; counters, `speakingurl@7.0.0`, `mongoose-delete`, BSON field-order parity, 57/57 `app replay` @ 0.0% fallback, 2026-12-03) |

> **Checkpoint 1 (ADR-009):** Passed and approved (2026-12-03).

### Wave 1 (Depends on Wave 0)

| Unit ID | Files | LOC | Readiness / Analyzer | Internal / External Deps & High Risks | Status |
|---|---|---:|---|---|---|
| `src/app/middleware/` | `errorHandle.js`, `validateTokenHandler.js` | 61 | 93 (`ready`) | Internal: `src/constant/`; External: `jsonwebtoken` | `done` (`rust/app/src/units/util/middleware/auth.rs`, `error.rs`; HS256 JWT leeway=0, bcrypt cost 10, Express JSON/404, 57/57 `app replay` @ 0.0% fallback, 2026-12-03) |
| `src/config/` | `passport.js` | 86 | 67 (`caution`) | Internal: `src/app/models/`; External: `bcrypt`, `jsonwebtoken`, `passport`, `passport-openidconnect`; high risk: `string-offsets` (2) | `done` (`rust/app/src/units/util/config.rs`, `handlers/users_auth.rs`; Authentik OIDC `client_secret_post`, signed CSRF cookie, 53/53 unit tests, 57/57 `app replay` @ 0.0% fallback, 2026-12-03) |
| `src/app/controllers/` | `AboutController.js`, `BlogController.js`, `CategoryController.js`, `MeController.js`, `PostsController.js`, `UploadController.js`, `UserController.js` | 354 | 68 (`ready`) | Internal: `src/app/models/`, `src/util/`; External: `bcrypt`, `jsonwebtoken`; high risk: `string-offsets` (1) | `done` (`rust/app/src/units/util/handlers/{users_auth,posts_categories,blogs_me,system_upload}.rs`; 53/53 unit tests, 57/57 `app replay` @ 0.0% fallback, 2026-12-03) |

### Wave 2 (Depends on Wave 1)

| Unit ID | Files | LOC | Readiness / Analyzer | Internal / External Deps | Status |
|---|---|---:|---|---|---|
| `src/routes/` | `about.js`, `auth.js`, `blogs.js`, `category.js`, `index.js`, `me.js`, `posts.js`, `upload.js`, `users.js` | 127 | 86 (`ready`) | Internal: `src/app/controllers/`, `src/app/middleware/`; External: `express`, `multer`, `passport` | `done` (`rust/app/src/units/util.rs`, `handlers/*`, `middleware/routing.rs`; 23 reachable routes + `/images/*`, 57/57 `app replay` @ 0.0% fallback, 2026-12-03) |

### Wave 3 (Depends on Waves 0–2)

| Unit ID | Files | LOC | Readiness / Analyzer | Internal / External Deps | Status |
|---|---|---:|---|---|---|
| `src/server.js` | `server.js` | 60 | 73 (`ready`) | Internal: `src/app/middleware/`, `src/config/db/`, `src/config/`, `src/routes/`; External: `cookie-parser`, `cors`, `dotenv`, `express`, `express-session`, `method-override`, `morgan`, `passport` | `done` (`rust/app/src/units/util.rs`, `state.rs`, `middleware/routing.rs`; pre-routing case-insensitive URI, unconditional Express CORS, morgan logging, 57/57 `app replay` @ 0.0% fallback, 2026-12-03) |

> **Checkpoint 2 (ADR-009) & Lift:** Approved and lifted (2026-12-03). `rust-anything obligations --check` = **0 blockers** (`48` bound in `obligations-bindings.toml`, `14` waived via `ADR-010`..`ADR-014`, `6` attested via `ADR-015`). `rust-anything app lift` passed with `src/` hidden (`57/57` replay, `0` fallback; stripped `original.rs`, `napi` bindings, kill switches, and proxy `reqwest 0.12`). Standalone LTO release binary (`rust/app/target/release/server.exe`, 15,406,592 bytes) verified after Stage F parity polish: **`61/61` `rust/app` + `6/6` `util-rs` unit tests**, **`57/57` `app replay` pass**, and **No drift (`57/57` original vs `57/57` release)** in `app drift`. Original `src/` remains untouched as reference until cutover (`rust/cutover.sh`).

---

## Open Questions

None. All 9 design-tree questions (`Q1`–`Q9`) were resolved and accepted on 2026-12-02 (see [`DECISIONS.md`](./DECISIONS.md)).

---

## Out of Scope

- **Frontend contract drift fixes (`cnc-blog-frontend`):** Adding `POST /api/users/log-out`, `POST /api/users/refresh-token`, cookie-based auth (`refreshToken`, `isLoggedIn`), `userRole` in login responses, `post.id` alias, aligning SSO callback to `/login`, or fixing `cnc-blog-frontend/src/lib/axios.ts` (`process.env.baseApi` / commented `Authorization` header). Deferred past `app lift` (ADR-003).
- **Post-lift security and logic hardening:** Fixing swapped `errorHandle.js` titles and stack trace leaks, enforcing `confirmPassword === password`, adding unique index on `User.username`, escaping `$regex` and removing the debug `Post.find()` in `CategoryController`, adding Multer upload size/MIME/filename sanitization, enforcing ownership and field whitelisting on `PUT`/`PATCH`/`DELETE /api/Blogs/:id*`, setting `isSSOUser: true` on SSO users, and fixing `require` -> `required` schema typos. Deferred to a separate user-approved pass after `app lift` (ADR-004).
- **Dead / empty artifacts:** Re-implementing permanently shadowed `GET /api/Blogs/:slug` (`BlogController.detail`), Handlebars helpers (`src/util/mongoose.js`), unused `cookie-parser`/`method-override` middleware, or `cnc-blog-mobile` (empty repo) (ADR-002).
