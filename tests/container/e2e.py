"""End to end with the real control plane: a signed push deploys an app, which answers over HTTP with its secret and is stopped again. All secrets are generated here."""

import sys

import harness
from harness import Report, http, uid_processes, wait_until
from real import MANIFEST, ROGUE, SECRET, agent_call, call, database, deployment, finish, install, push, start, webhook_secret

report = Report()
harness.make_repo("smokeapp", {"forge.yaml": MANIFEST})
harness.make_repo("evil", {"forge.yaml": MANIFEST})
install()
start()
report.check("control plane becomes healthy", call("/healthz")[0] == 200)
harness.start()

commit = harness.COMMITS["smokeapp"]
report.check("a secret is stored", call("/api/v1/apps/smokeapp/secrets/PROBE_SECRET", {"value": SECRET, "repo": "local/smokeapp"}, method="PUT")[0] == 200)
secret_of = {app: webhook_secret(app) for app in ("smokeapp", "evil")}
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
sys.exit(finish(report))
