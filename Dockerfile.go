# syntax=docker/dockerfile:1

# =============================================================================
# CNC Blog Backend — Pure Go Production Dockerfile (Non-Root, Env-Only Config)
# Built via GitHub Actions CI/CD -> GHCR -> Pulled by Coolify (Sop4Banh pattern)
# =============================================================================

# ---------- Stage 1: Go Static Binary Builder ----------
FROM golang:1.26-bookworm AS builder

WORKDIR /src/go/app

# Layer A: Cache Go module downloads independently of source edits
COPY go/app/go.mod go/app/go.sum ./
RUN go mod download

# Layer B: Compile Pure Go static server binary (CGO_ENABLED=0)
COPY go/app/cmd ./cmd
COPY go/app/internal ./internal

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /build/server ./cmd/server

# ---------- Stage 2: Minimal Non-Root Production Runtime ----------
FROM debian:bookworm-slim AS runtime

ARG CNC_RELEASE_TAG=local

LABEL org.opencontainers.image.title="cnc-blog-backend" \
      org.opencontainers.image.description="CNC Blog Pure Go Backend API (net/http + PostgreSQL)" \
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

COPY --from=builder --chown=root:root --chmod=0555 /build/server /usr/local/bin/server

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
