#!/bin/sh
# Use a fresh private network and mount namespace; never mount host shares.
set -eu
cd "$(dirname "$0")/../.."
lab=$(mktemp -d)
trap 'rm -rf "$lab"' EXIT
go build -o "$lab/backuphub" ./cmd/backuphub
go test -c -o "$lab/backup.test" ./internal/backup
docker build -t backuphub-resilience-fixtures tests/resilience
docker build -t backuphub-mount-lab -f tests/resilience/Dockerfile.mount tests/resilience
docker run --rm --network none --cap-add SYS_ADMIN --cap-add DAC_READ_SEARCH \
 --device /dev/fuse --security-opt apparmor=unconfined \
 -v "$lab/backuphub:/lab/backuphub:ro" -v "$lab/backup.test:/lab/backup.test:ro" \
 -v "$PWD/tests/resilience/mount-connectors.sh:/lab/mount-connectors.sh:ro" \
 -v "$PWD/tests/resilience/mount-activate.py:/lab/mount-activate.py:ro" \
 backuphub-mount-lab bash /lab/mount-connectors.sh
