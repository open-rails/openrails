# Recurring revenue (MRR)

OpenRails records monthly recurring revenue as subscriptions change: one movement per customer and currency whose MRR changed, each cancellation at period end as a movement dated at its end, and the MRR at risk for a subscription's status. Every measure is computed from these facts when it is read. Subscriptions themselves are [subscriptions](subscriptions.md); the measures, reports and dashboard that read MRR are [reporting](reporting.md). Integration guide: [subscriptions](../client.md#subscriptions).

## Concepts

- **MRR**: what a live subscription adds to monthly recurring revenue, in its price's currency (`subscription_mrr`, served as `mrr`).
- **Movement** (`mrr_movements`, with `mrr_movement_lines` per subscription): one change of a customer's MRR in one currency, of a kind: `new` (from none, the customer never having paid for a subscription; or a first MRR in this currency while another has MRR), `reactivation` (from none after MRR in it; or, the customer having MRR in no currency, after it paid for an earlier subscription, whether or not its end is known: a receipt, an approved charge, or the approved checkout its source recorded at its start; that unknown end stays unknown and moves nothing), `expansion`, `contraction`, `churn` or `correction`. A subscription no read of its provider has dated is in none until one does.
- **Scheduled movement** (`mrr_movements.scheduled`): a cancellation at period end, written when it is decided and dated at its end; it counts once that instant passes. A scheduled price or seat change (`scheduled_changes`), or a price migration's pending move (from its rule, `price_migrations.unit_mrr`), is priced when read.
- **At-risk case** (`mrr_risk_cases`, with an `mrr_risk_episodes` row per reason and one of reason `any`): a subscription adding MRR while its status puts it at risk, closed `recovered`, `churned` or `superseded`.

## How it works

**Amount.** A provider-run subscription with provider terms counts what the provider charges (`mrrhistory.TermsMRR`: the charge for all seats over the provider's cycle, in its currency, `LineMRR`; terms that differ from its price raise `life.subscription.price_mismatch`). Its terms are the versions of its provider schedule (`provider_schedules`), one per change, each in force from its first due until the next one's (before the first, the first), while it bills the subscription's price. Otherwise a subscription's monthly recurring revenue is its price's list amount per seat normalised to a month (`mrrhistory.PriceMRR`): divided by its calendar months or by a named cadence's (720, 2160, 4320 and 8760 hours are 1, 3, 6 and 12), times 52/12 for a week, or for any other window times 730.485 hours, the average Gregorian month, over its hours; rounded to a native unit once, times its seats, in the price's currency, and held at 10^15 native units. Provider discounts are not seen. The metrics `mrr` measure and the fleet view sum these levels. Seats are at most 10,000. It counts while the subscription is live, or canceled with its end ahead, and is 0 while pending, ended, in a trial (a price with a trial phase counts from the subscription's first renewal), or while no source has recorded its start. A Stripe `trialing` subscription is mirrored as `active` and counts at list price, since no trial is recorded for it.

**Movements.** Go writes every MRR fact, in the transaction of the change that causes it, through `internal/modules/mrrhistory`; the database keeps the tables and their checks, and the metrics sum them. Every writer of a subscription calls `mrrhistory.Track` with the row before and after its write: it keeps `subscription_mrr` (each subscription's level, its end and its status reasons, dated by the writer's `updated_at`) and queues the customer on the transaction's commit work (`db.CommitWork`, stage MRR, before the balance actions and the event log). Just before the commit the stage settles each queued customer, merchants and then customers in id order, each under an advisory lock of its own while holding the merchant's shared: one `mrr_movements` row per currency whose MRR changed, dated at the latest change and never before a movement already recorded, with one `mrr_movement_lines` row per subscription carrying the movement's instant and currency; the `recorded_` columns then hold what the movements count. A transaction OpenRails does not commit (a host's) settles at each write. A subscription moving to another product or currency leaves one and enters the other; at an equal MRR the lines stand alone. The kind is the customer's, from its MRR at the change: the sum of its movements dated by then, whatever order they were written in: `new` (first MRR), `reactivation` (MRR again after none), `expansion`, `contraction`, `churn` (to none; `voluntary` for a customer's or merchant's cancel) or `correction` (a prune). `customer_logo_delta` counts the customer's first currency gained and last lost. A cancel and the subscription replacing it in one transaction are one movement, caused `upgrade` when one is.

**History from a provider read.** An import books nothing at its instant: a subscription it lands adds no MRR until its provider is read. When a read of the provider settles a subscription (its start, the bills it paid, its end, its terms), `mrrhistory.Restate`, in the read's transaction and under each customer's lock, writes its MRR history again from those facts: from its start, each bill at what it paid over the cycle its line states (`LineMRR`, a change dated at the bill's period start), a stretch no bill paid at the version of its provider terms in force then, else its price's; to its end when that came by the read, by its cancel cause, and an end ahead as a scheduled movement. It runs to the subscription's first live change at what it added then (a scheduled end whose instant has passed is one, so the history never ends it again), else to the read at what it adds now. The customer's movements a history wrote (`imported`) are written again with it, each classified by the customer's MRR then as a settlement classifies, live movements included and left as written; the rows are recorded, so the commit settles nothing of them but their risk. It then recounts the `life.subscription.price_mismatch` finding of each price and terms it touches. A subscription no read has dated (`started_at` NULL) adds no MRR and is in no movement until a read settles it; it then enters at its start: its provider's, else the earliest evidence OpenRails holds (its period, a charge, its cancel decision, its end, its record). One whose price no source recorded adds nothing until the price is known.

**Cancellations at period end.** Every settlement of a customer deletes its scheduled movements dated after the change and writes them again from its subscriptions' ends, in time order: churn, or contraction when other MRR stays. A resume removes it, a seat or price change while canceled reprices it, an add-on bought before the end turns its churn into contraction, and a prune removes it. Nothing runs at the end: a read is bounded by its own instant, so the movement counts from its date, and a subscription's MRR is its level while its `ends_at` is ahead. Once the end has come, the row keeps its level and end until the subscription adds MRR again, so a settlement dated before the end writes its churn again. `trg_subscriptions_track_cancellations` keeps each cancel decision in `subscription_cancellations` and the resume that reverses it; a subscription inserted canceled (an import) records its decision at `canceled_at`, else at its insert while its access runs, and an ended one with no decision date none. A book's end of a row no read has settled dates its decision as the book does, else by the end. Every decision is dated (`decided_at`).

**Reads.** The metrics read the facts at query time ([reporting](reporting.md)): movements by `(merchant_id, occurred_at)` and `(merchant_id, cohort_at)`, lines by `(merchant_id, occurred_at)` (the index covers each line's subscription, movement, cause and price: committed MRR joins the subscription to its cancel decisions, the plan measures each price to its plan), cases by `closed_at` and episodes by `entered_at` and `left_at`, each an index-only range scan. A snapshot sums the rows before each edge in one scan; nothing is summed across currencies. Results are cached 60 seconds by merchant and plan, in Redis when configured. A merchant past about a million movements is the point for a monthly close; there is none.

**At risk.** A subscription adding MRR is at risk while `past_due`, `needs_payment_method` (`awaiting_method`) or `unverified` and `unconfirmed` (one awaiting its provider is our stale record, not the merchant's risk), from its own status (`subscription_mrr.risk`; canceled at its period end it keeps them until its MRR ends), and, read from state alone, `card_expiring` (the card OpenRails charges expires by its period end: an engine subscription's own card or the customer's default; an NMI schedule's only when the subscription names it; never an `unverified` provider-run one's, whose period end is its source's claim) or `delinquent` (its customer, in its currency). The reads of MRR at risk now (the subscription's `mrr_risk`, the list's `at_risk` and `risk_reason`, and `mrr_at_risk` from the query's instant on) take all five from state in one SQL query. The status reasons keep history: the commit's settlement opens a case with the first reason, an episode per reason and one of reason `any`, and closes it `recovered` (healthy again while adding MRR), `churned` (its MRR ended; `voluntary` for a customer's or merchant's cancel) or `superseded` (a prune, an upgrade, a change of currency). A change of the subscription's MRR while at risk ends its open episodes at the old amount and begins them at the new. A cancellation at period end closes the case `churned` at the end, written then; a resume before it reopens the case. `card_expiring` and `delinquent` keep no history.

## Interfaces

- HTTP and Go: Merchant routes serve `mrr` on each subscription, with its scheduled change, and `mrr_risk`; `scheduled_change_before` lists the subscriptions whose MRR is scheduled to change by a date (`subscription_mrr.ends_at`, the scheduled changes and the price migrations' pending moves, each priced by the MRR of a seat of its price, `scheduled_changes.unit_mrr` or `price_migrations.unit_mrr`). The subscription routes and their `Client` methods are in [subscriptions](subscriptions.md#interfaces).
- Metrics: the `mrr` family, committed MRR (`cmrr`) and the MRR movement, retention and at-risk measures ([reporting](reporting.md)).
- Configuration: the merchant's `accounting.timezone`.
- Jobs: none.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: MRR calls no payment provider.

### 2. Agreement with providers
MRR follows the subscriptions as they mirror their providers: a provider-run subscription's MRR moves when converge records its change, a Stripe portal cancel and resume included. Provider discounts are not seen, and a Stripe `trialing` subscription counts at list price.

Checks:
- OR-J42-S01–S10 include a Stripe portal cancel and resume and a CCBill upgrade.

### 3. Exact money
MRR is an integer in the price's native units, rounded once (`mrrhistory.Monthly`), held at 10^15 native units, and never summed across currencies; a customer's movement is per currency.

Checks:
- OR-J42-S01–S10: movements normalised per currency.

### 4. Access control and tenant isolation
MRR is served on the merchant's subscription routes and read through its metrics routes, each with their permissions. Every query in `mrr.sql` names `merchant_id`; the cache keys by schema and merchant.

### 5. Contracts match the code
`billing.SubscriptionMRR`, `MRRRisk` and the subscription list's `scheduled_change_before`, `at_risk` and `risk_reason` are in `api/go.txt` and `api/openapi.json`; the tables are in `api/schema.txt`.

Checks:
- `go run ./scripts/contracts` shows no removed or changed line here.

### 6. Data lifecycle
State: `subscription_mrr`. Permanent: `mrr_movements`, `mrr_movement_lines`, `mrr_risk_cases`, `mrr_risk_episodes`; a scheduled movement is deleted only by a later settlement of its customer, while its date is ahead. None is partitioned. A merchant archive carries the MRR tables as written, and nothing derived from them needs proving. Movements and lines are immutable to SQL except a scheduled or imported one, which its writer deletes and writes again, and an unknown cause, which a later read may fill in once.

Checks:
- Table comments carry the `Retention:` rule in `internal/retention/tables.go`.
- Each table is in `internal/merchantarchive/owned_tables.go`.

### 7. Work scales with activity
MRR is written by its writers' transactions as subscriptions change, each customer's movements once before the commit; nothing runs at a period's end. A read is one range scan of the facts up to its instant: a merchant's whole history, cached for a minute.

Checks:
- OR-J42-S30: every MRR measure reads its facts by index-only range scans bounded by their instant, once per statement.

### 8. Abuse protection
Does not apply: MRR has no entry point of its own.

### 9. Destructive-action safeguards
Does not apply: MRR records what the subscriptions did; a prune moves it as a `correction`, and supersedes what it scheduled.

### 10. Consistent time
Movements are dated by the writer's `updated_at`, a subscription's entry by its start when its provider dates that earlier (as a read's history does), or the end a cancellation runs to, in UTC. A read groups them into the merchant's local days and months in its `accounting.timezone` (IANA, default UTC): month ends and daylight saving follow the zone, a change of zone needs no rebuild, and no MRR writer depends on a zone. A price on a calendar cadence divides by its months, never by days; any other window uses the average Gregorian month (730.485 hours).

Checks:
- OR-J42-S06 reads a past local day across a daylight-saving change; OR-J42-S30 every MRR measure in UTC and in a non-UTC zone.

## Tests

- OR-J42-S01–S08: MRR movements once per change and normalised per currency; a cancellation at period end shown and cleared; scheduled contraction applied or reversed; a Stripe portal cancel and resume; a CCBill upgrade; MRR at a past day; an engine upgrade; a prune recorded as a correction.
- OR-J38-S14–S16: the PSP imports' ended subscriptions as their providers state them.
- OR-J60-S14, S22: a read of NMI writes a subscription's history from its start at what each cycle charged; one no read has dated is in no movement until its read does. OR-J56-S01: a CCBill renewal names the price of a subscription of unknown start, which adds no MRR until DataLink's history states the start. OR-J42-S57: the history a read writes from a stated start is the history the live changes wrote.
- OR-J42-S11–S15, S17–S19, S21, S23: at-risk MRR as past due (recovered, then churned), needing a payment method then past due, a card expiring and delinquency read from state, unverified, a case closed churned at the end of a past-due Stripe cancel (Stripe ending the subscription at once changes neither the case nor the MRR; no resume reopens it), a new default card, an upgrade, a restore, and a card cleared while canceled.
- OR-J42-S30: every MRR measure reads its facts on indexes. OR-J42-S32, S33: MRR leaving a product, a currency and a customer; a refund that revokes access.
- OR-J42-S34–S36: a cancellation at period end counts at its end with no job and a resume removes it; an add-on turns the churn into contraction; at-risk MRR follows a price change during a case.
