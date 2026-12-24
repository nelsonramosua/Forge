"""Requests that must be refused, and hosts without isolation, where a deploy has to fail with a clear error instead of running unprotected."""

import os
import subprocess
import sys

import harness
from harness import APPS, Report, main_pid, sh, uid_processes, wait_until

CONNECT = (
    "import socket; s = socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET); s.settimeout(3); "
    "s.connect('/run/forge-launcher/launcher.sock'); s.send(b'{\\\"logs\\\":{}}'); r = s.recv(9999); "
    "print('launcher=' + ('answered' if r else 'refused'))"
)


def journal(unit):
    """Returns the last lines a unit logged."""
    return sh("journalctl -u %s -n 5 -o cat --no-pager" % unit)


def fails(name, result, expected):
    """Checks that a task failed with the expected explanation."""
    message = result.get("message", "timeout")
    report.check(name, result.get("status") == "failed" and expected in message, message)


report = Report()
harness.install()
harness.make_repo("alpha")
control = harness.ControlPlane()
harness.start()

fails("run without a build is refused", control.run("run", "alpha", 1), "no recorded commit")
built = control.run("build", "alpha", 1)
report.check("build succeeds", built.get("status") == "succeeded", built.get("message", "timeout"))
revision = "%s/alpha/1/revision" % APPS
content = open(revision).read()
report.check("the recorded commit belongs to root", os.stat(revision).st_uid == 0 and content == harness.COMMITS["alpha"], content)
report.check("the tree belongs to the app", os.stat(APPS + "/alpha/1/src").st_uid == 1_000_000_001 and os.stat(APPS + "/alpha/1").st_uid == 0)
fails("run with another commit is refused", control.run("run", "alpha", 1, commit_sha="0" * 40), "does not match")
report.check("a refused run leaves no tree", not os.path.exists(APPS + "/alpha/1"))

build = control.submit("build", "alpha", 2, build_commands=['python3 -c "%s" || true' % CONNECT])
control.wait(build)
report.check("a build cannot reach the launcher", "PermissionError" in control.log(build), control.log(build).splitlines()[-1])
client = ["python3", "-c", CONNECT.replace('\\"', '"')]
identity = dict(user="forge", group="forge", extra_groups=[], capture_output=True, text=True)
as_forge = subprocess.run(client, **identity)
report.check("control: the agent's user is served", "launcher=answered" in as_forge.stdout, as_forge.stdout.strip() or as_forge.stderr[-80:])
namespaced = subprocess.run(["unshare", "--user"] + client, **identity)
report.check("the same user in another user namespace is refused", "launcher=answered" not in namespaced.stdout and "client runs in another user namespace" in journal("forge-launcher"))
app = control.submit("run", "alpha", 2, run_command='python3 -c "%s"; exec python3 app.py' % CONNECT)
report.check("app starts", control.wait(app).get("status") == "succeeded")
report.check("an app cannot reach the launcher", wait_until(lambda: "PermissionError" in control.log(app)), control.log(app).splitlines()[-1])
control.stop("alpha", 2)

linked = control.run("build", "alpha", 3, build_commands=["mkdir -p ~/.cache && echo x > ~/.cache/pkg && ln ~/.cache/pkg pkg"])
report.check("links from the build's cache into the project are fine", linked.get("status") == "succeeded", linked.get("message", "timeout"))

# systemd 249 does not cover clone3 with RestrictNamespaces, so the call itself is refused.
harness.override("forge-launcher", "broken", "SystemCallFilter=~clone3\nSystemCallErrorNumber=EPERM")
sh("systemctl restart forge-launcher", check=True)
fails("without namespaces a build fails", control.run("build", "alpha", 4, build_commands=["true"]), "namespaces")
control.run("build", "alpha", 4)
fails("without namespaces a run fails", control.run("run", "alpha", 4), "namespaces")
report.check("nothing was started", not uid_processes(4))

for name, lines, expected in (
    ("without writable cgroups", "ProtectControlGroups=yes", "cgroup v2 is not writable"),
    ("on an old kernel", "BindReadOnlyPaths=/etc/old-kernel:/proc/sys/kernel/osrelease", "Linux 6.5 or newer is required, this is 5.15.0"),
):
    with open("/etc/old-kernel", "w") as handle:
        handle.write("5.15.0-100-generic\n")
    harness.override("forge-launcher", "broken", lines)
    subprocess.run(["systemctl", "restart", "forge-launcher"], capture_output=True)
    report.check("%s the launcher explains itself" % name, wait_until(lambda: expected in journal("forge-launcher")), next((line for line in journal("forge-launcher").splitlines() if expected in line), "missing"))
    fails("%s a deploy fails" % name, control.run("build", "alpha", 5), "app isolation is unavailable")

harness.restore("forge-launcher", "broken")
subprocess.run("systemctl reset-failed forge-launcher; systemctl restart forge-launcher", shell=True)
report.check("the launcher recovers once the host is fixed", control.run("build", "alpha", 6).get("status") == "succeeded")
report.check("the agent never restarted", sh("systemctl show -p NRestarts --value forge-agent") == "0" and main_pid("forge-agent") > 0)
sys.exit(report.finish())
