"""Checks that an app may finish its work before it stops, and that one that crashes is started again on the spot."""

import os
import sys
import threading
import time

import harness
from harness import Report, http, sh, uid_processes, wait_until

# Finishes open requests after SIGTERM, as web servers usually do.
APP = r'''
import json, os, signal, sys, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        url = urlparse(self.path)
        if url.path == "/crash":
            print("LAST-WORDS", flush=True)
            os._exit(3)
        time.sleep(float(parse_qs(url.query).get("seconds", ["0"])[0]))
        body = json.dumps({"status": "ok", "pid": os.getpid()}).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

class Server(ThreadingHTTPServer):
    daemon_threads = False

server = Server(("0.0.0.0", int(os.environ["PORT"])), Handler)
signal.signal(signal.SIGTERM, lambda *_: (print("DRAINING", flush=True), threading.Thread(target=server.shutdown).start()))
server.serve_forever()
server.server_close()
'''
GRACE = 10


def port(deployment):
    """Returns the port the fake control plane gives a deployment."""
    return 21000 + deployment


def deploy(app, deployment, **overrides):
    """Builds and starts an app and returns whether it runs."""
    control.run("build", app, deployment)
    return control.run("run", app, deployment, **overrides).get("status") == "succeeded"


def during_request(deployment, seconds, action):
    """Runs an action while a request is open. Returns the answer to the request and how long the action took."""
    answers = []
    request = threading.Thread(target=lambda: answers.append(http(port(deployment), "/?seconds=%s" % seconds, timeout=20)))
    request.start()
    time.sleep(0.5)
    begin = time.time()
    action()
    took = time.time() - begin
    request.join()
    return (answers[0] or {}).get("status"), took


def crash(deployment):
    """Crashes an app and returns how long it takes until it answers again, or None."""
    http(port(deployment), "/crash", timeout=3)
    begin = time.time()
    return time.time() - begin if wait_until(lambda: http(port(deployment), timeout=1), 25) else None


def holds(deployment, text):
    """Tells whether any process of a deployment has a text in its memory."""
    for pid in uid_processes(deployment):
        with open("/proc/%s/maps" % pid) as maps, open("/proc/%s/mem" % pid, "rb") as memory:
            for line in maps:
                area, mode = line.split()[:2]
                if "r" not in mode or "[v" in line:
                    continue
                start, end = (int(value, 16) for value in area.split("-"))
                memory.seek(start)
                try:
                    if text.encode() in memory.read(end - start):
                        return True
                except OSError:
                    pass
    return False


report = Report()
control = harness.ControlPlane()
for name in ("alpha", "beta"):
    harness.make_repo(name, {"app.py": APP})
harness.install()
harness.start()

report.check("the apps start", deploy("alpha", 1) and deploy("beta", 2))
answer, took = during_request(1, 3, lambda: control.stop("alpha", 1))
report.check("stop lets an open request finish", answer == "ok" and 1.5 < took < 5, "%s after %.1f s" % (answer, took))
report.check("and leaves no process", not uid_processes(1))
report.check("the app was told", wait_until(lambda: any("DRAINING" in message for _, message in control.events), 5))

# The shell ends at SIGTERM. The app behind it must not end with it.
report.check("an app behind a shell starts", deploy("alpha", 3, run_command="true; python3 app.py; true"))
answer, took = during_request(3, 3, lambda: control.stop("alpha", 3))
report.check("it may finish too", answer == "ok", "%s after %.1f s" % (answer, took))

deploy("alpha", 4)
begin = time.time()
control.stop("alpha", 4)
report.check("an idle app stops at once", time.time() - begin < 2, "%.1f s" % (time.time() - begin))

deploy("alpha", 5, run_command="trap '' TERM; python3 -c \"import signal; signal.signal(signal.SIGTERM, signal.SIG_IGN); import time; time.sleep(600)\" & exec python3 app.py")
seen = len(control.events)
answer, took = during_request(2, 1, lambda: control.stop("alpha", 5))
report.check("an app that ignores the signal is killed", GRACE - 1 < took < GRACE + 3 and not uid_processes(5), "%.1f s" % took)
report.check("which does not disturb another app", answer == "ok")

begin = time.time()
back = crash(2)
report.check("a crashed app is back within seconds", back is not None and back < 5, back and "%.1f s" % back)
report.check("its log has the last output and the reason", wait_until(lambda: any("LAST-WORDS" in message for _, message in control.events) and any("exited with status 3; starting it again" in message for _, message in control.events), 5))
metrics = sh("curl -s --unix-socket /run/forge-agent/metrics.sock http://localhost/metrics")
report.check("a metric counts it", wait_until(lambda: "forge_agent_app_restarts_total 1" in sh("curl -s --unix-socket /run/forge-agent/metrics.sock http://localhost/metrics"), 5), metrics[-200:])

http(port(2), "/crash", timeout=3)
wait_until(lambda: not uid_processes(2), 3)
report.check("an app that waits for its restart can be stopped", control.stop("beta", 2).get("status") == "succeeded")
time.sleep(3)
report.check("and does not come back", not uid_processes(2))

deploy("beta", 6)
times = [crash(6) for _ in range(5)]
report.check("an app that keeps crashing waits longer each time and is given up", None not in times[:4] and times[3] > times[0] + 4 and times[4] is None, " ".join("%.0f" % t if t else "-" for t in times))
report.check("and the log says so", any("not started again" in message for _, message in control.events))

# PID 1 starts as a copy of the launcher, which knows the secrets of every app.
secret = "FAKE-" + os.urandom(16).hex()
deploy("beta", 8, env={"TOKEN": secret})
deploy("alpha", 9)
report.check("no process of an app holds the secret of another one", holds(8, secret) and uid_processes(9) and not holds(9, secret))

# A process that cannot die, because it writes to a frozen filesystem.
sh("truncate -s 64M /disk.img && mkfs.ext4 -q /disk.img && mkdir -p /var/lib/forge-data/alpha && systemctl stop forge-agent forge-launcher && mount -o loop /disk.img /var/lib/forge-data/alpha && systemctl start forge-launcher forge-agent", check=True)
control.run("build", "alpha", 10, volume=77, new_volume=True)
control.run("run", "alpha", 10, volume=77, new_volume=True, run_command="while :; do echo x > $DATA_DIR/file; sleep 0.1; done & exec python3 app.py")
sh("fsfreeze -f /var/lib/forge-data/alpha", check=True)
try:
    time.sleep(1)
    stuck = control.wait(control.submit("run", "alpha", 10, action="stop", run_command=""), 30).get("status")
finally:
    sh("fsfreeze -u /var/lib/forge-data/alpha", check=True)
time.sleep(4)
report.check("an app does not come back when its stop fails", stuck == "failed" and not sh("pgrep -u 2000000077"), stuck)
sh("systemctl stop forge-agent forge-launcher; umount /var/lib/forge-data/alpha; systemctl start forge-launcher forge-agent")

deploy("alpha", 7)
answer, took = during_request(7, 3, lambda: sh("systemctl restart forge-launcher", check=True))
report.check("a restart of the launcher lets an open request finish", answer == "ok", "%s after %.1f s" % (answer, took))
if report.failed:
    print(sh("journalctl -u forge-launcher -u forge-agent -n 60 -o cat --no-pager"))
sys.exit(report.finish())
