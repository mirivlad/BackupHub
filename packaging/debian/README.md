# BackupHub Debian package (v0.9.4, schema v20)

`sudo apt install ./backuphub_0.9.4_amd64.deb` creates the
dedicated unprivileged system user `backuphub`, initializes state under
`/var/lib/backuphub`, installs the Go daemon, Svelte UI, an HTTPS service and
a **separate** root-owned socket-activated `backuphub-storage` helper. Neither
reinstallation nor package removal deletes backup data or encryption keys.

When the package installer is connected to a TTY, it may offer the option to
set the initial admin username/password interactively without exposing the
password on argv or in debconf. It never blocks a noninteractive deployment.
The same safe setup is available later:

```bash
sudo runuser -u backuphub -- backuphub setup-admin -data-dir /var/lib/backuphub
```

Alternatively, use `backuphub bootstrap` and create the first administrator
in the browser. Then browse `https://backup-host:8443/`. The initial
certificate is self-signed; replace it with trusted TLS or a well-configured
Nginx reverse proxy.

## Upgrade from v0.9.3 (and older 0.9.2 / 0.9.1 / 0.9.0 / 0.8.x / 0.7.x)

Export an [offline recovery kit](../../docs/recovery.md), finish active jobs and
install the new package with apt. Existing sources retain their capture mode,
paths and credentials; see the [direct-mount guide](../../docs/remote-mount.md).
CIFS and SSHFS are mandatory package dependencies.

For v0.9.3 the catalog stays at schema v20: snapshots, live progress, jobs,
schedules, keys, check and restore history, retention history, policies and
schedule settings are preserved without recalculation. The 0.9.4 patch fixes
the concurrently opened catalog migration/DEB postinst lifecycle and does not
change the schema. When upgrading from v0.9.2 (schema v18) or older, the catalog
migrates to **v20** in one serialized transaction: v19 adds
`file_snapshots.name_encoding` for reversible long-name staging encoding (old
snapshots receive an empty value and keep their original raw names), and v20
adds `schedule_runs.progress_json` for live attempt progress (existing runs
receive an empty value until the next attempt). Staging SMB/SFTP snapshots with
`bh-long-v1` encoding are decoded transparently to logical names in the
browser, ZIP, download and restore. All existing snapshots, snapshots' files,
jobs, schedules, keys, check and restore history, retention history and
policies are preserved. The postinst checks the administrator and runs the
pending catalog migration before starting the service; real errors fail the
package configuration instead of being hidden, and first-install setup prompts
are shown only when no administrator exists.
Completed deletions without a later successful prune receive one queued
automatic prune per repository, which the service runs after startup; policies
remain unchanged. The migration validates foreign keys before commit and rolls
back if integrity is violated. Older v0.7.x catalogs first receive the previous
migrations (including v17 with retention disabled by default), then v18/v19/v20;
their retention policies stay disabled (retain-all) until explicitly enabled.
Release CI exercises real upgrades from published 0.7.2, 0.7.3, 0.7.4, 0.8.0,
0.9.0, 0.9.1, 0.9.2 and 0.9.3 packages; the 0.8.0 upgrade additionally verifies
v17 → v18 → v19 → v20 migration, preserved history and automatic cleanup of
previously deleted snapshots. Release-branch CI runs the full supported upgrade
matrix on the exact commit, including the real 0.9.1 and 0.9.3 upgrades with
postinst output, long-name and progress preservation, socket helpers, real
postinst failure propagation and configure retry.

Existing file-tree snapshots remain eligible for restore checks after migration. After the service restarts, sign
in, confirm that the expected volumes are available, check the execution
journal and any automatic cleanup, review existing retention policies in the
preview, and configure storage checks/retention as needed. Start a metadata
check and try a restore check of a historical file snapshot. See the
[verification runbook](../../docs/verification.md) and
[retention runbook](../../docs/retention.md) for limits and diagnostics. Retain
the pre-upgrade kit if you may need to return to the older schema: older
binaries (including 0.8.0 and released 0.9.x packages) refuse to open schema v20.

## Backup operation timeouts

Set `BACKUPHUB_CONNECT_TIMEOUT` and `BACKUPHUB_IDLE_TIMEOUT` in
`/etc/backuphub/backuphub.env` and restart the service. The defaults are
`15s` for connection setup and `5m` without progress. See the
[backup resilience report](../../docs/backup-resilience.md).

## Storage configuration

**No manual systemd overrides should be required for normal mounted volumes.**
In the admin UI, open Storage, choose an existing mounted volume under
`/mnt`, `/media`, `/backup`, `/backup2` or `/srv/backups`. Browse its
directories, supply a **new subdirectory name** and a friendly storage name.
The root-only helper creates just that new directory and grants `backuphub`
access to it; BackupHub initializes a separate Restic repository using the password mode selected in the browser.

Select the destination repository in each backup job. Different jobs can use
different disks. Switching a job only affects future backups; prior restore
points stay bound to the original repository. If an external mount disappears,
new backups fail closed instead of silently filling the system disk.

The built-in legacy repository under `/var/lib/backuphub/repository` remains
available to maintain older deployments. If `BACKUPHUB_REPOSITORY` was set
before, keep that setting unchanged: changing it is *not* an online migration.
Use the new Storage UI to add additional repositories. For complex/multiple
NAS mounts, each backing filesystem must support private directories owned
by the `backuphub` service account.

The root storage-helper has no TCP listener and only operates through the
root:backuphub 0660 Unix socket `/run/backuphub-storage.sock`. It cannot
delete paths, modify ownership of existing directories or follow symlinks
while browsing. Only admin sessions may invoke its backend API.

New repositories can use **password-protected** (default) or **passwordless**
Restic; choose the system-wide default on the separate admin Settings screen
or override the mode while adding a specific storage. Passwordless repositories
require Restic **0.17 or newer** and can be accessed with
`restic --repo /mnt/disk/BackupHub/repository --insecure-no-password snapshots`
without any BackupHub master/key/database. The user must consciously accept
that anyone with a full disk copy can read these backups. Restic still uses
its own block format and technically encrypts with the empty password;
this is NOT a normal directory tree. Existing repositories retain their
original protected mode without alteration.

Create an [offline recovery kit](../../docs/recovery.md) to preserve the
SQLite catalog and all required keys. Store it separately from the
Restic repositories. The recovery runbook covers restoring fresh service
state and importing snapshots written after the catalog checkpoint.

## Source limitations

Classic SMB and SFTP captures stage the **entire remote dataset** on the **selected backup volume** (under its private `staging/` folder) before Restic can deduplicate and encrypt it. The legacy `primary` storage stages under `/var/lib/backuphub/staging`.
Ensure enough temporary space for classic mode. Direct read-only mount modes
for SMB2/3 and SFTP avoid staging; see the direct-mount guide for metadata
limitations and the separate remote mount helper. Do not select BackupHub's own state/repository
as a source. SSH/SFTP accepts password authentication and private keys in
OpenSSH or PuTTY PPK v2/v3 format. A passphrase can be supplied in the web interface.
The first SSH server public key is pinned automatically (TOFU) in SQLite and
displayed as an SHA-256 fingerprint. A changed server key blocks subsequent
connections. The first handshake is vulnerable to active MITM; administrators
should verify the displayed fingerprint using an independent channel.
Private keys and passphrases are encrypted using BackupHub's master key.

Local backups run under the unprivileged `backuphub` account with the
`CAP_DAC_READ_SEARCH` *read-only* capability to access root-owned and private
user folders. `ProtectHome=read-only` and `ProtectSystem=strict` prevent writes.
This capability can read sensitive local files: keep the admin account secure,
restrict access to HTTPS, and audit backup destinations.

SMB autodetection can fall back to SMB1. Its Samba client runs without the daemon's
ambient capabilities and requires signing and NTLMv2. The Debian package
recommends `smbclient` for SMB1 and `putty-tools` for PPK import. Install
those packages explicitly if you install BackupHub without recommendations.

Ordinary PostgreSQL uses custom `pg_dump` with TOC validation. For Postgres Pro
for 1C, the [runbook](../../docs/postgres-1c.md) covers split-config capture and
restoration into a separate compatible database.

BackupHub restores snapshot files to a **new** server-side directory and
offers ZIP download. Per-job retention, pinning, safe rotation and separate
controlled prune are available and documented in
[the retention runbook](../../docs/retention.md); external immutable replication,
Windows VSS/AD and mailbox connectors are on the roadmap.

See [detailed storage guide](../../docs/multi-storage.md).

Build locally:
```bash
npm ci --prefix web
npm run build --prefix web
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o dist/backuphub ./cmd/backuphub
sh packaging/debian/build.sh
```

### Socket activation during upgrade

The incoming package's preinst stops the daemon gracefully before replacing its executable, then stops the socket units and helpers. Configuration reloads systemd, clears failed units, enables the units, and runs `backuphub admin-status` as the `backuphub` account while no service process is accessing the catalog. That pre-start check opens and migrates the SQLite catalog before both sockets and the daemon are started, so the service and CLI can no longer race on schema migration. A real command error is printed and fails the postinst instead of being treated as "no administrator"; first-install setup instructions are printed only when the administrator is actually absent. SQLite migrations serialize concurrent processes with `BEGIN IMMEDIATE`, reread `user_version` under the write lock, retry `SQLITE_BUSY` within a bounded timeout, and roll back or commit atomically. Then configuration starts both sockets and only then starts the daemon. A helper is launched through its socket, never as an ordinary restarted service. Installation errors are not suppressed. Plan upgrades after active jobs finish; shutdown interrupts in-flight jobs using the existing recovery ledger.

Release CI exercises real isolated upgrades from published 0.7.2, 0.7.3, 0.7.4, 0.8.0, 0.9.0, 0.9.1, 0.9.2 and 0.9.3 packages; release-branch pull requests and tags run the full matrix, ordinary pull requests exercise 0.9.1 and 0.9.3. CI checks the actual postinst stdout/stderr for `SQLITE_BUSY` even when dpkg exits 0, verifies configured administrator, socket helpers, catalog/repositories, long-name staging snapshots and live progress data, and checks real postinst failure propagation followed by a successful configure retry.

For a broken listener on an older package, stop the daemon first, stop both socket units, stop both helper services, reload systemd, clear failed units, start both sockets and then start the daemon. Do not remove repository data or master keys. The new package performs this sequence automatically; test it on a disposable systemd runner before deployment.
