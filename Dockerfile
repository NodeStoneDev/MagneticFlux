# syntax=docker/dockerfile:1

# Stage 1: build a statically linked binary.
#
# GO_VERSION must be >= the `go` directive in go.mod (that directive is the language floor, not the
# toolchain to ship). Keep it on a current release: the stdlib is linked into the binary, so building
# on an old minor ships that minor's net/http and crypto/x509 advisories. Pin the base image by digest
# for a hermetic build, e.g. golang:1.27-alpine@sha256:<digest>.
ARG GO_VERSION=1.27
FROM golang:${GO_VERSION}-alpine AS builder

# VERSION is stamped into the binary so `magneticflux -version` and the startup log identify the
# build; an unstamped build reports "dev".
ARG VERSION=dev

WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux go build \
        -trimpath \
        -ldflags="-s -w -X main.version=${VERSION}" \
        -o /out/magneticflux ./cmd/provider

# Stage 2: minimal runtime image with CA certificates.
FROM alpine:3.20

# su-exec lets the entrypoint start as root only long enough to align the data directory's
# ownership, then re-exec the provider as the unprivileged user.
RUN apk --no-cache add ca-certificates tzdata su-exec && \
    addgroup -g 101 -S magneticflux && adduser -u 100 -S -G magneticflux magneticflux

WORKDIR /app
COPY --from=builder /out/magneticflux /usr/local/bin/magneticflux
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
COPY configs/config.example.json /app/configs/config.json
RUN chmod 0755 /usr/local/bin/docker-entrypoint.sh

RUN mkdir -p /app/data/cache /app/data/keys /app/data/output/local-http && \
    chown -R magneticflux:magneticflux /app

# The health endpoint reports 503 while a publish is pending or the last one failed, so the
# container reports unhealthy instead of staying green with a stale manifest in the bucket.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:8080/healthz || exit 1

EXPOSE 8080
VOLUME ["/app/data", "/app/configs"]

# No `USER` line: the entrypoint starts as root, aligns the data directory to MF_UID/MF_GID
# (default 100/101), and execs the provider via su-exec. Passing --user explicitly skips that
# path entirely and runs the provider as the given user, which is what hardened deployments want.
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["-config", "/app/configs/config.json"]
