# check=skip=SecretsUsedInArgOrEnv  (SECRET_DIR is a directory path, not a secret value)
# SPDX-License-Identifier: GPL-3.0-only
#
# All-in-one local image: bilirec backend + flvrepair sidecar + the React
# frontend served by nginx on the same origin (nginx proxies API calls to the
# backend on 127.0.0.1:8080).
#
#   docker build -f deploy/combined.Dockerfile -t local .
#   ./build.sh                 # same as above
#
# Tagged `local` by build.sh; for separate images see deploy/Dockerfile
# (local-backend) and deploy/web.Dockerfile (local-frontend).

# Download sources: the release Action injects BASE_REGISTRY / APT_PROXY /
# NPM_REGISTRY / PIP_INDEX_URL / GOPROXY / CARGO_MIRROR_REGISTRY as build args
# (see action-template's docker-build-push README); unset = upstream defaults.
# No internal address is hard-coded here.
ARG BASE_REGISTRY=docker.io
ARG GO_IMAGE=${BASE_REGISTRY}/library/golang:1.27-bookworm
ARG RUST_IMAGE=${BASE_REGISTRY}/library/rust:1-slim-bookworm
ARG NODE_IMAGE=${BASE_REGISTRY}/library/node:24-slim
ARG RUNTIME_IMAGE=${BASE_REGISTRY}/library/python:3.13-slim
ARG FFMPEG_IMAGE=${BASE_REGISTRY}/mwader/static-ffmpeg:7.1

# ---------------------------------------------------------------------------
# 1. Frontend static build
# ---------------------------------------------------------------------------
FROM ${NODE_IMAGE} AS web-build

ARG PNPM_VERSION=11.1.2
# NPM_REGISTRY is injected by CI (the internal npm registry); unset = npmjs.org.
ARG NPM_REGISTRY=
ENV PNPM_HOME=/usr/local/pnpm
ENV PATH=$PNPM_HOME:$PATH

WORKDIR /web
RUN if [ -n "${NPM_REGISTRY}" ]; then \
        npm config set registry "${NPM_REGISTRY}"; \
    fi \
    && npm install -g pnpm@${PNPM_VERSION}

COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile

COPY web/ ./
RUN pnpm build

# ---------------------------------------------------------------------------
# 2. Go backend + generated swagger docs
# ---------------------------------------------------------------------------
FROM ${GO_IMAGE} AS go-build

# GOPROXY is injected by CI (GOPROXY=...); the default is the public China mirror.
ARG GOPROXY=https://goproxy.cn,direct
ARG SWAG_VERSION=v1.16.6
# Version embedded in pkg/updatecheck (CI passes VERSION; local builds default dev).
ARG VERSION=dev

ENV GOPROXY=${GOPROXY} \
    GOSUMDB=off \
    CGO_ENABLED=0

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . ./

RUN go install github.com/swaggo/swag/cmd/swag@${SWAG_VERSION}

RUN mkdir -p docs \
    && printf 'package docs\n' > docs/docs.go \
    && : > docs/swagger.json \
    && "$(go env GOPATH)/bin/swag" init -g internal/modules/rest/rest.go -o docs \
    && test -s docs/swagger.json

RUN go build -trimpath \
    -ldflags="-s -w -X 'github.com/bilirec/bilirec/pkg/updatecheck.currentVersionInjected=${VERSION}'" \
    -o /out/bilirec ./cmd/backend

# ---------------------------------------------------------------------------
# 3. Rust FLV repair sidecar
# ---------------------------------------------------------------------------
FROM ${RUST_IMAGE} AS rust-build

# Optional Cargo/rustup mirrors (CI: DOCKER_BUILD_ARGS); unset = crates.io / rustup defaults.
ARG RUSTUP_DIST_SERVER
ARG RUSTUP_UPDATE_ROOT
ARG CARGO_MIRROR_REGISTRY

ENV CARGO_TERM_COLOR=never

WORKDIR /src
COPY rust/ ./rust/
RUN if [ -n "${CARGO_MIRROR_REGISTRY:-}" ]; then \
        printf '[source.crates-io]\nreplace-with = "mirror"\n[source.mirror]\nregistry = "%s"\n' "${CARGO_MIRROR_REGISTRY}" \
            > "${CARGO_HOME:-/usr/local/cargo}/config.toml"; \
    fi \
    && cargo build --locked --manifest-path rust/Cargo.toml --workspace --release \
    && install -D -m 0755 rust/target/release/flvrepair /out/flvrepair

# ---------------------------------------------------------------------------
# 4. Static ffmpeg binaries
# ---------------------------------------------------------------------------
FROM ${FFMPEG_IMAGE} AS ffmpeg-static

# ---------------------------------------------------------------------------
# 5. Runtime: nginx (frontend) + bilirec + ffmpeg/streamlink
# ---------------------------------------------------------------------------
FROM ${RUNTIME_IMAGE} AS runtime

# APT_PROXY / PIP_INDEX_URL are injected by CI; unset = distro / PyPI defaults.
ARG APT_PROXY=
ARG PIP_INDEX_URL=
ARG STREAMLINK_VERSION=8.6.2
ARG WITH_EXTRA=0

ENV DEBIAN_FRONTEND=noninteractive

RUN if [ -n "${APT_PROXY}" ]; then \
        for f in /etc/apt/sources.list /etc/apt/sources.list.d/*.sources /etc/apt/sources.list.d/*.list; do \
            [ -f "$f" ] || continue; \
            sed -i -E "s|^(URIs:[[:space:]]*)https?://[^/]+|\1${APT_PROXY}|g; s|^(deb[[:space:]]+)https?://[^/]+|\1${APT_PROXY}|g" "$f"; \
        done; \
    fi \
    && apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        gosu \
        nginx \
        tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && if [ "$WITH_EXTRA" = "1" ]; then \
         pip_index=""; \
         if [ -n "${PIP_INDEX_URL}" ]; then pip_index="--index-url ${PIP_INDEX_URL}"; fi; \
         python3 -m pip install --no-cache-dir --break-system-packages $pip_index \
           "streamlink==${STREAMLINK_VERSION}" \
         && streamlink --version; \
       fi \
    && rm -f /etc/nginx/sites-enabled/default \
    && groupadd --gid 10001 bilirec \
    && useradd --uid 10001 --gid 10001 --home-dir /app --no-create-home \
        --shell /usr/sbin/nologin bilirec

COPY deploy/combined/nginx.conf /etc/nginx/conf.d/bilirec.conf
COPY deploy/entrypoint/docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 0755 /usr/local/bin/docker-entrypoint.sh \
    && mkdir -p /app/config /app/web /app/docs /app/records /app/database /app/secrets \
    && chown -R bilirec:bilirec /app

COPY --from=web-build /web/dist /app/web
COPY --from=go-build /out/bilirec /usr/local/bin/bilirec
COPY --from=go-build /src/docs/swagger.json /app/docs/swagger.json
COPY --from=rust-build /out/flvrepair /usr/local/bin/flvrepair
RUN --mount=type=bind,from=ffmpeg-static,source=/ffmpeg,target=/tmp/ffmpeg \
    if [ "$WITH_EXTRA" = "1" ]; then \
      install -m 0755 /tmp/ffmpeg /usr/local/bin/ffmpeg \
      && ffmpeg -version >/dev/null; \
    fi \
    && ln -sfn /app/docs /usr/local/bin/docs

# CONFIG-V2: config/secrets files (mounted via the `config` volume) and the
# entrypoint PUID/PGID defaults (see docs/CONFIG-V2.md §1/§7).
ENV CONFIG_FILE=/app/config/config.json \
    SECRETS_FILE=/app/config/secrets.json \
    PUID=10001 \
    PGID=10001

# Same defaults as the backend-only image; the frontend is served on :80 and
# nginx proxies everything that is not a static file to 127.0.0.1:8080.
# upstream v0.4.0 adds the per-preview-connection outbound queue cap.
ENV PORT=8080 \
    DOWNLOADER=auto \
    DOWNLOADER_FALLBACK=native \
    FFMPEG_BIN=ffmpeg \
    STREAMLINK_BIN=streamlink \
    FLV_REPAIR=auto \
    FLV_REPAIR_BIN=/usr/local/bin/flvrepair \
    FLV_REPAIR_MODE=best-effort \
    FLV_REPAIR_MAX_BUFFER_MB=64 \
    EXTERNAL_START_TIMEOUT_SECS=20 \
    PREVIEW_MEDIA_MAX_QUEUED_BYTES=4194304 \
    OUTPUT_DIR=records \
    DATABASE_DIR=database \
    SECRET_DIR=secrets \
    FRONTEND_URLS=https://app.bilirec.org \
    TZ=UTC

WORKDIR /app
EXPOSE 80 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=25s --retries=3 \
    CMD ["python3", "-c", "import urllib.request,sys; urllib.request.urlopen('http://127.0.0.1/', timeout=4); r=urllib.request.urlopen('http://127.0.0.1/version', timeout=4); sys.exit(0 if r.status == 200 else 1)"]

STOPSIGNAL SIGTERM
# CONFIG-V2 §7: nginx keeps running as root, bilirec is dropped to PUID:PGID by
# the entrypoint; SIGTERM/SIGINT are forwarded to both children.
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh", "combined"]
