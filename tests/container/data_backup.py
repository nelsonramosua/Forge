"""The backup job for persistent data: consistent copies of a database that is being written, short pauses, hostile files, interrupted runs, expiry, and a restore. All data is fake."""

import glob
import os
import re
import shutil
import sqlite3
import sys
import tarfile
import time

import harness
from harness import ControlPlane, Report, http, sh, wait_until

DIR, ROOT = "/var/backups/forge-data", "/var/lib/forge-data"
METRICS = "/var/lib/forge-data-backup/metrics"
VOLUME = 4242
OWNER = 2_000_000_000 + VOLUME
# Adds a row to two tables in every transaction, so a copy taken in the middle would not add up. It also measures the longest time without a commit, which includes waiting for a busy disk.
SOURCE = r'''
import ctypes, json, os, sqlite3, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

os.chdir(os.environ["DATA_DIR"])
ctypes.CDLL(None).prctl(4, 0, 0, 0, 0)  # Not dumpable, as some servers are.
setup = sqlite3.connect("app.db", isolation_level=None)
setup.execute("PRAGMA journal_mode=WAL")
setup.executescript("CREATE TABLE IF NOT EXISTS a(n INTEGER, pad TEXT); CREATE TABLE IF NOT EXISTS b(n INTEGER, pad TEXT);")
state = {"status": "ok", "rows": setup.execute("SELECT COUNT(*) FROM a").fetchone()[0], "longest": 0}

def writer():
    connection, last = sqlite3.connect("app.db", isolation_level=None), time.monotonic()
    while True:
        connection.execute("BEGIN IMMEDIATE")
        for table in "ab":
            connection.execute("INSERT INTO %s VALUES(?, ?)" % table, (state["rows"], "x" * 2000))
        connection.execute("COMMIT")
        state["rows"] += 1
        now = time.monotonic()
        state["longest"], last = max(state["longest"], now - last), now
        time.sleep(0.002)

threading.Thread(target=writer, daemon=True).start()

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass
    def do_GET(self):
        body = dict(state)
        if self.path == "/reset":
            state["longest"] = 0
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps(body).encode())

ThreadingHTTPServer(("0.0.0.0", int(os.environ["PORT"])), Handler).serve_forever()
'''


def run():
    """Runs the job in a second of its own, because archives are named by the second, and returns whether it succeeded."""
    time.sleep(1.1)
    return os.system("systemctl start forge-data-backup 2>/dev/null") == 0


def archives(app="alpha"):
    """Returns the archives of an app, oldest first."""
    return sorted(glob.glob("%s/%s/*.tar.gz" % (DIR, app)))


def totals(directory):
    """Opens a restored database and returns its integrity and the number of rows of both tables."""
    with sqlite3.connect(directory + "/app.db") as connection:
        return [connection.execute(query).fetchone()[0] for query in ("PRAGMA integrity_check", "SELECT COUNT(*) FROM a", "SELECT COUNT(*) FROM b")]


def app(path="/health"):
    """Returns the state of the app."""
    return http(21001, path) or {}


def paused():
    """Tells whether any app is paused."""
    return "1" in sh("cat /sys/fs/cgroup/system.slice/forge-launcher.service/app-*/cgroup.freeze").split()


report = Report()
harness.install()
harness.make_repo("alpha", {"app.py": SOURCE})
for name in ("forge-data-backup", "forge-data-backup.service", "forge-data-backup.timer"):
    shutil.copy("/forge-test/ansible/" + name, "/etc/systemd/system/" if "." in name else "/usr/local/bin/")
sh("install -d -m 0755 %s && install -d -m 0700 %s && systemctl daemon-reload" % (ROOT, DIR), check=True)
report.check("the job succeeds before any app has data", run() and not archives())

control = ControlPlane()
harness.start()
control.run("build", "alpha", 1, volume=VOLUME, new_volume=True)
started = control.run("run", "alpha", 1, volume=VOLUME, new_volume=True)
report.check("an app that writes all the time runs", started.get("status") == "succeeded", started.get("message", ""))
path = "%s/alpha/%d" % (ROOT, VOLUME)
sh("yes forge | head -c 200M > {0}/large && chown {1}:{1} {0}/large".format(path, OWNER), check=True)
wait_until(lambda: app().get("rows", 0) > 200)

results, pauses = [], []
for number in range(3):
    before = app("/reset").get("rows", 0)
    ok = run()
    after = app()
    pauses.append(after.get("longest", 99))
    target = "/srv/restore%d" % number
    os.makedirs(target)
    sh("tar --numeric-owner -C %s -xzf %s" % (target, archives()[-1]), check=True)
    integrity, first, second = totals("%s/alpha/%d" % (target, VOLUME))
    results.append(ok and integrity == "ok" and first == second and before <= first <= after.get("rows", 0) + 1)
report.check("three copies taken during writes are complete and consistent", results == [True] * 3, results)
stated = [int(value) for value in re.findall(r"paused for (\d+) ms", sh("journalctl -u forge-data-backup -o cat --no-pager"))]
report.check("the pauses for 200 MiB are short", len(stated) == 3 and max(stated) < 2000, "paused %s ms, longest time without a commit %s ms" % (stated, [int(1000 * pause) for pause in pauses]))
report.check("the app goes on afterwards", not paused() and wait_until(lambda: app().get("rows", 0) > after["rows"]))
report.check("only root can read the archives", os.stat(DIR).st_mode & 0o777 == 0o700 and os.stat(archives()[0]).st_mode & 0o077 == 0)
report.check("the exporter gets the result", "forge_data_backup_failed 0\n" in open(METRICS).read() and os.stat(METRICS).st_mode & 0o004)

# What the app could leave in its directory.
os.symlink("/etc/shadow", path + "/link")
os.symlink("/etc", path + "/directory")
sh("mkfifo {0}/fifo && truncate -s 1T {0}/sparse && touch '{0}/--checkpoint-action=exec=touch pwned' && chown -h {1}:{1} {0}/*".format(path, OWNER), check=True)
report.check("links, pipes, huge sparse files and odd names do no harm", run())
with tarfile.open(archives()[-1]) as archive:
    members = {member.name.split("/", 2)[-1]: member for member in archive.getmembers()}
report.check("links are stored as links", all(name in members and members[name].issym() for name in ("link", "directory")) and not any(name.startswith("directory/") for name in members), sorted(members))
os.remove(path + "/sparse")

other = ROOT + "/beta/77"
os.makedirs(other)
open(other + "/private", "w").close()
os.chmod(other + "/private", 0)
os.chown(other, 2_000_000_077, 2_000_000_077)
count = len(archives())
report.check("one app whose files cannot be read fails alone", not run() and len(archives()) == count + 1 and not archives("beta") and "forge_data_backup_failed 1\n" in open(METRICS).read())
os.rename(ROOT + "/beta", "/srv/beta")

harness.override("forge-data-backup", "test", "Environment=FORGE_DATA_BACKUP_PAUSE=0.02")
count = len(archives())
report.check("a copy that takes too long is given up", not run() and len(archives()) == count and not paused() and app().get("status") == "ok")
harness.override("forge-data-backup", "test", "Environment=FORGE_DATA_BACKUP_PAUSE=60")
sh("cat {0}/large {0}/large {0}/large {0}/large {0}/large > {0}/larger; chown {1}:{1} {0}/larger".format(path, OWNER), check=True)
sh("systemctl start --no-block forge-data-backup")
seen = wait_until(paused, 40)
sh("systemctl kill -s KILL forge-data-backup")
report.check("a killed job leaves no app paused", seen and wait_until(lambda: not paused(), 5) and wait_until(lambda: app().get("status") == "ok", 5), seen)
harness.restore("forge-data-backup", "test")
os.remove(path + "/larger")

old = archives()
for name in old:
    os.utime(name, (1, 1))
control.stop("alpha", 1)
report.check("a stopped app is backed up too, and old archives expire", run() and len(archives()) == 1 and archives()[0] not in old, archives())
os.utime(archives()[0], (1, 1))
os.rename(path, "/srv/gone")
report.check("the last archive is kept when the data is gone", run() and len(archives()) == 1)

sh("tar --numeric-owner -C %s -xzf %s" % (ROOT, archives()[0]), check=True)
control.run("build", "alpha", 2, volume=VOLUME, new_volume=False)
again = control.run("run", "alpha", 2, volume=VOLUME, new_volume=False)
report.check("an app starts from a restored archive", again.get("status") == "succeeded" and totals(path)[0] == "ok", again.get("message", ""))
if report.failed:
    print(sh("journalctl -u forge-data-backup -u forge-launcher -n 40 -o cat --no-pager"))
sys.exit(report.finish())
