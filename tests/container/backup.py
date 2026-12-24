"""Checks the backup job and the restore steps of docs/operations.md with the real control plane: a restored database must not collide with apps that were deployed after the backup."""

import glob
import os
import shutil
import sys
import time

import harness
from harness import Report, http, sh, uid_processes, wait_until
from real import MANIFEST, call, deployment, finish, install, push, reaches, start, webhook_secret

DATABASE = "/srv/control/forge.db"
BACKUPS = "/var/backups/forge"


def release():
    """Pushes a new version of the app and returns the ID of its deployment."""
    commit = harness.commit("smokeapp", {"forge.yaml": MANIFEST, "version": str(time.time())})
    code = push(commit, webhook_secret("smokeapp"))
    assert 200 <= code < 300, code
    return deployment()["id"]


def serving(number):
    """Tells whether a deployment is running and answers."""
    current = deployment(number)
    return current.get("status") == "running" and (http(current["target_port"]) or {}).get("status") == "ok"


def backup():
    """Runs the job and returns whether it succeeded and the files that exist afterwards."""
    ok = os.system("systemctl start forge-backup 2>/dev/null") == 0
    return ok, set(os.listdir(BACKUPS))


report = Report()
harness.make_repo("smokeapp")
install()
sh("install -d -o forge -g forge -m 0700 /var/lib/forge %s" % BACKUPS, check=True)
shutil.copy("/forge-test/ansible/forge-backup", "/usr/local/bin/")
for unit in ("forge-backup.service", "forge-backup.timer"):
    shutil.copy("/forge-test/ansible/" + unit, "/etc/systemd/system/")
harness.override("forge-backup", "test", "Environment=FORGE_DB_PATH=%s\nReadWritePaths=/srv/control" % DATABASE)

ok, files = backup()
report.check("without a database the job fails and leaves nothing", not ok and not files and not os.path.exists(DATABASE), files)
report.check("the timer has a next run", os.system("systemctl enable -q --now forge-backup.timer") == 0 and "forge-backup" in sh("systemctl list-timers --no-pager"))

control = start()
harness.start()
first = release()
report.check("the first version runs", reaches(first, "running", timeout=120) and serving(first), deployment(first).get("status"))

old = BACKUPS + "/forge-20200101T000000Z.db.gz"
open(old, "w").close()
os.utime(old, (1, 1))
ok, files = backup()
saved = files - {os.path.basename(old)}
report.check("a backup is taken while the control plane runs", ok and len(saved) == 1, files)
report.check("an expired backup is removed", os.path.basename(old) not in files)
copy = "%s/%s" % (BACKUPS, "".join(saved))
report.check("only the control plane's user can read it", oct(os.stat(copy).st_mode & 0o777) == "0o600" and sh("stat -c %U " + copy).strip() == "forge")

second = release()
report.check("a version after the backup runs", reaches(second, "running", timeout=120) and reaches(first, "stopped", timeout=30))

# The steps of docs/operations.md.
control.terminate()
control.wait(20)
sh("systemctl stop forge-agent forge-launcher", check=True)
sh("rm -rf /var/lib/forge-apps/*", check=True)
sh("rm -f {0} {0}-wal {0}-shm && gunzip -c {1} > {0} && chown forge:forge {0} && chmod 600 {0}".format(DATABASE, copy), check=True)
control = start()
sh("systemctl start forge-launcher forge-agent", check=True)
restored = time.time()

report.check("the restored database does not know the later version", deployment(second) == {})
report.check("nothing of the later version still runs", not uid_processes(second))
report.check("the app of the backup is started again", wait_until(lambda: serving(first), 200), "%.0f s, %s" % (time.time() - restored, deployment(first).get("status")))
again = release()
report.check("a new version gets the number of the lost one and runs", again == second and reaches(again, "running", timeout=120) and serving(again), again)

control.terminate()
control.wait(20)
sh("rm -f %s-wal %s-shm" % (DATABASE, DATABASE))
with open(DATABASE, "r+b") as handle:
    handle.seek(8192)
    handle.write(b"\xff" * 16384)
before = set(os.listdir(BACKUPS))
ok, files = backup()
report.check("a damaged database does not become a backup", not ok and files == before and glob.glob(BACKUPS + "/.new*") == [], files ^ before)
sys.exit(finish(report))
