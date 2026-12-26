# check=skip=SecretsUsedInArgOrEnv  (SECRET_DIR is a directory path, not a secret value)
# SPDX-License-Identifier: GPL-3.0-only
#
# Multi-stage image for bilirec + the Rust `flvrepair` sidecar.
#
# The repository root *is* the Go module (go.mod, cmd/, internal/, pkg/, utils/
# and the swagger.go/dotenv.go root files live there), so the build context is
# the repo root.
#
#   docker build -f deploy/Dockerfile -t bilirec-rust:dev .
#   docker compose -f deploy/docker-compose.yml up --build
#
# Stages:
#   go-build   Go backend, with swagger.json generated (gitignored in the repo,
#              see docs/INTERFACES.md §5). GO builder is CGO-free/static.
#   rust-build Rust `flvrepair` release binary (GPL-3.0-only).
#   runtime    Debian/Python slim + ffmpeg + streamlink, non-root, /app data dirs.
#
# Download sources: the release Action injects BASE_REGISTRY / APT_PROXY /
# PIP_INDEX_URL / GOPROXY / CARGO_MIRROR_REGISTRY as build args (see
# action-template's docker-build-push README); unset = upstream defaults. No
# internal address is hard-coded here.
#
# deploy/Dockerfile.dockerignore keeps the context small (excludes web/, refs/,
# testdata/, scripts/, backups/, dist/, docs/, deploy/ and rust/target).

ARG BASE_REGISTRY=docker.io
ARG GO_IMAGE=${BASE_REGISTRY}/library/golang:1.27-bookworm
ARG RUST_IMAGE=${BASE_REGISTRY}/library/rust:1-slim-bookworm
ARG RUNTIME_IMAGE=${BASE_REGISTRY}/library/python:3.13-slim
# Static ffmpeg only (`ffmpeg -c copy` is all the recorder needs); avoids the
# Debian ffmpeg dependency chain (LLVM/mesa/x265/... ~450MB).
ARG FFMPEG_IMAGE=${BASE_REGISTRY}/mwader/static-ffmpeg:7.1

# ---------------------------------------------------------------------------
# 1. Go backend + generated swagger docs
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

# Dependency layer first for better caching.
COPY go.mod go.sum ./
RUN go mod download

COPY . ./

# Swagger is generated at image build time (docs/ is gitignored). The generated
# docs package is imported by internal/modules/rest and the root package embeds
# docs/swagger.json, so seed a placeholder package first to let `swag init`
# parse the tree without warnings, then regenerate for real.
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
# 2. Rust FLV repair sidecar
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
# 3. Static ffmpeg binaries
# ---------------------------------------------------------------------------
FROM ${FFMPEG_IMAGE} AS ffmpeg-static

# ---------------------------------------------------------------------------
# 4. Runtime: ffmpeg + streamlink + both binaries, non-root
# ---------------------------------------------------------------------------
FROM ${RUNTIME_IMAGE} AS runtime

# APT_PROXY / PIP_INDEX_URL are injected by CI; unset = distro / PyPI defaults.
ARG APT_PROXY=
ARG PIP_INDEX_URL=
ARG STREAMLINK_VERSION=8.6.2
# 0 = slim image (native recording only, no ffmpeg/streamlink);
# 1 = full image (external ffmpeg/streamlink downloaders + mp4 conversion).
ARG WITH_EXTRA=0

ENV DEBIAN_FRONTEND=noninteractive

# tzdata keeps the Go logger configurable. ffmpeg/streamlink are optional and
# only installed in the `full` variant.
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
        tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && if [ "$WITH_EXTRA" = "1" ]; then \
         pip_index=""; \
         if [ -n "${PIP_INDEX_URL}" ]; then pip_index="--index-url ${PIP_INDEX_URL}"; fi; \
         python3 -m pip install --no-cache-dir --break-system-packages $pip_index \
           "streamlink==${STREAMLINK_VERSION}" \
         && streamlink --version; \
       fi

# Non-root runtime user. records/database/secrets are created under /app.
RUN groupadd --gid 10001 bilirec \
    && useradd --uid 10001 --gid 10001 --home-dir /app --no-create-home \
        --shell /usr/sbin/nologin bilirec \
    && mkdir -p /app/config /app/docs /app/records /app/database /app/secrets \
    && chown -R bilirec:bilirec /app

COPY deploy/entrypoint/docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 0755 /usr/local/bin/docker-entrypoint.sh
COPY --from=go-build /out/bilirec /usr/local/bin/bilirec
COPY --from=go-build /src/docs/swagger.json /app/docs/swagger.json
COPY --from=rust-build /out/flvrepair /usr/local/bin/flvrepair
RUN --mount=type=bind,from=ffmpeg-static,source=/ffmpeg,target=/tmp/ffmpeg \
    if [ "$WITH_EXTRA" = "1" ]; then \
      install -m 0755 /tmp/ffmpeg /usr/local/bin/ffmpeg \
      && ffmpeg -version >/dev/null; \
    fi \
    && chmod 0755 /usr/local/bin/bilirec /usr/local/bin/flvrepair \
    && ln -sfn /app/docs /usr/local/bin/docs

# CONFIG-V2: config/secrets files (mounted via the `config` volume) and the
# entrypoint PUID/PGID defaults (see docs/CONFIG-V2.md §1/§7).
ENV CONFIG_FILE=/app/config/config.json \
    SECRETS_FILE=/app/config/secrets.json \
    PUID=10001 \
    PGID=10001

# Defaults reproduce native v0.3.1 behavior (docs/INTERFACES.md §2.3); upstream v0.4.0
# adds the per-preview-connection outbound queue cap.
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
    TZ=UTC

WORKDIR /app
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
    CMD ["python3", "-c", "import os,urllib.request,sys; r=urllib.request.urlopen('http://127.0.0.1:'+os.environ.get('PORT','8080')+'/version', timeout=4); sys.exit(0 if r.status == 200 else 1)"]

STOPSIGNAL SIGTERM
# CONFIG-V2 §7: the entrypoint adjusts the bilirec user/group to PUID/PGID,
# chowns the runtime dirs and drops privileges via gosu.
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh", "backend"]
CMD ["/usr/local/bin/bilirec"]
