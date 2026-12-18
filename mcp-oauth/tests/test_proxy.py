from base64 import urlsafe_b64encode
from contextlib import contextmanager
from dataclasses import replace
from hashlib import sha256
from html.parser import HTMLParser
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Thread
import time
import unittest
from unittest.mock import patch
from urllib.parse import parse_qs, urlsplit

from cryptography.hazmat.primitives.asymmetric import rsa
from fastmcp import settings
import jwt
from starlette.testclient import TestClient

from proxy import Config, create_app

PUBLIC = "https://proxy.example"
CALLBACK = "https://chatgpt.com/connector_platform_oauth_redirect"
RELAY_TOKEN = "test-relay-token"
SCOPES = "openid offline_access"
PROTOCOL = "2025-11-25"
TOOLS = ["search_activities", "get_activity", "get_activity_series"]


class ConsentForm(HTMLParser):
    def __init__(self, html):
        super().__init__()
        self.fields = {}
        self.feed(html)

    def handle_starttag(self, tag, attrs):
        fields = dict(attrs)
        if tag == "input" and fields.get("name") in ("txn_id", "csrf_token"):
            self.fields[fields["name"]] = fields["value"]


class FakeServices:
    def __init__(self):
        self.key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        self.backend_requests = []
        self.upstream_challenge = None
        self.refresh_subject = "owner"

    @contextmanager
    def run(self):
        services = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format, *args):
                pass

            def respond(self, body=None, status=200):
                payload = b"" if body is None else json.dumps(body).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def do_GET(self):
                if self.path == "/.well-known/openid-configuration":
                    self.respond(services.discovery())
                elif self.path == "/keys":
                    key = json.loads(jwt.algorithms.RSAAlgorithm.to_jwk(services.key.public_key()))
                    self.respond({"keys": [dict(key, kid="test", alg="RS256", use="sig")]})
                else:
                    self.respond({"error": "not found"}, 404)

            def do_POST(self):
                payload = self.rfile.read(int(self.headers.get("Content-Length", "0")))
                if self.path == "/dex-token":
                    form = parse_qs(payload.decode())
                    if form.get("grant_type") == ["refresh_token"]:
                        if form.get("refresh_token") != ["dex-refresh"]:
                            self.respond({"error": "invalid_grant"}, 400)
                            return
                        subject = services.refresh_subject
                        audience = "relay-proxy"
                    else:
                        verifier = form.get("code_verifier", [""])[0]
                        if services.upstream_challenge != pkce(verifier):
                            self.respond({"error": "invalid_grant"}, 400)
                            return
                        code = form.get("code", [""])[0]
                        subject = "different-user" if code == "other" else "owner"
                        audience = "wrong-audience" if code == "wrong-audience" else "relay-proxy"
                    self.respond({
                        "access_token": "opaque-dex-access-token",
                        "refresh_token": "dex-refresh",
                        "id_token": services.id_token(subject, audience),
                        "token_type": "Bearer",
                        "scope": SCOPES,
                        "expires_in": 3600,
                    })
                elif self.path == "/mcp":
                    message = json.loads(payload)
                    services.backend_requests.append(
                        (message["method"], self.headers.get("Authorization"),
                         self.headers.get("X-User-Supplied"))
                    )
                    if self.headers.get("Authorization") != f"Bearer {RELAY_TOKEN}":
                        self.respond({"error": "unauthorized"}, 401)
                        return
                    if "id" not in message:
                        self.respond(status=202)
                        return
                    result = {
                        "initialize": {
                            "protocolVersion": PROTOCOL,
                            "serverInfo": {"name": "test relay", "version": "1"},
                            "capabilities": {"tools": {}},
                        },
                        "tools/list": {"tools": [
                            {"name": name, "inputSchema": {"type": "object"}}
                            for name in TOOLS
                        ]},
                        "tools/call": {"content": [{"type": "text", "text": "synthetic activity"}]},
                    }[message["method"]]
                    self.respond({"jsonrpc": "2.0", "id": message["id"], "result": result})
                else:
                    self.respond({"error": "not found"}, 404)

        with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
            self.issuer = f"http://127.0.0.1:{server.server_port}"
            thread = Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                yield self
            finally:
                server.shutdown()
                thread.join(timeout=5)

    def discovery(self):
        return {
            "issuer": self.issuer,
            "authorization_endpoint": f"{self.issuer}/dex-authorize",
            "token_endpoint": f"{self.issuer}/dex-token",
            "jwks_uri": f"{self.issuer}/keys",
            "response_types_supported": ["code"],
            "subject_types_supported": ["public"],
            "id_token_signing_alg_values_supported": ["RS256"],
            "scopes_supported": ["openid", "offline_access"],
            "code_challenge_methods_supported": ["S256"],
            "token_endpoint_auth_methods_supported": ["client_secret_basic"],
        }

    def id_token(self, subject, audience):
        now = int(time.time())
        return jwt.encode(
            {"iss": self.issuer, "aud": audience, "sub": subject, "iat": now, "exp": now + 3600},
            self.key,
            algorithm="RS256",
            headers={"kid": "test"},
        )


def pkce(verifier):
    return urlsafe_b64encode(sha256(verifier.encode()).digest()).decode().rstrip("=")


class ProxyTest(unittest.TestCase):
    def setUp(self):
        self.services = self.enterContext(FakeServices().run())
        home = self.enterContext(TemporaryDirectory())
        self.enterContext(patch.object(settings, "home", Path(home)))
        self.config = Config(
            public_url=PUBLIC,
            dex_issuer=self.services.issuer,
            client_id="relay-proxy",
            client_secret="dex-fixture-secret",
            allowed_subject="owner",
            signing_key="my-distinct-test-signing-secret-with-enough-bytes",
            relay_url=f"{self.services.issuer}/mcp",
            relay_token=RELAY_TOKEN,
        )
        self.client = self.enterContext(
            TestClient(create_app(self.config), base_url=PUBLIC, follow_redirects=False)
        )

    def rpc(self, method, token=None, params=None):
        headers = {"Accept": "application/json, text/event-stream", "X-User-Supplied": "never-forward"}
        if token:
            headers["Authorization"] = f"Bearer {token}"
        return self.client.post(
            "/mcp", headers=headers,
            json={"jsonrpc": "2.0", "id": 1, "method": method, "params": params or {}},
        )

    def login(self, dex_code):
        metadata = self.client.get("/.well-known/oauth-authorization-server").json()
        registration = self.client.post(urlsplit(metadata["registration_endpoint"]).path, json={
            "redirect_uris": [CALLBACK],
            "token_endpoint_auth_method": "none",
            "grant_types": ["authorization_code", "refresh_token"],
            "response_types": ["code"],
        })
        self.assertEqual(registration.status_code, 201, registration.text)
        client_id = registration.json()["client_id"]
        self.oauth_client_id = client_id
        verifier = "test-code-verifier-with-enough-entropy-for-the-test-fixture"
        authorization = self.client.get(urlsplit(metadata["authorization_endpoint"]).path, params={
            "client_id": client_id,
            "redirect_uri": CALLBACK,
            "response_type": "code",
            "state": "from-chatgpt",
            "scope": SCOPES,
            "code_challenge_method": "S256",
            "code_challenge": pkce(verifier),
            "resource": f"{PUBLIC}/mcp",
        })
        page = self.client.get(authorization.headers["location"])
        form = ConsentForm(page.text).fields
        self.assertEqual(form.keys(), {"txn_id", "csrf_token"})
        approved = self.client.post("/consent", data=dict(form, action="approve"))
        upstream = parse_qs(urlsplit(approved.headers["location"]).query)
        self.assertEqual(upstream["redirect_uri"], [f"{PUBLIC}/auth/callback"])
        self.assertEqual(upstream["code_challenge_method"], ["S256"])
        self.assertEqual(set(upstream["scope"][0].split()), set(SCOPES.split()))
        self.assertNotIn("resource", upstream)
        self.services.upstream_challenge = upstream["code_challenge"][0]
        callback = self.client.get("/auth/callback", params={
            "state": upstream["state"][0], "code": dex_code,
        })
        location = callback.headers["location"]
        self.assertEqual(location.split("?", 1)[0], CALLBACK)
        result = parse_qs(urlsplit(location).query)
        self.assertEqual(result["state"], ["from-chatgpt"])
        return self.client.post(urlsplit(metadata["token_endpoint"]).path, data={
            "grant_type": "authorization_code",
            "client_id": client_id,
            "redirect_uri": CALLBACK,
            "code": result["code"][0],
            "code_verifier": verifier,
            "resource": f"{PUBLIC}/mcp",
        })

    def test_discovery_and_owner_only_access(self):
        self.assertEqual(self.client.get("/healthz").status_code, 204)
        resource = self.client.get("/.well-known/oauth-protected-resource/mcp")
        self.assertEqual(resource.status_code, 200, resource.text)
        self.assertEqual(resource.json()["resource"], f"{PUBLIC}/mcp")
        self.assertEqual(resource.json()["authorization_servers"], [f"{PUBLIC}/"])
        for token in (None, RELAY_TOKEN, self.services.id_token("owner", "relay-proxy")):
            denied = self.rpc("tools/list", token)
            self.assertEqual(denied.status_code, 401)
            self.assertIn("resource_metadata", denied.headers["www-authenticate"])
        self.assertEqual(self.services.backend_requests, [])

        for dex_code in ("other", "wrong-audience"):
            invalid = self.login(dex_code)
            self.assertIn(invalid.status_code, (400, 401), invalid.text)
            self.assertEqual(invalid.json()["error"], "invalid_grant")

        response = self.login("owner")
        self.assertEqual(response.status_code, 200, response.text)
        tokens = response.json()
        self.assertIn("refresh_token", tokens)
        listed = self.rpc("tools/list", tokens["access_token"])
        self.assertEqual(listed.status_code, 200, listed.text)
        self.assertEqual(
            {tool["name"] for tool in listed.json()["result"]["tools"]}, set(TOOLS)
        )
        result = self.rpc("tools/call", tokens["access_token"], {"name": TOOLS[0], "arguments": {}})
        self.assertEqual(result.json()["result"]["content"][0]["text"], "synthetic activity")
        self.assertTrue(self.services.backend_requests)
        for _, authorization, injected in self.services.backend_requests:
            self.assertEqual(authorization, f"Bearer {RELAY_TOKEN}")
            self.assertIsNone(injected)

    def refresh(self, refresh_token):
        return self.client.post("/token", data={
            "grant_type": "refresh_token",
            "client_id": self.oauth_client_id,
            "refresh_token": refresh_token,
            "resource": f"{PUBLIC}/mcp",
        })

    def test_refresh_revalidates_dex_identity(self):
        initial = self.login("owner")
        self.assertEqual(initial.status_code, 200, initial.text)
        renewed = self.refresh(initial.json()["refresh_token"])
        self.assertEqual(renewed.status_code, 200, renewed.text)
        self.services.refresh_subject = "another-user"
        invalid = self.refresh(renewed.json()["refresh_token"])
        self.assertIn(invalid.status_code, (400, 401), invalid.text)
        self.assertEqual(invalid.json()["error"], "invalid_grant")

    def test_registration_rejects_arbitrary_redirect(self):
        refused = self.client.post("/register", json={
            "redirect_uris": ["https://elsewhere.example/callback"],
            "token_endpoint_auth_method": "none",
        })
        self.assertEqual(refused.status_code, 400, refused.text)

    def test_configuration_requires_separate_credentials_and_https_public_url(self):
        env = {
            "MCP_OAUTH_PUBLIC_URL": PUBLIC,
            "MCP_OAUTH_DEX_ISSUER": "https://dex.example",
            "MCP_OAUTH_CLIENT_ID": "relay-proxy",
            "MCP_OAUTH_CLIENT_SECRET": self.config.client_secret,
            "MCP_OAUTH_ALLOWED_SUB": "owner",
            "MCP_OAUTH_SIGNING_KEY": self.config.signing_key,
            "MCP_OAUTH_RELAY_URL": self.config.relay_url,
            "MCP_READ_TOKEN": RELAY_TOKEN,
        }
        with patch.dict("os.environ", env, clear=True):
            self.assertEqual(Config.from_env(), replace(self.config, dex_issuer="https://dex.example"))
        for name, value in (
            ("MCP_OAUTH_ALLOWED_SUB", ""),
            ("MCP_OAUTH_PUBLIC_URL", "http://proxy.example"),
            ("MCP_OAUTH_PUBLIC_URL", "https://proxy.example/mcp"),
            ("MCP_OAUTH_CHATGPT_REDIRECT_URI", "https://elsewhere.example/callback"),
            ("MCP_OAUTH_CHATGPT_REDIRECT_URI", "https://chatgpt.com/*"),
            ("MCP_OAUTH_SIGNING_KEY", "too-short"),
        ):
            with patch.dict("os.environ", dict(env, **{name: value}), clear=True):
                with self.assertRaises(ValueError):
                    Config.from_env()


if __name__ == "__main__":
    unittest.main()
