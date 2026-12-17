# Standalone server

The `server/` module (`github.com/open-rails/openrails/server`): the `openrails` binary and the library hosted products build on. It composes the engine (`embedded.New`) with its own AuthKit and a multi-merchant control plane, loads configuration, provisions the merchants a manifest declares, serves every route on one port, and ships as an image and a Helm chart. It adds no billing logic. Guides: [standalone](../standalone.md), its [configuration](../standalone.md#configuration-reference) and [Kubernetes](../standalone.md#kubernetes-and-helm) sections, and the [server package](../../server/doc.go).

## Concepts

- **Module**: its own `go.mod`, built against the root's source (`replace … => ../`);
  it imports the root's `internal/` packages and the root never imports it.
  `tools/release` versions both together.
- **`server.Server`**: what `server.New(ctx, server.Config, server.Deps)` returns.
- **Control plane**: `controlplane.ControlPlane`, over the server's AuthKit client.
  A merchant is an AuthKit group whose id is the merchant id; teams, API keys and
  trusted issuers are AuthKit's, in that group.
- **Merchant manifest**: the file of merchant declarations (`--merchant-manifest`,
  default `DefaultMerchantConfigManifestPath`), one file.
- **Operator**: `server/internal/operator`, the operations the CLI and the
  `server.Server` methods share.
- **Console**: the SPA at `/admin`, built from `web/console` (package `console`,
  `console.FS`) and served by `adminconsole.Handler`.

## How it works

### Build

`server.New` (`server/server.go`):

1. Fills unset settings (`Config.WithDefaults`), and refuses a declared merchant's
   `Issuer` (a credential's merchant is its group) and a host `Engine.UserInfo`.
2. Installs `customerDirectory` as the engine's `UserInfo`
   ([customer directory](customer-directory.md)) and calls `embedded.New`, which
   migrates.
3. Builds AuthKit, single-tenant (it creates or adopts its one account directory).
   `controlplane.AuthKit` derives its configuration in three steps: facts from the
   engine's settings (issuer and resource from `PublicURL`, schema `<schema>_auth`),
   the rules of the server's own accounts (invite-only, a required second factor,
   the console's link landings beneath `FrontendURL`), then `Config.AuthKit`, a
   hosted product's hook, and the invariants: merchant roles, the API-key prefix,
   the resource's scopes, the console's client (`ConsoleClientID`), the client-IP
   posture, AuthKit's River schema and route groups. AuthKit derives its surface
   from the issuer and fixes lifetimes, limits and DPoP-bound sessions. Its keys
   are `Deps.KeySource`: the binary watches `auth.keys.path` when set. `RegistrationGuard` wraps AuthKit's run-time application and
   OAuth-client registrations: their key and logout URLs must be https on public
   hosts. AuthKit gets its own pool on the engine's database unless one is given.
4. `controlplane.New`, `operator.Join`, then `operator.StandaloneServer` builds the
   HTTP surface.

### Configuration

`hostconfig.Load` (`server/internal/hostconfig`) layers `server.DefaultConfig()` (the engine's `billing.DefaultConfig()` with the server's own), `config.yaml` (`--config`, `OPENRAILS_CONFIG`), a logged `.env`, files under `VAULT_SECRETS_PATH` and the environment (`DATABASE_URL` is `database.url`). It decodes the one tree twice, into `server.Config` (the engine's keys inline) and the binary's own keys (connections and `logger`); a key neither reads is ignored and named in `Config.Ignored`, which the binary logs at WARN (`WarnIgnored`), unless it nearly spells a key under `GuardedSections` (`auth`, `admin_console`, `captcha`), which refuses boot, every `auth` key and `AUTH_*` variable but `auth.keys.path` included (a key of the binary's own, which `hostdeps.AuthKeys` watches). An environment variable outside the known sections is not OpenRails' and is never read. An application the operator declares, in the merchant manifest (`DeclareRemoteApplications`) or the bootstrap manifest, may read its keys on a private network; one registered at run time may not. Every command loads the same way. `server.New` takes `server.Config` as decoded and passes its `Engine` to `embedded.New`.

### Boot merchants

`serverboot.ReconcileBootMerchantManifest` runs on `run-server` and `run-worker`. It loads the manifest (`bootstrap.LoadMerchantConfigManifest`), creates each missing merchant with its AuthKit group and `remote_application` (a trusted issuer), puts file declarations in place (`merchantbootstrap.ProvisionMerchant`), then converges each bound merchant's `remote_application`. An entry without one disables the issuer it declared before; deleting the whole entry leaves that issuer enabled, and so does an entry with an unread field that is, resembles or sits under `remote_application`. An issuer that cannot be declared is refused alone (`merchants.<slug>.remote_application`) and the merchant's declaration still serves. Only PostgreSQL or an unreadable manifest fails boot. A merchant it cannot provision is refused alone, and `retry.Forever` re-runs the whole manifest in the background until every one is provisioned. Without the default manifest the server boots control-plane only.

### Control plane

- `ControlPlane.CreateMerchant` commits the merchant row and its group together
  (`merchants.Service.Provision` with `createMerchantGroup` under `authkit.InTx`).
  `ProvisionMerchant` answers the merchant a name resolves to, else creates one; a
  concurrent claim reports the winner with `Created: false`.
- A hosted product's `MerchantCreation` adds reserved names, a pattern and, with a positive `FreeAllowance`, `operator.MerchantCreationAdmission` (a verified email, then past the allowance `HasVaultedPaymentMethod`). Open self-registration is refused without it (`validate` in `server/internal/controlplane/service.go`).
- `MerchantScope` is a live merchant's group scope; route gates ask `Can` there or in
  the root scope. Roles: `MerchantRoles` (`owner` and the presets of `billing.TeamRoles`,
  declared from their permissions in `controlplane/catalog.go`) plus custom roles for
  restricted API keys (`merchant:roles:read`, `merchant:roles:manage`). The console's Team
  assigns one preset per person and has no role editor; the root group's people are
  **Server → Server operators**, apart from every merchant's team.
- AuthKit's routes mount selectively: `IntentionalRouteGroups`, registration when
  enabled, and `trustedIssuerRouteGroups` (token endpoint, SCIM directory) for a
  resource server. Browser OIDC and AuthKit's admin surface are never mounted.
- `FleetAnalytics` and `FleetTimeseries` aggregate across merchants for the operator.
- Lifecycle methods (`DeleteMerchant`, `DeleteUnusedMerchant`, `PurgeMerchant`, …) call
  the engine's [merchant configuration](merchant-configuration.md) services.

### HTTP

`server/internal/http` builds one public handler: health and meta, the engine's route groups (all of them), `/v1/me`, `/v1/webhooks/{rail}/{account_id}`, AuthKit's routes, `/admin`, and the payment page on `CheckoutOrigin` by Host. Every native route passes `wrapHandler`: recovery, request log, security headers, CORS for browser-tier routes only (`BrowserTierRoutes`: the API routes, staff and programmatic included, so a merchant's own site runs the admin screens; not webhooks, AuthKit's routes or `/admin`), `RequestLimitsHTTP`, explicit billing credentials (`billingauth.ExplicitCredentials`) and the engine's `RateLimitHTTP`.

`MetricsHandler` is the metrics listener on `MetricsPort`: the operator's Prometheus `GET /metrics` (dependency up/down, abuse-state fallbacks, per-job-kind health), apart from the public handler so it is never public; zero serves none, and the chart sets 9090 with its own ClusterIP Service. It is not the merchant dashboard's business metrics, the `Metrics` route group on the public handler.

`Server.Run` starts the HTTP listener and the billing and AuthKit River fleets. Readiness fails until the workers start. On shutdown it withdraws readiness and stops billing workers from claiming jobs. The listener keeps serving for up to five seconds, then closes to new connections and waits for admitted requests. AuthKit stops its own fleet during cleanup. One 45-second deadline covers the readiness delay, HTTP drain, and cleanup. `Serve` runs without workers. `RunWorkers` runs without HTTP. A host with its own router mounts `Routes`, checked by `embedhttp.ValidateRouteTable`.

### Console

`registerAdminConsoleRoutes` serves the SPA and its `config.json` (AuthKit base and the token exchange for `ConsoleClientID`) under `adminconsole.Path` (`/admin`). Staff sign in with the server's own accounts only. Readiness also runs `ControlPlane.SecondFactor`. `GET /admin/merchants` (`consoleMerchants`) is the selector's directory: it needs an explicit `Authorization` header and lists only merchants the credential's permissions reach. `POST /admin/merchants` (`consoleCreateMerchant`) is New merchant: a person's own, unbound session at this server holding `billing.RootMerchantsCreate` in the root scope, no step-up; it calls the operator's `ProvisionMerchant` with the person as owner, refuses a display name where a file holds configuration before creating anything, and answers the name held as `resource_conflict`. Both are the standalone product's routes, mounted with the console; the engine's route catalog registers no merchant. After the owner's setup (`OwnerSetup`'s `fallbackPath`) the SPA opens `setup/merchant`, the first merchant, when the directory is empty. The SPA calls `/v1` with the staff token. `AdminConsole.Disabled` removes the subtree.

### Binary, image and chart

- `server/cmd/openrails`: `run-server` (`--no-workers`, `--merchant-manifest`),
  `run-worker`, `migrate up|pg|status`, `version`, and the operator commands
  (`merchants`, `merchant`, `book`, `billing`, `catalog`, `holds`,
  `admin-lockouts`, `workers`, …). `applyStandaloneMigrations` runs `engine.Migrate`,
  then `authkit.Migrate` with River's schema.
- `Dockerfile`: builds billing-ui, the console and the payment page, embeds them, cross-compiles with `CGO_ENABLED=0`, and runs as uid 1001 on Alpine with `EXPOSE 3053`, a `/health/ready` healthcheck on the `PORT` variable's port (3053 unset; `port:` in `config.yaml` does not move it) and `CMD ["run-server"]`.
- `deploy/helm/openrails`: one Deployment running `run-server`, with ConfigMap,
  Service, Ingress, PodDisruptionBudget and ServiceMonitor templates. Releases publish
  it at the image's version.

## Interfaces

- Go: `server.New`, `Run`, `Serve`, `Start`, `Handler`, `Routes`, `MetricsHandler`, `Engine`, `AuthKit`, and the control-plane methods ([server package](../../server/doc.go)); `console.FS`.
- HTTP: the engine's catalog ([routes](../api/routes.md)), AuthKit's routes under its
  issuer path, `/admin`, `/health/live`, `/health/ready`; `/metrics` on the metrics port.
- Configuration: `config.yaml` keys ([configuration](../standalone.md#configuration-reference)), the
  manifest, and the chart's `values.yaml`.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: the server makes no provider calls; the engine's run unchanged inside it.

### 2. Agreement with providers
Does not apply: callbacks reach the engine's webhook route unchanged (`RegisterWebhookRoutes`).

### 3. Exact money
The server keeps no balances. Its one money output, fleet analytics, stays per
currency in `int64` native units and never sums across currencies.

Checks:
- `FleetRevenueByCurrency` and `FleetMRRByCurrency` group by currency.
- `billing.FleetCurrencyRevenue` and `billing.FleetMRR` carry amounts as decimal
  strings beside `currency`.

### 4. Access control and tenant isolation
AuthKit's Authenticator decides who every request is, and a merchant's authority is
its group: a credential acts only in the group it is bound to. No engine route provisions or
deletes merchants or manages teams and keys; those are Go methods whose caller
authorizes and audits (`server/merchants.go`). The console's `GET /admin/merchants`
lists only the merchants a credential reaches; its `POST /admin/merchants` creates
one for a root operator's own session holding `billing.RootMerchantsCreate` and logs who. Fleet analytics read across merchants
by design and are Go-only.

Checks:
- `server.New` refuses `Engine.Merchants[…].Issuer` and `Engine.UserInfo`.
- `MerchantScope` answers `ErrMerchantUnresolved` for a merchant that is not live or
  has no group.
- `consoleMerchants` and `consoleCreateMerchant` refuse a request without an `Authorization` header.
- OR-J01-S39 and OR-J01-S40: a root operator holding `billing.RootMerchantsCreate` creates and owns a merchant; a merchant's staff and an operator without it are refused.
- OR-J32-S03: deleting a merchant closes its credentials' authority.

### 5. Contracts match the code
`api/go.txt` lists `pkg openrails/server` and `pkg openrails/web/console`. The
HTTP surface is the engine's catalog plus AuthKit's routes and `/admin`, so the
in-process and remote clients see the same API. The image, chart and modules share one
version.

Checks:
- `go -C tools run ./contracts` covers the server module's API.
- Every engine route is mounted from `internal/http/routes` (`RegisterMetaRoutes`,
  `RegisterUserRoutes`, `RegisterCustomerRoutes`, `RegisterStaffRoutes`,
  `RegisterAppRoutes`, `RegisterWebhookRoutes`), never copied; `Routes` passes
  `embedhttp.ValidateRouteTable`.
- `hostconfig` names each retired key in its refusal.

### 6. Data lifecycle
The server adds no OpenRails table. AuthKit's tables are outside OpenRails'
retention classes and the billing archive.

### 7. Work scales with activity
The server schedules nothing of its own: the boot manifest is reconciled once, and
while a merchant is unprovisioned `retry.Forever` re-runs it with backoff. Pending
group deletions and fleet analytics run when the operator calls them.

Checks:
- `server/` registers no periodic job; the engine and AuthKit each run their own River.
- `ReconcileBootMerchantManifest` starts a background retry only while a merchant is unprovisioned, and it stops once all are.
- `CompletePendingGroupDeletions` takes a bounded limit.

### 8. Abuse protection
Every native route passes the engine's rate limiter and the 1 MiB body cap, and AuthKit applies its own default buckets. Listener timeouts bound slow peers. Native registration is invite-only; open registration needs `MerchantCreation`, whose admission asks for a verified email and, past the free allowance, a vaulted payment method.

Checks:
- `wrapHandler` chains `RequestLimitsHTTP(middleware.DefaultMaxBodyBytes)` and
  `RateLimitHTTP`.
- `Server.run` sets `ReadHeaderTimeout`, `ReadTimeout`, `IdleTimeout` and
  `MaxHeaderBytes`.
- `validate` refuses `RegistrationModeOpen` without `MerchantCreation`.

### 9. Destructive-action safeguards
`PurgeMerchant` uses the engine's gated purge, `DeleteUnusedMerchant` refuses any
activity, and the merchant handle's `POST /v1/incidents/{id}/resolve` on a breaker trip or erasure hold (`ActingFor` the
operator in process) needs a reason and a person other than the hold's opener. Gap:
`DeleteMerchant`, `RestoreMerchant` and an operator's `RenameMerchant` record no
actor; the caller audits them.

Checks:
- `PurgeMerchant` calls `merchants.Service.Purge`; `openrails merchant purge` requires
  `--by`.
- OR-J32-S04 and OR-J32-S05.

## Tests

- **Server fixture.** `critical/server-fixture` is built once as a test binary (`OPENRAILS_CRITICAL_SERVER_BINARY`) around `server.New` and driven over HTTP and a command channel (`newStandaloneWorld`): OR-J01-S16, OR-J01-S27, S28 and S30 to S32, OR-J01-S63, OR-J04-S123, OR-J07-S01 to S03, OR-J07-S05, OR-J32-S01 to S04. It runs with the console disabled unless a scenario asks (OR-J01-S32), and with the second factor off unless one asks (OR-J01-S28).
- **CLI.** The built binary (`OPENRAILS_CRITICAL_CLI_BINARY`, `hostCLI`) runs
  OR-J04-S41, OR-J22-S302, OR-J31-S03, OR-J31-S10, OR-J32-S05, OR-J38-S72, OR-J06-S84, OR-J06-S85, and the archive tests' `billing prepare-target`.
- **Standalone beside embedded hosts.** `server/ci/standalone`, `run-server`'s composition with an NMI fake (`OPENRAILS_CRITICAL_STANDALONE_BINARY`, `runStandaloneBeside`), boots from a merchant manifest on the billing schema, Redis and ClickHouse of two embedded engines, sending to their NMI fake: OR-J04-S121 and S122.
- **Console.** `run-server` with the console serves the staff scenarios over HTTP (OR-J01-S34 to S40), and `web/console/critical` drives the built console in Chromium against it (OR-J01-S41: setup link, owner, first merchant, payment provider step), its public URL the loopback address it listens on.
- **Image smoke** (`smoke-image` in `.github/workflows/docker-publish.yaml`): CVE scan,
  arm64 build, `version`, `migrate pg`, then `run-server` from environment only until
  `/health/ready` passes and `/admin/` serves the console.
- **Chart.** `task check:chart` lints and renders it with `values.yaml` and
  `ci/full-values.yaml`.
- Gaps: no test runs the `openrails run-server` binary with a merchant manifest (OR-J04-S121 runs its composition), or
  `hostconfig.Load` beyond the smoke's environment; the console's browser case covers
  its first run alone.
