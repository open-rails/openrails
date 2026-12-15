# Collection and dunning

Collection decides what happens when a customer's card refuses money OpenRails asked for. The decline table maps every rail code to one reason and action; the retry schedule collects money owed (renewals OpenRails collects, usage invoices); arrears delinquency tracks how long a usage debt goes unpaid. Merchants set the retry schedule, for renewals and usage invoices alike, and the arrears grace periods. Renewal admission and the state machine are in
[subscriptions](subscriptions.md), usage rating in [usage billing](usage-billing.md).
Guides: [dunning](../client.md#subscriptions), [spend allowances](../client.md#allowances-and-the-gate).

## Concepts

- **Decline table:** `internal/decline`: rail code to `billing.DeclineReason`,
  its `billing.DeclineCause` (customer, issuer, fraud, merchant, processing or
  unknown, which fixes the `billing.AttemptOutcome`: declined, refused or
  error) and `Action` (`Retry`, `FixPaymentMethod`, `NonRecoverable`).
- **Dunning policy:** the `dunning_policy` setting (`billing.DunningPolicy`),
  resolved into a `collection.Policy`.
- **Case** (`collection.Case`): the dunning of a bill OpenRails collects on a schedule, held on that invoice: a usage invoice, a merchant invoice charged automatically, or the renewal invoice of a subscription's due that the engine charges or OpenRails duns over an NMI schedule. The subscription keeps only its status (`past_due`, `awaiting_method`). Columns: `next_collection_attempt_at` (the next charge), `dunning_declines` (declines charged against the retry budget), `dunning_transient_declines` (try-again answers the quick ladder retried, charged nothing), `dunning_declined_at` (the latest charged decline), `dunning_advised_at` (network advice's earliest retry), `dunning_wait` (`payment_method`, `advice`, `held`, `provider`) with `dunning_ends_at`, and `dunning_resumed_at`.
- **Current policy:** no case keeps a policy. Every decision reads the merchant's current one, so an open case follows an edit from its next scheduled step (below).
- **Window:** `Policy.Window`, the last offset plus min(24 h, cycle/2), from the renewal's due date, or a resumed case's first own attempt (`Case.Start`). A case ends there unless a retry ran late (`Case.End`), and never runs past the next renewal, its invoice's period end.
- **Resumed case:** a renewal missed while OpenRails was not collecting (paused, down, or before an import's cutover), dunned once a provider read newer than the pause finds it unpaid (`invoices.dunning_resumed_at`).
- **Certainty leg:** what a terminal outcome needs (`collection.Certainty*`).
- **Delinquency:** `current`, `grace` or `delinquent` per (merchant, customer, currency), computed from the customer's overdue usage invoices; never stored.

## How it works

**Classifying.** `decline.ClassifyEvidence` looks up the code. An NMI code that names no cause (200, 260, 300), an unknown code or none is read by its response text (`internal/decline/texts.go`): a bracketed code in it (`[253] Pick up card - SF`) counts as the code, else a text rule names the reason ("Issuer Declined MCC" is `transaction_not_allowed`: the issuer refuses this merchant's category, so the card waits for another). A specific code always wins. Live answers, OpenRails' retries and schedule charges a pull reads all pass the text. The issuer's own
code (NMI's `processor_response_code`, which a subscription or invoice collection's
decline reads from the Query API, or Stripe's `network_decline_code`) names the
cause of a generic decline, but never makes it terminal. A CVV mismatch
overrides the code, and a ZIP mismatch replaces a generic decline. A Stripe
charge Radar blocked is classified by its block reason (`blocked_by_psp`), not
the fraudulent decline it reads as. Network advice turns a retry into
`FixPaymentMethod` but never makes it terminal: Stripe `do_not_try_again` or
`confirm_card_data`, Mastercard 03, 21, 01, 40 or 41, or an issuer code in
`decline.IssuerForbidsReattempt`. Mastercard 24 to 30 set `Result.RetryAfter`.
An `Unmapped` code still retries; `decline.AlertUnmapped` logs it. Each answer is a
`payment_attempts` row with its outcome, cause, reason, action and the PSP's
and network's advice codes.

**Schedule.** `collection.DefaultPolicy` retries nothing under 4 days, +1 d and
+2 d under 28 days, and +2, +4, +6 and +9 d beyond; transient answers first get
a 5 and 30 minute ladder. `collection.PolicyOf` fills omitted fields, and
`merchantconfig` validates the setting with it. `Policy.Validate` refuses
retries past the shortest cycle they cover, or attempts on one card that could
pass 15 in 30 days or 10 in 24 hours. A cycle of 0 or less is
`collection.ErrUnknownCycle`: nothing is charged or ended, and a
`config.invalid` incident is raised.

**Subscription dunning.** `SubscriptionLifecycleService.FailMembership` applies
each declined renewal attempt under the subscription's row lock. (Stripe- and
CCBill-owned subscriptions retry at the provider; OpenRails mirrors `past_due`.)
An engine NMI renewal refused for the merchant's account or request (410, 411, 440, 441, 460), including a lost answer read from NMI's order, is held: it adds no dunning or customer notice, an active member's access follows `access_while_renewal_held` (an already `past_due` member keeps what its dunning policy gives), and it is sent again only after a backoff of two hours doubling to a day (`intents.MerchantRefusalBackoff`, its renewal invoice's `next_collection_attempt_at`) until its period elapses. a `payments.failing` incident tells the operator while the refusals continue; 300 and 461 follow dunning.

- A decline is decided by `collection.Decline` on the case its renewal invoice holds (`openCase`: an engine renewal's admission opened it; an NMI schedule's is the cycle's `provider_cycle` bill, recorded unpaid by `observed.CycleInvoice` when NMI's receipt has not).
- `Retry` bumps `dunning_transient_declines` or `dunning_declines` and sets
  `next_collection_attempt_at`, no sooner than the network advised after the decline
  (`FailMembershipParams.RetryAfter`, from `DeclinedAt`) or an earlier
  decline's advice still allows; `dunning_advised_at` records an advised retry.
  The case then ends at `Case.End`: the window's end, or the slack
  past the last retry the schedule will make, so a delayed case still makes
  every attempt its policy allows, but that slack never runs past the next
  renewal (its invoice's period end: NMI's own next charge for an NMI schedule,
  else the cycle). Advice that allows no retry
  before the next renewal leaves the case `past_due` with no retry and
  wait `advice` ending at that renewal, where the due pass ends it
  (`EndAdviceDeferred`). A case whose last scheduled retry the advice set ends
  exhausted with the cancel reason `issuer_deferred`. A retry late for any other
  reason keeps the policy's schedule, and a quick transient retry still waits
  for standing advice. Advice is a card's: a new card, or the old one an
  account updater replaced, drops it and the deferral it set (`ReplaceMethod`,
  or `ForgetAdvice` when staff choose the card). A spent schedule is
  `lifecycle.DunningExhausted`. A customer's own retryable engine decline spends
  no scheduled retry and keeps the case's count, next retry and end; network
  advice can still delay that retry.
- `FixPaymentMethod` moves the case to `awaiting_method`, sends
  `payment_method_update_required` (`payment_method_failed` when it queues a
  refresh of a possibly reissued card) and waits `payment_method` until the window's end;
  an expired card may queue a refresh ([payment methods](payment-methods.md)).
- `NonRecoverable` or a spent schedule cancels, ends access and queues the provider cancel, given a certainty leg and an open `destructive.Gate`. Otherwise `lifecycle.TerminalHeld` keeps engine members `past_due`, makes NMI-schedule members `unverified`, and records it: one the merchant's disarmed destructive actions or limited writes hold is an item (`subscription:<id>`) of that cause's `hold.controls` incident; any other raises `renewal.stalled`, which tells the merchant's operators once per case and names what lets the outcome apply (a re-import or a provider check).
  A held engine case waits `held` from the instant held; `EndHeldOutcome` ends it on the merchant's due pass that arming queues. Its record closes when the case ends by any route.
- Access while dunning follows `access_during_dunning`. A confirmed final failed retry ends grace even when the provider stop is held. Passing over a retry within 72 hours of NMI's next rebill leaves the subscription past due under its existing access policy. A renewal recovered under `access_during_dunning: suspend` is backdated to its original due date, so the customer pays for the days without access.

Historical entitlement checks and tenure derive engine renewal grace from the cycle due date, the transition out of `past_due`, the confirmed failure cutoff and the paid access's revocation time. The same windows govern a gated invoice's eligibility at the time an external payment was received. Grace includes its start and excludes its end. A scheduled retry has no effect on the end until collection records an outcome.

Engine renewal grace uses the policy effective at the requested time. `merchant_config_changes` supplies it from the time each merchant document change was recorded. A known document with an omitted dunning policy uses `keep`. When the effective policy cannot be recovered, the read uses a policy recorded on the dunning case if one exists, otherwise the merchant's current policy. Renewal cases currently carry no policy snapshot, so dates before the recorded merchant history use the current policy.
- A case emails its member twice at most. Its first failed attempt records the case's one payment-issue notice (`subscriptions.PaymentIssueNoticeID`, keyed by the renewal due): `payment_method_failed`, naming the amount and when it is retried, or `payment_method_update_required` when the card must be replaced; retries, and a later ask for a card in the same case (`AskForCard` after a decline's refresh), record nothing more. The end is `subscription_ended` (`expired` or `non_recoverable`), naming the renewal unpaid; when the first decline ends the case, its failure notice is disabled (`resubscribe`) and the end is the one email.

**Due pass.** `riverjobs.DunningWorker` (`openrails.dunning`) runs in each
hourly `openrails.billing_pass`. It reads merchant ids
(`ListDueDunningMerchants`), then pages `ListDueDunningSubscriptions` inside
each merchant's `RunInMerchantScope`. A due row gets one action: an NMI retry
is enqueued (`ManualRebillHandler.EnqueueScheduled`); an engine renewal is
admitted ([subscriptions](subscriptions.md)); an expired wait ends
(`EndDue` with `EndAwaitingMethod`), and so does a case the advice deferred to its renewal
(`EndAdviceDeferred`); a stale row parks `unverified` (`ApplyLocalUnknown`);
or the provider is asked by id (`AskProviderPastGrace`). A second scan asks about
provider-billed subscriptions whose paid period ended before their rail's
deadline, 24 hours for an NMI schedule and 48 for Stripe and CCBill
(`AskProviderOverdueRenewal`). A row
whose processing fails raises `renewal.stalled`; a row left unchanged is
due again at the next pass, and one still due a day past its due day is in the
pass's overdue report (`openrails_job_progress`).

**Resumed collection.** No special action resumes collection: the stale-row rule above parks a renewal older than its window `unverified`, and the provider read that follows decides it (`reconcile.ResumeDecision`); an import's first read decides its subscriptions the same way, from the period NMI's live schedule is in. An NMI schedule whose read finds the renewal declined (or skipped) and the schedule live (NMI's next charge ahead), with no case of its own run for it, opens a resumed case (`SubscriptionLifecycleService.ResumeCollection`, lifecycle event `collection_resumed`): the periods NMI billed and declined meanwhile are passed over unbilled (their open renewal bills are voided, and a later receipt settles no cycle before the case's renewal), and the case collects the renewal NMI's current period starts at, since NMI charges on its own dates. Each NMI decline is the unpaid cycle its day falls in (`observed.ScheduleBill`). Its first attempt is due at once, under the merchant's current policy; when the due pass admits it, `dunning_resumed_at` moves to it, and the window and retry schedule run from there (`CaseStart`), so declines before the pause spend none of the case. Resumed cases' attempts, first and retries, draw on the merchant's daily budget (`resumed_attempts_per_day`, default 50, `collection.DefaultResumedAttemptsPerDay`; 0 holds them): `DunningWorker.resumedPass` takes them first in each pass, in the order `ListDueResumedSubscriptions` gives (cases already attempted, so their retries keep their days; then a card whose account updater answered since the renewal was due; then the most recently paid), counts the day's admissions by their operations' `origin_reason` (`intents.ResumedRecoveryReason`, the UTC day), and moves an attempt the budget cannot take to the next budget day (`DeferResumedAttempt`). A case still waiting runs its window from its due attempt, so the budget delays a case but never shortens it. On-time renewals and their retries are never counted. A success pays NMI's current period, ending where NMI charges the next. A non-recoverable answer ends it at once and network advice holds as in any case; like every NMI case it stops at NMI's next own charge, after which a fresh read resumes that renewal. A subscription whose last paid period began more than six months (`reconcile.ResumeCutoff`) before the read ends unpaid instead, never charged: certainty leg `collection.CertaintyResumeCutoff`, cancel reason `unpaid_past_resume_cutoff`, the NMI delete queued, through the same destructive gate. A member's cancel and a chargeback are final: a canceled row is never read into a case. An engine renewal past `EngineRenewalAdmissionEnd` (its period's end, or for an active subscription the end of its renewal grace when later) is still refused for the operator; one collected late whose next period is already due queues the merchant's due work again, so it catches up at once rather than staying a period behind.

**Customer retries.** `POST /v1/me/subscriptions/{id}/retry-now` (NMI
schedules) and paying an engine renewal invoice with the subscription's card pass
`intents.AdmitCustomerRetry` before any provider call. From
`GetCycleCardStanding` it refuses (`ErrRetryNeedsNewMethod`) once the customer's
declines on the card reach `customer_retries` (default 3, per card), after a
non-recoverable decline or forbidding issuer code, and while `awaiting_method` unless
`decline.HolderCanClear`. Another card is always admitted.

**Usage and merchant invoices.** An `invoice_collection` operation charges a due usage invoice, or a merchant invoice created with `collection_method: charge_automatically`, on the customer's default card under their collection agreement. On a decline, `InvoiceCollectionHandler` applies the same `collection.Decline` to the answer and its advice (Stripe's and the network's) under the merchant's current policy, with the invoice's period as the cycle (at least 4 days; a merchant invoice has none and is dunned as a monthly bill): the transient ladder, network advice and retries spaced from the decline, as a renewal's. `usage.DeclineCollection` writes the case: the next attempt, or a wait for a card with no end; when terminal a usage invoice is `uncollectible` and a merchant invoice stays open, charged no more. A paid merchant invoice settles as any does (`invoices.Service.Paid`: payment, fulfilment, preserving the number assigned at issue). Designating a default card resumes a case waiting for one. How an open usage invoice is collected follows the customer's current invoice profile from its next step (`FollowUsageCollectionMethod` in the profile's write): `send_invoice` stops its schedule, `charge_automatically` makes it due at its due date or now.

**Policy edits.** Open cases follow a changed policy from their next scheduled step (`subscriptions.ReplanDunningPolicy` in the edit's `openrails.settings_follow` job, whatever wrote it, over the merchant's open cases only): a scheduled retry moves to the new spacing from its latest charged decline, never before standing advice; a renewal's wait for a card ends the new window after its start. A case whose charged declines already spend a lowered policy keeps its scheduled time, and the due pass ends it then, uncharged (`EndPolicySpent`), through the same certainty and destructive gates; a raised policy gives it more retries.

**Delinquency.** `delinquency.Compute` is the one answer: from a customer's open usage invoices in a currency (`ListCustomerOverdueUsageInvoices`, on `invoices_usage_open_idx`), the merchant's policy with its billing-policy overrides, and an instant. An invoice is overdue once its due date passes; the customer is in grace from the oldest one's due date, and delinquent once that one's grace ends and the overdue sum reaches the floor. Invoice views (`Delinquent`), at-risk MRR, the at-risk subscription list and members read it (`delinquency.Read`), and a sync's views, for admission (`delinquent_unpaid_invoice`), every viewed account's in one read in their snapshot (`delinquency.Statuses`, OR-J24-S231); nothing stores it. Transitions are told once each, as `host_outbox` rows (`delinquency.grace`, `.entered`, `.cleared`) keyed by their invoice, state and instant; entering or leaving `delinquent` also notifies the customer. A change to a usage invoice (`usage.Changed`) tells its own transition in its transaction, from the invoices before and after it; a policy that cannot be read never fails the change: a change leaving no overdue invoice where there was one still tells `delinquency.cleared` (without `from_state`, `grace_days` or `amount_floor`, and with no customer notice, since grace and delinquent cannot be told apart), and any other announcement is skipped and logged; the hourly pass (`delinquency.Pass`) tells what time began within `delinquency.Lookback` (a week), an invoice falling due or a grace end, dated at that instant; a change to a customer's or the merchant's policy tells what it moved. Nothing is revoked or canceled.

Tables: `invoices` (the case: `next_collection_attempt_at`, `dunning_*`, `due_at`), `subscriptions` (`status`, the period; a provider-run row's provider grace from `provider_read_at`), `payment_attempts` (`renewal_due_at`, `invoice_id`), `subscription_changes` (kind `renewal_missed`), `provider_intents` and `incidents`.

## Interfaces

- **Go:** `Subscriptions.List` (`SubscriptionListParams.Dunning`, giving `billing.SubscriptionDunning`); **HTTP:** `GET /v1/renewals`, `GET /v1/payment-attempts`, `GET /v1/invoices`, `POST /v1/invoices/{id}/waive-balance`, `POST /v1/invoices/{id}/mark-uncollectible`, `GET /v1/incidents`, and `Merchant.Update` (`DunningPolicy`, `ResumedAttemptsPerDay`, `ArrearsGraceDays`, `UsageBilling` with each currency's `DelinquencyFloor`).
- **Staff:** `GET /v1/subscriptions?dunning=true` (each case's `dunning`: attempts, retries left, next or final attempt, last decline, the renewal's `amount` and `currency`, `resumed`), `GET /v1/subscriptions/dunning-plan` (`subscriptions.ResumedBacklogPlan`: the resumed cases waiting for a first attempt in budget order, then the overdue NMI renewals no read has settled, each with its budget day or ending unpaid past the cutoff; the console's Subscriptions › Dunning page shows it while collection is held), `POST /v1/subscriptions/{id}/cancel` with `stop_dunning` (ends a case now as `expired`: access ends, its provider stop held while destructive provider actions are disarmed; `AdminSubscriptionService.StopDunning`), `GET /v1/renewals`,
  `GET /v1/payment-attempts`, `GET /v1/invoices?overdue=true`,
  `POST /v1/invoices/{id}/waive-balance`, `…/mark-uncollectible`,
  `PATCH /v1/configuration`.
- **Customer:** `POST /v1/me/subscriptions/{id}/retry-now`,
  `POST /v1/me/invoices/{id}/pay` ([invoices and checkout](invoices.md)).
- **Notices:** `payment_method_failed`, `payment_method_update_required`,
  `invoice_overdue`, `invoice_collection_stopped`, `account_delinquent`,
  `account_delinquency_cleared`; host events `delinquency.*`
  (`billing.DelinquencyHostEvent`); incidents `renewal.stalled`, `hold.controls`, `config.invalid`.

## Guarantees

### 1. Exactly-once provider calls
No pass calls a provider. Every retry is a `provider_intents` row
(`manual_rebill`, `subscription_collection`, `invoice_collection`) recorded before
its job, or a customer's request, runs it. An uncertain NMI submission is read,
never resent (`internal/intents/collection_resend.go`). A customer retry needs
an `Idempotency-Key` (reused elsewhere: `payment_idempotency_conflict`).

Checks:
- The due queries skip a row whose intent is `pending`, `in_flight`,
  `unknown_needs_verify` or `failed_retryable`.
- `DunningWorker.processSubscription` calls no provider: it enqueues, admits or
  applies a local transition (OR-J16-S32); the usage pass only enqueues (OR-J26-S53).
- OR-J26-S55: a refused collection keeps its nonexecution proof.

### 2. Agreement with providers
`lifecycle.RenewalDeclined` ignores a decline for a canceled row or another period. The completion handlers also require an unchanged failure count. A provider-run subscription is mirrored, not retried. Converge, the pull, the unknown cohort and NMI verification judge a provider-declared failure against the subscription's own window (`Policy.Window` of its cycle): its case policy's where OpenRails duns it, the built-in one where the provider retries. A row past its case end (`Case.End`) is not charged again: an NMI row parks `unverified`, a provider-billed row is asked by id, and an engine renewal past `EngineRenewalAdmissionEnd` is refused and goes to the operator (`renewal.stalled`; access as the dunning policy left it): a dunned one's period end, or an active one's renewal grace end when that is later. A delayed case still makes every attempt its policy allows: an engine retry admitted inside its case but sent late (its read before sending failed) is still sent until `EngineRenewalAdmissionEnd` of the period it pays for, and its remaining retries follow it, so a charge can land after the window.

Checks:
- `internal/intents/manual_rebill_completion.go` and `internal/modules/checkout/subscription_collection_intent.go` check the period end (the engine renewal its `EngineRenewalAdmissionEnd`) and `FailureCount`. Scenarios: OR-J16-S04, S30, S70 and S71.

### 3. Exact money
A retry charges its payload's frozen renewal terms through
`moneyutil.NativeToRailMinorExact`, which refuses inexact amounts. A usage
collection freezes its amount in `InvoiceCollectionPayload`. Delinquency sums
`total - amount_paid` per currency (`ListCustomerOverdueUsageInvoices` filters
`o.currency`).

Checks:
- The NMI and engine admissions convert with `NativeToRailMinorExact`.

### 4. Access control and tenant isolation
Staff reads need `merchant:customer:read`, write-offs
`merchant:customer:manage`, policy settings `merchant:config:manage`
(`Route.Needs`). `retry-now` needs the customer acting in person
(`actionCustomer`) and finds only that customer's subscription
(`GetCustomerSubscriptionByID`).

Checks:
- `ListDueDunningMerchants`, `ListOverdueRenewalMerchants`, `ListOverdueUsageMerchants`
  and `ListDueUsageCollections` return ids; work runs in `RunInMerchantScope`
  (OR-J16-S05).
- `GetCycleCardStanding` and `ListCustomerOverdueUsageInvoices` name `merchant_id`.

### 5. Contracts match the code
`billing.DunningPolicy`, `SubscriptionDunning`, `DeclineReason` and
`DelinquencyHostEvent` are in `api/go.txt`. The routes are in
`api/openapi.json` and the tables in `api/schema.txt`. No case keeps a
policy: an edit applies to open cases from their next step.

Checks:
- OR-J16-S51 (a lowered policy drops a retry past it, ending the case when it was due) and OR-J16-S53 (a raised one gives more retries at its new spacing).
- `collection`'s `TestDeclineFollowsTheCurrentPolicy`.

### 6. Data lifecycle
In `internal/retention/tables.go`, `payment_attempts` and `subscription_changes` (but its `terms` changes) are `rows` (25 months) and `subscriptions` is `state`. No partitioned table is read. Delinquency stores nothing: a restored merchant's is computed from its invoices, and the pass tells onsets within the lookback, which `host_outbox`'s 90-day retention outlasts.

Checks:
- Each table comment carries its `Retention:` sentence.

### 7. Work scales with activity
Due work reads partial indexes in bounded cursor pages:
`invoices_collection_due_idx` (a case's or usage invoice's next attempt), `invoices_dunning_ends_idx` (a wait's end),
`subscriptions_current_period_ends_at_engine_due_global_idx` (an engine renewal with no renewal invoice yet)
and `subscriptions_provider_past_due_idx`. A row left unchanged stays due: the hourly pass takes it again, and a day past its due day the pass reports it overdue. The delinquency scan reads the merchants owed an overdue usage invoice, then each one's invoices due in the lookback or one grace earlier (`ListDelinquencyCandidates`, on `invoices_due_at_open_idx`); it leaves nothing due, so it reports none overdue.

Checks:
- Scenarios: OR-J26-S02, OR-J26-S40, OR-J04-S45 and OR-J16-S31 (a held row is
  taken again by every pass and reported a day overdue).

### 8. Abuse protection
`retry-now` is in the `subscriptions` rate-limit bucket (`subscribe` limit, 20
rpm, captcha when configured). It checks the card-testing ledger before charging
(`refuseBlockedCardAttempt`) and counts a refusal (`noteCardDecline`).

Checks:
- `RetryMySubscriptionNow` answers `card_attempts_blocked` before a charge when the customer has declines in either ledger window and the customer or address is blocked.
- OR-J16-S51 and S52: the retry caps hold the networks' reattempt limits.

### 9. Destructive-action safeguards
A terminal outcome needs a certainty leg and an open `destructive.Gate`. Under `limited`, the due pass holds terminal cancellations. A held engine case ends as a spent schedule on the due pass arming queues (`EndHeldOutcome`); its record closes when the case ends by any route. A held outcome keeps access under its cause's incident, telling the operators once (OR-J06-S70). Waiving and marking uncollectible run through `destructive.RunLocal` (`waive_order`, `mark_uncollectible`).
`subscription_changes` records the actor of each status change.

Checks:
- The engine, NMI, converge and Solana crank callers pass `TerminalBlocked` from `destructive.Gate` (OR-J34-S39), for any decline, since spending the schedule is terminal too.
- `EndDue` keeps a blocked row, under its cause's incident (OR-J16-S31).

## Tests

Journeys:
- OR-J14-S71, S72 (merchant-side NMI renewal refusals skip dunning, follow the held-renewal policy, tell the operator and wait a backoff between sends).
- OR-J16-S01 to S05 (schedule), S30 to S32, S70 to S72 (provider-seen declines, due work), S40 to S43 (do-not-retry), S50 to S53 (policy limits), S54, S55 (a failure's window is its own policy's, for its cycle), S80 to S84 (resumed collection: a fresh read first, the window from the first own attempt, a do-not-retry answer, one period charged, the six-month cutoff, the daily budget).
- OR-J26-S01 to S04, S30, S40, S50, S51, S53, S55, S59 (usage collection, delinquency), S67 to S69 (delinquency computed at once and told once at its instant; a change in grace; the floor and two overlapping invoices); the rest of J26 is in [usage billing](usage-billing.md).
- OR-J45-S16, S17 (NMI declines read by their response text).
- Related: OR-J04-S42 (`access_while_renewal_held: suspend`), OR-J04-S43, S45,
  S70, OR-J12-S08 to S11 (expired-card refresh) and OR-J12-S20 (NMI's updater resumes a schedule).

Other tests: `internal/decline`'s table tests (`TestNMIResponseText` maps each response text with its published meaning); `internal/modules/delinquency`'s `TestComputeOnsets`, `TestInvoiceChangeCommitsWithAnUnreadablePolicy`, `TestClearsWithoutPolicy` and `TestClearanceWithoutPolicy`. `critical/` covers `internal/modules/collection` and `internal/modules/delinquency` (`TestDunning`, `TestDunningSchedule`, `TestDoNotRetry`, `TestDueWork`, `TestUsageBillingContracts`, `TestDelinquency`, `TestNMICollectionRefusal`, `TestBillingPass`).

Gaps:
- No scenario sends advice on a declined usage-invoice collection: the Stripe fake has no invoice collection.
- Untested: `access_during_dunning: suspend`; the unknown-cycle
  `config.invalid` incident; a Solana schedule spent while the merchant is disarmed.
- Nothing checks that `decline`'s `reasons` covers every
  `billing.DeclineReasons()` entry.
