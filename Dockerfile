# llm-api-gateway container image.
#
# Multi-stage: the builder needs the Go toolchain, the runtime stage only needs
# the static binary plus a CA bundle for upstream TLS.
#
#   docker build -t llm-api-gateway:dev .
#   docker run --rm -p 8787:8787 \
#     -e OPENROUTER_API_KEY=sk-or-v1-... \
#     -e GW_ADMIN_TOKEN=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n') \
#     -v "$PWD/container-state:/home/gw/state" \
#     llm-api-gateway:dev
#
# The gateway enforces client keys by default, so a fresh container starts with
# no usable client credential: create one with
#   docker exec <container> gateway keys -config /home/gw/config.json -action create -label first
# or through the console at http://localhost:8787/admin/.

# ---- build ----------------------------------------------------------------
FROM golang:1.27-alpine AS build

WORKDIR /src

# Only the module files are copied first so dependency resolution is cached
# separately from the sources. The project has no third-party dependencies, so
# this layer is cheap, but the split keeps rebuilds fast anyway.
COPY go.mod ./
COPY cmd/ cmd/
COPY internal/ internal/

ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build \
        -trimpath -ldflags="-s -w" \
        -o /out/gateway ./cmd/gateway \
 && CGO_ENABLED=0 GOOS=linux go build \
        -trimpath -ldflags="-s -w" \
        -o /out/mockupstream ./cmd/mockupstream

# ---- runtime --------------------------------------------------------------
FROM alpine:3.20

# ca-certificates is required for upstream HTTPS; tzdata keeps log timestamps
# readable if TZ is set.
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -g 10001 -S gw \
 && adduser -u 10001 -S gw -G gw -h /home/gw

COPY --from=build /out/gateway /usr/local/bin/gateway
COPY --from=build /out/mockupstream /usr/local/bin/mockupstream

USER gw
WORKDIR /home/gw

# State lives on a volume: pool, probe budget, client keys and backups.
RUN mkdir -p /home/gw/state
VOLUME ["/home/gw/state"]

# The admin token's variable *name* comes from the config file, so only the
# state location and listen address are set here (image builds must not carry
# secrets: SecretsUsedInArgOrEnv lint).
ENV GW_STATE_DIR=/home/gw/state \
    GW_BIND=0.0.0.0 \
    GW_PORT=8787

EXPOSE 8787

# Liveness uses /healthz, which is unauthenticated by design (FR-11.5).
# BusyBox wget ships with alpine, so no extra package is needed.
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -q -O /dev/null "http://127.0.0.1:${GW_PORT}/healthz" || exit 1

ENTRYPOINT ["/usr/local/bin/gateway"]
CMD ["serve", "-config", "/home/gw/config.json"]