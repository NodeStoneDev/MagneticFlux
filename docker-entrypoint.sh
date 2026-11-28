#!/bin/sh
# Aligns the ownership of the mounted data directory with the user the provider runs as, then
# drops privileges. Without this a bind mount keeps whatever owner the host directory has, and
# the provider dies on `mkdir data/output: permission denied` — the single most common first-run
# failure for this image.
#
# If the container is already started as a non-root user (docker run --user, or a Kubernetes
# securityContext), the entrypoint does not touch ownership at all: that user was chosen
# deliberately and chown would either fail or surprise the operator.
set -eu

MF_UID="${MF_UID:-100}"
MF_GID="${MF_GID:-101}"
DATA_DIR="${MF_DATA_DIR:-/app/data}"

log() { echo "[entrypoint] $*" >&2; }

case "$MF_UID" in ''|*[!0-9]*) log "MF_UID must be a numeric uid, got '$MF_UID'"; exit 64;; esac
case "$MF_GID" in ''|*[!0-9]*) log "MF_GID must be a numeric gid, got '$MF_GID'"; exit 64;; esac

if [ "$(id -u)" != "0" ]; then
    exec /usr/local/bin/magneticflux "$@"
fi

if [ "$MF_UID" = "0" ]; then
    log "MF_UID=0 requested: running the provider as root"
    exec /usr/local/bin/magneticflux "$@"
fi

# A recursive chown of a multi-gigabyte asset cache is slow, so only do it when the top-level
# directory is owned by someone else. On a named volume Docker already seeds the right owner,
# which makes this a no-op after the first start.
align() {
    dir="$1"
    [ -d "$dir" ] || return 0
    owner="$(stat -c '%u:%g' "$dir" 2>/dev/null || echo unknown)"
    if [ "$owner" = "$MF_UID:$MF_GID" ]; then
        return 0
    fi
    log "taking ownership of $dir ($owner -> $MF_UID:$MF_GID)"
    if ! chown -R "$MF_UID:$MF_GID" "$dir" 2>/dev/null; then
        # A read-only mount is legitimate (the config directory usually is). The provider
        # reports a precise, actionable error if it actually needed to write there.
        log "warning: could not change ownership of $dir; leaving it alone"
    fi
}

align "$DATA_DIR"
# The config directory is mounted read-only and is only ever read, so it is deliberately left
# alone: chowning it would either fail noisily or mutate files on the host for no reason.

exec su-exec "$MF_UID:$MF_GID" /usr/local/bin/magneticflux "$@"
