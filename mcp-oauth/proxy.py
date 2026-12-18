"""OAuth front end for the private Health Activity Relay MCP server."""

from dataclasses import dataclass, field
from os import environ
from urllib.parse import SplitResult, urlsplit

import uvicorn
from fastmcp.client.transports import StreamableHttpTransport
from fastmcp.server import create_proxy
from fastmcp.server.auth import TokenVerifier
from fastmcp.server.auth.oidc_proxy import OIDCProxy
from fastmcp.server.providers.proxy import ProxyClient
from mcp.server.auth.provider import AccessToken, TokenError
from starlette.responses import Response


@dataclass(frozen=True)
class Config:
    public_url: str
    dex_issuer: str
    client_id: str
    client_secret: str = field(repr=False)
    allowed_subject: str
    signing_key: str = field(repr=False)
    relay_url: str
    relay_token: str = field(repr=False)
    chatgpt_redirect_uri: str = "https://chatgpt.com/connector_platform_oauth_redirect"

    @classmethod
    def from_env(cls) -> "Config":
        def required(name: str) -> str:
            value = environ.get(name, "")
            if not value or any(character.isspace() for character in value):
                raise ValueError(f"Set {name} to a nonempty value without whitespace")
            return value

        public_url = required("MCP_OAUTH_PUBLIC_URL").rstrip("/")
        dex_issuer = required("MCP_OAUTH_DEX_ISSUER").rstrip("/")
        relay_url = required("MCP_OAUTH_RELAY_URL")
        signing_key = required("MCP_OAUTH_SIGNING_KEY")
        relay_token = required("MCP_READ_TOKEN")
        client_secret = required("MCP_OAUTH_CLIENT_SECRET")
        redirect = environ.get(
            "MCP_OAUTH_CHATGPT_REDIRECT_URI",
            "https://chatgpt.com/connector_platform_oauth_redirect",
        )

        if validate_url("MCP_OAUTH_PUBLIC_URL", public_url).path:
            raise ValueError("MCP_OAUTH_PUBLIC_URL must be an HTTPS origin")
        validate_url("MCP_OAUTH_DEX_ISSUER", dex_issuer)
        validate_url("MCP_OAUTH_RELAY_URL", relay_url, ("https", "http"))
        redirect_url = validate_url("MCP_OAUTH_CHATGPT_REDIRECT_URI", redirect)
        if (
            redirect_url.netloc != "chatgpt.com"
            or not redirect_url.path
            or any(character in redirect_url.path for character in "*[]")
        ):
            raise ValueError("Use the exact ChatGPT OAuth callback URL")
        if len(signing_key.encode()) < 32 or signing_key in (relay_token, client_secret):
            raise ValueError("Use a separate signing key of at least 32 bytes")

        return cls(
            public_url, dex_issuer, required("MCP_OAUTH_CLIENT_ID"), client_secret,
            required("MCP_OAUTH_ALLOWED_SUB"), signing_key, relay_url, relay_token,
            redirect,
        )


def validate_url(name: str, value: str, schemes: tuple[str, ...] = ("https",)) -> SplitResult:
    url = urlsplit(value)
    if (
        url.scheme not in schemes
        or not url.hostname
        or url.username is not None
        or url.password is not None
        or url.query
        or url.fragment
        or any(character.isspace() for character in value)
    ):
        raise ValueError(f"Set {name} to an absolute URL without credentials, query, or fragment")
    return url


class SubjectVerifier(TokenVerifier):
    """Apply the owner's subject allowlist after signature and claim verification."""

    def __init__(self, verifier: TokenVerifier, subject: str):
        super().__init__(required_scopes=verifier.required_scopes)
        self.verifier = verifier
        self.subject = subject

    async def verify_token(self, token: str) -> AccessToken | None:
        verified = await self.verifier.verify_token(token)
        if verified is None or verified.subject != self.subject or verified.expires_at is None:
            return None
        return verified


class RelayOIDCProxy(OIDCProxy):
    def __init__(self, config: Config):
        self.allowed_subject = config.allowed_subject
        super().__init__(
            config_url=f"{config.dex_issuer}/.well-known/openid-configuration",
            base_url=config.public_url,
            client_id=config.client_id,
            client_secret=config.client_secret,
            jwt_signing_key=config.signing_key,
            verify_id_token=True,
            required_scopes=["openid", "offline_access"],
            allowed_client_redirect_uris=[config.chatgpt_redirect_uri],
            token_endpoint_auth_method="client_secret_basic",
            forward_resource=False,
            enable_cimd=False,
        )
        if str(self.oidc_config.issuer).rstrip("/") != config.dex_issuer:
            raise ValueError("Dex discovery issuer does not match MCP_OAUTH_DEX_ISSUER")

    def get_token_verifier(self, **kwargs) -> TokenVerifier:
        self.owner_verifier = SubjectVerifier(
            super().get_token_verifier(**kwargs), self.allowed_subject
        )
        return self.owner_verifier

    async def _extract_upstream_claims(self, idp_tokens: dict) -> dict:
        # FastMCP calls this before issuing and refreshing the downstream grant.
        # The same verifier is also used when an access token calls /mcp.
        token = idp_tokens.get("id_token")
        if not isinstance(token, str) or await self.owner_verifier.verify_token(token) is None:
            raise TokenError(
                "invalid_grant", "Dex identity is not authorized for this server"
            )
        return {}


def create_app(config: Config):
    auth = RelayOIDCProxy(config)
    backend = ProxyClient(
        StreamableHttpTransport(
            config.relay_url,
            headers={"Authorization": f"Bearer {config.relay_token}"},
        ),
        forward_incoming_headers=False,
        timeout=45,
    )
    server = create_proxy(
        backend,
        name="Health Activity Relay",
        auth=auth,
        provider_error_strategy="raise",
    )

    @server.custom_route("/healthz", methods=["GET"])
    async def health(_request):
        return Response(status_code=204)

    return server.http_app(path="/mcp", stateless_http=True, json_response=True)


if __name__ == "__main__":
    uvicorn.run(create_app(Config.from_env()), host="0.0.0.0", port=8081, access_log=False)
