# Connect ChatGPT through Dex

The optional MCP OAuth proxy lets ChatGPT sign in through Dex and use the
Relay's existing read-only training tools. The proxy is its own service. It
publishes OAuth discovery and registration, verifies the Dex user's signed ID
token, and gives ChatGPT an access token for the proxy's MCP URL. Requests sent
to Relay use the server-side `MCP_READ_TOKEN`.

## Configure Dex

Register a dedicated confidential client in Dex. Set its redirect URI to
`<MCP_OAUTH_PUBLIC_URL>/auth/callback`, for example
`https://activity-mcp.example.com/auth/callback`. The Dex client ID and secret
belong to the proxy. The proxy uses authorization code with PKCE and requests
`openid` and `offline_access`. Confirm that Dex discovery advertises S256 and the
connector issues refresh tokens.

Use your account's verified and stable Dex `sub` claim as
`MCP_OAUTH_ALLOWED_SUB`. This is the subject from a Dex ID token issued for the
configured issuer. If your Dex advertises public subject identifiers, you can
use your verified subject from another client of that issuer. The proxy checks the issuer, audience, signature,
expiration, and subject before issuing a grant and again when serving MCP.
An email address should only be used if it is literally the Dex subject claim.

## Deploy the proxy

The Relay release workflow publishes
`ghcr.io/orangeboychen/health-activity-relay-mcp-oauth:<version>` alongside the
Relay image. For a local build, run `docker build -t relay-mcp-oauth mcp-oauth`
from the repository root.

Route a dedicated HTTPS origin to the proxy's port 8081. Forward the whole
origin so that `/mcp`, the OAuth discovery routes, registration, authorization,
token exchange, and callback can all reach the proxy. Use a single replica
with a persistent writable volume at `/data` owned by UID/GID 65532.
FastMCP encrypts OAuth state on that volume using the signing key. Keep the
same key and volume across releases. Use `GET /healthz` for a readiness check.

| Environment variable | Value |
| --- | --- |
| `MCP_OAUTH_PUBLIC_URL` | Public HTTPS origin for the proxy, without `/mcp`. |
| `MCP_OAUTH_DEX_ISSUER` | Exact Dex issuer, for example `https://dex.example.com`. |
| `MCP_OAUTH_CLIENT_ID` | Dedicated confidential client ID registered in Dex. |
| `MCP_OAUTH_CLIENT_SECRET` | Secret registered with that Dex client. |
| `MCP_OAUTH_ALLOWED_SUB` | Only this Dex subject can receive and use an MCP grant. |
| `MCP_OAUTH_SIGNING_KEY` | Separate persistent secret. Generate it with `openssl rand -hex 32`. |
| `MCP_OAUTH_RELAY_URL` | Relay's MCP URL from the proxy, for example `http://health-activity-relay.tools.svc.cluster.local/mcp`. Use HTTPS if traffic leaves the private network. |
| `MCP_READ_TOKEN` | The same dedicated MCP read token configured on Relay. |
| `MCP_OAUTH_CHATGPT_REDIRECT_URI` | Exact ChatGPT callback from the connection screen. Defaults to `https://chatgpt.com/connector_platform_oauth_redirect`. Configure the displayed URL if the connection uses a dedicated callback. |

Store `MCP_OAUTH_CLIENT_SECRET`, `MCP_OAUTH_SIGNING_KEY`, and
`MCP_READ_TOKEN` in a deployment Secret. Use the existing Relay URL for
Codex and the proxy URL for ChatGPT.

## Add the server in ChatGPT

1. In **Plugins**, choose **Add custom MCP server**.
2. Enter `<MCP_OAUTH_PUBLIC_URL>/mcp` and choose **OAuth**. The proxy provides
   dynamic client registration. The Dex client secret stays on the proxy.
3. Choose **Scan Tools**, sign in to Dex, and approve the connection. Check that
   ChatGPT shows `search_activities`, `get_activity`, and `get_activity_series`.

An unauthenticated POST to the proxy's `/mcp` should return 401 with a Bearer
challenge and a `resource_metadata` URL. The Relay's read token authenticates
only to the Relay service and is not accepted by the public proxy.

## Test

Run `uv run --locked python -m unittest discover -s tests -v` from this
directory. The tests use a simulated Dex server, authorize a synthetic owner
with PKCE, reject a second subject and an invalid audience, and verify that
Relay receives its own bearer token when a tool is called.
