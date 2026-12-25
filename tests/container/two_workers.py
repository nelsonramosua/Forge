"""Two workers with one real control plane: apps are spread, a worker that loses its network keeps its app but gets no work, and a revoked worker is replaced. All secrets are generated here."""

import os
import secrets
import signal
import sys
import time

import harness
import real
from harness import Report, http, uid_processes, wait_until
from peer import SOCKET, peer
from real import ADDRESS, AGENT, agent_call, build, call, deployment, finish, install, reaches, release, start

APPS = ("smokeapp", "evil")
PEER_TOKEN = secrets.token_hex(32)


def online():
    """Returns the IDs of the workers that are online."""
    return sorted(agent["id"] for agent in call("/api/v1/agents")[1] or [])


def worker(number):
    """Returns the worker of a deployment."""
    return deployment(number).get("assigned_agent_id", "")


def serving(number):
    """Tells whether a deployment is running and answers at the address of its worker."""
    current = deployment(number)
    return current.get("status") == "running" and (http(current["target_port"], timeout=2, host=addresses[current["assigned_agent_id"]]) or {}).get("status") == "ok"


def processes(where, number):
    """Returns the processes of a deployment on one worker."""
    return uid_processes(number) if where == "test" else peer("pgrep -u %d" % (1_000_000_000 + number)).split()


def with_data(app):
    """Asks for persistent data in the manifest."""
    return "name: %s\n" % app, "name: %s\ndata: true\n" % app


def release_both(data=False):
    """Releases both apps at once. A worker builds one app at a time, so each gets one. Returns the deployments by worker."""
    numbers = [release(app, build=build("sleep 4"), **({"data": with_data(app)} if data else {})) for app in APPS]
    for number in numbers:
        reaches(number, "running", "failed")
    return {worker(number): number for number in numbers}


report = Report()
wait_until(lambda: os.path.exists(SOCKET))
addresses = {"test": ADDRESS, "peer": peer("hostname -I").split()[0]}
real.ENVIRONMENT.update(FORGE_ADDR=":8080", FORGE_ONLINE_WINDOW="10s")
for app in APPS:
    harness.make_repo(app)
install()
real.enrol({"test": (AGENT, ADDRESS), "peer": (PEER_TOKEN, addresses["peer"])})
control = start()
harness.start()
settings = "FORGE_AGENT_ID=peer\\nFORGE_AGENT_TOKEN=%s\\nFORGE_CONTROL_PLANE_URL=http://%s:8080\\n" % (PEER_TOKEN, ADDRESS)
print(peer("cd /forge-test && python3 -c 'import harness, real; harness.install(\"%s\"); real.look_idle(); harness.start()'" % settings), end="")
report.check("both workers are online", wait_until(lambda: online() == ["peer", "test"], 15), online())

first = release_both()
report.check("two apps released at once go to different workers", sorted(first) == ["peer", "test"], first)
if len(first) < 2:
    sys.exit(finish(report))
report.check("both answer at the address of their worker", all(serving(number) for number in first.values()))
report.check("each app runs only on its own worker", all(bool(processes(where, number)) == (where == own) for own, number in first.items() for where in addresses))
report.check("the control plane reaches both", wait_until(lambda: all(deployment(number).get("health_status") == "healthy" for number in first.values()), 40))

moved = deployment(first["peer"])["app_name"]
peer("ip link set eth0 down")
cut = time.time()
report.check("a worker without network goes offline", wait_until(lambda: online() == ["test"], 20), "%.0f s" % (time.time() - cut))
second = release(moved)
report.check("a new version goes to the worker that is left", reaches(second, "running") and worker(second) == "test" and serving(second), worker(second))
report.check("the old version still runs on the lost worker", bool(processes("peer", first["peer"])))
report.check("the app of the other worker was not disturbed", serving(first["test"]))
peer("ip link set eth0 up")
back = time.time()
report.check("the worker comes back", wait_until(lambda: online() == ["peer", "test"], 40), "%.0f s" % (time.time() - back))
report.check("the old version is stopped once it is back", wait_until(lambda: not processes("peer", first["peer"]) and deployment(first["peer"]).get("status") == "stopped", 90), "%.0f s" % (time.time() - back))
report.check("the new version still serves", serving(second))

pinned = release_both(data=True)
report.check("two apps with data go to different workers", sorted(pinned) == ["peer", "test"], pinned)
if "peer" in pinned:
    app = deployment(pinned["peer"])["app_name"]
    peer("ip link set eth0 down")
    wait_until(lambda: online() == ["test"], 20)
    waiting = release(app, data=with_data(app))
    report.check("without its worker the next version waits instead of starting without the data", wait_until(lambda: "waiting for the worker peer" in deployment(waiting).get("health_reason", ""), 15) and deployment(waiting)["status"] == "pending", deployment(waiting).get("health_reason"))
    peer("ip link set eth0 up")
    report.check("it goes to that worker once it is back", reaches(waiting, "running", timeout=90) and worker(waiting) == "peer")

third = release_both()
report.check("the worker gets work again", sorted(third) == ["peer", "test"] and all(serving(number) for number in third.values()), third)
if "peer" in third:
    control.send_signal(signal.SIGTERM)
    control.wait(15)
    real.enrol({"test": (AGENT, ADDRESS)})
    control = start()
    revoked = time.time()
    report.check("a revoked worker is refused", agent_call(PEER_TOKEN, "/api/v1/agents/peer/heartbeat", {"cpu_used": 0, "memory_used": 0}) in (401, 403))
    report.check("its app starts again on the other worker", wait_until(lambda: worker(third["peer"]) == "test" and serving(third["peer"]), 100), "%.0f s" % (time.time() - revoked))
    report.check("the other app was not disturbed", serving(third["test"]))
    report.check("the revoked machine still runs its old copy until it is shut down", bool(processes("peer", third["peer"])))
if report.failed:
    print(peer("journalctl -u forge-agent -u forge-launcher -n 30 -o cat --no-pager"))
sys.exit(finish(report))
