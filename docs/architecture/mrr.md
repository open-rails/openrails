# Recurring revenue (MRR)

OpenRails keeps one permanent, append-only log of each subscription's MRR facts, `mrr_log`, and computes every MRR figure from it when read: levels, movements, churn, cohorts, cancellations and at-risk MRR. Subscriptions themselves are [subscriptions](subscriptions.md); the measures, reports and dashboard that read MRR are [reporting](reporting.md). Integration guide: [subscriptions](../client.md#subscriptions).

## Concepts

- **Level** (`kind` `level`): what a subscription adds to monthly recurring revenue while live, in its currency, for its product and price (`mrr_before`, `mrr`). A move to another product or currency is two rows: it leaves one and enters the other.
- **Cancel decision** (`kind` `cancel`): a cancel `decided`, `reversed` by a resume, or `amended` (its type, decision date, end or reason changed), with its `cancel_type`, `decided_at`, `ends_at`, `reason` (a staff member's or the system's; a customer's own words are never OpenRails', they belong in User Intelligence), `actor` and `origin`. None is overwritten: a cancel, a resume and a cancel are two decisions.
- **Risk** (`kind` `risk`): the reason its MRR is at risk from its status changed: `past_due`, `needs_payment_method` or `unverified`, NULL when healthy.
- **End**: never written. A canceled subscription's MRR ends at its cancel row's `ends_at`, or at `decided_at` for an upgrade or an end no source dated.
- **Movement**: one change of a customer's MRR in one currency, computed when read: its subscriptions' changes in one transaction (`change_id`) at one instant, or its ends falling due at one instant; history a read wrote (`imported`) belongs to no transaction and joins the customer's other changes at its instant. Of kind `new`, `reactivation`, `expansion`, `contraction`, `churn` or `correction` (a prune). A scheduled price or seat change (the subscription's `pending_` columns), or a price migration's pending move (from its rule, `price_migrations.unit_mrr`), is priced when read.

## How it works

**Amount.** A provider-run subscription with provider terms counts what the provider charges (`mrrhistory.TermsMRR`: the charge for all seats over the provider's cycle, in its currency, `LineMRR`; terms that differ from its price raise `life.subscription.price_mismatch`). Its terms are the subscription's (`terms_*`) and those its `terms` changes replaced, each in force from its first due until the next one's, while it bills the subscription's price. Otherwise it is its price's list amount per seat normalised to a month (`mrrhistory.PriceMRR`): divided by its calendar months or a named cadence's (720, 2160, 4320 and 8760 hours are 1, 3, 6 and 12), times 52/12 for a week, or for any other window times 730.485 hours over its hours; rounded to a native unit once, times its seats, held at 10^15 native units. Provider discounts are not seen; a Stripe `trialing` subscription counts at list price. A subscription adds MRR while live (active, past due, awaiting a method, unverified, or canceled with its end ahead) once its start is recorded and any trial phase of its price has converted.

**Writer.** Every writer of a subscription goes through `subscriptionlog.Write`, which calls `mrrhistory.Record` with the row before and after, under the row lock it holds: one index lookup of the subscription's latest fact of each kind and one insert of what changed. A level row is dated by the write, or by the subscription's start when its provider dates that earlier; a level entering from none records `returned`, whether its customer had paid for another subscription by then (a paid bill, its paid checkout, a payment or an approved charge), which the payments' retention would otherwise lose. A cancel row is dated by the write; its decision as its source dates it, else the earliest evidence (its end, or the write). A staff or system reason rides on `subscriptionlog.Attribution.CancelReason` (`models.Subscription.SetCancelReason`). No row is dated before the subscription's latest fact, whatever clock stamped the write (a writer's SQL `now()`, another instance's), and ids follow the order rows are appended in: every read orders a subscription's facts by `(occurred_at, id)`. The rows of one transaction share a `change_id` (`openrails.mrr_change_id`). Nothing takes a customer-wide lock: two subscriptions of one customer change at once without waiting.

**History from a provider read.** An import books nothing at its instant: a subscription it lands adds no MRR until a read of its provider states its start. A read that settles subscriptions calls `mrrhistory.Restate`, in its transaction: each subscription's imported level rows are deleted and written again from its start, each bill at what it paid over the cycle its line states, a stretch no bill paid at the version of its provider terms in force then, else its price's, to its first live change at what it added then (dated a microsecond before it), else to the read at what it adds now; its end is its cancel row's. An entry its earlier history recorded `returned` stays so. The writes of the read before it (`mrrhistory.ForRestate`) leave the level to it. Running it twice writes the same history. The guard trigger refuses every update and truncate, and every delete but of the imported level rows of the subscription the transaction names in `openrails.restated_subscription_id`. A subscription no read has dated adds nothing until one does; one whose price no source recorded adds nothing until it is known.

**Reads.** A statement reads a merchant's log once (`mrrhistory.Rows`: the CTE `mrr_rows`, one index-only scan of `(merchant_id, subscription_id, occurred_at, id)`) and derives what it names (`mrrhistory.Derived`): `mrr_ln`, each subscription's changes (its level while live times whether it is, an end ending it, a resume after its end re-entering), `mrr_mv`, the customers' movements (classified by a running window per customer and currency: a first gain is `new`, or `reactivation` after earlier MRR in the currency or, with MRR in no currency, when `returned`; the logo, the customer logo across currencies in the order the movements were made, and the cohort, the first gain), `mrr_ep`, cancel decisions, `mrr_rk` and `mrr_cs`, at-risk MRR's moves and cases, and `mrr_now`, each subscription at the query's instant. A "now" read of named subscriptions takes each one's latest fact of each kind (`mrrhistory.NowSQL`, `DISTINCT ON`). History imported later reclassifies the movements after it. Results of a plan reading MRR are cached 10 minutes (`metrics.CacheTTL`) by merchant and plan, in Redis when configured; writes do not clear them, and a subscription's own reads are never cached. An uncached statement takes about 10–30 ms at 10,000 rows, 0.1–0.3 s at 100,000 and 1.5–3 s at a million; past that a cached checkpoint is the next step.

**At risk.** A subscription adding MRR is at risk while its risk reason is set: `past_due`, `needs_payment_method` (`awaiting_method`) or `unverified` and `unconfirmed` (awaiting its provider is our stale record, not the merchant's risk); canceled at its period end it keeps its reason until its MRR ends. Read from state alone (`mrrhistory.RiskNowSQL`, the one definition the subscription's `mrr_risk`, the list's `at_risk` and `risk_reason`, and `mrr_at_risk` from the query's instant on read): `card_expiring` (the card OpenRails charges expires by its period end: an engine subscription's own card or the customer's default; an NMI schedule's only when the subscription names it; never an `unverified` provider-run one's), `delinquent` (its customer, in its currency) and `unverified` for an engine renewal of its current period whose charge is unknown (its open collection intent `unknown_needs_verify`, found by `provider_intents_open_subscription_collection_key`), since the period end it was due at. These keep no history. A case is a stretch at risk in one currency, entered with the first reason recorded as it opened (two set at one instant: the first written): it closes `recovered` (healthy again while adding MRR), `churned` (its MRR ended, `voluntary` for a customer's or merchant's cancel) or `superseded` (a prune, an upgrade, a move to another currency). A change of its MRR while at risk leaves at the old amount and enters at the new.

## Interfaces

- HTTP and Go: merchant routes serve `mrr` on each subscription, with its scheduled change, and `mrr_risk`; `scheduled_change_before` lists the subscriptions whose MRR is scheduled to change by a date (a cancel's end ahead, the scheduled changes and the price migrations' pending moves, each priced by the MRR of a seat of its price, `mrrhistory.UnitMRRSQL` or `price_migrations.unit_mrr`, `mrrhistory.ScheduledChangesSQL`). The subscription routes and their `Client` methods are in [subscriptions](subscriptions.md#interfaces).
- Metrics: the `mrr` family, committed MRR (`cmrr`), the movement, retention, cancellation and at-risk measures ([reporting](reporting.md)).
- Configuration: the merchant's `accounting.timezone`.
- Jobs: none.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: MRR calls no payment provider.

### 2. Agreement with providers
MRR follows the subscriptions as they mirror their providers: a provider-run subscription's MRR moves when converge records its change, a Stripe portal cancel and resume included. Provider discounts are not seen.

Checks:
- OR-J42-S01–S10 include a Stripe portal cancel and resume and a CCBill upgrade.

### 3. Exact money
MRR is an integer in the price's native units, rounded once (`mrrhistory.Monthly`), held at 10^15 native units (a CHECK on `mrr_log`), and never summed across currencies.

Checks:
- OR-J42-S01–S10: movements normalised per currency.

### 4. Access control and tenant isolation
MRR is served on the merchant's subscription routes and read through its metrics routes, each with their permissions. Every read names `merchant_id` in its index condition; the cache keys by schema and merchant.

### 5. Contracts match the code
`billing.SubscriptionMRR`, `MRRRisk` and the subscription list's `scheduled_change_before`, `at_risk` and `risk_reason` are in `api/go.txt` and `api/openapi.json`; `mrr_log` is in `api/schema.txt`.

Checks:
- `go -C tools run ./contracts` shows no removed or changed line here.

### 6. Data lifecycle
`mrr_log` is permanent and append-only; its only delete is a restate's of its subscription's imported levels. A merchant purge keeps it, like `subscription_changes`. A merchant archive carries it as written.

Checks:
- Its table comment carries the `Retention:` rule in `internal/retention/tables.go`.
- It is in `internal/merchantarchive/owned_tables.go` and `contract/profiles.go`.
- OR-J42-S62: the trigger refuses any other change.

### 7. Work scales with activity
A write is one index lookup and one insert under the subscription's own lock; nothing runs at a period's end. A read is one scan of the merchant's log, cached for 10 minutes.

Checks:
- OR-J42-S30: each MRR statement reads `mrr_log` once, by an index-only scan naming the merchant.
- OR-J42-S61: nothing is written at a period end. OR-J42-S63: one customer's subscriptions change at once without waiting.

### 8. Abuse protection
Does not apply: MRR has no entry point of its own.

### 9. Destructive-action safeguards
Does not apply: MRR records what the subscriptions did; a prune moves it as a `correction`.

### 10. Consistent time
Facts are dated by their writer's instant, a subscription's entry by its start when its provider dates that earlier, a history's by each bill's period start, in UTC; no fact is dated after its write. A read groups them into the merchant's days and months in its `accounting.timezone` (IANA, default UTC), so a change of zone needs no rebuild. A price on a calendar cadence divides by its months, never by days; any other window uses 730.485 hours a month.

Checks:
- OR-J42-S06 reads a past local day across a daylight-saving change; OR-J42-S30 every MRR measure in UTC and in a non-UTC zone.

## Tests

- OR-J42-S01–S08: movements once per change and normalised per currency; a cancellation at period end shown and cleared; scheduled contraction applied or reversed; a Stripe portal cancel and resume; a CCBill upgrade; MRR at a past day; an engine upgrade; a prune recorded as a correction.
- OR-J38-S14–S16: the PSP imports' ended subscriptions as their providers state them.
- OR-J60-S14, S22: a read of NMI writes a subscription's history from its start at what each cycle charged; one no read has dated is in no movement until its read does. OR-J56-S01: a CCBill renewal names the price of a subscription of unknown start, which adds no MRR until DataLink's history states the start. OR-J42-S57: the history a read writes from a stated start is the history the live changes wrote.
- OR-J42-S11–S15, S17–S19, S21, S23: at-risk MRR as past due (recovered, then churned), needing a payment method then past due, a card expiring and delinquency read from state, unverified, a case closed churned at the end of a past-due Stripe cancel, a new default card, an upgrade, a restore, and a card cleared while canceled. OR-J42-S58: a renewal whose charge is unknown is at risk as unverified from state, for its current period only.
- OR-J42-S30: every MRR measure reads the log once, on its index. OR-J42-S32, S33: MRR leaving a product, a currency and a customer; a refund that revokes access is no churn; the cancel after it is.
- OR-J42-S34–S36: a cancellation at period end counts at its end with no job and a resume removes it; an add-on turns the churn into contraction; at-risk MRR follows a price change during a case.
- OR-J42-S60–S64: a cancel, a resume and a cancel keep both decisions with their own type, reason and actor; nothing is written at a period end; a restate is idempotent and the log refuses other changes; one customer's subscriptions change at once; a write stamped before the latest fact lands after it.
