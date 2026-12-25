"""Upgrades an installation of the last release to this build, control plane first and worker second, as docs/operations.md describes. All secrets are generated here."""

import signal
import sqlite3
import sys
import time

import harness
from harness import STAGE, Report, sh, uid_processes, wait_until
from real import MANIFEST, SECRET, build, call, cancel, deployment, finish, install, reaches, release, serving, start


def version():
    """Returns the version that the installed control plane reports."""
    return sh("/usr/local/bin/forge-control-plane --version")


def has_secret(number):
    """Tells whether a running app has the stored secret in its environment."""
    return any(("PROBE_SECRET=" + SECRET).encode() in open("/proc/%s/environ" % pid, "rb").read().split(b"\0") for pid in uid_processes(number))


def restart(control):
    """Stops the control plane and starts the installed binary."""
    control.send_signal(signal.SIGTERM)
    assert control.wait(15) == 0
    return start()


report = Report()
for name in ("smokeapp", "evil"):
    harness.make_repo(name, {"forge.yaml": MANIFEST})
install(STAGE + "/old")
control = start()
harness.start()
old_version = version()
report.check("the installation starts with the published release", "v3.0.0" in old_version, old_version)
report.check("a secret is stored", call("/api/v1/apps/smokeapp/secrets/PROBE_SECRET", {"value": SECRET, "repo": "local/smokeapp"}, method="PUT")[0] == 200)
app = release("smokeapp")
reaches(app, "running")
stopped = release("evil")
reaches(stopped, "running")
cancel(stopped)
report.check("one app runs and one is stopped", serving(app) and has_secret(app) and reaches(stopped, "stopped", timeout=20))
before = uid_processes(app)

# The control plane first. Its new binary has to work with the old worker until that is upgraded too.
sh("install -m 0755 %s/bin/forge-control-plane /usr/local/bin/" % STAGE, check=True)
control = restart(control)
report.check("the new control plane runs", version() != old_version and call("/healthz")[0] == 200, version())
report.check("the app was not restarted", serving(app) and uid_processes(app) == before)
report.check("the stopped app stays stopped", deployment(stopped).get("status") == "stopped")
mixed = release("smokeapp", build=build("true"))
report.check("the old worker runs a new version", reaches(mixed, "running") and serving(mixed) and has_secret(mixed), deployment(mixed).get("status"))
report.check("it replaces the old one", reaches(app, "stopped", timeout=20) and not uid_processes(app))

# Then the worker. Its apps stop with the launcher and are started again by the control plane.
sh("systemctl stop forge-agent forge-launcher", check=True)
down = time.time()
harness.install_release()
harness.start()
report.check("apps stop with the launcher", not uid_processes(mixed))
report.check("the app is back after the worker upgrade", wait_until(lambda: uid_processes(mixed) and serving(mixed), 110), "%.0f s" % (time.time() - down))
report.check("it has its secret", has_secret(mixed))
report.check("the stopped app is still stopped", deployment(stopped).get("status") == "stopped" and not uid_processes(stopped))
last = release("evil")
report.check("the new worker runs a new app", reaches(last, "running") and serving(last), deployment(last).get("status"))
control.send_signal(signal.SIGTERM)
control.wait(15)
with sqlite3.connect("/srv/control/forge.db") as connection:
    report.check("the database is intact", connection.execute("PRAGMA integrity_check").fetchone()[0] == "ok" and not connection.execute("PRAGMA foreign_key_check").fetchall())
    report.check("no deployment was lost", [row[0] for row in connection.execute("SELECT id FROM deployments ORDER BY id")] == [app, stopped, mixed, last])
sys.exit(finish(report))
