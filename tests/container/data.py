"""Persistent data with the real control plane: it survives updates, restarts and a new worker process, two versions can use it at once, no other app or build sees it, and an app never starts without data it had. All secrets are generated here."""

import os
import re
import sys
import time

import harness
import real
from harness import Report, http, sh, wait_until
from real import build, call, cancel, deployment, finish, forge, install, reaches, release, serving, start

ROOT = "/var/lib/forge-data"
# Every version adds a row every 20 ms, so an update has two writers for a moment.
SOURCE = r'''
import json, os, sqlite3, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

FILE, VERSION = os.environ["DATA_DIR"] + "/app.db", os.getcwd().split("/")[-2]
errors = []

def database():
    return sqlite3.connect(FILE, timeout=10, isolation_level=None)

setup = database()
setup.execute("PRAGMA journal_mode=WAL")
setup.execute("CREATE TABLE IF NOT EXISTS entries(version TEXT, at REAL)")

def writer():
    connection = database()
    while True:
        try:
            connection.execute("INSERT INTO entries VALUES(?, ?)", (VERSION, time.time()))
        except Exception as error:
            errors.append(repr(error))
        time.sleep(0.02)

threading.Thread(target=writer, daemon=True).start()

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass
    def do_GET(self):
        rows = database().execute("SELECT version, COUNT(*), MIN(at), MAX(at) FROM entries GROUP BY version").fetchall()
        check = database().execute("PRAGMA integrity_check").fetchone()[0]
        mounts = [line.split()[3] for line in open("/proc/self/mounts") if line.split()[1] == os.environ["DATA_DIR"]][-1].split(",")[:4]
        body = {"status": "ok", "rows": {row[0]: row[1:] for row in rows}, "errors": errors, "check": check, "uid": os.getuid(), "mounts": mounts, "files": sorted(os.listdir(os.environ["DATA_DIR"]))}
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps(body).encode())

ThreadingHTTPServer(("0.0.0.0", int(os.environ["PORT"])), Handler).serve_forever()
'''
DATA = ("name: smokeapp\n", "name: smokeapp\ndata: true\n")


def state(number):
    """Asks a deployment about its data."""
    return http(deployment(number).get("target_port", 0)) or {}


def versions(number):
    """Returns the deployments whose rows the app finds."""
    return sorted(int(version) for version in state(number).get("rows", {}))


def volume():
    """Returns the directory of the app's data on this worker, as the command line shows it."""
    code, output = forge("data smokeapp")
    found = re.match(r"(%s/smokeapp/\d+) on test\n" % ROOT, output)
    return found.group(1) if code == 0 and found else ""


report = Report()
harness.make_repo("smokeapp", {"app.py": SOURCE})
harness.make_repo("evil")
install()
control = start()
harness.start()

first = release("smokeapp", data=DATA)
report.check("an app with data runs", reaches(first, "running", "failed") and serving(first), deployment(first).get("status"))
if report.failed:
    sys.exit(finish(report))
path = volume()
owner = os.stat(path).st_uid if path else -1
seen = state(first)
report.check("it runs under the UID of its data", owner >= 2_000_000_000 and seen.get("uid") == owner, owner)
report.check("only that UID can enter the directory", path and os.stat(path).st_mode & 0o777 == 0o700 and os.stat(os.path.dirname(path)).st_uid == 0)
report.check("devices and set-UID files do not work there", all(flag in seen.get("mounts", []) for flag in ("nosuid", "nodev")), seen.get("mounts"))

# This build looks for the data and tries to change it.
second = release("smokeapp", data=DATA, build=build("(ls -A %s; touch %s/from-build; id -u) 2>&1 | tee probe" % (ROOT, ROOT)))
wait_until(lambda: deployment(second).get("status") in ("running", "failed"), 60)
time.sleep(0.5)
seen = state(second)
rows = seen.get("rows", {})
report.check("the next version finds the data", versions(second) == [first, second], versions(second))
report.check("both versions wrote at the same time and lost nothing", rows and rows[str(first)][2] > rows[str(second)][1] and seen["check"] == "ok" and not seen["errors"],
             "%.1f s together, %s" % (rows[str(first)][2] - rows[str(second)][1] if len(rows) == 2 else 0, seen.get("errors")))
code, output = forge("logs %d" % second)
report.check("a build neither sees nor changes the data", output.count("Permission denied") == 2 and "from-build" not in seen.get("files", ["from-build"]), output[-300:])

other = release("evil")
report.check("an app without data runs beside it", reaches(other, "running", "failed") and serving(other))
probe = http(deployment(other)["target_port"], "/probe?pid=1&agent=1&tree=%s" % path) or {}
report.check("it can neither read nor write the data", all(str(probe.get("%s other app's %s" % what)).startswith("blocked") for what in (("read", "file"), ("write", "tree"))), probe)
report.check("it has no DATA_DIR", "DATA_DIR" not in probe.get("env", ["DATA_DIR"]))

sh("systemctl restart forge-launcher forge-agent", check=True)
restarted = time.time()
report.check("the app comes back with its data after a restart of the worker", wait_until(lambda: serving(second) and versions(second) == [first, second], 100), "%.0f s" % (time.time() - restarted))

report.check("stopping the app keeps the data", cancel(second) in (200, 202) and reaches(second, "stopped") and os.path.exists(path + "/app.db"))
os.rename(path, path + ".away")
call("/api/v1/deployments/%d/retry" % second, method="POST", body={})
reaches(second, "failed")
failure = deployment(second)
report.check("the app does not start when its data is missing", failure.get("status") == "failed" and "is missing" in failure.get("health_reason", "") and not os.path.exists(path), failure.get("health_reason"))
cancel(second)
reaches(second, "stopped")
os.rename(path + ".away", path)
call("/api/v1/deployments/%d/retry" % second, method="POST", body={})
report.check("it starts once the data is back", reaches(second, "running") and versions(second) == [first, second], deployment(second).get("status"))

report.check("data in use cannot be forgotten", forge("data forget smokeapp")[0] == 1)
cancel(second)
reaches(second, "stopped")
code, output = forge("data forget smokeapp")
report.check("the data can be forgotten after a stop", code == 0 and path in output, output)
third = release("smokeapp", data=DATA)
report.check("the next version starts with empty data", reaches(third, "running", "failed", timeout=150) and versions(third) == [third] and volume() not in ("", path), versions(third))
report.check("the old files are still there", os.path.getsize(path + "/app.db") > 0)

# The steps of docs/operations.md for a backup that moves to another number.
cancel(third)
reaches(third, "stopped")
new = volume()
sh("""set -e
cd /root
tar --numeric-owner -C {root} -czf APP.tar.gz smokeapp/{old}
install -d -m 0700 /root/restore
tar --numeric-owner -C /root/restore -xzf APP.tar.gz
chown -hR {owner}:{owner} /root/restore/smokeapp/{old}
mv {new} {new}.replaced
mv /root/restore/smokeapp/{old} {new}""".format(root=ROOT, old=os.path.basename(path), new=new, owner=2_000_000_000 + int(os.path.basename(new))), check=True)
call("/api/v1/deployments/%d/retry" % third, method="POST", body={})
report.check("the documented steps bring back a backup under the new number", reaches(third, "running", "failed") and versions(third) == [first, second, third], versions(third))
sys.exit(finish(report))
