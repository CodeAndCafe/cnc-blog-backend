# CNC Blog Backend — Go Parity HTTP Recording Suite

Recorded with `go-anything v0.3.2` (`go-anything app record --http`) against a fresh build of `rust/app` (`server.exe` compiled with `--locked --target-dir <scratch>` because the pre-existing binaries in `rust/app/target/` predated the 2026-12-16 source edits).

## Contents

- `inputs.jsonl`: 196 curated ordered HTTP requests covering all 10 handler modules, CORS, routing normalization, static `/images`, gzip/zlib-deflate/br request decompression, `415` unsupported encoding, `application/x-www-form-urlencoded`, 404/method-not-allowed HTML fallbacks, and SSE auth/404 guards.
- `seed.sql` & `db-reset.mjs`: Deterministic schema + fixture reset script targeting **only** the isolated PostgreSQL database `cnc_blog_go_record` (refuses to run if `DATABASE_URL` does not contain `cnc_blog_go_record`) and recreating the temporary `IMAGES_DIR` fixtures.
- `http/*.toml` & `http/*.body`: 196 recorded ground-truth HTTP cases (181 zero-noise + 15 with `[..]` wildcards on newly minted UUID v4s only; 0 unstable, 0 timed out).
- `replay-go.ps1` & `probe-sse-compress.mjs`: Automated Windows PowerShell 5.1 runner that builds `go/app/bin/server.exe` (`CGO_ENABLED=0`), resets `cnc_blog_go_record`, replays all 196 recorded HTTP cases via `go-anything app replay --http --build`, and runs the 9-check live SSE + compression probe.
- `go-anything.json` & `replay-report.md`: Harness configuration and latest replay report.

## Replaying Against the Go Server (Windows PowerShell 5.1)

Ensure `cnc_blog_go_record` exists on `cnc-blog-postgres` (`127.0.0.1:54329`, user `cnc_blog`), then run:

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File "d:\NFCNCProjects\cnc-blog\cnc-blog-backend\go\app-cases\replay-go.ps1"
# Optional flags: -SkipBuild, -SkipProbe, -CaseName 001-health-get
```

Or invoke `go-anything app replay` manually:

```powershell
$env:NODE_ENV="development"
$env:HOST_NAME="127.0.0.1"
$env:DATABASE_URL="postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_go_record"
$env:ACCESS_TOKEN_SECRET="cnc-blog-go-parity-test-secret-2026"
$env:SESSION_SECRET="cnc-blog-go-parity-session-secret-2026"
$env:CORS_ORIGIN="http://localhost:3000,http://localhost:3001"
$env:APP_URL="http://localhost:3000"
$env:IMAGES_DIR="$env:TEMP\cnc-blog-go-record-images"
$env:BACKEND_URL=""
$env:RAUTHY_ISSUER=""; $env:RAUTHY_CLIENT_ID=""; $env:RAUTHY_CLIENT_SECRET=""; $env:RAUTHY_CALLBACK_URL=""
$env:LIVEKIT_URL=""; $env:LIVEKIT_API_KEY=""; $env:LIVEKIT_API_SECRET=""
$env:S3_ENDPOINT=""; $env:S3_PUBLIC_URL=""; $env:S3_BUCKET=""; $env:S3_CHAT_BUCKET=""
$env:S3_REGION=""; $env:S3_ACCESS_KEY_ID=""; $env:S3_SECRET_ACCESS_KEY=""

go-anything app replay "d:\NFCNCProjects\cnc-blog\cnc-blog-backend" --http --build "d:/NFCNCProjects/cnc-blog/cnc-blog-backend/go/app/bin/server.exe"
```

Pass the binary directly to `--build` using **forward slashes** (because `go-anything` parses `--build` with POSIX shell splitting where `\` is an escape, and on Windows it kills only the direct child PID — do **not** wrap in `cmd /c` or `powershell`).

## Limitations & Separately Verified Behaviors

- **Live SSE `200` streams** stay open indefinitely, so `inputs.jsonl` records their `401`/`404` guards (`193`–`196`). All 4 live `200` SSE endpoints (`/api/posts/{slug}/comments/stream`, `/api/notifications/stream`, `/api/chat/stream`, `/api/chat/events`) were verified directly against Rust `server.exe` for `text/event-stream`, `Cache-Control`, `X-Accel-Buffering: no`, `Vary: Origin`, absent `ETag`, initial `event: connected` frame, and passive `?presence=background` keeping `isOnline: false`.
- **Response compression bytes** (`Accept-Encoding: gzip, br`) are verified separately rather than inside `http/*.body` because Go `compress/gzip` and `andybalholm/brotli` emit different compressed byte streams than Rust `miniz_oxide`/`brotli` for the same JSON payload.
- **External integrations (Rauthy OIDC, LiveKit, SeaweedFS S3)** are intentionally unconfigured in this recording (`503` / local-disk fallback paths covered); configured Rauthy/LiveKit/S3 flows require unit/integration tests with mock servers.
- **Malformed HTTP/1.1 request targets** containing raw `<`/`>` (e.g. `/api/nope/<tag>`) are rejected with `400` at the transport parser layer (`hyper` returns empty body; Go `net/http` returns `400 Bad Request`), so case `020-route-404-html-escape` uses `/api/nope/a&b` to exercise `express_not_found_html`'s `&amp;` escaping.
- **Cleanup**: When the migration finishes, drop the temporary DB with `docker exec cnc-blog-postgres psql -U cnc_blog -d postgres -c "DROP DATABASE cnc_blog_go_record;"`.
