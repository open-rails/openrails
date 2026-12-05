# Entitlements and allowances

Entitlements and allowances answer what a customer may use and how much. A customer holds a key the merchant grants every customer, its trust tier, or a product a live access window of theirs covers; keys are derived when read, and are boolean. Every customer gets each declared allowance's amount, raised by its levels for a trust tier or a held key. Declared allowances, the prepaid balance and spend caps bound consumption over a period: the Go SDK's gate decides each request on views of where the customer stands, less other gates' usage holds, nothing decided on the server, overshooting by at most a few seconds of other gates' traffic; a strict `Gate.Admit` (`AdmitParams.Strict`) decides a rare action exactly under the customer's lock. A merchant's backend checks keys and allowances; staff grant and revoke products; the remote Go SDK caches allowed answers. What usage costs is [usage billing](usage-billing.md).

## Concepts

- **Entitlement key**: a plain string of at most 256 bytes (`syntax.MaxEntitlementKeyBytes`, in `internal/catalogrules/syntax`), granted by products and by the catalog's grants, at most 10,000 per product or grant (`syntax.MaxProductEntitlements`).
- **Catalog grants**: keys the merchant grants without a product (`catalog_grants`, a catalog document's `default_entitlements` and `tier_entitlements`): the row of tier `''` to every customer, one with no `customers` row included; a tier's row to the customers whose effective trust tier, in any currency, is that tier (the default tier always). Each revision is kept (`catalog_grant_versions`, from when it was written), and each change to a customer's assigned or earned tier (`tier_changes`): billing judges an allowance with `overage: charge` by the grants and tiers in force at each use ([usage billing](usage-billing.md)); everything else reads the current ones.
- **Product keys**: a product's current keys, `products.entitlements`, in byte order. They keep no history: a key added to a product counts for each holder from the start of its window, and a removed key is gone from past and present reads alike. Who changed them and when is the catalog's history (`merchant_config_changes`).
- **Access window**: a customer's `[starts_at, ends_at)` of one product
  (`product_access`) from a `purchase`, `subscription`, `grace` or free `grant`;
  each row is one access grant. It is live when `starts_at <= T < ends_at` (or
  no end), not revoked and not deleted; windows may overlap and reads take their
  union. A window no source dates starts when it is recorded. `granted_ends_at`
  keeps the end the grant gave; a cancellation, reversal or correction narrows
  `ends_at`. A free grant's replay compares the request as first made, whatever
  a paid pass has moved since: the end it named (`requested_ends_at`), or its
  hours (`granted_ends_at` less `starts_at`). A **held key** is one some live
  window's product grants now, or a catalog grant gives the customer.
- **Seats**: a per-seat window's `quantity`; a check answers the most seats held.
- **`valid_until`**: the next scheduled change that could alter a requested
  answer, null when none.
- **Allowance**: a metered entitlement declared in `catalog_allowances`: what spends it, the `amount` every customer gets per `usage_period`, and its `levels`. Its amount's form says what spends it: a plain number with a declared meter counts the meter's units; on the built-in `rated-spend` meter it names a real currency and caps what usage in its window cost, priced and converted into that currency, exact to the instant at each edge of its window while the raw events are kept; without a meter it names a unit the merchant declares and is credit in that unit's wallet (declared and stored; wallets issue it). A real currency on a credit allowance is refused. Amounts are written in major units and stored in native units: a meter's in micro-units of its unit (a fraction of a unit allowed, at most `billing.MaxUsageValue`, as are what usage takes of it and every line; OR-J24-S176, OR-J23-S124), a currency's at its registry scale, a unit's at its declared scale. No list or product grants an allowance: `default_entitlements`, `tier_entitlements` and a product's `entitlements` naming one are refused.
- **Levels**: an allowance's ordered `levels`, each a `tier` or an `entitlement` with its `amount` and optional rollover amounts. A `tier` level naming a tier the merchant declares in `trust_tiers` qualifies a customer whose effective trust tier is at or above it in that order: on a meter its highest in any currency, on `rated-spend` its tier in the cap's own currency. One naming a tier the merchant does not declare (one staff assign) qualifies only a customer at exactly that tier, as a billing policy's level does, and such a tier meets no other tier's level. An `entitlement` level qualifies a customer holding that boolean key (from a product, `default_entitlements`, `tier_entitlements` or a staff grant). The last level the customer qualifies for gives its amount, else the base; levels never add up (`allowances.Customer.Resolved`, the same in `Gate.Admit`, `Gate.Allowances` and the views). An amount of 0 still binds and refuses all the usage it counts, `allowance_not_granted`; a credit allowance at 0 issues nothing.
- **Balance**: an allowance on a named meter whose usage period is longer than a day or anchored to a subscription or first use, or never resets, and every allowance with `overage: charge`. Its balance is derived, as OpenMeter's credit engine derives one: the customer's stored grant of the allowance (`allowance_balances`, one row per customer and allowance: `remaining` at the start of its window, less exact consumptions since) less the event store's usage of that window and every later one (`limit_usage`, key `allowance:<key>`, read as rollup plus raw tail), each closed window resetting it. A reset carries what is left within `min_rollover_amount` and `max_rollover_amount` (OpenMeter's `min(max, max(min, ending))`) and adds the amount; an overspend carries only with `preserve_overage_at_reset`. Reads write nothing. A sync stamps each use in the window its admission falls in, for each allowance on the meter (at an amount of 0 too, so a level gained mid-window reads its whole use), and writes nothing for it in PostgreSQL; a first-use window is stamped by bucket (the largest width dividing the window, at most a sixtieth of it) and the read opens it at its first bucket. One whose windows follow the customer's anchors (`anchor: subscription`, `billing_period`) is stamped by the bucket of its grid (the largest width dividing both its windows and a day, at most a sixtieth of the shortest: eight hours for a month), and its windows lie on that grid, the subscription's start and each pricing period's floored to it, so a use counts in the window its instant falls in under the anchors in force when it is read, a subscription that starts or ends after the use included (OR-J23-S125, OR-J23-S126). A window never reaches back over the one that closed before it: the stored window keeps its bounds until it ends, and the next starts at its end; an open first-use window runs the length declared now from its start. A fold burns closed windows into the grant under the customer lock, once: the `openrails.allowance_folds` job `ledger.AllowanceFoldDelay` (the intake's clock skew and a minute) after a window closes (`ListAllowanceFoldMerchants`, then the windows that ended since the merchant's `allowances_folded_through`, which skips the `limit_usage` granules holding no window that ended then (`by_window_end`, a minmax index), so the read grows with the windows that ended, OR-J24-S195; a bucket of a window that follows the anchors ends where no window holding it ends after, so its fold may come up to a window late, its rows kept meanwhile), or the next exact consumption or staff refill; usage that reaches a window after its fold is billed but not counted. A stored grant keeps the terms it was last settled under (amount, rollover amounts, `preserve_overage_at_reset`): windows that closed since reset under them, and only the current window takes the customer's terms now, its amount moved by the difference (at most to what a reset leaves), so what it used stays used and a level never pays out for periods before the customer had it (OR-J24-S192, OR-J24-S194). A grant never stored starts at its first use's window, else at the current one with the current amount: nothing is banked from before (OR-J24-S193). Allowances on one meter each keep their own grant and lines and each bind at their own bound; one with stored grants or log rows, or with usage in the event store in a window that ends after the fold job's mark or never, keeps its meter, usage period and `overage`; a refuse allowance's first-use window may change its length, the open window running the new one from its start and ending at once when that is past (OR-J23-S74), one with `overage: charge` may not, since billing would judge its usage again: declare a new allowance (OR-J24-S196, OR-J24-S230).
- **Line**: every allowance on a meter or rated spend, at the amount its levels give the customer, 0 included. Distinct keys all apply: two allowances on one meter both bind, each at its own bound; the counters of one meter and usage period count usage alike. Rated-spend allowances are restrictions on what usage cost.
- **Consumption**: units a strict admission (`AdmitParams.Strict`) took of a customer's balance allowances exactly, one `allowance_log` row per allowance, sharing the consumption's id (`csm_`), and counted in its counters. Its reversal is a row of the same id that gives the units back to the stored grant while the window they were taken in lasts, never past what a reset leaves it; it reads no usage, so it needs no event store.
- **Refill**: a staff command (`RefillCustomerAllowance`) refills the customer's balance allowance now, after folding it: to the amount its levels give it, or with rollover by one reset; a first-use window restarts now. It is an `allowance_log` row with its `source_id`; a fold is a row of type `fold`. Who refilled it and why is the staff action audit's (`admin_allowance_refill`), not an allowances table's.
- **Usage period**: `interval` in words (`1 minute`, `5 hours`, `1 day`, `1 week`, `1 month`, `30 days`; `h`, `d`, `w` too, never `m`; one parser, `syntax.ParseInterval`, also reads `billing_interval` and `access_duration`) or `billing_period`; `anchor` `calendar` (the default: UTC, minutes, hours and days from the Unix epoch, weeks from Monday, months from January 1st), `subscription` (from the customer's earliest live subscription, to a product granting a key the allowance's levels name when they name any; a day a month lacks is its last) or `first_use` (opens at the first use after the previous window closed); `kind` `fixed` (the default), `rolling` (60 buckets) or `rate` (refills continuously), the last two for minutes to weeks. Without one an allowance never resets. `overage` is `refuse` (the default: used up, refused) or `charge` (included usage: past it usage continues, priced; [usage billing](usage-billing.md)). A `charge` allowance names a meter, resets in fixed windows or at first use, carries no overage and keeps no `overrun`; it is a balance whatever its period, never a counter, and refuses nothing; at an amount of 0 it includes and bounds nothing. A rated-spend allowance resets by the clock or the subscription, never at a first use.
- **`balance`**: the built-in allowance per currency, prepaid balance plus credit line (`catalog.BalanceAllowance`), never declared: the balance less what is spent for sure (pending usage, running-charge accrual and, prepaid, what is owed) and what other gates' usage holds claim. The credit line is the customer's credit limit (its own, else its billing policy's `outstanding_cap_amount` at its tier and entitlements, else the merchant's usage terms') less what it owes (`MoneyService.usageAdmissionCapacity`).
- **Trust tier**: a customer's effective tier in a currency. It is the higher of the tier staff assign and the tier the customer earns, in the merchant's declared `trust_tiers` order (an assigned tier not declared there ranks highest for billing policies). An allowance's `tier` level and a tier's entitlement list (`tier_entitlements`) read both (`merchantconfig.Settings.QualifyingTiers`): the declared tier the customer earns counts as well as the one assigned, so an assignment never lowers it, and an undeclared tier meets only a level naming it. The settings may not stop declaring a declared tier a level names. Payment writes maintain the earned tier, assigned or not, and the billing pass advances time-dependent tiers. Publishing changed rules starts a generation (`merchants.tier_rules_generation`) and queues `openrails.tier_refresh`, which recomputes the tiers of earlier generations a page per transaction; a write a replica cannot evaluate keeps the last earned tier and queues it too. Admission reads the stored tier. Each rated-spend allowance selects the tier in the allowance's own currency.
- **Allowance window**: where a counter or a rated-spend allowance counts, placed by the server clock and the customer's subscription: a counter in the admission store, a rated-spend window's the priced usage in it.
- **Usage hold**: what keeps long-running work and concurrent gates from overspending a customer. A gate's upper-bound claim on the customer's balance (in its currency) or a declared allowance or spend window, for work it admitted and has not settled: tickets open across a sync, at their estimates, and usage a sync left unsettled (`billing.UsageHold`). The server keeps holds in the admission store (`internal/admissionstate`: Redis, or the process's memory on one node), each stream's replaced once its sync commits and lapsing 10 seconds after its last sync. Every other gate's view counts it while its usage stream is live. It resolves into its final amount, possibly zero, when the work settles: the usage takes its place in the same commit and the rest is left again. Each sync replaces its usage stream's holds, and they lapse with the usage stream. Not a destructive hold or a refund reservation.
- **Usage stream**: a gate's session (`usage_streams`), one per process: its usage holds, its liveness, its close, and `stored_at`, when a sync not marked as a resend last stored events, which bounds what its resends may carry (`usage_expired`). Its events are identified by their own source and id, so a resend counts each once. It is live for 10 seconds after its last sync, and its usage holds lapse with it; a later sync makes it live again.
- **View**: where one customer stands on every allowance its requests may claim, as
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
`subscription_ended` in that transaction. The convergence NOTIFY pass sends notices
for grant and purchase ends and payment-reversal revokes; it files
`notify.access_ended.missing` only when a subscription or grace end's notice is
missing. It passes over a customer whose `customer.erased` fact is on the log:
the erasure erased the facts that told its ends (OR-J29-S303).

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

**Usage sync.** A gate settles usage and asks for views on a usage sync (`POST /v1/app/usage/sync`, `usagestreams.Syncer.Sync`): one transaction, bounded by `allowances.SyncTimeout` (5 s) and a 2 s lock budget, that locks, in one statement, only the customers whose failed events it charges: metered entitlements take nothing at intake (OR-J24-S180, OR-J24-S121). One that cannot take a lock in time, or is chosen to break a deadlock, commits nothing and answers 503. It locks the usage stream (creating it on the first sync), takes all its events or none ([usage billing](usage-billing.md)) and has the event store take them; once it committed it replaces its usage holds in the admission store. After commit it answers views, allowance sets and pricing (`views.go`) in one read-only snapshot. Every event is in the store before its sync commits, so a view counts it. A view can briefly count another gate's usage hold and the corresponding usage if a write lands after the PostgreSQL snapshot: holds are read in it before the store's totals, so a settling hold counts at worst twice, never neither. Views read usage only through `usagestreams.UsageReader`.

**Allowances.** `ListCustomersLevelEntitlements` reads, for many customers at once, which keys the allowances' `entitlement` levels name each holds (every customer's and its tiers' lists, and the keys of the products its live windows cover) and when its record began, and `allowances.Customer` resolves each allowance's amount in Go. Customers' trust tiers in every currency are read only when an allowance has levels. A sync's intake reads its customers' levels, tiers and the subscriptions its windows tile from (`ListAllowanceSubscriptionAnchors`) once each, with the pricing periods of the accounts it opens, never once a customer. A request takes from the balance and its lines that measure it; a request of an event type some named-meter `refuse` allowance counts, from a customer it gives none, is refused `allowance_not_granted`. Every line subtracts live usage holds; the balance also subtracts pending usage and accrual. Usage counts in the window active at `admitted_at`. A balance's line in a view, a `Gate.Allowances` or a consumption is derived from the store (OR-J24-S181, OR-J24-S182); a view reads its customers' grants and their unfolded usage once for all of them. Gates decide on their last view less live holds, so usage within the sync lag may overrun it below zero; the fold burns that, and the reset clears it unless `preserve_overage_at_reset`. A resend after a lost answer counts once, as the store counts each event once (OR-J24-S163, OR-J24-S185). Rated spend is what the usage that occurred in the window cost (`MoneyService.RatedSpend`), converted into the allowance's currency at the current rate when it is read; an unavailable FX quote fails the read, never the capture, which prices nothing (OR-J24-S42). History prices whole quarter hours, and a quarter hour one of the window's edges falls inside is priced from its raw events span by span, so a window shorter than a quarter hour starts and ends at its instants; an edge older than the raw events (`clickhouse.events_kept_days`) falls back to its quarter hour's start. A rolling allowance's window reaches back from now, and a rate allowance's level drains its buckets' spend at its amount per window (OR-J23-S75). An allowance on a named meter whose usage period is rolling, rate, or a calendar window of a day or less is a counter in the admission store (a rolling allowance's buckets, expiring after its window; a rate allowance's level, draining at its amount per window; a fixed window's one bucket, from the Unix epoch) that intake adds a sync's units to once the event store took them, whether the sync then commits or not, so a resend that finds them stored counts nothing again (OR-J24-S232), and a strict admission its own; the event store keeps no rows of it (OR-J23-S79). Sums saturate at the int64 bound. A usage item whose value is past `billing.MaxUsageValue` (2^53 micro-units) is refused on every path, and a usage hold past the admission store's bound (`admissionstate.MaxAmount`, also 2^53) claims that amount. A strict admission's `Consumption.Units` are micro-units too, carried as JSON numbers, exact since a consumption takes at most the bound. Every writer of an allowance grant takes the customer's spend lock (`LockCustomerForSpend`, or `LockBalanceCustomers` for a fold's batch). A sync can refuse an individual view through `refused_views`.

**Exact consumption.** A strict admission (`AdmitParams.Strict`, `POST /v1/app/consumptions`) takes the units its usage counts on each meter reading its event type, all or none, for an action rare enough to decide one at a time, such as a vote. In one transaction it makes and locks the customer's row (`LockCustomerForSpend`, the lock synced usage, refills and other consumptions take), answers a retry of the customer's `Idempotency-Key`, and reads each of the customer's lines on the meter: each balance derived (its grant folded through now and the event store's usage of its window, as an exact money spend reads pending usage), its counters and live gates' usage holds; two consumptions and a gate's sync never take past an allowance (OR-J24-S183). A line at an amount of 0 refuses `allowance_not_granted`, and a line the units do not fit `allowance_exhausted` with its reset: a verdict in the answer's `refusal`, taking nothing. Counters decide and take in the admission store in one step (`admissionstate.Store.Take`), every one or none, less live gates' holds, a counter two allowances share counted once, before the transaction commits; the step is recorded under the consumption's id, so a retried call takes nothing again; a rollback gives the take back (`db.AfterRollback`), and a store that cannot answer refuses `service_unavailable`. Every meter the consumption takes is logged, counters included, so a replay, a read and a reversal find it; a reversal gives back, once it commits, to each fixed-window counter the take recorded while that window lasts, logging what it gives; a rate counter drains by itself, and a rollback gives every counter back. Otherwise each grant is folded, taken from and logged (`allowance_log`); while the event store is out of reach a consumption answers 503. Synced usage counts its counters once the event store took it, whatever the customer's amount, so a level gained mid-window starts from a true count; a rate counter keeps its level in units, so an amount change alters only how fast it drains. A meter a metered price prices is `meter_priced`: its usage is the gate's. `POST /v1/app/consumptions/{id}/reverse` logs the reversal in a transaction of its own, giving the units back to each grant whose window they were taken in still lasts, then reads the lines. Meters, allowances and consumptions need no event store: without one there is no synced usage, and a strict `Gate.Admit`, `Gate.Allowances`, `/v1/me/allowances`, `POST /v1/admin/customers/{customer_id}/allowance-refills`, `PUT /v1/catalog/allowances/{key}` and `PUT /v1/catalog/meters/{key}` work on PostgreSQL alone; usage reporting, the gate and metered prices need the store.

**Unpriced usage.** A meter needs no price. A view's pricing is per customer: the metered prices in force for its plans, else the meters' defaults. It names an event type a declared meter reads and no metered price prices in any currency (`ViewPricing.Unpriced`): the gate admits such a request at zero without its balance and rated-spend lines, and intake bills nothing for it. One the customer's prices price only in another currency, one on a meter only plans the customer does not hold price, or one no meter reads (a mistyped event type), is still `usage_not_priced`.

**Holds and the bound.** Gates decide locally, so what one admits reaches the others only through syncs. An active gate syncs every second (`allowances.SyncInterval`): it reports its settled usage and its usage holds and reads fresh views. A view's balance line states the balance (`capacity`), what is spent for sure (`used`), what other live gates hold (`held`) and what is left (`remaining`); a declared allowance's line states the same in its window. The gate admits against `remaining` (plus the credit line, for the balance) less what it holds itself. A ticket is held from its gate's second sync after admission, so requests that end within a sync write nothing, and a long job is held until its usage settles. Spending past a line is therefore bounded by what the other gates admit before their holds reach the deciding gate's view, about four sync intervals of their new admissions, plus one request per gate and usage above its estimate, however long the jobs run. The balance's floor still applies: a gate refuses past the credit line (zero when prepaid), and usage that settles past it posts as owed. A usage stream that lapses (10 s without a sync) releases its holds.

**The gate.** `openrails.NewGate` keeps one usage stream for its life and a view of each customer it serves (`gate_view.go`). A warm decision prices the request (named units by the view's counts, money at its `PriceBound`s) and takes it from every allowance of its set or none, against the view less what the gate itself holds (open tickets and unsettled usage), with no I/O. Nothing is decided on the server: near an allowance, the balance included, what other gates admit before the next views may take it past its line, within the bound above. Tickets open across a sync, and usage it does not carry, are reported as usage holds on the balance and each allowance; what a sync carried but had no time to settle, the next carries at once. A sync answering requests that wait for their first view carries no usage unless a full batch is queued, leaving it to the next, so a first decision does not wait on the event store's insert. A view older than two syncs decides one request until a sync answers; with OpenRails unreachable a view answered when the outage began keeps deciding within the gate's share (remaining under the request's policy, less running charges since, ÷ live usage streams). A view holding anything is never dropped. An idle gate stops syncing. Captured usage goes on the next sync, stored first by `GateDeps.Outbox`.

## Interfaces

- **Check**: `Access.Check`, past the cache through `Client.Uncached` (`POST /v1/app/entitlements/check`, `merchant:entitlements:read`): up to 100 keys (`billing.MaxEntitlementChecks`) and 10 prefixes at one instant. Cache: `EntitlementCheckCacheOptions{MaxAge, Disabled, Redis}` on `RemoteOptions`, `DefaultEntitlementCheckMaxAge` (2 minutes); see [backend](../client.md#caching).
- **Gate**: `openrails.NewGate(client, GateDeps{Outbox})`; `Gate.Admit`, `Record`, `Gate.Allowances`, `Flush`, `Close`; `Ticket.Capture`, `Release`, `Refusal`; `UsageOutbox`; `ErrUnavailable` ([the gate](../client.md#allowances-and-the-gate)).
- **Allowances** (`merchant:usage:manage`, reads `merchant:usage:read`): `POST /v1/app/usage/sync`, `POST /v1/app/usage/events`; strict `Gate.Admit` (`POST /v1/app/consumptions`, `Idempotency-Key`), `POST /v1/app/consumptions/{id}/reverse`; `Gate.Allowances` (`GET /v1/app/allowances`, with each line's `meter`). None but the two usage routes needs the event store.
- **Staff** (`merchant:customer:read`, `merchant:customer:manage`):
  `Access.List` (`GET /v1/admin/entitlements`), `Access.ListGrants`,
  `Access.Grant` (`GET`/`POST /v1/admin/product-access`),
  `Access.Revoke` (`POST /v1/admin/product-access/{id}/revoke`),
  `GET /v1/admin/customers/{customer_id}/access-tenure` (in Go, `Access.Check` with `Tenure`);
  `Customers.Update` (`credit_limits`);
  `POST /v1/admin/customers/{customer_id}/allowance-refills`.
- **Customer**: `GET /v1/me/entitlements`, `/v1/me/access-tenure`, `/v1/me/allowances`.
- **Catalog, metrics and events**: a product's `entitlements`, an application's
  `entitlement_replacements`, `default_entitlements` and `tier_entitlements`; `GET /v1/catalog/allowances`, `GET /v1/catalog/allowances/{key}`, `PUT /v1/catalog/allowances/{key}`
  (`PUT /v1/catalog/allowances/{key}`);
  `product.entitlements_changed` (`billing.ProductEntitlementsChangedEvent`),
  `balance.low`, `balance.depleted`. Guide:
  [entitlements follow the product](../client.md#entitlements-and-access).
- **Configuration**: the merchant's `billing_policy`, whose levels match a trust tier or a held entitlement
  ([spend allowances](../client.md#allowances-and-the-gate)).

## Guarantees

### 1. Exactly-once provider calls
Does not apply: entitlements and allowances call no provider; the payments and subscriptions that open or close windows are made by [invoices and checkout](invoices.md), [subscriptions](subscriptions.md) and [refunds](refunds.md).

### 2. Agreement with providers
Allowances and usage streams come from the merchant's backend, not a provider. Access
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
Access windows and keys carry no amounts; wallet grants (`wallet_grants`) belong to [Credits](credits.md). Usage holds and allowance windows are `int64` native units of one currency each. The one FX use converts a spend window's cap declared in another currency to the request's (`SpendgatePolicyLoader.convert`): a cap, never a ledger amount.
Checks:
- No `fx` import in `internal/modules/usagestreams` or `internal/modules/allowances`.

### 4. Access control and tenant isolation
The check route needs `merchant:entitlements:read` (or `root:entitlements:read`);
usage stream and allowance routes the `merchant:usage:manage` or
`merchant:usage:read` pair; refills `merchant:customer:manage`. Usage syncs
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
- Each `/v1/app` route in `internal/http/routes/allowances.go` and `metering.go` has a `Permission` pair; `POST /v1/admin/customers/{customer_id}/allowance-refills` is `Group: Admin, Level: LevelUpdate`.
- `syncRun.checkItem`, `checkView` and `replaceHolds` apply `Syncer.Allows`.
- `entitlementCacheScopeOf` (`entitlement_check_cache.go`) and `newRemoteHandle`
  (`remote.go`), which enables the cache only for an `APIKey`.
- Every query in `internal/db/queries/entitlement_checks.sql`, `product_access.sql`, `catalog_allowances.sql`, `allowances.sql` and `usage_streams.sql`, advisory locks aside, filters on `merchant_id`.
- OR-J27-S13: a key without `merchant:entitlements:read` is refused, and another
  merchant's key never sees a cached answer. OR-J23-S11 and OR-J24-S03 keep allowance
  reads, refills and refusals in their merchant.
- `TestEntitlementCheckCacheRequiresMetadataAndScope`: an answer without
  `evaluated_at` is not cached, and one naming no merchant is refused.

### 5. Contracts match the code
Their types are in `api/go.txt`, the routes in the route catalog and `api/openapi.json`, the tables in `api/schema.txt`. `include_validity` was added to the request; a server older than the SDK refuses it with `unknown_field`, so the server is deployed first. The in-process `Client` has no entitlement cache and always answers live; a remote client answers alike except that a revocation, a removed key or a seat change can show up to `MaxAge` late, unless the check goes through an `Uncached` handle. `NewGate` takes a remote or in-process `*Client`, never one made with `ActingFor`: the in-process client runs each route's gate and then the service its handler calls, and the gate prices named units with the server's own `allowances` code. Before v1.0.0 a release may still break them: `0003_usage_limits` dropped `admission_operations`, and `0044_drop_request_holds` the request-hold API with `limit_holds` and `limit_hold_parts`.
Checks:
- `go -C tools run ./contracts` leaves the snapshots unchanged.
- `cacheableEntitlementKeys` sends checks with `at`, prefixes or invalid keys to
  the server, so validation answers alike.
- OR-J23-S19: remote and embedded gates decide alike, warm without I/O.
- `pricing` (`gate_cost.go`) builds on `allowances.Meter` and `allowances.Definition`.
- A `Client.WithTx` handle runs only `Charges.Start` and `Charges.Stop`.
- `TestGateAdmitsUnpricedEventsAtZero` (`gate_test.go`): an unpriced request is admitted past a spent balance, and one priced only in another currency is `usage_not_priced`.

### 6. Data lifecycle
A product's keys live on its permanent row; `product_access` is state and keeps revoked and removed windows. `allowance_balances` is state, one row per customer and allowance, gone with the customer; `limit_usage` keeps an allowance window's units 40 days after it ends (`eventstore.AllowanceRowsKept`), well past its fold; `allowance_log` keeps exact changes and folds 90 days, a consumption's replay and reversal horizon; `usage_streams` 61 days; the allowance catalog and `catalog_grants` are state. A changed allowance takes effect at a grant's next read or fold, which settles it under the old declaration first. An archive carries the balances and the log, and refuses live usage streams, judging each on the business clock; a merchant purge deletes both.
Checks:
- The table comments and `internal/retention/tables.go` agree on each class.
- Outside the gated merchant purge (`PurgeMerchantRowsProductAccess`), no query
  deletes `product_access` rows: revocation sets `revoked_at` or `deleted_at`.
- No table is partitioned (`TestTablesMatchSchema`).
- `DeleteAllowanceLogBefore` (`internal/db/queries/retention.sql`) is the cleanup job's only delete of `allowance_log` besides `PurgeMerchantRowsAllowanceLog`.
- OR-J31-S14 moves allowance balances in archives; OR-J31-S25 lets a stream lapsed on the business clock through; OR-J29-S08 ages out usage streams.
- OR-J23-S81: reads write nothing; a customer's first spend stores one balance.

### 7. Work scales with activity
No job projects or expires keys or usage holds, and no table caches keys: they are derived on every read from indexes (`products_entitlements_idx`, a GIN index on `products.entitlements`; `catalog_grants_entitlements_idx` on `catalog_grants.entitlements`; `product_access_customer_idx`, `product_access_product_idx`), a window ends by its own `ends_at`, and usage holds expire by time (`StreamLiveSince`). An exact check probes the products granting each key, then the customer's windows of each; a prefix read walks the customer's live windows once, seats included (`product_access_customer_idx`), then each held product's row (`products_pkey`) and its keys. Derived reads use custom plans (`plan_cache_mode`), so a customer with three products and one with thousands are each planned for their size. A customer's held allowances are read from its live windows (`product_access_customer_idx`) and the grants of every customer and its tiers; an allowance read or spend reads its customer's balances (`allowance_balances_pkey`), and a consumption's replay its key's rows (`allowance_log_idempotency_key`). A staff grant or revocation queues one customer's convergence; a view carries each window's next, so a window that closes for every customer sends no request to the server.
Checks:
- `internal/river` has no job that reads `product_access` or
  `products.entitlements` for expiry, and none but retention scans `allowance_log`
  or `usage_streams` across customers; the fold job reads only the windows that closed since its last pass; a balance check uses committed pending usage and the current deduction.
- OR-J27-S16: for a customer holding 10,000 of 40,000 products, exact checks start from `products_entitlements_idx`, a prefix page touches at most 5 blocks per held product, and no read scans a table.
- OR-J24-S34, OR-J24-S70: a sync takes all its events or none, up to 10,000 or 4 MiB of them, so a backlog clears in a few syncs, every event once.

### 8. Abuse protection
Allowances are themselves the consumption limit: views bound spend and units before work starts, and `Gate.Admit` takes nothing past a line; a delegated invoker cannot spend (`delegated_spend_not_allowed`) and is cut off past its wasted-spend limit (`failure_rate_limited`). The check and sync routes take application credentials and bound each request (100 keys, 10 prefixes and `prefix_limit` up to 10,000; `billing.MaxUsageEvents`, `MaxSyncViews`). `middleware.AdminOperationGrant` meters each invoker by item: one full batch (`billing.MaxBatchItems`, 100 grants) a minute, shared by `Customers.Update`, `POST /v1/admin/customers/{customer_id}/allowance-refills`, `Customers.Credit` and `Access.Grant`; going over locks the invoker out for an hour. An application acting as itself is not metered. `/v1/me/entitlements` and `/v1/me/allowances` take no OpenRails rate limit; the proxy owns a generic ceiling ([limits](../standalone.md#abuse-limits)). SDK Redis calls wait at most 25 ms (lookups and fills) or 250 ms (a live denial's eviction), at most 64 outstanding each, so a slow Redis falls back to OpenRails.
Checks:
- `ValidateCheck` (`internal/modules/entitlements/resource_checks.go`) refuses an oversize or malformed check before any read; `validate` (`internal/modules/usagestreams/sync.go`) an oversize sync before any I/O.
- The `POST /v1/admin/product-access` and `POST /v1/admin/customers/{customer_id}/allowance-refills` routes set
  `Limit: middleware.AdminOperationGrant`.
- `TestEntitlementRedisBudgetLimitsOutstandingWork` bounds outstanding Redis work.
- OR-J23-S17 refuses a delegated invoker, who takes nothing.

### 9. Destructive-action safeguards
Revoking a window is a `revoke_access` destructive command
(`productaccess.Service.RevokeProductAccessAsOf`, `destructive.RunLocal`), run
under the customer's lock; the window keeps its row and reason. A free grant
records its actor and reason (`product_access_grant_attribution_check`). Changing or
replacing a product's keys, or changing an existing allowance (`allowanceEditPlan` for
`PUT /v1/catalog/allowances/{key}`, `applicationAdmissionPlan` for a document), is a `catalog_change`
command, recorded in the catalog's history, and a new allowance is additive.
`POST /v1/admin/customers/{customer_id}/allowance-refills` refills the customer's balance allowance on the allowance's meter now, and names its reason. The customer keeps its grants and live usage holds. `POST /v1/app/consumptions/{id}/reverse` only reverses a consumption. The refill's log row makes a repeated `source_id` replay the same operation.
Checks:
- `RevokeProductAccessAsOf` builds its command with `destructive.RevokeAccess`.
- `substantiveCatalogField` (`internal/service/catalog_admission.go`) treats every
  product field except `display_name` and `description` as substantive.
- `allowanceEditPlan` (`internal/service/catalog_allowances.go`) names a changed allowance as
  a target of the catalog admission.
- OR-J27-S02: revoking one source keeps another.

## Tests

Critical journeys, over real PostgreSQL, Redis and Vault:
- **J27**, entitlements: OR-J27-S01 to S04 (window union, revocation, boundaries, archive and refund), S05, S06 and S08 (subscription closure and repair), S10 to S12 and S25 (imported grants), S13 and S14 (the SDK cache: scoped allowed keys, cutoff, Redis sharing, live denial, a purchase seen at once), S16 (read plans at 10,000 held products), S22 (a product's keys follow it through every window: a key added later, a removed key, a replaced key), S19 and S21 (a paid pass starts at once and moves the comp time it overlaps after it).
- **J60**, imported access: OR-J60-S25 (a window no source dates starts when it is recorded, and its grant states that start).
- **J27**, grants: OR-J27-S23 (checks answer keys granted to every customer and to a trust tier, and the history records their changes).
- **J23**, allowances: OR-J23-S60 (a default allowance for every customer, one with no customers row included), S61 (an entitlement level raises it, both amounts read one used count, and an allowance declared mid-week starts at that count), S62 (a weekly reset at Monday 00:00 UTC), S63 (exactly 10 of 40 concurrent consumptions), S64 (reversal within its week, never past a staff refill, and replay, `idempotency_key_reused`, `consumption_not_found`; with the event store down a consumption is 503 and a reversal commits), S65 (a gate's unpriced vote billed nothing, stored nothing, and read by the balance a consumption spends; `meter_priced` for a priced meter), S66 (restrictions stack, and a meter's allowance and rate allowance both bind), S67 (allowances without an event store), S80 (rollover up to `max_rollover_amount`), S81 (an idle customer writes nothing; a first vote stores one balance), S82 (levels never add up: the last one a customer qualifies for applies, and a second allowance on the meter binds at its own bound), S83 (an idle rollover allowance banks nothing before its first use; a spent one banks its refills), S84 (a level change applies to the current week, past weeks resetting under the stored terms, a mid-week downgrade included), S85 (a sync racing exact consumptions takes every use once), S117 (a trusted customer holding premium gets its level on each key), S118 (a tier level and an entitlement level both qualify: the later wins), S119 (leaving the tier or losing premium falls back to the base, the week's use still counted), S120 (two keys on one meter each refuse at their own bound), S121 (a meter allowance declaring `unit`, and credit in a real currency, are refused), S122 (`"1m"` is refused, `"1 minute"` accepted), S123 (a level ranks a declared tier and meets an undeclared one only exactly, by a document and by `SetAllowance`), S124 (a meter allowance counts its amount in its meter's units: ten calls a minute admit ten one-unit calls, `"0.5"` admits half a unit), S125, S126 (usage after a subscription starts or ends mid-period counts in the window its instant falls in), S104 (a spend cap's tier level reads the tier in its own currency), S105 (an amount of 0 refuses what it counts), S106 (a spend cap of 0 refuses spend below its level), S107 (`SetAllowance` validates as a document does), S108 (concurrent exact consumptions take a day's last unit once), S109 (a retried strict consumption of a counter takes once and reverses), S110 (two keys on one counter count a consumption once), S111 (an undeclared assigned tier never lowers the declared tier earned), S112 (a declared trust tier a level names stays declared; a level on an undeclared one holds nothing back), S113 (reversing a rate counter's take gives nothing back), S114 (a reversal gives back to the counter its take recorded), S115 (a reversal after its window turned gives back nothing), S116 (an undeclared assigned tier keeps the earned tier's entitlements).
- **J23**, allowances and the gate: OR-J23-S04, S05 (a host transaction), S07 to S18 (declarations, amounts, windows, overruns, spend caps, refills), S51 (upgrades and refills in a calendar week), S19 to S22, S24, S27, S37, S38, S40, S41 (the gate: lost replies, outbox, closing, usage holds, the bound, offline shares and resends, idle stop, window resets), S69 to S73 (balance holds: another gate's available balance, a refusal past it, a hold settling lower, a lapsed usage stream, two gates racing long jobs within the bound), S33 (a window in the policy's `policy_currency`), S35 (an allowance counting two meters by weight), S36 (a field an allowance does not take refused), S42 (one policy's cap on what is owed and its spend window, and a customer's own credit allowance over the cap).
- **J24**, usage streams and views: OR-J24-S03, S14, S16, S18 to S20, S23 to S27, S29, S31 to S34, S37, S38, S42, S43, S45 (usage stream lifetime, views, allowance sets, admission windows, bounded syncs, view refusals, lock order), S51 and S91 (every reset kind's window, and the balances stored), S33 and S92 (lapsed grants), S121 (a sync locks only the customers whose usage a balance takes), S93 (the sync's wire names).
- Also OR-J22-S06 and OR-J22-S50 (lapsed credit), OR-J29-S08, OR-J31-S14.

Other tests: `entitlement_check_cache_test.go` drives the cache against a test
server (defaults, allowed keys only, live eviction, an in-flight fill refused
after a live denial, relative lifetime, Redis budgets); `gate_test.go` drives the
gate against a scripted server.

Gaps:
- No scenario reads keys through `GET /v1/me/entitlements`; OR-J01-S02 only
  checks that it refuses a missing credential.
- An `Uncached` check with `at` or prefixes leaves cached entries as they were.
- OR-J23-S33 exercises one rated-spend quota across currencies; OR-J23-S75 a first-use window, a rate allowance's drain and a window shorter than a quarter hour.
- `TestTablesMatchSchema` holds `retention.Tables` to the schema.
