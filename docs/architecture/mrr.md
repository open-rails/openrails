# Recurring revenue (MRR)

OpenRails derives MRR deterministically from primary billing truth (`subscriptions`, `subscription_items`, `subscription_changes`, paid recurring `invoices` and `prices`) into two discardable, rebuildable projection tables (`mrr_movements` and `mrr_movement_lines`). Subscriptions themselves are [subscriptions](subscriptions.md); the measures, reports and dashboard that read MRR are [reporting](reporting.md). Integration guide: [subscriptions](../client.md#subscriptions).

## Concepts

- **Primary truth** (`subscriptions`, `subscription_items`, `subscription_changes`, `invoices`, `prices`): every lifecycle transition, price or seat change, item mutation, cancel decision (`cancel_action`: `decided`, `reversed`, `amended`, with `end_reason`, `to_canceled_at`, `to_ended_at`, `reason`, `actor`, `origin`), and risk transition (`kind = 'risk'` or `past_due`/`awaiting_method` status changes) is recorded append-only in `subscription_changes`.
- **Movement** (`mrr_movements`): one change of a customer's MRR in one currency, derived deterministically by `mrrhistory.DeriveCustomerMRR`: changes in one writing transaction (`tx_xid`) at one instant, or ends falling due at one instant. Of kind `new`, `reactivation`, `expansion`, `contraction`, `churn` or `correction` (a prune). A scheduled price or seat change (`pending_*` columns), or a price migration's pending move (`price_migrations.unit_mrr`), is priced when read.
- **Movement line** (`mrr_movement_lines`): one subscription item's contribution to a movement (`subscription_id`, `subscription_item_id`, `psp_id`, `currency`, `product_id`, `price_id`, `mrr_before`, `mrr_after`, `delta`, `subscriber_delta`, `cause`, `scheduled`, `stated_at`, `seq`).
- **End**: never written at expiry. A canceled subscription's MRR ends at its cancel episode's `to_ended_at`, or at `to_canceled_at` for an upgrade or an end no source dated, and is projected once when the cancel is recorded with `scheduled = true` when its end lies ahead.

## How it works

**Amount.** A provider-run subscription with provider terms counts what the provider charges (`mrrhistory.TermsMRR`: the charge for all seats over the provider's cycle, in its currency, `LineMRR`; terms that differ from its price raise `life.subscription.price_mismatch`). Its terms are the subscription's (`terms_*`) and those its `terms` changes replaced, each in force from its first due until the next one's, while it bills the subscription's price. Otherwise it is its price's list amount per seat normalised to a month (`mrrhistory.PriceMRR`): divided by its calendar months or a named cadence's (720, 2160, 4320 and 8760 hours are 1, 3, 6 and 12), times 52/12 for a week, or for any other window times 730.485 hours over its hours; rounded to a native unit once, times its seats, held at 10^15 native units. Provider discounts are not seen; a Stripe `trialing` subscription counts at list price. A subscription adds MRR while live (active, past due, awaiting a method, unverified, or canceled with its end ahead) once its start is recorded.

**Writer and rebuild.** Every writer of a subscription goes through `subscriptionlog.Write`, which appends primary truth to `subscription_changes` under the subscription's row lock and calls `mrrhistory.RebuildCustomerMRR` (or coalesces customer IDs inside `mrrhistory.WithDeferredRebuild` for batch imports and reconciliation). `RebuildCustomersMRR` takes per-customer transaction-scoped advisory locks in sorted UUID order, loads each customer's primary truth in 6 set-based queries, runs pure `DeriveCustomerMRR` with deterministic UUIDv5 row IDs, and atomically replaces that customer's rows in `mrr_movements` and `mrr_movement_lines`. A staff or system cancel reason rides on `subscriptionlog.Attribution.CancelReason` (`models.Subscription.SetCancelReason`) into `subscription_changes.reason`. No change row is dated before the subscription's latest change row, whatever clock stamped the write, so ordering by `(occurred_at, id)` is strictly monotonic.

**History from a provider read.** An import books nothing at its instant: a subscription it lands adds no MRR until a read of its provider states its start. A read or history backfill that settles subscriptions calls `mrrhistory.RebuildSubscriptionsMRR` in its transaction: each affected customer's projection is derived fresh from its current primary truth (start date, paid recurring bills excluding prorated adjustments, provider terms versions, explicit price/seat/item changes, cancel episodes, and live-money PSP rules). There is no `imported` seam and no cutoff stitching: running `RebuildSubscriptionsMRR` or `RebuildMerchantMRR` repeatedly always writes the exact same projection.

**Reads.** Every metrics statement reads directly from the two covering-indexed projection tables (`mrr_movements` and `mrr_movement_lines`) plus partial covering indexes on `subscription_changes` (`subscription_changes_cancel_episodes_idx` and `subscription_changes_risk_idx`) via `mrrhistory.WithProjection`, prepending only the CTEs referenced by the query (`mrr_mv`, `mrr_ln`, `mrr_ep`, `mrr_ep_items`, `mrr_now`, `mrr_now_items`, `mrr_rk`, `mrr_cs`, `mrr_rc`). A "now" read of named subscriptions uses `mrrhistory.NowSQL` / `NowItemsSQL` (`DISTINCT ON` over `mrr_movement_lines_sub_idx`). Results of a plan reading MRR are cached 10 minutes (`metrics.CacheTTL`) by merchant and plan, in Redis when configured; a subscription's own reads are never cached.

**At risk.** A subscription adding MRR is at risk while its risk reason is set in `subscription_changes` (`past_due`, `needs_payment_method` for `awaiting_method`, or `unverified` via `kind = 'risk'`); canceled at its period end it keeps its reason until its MRR ends. Read from state alone (`mrrhistory.RiskNowSQL`, the one definition the subscription's `mrr_risk`, the list's `at_risk` and `risk_reason`, and `mrr_at_risk` from the query's instant on read): `card_expiring` (the card OpenRails charges expires by its period end: an engine subscription's own card or the customer's default; an NMI schedule's only when the subscription names it; never an `unverified` provider-run one's), `delinquent` (its customer, in its currency) and `unverified` for an engine renewal of its current period whose charge is unknown (its open collection action `unknown_needs_verify`), since the period end it was due at. These keep no history. A case is a stretch at risk in one currency, entered with the first reason recorded as it opened: it closes `recovered` (healthy again while adding MRR), `churned` (its MRR ended, `voluntary` for a customer's or merchant's cancel) or `superseded` (a prune, an upgrade, a move to another currency). A change of its MRR while at risk leaves at the old amount and enters at the new.

## Interfaces

- HTTP and Go: merchant routes serve `mrr` on each subscription, with its scheduled change, and `mrr_risk`; `scheduled_change_before` lists the subscriptions whose MRR is scheduled to change by a date (a cancel's end ahead, the scheduled changes and the price migrations' pending moves, each priced by the MRR of a seat of its price, `mrrhistory.UnitMRRSQL` or `price_migrations.unit_mrr`, `mrrhistory.ScheduledChangesSQL`). The subscription routes and their `Client` methods are in [subscriptions](subscriptions.md#interfaces).
- Metrics: the `mrr` family, committed MRR (`cmrr`), the movement, retention, cancellation and at-risk measures ([reporting](reporting.md)).
- Configuration: the merchant's `accounting.timezone`.
- Jobs: none (the projection is maintained synchronously in the writing transaction).

## Guarantees

### 1. Exactly-once provider calls
Does not apply: MRR calls no payment provider.

### 2. Agreement with providers
MRR follows the subscriptions as they mirror their providers: a provider-run subscription's MRR moves when converge records its change, a Stripe portal cancel and resume included. Provider discounts are not seen.

Checks:
- OR-J42-S01–S10 include a Stripe portal cancel and resume and a CCBill upgrade.

### 3. Exact money
MRR is an integer in the price's native units, rounded once (`mrrhistory.Monthly`), capped at 10^15 native units, and never summed across currencies.

Checks:
- OR-J42-S01–S10: movements normalised per currency.

### 4. Access control and tenant isolation
MRR is served on the merchant's subscription routes and read through its metrics routes, each with their permissions. Every read names `merchant_id` in its index condition; the cache keys by schema and merchant.

### 5. Contracts match the code
`billing.SubscriptionMRR`, `MRRRisk` and the subscription list's `scheduled_change_before`, `at_risk` and `risk_reason` are in `api/go.txt` and `api/openapi.json`; `mrr_movements`, `mrr_movement_lines` and `subscription_changes` are in `api/schema.txt`.

Checks:
- `go -C tools run ./contracts` shows no removed or changed line here.

### 6. Data lifecycle
`subscription_changes` is permanent and append-only, archived with the merchant and kept across a merchant purge. `mrr_movements` and `mrr_movement_lines` are discardable derived projections, excluded from merchant archives and rebuilt synchronously via `mrrhistory.RebuildMerchantMRRInTx` on archive restore.

Checks:
- Their table comments carry the `Retention:` rules in `internal/retention/tables.go`.
- Archive exclusion and restore rebuild live in `internal/merchantarchive/`.
- OR-J42-S62: rebuilding is idempotent with deterministic IDs, and `subscription_changes` refuses mutation or truncation.

### 7. Work scales with activity
A write updates primary truth under the subscription's row lock and rebuilds only the affected customer's projection; batch imports and reconciliation coalesce per customer once per batch; nothing runs at a period's end. A read scans covering indexes on `mrr_movements` / `mrr_movement_lines` (Index-Only Scans), cached for 10 minutes.

Checks:
- OR-J42-S30: each MRR statement reads `mrr_movements` and `mrr_movement_lines` via Index-Only Scans naming `merchant_id`.
- OR-J42-S61: nothing is written at a period end. OR-J42-S63: distinct customers change without blocking each other, and concurrent writes to one customer serialize cleanly without deadlock or drift.

### 8. Abuse protection
Does not apply: MRR has no entry point of its own.

### 9. Destructive-action safeguards
Does not apply: MRR derives what the subscriptions did; a prune moves it as a `correction`.

### 10. Consistent time
Facts are dated by their writer's instant, a subscription's entry by its start when its provider dates that earlier, a history's by each bill's period start, in UTC; no fact is dated after its write. A read groups them into the merchant's days and months in its `accounting.timezone` (IANA, default UTC), so a change of zone needs no rebuild. A price on a calendar cadence divides by its months, never by days; any other window uses 730.485 hours a month.

Checks:
- OR-J42-S06 reads a past local day across a daylight-saving change; OR-J42-S30 every MRR measure in UTC and in a non-UTC zone.

## Tests

- OR-J42-S01–S08: movements once per change and normalised per currency; a cancellation at period end shown and cleared; scheduled contraction applied or reversed; a Stripe portal cancel and resume; a CCBill upgrade; MRR at a past day; an engine upgrade; a prune recorded as a correction.
- OR-J38-S14–S16: the PSP imports' ended subscriptions as their providers state them.
- OR-J60-S14, S22: a read of NMI derives a subscription's history from its start at what each cycle charged; one no read has dated is in no movement until its read does. OR-J56-S01: a CCBill renewal names the price of a subscription of unknown start, which adds no MRR until DataLink's history states the start. OR-J42-S57: the history derived after a read states the start matches the history written live.
- OR-J42-S11–S15, S17–S19, S21, S23: at-risk MRR as past due (recovered, then churned), needing a payment method then past due, a card expiring and delinquency read from state, unverified, a case closed churned at the end of a past-due Stripe cancel, a new default card, an upgrade, a restore, and a card cleared while canceled. OR-J42-S58: a renewal whose charge is unknown is at risk as unverified from state, for its current period only.
- OR-J42-S30: every MRR measure reads the projection tables via Index-Only Scans. OR-J42-S32, S33: MRR leaving a product, a currency and a customer; a refund that revokes access is no churn; the cancel after it is.
- OR-J42-S34–S36: a cancellation at period end counts at its end with no job and a resume removes it; an add-on turns the churn into contraction; at-risk MRR follows a price change during a case.
- OR-J42-S60–S64: a cancel, a resume and a cancel keep both decisions with their own type, reason and actor; nothing is written at a period end; rebuilding is idempotent and `subscription_changes` refuses mutation; distinct customers do not wait and same-customer writes serialize cleanly; a write stamped before the latest fact lands after it.
