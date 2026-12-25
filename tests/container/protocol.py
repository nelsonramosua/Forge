"""Checks how the agent talks to the control plane: heartbeats, lost reports, damaged responses and limits. Everything runs against the real agent and launcher."""

import json
import os
import re
import subprocess
import sys
import time

import harness
from harness import ControlPlane, Report, http, sh, wait_until

LARGE = "FAKE-large-" + "s3cr3t<&>" * 3000


def journal():
    """Returns everything the agent logged."""
    return sh("journalctl -u forge-agent -o cat --no-pager")


def raw(body, headers):
    """Builds a response by hand."""
    return b"HTTP/1.1 200 OK\r\n" + headers + b"\r\n\r\n" + body


def largest_gap(beats):
    """Returns the longest time between two heartbeats, in seconds."""
    return max((later[0] - earlier[0] for earlier, later in zip(beats, beats[1:])), default=99)


def cpu_ticks():
    """Returns the idle and the total ticks of the machine."""
    ticks = [int(field) for field in open("/proc/stat").readline().split()[1:9]]
    return ticks[3] + ticks[4], sum(ticks)


report = Report()
harness.install()
harness.make_repo("alpha")
control = ControlPlane()
control.poll_seconds = 25
harness.start()

report.check("heartbeats arrive while the agent waits for a task", wait_until(lambda: len(control.heartbeats) >= 3, 13), len(control.heartbeats))

control.failing_reports = 2
build = control.submit("build", "alpha", 1, build_commands=["sleep 9"])
finished = control.wait(build, 30)
during = [beat for beat in control.heartbeats if beat[1] == build]
report.check("a report is repeated until it is accepted", finished.get("status") == "succeeded" and control.reports.count(build) == 3, control.reports)
report.check("heartbeats continue during a build and name its task", len(during) >= 2 and largest_gap(control.heartbeats) < 7, "%d, gap %.1f s" % (len(during), largest_gap(control.heartbeats)))

control.failing_events = 4
lines = control.submit("build", "alpha", 1, build_commands=["for i in $(seq 8); do echo line-$i; sleep 0.7; done"])
finished = control.wait(lines, 40)
report.check("output is not lost while the control plane refuses it", finished.get("status") == "succeeded" and control.failing_events == 0 and all("line-%d\n" % i in control.log(lines) + "\n" for i in range(1, 9)), control.log(lines)[-200:])
time.sleep(1)

ran = control.run("run", "alpha", 1, env={"LARGE": LARGE}, health={"path": "/health", "interval_ms": 100, "timeout_ms": 1000, "retries": 100})
pid = harness.app_pid("alpha", 1)
report.check("a large task works", ran.get("status") == "succeeded", ran.get("message", "no report"))
report.check("the app receives a large secret unchanged", pid and ("LARGE=" + LARGE).encode() in open("/proc/%d/environ" % pid, "rb").read().split(b"\0"))
control.stop("alpha", 1)

started = time.time()
control.run("build", "alpha", 2)
slow = control.run("run", "alpha", 2, health={"path": "/slow", "interval_ms": 100, "timeout_ms": 300, "retries": 3})
report.check("a slow health answer fails within its timeout", slow.get("status") == "failed" and time.time() - started < 8, "%.1f s" % (time.time() - started))

for name, overrides in {
    "too many commands": {"build_commands": ["true"] * 33},
    "a command that is not text": {"build_commands": ["true", 5]},
    "too many variables": {"env": {"K%d" % i: LARGE[:20] for i in range(65)}},
    "a long commit": {"commit_sha": "a" * 500},
}.items():
    refused = control.run("build", "alpha", 3, **overrides)
    report.check("%s: reported as failed" % name, refused.get("status") == "failed" and "too large" in refused.get("message", ""), refused.get("message", "no report"))

for name, damage in {
    "cut off": lambda body: raw(body[:-20], b"Content-Length: %d" % len(body)),
    "chunked": lambda body: raw(b"%x\r\n%s\r\n0\r\n\r\n" % (len(body), body), b"Transfer-Encoding: chunked"),
    "without a length": lambda body: raw(body, b"X-Test: 1"),
    "not a task": lambda body: raw(b"{" + body, b"Content-Length: %d" % (len(body) + 1)),
    "endless": lambda body: raw(body + b" " * (2 << 20), b"Content-Length: %d" % (len(body) + (2 << 20))),
}.items():
    task = control.task("build", "alpha", 4, env={"LARGE": LARGE})
    control.send(damage(json.dumps(task).encode()))
    report.check("a response that is %s is not acted on" % name, wait_until(lambda: not control.queue, 8) and control.wait(task["id"], 1.5) == {})
report.check("the agent still works afterwards", control.run("build", "alpha", 5).get("status") == "succeeded")

control.heartbeat_status = 404
before = control.registrations
report.check("an unknown agent registers again", wait_until(lambda: control.registrations > before, 8))

control.slow_heartbeat = True
wait_until(lambda: not control.slow_heartbeat, 8)
count = len(control.heartbeats)
report.check("a trickling response cannot hold up heartbeats", wait_until(lambda: len(control.heartbeats) > count, 13))

busy = [subprocess.Popen(["sh", "-c", "while :; do :; done"]) for _ in range(3)]
time.sleep(6)
(idle, total), _ = cpu_ticks(), time.sleep(6)
idle, total = (now - then for now, then in zip(cpu_ticks(), (idle, total)))
used = os.cpu_count() * (1 - idle / total)
reported = float(re.search(r"^forge_agent_cpu_used (\S+)", sh("curl -s --unix-socket /run/forge-agent/metrics.sock http://agent/metrics"), re.M)[1])
for process in busy:
    process.kill()
report.check("the reported CPU is what the machine uses, not its load average", used > 2 and abs(reported - used) < 1, "%.1f, measured %.1f, load %.1f" % (reported, used, os.getloadavg()[0]))

report.check("no secret reaches the agent's log", "s3cr3t" not in journal() and "FAKE" not in journal())
started = time.time()
sh("systemctl stop forge-agent", check=True)
report.check("an idle agent stops at once", time.time() - started < 3, "%.1f s" % (time.time() - started))
if report.failed:
    print(journal()[-3000:])
sys.exit(report.finish())
