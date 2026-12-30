# Self-hosting OpenRails

The standalone server is OpenRails as its own service: one binary,
`openrails run-server`, serving the HTTP API at `/v1`, the staff console at
`/admin`, the payment page on its checkout origin, provider webhooks and the
background workers. Your application calls it over HTTP, from Go with the same
`*openrails.Client` the embedded engine hands out ([the client](client.md)), or
from any stack ([without the Go client](client.md#without-the-go-client)). You
operate it, its PostgreSQL and its secrets. To run billing inside your own Go
process instead, see [the embedded guide](embedded.md).

## Requirements

| Service | Needed | Holds | Losing it |
|---|---|---|---|
| PostgreSQL 18+ | yes | everything: payments, balances, grants, subscriptions, access, catalog, provider intents and River's queue. OpenRails owns one schema (`billing`), its River schema (`billing_river`) and the server's AuthKit schema (`billing_auth`); the instance may be shared. | data loss. Provider-owned facts can be re-read with a PSP import; the ledger, credits, access and catalog exist nowhere else. |
| ClickHouse 26.8 LTS | for usage | the event store usage needs: usage reporting, the gate, metered prices and usage history ([event store](#event-store)); meters, allowances, metered entitlements and exact consumptions need none | a ClickHouse without the store's identity is refused at boot: restore its backup |
| Redis 6.2+ (or a Redis-compatible server) | for more than one instance | usage holds and usage rate limits' counters, rate limits, admin lockouts, captcha challenges, card-testing declines, NMI request pacing, AuthKit's rate limits and spent DPoP proofs | each instance keeps them in memory: right for one instance only. No money path needs Redis, and nothing in it needs a backup. |
| Vault | optional | with `vault.kv_mount`, every merchant's configuration, credentials included; a Transit mount signs for Solana crankers | without a KV mount the merchant manifest is the configuration, read-only |
| SMTP | optional | billing mail, the server's own sign-in codes | no email |

One PostgreSQL role runs migrations, the server, the workers and the CLI, and
owns every object it creates: there are no grants and no row-level security.
Tenant isolation is the `merchant_id` (or `psp_id`) predicate every query
carries. Two applications sharing a schema connect as that role or `SET ROLE`
to it.

## Install

| Form | Where |
|---|---|
| Binary | the release assets of each `vX.Y.Z` tag: Linux and macOS on amd64 and arm64, Windows on amd64, with checksums, SBOMs and provenance |
| Image | `docker.io/openrails/openrails:vX.Y.Z` (also `X.Y`, `latest`, and on `ghcr.io/open-rails/openrails`); its entrypoint is the `openrails` CLI |
| Helm | `oci://ghcr.io/open-rails/charts/openrails`, chart `X.Y.Z` for image `vX.Y.Z` ([Kubernetes and Helm](#kubernetes-and-helm)) |
| Source | `task build` builds `bin/openrails`, embedding the console if `task admin-build` ran and the payment page if `task payment-page-build` ran |

`openrails version` prints the version, commit and build date.

The server listens on loopback (`127.0.0.1`) unless `host` names another address; a container sets `0.0.0.0`, and the image, the chart and Compose do. From a checkout, `task dev` runs it beside its dependencies ([local development](#local-development)).

## Local development

`task dev:services` starts the Compose dependencies (PostgreSQL, Redis, ClickHouse and Vault, each on a loopback port) and mounts Vault's engines; `task dev:services:stop` stops them. `task dev` runs the server under Air on `127.0.0.1:3053` and the console under Vite at `http://localhost:3054/admin/`; it first checks the dependencies are up and Vault has its `kv` mount, and otherwise names `task dev:services` and exits. Air rebuilds the server on every change to a `.go` or `.sql` file, migrations included, and the server's output is also written to `tmp/dev.log`, replaced each start. Once the server is ready it seeds a local operator and prints the sign-in; `task dev:login` prints it again. Ctrl+C stops the server and the console, not the dependencies.

| Sign-in | |
|---|---|
| email | `operator@localhost.test` |
| password | `openrails` |
| role | `root:owner`; plain loopback `task dev` sets `DEV_MODE=true` (mandatory 2FA off locally), while `task dev:tunnel` and production keep mandatory 2FA on |

To test live inbound PSP webhooks locally, run `task dev:tunnel` (or `NGROK_URL=https://your-domain.ngrok.app task dev:tunnel` for a reserved domain) instead of `task dev`. It requires `ngrok` on `PATH`, starts an HTTPS tunnel to Vite on `127.0.0.1:3054`, and sets `PUBLIC_URL` to the tunnel origin so the console, AuthKit, and provider webhooks share one URL. Plain `task dev` stays strictly loopback and requires no tunnel.

Because the tunnel exposes the local console and default `operator@localhost.test` account on the public internet, enroll 2FA on first sign-in, use test or sandbox PSP keys only, and stop the tunnel when finished. When `AUTH_KEYS_PATH` is unset, `task dev:tunnel` creates local AuthKit keys under `tmp/dev-tunnel-auth` and copies any existing `task dev` `totp.key` from `${XDG_STATE_HOME:-~/.local/state}/authkit/development/<sha256("http://localhost:3054")>/totp.key` (stripping its `development:` mark) so already-enrolled authenticators keep working; if you enroll 2FA under `task dev:tunnel` first and later switch back to `task dev`, pass `AUTH_KEYS_PATH="$PWD/tmp/dev-tunnel-auth"`. `ngrok` forwards `X-Forwarded-For` through Vite to `127.0.0.1:3053`; `TRUSTED_PROXIES` remains unset by default.

Vault is a local development server backed by file storage (`vault_data`), auto-initialized and unsealed with root token `openrails-dev-root`, with KV v2 at `kv` (the server's `vault.kv_mount`) and Transit at `transit`. Restarts keep the mounts and everything stored in them. `docker compose down -v` discards every local service's data.

Root holds that operator, so the server logs no setup link ([the first operator](#first-run)). That operator's password is published, so the server refuses to start listening beyond loopback while the account exists, wherever the database came from. The Compose `openrails` service (`docker compose --profile openrails up -d`, followed by `docker compose logs -f openrails`) listens on `0.0.0.0` in its container and so refuses a database `task dev` seeded: start it on a fresh one (`docker compose --profile openrails down -v` removes everything, volumes included).

## First run

The example's server files are a working local configuration. `config.yaml` is
the process: listeners, database, Redis and the server's AuthKit.

```yaml guide:standalone-config
# The merchant's configuration, its PSPs and their keys, is merchant.yaml: read
# at boot and read-only. To change it in the console instead, name a Vault KV
# mount (vault.kv_mount) and keep only the merchant's name in merchant.yaml.

port: 3053
public_url: http://localhost:3053 # where browsers and PSPs reach this server

database:
  url: postgres://openrails:openrails@postgres:5432/openrails?sslmode=disable
redis: # optional for one server; replicas share rate limits and spent proofs through it
  url: redis://redis:6379

# The server's own AuthKit takes its issuer and resource from public_url. On
# a loopback URL it generates development keys; in production its keys are
# keys.json and totp.key in /vault/auth (auth.keys.path).

# Receipts and payment notices, sent from the merchant's from_email.
email_smtp:
  host: mailpit
  port: 1025
  from: "OnlyDemo Billing <billing@onlydemo.example>"
```

The merchant manifest declares each merchant: its name, the issuer whose tokens
act for it, its settings and its PSPs ([the merchant manifest](#the-merchant-manifest)).

```yaml guide:standalone-merchant
version: 1
merchants:
  onlydemo: # your merchant's name: lowercase letters, digits and hyphens
    display_name: OnlyDemo
    remote_application: # the app's AuthKit: its tokens act for this merchant only
      issuer: http://localhost:8080
      jwks_uri: http://localhost:8080/.well-known/jwks.json
    profile:
      from_email: billing@onlydemo.example # receipts come from this address
    psps:
      nmi-main: # your name for this account; any key you like
        rail: nmi
        environment: sandbox # live (real money; the default), test (an NMI account in test mode) or sandbox (a sandbox.nmi.com account)
        gateway_id: "000000" # the NMI dashboard's Gateway ID
        tokenization_key: your-public-tokenization-key # the browser's card fields use it
        secrets:
          security_key: your-private-security-key
          webhook_signing_secret: your-webhook-signing-key
```

Start it, then check readiness and the public API:

```sh
openrails run-server --config config.yaml --merchant-manifest merchant.yaml
curl --fail-with-body http://localhost:3053/health/ready
curl --fail-with-body http://localhost:3053/v1/config
```

The server migrates the database under an advisory lock, applies a mounted `/etc/openrails/bootstrap.yaml` once, creates the merchants the manifest names, arms each PSP whose credentials its provider confirms, and starts the workers. It never applies a catalog: that is an operator step.

```sh
openrails catalog apply catalog.yaml --config config.yaml --merchant onlydemo
```

**The first operator.** No credential is shipped or configured. While no account holds a root role, the server logs a single-use setup link on start, at warning level ("no administrator yet"):

```text
https://billing.example.com/admin/setup#token=…
```

Open it, create the owner account (email, username and password) and enroll the second factor its first sign-in asks for. Signed in, the console asks for the first merchant's name (and, where Vault holds configuration, its display name; you can skip it) and creates it owned by you, then its overview asks you to connect a payment provider: no customer can pay until a PSP is armed. Where Vault holds configuration the step leads to its PSPs page; from a file, declare the PSP in the manifest ([below](#the-merchant-manifest)) and restart. A server whose manifest already declares merchants skips the merchant step. The link is valid 24 hours and only its hash is stored; a restart while it lives logs only its expiry and names `openrails setup-link`, a start after it expires logs a new one, and once anyone holds a root role it creates nobody. The process that runs the workers logs it (`run-server`, or `run-worker` beside `run-server --no-workers`). From the server's shell, `openrails setup-link` issues a fresh one that replaces a live link and creates an owner even while operators exist: the break-glass. Both need the console, whose `/admin/setup` page opens them.

An init job can seed operators instead, then no link is logged: a bootstrap manifest user holding a root role, with a password they reset through the console (which needs `email_smtp`), as a deployment with `admin_console.disabled` must:

```yaml
users:
  - email: ops@example.com
    username: ops
    email_verified: true
    password: {reset_required: true}
    root_role: root:owner
```

A private deployment's first run, as an init job: the bootstrap manifest seeds that operator and root's trusted applications.

```sh
openrails push-auth-bootstrap --file /etc/openrails/bootstrap.yaml
openrails push-merchant-config --file /etc/openrails/merchants.yaml --insert
openrails catalog apply /etc/openrails/catalog.yaml --merchant your-merchant
```

In production set an https `public_url`, mount a real signing key and `totp.key` ([secrets](#secrets)) and set `trusted_proxies` behind a proxy. Boot ignores an unknown key and logs a warning naming it, with the key it nearly spells; a near miss of a key under `auth`, `admin_console` or `captcha` refuses boot instead.

## Configuration sources

Each key of `config.yaml` but a policy section ([below](#configuration-reference)) can come from three places; the later wins:

1. `config.yaml` (`--config`/`-c`, else `OPENRAILS_CONFIG`, else `config.yaml` in the working directory or `config/`). A file named by the flag or the variable must exist; the default `config.yaml` is optional.
2. Mounted secret files: a file named like the key's environment variable under
   `/vault/secrets` (`VAULT_SECRETS_PATH` names another directory). Vault Agent,
   a Kubernetes Secret or CSI renders them.
3. The environment: the key's path upper-cased and joined by `_`
   (`database.url` is `DATABASE_URL`, `email_smtp.password` is
   `EMAIL_SMTP_PASSWORD`). A list is comma-separated or a JSON array; a section
   may be a JSON object. A `.env` in the working directory is loaded too, and
   the server logs that it did.

Exceptions to the mechanical name: `VAULT_ADDR` is `vault.address` and `VAULT_CACERT` is `vault.ca_cert`; `AUTH_KEYS_PATH` is `auth.keys.path`. A key is spelled exactly as here. With `database.url` unset, libpq's own variables (`PGHOST`, `PGPORT`, `PGDATABASE`, `PGUSER`, `PGPASSWORD` or `PGPASSFILE`, `PGSSLMODE`, `PGSSLROOTCERT`) name the database.

The file is two Go types: `server.Config`, whose `Engine` is `embedded.Config` with its keys at the top level, and the keys only the binary reads (the connections it opens, `logger`). A key neither reads is ignored, with a warning naming it at boot (and the key it nearly spells); one that nearly spells a key under `auth`, `admin_console` or `captcha` refuses boot ("did you mean"). Embedded, decode the same keys into `embedded.Config` (its `yaml` tags).

The environment holds secrets and per-environment facts (URLs, hosts, ports, credentials); `config.yaml` holds policy. `rate_limits` is set in `config.yaml` alone: a variable or secret file naming one refuses boot.

Three inputs configure a deployment, each on its own lifecycle:

| Input | Owns | Read |
|---|---|---|
| `config.yaml` and its sources | the process: database, Redis, Vault, the server's AuthKit | at boot |
| the merchant manifest, or Vault | each merchant: name, settings, notices, PSPs and their secrets | at every boot (file), or live (Vault) |
| catalog documents | products, prices, entitlements, allowances, provider links | only when an operator applies one ([catalog](client.md#catalog)) |

The process configuration never decides whether money is real: each PSP's
declared environment does ([merchant configuration](client.md#merchant-configuration-and-psps)).

## Configuration reference

[`config/config.example.yaml`](../config/config.example.yaml) is an annotated file;
[`.env.example`](../.env.example) lists every environment variable with its
default and [`config/merchant.example.yaml`](../config/merchant.example.yaml) every key of a
merchant's document, both generated from the configuration types (`go -C server
test ./internal/hostconfig -run TestExamples -update`; that test refuses them
stale). Durations
are Go durations (`90s`, `24h`). Every key below is read at boot. The defaults
run a server on this machine against the repository's Compose dependencies
(`docker compose up -d`) with nothing configured but `public_url`; none relaxes a protection, and a deployment that leaves one unset fails to connect or refuses to boot. The top-level keys: `host`, `port`, `metrics_port`, `logger`, `dev_mode`, `public_url`, `checkout_origin`, `trusted_proxies`, `outbound_ips`, `pci_compliance`, `network`, `database`, `clickhouse`, `redis`, `auth`, `admin_console`, `email_smtp`, `vault`, `card_vault`, `solana`, `hyperswitch`, `rate_limits` and `captcha`.

**Listener and lifecycle**

| Key | Default | Meaning |
|---|---|---|
| `host` | `127.0.0.1` | the address both listeners bind (`HOST`), an IP literal. The loopback default reaches nothing off this machine; a container sets `0.0.0.0` (the image, the chart and Compose do) and its platform decides exposure. Off loopback the server refuses to start while the development operator `operator@localhost.test` exists ([local development](#local-development)) |
| `port` | `3053` | the public listener: API, console, payment page, webhooks |
| `metrics_port` | unset | the metrics listener: the operator's Prometheus `GET /metrics` (dependency up/down, abuse-state fallbacks, per-job-kind health), on its own port so it is never public; unset serves none, and the chart sets 9090. Not the merchant dashboard's business metrics (`POST /v1/metrics/query`, `GET /v1/dashboard`, etc.) on `port` |
| `logger.level` | `info` | `debug`, `info`, `warn` or `error`; logs go to stderr, text on a terminal and JSON otherwise. At `info` a standing state (a PSP held without credentials, a readonly merchant, a parked operation) logs once per change, a loop's failures as one line with a count per cause; each request logs at `debug`, one that took 5s or more at `warn` |
| `dev_mode` | `false` | local development mode (`DEV_MODE`): disables mandatory staff 2FA; refuses to boot unless both `host` and `public_url` are loopback |

**Routes**

Every route group is served: public, customer (`/v1/me`), payment and webhook routes, customer support, the catalog, the merchant's configuration, business metrics and your backend's programmatic calls (all under resource-first `/v1/*` paths). Each route's permission gates it.

**URLs and origins**

| Key | Default | Meaning |
|---|---|---|
| `public_url` | none: boot refuses without it | where browsers and PSPs reach the server, without `/v1` (`http://localhost:3053` locally). Provider callbacks and billing links are built on it; Stripe webhook registration needs it public https |
| `checkout_origin` | none | needed only to serve OpenRails' own hosted pay page: its separate origin ([the payment page](#the-payment-page)). Leave it unset with the embedded checkout or your own card form; pay URLs then answer `pay_url_unavailable` |
| `trusted_proxies` | none | CIDRs of your own proxies, used by both OpenRails and AuthKit. A malformed CIDR or `/0` prefix refuses startup. Cloudflare's published ranges are built in ([proxies](#tls-proxies-cors-and-webhooks)) |
| `outbound_ips` | none | static egress IP addresses or CIDRs (`OUTBOUND_IPS`, comma-separated or JSON array) exposed to authenticated staff on `GET /v1/configuration` (`outbound_ips_source: "configured"`) and shown with copy buttons in the console for provider IP allowlists (such as CCBill DataLink). When unset, OpenRails falls back to a cached, fail-open lookup of this server's current public IPv4 egress (`outbound_ips_source: "detected"`). Editable live in Vault Deployment Settings unless pinned in `config.yaml`, a secret file, or the environment; rejects invalid, unspecified (`0.0.0.0`, `::`), or `/0` entries |
| `pci_compliance` | `saq_a` | deployment-level PCI DSS compliance posture (`PCI_COMPLIANCE`): `saq_a` (default, raw card input refused with `403 direct_card_not_enabled`) or `saq_d` (enables ephemeral direct-card pass-through on supported non-custodial card PSPs such as NMI; raw PAN and CVV are never persisted or logged) |
| `network.enabled` | `false` | opt-in deployment-global customer profiles (`NETWORK_ENABLED`). The stock `run-server` and `run-worker` refuse `true` before connecting to dependencies. A Go host embedding `server.New` supplies a network authenticator in its engine dependencies to enable the sibling schema, the `/v1/network/*` routes and `customer_account_mode: "shared"` |
| `network.schema` | `<database.schema>_network` | PostgreSQL sibling schema holding opt-in network profile tables (`NETWORK_SCHEMA`, defaults to `billing_network`); ignored when `network.enabled` is `false` |

A return URL (a pay URL's `success_url` and `cancel_url`, a hosted payment's `return_url`, the Stripe billing portal's return) may name only the billing origin, the origin of the merchant's issuer, or one of its `checkout.embed_origins`, so one merchant's checkout never returns to another's site.

**Database**

| Key | Default | Meaning |
|---|---|---|
| `database.url` | `postgres://app:app_password@localhost:5434/openrails_db?sslmode=disable` when neither it nor a libpq variable is set | the connection string (`DATABASE_URL`). Unset, libpq's `PG*` variables name the database, `sslmode` `verify-full` off this machine unless `PGSSLMODE` says otherwise. The default is Compose's Postgres: a deploy that forgets its database fails to connect |
| `database.session_url` | none | the same database and role without the pooler (`DATABASE_SESSION_URL`), when `database.url` is PgBouncer in transaction mode: the engine's pool then prepares no statement, and its listeners, session locks, migrations, AuthKit's pool and one-off commands connect through `session_url` |
| `database.schema` | `billing` | every OpenRails table, function and type; a plain identifier. River's jobs are in the schema plus `_river` |
| `database.skip_migrations` | `false` | boot checks OpenRails', AuthKit's, River's and the event store's migrations and applies none; run `openrails migrate up` yourself ([upgrades](#upgrades-and-migrations)) |

Boot migrates, replicas taking turns on a lock, unless `database.skip_migrations`; `openrails migrate up` runs the same ahead of a deploy. A separate pool of 4 connections renews idempotency and webhook claims: count it in `max_connections`.

Boot waits for the database, failing at once on refused credentials or a missing database. A running server that loses it answers 503 on `/health/ready` and 200 on `/health/live`, and serves again once it returns. Failed connections and a database refusing them while it starts back off together, up to 30 seconds apart; River logs the outage once every 30 seconds across its queues.

SQL is authored in `billing`; another schema is reached by one token-aware
rewrite of schema qualifiers, never other strings. The server's AuthKit keeps its
tables in `<database.schema>_auth` (`billing_auth`) and its jobs in `<database.schema>_river`.

**Event store**

| Key | Default | Meaning |
|---|---|---|
| `clickhouse.url` | `clickhouse://localhost:9000/openrails` | `clickhouse://user:password@host:9000/database` over the native protocol; the path names the event store's database (`openrails` by default), created or upgraded at boot. A secret (`CLICKHOUSE_URL`). Set, the server waits for it at boot like the database; set empty, usage is off. The default is Compose's ClickHouse: when it does not answer at boot, the server logs one line and runs with usage off |
| `clickhouse.events_kept_days` | `7` | how many days raw usage events are kept after ingestion: what usage reads by invoker reach back to, and how long an event sent again counts once. The rollups (periods, history, limit windows) are kept regardless; a boot sets the TTL |

**Redis**

| Key | Meaning |
|---|---|
| `redis.url` | `redis://user:password@host:6379/db`, or `rediss://` over TLS; a secret (`REDIS_URL`). While a declared Redis does not answer, a DPoP proof or a JWT-bearer or client assertion is refused (503): another replica could not see it spent |
| `redis.ca_cert` | the PEM bundle that verifies a `rediss://` server; unset, the system roots |

A Redis section that sets nothing declares none. One with invalid settings is
turned off and reported (`openrails_configuration`); one that stops answering
costs sharing, not service ([scaling](#scaling-and-redis)).

**The server's AuthKit**

OpenRails derives its AuthKit's configuration ([the server's AuthKit](#the-servers-authkit)); a deployment sets only where its keys live. Any other `auth` key or `AUTH_*` variable is ignored, with a warning, as an unknown key; one that nearly spells `keys` or `keys.path` refuses boot.

| Key | Default | Meaning |
|---|---|---|
| `auth.keys.path` | unset: AuthKit reads `/vault/auth`, or for a loopback `public_url` generates development keys beneath `XDG_STATE_HOME` (the image sets it to `/vault/auth`) | the directory holding `keys.json` and `totp.key` (`AUTH_KEYS_PATH`), neither group- nor world-writable; file-watched |

A renamed merchant answers only at its new name: its former name resolves nothing and another merchant may claim it.

**The admin console**

| Key | Meaning |
|---|---|
| `admin_console.disabled` | omit the console at `/admin` (an API-only server) |

**Mail**

| Key | Meaning |
|---|---|
| `email_smtp.host`, `email_smtp.port` | any SMTP server; port 465 is implicit TLS, others STARTTLS. An empty host sends no mail |
| `email_smtp.username`, `email_smtp.password` | credentials (`EMAIL_SMTP_PASSWORD` from a secret) |
| `email_smtp.from` | the deployment's own mailbox (`Billing <billing@example.com>`), whose name heads every email; billing mail uses the merchant's `profile.from_email` when set. A malformed SMTP configuration logs a warning and leaves email off. `openrails setup-link` still prints the link |

The server wires `helpers/message/email` over this SMTP server into AuthKit (for account emails) and into User Intelligence's `inbox.NewDirectEmail` (in `<database.schema>_messages`) for direct customer billing email delivery — holding outbound mail under `outbox.DeliveryModeHold` while a merchant's `writes = readonly`, capping transactional sends at 6 per 24 hours per customer, and expiring queued sends after 72 hours. It sends no text messages: OpenRails holds no customer phone number. A merchant whose document names notifications endpoints has its customers' notices published there instead, by each customer's issuer, to the User Intelligence of its own application, which decides inbox, email or SMS ([merchant configuration](merchant-configuration.md)).

**Vault, card vault and Solana**

| Key | Meaning |
|---|---|
| `vault.address` | the server (`VAULT_ADDR`); declaring any `vault` key connects |
| `vault.ca_cert` | the PEM file of the CA that signed Vault's certificate (`VAULT_CACERT`); set, it is the only trust |
| `vault.kv_mount` | a KV v2 mount: Vault holds merchant configuration ([Vault](#vault)) |
| `vault.scope_prefix` | the path under the mount: `openrails` by default |
| `vault.transit_mount` | the Transit mount for Solana crankers: `transit` by default |
| `vault.namespace` | a Vault Enterprise namespace |
| `vault.auth_method` | `kubernetes`, `approle` or `token` |
| `vault.k8s_role` | the kubernetes auth role |
| `vault.role_id`, `vault.secret_id` | AppRole credentials |
| `vault.secrets_path` | a directory whose `VAULT_SECRET_ID` file is re-read at every re-authentication |
| `vault.token` | a token (development, or one a sidecar manages; `VAULT_TOKEN`) |
| `vault.auth_mount` | where the auth method is mounted, without `auth/`; default its name |
| `card_vault.tenant_id` | the operator's hosted card vault, which a PSP stores its cards in with `card_vault: platform`: its Basis Theory tenant |
| `card_vault.kv_mount` | where its credential document lives (`platform_vault/<tenant_id>`); default `vault.kv_mount`. Setting only this keeps merchant configuration in files |
| `solana.owners` | the deployment's Solana plan authority keys, in order: `{mode: vault_transit, key}` (recommended: the key never leaves Vault Transit) or `{mode: local_keypair, private_key}`. The first owns newly published plans (`create_plan`), and each listed owner may sign `update_plan` to rotate `Pullers[4]` on plans it owns. Keeping `solana.owners` separate from `solana.crankers` lets hot puller keys rotate without losing existing subscriptions; when omitted, the first listed entry in `solana.crankers` acts as the plan owner. `SOLANA_OWNERS` takes the list as JSON |
| `solana.crankers` | the deployment's hot Solana puller keys, in order (up to four non-owner keys): `{mode: vault_transit, key}` or `{mode: local_keypair, private_key}`. Populated into `pullers[0..3]` at `create_plan` and updated across active plans via `openrails solana sync-pullers` (`update_plan`). The first authorized puller (or the plan's `owner` for legacy plans with empty `pullers`) signs `transfer_subscription` pulls. Empty (with no `solana.owners`) turns Solana rebilling off; a plan with no held owner or whitelisted puller waits on its `hold.solana_plan_owner` incident until one is held. `SOLANA_CRANKERS` takes the list as JSON |
| `hyperswitch.api_base_url`, `hyperswitch.sdk_url` | a deployment's HyperSwitch custodian endpoints; http only on a loopback IP literal, a fixture refused beside a live PSP |

**Abuse limits**

| Key | Default | Meaning |
|---|---|---|
| `rate_limits.purchase.requests_per_minute` | `10` | buying: checkout and paying an invoice ([abuse limits](#abuse-limits)) |
| `rate_limits.payment.requests_per_minute` | `40` | a customer's payment-method routes |
| `rate_limits.subscribe.requests_per_minute` | `20` | a customer's subscription changes |
| `rate_limits.webhook.requests_per_minute` | `1200` | provider callbacks |
| `captcha.provider`, `captcha.site_key`, `captcha.secret_key` | `turnstile` | both keys set turn captcha on; `turnstile`, `recaptcha-v3` or `hcaptcha` |
A bucket set to 0 is unlimited: a deployment whose gateway limits sets every bucket to 0. Captcha is on only with its keys. Every destructive action, a customer's own included, has fixed quotas ([destructive-action breaker](#destructive-action-breaker)). The example file sets the shipped limits explicitly:

```yaml
rate_limits:
  purchase: {requests_per_minute: 10}
  payment: {requests_per_minute: 40}
  subscribe: {requests_per_minute: 20}
  webhook: {requests_per_minute: 1200}
```

## The merchant manifest

The manifest is `version: 1` and `merchants.<name>`, each entry a merchant
document ([its fields and every rail's PSP](client.md#merchant-configuration-and-psps))
plus, on the server, `remote_application`: the app's issuer (`issuer` with
`jwks_uri`, inline `jwks` or `public_keys`), a trusted issuer in the merchant's
group holding its owner role ([trusted issuers](#trusted-issuers)).

`run-server` and `run-worker` read it at every boot: `--merchant-manifest PATH`
(an explicit path must exist), else `/etc/openrails/merchants.yaml` when present;
none boots control-plane-only. At boot:

1. The manifest parses: a stale field it does not take is ignored, with a warning and a `config.invalid` incident (a retired key names what replaced it; a misplaced one, such as top-level `users` or `catalogs` or an entry's own `slug`, where it belongs). A field that nearly spells a key at its level (case, `_` and `-` aside, an `s` added or dropped, or two edits), or whose drop would empty a `psp_routing` rule's `match`, refuses that document alone, which reports `consistency.merchant_config.not_served`; settings and PSP declarations the configuration API would refuse, and secrets for an undeclared PSP, refuse boot.
2. Missing merchants are created and each PSP's and custodian's identity is recorded; PostgreSQL keeps only those identities, never configuration. A name that already belongs to a merchant is bound only when the manifest created or bound that merchant before, or nobody (no user, key or application) holds a role in it. Any other merchant under the name, such as one a user claimed, is refused and reported until an operator renames one of them and restarts, and never receives the manifest's configuration. A one-off command that reads the manifest (`openrails catalog apply --merchant-manifest`, the conventional path) configures only a merchant the manifest created or a boot bound, and refuses any other.
3. A document the merchant still cannot serve is refused alone and reported (`openrails_configuration`); the merchant serves the rest.
4. An existing merchant's `remote_application` is declared after its document: a changed one replaces the issuer's keys, and an entry without one disables the issuer it declared before. Deleting the whole entry leaves that issuer enabled, and so does an entry with an unread field that is, resembles or sits under `remote_application`. An issuer that cannot be declared, such as one another merchant holds, is refused alone and reported as `merchants.<name>.remote_application`; the merchant's document still serves.
5. Each PSP's environment is verified with its provider in the background
   before it arms; the server never waits on a provider to start.

Without Vault the file is the configuration, held in memory with its credentials: the configuration routes read it (never credentials) and the edit routes are not mounted. Change it by editing the file and restarting. `openrails get-merchant-config` and `apply-merchant-config` read and apply metadata by revision where Vault holds it (a field the applied file does not take refuses it, naming the field and the one it nearly spells); `push-merchant-config --insert` creates the merchants a manifest names; `dump-merchant-config --slug` prints a merchant's configuration in the manifest's shape, without credentials.

**Secrets.** The manifest is one file. Keep PSP secrets out of a committed copy: put them in Vault (`vault.kv_mount`), or keep the whole manifest, secrets included, in a secret store and mount the file from it (the chart's `secrets.merchantManifest`). To rotate a credential in the file, update the secret and restart.

## Secrets

Nothing in `config.yaml` needs to be secret: every secret can come from a
mounted file or the environment, named like its key's variable.

| Secret | Where it goes |
|---|---|
| database URL | `DATABASE_URL`, and `DATABASE_SESSION_URL` behind a transaction pooler (with `sslmode=verify-full` across a network) |
| Redis | `REDIS_URL`, `REDIS_CA_CERT` |
| ClickHouse | `CLICKHOUSE_URL` |
| SMTP | `EMAIL_SMTP_PASSWORD` |
| Vault | `VAULT_TOKEN`, or `VAULT_SECRET_ID` re-read from `vault.secrets_path` |
| Solana local keypairs | `SOLANA_OWNERS`, `SOLANA_CRANKERS` |
| AuthKit's signing key and TOTP key | `keys.json` and `totp.key` under `auth.keys.path` |
| PSP and custodian credentials | Vault, or the merchant manifest mounted from a secret |

`keys.json` lists `signing_keys` and `verify_keys`, each entry a `kid`, a PEM key and an optional `alg`; the first signing key signs. Make it ML-DSA-65, AuthKit's default, with AuthKit's `keygen`. The file is watched: rotate by putting a new key first and moving the old one's public half (`keygen -verify`) into `verify_keys` until its tokens expire. AuthKit's [keys](https://github.com/open-rails/authkit/blob/master/docs/keys.md) has the rules. Never rotate `totp.key`: enrolled authenticators depend on it.

```sh
go run github.com/open-rails/authkit/cmd/keygen@v1.76.0 -alg ML-DSA-65 -kid mldsa65-2026-12 \
  | jq '{signing_keys: [.]}' > keys.json
openssl rand -base64 32 > totp.key
```

## Vault

`vault.kv_mount` makes Vault the only merchant configuration source. Staff then edit configuration over HTTP (`PATCH /v1/configuration`, the `/v1/psps` routes) or in the console, starting from an empty configuration, and automation may write the documents directly. Beside Vault a manifest names the merchant only (its slug and `remote_application`): configuration it declares is refused and reported, naming what it declares, and Vault's serves. There is no import or seeding step.

| Capability | Setting |
|---|---|
| merchant configuration, credentials included | `vault.kv_mount` (KV v2) |
| the operator's platform card vault credentials | `card_vault.kv_mount`, default `vault.kv_mount` |
| Solana `vault_transit` owners and crankers: Vault signs, the key never leaves | `vault.transit_mount`, default `transit` |

**Document paths**, one JSON document per object under the merchant's id
(`openrails merchants get <name>` prints it; a rename never moves it):

```
<kv_mount>/<scope_prefix>/merchants/<merchant-id>/merchant
<kv_mount>/<scope_prefix>/merchants/<merchant-id>/psps/<key>
<kv_mount>/<scope_prefix>/merchants/<merchant-id>/custodians/<key>
<kv_mount>/<scope_prefix>/merchants/<merchant-id>/messages
<kv_mount>/<scope_prefix>/credential_fingerprint_key
<card_vault.kv_mount>/<scope_prefix>/platform_vault/<tenant_id>
```

Documents use the manifest's spelling, flat, with credentials under `secrets`; a stale unknown field a document does not take is ignored: the document loads without it, the log warns and a `config.invalid` incident names it. A removed key (`card_vault`, `charge_psps`), a field that nearly spells one of the document's keys, or a field whose drop would empty a `psp_routing` rule's `match` refuses the document naming what replaced it or what it meant: its previous revision keeps serving and `consistency.merchant_config.not_served` reports the refusal. A key matches `^[a-z0-9][a-z0-9_-]{0,62}$`. `credential_fingerprint_key` is created on first start and keys the fingerprints that catch one gateway account declared twice: back it up with Vault.

```sh
id=$(openrails merchants get shop | jq -r .id)
vault kv put -mount=kv openrails/merchants/$id/psps/nmi-main @nmi-main.json
```

**Revisions.** A document's KV version is its revision. Edits through OpenRails write with check-and-set, and `expected_revision` refuses an object changed since (`409 revision_mismatch`). An edit through OpenRails reaches every replica at once (PostgreSQL `NOTIFY`); one made in Vault directly is reloaded in the background by the merchant's first use 30 seconds or more after a replica last loaded it, and served from then on. A document that fails validation is not served: the version before it keeps serving, the `openrails_configuration` probe names it and a `config.invalid` incident stays open. OpenRails never writes over it: while the merchant document's newest revision is refused, `GET /v1/configuration` names it as `refused_revision`, and edits answer `409 revision_mismatch` until an update names it as `expected_revision`, which replaces it with the served configuration plus that update, or until it is corrected in Vault. Credentials are written, never read back over the API.

**Availability.** The server logs in to Vault in the background; startup waits
up to 5 seconds for Vault to answer, then serves either way. Until it answers,
merchant configuration is unavailable: reads and edits are refused (PSP, card and
webhook routes answer `503 service_unavailable`) and Solana Transit signing fails.
`/health/ready` stays ready; `openrails_dependency_up{dependency="vault_login"}`
and `{dependency="configuration"}` are 0, and the log names
`subject=vault.merchant_configuration`. Login retries with capped backoff, and
configuration serves once Vault answers, without a restart. A malformed `vault`
section (its login settings, an unreadable `vault.ca_cert`) is not retried: it is
refused as `subject=vault.login` and Vault stays unused until it is fixed.

Once loaded, an outage is ridden out from each replica's cache: purchase,
renewals and webhooks keep working for every merchant already loaded; a merchant
first used during the outage fails until Vault returns. Configuration reads answer from the cache; an edit, which reads and writes Vault, answers `503 service_unavailable` with `Retry-After` within 10 seconds.

**Authenticating.** OpenRails authenticates once, as itself; merchant isolation
is the path. A supervisor logs in, renews and re-authenticates when renewal is
no longer possible; the token lives in memory only. In a cluster prefer
`kubernetes`: the pod's ServiceAccount is the credential.

```yaml
vault:
  address: https://vault.internal:8200
  kv_mount: kv
  auth_method: kubernetes
  k8s_role: openrails
```

**Minimal policies.**

```hcl
# merchant configuration (kv_mount: kv)
path "kv/data/openrails/*"     { capabilities = ["create", "read", "update", "delete"] }
path "kv/metadata/openrails/*" { capabilities = ["read", "delete", "list"] }
# Transit signing, scoped to the crankers' keys
path "transit/sign/openrails-solana-cranker" { capabilities = ["update"] }
path "transit/keys/openrails-solana-cranker" { capabilities = ["read"] }
```

A read-only token serves an existing configuration and refuses edits. A
deployment using only platform credentials needs read access to that one
document.

**Solana Transit keys.** The operator creates the key; OpenRails never creates
or exports it, signs at `transit/sign/<key>` and reads the cranker's address
from `transit/keys/<key>`. A cranker is pinned to the public key it first had,
so rotate by creating a new key and listing it first, never with
`transit/keys/<key>/rotate`.

```sh
vault write -f transit/keys/openrails-solana-cranker type=ed25519 exportable=false
```

**Purge.** `openrails merchant purge` queues the `openrails.merchant_secret_cleanup`
job, which deletes every document under the merchant's id and retries until the
subtree is empty; a changed Vault address or mount is refused until restored.
With an event store attached it also queues `openrails.merchant_usage_purge`,
which deletes the merchant's usage there and retries until the store takes it.

## Auth and trust

The server runs its own AuthKit. It decides who every request is: the server's own accounts and API keys, and the access tokens trusted issuers mint for the server's resource. OpenRails then binds the credential to one merchant and checks the route's permission; nothing in a request selects the merchant, and a valid credential bound to none is `403 merchant_unresolved` ([credentials](client.md#credentials)).

Who signs in, and how, in each mode, with the flows step by step: [authentication](authentication.md).

### The server's AuthKit

OpenRails builds AuthKit's configuration (`controlplane.AuthKit`) from settings it already has; `auth.keys.path` is the one a deployment sets:

| AuthKit | From |
|---|---|
| issuer, resource identifier (RFC 8707) and its public URL | `public_url`: https, or http on a loopback host |
| tables and jobs | `<database.schema>_auth`, and the engine's River schema `<database.schema>_river` |
| client IP | `trusted_proxies` and Cloudflare's published ranges |
| JSON API | `/auth/v1` beneath the issuer's origin, or `/v1` beneath an issuer with a path |
| emailed and logged links | the console's `/admin/invite`, `/admin/reset`, `/admin/verify`, `/admin/passwordless` and `/admin/setup` |
| keys on a private network | allowed for a loopback issuer and for the applications the operator declares (the merchant manifest's `remote_application`, the bootstrap manifest); an application registered at run time names only https key URLs on public hosts |

The server's own accounts are staff. The first is the owner the setup link creates ([first run](#first-run)); the rest join by invitation (registration `invite_only`). They need a second factor (a passkey or an authenticator app, whose secrets `totp.key` encrypts) and stay signed in for 30 days; passwords follow AuthKit's policy (8 to 128 characters, common ones refused). Every sign-in binds its session to the browser's DPoP key (RFC 9449): its access tokens go with a proof of that key and are refused as bearer tokens. Readiness fails while staff cannot enroll a second factor: with no `totp.key` the log names the file to mount. The server fixes the merchant roles, the API-key prefix, the scopes `openrails:merchant` and `openrails:self` and the console's client `openrails-console`; a token's `aud` is its issuer, and lifetimes and rate limits are AuthKit's.

A hosted product built on `server` sets its own account policy (open registration with `MerchantCreation`, agreements, usernames, group OAuth clients, SMS countries, AuthKit's opt-in route groups) in code, with `server.Config.AuthKit`: it adjusts the derived configuration before the fixed parts apply.

It manages a merchant's PSPs and its network wallet's cards and receipts with `server.Server` methods: `ListPSPs`, `CreatePSP` and `UpdatePSP`, and `WalletPaymentMethods`, `RemoveWalletPaymentMethod` and `WalletPaymentReceipt`. Each runs its route's checks and service in process for the merchant it names; the caller authorizes and audits it.

### The account directory

The server's AuthKit is single-tenant: `openrails migrate up`, or the first boot, creates its one operator account directory on a fresh database and adopts the one an existing database holds; a database with several refuses to start. Nothing names it in configuration.

### Trusted issuers

The server accepts RFC 9068 access tokens (`typ: at+jwt`) minted for its resource, `public_url`, by its trusted issuers: AuthKit remote applications in a merchant's group, from the manifest's `remote_application` (holding the merchant's owner role) or registered at run time, and root's, from the bootstrap manifest. One issuer acts for one merchant. A token's permissions count within its application's role and its scopes:

| Scope | Grants |
|---|---|
| `openrails:merchant` | merchant permissions, within the application's role: your backend |
| `openrails:self` | none: a customer's own billing at `/v1/me`, which refuses any other token of a trusted issuer (`403 permission_required`) |

When your app runs AuthKit, it is the authorization server: it registers the server as a resource, a public client for the browser's token exchange and a confidential client for the backend's client credentials; the same exchange gives your staff their tokens for the [admin screens in your own site](#admin-screens-in-your-own-site). In the example's app:

```go guide:standalone-issuer
// OpenRails is a resource server this AuthKit mints tokens for.
AuthorizationServer: authkit.AuthorizationServerConfig{
	Resources: []authkit.ResourceServerConfig{{
		ID: s.OpenRailsURL, // the tokens' aud
		// A customer's own billing; the merchant API.
		Scopes: []string{"openrails:self", "openrails:merchant"},
		// The most a token may carry.
		Permissions: backendPermissions,
	}},
	Clients: []authkit.OAuthClientConfig{{
		ID:         webClient, // public: the browser proves a DPoP key instead of a secret
		Origins:    []string{s.PublicURL},
		Resources:  []string{s.OpenRailsURL},
		GrantTypes: []authkit.OAuthGrantType{authkit.GrantTokenExchange},
	}, {
		ID:           backendClient, // confidential: this server
		SecretSHA256: hex.EncodeToString(secret[:]),
		Resources:    []string{s.OpenRailsURL},
		Permissions:  backendPermissions,
		GrantTypes:   []authkit.OAuthGrantType{authkit.GrantClientCredentials},
	}},
},
```

A token whose `sub` equals its `client_id` is a client acting for itself. An
application without an authorization server mints customer tokens at the
server's token endpoint with an RFC 7523 assertion signed by its registered key
([customer tokens](client.md#credentials)). Verification, role mapping and DPoP
are AuthKit's. OpenRails cannot see an issuer's bans or revocations, so the
token's lifetime bounds the exposure: constrain each client's permissions at the
issuer. A customer is its issuer's subject: `billing.customers` records the
issuer, and another issuer's credential with the same `sub` is
`403 customer_issuer_mismatch`.

### API keys and roles

A merchant's scope is its AuthKit group, whose id is the merchant's
(`Server.MerchantScope`). Team members and API keys hold a declared role
(`server.MerchantRoles`: `owner` and the presets of `billing.TeamRoles`) or,
for a restricted API key, a custom one holding any `merchant:` permissions,
made over AuthKit's API; managing and reading custom roles use AuthKit's
built-in custom-role permissions on the merchant group, and
an editor grants only what they hold. Checks read roles live: deleting a role
revokes the keys and invitations carrying it. A key's secret is shown once; its
prefix `openrails_st_<key_id>` identifies it. Grant a backend only what it needs:

| Purpose | Permissions |
|---|---|
| read or change the catalog | `merchant:catalog:read`, `merchant:catalog:manage` |
| read or change configuration and archives | `merchant:config:read`, `merchant:config:manage` |
| admit and report usage, allowances and running charges (a gate needs both) | `merchant:usage:read`, `merchant:usage:manage` |
| check entitlements | `merchant:entitlements:read` |
| create checkout sessions | `merchant:checkout-sessions:manage` |
| issue invoices | `merchant:invoices:manage` |
| read the event log | `merchant:events:read` |
| read or act on customers | `merchant:customer:read`, `merchant:customer:manage` |

Root operators hold the `root:` names, plus `billing.RootMerchantsRead`,
`billing.RootMerchantsCreate`, `billing.RootMerchantsDelete`,
`billing.RootMerchantsRestore` and `billing.RootWorkerHealthRead` for the
server's merchant directory and worker health. A person's token is
refused on programmatic routes (`403 application_required`).

### The console

`/admin` is the staff console. Staff sign in with the server's own accounts, AuthKit's sign-in form, and with nothing else. A merchant's own staff can instead use the admin screens in its own site, signed in there ([below](#admin-screens-in-your-own-site)).

The console exchanges the session's token for one bound to the chosen merchant (RFC 8693 through the server's `openrails-console` client), refused where the person holds no role there and no root role. The session keeps the access token in memory and a rotating HttpOnly refresh cookie (`__Host-authkit_rt` on HTTPS) that ends 30 days after sign-in; a revoked session answers `401 credential_revoked` at once.

A root operator holding `billing.RootMerchantsCreate` (the owner and the `merchant-directory-admin` role) creates a merchant with `openrails merchants create` (or during first-run setup at `/admin/setup/merchant`) and owns its team. A merchant's overview asks to connect a payment provider while none of its PSPs is armed (`armed` in `GET /v1/psps`), and to turn on provider writes while it is read-only, as every new merchant is ([merchant controls](#merchant-controls)). Settings, PSPs shows the merchant's controls; root or the merchant's owner changes them there, with a reason.

Operators invite operators on **Server → Server operators** (`/admin/server/operators`): root's people, apart from every merchant's team, an invitation by email with a root role. The invitee opens its link at `/admin/invite` and registers, or accepts it into the account they hold. With `email_smtp` the link is emailed, and registering the invited address with it proves the address. Without it nothing is sent and the page shows the link: it is the credential, so hand it over privately (whoever uses it first gets the role); the invitee registers at once and the address stays unverified. The console shows `/admin/setup`, `/admin/invite` and Server operators only where the server's AuthKit serves its people and groups (`GET /auth/v1/capabilities` `route_groups` names `groups`).

The flow is in [authentication](authentication.md#standalone-the-servers-own-accounts). `admin_console.disabled` omits the console.

### Admin screens in your own site

A merchant's staff can work in your own admin pages, signed in to your app, with no second sign-in and no redirect. Your page renders `@openrails/billing-ui/admin`'s `BillingAdmin` ([`@openrails/billing-ui`](../web/billing-ui/README.md#staff-administration)) and it calls the server's staff routes under `/v1/*` cross-origin, which answer any origin without credentials ([CORS](#tls-proxies-cors-and-webhooks)).

1. Declare your app the merchant's trusted issuer: `remote_application` in the merchant manifest, or one registered at run time. Its role there, the merchant's owner, is the most its tokens may do.
2. Your app gives the signed-in staff member an access token for the server: an RFC 9068 access token (`typ: at+jwt`) from your issuer, its `aud` the server's `public_url`, its `scope` including `openrails:merchant`, and the person's `merchant:` permissions in `permissions` (or `roles` the application's role map names). With AuthKit, register the server as a resource with `openrails:merchant` and your browser client exchanges the person's session for it (RFC 8693, resource indicator RFC 8707), as for customer tokens.
3. Pass `BillingAdmin` the server's API base (`<public_url>/v1`) as `baseUrl`, the merchant as `merchant`, and an `auth` whose `authFetch` sends that token.

There is no exchange at the server: the token is bound to its issuer's merchant already. Each permission counts within the application's role; a `root:` permission never counts, another merchant's records are not found, and a request naming another merchant in `OpenRails-Expected-Merchant` is `412 merchant_mismatch`. The flow is in [authentication](authentication.md#standalone-in-your-own-site).

### Customer contacts

SCIM is AuthKit's: the server mounts AuthKit's directory at `/directory/scim/v2`, and OpenRails reads it live. A customer of the server's own accounts is read from them once it has signed in at the merchant itself, with a token the server issued to that account; until then (a customer the merchant made by API, import or archive, or one its backend asserts) it has only what the merchant's applications pushed or asserted for it. A trusted issuer's customer is read from the merchant's directory in the server's AuthKit, which the issuer pushes to over SCIM at `/directory/scim/v2` with a directory key (an API key of the merchant's group bound to its application, `provisions_for` on `POST /auth/v1/groups/{merchant_id}/api-keys`) or its own client-credentials token, and from the verified contact claims of its tokens (an AuthKit issuer adds `email` to a token asked for with the `email` scope). Each customer is read from its own issuer's directory, newest write winning. A customer your backend names in an assertion (`Customers.CreateToken`) is the merchant's own, and its contact is what that application pushed or asserted for it. OpenRails emails a customer only at an address the issuer proved.

## The payment page

A hosted pay link at `/pay/<id>#<secret>` pays one checkout session or issued invoice. Set `checkout_origin` (the engine's `Config.CheckoutOrigin`) and point that origin's DNS and TLS at the server. The payment page runs payment providers' scripts, so its origin must have no path and be distinct from `public_url`, the issuer and the frontend's origin. An installation that uses only its own payment form can leave the origin unset. A request for a hosted URL then receives `400 pay_url_unavailable`.

The page is built from `web/pay` and embedded in the release binary and image.
A host building its own binary on `server` extracts its release's
`openrails-pay-<version>.tar.gz` and passes `os.DirFS` of it as the engine's
`Deps.CheckoutAssets`; one that mounts the server's routes on its own
router sends the checkout origin's requests to `Server.CheckoutPage`. The
checkout origin also serves Stripe's Apple Pay domain-association file at
`/.well-known/apple-developer-merchantid-domain-association`, and declaring a
Stripe PSP registers the origin as a payment-method domain on its account.

## TLS, proxies, CORS and webhooks

TLS ends at your proxy or ingress. Every path goes to the server: the API, the
console at `/admin`, `/v1/webhooks/{rail}/{account_id}` for provider webhooks and
the checkout origin. Give one public origin to `public_url`, which is also the server's issuer and resource, and another to `checkout_origin`.

- **Client IP.** The client is the socket peer unless `trusted_proxies` lists the proxy's CIDRs; then `X-Forwarded-For` is walked right to left past trusted hops. Without it rate limits, abuse tracking, request logs, webhook source addresses and the customer address sent to NMI all see the proxy (a private address is never sent to NMI). `trusted_proxies` also decides which sender address a CCBill webhook is checked against: any peer it lists can name any address in `X-Forwarded-For`, CCBill's included. List only the proxy itself, never a pod or node network other workloads share. AuthKit takes the same proxies. Cloudflare's published ranges are built in and trusted like `trusted_proxies`, and their peers alone are believed for `CF-Connecting-IP` and `CF-IPCountry` (the checkout's country). A request Cloudflare relayed is its `CF-Connecting-IP`, for OpenRails and AuthKit alike, never an `X-Forwarded-For` hop: a sender relaying through Cloudflare (a Worker) writes that header, while Cloudflare overwrites `CF-Connecting-IP`, so this holds also where it does not front the origin.
- **Body size.** Requests are capped at 1 MiB (`413 request_body_too_large`),
  but a billing archive import (`POST /v1/billing-archive`) streams up
  to 1 GiB: raise the proxy's limit if you import over HTTP.
- **CORS** is fixed: the API, the staff routes included, answers any origin without credentials
  (`Access-Control-Allow-Origin: *`, `WWW-Authenticate` exposed, 12 h max-age);
  the console, webhooks and the server's AuthKit routes send no CORS headers.
  OpenRails sets no cookies on the API.
- **Webhooks.** Each PSP posts to `/v1/webhooks/{rail}/{account_id}`: the rail
  (`nmi`, `stripe`, `ccbill`, `basistheory`), never a PSP key, and the PSP's
  account id. The account resolves the merchant and its own secret verifies the
  request. NMI and Stripe sign; CCBill signs nothing and is accepted only from
  its published ranges, and, when its PSP declares a `webhook_token`, only at
  `/v1/webhooks/ccbill/{account_id}/{token}` ([CCBill](merchant-configuration.md#ccbill)).
  Request logs show that path's token as `{token}`. Your proxy, ingress and CDN access logs record the full path: mask the token segment there too, since only OpenRails' own request log masks it. Without a token, or with `require_webhook_token: false`, the source-address check is all that stands, and anything that can set `X-Forwarded-For` through a proxy you list in `trusted_proxies` that passes it on unchanged can forge it (behind Cloudflare the address is the `CF-Connecting-IP` Cloudflare writes, which a sender cannot choose): keep the transition short. Stripe endpoints are registered automatically once
  `public_url` is public https and provider writes are allowed.
  Per-rail setup: [PSPs](client.md#merchant-configuration-and-psps).

One API host serves every merchant. `billing.ReservedMerchantSlugs` lists names a
hosted product should not let merchants claim.

### Network egress

Besides the hosts you configure (database, Redis, Vault, SMTP, trusted issuers' JWKS):

| Destination | For |
|---|---|
| `latest.currency-api.pages.dev`, then `cdn.jsdelivr.net` | FX rates, every 2 hours from an instance's first cross-currency quote; a failure fails only that quote |
| `hermes.pyth.network` | Solana token prices |
| `api.stripe.com`; `secure.nmi.com`, `secure.networkmerchants.com`, `sandbox.nmi.com`; `api.ccbill.com`, `sandbox-api.ccbill.com`, `datalink.ccbill.com` | PSPs |
| `api.basistheory.com`, `cdn.basistheory.com` | Basis Theory custodians |
| `api.mainnet-beta.solana.com`, `api.devnet.solana.com`, a PSP's `rpc_url` | Solana RPC |
| `challenges.cloudflare.com`, `www.google.com`, `hcaptcha.com` | captcha, when set |
| `1.1.1.1` (`https://1.1.1.1/cdn-cgi/trace`) | outbound IPv4 auto-detection, only when `outbound_ips` is unset; cached in memory, fail-open |

Providers such as CCBill DataLink accept outbound API requests only from explicitly allowlisted source IPv4 addresses or ranges. When `outbound_ips` is unset, authenticated `GET /v1/configuration` requests lazily query `https://1.1.1.1/cdn-cgi/trace` (cached in memory, fail-open) to infer this server's current public IPv4 egress address (`outbound_ips_source: "detected"`), and the console displays it as detected in the CCBill setup dialog; when `outbound_ips` is set, no external lookup is made (`outbound_ips_source: "configured"`). Production deployments that support CCBill—including hosted multi-merchant deployments—should still route outbound traffic through long-term static IPv4 egress addresses (such as a cloud NAT gateway with static Elastic IPs or a dedicated static egress proxy) and pin them in `outbound_ips` (`OUTBOUND_IPS`, or live in Vault Deployment Settings) so node or pod restarts do not break merchant DataLink allowlists.

## Event store

Usage needs an event store on ClickHouse; money stays in PostgreSQL. Every usage event is a raw event there, the record (kept `clickhouse.events_kept_days` after ingestion, 7 by default and 3 at least: what was reported, its identity (source and id), its meter cells under their price versions and its limit windows); intake stores its events there before it commits, and a copy stored again counts once. The rollups are derived from raw events by the `openrails.usage_rollup` job, a minute of ingestion at a time: per pricing period, meter cell and price version (`usage_periods`, the running totals usage is billed from), limit windows, and history by UTC quarter hour, periods and history kept with no TTL and history grouped into the merchant's `accounting.timezone` days and priced as it is read. Reads normally add the raw events the job has not rolled up yet. PostgreSQL keeps what postings took of each running total (`usage_totals`): pending usage is the store's total less it, priced, and a posting takes that difference onto the period's usage invoice. Usage and running charges post an hour after the end of their pricing period, in the billing pass (`openrails.usage_posting`), and earlier into the period's invoice before a wallet grant's expiry, revocation or refund. ClickHouse is the only copy of usage not yet posted: while it is out of reach usage events, syncs, postings and the balances of customers with usage to post answer 503 and retry. Back it up nightly ([backup and restore](#backup-and-restore)).

Without an event store (`clickhouse.url` empty, or the default one unreachable at boot) the server runs subscriptions, purchases, checkout, entitlements, credit packs and balances, running charges, usage invoices, customer messages and revenue; the usage routes stay mounted and answer 409 `event_store_required`, catalog documents and edits declaring metered prices are refused, and so are the settings only usage reads (rated-spend allowances). Meters, allowances and strict admissions (`AdmitParams.Strict`) work on PostgreSQL alone. Metered prices already stored stay dormant: they are named in one log line at boot and in a `config.invalid` incident. Their configuration is preserved. A database that recorded an event store starts without ClickHouse too, but its usage not yet posted is only there: the balances of customers with usage or running charges to post answer 409 `event_store_required`, and their postings fail and stay queued until the store is back, then post once (OR-J24-S52). Replicas starting together take turns migrating ClickHouse under a PostgreSQL advisory lock.

The first boot with ClickHouse records the store's identity in PostgreSQL. A later boot against a ClickHouse with another identity, an empty or different one, is refused: restore the event store's backup instead. Where none exists, `openrails usage attach` records the configured ClickHouse as the store: the new store starts without the old one's history, limit counts and usage not yet posted, which is lost, and each period that posted usage raises `usage.store_behind_postings` until the new store's totals pass what posted. After startup, a ClickHouse outage pauses usage with 503 `service_unavailable`: events and syncs store nothing (gates spend their offline share and send the events again), and the balances of customers with usage to post and their postings wait and retry; every other balance reads and moves as before. A health probe retries with capped backoff and checks the store's identity before usage resumes, and the next sync stores what the gate kept, each event once. A gate's resend of events its stream could first have sent longer ago than raw retention less a day is refused `usage_expired`, with a `usage.batch_expired` incident: an earlier copy may have been stored and dropped since.

The store fits any ClickHouse merge pool. Below 25 merge tasks (`background_pool_size` × `background_merges_mutations_concurrency_ratio`), ClickHouse refuses to create a MergeTree table until `<merge_tree>`'s `number_of_free_entries_in_pool_to_lower_max_size_of_merge`, `number_of_free_entries_in_pool_to_execute_mutation` and `number_of_free_entries_in_pool_to_execute_optimize_entire_partition` are at most the pool: 2, 5 and 6 for 4 × 2, for example.

### Recovering a usage rollup window

An unverified aged ingest window holds exact usage reads and postings. The rollup job raises `usage.rollup_gap` with the table and the UTC start of the first blocked minute. Each rollup table keeps the running total in `ingest_window = 0` and the contribution already added for a minute under that minute's ingest-window number. If raw usage is still retained and a restored contribution exactly matches it, the next regular rollup can advance without changing the total.

For a window that still differs, or whose raw retention elapsed, stop intake and workers across the replica set before restoring data. From a consistent backup or other verified records, restore the complete `usage_events` for the minute at their original ingestion times and verify the `usage_events_by_id` lookup for earlier copies. Use `SYSTEM STOP TTL MERGES` on the restored raw and lookup tables if their restored data is already past retention. For a previously rolled minute, restore the exact contribution already included in the running total, including all merchants for that minute, to the named table under the original ingest-window number. Replace any surviving rows for that window so each contribution appears once. For an unrolled minute the prior contribution is empty.

Run `openrails usage recheck-restored-window TABLE WINDOW_START` with the table and RFC 3339 start from the incident. The command applies the difference between the restored raw usage and the contribution already counted, and advances that table's checkpoint in the same insert. It processes one minute at a time in checkpoint order and can be retried. Use `SYSTEM START TTL MERGES` to resume any TTL merges you paused, and restart intake and workers after the repair. If the original contribution or complete raw usage cannot be verified, restore a consistent event-store backup with its checkpoints.

## Scaling and Redis

Any number of instances can serve one book: `openrails run-server` replicas,
plus `run-worker` processes if you want workers apart, and embedded engines in other hosts on the same database. Every one is a replica of one service, coordinated only through the database ([one replica set](embedded.md#one-replica-set-per-billing-database)). There is no instance count, primary or sticky session.

- **Shared through PostgreSQL:** every record, OpenRails' River queue (`<schema>_river`) and its leader
  election and unique jobs, idempotency claims, webhook deduplication and charge admission.
- **PostgreSQL outages:** the standalone server waits at startup and retries its connections with backoff. After startup, `/health/ready` returns 503 while PostgreSQL is unreachable, and `/health/live` still reports that the process is running. Failed TCP dials and startup refusals during PostgreSQL recovery share reconnect backoff. River logs a warning across queues at most every 30 seconds.
- **Shared through Redis:** the abuse state above. A declared Redis that stops
  answering costs sharing, not service: each instance falls back to memory,
  logs, counts `openrails_abuse_state_fallbacks_total` and reports Redis
  degraded; what it counted meanwhile still counts when Redis returns. Report caching also uses process memory during an outage. AuthKit's shared proof replay checks require Redis when configured. Use a
  trusted Redis 6.2+ with synchronized clocks across failover nodes.
- **Identical everywhere:** schemas, merchant configuration (the same manifest, or Vault mount; an embedded host beside it declares each merchant's entry, without the manifest-only `remote_application`, as a document it parses with `ParseMerchantDocument`),
  `rate_limits`, `captcha`, `trusted_proxies`
  (a route some instances lack is a 404 on them), the signing key and `totp.key`
  (generated development keys are one instance only), the captcha
  secret, the Redis and the ClickHouse. Each replica reports its version, Redis, ClickHouse and merchant configuration in `replicas`; while live replicas disagree on Redis, ClickHouse or a merchant's configuration for 5 minutes, the provider writes that depend on it wait (readonly posture) and a `replicas.disagree` incident names it, until they agree. Differing versions raise the incident and hold nothing: a replica takes only the job kinds it knows. So do two or more replicas with no Redis, `run-worker` processes included: each keeps its own rate limits, card-testing counts, captcha challenges, lockouts and request pacing, so give them one `redis.url`.
- **Background work:** every instance with workers takes River jobs, each job on
  one instance. River's leader alone schedules periodic work; a crashed leader
  is replaced within about 20 seconds. Each instance works up to 20 billing
  jobs at once, plus the `psp_import` and `provider_refresh` queues. Outside
  River every instance runs the Solana Pay poller (leased claims) and checks its
  PSP credentials at start, on change and before a write once its verdict is an
  hour old.
- **Caches:** catalog, merchants, merchant controls and access are
  read per request. Merchant configuration is cached per instance (see
  [Vault](#vault)). An FX rate published more than 48 hours ago is never quoted.
- **Connections:** The standalone engine's pool caps at 30 connections, the claim renewal pool caps at 4, and the readiness pool caps at 1. The server creates a separate 30-connection pool for the control plane and supplies it to AuthKit. AuthKit opens its own 30-connection query pool, a 7-connection pool for short-lived flow state and a 5-connection River pool on replicas running workers. Budget up to 107 pooled connections per replica running workers with the defaults. Add one direct connection per active listener per replica for OpenRails River, AuthKit River, unverified subscriptions, Solana Pay and payment protection, plus AuthKit provisioning when used and the two configuration listeners when using Vault. Size PostgreSQL's `max_connections` for the peak replica count, including rollout overlap, with headroom for session locks, migrations, administration and other clients. With fixed capacity, divide the available slots after those reserves by the per-replica budget and round down. Behind PgBouncer in transaction mode set `database.session_url`. Count PgBouncer's backend pool limits for the engine, claim renewal and readiness pools, and budget the control-plane and AuthKit pools, listeners, session locks and migrations as direct sessions. Without `database.session_url`, use a pooler in session mode.

A webhook takes effect once per provider event: a concurrent copy waits up to
10 seconds, then answers 500 so the provider retries. An idempotent request runs
once per key; a retry elsewhere replays or answers 409.

### One billing database

All instances serving a book share one PostgreSQL database with one writable
primary. Independently writable copies using the same PSP accounts are
unsupported: each would take its own locks and collect the same renewal. Keep
instances NTP-synchronized. These fences stop a copy from billing:

- **Book identity.** `billing.book_identity` records the cluster, database and schema the book was armed in. Anywhere else (a dump restored elsewhere, a re-initialized cluster) every provider write is readonly and `openrails book status` says so; `openrails book arm --by NAME` arms it once every other copy is stopped. A promoted physical replica or a physical clone keeps the identity: strip or rotate live PSP credentials before running any clone, and never arm a scratch or restore-drill instance with live PSP credentials.
- **Stripe endpoints.** Each managed Stripe webhook endpoint carries `openrails_database`, the digest of the database that manages it. An armed copy, or another deployment, finding another database's on its PSP's account raises a critical `config.foreign_database` incident and changes none of the account's endpoints until only one database uses it (clear the other's `openrails_database` at Stripe, or delete its endpoint).
- **Merchant controls.** The merchant's `billing.merchants` row holds its writes ([merchant controls](#merchant-controls)). A billing export leaves its source readonly and an import lands readonly and disarmed until `openrails merchant writes full --merchant NAME --by NAME --reason TEXT`.

Move a merchant only by a billing archive ([backup and restore](#backup-and-restore)),
and never restart a stale source as a rollback.

## Upgrades and migrations

**The supported upgrade floor is v0.296.3.** Databases created by v0.296.0–v0.296.2 cannot be upgraded in place. Recreate them on the new release and re-import their data.

`run-server` and `run-worker` migrate OpenRails', AuthKit's and River's schemas under an advisory lock before serving. One instance migrates, the rest wait, and a failed migration fails the start. `openrails migrate up` runs the same step on its own as a deploy step. With ClickHouse configured it also creates or upgrades the event store's database.

`openrails migrate status [--json]` reads only the OpenRails PostgreSQL migration ledger. It compares that ledger with the binary's chain and exits non-zero on a mismatch. AuthKit, River and ClickHouse have separate ledgers that startup checks.

With `database.skip_migrations` the start applies nothing: it checks every ledger and is refused with `openrails: database migrations are required` (`authkit: …` for AuthKit's schema) until `openrails migrate up` has run for the binary, which migrates whatever the key says.

Startup refuses a database whose applied migration differs from the binary's file. Supported releases grow their schemas with numbered migrations applied in place. For a breaking migration (a PostgreSQL file ending in `_contract.up.sql`), stop all old API and worker instances before migrating. Run `openrails migrate up` with the new binary, then start the new API and workers. Rolling upgrades are for additive releases. Migrations are never reversed.

**Consolidated CCBill PSPs (0.296).** CCBill PSPs are now one per `client_accnum` with a list of `subaccounts`, a `default_subaccount`, per-subaccount salts (`secrets.salt.<subaccount>`), and an account-level DataLink user; the server refuses a Vault PSP document or merchant manifest that still sets `client_subacc` or `datalink_account_level`. Update legacy CCBill Vault PSP documents (`client_subacc`, `datalink_account_level`, and `secrets.salt`) and merge same-account subaccount documents in Vault or the merchant manifest.

**Merchant documents with written amounts (0.290).** From 0.290 a merchant document writes each amount with its currency (`credit_limit: 20 USD`, [merchant configuration](merchant-configuration.md#usage-terms-and-limits)), and the server refuses a Vault document or configuration file an earlier build stored with native amounts (`"5000000"` beside its `currency`): the merchant keeps serving its previous revision, and a replica that never loaded one serves no settings. Update such documents to written amounts with their currencies.

**Usage terms and trust (0.291).** A merchant document naming `billing_policy`, `arrears_grace_days` or `trust_tiers` is refused. Before deploying 0.291, move a billing policy's terms into each currency's `usage_billing.currencies` entry (`outstanding_cap_amount` is its `credit_limit`, `collection_threshold_amount` its `collection_threshold`, `delinquency_amount_floor` its `delinquency_floor`, and `arrears_grace_days` or the policy's grace its `delinquency_grace_days`). A level has no replacement in the document: a trust system outside OpenRails sets a customer's own terms ([merchant configuration](merchant-configuration.md#usage-terms-and-limits)). The migration refuses a database whose catalog still names a trust tier in an allowance level or `tier_entitlements`: apply the catalog without them first.

**Trust tiers (0.291).** OpenRails has no trust tiers: a merchant document naming `trust_tiers` or a billing policy level's `tier`, and a catalog naming `tier_entitlements` or an allowance level's `tier`, are refused. A trust system outside OpenRails sets a customer's own terms, reading `Customer.PaymentSummaries`. The migration (`0004_remove_trust_tiers_contract`) refuses a database whose catalog still names a tier in an allowance level or grants keys to one: apply the catalog without them on the earlier build first.

**Usage in micro-units (0.290): rebuild before upgrading.** From 0.290 every usage quantity is counted in micro-units, millionths of its meter's unit ([sending usage events](usage-events.md#values)). PostgreSQL's `billing` schema and the event store's usage tables an earlier build wrote hold whole units, which 0.290 reads a million times too small, and the migration does not refuse them: their only schema change is in comments. Rebuild both together before you start 0.290: drop and migrate the `billing` schema fresh and import its data again, and drop the ClickHouse database (`usage_events`, `usage_periods`, `usage_history`, `limit_usage`) so the start migrates it and records its identity. The rebuilt `limit_usage` carries its index by window end, which the allowance fold job reads, and keeps each meter's charged usage, which billing judges allowances with `overage: charge` over.

From v1.0.0 the Go API, the HTTP API and the schema change only by addition
([compatibility](../compatibility/README.md)).

## Health and monitoring

| Signal | Meaning |
|---|---|
| `GET /` | a summary, always 200: `service`, `version`, `status` (`ready` or `not_ready`, as `/health/ready` would answer) and `links` to `/v1`, `/v1/config`, the console (`/admin/`, null when disabled) and the health routes. Public, and says no more than `/health/ready` |
| `GET /health/live` | the process serves HTTP; only after PostgreSQL answers and migrations finish, so allow a long startup probe |
| `GET /health/ready` | PostgreSQL, the merchants service, OpenRails' River where the process runs the workers (not under `--no-workers`; 503 until they and AuthKit's have started), and a second factor staff can enroll (`totp.key`). Redis, Vault, ClickHouse, PSP posture and refused configuration are degraded, never failing. Public and detail-free: a failure is logged and answers 503 |
| `GET /metrics` on `metrics_port` | the operator's Prometheus telemetry, on its own listener so it is never public (unset serves none; the chart enables it on 9090 with its own ClusterIP Service): `openrails_dependency_up{dependency,class}`, `openrails_abuse_state_fallbacks_total` and, per job kind, `openrails_job_overrunning`, `openrails_job_retryable`, `openrails_job_discarded` and `openrails_job_last_completed_timestamp_seconds`; and the engine's meter (`Deps.Meter`, which the server sets unless yours does): `openrails_signals_total{signal}` and `openrails_incidents_open{type,severity}`, naming no merchant. Not the merchant dashboard's business metrics (`POST /v1/metrics/query`, `GET /v1/dashboard`, etc.) on `port`. `Server.MetricsHandler` mounts it in your own binary |
| probes | `openrails_psp_posture`, `openrails_configuration` (what is not served and why), `openrails_solana_crankers` and `openrails_job_progress` |
| `openrails workers [--json]` | each job kind as River holds it: overrunning, retrying and discarded jobs, last completion and the newest error |
| logs | to stderr at `logger.level`: JSON, or text on a terminal. Secrets, card data and SQL arguments are never logged |

`openrails_job_progress` fails with no River leader, an overrunning job, or a billing pass that has not finished within a day or left critical work (usage postings, renewals and retries, credit expiry, invoice expiry, usage billing) due since before the start of yesterday (UTC). Every replica reads the same queue, so every replica answers the same. `openrails_replicas` fails while the replicas disagree on what they must share ([scaling](#scaling-and-redis)).

The image runs `openrails healthcheck` to request `/health/ready` on the configured listener. Like `run-server`, it resolves the port from environment `PORT`, a mounted `PORT` secret, YAML `port`, or the default of 3053, in that order. Set `OPENRAILS_CONFIG` to use a custom file path for both commands, or pass the same `--config` path in a custom Docker health check. The Kubernetes chart supplies its own probes.

On SIGTERM the server fails readiness and the billing fleet stops claiming jobs. The HTTP listener stays open for 5 seconds while load balancers remove the replica, then stops accepting connections and lets admitted requests finish. AuthKit stops its own fleet during cleanup. The same 45-second cap covers the readiness delay, HTTP drain, and cleanup. Long archive transfers are also subject to the cap. Set the container grace period above 45 seconds. `run-server --no-workers` serves and is ready without workers. `run-worker` has no listener and starts draining billing workers immediately. Disable the image's HTTP health check for a `run-worker` container (`docker run --no-healthcheck`, or Compose `healthcheck: {disable: true}`).

Healthy is a near-empty `openrails intents`, no open incidents and no overrunning
or discarded jobs. [River jobs](river-jobs.md) lists every job kind, what queues
it and how to inspect one; the [operations inventory](operations-inventory.md)
lists each provider call and local change behind them.

## Merchant controls

Each merchant has two operator write controls — `writes` (`readonly` | `limited` | `full`) and `destructive_armed` — plus its `catalog_source`, columns of its `billing.merchants` row. Every new merchant (created by the manifest, `openrails merchants create`, the console or a host's declaration) is `readonly` and its destructive actions disarmed: OpenRails sends nothing to its providers, armed credentials or not, until an operator turns writes on. One merchant's controls never hold another's.

Change them with the CLI, the console (Settings, PSPs: root or the merchant's owner, with a warning before `full`) or `PATCH /v1/controls` (`merchant:config:manage`, a person signed in or the in-process host, never an API key: `403 person_required`), which the Go client's `Merchant().UpdateControls` calls; `GET /v1/controls` (`Merchant().GetControls`) reads them. Every command names one merchant (`--merchant NAME`) or every merchant in the directory (`--all-merchants`), and requires `--by NAME` and `--reason TEXT`; each change is a `controls` entry of the merchant's configuration history (`GET /v1/changes`), and a control already at its value records nothing.

| Command | Control |
|---|---|
| `openrails merchant controls [--merchant NAME]` | show every merchant's controls, or one's, with the last change |
| `openrails merchant writes full\|limited\|readonly` | how much OpenRails writes to the merchant's providers |
| `openrails merchant destructive arm\|disarm` | whether automated destructive actions run |
| `openrails merchant catalog file\|dashboard` | the catalog's one writer: a file `openrails catalog apply` applies (every merchant starts there), or the dashboard; switching keeps the catalog as it is |

(`openrails merchant rebills` was retired: use `openrails merchant writes limited` to hold automated renewals, retries, and scheduled collections while letting customers check out, pay, and cancel, or `openrails merchant writes full` to run them.)

**Writes.** In a copy of the billing book every merchant is readonly whatever its writes say ([one billing database](#one-billing-database)). A billing export leaves its source readonly and an import lands readonly and disarmed.

| Operation | `full` | `limited` | `readonly` |
|---|---|---|---|
| customer purchase, card save, tier change, resume, refund | yes | yes | refused |
| customer or staff cancel, and its provider delete | yes | yes | NMI and Stripe: refused (`503`), never canceled locally while the provider keeps charging; CCBill: its cancel intent parks |
| dunning charges (external PSP writes) | yes | intents park | intents park |
| verified local endings and access revocations | yes | yes | yes |
| usage-invoice collection, Solana pulls | yes | no | no |
| `catalog apply` publishing a recurring Solana plan | yes | binds an existing plan, else refuses the price | as `limited` |
| `catalog apply` local changes, provider reads, webhooks | yes | yes | yes |
| customer emails | sent | sent | one-time receipts are not queued; ongoing notices wait held in User Intelligence's outbox and are never sent automatically once writes rise ([held customer mail](#held-customer-mail)) |

`limited` stops what the system initiates against external PSPs — engine renewals, dunning retries, NMI recurring recovery, scheduled usage collection, Solana renewal pulls, and provider cancels — while letting customers check out, pay, and cancel. `readonly` stops the wire, enforced in each rail's transport and custodian client: no NMI, Stripe, Basis Theory or HyperSwitch write is sent, no Solana cranker signs and no CCBill FlexForm link is made. Verified local state convergence — ending a subscription and revoking local access once OpenRails has verified from the PSP that the subscription should end (such as absent from an exhaustive roster, unpaid past cutoff, or local dunning expiry) — executes immediately under any `writes` posture, protected by the roster plausibility breaker and stale-record checks; when an ending also requires stopping a live provider schedule, only the external provider cancel/delete is staged in `billing.actions` and held by `writes` / `destructive_armed`. A parked intent is not retried: raising the writes (`openrails merchant writes`, or `openrails book arm` for a copy) wakes it in the same commit, and otherwise the gate looks again a day later. The log says once per merchant how many wait. Verified receipt recovery and incident notices run under every setting. Every subscription has one collector, fixed when it is created or imported: `engine` (OpenRails charges a saved card or pulls on chain, and retries declines), `nmi_schedule` (NMI charges, OpenRails retries) or `provider` (Stripe or CCBill charge and retry). Configuration never moves a subscription to another collector.

Each PSP's environment decides whether money is real, and the provider must agree before it arms; no setting redirects a provider, and a non-live PSP relaxes no other protection.

**Importing a merchant with production credentials.** Hold it before its subscriptions arrive: imported `past_due` subscriptions are due at once.

1. Provision the merchant: it starts readonly. Set its writes `limited` if the site should accept customer checkouts and cancellations while automated renewals and system writes park.
2. Let provider reads catch up. Dunning materializes in-window charges as parked `manual_rebill` intents; verified local endings and access revocations converge locally while any external provider cancel/delete waits in `billing.actions`.
3. `openrails merchant pending-actions --merchant <name>` lists every concrete staged action the controls hold ([pending actions](#pending-actions)). Approve or discard individually before opening controls.
4. Review `GET /v1/incidents`.
5. `openrails merchant writes full`. Missed whole periods are never back-billed.

**Destructive actions.** Disarmed (the default for every new merchant), external irreversible provider writes — provider schedule deletes and cancels (NMI, CCBill), refunds on every rail, card/vault deletes, and legacy residual stub soft-deletes — wait until armed, while verified local state convergence (ending subscriptions and revoking local access from verified PSP reads, webhooks, or dunning expiry) runs immediately, protected by the roster plausibility breaker and stale-record checks. The first completed pull stamps `first_pull_completed_at`. A rollback of a destructive run disarms its merchant. Review the first pull, then arm:

```sh
openrails merchant controls --merchant shop
openrails merchant destructive arm --merchant shop --by you --reason "reviewed first-pull incidents"
# stop one merchant, or every merchant, now; what it holds runs when it is armed again
openrails merchant destructive disarm --all-merchants --by you --reason "incident: mass cancellation observed"
```

A cancel held by a stale record logs `convergence cancel held; the subscription keeps its access`. Every destructive external write reads the control first, so a change reaches every instance at its next check. A staff cancel of an NMI- or CCBill-owned membership cancels it at once; until the merchant is armed its provider stop waits (the provider keeps billing until then), under the merchant's `hold.controls` incident. A customer's own cancel can stop the provider schedule while the merchant's destructive actions are disarmed. It counts against the [destructive-action breaker](#destructive-action-breaker). Once the merchant or deployment trips its quota, new cancels are refused with `429 rate_limit_exceeded` and queued provider stops wait on the `hold.breaker` incident until the trip expires after a day or a person resolves it.

**Held work.** An action a hold stops waits on its holding incident, named in its `blocked_by` (`GET /v1/pending-actions` lists it): the merchant's control (`hold.controls`, subject `readonly`, `limited` for those OpenRails initiates and no person approved, or `disarmed`), its disagreeing replicas (`replicas.disagree`), a breaker trip (`hold.breaker`, the merchant's or the deployment's), its PSP's credentials (`hold.psp_credentials`) or silence for an hour (`hold.psp_unavailable`), its PSP's staleness (`psp.stale`, which holds only what acts on OpenRails' stale view: the writes OpenRails initiates and the destructive ones, never a customer's purchase), or a Solana plan whose owner no listed cranker holds (`hold.solana_plan_owner`); a queued PSP read waits on its PSP's `hold.psp_credentials` the same way (`psp_reads.blocked_by`). It has no next attempt of its own and polls nothing. The incident closing, however it closes, releases everything waiting on it in throttled waves in the order it was queued: raising writes or arming (each also runs the merchant's due work now, so held renewals and endings do not wait for the hour), a person resetting a trip, adding a PSP's credentials, a PSP answering again or catching up. Work whose window ends while held expires instead, and every action re-checks live relevance right before firing (self-canceling as `superseded` if state moved). Every five minutes `openrails.hold_recheck` resolves the open holds that cleared by themselves (a trip past its `expires_at`, a control changed outside OpenRails) or that nothing waits on. An open hold's evidence counts the operations waiting by type and the reads waiting; its operators are told once. A provider fact OpenRails cannot place (a subscription on an unmapped price or an unlinked provider customer, an event or charge naming an object not yet recorded) is an orphan: an item of its cause's `orphan.unplaced` incident, placed again when the cause is released and cleared once placed ([incidents](architecture/incidents.md)).

### Pending actions

Before opening a merchant's controls, inspect, approve, or discard what is staged:

```sh
openrails merchant pending-actions --merchant shop [--format table|json] [--category CAT]
openrails merchant pending-actions --merchant shop --approve <ids> --by you --reason "..." [--destructive-confirmed]
openrails merchant pending-actions --merchant shop --discard <ids> --by you --reason "..."
```

Every external side-effecting billing operation — charges, renewals, dunning retries, usage invoice collections, external provider cancels/deletes (`provider_cancel`, `method_delete`), account-updater refreshes, and dispute actions — stages into `billing.actions` first and parks on `hold.controls` when `writes` or `destructive_armed` holds it; verified local subscription endings (period-end cancellations and dunning expiries) execute directly in atomic PostgreSQL transactions without entering `billing.actions` and without waiting on `writes = readonly` or `destructive_armed = false`. `GET /v1/pending-actions`, `openrails merchant pending-actions`, and the console's **Ops › Provider Outbox** page (`/ops/pending-actions`) read directly from `billing.actions` (money and PSP mutations only; customer email holds live in User Intelligence's outbox), showing each item's category, customer, subscription, amount, payment method, blockers (`writes_readonly`, `writes_limited`, `destructive_disarmed`), approval state, and totals per category and currency.

Operators act directly on individual items via `POST /v1/pending-actions/approve` and `POST /v1/pending-actions/discard` (with a required reason):

- **Approve** (`POST /v1/pending-actions/approve`): records approval on named waiting system actions. With `destructive_confirmed: true` it also releases a person's own action that waits only on `disarmed` (a staff refund or cancel, already admitted to the destructive-action breaker when asked) for that action alone, taking no second admission. Per-action approval **never** bypasses `writes = readonly` or `book_armed = false` (under `readonly` it records pre-approval only). Under `writes = limited`, it wakes only the approved actions immediately; passing `destructive_confirmed: true` records a single-action `destructive_actions` admission to clear `disarmed` for that action alone.
- **Discard** (`POST /v1/pending-actions/discard`): works under any write posture (including `readonly`) to permanently discard unsubmitted staged actions (including held charges before execution binds `payment_collections`), and suppresses re-staging on subsequent worker passes.

Reading pending actions needs `merchant:pending-actions:read`; approving and discarding need `merchant:pending-actions:manage` (or their `root:` twins); the merchant's owner holds them.

### Held customer mail

Customer emails queued through the server's built-in direct-email channel while a merchant is read-only (or while the billing book is disarmed) stay held in User Intelligence's outbox and are never sent automatically when writes are raised. Raising writes via `openrails merchant writes` or arming a copy via `openrails book arm` reports any held count and age span and offers the commands below; `GET /v1/controls` (`held_mail_count`) and the console's **Provider access** card report the same count.

```sh
openrails merchant held-mail list --merchant shop [--customer ID] [--category CAT] [--since RFC3339] [--before RFC3339] [--limit N] [--cursor CUR] [--format table|json]
openrails merchant held-mail release --merchant shop (--ids id1,id2 | --all [--customer ID] [--category CAT] [--since RFC3339] [--before RFC3339] [--limit N]) --by you --reason "..." [--format table|json]
openrails merchant held-mail discard --merchant shop (--ids id1,id2 | --all [--customer ID] [--category CAT] [--since RFC3339] [--before RFC3339] [--limit N]) --by you --reason "..." [--format table|json]
```

`openrails merchant held-mail` lists and discards under any posture, including `readonly`; `release` is refused while the merchant is `readonly` or the book is disarmed. `--ids` and `--all` are mutually exclusive, filter flags require `--all`, and both `release` and `discard` require `--by` and `--reason`. Every release or discard that affects rows writes a `held_mail` entry to `GET /v1/changes` carrying who acted, why, and non-PII counts and selectors (never email addresses or message bodies); discarding also stamps the operator and reason on each outbox row. Hosted products built on `server.Server` call `GetHeldMailSummary`, `ListHeldMail`, `ReleaseHeldMail`, and `DiscardHeldMail` directly.

## Destructive-action breaker

One breaker counts every destructive action, whoever asks, once: a customer's own subscription cancel or card removal; a staff, application, host or automation refund, cancellation, payment-method removal, access or credit revocation, write-off, or change that archives or removes a catalog object's billable, access or routing terms; and an irreversible provider write no admitted action owns (a subscription delete or cancel at NMI, CCBill or Stripe, a card or vault delete, a refund). A command is one action and spends one unit per item it affects: a catalog or configuration change one per object it changes, an approval one per cancel. The irreversible provider writes it causes spend nothing more, and are held while their scope is tripped. A price migration is no destructive command: its moves are cancelable until each renewal, and each provider push is gated as it runs. A batch counts each of its commands; replays and proven no-ops spend nothing; a billing import is no destructive action. Each is counted from its own record (`destructive_actions`, the subscription's status change, the provider operation), on the application's clock, so there is no separate ledger to drift.

The quotas are fixed, per rolling hour and per rolling day, each the larger of a floor and a share of the customers active in the last 30 days (a live paid subscription or a payment):

| Scope | Hour | Day |
|---|---|---|
| Merchant | 20, or 1 per 50 active (2 %) | 50, or 1 per 20 active (5 %) |
| Deployment | 100, or 1 per 100 active (1 %), and at least twice the largest merchant's | 250, or 1 per 40 active (2.5 %), and at least twice the largest merchant's |

Removing the vault a declined card left is counted apart, so a card-testing flood cannot spend the quotas above: per merchant 100 an hour or 1 per 25 active, 500 a day or 1 per 5; per deployment 500 or 1 per 50, 2,500 or 1 per 10.

Past a quota the action answers `429 rate_limit_exceeded` and its scope trips: a critical `hold.breaker` incident (the merchant's, or the deployment's, which only root reads), told to its operators; every new destructive action in the scope is refused, and queued irreversible provider writes wait on it. A deployment trip does so for every merchant. `Retry-After` and `retry_after_seconds` report the seconds remaining until the trip expires, rounded up. A trip holds until its `expires_at`, 24 hours from when it tripped, whatever its windows do meanwhile, then ends by itself; a person may reset it sooner, which restarts the windows:

- `POST /v1/incidents/{id}/resolve` with `{"reason": "…"}` resets it (`GET /v1/incidents?type=hold.breaker` lists the merchant's; `scope=deployment` the deployment's). A merchant trip takes `merchant:config:manage`; a deployment trip only `root:admin-rate-limits:unlock` (`billing.RootAdminRateLimitsUnlock`), which resets any. It takes a person acting for themselves other than the one whose action tripped it (for a released held operation, the person who released it): application keys, personal API keys and delegated identities are refused (`person_required`). A trip is never dismissed.
- `openrails holds list` prints every open hold, and `openrails holds resolve <merchant> <incident-id> --operator-issuer ISSUER --operator SUBJECT --reason TEXT` resets a trip or an erasure hold.

Hosts receive the trip's `incident.opened` and `incident.resolved` in the event log. Trips and the action audit belong to the deployment: keep them in full database backups; a merchant archive neither resets nor carries them. A contact erasure keeps a budget of its own (it waits rather than fails); past it the merchant's `hold.erasures` incident holds its erasures until a person resolves it the same way, also holding `merchant:customer:manage`.

## Abuse limits

Counters, captcha challenges, card-testing declines and admin lockouts live in
Redis when configured, otherwise in each process's memory; never in PostgreSQL.

| Bucket | Default per minute | Routes |
|---|---|---|
| `purchase` | 10 | `POST /v1/me/checkout-sessions`, checkout and invoice pay and confirm, and their Solana Pay writes |
| `subscribe` | 20 | the `/v1/me/subscriptions` writes |
| `payment` | 40 | `/v1/me/payment-methods` |
| `webhook` | 1200 | `/v1/webhooks/{rail}/{account_id}` |

Counting is per minute, per bucket and per client IP (IPv6: the /64); a request over the limit is refused with `429 rate_limit_exceeded`, `X-RateLimit-Limit`, `X-RateLimit-Remaining`, `X-RateLimit-Reset` and `Retry-After`. Other routes are not limited here: a per-address ceiling belongs to your proxy. A pay URL is also limited per invoice (120 reads and 10 pays a minute). A declared `Content-Length` over 64 KiB is refused 413 before counting for purchase, subscriptions and payment methods; webhook bodies have per-rail caps.

- **Captcha.** With captcha on, a subject reaching three times a purchase, payment or subscribe limit in a window is challenged for 15 minutes: `403 captcha_required` with `X-Captcha-Required: true` until it sends a valid `X-Captcha-Token`. Staff, console and server-to-server routes never see a captcha. A client's subject is a keyed hash of its address (HMAC-SHA256 under a random key the abuse state replaces weekly, which lifts every address's challenge at once), so neither the limiter's state nor a charge awaiting its answer holds the address.
- **Card testing.** A decline counts against the customer and the client address (IPv6: the /64). Before any provider call, a card save or payment is refused (`429 card_attempts_blocked`) when its customer or its address has 6 declines in 15 minutes (blocked for the window) or 10 in 24 hours (for the day): a saved-card payment by a customer with no declines in either window is not refused for its address; a card save or new-card payment still is. 100 declines in 24 hours from at least 25 customers and 25 addresses is attack mode for the merchant: with captcha on, every request to its card routes must solve one, and a single decline in the last 15 minutes, by the customer or from its address, refuses the attempt, with the same exception for a saved-card payment by a customer with no declines in either window.
- **Admin lockouts.** A person making more than 100 staff grants in a minute, counted by item (credits, access, allowance refills, customer updates), or more than 10 off-channel changes (recorded payments, subscription changes) is locked out of them for an hour, by issuer and subject; `openrails admin-lockouts unlock '<issuer>|<subject>'`, as the lockout's log names it (a `|` or `%` inside either written `%7C` or `%25`), ends one (with Redis; without it a lockout lives in the serving process).

## Provider intents

Every outbound provider mutation is first a row in `billing.actions`: an idempotency key, an origin (`user`, `admin`, `provider` for a provider-reported cancel, `system`), the PSP it targets and a relevance window. Its own job (`openrails.provider_operation`) claims it under a lease, rechecks relevance, gates on the merchant's write posture and the origin, executes and classifies the outcome. The claim (`in_flight`) commits before the provider call, so a process that dies mid-call leaves it to be read back, never resent. The row is the record of the write: what, where, who asked, who approved or canceled it and why (a cancel survives a re-enqueue that revives the row; an approval does not), when it executed and the outcome. A blocked intent (provider down, write posture, credentials that do not arm) stays pending with its reason and drains when the blocker lifts; one past its relevance window is superseded or expires instead of firing stale. An ambiguous money movement is resolved by reading the provider before any retry; deletes verify, then execute.

Intents follow the PSP id, not its key: they never execute against another
account. To move to another account, declare a new PSP and archive the old one
(`{archived: true}`, no provider call); the old one's subscriptions keep renewing
there until they lapse. Rotate credentials within one PSP with
`PATCH /v1/psps/{id}` (the console's PSP **Edit**), which probes the new
credential first, or by editing the manifest and restarting.

```sh
openrails intents --merchant <name> [--status active|pending|…|all] [--rail nmi] [--type manual_rebill] [--format json]
openrails intents resolve --merchant <name> --intent <id> [--step S] (--receipt <provider id> | --not-executed) --reason TEXT
openrails intents cancel --merchant <name> [--intent <id>]… [--type T] [--origin-reason R] --by NAME --reason TEXT [--dry-run]
```

`intents` shows each row's `executes_under` mode and the pending drain summary; `--format json` adds who asked, the approval and cancel, when it executed and the evidence.
`cancel` cancels queued intents that never ran: the pending and retry-waiting ones its filters name together. Each becomes `superseded`, its reason naming who and why, and keeps who canceled it and why (`canceled_by`, `cancel_reason`) if it is queued again. One in flight, unknown or past its submission may have reached its provider, so it is left and reported as skipped, as is a collection (a renewal's, or one paying an invoice or checkout) and a Solana plan change whose transaction may still land. A canceled refund releases what it reserved. `--dry-run` reports what it would cancel. The route is `POST /v1/provider-operations/cancel`, for a person holding `merchant:config:manage` or `root:config:manage`.
`resolve` closes an `unknown_needs_verify` operation from an exact provider
receipt or provider-confirmed non-execution. For an NMI checkout sale, an empty
order search also allows release with an actor and reason attesting release
without proof of nonexecution. Such sales release automatically after 24 hours
from submission when the order search is empty. Both raise a high incident for
later reconciliation; the terminal intent cannot accept a later receipt. It never
resends. NMI engine renewals (`subscription_collection`) accept an exact receipt
or `--not-executed` when the order shows one definitive decline or is empty
with operator attestation. A decline enters dunning; an empty-order release
reopens the renewal invoice for the next attempt under the same obligation order,
whose pre-submission read catches a late charge. Renewals never release
automatically. Stripe engine renewals do not accept operator resolution.
Webhooks are at-least-once and handlers idempotent;
there is no local inbound queue, so a long outage is backfilled with a provider
refresh.

An unresolved NMI refund raises `life.refund.unresolved`. It accepts
`--not-executed` when NMI's transaction report shows no refund of the original
sale since the refund was requested that OpenRails has not recorded, and at
least 2 hours have passed since the refund was sent, with `--actor` and
`--reason` attesting release. A refund NMI refused outright is
released automatically.

A card removal OpenRails cannot confirm answers 503 `service_unavailable` with `metadata.removal`: `status` and `reference`, the operation's `pin_` id. `pending` means a retry runs the same removal. On NMI, `needs_support` means a retry cannot confirm it: NMI no longer holds the card (deleted there, or an imported vault that is gone), or the PSP's key changed while the removal awaited verification. Support resolves it with `--intent <reference> --receipt <the card's vault id>`, `--actor` and `--reason` attesting that the current key is the card's NMI account; the current key must read the vault as no longer holding the card, and nothing is sent to NMI.

NMI chargebacks match a single charge by amount and card last four digits within ±7 days. When no single charge matches, verify the original sale at NMI and run `openrails disputes attach --merchant NAME --dispute dsp_... --transaction-id ORIGINAL_SALE_ID --actor NAME --reason TEXT` to book the chargeback and end what the charge bought. You can supply `--payment pay_...` in place of `--transaction-id`. OpenRails looks up the original sale on the NMI account that reported the dispute. Both selectors apply the same [chargeback protection](architecture/refunds.md#dispute-cases-and-payment-protection).

## Provider refresh

Request a refresh for one merchant after missed webhooks, an outage or when
investigating drift. It is an operator command; nothing schedules it.

```sh
openrails --config /etc/openrails/config.yaml provider-refresh --merchant my-store
```

It answers `job_id`, `merchant_id`, `river_schema` and `queue`; `already_queued`
is true when a refresh for that merchant is outstanding. Track the job with
`openrails workers` or in `river_job` ([River jobs](river-jobs.md#inspect-a-running-deployment)).
The job reads each PSP in bounded windows from its watermark
(`billing.psp_sync_state`) to five minutes ago (NMI's by last change,
the last reading through now), NMI and Stripe with a
24-hour overlap for late indexing, and retries incomplete reads up to five
attempts; a later request resumes from the saved watermarks. A watermark
advances only after a complete read. Before each Stripe window a separate read
records refunds and disputes that match existing payments, up to eight days
back, even when the full read fails.

CCBill's DataLink answers a live account once every 60 minutes. A live CCBill
PSP's refresh is its own job, `openrails.paced_provider_refresh`, which the
merchant's queues and which makes one DataLink request per hour: a day of transactions, advancing the watermark day by day,
then the roster once the days are read to within two hours. A backlog catches
up a day an hour; 90 days take about four days. A PSP import of a live account
reads its history a day an hour the same way, its `history_through` showing how
far it got. A request waiting for its hour, or one CCBill refuses for coming
within it, waits and resumes; it never fails the job. The hour is kept per
CCBill account in the abuse state (Redis), so every instance shares it; a
sandbox account is not paced.

Refresh reads run under every write posture. Overwrites and lifecycle repairs need the
merchant's destructive actions armed and its writes above `readonly`. Unverified
subscriptions are also checked without a refresh: the hourly billing pass
retries flagged ones against their own PSP in bounded batches.

| Provider evidence for an `unverified` subscription | Resolution |
|---|---|
| a verified renewal charge | active again, period advanced |
| live with a later billing date, no charge | its period end is taken; no access is granted |
| a decline inside the dunning window | `past_due` |
| canceled, expired or absent | canceled: NMI and engine schedules keep access to the paid date, Stripe and CCBill end it at once |
| inconclusive or unreachable | stays `unverified`, access kept |

NMI merchant-defined field 20 and Stripe `openrails_book` mark this book's
objects; an unknown object without the mark is an incident that needs no person
(`evidence.quiet_foreign`).

## Incidents and prune

Writers commit a change and its effects together, and a customer's `openrails.customer_converge` job re-derives them; deadlines with no event are indexed due work in the hourly passes. Problems are incidents (`incidents`), one per type and subject, with their items (`incident_items`): `pull.*` (what a provider read found and could not apply itself: a correction that adopts what the provider states is applied by the read), and a type per problem (`access.missing`, `operation.unsettled`, …; `GET /v1/incidents` names each type's fix and actions). An incident resolves itself when its items recover, and its operators are told through the notice inbox. A person approves one of its actions (`POST /v1/incidents/{id}/actions/{action}`: refund a charge, stop a provider's schedule, cancel a duplicate and refund it, release what a hold holds), which re-reads the provider first and refuses with `incident_facts_moved` when the facts moved, or dismisses it with a reason. A provider subscription that cannot land is an item of its cause's `orphan.unplaced` incident until its price is mapped or its customer linked ([incidents](architecture/incidents.md)).

Deployment incidents are available at `GET /v1/deployment/incidents` and `GET /v1/deployment/incidents/{id}` with `root:config:read`, including before any merchant is registered. The deployment's acknowledge, snooze, dismiss and resolve actions use the same path prefix and require `root:config:manage`. Resetting a deployment breaker also requires `root:admin-rate-limits:unlock`.

After repairing a critical incident's notice route, use the incident ID and River job ID from the `critical incident notice delivery failed` log to retry a retained failure. A signed-in operator with `merchant:config:manage` for the incident's merchant calls `POST /v1/incidents/{id}/notices/{job_id}/retry`. For a deployment incident, use `POST /v1/deployment/incidents/{id}/notices/{job_id}/retry` with `root:config:manage`. Incidents visible only to root require the root permission. A snoozed job or a job waiting for backoff becomes available immediately. The same job delivers the current notice to its original audience. A repeat while the job is active or after it completes has no effect. A resolved or superseded notice is refused.

`openrails prune --merchant <name> [--psp] [--rail] [--since --until] [--expect-rows N]` retires the local subscriptions and payments a PSP no longer lists: without `--expect-rows` it is a plan; applying needs N equal to the plan, one PSP at a time, and an incomplete or empty provider read retires nothing. The maintenance record tracks the run’s coverage and results.

Nothing undoes a prune or any other bulk command in place. Recovery from a wrong one is a database backup restore: point-in-time recovery to just before it ([backup and restore](#backup-and-restore)).

```sh
openrails prune list --merchant <name>
```

## Retention

Periods are constants, the same for every merchant. Each table's comment states its class: **permanent** (wallet transactions, wallet grants, payments, invoices, owed usage, usage postings, receipts, operation authorizations, refusals, running charges, maintenance runs, MRR movements, and the allowance revisions and catalog grant revisions billing judges included usage by), **rows** (deleted by the hourly cleanup) or **state** (one row per thing that exists).

| Table | Deleted |
|---|---|
| `subscription_changes`, `payment_attempts` | permanent, never pruned |
| `provider_intents` | Stripe Checkout page and Solana Pay collections that expired with nothing paid 90 days after `expires_at` (a CCBill FlexForm collection stays: its link never expires); instruction-only operational actions 90 days after they last changed; the rest are permanent |
| `incidents` | resolved ones, 12 months after resolved and last seen |
| kept provider facts (an orphan record's event or charge body) | dropped when placed; 540 days after last seen otherwise |
| `checkout_sessions`, `checkout_session_lines` | a draft 30 days after its last change; expired checkout sessions with no payment and no collection, 90 days after `expired_at` |
| the event log | 90 days |
| `webhook_events` | 90 days after completion |
| `idempotency_keys` | at expiry |
| `allowance_log` | 90 days after `created_at` |
| `usage_streams` (with their usage holds) | 61 days after the last sync |
| `signal_counts` | 90 days after `hour_at` |

The event store's tables expire by their own TTLs: raw usage events `clickhouse.events_kept_days` (7) after they were ingested, a day's partition at a time, an allowance's usage 40 days after its window ends, and a meter's charged usage (what allowances with `overage: charge` are judged over, per price line, in buckets of at most 15 minutes) 180 days after its bucket ends. Usage periods and history have no TTL; a merchant purge deletes their rows.

The hourly cleanup deletes 1,000 rows per statement and at most 50,000 per merchant per pass. `subscription_changes` is append-only (`billing.reject_immutable_billing_fact`). What integrators see: usage may be dated up to 35 days back by a gate's first send, and on the events route up to the raw event retention less a day; a usage stream answers resends for 61 days after its last sync, and usage settled after its allowance window ended counts toward none; usage reports and series read all of history, and by invoker the raw events' 90 days.

### Stored card credential retention (PCI DSS v4 3.2.1)

OpenRails enforces a fixed deployment-wide retention schedule for vaulted card credentials across NMI, Basis Theory, hosted platform vaults, and HyperSwitch (PCI DSS v4.0 Requirement 3.2.1). The hourly `openrails.card_retention` sweep erases dead card credentials from their vault while retaining the truncated metadata row (brand, last four, expiry, erasure metadata) in `billing.payment_methods` for audit, payment, mandate, and dispute integrity.

| Class | Qualification | Retention period |
|---|---|---|
| `closed` | Issuer closed the account (updater closed advice, or Mastercard contact-cardholder advice) | 30 days after close |
| `compromised` | Latest decline is confirmed `stolen_card` or `fraudulent` with no approval or reissue since | 45 days after the decline |
| `expired` | Card expiration month has passed with no reissue or approved charge | 13 calendar months after the latest of expiry, last approved charge, last rotation, or last dependency ending |
| `superseded` | Vault token or handle orphaned by a card rotation or custody remap (`billing.retired_credentials`) | 7 days after rotation or remap |

Valid, unexpired cards are retained until deleted by the customer or staff; legacy cards with unknown expiry never qualify as `expired`. Any active blocker (live subscription, unresolved `provider_cancel`, active or awaiting-reconsent recurring/unscheduled mandate, customer active default, pending provider operation or open payable, unresolved refund, or vault environment mismatch) holds erasure and reschedules re-evaluation in 30 days. Automated retention is capped at 1,000 erasures per merchant per rolling 24 hours on its own budget, isolated from the shared destructive-action breaker; an abnormal admission-refusal rate trips a retention-only breaker (`card_retention`) without blocking subscription cancels or owner deletes. On merchant purge, platform-held credentials (`platform` vault) must be confirmed erased before local rows are deleted, while merchant-owned vaults (such as a merchant's own NMI, Stripe, Basis Theory, or HyperSwitch accounts) are left untouched.

Preview a merchant's currently due and blocked retention counts without writing anything:

```sh
openrails card-retention preview --merchant <name>
```

## Backup and restore

Back up PostgreSQL and the merchant configuration (Vault with its `credential_fingerprint_key`, or the manifest), plus `keys.json` and `totp.key` in your secret manager. PostgreSQL holds no credential, so a database alone cannot charge anyone.

Turn on point-in-time recovery (`wal_level = replica`, `archive_mode = on`, an off-host `archive_command`, periodic base backups). PITR is whole-cluster: right for disaster and for a wrong bulk command (a prune, a burst of approved refunds or cancels), which nothing undoes in place. For one damaged merchant, recover to just before the command into a scratch instance and repair the merchant from what it holds. A restore never undoes what happened at a provider; it creates divergence that convergence repairs. Money is reversed by compensating entries, never deletion; the append-only tables (wallet transactions, grants, status transitions, the operations and configuration histories, `webhook_events`, incidents) are restored whole or not at all.

1. Stop and drain the source writers and disable their restart.
2. Restore PostgreSQL; make the configuration available.
3. Start it. A restore into another cluster, database or schema stays readonly
   until `openrails book arm`, once the source is gone for good. Start
   `readonly` to inspect first.
4. Review open incidents: ignoring one does not settle it.

Drill restores into a scratch instance in `readonly` without live PSP credentials: never arm a scratch or restore-drill instance with live PSP credentials, and never run `openrails book arm` against live provider accounts while the primary book exists. Verify that migrations are current and read-only inspection is sane, or exercise provider arming and refresh only against isolated test/sandbox PSP credentials.

**ClickHouse.** The event store holds the usage history and limit counts, so back it up nightly to S3-compatible storage: `BACKUP DATABASE openrails TO S3('https://<bucket>/clickhouse/<date>', '<key>', '<secret>')`, incremental (`SETTINGS base_backup = S3(...)`) from a weekly full one, kept 8 days like PostgreSQL's window. A backup carries the store's identity: restore it (`RESTORE DATABASE openrails FROM S3(...)`) before starting OpenRails, and the boot finds the store its database recorded. Usage that arrived after the backup is lost with it, and a period whose positions are ahead of the restored totals raises `usage.store_behind_postings` until they pass; what posted is in PostgreSQL. With no backup, `openrails usage attach` records an empty ClickHouse ([event store](#event-store)).

**One merchant's archive.** `openrails billing export` writes a complete,
integrity-protected snapshot of one merchant's billing to a private file, with
every writer stopped (`--source-stopped` attests it), and leaves the source
readonly. `openrails billing prepare-target` provisions the exact merchant
identity at the destination; `openrails billing import --target-stopped` restores
into it and lands readonly and disarmed until `openrails merchant writes full`. Over HTTP the same
archive is `GET` and `POST /v1/billing-archive`. With an event store the
archive carries the merchant's usage from it, each table as stored: raw events
within their 90 days and every rollup. Restoring one
with usage needs an event store holding none of the merchant's; without a store
an export refuses a merchant with pending usage. The event log, active
destructive incidents, maintenance runs (prunes, approvals) and pending actions are not in an archive.

Nor is merchant configuration: once the import is in, declare the restored merchant at the destination (its manifest entry or Vault documents, `currencies` included), so the units its wallets hold are its own again.

An archive carries each PSP's import date but none of the source's reads of it: a restored PSP an import brought is stale from that date until the destination reads the gap.

**Not backups:** the purge inventory (counts and document names only; after a
purge, PITR is the only way back), a provider read (providers hold no access,
grants or balances).

**Deleting a merchant.** `openrails merchants delete` is soft: off the lists,
credentials resolve nothing, records kept, and its AuthKit group's deletion is
queued; `merchants restore` brings it back until a hosted product's
`CompletePendingGroupDeletions` deletes the group.
`openrails merchant purge --merchant NAME --by NAME` records an inventory;
typing back its id, row count and confirmation phrase (`--inventory`,
`--expect-rows`, `--confirm`) with its destructive actions armed deletes the merchant's rows
permanently and queues its Vault cleanup. No deletion revokes cards at the PSP.

## Solana recurring plans and cranker rotation

Solana recurring billing uses the official Solana Foundation Subscriptions Delegation Program (`De1egAFMkMWZSN5rYXRj9CAdheBamobVNubTsi9avR44`).

> **Immutable plan `owner` and `destinations` (treasury) limitation:** On `De1egAFMkMWZSN5rYXRj9CAdheBamobVNubTsi9avR44`, both the plan `owner` (part of the PDA seeds `["plan", owner, planId]`) and `destinations` (the merchant's treasury addresses) are permanently locked once a `Plan` PDA is created. Neither can be changed by `update_plan`. Changing a merchant's Solana `treasury` only affects newly published plans; existing subscribers continue paying into the original treasury frozen on their `Plan` PDA until they subscribe to a new price/plan. Keep a durable, non-exportable Vault Transit key as `solana.owners[0]` and never destroy or rotate a Vault Transit key version that owns live plans.

**Separating the plan `owner` from disposable hot pullers (`pullers[4]`).** The on-chain `update_plan` instruction lets the plan `owner` update up to four whitelisted puller keys (`pullers[0..3]`) without touching existing subscribers. Configure a durable authority key under `solana.owners` (typically pinned in `config.yaml` to a Vault Transit key) and disposable hot puller keys under `solana.crankers` (mutable in Vault deployment configuration or `config.yaml`). New plans are published by `solana.owners[0]` with `solana.crankers` populated into `pullers[0..3]`, and day-to-day `transfer_subscription` pulls are signed by the hot puller key. Legacy plans created before `pullers` was populated continue working without interruption because the plan `owner` is always authorized to pull on-chain and can sign `update_plan` to adopt a new hot puller.

**Zero-downtime cranker rotation runbook:**

1. Generate or add the new hot cranker key to `solana.crankers` (for example ahead of the retiring key in Vault deployment configuration or `config.yaml`) and fund it with SOL for transaction fees.
2. Run `openrails solana sync-pullers --dry-run` to preview the `pullers` updates, then `openrails solana sync-pullers` to submit `update_plan` (signed by the plan `owner`) across every active plan so both the new and old pullers are whitelisted. Pulls immediately begin signing with the new cranker.
3. Remove the retiring key from `solana.crankers` and run `openrails solana sync-pullers` again to remove it from on-chain `pullers`. The retired key is immediately refused on-chain (`Unauthorized`) while existing subscriptions continue renewing seamlessly on the new cranker.

## Commands

The image is the CLI. Every command takes `--config`/`-c` (default
`config.yaml`). One-off commands open only what they
need, start no server or workers, and keep standard output parseable. A
merchant is named by its name or `id:<uuid>`; commands that act over HTTP take
`--server-url` (or `--url`) with `--token-file`, re-read on every call, and act on
the merchant the token is bound to.

| Command | Does |
|---|---|
| `openrails run-server [--no-workers] [--merchant-manifest PATH]` | serve the API and work jobs; `--no-workers` only serves |
| `openrails run-worker [--merchant-manifest PATH]` | work jobs only |
| `openrails migrate up`, `openrails migrate pg` | apply OpenRails', AuthKit's and River's migrations, and the event store's when ClickHouse is configured |
| `openrails migrate status [--json]` | compare only the OpenRails PostgreSQL migration ledger with the binary's chain |
| `openrails version` | the version, commit and build date |
| `openrails setup-link` | print a single-use link, valid 24 hours, that creates an owner account, replacing a live one; works while operators exist (break-glass) |
| `openrails push-auth-bootstrap [--file] [--dry-run] [--startup-only]` | create AuthKit root authority from a bootstrap manifest (`/etc/openrails/bootstrap.yaml`); `--startup-only` applies it at most once, as `run-server` does with a mounted one |
| `openrails push-merchant-config [--file] --insert` | create the merchants a manifest names that are missing; bare, it only reports |
| `openrails dump-merchant-config --slug NAME [--out]` | print a merchant's configuration as manifest YAML, without credentials |
| `openrails get-merchant-config --merchant NAME` | read a merchant's configuration through the client (remote: `--server-url`, `--token-file`) |
| `openrails apply-merchant-config --merchant NAME --file PATH` | apply configuration metadata by revision (Vault only) |
| `openrails deployment-config` (`deployment-config get`, `deployment-config export [--clean]`, `deployment-config history [--limit N]`) | inspect the effective Vault-backed deployment runtime configuration, locks, redacted YAML export and revision history (remote: `--server-url`, `--token-file`) |
| `openrails catalog apply FILE --merchant NAME` | make the catalog the file: what it declares, whole, and what it drops archived; startup never does |
| `openrails solana sync-pullers [--merchant NAME] [--dry-run]` | reconcile on-chain Solana Plan `pullers` whitelists via `update_plan` (signed by the plan `owner`) to match `solana.crankers` without disrupting existing subscriptions |
| `openrails billing export`, `openrails billing import`, `openrails billing prepare-target` | move one merchant's billing ([backup and restore](#backup-and-restore)) |
| `openrails merchants list`, `merchants get`, `merchants create`, `merchants rename`, `merchants delete`, `merchants restore` | the merchant directory; delete is soft, a renamed merchant answers only at its new name |
| `openrails merchant controls`, `merchant writes`, `merchant destructive` | a merchant's controls ([merchant controls](#merchant-controls)) |
| `openrails merchant pending-actions` | inspect, approve, or discard staged pending actions ([pending actions](#pending-actions)) |
| `openrails merchant held-mail` (`merchant held-mail list`, `merchant held-mail release`, `merchant held-mail discard`) | inspect, release, or discard customer emails held from read-only mode ([held customer mail](#held-customer-mail)) |
| `openrails merchant purge` | record a purge inventory, or with it typed back delete the merchant permanently |
| `openrails book status`, `openrails book arm --by NAME` | the book identity |
| `openrails usage attach` | record the configured ClickHouse as the event store in place of a lost one; usage the lost one held and no posting took is lost with it |
| `openrails usage recheck-restored-window TABLE WINDOW_START` | [recheck a verified, restored ingest minute](#recovering-a-usage-rollup-window) |
| `openrails provider-refresh --merchant NAME` | queue a provider refresh and print its job |
| `openrails disputes attach` | book an unmatched NMI chargeback against the charge it disputes |
| `openrails intents`, `openrails intents resolve`, `openrails intents cancel` | the provider intent ledger |
| `openrails prune`, `openrails prune list` | retire what a PSP no longer lists and inspect recorded runs |
| `openrails holds list`, `openrails holds resolve` | open holds; resetting a breaker trip or an erasure hold |
| `openrails admin-lockouts unlock '<issuer>\|<subject>'` | end an administrator's lockout |
| `openrails workers [--json]` | job health from River's tables |
| `openrails balance-audit [--merchant NAME] [--format json]` | check each wallet grant's remaining amount and each wallet against their transactions, each receivable against its usage invoices and each usage line against its postings; non-zero on any drift. Nothing schedules it |
| `openrails audit [--merchant NAME] [--json] [--strict]` | run read-only SQL invariants (perpetual subscription access, live access on ended subscriptions, paid target open manual rebills, declined active subscriptions, missing or future ended_at, invoice completion lag, and empty provider history) across one or all active merchants; exits non-zero on any critical or high violation (or any violation with `--strict`) |
| `openrails audit subscription-parity --merchant NAME [--limit N] [--json]` | run read-only causal derivation parity check comparing the subscription causal graph against stored `billing.subscriptions` shadow rows for one merchant |
| `openrails audit subscription-explain --merchant NAME --subscription SUB_ID [--json]` | render read-only derived shadow state and the causal derivation proof tree for one subscription |
| `openrails subscriptions reproject --merchant NAME [--dry-run] [--json]` | deterministically reproject every subscription shadow row and managed action for one merchant from primary-truth facts in 500-row batches; `--dry-run` computes diffs without writing |

## Kubernetes and Helm

The chart runs the server (`openrails run-server`) as one Deployment.
PostgreSQL and Redis are yours: the chart takes their addresses in `config` and
their credentials from existing Secrets. It creates no Secret and inlines none.

```sh
helm install openrails oci://ghcr.io/open-rails/charts/openrails --version X.Y.Z \
  --namespace openrails --create-namespace -f values.yaml
```

A minimal `values.yaml`:

```yaml
config:
  public_url: https://billing.example.com
  redis: {url: redis://redis:6379}
  email_smtp: {host: smtp.example.com, port: 587, username: openrails, from: "Billing <billing@example.com>"}
  trusted_proxies: [10.244.250.0/28]   # only the ingress controller's addresses (a range kept for it), never the shared pod CIDR
files:
  merchants.yaml:
    version: 1
    merchants:
      shop:
        display_name: Shop
        remote_application:
          issuer: https://id.example.com
          jwks_uri: https://id.example.com/.well-known/jwks.json
secrets:
  env:
    DATABASE_URL: {name: openrails-db-app, key: uri}
  files: [openrails-secrets]         # EMAIL_SMTP_PASSWORD, REDIS_URL, …
  authKeys: openrails-auth-keys      # keys.json and totp.key
ingress:
  enabled: true
  className: traefik
  hosts: [billing.example.com]
  tls: [{secretName: billing-tls, hosts: [billing.example.com]}]
```

| Value | Meaning |
|---|---|
| `replicaCount` | 1. More need Redis (`config.redis`) and `secrets.authKeys`: an ephemeral signing key is per pod. The chart refuses more than one unless Redis is configured: `config.redis` (`redis: {}` is enough when `REDIS_URL` comes from `secrets.files`), `secrets.env.REDIS_URL` or a `REDIS_URL` in `env` |
| `image` | `repository`, `tag` (default the chart's `vX.Y.Z`; required to render a checkout, whose appVersion is `latest`), `digest` (pins over the tag), `pullPolicy` |
| `imagePullSecrets` | for a private registry |
| `args` | the command, `[run-server]`; the chart appends `--config=/etc/openrails/config.yaml` |
| `config` | `config.yaml`, rendered as written; no secrets. Policy (`rate_limits`) goes here, never in `env`. `host` (rendered `0.0.0.0`), `port` and `metrics_port` are the chart's and refused here |
| `files` | more files in `/etc/openrails`: `merchants.yaml` (read at every boot; without secrets), `bootstrap.yaml` (first run), `catalog.yaml` (for `openrails catalog apply`) |
| `secrets` | `env` (one variable per Secret key), `files` (Secrets whose keys are variable names, mounted at `/vault/secrets`), `authKeys` (`keys.json` and `totp.key` at `/vault/auth`, reloaded on change), `merchantManifest` (`{name, key}`: a Secret key mounted as `/etc/openrails/merchants.yaml`, the manifest with its PSP secrets, in place of `files.merchants.yaml`) |
| `env`, `envFrom` | further environment |
| `ports` | `http`, default 3053 |
| `metrics` | the metrics listener, the operator's Prometheus `GET /metrics` (`enabled`, default true; `port` 9090, rendered as `metrics_port`), served by its own ClusterIP Service `<fullname>-metrics` whatever `service.type` is so it is never public, and an optional Prometheus Operator `serviceMonitor`. Not the business metrics API |
| `service` | `type`, `port` (80), `annotations` |
| `ingress` | `enabled`, `className`, `annotations`, `hosts` (every path to the server), `tls` |
| `resources` | requests 100m and 256Mi, limits one CPU and 768Mi |
| `podSecurityContext`, `securityContext` | UID and GID 10001, non-root, read-only root filesystem, no capabilities |
| `startupProbe`, `livenessProbe`, `readinessProbe` | `/health/live` (startup allows 10 minutes for migrations) and `/health/ready` |
| `terminationGracePeriodSeconds` | 60 seconds, above the 45-second shutdown cap |
| `strategy` | the Deployment's rollout strategy |
| `podDisruptionBudget` | off; `maxUnavailable: 1` when enabled |
| `serviceAccount` | created, no token mounted unless `config.vault.auth_method` is `kubernetes` |
| `podAnnotations`, `podLabels`, `nodeSelector`, `tolerations`, `affinity`, `topologySpreadConstraints` | scheduling; spread constraints are rendered with `tpl` |
| `extraVolumes`, `extraVolumeMounts` | further mounts |
| `nameOverride`, `fullnameOverride` | resource names |

A change to `config` or `files` rolls the pods.

**Verifying the image.** Each release image carries a signed build-provenance attestation of its digest in both registries. Check it before pinning that digest in `image.digest`:

```sh
gh attestation verify oci://docker.io/openrails/openrails:vX.Y.Z --repo open-rails/openrails
```

**Secrets.** `secrets.env` takes CloudNativePG's app Secret directly (`DATABASE_URL: {name: openrails-db-app, key: uri}`). With External Secrets Operator, name each target key after its variable; with the Vault Agent Injector render one file per variable into `/vault/secrets` with `podAnnotations` and leave `secrets.files` empty. For Vault-held merchant configuration declare `config.vault` with `auth_method: kubernetes`: the chart mounts the pod's ServiceAccount token; bind the role in `k8s_role` to the ServiceAccount the chart creates (`<release>-openrails`, the release name alone when it contains `openrails`, or `serviceAccount.name`).

```sh
kubectl -n openrails create secret generic openrails-auth-keys --from-file=keys.json --from-file=totp.key
kubectl -n openrails create secret generic openrails-secrets --from-literal=EMAIL_SMTP_PASSWORD="$SMTP_PASSWORD"
```

**PostgreSQL** needs version 18 and one role owning its database: a
CloudNativePG cluster (`imageName: ghcr.io/cloudnative-pg/postgresql:18`,
`bootstrap.initdb: {database: openrails, owner: openrails}`) writes the
`openrails-db-app` Secret whose `uri` key is `DATABASE_URL`. **Redis** or Garnet has no
default; its `REDIS_URL` (with credentials) and CA go in `secrets.files` (`REDIS_URL`, `REDIS_CA_CERT`).

**Probes and drain.** On SIGTERM `/health/ready` answers 503 at once while the
pod keeps serving for 5 seconds, so endpoints drop it before it stops
accepting; no `preStop` hook is needed. Every pod runs `run-server`, so a replica
adds both API and workers; the chart runs neither `--no-workers` nor
`run-worker`.

**Upgrades.** Use a rolling `helm upgrade` for additive releases. For a breaking migration, scale every old API and worker Deployment to zero and wait for the pods to exit before running the new image's `openrails migrate up`, then deploy the new pods. A `Recreate` strategy can enforce the same ordering for a single combined Deployment using startup migrations. Stop any separately managed workers before that rollout. `helm rollback` changes the image only. An older image that needs removed schema objects cannot run against the migrated database.

**Backups.** With CloudNativePG archive WAL and take base backups to object
storage for point-in-time recovery. For one merchant's archive, scale the
Deployment to zero first, then run `openrails billing export --source-stopped`
against the database. Operator commands run in a pod:

```sh
kubectl -n openrails exec deploy/openrails -- \
  openrails --config /etc/openrails/config.yaml intents --merchant shop
```

`openrails prune` writes its report to the writable `/tmp/openrails-prune-logs` directory in the chart's pods by default. Copy the report out before the pod is deleted or use `--log-dir` on a writable persistent volume.

## Troubleshooting

| Symptom | Look at |
|---|---|
| boot refuses a key | its log names the key |
| `/health/ready` 503 | PostgreSQL, the merchants service, local workers or a missing `totp.key`: the log names it |
| a PSP never arms | the `openrails_psp_posture` probe: the provider's verdict for its environment, or credentials of another account (`consistency.duplicate_gateway_account`) |
| configuration not served | the `openrails_configuration` probe and `consistency.merchant_config.not_served` |
| 401 on a trusted issuer's token | its `iss` (a trusted issuer of that merchant), its `aud` (`public_url`), its signing keys' JWKS |
| `403 merchant_unresolved` | the credential is bound to no live merchant: fix the credential, nothing in the request changes it |
| 403 with a permission code | the role behind the key or the issuer's application lacks the route's permission |
| every client shares one rate limit | `trusted_proxies` is unset behind a proxy |
| webhooks refused | the URL's rail and account id, the PSP's signing secret, CCBill's source address and webhook token |
| `400 pay_url_unavailable` | `checkout_origin` is unset |
| renewals not charging | `openrails merchant controls` (writes), `openrails book status`, `openrails intents` |
| provider operations waiting | their `blocked_by` (`openrails intents`, `GET /v1/pending-actions`) and its `hold.*` incident, whose `release_held` and `discard_held` decide them |
| jobs stuck | `openrails workers`, `openrails_job_progress`, the River schema of every fleet |
| missed provider events | `openrails provider-refresh --merchant NAME` |
