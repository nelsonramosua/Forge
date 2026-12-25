"""Builds run in the launcher: limits, timeout, output and what is left when the agent disappears."""

import os
import signal
import sys
import time

import harness
from harness import APPS, REPOS, Report, http, main_pid, sh, uid_processes, wait_until

CGROUP = "/sys/fs/cgroup/system.slice/forge-launcher.service/app-%d/"
TIMEOUT = 6
STUBBORN = "setsid sh -c 'trap \"\" TERM; while :; do sleep 1; done' & trap '' TERM; while :; do sleep 1; done"


def cgroup(deployment, name):
    """Reads one cgroup file of a deployment."""
    return open(CGROUP % deployment + name).read().strip()


report = Report()
harness.install("FORGE_BUILD_TIMEOUT=%d\nFORGE_GIT_TIMEOUT=3\n" % TIMEOUT)
for app in ("alpha", "beta"):
    harness.make_repo(app)
control = harness.ControlPlane()
harness.start()
control.run("build", "alpha", 1)
report.check("alpha starts", control.run("run", "alpha", 1).get("status") == "succeeded")

task = control.submit("build", "beta", 2, build_commands=["echo shared > /tmp/note; pwd; sleep 1.5", "cat /tmp/note; env; echo done > built"])
report.check("a build has a cgroup", wait_until(lambda: os.path.exists(CGROUP % 2 + "memory.max")))
for name, expected in (("memory.max", str(64 << 20)), ("memory.swap.max", "0"), ("cpu.max", "20000 100000"), ("pids.max", "2048")):
    value = cgroup(2, name)
    report.check("build %s" % name, value == expected, value)
# The cgroup exists before the new process has finished its isolation and changed its UID.
seen = time.time()
found = wait_until(lambda: uid_processes(2), 1)
report.check("a build runs under the UID of the app", found, "after %.0f ms" % (1000 * (time.time() - seen)))
result = control.wait(task)
report.check("it succeeds", result.get("status") == "succeeded", result.get("message", "timeout"))
lines = control.log(task).splitlines()
report.check("/tmp is kept between build commands", "shared" in lines)
names = {line.split("=")[0] for line in lines if "=" in line and " " not in line.split("=")[0]}
report.check("the build environment is an allowlist", names and names <= {"PATH", "LANG", "HOME", "PWD", "SHLVL", "_", "OLDPWD"}, " ".join(sorted(names)))
report.check("the app sees the result at the same path", "%s/beta/2/src" % APPS in lines and control.run("run", "beta", 2, run_command="test $(cat built) = done && test ! -e /tmp/note && exec python3 app.py").get("status") == "succeeded")
report.check("a second start is refused", "already started" in control.run("run", "beta", 2).get("message", ""))
control.stop("beta", 2)

failed = control.run("build", "beta", 3, build_commands=["exit 3", "echo NOT-REACHED"])
report.check("a failing command fails the build", failed.get("message") == "build command exited with status 3", failed.get("message", "timeout"))
report.check("later commands do not run", not any("NOT-REACHED" == line for _, message in control.events for line in message.splitlines()[1:]))
hog = control.run("build", "beta", 3, build_commands=["python3 -c 'x = [bytearray(1 << 20) for _ in range(512)]'"])
report.check("a build over its memory limit is killed", "exceeding its memory limit" in hog.get("message", ""), hog.get("message", "timeout"))

started = time.time()
slow = control.run("build", "beta", 3, build_commands=[STUBBORN])
elapsed = time.time() - started
report.check("a build that hangs is stopped in time", slow.get("message") == "build command timed out" and elapsed < TIMEOUT + 3, "%s after %.1fs" % (slow.get("message", "timeout"), elapsed))
report.check("no process and no tree is left", not uid_processes(3) and not os.path.exists(APPS + "/beta"))

os.makedirs(REPOS + "/hang")
os.mkfifo(REPOS + "/hang/HEAD")
for name in ("objects", "refs"):
    os.mkdir("%s/hang/%s" % (REPOS, name))
sh("chown -R forge:forge %s/hang" % REPOS, check=True)
harness.COMMITS["hang"] = "0" * 40
started = time.time()
stuck = control.run("build", "hang", 4)
elapsed = time.time() - started
report.check("git that hangs is stopped in time", stuck.get("message") == "repository checkout failed" and 2.5 < elapsed < 7, "%s after %.1fs" % (stuck.get("message", "timeout"), elapsed))
report.check("no git process is left", not sh("pgrep -u forge git"))

task = control.submit("build", "beta", 5, build_commands=["seq 1 60000"], resources={"memory_bytes": 64 << 20, "cpu": 1})
wait_until(lambda: "seq 1 60000" in control.log(task))
control.accept_events.clear()
time.sleep(1.5)
control.accept_events.set()
control.wait(task)
numbers = [int(line) for line in "".join(m for t, m in control.events if t == task).split("seq 1 60000", 1)[-1].split() if line.isdigit()]
report.check("build output is complete and in order while the control plane stalls", numbers == list(range(1, 60001)), "%d lines" % len(numbers))
control.stop("beta", 5)

task = control.submit("build", "beta", 6, build_commands=[STUBBORN])
wait_until(lambda: uid_processes(6))
sh("systemctl restart forge-agent", check=True)
result = control.wait(task, 5)
report.check("stopping the agent fails its build", "agent was stopped" in result.get("message", ""), result.get("message", "timeout"))
report.check("and ends it", wait_until(lambda: not uid_processes(6), 3))

control.submit("build", "beta", 7, build_commands=[STUBBORN])
wait_until(lambda: uid_processes(7))
os.kill(main_pid("forge-agent"), signal.SIGKILL)
report.check("after an agent crash the launcher still ends the build", wait_until(lambda: not uid_processes(7), TIMEOUT + 3))
report.check("alpha is unaffected", http(21001) is not None)
harness.override("forge-agent", "disk", "Environment=FORGE_MIN_DISK_FREE_PERCENT=101")
sh("systemctl restart forge-agent", check=True)
result = control.run("build", "alpha", 90)
report.check("a build does not start on a full disk", result.get("status") == "failed" and "almost full" in result.get("message", "") and not os.path.exists(harness.APPS + "/alpha/90"), result.get("message", "timeout"))
harness.restore("forge-agent", "disk")
sys.exit(report.finish())
