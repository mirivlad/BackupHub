#!/bin/bash
set -euo pipefail
# All accounts, shares and mount leases below are disposable container fixtures.
test -f /.dockerenv
test -x /lab/backuphub
test -x /lab/backup.test
useradd -m backuphub
useradd -m bhfixture
printf 'bhfixture:lab-only-test-password\n' | chpasswd
mkdir -p /run/samba /run/sshd /run/backuphub-remote
chgrp backuphub /run/backuphub-remote
chmod 0710 /run/backuphub-remote
for name in smb3 smb2 smb20 sftp; do
 dir="/tmp/bh-mount-$name"
 install -d -m 0755 "$dir"
 install -d -o backuphub -g backuphub -m 0755 "$dir/target dir"
 printf 'not part of source\n' > "$dir/outside"
done
for spec in '1446 smb3 SMB3_11 SMB3_11' '1447 smb2 SMB2_02 SMB2_10' '1448 smb20 SMB2_02 SMB2_02'; do
 read -r port name min max <<< "$spec"
 dir=/tmp/samba-$port
 install -d "$dir"/{pid,lock,state,cache,private}
 cat > "$dir/smb.conf" <<CONF
[global]
 workgroup = WORKGROUP
 security = user
 interfaces = lo
 bind interfaces only = yes
 smb ports = $port
 server min protocol = $min
 server max protocol = $max
 server signing = mandatory
 log file = $dir/log.%m
 pid directory = $dir/pid
 lock directory = $dir/lock
 state directory = $dir/state
 cache directory = $dir/cache
 ncalrpc dir = $dir/lock
 private dir = $dir/private
[fixture]
 path = /tmp/bh-mount-$name
 valid users = bhfixture
 read only = yes
CONF
 if [ "$name" = smb20 ]; then
  install -d -o backuphub -g backuphub -m 0755 "/tmp/bh-mount-$name/Документы"
  sed -i "s/\[fixture\]/[общ]/" "$dir/smb.conf"
 fi
 printf 'lab-only-test-password\nlab-only-test-password\n' | smbpasswd -s -a -c "$dir/smb.conf" bhfixture
 smbd -D -s "$dir/smb.conf"
done
# Add a passphrase-protected key fixture without changing the password source.
install -d -o bhfixture -g bhfixture -m 0700 /home/bhfixture/.ssh
ssh-keygen -q -t ed25519 -N lab-passphrase -f /tmp/bh-mount-key
install -o bhfixture -g bhfixture -m 0600 /tmp/bh-mount-key.pub /home/bhfixture/.ssh/authorized_keys
chown backuphub:backuphub /tmp/bh-mount-key
/usr/sbin/sshd -p 2222 -o ListenAddress=127.0.0.1 -o PasswordAuthentication=yes -o UsePAM=no -o PidFile=/tmp/sshd.pid
python3 /lab/mount-activate.py &
helper=$!
trap 'kill "$helper" 2>/dev/null || true; wait "$helper" || true' EXIT
for n in {1..100}; do test -S /run/backuphub-remote.sock && break; sleep .1; done
test -S /run/backuphub-remote.sock
export BACKUPHUB_RESTIC_REQUIRED=1 BACKUPHUB_TEST_MOUNT_HELPER=1
runuser -u backuphub -- /lab/backup.test -test.v -test.run 'TestRealMountedBackupHubSources|TestRealRemoteMountLeaseAndKey'
if find /run/backuphub-remote -mindepth 1 -maxdepth 1 -print -quit | grep -q .; then
 echo "fixture left mount or secret files"; exit 1
fi
