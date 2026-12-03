# OpenRails River jobs

OpenRails registers 32 core River job kinds. Eight have recurring schedules.
A kind identifies the worker that handles a job, and
a queue controls which workers can take it. A shared River fleet can also
contain AuthKit or host application jobs. [Worker registrations](../internal/app/river_register.go) ·
[Kind and timeout map](../internal/river/timeouts.go) · [Shared fleets](embedded.md)

The [operations inventory](operations-inventory.md) lists the provider calls and local changes behind these jobs.

## Recurring jobs

River attempts startup catch-up for all eight declarations. Shared database
leases coordinate them. [Periodic declarations](../internal/river/periodic.go) ·
[Startup and leases](../internal/app/river_periodic.go)

| Kind | Queue | When it runs | What it does |
| --- | --- | --- | --- |
| `openrails.billing_pass` | `billing` | At the top of each UTC hour | Runs the [hourly billing scans](#hourly-billing-scans) and records any critical work still overdue. [Worker](../internal/river/jobs_billing_pass.go) |
| `openrails.block_recheck` | `billing` | Every five minutes | Ends each open breaker trip a day past (as the next destructive action would), reads each cause provider operations and PSP reads wait on (`blocked_by`, one probe per cause) where its truth lives and releases those that cleared by themselves (a PSP back up or its credentials usable, a control changed outside OpenRails), refreshes the finding of each one still in force, and closes the finding of each cause nothing waits on any longer. Its cost is the causes, not the work they hold. [Worker](../internal/river/jobs_blocks.go) · [Recheck](../internal/blocks/recheck.go) |
| `openrails.orphans_place` | `billing` | A cause of orphans released (`blocks.Release`: a price mapped, a customer linked, a charge recorded, a subscription landed), and the end of a kept event's race | Places the cause's orphans again: a subscription converges, a kept event is applied as its webhook would be, a kept NMI charge is placed as the history would, an unmapped price's own record clears; each placed record clears and the finding closes with its last. At a race's end with its object still unknown, it asks a person; so does a fact it fails to place until its attempts run out, which waits for the provider to report it again. One per cause waits. [Worker](../internal/river/jobs_blocks.go) · [Orphans](../internal/blocks/orphans.go) |
| `openrails.cleanup_expired_data` | `billing` | Every hour, with continuation jobs for large passes | Deletes expired operational data. [Worker](../internal/river/jobs_cleanup.go) |
| `openrails.finding_alerts` | `billing` | Every minute | Decides the findings whose alert is due: an open issue episode alerts once, after its two-minute digest window, naming how many records its cause affects and the first of them; acknowledged, snoozed, quiet and flapping episodes are settled without one. [Worker](../internal/river/jobs_finding_alerts.go) |
| `openrails.merchant_health` | `billing` | Every hour | Evaluates payment and recovery health, held renewals, the unverified backlog, stuck or abandoned provider operations, and timed access lapses, for merchants with activity. [Worker](../internal/river/jobs_merchant_health.go) |
| `openrails.psp_transactions` | `billing` | Every 24 hours, then one job per armed NMI PSP; a person's Read now of a window (`from`, `to`) | Reads the PSP's transactions changed since its `transactions` mark (less an hour, as NMI indexes late), a thousand a page by date window, and places and records them as the history read does; the mark moves only once all is recorded, keeping how many transactions it read. A window a person asks for is read the same way and moves no mark. A PSP never read starts its mark at its first read; a bootstrap's history read sets it where it began. Paced reads; nothing is written to the provider. [Worker](../internal/river/jobs_psp_transactions.go) · [Read](../internal/reconcile/psp_transactions.go) |
| `openrails.stripe_webhook_reconcile` | `billing` | Every 24 hours. Per-PSP jobs also run on configuration changes, at boot when configuration differs, and at endpoint retirement. | Queues checks for active Stripe PSPs and registers, updates, or retires their managed webhook endpoints. [Worker](../internal/river/jobs_stripe_webhooks.go) · [Configuration trigger](../internal/app/stripe_webhook_follow.go) |

## Jobs queued as work arrives

| Kind | Queue | What queues it | What it does |
| --- | --- | --- | --- |
| `openrails.balance_deadline` | `billing` | A credit lot reaches its expiry or a running charge is projected to cross a threshold | Settles due lots and evaluates the resulting live balance for any due notification. [Worker](../internal/river/jobs_balance_deadline.go) · [Scheduling](../internal/modules/money/balance_alerts.go) |
| `openrails.ccbill_history` | `billing` | A book that lands CCBill subscriptions, for their PSP, one job per PSP while queued | Reads the PSP's DataLink history back from now, a day per request (a live account's an hour apart, after its refresh), to a day before the earliest known start still waiting, or, while a start is unknown, until DataLink answers no row for 400 days, and fills in what CCBill's rows state; it resumes from the PSP's `history` watermark. [Worker](../internal/river/jobs_ccbill_history.go) · [Recovery](../internal/reconcile/ccbill_recovery.go) |
| `openrails.psp_history` | `billing` | A PSP's `psp_reads` rows are all read | Reads the PSP's transaction history back once, a month of last changes per request, from the read's start until the provider's history ends, and places each transaction not yet recorded by the rail's attachment rule; a run reads up to a year, then continues. Bulk reads, yielding to live ones. NMI is read now. [Worker](../internal/river/jobs_psp_history.go) · [History](../internal/reconcile/psp_history.go) · [NMI](../internal/reconcile/psp_history_nmi.go) |
| `openrails.psp_reads` | `billing` | A book commits each NMI subscription read it needs, a subscription becoming unverified queues its verification, and a person can request Read now. One job per PSP. | Reads the PSP's due subscriptions in its rail's batches, those not ended before ended ones, then oldest first, and records what the provider holds: an unknown price, start or end, each charge, decline and refund, the card's current details; a live one is decided from its read. A row only a verification waits for is read by the decision read: NMI's recurring report and one transaction search for 50 schedules. It sleeps until the next row is due; a failed read is due again after an hour doubling to a day, an inconclusive verification after an hour. Stripe and CCBill probe each flagged subscription by ID. A PSP without credentials leaves its rows waiting on `psp.credentials:<psp>` and the job ends; their release wakes it. It never reads beside another of its runs or its PSP's catch-up: a run that begins while one reads waits for it. [Worker](../internal/river/jobs_psp_reads.go) · [Queue](../internal/reconcile/psp_reads.go) · [NMI reader](../internal/reconcile/psp_reads_nmi.go) |
| `openrails.psp_catch_up` | `billing` | A billing or PSP import names the PSP; a read of a stale PSP succeeds; the due pass, an hour after a stale PSP's last failed read | Arms the PSP: one that cannot be read is recorded stale; a stale one has the renewals the due pass skipped and its unverified rows read, 50 to NMI's recurring report and one transaction search, then is current with what the gap hid. A row whose read fails is deferred with its error and the rest read on; a provider that answers no batch ends the run, the PSP still stale. It waits while the PSP's `openrails.psp_reads` job reads. [Worker](../internal/river/jobs_psp_catch_up.go) · [Catch-up](../internal/reconcile/catch_up.go) |
| `openrails.contact_erasures` | `billing` | A SCIM erasure that waits on the merchant's erasure budget or hold commits a job in the same transaction; clearing the erasure hold brings it forward | Runs the merchant's waiting contact erasures, oldest first, within its erasure budget while the hold is clear, and looks again every 10 minutes while any wait. [Worker](../internal/river/jobs_contact_erasures.go) · [Drain](../internal/scim/erasure.go) |
| `openrails.customer_converge` | `billing` | A customer-affecting mutation commits a job in the same transaction | Reconciles grant effects, references, duplicate charges, findings, and access-ended notices for one customer. [Worker](../internal/river/jobs_customer_converge.go) · [Enqueue](../internal/convergejob/convergejob.go) |
| `openrails.customer_message` | `billing` | Queued in the transaction that records its billing fact (`billingfact.Record`) | Sends one customer message, or records why not; a failed send is retried with backoff, ten attempts in all. [Worker](../internal/river/jobs_customer_messages.go) · [Send](../internal/modules/messages/send.go) |
| `openrails.customer_notice` | `billing` | Queued in the transaction that records a fact changing an account-inbox notice, when the merchant has a channel (`billingfact.Record`) | Publishes or withdraws the notice through the merchant's channel, sequenced by the fact's `recorded_at`; retried with River's backoff, an inbox's refusal of the change cancels it. A publication is held while the merchant's writes are readonly (snoozed up to an hour) and woken when they are raised; a withdrawal is never held. [Worker](../internal/river/jobs_customer_notices.go) · [Deliver](../internal/notificationinbox/deliver.go) |
| `openrails.dispute_monitor` | `billing` | A chargeback, a fraud warning, or a sale on a PSP with an open threshold finding commits a job in the same transaction, one per PSP while queued | Evaluates the PSP's dispute monitoring programs from its payments and cases, this month and any ended month with an open finding, and raises, escalates or resolves `life.disputes.threshold`, alerting; alerts on `life.disputes.customer_review`. [Worker](../internal/river/jobs_dispute_monitor.go) · [Enqueue](../internal/disputejob/disputejob.go) |
| `openrails.dispute_response` | `billing` | A chargeback or pending fraud warning commits one payment protection job per case in the same transaction. When the condition holding a step changes, `openrails_dispute_responses` wakes it (`disputes.Service.Run`). | Applies a card block and same-card provider cancellation for a chargeback, or the merchant's Stripe fraud-warning policy. A step held by the shared destructive-action safeguards raises `life.disputes.response_waiting` and ends the job. [Policy](architecture/refunds.md#dispute-cases-and-payment-protection) · [Worker](../internal/river/jobs_dispute_monitor.go) · [Enqueue](../internal/disputejob/disputejob.go) |
| `openrails.merchant_due` | `billing` | Lifting one of a merchant's controls (raised writes, released rebills, armed destructive actions) commits one in the same transaction, one per merchant while queued, and one more behind a run already going | Runs that merchant's due work now, as the hourly pass would: renewals, retries and endings the control held do not wait for the hour. It and the pass each hold the merchant's due lease while they run its due work; the pass skips a merchant a run holds, and a run waits a minute for the pass. [Worker](../internal/river/jobs_blocks.go) · [Release](../internal/blocks/release.go) |
| `openrails.merchant_secret_cleanup` | `billing` | A merchant purge commits with Vault cleanup pending | Deletes the purged merchant's Vault configuration and records the result on the purge run. [Worker](../internal/river/jobs_merchant_secret_cleanup.go) · [Cleanup](../internal/merchants/secret_cleanup.go) |
| `openrails.merchant_usage_purge` | `billing` | A merchant purge commits with an event store attached | Deletes the purged merchant's usage from the event store, retried until the store takes it; what posted stays. [Worker](../internal/river/jobs_merchant_usage_purge.go) · [Purge](../internal/merchants/purge.go) |
| `openrails.nmi_card_update` | `billing` | An NMI Account Updater summary names a stored card, one job per vault | Reads the vault and gives each card OpenRails stores on it the details NMI now holds; a reissue wakes the renewals waiting on the card. [Worker](../internal/river/jobs_nmi_card_update.go) · [Webhook](../internal/modules/webhooks/nmi_acu.go) |
| `openrails.operator_alert` | `billing` | A destructive-action hold, a PSP's stale episode or the finding alert sweep queues the initial job, which queues one delivery job per applicable channel | Delivers email or webhook alerts to operators, with independent retries per channel. [Worker](../internal/river/jobs_operator_alert.go) · [Delivery](../internal/modules/alerting/delivery.go) |
| `openrails.paced_provider_refresh` | `provider_refresh` | A merchant's refresh, for each live CCBill PSP | Reads that PSP one DataLink request an hour, a day of transactions each, then its roster; it snoozes between requests. [Provider refresh](standalone.md#provider-refresh) · [Worker](../internal/river/jobs_provider_refresh.go) |
| `openrails.price_migration_notices` | `billing` | A price migration's creation commits it with the migration | Tells the migration's subscribers, but CCBill's and Solana's, of their move, a page of 100 per transaction and up to 50 pages a job, then queues the next job from where it stopped; each notice is sent once, so a retry sends only what is missing. [Worker](../internal/river/jobs_price_migration_notices.go) · [Notices](../internal/modules/subscriptions/price_migration.go) |
| `openrails.provider_object_observe` | `billing` | Stripe product or price webhooks | Reads the price (or each bound price of the product) from Stripe, flags its binding when retired and keeps the unmapped price's own finding record true to it. [Worker](../internal/river/jobs_provider_object_observe.go) · [Webhook trigger](../internal/modules/webhooks/stripe_catalog.go) |
| `openrails.provider_operation` | `billing` | An accepted provider intent commits and schedules a wake for its next attempt, the release of the cause it waited on wakes it, or the hourly scan restores an overdue wake | Executes or verifies one authorized provider operation until it reaches a terminal state; one a cause blocks ends its wake until the cause's release. [Worker](../internal/river/jobs_provider_intents.go) · [Wake](../internal/intents/wake/wake.go) |
| `openrails.provider_refresh_requested` | `provider_refresh` | An operator runs `openrails provider-refresh --merchant <merchant>` | Pulls provider events and history for one merchant and resumes from its watermarks. [Operator command](standalone.md#provider-refresh) · [Upgrade](standalone.md#upgrades-and-migrations) · [Worker](../internal/river/jobs_provider_refresh.go) |
| `openrails.import` | `psp_import` | A person starts a PSP's roster import, links its records again, or applies it | Pulls the PSP's roster and history into staging read-only, links the staged records to customers, or lands the linked ones through the merchant's book. [Worker](../internal/river/jobs_import.go) · [Import steps](../internal/pspimport/importer.go) · [Relink](../internal/pspimport/link.go) |
| `openrails.stored_card_refresh` | `billing` | The hourly scan finds a card due for an updater check, or a charge declines because the card expired or was reissued | Asks the vault's account updater for one card's latest details and applies replacement or closure effects. [Worker](../internal/river/jobs_stored_card_refresh.go) · [Decline trigger](../internal/modules/subscriptions/lifecycle_service.go) |
| `openrails.subscription_converge` | `billing` | Stripe or NMI subscription-state webhooks, or the placement of an orphaned subscription | Coalesces wakes, fetches current provider state, and updates the local subscription and its effects, or keeps one it cannot land as an orphan of its cause. [Worker](../internal/river/jobs_subscription_converge.go) · [Coalescing](../internal/wakejobs/wakejobs.go) · [Orphans](../internal/modules/webhooks/converge_orphans.go) |
| `openrails.tier_refresh` | `billing` | Publishing changed trust rules, or a payment written by a replica whose rules are not the active ones, commits a job in the same transaction, one per merchant while queued | Recomputes under the active rules the merchant's earned tiers computed under earlier ones, then its due tiers, a page per transaction; a replica serving other rules fails it and River retries it. [Worker](../internal/river/jobs_tier_refresh.go) · [Refresh](../internal/modules/merchantconfig/earned_tiers.go) |
| `openrails.usage_erasure` | `billing` | A customer's directory user is deleted (SCIM), in that transaction | Under the customer's lock, clears the invoker and metadata of the customer's usage events in the event store (usage history names no invoker); quantities and what posted stay, and a retry after a partial run converges. [Worker](../internal/river/jobs_usage_erasure.go) · [Erasure](../internal/eventstore/erase.go) |
| `openrails.usage_invoices` | `billing` | Usage crosses a billing threshold or an hourly usage scan needs another page | Bills due usage accounts into invoices and queues their due collections as provider operations. [Worker](../internal/river/jobs_usage_invoices.go) · [Threshold trigger](../internal/modules/money/account_usage_billing.go) |

## Hourly billing scans

Each `openrails.billing_pass` job runs these scans in order within its own River row. Usage billing also has a registered kind for threshold wakes and page continuations. The other scan names label work inside the pass. A pass that starts while another runs, on any fleet, exits: the running pass holds a lease in `run_leases`, renewed while it runs and lapsing within two minutes of its holder dying.
[Scan registration](../internal/app/river_register.go) ·
[Pass execution](../internal/river/jobs_billing_pass.go)

| Scan | What it looks for |
| --- | --- |
| `openrails.usage_posting` | The daily posting: once the accounting-zone day of a customer's oldest pending usage or running charge ends, posts all its usage, each pricing period priced from its settled total in PostgreSQL (`usage_totals`) less what posted before, never from the event store, and its running charges through that zone's last midnight, on one usage receipt; a period whose volume price fell is credited in the same posting. The read is indexed on when each customer is due (`money_accounts.usage_post_due_at`). [Source](../internal/river/jobs_usage_posting.go) |
| `openrails.dunning` | Due subscription renewals and collection retries; then provider-billed subscriptions whose paid period ended before their rail's deadline (24 hours for an NMI schedule, 48 for Stripe and CCBill), each moved to `unverified` with access kept, which its PSP's `openrails.psp_reads` job reads at once. [Source](../internal/river/jobs_dunning.go) |
| `openrails.psp_read_retry` | Wakes the `openrails.psp_reads` job of each PSP holding a verification due now, so one whose notification was missed is read within the hour even while its job sleeps. [Source](../internal/reconcile/verify.go) |
| `openrails.credit_expiry` | Settles the remaining units of expired credit lots. [Source](../internal/river/jobs_credit_expiry.go) |
| `openrails.earned_tier_refresh` | Merchants with an earned tier due (an age threshold, or a payment a replica could not evaluate) or computed under replaced trust rules, refreshed as `openrails.tier_refresh` does. [Source](../internal/modules/merchantconfig/earned_tiers.go) |
| `openrails.delinquency` | Tells each delinquency onset time began within the last week (a usage invoice falling due, a grace window ending), once; the state itself is computed from the invoices. [Source](../internal/river/jobs_delinquency.go) |
| `openrails.checkout_session_expiry` | Expired checkout sessions and attempts, including abandoned card saves. [Source](../internal/river/jobs_checkout_expiry.go) |
| `openrails.price_migration_pushes` | Each live price migration's Stripe and NMI subscribers in their last period before their move, with no push yet: each gets its `price_migration_push` operation. The read is indexed on the subscriptions' prices and period ends. [Source](../internal/modules/subscriptions/price_migration_push.go) |
| `openrails.usage_invoices` | Due usage bills and collections. [Source](../internal/river/jobs_usage_invoices.go) |
| `openrails.stored_card_refresh_due` | Stored cards due for account updater checks before renewal. [Source](../internal/river/jobs_stored_card_refresh.go) |
| `openrails.operation_wakes` | Live provider operations more than an hour overdue that need another wake. [Source](../internal/river/jobs_operation_wakes.go) |

## Inspect a running deployment

Use the deployment's configuration to see per-kind counts of overrunning,
retryable, and discarded jobs, the newest error, and the last completion for
periodic kinds. The JSON form includes full error text.
[CLI](../server/cmd/openrails/operator_cli.go) · [Health query](../internal/river/health.go)

```sh
openrails --config /path/to/config.yaml workers
openrails --config /path/to/config.yaml workers --json
```

For individual rows, query `river_job` in River's schema: the billing schema plus `_river` (`Config.Database.RiverSchema` in Go sets another), so the default table is `billing_river.river_job`.
Replace `billing_river` with your configured schema if it differs. The query
shows recent retained rows across all components in the selected schema.
[Schema configuration](../billing/config.go) · [River table usage](../internal/river/health.go)

```sql
SELECT id, kind, queue, state, scheduled_at, attempt
FROM billing_river.river_job
ORDER BY id DESC
LIMIT 100;
```

For a provider refresh, use the `river_schema` and `job_id` from the command's
response. This example checks job 12345 and shows its recorded errors.

```sql
SELECT id, state, attempt, max_attempts, errors
FROM billing_river.river_job
WHERE id = 12345;
```
