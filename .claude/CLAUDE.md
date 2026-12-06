# OpenRails — project guide for Claude

OpenRails is a multi-merchant billing/payments platform (Go). It runs **standalone**
(hosted SaaS, many merchants) and **embedded** (a host app embeds it and declares its merchants in `Config.Merchants`).
One merchant ↔ one controlling org (deliberately 1:1). The repo is **source-available** —
keep secrets and customer/account-specific identifiers OUT of editable committed
files (code, trackers, this file). Neutral examples in this repository use `host-one`
through `host-four`; these are placeholders, not customer or repository names.

## Modules
- Root `github.com/open-rails/openrails`: the embedded library. It imports AuthKit's
  standard-library-only `auth` and `userinfo` contract packages, versioned in the
  same AuthKit module. `tools/lint`'s `boundary` analyzer forbids AuthKit's
  runtime implementation, and every User Intelligence package, from the
  embedded package graph; hosts opt into those implementations themselves. There is no separate contract module or version.
  No module requires User Intelligence except `critical/`, whose inbox scenarios host its real inbox.
- `server/` is its own module, `github.com/open-rails/openrails/server`: package `server`,
  the binary `server/cmd/openrails`, and everything AuthKit-backed under `server/internal/`
  (controlplane, operator, hostconfig, …). It may
  import the root's `internal/` packages; the root never imports it. In the repo it builds
  against the root's source (`replace … => ../`).
- `web/` is the browser code, in the root module: `web/billing-ui` (the buyer npm library
  `@openrails/billing-ui`), `web/billing-admin` (the staff admin npm library
  `@openrails/billing-admin`), and the payment page `web/pay` and admin console `web/console`,
  which each `go:embed` their own `dist/` (only `dist/.gitkeep` is committed).
- `examples/`, `critical/` (the end-to-end suite, test files only, so its
  dependencies stay out of the library's) and `tools/` (the repository's tooling: `lint`, `contracts`,
  `web`, `release`, `load`) are modules too. Check each on its own (`GOWORK=off`;
  `task check:build` builds them all).
- `Taskfile.yaml` is the entry point: `task dev`, `build`, `test`, `lint`, `generate`, `release`; CI runs
  its `check:*` tasks with the tools `tools/pins.txt` pins (checksummed) through `.github/actions/tool`.
- `go -C tools run ./release` releases root and server in lockstep: `prepare vX.Y.Z`
  opens a PR pinning server's require of the root; once it is green, `publish vX.Y.Z` fast-forwards
  master to it and pushes the `vX.Y.Z` and `server/vX.Y.Z` tags with it.

## Branches
- Open RC → master → tag. `OPEN.md` names the one open RC, `rc/X.Y.Z` for the version it becomes (cut from master, deleted once merged); work lands on it, never on master.
- Commit straight to the RC after a quick local build; rebase, never force-push. Every push runs the push check (`Push check`, never `CI Gate`): the light tier over the pushed range, blocking nothing. A newer push cancels the older check; whoever turns it red fixes it first.
- Dispatch full or focused runs on the RC ref: `gh workflow run Validate --ref rc/X.Y.Z [-f critical="J24 OR-J04-S80"]`. Each dispatch is its own concurrency group, cancels nothing and reads the RC's caches; a focused run qualifies nothing.
- Integration (owner, 2026-12-01): review each branch's diff yourself, merge it into the RC (`git merge --no-ff`, or `gh pr merge N --merge --admin` for a PR), then run one full dispatch on the merged RC and fix forward on it. No merge queue (the `RC merge queue` ruleset is disabled) and no per-branch CI; a ready PR into the RC runs the light tier, a draft nothing.
- The RC → master PR and an unselected dispatch run everything: every suite, gosec (`Go SAST`, a runner per module), the release snapshot (a runner per operating system), and the critical suite on `CRITICAL_SHARDS` runners balanced by `critical/durations.json`, each compiling its binaries (`.github/actions/critical-binaries`) while its browser setup runs; `Critical coverage` proves every scenario ran once. `CI Gate` needs every selected job.
- Only pushes to `rc/**` and master save `actions/cache` entries, one per family and branch, holding only the build entries the saving job used (`go-cache`'s `prune`); pull requests restore their base's.
- Go jobs share a remote build cache: `.github/actions/go-remote-cache` sets GOCACHEPROG to cacheprog over the R2 bucket `go-build-cache`, with `-trimpath` (`tools/go-remote-cache.sh`). Pushes to `rc/**` and `master` write (`GO_REMOTE_CACHE_RW`); PRs, merge groups and dispatches read (`GO_REMOTE_CACHE_RO`); a fork's PR, an unreachable bucket or a failed setup falls back to `actions/cache`. Locally: `tools/go-remote-cache.sh run CMD` (key from Vault `openrails-prod/kv/infra/go-build-cache/read-write`). Off: delete both secrets.
- No bot opens dependency PRs. Open advisories: `gh api --paginate 'repos/open-rails/openrails/dependabot/alerts?state=open&per_page=100' --jq '.[] | [.security_advisory.severity, .dependency.package.ecosystem, .dependency.package.name, .dependency.manifest_path, .security_advisory.ghsa_id] | @tsv'`; fixes go in one batch per RC.
- Master takes PRs only from `rc/X.Y.Z` and `tools/release`'s `chore/release-vX.Y.Z` (`Source branch` check).
  A release is a tag on master; not every master commit is one.

## v1 is frozen
- From v1.0.0 three contracts change only by adding to them (`compatibility/README.md`):
  the Go API (`openrails`, `billing`, `catalog`, `adapters/*`, `web/console`, `web/pay`, `server`), the
  HTTP API, and the database schema. `api/go.txt` lists both modules.
- Each has a generated snapshot: `api/go.txt`, `api/openapi.json`, `api/schema.txt`, and the
  event store's `api/clickhouse.txt`. `go -C tools run ./contracts` verifies them (CI runs it with
  `-dsn` and `-clickhouse`); `-write` rewrites them and the files
  generated from the route catalog. The schema lists need `-dsn` (or `OPENRAILS_E2E_DSN`) naming a
  disposable PostgreSQL 18 and `-clickhouse` a disposable ClickHouse 26.8.
  Never hand-merge them.
- A removed or changed snapshot line is a break. Don't make one without the owner.

## Public surface
- The root package (`openrails`) is the thin HTTP client + `Gate`, with zero server/DB/runtime imports: `openrails.NewRemote` (a credential per merchant id) and `Remote.Merchant(id)` return a `*Client`. The full in-process engine lives in `embedded` (`github.com/open-rails/openrails/embedded`): `embedded.New` returns the `*embedded.Engine` (workers, routes, every declared merchant), and `engine.Merchant(id)` returns the same `*openrails.Client`; `embedded.WithTx` and `embedded.ActingFor` derive transaction-bound and person-attributed handles. Methods use the verbs of the closed list in `tools/internal/apisurface/lint.go`, `ctx` first, request structs, typed IDs (`billing.CustomerID`, `billing.PSPID`, …), typed enums and `catalog.Currency`. A positional `string` is only a host-chosen `key`, `reference`, `requestID(s)` or `idempotencyKey`. Types live in `billing`; the catalog document in `catalog`. Everything else is `internal/`. `embedded.Config` is plain data; anything that reaches outside the process is in `embedded.Deps`.
- Settings are one type: `embedded.Config` is `billing.Config` (the API's one alias),
  which internal packages use directly; its `yaml` tags are the standalone file's keys.
  `billing.DefaultConfig()` is the one defaults table (`New` fills zero fields from it);
  an optional section is a value, on once set. The binary's file decodes one tree into
  `server.Config` (engine keys inline) and its own connection keys; a key neither reads
  refuses boot. No mirror config types or converters.
- The Go client is hand-written and task-shaped: grouped accessors (`shop.Subscriptions().Cancel`),
  lists as `iter.Seq2`, not a method per route. Each operation names its route and runs that
  route's checks and service function in both modes: a direct call in process
  (`engine.Do`, `routes.HostGate`), HTTP remote. A route with no operation is HTTP-only.
  Customer self-service (`/v1/me`) is for browsers through `web/billing-ui`.
- Every route is declared once in the route catalog (`internal/http/routes`, one file
  per resource) with its tier, level (an admin route: read or write) or permission,
  request, responses and error codes. The catalog mounts the route and generates
  `api/openapi.json`, the TypeScript wire types of billing-ui and the console, and
  `docs/api/routes.md` / `error-codes.md`.
- Route groups: public, customer (`/v1/me`) and webhooks are always mounted. The staff
  groups (`Routes.RouteGroups`: `Admin`, `Catalog`, `MerchantConfig`, `Metrics`) are off
  unless the host turns them on; `Programmatic` admits applications.
  All staff, catalog, metrics, merchant-config, and programmatic routes live directly under resource-first `/v1/<resource>` paths (keeping `/v1/catalog/{apply,document}` and `/v1/metrics/{query,batch,schema}` as sub-namespaces, plus `/v1/me/*` for customers and `/v1/webhooks/*` for inbound PSP callbacks).
  No public route reads the catalog: a host's server reads it with the Go client and puts products in its
  own pages (`billing.BuyerPrices`). Customer-support permissions
  are `merchant:customer:read` and `merchant:customer:manage` (or their `root:` twins); catalog, config
  and metrics remain separate capabilities. There are no legacy-path aliases.
  No engine route registers a merchant or manages a team, API keys or the merchant directory: those are `server` Go methods and the `openrails` CLI; a hosted product builds its own routes on them, as the standalone console does for a root operator's New merchant (`POST /admin/merchants`, `root:merchants:create`).
- A merchant route acts on the merchant its credential is bound to: its group, the
  merchant declaring its `Issuer` (and, where merchants share one, its tenant among their
  `Tenants`), or an OpenRails object. The request names none; anything else is
  403 `merchant_unresolved`.
- Permissions are OpenRails' own: `billing.Permission` constants, always the full
  `persona:resource:action` (`read`/`manage`), listed by `billing.Permissions()`. Each
  route declares a pair: the gate admits its `merchant:` name in the bound merchant's
  group or its `root:` name in the Authenticator's root scope (`authkit/auth.Root`).
  Hosts build their roles from the constants and pass none; `Mount` fails for a route
  neither of whose names the Authenticator knows. The in-process `Client` checks none.
- OpenRails admin and operator changes never require step-up or a recent sign-in;
  `AuthMerchant` routes must not be `Sensitive`. Their authority is the route's
  permission. AuthKit retains its own recent-sign-in checks for root-group,
  OAuth-client and remote-application mutations; customer and customer-network
  policies are unchanged.
- Wire: lists are `{data, next_cursor}` (cursor only); DELETE answers 204; nulls are
  present; times are RFC 3339 UTC; unknown request fields are refused; error codes
  come from the registry (`billing.ErrorCodes()`); IDs are prefixed (`psp_`, `in_`, …).
- Customer notices: OpenRails tells customers their billing facts through one output: the merchant's `helpers/notify.Publisher` (`notificationinbox.Channels.Publisher`). Each fact that can tell something queues one `openrails.customer_notice` job with it, recording the merchant's readonly posture and the fact's `livemode` (`billingfact.Record`); the job (`messages.Service.Deliver`) decides what every destination is told (not an erased fact or customer, a type the `messages` document turns off, a one-time fact of a readonly merchant or 48 hours old), builds the notice (kind `openrails.<event>`, id `<merchant-id>:` and its subscription's, invoice's or fact's key, sequence the fact's `recorded_at`, data the `helpers/message.Message` without its recipient plus `brand`, the merchant slug, and `livemode`, false for a fact recorded on a test PSP, which direct never emails; no contact, no greeting; keyed fields in `docs/architecture/customer-messages.md`) and hands it on. The publisher routes by the customer's issuer: the merchant document's `notifications` endpoint for that issuer, else its default (signed `helpers/notify/webhook`, in every mode, through `httpx`'s policy), else the embedded host's `Deps.Notifications` when it addresses the customer, else direct (`messages.Service.Direct`, the built-in notifier: a greeted email through `Deps.Email`, a `helpers/message.Sender`, for a case's first fact, with the rate cap and the 48-hour drop, to the address `Deps.Contacts` gives (a `helpers/message.Contacts`, such as AuthKit's `Client.Contacts()`, asked with the merchant and the customer's issuer), else its own `notifier_contacts`, which imports and verified sign-in claims keep only for customers whose notices it sends (a recorded `notifications` change forgets the rest an hour later; erasure marks stay); a customer with no address is held, never dropped; no SMS, OpenRails holds no phone). A host passing `Email` and `UserInfo` passes `Contacts` too (`ErrContactsRequired`). The customer row holds no contact. A customer's erasure writes `customer.erased` to the event log and withdraws their notices at publishing destinations. A merchant several hosts share names each host's endpoint by issuer, never `Deps.Notifications`; hosts sharing one inbox store name it as the default. A refusal raises `notices.refused`. A failing endpoint has one circuit (`notice_circuits`): one notice at a time calls it on backoff to hourly, the one that failed letting another go next, so one bad payload holds back no other; the rest sleep until that call, an hour at most, and wake when it succeeds, the endpoint's configuration changes or the incident closes; `notices.endpoint` is raised at once when it is misconfigured (403, 401 `invalid_signature`, a blocked address, an invalid entry), else after a day, and for a notice held a day for a reason of its own. Only a direct send's failure spends attempts; anything else is held, never given up. OpenRails renders no HTML, keeps no delivery record and imports no User Intelligence (the standalone server neither). A merchant's `event_notices` destination is told its event log moved (`openrails.event_notice`: a signed Standard Webhooks POST naming the log's position, no event data, a burst told once), held while the merchant is read-only; the host then reads on from its cursor. Removing customer email is the owner's call, never a side effect of other work.
- Vocabulary: customer (not payer or user); subject (the native account acted as), invoker (the party actually acting, may be foreign), credential (how it was proven); `canceled`.

## Money
- Stored and computed, every amount is an `int64` of native units: **micros** for USD; every
  currency's scale is in the registry (`GET /v1/config`'s `currencies`; a merchant's own units,
  such as credits or in-game coins, are in `GET /v1/me/config` and never revenue). Not cents.
- On the wire (HTTP JSON, the Go `*Client`, the event log's and webhooks' data, OpenAPI and
  billing-ui) an amount is a major-unit decimal string (`catalog.Decimal`: `"9.99"`, `"0.001"`)
  named `amount` beside a `currency`; never a currency in a field name.
- The decimal lives only at that boundary: the service layer converts with the currency's or
  unit's scale in the merchant's registry (`moneyutil.FormatWire`/`ParseWire`; an unknown code is
  an error, never another scale). Stored JSON (`prices.metered_terms`, `customer_amount`,
  `products.credit_grant`, event log and notification payloads, incident evidence, history) keeps
  native units in its own Go types (`internal/ratecard`, `models.MeteredPrice`, `hostevents.Balance`,
  `models.NotificationData`), never a type carrying `catalog.Decimal`; price ids hash native terms.
  The event log converts at read (`eventlog.WireData`); incident evidence and the change history
  are diagnostic documents served as stored, in native units.
- An amount a person writes (catalog documents, merchant configuration, Vault documents) is major
  units with its currency (`"0.001 USD"`), parsed exactly by `catalog`'s parser.
- Money's record is payments and invoices with their lines' service periods; credit balances
  are `wallets` with their `wallet_grants` and an append-only `wallet_transactions` log; revenue, deferred revenue and credit
  liability are computed on read; OpenRails keeps no general ledger. No FX: money never moves
  between currencies.
- Credit is in a registry currency or a merchant's unit: a closed-loop offset against the
  merchant's own charges, deferred revenue until spent, never withdrawn as cash or transferred.
  Usage draws it first as it posts; the rest is owed in a currency (`receivables`) and the
  wallet's `overdraft` in a unit, which the grants live then or its next grant pay. A price fall
  splits by what paid each fallen period's lines (`invoice_lines.credit`): credit back for what
  credit paid, cash off what is due or refunded for the rest, never one for the other.
- Every provider money boundary has a test pinning the exact value sent on the wire
  (micros, cents or major units), beside a typed conversion.
- Quantities are **micro-units** the same way: an `int64` of millionths of a meter's unit
  (`catalog.Unit` to a unit; a count meter counts an event as one unit), on the wire a decimal
  string; a catalog document writes them in the unit. An event's value is a decimal (JSON number
  or numeric string) read exactly by `catalogrules.Meter.Quantity`, at most 6 places and
  `billing.MaxUsageValue` (2^53 micro-units, the admission store's exact bound) on every path.

## Rails and PSPs
- TERMINOLOGY (frozen): a **rail** is the gateway KIND (nmi/ccbill/stripe/solana — the
  `billing.Rail` enum). A **PSP** (payment service provider) is a merchant's concrete
  ACCOUNT on a rail (e.g. "mobius", "paykings" on nmi): credentials + `account_id` + key
  (`psps.key`). A PSP is NOT the acquiring bank. Solana is the self-custody wallet slot.
- PSP routes are `/v1/psps` (`ListPSPs`, `CreatePSP`, `UpdatePSP`, which also archives), run in process by `server.Server`'s methods of the same names for a hosted product;
  rails are read in `GET /v1/config` (`rails`). Provider callbacks land on
  `/v1/webhooks/{rail}/{account_id}`.
- A table that stores both `rail` and `psp_id` keeps them in agreement by a composite
  foreign key to `psps`.
- A provider-owned subscription is never moved or canceled by OpenRails; it stays on its
  (possibly archived) PSP until it drains.
- Solana subscriptions are engine-owned: its program only authorizes a pull. The
  specialized cranker freezes its accepted agreement before signing, qualifies
  the exact chain receipt, and atomically settles the bill/payment/attempt and
  access period. The generic saved-card collector never admits Solana.
- ALL outbound Stripe HTTP goes through the choke-point client `internal/integrations/stripeapi`
  (readonly mode blocks writes at the transport). It pins the Stripe API version via
  `stripeapi.APIVersion`: ONE const drives the outbound `Stripe-Version` header AND the
  webhook-endpoint registration. Bump it deliberately; don't float.
- ALL NMI HTTP goes through `internal/integrations/nmi`.
- Rails evidence: CI's deterministic NMI and Stripe transports are regression coverage, not
  provider qualification. A sandbox or live run qualifies only the operation exercised; its
  record names posture, request, response and date, never credentials or amounts. A change to
  a rail's wire behaviour is unverified until exercised against the provider again.

## PSP identity
- `billing.psps` is an OPERATOR-DECLARED catalog: `account_id` is the operator's label.
  Before a PSP is armed its credentials are probed (`internal/providerposture`): the
  rail's live/test environment, and on Stripe that the key belongs to the declared
  account (`Mismatched` otherwise). NMI has no such read: nothing ties a Gateway ID to its key.
- A merchant declares a PSP as `psps.<key>: {rail: nmi, environment: live|test|sandbox, account_id: …, settings: …}`
  (`billing.PSPConfig`; `merchants.<slug>.psps.<key>` in a standalone manifest), with
  credentials under `psps.<key>.secrets`. Merchant configuration is that file (read-only)
  or, with `vault.kv_mount`, Vault: one document per object
  (`<scope_prefix>/merchants/<merchant-id>/psps/<key>`); never Postgres.
- Loaded configuration (the server file, the manifest, merchant documents) warns about and
  ignores unknown or retired keys, with an incident naming them; a near-miss of a real key is
  refused ("did you mean"), the document keeping its previous revision. Operator actions
  (catalog apply, the CLI configuration update) and HTTP bodies refuse unknown fields.
- Every saved card has one custodian; a PSP's own vault is a custodian bound to that PSP.
  `charge.MayCharge` decides which PSPs may charge a card, before any provider call.
- Each rail names its account in its own terms (joined with `-` into the internal
  account its id and webhook path use):
  - **NMI** — `gateway_id`, the dashboard **"Gateway ID"**, which IS the merchant account
    id. It is NOT the reseller/ISO, and is NOT fetchable from the `security_key`.
  - **Stripe** — `account_id`, `acct_…`, declared by the operator and checked against the
    key's own account (`GET /v1/account`, `internal/integrations/stripeapi/posture.go`).
  - **CCBill** — `client_accnum` and `client_subacc`, CCBill's own numbers.
  - **Solana** — `treasury`, where every payment lands. Plans are owned by the
    deployment's `solana.crankers`, never by a PSP.
  - Elsewhere the rule is the opposite: **the less a merchant configures, the better**.
    Where an authoritative source exists, derive from it and delete the knob.

## Catalog
- One writer per merchant catalog, its `catalog_source` control: `file` (the default:
  documents apply, the catalog routes refuse writes with `catalog_managed_by_file`) or
  `dashboard` (the routes edit it, each with its `expected_revision`; documents are
  refused with `catalog_managed_by_dashboard`). Switching is an operator action and
  keeps the catalog as it is.
- One document model, `catalog.Application` (`catalog.ParseApplicationYAML`). Applying
  one is an operator action: `Catalog().Apply` (a host's own command),
  `POST /v1/catalog/apply` or `openrails catalog apply FILE`. Startup never applies or
  mutates a catalog; don't add a boot-time apply. A document is the whole catalog:
  each declared object is made to match it whole, undeclared products and price keys
  are archived, and applying it again changes nothing. Objects apply independently,
  each in a savepoint; one that fails is in the receipt's `Failed` and the call
  answers `catalog_apply_failed` carrying the receipt.
- `prices` are OpenRails-owned terms; new card subscriptions always use its billing
  cycle. `provider_prices` mirror existing NMI/Stripe objects and declare CCBill
  FlexForms, read-only. NMI and Stripe catalog objects are never created or edited.
  A recurring price of ours may publish its Solana plan on apply. Entitlements are
  plain strings: the keys of a product's `entitlements_spec`.

## Schema / DB
- SQL is authored in `billing` (`sqlschema.Authored`) and runs there verbatim; any
  other schema is reached by one token-aware rewriter (`internal/sqlschema`) that moves
  schema references only.
- Two hand-written baselines, `internal/migrate/postgres/0001_schema.up.sql` (tables in foreign-key order, each followed by its constraints, indexes and triggers) and the event store's `internal/eventstore/migrations/0001_usage.sql`, are v0.290.0's and never change (owner, 2026-12-05); nor does any migration a release shipped (`contracts released`).
- Databases are no longer rebuilt: every schema change is a new numbered migration, applied in place to tables holding data. PostgreSQL's is `NNNN_<what>.up.sql`, listed in `sqlc.yaml`, its name ending `_contract.up.sql` when it removes what the previous release uses; the event store's is `NNNN_<what>.sql`, each statement safe to run again. A migration converts the rows its change affects; Go still carries no shim or reader of an old shape.
- `api/schema.txt` and `api/clickhouse.txt` come from CI's regenerated-contracts patch, never by hand. CI's `contracts upgrade` proves that the databases the latest release's migrations built, migrated by the branch's, equal a fresh build (pg_dump; the event store's ledger and table definitions); OR-J04-S138 upgrades the baselines holding data.
- The database holds data and its invariants only: tables, CHECKs, foreign and tenant keys,
  non-negative balances and append-only guards. Business logic and derived state (MRR
  history, risk, rollups, totals) are written by Go in the domain transaction, never by
  triggers or SQL functions; the metrics' aggregations stay SQL queries built in Go.
- `New` applies the migrations; the pool it runs with owns every object (another owner is
  the operator's `SET ROLE`). No grants, no runtime role. With `DatabaseConfig.SkipMigrations`
  (`database.skip_migrations`, AuthKit's too) it applies nothing: `migrate.Validate` refuses a
  missing migration or one recorded with other content (`ErrMigrationsRequired`) until
  `Migrate` has run.
- There is NO row-level security: tenant isolation is the explicit `merchant_id` (or
  `psp_id`) predicate on every tenant query, plus composite foreign keys and
  `PRIMARY KEY (merchant_id, id)` on tenant tables.
- Session settings (GUCs) are `openrails.<what the value holds>`: `openrails.merchant_id`
  and `openrails.retention_table`. Never `app.*` (the host's) or the schema name; they are
  string literals the schema rewriter never moves.
- Instants end in `_at`. A surrogate id defaults to `uuidv7()`; `created_at`, `updated_at`
  and a table's own creation instant to `now()`. No other column defaults to a value every
  writer supplies.
- One clock per comparison. A `now()` default is audit metadata: a business comparison takes
  the engine clock (`timeutil.FirstClock`), so every instant it compares is written from the
  writer's clock and passed in, never SQL's `now()`. Leases, claims, River and rate windows
  stay on the database's clock, compared in SQL with `now()`.
- Absent text is NULL, and a CHECK refuses `''`; `''` is stored only as part of a key (`payment_attempts.step`). No `varchar`.
- Text + CHECK, never Postgres enums. SQL lives in sqlc queries, and `sqlc vet` prepares
  every one against PostgreSQL.
- Every table has a retention class (`internal/retention`: permanent, rows, state),
  stated in its table comment; the `retention` package doc lists the periods.
- An external write is a `provider_intents` row, its whole record: what was sent and where,
  who asked, approved or canceled it, its claim (committed before the call) and outcome. A
  collection (card sale, renewal or usage charge, payment page, wallet) is the row naming the
  invoice or checkout session it pays; a page or wallet waits in `requires_action`, which only
  its settlement or expiry moves, and the runner owns every other unfinished status.
  Per-PSP state is `psp_customers` and `psp_refresh_watermarks`. Every bill is an `invoices`
  row (`in_`) with its `invoice_lines` (`il_`), provider-run renewals included; a renewal's
  tries are its `payment_attempts` (`renewal_due_at`); a host charges its own metered price
  with a `running_charges` row.
- A provider fact OpenRails cannot place (an unmapped price, an unlinked customer, an unknown
  charge or subscription) is an item of its cause's incident; fixing the cause places it.
  Nothing acts on an unplaced fact.
- A `payments` row is money that moved: a charge is written in the transaction that learns it
  settled, never before its provider call, and has no status; a reversal's status is `pending`,
  `succeeded` or `failed`. Trying to charge is an operation and declines are its attempts: a
  collection is the `provider_intents` row naming the invoice or checkout session it pays (one
  live per payable), and each PSP answer a `payment_attempts` row; what a charge bought is its
  invoice's lines.
- Spellings matched against stored or provider records keep their old words: NMI's `orderid` and order references, Stripe metadata `order_id`/`order_attempt_id`, intent payload keys, the `waive_order` destructive kind, idempotency and derived-id namespaces, wallet transaction sources (`order`, `order_line`), and the spend scope value `payer` (hashed into spend window keys). Never rename them; River kinds and Go names are free to rename.
- A new table is archived by default: the merchant archive carries every table reachable by foreign key from `merchants` (`internal/merchantarchive/schema.go`) and a restore requires each but `freshTables` empty. Deployment state goes in `excludedTables`, a source-only column in `omittedColumns`; every text value is screened for card numbers and secrets either way.
- Usage is events (`billing.UsageEvent`: `id`, `source`, `customer_id` or `customer_key`, `event_type`, `timestamp`, `properties`), sent in batches to `POST /v1/usage/events` (`Usage().Create`) or by a gate's sync, and stored in ClickHouse (`Deps.ClickHouse`, `internal/eventstore`, its own embedded migrations): raw events for `ClickHouseConfig.EventsKeptDays` (7 by default), then rollups per pricing period, 15-minute history and limit windows. An event's identity is (merchant, source, id), a name-based `event_id`, one event of one customer: a copy sent again by either path counts once per customer while raw events are kept and is answered as its first copy was (the events route, and a sync marked `resend`, look copies up by id); the same id for two customers is a sender error and may count for both. The gate's usage stream is its session (holds, liveness, close, `usage_expired` from `stored_at`), not a numbering. Meters read `properties` (a key or a JSONPath); a sum meter refuses an event without its value. Money stays in PostgreSQL: pending usage is the store's period totals less what postings took (`usage_totals`); a posting (at the end of the pricing period, and into the period's draft before any other movement of the balance) posts usage and running charges together onto the period's usage invoice: each period's total price per price version less what it already billed, as invoice lines and wallet transactions naming the invoice. Intake writes nothing per event to PostgreSQL: an allowance's balance derives from its windows in the store. A running charge's stop posts nothing; the next posting takes it. Whether `Deps.ClickHouse` is set decides usage: without it the event-backed routes (`Route.EventStore`), catalog declarations and settings answer 409 `event_store_required`.
- User-facing records soft-delete: `deleted_at`, and reads filter `deleted_at IS NULL`.
  Hard deletes only for privacy erasure and derived or short-lived rows.
- Abuse state (rate limits, lockouts, captcha, card-testing counts, replay ids) and
  caches (FX rates) live in Redis, or in process memory without Redis; never in Postgres. Destructive-command admissions and holds are the
  deliberate exception (`DestructiveActionLimitsConfig`'s doc).
- The Redis-protocol store is called Redis everywhere (service names, docs, messages),
  whichever compatible server runs it; only the image reference names the server.

## Layer altitude
- A layer earns its existence by doing work at its own altitude. Modules talk to sqlc `gen`
  directly; repo-style wrappers exist only where they carry logic and live IN the owning
  module. Handlers may call `gen` for orchestration-free reads. Never add a wrapper just
  to "complete" a layer.

## Incidents
- Every problem OpenRails sees is an `incidents` row (merchant, or deployment when `merchant_id` is NULL) with its `incident_items`; `internal/incidents` registers every type with its severity, who resolves it and its fix. Raise with `incidents.Raise`, clear items with `incidents.Clear*`; no other writer touches the tables.
- Operators hear of incidents only as notices through `notify.Publisher` (`incidents.Inbox`); OpenRails sends no alert email or webhook. Add a type only when someone acts on it, and merge types that differ only in label.
- A person acts on an incident only through its type's actions (`POST /v1/incidents/{id}/actions/{action}`, `incidents.Spec` names each one's permission pair): each re-checks its facts at the provider first (`incident_facts_moved`), runs its provider work through `provider_intents`, and records who approved it on the item, which clears when that work completes. A correction that adopts what a provider states is applied where it is found and raises no incident; there are no proposals.

## Engineering rules
- Background work scales with activity, not records: watermarks, indexed due work and
  push. No routine sweep over every row.
- No evidence, no action: OpenRails never cancels, revokes or deletes on uncertain data;
  a subscription it cannot confirm is `unverified`, and `unverified` keeps access.
- Libraries never read the environment; only binaries and config loaders do. Environment
  variables are configuration and secrets, never logic gates.
- Every process on one billing database is one replica set, embedded in any host or standalone: it shares that database, its Redis, its event store and each merchant's declared configuration, checked through `billing.replicas` (a disagreement holds the merchant's writes; differing versions only raise an incident). OpenRails owns its River queue, `<billing schema>_river`; hosts keep their own jobs in their own River and never register OpenRails'.
- Every lease, claim and expiry compares against the database's `now()`, never a process clock.

## Trackers (issues)
- The tracker is the separate `open-rails/tracker` repository. OpenRails issues are one
  file each: active `openrails/<id>.md`, parked `openrails/future/<id>.md`, completed
  `openrails/completed/<id>.md`. `openrails/README.md` owns the shared `next_id` counter.
- CONCURRENT-EDIT SAFE: only edit the issue you own and its index entries.
- Standing product rules are in the tracker's `openrails/specs/principles.md`; designs live
  in tracker issues, which are the source of truth.

## Docs
- `docs/` holds the integration guide (`guide.md`, `embedded.md`, `standalone.md`,
  `client.md`), the generated API references and the architecture docs; design history
  lives in the tracker, maintainer internals in Go doc comments on what they describe.
  No tracker ids, no host names. A document names only routes, Go identifiers, tables,
  permissions and error codes that exist.
- `go -C tools run ./contracts docs` (in guards) enforces it: Go and YAML fences equal their
  `// guide:<name>` regions in `examples/` (`-write` refreshes them), references and links
  resolve, and the guide names every handle method, server config key, chart value and
  CLI command, and none that does not exist. `docs/architecture/` gets the link check only.

## Tests
- The suite is `critical/`: named end-to-end scenarios over real PostgreSQL, Redis, Vault and ClickHouse (`OPENRAILS_CRITICAL_DSN`, `_REDIS_URL`, `_VAULT_ADDR`, `_VAULT_TOKEN`, `_CLICKHOUSE_ADDR`, all owned and disposable; each world creates its own PostgreSQL schema and ClickHouse database). The `t.Run` name is the registry: `t.Run("OR-J04-S12/what-it-proves", …)` directly under a Test is scenario OR-J04-S12, at one call site and nowhere else (no table of ids), and the literal `t.Run` names beneath it must each run and pass once. `go -C tools run ./critical next J04` names a new scenario's id, past every origin branch's; `critical scenarios -base REF` lists the ids the checkout adds and removes. `go -C tools run ./critical -case OR-Jxx-Syy` (or `-journey Jxx`) runs a selection against disposable services (`OPENRAILS_CRITICAL_*`); CI runs them all in shards (`-shard K/N`, the test binary prebuilt: `-binary FILE`), and `critical prove` checks the shards' reports together. A `Validate` dispatch with `critical: "J24 OR-J04-S80"` runs only those in CI, on one runner, and qualifies nothing.
- A full run's `Critical coverage` job uploads the shard balance it measured; `go -C tools run ./critical durations -run RUN` writes it to `critical/durations.json` to commit (`durations REPORT...` keeps each test's longest pass among the reports), and `critical shards N` prints the plan it balances. A test whose parent runs past about 3 minutes is split into parents scheduled on their own. A test missing from it weighs its scenarios at the measured seconds per scenario. Each test's measurement also sets its watchdog limit, three times it and at least 2m (10m unmeasured): the runner stops a top-level test past its limit with SIGQUIT, so the log has its goroutine dump, fails it and runs the shard's remaining tests.
- Behaviour is tested by `critical/` scenarios where one earns its keep; no scenario is
  required per change and none has to be shown failing first (owner, 2026-12-05). A change
  sweeps `critical/` for the codes, constants and statuses it changed. Green-in-my-package is not green.
- A world's clock starts at the wall and only moves forward (`advanceTo`, `nextMonthStart`, `nextLocalMidnight`, `nextZoneShift`); a scenario about the past passes past times through the API that takes them. `behindWall(by, reason)` is the one escape, for a store that judges on its own clock. Its fakes read the world's clock.
- Compare meanings: `same` (instants inside values compare as instants), `sameInstant`, `sameMoney`; the `testequal` analyzer refuses testify's `Equal`/`NotEqual`/`Exactly` on a value holding a `time.Time` or on two types, and `go -C tools run ./lint -fix -testequal` rewrites them. Wait with `eventually`, `holds` and `await`, which check on the test's own goroutine: testify's `Eventually` and `Never` return while a check may still run past the test, and the `eventually` analyzer refuses them in `critical/`.
- A test that needs PostgreSQL, Redis, Vault or a fixture process is tagged `integration`, like
  `critical/`; every other test needs nothing outside its process. Every PR with a Go change runs
  `task check:vet` (`go -C tools run ./lint`: go vet and OpenRails' analyzers, each module,
  every build tag) and `task check:unit` (each module's untagged tests).
- CI also runs the shared injected-code scan, `open-rails/helpers`' `injection-scan.yml` pinned by commit; it has no local copy.
- Static checks: `task check:guards`, `go -C tools run ./lint`, `sqlc vet` and `go -C tools run ./contracts`. A lint rule that takes exceptions (`clock`, `connection`, `pull`, `session`, `testequal`) takes them inline, `//openrails:<rule> <reason>` at the end of the line. `go -C tools run ./contracts lint` (in guards) checks the Go API's conventions; it has no baseline left, so any new finding fails. `contracts docs` checks the documentation, `contracts released` that released migrations are unchanged, `contracts upgrade` that they upgrade in place to a fresh build, `contracts sqlc-db` makes the database `sqlc vet` prepares against and `contracts proof -ref REV` proves a migration squash. `go -C server test ./internal/hostconfig -run TestExamples -update` rewrites `.env.example` and `config/merchant.example.yaml`.
