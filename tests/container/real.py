"""The real control plane for container tests: starts it beside the agent and sends admin requests and signed pushes. All secrets are generated here."""

import base64
import hashlib
import hmac
import json
import os
import secrets
import subprocess
import time
import urllib.error
import urllib.request

import harness
from harness import ADDRESS, http, sh, wait_until

CONTROL = "http://127.0.0.1:8080"
ADMIN, WEBHOOK, AGENT, ROGUE = (secrets.token_hex(32) for _ in range(4))
# Longer than what Go sends without chunks, with characters that JSON escapes.
SECRET = "FAKE-" + secrets.token_hex(16) + "<&>\"\\\n" * 1500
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

ENVIRONMENT = {
    "PATH": os.environ["PATH"], "HOME": "/srv/control", "FORGE_ADDR": "127.0.0.1:8080", "FORGE_DB_PATH": "/srv/control/forge.db",
    "FORGE_WORK_DIR": "/srv/control/work", "FORGE_BASE_DOMAIN": "forge.localhost", "FORGE_MASTER_KEY": base64.b64encode(secrets.token_bytes(32)).decode(),
    "FORGE_AGENTS_FILE": "/etc/forge/agents.json", "FORGE_ADMIN_TOKEN": ADMIN, "FORGE_GITHUB_WEBHOOK_SECRET": WEBHOOK,
    "FORGE_ALLOWED_REPOS": "local/smokeapp,local/evil", "FORGE_ALLOWED_BRANCHES": "main", "FORGE_ALLOW_LOCAL_REPOS": "true",
}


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


def forge(arguments, secret=""):
    """Runs the command line tool and returns its status and output."""
    result = subprocess.run(["/usr/local/bin/forge", *arguments.split()], input=secret, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=60, env={"FORGE_URL": CONTROL, "FORGE_ADMIN_TOKEN": ADMIN})
    return result.returncode, result.stdout


def database(needle):
    """Tells whether any database file contains these bytes."""
    return any(needle.encode() in open("/srv/control/" + name, "rb").read() for name in os.listdir("/srv/control") if name.startswith("forge.db"))


def deployment(number=None):
    """Returns the deployment with this ID, or the newest one, or an empty dict."""
    found = call("/api/v1/deployments")[1]
    found = [item for item in found if number in (None, item["id"])] if isinstance(found, list) else []
    return max(found, key=lambda item: item["id"]) if found else {}


def reaches(number, *states, timeout=60):
    """Waits until a deployment is in one of these states."""
    return wait_until(lambda: deployment(number).get("status") in states, timeout)


def webhook_secret(app):
    """Asks the control plane for the webhook secret of a repository."""
    return call("/api/v1/repos/local/%s/webhook-secret" % app)[1]["secret"]


def push(commit, secret, app="smokeapp"):
    """Sends a signed GitHub push event."""
    repo = "/tmp/repos/" + app
    body = json.dumps({"ref": "refs/heads/main", "after": commit, "repository": {"clone_url": repo, "html_url": repo, "url": repo, "full_name": "local/" + app}}).encode()
    signature = "sha256=" + hmac.new(secret.encode(), body, hashlib.sha256).hexdigest()
    return call("/api/v1/webhook/github", body, {"Content-Type": "application/json", "X-GitHub-Event": "push", "X-Hub-Signature-256": signature})[0]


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


def enrol(workers):
    """Writes the file with the workers that the control plane accepts: a dict from name to token and address."""
    with open("/etc/forge/agents.json", "w") as handle:
        json.dump([
            {"id": name, "token_sha256": hashlib.sha256(token.encode()).hexdigest(), "address": address, "cpu": 64, "memory_bytes": 1 << 40, "admin_app": False}
            for name, (token, address) in workers.items()
        ], handle)


def look_idle():
    """Makes the agent see an idle machine. Deployments wait while a worker has no free CPU, so these tests must not depend on what else the host is doing. protocol.py checks the real measurement."""
    with open("/etc/idle-stat", "w") as handle:
        handle.write("cpu 0 0 0 1000000 0 0 0 0 0 0\n")
    harness.override("forge-agent", "idle", "BindReadOnlyPaths=/etc/idle-stat:/proc/stat")


def install(source=harness.STAGE):
    """Installs the units, enrols two workers and makes the control plane's directory."""
    harness.install(source=source)
    os.symlink(harness.REPOS, "/tmp/repos")
    with open("/etc/forge/agent.env", "a") as handle:
        handle.write("FORGE_AGENT_TOKEN=%s\n" % AGENT)
    sh("install -d -o forge -g forge -m 0700 /srv/control", check=True)
    enrol({"test": (AGENT, ADDRESS), "rogue": (ROGUE, "192.0.2.1")})
    look_idle()


def start():
    """Starts the control plane, which keeps its database between starts, and returns its process."""
    log = open("/srv/control.log", "a")
    control = subprocess.Popen(["/usr/local/bin/forge-control-plane"], env=ENVIRONMENT, user="forge", group="forge", extra_groups=[], stdout=log, stderr=log)
    wait_until(lambda: call("/healthz")[0] == 200)
    return control


def finish(report):
    """Prints what helps to explain a failure and returns the exit status."""
    if report.failed:
        print(json.dumps({"agents": call("/api/v1/agents")[1], "deployment": deployment()}, indent=1)[-3000:])
        print(open("/srv/control.log").read()[-3000:])
        print(sh("journalctl -u forge-agent -u forge-launcher -n 40 -o short-precise --no-pager"))
    return report.finish()
