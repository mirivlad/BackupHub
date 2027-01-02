#!/bin/bash
# Run only on a fresh CI VM after the DEB HTTPS smoke test created its admin.
set -euo pipefail
test "${GITHUB_ACTIONS:-}" = true
api=https://127.0.0.1:8443/api/v1
cookies=/tmp/backuphub-ci-cookies.txt
csrf="$(awk '$6 == "backuphub_csrf" {print $7}' "$cookies")"
test -n "$csrf"
headers=(-H "X-BackupHub-CSRF: $csrf" -H 'Content-Type: application/json')
call(){ curl -fksS --max-time 20 -b "$cookies" "${headers[@]}" "$@"; }
id_of(){ python3 -c 'import json,sys;print(json.load(sys.stdin)["id"])'; }
sudo systemctl is-active --quiet backuphub-remote.socket
test "$(systemctl show backuphub -p User --value)" = backuphub
lab=/opt/backuphub-mount-ci
long_mount=""
long_file_name=""
catalog_restore_mode=""
sudo useradd -m -s /bin/sh bhmountci
printf 'bhmountci:lab-only-test-password\n' | sudo chpasswd
sudo install -d -m 0755 "$lab/share/target dir" "$lab/smb"/{pid,lock,state,cache,private}
printf 'outside source\n' | sudo tee "$lab/share/outside" >/dev/null
if [ -n "${BACKUPHUB_UPGRADE_DEB:-}" ]; then
 long_mount="$lab/long"
 long_file_name="$(python3 -c 'print("ж"*127+".txt")')"
 truncate -s 64M "$lab/long.img"
 sudo mkntfs -F -Q "$lab/long.img" >/dev/null
 sudo install -d -m 0755 "$long_mount"
 sudo /sbin/mount.ntfs-3g "$lab/long.img" "$long_mount" -o loop
 sudo install -d -m 0755 "$long_mount/data"
 printf 'long-name-payload\n' | sudo tee "$long_mount/data/$long_file_name" >/dev/null
 sudo chmod -R a+rX "$long_mount"
fi
sudo tee "$lab/smb.conf" >/dev/null <<CONF
[global]
 workgroup = WORKGROUP
 security = user
 interfaces = lo
 bind interfaces only = yes
 smb ports = 14466
 server min protocol = SMB3_11
 server max protocol = SMB3_11
 server signing = mandatory
 pid directory = $lab/smb/pid
 lock directory = $lab/smb/lock
 state directory = $lab/smb/state
 cache directory = $lab/smb/cache
 private dir = $lab/smb/private
 ncalrpc dir = $lab/smb/lock
 log file = $lab/smb/log.%m
[fixture]
 path = $lab/share
 valid users = bhmountci
 read only = yes
CONF
if [ -n "$long_file_name" ]; then
 sudo tee -a "$lab/smb.conf" >/dev/null <<CONF

[long]
 path = $long_mount
 valid users = bhmountci
 read only = yes
CONF
fi
printf 'lab-only-test-password\nlab-only-test-password\n' | sudo smbpasswd -s -a -c "$lab/smb.conf" bhmountci
sudo smbd -D -s "$lab/smb.conf"
sudo ssh-keygen -A
sudo install -d /run/sshd
sudo tee "$lab/sshd.conf" >/dev/null <<CONF
Port 22222
ListenAddress 127.0.0.1
HostKey /etc/ssh/ssh_host_ed25519_key
PidFile $lab/sshd.pid
PasswordAuthentication yes
KbdInteractiveAuthentication no
UsePAM no
PermitRootLogin no
AllowUsers bhmountci
Subsystem sftp internal-sftp
CONF
sudo /usr/sbin/sshd -f "$lab/sshd.conf"
cleanup(){
 for file in "$lab/smb/pid/smbd.pid" "$lab/sshd.pid"; do
  if sudo test -f "$file"; then sudo kill "$(sudo cat "$file")" 2>/dev/null || true; fi
 done
 if [ -n "$long_mount" ]; then
  if mountpoint -q "$long_mount" 2>/dev/null; then sudo umount "$long_mount" 2>/dev/null || true; fi
  sudo rm -f "$lab/long.img" 2>/dev/null || true
 fi
 if [ -n "$catalog_restore_mode" ] && sudo test -e /var/lib/backuphub/catalog.db; then
  sudo chmod "$catalog_restore_mode" /var/lib/backuphub/catalog.db 2>/dev/null || true
 fi
}
trap cleanup EXIT
sleep 1
await_snapshot(){
 local source_id="$1" job_id="$2" count="$3" consistency="$4" snapshots snap
 call -X POST "$api/backup/jobs/$job_id/run" >/dev/null
 for i in $(seq 1 90); do
  snapshots="$(call "$api/backup/snapshots?source_id=$source_id")"
  snap="$(printf '%s' "$snapshots" | python3 -c 'import json,sys;s=json.load(sys.stdin)["snapshots"];print(s[0]["id"] if len(s)==int(sys.argv[1]) and s[0]["consistency"]==sys.argv[2] else "")' "$count" "$consistency")"
  if [ -n "$snap" ] && call "$api/backup/runs" | python3 -c 'import json,sys;assert any(r["state"]=="completed" and r.get("snapshot_id")==sys.argv[1] for r in json.load(sys.stdin)["runs"])' "$snap" 2>/dev/null; then
   printf '%s\n' "$snap";return
  fi
  sleep 2
 done
 sudo journalctl -u backuphub -u backuphub-remote.service -n 100 --no-pager >&2
 return 1
}
verify_long_snapshot(){
 local snapshot="$1" encoded
 call "$api/backup/snapshots/$snapshot/files?dir=.&limit=20" |
  python3 -c 'import json,sys;files=json.load(sys.stdin)["files"];assert [f["path"] for f in files]==[sys.argv[1]],files' "$long_file_name"
 encoded="$(python3 -c 'import sys,urllib.parse;print(urllib.parse.quote(sys.argv[1],safe=""))' "$long_file_name")"
 call "$api/backup/snapshots/$snapshot/download?mode=single&path=$encoded" | grep -Fx 'long-name-payload'
}
verify_progress(){
 local source_id="$1" snapshot="$2"
 call "$api/backup/runs?source_id=$source_id" | python3 -c '
import json,sys
runs=json.load(sys.stdin)["runs"]
run=next(r for r in runs if r.get("snapshot_id")==sys.argv[1])
progress=run.get("progress")
assert progress and progress.get("version")==1 and progress.get("final") is True and progress.get("outcome")=="completed",run
assert progress.get("source_kind")=="smb" and progress.get("transport")=="staging",progress
phases={phase["key"]:phase for phase in progress["phases"]}
for key in ("prepare","read","restic","verify","publish"):
 assert phases[key]["state"]=="done",phases
assert phases["read"].get("bytes",0)>0 and phases["read"].get("files",0)>=1,phases["read"]
assert phases["restic"].get("bytes",0)>0 and phases["restic"].get("files",0)>=1,phases["restic"]
assert phases["verify"].get("files",0)>=1,phases["verify"]
for phase in progress["phases"]:
 assert phase.get("speed_bps",0)==0 and phase.get("eta_seconds") is None,phase
' "$snapshot"
 call "$api/backup/journal?type=backup&limit=100" | python3 -c '
import json,sys
items=json.load(sys.stdin)["items"]
item=next(x for x in items if x.get("snapshot_id")==sys.argv[1])
progress=item.get("backup_progress")
assert progress and progress.get("final") is True and progress.get("outcome")=="completed",item
' "$snapshot"
}
create_long_staging_backup(){
 local data job
 data="$(python3 -c 'import json;print(json.dumps(dict(name="CI long staging",kind="smb",host="127.0.0.1:14466",share="long",path="data",username="bhmountci",password="lab-only-test-password")))')"
 long_source_id="$(call -d "$data" "$api/backup/sources" | id_of)"
 call -X POST "$api/backup/sources/$long_source_id/check" | python3 -c 'import json,sys;s=json.load(sys.stdin);assert s["access_status"]=="ok",s'
 job="$(python3 -c 'import json,sys;print(json.dumps(dict(name="CI long staging",source_id=sys.argv[1],repository_id="primary",schedule=dict(mode="interval",interval_unit="days",interval_value=7,timezone="UTC",first_run="2099-01-01T02:00"))))' "$long_source_id")"
 long_job_id="$(call -d "$job" "$api/backup/jobs" | id_of)"
 long_snapshot="$(await_snapshot "$long_source_id" "$long_job_id" 1 best_effort)"
 verify_long_snapshot "$long_snapshot"
 verify_progress "$long_source_id" "$long_snapshot"
 echo "Long-name staging snapshot and progress PASS"
}
declare -A old_source old_job old_first old_second
for kind in smb sftp; do
 if [ "$kind" = smb ]; then host=127.0.0.1:14466; share=fixture; path='target dir'
 else host=127.0.0.1:22222; share=''; path="$lab/share/target dir"; fi
 printf 'first version\n' | sudo tee "$lab/share/target dir/payload" >/dev/null
 data="$(python3 -c 'import json,sys;kind,host,share,path=sys.argv[1:];print(json.dumps(dict(name="CI mount "+kind,kind=kind,host=host,share=share,path=path,username="bhmountci",password="lab-only-test-password")))' "$kind" "$host" "$share" "$path")"
 source_id="$(call -d "$data" "$api/backup/sources" | id_of)"
 update="$(printf '%s' "$data" | python3 -c 'import json,sys;s=json.load(sys.stdin);s.update(password="",capture_mode="mount_incremental",full_interval_days=7);print(json.dumps(s))')"
 call -X PUT -d "$update" "$api/backup/sources/$source_id" |
  python3 -c 'import json,sys;s=json.load(sys.stdin);assert s["id"]==sys.argv[1] and s["path"]==sys.argv[2] and s["capture_mode"]=="mount_incremental"' "$source_id" "$path"
 call -X POST "$api/backup/sources/$source_id/check" | python3 -c 'import json,sys;s=json.load(sys.stdin);assert s["access_status"]=="ok",s'
 job="$(python3 -c 'import json,sys;print(json.dumps(dict(name="CI mounted backup",source_id=sys.argv[1],repository_id="primary",schedule=dict(mode="interval",interval_unit="days",interval_value=7,timezone="UTC",first_run="2099-01-01T02:00"))))' "$source_id")"
 job_id="$(call -d "$job" "$api/backup/jobs" | id_of)"
 first="$(await_snapshot "$source_id" "$job_id" 1 best_effort)"
 call "$api/backup/snapshots/$first/download?mode=single&path=payload" | grep -Fx 'first version'
 call "$api/backup/snapshots/$first/files?dir=.&limit=20" |
  python3 -c 'import json,sys;assert [f["path"] for f in json.load(sys.stdin)["files"]]==["payload"]'
 sleep 2
 printf 'second version\n' | sudo tee "$lab/share/target dir/payload" >/dev/null
 second="$(await_snapshot "$source_id" "$job_id" 2 metadata_incremental)"
 call "$api/backup/snapshots/$second/download?mode=single&path=payload" | grep -Fx 'second version'
 call "$api/backup/snapshots/$first/download?mode=single&path=payload" | grep -Fx 'first version'
 # The helper's lease is released after publication, so allow a short
 # scheduling gap between "completed" status and the final close.
 for i in $(seq 1 30); do
  if [ -z "$(sudo find /run/backuphub-remote -mindepth 1 -maxdepth 1 -print -quit)" ]; then break; fi
  sleep 1
 done
 test -z "$(sudo find /run/backuphub-remote -mindepth 1 -maxdepth 1 -print -quit)"
 old_source[$kind]="$source_id"; old_job[$kind]="$job_id"; old_first[$kind]="$first"; old_second[$kind]="$second"
 echo "Packaged systemd mount: $kind PASS"
done

# Only the disposable upgrade runner supplies a candidate DEB.
if [ -n "${BACKUPHUB_UPGRADE_DEB:-}" ]; then
 call "$api/backup/storages/mounts" | python3 -c 'import json,sys;assert isinstance(json.load(sys.stdin)["mounts"],list)'
 for service in backuphub-storage backuphub-remote; do
  sudo systemctl is-active --quiet "$service.socket"
  sudo systemctl is-active --quiet "$service.service"
 done
 previous_version="$(call "$api/health" | python3 -c 'import json,sys;print(json.load(sys.stdin)["version"])')"
 upgrade_retention_source=""; upgrade_retention_job=""; upgrade_retention_run=""
 upgrade_retention_deleted=""; upgrade_retention_kept=""; upgrade_backup_run=""; upgrade_restore_check=""
 long_source_id=""; long_job_id=""; long_snapshot=""
 if [ "$previous_version" = "0.9.3" ]; then
  create_long_staging_backup
  echo "Pre-upgrade 0.9.3 long-name staging snapshot and progress preserved fixture created"
 fi
 if [ "$previous_version" = "0.8.0" ]; then
  # Prepare a real v17 fixture with history and a completed deletion that had
  # no subsequent prune, so the v17 -> v18 upgrade and automatic cleanup are
  # exercised on the candidate package.
  call "$api/system/identity" | python3 -c 'import json,sys;assert json.load(sys.stdin)["schema_version"]==17'
  sudo install -d -m 0755 "$lab/share/retention"
  printf 'retention first\n' | sudo tee "$lab/share/retention/payload" >/dev/null
  data="$(python3 -c 'import json,sys;print(json.dumps(dict(name="CI retention upgrade",kind="local",path=sys.argv[1])))' "$lab/share/retention")"
  upgrade_retention_source="$(call -d "$data" "$api/backup/sources" | id_of)"
  job="$(python3 -c 'import json,sys;print(json.dumps(dict(name="CI retention upgrade",source_id=sys.argv[1],repository_id="primary",schedule=dict(mode="interval",interval_unit="days",interval_value=7,timezone="UTC",first_run="2099-01-01T02:00"))))' "$upgrade_retention_source")"
  upgrade_retention_job="$(call -d "$job" "$api/backup/jobs" | id_of)"
  upgrade_retention_deleted="$(await_snapshot "$upgrade_retention_source" "$upgrade_retention_job" 1 best_effort)"
  sleep 2
  printf 'retention second\n' | sudo tee "$lab/share/retention/payload" >/dev/null
  upgrade_retention_kept="$(await_snapshot "$upgrade_retention_source" "$upgrade_retention_job" 2 best_effort)"
  upgrade_backup_run="$(call "$api/backup/runs?source_id=$upgrade_retention_source" | python3 -c 'import json,sys;print(next(r["id"] for r in json.load(sys.stdin)["runs"] if r.get("snapshot_id")==sys.argv[1]))' "$upgrade_retention_kept")"
  call -X PUT -d '{"enabled":true,"keep_last":1,"daily_days":0,"weekly_weeks":0,"monthly_months":0,"yearly_years":0,"min_age_days":0,"timezone":"UTC","schedule_interval_hours":0}' "$api/backup/jobs/$upgrade_retention_job/retention" |
   python3 -c 'import json,sys;r=json.load(sys.stdin);assert r["policy"]["enabled"] is True,r;assert any(i["snapshot_id"]==sys.argv[1] for i in r["preview"]["delete"]),r' "$upgrade_retention_deleted"
  upgrade_retention_run="$(call -X POST "$api/backup/jobs/$upgrade_retention_job/retention/run" | id_of)"
  retention_state=""
  for i in $(seq 1 90); do
   response="$(call "$api/backup/jobs/$upgrade_retention_job/retention")"
   retention_state="$(printf '%s' "$response" | python3 -c 'import json,sys;r=next((x for x in json.load(sys.stdin)["runs"] if x["id"]==sys.argv[1]),None);print(r["state"] if r else "")' "$upgrade_retention_run")"
   case "$retention_state" in passed) break;; failed|interrupted) printf '%s\n' "$response" >&2; exit 1;; esac
   sleep 2
  done
  test "$retention_state" = passed
  call "$api/backup/jobs/$upgrade_retention_job/retention" |
   python3 -c 'import json,sys;r=next(x for x in json.load(sys.stdin)["runs"] if x["id"]==sys.argv[1]);assert r["state"]=="passed" and r["planned_delete"]==1 and r["deleted_count"]==1,r;assert any(i["snapshot_id"]==sys.argv[2] and i["state"]=="done" for i in r["items"]),r' "$upgrade_retention_run" "$upgrade_retention_deleted"
  call "$api/backup/snapshots?source_id=$upgrade_retention_source" |
   python3 -c 'import json,sys;s=json.load(sys.stdin)["snapshots"];assert [x["id"] for x in s]==[sys.argv[1]],s' "$upgrade_retention_kept"
  call "$api/backup/storages/primary/checks" |
   python3 -c 'import json,sys;p=json.load(sys.stdin).get("prunes",[]);assert not any(x["state"]=="passed" for x in p),p'
  upgrade_restore_check="$(call -X POST "$api/backup/snapshots/$upgrade_retention_kept/restore-checks" | id_of)"
  check_state=""
  for i in $(seq 1 90); do
   response="$(call "$api/backup/snapshots/$upgrade_retention_kept/restore-checks")"
   check_state="$(printf '%s' "$response" | python3 -c 'import json,sys;r=next((x for x in json.load(sys.stdin)["runs"] if x["id"]==sys.argv[1]),None);print(r["state"] if r else "")' "$upgrade_restore_check")"
   case "$check_state" in passed) break;; failed|interrupted) printf '%s\n' "$response" >&2; exit 1;; esac
   sleep 2
  done
  test "$check_state" = passed
 fi
 key_before="$(sudo sha256sum /var/lib/backuphub/master.key)"
 upgrade_log=/tmp/backuphub-upgrade-postinst.log
 if ! sudo dpkg -i "$BACKUPHUB_UPGRADE_DEB" >"$upgrade_log" 2>&1; then
  cat "$upgrade_log" >&2
  echo "Package upgrade failed" >&2
  exit 1
 fi
 cat "$upgrade_log"
 if grep -Eiq 'SQLITE_BUSY|database is locked|administrator check failed|backuphub command failed' "$upgrade_log"; then
  echo "postinst reported an error despite dpkg exit status" >&2
  exit 1
 fi
 if ! grep -Fq 'Administrator configured for /var/lib/backuphub' "$upgrade_log"; then
  echo "postinst did not confirm the configured administrator" >&2
  exit 1
 fi
 if grep -Fq 'Initial administrator setup is still required' "$upgrade_log"; then
  echo "postinst printed first-install setup instructions for an existing administrator" >&2
  exit 1
 fi
 rm -f /tmp/backuphub-upgrade-health.json
 for i in $(seq 1 60); do
  if curl -fksS --max-time 3 "$api/health" >/tmp/backuphub-upgrade-health.json; then break; fi
  sleep 2
 done
 test -s /tmp/backuphub-upgrade-health.json
 expected_version="$(basename "$BACKUPHUB_UPGRADE_DEB" | sed -E 's/^backuphub_(.+)_amd64\.deb$/\1/')"
 python3 -c 'import json,os,sys;h=json.load(open("/tmp/backuphub-upgrade-health.json"));assert h["service"]=="running" and h["version"]==sys.argv[1] and h["build_commit"]==os.environ["GITHUB_SHA"],h' "$expected_version"
 sudo systemctl is-active --quiet backuphub.service
 sudo systemctl is-active --quiet backuphub-storage.socket
 sudo systemctl is-active --quiet backuphub-remote.socket
 test "$key_before" = "$(sudo sha256sum /var/lib/backuphub/master.key)"
 call "$api/system/identity" | python3 -c 'import json,sys;assert json.load(sys.stdin)["schema_version"]==20'
 call "$api/backup/storages/mounts" | python3 -c 'import json,sys;assert isinstance(json.load(sys.stdin)["mounts"],list)'
 if [ -n "$long_snapshot" ]; then
  verify_long_snapshot "$long_snapshot"
  verify_progress "$long_source_id" "$long_snapshot"
  echo "Upgrade $previous_version -> $expected_version: long-name snapshot and progress preserved"
 else
  create_long_staging_backup
  echo "Upgrade $previous_version -> $expected_version: long-name staging and progress PASS"
 fi
 if [ -n "$upgrade_retention_job" ]; then
  # The migration must keep the old journal/history, leave the deleted
  # snapshot gone, seed one upgrade prune, and let the service run it.
  call "$api/backup/journal?type=retention&limit=100" | python3 -c '
import json,sys
items=json.load(sys.stdin)["items"]
r=next((x for x in items if x["id"]==sys.argv[1]),None)
assert r is not None,r
assert r["state"]=="passed" and r["planned_delete"]==1 and r["deleted_count"]==1,r
assert any(i["snapshot_id"]==sys.argv[2] and i["state"]=="done" for i in r.get("items",[])),r
' "$upgrade_retention_run" "$upgrade_retention_deleted"
  call "$api/backup/journal?type=backup&limit=100" | python3 -c '
import json,sys
items=json.load(sys.stdin)["items"]
r=next((x for x in items if x["id"]==sys.argv[1]),None)
assert r is not None,r
assert r["state"]=="passed" and r.get("snapshot_id")==sys.argv[2] and r.get("snapshot_available") is True,r
' "$upgrade_backup_run" "$upgrade_retention_kept"
  call "$api/backup/journal?type=restore&limit=100" | python3 -c '
import json,sys
items=json.load(sys.stdin)["items"]
r=next((x for x in items if x["id"]==sys.argv[1]),None)
assert r is not None,r
assert r["state"]=="passed" and r.get("snapshot_id")==sys.argv[2] and r.get("kind")=="restore" and r.get("snapshot_available") is True,r
' "$upgrade_restore_check" "$upgrade_retention_kept"
  prune_state=""
  for i in $(seq 1 120); do
   response="$(call "$api/backup/journal?type=prune&limit=100")"
   prune_state="$(printf '%s' "$response" | python3 -c 'import json,sys;r=next((x for x in json.load(sys.stdin)["items"] if x.get("origin")=="upgrade" and x.get("retention_run_id")==sys.argv[1]),None);print(r["state"] if r else "")' "$upgrade_retention_run")"
   case "$prune_state" in passed) break;; failed|interrupted) printf '%s\n' "$response" >&2; exit 1;; esac
   sleep 2
  done
  test "$prune_state" = passed
  call "$api/backup/journal?type=prune&limit=100" | python3 -c '
import json,sys
items=json.load(sys.stdin)["items"]
up=[x for x in items if x.get("origin")=="upgrade"]
assert len(up)==1,up
p=up[0]
assert p["state"]=="passed" and p["repository_id"]=="primary" and p.get("retention_run_id")==sys.argv[1],p
assert p.get("reported_blobs") is not None and p["reported_blobs"]>0 and p.get("reported_size"),p
' "$upgrade_retention_run"
  call "$api/backup/jobs/$upgrade_retention_job/retention" | python3 -c '
import json,sys
r=next((x for x in json.load(sys.stdin)["runs"] if x["id"]==sys.argv[1]),None)
assert r is not None,r
assert r["state"]=="passed" and r["deleted_count"]==1 and r.get("prune_run_id") and r.get("prune_state")=="passed" and r.get("prune_origin")=="upgrade",r
assert r.get("prune_reported_blobs",0)>0 and r.get("prune_reported_size"),r
' "$upgrade_retention_run"
  call "$api/backup/snapshots/$upgrade_retention_kept/download?mode=single&path=payload" | grep -Fx 'retention second'
  call "$api/backup/snapshots?source_id=$upgrade_retention_source" |
   python3 -c 'import json,sys;s=json.load(sys.stdin)["snapshots"];assert [x["id"] for x in s]==[sys.argv[1]],s' "$upgrade_retention_kept"
  echo "Upgrade 0.8.0 -> $expected_version: v17->v18->v19->v20 migration, preserved history and automatic upgrade prune PASS"
 fi
 for kind in smb sftp; do
  source_id="${old_source[$kind]}"; job_id="${old_job[$kind]}"
  call "$api/backup/snapshots/${old_first[$kind]}/download?mode=single&path=payload" | grep -Fx 'first version'
  call "$api/backup/snapshots/${old_second[$kind]}/download?mode=single&path=payload" | grep -Fx 'second version'
  # Upgrade from 0.7.x must keep every snapshot and leave retention disabled (retain-all).
  call "$api/backup/jobs/$job_id/retention" | python3 -c 'import json,sys;r=json.load(sys.stdin);assert r["policy"]["enabled"] is False,r;assert r["preview"]["delete"]==[],r'
  call -X POST "$api/backup/sources/$source_id/check" | python3 -c 'import json,sys;assert json.load(sys.stdin)["access_status"]=="ok"'
  sleep 2
  printf 'after upgrade %s\n' "$kind" | sudo tee "$lab/share/target dir/payload" >/dev/null
  third="$(await_snapshot "$source_id" "$job_id" 3 metadata_incremental)"
  call "$api/backup/snapshots/$third/download?mode=single&path=payload" | grep -Fx "after upgrade $kind"
 done
 for service in backuphub-storage backuphub-remote; do
  sudo systemctl is-active --quiet "$service.socket"
  sudo systemctl is-active --quiet "$service.service"
  test "$(systemctl show "$service.service" -p NRestarts --value)" = 0
 done
 echo "Upgrade preserved keys, saved connections, jobs, snapshots and both activated helpers"
 if [ -n "${BACKUPHUB_TEST_POSTINST_RECOVERY:-}" ]; then
  database=/var/lib/backuphub/catalog.db
  catalog_restore_mode="$(sudo stat -c '%a' "$database")"
  sudo chmod 000 "$database"
  fail_log=/tmp/backuphub-postinst-error.log
  if sudo dpkg -i "$BACKUPHUB_UPGRADE_DEB" >"$fail_log" 2>&1; then
   echo "postinst hid a catalog open error" >&2
   exit 1
  fi
  sudo chmod "$catalog_restore_mode" "$database"
  catalog_restore_mode=""
  cat "$fail_log"
  if ! grep -Eiq 'administrator check failed' "$fail_log" || grep -Fq 'No administrator configured' "$fail_log"; then
   echo "postinst did not report the real catalog error distinctly" >&2
   exit 1
  fi
  if sudo systemctl is-active --quiet backuphub.service; then
   echo "service was started despite postinst failure" >&2
   exit 1
  fi
  retry_log=/tmp/backuphub-postinst-retry.log
  if ! sudo dpkg --configure backuphub >"$retry_log" 2>&1; then
   cat "$retry_log" >&2
   exit 1
  fi
  cat "$retry_log"
  if grep -Eiq 'SQLITE_BUSY|database is locked|administrator check failed|backuphub command failed' "$retry_log"; then
   echo "postinst retry reported an error" >&2
   exit 1
  fi
  if ! grep -Fq 'Administrator configured for /var/lib/backuphub' "$retry_log"; then
   echo "postinst retry did not confirm the configured administrator" >&2
   exit 1
  fi
  sudo systemctl is-active --quiet backuphub.service
  sudo systemctl is-active --quiet backuphub-storage.socket
  sudo systemctl is-active --quiet backuphub-remote.socket
  sudo runuser -u backuphub -- /usr/bin/backuphub admin-status -data-dir /var/lib/backuphub | grep -F 'Administrator configured'
  rm -f /tmp/backuphub-upgrade-health.json
  for i in $(seq 1 60); do
   if curl -fksS --max-time 3 "$api/health" >/tmp/backuphub-upgrade-health.json; then break; fi
   sleep 2
  done
  test -s /tmp/backuphub-upgrade-health.json
  python3 -c 'import json,os,sys;h=json.load(open("/tmp/backuphub-upgrade-health.json"));assert h["service"]=="running" and h["version"]==sys.argv[1] and h["build_commit"]==os.environ["GITHUB_SHA"],h' "$expected_version"
  call "$api/backup/snapshots/${old_first[smb]}/download?mode=single&path=payload" | grep -Fx 'first version'
  echo "Postinst real error propagation and configure retry PASS"
 fi
fi
