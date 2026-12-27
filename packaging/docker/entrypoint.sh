#!/bin/sh
set -eu
umask 077

data_dir="${BACKUPHUB_DATA_DIR:-/var/lib/backuphub}"
cert="${BACKUPHUB_TLS_CERT:-/etc/backuphub/server.crt}"
key="${BACKUPHUB_TLS_KEY:-/etc/backuphub/server.key}"

mkdir -p "$data_dir"
case "${1:-serve}" in
  -*|version) ;;
  *)
    if [ ! -f "$data_dir/master.key" ]; then
      /usr/bin/backuphub init -data-dir "$data_dir" >/dev/null
    fi
    ;;
esac

if [ "$#" -gt 0 ] && [ "$1" != "serve" ]; then
  exec /usr/bin/backuphub "$@"
fi

if [ ! -f "$cert" ] || [ ! -f "$key" ]; then
  install -d -m 0700 "$(dirname "$cert")" "$(dirname "$key")"
  openssl req -x509 -newkey rsa:2048 -sha256 -days 825 -nodes \
    -subj "/CN=backuphub" -keyout "$key" -out "$cert" >/dev/null 2>&1
fi
set -- /usr/bin/backuphub serve \
  -data-dir "$data_dir" \
  -ui-dir /usr/share/backuphub/web \
  -listen "${BACKUPHUB_LISTEN:-0.0.0.0:8443}" \
  -tls-cert "$cert" \
  -tls-key "$key"
if [ -n "${BACKUPHUB_REPOSITORY:-}" ]; then
  set -- "$@" -repository "$BACKUPHUB_REPOSITORY"
fi
if [ -n "${BACKUPHUB_STAGING:-}" ]; then
  set -- "$@" -staging "$BACKUPHUB_STAGING"
fi
exec "$@"
