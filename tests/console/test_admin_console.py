"""Tests the admin console over HTTP with a fake control plane. Run with `python3 -m unittest discover tests/console`."""

import http.client
import json
import os
import pathlib
import socket
import subprocess
import sys
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SERVER = os.environ.get("CONSOLE_SERVER", str(pathlib.Path(__file__).parents[2] / "examples/forge-admin/server.py"))
HOST = "admin.forge.localhost"
ORIGIN = "https://" + HOST
JSON = "application/json"


class ControlPlane(BaseHTTPRequestHandler):
    seen: list[tuple[str, str]] = []

    def log_message(self, *args):
        pass

    def answer(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        self.seen.append((self.command, self.path))
        self.send_response(200)
        self.send_header("Content-Length", "2")
        self.end_headers()
        self.wfile.write(b"{}")

    do_GET = do_POST = do_PUT = do_DELETE = answer


class ConsoleTest(unittest.TestCase):
    trusted = ""

    def setUp(self):
        ControlPlane.seen.clear()
        control = ThreadingHTTPServer(("127.0.0.1", 0), ControlPlane)
        threading.Thread(target=control.serve_forever, daemon=True).start()
        self.addCleanup(control.server_close)
        self.addCleanup(control.shutdown)
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            self.port = probe.getsockname()[1]
        # The name instead of the address keeps loopback out of the trusted proxies, as on a real worker.
        console = subprocess.Popen([sys.executable, SERVER], stdout=subprocess.DEVNULL, env={
            "FORGE_ADMIN_TOKEN": "FAKE-admin", "FORGE_ADMIN_CONSOLE_PASSWORD": "FAKE-password", "PORT": str(self.port),
            "FORGE_CONTROL_PLANE_URL": "http://localhost:%d" % control.server_port, "FORGE_TRUSTED_PROXY_IPS": self.trusted,
        })
        self.addCleanup(console.wait)
        self.addCleanup(console.kill)
        deadline = time.time() + 10
        while time.time() < deadline:
            try:
                return self.request("GET", "/health")
            except OSError:
                time.sleep(0.02)
        self.fail("the console did not start")

    def request(self, method, path, body=None, **headers):
        connection = http.client.HTTPConnection("127.0.0.1", self.port, timeout=5)
        try:
            connection.request(method, path, body, {"Host": HOST, **{key.replace("_", "-"): value for key, value in headers.items()}})
            response = connection.getresponse()
            response.read()
            return response
        finally:
            connection.close()

    def login(self, password="FAKE-password", **headers):
        return self.request("POST", "/login", json.dumps({"password": password}), Origin=ORIGIN, Content_Type=JSON, **headers)

    def session(self):
        cookie = self.login().getheader("Set-Cookie")
        self.assertTrue(cookie.startswith("__Host-"), cookie)
        self.assertNotIn("Domain", cookie)
        return cookie.split(";")[0]


class RequestOrigin(ConsoleTest):
    def test_changes_need_the_consoles_own_origin(self):
        cookie = self.session()
        for origin in ("https://evil.forge.localhost", "https://forge.localhost", ORIGIN + ":444", ORIGIN + ".evil.test", "null", ""):
            headers = {"Origin": origin} if origin else {}
            for method, path in (("POST", "/api/v1/repos"), ("PUT", "/api/v1/apps/a/secrets/K"), ("DELETE", "/api/v1/deployments/1"), ("POST", "/login"), ("POST", "/logout")):
                with self.subTest(origin=origin, method=method, path=path):
                    self.assertEqual(self.request(method, path, "{}", Cookie=cookie, Content_Type=JSON, **headers).status, 403)
        self.assertEqual(ControlPlane.seen, [])

    def test_bodies_must_be_json(self):
        cookie = self.session()
        for content_type in ("text/plain", "application/x-www-form-urlencoded", "text/plain; x=application/json"):
            self.assertEqual(self.request("POST", "/api/v1/repos", "{}", Cookie=cookie, Origin=ORIGIN, Content_Type=content_type).status, 415)
        self.assertEqual(ControlPlane.seen, [])

    def test_the_consoles_own_requests_pass(self):
        cookie = self.session()
        self.assertEqual(self.request("GET", "/api/v1/apps", Cookie=cookie).status, 200)
        self.assertEqual(self.request("POST", "/api/v1/repos", "{}", Cookie=cookie, Origin=ORIGIN, Content_Type=JSON + "; charset=utf-8").status, 200)
        self.assertEqual(self.request("POST", "/api/v1/deployments/1/retry", Cookie=cookie, Origin=ORIGIN).status, 200)
        self.assertEqual(self.request("DELETE", "/api/v1/deployments/1", Cookie=cookie, Origin=ORIGIN).status, 200)
        self.assertEqual(len(ControlPlane.seen), 4)

    def test_a_session_is_still_required(self):
        self.assertEqual(self.request("POST", "/api/v1/repos", "{}", Origin=ORIGIN, Content_Type=JSON).status, 401)
        self.assertEqual(self.request("GET", "/api/v1/apps").status, 401)

    def test_pages_cannot_be_framed(self):
        for path in ("/", "/health"):
            self.assertEqual(self.request("GET", path).getheader("X-Frame-Options"), "DENY")

    def test_bad_lengths_are_rejected(self):
        for length, status in (("-1", 400), ("x", 400), (str(1 << 30), 413)):
            self.assertEqual(self.request("POST", "/login", Origin=ORIGIN, Content_Type=JSON, Content_Length=length).status, status)


class LoginThrottle(ConsoleTest):
    def test_a_neighbour_cannot_reset_the_limit(self):
        statuses = [self.login("wrong", X_Forwarded_For="203.0.113.%d" % i).status for i in range(7)]
        self.assertEqual(statuses, [401] * 5 + [429] * 2)


class LoginThrottleBehindProxy(ConsoleTest):
    trusted = "127.0.0.1"

    def test_only_the_proxys_entry_counts(self):
        statuses = [self.login("wrong", X_Forwarded_For="203.0.113.%d, 198.51.100.7" % i).status for i in range(6)]
        self.assertEqual(statuses, [401] * 5 + [429])
        self.assertEqual(self.login("wrong", X_Forwarded_For="198.51.100.8").status, 401)


if __name__ == "__main__":
    unittest.main()
