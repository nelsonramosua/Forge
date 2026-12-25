"""Shared pieces for the container tests: installs the units, fakes the control plane and drives the real agent. All secrets are fake."""

import json
import os
import subprocess
import threading
import time
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

STAGE = "/forge-test"
APPS = "/var/lib/forge-apps"
REPOS = "/srv/repos"
METADATA = "169.254.169.254"
COMMITS = {}

APP_SOURCE = r'''
import json, os, socket, sys, time, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

def attempt(action):
    try:
        action()
        return "allowed"
    except Exception as error:
        return "blocked: %s" % type(error).__name__

def read(path):
    with open(path, "rb") as handle:
        if not handle.read(1):
            raise ValueError("empty")

def write(path):
    with open(path, "w") as handle:
        handle.write("x")

def fetch(url):
    urllib.request.urlopen(url, timeout=2).read(1)

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass
    def do_GET(self):
        url = urlparse(self.path)
        query = {key: value[0] for key, value in parse_qs(url.query).items()}
        body = {"status": "ok"}
        if url.path == "/probe":
            pid, tree = query["pid"], query["tree"]
            body = {
                "env": sorted(os.environ),
                "agent token in environment": "blocked" if "FORGE_AGENT_TOKEN" not in os.environ else "allowed",
                "read agent environ": attempt(lambda: read("/proc/%s/environ" % query["agent"])),
                "read agent token file": attempt(lambda: read("/etc/forge/agent.env")),
                "read other app's secret": attempt(lambda: read("/proc/%s/environ" % pid)),
                "read other app's file": attempt(lambda: read(tree + "/app.py")),
                "write other app's tree": attempt(lambda: write(tree + "/pwned")),
                "signal other app": attempt(lambda: os.kill(int(pid), 0)),
                "reach cloud metadata": attempt(lambda: fetch("http://169.254.169.254/")),
            }
        elif url.path == "/hog":
            block = [bytearray(1 << 20) for _ in range(512)]
            body = {"blocks": len(block)}
        elif url.path == "/connect":
            body = {"result": attempt(lambda: socket.create_connection((query["host"], int(query["port"])), 2).close())}
        elif url.path == "/abstract":
            body = {"result": attempt(lambda: socket.socket(socket.AF_UNIX).connect("\0" + query["name"]))}
        elif url.path == "/resolve":
            body = {"address": socket.gethostbyname(query["name"])}
        elif url.path == "/slow":
            time.sleep(3)
        elif url.path == "/burn":
            deadline = time.time() + 2
            while time.time() < deadline:
                pass
        elif url.path == "/log":
            sys.stdout.write(("x" * 1023 + "\n") * int(query["kib"]))
            sys.stdout.flush()
        data = json.dumps(body).encode()
        self.send_response(200)
        self.end_headers()
        self.wfile.write(data)

ThreadingHTTPServer(("0.0.0.0", int(os.environ["PORT"])), Handler).serve_forever()
'''


def sh(command, check=False):
    """Runs a shell command and returns its trimmed output."""
    result = subprocess.run(command, shell=True, text=True, capture_output=True)
    if check and result.returncode:
        raise RuntimeError("%s: %s" % (command, result.stderr.strip()))
    return result.stdout.strip()


ADDRESS = sh("hostname -I").split()[0]


class Report:
    """Collects named checks and turns them into an exit status."""

    def __init__(self):
        self.failed = 0

    def check(self, name, passed, detail=""):
        self.failed += 0 if passed else 1
        print("%s  %s%s" % ("PASS" if passed else "FAIL", name, "  [%s]" % detail if detail != "" else ""))

    def finish(self):
        print("%s" % ("all checks passed" if not self.failed else "%d check(s) failed" % self.failed))
        return 1 if self.failed else 0


class ControlPlane:
    """Minimal control plane: hands out queued tasks and records events and completions."""

    def __init__(self):
        self.queue, self.done, self.events, self.next_id = [], {}, [], 0
        self.lock = threading.Lock()
        # Faults a test can switch on.
        self.poll_seconds, self.failing_reports, self.failing_events, self.heartbeat_status, self.slow_heartbeat = 0, 0, 0, 200, False
        self.heartbeats, self.registrations, self.reports = [], 0, []
        self.accept_events = threading.Event()
        self.accept_events.set()
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def reply(self, code, body=b""):
                self.send_response(code)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):
                deadline = time.time() + outer.poll_seconds
                while not outer.queue and time.time() < deadline:
                    time.sleep(0.02)
                with outer.lock:
                    task = outer.queue.pop(0) if outer.queue else None
                if isinstance(task, bytes):
                    self.wfile.write(task)
                elif task:
                    self.reply(200, json.dumps(task).encode())
                else:
                    self.reply(204)

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
                parts = self.path.split("/")
                if self.path.endswith("/events"):
                    outer.accept_events.wait()
                    if outer.failing_events > 0:
                        outer.failing_events -= 1
                        return self.reply(503, b"{}")
                    outer.events.append((int(parts[4]), body.get("message", "")))
                elif self.path.endswith("/complete"):
                    outer.reports.append(int(parts[4]))
                    if outer.failing_reports > 0:
                        outer.failing_reports -= 1
                        return self.reply(503, b"{}")
                    outer.done[int(parts[4])] = body
                elif self.path.endswith("/register"):
                    outer.registrations += 1
                    outer.heartbeat_status = 200
                elif self.path.endswith("/heartbeat"):
                    outer.heartbeats.append((time.time(), body.get("task_id", 0)))
                    if outer.slow_heartbeat:
                        outer.slow_heartbeat = False
                        return self.trickle()
                    return self.reply(outer.heartbeat_status, b"{}")
                self.reply(200, b"{}")

            def trickle(self):
                """Sends one byte at a time, which no timeout for a single read would notice."""
                try:
                    for _ in range(60):
                        self.wfile.write(b"H")
                        time.sleep(0.5)
                except OSError:
                    pass

        threading.Thread(target=ThreadingHTTPServer(("127.0.0.1", 8080), Handler).serve_forever, daemon=True).start()

    def task(self, kind, app, deployment, **overrides):
        """Builds one task with a new id."""
        self.next_id += 1
        task = {
            "id": self.next_id,
            "type": kind,
            "deployment_id": deployment,
            "app_name": app,
            "repo_url": "/tmp/repos/%s" % app,
            "repo_full_name": "",
            "repo_credential_required": False,
            "request_id": "request-%d" % self.next_id,
            "commit_sha": COMMITS[app],
            "workdir": "%s/%s/%d" % (APPS, app, deployment),
            "build_commands": [],
            "run_command": "exec python3 app.py" if kind == "run" else "",
            "port": 21000 + deployment,
            "resources": {"memory": "64M", "memory_bytes": 64 << 20, "cpu": 0.2},
            "health": {"path": "/health", "interval_ms": 1000, "timeout_ms": 1000, "retries": 10},
            "env": {"APP_SECRET": "FAKE-secret-%s" % app},
        }
        task.update(overrides)
        return task

    def send(self, item):
        """Queues a task, or bytes that are sent as they are instead of a response."""
        with self.lock:
            self.queue.append(item)

    def submit(self, kind, app, deployment, **overrides):
        """Queues one task and returns its id."""
        task = self.task(kind, app, deployment, **overrides)
        self.send(task)
        return task["id"]

    def wait(self, task_id, timeout=25):
        """Waits for a completion and returns its body, or an empty dict on timeout."""
        deadline = time.time() + timeout
        while task_id not in self.done and time.time() < deadline:
            time.sleep(0.05)
        return self.done.get(task_id, {})

    def run(self, kind, app, deployment, timeout=25, **overrides):
        """Queues one task and waits for it."""
        return self.wait(self.submit(kind, app, deployment, **overrides), timeout)

    def stop(self, app, deployment):
        """Requests a stop, using the same payload shape as the real control plane."""
        return self.run("run", app, deployment, action="stop", run_command="")

    def log(self, task_id):
        """Returns everything a task logged."""
        return "\n".join(message for event_task, message in self.events if event_task == task_id)


def http(port, path="/health", timeout=8, host=ADDRESS):
    """Fetches a path from an app; returns the decoded JSON or None when it is unreachable."""
    try:
        with urllib.request.urlopen("http://%s:%d%s" % (host, port, path), timeout=timeout) as response:
            return json.loads(response.read())
    except Exception:
        return None


def app_pid(app, deployment):
    """Finds the host PID of a deployment's app process."""
    needle = "/%s/%d/src" % (app, deployment)
    for pid in filter(str.isdigit, os.listdir("/proc")):
        try:
            if os.readlink("/proc/%s/cwd" % pid).endswith(needle) and b"app.py" in open("/proc/%s/cmdline" % pid, "rb").read():
                return int(pid)
        except OSError:
            continue
    return 0


def uid_processes(deployment):
    """Returns the host PIDs that run under a deployment's UID."""
    return sh("pgrep -u %d" % (1_000_000_000 + deployment)).split()


def wait_until(condition, timeout=10):
    """Polls a condition and returns its last value."""
    deadline = time.time() + timeout
    while not condition() and time.time() < deadline:
        time.sleep(0.05)
    return condition()


def make_repo(app, files=None):
    """Creates the local git repository of a test app, with optional extra files."""
    os.makedirs("%s/%s" % (REPOS, app))
    sh("git init -q -b main %s/%s" % (REPOS, app), check=True)
    commit(app, {"app.py": APP_SOURCE, **(files or {})})


def commit(app, files):
    """Commits files to a test repository and returns the commit, which COMMITS also keeps."""
    path = "%s/%s" % (REPOS, app)
    for name, content in files.items():
        with open("%s/%s" % (path, name), "w") as handle:
            handle.write(content)
    git = "git -c safe.directory='*' -c user.name=Forge -c user.email=forge@example.test -C %s " % path
    sh(git + "add . && " + git + "commit -qm test", check=True)
    COMMITS[app] = sh(git + "rev-parse HEAD", check=True)
    sh("chown -R forge:forge %s" % REPOS, check=True)
    return COMMITS[app]


def serve_metadata():
    """Serves a fake metadata endpoint, so that a blocked request proves filtering and not absence."""

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"metadata")

    sh("ip addr add %s/32 dev lo" % METADATA, check=True)
    threading.Thread(target=ThreadingHTTPServer((METADATA, 80), Handler).serve_forever, daemon=True).start()


def install_release(source=STAGE):
    """Copies the binaries and units of one release into place, without restarting anything."""
    sh("install -m 0755 %s/bin/* /usr/local/bin/" % source, check=True)
    sh("cp %s/units/*.service /etc/systemd/system/" % source, check=True)
    sh("systemctl daemon-reload", check=True)


def install(settings="", source=STAGE):
    """Installs the binaries and the real units, with one drop-in that exposes the local test repositories and optional extra agent settings."""
    install_release(source)
    os.makedirs(REPOS, exist_ok=True)
    os.makedirs("/etc/forge", exist_ok=True)
    with open("/etc/forge/agent.env", "w") as handle:
        handle.write(
            "FORGE_AGENT_TOKEN=FAKE-agent-token\nFORGE_AGENT_ID=test\n"
            "FORGE_AGENT_POLL_SECONDS=1\n" + settings
        )
    os.chmod("/etc/forge/agent.env", 0o600)  # As Ansible does.
    os.makedirs("/etc/systemd/system/forge-agent.service.d", exist_ok=True)
    with open("/etc/systemd/system/forge-agent.service.d/test.conf", "w") as handle:
        handle.write("[Service]\nBindReadOnlyPaths=%s:/tmp/repos\n" % REPOS)
    sh("systemctl daemon-reload", check=True)


def override(unit, name, lines):
    """Adds a drop-in to a unit; call `restore` to remove it."""
    os.makedirs("/etc/systemd/system/%s.service.d" % unit, exist_ok=True)
    with open("/etc/systemd/system/%s.service.d/%s.conf" % (unit, name), "w") as handle:
        handle.write("[Service]\n%s\n" % lines)
    sh("systemctl daemon-reload", check=True)


def restore(unit, name):
    """Removes a drop-in."""
    os.remove("/etc/systemd/system/%s.service.d/%s.conf" % (unit, name))
    sh("systemctl daemon-reload", check=True)


def start():
    """Starts the agent, which pulls in the launcher."""
    sh("systemctl start forge-agent", check=True)


def main_pid(unit):
    """Returns the main PID of a unit."""
    return int(sh("systemctl show -p MainPID --value %s" % unit) or 0)
