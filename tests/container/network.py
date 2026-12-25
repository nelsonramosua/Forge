"""Every app and build has a network of its own: other apps and the services of the worker are out of reach, while visitors, name lookups and outgoing traffic still work."""

import os
import socket
import subprocess
import sys
import threading
import time

import harness
from harness import ADDRESS, ControlPlane, Report, http, sh, uid_processes, wait_until

OUTSIDE = "10.99.0.2"
CLIENT = "import socket; s = socket.create_connection((%r, %d), 2); s.sendall(b'GET /health HTTP/1.0\\r\\n\\r\\n'); print(s.recv(12))"


def port(deployment):
    return 21000 + deployment


def tries(deployment, host, number):
    """Asks an app to open a connection and returns the outcome."""
    return (http(port(deployment), "/connect?host=%s&port=%d" % (host, number)) or {}).get("result", "no answer")


def listen(address, number):
    """Accepts connections in this process and returns the list of clients."""
    clients, server = [], socket.create_server((address, number))

    def serve():
        while True:
            connection, client = server.accept()
            clients.append(client[0])
            connection.close()

    threading.Thread(target=serve, daemon=True).start()
    return clients


def name_server():
    """Answers every query for an IPv4 address with 192.0.2.7."""
    server = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    server.bind(("127.0.0.1", 5353))
    while True:
        query, client = server.recvfrom(512)
        end = query.index(b"\0", 12) + 5
        is_ipv4 = query[end - 4:end - 2] == b"\0\1"
        header = query[:2] + b"\x81\x80\0\1" + (b"\0\1" if is_ipv4 else b"\0\0") + b"\0\0\0\0"
        server.sendto(header + query[12:end] + (b"\xc0\x0c\0\1\0\1\0\0\0\x3c\0\4\xc0\0\2\7" if is_ipv4 else b""), client)


def outside(code):
    """Runs Python on the machine outside the worker."""
    return sh("ip netns exec outside python3 -c \"%s\"" % code)


def ports():
    """Returns the port map of the worker."""
    return sh("nft list map inet forge ports")


report = Report()
control = ControlPlane()
for app in ("alpha", "beta"):
    harness.make_repo(app)
harness.install()
harness.serve_metadata()

# A second machine, connected to the worker.
sh("ip netns add outside && ip link add uplink type veth peer name eth0 netns outside && ip address add 10.99.0.1/24 dev uplink && ip link set uplink up", check=True)
sh("ip -n outside address add %s/24 dev eth0 && ip -n outside link set eth0 up && ip -n outside route add 198.18.0.0/16 via 10.99.0.1" % OUTSIDE, check=True)
remote = subprocess.Popen(["ip", "netns", "exec", "outside", "python3", "-uc", "import socket\ns = socket.create_server(('', 7000))\nwhile True:\n    c, a = s.accept(); print(a[0]); c.close()"], stdout=subprocess.PIPE, text=True)

# Name lookups as on a cloud image: only systemd-resolved on the loopback address knows the servers.
threading.Thread(target=name_server, daemon=True).start()
os.makedirs("/etc/systemd/resolved.conf.d", exist_ok=True)
with open("/etc/systemd/resolved.conf.d/forge.conf", "w") as handle:
    handle.write("[Resolve]\nDNS=127.0.0.1:5353\nDomains=~.\nDNSSEC=no\nDNSStubListenerExtra=198.18.0.1\n")
sh("systemctl unmask systemd-resolved; systemctl start systemd-resolved; umount /etc/resolv.conf; ln -sf /run/systemd/resolve/stub-resolv.conf /etc/resolv.conf", check=True)

harness.start()
started = time.time()
for app, deployment in (("alpha", 1), ("beta", 2)):
    control.run("build", app, deployment)
    done = control.run("run", app, deployment)
    report.check("%s starts" % app, done.get("status") == "succeeded", done.get("message"))

report.check("an app answers at the address of the worker", (http(port(1)) or {}).get("status") == "ok")
report.check("another machine reaches it there", "200" in outside(CLIENT % ("10.99.0.1", port(1))))
report.check("an app reaches itself", tries(1, "127.0.0.1", port(1)) == "allowed")
report.check("an app reaches another machine", tries(1, OUTSIDE, 7000) == "allowed")
report.check("which sees the address of the worker", remote.stdout.readline().strip() == "10.99.0.1")
report.check("an app can look up names", (http(port(1), "/resolve?name=database.example.test") or {}).get("address") == "192.0.2.7")

listen("127.0.0.1", 7001)
listen("0.0.0.0", 7002)
abstract = socket.socket(socket.AF_UNIX)
abstract.bind("\0forge-test")
abstract.listen()
for name, host, number in (("another app through the worker", ADDRESS, port(2)), ("another app through loopback", "127.0.0.1", port(2)), ("another app directly", "198.18.0.3", port(2)), ("a private service of the worker", "127.0.0.1", 7001), ("a public service of the worker", ADDRESS, 7002), ("a service on the gateway address", "198.18.0.1", 7002), ("the metadata service", harness.METADATA, 80)):
    result = tries(1, host, number)
    report.check("an app cannot reach %s" % name, result.startswith("blocked"), result)
result = (http(port(1), "/abstract?name=forge-test") or {}).get("result", "no answer")
report.check("an app cannot reach an abstract socket", result.startswith("blocked"), result)
report.check("another machine cannot reach an app by its own address", "200" not in outside(CLIENT % ("198.18.0.2", port(1))))

probe = control.submit("build", "alpha", 3, build_commands=["python3 -c \"import socket; socket.create_connection(('%s', %d), 2)\" && echo app=$((1+1)) || echo app=$((1+2))" % (ADDRESS, port(2)), "python3 -c \"import socket; socket.create_connection(('%s', 7000), 2)\" && echo other=$((1+1))" % OUTSIDE])
report.check("a build succeeds", control.wait(probe).get("status") == "succeeded")
wait_until(lambda: "other=2" in control.log(probe))
report.check("a build reaches other machines but no app", "app=3" in control.log(probe) and "other=2" in control.log(probe))

# Something else on the worker reloads the firewall. Without the rules one app reaches the other directly.
sh("nft flush ruleset", check=True)
flushed = time.time()
direct = lambda: (http(port(1), "/connect?host=198.18.0.3&port=%d" % port(2), timeout=3, host="198.18.0.2") or {}).get("result", "no answer")
print("without rules: %s" % direct())
report.check("lost rules come back", wait_until(lambda: str(port(1)) in ports() and str(port(2)) in ports(), 15), "%.0f s" % (time.time() - flushed))
report.check("with them the separation and the ports", direct().startswith("blocked") and all((http(port(number)) or {}).get("status") == "ok" for number in (1, 2)), direct())

for what, command in (("rules", "nft flush chain inet forge through_worker"), ("ports", "nft flush map inet forge ports")):
    sh(command, check=True)
    report.check("lost %s alone come back too" % what, wait_until(lambda: "drop" in sh("nft list chain inet forge through_worker") and str(port(1)) in ports(), 15))
time.sleep(11)
restored = sh("journalctl -u forge-launcher -o cat --no-pager | grep -c 'have been restored'")
report.check("nothing is restored without a reason", restored == "3", restored)

report.check("the port of a running app is open", str(port(1)) in ports())
control.stop("alpha", 1)
report.check("stop closes the port", str(port(1)) not in ports() and str(port(2)) in ports())
report.check("stop removes the interface", len(sh("ls /sys/class/net | grep fapp").split()) == 1, sh("ls /sys/class/net | grep fapp"))
begin = time.time()
report.check("the closed port refuses at once", http(port(1)) is None and time.time() - begin < 1, "%.2f s" % (time.time() - begin))
sh("kill -9 %s" % " ".join(uid_processes(2)))
report.check("a crash closes the port too", wait_until(lambda: str(port(2)) not in ports(), 5))

control.run("build", "beta", 4)
control.run("run", "beta", 4)
harness.override("forge-launcher", "metadata", "IPAddressDeny=")
sh("systemctl kill -s KILL forge-launcher", check=True)
wait_until(lambda: sh("systemctl is-active forge-launcher") == "active")
report.check("a new launcher starts without old ports and interfaces", wait_until(lambda: "elements" not in ports() and not sh("ls /sys/class/net | grep fapp"), 5))
control.run("build", "beta", 5)
done = control.run("run", "beta", 5)
report.check("it starts apps", done.get("status") == "succeeded", done.get("message"))
result = tries(5, harness.METADATA, 80)
report.check("the metadata service is blocked without the filter of the unit too", result.startswith("blocked"), result)

sh("sysctl -w net.ipv4.ip_forward=0; systemctl restart forge-launcher")
report.check("without forwarding the launcher refuses to start", wait_until(lambda: "ip_forward" in sh("journalctl -u forge-launcher -n 5 -o cat --no-pager"), 5))
if report.failed:
    print(sh("journalctl -u forge-launcher -u forge-agent -n 40 -o cat --no-pager; nft list table inet forge"))
remote.kill()
sys.exit(report.finish())
