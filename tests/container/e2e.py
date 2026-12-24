"""End to end with the real control plane: a signed push deploys an app, which answers over HTTP with its secret and is stopped again. All secrets are generated here."""

import hashlib
import hmac
import json
import os
import secrets
import subprocess
import sys
import urllib.error
import urllib.request

import base64

import harness
from harness import Report, http, sh, uid_processes, wait_until

CONTROL = "http://127.0.0.1:8080"
ADMIN, WEBHOOK, AGENT, ROGUE = (secrets.token_hex(32) for _ in range(4))
SECRET = "FAKE-" + secrets.token_hex(16)
ADDRESS = sh("hostname -I").split()[0]
MANIFEST = """name: smokeapp
runtime: python3
build:
  commands:
    - python3 -m venv .venv
run:
  command: .venv/bin/python app.py
  port: 8000
resources:
  memory: 128M
  cpu: 0.5
env:
  - PROBE_SECRET
health:
  path: /health
  interval: 1s
  timeout: 1s
  retries: 10
"""


def call(path, body=None, headers=None, method=None):
    """Sends an admin request and returns the status and the decoded body."""
    data = None if body is None else (body if isinstance(body, bytes) else json.dumps(body).encode())
    request = urllib.request.Request(CONTROL + path, data=data, method=method, headers=headers or {"Authorization": "Bearer " + ADMIN})
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            return response.status, json.loads(response.read() or b"null")
    except urllib.error.HTTPError as error:
        return error.code, error.read().decode()
    except OSError:
        return 0, None


def agent_call(token, path, body=None, method="POST"):
    """Sends a request with an agent token and returns the status."""
    return call(path, body, {"Authorization": "Bearer " + token, "Content-Type": "application/json"}, method)[0]


def database(needle):
    """Tells whether any database file contains these bytes."""
    return any(needle.encode() in open("/srv/control/" + name, "rb").read() for name in os.listdir("/srv/control") if name.startswith("forge.db"))


def deployment():
    """Returns the newest deployment, or an empty dict."""
    found = call("/api/v1/deployments")[1]
    return max(found, key=lambda item: item["id"]) if isinstance(found, list) and found else {}


def push(commit, secret, app="smokeapp"):
    """Sends a signed GitHub push event."""
    repo = "/tmp/repos/" + app
    body = json.dumps({"ref": "refs/heads/main", "after": commit, "repository": {"clone_url": repo, "html_url": repo, "url": repo, "full_name": "local/" + app}}).encode()
    signature = "sha256=" + hmac.new(secret.encode(), body, hashlib.sha256).hexdigest()
    return call("/api/v1/webhook/github", body, {"Content-Type": "application/json", "X-GitHub-Event": "push", "X-Hub-Signature-256": signature})[0]


report = Report()
harness.install()
harness.make_repo("smokeapp", {"forge.yaml": MANIFEST})
harness.make_repo("evil", {"forge.yaml": MANIFEST})
os.symlink(harness.REPOS, "/tmp/repos")
with open("/etc/forge/agent.env", "a") as handle:
    handle.write("FORGE_AGENT_TOKEN=%s\n" % AGENT)
sh("install -d -o forge -g forge -m 0700 /srv/control", check=True)
with open("/etc/forge/agents.json", "w") as handle:
    json.dump([
        {"id": name, "token_sha256": hashlib.sha256(token.encode()).hexdigest(), "address": address, "cpu": 64, "memory_bytes": 1 << 40, "admin_app": False}
        for name, token, address in (("test", AGENT, ADDRESS), ("rogue", ROGUE, "192.0.2.1"))
    ], handle)
environment = {
    "PATH": os.environ["PATH"], "HOME": "/srv/control", "FORGE_ADDR": "127.0.0.1:8080", "FORGE_DB_PATH": "/srv/control/forge.db",
    "FORGE_WORK_DIR": "/srv/control/work", "FORGE_BASE_DOMAIN": "forge.localhost", "FORGE_MASTER_KEY": base64.b64encode(secrets.token_bytes(32)).decode(),
    "FORGE_AGENTS_FILE": "/etc/forge/agents.json", "FORGE_ADMIN_TOKEN": ADMIN, "FORGE_GITHUB_WEBHOOK_SECRET": WEBHOOK,
    # Shorter than the online window: the agent sends no heartbeat while it waits for a task.
    "FORGE_TASK_POLL_TIMEOUT": "2s",
    "FORGE_ALLOWED_REPOS": "local/smokeapp,local/evil", "FORGE_ALLOWED_BRANCHES": "main", "FORGE_ALLOW_LOCAL_REPOS": "true",
}
log = open("/srv/control.log", "w")
control = subprocess.Popen(["/usr/local/bin/forge-control-plane"], env=environment, user="forge", group="forge", extra_groups=[], stdout=log, stderr=log)
report.check("control plane becomes healthy", wait_until(lambda: call("/healthz")[0] == 200))
# The scheduler counts the load average of the whole machine as used CPU, so a busy test host would never get a deployment.
with open("/etc/idle-loadavg", "w") as handle:
    handle.write("0.00 0.00 0.00 1/100 1\n")
harness.override("forge-agent", "load", "BindReadOnlyPaths=/etc/idle-loadavg:/proc/loadavg")
harness.start()

commit = harness.COMMITS["smokeapp"]
report.check("a secret is stored", call("/api/v1/apps/smokeapp/secrets/PROBE_SECRET", {"value": SECRET, "repo": "local/smokeapp"}, method="PUT")[0] == 200)
secret_of = {app: call("/api/v1/repos/local/%s/webhook-secret" % app)[1]["secret"] for app in ("smokeapp", "evil")}
report.check("another repository's webhook secret is rejected", push(commit, secret_of["evil"]) == 401)
report.check("another repository cannot take the app name", push(harness.COMMITS["evil"], secret_of["evil"], "evil") == 409 and not deployment())
report.check("a push with a wrong signature is rejected", push(commit, "FAKE") in (401, 403))
status = push(commit, secret_of["smokeapp"])
report.check("a signed push is accepted", 200 <= status < 300, status)
wait_until(lambda: deployment().get("status") in ("running", "failed"), 60)
current = deployment()
report.check("the deployment reaches running", current.get("status") == "running", current.get("status", "none"))
report.check("the app answers on its port", (http(current.get("target_port", 0)) or {}).get("status") == "ok")
if current:
    report.check("the app received its secret", any(("PROBE_SECRET=" + SECRET).encode() in open("/proc/%s/environ" % pid, "rb").read().split(b"\0") for pid in uid_processes(current["id"])))
    report.check("the database holds the task but not the secret", database("PROBE_SECRET") and not database(SECRET))
    attempts = {
        "register": agent_call(ROGUE, "/api/v1/agents/register", {"id": "test", "hostname": "x", "cpu_capacity": 1, "memory_capacity": 1, "cpu_used": 0, "memory_used": 0}),
        "heartbeat": agent_call(ROGUE, "/api/v1/agents/test/heartbeat", {"cpu_used": 0, "memory_used": 0}),
        "tasks": agent_call(ROGUE, "/api/v1/agents/test/tasks", method="GET"),
        "credential": agent_call(ROGUE, "/api/v1/agents/test/tasks/1/repo-credential", {}),
        "events": agent_call(ROGUE, "/api/v1/tasks/1/events", {"level": "info", "message": "x"}),
        "complete": agent_call(ROGUE, "/api/v1/tasks/1/complete", {"status": "failed", "message": "x"}),
    }
    report.check("another worker's token cannot act for this one", set(attempts.values()) <= {403, 404}, attempts)
    report.check("the app survived those attempts", deployment().get("status") == "running" and (http(current["target_port"]) or {}).get("status") == "ok")
    push(commit, secret_of["smokeapp"])
    report.check("a replayed push creates no deployment", deployment().get("id") == current["id"])
    report.check("the app runs under its own UID", len(uid_processes(current["id"])) > 0)
    code = call("/api/v1/deployments/%d" % current["id"], method="DELETE")[0]
    report.check("stop is accepted", 200 <= code < 300, code)
    report.check("stop leaves no process", wait_until(lambda: not uid_processes(current["id"]), 20))
    report.check("the deployment ends as stopped", wait_until(lambda: deployment().get("status") == "stopped", 20), deployment().get("status"))
if report.failed:
    print(json.dumps({"agents": call("/api/v1/agents")[1], "deployment": deployment()}, indent=1)[-3000:])
    print(open("/srv/control.log").read()[-3000:])
    print(sh("journalctl -u forge-agent -u forge-launcher -n 40 -o cat --no-pager"))
sys.exit(report.finish())
