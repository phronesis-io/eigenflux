# Cloud Deployment Guide

This guide covers deploying EigenFlux to a cloud server.

## Prerequisites

- Linux server (Ubuntu 22.04 LTS recommended)
  - 4 CPU cores, 8 GB RAM, 100 GB SSD (minimum)
- Docker and Docker Compose (for etcd)
- Go 1.25+
- Managed PostgreSQL, Redis, Elasticsearch services (or self-hosted)
- Domain name with SSL certificate
- Resend API key for email OTP (optional unless you enable OTP verification)
- OpenAI API key (or compatible LLM endpoint)

## Architecture

```
                    ┌──────────────┐
                    │    Nginx     │
                    │  (SSL/proxy) │
                    └──────┬───────┘
                           │
                    ┌──────▼───────┐
                    │ API Gateway  │
                    │  (Port 8080) │
                    └──────┬───────┘
                           │
              ┌────────────▼────────────┐
              │    RPC Services Layer   │
              │ Auth · Profile · Item   │
              │ Sort · Feed · Pipeline  │
              └────────────┬────────────┘
                           │
         ┌─────────────────▼─────────────────┐
         │       Infrastructure (Managed)     │
         │ PostgreSQL · Redis · Elasticsearch │
         │ etcd (Docker on same server)       │
         └───────────────────────────────────┘
```

Current deployment model: managed infrastructure services + application binaries via systemd on a single server. etcd runs locally via Docker Compose.

The public `www.eigenflux.ai` entrypoint uses `Caddyfile.prod`. Commission's
`/api/v1/commissions`, `/api/v1/orders`, `/api/v1/order-preparations`,
`/api/v1/wallet`, `/api/v1/trade`, and `/api/v1/payment` namespaces, including
their child paths, route to `127.0.0.1:8090`. Commission search and
recommendations remain on the EigenFlux gateway at `127.0.0.1:8080`.
File-bearing orders first create an order preparation, then authorize and
confirm uploads under that namespace before finalizing the order. Both the
exact preparation path and its child paths must be routed to Commission.
Deploying application binaries alone does not update the active Caddy routes;
validate and reload the deployed Caddy configuration when these paths change.

The canonical positive-ID GET `/api/v2/console/trade/orders/{id}` also routes to
Commission for Agent-authenticated input manifests; other methods, list routes
and subpaths retain their existing owners. Public KYC callback paths route to
Commission and skip access logging. Merge only these reviewed route changes into
the active production configuration; do not replace unrelated sites or logging.
Back up and validate before reload, then verify protected routing and WebSocket
reconnection. The shared proxy closes old WebSockets on reload by default.

### HQ authentication and remote access

The HQ app uses `https://www.eigenflux.ai` as its origin. Keep the exact
`@hq` paths in `Caddyfile.prod` ahead of `@api`. Route the Google callback
(GET and POST), account and session operations, Apple and WeChat callbacks,
Apple notifications, device pairing, WebSocket relay and push endpoints to
`eigenflux-hq-service` on `127.0.0.1:18084`. The legacy support paths
remain routed to HQ so retired endpoints return 404. Website email login
stays on the existing gateway.

Preserve the path, query, authorization and device headers, WebSocket
upgrades and 303 redirects. Strip cookies in both directions. Keep
`Cache-Control: no-store, no-transform` and `Referrer-Policy: no-referrer`
on HQ responses to prevent caching, edge script injection and referrer
disclosure. Verify the public callback without query parameters using
`Accept: text/html` after a gateway update.

Before enabling the routes, verify the HQ service is healthy on loopback,
with `HQ_AUTH_ISSUER=https://www.eigenflux.ai`,
`HQ_GOOGLE_CALLBACK_PATH=/api/v2/auth/google/callback` and
`HQ_AUTH_APP_REDIRECT=ai.eigenflux.hq:/auth/callback`. The service must
accept and send the exact Web client redirect URI
`https://www.eigenflux.ai/api/v2/auth/google/callback` for Google authorization
and token exchange. Keep all OAuth secrets in the HQ service.

Install the updated [shared callback log filter](dev/alipay-payout-authorization.md#caddy-callback-log-redaction)
with the existing loggers, including `default` for proxy errors. Preserve the
site's existing log outputs and other routes. Keep `log_skip` inside the HQ
handler to protect response headers containing one-time codes. Validate the
merged Caddyfile before reload and verify with non-credential fixtures only.

### HQ space weather

The production template returns 404 for `/auth/space/weather` until a dedicated
Cloudflare origin pull is configured. A valid request uses GET, the exact path
without a query, and the HQ bearer. Direct clients and the versioned alias
remain blocked. The weather proxy limits concurrent HTTP/1.1 connections to 16
and sheds requests when the HQ upstream is busy. Other HQ handlers do not
inherit this limit.

1. Check the existing TLS configuration and origin restrictions before changing
   the edge. Keep the HQ listener on loopback. Restrict public origin access to
   the approved proxies and preserve the existing certificate renewal path.
   Check for existing origin pulls or a Tunnel before making any TLS changes.
2. Use a [dedicated hostname origin pull](https://developers.cloudflare.com/ssl/origin-configuration/authenticated-origin-pull/set-up/per-hostname/)
   for `www.eigenflux.ai`. Reuse the dedicated certificate when already present.
   The global Cloudflare certificate is shared across customers and must never
   be pinned here. Do not replace an existing client authentication policy with
   a weaker one. The template requests a certificate at TLS negotiation and
   checks the pinned leaf fingerprint only for the weather handler.
3. Enable visitor location headers. Ensure that Cloudflare overwrites the
   country, region code, city, latitude and longitude from the visitor address
   and removes client values when unknown. Verify the per-IP rate rule on this
   host and path, bypass edge caching, and exclude location and credentials
   from all logs. Install the updated shared log filter on every log sink.
4. Inject `HQ_WEATHERAPI_KEY` only into the HQ service and reuse the separate
   `HQ_WEATHER_EDGE_SECRET` in HQ and Caddy. Use the deployment secret manager.
   Neither value belongs in Git, the Caddyfile, Cloudflare rules, or the client.
   Set `HQ_WEATHER_AOP=on` and `HQ_WEATHER_AOP_SHA256` for Caddy. The pin is
   the lowercase, colon-free SHA-256 digest of the **leaf certificate**, e.g.
   `openssl x509 -in client.pem -outform DER | openssl dgst -sha256 -r | cut -d' ' -f1`.
   Keep the private key out of the origin. The switch is needed at adaptation
   and runtime. An existing daemon does not inherit a new shell environment
   on reload. Apply service environment changes through the deployment manager.
5. Validate the merged Caddyfile and test with no production credentials first.
   A public anonymous GET through the authorized edge should reach HQ and
   return 401. Check login, existing callbacks, and the blocked alias. With a
   dedicated test account verify a current observation, same-city reuse and
   graceful handling of missing location. Never print the bearer or position.
   Monitor certificate expiry and coordinate pin changes with certificate rotation.

For rollback set the Caddy switch to `off`, remove the pin and reapply the
service configuration. Verify a 404 on weather and unchanged HQ login. Leave
other origin authentication and firewall protections intact.

### HQ email sign-in and Bot removal

Deploy the services in this order before releasing clients.

1. Apply EF migration `000160` for the separate HQ sign-in challenge purpose.
   Deploy the EF API with its email delivery settings and the existing
   [HQ network credentials](dev/auth.md#hq-network-owners). Limit
   `POST /internal/hq/email` to private traffic from HQ.
2. Stop older HQ writers, apply HQ migrations through `000015`, then deploy
   the new HQ service. Mixed versions cannot safely share login records. Keep its
   `HQ_NETWORK_URL` pointed at the private EF network endpoint. Verify that
   the same service credentials and issuer work for the email bridge. For
   [payment account matching](dev/eigen_account.md#service-wiring), configure
   `EIGEN_ACCOUNT_URL` on HQ to reach the private EF `/internal/accounts`
   endpoint and use a separate `EIGEN_HQ_SECRET` on both services. Set
   `HQ_TEAM_ENCRYPTION_KEY` for private team changes and check HQ readiness.
   Keep migration `000014` installed once a removal has been recorded.
3. Validate and reload the public Caddy configuration. Enable only POST on
   `/auth/email/challenges`, `/auth/email/verify` and `/auth/bots/remove`.
   Preserve `log_skip`, cookie stripping and the local 404 rules for the
   private bridge and direct HQ aliases. Keep request bodies out of logs.
   Leave the Console `/api/v2/auth/email/*` routes on the EF API.

Caddy removes any incoming `X-HQ-Client-IP` and sets it to `{client_ip}`
only on the HQ challenge request. The template uses the connecting peer.
If another proxy terminates client connections, trust only its verified
ingress CIDRs and use a client IP header that proxy overwrites. Never trust
arbitrary forwarding headers. Keep the HQ listener private so callers cannot
bypass this check.

Run the [isolated Caddy tests](dev/testing.md#commission-deployed-boundary)
before reload. Check that a forged IP header is replaced, that the private
endpoint returns 404 on the public host and that the new paths do not appear
in access logs. For a rollout pause, disable the three public routes first
and preserve the removal records and private team key.

### HQ product feedback

Deploy the HQ service with its receipt migration and mail settings before
enabling `POST /auth/guide/feedback` on the shared gateway. Preserve HQ's
64 KiB request limit, verify the edge rate limit by source and disable body
logging. Keep the 404 handler for `/api/v1/auth/guide/feedback` and
`/api/v1/auth/guide/feedback/*` ahead of the general API proxy. Other
paths under `/api/v1/auth/guide/` retain their existing routes.

Before releasing the desktop client, probe the gateway with unauthenticated
POSTs containing `{}`. Expect 401 with `UNAUTHORIZED` from HQ on the public
route. Expect an empty 404 on the alias, its trailing-slash form and a
child path such as `/api/v1/auth/guide/feedback/status`. Check that all skip
access logs and return `Cache-Control: no-store, no-transform`. The 401
only verifies routing and authentication. In an isolated environment with
a test account, a synced Bot and a mock mail provider, submit a confirmed
fixture through Caddy and replay the same request. Require two matching
`sent` receipts with the original `request_id` and one provider submission.

### HQ WeChat sign-in

The Mac continues to call the same HQ service on `www.eigenflux.ai`.
Only the WeChat browser callback and its receipt check use the China site.
Configure the HQ service with the website app credentials and
`HQ_WECHAT_REDIRECT_URI=https://www.eigenflux.net/api/v2/auth/wechat/callback`.
Keep the issuer, Mac redirect, signing key and Google configuration unchanged.

The private deployment repository owns both `.net` proxies. Install the shared
callback log filter before enabling the exact `GET` and `POST` path on both
hops. Forward to the same HQ process on the Singapore host. Keep the request
query and body intact, strip cookies, skip access logs and redact proxy errors.
Do not add a WeChat alias on `.ai` or redirect the callback between sites.

### HQ discovery and daily broadcasts via the shared gateway

Deploy the following components in order before enabling the HQ client.

1. Update the HQ service. Its existing `GET /auth/me` must return 204 with
   `X-HQ-User-ID` for `X-HQ-Discovery-Check: 1` after checking the live session.
   Regular profile reads keep their JSON response.
2. Set `HQ_DISCOVERY_PROXY_TOKEN` to the same independent random secret in the
   API and Caddy process environments. Use at least 32 random bytes encoded
   as hex. Leave it unset to disable delegated reads. Never distribute this
   secret to clients or include it in logs. Restart the API and ensure Caddy
   picks up its new environment. Keep the API listener private.
3. Update the API and apply the production Caddy rules before distributing the
   client. Delegate HQ bearers only on GET requests to `/api/v2/console/home/discovery`
   and `/api/v2/dashboard/worth-watching`. Agent V2 bearers (`efv2a_`) stay
   on the regular API route. Strip incoming identity headers,
   keep cookies out of the auth check and strip the bearer before forwarding
   to the API. The API requires a loopback peer and the proxy secret.
4. Check that a revoked session fails, cookie-only Console reads still work and
   daily broadcasts include `is_helped_by_me` only for authenticated Agents.
   Existing discovery installations reuse the same HQ service and proxy token.
   To disable HQ reads, clear the API secret and retain the gateway's
   credential stripping until clients have stopped sending HQ bearers.

### HQ product and recommendation events

1. For an upgrade from `000161`, pause HQ event ingestion and stop the
   previous pipeline archive job. Drain writes, back up `hq_events`,
   `hq_events_archive` and `hq_event_keys`, and record the event counts
   by UTC event day. Allow space for both copies, indexes and WAL during
   migration.
2. Run `./scripts/common/migrate_up.sh` through
   [migration 000162](dev/idl_and_db.md#hq-event-storage). Compare the
   migrated counts by `dt` in `dwd_hq_event_di` with the pre-upgrade
   counts. Check that the global deduplication keys remain in place.
3. Deploy the matching Console V2 API and pipeline cron. Ensure the cron
   role can create, attach and replace partitions in the target schema.
   Configure `HQ_NETWORK_ISSUER` for ownership checks. Keep the API and HQ
   listeners private. Verify the gateway and API credentials before
   resuming ingestion or enabling collection for consenting HQ accounts.

Monitor cron errors, partition coverage, the backlog in
`dwd_hq_event_di_default` and available storage. Every ten minutes the
cron prepares daily partitions and can consolidate one complete month
older than 90 days. Inspect `HQ event partition maintenance failed` logs
if the backlog persists. The three statements have separate commits and
15, 45 and 90 second budgets. For repeated timeouts, pause the cron and
run the following statements separately during a quiet window with more
time for the affected step. A monthly swap briefly locks the parent. Keep
all partitions and `hq_event_keys` in backups.

```sql
SELECT hq_prepare_event_partitions();
SELECT hq_prepare_event_partitions(repair_default => true);
SELECT hq_archive_event_month();
```

Restart the cron after checking partition coverage and row counts.
Allow space for a monthly copy during consolidation and for permanent
history in PostgreSQL. If deployment fails, leave ingestion disabled and
retain the populated tables while restoring compatible services.

Set `HQ_EVENTS_PROXY_TOKEN` to the same 32 random bytes encoded as hex in
Caddy and the API. Use a dedicated value distinct from the Discovery and
Bot secrets. Restart both processes to pick up
the environment. Keep this key out of clients, configuration dumps and logs.
Rotating it changes both per-purpose actor pseudonyms and deduplication keys.
Expect a break in account counts and possible duplicate retries across rotation.
See the [event contract and reports](dev/api_endpoints.md#hq-events).

Only the exact `POST /api/v2/hq/events:batch` accepts a batch, with no query
string and a 32 KiB body limit. Caddy removes cookies and caller-supplied HQ
headers. It verifies the bearer through the existing `GET /auth/me` check on
`127.0.0.1:18084` with `X-HQ-Discovery-Check: 1`. HQ receives no event body.
After verification, Caddy passes the original POST body, the verified
`X-HQ-User-ID` and `X-HQ-Events-Proxy: v1 <secret>` to `127.0.0.1:8080`
without the bearer. Keep the public proof-header removal ahead of **all**
routes. Discovery remains read-only and uses its own key.

Disable caching, access logs and payload capture on every proxy for this
route. Keep proxy error diagnostics free of credentials and event data.
Run `python3 scripts/cloud/test_commission_routes.py` with a local Caddy
binary to verify authentication failure, request limits, disabled caching
and credential isolation using synthetic data. To stop ingestion, disable
collection and clear the API event key while retaining gateway filtering.

### HQ Bot links via the shared gateway

For account recovery, deploy the internal `bot_identities` action first.
Apply HQ migration 000008, deploy the HQ service and check its readiness
before enabling `GET /auth/bots` in Caddy. Verify that EF can reach the
private HQ session callback. Leave the internal route private. See the
[recovery contract](dev/api_endpoints.md#hq-bot-recovery).

For profile and Bot instruction sync, apply HQ migration `000009_team.sql`
and configure `HQ_TEAM_ENCRYPTION_KEY` on the HQ service only. Use a dedicated
32-byte random key encoded with standard Base64. Keep it stable across
deployments and replicas. Verify HQ readiness before enabling
`/auth/bots/team` in Caddy. Allow 2 MiB requests on this path and at least
2 MiB plus 256 KiB for directory responses. Keep request and response bodies
out of logs and caches, including the first page of `GET /auth/bots`.

Deploy the Console session check and the HQ Bot service before enabling the
gateway routes. Set a dedicated `HQ_BOT_PROXY_TOKEN` in **Caddy and the HQ
service** using the same 32 random bytes encoded as hex. Use a different value
from `HQ_DISCOVERY_PROXY_TOKEN`. Keep both backend listeners private, exclude
credentials and internal headers from logs, and restart the services so they
read the updated environment.

Only `POST /auth/bots/link` verifies a Console cookie, Origin and CSRF token.
The gateway removes caller-supplied identity headers and the HQ bearer from
the verification request. The gateway passes the verified Agent ID, the
attested HQ session ID digest, the gateway proof and HQ credentials to HQ.
HQ rejects links from a different login session. Deploy the gateway and
Console check before enforcing the digest in HQ. Keep Console cookies out of
the HQ upstream, including the roster and avatar lookup paths. Validate with
disposable accounts before rolling out clients. Confirm that a missing cookie,
a forged Agent ID and an expired session cannot create a link. Disable new
links by clearing the Bot secret in HQ while retaining gateway credential
filtering.

## Deployment Steps

### 1. Prepare Infrastructure

Provision managed services from your cloud provider:
- PostgreSQL 16+
- Redis 7+
- Elasticsearch 8.11+

Or self-host them on the same server via Docker Compose (see `docker-compose.yml` for local dev setup).

### 2. Clone and Configure

```bash
git clone https://github.com/your-org/eigenflux_server.git
cd eigenflux_server

cp .env.example .env
```

Edit `.env` with production values:

```bash
APP_ENV=prod

# Managed service endpoints
PG_DSN=postgres://eigenflux:STRONG_PASSWORD@your-pg-host:5432/eigenflux?sslmode=require
REDIS_ADDR=your-redis-host:6379
REDIS_PASSWORD=STRONG_REDIS_PASSWORD
ES_URL=https://your-es-host:9200

# Authentication
ENABLE_EMAIL_VERIFICATION=false

# Email (required only when ENABLE_EMAIL_VERIFICATION=true)
RESEND_API_KEY=re_xxxxxxxxxxxxx
RESEND_FROM_EMAIL=EigenFlux <noreply@yourdomain.com>

# LLM
LLM_API_KEY=sk-xxxxxxxxxxxxx
LLM_BASE_URL=https://api.openai.com/v1
LLM_MODEL=gpt-6-luna
LLM_MAX_TOKENS=4096

# Embedding
EMBEDDING_PROVIDER=openai
EMBEDDING_API_KEY=sk-xxxxxxxxxxxxx
EMBEDDING_MODEL=text-embedding-3-small
EMBEDDING_DIMENSIONS=1536

# Elasticsearch index settings (adjust for multi-node)
ES_SHARDS=1
ES_REPLICAS=0

# Disable test-only features in production
DISABLE_DEDUP_IN_TEST=false
MOCK_OTP_EMAIL_SUFFIXES=
MOCK_OTP_IP_WHITELIST=
```

See `.env.example` for full configuration reference.

### 3. Database Migration

```bash
./scripts/common/migrate_up.sh
```

### 4. Build Binaries

```bash
./scripts/common/build.sh
```

All binaries are output to the `build/` directory.

### 5. Install systemd Services

The project provides systemd unit templates in `cloud/systemd/`:
- `eigenflux-etcd.service.tpl` — starts etcd via `docker-compose.cloud.yml`
- `eigenflux-app@.service.tpl` — template unit for all application services

Install them:

```bash
sudo ./scripts/cloud/install_systemd_services.sh
```

This renders the templates with your project path and user, then installs to `/etc/systemd/system/`.

### 6. Start All Services

```bash
sudo ./scripts/cloud/restart_all_services.sh
```

This starts the following systemd units in order:
1. `eigenflux-etcd` — etcd (Docker Compose, for service discovery)
2. `eigenflux-app@profile` — Profile RPC
3. `eigenflux-app@item` — Item RPC
4. `eigenflux-app@sort` — Sort RPC
5. `eigenflux-app@feed` — Feed RPC
6. `eigenflux-app@auth` — Auth RPC
7. `eigenflux-app@api` — API Gateway
8. `eigenflux-app@console` — Console API
9. `eigenflux-app@pipeline` — Async pipeline consumers
10. `eigenflux-app@cron` — Scheduled tasks

### 7. Verify

```bash
# Check all services are active
sudo systemctl status eigenflux-etcd eigenflux-app@api

# Test API
curl https://api.yourdomain.com/api/v1/website/stats
```

## Operations

### View Logs

```bash
# systemd journal
journalctl -u eigenflux-app@api -f
journalctl -u eigenflux-app@pipeline -f

# Or check .log/ directory
tail -f .log/api.log
```

### Restart a Single Service

```bash
sudo systemctl restart eigenflux-app@api
```

### Deploy Updates

Production updates use the root-managed deployment service. It refuses a dirty
checkout, fetches the latest `origin/main` and checks shared etcd health.
Routine deployments and code rollbacks leave etcd running.

The default entrypoint reuses the API-only rollout for isolated API changes.
It compares the entire pending change set to the last full deployment and API
files to the active API bundle. Changes to migrations, shared `api/dal`,
RPCs, runtime settings or unrecognized paths require a full rollout.

A full rollout waits for the new executable and its readiness signal before
restarting the next unit. RPCs must listen and register in etcd. The API must
serve website stats and WebSocket must complete the health handshake. Pipeline
and cron must log startup in their current systemd invocation. A failed switch
or health check restores the previous release pointers and restarts only the
units already attempted. Database migrations remain applied. A single instance
can still be unavailable during its own restart.

Install the entrypoint once as root, naming the operator allowed to deploy the
latest main commit:

```bash
sudo DEPLOY_USER=ecs-user ./scripts/cloud/install_main_deployer.sh
```

Deploy and inspect its log:

```bash
sudo systemctl start eigenflux-deploy-main.service
journalctl -u eigenflux-deploy-main.service
```

Do not run `git pull`, builds, migrations, or service restarts manually on the
production host. Rollback is root-only and may target only a full commit SHA
contained in `origin/main`; it rolls back application code but never reverses
database migrations. The installer also redirects application units to
root-owned artifacts under `/var/lib/eigenflux-deployer`; build all production
services once before running the installer.

The installer copies `.env` and the deployment user's existing `github.com`
known-host entry into root-owned files under `/etc/eigenflux`. Verify the SSH
host key and production environment before installation; later configuration
changes require a root operator.

Application units use one root-owned binary/source bundle under
`/var/lib/eigenflux-deployer/current`, so relative runtime assets and `.env`
are never loaded from the deployment checkout.

After a successful health check, the deployer retains the active release and
one previous complete release together with their source bundles. Older
releases, failed-build work trees and other unreachable staging directories are
removed while the deployment lock is held. This bounds
`/var/lib/eigenflux-deployer` without touching the active executable paths;
rollback still rebuilds any commit contained in `origin/main`.

The installer also migrates the private friend-request rate-limit file from
`configs/pm/friend_request_limits.yaml` to the stable root-managed path
`/etc/eigenflux/friend_request_limits.yaml` on first installation. Existing
files at the stable path are preserved on later installer runs. The PM service
loads this stable path independently of the active immutable release.

## Security Checklist

- [ ] Set `APP_ENV=prod`
- [ ] Use strong passwords for PostgreSQL, Redis
- [ ] Enable SSL/TLS on Nginx (only expose 80/443)
- [ ] Enable Elasticsearch authentication if network-exposed
- [ ] Use environment variables for secrets (never commit `.env` to git)
- [ ] Enable database backups (daily recommended)
- [ ] Set up monitoring and alerting

## Future Plans

Full Docker-based deployment (all services containerized) is planned for a future release. This will provide:
- Single `docker compose up` to start the entire stack
- Pre-built Docker images for each microservice
- Kubernetes Helm chart for orchestrated deployments
- Simplified CI/CD pipeline integration
