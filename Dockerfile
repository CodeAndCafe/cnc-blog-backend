# syntax=docker/dockerfile:1

# =============================================================================
# CNC Blog Backend — Pure Rust Production Dockerfile (Non-Root, Env-Only Config)
# Built via GitHub Actions CI/CD -> GHCR -> Pulled by Coolify (Sop4Banh pattern)
# =============================================================================

# ---------- Stage 1: Rust Release Builder ----------
FROM rust:1.100.1-bookworm AS builder

WORKDIR /build

ARG CARGO_BUILD_JOBS=2
ARG CARGO_RELEASE_LTO=false
ARG CARGO_RELEASE_CGU=16
ENV CARGO_PROFILE_RELEASE_LTO="${CARGO_RELEASE_LTO}" \
    CARGO_PROFILE_RELEASE_CODEGEN_UNITS="${CARGO_RELEASE_CGU}" \
    CARGO_PROFILE_RELEASE_DEBUG=0 \
    CARGO_NET_GIT_FETCH_WITH_CLI=true \
    RUSTFLAGS="-C link-arg=-Wl,--no-keep-memory"

# Layer A: Pre-compile third-party crates into a cacheable BuildKit layer
COPY rust/util-rs/Cargo.toml rust/util-rs/Cargo.lock ./rust/util-rs/
COPY rust/app/Cargo.toml rust/app/Cargo.lock ./rust/app/

RUN set -eu \
    && mkdir -p rust/util-rs/src rust/app/src \
    && printf '%s\n' '#![allow(unused)]' > rust/util-rs/src/lib.rs \
    && printf '%s\n' 'fn main() {}' > rust/app/src/main.rs \
    && cargo build --release --locked --manifest-path rust/app/Cargo.toml --bin server --jobs "${CARGO_BUILD_JOBS}" \
    && cargo clean --release --manifest-path rust/app/Cargo.toml -p util-rs -p server \
    && rm -rf rust/util-rs/src rust/app/src rust/app/target/release/server*

# Layer B: Compile actual Pure Rust sources
COPY rust/util-rs/src ./rust/util-rs/src
COPY rust/app/src ./rust/app/src

RUN cargo build --release --locked --manifest-path rust/app/Cargo.toml --bin server --jobs "${CARGO_BUILD_JOBS}" \
    && strip /build/rust/app/target/release/server

# ---------- Stage 2: Minimal Non-Root Production Runtime ----------
FROM debian:bookworm-slim AS runtime

ARG CNC_RELEASE_TAG=local

LABEL org.opencontainers.image.title="cnc-blog-backend" \
      org.opencontainers.image.description="CNC Blog Pure Rust Backend API (Axum + PostgreSQL)" \
      org.opencontainers.image.source="https://github.com/CodeAndCafe/cnc-blog-backend" \
      org.opencontainers.image.version="${CNC_RELEASE_TAG}"

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata curl \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 --system cncblog \
    && useradd --uid 10001 --gid 10001 --system --home-dir /app --no-create-home --shell /usr/sbin/nologin cncblog \
    && mkdir -p /app/data/images /app/src/images \
    && chown -R cncblog:cncblog /app \
    && chmod 0755 /app /app/data /app/data/images /app/src /app/src/images

COPY --from=builder --chown=root:root --chmod=0555 /build/rust/app/target/release/server /usr/local/bin/server

# Only non-secret runtime mechanics; all app/DB/CORS/URL/secret config MUST come from container env vars.
ENV TZ=UTC \
    NODE_ENV=production \
    CNC_RELEASE_TAG="${CNC_RELEASE_TAG}"

WORKDIR /app
USER cncblog

EXPOSE 3001

HEALTHCHECK --interval=10s --timeout=5s --start-period=10s --retries=6 \
    CMD sh -c 'curl -fsS "http://127.0.0.1:${PORT:?PORT must be set}/health" >/dev/null || exit 1'

ENTRYPOINT ["/usr/local/bin/server"]
