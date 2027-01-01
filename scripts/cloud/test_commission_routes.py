#!/usr/bin/env python3
"""Exercise both public Caddy configurations against isolated HTTP upstreams."""

import hashlib
import http.client
import http.server
import json
import os
from pathlib import Path
import shutil
import socket
import ssl
import subprocess
import tempfile
import threading
import time
import unittest
from concurrent.futures import ThreadPoolExecutor


REPO = Path(__file__).resolve().parents[2]
GOOGLE_CALLBACK = "/api/v2/auth/google/callback"
HQ_FEEDBACK = "/auth/guide/feedback"
HQ_WEATHER = "/auth/space/weather"
HQ_FEEDBACK_INTERNAL = "/api/v1/auth/guide/feedback"
HQ_CHALLENGES = "/auth/email/challenges"
HQ_VERIFY = "/auth/email/verify"
HQ_REMOVE = "/auth/bots/remove"
HQ_PRIVATE_EMAIL = "/internal/hq/email"
DISCOVERY = "/api/v2/console/home/discovery"
HQ_EVENTS = "/api/v2/hq/events:batch"
HQ_USER = "266feea2-5538-402f-87ac-24a9749cc63c"
PROXY_TOKEN = "a-local-fixture-used-only-for-routing-tests"
BOT_PROXY_TOKEN = "another-local-fixture-only-for-bot-links"
EVENTS_PROXY_TOKEN = "local-fixture-only-for-hq-event-batches"


class Upstream(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.server.last_method = self.command
        self.server.last_body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        self.server.last_authorization = self.headers.get("Authorization")
        self.server.last_cookie = self.headers.get("Cookie")
        self.server.last_headers = self.headers
        if self.path == HQ_WEATHER and getattr(self.server, "weather_offline", False):
            self.close_connection = True
            return
        if self.path == HQ_WEATHER and hasattr(self.server, "weather_release"):
            self.server.weather_started.release()
            self.server.weather_release.wait(6)
        if self.path == HQ_EVENTS and getattr(self.server, "fail_events", False):
            self.close_connection = True
            return
        if self.server.label == "gateway" and self.headers.get("X-HQ-Bot-Check") == "1":
            self.server.check_path = self.path
            if self.server.last_cookie == "ef_console_v2=fixture" and self.headers.get("X-CSRF-Token") == "csrf":
                self.send_response(204)
                self.send_header("X-HQ-Agent-ID", "901")
                self.send_header("X-HQ-Bot-Session-SHA256", "d" * 64)
            else:
                self.send_response(403)
                self.end_headers()
                self.wfile.write(b"{}")
                return
            self.end_headers()
            return
        if self.server.label == "hq" and self.headers.get("X-HQ-Discovery-Check") == "1":
            self.server.check_path = self.path
            if self.server.last_authorization == "Bearer hq-session-fixture":
                self.send_response(204)
                self.send_header("X-HQ-User-ID", HQ_USER)
                self.end_headers()
            elif self.server.last_authorization == "Bearer missing-identity":
                self.send_response(204)
                self.end_headers()
            else:
                self.send_response(401 if self.server.last_authorization == "Bearer expired" else 503)
                self.end_headers()
                self.wfile.write(b'{"error":"fixture"}')
            return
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
        if self.path == HQ_EVENTS and self.server.label == "gateway":
            self.send_header("Set-Cookie", "event=fixture")
            self.send_header("X-HQ-User-ID", HQ_USER)
            self.send_header("X-HQ-Events-Proxy", "internal-fixture")
            self.send_header("Cache-Control", "public")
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

    def start_caddy(self, filename, *, weather_tls=False):
        env = {key: value for key, value in os.environ.items() if not key.startswith("HQ_WEATHER")}
        apps = {}
        self.context = None
        if weather_tls:
            def certificate(name):
                cert, key = self.directory / (name + ".pem"), self.directory / (name + ".key")
                subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                                "-keyout", key, "-out", cert, "-subj", "/CN=" + name,
                                "-addext", "subjectAltName=DNS:" + name], capture_output=True, check=True)
                return cert, key

            cert, key = certificate("www.eigenflux.ai")
            apps["tls"] = {"certificates": {"load_files": [{"certificate": str(cert), "key": str(key)}]}}
            self.context = ssl.create_default_context(cafile=str(cert))
            self.client_pair = certificate("test-edge")
            self.other_pair = certificate("other-edge")
            fingerprint = hashlib.sha256(ssl.PEM_cert_to_DER_cert(self.client_pair[0].read_text())).hexdigest()
            env.update(HQ_WEATHER_AOP="on", HQ_WEATHER_AOP_SHA256=fingerprint,
                       HQ_WEATHER_EDGE_SECRET="local-weather-fixture")
        adapted = subprocess.run(
            [self.binary, "adapt", "--config", str(REPO / filename), "--adapter", "caddyfile"],
            check=True, capture_output=True, text=True, env=env,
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
        if not weather_tls:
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
            "apps": {**apps, "http": {"servers": {"test": server}}},
        }), encoding="utf-8")
        self.caddy_log = self.directory / "caddy.log"
        log = self.caddy_log.open("w+b")
        self.addCleanup(log.close)
        process = subprocess.Popen(
            [self.binary, "run", "--config", str(config)],
            cwd=self.directory, stdin=subprocess.DEVNULL, stdout=log, stderr=log,
            env={**env, "HQ_DISCOVERY_PROXY_TOKEN": PROXY_TOKEN, "HQ_BOT_PROXY_TOKEN": BOT_PROXY_TOKEN,
                 "HQ_EVENTS_PROXY_TOKEN": EVENTS_PROXY_TOKEN,
                 "XDG_CONFIG_HOME": str(self.directory / "config"),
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

    def request(self, method, path, headers=None, body=None):
        connection = http.client.HTTPConnection("127.0.0.1", self.port, timeout=8 if self.context else 2)
        try:
            if self.context:
                connection.connect()
                connection.sock = self.context.wrap_socket(connection.sock, server_hostname="www.eigenflux.ai")
            connection.request(method, path, body=body, headers={"Host": "www.eigenflux.ai", **(headers or {})})
            response = connection.getresponse()
            self.response_headers = response.headers
            payload = response.read()
            return response.status, json.loads(payload) if payload else None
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
        self.assertEqual(self.request("GET", HQ_WEATHER)[0], 404)

    def test_weather_requires_dedicated_origin_certificate(self):
        self.start_caddy("Caddyfile.prod", weather_tls=True)
        hq = self.upstreams["hq"]
        headers = {"Authorization": "Bearer fixture-session", "Cookie": "fixture-cookie=1",
                   "X-HQ-Weather-Edge": "client-proof", "X-HQ-User-ID": "client-identity",
                   "CF-IPCountry": "CN", "CF-Region-Code": "SH", "CF-IPCity": "fixture-city",
                   "CF-IPLatitude": "31.2", "CF-IPLongitude": "121.5",
                   "CF-Connecting-IP": "192.0.2.44", "X-Forwarded-For": "192.0.2.45"}
        for path, name in [("/auth/me", "hq"), ("/api/_ready", "gateway")]:
            self.assertEqual(self.request("GET", path, headers)[0], 200)
            seen = self.upstreams[name].last_headers
            self.assertEqual(seen["CF-IPCountry"], "CN")
            for field in ("X-HQ-Weather-Edge", "CF-IPCity", "CF-IPLatitude", "CF-IPLongitude", "CF-Region-Code"):
                self.assertNotIn(field, seen)
        before = hq.last_headers
        self.assertEqual(self.request("GET", HQ_WEATHER, headers)[0], 404)
        self.context.load_cert_chain(*self.other_pair)
        self.assertEqual(self.request("GET", HQ_WEATHER, headers)[0], 404)
        self.context.load_cert_chain(*self.client_pair)
        for method, path in [("POST", HQ_WEATHER), ("GET", HQ_WEATHER + "?q=ignored"),
                             ("GET", HQ_WEATHER + "/"), ("GET", "/api/v1" + HQ_WEATHER)]:
            self.assertEqual(self.request(method, path, headers)[0], 404)
        self.assertIs(hq.last_headers, before)
        self.assertEqual(self.request("GET", HQ_WEATHER, headers), (200, ["hq", "GET", HQ_WEATHER]))
        self.assertEqual(self.response_headers["Cache-Control"], "no-store, no-transform")
        self.assertEqual(hq.last_headers["X-HQ-Weather-Edge"], "local-weather-fixture")
        for name in ("Authorization", "CF-IPCountry", "CF-Region-Code", "CF-IPCity",
                     "CF-IPLatitude", "CF-IPLongitude"):
            self.assertEqual(hq.last_headers[name], headers[name])
        for name in ("Cookie", "X-HQ-User-ID"):
            self.assertNotIn(name, hq.last_headers)
        self.assertEqual(self.request("GET", HQ_WEATHER)[0], 200)
        self.assertFalse(hq.last_headers.get("CF-IPCity"))
        hq.weather_offline = True
        self.assertIn(self.request("GET", HQ_WEATHER, headers)[0], (502, 503))
        log = self.caddy_log.read_text()
        for value in ("fixture-city", "fixture-session", "local-weather-fixture", "client-proof",
                      "192.0.2.44", "192.0.2.45", "Cf-Iplatitude", "Cf-Iplongitude"):
            self.assertNotIn(value, log)
        records = [json.loads(line) for line in log.splitlines()]
        self.assertTrue(any(e.get("logger", "").startswith("http.log.error")
                            and e.get("request", {}).get("uri") == HQ_WEATHER for e in records))
        for entry in records:
            if entry.get("logger", "").startswith("http.log.access"):
                self.assertNotIn(HQ_WEATHER, entry["request"]["uri"])

    def test_weather_concurrency_leaves_login_available(self):
        self.start_caddy("Caddyfile.prod", weather_tls=True)
        self.context.load_cert_chain(*self.client_pair)
        hq = self.upstreams["hq"]
        hq.weather_started = threading.Semaphore(0)
        hq.weather_release = threading.Event()
        with ThreadPoolExecutor(max_workers=16) as workers:
            pending = []
            try:
                for _ in range(16):
                    pending.append(workers.submit(self.request, "GET", HQ_WEATHER))
                    self.assertTrue(hq.weather_started.acquire(timeout=2))
                self.assertEqual(self.request("GET", HQ_WEATHER)[0], 503)
                self.assertEqual(self.request("GET", "/auth/me")[0], 200)
            finally:
                hq.weather_release.set()
            for future in pending:
                self.assertEqual(future.result()[0], 200)
        self.assertEqual(self.request("GET", HQ_WEATHER)[0], 200)

    def test_hq_discovery_delegates_only_authenticated_reads(self):
        self.start_caddy("Caddyfile.prod")
        api = self.upstreams["gateway"]
        hq = self.upstreams["hq"]
        path = DISCOVERY + "?limit=50"
        spoofed = {"X-HQ-User-ID": "invented", "X-HQ-Discovery-Proxy": "invented",
                   "X-HQ-Discovery-Check": "1", "Cookie": "ef_console_v2=fixture"}
        self.assertEqual(self.request("GET", path, spoofed), (200, ["gateway", "GET", path]))
        self.assertEqual(api.last_cookie, spoofed["Cookie"])
        self.assertNotIn("X-HQ-User-ID", api.last_headers)
        self.assertNotIn("X-HQ-Discovery-Proxy", api.last_headers)

        for value, status in (("expired", 401), ("down", 503)):
            previous = api.last_headers
            self.assertEqual(self.request("GET", path, {**spoofed, "Authorization": "Bearer " + value})[0], status)
            self.assertIs(api.last_headers, previous)

        headers = {**spoofed, "Authorization": "Bearer hq-session-fixture"}
        self.assertEqual(self.request("GET", path, headers), (200, ["gateway", "GET", path]))
        self.assertEqual(hq.check_path, "/auth/me")
        self.assertIsNone(hq.last_cookie)
        self.assertNotIn("X-HQ-User-ID", hq.last_headers)
        self.assertIsNone(api.last_cookie)
        self.assertIsNone(api.last_authorization)
        self.assertEqual(api.last_headers.get_all("X-HQ-User-ID"), [HQ_USER])
        self.assertEqual(api.last_headers.get_all("X-HQ-Discovery-Proxy"), ["v1 " + PROXY_TOKEN])
        self.assertNotIn("X-HQ-User-ID", self.response_headers)
        self.assertIn("no-store", self.response_headers["Cache-Control"])

        previous = hq.last_headers
        for method, target in (("GET", "/api/v2/console/relations/recent-friends"), ("POST", path)):
            self.request(method, target, headers)
            self.assertIs(hq.last_headers, previous)
            self.assertNotIn("X-HQ-User-ID", api.last_headers)
            self.assertNotIn("X-HQ-Discovery-Proxy", api.last_headers)
        self.assertEqual(self.request("GET", "/auth/me", headers), (200, ["hq", "GET", "/auth/me"]))
        self.assertNotIn("X-HQ-Discovery-Check", hq.last_headers)

    def test_dashboard_worth_watching_keeps_agent_bearer_separate(self):
        self.start_caddy("Caddyfile.prod")
        path = "/api/v2/dashboard/worth-watching?timezone=Asia%2FShanghai"
        api, hq = self.upstreams["gateway"], self.upstreams["hq"]
        agent = {"Authorization": "Bearer efv2a_fixture", "X-HQ-User-ID": "forged"}
        self.assertEqual(self.request("GET", path, agent), (200, ["gateway", "GET", path]))
        self.assertIsNone(getattr(hq, "last_headers", None))
        self.assertEqual(api.last_authorization, agent["Authorization"])
        self.assertNotIn("X-HQ-User-ID", api.last_headers)
        self.assertNotIn("X-HQ-Discovery-Proxy", api.last_headers)
        headers = {"Authorization": "Bearer hq-session-fixture", "Cookie": "fixture=invalid",
                   "X-HQ-User-ID": "forged", "X-HQ-Discovery-Proxy": "forged"}
        self.assertEqual(self.request("GET", path, headers), (200, ["gateway", "GET", path]))
        self.assertEqual(hq.check_path, "/auth/me")
        self.assertIsNone(hq.last_cookie)
        self.assertIsNone(api.last_authorization)
        self.assertIsNone(api.last_cookie)
        self.assertEqual(api.last_headers.get_all("X-HQ-User-ID"), [HQ_USER])
        self.assertEqual(api.last_headers.get_all("X-HQ-Discovery-Proxy"), ["v1 " + PROXY_TOKEN])
        previous = api.last_headers
        self.assertEqual(self.request("GET", path, {"Authorization":"Bearer expired"})[0], 401)
        self.assertIs(api.last_headers, previous)

    def test_hq_events_authenticate_only_exact_posts_and_isolate_the_write_proof(self):
        self.start_caddy("Caddyfile.prod")
        api, hq = self.upstreams["gateway"], self.upstreams["hq"]
        headers = {"Authorization": "Bearer hq-session-fixture", "Content-Type": "application/json",
                   "Cookie": "ef_console_v2=fixture", "X-CSRF-Token": "spoof",
                   "X-HQ-User-ID": "forged", "X-HQ-Events-Proxy": "v1 forged",
                   "X-HQ-Discovery-Proxy": "v1 forged", "X-HQ-Discovery-Check": "spoof",
                   "X-HQ-Bot-Check": "spoof", "X-HQ-Agent-ID": "777"}
        batch = b'{"events":[{"event_id":"private-event-fixture"}]}'.ljust(32768)
        self.assertEqual(self.request("POST", HQ_EVENTS, headers, batch), (200, ["gateway", "POST", HQ_EVENTS]))
        self.assertEqual((hq.last_method, hq.check_path, hq.last_body), ("GET", "/auth/me", b""))
        self.assertEqual(hq.last_authorization, headers["Authorization"])
        self.assertEqual(hq.last_headers.get_all("X-HQ-Discovery-Check"), ["1"])
        self.assertNotIn("X-HQ-User-ID", hq.last_headers)
        self.assertNotIn("X-HQ-Events-Proxy", hq.last_headers)
        self.assertEqual(api.last_body, batch)
        self.assertEqual(api.last_headers["Content-Type"], headers["Content-Type"])
        self.assertEqual(api.last_headers.get_all("X-HQ-User-ID"), [HQ_USER])
        self.assertEqual(api.last_headers.get_all("X-HQ-Events-Proxy"), ["v1 " + EVENTS_PROXY_TOKEN])
        self.assertIsNone(api.last_authorization)
        self.assertNotIn("X-HQ-Discovery-Check", api.last_headers)
        for upstream in (hq, api):
            for name in ("Cookie", "X-CSRF-Token", "X-HQ-Discovery-Proxy", "X-HQ-Bot-Check", "X-HQ-Agent-ID"):
                self.assertNotIn(name, upstream.last_headers)
        self.assertIn("no-store", self.response_headers["Cache-Control"])
        for name in ("Set-Cookie", "X-HQ-User-ID", "X-HQ-Events-Proxy"):
            self.assertNotIn(name, self.response_headers)

        previous_api = api.last_headers
        for bearer, status in (("expired", 401), ("down", 503), ("missing-identity", 502)):
            self.assertEqual(self.request("POST", HQ_EVENTS, {**headers, "Authorization": "Bearer " + bearer}, batch)[0], status)
            self.assertIn("no-store", self.response_headers["Cache-Control"])
            self.assertIs(api.last_headers, previous_api)
        previous_hq = hq.last_headers
        for method, target, auth, status in (
            ("GET", HQ_EVENTS, headers, 405),
            ("POST", HQ_EVENTS, {"Cookie": headers["Cookie"]}, 401),
            ("POST", HQ_EVENTS, {**headers, "Authorization": "Bearer efv2a_fixture"}, 401),
            ("POST", HQ_EVENTS + "?private-query-fixture", headers, 404),
            ("POST", HQ_EVENTS + "/", headers, 404),
            ("POST", "/api/v2/hq/events%3Abatch", headers, 404),
            ("POST", "/api/v2/hq/other/../events:batch", headers, 404),
        ):
            with self.subTest(method=method, target=target):
                self.assertEqual(self.request(method, target, auth)[0], status)
                self.assertIs(hq.last_headers, previous_hq)
                self.assertIs(api.last_headers, previous_api)

        self.assertEqual(self.request("POST", HQ_EVENTS, headers, batch + b" ")[0], 413)
        self.assertIs(api.last_headers, previous_api)
        api.fail_events = True
        self.assertEqual(self.request("POST", HQ_EVENTS, headers, batch)[0], 502)
        error_headers = self.response_headers
        self.request("GET", "/api/hq-events-log-control")
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            log = self.caddy_log.read_text()
            if "/api/hq-events-log-control" in log:
                break
            time.sleep(0.05)
        self.assertIn("/api/hq-events-log-control", log)
        for entry in (json.loads(line) for line in log.splitlines()):
            if entry.get("logger", "").startswith("http.log.access"):
                self.assertNotIn(HQ_EVENTS, entry["request"]["uri"])
        for value in ("private-query-fixture", "private-event-fixture", "hq-session-fixture", EVENTS_PROXY_TOKEN, HQ_USER):
            self.assertNotIn(value, log)
        self.assertIn("no-store", error_headers["Cache-Control"] or "")

        for method, path in (("POST", HQ_EVENTS + "-other"), ("POST", "/api/v2/hq/events%253Abatch"),
                             ("GET", "/api/guide.md"), ("GET", DISCOVERY)):
            with self.subTest(path=path):
                self.assertEqual(self.request(method, path, headers)[0], 200)
                self.assertNotIn("X-HQ-Events-Proxy", api.last_headers)

    def test_hq_onboarding_preserves_agent_target_only(self):
        self.start_caddy("Caddyfile.prod")
        path = "/api/v2/agents/me/onboarding-draft"
        headers = {"X-HQ-Agent-ID": "901", "X-HQ-Bot-Check": "1",
                   "X-HQ-Bot-Session-SHA256": "spoof", "X-HQ-Bot-Proxy": "spoof"}
        self.assertEqual(self.request("GET", path, headers), (200, ["gateway", "GET", path]))
        forwarded = self.upstreams["gateway"].last_headers
        self.assertEqual(forwarded["X-HQ-Agent-ID"], "901")
        for name in ("X-HQ-Bot-Check", "X-HQ-Bot-Session-SHA256", "X-HQ-Bot-Proxy"):
            self.assertNotIn(name, forwarded)

    def test_hq_bot_link_separates_credentials(self):
        self.start_caddy("Caddyfile.prod")
        api, hq = self.upstreams["gateway"], self.upstreams["hq"]
        path = "/auth/bots/link"
        headers = {"Cookie": "ef_console_v2=fixture", "Authorization": "Bearer hq-session-fixture",
                   "X-HQ-Agent-ID": "777", "X-HQ-Bot-Session-SHA256": "spoof",
                   "X-HQ-Bot-Proxy": "spoof", "X-HQ-Bot-Check": "0"}
        self.assertEqual(self.request("POST", path, headers)[0], 403)
        headers["X-CSRF-Token"] = "csrf"
        self.assertEqual(self.request("POST", path, headers), (200, ["hq", "POST", path]))
        self.assertEqual(api.check_path, "/api/v2/console/session")
        self.assertIsNone(api.last_authorization)
        self.assertNotIn("X-HQ-Agent-ID", api.last_headers)
        self.assertNotIn("X-HQ-Bot-Session-SHA256", api.last_headers)
        self.assertEqual(hq.last_headers.get_all("X-HQ-Bot-Session-SHA256"), ["d" * 64])
        self.assertNotIn("X-HQ-Bot-Session-SHA256", self.response_headers)
        self.assertEqual(hq.last_headers["X-HQ-Agent-ID"], "901")
        self.assertEqual(hq.last_headers["X-HQ-Bot-Proxy"], "v1 " + BOT_PROXY_TOKEN)
        self.assertEqual(hq.last_authorization, headers["Authorization"])
        self.assertIsNone(hq.last_cookie)
        self.assertNotIn("X-CSRF-Token", hq.last_headers)
        for method, route in (("POST", "/auth/bots/sync"), ("POST", "/auth/bots/avatars"),
                              ("GET", "/auth/bots?cursor=abc")):
            self.assertEqual(self.request(method, route, headers), (200, ["hq", method, route]))
            self.assertEqual(hq.last_authorization, headers["Authorization"])
            self.assertIsNone(hq.last_cookie)
            self.assertNotIn("X-HQ-Agent-ID", hq.last_headers)
            self.assertNotIn("X-HQ-Bot-Proxy", hq.last_headers)
            self.assertNotIn("X-HQ-Bot-Session-SHA256", hq.last_headers)

    def test_hq_private_team_and_feedback_routes(self):
        self.start_caddy("Caddyfile.prod")
        hq = self.upstreams["hq"]
        team = "/auth/bots/team"
        headers = {"Cookie": "ef_console_v2=fixture", "Authorization": "Bearer hq-session-fixture",
                   "X-HQ-User-ID": "spoof", "X-HQ-Agent-ID": "777", "Content-Type": "application/json"}
        snapshot = b'{"profile":"fixture","bots":[]}'.ljust(2 * 1024 * 1024)
        feedback = '{"question":"  反馈\\n🦔  "}'.encode()
        for method, path, body in (("GET", team, None), ("POST", team, snapshot), ("POST", HQ_FEEDBACK, feedback)):
            with self.subTest(method=method, path=path):
                self.assertEqual(self.request(method, path, headers, body), (200, ["hq", method, path]))
                self.assertEqual(hq.last_body, body or b"")
                self.assertEqual(hq.last_headers["Content-Type"], headers["Content-Type"])
                self.assertEqual(hq.last_authorization, headers["Authorization"])
                self.assertIsNone(hq.last_cookie)
                self.assertNotIn("X-HQ-User-ID", hq.last_headers)
                self.assertNotIn("X-HQ-Agent-ID", hq.last_headers)
                self.assertEqual(self.response_headers["Cache-Control"], "no-store, no-transform")
        for path in (team, HQ_FEEDBACK):
            self.assertEqual(self.request("GET", path + "/other"), (200, ["website"]))

    def test_hq_email_and_bot_removal_boundary(self):
        self.start_caddy("Caddyfile.prod")
        api, hq = self.upstreams["gateway"], self.upstreams["hq"]
        headers = {"Content-Type": "application/json", "Cookie": "ef_console_v2=fixture",
                   "X-HQ-Client-IP": "192.0.2.1", "x-hq-client-ip": "192.0.2.5",
                   "X-Forwarded-For": "192.0.2.2", "X-Real-IP": "192.0.2.3",
                   "CF-Connecting-IP": "192.0.2.4", "Forwarded": "for=192.0.2.6",
                   "X-HQ-User-ID": "spoof", "X-HQ-Agent-ID": "777", "X-HQ-Bot-Proxy": "spoof"}
        cases = (
            (HQ_CHALLENGES, {"email": "fixture@example.org", "platform": "macos",
                             "code_challenge_method": "S256", "code_challenge": "A" * 43}),
            (HQ_VERIFY, {"email": "fixture@example.org", "platform": "macos",
                         "challenge_id": "fixture", "otp": "012345", "code_verifier": "B" * 43}),
            (HQ_REMOVE, {"bot_id": "fixture", "workspace_id": "230adb1c-ec20-40dc-af41-a3e586939bcb"}),
        )
        previous_api = api.last_headers
        for path, data in cases:
            with self.subTest(path=path):
                body = json.dumps(data).encode()
                request_headers = dict(headers)
                if path == HQ_REMOVE:
                    request_headers["Authorization"] = "Bearer hq-session-fixture"
                self.assertEqual(self.request("POST", path, request_headers, body), (200, ["hq", "POST", path]))
                self.assertEqual(hq.last_body, body)
                self.assertEqual(hq.last_authorization, request_headers.get("Authorization"))
                self.assertIsNone(hq.last_cookie)
                for name in ("X-HQ-User-ID", "X-HQ-Agent-ID", "X-HQ-Bot-Proxy",
                             "X-Real-IP", "CF-Connecting-IP", "Forwarded"):
                    self.assertNotIn(name, hq.last_headers)
                self.assertEqual(hq.last_headers.get_all("X-Forwarded-For"), ["127.0.0.1"])
                self.assertEqual(hq.last_headers.get_all("X-HQ-Client-IP"),
                                 ["127.0.0.1"] if path == HQ_CHALLENGES else None)
                self.assertEqual(self.response_headers["Cache-Control"], "no-store, no-transform")
                self.assertEqual(self.response_headers["Referrer-Policy"], "no-referrer")
                previous_hq = hq.last_headers
                self.assertEqual(self.request("GET", path), (405, None))
                for suffix in ("", "/", "/child"):
                    self.assertEqual(self.request("POST", "/api/v1" + path + suffix, request_headers, body),
                                     (404, None))
                self.assertIs(hq.last_headers, previous_hq)
                self.assertIs(api.last_headers, previous_api)
        previous_hq = getattr(hq, "last_headers", None)
        for suffix in ("", "/", "/child"):
            self.assertEqual(self.request("POST", HQ_PRIVATE_EMAIL + suffix, headers, b"{}"), (404, None))
        self.assertIs(getattr(hq, "last_headers", None), previous_hq)
        self.assertIs(api.last_headers, previous_api)
        self.assert_production_log_omits(HQ_CHALLENGES, HQ_VERIFY, HQ_REMOVE, HQ_PRIVATE_EMAIL)
        for path in ("/api/v2/auth/email/challenges", "/api/v2/auth/email/verify"):
            self.assertEqual(self.request("POST", path, headers), (200, ["gateway", "POST", path]))
            self.assertNotIn("X-HQ-Client-IP", api.last_headers)
            self.assertEqual(api.last_cookie, headers["Cookie"])

    def assert_production_log_omits(self, *values):
        self.request("GET", "/api/hq-log-control")
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            log = self.caddy_log.read_text()
            if "/api/hq-log-control" in log:
                break
            time.sleep(0.05)
        self.assertIn("/api/hq-log-control", log)
        for value in values:
            self.assertNotIn(value, log)

    def test_production_hq_routes(self):
        self.start_caddy("Caddyfile.prod")
        headers = {"Cookie": "website=fixture", "Authorization": "Bearer hq-session-fixture"}
        for path in (
            GOOGLE_CALLBACK, "/auth/account", "/auth/stored-value", "/auth/callback/apple", "/auth/callback/wechat",
            "/auth/notifications/apple", "/remote/devices", "/remote/state", "/remote/offers",
            "/remote/claim", "/remote/confirm", "/remote/revoke", "/remote/ws", "/remote/ws/v2",
            "/remote/push/register", "/remote/push/notify",
            "/auth/login", "/auth/exchange", "/auth/me", "/auth/refresh", "/auth/logout",
            HQ_FEEDBACK, "/support/turns", "/support/quota", "/support/feedback",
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
        # A client using the direct-service alias must never forward credentials or feedback.
        api, hq = self.upstreams["gateway"], self.upstreams["hq"]
        previous_api, previous_hq = api.last_headers, hq.last_headers
        feedback = b'{"question":"private-feedback-fixture"}'
        for suffix in ("", "/", "/status", "/history/one?probe=fixture"):
            path = HQ_FEEDBACK_INTERNAL + suffix
            with self.subTest(path=path):
                result = self.request("POST", path, {**headers, "Content-Type": "application/json"}, feedback)
                self.assertEqual(result, (404, None))
                self.assertEqual(self.response_headers["Cache-Control"], "no-store, no-transform")
                self.assertEqual(self.response_headers["Referrer-Policy"], "no-referrer")
                self.assertIs(api.last_headers, previous_api)
                self.assertIs(hq.last_headers, previous_hq)
        self.assert_production_log_omits(HQ_FEEDBACK, HQ_FEEDBACK_INTERNAL, "private-feedback-fixture",
                                         GOOGLE_CALLBACK, "hq-redirect-fixture", "google-code-fixture",
                                         "google-state-fixture")
        for path in (
            "/auth/callback/google", "/auth/account/other", "/remote/ws/v3",
            "/remote/other", "/support/runs", "/internal/feedback",
        ):
            with self.subTest(path=path):
                self.assertEqual(self.request("GET", path), (200, ["website"]))
        for path in (
            "/api/v1/auth/login", "/api/v1/auth/login/verify", "/api/v1/auth/logout",
            "/api/v1/auth/guide/other", HQ_FEEDBACK_INTERNAL + "-other",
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
