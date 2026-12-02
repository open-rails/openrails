# Findings and alerts

The staff review queue and how merchants hear about it. Reconciliation, converge, configuration checks, webhook parks and pay URL failures record what needs a person as findings; a provider read's finding that carries a change is a proposal a person approves or dismisses; a live provider subscription converge cannot land is parked with a finding until its cause is fixed. Findings that need review alert the merchant by email and alert webhook. Staff work the queue in the console ([billing-ui](billing-ui.md)), with the Go client or with the `openrails` CLI. Integration guides: [proposals and findings](../client.md#proposals-and-findings), [alerts](../client.md#alerts).

## Concepts

- **Finding**: one cause of a problem, a row of `operator_findings` keyed by merchant, type, PSP and cause (`cause_key`), with the records it affects in `operator_finding_records`. `internal/findings` registers every type: its severity, its class (`issue`, `info` or `proposal`), what names its cause (one finding per type and PSP, a named key such as a plan or a price, or each record its own), how it closes and where it alerts; a test fails for a type raised but not registered. Types are namespaced by plane (`pull`, `derive`, `life`, `consistency`, `notify`, `catalog`, `books`, `mrr`, `card`, `import`); status is `reconcile_required` or `requires_review` (open), `auto_fixed`, `fixed`, or `ignored` (a dismissed proposal only).
- **Episode**: one opening of a finding, from its first open record to its close. It alerts once; a person acknowledges it or snoozes it until a time. A closed finding seen again opens a new episode.
- **Proposal**: a `pull.*` finding carrying a `change` and the basis it was computed on; only `proposals.Executor` applies it.
- **Approval run**: the audit record for one approve call's applied changes.
- **Park**: a `parked_provider_subscriptions` row: a live provider subscription converge cannot land (`billing.ParkReason`: `price_unmapped`, `customer_unlinked`).
- **Alert**: one episode of a finding, or a destructive hold, sent to the alert email and alert webhooks.

## How it works

**Findings.** Every raiser goes through `findings.Raise`: it opens or observes again the finding of its cause and records its subject on it; `findings.Clear` clears a record that recovered (a finding closes with its last record), and `findings.Resolve` closes a cause with every record. Every other writer that clears records or closes findings runs its statement through `findings.ClearWith` or `findings.CloseWith`, which settle counts, closures and parked Stripe reads in the same transaction. A provider read resolves the proposals it no longer sees (`AutoResolveVanished`); converge selects the records of its standing types it no longer reports (`ListClearedFindings`) and clears them through `findings.ClearWith`. `ListFindings` answers the open issues unless a class, type or status is named, most severe first, then oldest, without snoozed ones; `ListFindingSubjects` pages a finding's records. `ResolveFinding` resolves one at a time: `approve` runs the structured recommendation of the finding, or of one of its records (`subject_key`), with `override_params` merged; `resolve` closes the episode; `dismiss` closes one record (`subject_key`) as the person's (`operator_finding_records.dismissed_at`): it needs no addressing, so that subject seen again raises nothing, whatever the type; another subject raises as usual. A failed run leaves it open with the error in its notes (`AppendFindingNotes`). Approving a recommendation that refunds, cancels, or grants or revokes a product also needs the permissions of the staff routes whose effect it runs (`handlers.FindingActionRoutes`). `AcknowledgeFindings` and `SnoozeFindings` take 1 to 100 findings each. A finding with no recommendation answers `finding_not_actionable`, a `pull.*` finding `finding_requires_merchant_config` (it is a proposal), and `life.block.breaker` `permission_required` (it clears with its hold).

**Proposals.** `ListProposals` answers open proposals unless a status is named, most severe first. `ApproveProposals` takes 1 to 100 ids (`billing.MaxBatchItems`) with an `Idempotency-Key` that replays the first answer and refuses another body (`idempotency_key_reused`); an unknown id or one that is not a `pull.*` finding refuses the whole call before anything runs. Each id runs in its own transaction: a basis that moved or evidence older than seven days resolves it `superseded`, applying nothing; disarmed destructive actions hold a change that ends access or writes to a provider (`destructive_actions_held`), and readonly writes one that moves money or writes to a provider (`provider_writes_held`), both left open (`held`); a failure leaves it open with the error in its notes (`failed`). A cancellation is admitted through the destructive policy before it applies. The first change applied opens the call's approval run, so one call is at most one run. `DismissProposals` closes proposals with required notes; a dismissed one is raised again only on other evidence. `openrails proposals foreign` (`proposals.Executor.Foreign`) closes a provider schedule nothing local names as not the merchant's. A PSP import's corrections are approved as one set when a person applies the import (`ApproveSet`).

**Parking.** Converge parks a live provider subscription it cannot land (`parking.Park`) and records it on its cause's finding: the unmapped price's `catalog.price.unmapped`, or `life.subscription.unattributed` per reason (`customer_unlinked`, and `plan_missing` for a schedule that names no plan), moving no money and canceling nothing. Fixing the cause (mapping the price, linking the customer) wakes converge in the fixing transaction (`parking.Wake`); the subscription's insert closes the park when it lands by any path (`landed`, `subscriptionlog`), and converge closes it when no longer needed (`converged`) or when the provider ended it (`gone`). Park and wake take the same advisory lock per cause, so the subscription lands once. While the PSP's import owns the subscription (`parking.ImportOwns`) the park raises no finding. `ListParkedSubscriptions` pages them newest first, by PSP, reason and release, and by PSP and plan (`PriceRef`).

**Duplicate subscriptions.** Converge raises `consistency.subscription.duplicate` when one account is billed twice for the same thing: two or more subscriptions a read confirmed live (`active`, `past_due`, `awaiting_method`) and not canceling, of the same product, the same tier group or products with a live entitlement in common, on one customer (`match` `customer`) or on customers sharing an email, lowercased (`match` `email`, imported data only). Customers sharing only a card are not one account. A landed subscription waits for the read that settles it (its `psp_reads` row for an import, roster gap or schedule to resolve): until then its start, which orders the pair, may still move; that read's end converges its customer. One finding per PSP, one record per later-begun subscription, keyed by the pair (`duplicate:<subscription>:<subscription>`, the lower id first, so a dismissal holds whichever a read later finds began first), naming the one kept, both subscriptions' start, last charge and amount, and the duplicate's charges since the kept one began with which are refundable (not CCBill, not already returned). Its recommendation `cancel_duplicate_and_refund` (approved per record) cancels the duplicate now as the merchant's (`AdminSubscriptionService.CancelDuplicate`, feedback `duplicate of sub_…`; access continues through the kept one) and refunds each of those charges (`refund_reason` `duplicate`), reporting each refund's outcome; a CCBill charge's is reported `refused` (refund it at CCBill), as CCBill refunds are made there. A CCBill sale for a membership the customer already holds, from our checkout or not, lands beside it as CCBill's subscription, so it is such a record: its approval cancels it through CCBill's cancel and leaves its refund to the operator. Disarmed destructive actions hold its provider stop and read-only writes the stop and the refunds, each waiting on its cause (`life.block.destructive`, `life.block.writes`); either way the approval stands. It applies to an email-matched record too: the duplicate is canceled and refunded on its own customer record, the kept one stays on the other. A read that ends either subscription clears the record: a subscription that stops billing queues the convergence of its customer and of the customers sharing that customer's email, so an email-matched record clears at once.

**Charged twice for one period.** Converge raises `consistency.duplicate.provider_charge` when a subscription's billing period holds more captured money, less its refunds (settled or pending), than its frozen total: a bill charged past its total, or, before its first accepted schedule cycle, where each charge is its own bill of one cadence, a charge made on a day the period before it still covered (a period opens with the first charge past the one before, by UTC day). One finding per PSP, one record per extra charge (`duplicate_charge:<payment>`), oldest first, so genuine partial payments are not extras. Each record names the bill, its total, the charge kept and the extra one with the amount past the total. Its recommendation `cancel_and_refund`, refund-only, refunds that amount (approved per record; held on the intent ledger while read-only). A CCBill charge carries no refund: it is refunded at CCBill and the record dismissed. A one-off bill charged past its total is `pull.bill.overpaid`.

**Terms against the catalog.** A provider-run subscription's MRR is what its provider charges: the version of its provider schedule (`provider_schedules`) in force, while that bills its price. A read accepts the terms the provider's record states as they are, a new version when they change (`reconcile.AcceptReadSchedule`). Where those terms differ from its mapped price's amount for its seats, currency or cycle (`mrrhistory.TermsDiffer`), `mrrhistory.Restate` raises one `life.subscription.price_mismatch` per cause for an operator: a price and the other terms its provider bills (cause `price:<price id>:<amount>:<currency>:<cycle>`; evidence how many live subscriptions, the first 20, their PSPs, and both terms), a possible misconfiguration, never a correction. Each settlement recounts the causes of the prices it touches; one with no live subscription left is resolved.

**Causes.** Work that waits on a cause someone must fix (`blocks.Cause`) is that cause's: one finding per cause (`life.block.writes`, `life.block.rebills`, `life.block.destructive`, `life.block.breaker`, `life.block.psp_credentials`), keyed by the cause, raised when work first waits on it (a trip's at the trip), its evidence the operations waiting by type, refreshed by `openrails.block_recheck`; held endings and renewals are records of it. `blocks.Release` closes it once the cause no longer holds, and the recheck once nothing waits on it.

**Merchant alerts.** Raisers never notify. An episode's alert is pending (`alert_pending_at`) when it opens needing a person, comes to need one, or grows graver than it alerted. Every minute `openrails.finding_alerts` takes the alerts pending for the two-minute digest window (`findings.DigestWindow`) and decides each in one transaction (`alertjob.SettleDue`, `findings.DecideAlert`): an open issue that needs a person alerts once per episode, naming how many records its cause affects and the first ten; findings of one record (proposals, holds) alert once per type and PSP while one of them stays open, and again only for one graver than the gravest the group alerted at (the sweep takes the gravest first, so records seen together alert once, at the gravest, naming it first); an acknowledged episode, a type that alerts nowhere and a flap (an episode opening within its type's hold of the end of one that alerted, for thresholds a day) are settled silently, the flap keeping its predecessor's acknowledgement; a snoozed one waits for the snooze's end. Threshold checks hold a raised finding to a lower clear line. An `openrails.operator_alert` job (`DeliveryArgs`) carries the finding, its episode and its type's channel: the alert email and webhooks, or the webhooks only. A destructive hold queues its alert in the hold's own transaction (`projectDestructiveHold`). `OperatorAlertWorker` snapshots destinations and queues one job per channel. `Service.Deliver` re-reads the finding and the destination and sends nothing for an episode that closed or was acknowledged, or a removed or disabled destination. A failed delivery retries for about two days (capped at an hour apart). A channel that cannot deliver (no email sender wired, a refused webhook URL), or a delivery whose retries ran out, raises `life.alerts.undeliverable`, one record per channel, and the delivery waits for the channel, tried hourly without spending attempts: an alert claimed while the channel was down is sent once it is wired or fixed. A delivery, or the destination's removal, clears the channel's record. Email goes through `Deps.Email` (`alerting.MailSender`), from the merchant profile's `from_email`. Webhook bodies come from `shapeWebhookBody`: generic `Alert` JSON, Slack `{text}`, Discord `{content}`.

Alert webhooks live in the merchant document (`AlertWebhooks`), not PostgreSQL; their writes mount only where Vault holds merchant configuration (`FeatureMerchantConfigManages`). The API returns `destination_host`, never the URL. The console's bell counts what `GetFindingSummary` answers: open issues that need a person, neither acknowledged nor snoozed; informational findings and proposals never count.

## Interfaces

- Go: `Client.ListFindings`, `GetFinding`, `ListFindingSubjects`, `GetFindingSummary`, `AcknowledgeFindings`, `SnoozeFindings`, `ResolveFinding`, `ListParkedSubscriptions`, `ListAlertWebhooks`, `CreateAlertWebhook`, `UpdateAlertWebhook`, `DeleteAlertWebhook`.
- HTTP, `merchant:config:read` to read and `merchant:config:manage` to change: `GET /v1/merchant/findings`, `GET /v1/merchant/findings/summary`, `GET /v1/merchant/findings/{id}`, `GET /v1/merchant/findings/{id}/subjects`, `POST /v1/merchant/findings/acknowledge`, `POST /v1/merchant/findings/snooze`, `POST /v1/merchant/findings/{id}/resolve`; `GET /v1/merchant/parked-subscriptions`; `GET|POST /v1/merchant/alert-webhooks`, `PATCH|DELETE /v1/merchant/alert-webhooks/{id}`.
- HTTP, proposals are pending actions, `merchant:pending-actions:read` to read and `merchant:pending-actions:manage` to decide: `GET /v1/merchant/pending-actions/proposals`, `POST /v1/merchant/pending-actions/proposals/approve` and `POST /v1/merchant/pending-actions/proposals/dismiss` (a person only); the console decides them on **Pending actions** through `POST /v1/merchant/pending-actions/approve|deny`.
- CLI: `openrails proposals` (`list`, `show`, `approve`, `dismiss`, `foreign` and `runs`).
- Configuration: the merchant's `alert_email` and alert webhooks.
- Jobs: `openrails.finding_alerts`, `openrails.operator_alert`.

## Guarantees

### 1. Exactly-once provider calls
A proposal's provider writes go through `provider_intents`: a refund is queued with a key derived from the payment and the proposal (`intents.RefundIdempotencyKey`), a schedule cancel through `ScheduleProviderCancel`. Alerts call no payment provider; an alert job is unique by its arguments.

Checks:
- `refundCharge` and `cancelSchedule` in `internal/proposals/execute.go` only queue intents.
- `DeliveryArgs.InsertOpts` deduplicates by args across states, completed included.
- OR-J06-S64: a finding alert whose first delivery fails is delivered by its job's retry, once.
- OR-J06-S125, OR-J06-S130: a delivery its channel cannot make, or whose retries ran out, raises `life.alerts.undeliverable` and waits; the channel's next delivery sends it and clears the finding.

### 2. Agreement with providers
A finding records a disagreement; a proposal applies only while what it was computed on still holds (`basis`: the subscription's row version, and evidence at most seven days old), else it is `superseded`. A provider read resolves the findings it no longer sees; a park closes when its subscription lands by any path.

Checks:
- OR-J15-S09 to OR-J15-S14: a parked subscription lands exactly once when its cause is fixed or an import lands it.

### 3. Exact money
Does not apply: findings, parks and alerts carry evidence, not balances; a proposal that records or refunds a charge does so through the systems that own the money ([refunds](refunds.md), [payment providers](payment-providers.md)).

### 4. Access control and tenant isolation
Every route here is a merchant-configuration route (`merchant:config:read` to read, `merchant:config:manage` to change); approving a finding's customer action also asks for its routes' permissions (`merchant:customer:manage`), and approving and dismissing proposals is `Person: true`. `proposals.Executor` and `reconcile.PGStore` act on the merchant on the context (`merchant.Require`). Alert webhook URLs are SSRF-guarded.

Checks:
- Every query in `reconciliation.sql` and `parking.sql` names `merchant_id`, but `ListActiveMerchantIDs` and `ConvergeObservedFrom`.
- OR-J15-S16: parked subscriptions are listed for merchant configuration readers only; OR-J01-S21: a configuration-only key is refused a refund finding and still resolves an acknowledgement.
- OR-J06-S05 refuses private and metadata alert webhook URLs.

### 5. Contracts match the code
Each route is one catalog entry (`ops.go` and `merchant.go` in `internal/http/routes`) that generates its `Client` method, OpenAPI and TypeScript types; the CLI's `proposals` commands run the same `proposals.Executor` (`internal/hosttools`). `billing.Finding`, `ProposalResults`, `ParkedSubscription` and `AlertWebhook` are in `api/go.txt`.

Checks:
- `go run ./scripts/contracts` finds `client_gen.go`, `api/openapi.json`, `api/go.txt` and the route tables current.
- `TestClientProbe` sends each catalog route's `Client` method and checks its method, path and query.

### 6. Data lifecycle
`internal/retention/tables.go` classes `operator_findings` as rows (resolved findings deleted 366 days after they were resolved and last seen, `operator_finding_records` with them) and `parked_provider_subscriptions` as rows (released parks deleted 90 days after `released_at`); each table comment states its class. Neither is partitioned. Alert webhooks are merchant configuration, not rows.

Checks:
- `CleanupExpiredDataWorker` deletes resolved findings and released parks past `retention.ResolvedFindings` and `retention.ReleasedParks` in bounded batches (`DeleteResolvedFindingsBefore`, `DeleteReleasedParksBefore`).

### 7. Work scales with activity
An alert is pending only when an episode opens, comes to need a person or grows graver; the sweep reads the pending ones by an index (`operator_findings_alert_pending_idx`), one alert per episode however many records it gathers. A fix wakes its parks in its own transaction (`parking.Wake`); nothing sweeps parks or findings. Record counts are kept by `internal/findings` in the writing transaction: a cleared record shifts its finding's count, and `Raise` recounts the finding it holds locked.

Checks:
- `findings.DecideAlert` sends only for an unalerted episode or a graver severity, and for a finding of one record only when its group (type and PSP) has not alerted at least as grave; it claims flaps, acknowledged and quiet episodes silently.
- OR-J06-S122 and OR-J06-S129: records of one subject alert once per type and PSP while one stays open, and again for a graver one.
- OR-J06-S11: one unmapped price with many subscriptions is one finding and one alert.

### 8. Abuse protection
No customer-facing entry point. Outbound alert webhooks are SSRF-guarded: `httpx.Policy` validates each URL on write, before each delivery, and at the dialer on every redirect hop.

Checks:
- `CreateWebhook` and `UpdateWebhook` answer `webhook_invalid` for a non-public host.
- `deliverOnce` re-validates the URL before posting.

### 9. Destructive-action safeguards
Approving proposals is a person's act, at most 100 ids a call; each cancellation is admitted through the destructive policy before it applies, disarmed destructive actions and readonly writes hold what they cover, and each call's changes are recorded under one approval run. A destructive hold's finding, alert job and host event commit with the hold, alert at critical, go to every channel, and cannot be resolved around the hold.

Checks:
- `holdFor` holds access-ending and provider-writing changes while destructive actions are disarmed, and money-moving and provider-writing ones while writes are readonly.
- `projectDestructiveHold` inserts the finding, the alert job and the host event in one transaction; `Service.Channels` selects email and webhooks for a hold regardless of severity.
- OR-J34-S04: a hold's finding cannot be resolved around the hold.

## Tests

- Findings: OR-J37-S09 (a cranker low-gas finding raised and resolved), OR-J06-S65 (silent webhooks), OR-J29-S37 and OR-J29-S73 (stuck and abandoned operations), OR-J34-S04 (a hold's finding).
- Proposals: OR-J38-S27.
- Duplicates: OR-J15-S22 (one record per pair, cleared when a read ends one), OR-J15-S23 (cancel and refund at NMI), OR-J15-S24 (held while read-only), OR-J15-S25 (dismiss), OR-J15-S26 (overlapping entitlement), OR-J15-S27 (shared email), OR-J34-S44 (a provider-owned subscription lands beside a held product).
- Parking: OR-J15-S08 to OR-J15-S17, OR-J15-S20, OR-J15-S21, OR-J38-S33 (mapping a parked signup's price from the console).
- Alerts: OR-J06-S87 (an undeclared account alerts once), OR-J06-S64 (failed email retried, sent once), OR-J06-S05 (webhook URL refusal), OR-J06-S70 (a held terminal outcome), OR-J06-S71 (repairs of one cause are one finding and one alert), OR-J06-S122 and OR-J06-S129 (one alert per group, again for a graver record), OR-J06-S123 (an alert states its severity), OR-J06-S125 and OR-J06-S130 (an undeliverable channel is a finding; its alerts wait for it).
- Charges after cancellation: OR-J06-S126 (a provider's is a refund proposal; the engine's own is `life.charge_after_cancel`, closed when its refund completes), OR-J06-S127.
- Incidents: OR-J06-S11 (one unmapped price, many subscriptions: one finding, one alert), OR-J06-S12 (an ended subscription raises nothing), OR-J06-S13 (a reopened finding alerts again), OR-J06-S14 (a flapping threshold does not re-email), OR-J06-S15 (the bell counts findings, not records, and no informational one), OR-J06-S16 (acknowledge and snooze an episode; a new episode needs its own).
- Gaps: no test delivers an alert webhook (generic, Slack or Discord body, `Idempotency-Key` reuse); `internal/proposals` has no tests of its own and `internal/modules/alerting` only `channels_test.go`.
