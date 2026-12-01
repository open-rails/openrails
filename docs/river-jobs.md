# OpenRails River jobs

OpenRails registers 29 core River job kinds. Seven have recurring schedules.
A kind identifies the worker that handles a job, and
a queue controls which workers can take it. A shared River fleet can also
contain AuthKit or host application jobs. [Worker registrations](../internal/app/river_register.go) ·
[Kind and timeout map](../internal/river/timeouts.go) · [Shared fleets](embedded.md)

The [operations inventory](operations-inventory.md) lists the provider calls and local changes behind these jobs.

## Recurring jobs

River attempts startup catch-up for all seven declarations. Shared database
leases coordinate them. [Periodic declarations](../internal/river/periodic.go) ·
[Startup and leases](../internal/app/river_periodic.go)

| Kind | Queue | When it runs | What it does |
| --- | --- | --- | --- |
| `openrails.billing_pass` | `billing` | At the top of each UTC hour | Runs the [hourly billing scans](#hourly-billing-scans) and records any critical work still overdue. [Worker](../internal/river/jobs_billing_pass.go) |
| `openrails.cleanup_expired_data` | `billing` | Every hour, with continuation jobs for large passes | Deletes expired operational data. [Worker](../internal/river/jobs_cleanup.go) |
| `openrails.finding_alerts` | `billing` | Every minute | Decides the findings whose alert is due: an open issue episode alerts once, after its two-minute digest window, naming how many records its cause affects and the first of them; acknowledged, snoozed, quiet and flapping episodes are settled without one. [Worker](../internal/river/jobs_finding_alerts.go) |
| `openrails.merchant_health` | `billing` | Every hour | Evaluates payment and recovery health, held renewals, the unverified backlog, stuck or abandoned provider operations, and timed access lapses, for merchants with activity. [Worker](../internal/river/jobs_merchant_health.go) |
| `openrails.psp_transactions` | `billing` | Every 24 hours, then one job per armed NMI PSP | Reads the PSP's transactions changed since its `transactions` mark (less an hour, as NMI indexes late), a thousand a page by date window, and places and records them as the history read does; the mark moves only once all is recorded. A PSP never read starts its mark at its first read; a bootstrap's history read sets it where it began. Paced reads; nothing is written to the provider. [Worker](../internal/river/jobs_psp_transactions.go) · [Read](../internal/reconcile/psp_transactions.go) |
| `openrails.stripe_webhook_reconcile` | `billing` | Every 24 hours. Per-PSP jobs also run on configuration changes, at boot when configuration differs, and at endpoint retirement. | Queues checks for active Stripe PSPs and registers, updates, or retires their managed webhook endpoints. [Worker](../internal/river/jobs_stripe_webhooks.go) · [Configuration trigger](../internal/app/stripe_webhook_follow.go) |

## Jobs queued as work arrives

| Kind | Queue | What queues it | What it does |
| --- | --- | --- | --- |
| `openrails.access_report` | `provider_refresh` | A person starts a merchant's access report (`POST /v1/merchant/access-report`) | Reads every subscription holding access from its provider, 50 a page, records its verdicts and proposals, and queues its continuation after 30 minutes. [Access report](standalone.md#access-report) · [Worker](../internal/river/jobs_access_report.go) |
| `openrails.balance_look` | `billing` | A balance change crosses a watched threshold, or the previous look schedules the next check | Checks one customer balance for expiring credits and low or depleted balance notices. [Worker](../internal/river/jobs_balance_watch.go) · [Scheduling](../internal/modules/money/balance_watch.go) |
| `openrails.ccbill_history` | `billing` | An import's recovery read, for a CCBill PSP whose imported subscriptions still wait for a price or start | Reads the PSP's DataLink history back from now, a day per request (a live account's an hour apart, after its refresh), to a day before the earliest known start still waiting, or, while a start is unknown, until DataLink answers no row for 400 days, and fills in what CCBill's rows state; it resumes from the PSP's `history` watermark. [Worker](../internal/river/jobs_ccbill_history.go) · [Recovery](../internal/reconcile/ccbill_recovery.go) |
| `openrails.charge_attributions` | `billing` | A billing import declares charges that need provider evidence | Reads or waits for provider charge facts, then records each charge against its declared subscription. [Worker](../internal/river/jobs_charge_attributions.go) · [Import trigger](../internal/billingimport/billingimport.go) |
| `openrails.psp_history` | `billing` | A PSP's `psp_reads` rows are all read | Reads the PSP's transaction history back once, a month of last changes per request, from the read's start until the provider's history ends, and places each transaction not yet recorded by the rail's attachment rule; a run reads up to a year, then continues. Bulk reads, yielding to live ones. NMI is read now. [Worker](../internal/river/jobs_psp_history.go) · [History](../internal/reconcile/psp_history.go) · [NMI](../internal/reconcile/psp_history_nmi.go) |
| `openrails.psp_reads` | `billing` | A billing import commits its NMI subscriptions' reads (`psp_reads`) in the same transaction, one job per PSP while queued | Reads the PSP's due subscriptions in its rail's batches, oldest first, and records what the provider holds: an unknown price, start or end, each charge, decline and refund, the card's current details; a live one is decided from its read. It sleeps until the next row is due; a failed read is due again after an hour doubling to a day. NMI is read now; other rails' rows wait. [Worker](../internal/river/jobs_psp_reads.go) · [Queue](../internal/reconcile/psp_reads.go) · [NMI reader](../internal/reconcile/psp_reads_nmi.go) |
| `openrails.psp_catch_up` | `billing` | A billing or PSP import names the PSP; a read of a stale PSP succeeds; the due pass, an hour after a stale PSP's last failed read | Arms the PSP: one that cannot be read is recorded stale; a stale one has the renewals the due pass skipped and its unverified rows read, then is current with what the gap hid. [Worker](../internal/river/jobs_psp_catch_up.go) · [Catch-up](../internal/reconcile/catch_up.go) |
| `openrails.contact_erasures` | `billing` | A SCIM erasure that waits on the merchant's erasure budget or hold commits a job in the same transaction; clearing the erasure hold brings it forward | Runs the merchant's waiting contact erasures, oldest first, within its erasure budget while the hold is clear, and looks again every 10 minutes while any wait. [Worker](../internal/river/jobs_contact_erasures.go) · [Drain](../internal/scim/erasure.go) |
| `openrails.customer_converge` | `billing` | A customer-affecting mutation commits a job in the same transaction | Reconciles grant effects, references, duplicate charges, findings, and access-ended notices for one customer. [Worker](../internal/river/jobs_customer_converge.go) · [Enqueue](../internal/convergejob/convergejob.go) |
| `openrails.customer_message` | `billing` | Queued in the transaction that records its billing fact (`billingfact.Record`) | Sends one customer message, or records why not; a failed send is retried with backoff, ten attempts in all. [Worker](../internal/river/jobs_customer_messages.go) · [Send](../internal/modules/messages/send.go) |
| `openrails.dispute_monitor` | `billing` | A chargeback, a fraud report, or a sale on a PSP with an open threshold finding commits a job in the same transaction, one per PSP while queued | Evaluates the PSP's dispute monitoring programs, this month and any ended month with an open finding, and raises, escalates or resolves `life.disputes.threshold`, alerting; alerts on `life.disputes.customer_review`. [Worker](../internal/river/jobs_dispute_monitor.go) · [Enqueue](../internal/disputejob/disputejob.go) |
| `openrails.dispute_response` | `billing` | A chargeback or a pending fraud report commits a job in the same transaction, one per case; a change of what a waiting response waits for queues it again (`openrails_dispute_responses`, `disputes.Service.Run`) | Refunds a fraud-reported charge and ends what it paid for, blocks the charged card, and cancels the customer's other provider-billed subscriptions on it at period end, each step an autonomous destructive command; a held step raises `life.disputes.response_waiting` and ends. [Worker](../internal/river/jobs_dispute_monitor.go) · [Enqueue](../internal/disputejob/disputejob.go) |
| `openrails.merchant_secret_cleanup` | `billing` | A merchant purge commits with Vault cleanup pending | Deletes the purged merchant's Vault configuration and records the result on the purge run. [Worker](../internal/river/jobs_merchant_secret_cleanup.go) · [Cleanup](../internal/merchants/secret_cleanup.go) |
| `openrails.merchant_usage_purge` | `billing` | A merchant purge commits with an event store attached | Deletes the purged merchant's usage from the event store, retried until the store takes it; what posted stays. [Worker](../internal/river/jobs_merchant_usage_purge.go) · [Purge](../internal/merchants/purge.go) |
| `openrails.nmi_card_update` | `billing` | An NMI Account Updater summary names a stored card, one job per vault | Reads the vault and gives each card OpenRails stores on it the details NMI now holds; a reissue wakes the renewals waiting on the card. [Worker](../internal/river/jobs_nmi_card_update.go) · [Webhook](../internal/modules/webhooks/nmi_acu.go) |
| `openrails.operator_alert` | `billing` | A destructive-action hold, a PSP's stale episode or the finding alert sweep queues the initial job, which queues one delivery job per applicable channel | Delivers email or webhook alerts to operators, with independent retries per channel. [Worker](../internal/river/jobs_operator_alert.go) · [Delivery](../internal/modules/alerting/delivery.go) |
| `openrails.paced_provider_refresh` | `provider_refresh` | A merchant's refresh, for each live CCBill PSP | Reads that PSP one DataLink request an hour, a day of transactions each, then its roster; it snoozes between requests. [Provider refresh](standalone.md#provider-refresh) · [Worker](../internal/river/jobs_provider_refresh.go) |
| `openrails.price_migration` | `billing` | A price migration whose subscribers outnumber its first page commits the next page's job with each page | Reaches the next page of the migration's subscribers in one transaction: schedules or blocks each move, queues its provider push, and, after the last page or a cancel, records what it skipped and ends the migration's preparation. [Worker](../internal/river/jobs_price_migration.go) · [Pages](../internal/modules/subscriptions/price_migration.go) |
| `openrails.provider_object_observe` | `billing` | Stripe product or price webhooks | Reads the current catalog object from Stripe and records its observed state or retirement. [Worker](../internal/river/jobs_provider_object_observe.go) · [Webhook trigger](../internal/modules/webhooks/stripe_catalog.go) |
| `openrails.provider_operation` | `billing` | An accepted provider intent commits and schedules a wake for its next attempt, or the hourly scan restores an overdue wake | Executes or verifies one authorized provider operation until it reaches a terminal state. [Worker](../internal/river/jobs_provider_intents.go) · [Wake](../internal/intents/wake/wake.go) |
| `openrails.provider_refresh_requested` | `provider_refresh` | An operator runs `openrails provider-refresh --merchant <merchant>` | Pulls provider events and history for one merchant and resumes from its watermarks. [Operator command](standalone.md#provider-refresh) · [Upgrade](standalone.md#upgrades-and-migrations) · [Worker](../internal/river/jobs_provider_refresh.go) |
| `openrails.psp_import` | `psp_import` | An operator starts an import, changes matching links, or applies an approved import | Pulls PSP data into staging, re-evaluates proposed matches, or applies approved observations locally. [Worker](../internal/river/jobs_psp_import.go) · [Import steps](../internal/pspimport/importer.go) · [Relink](../internal/pspimport/link.go) |
| `openrails.stored_card_refresh` | `billing` | The hourly scan finds a card due for an updater check, or a charge declines because the card expired or was reissued | Asks the vault's account updater for one card's latest details and applies replacement or closure effects. [Worker](../internal/river/jobs_stored_card_refresh.go) · [Decline trigger](../internal/modules/subscriptions/lifecycle_service.go) |
| `openrails.subscription_converge` | `billing` | Stripe or NMI subscription-state webhooks, or release of a parked subscription | Coalesces wakes, fetches current provider state, and updates the local subscription and its effects. [Worker](../internal/river/jobs_subscription_converge.go) · [Coalescing](../internal/wakejobs/wakejobs.go) · [Park release](../internal/modules/parking/parking.go) |
| `openrails.usage_erasure` | `billing` | A customer's directory user is deleted (SCIM), in that transaction | Under the customer's lock, clears the invoker and metadata of the customer's usage events in the event store (usage history names no invoker); quantities and what posted stay, and a retry after a partial run converges. [Worker](../internal/river/jobs_usage_erasure.go) · [Erasure](../internal/eventstore/erase.go) |
| `openrails.usage_invoices` | `billing` | Usage crosses a billing threshold or an hourly usage scan needs another page | Bills due usage accounts into invoices and queues their due collections as provider operations. [Worker](../internal/river/jobs_usage_invoices.go) · [Threshold trigger](../internal/modules/money/account_usage_billing.go) |

## Hourly billing scans

Each `openrails.billing_pass` job runs these scans in order within its own River row. Usage billing also has a registered kind for threshold wakes and page continuations. The other scan names label work inside the pass. A pass that starts while another runs, on any fleet, exits: the running pass holds a lease in `periodic_leases`, renewed while it runs and lapsing within two minutes of its holder dying.
[Scan registration](../internal/app/river_register.go) ·
[Pass execution](../internal/river/jobs_billing_pass.go)

| Scan | What it looks for |
| --- | --- |
| `openrails.usage_posting` | The daily posting: once the accounting-zone day of a customer's oldest pending usage or running charge ends, posts all its usage, each pricing period priced from its settled total in PostgreSQL (`usage_totals`) less what posted before, never from the event store, and its running charges through that zone's last midnight, on one usage receipt; a period whose volume price fell is credited in the same posting. The read is indexed on when each customer is due (`usage_pending.due_at`). [Source](../internal/river/jobs_usage_posting.go) |
| `openrails.dunning` | Due subscription renewals and collection retries; then provider-billed renewals unpaid past their rail's deadline (24 hours for an NMI schedule, 48 for Stripe and CCBill), each moved to `unverified` with access kept, which the `Verifier` reads at once. [Source](../internal/river/jobs_dunning.go) |
| `openrails.subscription_verification_retry` | Flagged `unverified` subscriptions not read for an hour: a missed notification, a failed read, or a decision still held or inconclusive. [Source](../internal/reconcile/verify.go) |
| `openrails.balance_watch` | Due balance checks and failed or missed balance looks. [Source](../internal/river/jobs_balance_watch.go) |
| `openrails.delinquency` | Usage arrears due for evaluation after a payment or grace deadline. [Source](../internal/river/jobs_delinquency.go) |
| `openrails.invoice_expiry` | Expired invoices and attempts, including abandoned card saves. [Source](../internal/river/jobs_invoice_expiry.go) |
| `openrails.revenue_recognition` | Revenue schedules due: a month boundary reached in the merchant's accounting timezone, a schedule's end or an early end. The read is indexed on the due instant. [Source](../internal/river/jobs_revenue_recognition.go) |
| `openrails.usage_invoices` | Due usage bills and collections. [Source](../internal/river/jobs_usage_invoices.go) |
| `openrails.stored_card_refresh_due` | Stored cards due for account updater checks before renewal. [Source](../internal/river/jobs_stored_card_refresh.go) |
| `openrails.operation_wakes` | Live provider operations more than an hour overdue that need another wake. [Source](../internal/river/jobs_operation_wakes.go) |
| `openrails.stripe_fees` | Stripe charges, refunds and disputes whose processor fees the general ledger has yet to read (`stripe_fee_reads`, indexed on `due_at`): each object's balance transactions are read and each fee posts once. A failed read waits and is read again; after eight failures it waits for its `books.fee.unread` finding to be fixed. [Source](../internal/modules/money/fees/stripe.go) |
| `openrails.stripe_payouts` | Stripe payouts the general ledger has yet to read to their end (`stripe_payout_reads`, indexed on `due_at`, queued by each `payout.*` notice): each payout is booked from cash clearing through cash in transit to its bank account, with its reserve lines; one not yet paid is read again at its arrival date and each hour after. A failed read waits and is read again; after eight failures it waits for its `books.payout.unread` finding to be fixed. [Source](../internal/modules/money/payouts/stripe.go) |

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
