# Refunds and disputes

This system reverses charges: a staff refund OpenRails sends to the provider, a refund made at the provider, a chargeback, and a won dispute that returns the money. Each reversal is a `payments` row linked to its charge; revenue reads it ([revenue and balances](revenue.md)), and when a settled debit bought credit it withdraws what is left of that purchase's grant, up to its share. It also records external payments: money a merchant received outside OpenRails, booked against an invoice with no provider call.

## Concepts

- **Charge**: a positive `payments` row with `reversal_kind` NULL. A **reversal**
  has `refunded_payment_id` and a `reversal_kind`: `refund` or `chargeback`
  (negative), `dispute_reversal` (a won dispute, positive), held by
  `payments_reversal_check` and `payments_sign_check`. The refunded-payment
  foreign key includes customer and currency.
- **Reservation**: a pending negative refund row (`PaymentService.ReserveRefund`)
  holding its cash amount until the provider answers. `MarkFailed` releases
  the reservation. The credit adjustment belongs to settlement ([credits](credits.md#refunds-and-chargebacks)).
- **Refund intent**: a `provider_intents` row of type `refund` carrying
  `intents.RefundPayload`, dispatched by `rail` (`nmi`, `stripe`, or `ccbill`),
  keyed by `intents.RefundIdempotencyKey`.
- **Refundable** (`PaymentService.ValidateRefund`): a charge taken at a rail (`channel = 'rail'`) whose non-failed reversals plus this amount stay within it. A usage invoice's payment is refundable and can be charged back: a refund leaves what it settled settled, a chargeback owes it again (`ledger.SyncUsageReversals`, [revenue and balances](revenue.md)).
- **Credit line**: the invoice line that bought a wallet grant; reversals return its money first ([credits](credits.md)).
- **External payment**: a `payments` row with `channel = 'manual'`.
- **Dispute**: a `disputes` row per case a processor reports about a charge (`disputes.Service.Record`, `RecordFraudWarning`): `kind` `inquiry` (nothing withdrawn), `chargeback`, `prevented` (an RDR refund or a Compelling Evidence 3.0 block) or `fraud_warning` (an issuer's fraud report, Visa TC40 or Mastercard SAFE, such as a Stripe early fraud warning), with its network, reason family (`disputerules.Classify`), code, dates and outcome. The money stays in the `payments` rows it names (`reversal_payment_id`, `recovery_payment_id`). A fraud warning also carries `actionable`, its `response` and `ended_at`; its fraud type is its `provider_reason`, its status `unreported`.
- **Refund reason**: `payments.refund_reason`, set exactly on refund rows. `overpayment` is OpenRails' own (what a payment brought beyond what was due); a staff refund naming it is refused.
- **Ledger repair**: a `ledger.unbooked` incident item for a provider
  reversal OpenRails could not book (`incidents.RecordLedgerRepair`), one per
  event: its idempotency key, else its operation, transaction and the
  resources it names (OR-J06-S71).

## How it works

### Staff refunds

1. `POST /v1/payments/{id}/refunds` takes an `Idempotency-Key` and exactly
   one of `amount` or `full`.
2. `RefundCommand` checks the rail (`checkRefundRail`: a configured Stripe
   rail, an armed NMI account, or a CCBill charge `intents.CCBillRefundTarget`
   accepts on a PSP with a DataLink login; other rails are
   `refund_unsupported`), refundability and an exact minor amount;
   `destructive.AdmitCommand` admits a `destructive.Refund`.
3. One transaction under `LockAdminRefund` (an advisory lock per payment):
   `ReserveRefund` takes the customer and payment locks, inserts the pending row and enqueues the intent with `AmountCents` from `NativeToRailMinorExact`. Both commit before any request leaves.
4. `issuePreparedAdminRefund` runs the intent inline: `201` once the reservation
   completed, `202` while the intent is parked, ambiguous or retryable. A terminal
   refusal releases the reservation and answers `refund_failed`.
5. On success `finalize` stores the provider receipt first
   (`RecordRefundProviderReceipt`). Then, in one transaction, it revokes the
   payment's access (`RevokeRefundedPaymentAccess`) when the request returned all
   the payment took and did not set `keep_access`, and completes the
   reservation (`CompleteRefundReservation`), or releases it if a provider notice
   already booked the refund. It never cancels the membership: renewal stays
   scheduled whatever access the refund revoked.

The refunded charge's period stays in the renewal timeline after a partial or full refund, so the next renewal keeps its original due date (OR-J60-S57).

A retry with the same key reuses the reservation and intent
(`preparedRefundReplay`); other terms are `idempotency_key_reused`, whose
`metadata.state` (`billing.RefundKeyState`) says what the key did and
`metadata.refund_id` names its refund: `refunded` when one is booked,
`no_effect` when it declined or the key's admission ended with no effect, and
`in_progress` while the admission is open with nothing booked, its first try
perhaps still running. A caller sends a new key only after `no_effect`. An
admission a crash leaves open stays `in_progress`: the key never refunds twice,
and its holder starts over only deliberately.

Every gate that can hold a refund (the write posture, the PSP's credential posture, the destructive admission, the executor's claim) runs first; then, just before its first send, a refund takes the charge's lock (`fenceSend`). A fence another claim already stamped is that claim's send: NMI and CCBill read it back and Stripe sends again only under the same key inside its replay window. A gate that refuses the send before the wire takes its fence back (`unsent`). Its reservation must still be pending and the charge's open, lost or unreported disputes must leave room for it: what they claim beyond their booked reversals (`PaymentUnbookedDisputeAmount`), with every refund and reversal, may not pass the charge, so a won or closed dispute holds nothing and a partial one holds only its part. It records `refund_sent_at` in that transaction. Booking a chargeback takes the same lock and releases refunds of the charge without that fence (`ReleaseUnsentRefundReservations`), newest first, as far as the chargeback needs room beside the charge's other reversals, so a queued or held refund (limited posture, a breaker trip, a staff approval) is never sent for money a chargeback returned; its intent is superseded when it next runs. One that still fits beside a partial chargeback is kept and sent. A full chargeback releases them all. A refund already sent is left to its provider.

- **Stripe** (`RefundHandler`, Stripe adapter): the intent key is the Stripe `Idempotency-Key`; `Verify` pages the charge's refunds for it (`FindRefundByIdempotencyKey`). A refund it does not find is sent again with the same key only while Stripe still holds the key (`StripeReplaySafe`, counted from its first send, `refund_sent_at` on the handler's clock); after that it stays `unknown_needs_verify` with an `operation.unsettled` incident until its receipt is found or an operator resolves it (`Resolve`): a receipt must be a succeeded refund of the charge for the reserved amount (`GetRefund`) that OpenRails has not recorded and whose metadata names no other operation (`unclaimedRefund`), and a release needs Stripe to list no refund of the charge that OpenRails has not recorded (`ListChargeRefunds`). Only the live claim sends (`RequireClaim`). A refusal over the key (409 `idempotency_key_in_use`, `idempotency_error`) is ambiguous and read back by key, never released; any other 4xx is terminal, 429 retryable, 5xx ambiguous.
- **NMI** (`RefundHandler`, NMI adapter): no request idempotency, so a second attempt never
  sends again. A refusal NMI answered (a v5 4xx, a decline, or a response 3 the
  gateway did not process, `nmi.ErrSaleRefused`) releases the reservation and
  keeps NMI's reason. Any other outcome settles from a captured receipt, or stays
  `unknown_needs_verify` with an `operation.unsettled` incident until an operator
  names the refund and NMI confirms it is a refund of the original sale
  (`Resolve`, `ConfirmRefund`), or attests release when NMI's report shows no
  refund of the sale that OpenRails has not recorded (`ReadRefundTransactions`)
  and `RefundReleaseWait` (2 hours) has passed since the send.
- **CCBill** (`RefundHandler`, CCBill adapter): DataLink's `refundTransaction` refunds a subscription's first charge and cancels it, naming no transaction, so only a subscription's one charge is refunded, whole (`intents.CCBillRefundTarget`): the subscription it is the only charge of, or the one a sale held for refund opened. Anything else is `refund_unsupported` with why. A status read must show that one sale (no rebill, refund, void or chargeback) before the send and the refund and cancel after it. The answer books nothing: CCBill's Refund notice completes the reservation (`intents.BookCCBillRefund`; by subscription and amount when it names no recorded charge, `BookCCBillRefundOfSubscription`) and the operation with it, so a staff refund answers `202`. Only `1` is success and only a refusal code CCBill documents is a refusal: `-7`, any other answer or a timeout is decided by a status read for `CCBillReadWindow` (72 hours) after the send, never resent, and an operator may release it (`--not-executed`, when CCBill shows no refund) or confirm it (`--receipt`, when CCBill shows one; it then waits for the notice). A refusal, or a refund the read never shows, releases or keeps the reservation and raises the sale's `ledger.unbooked` repair; a refund CCBill shows that no notice books within `CCBillNoticeWait` (24 hours) raises it too. Any booked refund of the sale clears it.

System refunds use the same reservation and intents with `OriginSystem`
(`queueFullRefund`): a renewal charged after cancellation
(`queueChargeAfterCancelRefund`; its `charge.unexpected` item clears
when the refund completes) and an invoice paid after it closed
(`RefundLatePayment`), a CCBill sale held for refund included.

### Provider-side reversals

- Refunds made at the provider arrive by webhook (Stripe `refund.created`,
  `refund.updated`, `refund.failed`, `charge.refunded`; NMI; CCBill), refresh and import
  (`RecordObservedRefund`, `recordDeclaredRefunds`). `recordRefund` takes the
  customer, subscription and payment locks, replays a known provider transaction
  id with the same facts and refuses one with other facts, defers while an
  OpenRails refund of the payment is pending (`ErrRefundReservationPending`), and
  applies the merchant's `provider_refund_access` (`ApplyRefundAccessPolicy`) to
  that payment's access only. No refund, voids and refresh reads included,
  cancels a membership; cancelling is a separate action. An engine Stripe renewal whose charge reads back refunded in full renews its period and then takes the same policy (`refundedRenewalAccess`); one read back disputed ends the membership as a chargeback.
- A Stripe refund booked as succeeded that Stripe later reports `failed` or `canceled` returned its money to the merchant. OpenRails changes no payment, wallet or access for it and raises one `ledger.unbooked` item keyed by the refund, naming the payment, the reversal, the amount, whether the payment's refunds revoked its access and whether the refund withdrew units of the grant the payment bought (`PaymentService.UnitsWithdrawn`); a person corrects the book. A resolved item is never raised again.

### Dispute cases and payment protection

1. **The processor owns each case.** The processor handles evidence, case decisions and dispute correspondence. OpenRails records incoming cases and their status from Stripe's `charge.dispute.*` webhooks and `/v1/disputes` reconciliation reads, from NMI chargeback batches and from CCBill `Chargeback` notices. A won, lost or closed case keeps its outcome when an older notice arrives. A chargeback or prevented case likewise keeps its kind.
2. **OpenRails records confirmed money movement.** The first notice confirming a chargeback debit books a `chargeback`. A won Stripe dispute books a positive `dispute_reversal` linked to the chargeback by `metadata.reverses_payment_id`. Recording cases also feeds [dispute monitoring](#dispute-monitoring). An inquiry, an unknown case kind and a CE 3.0 block book nothing. Unmatched or unbookable cases stay visible for review.
3. **A chargeback triggers a fixed protection policy.** OpenRails ends the access the reversed payment funded and marks its known saved card and mandates `disputed`. With the card block, it ends the NMI schedule the payment paid for, if the notice's own cancel has not, and queues its NMI `provider_cancel`; Stripe's and CCBill's notices queue their own stops. At renewal, other engine-collected subscriptions on that card wait for a replacement. Other subscriptions on the card that a provider bills stop renewing: under the destructive-action safeguards each gets a final `merchant` cancellation whose reason names the case, and its provider stop. Their own payments were not reversed, so they keep access to the end of their paid period. A charge whose saved card cannot be identified blocks no card. A case first seen as already won skips the card block.
4. **Stripe early fraud warnings follow a separate merchant setting.** OpenRails records each warning once, a `fraud_warning` case, from the events that report it and keeps it actionable only while every event says so. `fraud_warning_refund: refund` is the default. An actionable warning under that setting can queue a full Stripe refund before a chargeback, end the access its charge funded and block the card. OpenRails checks under the report lock whether an open dispute or an unbooked chargeback already decides the charge. `record` keeps the warning for monitoring, and a warning recorded under that setting stays recorded when the setting changes. The case's `response` records the decision (`pending`, `recorded`, `refunded` with the refund as its `reversal_payment_id`, `nothing_to_refund` or `disputed`). If the refund cannot be made, the response is `nothing_to_refund` and protection still runs. Stripe receives the reason `fraudulent` on a refund OpenRails queues for a warning. A credit purchase remains refundable after its credit was spent.

The payment protection job is `openrails.dispute_response` (`disputes.Service.ApplyProtection`). Each queued step runs as an autonomous `dispute_response` command under full write posture and the shared merchant and deployment destructive-action allowances. The command is keyed to the case and step. Protective steps for a provider notice, including the card block, the charged schedule's NMI delete and the fraud-warning refund, can run without merchant destructive arming. A case discovered by a reconcile pull waits for arming or a provider notice. Canceling the customer's other provider-billed subscriptions on the card requires arming. A held step raises a `disputes.review` incident and ends the job. A change to writes, arming or book identity, or a cleared hold, notifies `openrails_dispute_responses`. The listener queues pending steps after each notice and when it starts, retrying failed wakes with backoff. An unreadable posture returns a retryable error.

#### Case details

- **Stripe.** An RDR resolution books one `dispute_prevention` refund. The case absorbs a full Stripe refund OpenRails did not request if it was made no earlier than five minutes before the case. Each refund can be absorbed once, and the case records its reference in `absorbed_refund_ref`. Stripe's event order is unconfirmed. A chargeback on a fully refunded charge skips a second reversal and raises an incident advising staff to contest it with the processor using the refund. If the case is already lost, the incident advises booking nothing because the chargeback is outside OpenRails' books. The customer review likewise names an existing refund or tells staff that suspending the customer belongs to their application. A won chargeback can reactivate a provider-managed subscription canceled by that case. Engine-collected subscriptions stay canceled, and one-off access stays revoked for review.
- **NMI.** The batch matches the amount and card last four digits within ±7 days: the amount is the charge's, or what its refunds and reversals left of it. A sole candidate is booked. Among one customer's several, it books an unreversed charge only when it is the one candidate inside the chargeback's UTC calendar day, or when every candidate is one subscription's charge; nearness alone books nothing. An entry uses NMI's chargeback ID or, where absent, its own date, amount, card, name and reason. Replaying a batch books nothing twice. A matching error makes the batch retryable. A matched entry books the chargeback's own amount. An unmatched entry waits for `openrails disputes attach` to identify the original sale, book the chargeback's amount as the reversal and apply protection; attach refuses a chargeback larger than what the sale's refunds left. A charge whose succeeded refunds already cover the chargeback amount is linked without a new reversal or unbooked incident. The customer review names the refund. A partial or pending refund still raises the incident.
- **CCBill.** A chargeback without an exact charge can book against the named subscription's newest charge when the currency matches and the amount fits. Otherwise it books nothing and raises an unmatched-chargeback incident. The case retains the subscription's customer and ends its access in either case.
- **Unbooked cases.** OpenRails records a reversal it cannot book in `ledger.unbooked`, once per Stripe dispute or NMI chargeback. It clears that record when a Stripe notice books the reversal or the operator attaches the case. The incident resolves when its last item clears. A matched charge still loses access, while an unmatched NMI entry waits for attachment. A dispute or fraud warning on an unknown charge is recorded and kept as an item of its cause's `orphan.unplaced` incident until the charge is recorded; then it applies as it would have, the case attached to its charge.

### Revenue

A settled reversal moves no stored figure: revenue reads it on its settlement date ([revenue and balances](revenue.md)). It takes the cash allocated to a credit line first, then what the payment left unapplied, so a late or duplicate payment's refund takes no revenue; then each line the payment funded, pro rata: a price reduction with catch-up while its service runs, all contra once it has ended. A refund at the instant its access is revoked comes before the line's early end. A won dispute brings back, pro rata, what its chargeback took. A staff refund the rail confirms later is dated at its confirmation.

### Dispute monitoring

Recording a chargeback or a fraud warning queues `openrails.dispute_monitor` for its PSP in the same transaction (`jobargs.QueueDisputeMonitor`, unique while queued), and so does a sale settling on a PSP with an open threshold incident (`jobargs.QueueDisputeMonitorIfFlagged`). Nothing stores the counts: the job reads them from the records over at most 62 days (`disputerules.Span`, `ListNetworkActivity`), settled card sales from `payments` by `occurred_at` and card brand, chargebacks from `disputes` by `chargeback_at` and fraud warnings by `disputed_at`, each on its own time index, and evaluates each program in `disputerules.Programs` (and `AcquirerProgram` for a PSP's `dispute_ratio_limit`) over the month so far, its ratio scaled to the whole month (the last 30 days before its 7th day); a level's minimum counts are met only by what was counted. Mastercard divides by the previous month's sales. A program at its warning level raises a `disputes.review` incident (high), at its excessive level (critical), subject `threshold:<psp>:<program>:<YYYY-MM>`, and an evaluation below the warning level resolves it. An incident of a month that has ended is settled on the whole month at the PSP's next evaluation. Each chargeback raises the customer's review under the same type. `GET /v1/dispute-programs` evaluates the same programs for any month.

A settled refund or chargeback of a credit purchase withdraws its share of the units from the grant that purchase bought, as far as that grant still holds them (a `refund` wallet transaction naming the reversal), in the same transaction, once: credit already spent stays spent, no other grant is drawn and nothing is owed. A dispute recovery restores the cash and the revenue it took, never units. An operator can compensate with a new grant.

### External payments

`POST /v1/payments` records money received outside OpenRails for one
engine-collected invoice: any amount for a usage invoice (`RecordUsageRemittance`),
which pays what it has due (the rest is the payer's, a `charge.unexpected` item for staff to refund), or exactly another invoice's total
(`invoices.Service.RecordRemittance`). `transaction_id` is its identity
(`payments_channel_transaction_id_key`). Its `channel` is `manual`: it moved no
money at a rail, so it is never refundable through OpenRails.

## Interfaces

- Go: `Payments.Refund` (`billing.RefundPaymentParams`), `Payments.Get`; HTTP: `GET /v1/payments`, `GET /v1/disputes`, `GET /v1/disputes/{id}`, `GET /v1/dispute-programs`, `POST /v1/payments` (`billing.RecordExternalPaymentParams`). `billing.PaymentKind` is `charge`, `refund`, `chargeback` or `dispute_reversal`; a charge with reversals reads `refunded` or `partially_refunded` by their net, so a won dispute gives back what its chargeback took. Sentinels: `billing.ErrRefundUnsupported`, `billing.ErrRefundRailUnavailable`.
- HTTP: `POST /v1/payments/{id}/refunds` and `POST /v1/payments`
  (`merchant:customer:manage`); `GET /v1/payments` and
  `GET /v1/payments/{id}`, `GET /v1/disputes` and
  `GET /v1/disputes/{id}` (`merchant:customer:read`);
  `GET /v1/dispute-programs`; `GET /v1/me/payments`.
- Error codes: `idempotency_key_required`, `idempotency_key_reused`,
  `invalid_param`, `resource_not_found`, `payment_not_refundable`,
  `refund_unsupported`, `refund_rail_unavailable`, `refund_failed`,
  `payment_exceeds_due`, `invoice_not_payable`, `invoice_has_recurring_line`.
- Merchant settings: `provider_refund_access` (`revoke_on_full`, `revoke_on_any`,
  `keep`), `fraud_warning_refund` (`refund`, `record`); PSP setting
  `dispute_ratio_limit`. Events: none of its own; `payment.settled` fires only for charges.
- Docs: [merchant operations](../client.md#payments-and-refunds),
  [provider uncertainty](../standalone.md#provider-intents),
  [destructive actions](../standalone.md#destructive-action-breaker).

## Guarantees

### 1. Exactly-once provider calls
The reservation and the intent commit before the request is sent; the intent is
unique per merchant on its key (`provider_intents_idempotency_key_key`). Just
before the call, `startProtectedEffect` starts the staff admission and fences the
send to this attempt (`FenceDestructiveProviderSend`). Stripe dedupes on the
intent key, and a resend waits on its retention; NMI never resends and needs a captured receipt or a provider-confirmed
resolution. An ambiguous outcome keeps the reservation.

Checks:
- `prepareAdminRefund` enqueues the intent in the transaction that calls
  `ReserveRefund`; `issuePreparedAdminRefund` runs only after it commits.
- `RefundHandler.Execute` (NMI adapter) calls `recoverReceipt`, never `client.Refund`, when
  `intent.Attempts > 1`.
- `RefundHandler.Execute` (Stripe adapter) passes `intent.IdempotencyKey` as the Stripe key,
  and verifies instead of resending once `StripeReplaySafe` no longer holds.
- `finalize` writes the receipt under `LedgerWriteContext` before its transaction.
- OR-J20-S03: a lost Stripe refund response is not resent past the key's
  retention, and is found by its key on a later page and booked once.

### 2. Agreement with providers
Every provider fact is keyed by its transaction id
(`payments_psp_id_transaction_id_key`), so a webhook, refresh and import of one
refund book it once. A provider refund seen while an OpenRails refund is pending
waits instead of counting twice. A fact that cannot be booked becomes an incident,
not a guess. Refresh reads reversals on their own, so a dashboard refund lands
even when the full read fails (OR-J20-S70).

Checks:
- `refundLocked` returns the existing row for a known transaction id and errors
  when its facts differ, and, for a refund fact, returns
  `ErrRefundReservationPending` while a pending refund reservation exists.
- Chargeback handlers call `incidents.RecordLedgerRepair` when `Refund` fails.
- OR-J20-S05: CCBill partial refunds book once each; an excess books nothing and
  raises one incident.

### 3. Exact money
Refunds are native units in the charge's currency; the reversal inherits it and
the foreign key enforces it. Outbound, `refundAmountCents` converts exactly
(`NativeToRailMinorExact`); NMI sends `nmi.WireAmount`, Stripe the minor integer.
Inbound, Stripe and CCBill amounts widen with `moneyutil.CentsToMicros`; NMI
notices go through `nmiRefundAmount` (another currency is refused) and
`RailMinorToNative`, refresh through `RemoteTransaction.nativeIn`.

Checks:
- `DecodeRefundPayload` refuses a payload without a canonical fiat currency.
- OR-J20-S01 pins the provider effects: 3000 charged, 1000 and 2000 refunded.
- `GetRefundTotalByPaymentID` nets reversals and `ValidateRefund` keeps the total
  within the charge, also under concurrency (OR-J20-S02).
- The Stripe refund and dispute paths convert with `CentsToMicros` without
  reading the object's currency: confirm it must equal the charge's.

### 4. Access control and tenant isolation
Refund and external-payment routes need `merchant:customer:manage`, reads
`merchant:customer:read`; a customer lists only its own payments
(`selfAccountCustomer`). Every payment read requires the bound merchant
(`merchant.Require`) and every query names it.

Checks:
- OR-J20-S04: another merchant's refund of the payment is `ErrNotFound` and moves
  nothing.
- `Payments.Refund` is `Level: LevelUpdate` in `internal/http/routes/payments.go`.
- OR-J21-S03: a receipt cannot be relinked to another customer or merchant.

### 5. Contracts match the code
The methods, `billing.Payment`, `billing.RefundPaymentParams` and the routes are
in `api/go.txt` and `api/openapi.json`; `payments` and `provider_intents` are in
`api/schema.txt`. The in-process client calls the same routes as the remote one.

Checks:
- `go -C tools run ./contracts` shows no removed line here.
- A new reversal kind adds to the `reversal_kind` CHECK and `billing.PaymentKind`.

### 6. Data lifecycle
`payments` is permanent, soft-deleted only by `openrails prune`. Refund intents are permanent (they moved or refused money); `webhook_events` go 90 days after completion. Nothing here is partitioned.

Checks:
- `internal/retention/tables.go`: `payments` `Permanent`, `provider_intents` `Rows` but kept when it moved or refused money.
- Reads filter `deleted_at IS NULL` (`ListRefundsForPayment`,
  `ListRefundRowsForTotal`).

### 7. Work scales with activity
Staff refunds run inline; an unfinished intent has its own
`openrails.provider_operation` job and `provider_intents_next_attempt_at_idx`
finds it. Provider facts arrive by webhook or watermarked refresh.

Checks:
- Refund paths read reversals by `refunded_payment_id` or a provider transaction
  id (`ListRefundsForPayment`, `ListRefundRowsForTotal`, `GetByPSPTransactionID`).
- The payment reads earlier applied credit adjustments by the original payment ID to cap partial reversals.
- The dispute monitor runs per chargeback or fraud warning, or per sale while its incident is open (`PSPHasOpenThresholdIncident`), and reads at most 62 days of records (`disputerules.Span`) through `payments_occurred_at_merchant_idx`, `disputes_chargeback_at_idx` and `disputes_disputed_at_id_idx`.

### 8. Abuse protection
Refunds are staff-only. Provider webhooks use the `webhook` bucket and per-rail
body caps ([limits](../standalone.md#abuse-limits)). Staff refunds are bounded by destructive
admission, external payments by `middleware.AdminOperationOffChannel` (10 a
minute).

Checks:
- No customer route reaches `PaymentService.ReserveRefund` or
  `service.Service.RecordPayment`.
- `POST /v1/payments` refuses a `transaction_id` containing card data
  (`cardguard.ContainsPAN`).

### 9. Destructive-action safeguards
Every staff refund is a `destructive.Refund` command, admitted before anything is reserved and finished with its outcome; a replay spends nothing again. The intent records `OriginAdmin` and the staff subject, which `finalize` names on revoked access. System refunds are autonomous maintenance. Payment protection uses the shared merchant and deployment allowances, waits under a hold or a write posture below `full`, and requires merchant destructive arming for same-card provider cancellation.

Checks:
- `executeAdminRefund` refuses when `DestructiveAdmissions` is nil;
  `startProtectedEffect` refuses an `OriginAdmin` intent with no admission.
- A failed transaction finishes the admission `OutcomeNoEffect` or
  `OutcomeUncertain` (`executeAdminRefund`).
- OR-J34-S01 to S04 test the shared ceilings and holds, through credit
  revocations rather than refunds.

## Tests

- J20: OR-J20-S01 partial then full refund (`TestRefunds`); OR-J20-S02 concurrent refunds, OR-J20-S03 lost response, OR-J20-S70 dashboard refund under a failing read, OR-J20-S07 NMI refusals released, OR-J20-S08 an unresolved NMI refund closed by the operator, OR-J20-S71 a Stripe refund past the replay window closed by the operator (`TestRefundRecovery`); OR-J20-S04 foreign and off-rail refunds (`TestRefundBoundaryContract`); OR-J20-S05 CCBill partial refunds (`TestCCBillRefunds`); OR-J20-S06 a won dispute nets against its chargeback (`TestRefunds`).
- J21: OR-J21-S01 to S03 external payments (`TestExternalPayments`).
- J15 (`TestProviderTime`): OR-J15-S73 keeps sales changed after the prune window; OR-J15-S75 keeps pending refund reservations and booked NMI chargebacks out of prune excess.
- J46 (`TestDisputes`): OR-J46-S01 a chargeback; S02 an inquiry, its escalation and the reconcile pull; S03 RDR and CE 3.0; S04 won and lost disputes stay decided; S06 CCBill; S07 early fraud warnings; S08 the monitor's incidents and resolution; S09 Mastercard's previous-month basis; S10 the levels in force; S11 the blocked card; S05 an NMI batch; S12 the dispute metrics; S13 the program standings across a restore; S14 refund reasons; S15 only the charged card is blocked; S16 reports on unknown charges; S17 an operator attaches an unmatched NMI chargeback; S18 an NMI chargeback of a refunded charge books nothing with no unbooked incident and the review advises contesting it; S19 the cancel of another NMI schedule on the card is final while its delete waits, its paid access standing; S20 a Stripe subscription a chargeback ended is not resumable; S22 one customer's NMI charges match the one inside the chargeback's day; S23 a CCBill chargeback naming no recorded charge uses the newest only when it fits; S24 an NMI chargeback matches the one charge inside its calendar day; S26 a reprocessed NMI batch books an entry without an id once; S27 a failed NMI match is retried and books the entry once; S28 a chargeback withdraws only its pack's rest, leaving credit bought with another card; S29 the charged NMI schedule is deleted while disarmed, and another provider-billed schedule on the card keeps its paid period, never renews and then ends; S31 the monitor and the program ratios read the records, with no stored count; S32 a chargeback near several identical charges matches none by nearness unless they are one subscription's.
- Credit-line reversals (`TestMixedInvoiceCreditRefunds`): OR-J22-S07 (the adjustment posts at settlement), S08 (refunds, chargeback and won dispute), and S09 (recovery brings back the cash).
- OR-J20-S09: a full NMI dashboard refund revokes its payment's access and the engine membership renews; redelivery changes nothing, and a partial refund keeps access. OR-J20-S10: an NMI void revokes only its sale's access and the membership renews.
- OR-J27-S04: a staff refund returning all a purchase took ends its access unless `keep_access`, a partial one keeps it, and neither cancels a membership; OR-J38-S37 (CCBill
  chargeback); OR-J38-S43 (a late CCBill sale held for refund).
- CCBill refunds through DataLink: OR-J38-S145 a duplicate FlexForm sale refunded and canceled once and booked from CCBill's notice; OR-J38-S146 a rebilled one refused with its repair; OR-J38-S147 a `-7` read back, never resent; OR-J20-S210 a staff refund of a one-charge subscription, a partial or rebilled one unsupported; OR-J15-S32 a duplicate subscription's one charge (`TestCCBillDuplicateRefund`, `TestCCBillAdminRefund`). OR-J38-S150 a stalled claim's late fence sends nothing; S151 a refused refund made in CCBill's admin clears its repair; S152 a notice naming no recorded charge books by subscription, and a day unbooked raises the repair; S153 an operator releases or confirms a refund the reads never showed, and the reads stop after three days (`TestCCBillRefundRecovery`).
- OR-J20-S211: a refund the posture gate held is released by a chargeback and never sent once armed (`TestRefundSendFence`).
- OR-J20-S216: an NMI chargeback that could not be booked (a refund was already made) stops later refunds of the charge; a booked one still refuses them and a charge without one still refunds (`TestRefundSendFence`).
- OR-J20-S213: a Stripe refund booked as succeeded that Stripe then fails changes no payment, wallet or access and raises one `ledger.unbooked` item naming it, which no repeated notice adds to or reopens once resolved (`TestRefundRecovery`).
- No Go package test covers this system; `sqlc vet` prepares its queries.

Gaps:
- No scenario sets a nondefault `provider_refund_access` policy.
