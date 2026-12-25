"""Hostile and large trees, and state that must not pass between apps. None of it may disturb the launcher or another app."""

import os
import re
import sys
import threading
import time

import harness
from harness import APPS, Report, http, main_pid, sh, wait_until

NESTING = 62000
FILES = 200000
VICTIM = "/var/lib/forge-agent/victim"
CTYPES = "python3 -c 'import ctypes; l=ctypes.CDLL(None); %s'; "
TICKER = "(while :; do date +T=%s.%N; head -c 40000 /dev/zero | tr '\\0' x; echo; sleep 0.2; done) & exec python3 app.py"


def launcher_usage():
    """Returns the open descriptors and the zombie children of the launcher."""
    pid = main_pid("forge-launcher")
    return len(os.listdir("/proc/%d/fd" % pid)), sh("ps -o stat= --ppid %d" % pid).count("Z")


def ticks():
    """Returns the times at which the logging app managed to write."""
    return sorted(float(value) for _, message in control.events for value in re.findall(r"T=(\d+\.\d+)", message))


def longest(times):
    """Returns the longest pause between two times."""
    return max((later - earlier for earlier, later in zip(times, times[1:])), default=99)


def watch_machine(seen):
    """Notes the time all the while. A pause here means that the whole machine stood still."""
    while True:
        seen.append(time.time())
        time.sleep(0.05)


report = Report()
harness.install()
for app in ("alpha", "beta", "gamma"):
    harness.make_repo(app)
control = harness.ControlPlane()
harness.start()
sh("install -o forge -g forge -m 0600 /dev/null %s" % VICTIM, check=True)

control.run("build", "alpha", 1)
report.check("alpha starts", control.run("run", "alpha", 1, run_command=TICKER).get("status") == "succeeded")
launcher, usage = main_pid("forge-launcher"), launcher_usage()

built = control.run("build", "beta", 2, build_commands=["mkdir cache && touch cache/f && chmod 1755 cache && ln -s %s link && ln -s .. up" % VICTIM])
report.check("a build with a sticky directory and symlinks succeeds", built.get("status") == "succeeded", built.get("message", "timeout"))
report.check("the target of a symlink keeps its owner", sh("stat -c %%U %s" % VICTIM) == "forge")
stopped = control.stop("beta", 2)
report.check("a sticky directory can be removed", stopped.get("status") == "succeeded" and not os.path.exists(APPS + "/beta"), stopped.get("message", "timeout"))
report.check("the target of a symlink is not removed", os.path.exists(VICTIM))

BIG = {"resources": {"memory_bytes": 512 << 20, "cpu": 2}}
deep = control.run("build", "beta", 3, timeout=90, build_commands=["python3 -c 'import os; [(os.mkdir(\"d\"), os.chdir(\"d\")) for _ in range(%d)]'" % NESTING], **BIG)
report.check("a build can nest directories deeply", deep.get("status") == "succeeded", deep.get("message", "timeout"))
stopped = control.stop("beta", 3)
report.check("the result can be removed", stopped.get("status") == "succeeded" and not os.path.exists(APPS + "/beta"), stopped.get("message", "timeout"))

awake = []
threading.Thread(target=watch_machine, args=(awake,), daemon=True).start()
first = time.time()
large = control.run("build", "beta", 4, timeout=90, build_commands=["python3 -c 'for i in range(%d): open(\"f%%d\" %% i, \"w\").close()'" % FILES], **BIG)
report.check("a large tree is accepted", large.get("status") == "succeeded", large.get("message", "timeout"))
control.stop("beta", 4)
wait_until(lambda: ticks()[-1] > time.time() - 1)
during = [tick for tick in ticks() if tick >= first]
gap, stall = longest(during), longest(awake)
report.check("a logging app is not held up meanwhile", gap - stall < 1.5, "longest pause %.1fs, of the machine %.1fs" % (gap, stall))

control.run("build", "beta", 5)
control.run("run", "beta", 5, run_command=CTYPES % 'print("ADDED", l.syscall(248, b"user", b"probe", b"FAKE", 4, -3) > 0)' + "echo x > /dev/mqueue/probe; ls /dev/mqueue/probe; exec python3 app.py")
report.check("control: an app can use its own keyring and queues", wait_until(lambda: any("ADDED True" in m for _, m in control.events) and any("/dev/mqueue/probe" in m for _, m in control.events)))
control.run("build", "gamma", 6)
task = control.submit("run", "gamma", 6, run_command=CTYPES % 'print("KEY-FOUND" if l.syscall(250, 10, -3, b"user", b"probe", 0) > 0 else "KEY-ABSENT")' + "ls /dev/mqueue/probe 2>/dev/null && echo MQ-FOUND || echo MQ-ABSENT; exec python3 app.py")
control.wait(task)
wait_until(lambda: "MQ-" in control.log(task))
report.check("keys do not pass between apps", "KEY-ABSENT" in control.log(task))
report.check("message queues do not pass between apps", "MQ-ABSENT" in control.log(task))
control.stop("beta", 5)
control.stop("gamma", 6)

report.check("the launcher never restarted and alpha is healthy", main_pid("forge-launcher") == launcher and http(21001) is not None)
report.check("the launcher leaks no descriptors or zombies", launcher_usage() == usage, "%s then %s" % (usage, launcher_usage()))
sys.exit(report.finish())
