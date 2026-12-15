#!/bin/sh
# Build an installable Debian/Ubuntu amd64 package from already-tested binaries.
set -eu
VERSION="${1:-0.7.3}"
ROOT="${2:-dist}"
ARCH="${3:-amd64}"
BASE="$ROOT/backuphub_${VERSION}_${ARCH}"
mkdir -p "$ROOT" "$BASE/DEBIAN" "$BASE/usr/bin" "$BASE/usr/share/backuphub/web" "$BASE/lib/systemd/system"
install -m 0755 "$ROOT/backuphub" "$BASE/usr/bin/backuphub"
cp -R web/dist/. "$BASE/usr/share/backuphub/web/"
install -m 0644 packaging/debian/backuphub.service "$BASE/lib/systemd/system/backuphub.service"
install -m 0644 packaging/debian/backuphub-storage.service "$BASE/lib/systemd/system/backuphub-storage.service"
install -m 0644 packaging/debian/backuphub-storage.socket "$BASE/lib/systemd/system/backuphub-storage.socket"
install -m 0644 packaging/debian/backuphub-remote.service "$BASE/lib/systemd/system/backuphub-remote.service"
install -m 0644 packaging/debian/backuphub-remote.socket "$BASE/lib/systemd/system/backuphub-remote.socket"
for name in preinst postinst prerm postrm; do install -m 0755 "packaging/debian/$name" "$BASE/DEBIAN/$name"; done
cat > "$BASE/DEBIAN/control" <<CONTROL
Package: backuphub
Version: $VERSION
Section: admin
Priority: optional
Architecture: $ARCH
Maintainer: BackupHub contributors <noreply@github.com>
Depends: adduser, ca-certificates, openssl, restic, postgresql-client, systemd, cifs-utils, sshfs
Recommends: putty-tools, smbclient
Description: Self-hosted backup, version history and restoration system
 BackupHub provides a Go daemon, Svelte web interface, SMB1/2/3, SFTP, PostgreSQL
 and Postgres Pro for 1C sources, scheduled Restic snapshots (password-protected or passwordless),
 integrity checks, browser downloads and safe alternate-directory restoration.
 See project documentation for supported sources and safety limitations.
CONTROL
dpkg-deb --build --root-owner-group "$BASE" "$ROOT/backuphub_${VERSION}_${ARCH}.deb"
dpkg-deb --info "$ROOT/backuphub_${VERSION}_${ARCH}.deb"
(cd "$ROOT" && sha256sum "backuphub_${VERSION}_${ARCH}.deb" > "backuphub_${VERSION}_${ARCH}.deb.sha256")
