#!/usr/bin/env bash
# ==============================================================================
# CNC Blog Backend — Interactive Cutover Script (Node.js -> Pure Rust)
# Reference: rust/DECISIONS.md (ADR-005, ADR-008, ADR-009)
#
# Walks an operator through cutover one step at a time, verifies live health
# and API endpoints, and provides an instant rollback path at every step.
# The original Node.js backend (src/, package.json, Dockerfile) stays untouched.
# ==============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
DOCKERFILE_RUST="${REPO_DIR}/Dockerfile.rust"
ENV_FILE="${REPO_DIR}/.env"
STAGING_CONTAINER="cnc-blog-backend-rust-staging"
IMAGE_TAG="cnc-blog-backend-rust:latest"
STAGING_PORT="${STAGING_PORT:-3002}"
NODE_PORT="${NODE_PORT:-3001}"
STAGING_PID=""

# ---------- Helpers ----------

banner() {
    echo ""
    echo "=============================================================================="
    echo "  $1"
    echo "=============================================================================="
}

info() { echo "[info]  $*"; }
ok()   { echo "[ok]    $*"; }
warn() { echo "[warn]  $*"; }
err()  { echo "[error] $*" >&2; }

wait_for_enter() {
    local prompt="${1:-Press Enter to continue (or Ctrl+C to abort)...}"
    echo ""
    read -r -p "${prompt}" _
}

ask_yes_no() {
    local prompt="$1"
    local default="${2:-n}"
    local reply
    read -r -p "${prompt} " reply
    reply="${reply:-$default}"
    case "${reply}" in
        [Yy]|[Yy][Ee][Ss]) return 0 ;;
        *) return 1 ;;
    esac
}

cleanup_staging() {
    if [[ -n "${STAGING_PID}" ]] && kill -0 "${STAGING_PID}" 2>/dev/null; then
        info "Stopping local staging Rust process (PID ${STAGING_PID})..."
        kill "${STAGING_PID}" 2>/dev/null || true
        wait "${STAGING_PID}" 2>/dev/null || true
        STAGING_PID=""
    fi
}
trap cleanup_staging EXIT

find_rust_binary() {
    if [[ -x "${REPO_DIR}/rust/app/target/release/server" ]]; then
        echo "${REPO_DIR}/rust/app/target/release/server"
    elif [[ -f "${REPO_DIR}/rust/app/target/release/server.exe" ]]; then
        echo "${REPO_DIR}/rust/app/target/release/server.exe"
    else
        echo ""
    fi
}

check_env_key_present() {
    local key="$1"
    if [[ -f "${ENV_FILE}" ]] && grep -Eq "^[[:space:]]*${key}=.+" "${ENV_FILE}"; then
        return 0
    fi
    return 1
}

verify_endpoint() {
    local method="$1"
    local url="$2"
    local expected_status="$3"
    local label="$4"
    local status
    status="$(curl -sS -o /tmp/cnc_cutover_body.out -w '%{http_code}' -X "${method}" "${url}" || echo "000")"
    if [[ "${status}" == "${expected_status}" ]]; then
        ok "${label}: ${method} ${url} -> HTTP ${status}"
        return 0
    else
        err "${label}: ${method} ${url} -> expected HTTP ${expected_status}, got HTTP ${status}"
        if [[ -s /tmp/cnc_cutover_body.out ]]; then
            echo "        Body preview: $(head -c 200 /tmp/cnc_cutover_body.out)"
        fi
        return 1
    fi
}

run_smoke_suite() {
    local base_url="$1"
    local failures=0
    base_url="${base_url%/}"

    info "Running smoke checks against ${base_url}..."
    verify_endpoint GET     "${base_url}/health"                         200 "Health check" || failures=$((failures + 1))
    verify_endpoint GET     "${base_url}/api/About"                      200 "About (PascalCase)" || failures=$((failures + 1))
    verify_endpoint GET     "${base_url}/api/posts?pageNumber=1&pageSize=3" 200 "Posts list (lowercase frontend path)" || failures=$((failures + 1))
    verify_endpoint OPTIONS "${base_url}/api/Posts"                      204 "CORS preflight" || failures=$((failures + 1))
    verify_endpoint GET     "${base_url}/api/Users/Profile"              401 "Protected Profile without JWT" || failures=$((failures + 1))
    rm -f /tmp/cnc_cutover_body.out

    if [[ "${failures}" -gt 0 ]]; then
        err "${failures} smoke check(s) failed against ${base_url}."
        return 1
    fi
    ok "All 5 smoke checks passed against ${base_url}."
    return 0
}

# ==============================================================================
# STEP 1: Pre-Flight Verification
# ==============================================================================
banner "Step 1 of 5: Pre-Flight Checks"

info "Repository root: ${REPO_DIR}"
for cmd in curl; do
    if ! command -v "${cmd}" >/dev/null 2>&1; then
        err "Required command '${cmd}' not found on PATH."
        exit 1
    fi
    ok "Found '${cmd}'"
done

if [[ ! -f "${DOCKERFILE_RUST}" ]]; then
    err "Missing ${DOCKERFILE_RUST}."
    exit 1
fi
ok "Found Dockerfile.rust"

if [[ -f "${ENV_FILE}" ]]; then
    ok "Found .env (secret values are NOT printed)"
    REQUIRED_KEYS=(DATABASE_URL ACCESS_TOKEN_SECRET SESSION_SECRET CORS_ORIGIN APP_URL)
    for k in "${REQUIRED_KEYS[@]}"; do
        if check_env_key_present "${k}"; then
            ok "  .env key set: ${k}"
        else
            warn "  .env key missing or empty: ${k} (ensure it is set in Coolify/runtime env)"
        fi
    done
    OPTIONAL_KEYS=(PORT HOST_NAME BACKEND_URL AUTHENTIK_ISSUER AUTHENTIK_CLIENT_ID AUTHENTIK_CLIENT_SECRET AUTHENTIK_CALLBACK_URL)
    for k in "${OPTIONAL_KEYS[@]}"; do
        if check_env_key_present "${k}"; then
            info "  optional .env key set: ${k}"
        else
            info "  optional .env key unset: ${k}"
        fi
    done
else
    warn "No local .env file at ${ENV_FILE} (OK if deploying via Coolify env vars)."
fi

if command -v rust-anything >/dev/null 2>&1; then
    info "Checking rust-anything obligations status..."
    if rust-anything obligations "${REPO_DIR}" --check; then
        ok "obligations --check passed with 0 blockers."
    else
        warn "obligations --check reported blockers. Do NOT switch production traffic until resolved!"
        if ! ask_yes_no "Continue cutover walkthrough anyway? [y/N]" "n"; then
            exit 1
        fi
    fi
else
    info "'rust-anything' not found on PATH (skipping local obligations check)."
fi

RUST_BIN="$(find_rust_binary)"
if [[ -n "${RUST_BIN}" ]]; then
    ok "Found release binary: ${RUST_BIN}"
else
    warn "No release binary found at rust/app/target/release/server."
    if command -v cargo >/dev/null 2>&1 && ask_yes_no "Build native release binary now via cargo? [y/N]" "n"; then
        cargo build --release --manifest-path "${REPO_DIR}/rust/app/Cargo.toml" --bin server
        RUST_BIN="$(find_rust_binary)"
        ok "Built release binary: ${RUST_BIN}"
    fi
fi

echo ""
echo "Rollback at Step 1: Nothing has been started or changed. Original Node.js backend is untouched."
wait_for_enter "Press Enter to proceed to Step 2 (Optional Live Shadow Mode)..."

# ==============================================================================
# STEP 2: Optional Side-by-Side Shadow Mode (`rust-anything app shadow`)
# ==============================================================================
banner "Step 2 of 5: Optional Live Shadow Verification (Zero Production Risk)"

cat <<EOF
Before routing live user traffic to Rust, you can run 'rust-anything app shadow'
in front of the running Node.js server (127.0.0.1:${NODE_PORT}):
  - Every request is answered by Node.js (zero user impact).
  - The same request is replayed to the Rust binary and any mismatches are
    logged to rust/app-cases/shadow/mismatches.jsonl.

Command:
  rust-anything app shadow "${REPO_DIR}" \\
    --build "${RUST_BIN:-rust/app/target/release/server}" \\
    --upstream "127.0.0.1:${NODE_PORT}" \\
    --listen "${STAGING_PORT}" \\
    --keep

Rollback at Step 2: Press Ctrl+C to stop shadow mode. Node.js remains the sole responder.
EOF

if command -v rust-anything >/dev/null 2>&1 && [[ -n "${RUST_BIN}" ]]; then
    if ask_yes_no "Launch interactive shadow mode now? (Ctrl+C when done observing) [y/N]" "n"; then
        rust-anything app shadow "${REPO_DIR}" \
            --build "${RUST_BIN}" \
            --upstream "127.0.0.1:${NODE_PORT}" \
            --listen "${STAGING_PORT}" \
            --keep || true
        if [[ -f "${REPO_DIR}/rust/app-cases/shadow/mismatches.jsonl" ]]; then
            warn "Shadow mismatches were logged to rust/app-cases/shadow/mismatches.jsonl — inspect before cutover!"
        else
            ok "No shadow mismatches recorded."
        fi
    else
        info "Skipping shadow mode."
    fi
else
    info "Shadow mode skipped (requires both 'rust-anything' on PATH and a compiled release binary)."
fi

wait_for_enter "Press Enter to proceed to Step 3 (Staging Verification on port ${STAGING_PORT})..."

# ==============================================================================
# STEP 3: Start Rust Backend Side-by-Side on Staging Port & Verify
# ==============================================================================
banner "Step 3 of 5: Start Rust Backend on Staging Port (${STAGING_PORT}) & Smoke Test"

cat <<EOF
Start the Rust server beside Node.js on port ${STAGING_PORT} to verify PostgreSQL
(DATABASE_URL) connectivity, JWT/auth enforcement, case-insensitive routing, CORS
preflight, and /health before changing production traffic.

Choose how to run the staging instance:
  [1] Build & run Docker container from Dockerfile.rust (recommended — tests exact Linux image)
  [2] Run native release binary locally on port ${STAGING_PORT}
  [3] Skip local staging startup (test an already-running staging URL)
EOF

read -r -p "Select option [1/2/3] (default 3): " STAGE_CHOICE
STAGE_CHOICE="${STAGE_CHOICE:-3}"

case "${STAGE_CHOICE}" in
    1)
        if ! command -v docker >/dev/null 2>&1; then
            err "docker is not available on PATH."
            exit 1
        fi
        info "Building ${IMAGE_TAG} from ${DOCKERFILE_RUST}..."
        docker build -f "${DOCKERFILE_RUST}" -t "${IMAGE_TAG}" "${REPO_DIR}"
        docker rm -f "${STAGING_CONTAINER}" >/dev/null 2>&1 || true

        DOCKER_ENV_ARGS=()
        if [[ -f "${ENV_FILE}" ]]; then
            DOCKER_ENV_ARGS+=(--env-file "${ENV_FILE}")
        fi
        mkdir -p "${REPO_DIR}/src/images"

        info "Starting container ${STAGING_CONTAINER} on 127.0.0.1:${STAGING_PORT} -> 3001..."
        docker run -d \
            --name "${STAGING_CONTAINER}" \
            -p "127.0.0.1:${STAGING_PORT}:3001" \
            -e PORT=3001 \
            -e HOST_NAME=0.0.0.0 \
            -v "${REPO_DIR}/src/images:/app/src/images" \
            "${DOCKER_ENV_ARGS[@]+"${DOCKER_ENV_ARGS[@]}"}" \
            "${IMAGE_TAG}" >/dev/null

        info "Waiting for container healthcheck..."
        for _ in $(seq 1 20); do
            if curl -fsS "http://127.0.0.1:${STAGING_PORT}/health" >/dev/null 2>&1; then
                break
            fi
            sleep 1
        done
        run_smoke_suite "http://127.0.0.1:${STAGING_PORT}"
        echo ""
        echo "Rollback / stop staging container: docker rm -f ${STAGING_CONTAINER}"
        if ask_yes_no "Stop and remove staging container ${STAGING_CONTAINER} now? [Y/n]" "y"; then
            docker rm -f "${STAGING_CONTAINER}" >/dev/null 2>&1 || true
            ok "Removed ${STAGING_CONTAINER}."
        fi
        ;;
    2)
        if [[ -z "${RUST_BIN}" ]]; then
            err "No native release binary found at rust/app/target/release/server."
            exit 1
        fi
        info "Starting ${RUST_BIN} on 127.0.0.1:${STAGING_PORT} (working dir: ${REPO_DIR})..."
        (
            cd "${REPO_DIR}"
            PORT="${STAGING_PORT}" HOST_NAME="127.0.0.1" "${RUST_BIN}" &
            echo $! > /tmp/cnc_cutover_staging.pid
        )
        STAGING_PID="$(cat /tmp/cnc_cutover_staging.pid)"
        rm -f /tmp/cnc_cutover_staging.pid
        for _ in $(seq 1 15); do
            if curl -fsS "http://127.0.0.1:${STAGING_PORT}/health" >/dev/null 2>&1; then
                break
            fi
            sleep 1
        done
        run_smoke_suite "http://127.0.0.1:${STAGING_PORT}"
        cleanup_staging
        ok "Stopped local staging process."
        ;;
    *)
        read -r -p "Enter staging base URL to verify (or leave empty to skip): " CUSTOM_STAGE_URL
        if [[ -n "${CUSTOM_STAGE_URL}" ]]; then
            run_smoke_suite "${CUSTOM_STAGE_URL}"
        else
            info "Skipped staging smoke test."
        fi
        ;;
esac

echo ""
echo "Rollback at Step 3: Production Node.js container on port ${NODE_PORT} is still untouched."
wait_for_enter "Press Enter to proceed to Step 4 (Production Traffic Switchover)..."

# ==============================================================================
# STEP 4: Production Switchover (Coolify + Cloudflare Tunnel)
# ==============================================================================
banner "Step 4 of 5: Switch Production Traffic (Coolify / Cloudflare Tunnel)"

cat <<EOF
Perform the production deployment switchover in Coolify:

  1. Push the committed Rust port (including Dockerfile.rust) to your deployment branch.
  2. In Coolify -> 'cnc-blog-backend' -> Configuration -> General / Build:
       - Change Dockerfile Location from:  /Dockerfile
                                      to:  /Dockerfile.rust
       - Verify Port remains:              3001
       - Verify Persistent Volume remains: /app/src/images
       - Set DATABASE_URL to your PostgreSQL connection string (ensure the PostgreSQL
         instance is provisioned and migrated) and verify existing Environment Variables
         remain set (ACCESS_TOKEN_SECRET, SESSION_SECRET, BACKEND_URL, CORS_ORIGIN,
         APP_URL, AUTHENTIK_*).
  3. Click 'Redeploy' in Coolify and wait for the container HEALTHCHECK
     (GET http://127.0.0.1:3001/health) to turn healthy.
  4. If running side-by-side containers behind Cloudflare Tunnel instead of an
     in-place Coolify swap, update the Cloudflare Tunnel public hostname target
     (e.g. api.codeandcafe.com) to point at the Rust container.

ROLLBACK AT STEP 4:
  - In Coolify: change Dockerfile Location back to '/Dockerfile' (restoring the
    legacy Node.js database configuration if reverting) and click 'Redeploy'
    (or repoint Cloudflare Tunnel to the Node.js container).
  - Note: The Rust backend persists to PostgreSQL via DATABASE_URL (tables: users,
    posts, blogs, cvs, counters). Reconcile any post-cutover PostgreSQL writes if
    rolling back to legacy Node.js; bcrypt (\$2b\$10\$) hashes, 30-day HS256 JWTs,
    and /app/src/images remain compatible.
EOF

wait_for_enter "Complete the deployment/traffic switch, then press Enter to verify live production..."

DEFAULT_PROD_URL="http://127.0.0.1:${NODE_PORT}"
if [[ -f "${ENV_FILE}" ]]; then
    ENV_BACKEND_URL="$(grep -E '^[[:space:]]*BACKEND_URL=' "${ENV_FILE}" | head -n 1 | cut -d= -f2- | tr -d '\r' | xargs || true)"
    if [[ -n "${ENV_BACKEND_URL}" ]]; then
        DEFAULT_PROD_URL="${ENV_BACKEND_URL}"
    fi
fi

read -r -p "Production URL to verify [${DEFAULT_PROD_URL}]: " PROD_URL
PROD_URL="${PROD_URL:-$DEFAULT_PROD_URL}"

if run_smoke_suite "${PROD_URL}"; then
    ok "Production endpoint ${PROD_URL} passed all smoke checks!"
else
    err "Production verification FAILED for ${PROD_URL}!"
    echo ""
    echo "RECOMMENDED ACTION — ROLL BACK IMMEDIATELY:"
    echo "  1. In Coolify, set Dockerfile Location back to '/Dockerfile' (restoring legacy Node.js database config if reverting) and Redeploy"
    echo "     (or repoint Cloudflare Tunnel back to the Node.js container)."
    echo "  2. Inspect Rust container logs and PostgreSQL (DATABASE_URL) connectivity in Coolify before retrying cutover."
    exit 1
fi

wait_for_enter "Press Enter to review Step 5 (Post-Cutover Soak & Reference Retention)..."

# ==============================================================================
# STEP 5: Post-Cutover Soak & Reference Retention
# ==============================================================================
banner "Step 5 of 5: Post-Cutover Soak & Next Steps"

cat <<EOF
Cutover verification is complete! Recommended soak checks:

  1. Monitor Coolify container logs and HTTP error rates for 24–72 hours.
  2. Manually verify end-to-end flows from cnc-blog-frontend:
       - Browse posts list & Vietnamese post detail slug (/api/posts, /api/posts/:slug)
       - Local login & create post with Bearer JWT (/api/users/login, /api/posts)
       - Image upload & static serving (/api/upload/images -> /images/...)
       - Authentik SSO login flow (/auth/authentik -> /auth/authentik/callback)
  3. Keep original Node.js files (src/, package.json, Dockerfile) intact as
     reference until you explicitly decide to retire them (ADR-009).
  4. Future follow-up passes (explicitly deferred post-lift per ADR-003 / ADR-004):
       - Security & logic hardening pass (errorHandle cleanup, confirmPassword check,
         regex escaping, upload caps, Blog ownership checks, isSSOUser flag)
       - Frontend contract alignment (if updating cnc-blog-frontend auth/cookies)

Rollback remains available by switching Coolify back to '/Dockerfile' (reconciling any post-cutover PostgreSQL writes if rolling back to legacy Node.js).
EOF

ok "Cutover guide finished cleanly."
