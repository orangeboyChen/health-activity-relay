# ChatGPT MCP with Dex

Deploy the Go MCP Auth Proxy alongside the Relay. This image builds a patched
version of upstream v2.11.3 with ChatGPT Client ID Metadata Documents (CIMD),
OAuth discovery, and PKCE. It signs the user in
with Dex and authorizes the exact subject from Dex's authenticated userinfo
response. After OAuth succeeds, the proxy sends the internal Relay bearer token
to the Relay. The existing Codex endpoint can continue to use its current token.

## Deploy

1. In Dex, register a confidential OIDC client such as `health-activity-mcp`.
   Set its callback to `<MCP_OAUTH_PUBLIC_URL>/.auth/oidc/callback`.
2. Copy [`.env.example`](.env.example) to `.env`. Set the public HTTPS origin, Dex
   issuer and credentials, and your exact Dex `sub` as `DEX_ALLOWED_SUB`. Use
   the private Relay **origin** for `RELAY_ORIGIN`; the proxy preserves the
   incoming `/mcp` path. Set `MCP_READ_TOKEN` to the value already used by Relay.
   Supply the Dex secret and the Relay token through your deployment's secrets.
3. Run `docker compose up -d --build` from this directory. For Kubernetes, use
   `ghcr.io/orangeboychen/health-activity-relay:mcp-oauth-<release-version>` with
   the same command and environment. The release version in the image tag omits
   the leading `v`. Keep one replica and persist `/data`, where the
   proxy stores its signing keys and OAuth state. Renew the state and keys if
   you change the allowed owner and need to revoke the previous owner's grants.
4. Route a dedicated HTTPS hostname to port 8081. The Compose port binds to
   loopback. When using Traefik, route the MCP path and OAuth endpoints only.
   The proxy otherwise passes authenticated paths to the backend. For example:

   ```yaml
   match: >-
     Host(`activity-mcp.example.com`) &&
     (Path(`/mcp`) ||
      Path(`/.well-known/oauth-protected-resource`) ||
      Path(`/.well-known/oauth-protected-resource/mcp`) ||
      Path(`/.well-known/oauth-authorization-server`) ||
      Path(`/.well-known/jwks.json`) ||
      PathPrefix(`/.auth/`) || Path(`/.idp/auth`) ||
      PathPrefix(`/.idp/auth/`) || Path(`/.idp/token`))
   ```

   Use `GET /healthz` on the container for its internal readiness check.
5. In ChatGPT, add `<MCP_OAUTH_PUBLIC_URL>/mcp` under **Plugins → Add custom MCP
   server**, select **OAuth**, choose **Client ID Metadata Document (CIMD)**, and
   leave the default scopes blank. Then sign in and scan the Relay's three tools.

The proxy publishes discovery at `/.well-known/oauth-protected-resource/mcp`.
An unauthenticated POST to `/mcp` should return `401` with a Bearer challenge
pointing to that document. A Relay read token belongs on the internal
connection and cannot authenticate a ChatGPT request to the proxy.

CIMD accepts ChatGPT's HTTPS metadata URLs and their corresponding ChatGPT
redirects. The proxy uses the public-client `none` token authentication method
with S256 PKCE. Dex still authorizes the account before the proxy issues a Relay
access token. The proxy does not accept new dynamic client registrations.
