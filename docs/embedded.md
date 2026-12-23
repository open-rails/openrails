# Embedding OpenRails

Embed OpenRails when your Go server should run billing in its own process
(`github.com/open-rails/openrails/embedded`). Your
app owns sign-in, the HTTP server and shutdown; OpenRails owns its schemas in
your PostgreSQL (18 or newer), its River jobs and its routes. Your code calls
the merchant's `*openrails.Client` with no network hop; the [client
guide](client.md) covers every method. [`examples/embedded`](../examples/embedded)
is a complete app; [`examples/own-auth`](../examples/own-auth) runs two
merchants behind the host's own authentication.

## Boot

```go guide:embedded-new
// You, the seller, and your payment processor accounts (PSPs), declared in
// merchant.yaml. It carries PSP credentials: keep it out of version control.
raw, err := os.ReadFile("merchant.yaml")
if err != nil {
	return nil, nil, err
}
merchant, ignored, err := embedded.ParseMerchantDocument(raw)
if err != nil {
	return nil, nil, err // a field that looks like a typo refuses the file
}
for _, field := range ignored {
	log.Printf("merchant.yaml: ignoring a field OpenRails does not read: %s", field)
}

cfg := embedded.Config{
	Database: billing.DatabaseConfig{Schema: "billing"}, // the Postgres schema OpenRails' tables go in
	Merchants: []billing.MerchantDeclaration{{
		MerchantDocument: merchant,
		Issuer:           issuer, // your users, signed in at your AuthKit, are this merchant's customers and staff
	}},
}

// Build the billing engine; it creates or upgrades its own tables. It has no logins
// of its own: your auth guards its routes when you mount them.
bill, err := embedded.New(ctx, cfg, embedded.Deps{
	Postgres: db,            // the same pool your app uses
	UserInfo: ak.UserInfo(), // AuthKit's user lookup: each answer is the user's current email, name and username
})
if err != nil {
	return nil, nil, err
}
// Your merchant's handle: the Go client your own code calls, in process.
id, err := bill.DeclaredMerchant(merchant.Slug)
if err != nil {
	_ = bill.Close(context.WithoutCancel(ctx))
	return nil, nil, err
}
shop, err := bill.Merchant(id)
if err != nil {
	_ = bill.Close(context.WithoutCancel(ctx))
	return nil, nil, err
}
```

`New` does, in order: validate `Config`; migrate the billing and River schemas
under an advisory lock (one replica at a time; a failed migration fails `New`), or with `SkipMigrations` only check them;
provision every declared merchant; start
checking PSP credentials in the background. It starts no workers and never
changes the catalog. Then:

```go guide:embedded-start
// Background work. OpenRails runs its own River workers: rebills, retries of
// failed payments, invoices.
if err := ak.Start(ctx); err != nil {
	return err
}
if err := bill.Start(ctx); err != nil {
	return err
}
```

| Call | Does |
|---|---|
| `Engine.Start(ctx)` | runs OpenRails' own River workers in its queue ([below](#river)). A second `Start` is refused. |
| `Engine.Ready(ctx)` | nil once PostgreSQL and the merchant directory serve and, in a process that called `Start`, OpenRails' River runs. Register it as your readiness check. Budget one connection for its dedicated pool, which uses the connection settings from `Deps.Postgres`. |
| `Engine.Probes()` | named checks of the optional parts, for your supervisor: `openrails_psp_posture`, `openrails_configuration`, `openrails_solana_crankers`, `openrails_job_progress`, `openrails_replicas` |
| `Engine.Close(ctx)` | stops what `Start` started and adds the signals counted so far. Drain your HTTP server first, then close the engine, then your pool; OpenRails never closes `Deps.Postgres`. |

`New` fails only on what it cannot serve without: PostgreSQL and its migrations, an invalid River schema, a test seam beside a live PSP. Anything else is refused alone and the rest serves: an optional setting is turned off, a merchant whose document is invalid is not provisioned, a PSP that does not check is not armed. `openrails_configuration` names what is not served and why; Vault, PSP posture and Redis reconnect in the background.

### Health

```go guide:embedded-health
mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, r *http.Request) {
	if err := bill.Ready(r.Context()); err != nil {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
})
for _, p := range bill.Probes() { // optional parts: report them, never fail on them
	if err := p.Check(ctx); err != nil {
		logger.WarnContext(ctx, "billing degraded", "probe", p.Name, "error", err)
	}
}
```

`openrails_job_progress` fails with no River leader, an overrunning job, or a billing pass that has not finished within a day or left critical work (usage postings, renewals and retries, credit expiry, invoice expiry, usage billing) due since before yesterday (UTC). Every replica reads the same queue, so every replica answers the same. `openrails_replicas` fails while the replicas disagree on what they must share ([replica set](#one-replica-set-per-billing-database)).

## Config

`embedded.Config` is `billing.Config`, plain data: build it in Go or decode it
from your own YAML (its `yaml` tags are the standalone server's keys; durations
are written `24h`). Libraries never read the environment. `New` gives a field
left zero its value in `embedded.DefaultConfig()`, the one table of defaults;
an optional section is on once set.

| Field | Meaning |
|---|---|
| `Database` | `billing.DatabaseConfig`: `Schema` (default `billing`), a plain identifier; OpenRails' River queue is in the schema plus `_river`. `SkipMigrations`: check the schemas and apply nothing ([migrations](#migrations), [River](#river)). |
| `ClickHouse` | `billing.ClickHouseConfig`: `Database`, the event store's ClickHouse database (default `openrails`), a plain identifier ([event store](#event-store)). |
| `Merchants` | The merchants this engine serves ([merchants](#merchants)); code only. |
| `PublicURL` | The external billing prefix without `/v1` (`https://shop.example/billing`), for provider callbacks and billing links. |
| `TrustedProxies` | Your own load-balancer CIDRs; `X-Forwarded-For` is walked right to left past them. Cloudflare's published ranges are built in and trusted too: a request Cloudflare relayed is its `CF-Connecting-IP`, never an `X-Forwarded-For` hop its sender wrote, and only Cloudflare's peers are believed for `CF-IPCountry`. Unset, the socket peer is the client, so every client behind a proxy shares one rate-limit bucket. It also decides the sender address a CCBill webhook is checked against: list only your proxy itself, never a network other workloads share. |
| `CheckoutOrigin` | Needed only to serve OpenRails' own hosted pay page: its separate origin ([checkout page](#checkout-page)). Leave it empty with the embedded checkout or your own card form; pay URLs then answer `pay_url_unavailable`. |
| `RateLimits` | `billing.RateLimitsConfig`, one `*billing.RateLimit` per bucket: `Purchase` (10 a minute), `Payment` (40), `Subscribe` (20), `Webhook` (1200). Nil takes the default; `&billing.RateLimit{}` (`RequestsPerMinute` 0) leaves the bucket unlimited, so a host fronting billing with its own limiter sets every bucket to it. |
| `Captcha` | `billing.CaptchaAccount`: `SiteKey`, `SecretKey`, `Provider` (`turnstile`, `recaptcha-v3`, `hcaptcha`); both keys turn it on. It challenges a subject at 3× a bucket's limit. |
| `Vault` | `KVMount` (merchant configuration in Vault), `ScopePrefix` (default `openrails`), `TransitMount` (Solana signing, default `transit`). The client is `Deps.Vault`, which turns it on. |
| `CardVault`, `HyperSwitch` | The hosted card vault a PSP can store its cards in (`card_vault: platform`) and HyperSwitch ([custody](client.md#merchant-configuration-and-psps)). |
| `Solana` | The deployment's crankers: they publish plans and pull renewals. Without one, Solana rebilling is off. |
| `Network` | `billing.NetworkConfig`: `Enabled` (default `false`) and `Schema` (default `<database.schema>_network`). Off by default; when `true`, migrates the sibling network schema, mounts `/v1/network/*`, and enables `customer_account_mode: "shared"` merchants. |
| `ReadCache` | Overrides how long a handle serves catalog and configuration reads from memory ([caching](client.md#caching)); code only. |

How much OpenRails writes to a merchant's providers and whether its destructive actions run are the merchant's controls, kept in the database: `openrails merchant writes` and `merchant destructive`, run with the engine's database and schema, change them ([merchant controls](standalone.md#merchant-controls)).

A return URL (a pay URL's `success_url` and `cancel_url`, a hosted payment's `return_url`, the Stripe billing portal's return) may name only the origin of `PublicURL`, of the merchant's `Issuer`, or one of its `checkout.embed_origins`. The event log keeps 90 days, and a rotated-out PSP webhook signing secret verifies for 24 hours. Every destructive action, a customer's own cancels and card removals included, counts against the destructive-action breaker's fixed quotas ([destructive holds](client.md#destructive-holds)).

Every process on one billing database is a replica of one service and must agree on the schema, `Merchants`, `RateLimits`, `Captcha`, `TrustedProxies` and the mounted `Routes` ([replica set](#one-replica-set-per-billing-database)).

## Deps

`embedded.Deps` is everything outside the process. OpenRails borrows each one
and closes none.

| Field | Meaning |
|---|---|
| `Postgres` | Required: your `*pgxpool.Pool`, its sessions in UTC (`New` warns about another zone; set `timezone=UTC` in its connection string or as the database's default). Its role owns every object OpenRails creates; another owner is your `SET ROLE`. |
| `PostgresRead` | Optional: a read-only replica `*pgxpool.Pool` of the same database, in UTC. OpenRails routes pure read-only queries (metrics/reporting, dashboards, read-only entitlement checks, and read-only admin listings) through it and falls back to `Postgres` when nil; migrations, River workers and job health checks (`river_leader` is `UNLOGGED` and unreadable on a standby in recovery), transactions, checkout, webhooks, billing mutations, and read-your-own-write paths always use `Postgres`. |
| `PostgresSession` | A direct-connection `*pgxpool.Config` when `Postgres` goes through a transaction pooler ([PgBouncer](#pgbouncer)). |
| `Redis` | Abuse state (rate limits, lockouts, captcha, card-testing declines, spent DPoP proofs) and each NMI account's request pace, shared across instances. Without it each process counts alone: right for one instance. No money path needs Redis. |
| `Vault` | A logged-in `*vaultapi.Client` (`helpers/vault`'s session); you keep it logged in, and `Config.Vault` names its mounts. Until your session's first login sets its token, OpenRails' Vault calls (and so its probes) wait for it, up to 30 seconds after `New`. |
| `ClickHouse` | The event store usage needs, a `driver.Conn` from `github.com/ClickHouse/clickhouse-go/v2` (native protocol). Nil turns usage off ([event store](#event-store)). |
| `Logger` | A `*slog.Logger`; nil is `slog.Default()`, read once in `New`. OpenRails never changes your logger or the default, and never logs secrets, card data or SQL arguments. At info it logs a standing state once per change and a loop's failures as one line; requests log at debug. |
| `UserInfo` | Your directory, for the customer contacts staff read and search: `ak.UserInfo()`, or your own `Get` and `Search`. OpenRails trusts host-supplied directory emails (from `UserInfo` and AuthKit's SCIM `/directory/scim/v2`) as given, while credential token claims require `email_verified`; supply only addresses your directory is willing to message and link (a PSP import links the provider's cards and subscriptions to the customer holding the email). Without it, OpenRails knows only what your import declared and customers' verified token claims; a host without a directory implements `userinfo.Lookup` or runs AuthKit's, whose SCIM endpoint other systems push to ([customers](client.md#customers)). |
| `Notifications` | Your in-process notice destinations: each merchant's channel, the `notify.Publisher` its customer notices are published to for the customers it addresses ([customer notices](#customer-notices)), such as User Intelligence's `inbox.Inbox.Publisher` or `inbox.DirectEmail.Publisher`. |
| `DeploymentNotifications` | Where the deployment's own incidents, and merchants' incidents only it can fix, are told: the inbox producer and a callback resolving live operators' user IDs ([customer notices](#customer-notices)). |
| `Meter` | An OpenTelemetry `metric.MeterProvider` for the deployment's operator: `openrails.signals`, each counted signal's occurrences by `signal`, and `openrails.incidents.open`, open incidents by `type` and `severity` ([signals](architecture/incidents.md#signals-and-rules)). No instrument names a merchant, PSP or customer. Nil reports nothing. |
| `TaxCalculator` | Optional `billing.TaxCalculator` fallback for merchants configured with `tax.mode: "external"` (for example, wrapping Anrok, Sphere, Numeral, or Avalara AvaTax) when no per-merchant Vault `tax_providers/<key>` entry is configured. OpenRails calls `Calculate` synchronously during preview/checkout/invoice/renewal pricing with a bounded timeout and `fallback_on_error` policy, and invokes `Commit` and `Reverse` asynchronously through durable River jobs after invoice finalization, credit notes, voids, and settled refunds. Nil is valid when using `tax.mode: "none"` or per-merchant Vault-backed `tax_providers`. |
| `ShippingCalculator` | Optional `billing.ShippingCalculator` fallback for merchants configured with `shipping.mode: "external"` when no per-merchant Vault `shipping_providers/<key>` entry is configured (otherwise falls through to `ShippingSettings.Webhook` when configured). |
| `Network` | `embedded.NetworkDeps` (`Auth`, `Vault`, `Terms`) for opt-in deployment-global customer profiles when `Config.Network.Enabled` is `true` (`Auth` is required when enabled; ignored when disabled). |
| `CheckoutAssets` | The built payment page (`web/pay`) as an `fs.FS`. |
| `StripeTransport`, `NMITransport`, `BasisTheoryTransport`, `FXTransport`, `Clock` | Test seams; refused beside a live PSP. |
| `ProviderEndpoints` | Test seam: loopback fakes the provider clients reach instead of NMI, Stripe, Solana RPC and CCBill DataLink, and extra CCBill webhook source CIDRs for accounts that move no money. Each URL's host is a loopback IP literal; refused beside a live PSP. |

Direct email delivery goes through User Intelligence's `inbox.NewDirectEmail` wired into `Deps.Notifications` (with helpers' built-in email layout over `helpers/smtp` or your own `message.Sender`); start its outbox worker with `de.Run(ctx)`.

```go guide:embedded-email
transport, err := smtp.New(smtp.Config{Host: "smtp.example.com", Port: 587, Username: user, Password: pass, From: "Shop <billing@shop.example>"})
if err != nil {
	return nil, err
}
sender, err := email.New(email.Config{Transport: transport, Brand: email.Brand{Name: "Shop"}})
if err != nil {
	return nil, err
}
de, err := inbox.NewDirectEmail(inbox.DirectEmailConfig{
	Pool:     db,
	Schema:   "billing_messages",
	Scope:    merchantID.String(),
	System:   "openrails",
	Email:    sender,
	Contacts: contacts,
})
if err != nil {
	return nil, err
}
if err := de.Migrate(ctx); err != nil {
	return nil, err
}
pub, err := de.Publisher(merchantID.String())
if err != nil {
	return nil, err
}
deps.Notifications = embedded.Notifications(pub, merchantID, "*")
```

`Deps` holds no auth: your `Routes.Auth` guards what you mount.

## Event store

Usage needs an event store on ClickHouse: `Deps.ClickHouse`, with `Config.ClickHouse.Database` naming its database. Money stays in PostgreSQL. Whether `Deps.ClickHouse` is set decides what is served; no setting does.

- **With ClickHouse:** usage events (`Usage().Create`, `POST /v1/usage/events`, and the `Gate`'s syncs), metered prices, usage history and usage metrics.
- **With PostgreSQL only:** subscriptions, one-time purchases, checkout with its draft (the cart), entitlements, meters, allowances and strict admissions (`AdmitParams.Strict`), credit packs and balances, running charges, usage invoices (billing what running charges leave owed), customer messages and the books.

Without ClickHouse every usage route stays mounted and answers 409 `event_store_required` once its caller is authenticated, and the `Client`'s methods return the same error (`billing.ErrEventStoreRequired`). `Catalog.Apply` refuses a document declaring metered prices, and `Merchant.Update` refuses the settings only usage reads. A `Gate` over the engine starts, since a strict admission needs no store, and its first sync answers `billing.ErrEventStoreRequired` to every other `Admit`. Metered prices already stored stay dormant: `New` names them in one log line and a `config.invalid` incident. Their configuration is preserved. `GET /v1/config` reports `usage: false`.

`New` creates or upgrades the ClickHouse database as it does PostgreSQL's schemas, and records the store's identity in PostgreSQL when one first attaches. It refuses a ClickHouse with another identity, an empty or different one, under a database that has used one, and refuses to start without ClickHouse while PostgreSQL holds usage the balances have not taken (`billing.ErrEventStoreRequired`, naming the merchants): only the store can post it. You open and close the connection.

A customer's balance holds its usage as pending, in PostgreSQL, at once; usage posts to the balance and is billed on the period's usage invoice at the end of its pricing period, in the billing pass, and earlier into that invoice before a wallet grant's expiry, revocation or refund ([usage](client.md#usage-and-running-charges)). The event store holds what usage was: back it up nightly as you back up PostgreSQL ([backups](standalone.md#backup-and-restore)). While ClickHouse is out of reach, usage events and syncs answer 503 `service_unavailable` and pending usage cannot post (so its customer's grants cannot expire, be revoked or refunded); balances read and move as before.

## Merchants

`Config.Merchants` declares each merchant this engine serves, as
`billing.MerchantDeclaration`: the merchant's document, the `Issuer` whose
sign-ins are its customers and staff, and the `Tenants` of that issuer whose
users they are, where merchants share it.

- **The document** holds the slug, display name, settings, notices, PSPs, custodians and secrets, in the format [client: merchant configuration](client.md#merchant-configuration-and-psps) describes. `ParseMerchantDocument` reads one from YAML or JSON: a stale unknown field is dropped and returned for you to log, while a removed key (`card_vault`, `charge_psps`), a field that nearly spells a key ("did you mean"), or a duplicate field refuses the document. Keep secret values out of the committed file.
- **Slugs** are unique per engine; a duplicate is refused and reported. Each
  declared merchant is created on first boot and keeps its UUID;
  `Engine.DeclaredMerchant(slug)` returns it.
- **Writes.** A merchant is created readonly: OpenRails sends nothing to its providers until writes are turned on. Turn them on once, in your own setup command or admin, with the merchant's `Merchant().UpdateControls` (a `Reason` is recorded with the change; `ActingFor` names the person deciding), never at every boot: an operator's later readonly brake must hold across restarts. A merchant that existed before this default kept its writes on upgrade ([merchant controls](standalone.md#merchant-controls)).

  ```go guide:merchant-writes
  controls, err := shop.Merchant().UpdateControls(ctx, ops.UpdateMerchantControlsParams{
  	Writes: catalog.Value(ops.ProviderWritesFull), // OpenRails may charge, refund and cancel at the PSPs
  	Reason: reason,                                // recorded in the merchant's configuration history
  })
  if err != nil {
  	return err
  }
  _, err = fmt.Fprintf(out, "writes %s, destructive armed %t\n", controls.Writes, controls.DestructiveArmed)
  return err
  ```
- **`Issuer`** binds sign-ins: a request whose credential comes from that
  issuer acts at that merchant ([Boot](#boot) declares one merchant
  for every user of your issuer). Several merchants on one issuer each name
  their `Tenants` (below), or bind through the credential's scope instead
  ([auth](#auth)).
- **Vault.** With `Config.Vault.KVMount`, Vault holds each merchant's
  configuration and staff edit it over HTTP or in the console; the declaration
  then names the slug, `Issuer` and `Tenants` only, and a document beside Vault
  is refused. Without it the document is read at startup and the edit routes
  are not mounted.
- **`Tenants`.** One AuthKit with several user bases signs every tenant's users as one issuer, and its tokens carry the tenant (`auth.Identity.TenantID`). Declare each merchant with that issuer and the UUIDs of the tenants whose users are its customers and staff: a sign-in reaches the merchant that names its tenant, and one of a tenant no merchant names is `403 merchant_unresolved`. `New` refuses a tenant two merchants of one issuer name, and an issuer several merchants declare where one names no tenants. It is configuration, read at `New`: OpenRails stores no tenant and keeps no AuthKit groups. Your `Routes.Auth` keeps other tenants' users off routes bound some other way, as it guards every route.

  ```go guide:embedded-tenants
  merchants := []billing.MerchantDeclaration{
  	{MerchantDocument: shop, Issuer: issuer, Tenants: []string{retail, wholesale}}, // two user bases buy from the shop
  	{MerchantDocument: studio, Issuer: issuer, Tenants: []string{artists}},         // a third from the studio; any other tenant reaches neither
  }
  ```

The catalog has its own lifecycle: `New` never applies one ([catalog](client.md#catalog)).

## Migrations

`New` migrates through your pool, under an advisory lock, before it serves:
one instance migrates, the rest wait. To migrate as a deploy step instead, run
`embedded.Migrate(ctx, pool, cfg.Database)` (or `openrails migrate up`); `New`'s own migration is then a no-op under the same lock. With an event store, also run `embedded.MigrateClickHouse(ctx, pool, conn, cfg.ClickHouse)`, which takes its own advisory lock on `pool`.

With `DatabaseConfig.SkipMigrations`, `New` applies nothing: it checks that every migration of the build is recorded with the build's content, in OpenRails', River's and the event store's ledgers, and is refused with `billing.ErrMigrationsRequired` until `Migrate` (and `MigrateClickHouse`) has run. `Migrate` migrates whatever the field says.

- An older build boots on a schema a newer one migrated (it leaves unknown
  migrations alone), so rolling upgrades work in both directions within v1.
- Released migrations never change: a database that applied a migration whose
  file differs from the build's by even a byte is refused, and nothing is applied.
- Only OpenRails' objects may live in its schemas. From v0.293.0 a release migrates a database and event store an earlier one built in place; one built before v0.293.0 is refused: rebuild it (drop, migrate fresh, import its data again). Before v1 a migration may remove what the previous release used (its name ends `_contract.up.sql`), so that release's replicas can fail until they are replaced.
- 0.290 counts usage quantities in micro-units, and its schema change is in comments only, so the migration accepts a database an earlier build wrote in whole units and reads it a million times too small: rebuild the `billing` schema and the ClickHouse database together before upgrading ([standalone](standalone.md#upgrades-and-migrations)).

## River

River is required, and OpenRails owns its queue: its jobs live in the billing schema plus `_river` (`billing_river`), apart from your own River and AuthKit's. Jobs queue from `New` on, in the same transactions as the billing writes; `Start` runs OpenRails' own client, and from then on `Ready` fails while it is not running. Keep your own jobs in your own River schema. A process that only serves requests need not call `Start`, and is ready without it: what it queues waits for the replicas that do. `openrails_job_progress` fails while no process runs them.

The client works the `billing` (20 workers), `psp_import` (2), `provider_refresh` (4) and `default` (10) queues and rescues a crashed job once it has run past its own timeout and 10 minutes; each worker declares its own timeout. Every kind, queue and schedule: [River jobs](river-jobs.md).

## One replica set per billing database

Every process running OpenRails against one billing database, embedded in any host or standalone, is a replica of one service. Replicas never talk to each other: they coordinate only through that database. There is no primary and no sticky session.

- **One queue.** Every replica's River works the same `<schema>_river`: one leader schedules periodic work (a crashed leader is replaced within about 20 seconds), unique jobs coalesce across replicas, and each job runs on one. The billing pass is unique while it is unfinished; each merchant's due work and each pull are their own unique jobs.
- **The database holds the claims**: River's job claims, row locks and unique indexes, the provider intents' claim, Solana Pay watch leases, idempotency claims, webhook deduplication and charge admission. Every lease, claim and rate window runs on the database's clock, so a replica's own clock never decides whose claim is live; business timestamps, billing schedules and relevance windows use each replica's clock. All replicas share one writable primary; keep every host's clock NTP-synchronized.
- **Shared dependencies.** Every replica uses the same PostgreSQL database and schema, the same Redis (`Deps.Redis`: abuse state and the providers' request pacing) and the same ClickHouse (`Deps.ClickHouse`, or none on every replica), runs the same OpenRails version once deployed and declares the same merchant configuration (a Vault-served configuration agrees by construction; a declared document is compared by the digest of the document as declared, which `ParseMerchantDocument` records and a standalone server records for each entry of its boot manifest, so builds that decode one document differently agree, and so do a standalone server and hosts declaring the same document). A Redis that stops answering costs sharing, not service: each replica counts in memory meanwhile.
- **Checked, not trusted.** Each replica registers in `replicas` and reports these every 15 seconds; its Redis holds an id (`openrails:replica_set:redis`) every replica on it reads, which a flush replaces for all of them and another Redis never shares. While live replicas disagree on Redis, ClickHouse or a merchant's configuration, reported for 5 minutes or more, the provider writes that depend on it wait: the merchant's write posture is readonly (Redis or ClickHouse: every merchant; a merchant's configuration: that merchant), its pages and reads serve, and a critical `replicas.disagree` incident, the `openrails_replicas` probe and the log name what differs. Once the replicas agree, what waited runs. A rolling deploy settles within the 5 minutes. Several replicas with no Redis at all agree, but each keeps its own rate limits, card-testing counts, captcha challenges, lockouts and provider request pacing, so each limit is as many times looser: once two or more have run so for 5 minutes, the deployment's `replicas.disagree` incident (high) names it and holds nothing, until they share one Redis or one replica runs.
- **Versions may differ while hosts deploy one after another.** It raises the `replicas.disagree` incident (high) naming them and holds nothing: a replica takes only the job kinds it knows, so a kind only a newer build has waits, its attempts untouched, for a replica running it. River's leader still rescues and schedules from its own build: a job of a newer kind stuck in a crashed replica is discarded by an older leader, and a periodic pass only a newer build declares runs once one leads.
- **Caches.** A configuration edit through OpenRails reaches every replica at once (`NOTIFY`); one made in Vault directly is reloaded, in the background, by the first use of that merchant 30 seconds or more after its last load, or on restart. A merchant whose configuration a replica refuses in part, from a file too, is reloaded the same way, since its refusal may rest on what the database held then. Replicas starting together declare each PSP and card vault once: a replica whose registration of it meets another's serves the one registered when it declares the same account, and is refused when it declares another under that key. A load that moves a PSP key to another account, or an account to another key, logs a warning and adds the key to the merchant's one `config.psp_key_moved` incident, open until a person resolves it; replicas declaring different accounts under a key move it on each load, and are told as one incident. A handle's cached catalog reads show another replica's edit within a minute ([caching](client.md#caching)).
- **Another copy of the database** (a restore, a clone) is a separate book: it writes nothing to providers until it is armed. `Engine.BookStatus(ctx)` reports whether it is; `Engine.ArmBook(ctx, billing.ArmBookParams{By: name})` arms it (`openrails book arm --by NAME` standalone), recording who states that every other copy is stopped, and runs what the copy held. Two armed copies on the same PSP accounts would collect the same renewal twice. Each Stripe webhook endpoint OpenRails manages carries `openrails_database`, a digest of the cluster, database and schema that manages it; a pass that finds another database's on its PSP's account raises a critical `config.foreign_database` incident and changes none of the account's endpoints. Once only one database uses the account, delete the other's endpoint or clear its `openrails_database` metadata at Stripe; the next pass takes it.
- **Settings.** Replicas also agree on `RateLimits`, `Captcha`, `TrustedProxies` and the mounted `Routes` (a route some replicas lack answers 404 there). `PublicURL` may differ per host: each replica reports its own, a Stripe PSP's webhook endpoint at any live replica's callback is kept, and the first replica to register one uses its own.

Size PostgreSQL `max_connections` for every pool, plus the 4 connections of each replica's claim pool (idempotency and webhook claims), plus each replica's direct sessions:

- **Listeners**, held while the replica runs: River's, and five on a replica running workers (unverified subscriptions, Solana Pay, customer messages, payment protection, MRR risk changes), and on every replica one for configuration edits with Vault configuration.
- **Short session locks**: one while a usage policy write runs, one while a billing import lands, and `New`'s migration pool while it migrates.

A notification only wakes a worker; its table is the record. Each listener reads what it missed on every (re)connect, pings its session every 30 seconds and redials one that died, and each worker's periodic pass covers whatever is still missed.

## PgBouncer

Behind PgBouncer in transaction mode, give `Postgres` the PgBouncer pool in a mode that prepares no statement across round trips, and `PostgresSession` the same database and role through PostgreSQL's direct endpoint:

```go guide:embedded-pgbouncer
pooled, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL")) // PgBouncer, transaction mode
if err != nil {
	return nil, err
}
pooled.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe
pool, err := pgxpool.NewWithConfig(ctx, pooled)
if err != nil {
	return nil, err
}
session, err := pgxpool.ParseConfig(os.Getenv("DATABASE_SESSION_URL")) // direct
if err != nil {
	return nil, err
}
bill, err := embedded.New(ctx, cfg, embedded.Deps{Postgres: pool, PostgresSession: session})
```

`New` refuses a `PostgresSession` beside a pool whose `DefaultQueryExecMode` is not `cache_describe`, `exec` or `simple_protocol`. Nothing OpenRails runs through the pool outlives its transaction: the merchant and every other `openrails.*` setting is set locally in the transaction that uses it, and its locks on the pool are transaction locks. What needs a session dials one from `PostgresSession`: the listeners and short session locks above, and `New`'s migrations. OpenRails' River works through the pool and listens on a direct session. `Migrate` and `MigrateClickHouse` hold session locks: give them a direct pool.

Without `PostgresSession`, `Postgres` reaches PostgreSQL directly or through a session-mode pooler.

## Routes

```go guide:embedded-mount
// Billing. Public, customer (/me) and webhook routes are always mounted.
err = openrailsgin.Mount(r, bill, embedded.Routes{
	Auth:        ak.Authenticator(), // says who a request is; OpenRails decides what to admit
	Prefix:      "/billing",         // the API is served at /billing/v1/*
	RouteGroups: embedded.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true},
})
if err != nil {
	return err
}
```

Mount on the root router so the adapter applies `Prefix` once: `adapters/http`
(`net/http`, Chi) and `adapters/gin` each have `Mount`.
`Engine.Routes(selection)` returns the same routes as `[]Route` (method, path,
handler) for any other router; `openrailsgin.MountRoutes` mounts such a list.

Public (`GET /v1/config`), customer (`/v1/me`) and webhook
(`/v1/webhooks/{rail}/{account_id}`) routes always mount. `Routes.RouteGroups`
adds the rest:

| Group | Routes | For |
|---|---|---|
| `Admin` | `/v1/*` (`Group: Admin`) | customer support |
| `Catalog` | `/v1/*` (`Group: CatalogAdmin`) | catalog reads and edits, price migrations |
| `MerchantConfig` | `/v1/*` (`Group: MerchantConfig`) | configuration, PSPs, imports, incidents, archives |
| `Metrics` | `/v1/*` (`Group: Metrics`) | business metrics and dashboards |
| `Programmatic` | `/v1/*` (`Group: App`) | your backends' application credentials |

A group never mounts without `Auth`, and `Mount` fails for a route neither of
whose permissions `Auth` knows. The mount strips ambient cookies: browsers send
credentials in `Authorization`. Customer and public routes answer any origin
without credentials; staff routes send no CORS headers. In-process `Client`
calls pass through none of this and count against no rate limit. Point each
PSP's webhooks at `{Prefix}/v1/webhooks/{rail}/{account_id}`, or a CCBill PSP's with a webhook token at `{Prefix}/v1/webhooks/ccbill/{account_id}/{token}` ([CCBill](merchant-configuration.md#ccbill)); keep that path out of your own request logs.

## Auth

Embedded, your app's own sign-in is the only one: customers, staff and operators present your app's credential to your mount, and there is no second token and no OpenRails login ([authentication](authentication.md)).

`Routes.Auth` is an `authkit/auth` `Authenticator`: it says who a request is and
whether they hold a permission in a scope; OpenRails decides what to admit and
answers every refusal itself (401 with `WWW-Authenticate`, 403
`permission_required` or `application_required`, 503 when your auth cannot answer).

**With AuthKit**, pass `ak.Authenticator()`. Its sign-in sessions are bound
to the browser's DPoP key (RFC 9449): the browser calls your mount with
auth-ui's `authFetch`, which adds each request's proof, and the proof names the
path the browser called, so mount with `Prefix` rather than behind a stripped
prefix. Build roles from OpenRails' permission constants, so a renamed one fails
your build:

```go guide:embedded-roles
// OpenRails' permissions, by its own names. Held on root, they reach every
// merchant you serve.
perm := func(p billing.Permission) iam.Perm { return rbac.Root.Permission(p.Resource(), p.Action()) }
billingRead, billingManage := perm(billing.RootCustomerRead), perm(billing.RootCustomerManage)
catalogManage, configManage, metricsRead := perm(billing.RootCatalogManage), perm(billing.RootConfigManage), perm(billing.RootMetricsRead)

rbac.Root.Role("support", billingRead, billingManage)
rbac.Root.Role("operator", billingRead, billingManage, catalogManage, configManage, metricsRead)
```

A permission is `persona:resource:action`. Each staff or programmatic route
admits its `merchant:` name held in the bound merchant's scope (with AuthKit, the
group whose id is the merchant's) or its `root:` name in the root scope (every
merchant). Each route's pair is in the [route reference](api/routes.md); the
groups are in [client: credentials](client.md#credentials).

**Your own auth** implements the standard-library `authkit/auth` contracts and
runs no AuthKit ([`examples/own-auth`](../examples/own-auth/auth.go)):

- `Authenticate(r)` reads the credential live: `auth.ErrUnauthenticated` for none
  or unknown, `auth.ErrUnavailable` when your store is down.
- `Identity()` names your issuer, the user's UUID as subject (the customer id), the user as its own invoker, and the credential. Only a `session`, `device_key` or `access_token` credential is the person in person, who pays and takes `Person` actions; any other kind (an API key, a personal access token) is refused there.
- `RootScope` is your all-merchants staff scope; a merchant's scope is the same
  authority with the merchant's id. `BoundScope` is the merchant the credential
  acts at, zero for none (and for a single merchant that declares your issuer).
- `Can(ctx, scope, permission)` answers exactly that permission in exactly that
  scope, live; `KnownPermission` knows `billing.Permissions()`.
- `openrailstest.CheckAuth(t, routes, cases)` checks your implementation against
  this contract in CI.

**Merchant binding.** A request acts at the merchant its credential is bound to,
never one the request names: its `BoundScope`, else the merchant whose `Issuer`
signed it (and names its tenant, when it names tenants), else the OpenRails object it opens (a pay URL, a webhook signature).
A valid credential bound to no live merchant is `403 merchant_unresolved`. With
one merchant, declare your issuer; with several, mint sessions bound to the store
(AuthKit's `MintAccessToken` with `Group`, or your own `BoundScope`).

## Calling the engine

`Engine.Merchant(id)` returns the merchant's `*Client`; `Engine.DeclaredMerchant(slug)` gives a declared merchant's id. The handle acts as the host application at that merchant and holds every permission there: authorize your own request first. Each operation runs its route's checks (the merchant live, its rules, operation limits, the event store) and then calls OpenRails' service directly, with no JSON and no HTTP; its refusal is the `*billing.StatusError` the route would answer. It reads the directory on each call, so a merchant provisioned while running is served at once and a deleted one is `merchant_unresolved`.

- `embedded.ActingFor(client, invoker)` returns a handle whose calls act for a signed-in
  person: the destructive-action breaker and the provider records name them.
- `Client.Uncached()` returns a handle that reads catalog, configuration and
  entitlements live.
- `NewGate(client, deps)` admits usage in process over the same handle
  ([the Gate](client.md#allowances-and-the-gate)).
- `embedded.RedisEntitlementStore(client)` adapts a `go-redis` `redis.UniversalClient`
  to `openrails.EntitlementCheckStore` for remote clients sharing entitlement checks.

### Transactions

`embedded.WithTx(client, tx)` returns a handle whose `UsageSessions.Start` and `UsageSessions.Stop` join `tx`, a transaction from your pool on the engine's database, so a crash leaves both your row and the billing change, or neither; every other call on it is refused:

```go guide:embedded-tx
shop, err := bill.Merchant(merchant)
if err != nil {
	return err
}
tx, err := pool.Begin(ctx)
if err != nil {
	return err
}
defer func() { _ = tx.Rollback(ctx) }()
inTx, err := embedded.WithTx(shop, tx) // UsageSessions().Start and Stop join tx; nothing else runs on it
if err != nil {
	return err
}
if _, err := inTx.UsageSessions().Start(ctx, billing.StartUsageSessionParams{
	Reference: jobID, CustomerID: customer, Currency: "USD", RatePerHour: "3.6",
}); err != nil {
	return err
}
if _, err := tx.Exec(ctx, `INSERT INTO app.jobs (id, customer_id) VALUES ($1, $2)`, jobID, customer); err != nil {
	return err
}
return tx.Commit(ctx)
```

A fact either operation records (a balance crossing, say) is numbered in your
transaction, so it holds the merchant's event log until you commit or roll
back: every other billing transaction of that merchant that records a fact
waits for it. Call these operations last, commit promptly, and run the
transaction at READ COMMITTED; at REPEATABLE READ or SERIALIZABLE it fails with
a serialization error once another fact of the merchant commits after its
snapshot.

### Customer notices

OpenRails hands each customer notice to the merchant's one `notify.Publisher` (`github.com/open-rails/helpers/notify`), which takes it where the customer's issuer says: the endpoint the merchant document's `notifications` names for that issuer, else its default endpoint (a User Intelligence producer route reached over signed HTTP, in any mode: [merchant configuration](merchant-configuration.md)); else your channel in `Deps.Notifications` when it addresses the customer ([customer messages](guide.md#customer-messages)). When neither a document endpoint nor a `Deps.Notifications` channel addresses the customer, delivery completes cleanly as a no-op. A publishing destination decides how the customer hears: full inbox, direct email (`inbox.NewDirectEmail`), or SMS, and owns delivery posture holds (`outbox.DeliveryModeHold`), rate capping, retries, and stale-queue expiry. OpenRails decides what is told at all, the same for every destination: nothing of an erased customer or fact, a type the merchant turns off, or a one-time fact of a readonly merchant. A customer's erasure withdraws the notices its facts made; erase the rest of what you keep of the customer when your event reader sees `customer.erased`. Call `Customers().Delete` before you hard-delete the user. Proceed with the purge once the result is `billing.CustomerErasureCommitted`. A `billing.CustomerErasureHeld` result leaves the account available for retry. If your purge hook runs after soft deletion, pass `billing.DeleteCustomerParams{Emails: verifiedEmails}` with addresses you verified for the subject. OpenRails uses them alongside any directory and kept addresses to capture unmatched import records at admission, even for a customer with no billing row. A failed directory lookup answers `503`. Retry before hard deletion. A fact on a test PSP is published with `livemode: false`, as Stripe marks a test event, for the receiver to decide.

`Deps.Notifications` publishes to your inbox or direct-email outbox through a `notify.Publisher`, such as User Intelligence's (`github.com/open-rails/user-intelligence`): kind `openrails.<event type>`, data the composed message without its recipient or a greeting (`title`, `body`, keyed `fields`, `link`, `locale`, `brand`, the merchant's slug, and `livemode`; the receiver greets the customer from its own contacts: [customer notices](architecture/customer-messages.md#how-it-works)). One publisher may serve every merchant: each notice's id starts with its merchant's ID. A receipt is told once under `<merchant-id>:event:<id>`; a payment problem, a card or authentication request, stopped collection or lost access is the current state under a fixed id, such as `<merchant-id>:subscription:<id>:payment_method_failed`: a later retry updates it in place (its `retries_left` field one fewer, unread again) and it is withdrawn when resolved. Every change is a fact in the merchant's [event log](client.md#events), and a job delivers it after the fact commits, at least once and in any order: each carries its fact's `recorded_at` in microseconds as its sequence, and the inbox ignores one older than the notice's. A publisher that fails is called by one notice at a time, at most hourly, each in turn, until it takes one, while the rest wait for that call; pin a User Intelligence build that sends no `livemode: false` notice before taking OpenRails 0.289; one that refuses it (`notify.ErrInvalid`, `notify.ErrConflict`) raises a `notices.refused` incident. OpenRails keeps no inbox state. While a merchant's writes are readonly, one-time notices are not told; ongoing notices and withdrawals are published to the destination, where User Intelligence holds outbound sends under `outbox.DeliveryModeHold` (via `inbox.DirectEmailConfig.DeliveryModeOf`) until an operator releases them or raises writes.

OpenRails keeps a customer's contact (`billing.customer_contacts`: your import's and, without `UserInfo`, the verified claims of its credential) only while no document endpoint publishes the customer's notices; a merchant whose recorded `notifications` change starts publishing a customer's notices has its kept contacts forgotten an hour later, when every replica serves the change (an erasure's mark stays). Pass User Intelligence `ak.Contacts()` (or your own `message.Contacts`) so it reads each customer's address live from your directory.

`embedded.Notifications(publisher, merchantID, issuers...)` is one merchant's channel: `publisher` is the inbox's producer for that merchant (`inbox.Inbox.Publisher` or `inbox.DirectEmail.Publisher`, writing in its own transaction); a customer's ID is its inbox user ID when it is one of the host's own users or comes from a listed issuer (pass `"*"` to match every issuer). A customer no document endpoint or channel addresses is skipped cleanly.

A merchant several hosts share (one merchant and billing schema, each host an engine with its own issuer and inbox) names each host's receiver in its merchant document by issuer (`notifications.issuers`), not through `Deps.Notifications`: any host's process may run a notice's job, and the customer's issuer picks the same endpoint whichever does. Hosts that share one inbox store, whose shared accounts see the same notices, name its endpoint as the default; their own users (no issuer) all take it.

A channel's `Operators` callback resolves the live inbox user IDs told of the merchant's [incidents](architecture/incidents.md) on each delivery: an incident that needs a person is published to each as a notice (`openrails.incident`) linking to it and naming its actions, and withdrawn when it closes. The operators follow the destination the merchant's own users take: the document's default endpoint, with its `notifications.operators`, else your channel and its `Operators`. `Deps.DeploymentNotifications` does the same for the deployment's own incidents and for merchants' incidents only the deployment can fix. No destination or no operator tells no one; the incident stays on the console.

## Browser configuration

billing-ui reads `GET /v1/config` (public) and `GET /v1/me/config` (the bound
merchant's name and payment setup). A page your server renders can carry both
in its own response, so the browser makes neither request to load:
`Engine.PublicConfig(routes)` and `Engine.CustomerConfig(routes, r)` with the
`Routes` you mount and your own signed-in request, passed to `BillingProvider`
as `config` and `customerConfig`.

## Host customer APIs

A host that keeps its own account relationships (a hosted product linking its
accounts to merchants' customers) reuses OpenRails' customer checks without
OpenRails storing the relationship:

- `Engine.ResolveCustomer(ctx, authority, verified)` returns the `CustomerProof`
  (merchant, customer, stored issuer) the original request proves, binding the
  merchant exactly as `/v1/me` does. It authenticates nothing again, admits only
  a user acting in person and changes nothing; a missing customer is
  `billing.ErrNotFound`.
- `Engine.CustomerRoutes(selection)` returns customer operations under its
  `Prefix`: `Auth` verifies once, and `Resolve` maps the request to one existing
  `CustomerBinding` (return `billing.ErrNotFound` to hide a relationship).
  Covered: config, payments, entitlements, invoices (list, detail, payment
  attempt, pay, confirm), subscriptions (list, detail, cancel, resume, payment
  method), payment methods and agreements. Every mutation asks for a recent
  sign-in (`step_up_required`, RFC 9470); invoice creation is not mapped.

## Checkout page

Your backend creates a checkout session or issues a bill with `pay_url` and redirects the customer to its payment page. Each link pays one document. The page runs payment providers' scripts on a separate origin from the API, the app, the frontend and declared issuers. Without that origin, a request for a hosted pay URL receives `400 pay_url_unavailable`. See the [client guide](client.md#invoices-and-checkout).

Set `Config.CheckoutOrigin` and `Deps.CheckoutAssets`, then route that origin's
requests to `Engine.CheckoutPage()`'s handler ahead of everything else. With Gin:

```go guide:embedded-checkout
origin, page := bill.CheckoutPage()
if page == nil {
	return errors.New("no checkout page: set Config.CheckoutOrigin and Deps.CheckoutAssets")
}
pay, err := openrailsgin.CheckoutOrigin(origin, page)
if err != nil {
	return err
}
router.Use(pay) // before other middleware and routes
router.Use(gin.LoggerWithFormatter(openrailsgin.RedactLog(format)))
```

`openrailsgin.CheckoutOrigin` sends a request whose `Host` is the checkout origin
to the page alone, so no app, sign-in or admin route answers there; forwarded
headers never select it. `RedactLog` logs those requests without query strings
or error details, and `PaymentRequest(c)` tells your own loggers and panic
recovery the same. The assets ship with each release as `openrails-pay-<version>.tar.gz`:
extract it and pass `os.DirFS` of that directory as `Deps.CheckoutAssets`. Two apps sharing one billing database: the one
that does not serve the page sets `CheckoutOrigin` with no assets, only to issue
pay URLs.

## Testing

- `openrailstest/nmimock` and `openrailstest/stripemock` are provider fakes behind `Deps.NMITransport` and `Deps.StripeTransport`, or on loopback behind `Deps.ProviderEndpoints`; `openrailstest.UserInfo` is an in-memory directory. Test seams are refused beside a live PSP.
- `openrailstest.CheckAuth` checks your `Authenticator`.
- Run your tests against a real PostgreSQL 18: `New` migrates a fresh schema in
  seconds.
