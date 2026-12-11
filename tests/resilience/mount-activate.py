"""Mimic systemd's single Unix listening FD in a disposable connector lab."""
import grp
import os
import socket

assert os.path.exists("/.dockerenv")
sock = socket.socket(socket.AF_UNIX)
sock.bind("/run/backuphub-remote.sock")
sock.listen()
os.chown("/run/backuphub-remote.sock", 0, grp.getgrnam("backuphub").gr_gid)
os.chmod("/run/backuphub-remote.sock", 0o660)
if sock.fileno() != 3:
    os.dup2(sock.fileno(), 3)
os.set_inheritable(3, True)
os.environ.update(LISTEN_FDS="1", LISTEN_PID=str(os.getpid()))
# Approximate the packaged helper's UID/GID, capability bounding set and NNP.
# Full systemd mount namespace propagation is covered by the DEB smoke test.
os.execv("/usr/bin/setpriv", [
    "setpriv", "--regid=backuphub", "--clear-groups", "--no-new-privs",
    "--bounding-set=-all,+sys_admin,+dac_override,+dac_read_search,+setuid,+setgid",
    "/lab/backuphub", "remote-mount-helper",
])
