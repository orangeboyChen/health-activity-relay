# Health Activity Relay

Health Activity Relay receives Health Auto Export Workouts JSON v2, saves the original uploads on your server, and serves a normalized `activities.json` feed for static sites. A site can fetch the feed during its existing build.

## Run with Docker

Replace `1.0.0` with a published GHCR image tag. If the GHCR package is private, sign in with an account that has permission to pull it.

```sh
export INGEST_TOKEN="$(openssl rand -hex 32)"
export READ_TOKEN="$(openssl rand -hex 32)"
docker run -d --name health-activity-relay \
  -p 127.0.0.1:8080:8080 \
  -v health-activity-relay:/data \
  -e INGEST_TOKEN -e READ_TOKEN \
  ghcr.io/orangeboychen/health-activity-relay:1.0.0
```

Put the service behind an HTTPS reverse proxy for phone uploads or remote builds. On Kubernetes, mount a writable persistent volume at `/data` for UID and GID `65532`. Use one writer for the data directory and a `Recreate` deployment strategy so Pods never overlap. Use a filesystem that supports syncing directory entries. Back up the volume if you want to keep the original exports.

The ingest and read tokens are independent. Give the phone the ingest token and give the build only the read token. Store them as secrets on the systems that use them.

| Environment variable | Description | Default |
| --- | --- | --- |
| `INGEST_TOKEN` | Bearer token permitted to submit exports | Required |
| `READ_TOKEN` | Separate bearer token permitted to fetch the feed | Required |
| `LISTEN_ADDR` | HTTP listen address | `:8080` |
| `DATA_DIR` | Persistent storage location | `data` locally, `/data` in Docker |
| `MAX_BODY_BYTES` | Maximum upload size | `33554432` (32 MiB) |


## Enable the management page

Copy `.env.example` to `.env` and fill in the values for your deployment. The application reads environment variables. With Docker, pass the file using `docker run --env-file .env` alongside the volume and port options above. In Kubernetes, use your application's ConfigMap and Secret to provide the same variables.

| Variable | Managed mode |
| --- | --- |
| `DATABASE_URL` | A dedicated PostgreSQL database. Setting it enables managed mode and runs GORM migrations at startup. |
| `S3_ENDPOINT`, `S3_BUCKET` | The RustFS or S3-compatible endpoint and an existing private bucket. |
| `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_REGION` | Credentials scoped to the archive bucket and optional region. |
| `ADMIN_ORIGIN` | The exact origin used to access `/admin/`, including any non-default port. Use HTTPS for remote access. `http://localhost` is supported for local trials. |
| `WEBAUTHN_RP_ID` | Optional Passkey RP ID. Defaults to the hostname in `ADMIN_ORIGIN`. An explicit value can also be a registrable parent domain. |
| `WEBAUTHN_RP_DISPLAY_NAME` | Optional service name shown in Passkey prompts. Defaults to `Health Activity Relay`. |
| `ACTIVITY_TIME_ZONE` | IANA time zone used for activity dates and year filters. Defaults to `UTC`. |
| `ADMIN_OPEN_SETUP` | Allow access to the management page without signing in until the first passkey is enrolled. Keep the page on loopback or behind trusted access when enabled. Defaults to `false`. |
| `ADMIN_BOOTSTRAP_TOKEN` | One-time token for enrolling the first administrator. Generate it with `openssl rand -hex 32`. |
| `BLOG_GITHUB_REPOSITORY`, `BLOG_GITHUB_TOKEN` | Optional GitHub repository in `owner/repository` format and a fine-grained token with **Actions: Read and write** for that repository. Set both to enable manual and automatic Pages deployment. |
| `MAX_TCX_BYTES` | Maximum multipart upload size and total decompressed TCX bytes. Defaults to 64 MiB. |
| `IMPORT_LEGACY_UPLOADS` | Set to `true` to import the old `DATA_DIR/uploads` archive in journal order at startup. |

Provision the PostgreSQL database and its owner before deployment. GORM creates
or updates the relay tables and indexes at startup. The database role needs
permission to create tables and own the relay schema objects. Keep that role
scoped to the relay database.

Open `/admin/` and use the setup token to create the first passkey. For a loopback-only trial, set `ADMIN_OPEN_SETUP=true` and use **Add a passkey** when you want to protect the page. The first registration closes open setup and disables the setup token. Use **Sign in with a passkey** on subsequent visits. The browser opens the passkey picker directly. Choose the production RP ID before enrolling. Changing it requires enrolling a credential for the new RP ID. Run one replica for browser sessions, which expire after twelve hours and end when the service restarts.

With the GitHub settings configured, sign in with a passkey and select **Deploy to Pages** to run `.github/workflows/deploy.yml` on `main`. The workflow must support `workflow_dispatch`. While a deployment is queued or running, **Deploying…** opens its GitHub Actions run in a new tab. The GitHub token stays on the relay.

In **Import activities**, choose **Xiaomi Mi Fitness** or **Zepp Life** and upload a TCX ZIP or individual TCX files. Xiaomi TCX files can contain Mi Fitness sport codes in their activity notes. The relay retains a device name when a file provides one. Automatic detection also accepts previously supported JoyRun and tagged Zepp Life TCX files. The ZIP from Zepp Life's account data export contains CSV files. Convert that data to TCX before uploading it here. The relay recognizes Zepp Life TCX files with a `Source: Zepp Life cloud; sport type=...` note and assigns their activity types automatically. Unknown Zepp Life sport codes remain available as general workouts with the original type number. The relay preserves workouts without distance or GPS when the sport does not require those measurements.

For eligible outdoor runs, TCX imports estimate the fastest 5 km, 10 km, half marathon, and marathon from continuous timed track points, using device-recorded distance or GPS distance. Pauses inside an effort count toward its elapsed time. Reimport the currently linked TCX original to add efforts to an existing activity. A linked TCX fills missing distances while preserving existing Health Auto Export efforts.

For hikes, the relay estimates cumulative ascent from timed TCX altitude readings and ignores zero-only readings. An existing climb recorded by Health Auto Export takes precedence. Reimporting the currently linked TCX original also adds this estimate to an existing hike.

In **Archived TCX data**, select **Backfill archived metrics** to fill in missing running best efforts and hiking ascent directly from the currently linked originals in RustFS. The job updates activity metadata and leaves the original files and their links intact. It reports unreadable or unsupported originals and can be run again after a storage problem is resolved. The public site reflects these changes after its next successful build.

Preview lists valid activities, duplicates, and unreadable files. When an existing activity has a similar start time, distance, and duration, select it to attach the TCX to that activity or leave the import separate. Confirm to save. Imports keep original TCX files downloadable in the activity list. Activities linked to older JoyRun TCX imports still support **Activity type** corrections. Automatic reimports keep those corrections.

The activity list shows 25 rows per page and filters by type, calendar year, source, and status. An activity linked to multiple sources appears once in each matching source filter. Select a page number or enter a page in the jump field. The filter selections and page are saved in the URL, so refreshing keeps the same view. Open an activity title to edit its race details and view its route when GPS points are available. The browser requests OpenStreetMap tiles for the approximate map area and draws the exact route locally.

Under **Race**, enter a name and an optional HTTP or HTTPS link. **Save race** attaches the details to the activity, so reimporting it keeps them. **Remove race** clears both fields. For feed-eligible activities, the details appear in the blog feed after saving.

Use **Hide** to remove an activity from the feed and **Show** in the Hidden filter to make it eligible again. To delete one or more activities, confirm **Delete** or select rows on the current page and confirm **Delete selected**. Deletion permanently removes the activity and all its source links. Importing it again creates a new activity. At startup the relay purges activity rows marked deleted by older versions. The public site reflects changes after its next successful build.

PostgreSQL stores normalized activities, source links and passkey records. RustFS stores gzip-compressed originals under content-addressed keys. The relay removes a deleted activity’s original file once no other activity references it. For a shared JSON upload, the unchanged original stays downloadable from the remaining activities. Startup and reimports also remove superseded originals once they have no remaining references. Archive cleanup runs in the background and retries storage failures. Bucket versioning rules still apply. Back up PostgreSQL and the archive bucket together. The legacy filesystem mode remains available without `DATABASE_URL`.

## Connect an MCP client for training analysis

In managed mode, `/mcp` serves Streamable HTTP. **Without `MCP_BEARER_TOKEN`
or OAuth configured, anyone who can reach this endpoint can read private workouts,
including hidden activities, heart rate and precise GPS coordinates.**
Restrict anonymous access to trusted networks. The legacy filesystem mode
does not serve MCP. Ingest, public feed and admin access controls are unchanged.

For clients that support a static credential, set `MCP_BEARER_TOKEN` to a
dedicated, randomly generated secret. Connect to `https://your-relay.example/mcp`
using Streamable HTTP and send the secret in the `Authorization: Bearer <token>`
header. The token grants access to the private workout tools and can be used
alongside OAuth. Workout event subscriptions require an OAuth grant. To rotate
the static token, update the secret on both ends and restart Relay.

For ChatGPT, [configure OAuth with an OpenID Connect provider](deploy/mcp-oauth/README.md).
For a tunnel, set `MCP_PUBLIC_ORIGIN` to the external HTTPS origin and update
the provider callback. In ChatGPT, add `https://your-relay.example/mcp`, select
OAuth and Client ID Metadata Document (CIMD), and leave default scopes empty.

| Tool | Inputs and result |
| --- | --- |
| `search_activities` | Filter by `kinds`, `source`, `date_from`, `date_to`, and optional min/max distance or duration. Pass `next_cursor` as `cursor` to continue with the same filters. Hidden and below-publication-threshold activities are included. |
| `get_activity` | Pass an `activity_id` to read the summary and available recorded timing, heart rate, average cadence, total steps, active energy, Apple effort score, and detailed splits and segments. |
| `get_activity_series` | Pass an `activity_id` to read separately timestamped `positions`, `heart_rate`, and `step_count` samples. Optionally set `axis` (`elapsed_s` or `distance_m`), `from` (inclusive), `to` (exclusive), and `step` in axis units. A positive step keeps the first position and heart-rate sample and sums step counts in each occupied bucket. Use `include_gps: true` to return coordinates, horizontal accuracy, and their reference system. Pass `next_offset` as `offset` with otherwise identical arguments to read up to 250 more samples per stream. |

Search dates use `YYYY-MM-DD` in Asia/Shanghai with an inclusive start and an
exclusive end. Distances, elevations and accuracies are in meters, time values
are in seconds, speed is in meters per second, cadence is in steps per minute,
active energy is in kilojoules, and heart rate is in bpm. The streams share a workout start
and preserve their own sample times. No heart rate is fabricated between
measurements. In distance mode a heart-rate sample needs a known distance at
its time or two nearby distance samples to locate it. `distance_source`
identifies device measurements or a GPS estimate. Unavailable sample fields
are null or omitted. When coordinates are returned, `coordinate_system` is
`wgs84` for Health Auto Export routes and `unknown` for TCX routes. The relay
keeps the original coordinates. Step-count buckets include the number of recorded
samples. Missing buckets are omitted. Recorded metrics are available when supplied
by the linked export. Tagged Zepp Life TCX exports can provide recorded cadence
in their trackpoints.

For hill analysis, request a `distance_m` range and compare the altitude profile
with the heart-rate samples at their matching distances. Heart-rate values
retain their measured timestamps. The relay only estimates which distance
corresponds to a measurement when nearby distance points are available. Use
recorded speeds or split pace together with step counts to compare stride
patterns and pacing between segments.

The tools read existing Health Auto Export JSON and TCX originals on demand,
so archived workouts can be queried without a reimport. When there are multiple
linked exports the owning source is preferred. Pass `source` to choose a linked
alternative. A workout can still be found by search if its archive is unavailable.
The client can use these measurements to compute training metrics.

### Notify ChatGPT when a workout is saved

Managed Relay can advertise the optional `workout.created` [MCP event](https://developers.openai.com/plugins/build/mcp-events) on the same OAuth-protected Streamable HTTP endpoint as the Workout tools, via both legacy `initialize` and MCP 2.0 `server/discover` negotiation. Enable it with `MCP_EVENTS_ENABLED=true`. ChatGPT supplies the callback URL during subscription; nothing needs to be copied into the Relay config. Relay verifies the callback with a signed challenge, requires public HTTPS on the default port, and blocks redirects and non-public addresses on every new connection by default. For trusted routing exceptions, set `MCP_EVENTS_ALLOWED_CIDRS` to a comma-separated list of additional IPv4 or IPv6 CIDRs. For example, a transparent proxy using Fake-IP DNS may require `MCP_EVENTS_ALLOWED_CIDRS=198.18.0.0/15`; multiple CIDRs can be supplied with commas. Only configure ranges whose routing you trust. Empty defaults to public destinations only; malformed CIDRs produce a startup configuration error. TLS hostname verification and the normal policy for all other addresses remain in place, and redirects are never followed. For callback verification or delivery failures, look for `MCP workout event callback` logs with a phase, redacted outcome, HTTP status (0 means no HTTP response), and duration, with bounded redacted error details for failed callbacks; raw response bodies, URLs, secrets, challenge contents and workout identifiers are not logged. Anonymous MCP and standalone filesystem mode cannot serve subscriptions. If you want to voluntarily restrict callbacks further, set `MCP_EVENTS_CALLBACK_HOST` to one exact hostname (no scheme, port, wildcard, or path). An existing hostname-only configuration still enables events.

After enabling the feature in a test deployment, rescan the Workout plugin and request a subscription in ChatGPT. Omit the `kinds` filter to receive every supported workout type, or pass a list such as `["run", "strength"]`. The payload carries only `activity_id` and `kind`; use `get_activity` or `get_activity_series` for details. GPS remains opt-in. Use a synthetic workout first and confirm that ChatGPT both wakes and reads it before enabling real activity notifications.

A newly inserted workout must have started in the past 48 hours (with up to 10 minutes of clock skew); archival backfills, duplicate uploads, and changes to existing records do not notify. Delivery is queued in the same PostgreSQL transaction as the import, requires an active OAuth grant, and retries transient failures without changing event IDs. The event does not offer replay; delivery can occur more than once, so consumers should deduplicate by event ID. The scheduled upload from Health Auto Export still determines when Relay first sees the workout. PostgreSQL holds callback signing secrets; protect database access and backups accordingly.

## Configure Health Auto Export

1. Create a **REST API** automation with the URL `https://your-relay.example/ingest`.
2. Select **Workouts**, **JSON**, and **Version 2**. Enable **Include Route Data** for GPS routes. Keep units unlocalized.
3. Add the HTTP header `Authorization` with the value `Bearer YOUR_INGEST_TOKEN`.
4. Tap **Run Now** to check delivery. Use **Manual Upload** to backfill longer periods. For large exports, shorten the date range or enable **Batch Requests**.

The app's background execution depends on iOS. In managed mode with the GitHub settings configured, a Workouts JSON upload queues a Pages deployment after it adds an activity to `/activities.json` or changes the data served there. Repeated uploads and updates that only affect hidden, filtered, or private data leave the deployment queue unchanged. Pending changes can share a deployment. If a workflow is already queued or running, the relay waits and dispatches a follow-up so the new build can fetch the updated feed. Pending requests survive a relay restart and failed GitHub requests are retried.

[Health Auto Export REST API setup](https://help.healthyapps.dev/en/health-auto-export/automations/rest-api)

## Endpoints

| Method and path | Authorization | Response |
| --- | --- | --- |
| `POST /ingest` | Ingest token | `202` after durably queuing a Workouts document |
| `GET /activities.json` | Read token | Filtered export as `{ "updatedAt": ..., "activities": [...] }` |
| `POST /mcp` | Static bearer token, OAuth access token, or anonymous when neither is configured | Read-only private training tools in managed mode |
| `GET /healthz` | None | `204` when the server is ready |

The blog feed publishes activity IDs, sport kinds, distances in kilometers, durations in minutes, and GPS points in `[longitude, latitude]` order. It includes optional metrics, place labels, and device names used by the blog, when supplied by the original export. An activity tagged in the admin page includes a `race` object with `name` and an optional `url`. The date is a calendar day in Asia/Shanghai, and the `dayOrder` ordinal starts at 1 for the earliest published activity each day. The feed omits start times, original activity IDs, and upload timestamps. Public IDs are derived with the private ingest key. Rotating that key changes the URLs of previously published activities.

Outdoor runs appear in the feed when the distance is at least 2 km and the average pace is faster than 8:00/km. Outdoor walks and hikes appear when the distance is at least 2 km, regardless of pace. Outdoor rides and all other activity kinds appear when the duration is at least 1 minute. Outdoor rides keep their distance and GPS route when provided. Outdoor cycling is supported in Health Auto Export and in TCX files with the `Biking` sport. Re-export a date range to import rides that were skipped before cycling support was added. The thresholds use source measurements when available, with a fallback to the stored distance and duration for older records. Managed mode also lists supported activities that fall below the thresholds.

The service acknowledges uploads after staging them and processes them in the background. Managed mode stores pending payloads in the object archive and job state in PostgreSQL. It keeps uploads in order and retries storage failures with increasing delays up to one minute between attempts. Filesystem mode stages pending uploads in `DATA_DIR/pending`. TCX preview is synchronous. Confirming a TCX import returns `202` and a status URL under `/admin/api/import/{id}`.

Server logs report upload and export timings, the counts published or filtered by each rule, and administrative state changes. Logs omit activity titles, coordinates, and API tokens.

Uploads are authenticated before the body is read. A malformed document returns `400`, a non-JSON content type returns `415`, and an oversized request returns `413`. If persistence fails, the relay returns `503` and keeps serving the previous feed. The relay stores original JSON files in `DATA_DIR/uploads` and replays them on restart. Activity starts are unique across sources and sports, compared as UTC instants at PostgreSQL microsecond precision. Imports with the same start keep the existing activity and, in managed mode, link its additional originals. The relay still updates an existing activity by source ID and keeps the longer GPS route when a repeated outdoor workout contains fewer points. It also preserves the city associated with a retained route when the newer export has no city. A running workout re-exported without split data keeps its previously calculated best efforts when its start time, distance, and duration match.

The normalized feed still includes complete GPS tracks. Any track included in a public static build will be accessible to visitors.

### Send a test workout

From a checkout with the relay running locally:

```sh
curl --fail-with-body \
  --header "Authorization: Bearer $INGEST_TOKEN" \
  --header 'Content-Type: application/json' \
  --data-binary @testdata/workouts.json \
  http://127.0.0.1:8080/ingest

curl --fail-with-body \
  --header "Authorization: Bearer $READ_TOKEN" \
  http://127.0.0.1:8080/activities.json
```

### Fetch the feed during your site build

Run this before Astro builds the site. Set `ACTIVITY_FEED_URL` to the authenticated HTTPS endpoint, and load `READ_TOKEN` from a build secret.

```sh
mkdir -p public/data
curl --fail --silent --show-error --retry 3 --max-time 30 \
  --header "Authorization: Bearer $READ_TOKEN" \
  --output public/data/activities.json.tmp "$ACTIVITY_FEED_URL" &&
  mv public/data/activities.json.tmp public/data/activities.json
```

## Develop and release

The relay uses Go 1.25 or newer. Bun 1.3.14 builds the TypeScript admin
UI before Go embeds it. Docker builds the assets in a separate build stage.
The integration tests use PostgreSQL and RustFS.

```sh
(cd _web && bun install --frozen-lockfile && bun run check && bun run build)
go run .
go vet ./...
go test -race -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./...
./scripts/check-coverage.sh coverage.out
```

Set `TEST_DATABASE_URL` to a disposable PostgreSQL instance and use a role that
can create test databases. Install the PostgreSQL `createdb` and `dropdb` client
commands. Set `TEST_S3_ENDPOINT` to a disposable RustFS service with the
`relay-test` / `relay-test-secret` test credentials. Tests create and remove
their own databases and buckets.

After editing `_web/src/`, rerun `bun run build` in `_web/` before starting or testing Go.
CI runs strict TypeScript, the type-aware typescript-eslint strict and stylistic
rules with zero allowed warnings, and a Prettier check. It also checks Go
formatting, vet, race detection, and overall statement coverage of at least 90%,
then builds and smoke-tests the image on native Linux AMD64 and ARM64 runners.

To publish a version, open **Actions → Release → Run workflow** on the default branch. Enter a version such as `v1.2.3` or `1.2.3`, or leave the version empty and select a bump. An explicit version takes precedence over the bump.

| Bump | Starting at `v1.2.3` | GitHub title and tag | GHCR image tag |
| --- | --- | --- | --- |
| Major | Increment the first component | `v2.0.0` | `2.0.0` |
| Minor | Increment the second component | `v1.3.0` | `1.3.0` |
| Patch | Increment the third component | `v1.2.4` | `1.2.4` |

Automatic bumps use the highest stable Git tag by semantic version, with `v0.0.0` as the starting point for a repository without a stable tag. Explicit pre-releases such as `v1.3.0-rc.1` get a GitHub pre-release and a GHCR image tagged `1.3.0-rc.1`.

The workflow builds both architectures on native GitHub-hosted runners and smoke-tests each image by pulling its GHCR digest. It adds the multi-architecture version tag once both digests pass and uses GitHub's generated release notes for the release body.


## MCP authentication sidecar

Route the public MCP endpoint and its OAuth discovery, authorization, token
and client registration endpoints to [mcp-auth-sidecar](https://github.com/orangeboyChen/mcp-auth-sidecar).
Direct the sidecar upstream to this application's private `/mcp` endpoint.
Keep any non-MCP routes on their existing handlers.

Set `MCP_SIDECAR_UPSTREAM_TOKEN` to a fresh secret of 32 or more bearer
characters and set the same value as `UPSTREAM_AUTH_TOKEN` on the sidecar.
Choose a different secret for each service, separate from its API key.
Set `MCP_SIDECAR_PRINCIPAL` to the exact escaped owner principal returned
by the sidecar, for example `local:owner` for an explicitly configured local
login. For OIDC the value is Go `url.PathEscape("oidc:" + issuer + "\n" + subject)`,
using the configured OIDC issuer and its verified subject. The configured
principal is the only OAuth identity that can use this service.

Remove the native MCP `OAUTH_*` settings from the business container.
Keep `MCP_BEARER_TOKEN` for existing direct API-key clients. If clients reach
the service through the sidecar, use `Mcp-Api-Key` for that same key instead
of an OAuth bearer token. OAuth metadata is served by the sidecar.

Set `MCP_SIDECAR_GRANT_STATUS_URL` to the private status endpoint
(for example, `http://127.0.0.1:8080/_sidecar/grant-status`) and set
`MCP_SIDECAR_GRANT_STATUS_TOKEN` to the sidecar's independent
`UPSTREAM_GRANT_STATUS_TOKEN`. These are required when workout events are enabled.

Keep workout subscriptions, deliveries, S3 archive, PostgreSQL data, ingest/read tokens, admin login and health probes in their existing configuration. Enable workout events and keep the callback host and CIDR policy as before. The worker checks grant status immediately before the signed callback and defers queued deliveries when status is unavailable.

Reauthorize the MCP connection after cutover. Recreate and verify OAuth event subscriptions for the new grant. The old native table
`relay_mcp_grants` stays in the previous database for rollback. To roll back,
restore the former OAuth routing and configuration with their prior database
before reconnecting clients. For the shared database and cleanup sequence,
see the sidecar deployment guide.
