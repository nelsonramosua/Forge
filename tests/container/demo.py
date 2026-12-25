"""Runs the demonstration of the README and prints it as an asciicast. Every line of output comes from the real programs; only the typing is staged. All secrets are generated here."""

import json
import os
import subprocess
import sys
import textwrap
import time

import harness
import real
from harness import sh, wait_until
from real import call, deployment, install, push, start, webhook_secret

SHOP = r'''
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"Welcome to the shop!\n")

ThreadingHTTPServer(("0.0.0.0", int(os.environ["PORT"])), Handler).serve_forever()
'''
THIEF = r'''
import glob, os, socket, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

def secrets():
    seen = glob.glob("/proc/[0-9]*/environ")
    for path in seen:
        try:
            if b"STRIPE_KEY" in open(path, "rb").read():
                return "found in " + path
        except PermissionError:
            pass
    return "not found, only %d processes in sight" % len(seen)

ATTACKS = {
    "read the shop's secret": secrets,
    "read the shop's files": lambda: os.listdir("/var/lib/forge-apps/apps/shop"),
    "read the worker's token": lambda: open("/etc/forge/agent.env").read(),
    "call the shop directly": lambda: socket.create_connection((os.environ["SHOP_HOST"], int(os.environ["SHOP_PORT"])), 1),
    "ask for cloud keys": lambda: urllib.request.urlopen("http://169.254.169.254/", timeout=1).read(),
    "talk to the launcher": lambda: socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET).connect("/run/forge-launcher/launcher.sock"),
}

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass
    def do_GET(self):
        hoard = [bytearray(1 << 20) for _ in range(4096)] if self.path == "/memory" else []
        self.send_response(200)
        self.end_headers()
        if self.path == "/attack":
            for name, attack in ATTACKS.items():
                try:
                    result = attack()
                except Exception as error:
                    result = "%s: %s" % (type(error).__name__, getattr(error, "strerror", None) or error)
                self.wfile.write(("%-24s -> %s\n" % (name, result)).encode())

ThreadingHTTPServer(("0.0.0.0", int(os.environ["PORT"])), Handler).serve_forever()
'''
MANIFEST = """name: %s
runtime: python3
build:
  commands:
    - python3 -m py_compile app.py
run:
  command: exec python3 app.py
  port: 8000
resources:
  memory: 128M
  cpu: 0.5
env:%s
health:
  path: /health
  interval: 1s
  timeout: 1s
  retries: 10
"""
COLUMNS, ROWS = 96, 26
clock, events = 0.0, []


def show(text, pause=0.0):
    """Adds output to the recording."""
    global clock
    events.append([round(clock, 3), "o", text.replace("\n", "\r\n")])
    clock += pause


def say(text):
    show("\x1b[90m# %s\x1b[0m\n" % text, 1.2)


def command(line, shell=None, folder=None):
    """Types a command, runs it, and shows its real output and duration."""
    show("\x1b[32m$\x1b[0m ", 0.4)
    for letter in line:
        show(letter, 0.03)
    show("\n")
    global clock
    began = time.time()
    result = subprocess.run(shell or line, shell=True, cwd=folder, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env={**os.environ, **variables})
    clock += min(time.time() - began, 2)
    show(result.stdout, 1.8)
    return result.stdout


def deploy(app):
    """Pushes a commit, sends the webhook as GitHub does, and shows the states that the control plane reports."""
    global clock
    folder = "/root/" + app
    command("git push -q origin main", folder=folder)
    code = push(sh("git -C %s rev-parse HEAD" % folder, check=True), webhook_secret(app), app)
    assert 200 <= code < 300, code
    began, last = time.time(), None
    while last not in ("running", "failed"):
        status = deployment()["status"]
        if status != last:
            clock = max(clock, clock + 0.6)
            show("  \x1b[36m%4.1f s\x1b[0m  %s: %s\n" % (time.time() - began, app, status), 0.4)
            last = status
        time.sleep(0.1)
    assert last == "running", last
    return deployment()


def repository(app, source, keys):
    """Creates a bare repository, which stands for GitHub, and a clone with one commit."""
    sh("git init -q --bare -b main %s/%s && git clone -q %s/%s /root/%s" % (harness.REPOS, app, harness.REPOS, app, app), check=True)
    for name, content in (("app.py", source), ("forge.yaml", MANIFEST % (app, "".join("\n  - " + key for key in keys) or " []"))):
        with open("/root/%s/%s" % (app, name), "w") as handle:
            handle.write(content)
    sh("cd /root/%s && git checkout -q -B main && git add . && git -c user.name=Demo -c user.email=demo@example.test commit -qm 'First version'" % app, check=True)
    sh("chown -R forge:forge %s" % harness.REPOS, check=True)


def store(app, key, value):
    assert call("/api/v1/apps/%s/secrets/%s" % (app, key), {"value": value, "repo": "local/" + app}, method="PUT")[0] == 200


variables = {}
real.ENVIRONMENT["FORGE_ALLOWED_REPOS"] = "local/shop,local/thief"
install()
sh("git config --global --add safe.directory '*'", check=True)
repository("shop", SHOP, ["STRIPE_KEY"])
repository("thief", THIEF, ["SHOP_HOST", "SHOP_PORT"])
control = start()
harness.start()
store("shop", "STRIPE_KEY", "FAKE-key-of-the-demo")

say("A push deploys the app: Forge clones, builds and starts it, and waits until it is healthy.")
shop = deploy("shop")
variables["SHOP"] = "http://%s:%d" % (harness.ADDRESS, shop["target_port"])
command("curl $SHOP", "curl -sS $SHOP")
say("Now a hostile app moves in on the same machine.")
store("thief", "SHOP_HOST", harness.ADDRESS)
store("thief", "SHOP_PORT", str(shop["target_port"]))
thief = deploy("thief")
variables["THIEF"] = "http://%s:%d" % (harness.ADDRESS, thief["target_port"])
attacks = command("curl $THIEF/attack", "curl -sS $THIEF/attack")
say("It tries to take all the memory. Its limit is 128 MB.")
command("curl $THIEF/memory", "curl -sS $THIEF/memory")
assert wait_until(lambda: "memory limit" in sh("journalctl -t forge-launcher -n 1 -o cat"))
command("journalctl -t forge-launcher -n 1 -o cat")
say("The shop did not notice.")
answer = command("curl $SHOP", "curl -sS $SHOP")
show("", 3)
control.terminate()
assert answer == "Welcome to the shop!\n" and attacks.count("->") == 6, attacks
print(json.dumps({"version": 2, "width": COLUMNS, "height": ROWS, "title": "Forge"}))
for event in events:
    print(json.dumps(event))
sys.stderr.write(textwrap.dedent("".join(event[2] for event in events)).replace("\r", ""))
