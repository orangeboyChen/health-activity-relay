# Connect ChatGPT to the Relay

**Upgrade warning** — Replace all previous provider-specific variables with
the four `OAUTH_*` names below in the same rollout as the application update.
With all four absent, managed `/mcp` accepts anonymous requests for private
workouts including GPS tracks. OAuth routes are absent in this mode. Partial
configuration stops startup. Check the 401 challenge before opening ingress.

The managed Relay serves MCP and OAuth on its existing HTTP listener (default
`:8080`). Use the standard release image and expose the Relay over HTTPS.
Use the HTTPS origin that ChatGPT reaches as `MCP_PUBLIC_ORIGIN`, including
any non-default port and excluding `/mcp`. It defaults to `ADMIN_ORIGIN`.
For a tunnel on another hostname, set it explicitly and keep the existing
admin and Passkey settings. Forward the paths unchanged.

1. Register a confidential client with your OpenID Connect provider. Set its redirect URI to
   `<MCP_PUBLIC_ORIGIN>/.auth/oidc/callback`. The provider must supply a
   verified email for the owner.
2. Set these variables on the Relay and restart it.

   | Variable | Value |
   | --- | --- |
   | `MCP_PUBLIC_ORIGIN` | Optional public origin, e.g. `https://workouts.example.com` |
   | `OAUTH_ISSUER` | Exact OIDC issuer, e.g. `https://dex.example.com` |
   | `OAUTH_CLIENT_ID` | OIDC client ID, e.g. `health-activity-mcp` |
   | `OAUTH_CLIENT_SECRET` | Confidential client secret shared with the provider |
   | `OAUTH_ALLOWED_EMAIL` | One exact verified email address |

3. Open `<MCP_PUBLIC_ORIGIN>/.well-known/oauth-protected-resource/mcp` and check
   that `resource` is `<MCP_PUBLIC_ORIGIN>/mcp`. An unauthenticated POST to
   `/mcp` returns HTTP 401 with a challenge pointing to that metadata.
4. In ChatGPT, add `<MCP_PUBLIC_ORIGIN>/mcp` and select **OAuth** and **Client ID
   Metadata Document (CIMD)**. Leave default scopes empty. Confirm access,
   sign in with the provider and check the three read-only tools.

After an origin change, update the redirect URI with the provider and reconnect ChatGPT.
Grants issued for the old origin cannot be used on the new one.

The Relay serves authorization metadata at
`/.well-known/oauth-authorization-server` and uses `/.idp/auth` and
`/.idp/token` for the authorization code flow. Only ChatGPT's public CIMD
clients and their matching redirects are accepted. S256 PKCE is required.
The Relay needs outbound HTTPS to ChatGPT and the provider. Dynamic registration is disabled.

### Provider requirements

Use the exact issuer URL, including any tenant path and trailing slash.
At login the service reads the issuer's `.well-known/openid-configuration`
and caches discovery for one hour. The provider must support S256 PKCE,
`client_secret_basic` or `client_secret_post`, and the `openid email` scopes.
The service verifies ID token signature, issuer, audience, expiry and nonce.
A verified owner email must be available in the ID token or in UserInfo
with the same subject. Only HTTPS endpoints are accepted.

## Upgrading from the separate proxy

Remove the proxy and its route after the configured Relay is running. Update
the OIDC callback and reconnect ChatGPT using the Relay URL. Remove the old
`MCP_READ_TOKEN` setting. Static MCP credentials and previous proxy grants no
longer work.
Ingest and blog feed credentials are unchanged.

PostgreSQL stores credential digests in `relay_mcp_grants`. Access tokens
last up to one hour. Refresh tokens rotate on use and require a new login
after 30 days. Replaying a used refresh token revokes the session. To revoke
all grants immediately, delete the rows in that table. No proxy data volume
is needed.
