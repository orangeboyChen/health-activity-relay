# ChatGPT MCP with Dex

The Relay image includes a Go MCP Auth Proxy based on upstream v2.11.3. Run the
proxy in its own container with `/mcp-auth-proxy` as the entrypoint. It implements
ChatGPT Client ID Metadata Documents (CIMD), OAuth discovery, and PKCE. Dex
authenticates the user before the proxy sends the internal Relay bearer token
to the Relay.

## Deploy

1. In Dex, register a confidential OIDC client such as `health-activity-mcp`.
   Set its callback to `<MCP_OAUTH_PUBLIC_URL>/.auth/oidc/callback`.
2. Copy [`.env.example`](.env.example) to `.env`. Set the public HTTPS origin, Dex
   issuer and credentials, and your exact Dex `sub` as `DEX_ALLOWED_SUB`. Use
   the private Relay **origin** for `RELAY_ORIGIN`; the proxy preserves the
   incoming `/mcp` path. Set `MCP_READ_TOKEN` to the value already used by Relay.
   Supply the Dex secret and the Relay token through your deployment's secrets.
3. Run `docker compose up -d --build` from this directory. In Kubernetes, use
   the standard Relay release image for the proxy Deployment and set its command
   to `["/mcp-auth-proxy"]`. Pass the private Relay origin in `args`:

   ```yaml
   image: ghcr.io/orangeboychen/health-activity-relay:<version>
   command: ["/mcp-auth-proxy"]
   args: ["http://health-activity-relay.tools.svc.cluster.local"]
   env:
     - name: LISTEN
       value: ":8080"
   ports:
     - name: http
       containerPort: 8080
   ```

   Set the proxy Service and its ingress backend to port 8080 as well.
   The Relay and the proxy have separate Pod IPs and can both listen on 8080.

   Keep one proxy replica and persist `/data`, which contains its signing keys
   and OAuth state. Renew the state and keys if you change the allowed owner
   and need to revoke the previous owner's grants.
4. Route the OAuth HTTPS hostname to the proxy Service. Compose maps the proxy's
   port 8080 to a loopback host port controlled by `MCP_OAUTH_LOCAL_PORT`.
   When using Traefik, route the MCP path and OAuth endpoints only.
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
