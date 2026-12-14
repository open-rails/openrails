# Subscriptions

Recurring agreements between a customer and one price: start, renewal, cancel and resume, plan and seat changes. The MRR they move is [recurring revenue](mrr.md). Retries are in [dunning.md](dunning.md); the starting invoice is in [invoices.md](invoices.md); price migrations, which move subscribers to other prices at renewal, are in [catalog.md](catalog.md#moving-subscribers-to-other-prices-and-products).

## Concepts

- **Owner** (`subscriptions.OwnerOf`): `engine` (OpenRails charges and duns),
  `nmi_schedule` (NMI charges, OpenRails duns), `provider` (Stripe Billing or
  CCBill charge and retry; OpenRails mirrors).
- **Status** (`lifecycle.Status`): `pending`, `active`, `past_due`,
  `awaiting_method`, `unverified`, `canceled`; the middle four are live. A
  period-end cancellation keeps `status = active` with
  `cancel_at_period_end = true` and `ended_at = NULL` until
  `current_period_ends_at`, when the billing pass's
  `openrails.subscription_period_end` scan transitions it to `canceled` with
  `ended_at = current_period_ends_at` and emits its deferred
  `subscription_ended` notice and `subscription.ended` host event.
- **Unverified reason** (`subscriptions.unverified_reason`, `billing.UnverifiedReason`): `awaiting_provider` from entry until a read of the provider succeeds, then `unconfirmed` (the read could not tell). Only `unconfirmed` is at risk and escalates (`subscription.terms`, subject `unverified`).
- **Renewal terms** (`PrepareRenewalTerms`): the subscription's price version (immutable: a terms edit writes the next one) for its seats, at its cadence; an engine renewal keeps the name and credit promise of its latest invoice line and counts a calendar cadence from its stored anchor (`subscriptions.calendar_anchor_at`: the purchase, the in-place upgrade, or the renewal where its current calendar cadence began, written with that period); a current period off that calendar renews nothing. A due plan change or price migration takes the new price's as they stand, a new calendar cadence counting from that renewal.
- **Scheduled change** (the subscription's `pending_` columns): the one change of the customer's or staff's own awaiting renewal: a plan or seat change. Scheduling, canceling and applying it are `subscription_changes` of kind `pending_change`. A price migration's move is computed from its rule and reads as the scheduled change (`source` `migration`) while none of its own is pending ([catalog](catalog.md#moving-subscribers-to-other-prices-and-products)).
- **Engine renewal grace** (`EngineRenewalGrace`): access past the boundary
  while the renewal decides, `min(24h, max(2h, period/10))`.

## How it works

**State machine.** `lifecycle.Apply(snapshot, event)` is pure: next snapshot and
effects, no clock, database or provider. Callers lock the row
(`GetSubscriptionByIDForUpdate`), call `subscriptions.Transition`, run
`ApplyEffects` (grant, end access, dunning, provider cancel, notify) and persist
in one transaction. Only a payment extends the period; only a decline or a
proven NMI skip opens dunning; a clock alone reaches only `unverified`. Creation
sets the first state directly (`createMembershipCore`). Every write of a
subscription goes through `subscriptionlog.Write`, which records what it changed
in the same transaction: status, paid-period, price and card changes in
`subscription_changes` (one row per change, by `kind`), cancel decisions, verification rows, the
stored-card check and a landed subscription's orphan records.

**Enrollment.** A customer buys a recurring price through a checkout session. Once paid, `invoices.Service.fulfil` calls `CreateMembershipTx` with frozen `InitialMembershipTerms` and records a recurring `mandates` row; it is engine-owned unless the provider enrolled it (`invoices.Charge.Enrolled`). `subscriptions_customer_id_tier_group_key` and its product twin allow one live engine-owned membership per tier group, and an engine change's membership slot (`intents.MembershipSlot`) refuses one beside any live subscription of the product, owned access, or another purchase whose payment is in progress ([ownership](checkout.md#ownership)); a provider-owned subscription (a book's, an adoption's, a CCBill sale's on an open purchase) lands beside what the customer holds, as its provider bills it either way. A calendar price fixes its anchor at the first payment ([billing intervals](../client.md#catalog)).

**Engine renewal.** The hourly billing pass's `openrails.dunning` scan
(`ListDueDunningMerchants`, then `ListDueDunningSubscriptions` in each
`RunInMerchantScope`) calls `Collector.AdmitDueSubscriptionCollection`. Under
customer and subscription locks it replays an unresolved
`subscription_collection`; refuses during an upgrade
(`ErrRenewalHeldByUpgrade`), before
`EngineCollectionDue` or past `EngineRenewalAdmissionEnd`
(`SelectEngineRenewalPeriod`: the period's end, or for an active subscription
the end of its renewal grace when later, so a late pass still collects an
hourly period its member held; a dunned subscription keeps the period end and
goes to the operator through `renewal.stalled`); takes its renewal terms (`PrepareRenewalTerms`),
with any due scheduled change; opens the renewal invoice (`invoices.OpenRenewal`); and enqueues
the operation keyed by `SubscriptionCollectionKey`. The
`openrails.provider_operation` job charges; payment, invoice and `RenewMembership`
commit with its terminal outcome (`CommitsTerminalOutcome`). An unchargeable
card leaves the invoice to the customer (`awaiting_method`). A saved NMI card whose
vault NMI answers missing (`E_NOT_FOUND`) before the charge keeps the renewal
retrying and raises `card.missing` for the operator to check the PSP
credentials, then ask the customer for a new card; it closes when the renewal completes. A renewal past grace
with nothing sent is held, access kept by default (`access_while_renewal_held`),
and reported as `renewal.stalled` (under the merchant's `hold.controls` when its writes hold it). With `suspend`, access ends at the allowance
while nothing is sent. An NMI charge sent but still unresolved keeps access
under either policy. Payment supersedes that grace; a decline follows
`access_during_dunning`; proven nonexecution restores the held-renewal allowance.
An engine NMI renewal refused for the merchant's account or request (410, 411, 440, 441, 460), including a lost answer read from NMI's order, is held: it adds no dunning or customer notice, an active member's access follows `access_while_renewal_held` (an already `past_due` member keeps what its dunning policy gives), and it is sent again only after a backoff of two hours doubling to a day (`intents.MerchantRefusalBackoff`, its renewal invoice's `next_collection_attempt_at`) until its period elapses. a `payments.failing` incident tells the operator while the refusals continue; 300 and 461 follow dunning.

**Provider-owned renewal.** Webhooks wake `openrails.subscription_converge`, which applies the provider's state. The due pass moves a provider-billed subscription whose paid period ended before its rail's deadline to `unverified`, access kept (`AskProviderOverdueRenewal`): 24 hours for an NMI schedule (`reconcile.NMIRebillDeadline`), 48 for Stripe and CCBill (`reconcile.PeriodGrace`), unless its PSP is stale: a renewal after its PSP's known-through is not overdue ([payment providers](payment-providers.md#staying-in-sync)). Only a renewal advances the period; a payment recorded since its end is none. Its PSP's `openrails.psp_reads` job reads it ([missed callbacks](payment-providers.md#staying-in-sync)); an NMI cycle that read leaves with no attempt is decided from NMI's records of it, and a proven skip is collected (`CollectSkippedRenewal`). Solana renewals are the cranker's pulls ([payment providers](payment-providers.md)).

**NMI schedules in dunning.** NMI never stops a schedule on a decline: it charges the same card every cycle. A renewal NMI declined enters OpenRails' dunning; when the retries fail, the subscription ends and its NMI schedule's delete is queued (system origin: sent under full writes). A decline the customer must fix (a closed or invalid card) pauses the schedule at NMI (`nmi_schedule_pause`, Direct Post `update_subscription` `paused_subscription`), so no charge is resubmitted on that card. A new card on the schedule, swapped on or reissued in place, resumes it whoever paused it (NMI's card updater pauses on a closed account); the resume reads the flag first, after any earlier pause or resume of the schedule still being written (`SubscriptionSchedulePauseUnderway`), and a pause re-reads the subscription under its lock just before writing, so a card change that committed first holds it (OR-J16-S201). A wait that outlives its window ends the subscription and deletes the schedule.

**Cancel and resume.** Customers cancel at period end (`Service.CancelSubscriptionForCustomer`), giving no reason: why they left is the host's to ask, in User Intelligence, and OpenRails stores none of their words; staff use `AdminSubscriptionService.CancelSubscription` (`revoke_access`, `account_deletion`). Access runs to the boundary unless immediate or a chargeback; any provider stop is an operation. An NMI delete waits until 48 hours before the rebill (`NMIDeferredDeleteAt`), a system cancel 24 hours, never later than 48 hours before the rebill (`SystemDeleteCoolingOff`); a card renewal in flight does not block cancellation. A later successful charge grants its paid period while the subscription stays canceled; an immediate access revoke refunds the charge instead. A submitted Solana renewal still refuses cancellation (`payment_in_progress`). `Resumable` allows undoing a cancel on a reversible rail in the paid period (engine, Solana: only the customer's own), never a final one (`CancelFinal`: a merchant's, a chargeback's, one its provider confirmed or OpenRails ended there, a start that never paid), whose `cancel_mode` is `destructive` on every rail; a Stripe resume is a `stripe_resume_subscription` operation committed with it, refused before anything commits when Stripe cannot be told now (provider writes off, Stripe not configured, or a key that cannot write). A Stripe cancel sets a paid-up (`active`) subscription to cancel at period end; any other it ends at Stripe now, which stops the retries of its open invoice, so the customer's cancel ends the subscription (`status` `ended`, `cancel_mode` `destructive`, not resumable), its access still running to the period end. A cancel Stripe reports delinquent when it is sent is ended the same way before Stripe ends it, so no resume is answered for a subscription Stripe ended. An NMI resume and the deferred delete decide under the subscription's lock: the delete checks the subscription is still canceled with its delete pending just before it sends, and a resume refuses while that delete is claimed or unread (`SubscriptionNMIDeleteUnderway`), superseding one not yet claimed and clearing its marker in the reactivation's transaction (OR-J17-S201). A Stripe cancel or resume supersedes the opposite one not yet sent, and waits, unattempted, while an earlier one of its subscription is in flight or unresolved; each is ordered by when it was inserted under the subscription's row lock, so Stripe ends as the last one committed. A pending resume keeps a pull from reading Stripe's standing `cancel_at_period_end` as a new portal cancel, and a pending cancel keeps one from reading its absence as a portal resume.

**Plan and seat changes.** `Collector.ChangeSubscription` routes by owner:

- Engine upgrade, now: new price × seats − unused credit (`QuoteModelBUpgrade`),
  mutating the existing subscription in place via `UpgradeEngineInPlaceTx`
  (preserving `SubscriptionID`, checkout session, and payment method link) with a
  fresh period and an adjustment invoice, written when the charge completes. The
  customer's charge refreshes the recurring mandate (`ReplaceMandate`), one
  waiting for consent included. An upgrade accepted before upgrades kept their
  membership names a successor (`InitialMembershipTerms.Successor`); it decodes
  as recorded and completes in place too.
- Engine seat increase, now: added seats to period end (`QuoteSeatIncrease`).
- An engine change charged now that is not sent within 24 hours of its acceptance, or by the end of the period it prorates, expires uncharged.
- Engine seat decrease, downgrade or staff change: a pending change the
  renewal applies, charging and refunding nothing.
- An engine pending change, and its preview, is refused with 409 `subscription_change_renewal_due` once the current period has ended: the renewal already due settles on its old terms first, so a change never reprices a period that began before it.
- Other rails: Stripe and NMI schedules (`tier_change`),
  with no staff upgrade; CCBill and Solana change only by the customer's own step.
- Seats exist only on fixed-hour engine NMI and Stripe rows; calendar prices
  do not support per-seat changes. One unresolved change owns a subscription: its `Idempotency-Key`
  replays it; an unresolved provider outcome answers 202 `processing`, and one
  awaiting the customer `requires_action` (`next_action`), which `/confirm` finishes.
- The unused credit counts only what the customer kept: refunds and
  chargebacks of the period's charges (those paying an invoice whose line's
  service starts at the current period's start) shrink it by their share.
  Engine, NMI schedule and Solana upgrades apply it; Stripe and CCBill work out
  their own proration. A Solana upgrade credits only what its transfers paid
  for the period, a pulled renewal's included (`GetSolanaPeriodPaidAmount`).

## Interfaces

- Go: `Subscriptions.List`, `Subscriptions.Get`, `Subscriptions.Cancel`; every other staff route below is HTTP-only (`POST /v1/subscriptions/{id}/change`, …).
- `/v1/subscriptions`: `GET`, `GET /{id}`, `GET /{id}/history`,
  `GET /{id}/change/options`, `PUT /{id}/payment-method`, `POST` on
  `/{id}/cancel`, `/{id}/resume`, `/{id}/change`, `/{id}/change/preview`.
- `/v1/me/subscriptions`: `GET`, `GET /{id}`, `GET /{id}/change/options`,
  `PUT /{id}/payment-method`, `POST` on `/{id}/cancel`, `/{id}/resume`,
  `/{id}/change`, `/{id}/confirm`, `/{id}/change/preview`, `/{id}/retry-now`.
- Events ([events](../client.md#events)): `subscription_started`, `subscription_renewed`, `subscription_ended`, `subscription_canceled`, `subscription_changed`, `payment_method_failed`, `payment_method_update_required`.
- Config: `dunning_policy`; the destructive-action breaker's quotas are fixed; the merchant's controls (`openrails merchant writes full|limited|readonly`, [merchant controls](../standalone.md#merchant-controls)).

## Guarantees

### 1. Exactly-once provider calls

Each provider write is a `provider_intents` row committed with its job before it is sent: `subscription_collection`, `initial_membership`, `tier_change`, `provider_cancel` (NMI delete, Stripe cancel or CCBill cancel), and a Stripe resume (`stripe_resume_subscription`, committed with the local resume). Keys are deterministic; an ambiguous outcome is verified, never resent.

Checks:
- `provider_intents_open_subscription_collection_key` and
  `provider_intents_subscription_collection_slot_key` in `0001_schema.up.sql`.
- `DecodeSubscriptionCollectionPayload` refuses contradicting terms.
- OR-J13-S02, OR-J14-S02: one charge; OR-J14-S05: survives death before ack.

### 2. Agreement with providers

Webhooks only wake a converge that reads the provider. A decline for a paid or canceled period is ignored, a payment on a row canceled by decision goes to refund review (`lifecycle.ErrTerminal`), one on a lapsed (`expired`) row, or on a member's cancel (`user`) of a schedule the provider charges (Stripe, CCBill), restores it, and missing facts lead only to `unverified`. A subscription no source dated takes its first period from its provider's read (`PeriodStated`, [batched reads](payment-providers.md#batched-reads)). An end the provider confirmed is stored as `provider` and one whose first payment never completed as `abandoned`, so read back they stay decided: neither a payment nor a resume reopens them. A CCBill cancellation, from its webhook or a DataLink row, is its member's (`user`) only when CCBill dates it before the paid time ran out (CCBill records a failed rebill's cancel when the paid time runs out, and documents no member reason), a failed payment (`expired`) only when CCBill states a failed rebill (`failedRB`, or a Failed Rebill reason), and otherwise, an expiration or a status read's end too, of `unknown` reason, never voluntary by default; a status read's 1 is its member's, as CCBill documents it. A pull dates the cancel by CCBill's cancel date. Its reactivation or next renewal restores a lapse or an `unknown` end, never a member's cancel. An immediate end reported later on an already canceled row ends its access then, and keeps the kind it was canceled with. A charge on a row ended by decision is raised as `pull.charge.after_cancel` for refund review. A Stripe price move settles from Stripe's record (`ProviderMovedPrice`).

Checks:
- `lifecycle.Apply` gives no effects for a stale `RenewalPaid` or for
  `RenewalDeclined` on a canceled row.
- `RenewalOverdue` and `DunningStale` reach only `unverified`.
- OR-J17-S04 (late callbacks); OR-J15-S18, OR-J15-S19 (ends only on not-found); OR-J38-S75 (a provider-confirmed end is not reopened by a later renewal); OR-J38-S79, S80, OR-J56-S07, S08 (a CCBill cancel is its member's only when CCBill dates it inside the paid period, else `unknown` and restored by a rebill); OR-J38-S81 (a later failed-rebill cancel keeps a decided end's kind; CCBill's rebill restores a member's cancel, never a chargeback).

### 3. Exact money

Terms are integer micros; `RenewalTerms.Validate` requires an exact rail-minor amount (`NativeToRailMinorExact`), and `DecodeSubscriptionCollectionPayload` requires `AmountMinor` to equal it; `SeatAmount` refuses overflow. Proration rounds once to a rail minor unit for the customer, in one currency.

Checks:
- `prorateCredit` and `QuoteSeatIncrease` in `proration.go`.
- `critical/renewal_test.go` pins a $10 renewal as Stripe `amount` 1000;
  `critical/subscription_change_contract_test.go` pins 1500 and NMI `"20.00"`.
- OR-J14-S04: a later price edit leaves an admitted charge as is.

### 4. Access control and tenant isolation

Staff routes need `merchant:customer:read` or `merchant:customer:manage` by `Level`, or a `root:` twin. Customer routes refuse another customer's row (`ownSubscription`). Queries name `merchant_id`; the due pass uses `RunInMerchantScope`.

Checks:
- `Route.Needs` in `internal/http/routes/permissions.go`.
- `ownSubscription` answers `resource_not_found` for another's id.
- OR-J16-S05: a failing pass holds back no other merchant's renewal.

### 5. Contracts match the code

Routes are declared once (`internal/http/routes/subscriptions.go`); the
in-process `Client` reaches the same handlers, so both answer alike. Snapshots:
`api/go.txt`, `api/openapi.json`, `api/schema.txt`; statuses and cancel types
are CHECK constraints.

Checks:
- `go -C tools run ./contracts` shows no removed or changed line here.
- `Subscriptions.List`, `Get` and `Cancel` are the Go operations; the other staff routes and the `/v1/me` routes are HTTP-only.

### 6. Data lifecycle

State: `subscriptions`, `psp_reads`. Permanent: `mandates`; cancel decisions are the MRR log's ([MRR](mrr.md)). Rows (25 months): `subscription_changes`, but for its `terms` and `pending_change` changes, which are permanent. Subscriptions soft-delete (`deleted_at`); no partitioned table is read.

Checks:
- Table comments carry the `Retention:` rule in `internal/retention/tables.go`.
- Each table is covered by `internal/merchantarchive/schema.go`.

### 7. Work scales with activity

The due pass reads partial indexes on due instants ([dunning](dunning.md)) and pages 500 merchants; a row it leaves unchanged is due again at the next hourly pass. Operations wake at `next_attempt_at`; webhooks coalesce.

Checks:
- `ListDueDunningMerchants` and `ListDueDunningSubscriptions` read due instants.
- OR-J14-S01: none before the boundary; OR-J14-S70: misses read without a sweep.

### 8. Abuse protection

`/v1/me/subscriptions` writes share the `subscribe` bucket (20 per minute, 64
KiB, captcha when configured; [limits](../standalone.md#abuse-limits)). A customer's cancel is
admitted against the destructive-action breaker in its own transaction and counted by its status
transition ([quotas](../standalone.md#destructive-action-breaker)). `retry-now` passes
the card-testing ledger; `AdminOperationOffChannel` caps staff changes.

Checks:
- `ClassifyBucket` maps POST/PUT/DELETE `/v1/me/subscriptions*` there.
- `CancelCustomerSubscription` calls `Admissions.AdmitTx` before any change, under the breaker's lock.

### 9. Destructive-action safeguards

Staff cancels run in `destructive.RunLocal` (`CancellationCommand`, keyed by the `row_version` it was decided on; it runs only while the lifecycle state is the one staff saw). A staff cancel needing a provider stop cancels locally at once; while destructive actions are disarmed its stop waits on the `disarmed` control's hold and arming releases it. A customer's own cancel is never held by the arming: its NMI delete or CCBill cancel runs disarmed. Past the destructive-action breaker's quota it is refused `429`, and while its scope is tripped its provider stop waits on the trip's `hold.breaker` incident. A due end (`EndDue`) holds under `mode=limited` or a closed gate, under that cause's incident.

Checks:
- The runner's kill switch passes `isAcceptedCustomerCancel` intents; the breaker holds them while tripped but counts them only at the cancel.
- OR-J17-S03: a held provider delete survives process death; OR-J34-S06: a held
  webhook cancel keeps access.
- OR-J17-S25: a staff cancel goes through when a cancel and resume between its read and its run leave the lifecycle staff saw.
- OR-J17-S13: a customer's own NMI and CCBill cancels stop the provider while disarmed; OR-J17-S14: a staff cancel is still held; OR-J17-S15: six customers' cancels within an hour all stop the provider without card-removal reservations or a wave incident.

## Tests

Journeys:
- OR-J13-S01–S04: enrollment, concurrent signup, imported terms, trial fields refused.
- OR-J14-S01–S07, OR-J14-S70: boundary, concurrency, restart, frozen terms,
  process death, terms from the subscription, calendar anchor, missed renewal.
- OR-J14-S71, S72: merchant-side NMI renewal refusals skip dunning, follow the held-renewal policy, tell the operator and wait a backoff between sends.
- OR-J14-S202: a calendar cadence change keeps its anchor past a voided period, and the migration that stored anchors derives it.
- OR-J17-S01–S15: cancel and resume (a Stripe resume a `stripe_resume_subscription` operation, refused with provider writes off, sent after the cancel before it, ordered by commit, and superseded by a later cancel; a cancel Stripe has not heard survives a converge), renewal custody, held delete, callbacks, customers' own cancels unheld while disarmed and outside the card-removal budget, and a staff one held.
- OR-J17-S22, S23: a customer's cancel of a past-due Stripe subscription ends it at Stripe and is final, its resume refused before and after Stripe ends it; a cancel that finds the subscription delinquent at Stripe is made final before Stripe ends it.
- OR-J18-S01–S06: preview, stale preview, customer action, fences, seats.
- Related: OR-J04-S42, OR-J04-S70, OR-J34-S05/S06, OR-J27-S08, OR-J37-S64–S68, OR-J37-S79 (an upgrade after a pulled renewal credits what the pull paid).

Other tests: `internal/subscriptionderive` has pure derivation table tests (`internal/subscriptionderive/derive_test.go`); `internal/modules/subscriptions` and `internal/modules/checkout` rely primarily on `critical/` scenarios.

Gaps:
- OR-J18-S03 checks a seat increase's payment and card, not its amount.
- Stripe `trialing` counts at list price: no trial is recorded for a provider-run subscription.
