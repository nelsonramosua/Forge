"""Checks that the stored state follows reality with the real control plane: updates, cancels, a killed agent, a killed control plane and a crashed app. No step may disturb the version that is already serving."""

import os
import signal
import sys
import time

import harness
from harness import Report, http, main_pid, sh, uid_processes, wait_until
from real import MANIFEST, call, deployment, finish, install, push, reaches, start, webhook_secret


def release(app, **changes):
    """Commits a changed manifest, pushes it and returns the ID of the new deployment."""
    text = MANIFEST.replace("smokeapp", app)
    for old, new in changes.values():
        assert old in text
        text = text.replace(old, new)
    code = push(harness.commit(app, {"forge.yaml": text, "version": str(time.time())}), webhook_secret(app), app)
    assert 200 <= code < 300, code
    return deployment()["id"]


def build(command):
    """Replaces the build command."""
    return ("python3 -m venv .venv\n", "python3 -m venv .venv\n    - %s\n" % command)


def cancel(number):
    """Stops a deployment and returns the status code."""
    return call("/api/v1/deployments/%d" % number, method="DELETE")[0]


def serving(number):
    """Tells whether a deployment is running and answers."""
    current = deployment(number)
    return current.get("status") == "running" and (http(current["target_port"]) or {}).get("status") == "ok"


report = Report()
for name in ("smokeapp", "evil"):
    harness.make_repo(name)
install()
control = start()
harness.start()

first = release("smokeapp")
report.check("the first version runs", reaches(first, "running") and serving(first), deployment(first).get("status"))
second = release("smokeapp")
report.check("an update runs and the old version is stopped", reaches(second, "running") and serving(second) and reaches(first, "stopped", timeout=20))
report.check("the old version leaves no process", not uid_processes(first))

crashed = release("evil")
report.check("another app runs", reaches(crashed, "running"))
sh("kill -9 %s" % " ".join(uid_processes(crashed)), check=True)
crash_time = time.time()

slow = release("smokeapp", build=build("sleep 300"))
report.check("a long build starts", wait_until(lambda: sh("pgrep -u %d -x sleep" % (1_000_000_000 + slow)), 120))
os.kill(main_pid("forge-agent"), signal.SIGKILL)
killed = time.time()
report.check("work of a killed agent fails as soon as the agent is back", reaches(slow, "failed", timeout=20), "%.1f s" % (time.time() - killed))
report.check("its build is stopped", wait_until(lambda: not uid_processes(slow), 20))
cancel(slow)
report.check("a failed deployment can be stopped for good", reaches(slow, "stopped", timeout=10))

starting = release("smokeapp", health=("path: /health", "path: /slow"), retries=("retries: 10", "retries: 5"))
report.check("an app starts and is checked", reaches(starting, "deploying", timeout=120) and wait_until(lambda: uid_processes(starting), 10))
code = cancel(starting)
report.check("a deployment can be cancelled while its app starts", code == 202, code)
report.check("the cancelled app is stopped", reaches(starting, "stopped", timeout=30) and not uid_processes(starting), deployment(starting).get("status"))
report.check("the running version was not disturbed", serving(second))

report.check("a crashed app is noticed and started again", wait_until(lambda: serving(crashed) and uid_processes(crashed), 110), "%.0f s" % (time.time() - crash_time))

last = release("smokeapp", build=build("sleep 4"))
wait_until(lambda: sh("pgrep -u %d -x sleep" % (1_000_000_000 + last)), 30)
control.kill()
control.wait()
time.sleep(6)
report.check("apps keep serving without the control plane", bool(uid_processes(second)) and bool(uid_processes(crashed)))
control = start()
report.check("a build that ended meanwhile is not lost", reaches(last, "running", timeout=40) and serving(last), deployment(last).get("status"))
report.check("it replaces the previous version", reaches(second, "stopped", timeout=20) and not uid_processes(second))
report.check("nothing that was stopped came back", [deployment(number).get("status") for number in (first, second, slow, starting)] == ["stopped"] * 4)
control.send_signal(signal.SIGTERM)
report.check("the control plane stops cleanly", control.wait(15) == 0)
sys.exit(finish(report))
