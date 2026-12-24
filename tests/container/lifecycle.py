"""Limits, logs, stop and restarts, observed from the host side of real units."""

import os
import signal
import sys
import time

import harness
from harness import APPS, Report, app_pid, http, main_pid, sh, uid_processes, wait_until

CGROUP = "/sys/fs/cgroup/system.slice/forge-launcher.service/app-%d/"


def cgroup(deployment, name):
    """Reads one cgroup file of a deployment."""
    return open(CGROUP % deployment + name).read().strip()


def counter(deployment, name, key):
    """Reads one value from a keyed cgroup file."""
    return int(dict(line.split() for line in cgroup(deployment, name).splitlines())[key])


def deploy(app, deployment, **overrides):
    """Builds and runs an app; returns the completion of the run task."""
    built = control.run("build", app, deployment)
    return control.run("run", app, deployment, **overrides) if built.get("status") == "succeeded" else built


def succeeded(result):
    """Returns the arguments for a check that a task succeeded."""
    return result.get("status") == "succeeded", result.get("message", "timeout")


report = Report()
harness.install()
for app in ("alpha", "beta"):
    harness.make_repo(app)
control = harness.ControlPlane()
harness.start()

# The stubborn child leaves the session and ignores SIGTERM, so only a cgroup-wide kill removes it.
STUBBORN = "setsid sh -c 'trap \"\" TERM; while :; do sleep 1; done' & exec python3 app.py"
report.check("alpha starts", *succeeded(deploy("alpha", 1, run_command=STUBBORN)))
report.check("beta starts", *succeeded(deploy("beta", 2)))
alpha = app_pid("alpha", 1)

for name, expected in (
    ("memory.max", str(64 << 20)), ("memory.swap.max", "0"), ("memory.oom.group", "1"), ("cpu.max", "20000 100000"), ("pids.max", "512"),
):
    value = cgroup(1, name)
    report.check("cgroup %s" % name, value == expected, value)
status = open("/proc/%d/status" % alpha).read()
fields = {line.split(":")[0]: line.split(":")[1].split() for line in status.splitlines()}
report.check("app runs under its own UID", set(fields["Uid"]) == {"1000000001"}, fields["Uid"][0])
report.check("app has no groups or capabilities", not fields["Groups"] and all(int(fields[c][0], 16) == 0 for c in ("CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb")))
report.check("app has no_new_privs", fields["NoNewPrivs"] == ["1"])

before, started = counter(1, "cpu.stat", "usage_usec"), time.time()
http(21001, "/burn")
share = (counter(1, "cpu.stat", "usage_usec") - before) / 1e6 / (time.time() - started)
report.check("cpu use stays near 0.2 cores", share < 0.3 and counter(1, "cpu.stat", "nr_throttled") > 0, "%.2f cores" % share)

report.check("beta exceeding its memory gets no answer", http(21002, "/hog") is None)
report.check("beta was killed", wait_until(lambda: not uid_processes(2)))
report.check("the kernel counted an OOM kill", counter(2, "memory.events", "oom_kill") > 0, cgroup(2, "memory.events").replace("\n", ", "))
report.check("alpha is unaffected", app_pid("alpha", 1) == alpha and http(21001) is not None)

failed = deploy("beta", 3, run_command="echo LAST-WORDS; exit 7")
report.check("an app that exits fails at once", failed.get("message") == "app exited with status 7", failed.get("message", "timeout"))
report.check("its last output is reported", any("LAST-WORDS" in message for _, message in control.events))
squatted = deploy("beta", 3, run_command="sleep 0.5", port=21001)
report.check("another app answering on the port does not count", squatted.get("message") == "app exited with status 0", squatted.get("message", "timeout"))

control.accept_events.clear()
started = time.time()
answered = http(21001, "/log?kib=4096")
elapsed = time.time() - started
healthy = http(21001) is not None
control.accept_events.set()
report.check("4 MiB of logs do not block an app while the control plane hangs", answered is not None and healthy, "%.1fs" % elapsed)
report.check("dropped output is reported", wait_until(lambda: any("bytes of app output were dropped" in m for _, m in control.events), 40))

sh("systemctl restart forge-agent", check=True)
report.check("alpha survives an agent restart", app_pid("alpha", 1) == alpha and http(21001) is not None)
seen = len(control.events)
http(21001, "/log?kib=1")
report.check("logs flow again after an agent restart", wait_until(lambda: any("xxxx" in m for _, m in control.events[seen:])))

processes = uid_processes(1)
stopped = control.stop("alpha", 1)
report.check("stop succeeds", *succeeded(stopped))
report.check("stop leaves no process", len(processes) >= 3 and not uid_processes(1), "%d before" % len(processes))
report.check("stop removes tree and cgroup", not os.path.exists(APPS + "/alpha") and not os.path.exists(CGROUP % 1))
report.check("stopping again succeeds", *succeeded(control.stop("alpha", 1)))

for how in ("restart", "SIGKILL"):
    report.check("alpha starts before launcher %s" % how, *succeeded(deploy("alpha", 4, run_command=STUBBORN)))
    old, agent = main_pid("forge-launcher"), main_pid("forge-agent")
    if how == "restart":
        sh("systemctl restart forge-launcher", check=True)
    else:
        os.kill(old, signal.SIGKILL)
    back = wait_until(lambda: main_pid("forge-launcher") not in (0, old) and sh("systemctl is-active forge-launcher") == "active", 15)
    report.check("launcher %s: comes back" % how, back)
    report.check("launcher %s: no app process is left" % how, not uid_processes(4), " ".join(uid_processes(4)))
    report.check("launcher %s: agent keeps running" % how, main_pid("forge-agent") == agent)
    report.check("launcher %s: the deployment can be rebuilt" % how, *succeeded(deploy("alpha", 4)))
sys.exit(report.finish())
