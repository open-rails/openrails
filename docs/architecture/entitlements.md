# Entitlements and limits

Entitlements and limits answer what a customer may use and how much. A customer holds a key the merchant grants every customer, its trust tier, or a product a live access window of theirs covers; keys are derived when read. A key that names a declared limit is metered: the customer holds that limit. Declared limits, the prepaid balance and spend caps bound consumption over a period: the Go SDK's gate decides each request on views of where the customer stands, less other gates' usage holds, nothing decided on the server, overshooting by at most a few seconds of other gates' traffic; a strict `Gate.Admit` (`AdmitParams.Strict`) decides a rare action exactly under the customer's lock. A merchant's backend checks keys and limits; staff grant and revoke products; the remote Go SDK caches allowed answers. What usage costs is [usage billing](usage-billing.md).

## Concepts

- **Entitlement key**: a plain string of at most 256 bytes (`syntax.MaxEntitlementKeyBytes`, in `internal/catalogrules/syntax`), granted by products and by the catalog's grants, at most 10,000 per product or grant (`syntax.MaxProductEntitlements`).
- **Catalog grants**: keys the merchant grants without a product (`catalog_grants`, a catalog document's `default_entitlements` and `tier_entitlements`): the row of tier `''` to every customer, one with no `customers` row included; a tier's row to the customers whose effective trust tier, in any currency, is that tier (the default tier always). Like product keys they keep no history.
- **Product keys**: a product's current keys, `products.entitlements`, in byte order. They keep no history: a key added to a product counts for each holder from the start of its window, and a removed key is gone from past and present reads alike. Who changed them and when is the catalog's history (`merchant_config_changes`).
- **Access window**: a customer's `[starts_at, ends_at)` of one product
  (`product_access`) from a `purchase`, `subscription`, `grace` or free `grant`;
  each row is one access grant. It is live when `starts_at <= T < ends_at` (or
  no end), not revoked and not deleted; windows may overlap and reads take their
  union. A window no source dates starts when it is recorded. `granted_ends_at`
  keeps the end the grant gave; a cancellation, reversal or correction narrows
  `ends_at`, and replay matches the granted end. A **held key** is one some live
  window's product grants now, or a catalog grant gives the customer.
- **Seats**: a per-seat window's `quantity`; a check answers the most seats held.
- **`valid_until`**: the next scheduled change that could alter a requested
  answer, null when none.
- **Limit**: a metered limit in `catalog_limits`: its meter, unit, capacity and window, and nothing of who holds it. A customer holds it while it holds the limit's key. On a named meter it is a metered entitlement, unless its reset is `rolling` or `rate`: then it is a rate limit. The `rated-spend` meter caps what usage in its window cost, priced and converted into the limit's currency, exact to the instant at each edge of its window while the raw events are kept. UTC calendar weeks start on Monday and months start on day one.
- **Metered entitlement**: an allowance on a named meter that refills: `capacity` each window of its reset, the balance reset to `capacity`, or with `rollover` the capacity added up to `max_balance`, which caps the entitlement's own balance. Its balance is one `allowance_balances` row per customer and meter, as of `refilled_at`, the start of the window it was last refilled for, and the capacity it was counted against; refills since are computed when it is read or spent, so a customer who never spends one has no row, and its refills count from the window its grant began in (a product's access, else the customer's record). Exact consumptions and synced usage take from it under the customer lock; synced usage counts in the window its admission falls in, and usage admitted before the balance's current window counts toward none. A capacity edit moves an unrefilled balance by the difference. Metered entitlements on one meter share a reset (`allowance_reset_mismatch`), and one with balances keeps its meter, unit and reset, a session's length aside.
- **Line**: a limit that binds the customer. On each named meter the metered entitlement that applies is the largest the customer holds (by capacity, then `max_balance`, then the lowest key): several never add up. When the one that applies changes, the balance settles under the old one until the change (the new grant's start, or the old grant's end) and under the new one after; without rollover it moves by the difference in capacity, at most to the new capacity, so what was used this window stays used. Each rate limit's line is the largest capacity on its meter and reset. Rated-spend limits are restrictions: every one held is a line.
- **Consumption**: units a strict admission (`AdmitParams.Strict`) took of a customer's metered entitlements exactly, one `allowance_log` row per meter, sharing the consumption's id (`csm_`), and counted in its rate limits. Its reversal is a row of the same id that gives the units back while the window they were taken in lasts, never past what a refill leaves the balance.
- **Refill**: a staff command (`ResetCustomerLimit`) refills the metered entitlement that applies on a limit's meter now: to its capacity, or with rollover by one refill; a first-use, session or lifetime window restarts now. It is an `allowance_log` row with its `source_id`. Who refilled it and why is the staff action audit's (`admin_limit_reset`), not a limits table's.
- **Reset kinds**: `fixed` (tiles of `window_seconds` from the subscription start
  or the first use), `billing_period`, `session` (opens at the first use),
  `rolling` (60 buckets), `rate` (refills continuously), `lifetime`. A rated-spend limit resets by the clock or the subscription, never at a first use.
- **`balance`**: the built-in limit per currency, prepaid balance plus credit line (`catalog.BalanceLimit`), never declared: the balance less what is spent for sure (pending usage, running-charge accrual and, prepaid, what is owed) and what other gates' usage holds claim. The credit line is the customer's credit limit (its own, else its billing policy's `outstanding_cap_amount`, else the merchant's usage terms') less what it owes (`MoneyService.usageAdmissionCapacity`).
- **Trust tier**: a customer's effective tier in a currency. It is the higher of the tier staff assign and the tier the customer earns, in the merchant's declared `trust_tiers` order (an assigned tier not declared there ranks highest). Payment writes maintain the earned tier, assigned or not, and the billing pass advances time-dependent tiers. Publishing changed rules starts a generation (`merchants.tier_rules_generation`) and queues `openrails.tier_refresh`, which recomputes the tiers of earlier generations a page per transaction; a write a replica cannot evaluate keeps the last earned tier and queues it too. Admission reads the stored tier. Each rated-spend limit selects the tier in the limit's own currency.
- **Limit window**: where a rate limit or a rated-spend limit counts, placed by the server clock and the customer's subscription: a rate limit's counter in the admission store, a rated-spend window's the priced usage in it.
- **Usage hold**: what keeps long-running work and concurrent gates from overspending a customer. A gate's upper-bound claim on the customer's balance (in its currency) or a declared limit or spend window, for work it admitted and has not settled: tickets open across a sync, at their estimates, and usage a sync left unsettled (`billing.UsageHold`). The server keeps holds in the admission store (`internal/admissionstate`: Redis, or the process's memory on one node), each stream's replaced once its sync commits and lapsing 10 seconds after its last sync. Every other gate's view counts it while its usage stream is live. It resolves into its final amount, possibly zero, when the work settles: the usage takes its place in the same commit and the rest is left again. Each sync replaces its usage stream's holds, and they lapse with the usage stream. Not a destructive hold or a refund reservation.
- **Usage stream**: one reporter's (a gate's or a batch job's) numbered stream of usage (`usage_streams`), one per process: each item carries its number, `settled_through_n` records how far the stream has settled, and a resend of settled items settles nothing again, so each item is taken once. It is live for 10 seconds after its last sync, and its usage holds lapse with it; a later sync makes it live again.
- **View**: where one customer stands on every limit its requests may claim, as
  one sync reads it (`billing.View`); it reserves nothing.

## How it works

**Writing access.** Checkout, subscriptions and free grants open windows through
`EntitlementService.PushAccess`, under `LockAccessTimeline` (the customer's lock,
then an advisory lock per customer and product). A paid duration purchase stacks
after the customer's live paid windows of the product and starts at once, and
the free grant time it overlaps moves after it, so a paid pass never uses up a
comp (`Access.MoveGrantsAfter`): a grant not yet started moves whole; a started
one ends where the purchase begins and its rest is a new grant whose source is
`moved:` and the window's public id (`moved:pa_…`). A free timed grant stacks after every live window. A
subscription period and renewal grace keep their own interval; a replay consults
only its own source.
Free grants are `productaccess.Service.GrantProducts`, all or none, once per
idempotency key. Revocation ends a started window (`revoked_at`) and removes a
future one (`deleted_at`): `RevokeAccess`, `RevokeRefundedPaymentAccess`,
`RevokeSourcesForSubscriptionAsOf`, `BoundSubscriptionAccess`. Ending access
updates the window; who revoked it is its `revoke_access` or `refund`
destructive action. Staff grants and
revocations queue the customer's convergence in the same transaction
(`jobargs.QueueCustomerConverge`). A staff revoke of the customer's last live window records
`premium_ended` in that transaction. The convergence NOTIFY pass sends notices
for grant and purchase ends and payment-reversal revokes; it files
`notify.access_ended.missing` only when a subscription or grace end's notice is
missing.

**Product keys.** `PATCH /v1/catalog/products/{id}` and catalog applications set a product's keys;
an application's `entitlement_replacements` moves a key across every product in
one edit (`ReplaceEntitlement`). A key change advances the product's revision
and is recorded in the catalog's history. Each edit reports the keys added and
removed and how many customers held the product, and queues
`product.entitlements_changed`.

**Catalog grants.** A catalog document's `default_entitlements` and `tier_entitlements` replace the stored list of every customer or of a tier (`catalog_grants`, a `grant` catalog object keyed by the tier, `''` for every customer). A list not yet stored is created; changing a stored one takes the document's `expected_catalog_revision`, else it is a conflict in the receipt. The catalog document carries the lists that are not empty. The configuration history records each list's keys added and removed (`grant` entries, object id `default` or `tier:<tier>`), never the whole list.

**Reading.** Each `EntitlementService.List` call, and the `include_validity`
check, reads one snapshot (`ReadSnapshot`); a `Check` with prefixes makes one
`List` call per page. Exact keys use `CheckDerivedEntitlements`, prefixes
`ListDerivedEntitlementsPage`, the reverse lookup `ListDerivedEntitlementHolders`;
each requires a window live at the instant whose product grants the key now, so a
past `at` reads the windows held then with today's keys. A current exact-key
check with `include_validity` runs `CheckDerivedEntitlementsWithBoundary`, which
adds `evaluated_at` and `valid_until`, the earliest start or end among the
windows of the products granting a requested key. Every read but the reverse lookup also adds the keys the catalog's grants give the customer (`ListGrantedEntitlements`), with no seats and no scheduled end: a past `at` reads today's grants. The reverse lookup lists the holders through products only. `Access.Check` unions the same windows up to `at`.

**SDK cache.** A remote handle with a static `APIKey` caches `Access.Check` by default (`entitlementCheckCache`): a bounded 8 MiB in-process LRU, or Redis when `EntitlementCheckCacheOptions.Redis` is set. Only current exact-key checks use it. It stores each allowed key's answer, never a denial, and answers from the cache only when every requested key is allowed there; otherwise it asks OpenRails for the whole set, with `include_validity`. An entry lives `min(MaxAge, valid_until − evaluated_at)`, timed from before the request was sent; a response naming no merchant (`OpenRails-Bound-Merchant`) is refused, never stored. A check through an `Uncached` handle always asks; its answer replaces allowed entries, drops denied ones and, when it denies a key, advances the scope's generation, so a fill begun before it cannot restore a dropped entry.

**Usage sync.** A gate settles usage and asks for views on a usage sync (`POST /v1/app/usage/sync`, `usagestreams.Syncer.Sync`): one transaction, bounded by `limits.SyncTimeout` (5 s) and a 2 s lock budget, that locks, in one statement, only the customers whose metered entitlements take its usage (one held on the meter, or a stored balance there) or whose failed items it charges. One that cannot take a lock in time, or is chosen to break a deadlock, commits nothing and answers 503. It locks the usage stream (creating it on the first sync), settles all its new usage or none ([usage billing](usage-billing.md)), has the event store take its events and stores `settled_through_n`; once it committed it replaces its usage holds in the admission store. After commit it answers views, limit sets and pricing (`views.go`) in one read-only snapshot. Every settled item is in the store before its sync commits, so a view counts it. A view can briefly count another gate's usage hold and the corresponding usage if a write lands after the PostgreSQL snapshot: holds are read in it before the store's totals, so a settling hold counts at worst twice, never neither. Views read usage only through `usagestreams.UsageReader`.

**Limits.** A customer holds the limits whose keys it holds: `ListCustomersHeldLimits` reads, for many customers at once, the grants of every customer and its tiers and the keys of the products its live windows cover, and `limits.Customer` chooses its lines in Go. A sync's intake reads its customers' grants, tiers, stored balances and the subscriptions its windows tile from (`ListLimitSubscriptionAnchors`) once each, with the pricing periods of the accounts it opens, never once a customer. A tier grant of a rated-spend limit binds the customer's tier in the limit's currency, and of a named-meter limit, which has no currency, its tier in any currency (the default tier always), alike in `Gate.Admit`, `Gate.Limits` and the views. A request takes from the balance and its lines that measure it; a request of an event type some named-meter limit counts, from a customer holding no line on that meter, is refused `allowance_not_granted`. Every line subtracts live usage holds; the balance also subtracts pending usage and accrual. Usage counts in the window active at `admitted_at`. A metered entitlement takes a sync's units from its balance in the sync's own transaction, under the customer lock, in admission order; gates decide on that balance less live holds, so usage within the sync lag may overrun it below zero (a refill without rollover clears that, one with rollover carries it). Rated spend is what the usage that occurred in the window cost (`MoneyService.RatedSpend`), converted into the limit's currency at the current rate when it is read; an unavailable FX quote fails the read, never the capture, which prices nothing (OR-J24-S42). History prices whole quarter hours, and a quarter hour one of the window's edges falls inside is priced from its raw events span by span, so a window shorter than a quarter hour starts and ends at its instants; an edge older than the raw events (`clickhouse.events_kept_days`) falls back to its quarter hour's start. A rolling limit's window reaches back from now, and a rate limit's level drains its buckets' spend at capacity per window (OR-J23-S75). A rolling or rate limit on a named meter is a rate limit: a counter in the admission store (a rolling limit's buckets, expiring after its window; a rate limit's level, draining at capacity per window) that intake adds a sync's units to once it commits, and a strict admission its own; the event store keeps no rows of it (OR-J23-S79). Sums saturate at the int64 bound. A usage item above `limits.MaxUnits` (2^53) is refused, and a usage hold above it claims that amount. Every writer of an allowance balance takes the customer's spend lock (`LockCustomerForSpend`). A sync can refuse an individual view through `refused_views`.

**Exact consumption.** A strict admission (`AdmitParams.Strict`, `POST /v1/app/consumptions`) takes the units its usage counts on each meter reading its event type, all or none, for an action rare enough to decide one at a time, such as a vote. In one transaction it makes and locks the customer's row (`LockCustomerForSpend`, the lock synced usage, refills and other consumptions take), answers a retry of the customer's `Idempotency-Key`, and reads each of the customer's lines on the meter: the metered entitlement's balance, its rate limits' counters and live gates' usage holds. A line the units do not fit refuses `limit_reached` with its reset, and a customer holding no line on the meter `allowance_not_granted`: a verdict in the answer's `refusal`, taking nothing. Otherwise each meter's balance is taken from and logged (`allowance_log`), and its rate limits count the units once the transaction commits. A meter a metered price prices is `meter_priced`: its usage is the gate's. `POST /v1/app/consumptions/{id}/reverse` logs the reversal in a transaction of its own, giving the units back to each balance whose window they were taken in still lasts, then reads the lines. Meters, limits, grants, balances and consumptions need no event store: without one, a strict `Gate.Admit`, `Gate.Limits`, `/v1/me/limits`, `POST /v1/admin/customers/{customer_id}/limit-resets`, `PUT /v1/catalog/limits/{key}` and `PUT /v1/catalog/meters/{key}` work on PostgreSQL alone; usage reporting, the gate and metered prices need the store.

**Unpriced usage.** A meter needs no price. A view's pricing names an event type a declared meter reads and no metered price prices in any currency (`ViewPricing.Unpriced`): the gate admits such a request at zero without its balance and rated-spend lines, and intake bills nothing for it. One priced only in another currency, or one no meter reads (a mistyped event type), is still `usage_not_priced`.

**Holds and the bound.** Gates decide locally, so what one admits reaches the others only through syncs. An active gate syncs every second (`limits.SyncInterval`): it reports its settled usage and its usage holds and reads fresh views. A view's balance line states the balance (`capacity`), what is spent for sure (`used`), what other live gates hold (`held`) and what is left (`remaining`); a declared limit's line states the same in its window. The gate admits against `remaining` (plus the credit line, for the balance) less what it holds itself. A ticket is held from its gate's second sync after admission, so requests that end within a sync write nothing, and a long job is held until its usage settles. Spending past a line is therefore bounded by what the other gates admit before their holds reach the deciding gate's view, about four sync intervals of their new admissions, plus one request per gate and usage above its estimate, however long the jobs run. The balance's floor still applies: a gate refuses past the credit line (zero when prepaid), and usage that settles past it posts as owed. A usage stream that lapses (10 s without a sync) releases its holds.

**The gate.** `openrails.NewGate` keeps one usage stream for its life and a view of each customer it serves (`gate_view.go`). A warm decision prices the request (named units by the view's counts, money at its `PriceBound`s) and takes it from every limit of its set or none, against the view less what the gate itself holds (open tickets and unsettled usage), with no I/O. Nothing is decided on the server: near a limit, the balance included, what other gates admit before the next views may take it past its line, within the bound above. Tickets open across a sync, and usage it does not carry, are reported as usage holds on the balance and each limit; what a sync carried but had no time to settle, the next carries at once. A sync answering requests that wait for their first view carries no usage unless a full batch is queued, leaving it to the next, so a first decision does not wait on the event store's insert. A view older than two syncs decides one request until a sync answers; with OpenRails unreachable a view answered when the outage began keeps deciding within the gate's share (remaining under the request's policy, less running charges since, ÷ live usage streams). A view holding anything is never dropped. An idle gate stops syncing. Captured usage goes on the next sync, stored first by `GateDeps.Outbox`. With `GateDeps.Redis`, the host's own Redis, an app's gates share their views (`internal/gateview`): a line's window is one hash holding the freshest answer's standing (with its `AsOf`, drain and a rate limit's level) and, per live usage stream, its hold and a lease, timed by Redis's clock. Each sync names the app's other live streams as `SyncUsageParams.Peers` (from their leases in that Redis), and its views leave out every app stream's holds, so a line's room is its standing, drained or refilled since its answer, less every live hold, each counted once. A request's lines in their answered windows are decided together in one Lua call, all or none; a claim carries the gate's own answer, which becomes the standing when it is newer. Each sync publishes its answers (the newest wins; an older one's settled usage still leaves its hold) and the usage it settled out of its hold; that usage stays held until its publish lands. A rewrite sets the stream's holds outright, alone (admissions, flushes and publishes share a read lock it takes for itself), after Redis was out of reach or lost its scripts, and every five seconds, which sets right whatever Redis lost or a call of unknown outcome left. While OpenRails is unreachable a gate spends its own share as before; while the Redis is, it names no peers and decides on its own view. A request whose context ends is not decided. A view's `AsOf` is when its read began, after the sync committed. The bound: another replica's settled usage reaches this one's standing within about a second (OR-J23-S86 to S96).

## Interfaces

- **Check**: `Access.Check`, past the cache through `Client.Uncached` (`POST /v1/app/entitlements/check`, `merchant:entitlements:read`): up to 100 keys (`billing.MaxEntitlementChecks`) and 10 prefixes at one instant. Cache: `EntitlementCheckCacheOptions{MaxAge, Disabled, Redis}` on `RemoteOptions`, `DefaultEntitlementCheckMaxAge` (2 minutes); see [backend](../client.md#caching).
- **Gate**: `openrails.NewGate(client, GateDeps{Outbox, Redis, RedisPrefix})`; `Gate.Admit`, `Record`, `Gate.Limits`, `Flush`, `Close`; `Ticket.Capture`, `Release`, `Refusal`; `UsageOutbox`; `ErrUnavailable` ([the gate](../client.md#limits-and-the-gate)).
- **Limits** (`merchant:usage:manage`, reads `merchant:usage:read`): `POST /v1/app/usage/sync`; strict `Gate.Admit` (`POST /v1/app/consumptions`, `Idempotency-Key`), `POST /v1/app/consumptions/{id}/reverse`; `Gate.Limits` (`GET /v1/app/limits`, with each line's `meter`). None but `POST /v1/app/usage/sync` needs the event store.
- **Staff** (`merchant:customer:read`, `merchant:customer:manage`):
  `Access.List` (`GET /v1/admin/entitlements`), `Access.ListGrants`,
  `Access.Grant` (`GET`/`POST /v1/admin/product-access`),
  `Access.Revoke` (`POST /v1/admin/product-access/{id}/revoke`),
  `GET /v1/admin/customers/{customer_id}/access-tenure` (in Go, `Access.Check` with `Tenure`);
  `Customers.Update` (`credit_limits`, `billing_policy`);
  `POST /v1/admin/customers/{customer_id}/limit-resets`.
- **Customer**: `GET /v1/me/entitlements`, `/v1/me/access-tenure`, `/v1/me/limits`.
- **Catalog, metrics and events**: a product's `entitlements`, an application's
  `entitlement_replacements`, `default_entitlements` and `tier_entitlements`; `GET /v1/catalog/limits`, `GET /v1/catalog/limits/{key}`, `PUT /v1/catalog/limits/{key}`
  (`PUT /v1/catalog/limits/{key}`);
  `product.entitlements_changed` (`billing.ProductEntitlementsChangedEvent`),
  `balance.low`, `balance.depleted`. Guide:
  [entitlements follow the product](../client.md#entitlements-and-access).
- **Configuration**: merchant `billing_policies`
  ([spend limits](../client.md#limits-and-the-gate)).

## Guarantees

### 1. Exactly-once provider calls
Does not apply: entitlements and limits call no provider; the payments and subscriptions that open or close windows are made by [invoices and checkout](invoices.md), [subscriptions](subscriptions.md) and [refunds](refunds.md).

### 2. Agreement with providers
Limits and usage streams come from the merchant's backend, not a provider. Access
follows what OpenRails recorded of a provider, never a guess. A refund that
revokes access does so in the transaction that records the refund; canceling a
subscription's recurrence never shortens a paid period; an uncertain or
`unverified` subscription keeps its access. Repair rechecks recorded evidence and
never reopens access a recorded revocation ended: a revoked or removed window
is that record.
Checks:
- `internal/intents/refund.go` calls `RevokeRefundedPaymentAccess` with the
  refund's transaction (`txDB`).
- `lifecycle.EndAccess` revokes only renewal grace unless the effect sets
  `Revoke` (`internal/modules/subscriptions/effects.go`).
- OR-J27-S05 and OR-J27-S08 cover closure, repair and uncertain state.

### 3. Exact money
Access windows and keys carry no amounts; credit lots (`credit_lots`) belong to [Credits](credits.md). Usage holds and limit windows are `int64` native units of one currency each. The one FX use converts a spend window's cap declared in another currency to the request's (`SpendgatePolicyLoader.convert`): a cap, never a ledger amount.
Checks:
- No `fx` import in `internal/modules/usagestreams` or `internal/modules/limits`.

### 4. Access control and tenant isolation
The check route needs `merchant:entitlements:read` (or `root:entitlements:read`);
usage stream and limit routes the `merchant:usage:manage` or
`merchant:usage:read` pair; resets `merchant:customer:manage`. Usage syncs
and views obey the credential's customer scope (`Syncer.Allows`), refusing
`service_credential_customer_scope_denied`; a sync refuses that item alone and
never locks the customer. `/v1/me` routes act as the signed-in customer. Every
query names `merchant_id`; `product_access` references its customer by
`(merchant_id, customer_id)`, and a stream id is per merchant
(`PRIMARY KEY (merchant_id, id)`). The SDK cache's scope hashes the base URL,
merchant, API key, customer and `MaxAge`, so another key, merchant or stricter
`MaxAge` never reuses an entry, and token credentials never cache.
Checks:
- `POST /v1/app/entitlements/check` in `internal/http/routes/entitlements.go` declares
  `Permission: needEntitlements`; the handler calls `Service.CheckEntitlements`.
- Each `/v1/app` route in `internal/http/routes/limits.go` and `metering.go` has a `Permission` pair; `POST /v1/admin/customers/{customer_id}/limit-resets` is `Group: Admin, Level: LevelUpdate`.
- `syncRun.checkItem`, `checkView` and `replaceHolds` apply `Syncer.Allows`.
- `entitlementCacheScopeOf` (`entitlement_check_cache.go`) and `newRemoteHandle`
  (`remote.go`), which enables the cache only for an `APIKey`.
- Every query in `internal/db/queries/entitlement_checks.sql`, `product_access.sql`, `limits.sql`, `allowances.sql` and `usage_streams.sql`, advisory locks aside, filters on `merchant_id`.
- OR-J27-S13: a key without `merchant:entitlements:read` is refused, and another
  merchant's key never sees a cached answer. OR-J23-S11 and OR-J24-S03 keep limit
  reads, resets and refusals in their merchant.
- `TestEntitlementCheckCacheRequiresMetadataAndScope`: an answer without
  `evaluated_at` is not cached, and one naming no merchant is refused.

### 5. Contracts match the code
Their types are in `api/go.txt`, the routes in the route catalog and `api/openapi.json`, the tables in `api/schema.txt`. `include_validity` was added to the request; a server older than the SDK refuses it with `unknown_field`, so the server is deployed first. The in-process `Client` has no entitlement cache and always answers live; a remote client answers alike except that a revocation, a removed key or a seat change can show up to `MaxAge` late, unless the check goes through an `Uncached` handle. `NewGate` takes a remote or in-process `*Client`, never one made with `ActingFor`: the in-process client runs each route's gate and then the service its handler calls, and the gate prices named units with the server's own `limits` code. Before v1.0.0 a release may still break them: `0003_usage_limits` dropped `admission_operations`, and `0044_drop_request_holds` the request-hold API with `limit_holds` and `limit_hold_parts`.
Checks:
- `go -C tools run ./contracts` leaves the snapshots unchanged.
- `cacheableEntitlementKeys` sends checks with `at`, prefixes or invalid keys to
  the server, so validation answers alike.
- OR-J23-S19: remote and embedded gates decide alike, warm without I/O.
- `pricing` (`gate_cost.go`) builds on `limits.Meter` and `limits.Definition`.
- A `Client.WithTx` handle runs only `Charges.Start` and `Charges.Stop`.
- `TestGateAdmitsUnpricedEventsAtZero` (`gate_test.go`): an unpriced request is admitted past a spent balance, and one priced only in another currency is `usage_not_priced`.

### 6. Data lifecycle
A product's keys live on its permanent row; `product_access` is state and keeps revoked and removed windows. `allowance_balances` is state, one row per customer and meter, gone with the customer; `allowance_log` keeps exact changes 90 days, a consumption's replay and reversal horizon; `usage_streams` 61 days; the limit catalog and `catalog_grants` are state. A changed limit takes effect at a balance's next read or spend, which settles it under the old declaration first. An archive carries the balances and the log, and refuses live usage streams, judging each on the business clock; a merchant purge deletes both.
Checks:
- The table comments and `internal/retention/tables.go` agree on each class.
- Outside the gated merchant purge (`PurgeMerchantRowsProductAccess`), no query
  deletes `product_access` rows: revocation sets `revoked_at` or `deleted_at`.
- No table is partitioned (`TestTablesMatchSchema`).
- `DeleteAllowanceLogBefore` (`internal/db/queries/retention.sql`) is the cleanup job's only delete of `allowance_log` besides `PurgeMerchantRowsAllowanceLog`.
- OR-J31-S14 moves allowance balances in archives; OR-J31-S25 lets a stream lapsed on the business clock through; OR-J29-S08 ages out usage streams.
- OR-J23-S81: reads write nothing; a customer's first spend stores one balance.

### 7. Work scales with activity
No job projects or expires keys or usage holds, and no table caches keys: they are derived on every read from indexes (`products_entitlements_idx`, a GIN index on `products.entitlements`; `catalog_grants_entitlements_idx` on `catalog_grants.entitlements`; `product_access_customer_idx`, `product_access_product_idx`), a window ends by its own `ends_at`, and usage holds expire by time (`StreamLiveSince`). An exact check probes the products granting each key, then the customer's windows of each; a prefix read walks the customer's live windows once, seats included (`product_access_customer_idx`), then each held product's row (`products_pkey`) and its keys. Derived reads use custom plans (`plan_cache_mode`), so a customer with three products and one with thousands are each planned for their size. A customer's held limits are read from its live windows (`product_access_customer_idx`) and the grants of every customer and its tiers; an allowance read or spend reads its customer's balances (`allowance_balances_pkey`), and a consumption's replay its key's rows (`allowance_log_idempotency_key`). A staff grant or revocation queues one customer's convergence; a view carries each window's next, so a window that closes for every customer sends no request to the server.
Checks:
- `internal/river` has no job that reads `product_access` or
  `products.entitlements` for expiry, and none but retention scans `allowance_log`
  or `usage_streams` across customers; no job refills an allowance; a balance check uses committed pending usage and the current deduction.
- OR-J27-S16: for a customer holding 10,000 of 40,000 products, exact checks start from `products_entitlements_idx`, a prefix page touches at most 5 blocks per held product, and no read scans a table.
- OR-J24-S34, OR-J24-S70: a sync settles all its new items or none, up to 10,000 or 4 MiB of them, so a backlog settles in a few syncs, every item once.

### 8. Abuse protection
Limits are themselves the consumption limit: views bound spend and units before work starts, and `Gate.Admit` takes nothing past a line; a delegated invoker cannot spend (`delegated_spend_not_allowed`) and is cut off past its wasted-spend limit (`failure_rate_limited`). The check and sync routes take application credentials and bound each request (100 keys, 10 prefixes and `prefix_limit` up to 10,000; `billing.MaxSyncUsageItems`, `MaxSyncViews`). `middleware.AdminOperationGrant` meters each invoker by item: one full batch (`billing.MaxBatchItems`, 100 grants) a minute, shared by `Customers.Update`, `POST /v1/admin/customers/{customer_id}/limit-resets`, `Customers.Credit` and `Access.Grant`; going over locks the invoker out for an hour. An application acting as itself is not metered. `/v1/me/entitlements` and `/v1/me/limits` take no OpenRails rate limit; the proxy owns a generic ceiling ([limits](../standalone.md#abuse-limits)). SDK Redis calls wait at most 25 ms (lookups and fills) or 250 ms (a live denial's eviction), at most 64 outstanding each, so a slow Redis falls back to OpenRails.
Checks:
- `ValidateCheck` (`internal/modules/entitlements/resource_checks.go`) refuses an oversize or malformed check before any read; `validate` (`internal/modules/usagestreams/sync.go`) an oversize sync before any I/O.
- The `POST /v1/admin/product-access` and `POST /v1/admin/customers/{customer_id}/limit-resets` routes set
  `Limit: middleware.AdminOperationGrant`.
- `TestEntitlementRedisBudgetLimitsOutstandingWork` bounds outstanding Redis work.
- OR-J23-S17 refuses a delegated invoker, who takes nothing.

### 9. Destructive-action safeguards
Revoking a window is a `revoke_access` destructive command
(`productaccess.Service.RevokeProductAccessAsOf`, `destructive.RunLocal`), run
under the customer's lock; the window keeps its row and reason. A free grant
records its actor and reason (`product_access_grant_attribution_check`). Changing or
replacing a product's keys, or changing an existing limit (`limitEditPlan` for
`PUT /v1/catalog/limits/{key}`, `applicationAdmissionPlan` for a document), is a `catalog_change`
command, recorded in the catalog's history, and a new limit is additive.
`POST /v1/admin/customers/{customer_id}/limit-resets` refills the metered entitlement that applies on the limit's meter now, and names its reason. The customer keeps its grants and live usage holds. `POST /v1/app/consumptions/{id}/reverse` only reverses a consumption. The refill's log row makes a repeated `source_id` replay the same operation.
Checks:
- `RevokeProductAccessAsOf` builds its command with `destructive.RevokeAccess`.
- `substantiveCatalogField` (`internal/service/catalog_admission.go`) treats every
  product field except `display_name` and `description` as substantive.
- `limitEditPlan` (`internal/service/catalog_limits.go`) names a changed limit as
  a target of the catalog admission.
- OR-J27-S02: revoking one source keeps another.

## Tests

Critical journeys, over real PostgreSQL, Redis and Vault:
- **J27**, entitlements: OR-J27-S01 to S04 (window union, revocation, boundaries, archive and refund), S05, S06 and S08 (subscription closure and repair), S10 to S12 and S25 (imported grants), S13 and S14 (the SDK cache: scoped allowed keys, cutoff, Redis sharing, live denial, a purchase seen at once), S16 (read plans at 10,000 held products), S22 (a product's keys follow it through every window: a key added later, a removed key, a replaced key), S19 and S21 (a paid pass starts at once and moves the comp time it overlaps after it).
- **J60**, imported access: OR-J60-S25 (a window no source dates starts when it is recorded, and its grant states that start).
- **J27**, grants: OR-J27-S23 (checks answer keys granted to every customer and to a trust tier, and the history records their changes).
- **J23**, allowances: OR-J23-S60 (a default allowance for every customer, one with no customers row included), S61 (a product's larger grant replaces it, both read one used count, and a limit declared mid-week starts at that count), S62 (a weekly reset at Monday 00:00 UTC), S63 (exactly 10 of 40 concurrent consumptions), S64 (reversal within its week, never past a staff refill, and replay, `idempotency_key_reused`, `consumption_not_found`, consumptions and reversals decided without the event store), S65 (a gate's unpriced vote billed nothing and taken from the balance a consumption spends; `meter_priced` for a priced meter), S66 (restrictions stack, and a meter's allowance and rate limit both bind), S67 (allowances without an event store), S80 (rollover up to `max_balance`), S81 (an idle customer writes nothing; a first vote stores one balance), S82 (two allowances on one meter never add up or both bind), S83 (an idle rollover allowance banks its refills from its grant), S84 (a plan change settles each plan's refills from the change, a mid-week downgrade included), S85 (a sync racing exact consumptions takes every use once).
- **J23**, limits and the gate: OR-J23-S04, S05 (a host transaction), S07 to S18 (declarations, capacity, windows, overruns, spend caps, refills), S51 (upgrades and refills in a calendar week), S19 to S22, S24, S27, S37, S38, S40, S41 (the gate: lost replies, outbox, closing, usage holds, the bound, offline shares and resends, idle stop, window resets), S69 to S73 (balance holds: another gate's available balance, a refusal past it, a hold settling lower, a lapsed usage stream, two gates racing long jobs within the bound), S33 (a window in the policy's `policy_currency`), S35 (a limit counting two meters by weight), S36 (a field a limit does not take refused), S42 (one policy's cap on what is owed and its spend window, and a customer's own credit limit over the cap).
- **J24**, usage streams and views: OR-J24-S03, S14, S16, S18 to S20, S23 to S27, S29, S31 to S34, S37, S38, S42, S43, S45 (usage stream lifetime, views, limit sets, admission windows, bounded syncs, view refusals, lock order), S51 and S91 (every reset kind's window, and the balances stored), S33 and S92 (lapsed grants), S121 (a sync locks only the customers its entitlements take from), S93 (the sync's wire names).
- Also OR-J22-S06 and OR-J22-S50 (lapsed credit), OR-J29-S08, OR-J31-S14.

Other tests: `entitlement_check_cache_test.go` drives the cache against a test
server (defaults, allowed keys only, live eviction, an in-flight fill refused
after a live denial, relative lifetime, Redis budgets); `gate_test.go` drives the
gate against a scripted server.

Gaps:
- No scenario reads keys through `GET /v1/me/entitlements`; OR-J01-S02 only
  checks that it refuses a missing credential.
- An `Uncached` check with `at` or prefixes leaves cached entries as they were.
- OR-J23-S33 exercises one rated-spend quota across currencies; OR-J23-S75 a session, a rate limit's drain and a window shorter than a quarter hour.
- `TestTablesMatchSchema` holds `retention.Tables` to the schema.
