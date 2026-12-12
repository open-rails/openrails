# Payment providers

How OpenRails writes to NMI, Stripe, CCBill and Solana and stays in agreement
with them. Every provider write is a durable operation recorded before it is
sent; every callback is verified and deduplicated, and a subscription or charge
event is treated as a reason to read the provider. Checkout, dunning and refunds
decide what to charge; this system decides whether a write may reach the
provider and what the provider's answer proves.

## Concepts

- **Rail**: a gateway kind, `billing.Rail`; `rails.Descriptor` (`internal/rails/descriptor.go`) declares what each does. Concrete rail adapters (`internal/rails/<rail>`) and vendor wire clients (`internal/integrations/{nmi,stripeapi,ccbill,solana}`) stay behind `internal/rails` capability interfaces; `tools/lint`'s `adapterboundary` analyzer enforces that only the owning adapter, composition roots (`internal/app`, `internal/merchantbootstrap`), test fakes, and tests import them.
- **PSP**: one merchant account on a rail, a `psps` row; its identity is `(rail, live, account_id)`.
- **Operation** (intent): one `provider_intents` row: frozen terms, an idempotency key, a status and a lease.
- **Unknown**: `unknown_needs_verify`, an operation that may have reached the provider; provider evidence settles it, with an attested or timed empty-order release for NMI checkout sales.
- **Merchant controls**: `writes` (`full`, `limited`: no system-origin writes, or `readonly`), the rebill brake on system-origin charges, and destructive arming (`internal/controls`).
- **Provider posture**: a PSP credential's proven environment; any other verdict disarms it.
- **Wake job**: a debounced River job that reads one provider object after a callback.
- **Incident**: an `incidents` row; a `pull.*` incident is what a provider read found and could not apply itself, and may offer actions a person approves; see [incidents](incidents.md).
- **Orphan**: a provider fact OpenRails cannot place, kept as an item of its cause's incident (`blocks.Keep`).

## How it works

### Writes: the provider-write ledger

Each write type is a `Handler` (`Execute`, `Verify`, `CheckRelevance`,
`Backoff`) in `internal/intents`.

1. `Store.Enqueue` (or `Runner.EnqueueAndExecute`, which runs the first attempt
   inline) records the row: frozen `payload`, its PSP (`psp_id`, a composite key
   to `psps` with `rail`), origin, and an `idempotency_key` unique per merchant.
   Its `openrails.provider_operation` wake commits in the same transaction.
2. The `Runner` claims it (`in_flight`, a lease, `attempts` bumped, and `claim_token`, which every claim and every recovery of a lapsed one increments) and beats its lease from then on; it checks the handler, `CheckRelevance`, `GateExecution`, the merchant's destructive arming and the destructive-action breaker. A refusal time fixes parks it, refunding the attempt, for `ParkRetryInterval` (5 minutes). One a hold stops (`holds.Check`: the merchant's writes or destructive arming, its disagreeing replicas, a breaker trip, a PSP's credentials, staleness or silence for an hour) blocks on the holding incident instead: pending, named in `blocked_by`, with no wake of its own, until the incident closes and releases it in that commit (`controls.Set` raising the writes or arming destructive actions, `controls.ArmBook`, a trip's reset or end, a PSP's changed configuration or answered read, or `openrails.hold_recheck` finding it cleared); each hold logged once per merchant; one that must wait (`WaitUntil`) stays pending until then with no attempt; one no longer relevant is superseded, and a collection held by write posture goes unknown and is read back.
3. An irreversible type's breaker admission (`Admissions.AdmitWrite`) sets `provider_intents.sent_attempt` under its lock, for the claim's own attempt only; a park clears it. The claim committed before `Execute` runs, so a process that dies mid-call leaves the row `in_flight` for a provider read. A charge first calls `Store.RequireClaim` on its own connection: the claim must still hold a lease beyond `ProviderCallHold` (30 s).
4. The outcome is written on a detached context (`LedgerWriteContext`):
   `succeeded`, `failed_retryable` (provably not executed), `unknown_needs_verify`,
   `failed_terminal`, or parked, only by the claim whose `claim_token` the row
   still carries. A lapsed claim's outcome is kept in `result_evidence.fenced_outcomes`
   (`ErrClaimFenced`), never applied; one reporting a provider effect after the
   operation finished otherwise raises an `operation.unsettled` incident. A lapsed
   lease becomes unknown, never a re-execution (`Store.PrepareDispatch`).
   Unknown work runs `Verify`, reads only.
   The row is the record of the write: what (`intent_type`, the subscription,
   payment or price), where (`rail`, `psp_id`, `card_vault_id`), who asked
   (`origin`, `actor`, `subject`, `credential`), who approved it and why
   (`approved_by`, `approval_reason`), who canceled it and why (`canceled_by`,
   `cancel_reason`), when it executed (`executed_at`) and the outcome (`status`,
   `last_failure_reason`, `result_evidence`). A re-enqueue that revives a
   superseded or expired row keeps its cancel record and clears its approval, as
   does a refresh that changes its origin, PSP or payload: an approval approves
   the terms it saw. Success drops the payload, which may carry card data, and
   slims the evidence to the provider's pointers and an operator's resolution,
   unless the handler's `PrunePolicy` keeps them. Each attempt's own outcome is
   not kept: application logs and incidents cover a write that keeps failing.
5. What reads cannot settle waits for `openrails intents resolve`: `--receipt`
   is read back and matched to the frozen terms; `--not-executed` needs the
   type's own non-execution proof.

A payment is money that moved. A charge's `payments` row is written in the
transaction that learns it settled (the intent's completion, a verified receipt
or callback), never before the provider call: until then the collection (the
`provider_intents` row naming the invoice or checkout session) and its
`payment_attempts` are the only record, and a decline stays there. A crash between the call and the record leaves the operation
unknown; `Verify` reads the provider and lands the one payment its pre-minted id
names. A charge has no status; a reversal's is `pending`, `succeeded` or
`failed`, and a charge reads refunded from its reversals. `payment.settled`
publishes a rail charge once, as it is written.

Per rail ([provider uncertainty](../standalone.md#provider-intents) has the full rules):

- **NMI** has no idempotency key. Local refusals and dial failures before a
  connection is obtained return `nmi.ErrNotDispatched`. Lost answers and
  non-200 responses stay ambiguous. Checkout and engine renewals recognize
  `response=3` refusal codes 300, 410, 411, 440, 441, 460 and 461 through
  `nmi.ErrSaleRefused`; engine renewals take the normal decline/dunning path.
  A charge settles only from the exact
  receipt under its invoice id, which every attempt for one period shares; an
  empty search proves nothing. Checkout sales release after 24 hours with an empty
  order search, or earlier on operator attestation, raising a high incident for
  reconciliation if money later appears. Engine renewals accept operator resolution
  from an exact receipt, a definitive decline, or an attested empty order; they
  never release automatically. An empty-order release admits the next attempt
  under the same obligation order, read before submission to catch late money.
  An unresolved NMI submission is never resent
  (`Store.ArmLostSubmissionResend` refuses any rail but Stripe).
  NMI's rate limit (Payment API `response=3`, code 301, or HTTP 429 anywhere) processed nothing: a write so answered is `nmi.ErrNotDispatched` with `nmi.ErrRateLimited`, never a decline or an attempt, and a read is sent again after the backoff, at most three times.
- **NMI pacing.** NMI publishes no limits and an immediate retry lengthens its wait, so every request is paced per account (merchant, gateway and `account_id`), whichever client sends it, custodian proxies included: at most 4 in flight per process, reads at most 2 of them, and sends spaced on one schedule per account, at most 5 a second, reads at most 3. A write reserves the next send instant, waiting at most 10 seconds; a read takes the schedule only when it is idle, waiting at most 30, so reads yield to writes. A bootstrap's bulk read goes only while no other request of the account waits, up to 10 a second and 4 at once until the account's first rate-limit answer in the process, then one at a time at the read pace for the rest of its life. A rate-limit answer shuts the account's schedule for its `Retry-After` (at most 10 minutes) or a jittered backoff from 2 seconds doubling to 2 minutes. With `Deps.Redis` the schedule is shared by every instance (`nmi.SharePacing`); the in-flight caps are each process's.
- **Stripe** requests carry an `Idempotency-Key` rooted in the operation id
  (`stripeapi.SetIdempotencyKey`). A lost renewal may replay it after
  `LostSubmissionSettle` (5 minutes), at most `MaxLostSubmissionResends` (2)
  times, inside Stripe's 24-hour key retention less margins.
- **CCBill** writes are DataLink cancels (`provider_cancel` with `rail = 'ccbill'`), status read first, and refunds of a subscription's one charge (`refund` with `rail = 'ccbill'`), status read before and after and never resent; CCBill's Refund notice books the refund.
- **Solana** plans (`De1egAFMkMWZSN5rYXRj9CAdheBamobVNubTsi9avR44`) permanently lock `Plan.Owner` and `Destinations` (the merchant's treasury) once created; changing a merchant's treasury only affects newly published plans. Hot crankers (`solana.crankers`) are whitelisted in `Pullers[4]` at `create_plan` and rotated in place via `update_plan` (`openrails solana sync-pullers`, signed by `Plan.Owner` from `solana.owners`) without touching existing subscribers. Pulls (`solana_pull`) prefer a whitelisted hot puller (falling back to `Plan.Owner` for legacy plans with empty `Pullers[4]`), record the signature and its blockhash's last
  valid height before sending, and are re-signed only once the chain proves the
  pull never landed: the finalized block height is past that last valid height
  and a history-searching status read does not know the signature
  (`RPCClient.NeverLanded`). A signature the chain reports at any commitment,
  confirmed included, counts as landed.
- **Solana subscription receipts settle at finalized.** A first payment, a plan
  change and a renewal pull are booked, and access extended, only from a
  transaction read at finalized commitment (`ChainReader.GetFinalizedTransaction`),
  and a pull's revert is classified only from a finalized read. A transaction
  that is only confirmed is landed with its settlement pending: its operation
  waits for the verifier to read again, and is never failed, re-signed or
  canceled for it. One-off
  purchases read references at finalized too.
- **Solana RPC.** A PSP's `rpc_url` is tried before the network's public endpoint. Each chain is built once per process and shared (`RPCClientFor`), so every read reuses its connections and sees its cooldowns. A not-found answer, such as a transaction the node has not finalized, is the node answering: it cools nothing, and the next endpoint is asked. Any other failed read cools its endpoint for 30 seconds (a 429 for two minutes) and goes to the next.

Money-moving types include `card_sale`, `subscription_collection`,
`manual_rebill`, `invoice_collection`, `tier_change`, `refund` and
`solana_pull`. Provider-run renewals are invoices with `collection_owner`
`nmi_schedule` or `provider`, matched to the subscription's terms and
keyed by the provider bill they record (`invoices.source_kind`,
`source_key`): a receipt recorded before replays to its invoice
([provider-managed invoices](../client.md#invoices-and-checkout)).

### Callbacks

- One handler, `handlers.Webhook`, on `POST /v1/webhooks/{rail}/{account_id}`
  and, for CCBill only, `POST /v1/webhooks/{rail}/{account_id}/{token}` (any
  other rail answers `404 route_not_found`); the path's account must equal the
  payload's. The rail's `rails.WebhookIngestor` (`internal/rails/<rail>`, Basis
  Theory's in `internal/custodians/basistheory`) checks the source, caps and
  reads the body and verifies it; a source with none (Solana, an unknown rail)
  is refused. `routeSignedWebhook` accepts a
  delivery only when exactly one PSP on that account verifies it (Stripe's
  `livemode` breaks a live/test tie).
- NMI and Stripe are HMAC-signed. Stripe's signed `t` is a time, checked within
  5 minutes (`signatureTolerance` in `internal/rails/stripe`); NMI's is a
  nonce, so an NMI replay is answered by the event's `event_id` alone. A thin
  Stripe event is read back first. CCBill signs nothing: its source address
  (the CCBill rail's `AllowSource`, before the body is read), the PSP's webhook
  token in the URL (its `CheckCandidate`, compared in constant time with the
  current token, then
  the previous one inside its overlap) and the payload's account authenticate
  it; a delivery must pass both checks. A PSP that declares `webhook_token`
  refuses a missing or wrong token (`401 authentication_required`, "Invalid
  webhook token"), unless its `require_webhook_token` is false, which still
  admits a tokenless delivery and logs a warning; a wrong token is always
  refused. A PSP without one refuses the token URL. A tokenless delivery that
  one candidate PSP of the account refuses for want of its token is refused
  for all of them (`rails.WebhookCheckResult.Veto`), never handed to a sibling without a
  token; an undeclared PSP, or one whose account another PSP holds, admits
  nothing. The source address is the
  one `trusted_proxies` resolves, so a trusted proxy can name any sender; the
  token is what a process inside that network does not hold. The request log
  writes the token segment as `{token}` (`middleware.loggedPath`); it is never
  stored with the event.
- A rotated secret or CCBill webhook token stays valid in the PSP's rotating secret ring for 24 hours (multiple rotations within 24 hours each keep their own expiry); `revoke_webhook_secret_id` revokes one retiring entry at once. A delivery is claimed in `idempotency_keys` and recorded in `webhook_events`, in the handler's transaction where possible (`MarkWebhookProcessedInTx`).
- Stripe and NMI subscription events only queue `openrails.subscription_converge`,
  which fetches the subscription; Stripe catalog events queue
  `openrails.provider_object_observe`. CCBill callbacks are not read back (its
  DataLink status read serves cancels and probes), so its payload goes through
  the lifecycle machine, one event at a time on the locked row.
- Because a CCBill callback is unsigned and applied as sent, the provider
  refresh checks it afterwards and only reports; it never changes access or
  money. Every CCBill DataLink read (the full read and each paced day) stamps
  each callback rebill it lists under its subscription (a CCBill transaction
  id is kept as its number, `ccbill.TransactionID`, since callbacks pad it
  with a zero and DataLink does not; subscription ids compare without them) with
  `payment_attempts.provider_listed_at`. A rebill a read lists before its
  callback is the read's own to record: its attempt is `observed_via`
  `pull`, and the callback adds nothing to check. After its reads each
  refresh run lists the rebills recorded from CCBill callbacks (a payment
  whose attempt is `observed_via` `webhook`; positive `rail` charges, no
  reversals) that the server received (`payments.created_at`, never the
  callback's own timestamp) between 30 days and 36 hours ago, and before the
  read reached 36 hours past them. One no read has stamped raises
  `pull.charge.unconfirmed` (high, `requires_review`, one per PSP and
  transaction, with the payment, customer, subscription and its CCBill id,
  amount and currency as evidence); a read that later lists it resolves it.
  The amount is evidence, never a condition. The check makes no DataLink
  request of its own.
- It is high, not critical, until DataLink's dating of rebills is confirmed
  against a live account: reads do not overlap, so a genuine rebill DataLink
  exports late into a window already read can raise it today. Initial sales
  (the fetcher reads no `NEW` export) and upgrades are not checked, the
  latter until DataLink's listing of them is confirmed.
- When the ACTIVEMEMBERS roster lists a member OpenRails has as ended by CCBill (`end_reason` `dunning_exhausted`, `unpaid_cutoff`, `user` or `unknown`), `drift.still_billing_canceled` is critical if the lapse cut paid access short (ended before `current_period_ends_at`, as a `failedRB` cancel does) or the roster still lists the member 48 hours after access ended; an ordinary lapse keeps its severity. Nothing is restored.

### Staying in sync

- **Wake jobs** (`jobargs.EnqueueWake`): unique per object until complete, debounced
  5 s; a wake landing on a running job chains a follow-up, since that job may
  have read before the cause.
- **Convergence**: `reconcile.Decide` is the one pure decision table. Webhook
  fetches, probes, verifier reads, pulls and imports each give it an
  `EvidenceBundle`; only `ApplyDecision` changes a subscription.
- **Missed callbacks**: the due pass moves a provider-billed subscription whose paid period ended before its rail's deadline to `unverified`, access kept: `reconcile.NMIRebillDeadline` (24 h) for an NMI schedule, `reconcile.PeriodGrace` (48 h) for Stripe and CCBill. Only a renewal advances the period; a payment recorded since its end is none. The subscription's write queues its verification in `psp_reads` (reason `unverified`) and notifies the `Verifier`, which wakes the PSP's `openrails.psp_reads` job; `openrails.psp_read_retry` wakes any job holding a verification due now, so a missed notification waits at most an hour. The job reads verifications by the decision read (`PSPReader.Verify`): NMI's recurring report and one transaction search for 50 schedules, a schedule's own record only when the report omits it; Stripe and CCBill read each row by id, and one whose provider record runs a cycle or more past its period is read with its history since (unless the account is paced), so every cycle the provider billed is recorded. A read that cannot tell leaves the row `unconfirmed`, read again in an hour; a row whose read fails is deferred with its error, the rest of its batch settling without it, and only a provider that answers no batch records a failed read of the PSP. A provider refresh makes every queued read due, a failed one's backoff included, and wakes its job (`Verifier.Pass`): a PSP has one reader at a time. An NMI cycle the read leaves with no attempt is decided, once, from NMI's transactions for it (`renewal.stalled`; the decision is a `subscription_changes` row of kind `renewal_missed`, and a later read never decides the cycle again): a charge NMI's attachment rule ties to it is recorded as its renewal, a reversed or unrecorded one never recharged, a gone schedule ended, a proven skip collected (`CollectSkippedRenewal`); a readonly merchant collects nothing, so its skipped cycles search no order or vault. `openrails.charge_attributions` and `openrails provider-refresh` (from `psp_refresh_watermarks`) read the rest; `psp.webhooks` opens when webhooks stop but pulls find charges.
- **Known-through** (`reconcile.PSPFreshness`, `billing.PSPFreshness`, each PSP's `freshness` in `GET /v1/psps`): the instant through which OpenRails' record of a PSP is complete. A PSP whose reads succeed is current: through now. A failed read (`reconcile.RecordPSPRead`: `not_configured` when no credentials arm a reader, `credentials_refused`, `unreachable`) opens a stale episode (`psp_sync_state.stale_since`); its known-through is then its latest evidence: the last read before it, its last verified webhook (`psp_sync_state.last_webhook_at`) or its last completed pull; a PSP holding data with none of these has no known-through (null), never a zero instant. A billing archive carries none of the source's reads: a restored PSP is stale from the restore until the destination reads it. A book that queues reads of a PSP's subscriptions makes it stale from the book's `as_of` until they are read (`reconcile.OpenImportedEpisodes`). While stale, the due pass asks about none of its renewals and neither retries nor reads past grace its `past_due` rows: they keep their last known state and access. Its catch-up, queued by the due pass an hour after the last failed read, by a read that succeeds and by its `psp_reads` job once the queue is read, first has the queue's due reads read (it wakes their job and waits for them), then reads every renewal the due pass skipped and every `unverified` row by the decision read (`Verifier.CatchUp`, never beside the PSP's `openrails.psp_reads` job) before detection resumes, a row whose read fails deferred with its error and the rest read on, then ends the episode with what the gap hid (`catch_up`: renewals paid and failed, subscriptions canceled, rows still unconfirmed). Severity follows impact: `critical` when the provider refuses the credentials, `warning` once a PSP with live subscriptions has been unreadable past its rail's renewal deadline, `info` otherwise (a gap inside the deadline, a catch-up). An episode reaching `warning` or `critical` writes `psp.stale` and opens the PSP's `psp.stale` incident; its end then writes `psp.recovered` with the catch-up and resolves it. A current PSP with an open `psp.webhooks` silence incident is reported `webhooks_silent`.
- **Ends wait for the record** (`subscriptions.StaleRecord`): nothing ends, cancels, revokes or queues a provider stop for a provider-billed subscription unless its PSP is known through the decision, or the decision rests on a read or notice of the provider made for it. `Decide` leaves such an end waiting, `FailMembership` holds it (`TerminalHeld`), a decider cancel parks the row, and `ApplyEffects` refuses any other (`ErrRecordStale`). The catch-up reads the PSP's rows in dunning, then the next pass decides on what it read. A person's cancel, a chargeback and an engine subscription's own attempts need no read.
- <a id="batched-reads"></a>**Batched reads** (`psp_reads`, `reconcile.PSPReader`): what OpenRails must read of a subscription at its PSP is queued, never read inline. One `openrails.psp_reads` job per PSP reads the due rows in its rail's batches, every subscription not ended before any ended one, then oldest first (OR-J60-S26), paced per account, and settles each through the same writers and `Decide`: the price its plan maps to, its start, its charges, declines and refunds, its stored cards' details, and, for a subscription that names no card, the card its vault bills (recorded from the vault read when none is stored); a live one's recurring terms are accepted as its provider schedule before it is decided from its read (`AcceptReadSchedule`; a run's `AcceptProviderSchedules` raises the incident of terms its price disagrees with), so its charges land as payments of the cycles they began. One no source dated (an import's) takes the period NMI's live schedule is in, from its next charge less one cycle, never before its last approved charge, to that charge (lifecycle event `period_stated`) when its last attempt was approved; when it was declined, collection resumes on that period ([resumed collection](dunning.md)); NMI recording no attempt at all leaves it `unverified`. A schedule NMI deleted ends it on NMI's word before its charges are recorded, so they land as an ended subscription's. A charge no bill can hold stays a `pull.bill.unresolved` incident and never holds back a decision. NMI searches transactions by `subscription_id`, 50 schedules a request; it reads one at a time only a schedule's own record (v5: the recurring report omits deleted schedules and states no start or vault), a vault's sales (one vault a request) and, in a live read, its cards; a bootstrap's run pages NMI's vault roster whole instead, 100 vaults a page (NMI's most), kept six hours, reading alone only a vault the roster lacks, and a schedule whose transactions a batch cannot place (NMI names no schedule on a transaction, so a batch is of schedules whose vaults differ). Each batch logs its counts. Its full reads are bulk (`nmi.Bulk`), its decision reads live: a bulk read is sent only while no other request of the account waits, so a bootstrap never delays a live read; up to 10 a second, 4 at once, until NMI first refuses the account for its rate limit, then for the rest of the process one at a time at the steady 3 a second. No read waits in process longer than the read wait: one the account's rate-limit backoff holds past it answers when it may be sent (`nmi.Backoff`), and the reading job sleeps until then, its rows still due. A read its job's end cancels (a shutdown) returns at once, its rows still due and no failure recorded. A book queues the NMI subscriptions it creates or ends (`import`), and one it names by a charge to find its schedule (`resolve_schedule`); a person's Read now (`POST /v1/provider-reads`) queues the subscriptions it names, or its customers' (`requested`); a subscription becoming `unverified` queues its verification (`unverified`), kept while it stays unverified. A subscription waits in one row whatever it was queued for: its `reasons` are a set with one due time and one backoff, and queuing another keeps the earlier due time, so an urgent reason brings the read forward. A row waiting for nothing but its verification gets the decision read above; any other reason makes it a full read, which answers them all. A verification the read cannot settle stays queued alone, read again in an hour; a decision read leaves any reason queued meanwhile for its full read. Stripe and CCBill read each row by id. When an import's rows are read, and otherwise once a day after the daily transactions read (its `roster` mark, `reconcile.RosterWalkInterval`), NMI's live schedule roster is read whole and walked, an archived PSP's never: a live schedule the book neither holds nor keeps as an orphan (one an OpenRails book stamped aside) lands from NMI's record on the one customer holding its vault, as the history lands one, and is read (`roster`) before the history; one whose vault no customer or several hold, whose plan no price maps, or that an import holds is converged as a webhook naming it would be, and waits as an orphan of its cause (`customer.unlinked:` per vault, `price.unmapped:` per plan) until its fix places it. Absence from the roster ends nothing; a Read now or any other drain walks nothing. Stripe and CCBill have no roster walk: the provider refresh reads their rosters (`openrails provider-refresh`), landing a live subscription the book lacks whose customer and price resolve, else `drift.unlinked_schedule`. Then the PSP's history is read back once (`openrails.psp_history`, bulk): NMI's transaction search a month of last changes at a time, from the read's start back until NMI answers nothing for 400 days before its earliest transaction, on the PSP's `history` marks. A transaction whose order id names an operation of the book not yet resolved (its own id, or a renewal's obligation reference: `ListUnresolvedOperationOrders`) is that operation's to book and the read leaves it. Any other not yet recorded is placed by NMI's attachment rule: the schedule it names; else the one subscription of its vault's customer whose life spans it; else the one a report filtered by each candidate's schedule returns it for; else, an approved sale, its customer's payment with a `provider.unapplied` incident. A charge on a vault no customer holds is an orphan of the vault (`customer.unlinked:`), placed as the history would once one does (`Verifier.PlaceTransactions`); a schedule it names that OpenRails does not hold, on a known customer's vault, is read by id and lands from NMI's record (its start, else its first charge; the price its plan maps to, its terms; live, or ended at its last charge, why unknown) with its charges, or, its plan unmapped, its charges are orphans of the plan (`price.unmapped:`), or, when it cannot otherwise (no start), is a `provider.unapplied` item, its charges unrecorded. An approved charge it records of a live provider-run subscription, dated from its period's end (less a day's alignment) and paying past it, renews it as a verification read does (`ApplyDecision`): its paid period advances by its schedule's cycle; an earlier charge renews nothing. Once a day each armed NMI PSP's new transactions are read forward from its `transactions` mark the same way (`openrails.psp_transactions`), from where its history read began.
- **Pull corrections**: an enforcing pull applies what adopts the provider's state (a subscription, charge or refund it bills, a status or card it holds) where it finds it, raising no incident; what it cannot or may not apply is a `pull.*` incident, and an outbound fix (a refund, a schedule's stop) is that incident's action, re-read at the provider before it runs.
- **Orphans**: a live provider subscription on an unmapped price or an unlinked customer is kept as an item of its cause's `orphan.unplaced` incident (`price.unmapped:<psp>:<ref>`, `customer.unlinked:<psp>:<ref>`, [incidents](incidents.md)). One whose customer already holds its product lands beside it: its provider bills it either way, and two live ones raise a duplicate. Fixing the cause releases it in the same transaction (`blocks.ReleaseOrphans`), which converges each record again; its insert clears the item when it lands by any path (`subscriptionlog`). While the PSP's latest import has staged it unlanded and is not applied, the import's review holds it and no item does.
- **Late landings**: a subscription a converge or a pull lands after it began keeps its provider's start (Stripe's `start_date`; none stated, its first period's start, the earliest evidence) and is announced to no one; its access runs over the provider's period, held from when it is granted when that period's start is unknown.
- **Provider attempts**: a provider schedule's charges are recorded as its renewals' attempts (`payment_attempts.renewal_due_at`) in the currency and amount the provider states (CCBill DataLink's in USD, its accounting currency); one stating neither, such as CCBill's `RenewalFailure`, is recorded with neither, its renewal billing the price, and dated when the provider says. Each renewal falls one cycle of the price after the last; without a price only the first is placed. A renewal's bill (`invoices.source_kind` `provider_cycle`) is on the terms in force at its due (the earliest `terms` subscription change taking effect after it, else the subscription's `terms_*` columns), named and owned as the subscription's last bill of that product: a product renamed since keeps its accepted name. A paused Stripe subscription is not ended: nothing is decided from it until Stripe resumes or ends it.
- **Customer convergence**: `openrails.customer_converge` commits with the
  mutation that changed the customer (`internal/jobargs`).

### Posture

- **Write posture** (`controls.View`): the merchant's `merchants.writes` (`readonly` for a new merchant); `readonly` in a database whose book was never armed (`openrails book arm`), and when the controls cannot be read. Each wire choke (the Stripe transport, the NMI, CCBill, Basis Theory, HyperSwitch and Solana clients), provider operations, Solana plan publishing, Stripe webhook registration and usage collection read the posture of the merchant they write for through it; nothing else reads the table. `GateExecution` runs user, admin and provider origins under `limited` (while system-origin automated charges, renewals, retries, scheduled usage collections, and Solana renewal pulls wait), system origin only under `full`, and nothing under `readonly`. The transports refuse writes again in `readonly` (`ErrProviderReadOnly` in `stripeapi` and the NMI client).
- **Provider posture** (`providerposture.Registry`): a verdict keyed by rail, merchant, PSP, account, endpoint and credential fingerprint. Only `Live` or `Simulated`, as the environment expects, arms. A PSP is proven as its credentials are given, as its configuration loads or changes (`followPSPPosture`) and, on NMI, when it is armed again (`PATCH /v1/psps/{id}` with its credentials); the verdict stands until then, whatever its age, so an account switched to another environment afterwards is its merchant's to correct. A check the provider does not answer never undoes an armed verdict; an unanswered credential is asked again after its backoff. A Stripe key is proven per merchant, PSP, declared account and key: `GET /v1/account` must name the declared account (another is `Mismatched`), a test key's `GET /v1/balance` must report test mode, and a live key's mode is its prefix; a key Stripe refuses, or one lacking a read's permission, is `Refused` with Stripe's reason, and asked again at most every `RefusedRecheck` (five minutes). Loading a merchant's configuration, in a server or a one-off tool (`merchants.RegisterStripePosture`), makes each Stripe PSP document's key, archived ones too, that document's registration (`Registry.Register`): a changed document replaces it, a removed one drops it. `stripeapi`'s `guardTransport` holds each write to an armed registration of its merchant for its key (`Registry.RequireCredential`), so a document declaring the key with a wrong account disarms only itself: a key the merchant declares nowhere is refused at once with `ErrPending`, an `ErrDisarmed` that parks an intent for a later try, a first check still running is waited for, a 401 Stripe answers to a write refuses the key until it is accepted again (not dispatched), and a live key never goes to a fake provider. An unarmed PSP's writes fail with `ErrDisarmed` before any bytes are sent; reads work. A sandbox CCBill PSP never arms.
- **Held PSP** (`holds.PSPHeld`): a declared PSP whose credentials are missing is a known state, not a failure: its hold is a `hold.psp_credentials` incident. A provider operation or a queued read (`psp_reads`) that needs it waits on that incident (`blocked_by`) and nothing polls it; another job that needs it (a subscription converge) parks a day (`holds.PSPRecheck`) with no error and no attempt; the process logs it once per PSP, and once when it is no longer held. A change of the PSP's configuration resolves the incident, which releases what waited on it, wakes what parked and queues its catch-up (`followPSPPosture`), and a merchant with a held PSP has its Vault configuration read again every minute, so a key added outside OpenRails is seen though nothing else reads the merchant. The pull plane, the verifier and the posture pass log an unarmed PSP once per state; a verify batch does not retry one.
- A second live PSP with another's key (`psps.credential_fingerprint`) stays
  disarmed (`config.invalid`). Objects OpenRails creates
  at NMI and Stripe carry the book id (`internal/booktag`), a card custodian's
  proxied NMI sale too; an NMI refund does not (v5's refund takes no
  merchant-defined fields).

Other tables: `psp_sync_state`. Solana keeps no tables of its own: a Solana Pay collection's watch of its reference is on its collection (`provider_intents.rail_state`); past its end, a watch no read can finish (no RPC armed, a node without the history, or reads failing for a day) stops as an `operation.unsettled` item and settles or expires nothing, a credited transfer is its payment, and money not credited an item of `ledger.unbooked` under the transfer; a Solana subscription is its `subscriptions` row (`rail_subscription_id`, `rail_state`) and its price's binding.

## Interfaces

- **HTTP**: `GET /v1/psps`, `GET /v1/psps/{id}`, `GET /v1/connections`, `POST /v1/psps`, `PATCH /v1/psps/{id}`,
  `POST /v1/psps/routing-preview`, `GET /v1/incidents`, `GET /v1/incidents/{id}`, `POST /v1/incidents/{id}/resolve`,
  `POST /v1/incidents/{id}/actions/{action}`.
- **HTTP**: one `MerchantConfig` route per method above (under `/v1/psps`, `/v1/connections`,
  `incidents`) and
  `POST /v1/webhooks/{rail}/{account_id}`.
- **CLI**: `openrails intents resolve`, `openrails provider-refresh`,
  `openrails book arm`, `openrails merchant controls|writes|destructive`.
- **Configuration**: `solana.crankers`, each PSP's `environment`; test seam `Deps.ProviderEndpoints` (`CCBillWebhookSources`); probes `openrails_psp_posture`, `openrails_solana_crankers`. Docs: [rails](../client.md#merchant-configuration-and-psps), [PSP environments](../client.md#merchant-configuration-and-psps).

## Guarantees

### 1. Exactly-once provider calls

This system is where the guarantee lives. A write is a `provider_intents` row,
unique on its idempotency key, committed with its wake. Every claim increments
`claim_token`, so a superseded executor's claim never matches: it neither sends
(`Store.RequireClaim` re-reads it just before a charge) nor writes an outcome,
nor seals a collection's proof that its submission never left
(`RetainCollectionNonexecution` is bound to the claim that made the proof). A lost lease becomes
unknown, and unknown work only reads. Partial unique indexes allow one open
operation per obligation (`provider_intents_obligation_unreleased_key`,
`provider_intents_subscription_id_tier_change_subscription_key`).

Checks:
- `Runner.executeByID` commits the `in_flight` claim before `Execute`; `Runner.record` writes the outcome on `LedgerWriteContext`.
- `lostSubmission` (`internal/modules/checkout/lost_submission.go`) answers an unseen NMI charge with an `operation.unsettled` incident, never a resend.
- An engine renewal's order read before its sale (`obligationOutcome`) that fails, paced out or unanswered, sent nothing: it is retried and raises no `operation.unsettled` incident (OR-J26-S78).
- OR-J11-S01 loses an accepted debit's answer and asserts one debit after recovery (`p.effects`); OR-J11-S04 refuses a replacement charge or another PSP meanwhile.
- OR-J29-S01 (crash before submission) and OR-J29-S04 (two workers, expired lease) count `Submitted("/v1/payment_intents")`.

### 2. Agreement with providers

Stripe and NMI subscription and charge events only wake a fetch, so a late, repeated or reordered one cannot write stale state; refund, void, dispute and chargeback notices are applied from the verified payload, once per event id. Missing callbacks are caught by reads driven by evidence (verification, attributions, refreshes). A subscription ends only on the provider's own terminal answer (Stripe `resource_missing`, NMI's deletion tombstone). NMI's `E_NOT_FOUND`, and its roster's omission, which looks the same for a deleted schedule and one the key never held, are no evidence: the per-id read tells them apart and `drift.provider_ended` reports the second. No evidence keeps it `unverified` with access, and what converge cannot land waits as an orphan of its cause until the cause is fixed.

Checks:
- `markSubscriptionDirty` (`internal/modules/webhooks/converge.go`) only enqueues; state changes go through `ApplyDecision`.
- OR-J28-S04 (duplicate, out-of-order) and OR-J28-S05 (callback during a fetch).
- OR-J15-S01 to S04, S76: a missing callback repaired from the Query API, a lagging or failed read never charging again, a skipped cycle collected only after proven absence, a reversed or unrecorded charge never recollected, a gone schedule ended; OR-J15-S70 and OR-J16-S72: NMI's renewal deadline is a day, Stripe's and CCBill's two.
- OR-J15-S18, S19: any other 404 fails the converge, which retries with access intact; NMI's `E_NOT_FOUND` ends nothing.
- OR-J55-S14: a schedule the whole roster omits ends on its tombstone; one the key holds no record of keeps its access.
- OR-J60-S42: a renewal charge a history or transactions read records renews its live schedule as a verification read does, once; an earlier charge renews nothing. OR-J15-S122: a payment recorded since a period's end is no renewal: the due pass asks the provider.

### 3. Exact money

Amounts are `int64` micros, converted at one boundary each way:
`moneyutil.NativeToRailMinor` out (rounding up, so a charge never under-covers),
`DecimalToRailMinor` and `RailMinorToNative` in. NMI gets a major-unit decimal
from `nmi.WireAmount`, no floats (4 JPY units are `4.00`); Stripe gets integer
minor units; CCBill gets no amount (the FlexForm holds it), and its decimals are
read in the event's own currency (`ccbill.CurrencyCode`, no default). Solana
quotes fiat into token base units and refuses a cross-token payment
(`ValidateQuoteCurrency`).

Checks:
- OR-J09-S03: a 500000-micro USD sale reaches NMI as `0.50`; OR-J05-S01: 29.97 USD settles as 2997 Stripe cents.
- OR-J20-S05 books each CCBill partial refund once; OR-J37-S01 refuses an underpaid Solana transfer.
- `WireAmount` calls `moneyutil.RequireFiatCurrency`: an unknown currency is refused, never USD.

### 4. Access control and tenant isolation

`Store.Enqueue` refuses an operation whose merchant is not the request's. The
ledger, log and dedup tables key on `merchant_id` and reach `psps` by
composite key. A webhook takes its merchant only from the PSP whose secret
verified it, then pins that merchant's connection (`pinWebhookMerchantConn`).
`nmi.NewAccountClient`, the only NMI constructor, binds merchant, PSP, account
and environment. Staff routes are `MerchantConfig` with `LevelRead` or
`LevelUpdate`; approving an incident's action is `Person: true`.

Checks:
- OR-J28-S02: a missing, wrong, tampered or foreign-account signature changes no invoice and wakes no `openrails.provider_operation`.
- OR-J28-S06, S07: another merchant's claim of an account is refused; live and test PSPs on one account get only events their own secret verifies.
- OR-J15-S06: an unverified subscription is read with its own PSP, and a sibling account's absence cancels nothing.

### 5. Contracts match the code

Routes are declared once (`internal/http/routes/psps.go`, `ops.go`,
`merchant.go`) and snapshotted in `api/openapi.json`, `Client` methods in
`api/go.txt`, tables in `api/schema.txt`; `Engine.Merchant` and `Remote.Merchant`
return the same `*Client`. `stripeapi.APIVersion` pins the outbound
`Stripe-Version` and the registered endpoint alike.

Checks:
- `go -C tools run ./contracts` reports no change under `api/`; `intent_type` is free text, so a new operation type is additive.
- `stripeapi.guardTransport.RoundTrip` sets `Stripe-Version` on every request lacking it.

### 6. Data lifecycle

In `internal/retention` (`tables.go`; `OutboxIntentTypes` in `retention.go`), instruction-only operations go 25 months after they last changed; `webhook_events` and released parks after 90 days; resolved incidents after 12 months; money-moving operations, the invoices provider bills record and `terms` subscription changes are permanent. None is partitioned.

Checks:
- Each table comment's `Retention:` sentence matches its `tables.go` rule (`State` tables carry none).
- `DeleteFinishedOutboxIntentsBefore` and `ListRetentionWorkMerchants` name exactly `OutboxIntentTypes`, and `provider_intents_updated_at_idx` covers it (`TestOutboxIntentTypesAreOneList`); a handler runs each type (`TestOutboxIntentTypesHaveHandlers`).
- OR-J29-S06: retention and export refuse to discard unresolved money.
- OR-J43-S08: an operation's `in_flight` claim commits before its provider call and outlives a crash; OR-J43-S11: the breaker counts an in-flight attempt only once `sent_attempt` names it.

### 7. Work scales with activity

An operation's wake is queued by the write that leaves it live, at its due time; `openrails.operation_wakes` only requeues operations an hour overdue, 500 at a time. Wake jobs coalesce per object. The `Verifier` reads queued ids; the due pass selects only provider-billed subscriptions whose paid period ended before their deadline (`ListOverdueRenewals`). Provider posture is proven per credential set as it is given, loads or changes and when its PSP is armed again, never by sweep or age.

Checks:
- `OperationWakes.Pass` uses `ListOverdueProviderOperations` past `OperationWakeGrace`; OR-J04-S60 requeues a lost wake.
- OR-J15-S07: a verification burst reads only flagged subscriptions; OR-J15-S72: a complete refresh queues no due work.
- `ListStalePSPs` reads only stale PSPs (`psp_sync_state_stale_idx`); a catch-up reads one PSP's skipped and unverified rows. OR-J15-S79 (a day of failed reads, told once, then caught up).

### 8. Abuse protection

Webhooks share the `webhook` rate-limit bucket (1200 a minute) and per-rail body caps (CCBill 16 KiB, NMI 64 KiB, Stripe 256 KiB, Basis Theory 64 KiB) before parsing. Unsigned, mis-signed and stale deliveries are refused and counted (`webhook.rejected`, a delivery naming no known account `webhook.unresolved`) in memory, added to `signal_counts` every few seconds ([incidents](incidents.md#signals-and-rules)). CCBill is accepted from its published ranges, or from `Deps.ProviderEndpoints.CCBillWebhookSources`, a test seam, only for an account proven non-live. Customer declines from charge operations feed the card-testing ledger (`Runner.recordInvoiceCardDecline`).

Checks:
- `readLimitedWebhookBody` wraps every body in `http.MaxBytesReader` and answers 413.
- Stripe's signed time is checked within 5 minutes. NMI's signed `t` is a nonce (`internal/rails/nmi`, which checks the signature again when the delivery is dispatched): no window, and a replay is its `event_id`, applied once (`DeduplicationService.ProcessWebhook`).
- The CCBill rail's `AllowSource` refuses an allowlisted source unless `merchants.Service.ProbeLiveAccount` proves the account non-live; `internal/config` drops a `/0` entry and reports it.

### 9. Destructive-action safeguards

Deletes (NMI subscription deletes, CCBill cancels, card deletes:
`ArmedIntentTypes`) pass the merchant's destructive arming (`destructive.Gate`
on `merchants.destructive_armed`; it starts disarmed, so nothing
destructive runs and pulls stay advisory until an operator arms it; a card
delete the customer or an operator explicitly asked for, a customer's
accepted cancel, and the NMI delete of a schedule whose charge a provider's
notice charged back, skip the arming but still pass the write posture). Every
irreversible write (`IrreversibleIntentTypes`: those, Stripe cancels, refunds
and decline cleanups, `nmi_vault_discard`) passes the destructive-action breaker
at execution ([quotas](../standalone.md#destructive-action-breaker)): held, it
parks unsent while its merchant's or the deployment's scope is tripped; one no
admitted action spent for (a job's, a provider's) is counted as it is sent.
Verified local convergence cancellations are not gated on writes or destructive arming; a cancel whose provider record does not yet reach the subscription is held by `StaleRecord` and leaves the row `unverified` with access, while absence-based provider reads check `RosterBreaker` before treating absence as cancellation. Operations record `actor`, `subject`
and `credential`; uncertainty never triggers a compensating cancel or refund.

Checks:
- `Runner.executeOne` checks `AllowDestructive` and `Breaker.Check` before `Execute`.
- OR-J34-S06, S30: a held webhook cancel keeps access; disarming mid-pull holds its retractions.

## Tests

Critical scenarios:

- J06: OR-J06-S01 to S05, S09, S30, S31, S60 to S63 (`TestPSPControls`, `TestStripeWebhookDueWork`), S07 (`TestBackgroundJobs`), S08 (`TestPSPPostureArming`), S65 (`TestDueWork`).
- J10: OR-J10-S01, S03, S04 (`TestPaymentReplay`), S02 (`TestCheckoutBoundaries`), S05 (`TestInvoicePaymentReceipts`).
- J11: OR-J11-S01, S02 (`TestProviderRecovery`), S04 (`TestUnresolvedRouting`).
- J15: OR-J15-S99 (`TestPSPHolds`): a recovery read of a PSP without credentials waits on them, logs once and runs when the key is added; OR-J15-S01 to S04, S76 (`TestNMIRecovery`), S06, S07 (`TestVerificationBinding`), S08 to S15, S17 to S21 (`TestProviderTrailing`), S30 (`TestBackgroundJobs`), S70, S72 (`TestDueWork`), S71 (`TestNMIRoster`), S81, S82 (`TestNMIPacing`), S122 (`TestRecordedRenewals`).
- J60: OR-J60-S42 (`TestRecordedRenewals`): a read's recorded renewal charge renews its subscription; S43 (`TestOneReadsRun`): a reads run that begins while another reads the PSP waits for it.
- J28: OR-J28-S01 to S05, S08 (`TestCallbackContracts`), S06, S07, S26, S28 (`TestWebhookAccountClasses`), S17 to S24, S27 (`TestCCBillWebhookToken`), S25, S29 (`TestOneOperationsTable`).
- J29: OR-J29-S01, S04 (`TestProcessRecovery`), S02, S05, S06 (`TestUnresolvedMoneyContracts`), S07, S08, S40, S41 (`TestBackgroundJobs`), S37, S70 to S73 (`TestDueWork`).
- J38: OR-J38-S86 to S94 (`TestCCBillCallbackEvidence`): unconfirmed CCBill callback rebills and doubtful lapses.
- J09: OR-J09-S81 to S85 (`TestPaymentsAreMoneyThatMoved`): a decline writes no payment and the schema refuses a charge row with a status; a lost sale answer recovers from its attempt into one payment; a refunded sale reads refunded from its reversals; an NMI subscription purchase leaves one payment; the settlement feed publishes each rail charge once.
- J37: OR-J37-S01 to S05, S63, S73 (`TestSolanaContracts`), S07, S09, S60 to S62, S72, S74 (`TestSolanaPulls`), S64 to S68, S79 (`TestSolanaPlanChanges`), S06 (`TestBackgroundJobs`), S10 (`TestFXRates`), S70 (`TestInvoiceExpiryClock`), S77, S78 (`TestSolanaEndpoints`).
- Elsewhere: OR-J09-S05, S06 (lost and partial NMI sales), OR-J16-S04, OR-J20-S03, S70, OR-J26-S55, S66 (a rate-limited NMI renewal), OR-J31-S03, S04 (copied book, export with open work), OR-J34-S05, OR-J04-S43.

Provider fakes: `nmimock`, `stripemock`, `ccbillmock`, `solanafake`. The only package tests here are `internal/rails/solana/reconcile_discovery_test.go` and the fake's own `openrailstest/nmimock/nmimock_test.go`.

Gaps:

- CI runs against deterministic fakes, not providers; a wire change is
  unverified until exercised against the provider ([evidence](../../.claude/CLAUDE.md#rails-and-psps)).
- `reconcile.Decide` is pure but has no table test of its own.
- CCBill's own source ranges are never exercised: the CCBill tests allowlist
  loopback. OR-J28-S17 refuses a forwarded non-CCBill address.
