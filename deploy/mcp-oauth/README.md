# Connect ChatGPT to the Relay

The managed Relay serves MCP and OAuth on its existing HTTP listener (default
`:8080`). Use the standard release image and expose the Relay over HTTPS.
Use the HTTPS origin that ChatGPT reaches as `MCP_PUBLIC_ORIGIN`, including
any non-default port and excluding `/mcp`. It defaults to `ADMIN_ORIGIN`.
For a tunnel on another hostname, set it explicitly and keep the existing
admin and Passkey settings. Forward the paths unchanged.

1. Register a confidential client in Dex. Set its redirect URI to
   `<MCP_PUBLIC_ORIGIN>/.auth/oidc/callback`. The Dex connector must supply a
   verified email for the owner.
2. Set these variables on the Relay and restart it.

   | Variable | Value |
   | --- | --- |
   | `MCP_PUBLIC_ORIGIN` | Optional public origin, e.g. `https://workouts.example.com` |
   | `MCP_DEX_ISSUER` | Dex issuer, e.g. `https://dex.example.com` |
   | `MCP_DEX_CLIENT_ID` | Dex client ID, e.g. `health-activity-mcp` |
   | `MCP_DEX_CLIENT_SECRET` | Confidential client secret shared with Dex |
   | `MCP_ALLOWED_EMAIL` | One exact verified email address |

3. Open `<MCP_PUBLIC_ORIGIN>/.well-known/oauth-protected-resource/mcp` and check
   that `resource` is `<MCP_PUBLIC_ORIGIN>/mcp`. An unauthenticated POST to
   `/mcp` returns HTTP 401 with a challenge pointing to that metadata.
4. In ChatGPT, add `<MCP_PUBLIC_ORIGIN>/mcp` and select **OAuth** and **Client ID
   Metadata Document (CIMD)**. Leave default scopes empty. Confirm access,
   sign in with Dex and check the three read-only tools.

After an origin change, update the redirect URI in Dex and reconnect ChatGPT.
Grants issued for the old origin cannot be used on the new one.

The Relay serves authorization metadata at
`/.well-known/oauth-authorization-server` and uses `/.idp/auth` and
`/.idp/token` for the authorization code flow. Only ChatGPT's public CIMD
clients and their matching redirects are accepted. S256 PKCE is required.
The Relay needs outbound HTTPS to ChatGPT and Dex. Dynamic registration is disabled.

## Upgrading from the separate proxy

Remove the proxy and its route after the configured Relay is running. Update
the Dex callback and reconnect ChatGPT using the Relay URL. Remove the old
`MCP_READ_TOKEN` setting. Static MCP credentials and previous proxy grants no
longer work. When all four Dex and owner settings are absent, `/mcp` is disabled.
Ingest and blog feed credentials are unchanged.

PostgreSQL stores credential digests in `relay_mcp_grants`. Access tokens
last up to one hour. Refresh tokens rotate on use and require a new login
after 30 days. Replaying a used refresh token revokes the session. To revoke
all grants immediately, delete the rows in that table. No proxy data volume
is needed.
