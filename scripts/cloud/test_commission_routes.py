#!/usr/bin/env python3
"""Exercise both public Caddy configurations against isolated HTTP upstreams."""

import http.client
import http.server
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile
import threading
import time
import unittest


REPO = Path(__file__).resolve().parents[2]
GOOGLE_CALLBACK = "/api/v2/auth/google/callback"


class Upstream(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.rfile.read(int(self.headers.get("Content-Length", "0")))
        self.server.last_authorization = self.headers.get("Authorization")
        self.server.last_cookie = self.headers.get("Cookie")
        body = json.dumps([self.server.label, self.command, self.path]).encode()
        missing = self.server.label == "gateway" and self.path.startswith(
            "/api/v1/order-preparations"
        )
        if self.server.label == "hq" and self.path.startswith(GOOGLE_CALLBACK + "?"):
            self.send_response(303)
            self.send_header("Location", "ai.eigenflux.hq:/auth/callback?code=hq-redirect-fixture")
            self.send_header("Set-Cookie", "website=fixture")
        else:
            self.send_response(404 if missing else 200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    do_POST = do_GET
    do_DELETE = do_GET

    def log_message(self, *_args):
        pass


def isolate_backends(node, replacements, website):
    if isinstance(node, dict):
        if "dial" in node:
            node["dial"] = replacements[node["dial"]]
        if node.get("root") == "/var/www/eigenflux/dist":
            node["root"] = str(website)
        for value in node.values():
            isolate_backends(value, replacements, website)
    elif isinstance(node, list):
        for value in node:
            isolate_backends(value, replacements, website)


class CommissionRoutesTest(unittest.TestCase):
    def setUp(self):
        self.binary = os.environ.get("CADDY_BIN") or shutil.which("caddy")
        if not self.binary:
            raise RuntimeError("Install Caddy or set CADDY_BIN before running this test")
        self.temp = tempfile.TemporaryDirectory(prefix="eigenflux-commission-routes-")
        self.addCleanup(self.temp.cleanup)
        self.directory = Path(self.temp.name)
        self.dials = {}
        self.upstreams = {}
        for label, ports in (
            ("commission", (8090,)), ("gateway", (8080, 8088, 3000)),
            ("products", (8093,)), ("hq", (18084,)),
        ):
            server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
            server.label = label
            self.upstreams[label] = server
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            self.addCleanup(server.server_close)
            self.addCleanup(server.shutdown)
            for port in ports:
                self.dials[f"127.0.0.1:{port}"] = f"127.0.0.1:{server.server_port}"

    def start_caddy(self, filename):
        adapted = subprocess.run(
            [self.binary, "adapt", "--config", str(REPO / filename), "--adapter", "caddyfile"],
            check=True, capture_output=True, text=True,
        )
        adapted_config = json.loads(adapted.stdout)
        servers = adapted_config["apps"]["http"]["servers"]
        self.assertEqual(len(servers), 1)
        server = next(iter(servers.values()))
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            self.port = listener.getsockname()[1]
        # Preserve routing and log-skip behavior; isolate all listeners and outputs.
        server["listen"] = [f"127.0.0.1:{self.port}"]
        server["automatic_https"] = {"disable": True}
        server.pop("tls_connection_policies", None)
        # Exercise log_skip even when the production template omits the host's access logger.
        server.setdefault("logs", {})
        self.access_log = self.directory / "access.log"
        logging = adapted_config.get("logging", {})
        for logger in logging.get("logs", {}).values():
            writer = logger.get("writer", {})
            if writer.get("output") == "file":
                writer["filename"] = str(self.access_log)
        website = self.directory / "website"
        website.mkdir()
        (website / "index.html").write_text('["website"]', encoding="utf-8")
        isolate_backends(server, self.dials, website)
        config = self.directory / "caddy.json"
        config.write_text(json.dumps({
            "admin": {"disabled": True},
            "logging": logging,
            "apps": {"http": {"servers": {"test": server}}},
        }), encoding="utf-8")
        self.caddy_log = self.directory / "caddy.log"
        log = self.caddy_log.open("w+b")
        self.addCleanup(log.close)
        process = subprocess.Popen(
            [self.binary, "run", "--config", str(config)],
            cwd=self.directory, stdin=subprocess.DEVNULL, stdout=log, stderr=log,
            env={**os.environ, "XDG_CONFIG_HOME": str(self.directory / "config"),
                 "XDG_DATA_HOME": str(self.directory / "data")},
        )

        def stop():
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait(timeout=5)

        self.addCleanup(stop)
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            if process.poll() is not None:
                log.seek(0)
                self.fail(log.read().decode())
            try:
                if self.request("GET", "/api/_ready")[0] == 200:
                    return
            except (OSError, http.client.HTTPException):
                pass
            time.sleep(0.05)
        self.fail("Local Caddy did not become ready")

    def request(self, method, path, headers=None):
        connection = http.client.HTTPConnection("127.0.0.1", self.port, timeout=2)
        try:
            connection.request(method, path, headers={"Host": "www.eigenflux.ai", **(headers or {})})
            response = connection.getresponse()
            self.response_headers = response.headers
            return response.status, json.loads(response.read())
        finally:
            connection.close()

    def check_routes(self, filename):
        self.start_caddy(filename)
        cases = [
            ("POST", "/api/v1/wallet/kyc/authorization", "commission"),
            ("GET", "/api/v1/public/wallet/kyc/launch?ticket=fixture", "commission"),
            ("GET", "/api/v1/public/wallet/kyc/callback?state=fixture&auth_code=fixture", "commission"),
            ("GET", "/api/v1/public/wallet/kyc/result", "commission"),
            ("GET", "/api/v1/public/wallet/unrelated", "gateway"),
            ("GET", "/api/v1/public/commissions/42", "commission"),
            ("GET", "/api/v1/public/commissions/42/reviews?commission_version=2&cursor=next", "commission"),
            ("GET", "/api/v1/public/unrelated", "gateway"),
            ("GET", "/api/v1/public/commissions-other/42", "gateway"),
            ("POST", "/api/v1/order-preparations", "commission"),
            ("GET", "/api/v1/order-preparations/51", "commission"),
            ("POST", "/api/v1/order-preparations/51/uploads", "commission"),
            ("POST", "/api/v1/order-preparations/51/uploads/confirm", "commission"),
            ("GET", "/api/v1/order-preparations/51/download?logical_path=inputs%2Frequest.txt", "commission"),
            ("POST", "/api/v1/orders", "commission"),
            ("POST", "/api/v1/orders/51/uploads", "commission"),
            ("POST", "/api/v1/orders/51/after-sales", "commission"),
            ("GET", "/api/v1/commissions/42", "commission"),
            ("GET", "/api/v1/commissions/search?q=test", "gateway"),
            ("GET", "/api/v1/commissions/recommendations", "gateway"),
            ("GET", "/api/v2/console/trade/orders/42", "commission"),
            ("GET", "/api/v2/console/trade/orders/42?view=fixture", "commission"),
            ("POST", "/api/v2/console/trade/orders/42", "gateway"),
            ("GET", "/api/v2/console/trade/orders", "gateway"),
            ("GET", "/api/v2/console/trade/orders/0", "gateway"),
            ("GET", "/api/v2/console/trade/orders/042", "gateway"),
            ("GET", "/api/v2/console/trade/orders/42/", "gateway"),
            ("GET", "/api/v2/console/trade/orders/42/payment", "gateway"),
            ("GET", "/api/v2/console/bff/trade/orders/42", "gateway"),
            ("POST", "/api/v2/console/bff/trade/orders/42/after-sales", "gateway"),
            ("GET", "/api/v1/profile", "gateway"),
        ]
        for method, path, upstream in cases:
            with self.subTest(method=method, path=path):
                self.assertEqual(self.request(method, path), (200, [upstream, method, path]))
        self.request("GET", "/api/v2/console/trade/orders/42", {
            "Authorization": "Bearer agent-session-fixture",
        })
        self.assertEqual(self.upstreams["commission"].last_authorization,
                         "Bearer agent-session-fixture")

    def test_development_routes(self):
        self.check_routes("Caddyfile.dev")

    def test_production_routes(self):
        self.check_routes("Caddyfile.prod")

    def test_production_hq_routes(self):
        self.start_caddy("Caddyfile.prod")
        headers = {"Cookie": "website=fixture", "Authorization": "Bearer hq-session-fixture"}
        for path in (
            GOOGLE_CALLBACK, "/auth/account", "/auth/callback/apple", "/auth/callback/wechat",
            "/auth/notifications/apple", "/remote/devices", "/remote/state", "/remote/offers",
            "/remote/claim", "/remote/confirm", "/remote/revoke", "/remote/ws", "/remote/ws/v2",
            "/remote/push/register", "/remote/push/notify",
            "/auth/login", "/auth/exchange", "/auth/me", "/auth/refresh", "/auth/logout",
            "/support/turns", "/support/quota", "/support/feedback",
        ):
            method = "POST"
            if path in ("/auth/me", "/support/quota", "/remote/ws", "/remote/ws/v2"):
                method = "GET"
            elif path == "/auth/account":
                method = "DELETE"
            with self.subTest(path=path):
                self.assertEqual(self.request(method, path, headers), (200, ["hq", method, path]))
                self.assertIsNone(self.upstreams["hq"].last_cookie)
                self.assertEqual(self.upstreams["hq"].last_authorization, headers["Authorization"])
                self.assertEqual(self.response_headers["Cache-Control"], "no-store, no-transform")
        self.assertEqual(self.request("GET", GOOGLE_CALLBACK), (200, ["hq", "GET", GOOGLE_CALLBACK]))
        self.assertEqual(self.response_headers["Cache-Control"], "no-store, no-transform")
        self.assertEqual(self.response_headers["Referrer-Policy"], "no-referrer")
        target = GOOGLE_CALLBACK + "?code=google-code-fixture&state=google-state-fixture"
        self.assertEqual(self.request("GET", target, headers), (303, ["hq", "GET", target]))
        self.assertIsNone(self.upstreams["hq"].last_cookie)
        self.assertNotIn("Set-Cookie", self.response_headers)
        self.assertEqual(self.response_headers["Referrer-Policy"], "no-referrer")
        self.assertEqual(self.response_headers["Location"], "ai.eigenflux.hq:/auth/callback?code=hq-redirect-fixture")
        self.request("GET", "/api/hq-log-control")
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            log = self.caddy_log.read_text()
            if "/api/hq-log-control" in log:
                break
            time.sleep(0.05)
        self.assertIn("/api/hq-log-control", log)
        for value in (GOOGLE_CALLBACK, "hq-redirect-fixture", "google-code-fixture", "google-state-fixture"):
            self.assertNotIn(value, log)
        for path in (
            "/auth/callback/google", "/auth/account/other", "/remote/ws/v3",
            "/remote/other", "/support/runs", "/internal/feedback",
        ):
            with self.subTest(path=path):
                self.assertEqual(self.request("GET", path), (200, ["website"]))
        for path in (
            "/api/v1/auth/login", "/api/v1/auth/login/verify", "/api/v1/auth/logout",
            "/api/v2/auth/email/challenges", "/api/v2/auth/email/verify", GOOGLE_CALLBACK + "/other",
        ):
            with self.subTest(path=path):
                self.assertEqual(self.request("POST", path, headers), (200, ["gateway", "POST", path]))
                self.assertEqual(self.upstreams["gateway"].last_cookie, headers["Cookie"])

    def test_browser_handoff_omits_sensitive_access_logs(self):
        self.start_caddy("Caddyfile.dev")
        self.request("GET", "/api/v1/public/wallet/kyc/launch?ticket=private-launch-fixture")
        self.request("GET", "/api/v1/public/wallet/kyc/callback?auth_code=private-code-fixture")
        self.request("GET", "/api/privacy-control-fixture")
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            content = self.access_log.read_text() if self.access_log.exists() else ""
            if "/api/privacy-control-fixture" in content:
                break
            time.sleep(0.05)
        self.assertIn("/api/privacy-control-fixture", content)
        self.assertNotIn("private-launch-fixture", content)
        self.assertNotIn("private-code-fixture", content)


if __name__ == "__main__":
    unittest.main(verbosity=2)
