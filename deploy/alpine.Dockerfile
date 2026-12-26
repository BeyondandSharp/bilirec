# check=skip=SecretsUsedInArgOrEnv  (SECRET_DIR is a directory path, not a secret value)
# SPDX-License-Identifier: GPL-3.0-only
#
# Alpine/musl backend-only image (Go static binary + Rust musl binary +
# apk ffmpeg/streamlink). Exported as dist/local-backend-alpine.tar by
# build-alpine.sh.
#
# ffmpeg choice: Alpine's `apk` ffmpeg is used (measured ~4MB smaller than
# copying the 129MB static ffmpeg binary, and it is native musl).

# Download sources: the release Action injects BASE_REGISTRY / APK_PROXY /
# GOPROXY / CARGO_MIRROR_REGISTRY as build args (see action-template's
# docker-build-push README); unset = upstream defaults. No internal address is
# hard-coded here.
ARG BASE_REGISTRY=docker.io
ARG GO_IMAGE=${BASE_REGISTRY}/library/golang:1.27-alpine
ARG RUST_IMAGE=${BASE_REGISTRY}/library/rust:1-alpine
ARG RUNTIME_IMAGE=${BASE_REGISTRY}/library/alpine:3.24

# ---------------------------------------------------------------------------
# 1. Go backend + generated swagger docs (CGO-free / musl compatible)
# ---------------------------------------------------------------------------
FROM ${GO_IMAGE} AS go-build

# GOPROXY is injected by CI (GOPROXY=...); the default is the public China mirror.
ARG GOPROXY=https://goproxy.cn,direct
ARG APK_PROXY=
ARG SWAG_VERSION=v1.16.6
# Version embedded in pkg/updatecheck (CI passes VERSION; local builds default dev).
ARG VERSION=dev

ENV GOPROXY=${GOPROXY} \
    GOSUMDB=off \
    CGO_ENABLED=0

WORKDIR /src

# Base images differ: some use <host>/alpine/vX.Y/..., newer ones <host>/vX.Y/...;
# normalize both to <APK_PROXY>/alpine/<release>/ before installing.
RUN if [ -n "${APK_PROXY}" ] && [ -f /etc/apk/repositories ]; then \
        sed -i -E "s#^https?://[^/]+(/alpine)?/(v[0-9]+\.[0-9]+|edge)/#${APK_PROXY}/alpine/\2/#" /etc/apk/repositories; \
    fi \
    && apk add --no-cache git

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
# 2. Rust sidecar for musl (host target of rust:alpine is x86_64-unknown-linux-musl)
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
# 3. Runtime: alpine + apk ffmpeg/streamlink + both binaries, non-root
# ---------------------------------------------------------------------------
FROM ${RUNTIME_IMAGE} AS runtime

ARG APK_PROXY=
ARG WITH_EXTRA=0

# Base images differ: some use <host>/alpine/vX.Y/..., newer ones <host>/vX.Y/...;
# normalize both to <APK_PROXY>/alpine/<release>/ before installing.
RUN if [ -n "${APK_PROXY}" ] && [ -f /etc/apk/repositories ]; then \
        sed -i -E "s#^https?://[^/]+(/alpine)?/(v[0-9]+\.[0-9]+|edge)/#${APK_PROXY}/alpine/\2/#" /etc/apk/repositories; \
    fi \
    && apk add --no-cache \
        ca-certificates \
        shadow \
        su-exec \
        tzdata \
    && if [ "$WITH_EXTRA" = "1" ]; then \
         apk add --no-cache ffmpeg streamlink; \
       fi \
    && addgroup -g 10001 bilirec \
    && adduser -D -u 10001 -G bilirec -h /app bilirec \
    && mkdir -p /app/config /app/docs /app/records /app/database /app/secrets \
    && chown -R bilirec:bilirec /app

COPY deploy/entrypoint/docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 0755 /usr/local/bin/docker-entrypoint.sh
COPY --from=go-build /out/bilirec /usr/local/bin/bilirec
COPY --from=go-build /src/docs/swagger.json /app/docs/swagger.json
COPY --from=rust-build /out/flvrepair /usr/local/bin/flvrepair
RUN chmod 0755 /usr/local/bin/bilirec /usr/local/bin/flvrepair \
    && ln -sfn /app/docs /usr/local/bin/docs \
    && if [ "$WITH_EXTRA" = "1" ]; then \
         ffmpeg -version >/dev/null && streamlink --version >/dev/null; \
       fi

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
    CMD wget -q -O /dev/null http://127.0.0.1:8080/version || exit 1

STOPSIGNAL SIGTERM
# CONFIG-V2 §7: the entrypoint adjusts the bilirec user/group to PUID/PGID,
# chowns the runtime dirs and drops privileges via su-exec.
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh", "backend"]
CMD ["/usr/local/bin/bilirec"]
