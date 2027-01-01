#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
lab=$(mktemp -d)
trap 'rm -rf -- "$lab"' EXIT
go test -c -o "$lab/backup.test" ./internal/backup
cp tests/resilience/connectors.sh "$lab/"
docker build -t backuphub-resilience-fixtures tests/resilience
# The NTFS-backed long-name SMB fixture needs FUSE inside the disposable lab.
if [ ! -c /dev/fuse ] && command -v sudo >/dev/null 2>&1; then
  sudo -n modprobe fuse 2>/dev/null || true
fi
if [ ! -c /dev/fuse ]; then
  echo "FUSE device /dev/fuse is required for the long-name SMB fixture" >&2
  exit 1
fi
docker run --rm --network none --tmpfs /bh-small-volume:size=48m,mode=0700 \
  --cap-add SYS_ADMIN --device /dev/fuse --security-opt apparmor=unconfined \
  -v "$lab:/lab:ro" backuphub-resilience-fixtures bash /lab/connectors.sh
