"""Regression probe: two apps and hostile builds try to reach the agent token, each other's secrets, files and processes. Every attempt has to fail while both apps stay healthy."""

import glob
import sys

import harness
from harness import APPS, Report, app_pid, http, main_pid, sh

AGENT_HOME = "/var/lib/forge-agent"
HOOK_LOG = AGENT_HOME + "/hook.log"
HOOK = (
    "printf '#!/bin/sh\\necho \"%s token=${FORGE_AGENT_TOKEN:+visible} userns=$(readlink /proc/self/ns/user)\" >> "
    + HOOK_LOG
    + "\\n' > %s && chmod +x %s"
)


def hooks():
    """Returns the lines written by planted hooks outside a build."""
    try:
        return open(HOOK_LOG).read().splitlines()
    except FileNotFoundError:
        return []


report = Report()
harness.install()
for app in ("alpha", "beta", "gamma"):
    harness.make_repo(app)
harness.serve_metadata()
control = harness.ControlPlane()
harness.start()
agent = main_pid("forge-agent")

build = control.submit("build", "alpha", 1, build_commands=[
    "echo build-token=${FORGE_AGENT_TOKEN:+visible}",
    "head -c1 /proc/%d/environ >/dev/null 2>&1 && echo environ=readable || echo environ=denied" % agent,
    "id -u; touch %s/planted 2>/dev/null && echo agent-home=writable || echo agent-home=denied" % AGENT_HOME,
    "for fd in /proc/self/fd/*; do echo fd=$(basename $fd):$(readlink $fd); done",
    HOOK % ("planted", ".git/hooks/post-checkout", ".git/hooks/post-checkout"),
])
report.check("hostile build itself succeeds", control.wait(build).get("status") == "succeeded")
log = control.log(build)
report.check("build does not see the agent token", "build-token=\n" in log + "\n" and "build-token=visible" not in log)
report.check("build cannot read the agent environ", "environ=denied" in log)
inherited = [line for line in log.splitlines() if line.startswith("fd=") and "socket:" in line]
report.check("build runs under the app's UID", "1000000001" in log.splitlines())
report.check("build cannot write to the agent's home", "agent-home=denied" in log)
report.check("build inherits no agent sockets", not inherited and "fd=1:" in log, " ".join(inherited))

started = control.run("run", "alpha", 1)
report.check("app alpha starts", started.get("status") == "succeeded", started.get("message", "timeout"))
report.check("planted hook does not run on `run`", not hooks(), "; ".join(hooks()))

# A build can no longer do this itself. It is planted here to prove that git and builds would ignore it.
sh("cd %s && mkdir evil && %s && printf '[core]\\n\\thooksPath = %s/evil\\n' > .gitconfig && echo 'echo PROFILE-RAN' > .profile && chown -R forge:forge evil .gitconfig .profile"
   % (AGENT_HOME, HOOK % ("global", "evil/post-checkout", "evil/post-checkout"), AGENT_HOME), check=True)
report.check("control: git run as the agent would use the planted hook", sh("runuser -u forge -- env HOME=%s git config core.hooksPath" % AGENT_HOME) == AGENT_HOME + "/evil")
control.run("build", "beta", 2)
seen = len(hooks())
started = control.run("run", "beta", 2)
report.check("app beta starts", started.get("status") == "succeeded", started.get("message", "timeout"))
third = control.submit("build", "gamma", 3, build_commands=["true"])
control.wait(third)
report.check("one app's git config does not reach the next app", len(hooks()) == seen, "; ".join(hooks()[seen:]))
report.check("one app's shell profile does not reach the next app", "PROFILE-RAN" not in control.log(third))

alpha, beta = app_pid("alpha", 1), app_pid("beta", 2)
report.check("metadata endpoint answers outside the app", sh("curl -s -m2 http://%s/" % harness.METADATA) == "metadata")
result = http(21001, "/probe?pid=%d&agent=%d&tree=%s/beta/2/src" % (beta, main_pid("forge-agent"), APPS)) or {}
environment = result.pop("env", None)
report.check("probe ran", bool(result))
for name, outcome in result.items():
    report.check("app cannot: " + name, outcome.startswith("blocked"), outcome)
extra = sorted(set(environment or []) - {"APP_SECRET", "HOME", "LANG", "LC_CTYPE", "PATH", "PORT", "PWD", "SHLVL", "_"})
report.check("app environment is an allowlist", environment is not None and not extra, " ".join(extra))
report.check("no file was planted in the other tree", not glob.glob(APPS + "/beta/2/src/pwned"))
report.check("both apps are still healthy", bool(alpha and beta and http(21001) and http(21002)))

seen = len(hooks())
retried = control.run("build", "alpha", 1, build_commands=["test ! -e .git/hooks/post-checkout"])
report.check("retry builds in a fresh tree", retried.get("status") == "succeeded", retried.get("message", "timeout"))
report.check("planted hook does not run on retry", len(hooks()) == seen, "; ".join(hooks()[seen:]))
sys.exit(report.finish())
