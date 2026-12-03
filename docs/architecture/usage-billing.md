# Usage billing

Usage billing decides what usage costs and bills it in arrears. Usage reporting, the gate, metered prices and usage history need the event store; meters, limits and exact consumptions do not ([entitlements and limits](entitlements.md)). Usage lives in the event store (ClickHouse); what intake settled is in PostgreSQL's running totals, whose provisional price is pending in the customer's balance at once, and OpenRails posts the exact price of each period's total to the customer's [balance](revenue.md) once a day, on one receipt with what running charges accrued that day; usage invoices bill what is owed, and running charges bill a rate per hour. How much a customer may use, and the gate that enforces it, are [entitlements and limits](entitlements.md).

## Concepts

- **Meter** measures one event type. It can count events or aggregate a value property and group results by named dimensions (`catalog_meters`). A meter needs no price: an event type no metered price prices costs nothing, and limits still count it.
- **Metered Price** holds one meter's commercial terms. It uses per-unit rates, optionally with a dimension matrix, graduated or volume tiers, packages or dynamic event amounts. A price can include a filter and `included` usage, free before the price applies. Its currency may be omitted to use the cash currency of each event. One version is active per meter.
- **Usage event**: one usage item in the event store's `usage_events`: what was reported, its identity and its priced meter cells (card print and pricing period). Intake inserts into `usage_intake`, which stores nothing; its views write the event and the rollups: limit windows (from the windows that count the item) and history.
- **Usage history** (`usage_history`, kept for good) stores a contribution per accepted event and meter cell. A contribution with no meter counts the event and any failed usage. The read sums each contribution once by UTC quarter hour, customer, currency, event type and meter cell. Quarter hours group into any zone's hours, days, weeks and months. Only raw events keep the invoker, for 90 days.
- **Running totals** (`usage_totals`): what intake settled, per customer, currency, pricing period, meter cell, card print and lapse segment: one row per usage stream until a posting takes it, then one posted row per period, meter cell and print. They are the next item's tier position and what a posting prices.
- **Pending usage**: the unposted totals' provisional prices; `money_accounts.usage_post_due_at` queues the posting of every customer with usage or a running charge not posted. A balance is its `money_accounts` balance less its pending usage and running charges' accrual.
- **Posting**: the daily (or inline) event that moves usage and running charges into the balance. It writes one **usage receipt** (`usage_receipts`) per customer and currency: its `lines` per pricing period, meter, cell and card print (a period whose price fell has negative lines), its `charges` per running charge (from its last posting to the posting's instant or its stop), and balance transactions (one spend per credit lot drawn, owed accrued beyond them, and a lot given back for a fall), in one transaction.
- **Usage invoice** (`origin: usage`): bills a period's owed usage.
- **Running charge**: bills a rate per hour (`running_charges`); a stop records `stopped_at` and posts nothing.

## How it works

**Intake.** Usage arrives on a usage sync (`POST /v1/app/usage/sync`, [entitlements and limits](entitlements.md)). Items are numbered per usage stream: a resend answers from the sync's receipts, a changed item is `idempotency_key_reused`, a gap `usage_out_of_order`. A sync settles the new items it carries in order, up to a gap, in chunks of at most `usagestreams.UsageChunkCustomers` customers (and `usagestreams.UsageChunkItems` items), and starts no chunk after the first once `usagestreams.UsageBudget` of it has passed: `through_n` is the last item it settled, and the gate sends the rest again at once (OR-J24-S34, OR-J24-S70). Each stream number settles once, in the transaction that advances `through_n`, which adds its item to its usage stream's running totals; a resend at or below `through_n` settles nothing again, its receipt kept or not (OR-J24-S72, OR-J24-S75). The transaction also writes one `usage_deliveries` envelope and its River wake. The sync tries delivery after commit, and the worker can finish it after the request or process stops. A rollback leaves no settled usage, balance alert, or queued delivery. The envelope is deleted only after ClickHouse acknowledges the raw events and their projections. Retried inserts keep the identity of each event and its history and limit contributions, so blocked delivery, a lost acknowledgment and different insert groups converge on the same counts (OR-J24-S47, OR-J24-S73, OR-J24-S74, OR-J24-S86). Usage holds keep long-running work and concurrent gates bounded: a sync replaces its gate's holds, upper bounds of what its open work will cost on the balance and declared limits alike, and the usage it settles takes its hold's place in the same commit, so other gates' views count a long job while it runs and only its final amount once it ends ([entitlements and limits](entitlements.md)). A hold moves no money. Intake reads and writes a chunk's customers together: their rows, balance accounts, posting queue rows, period anchors, lot lapses, trust levels and billing policies. While ClickHouse is out of reach a sync answers 503 and settles nothing: it pings the store before it commits (OR-J24-S48). An item's metadata is at most `billing.MaxUsageMetadataBytes` (1,024) of compact JSON; a longer one is refused alone (OR-J24-S68).

**Pricing.** `MoneyService.PrepareUsageTx` validates, prices and locates, taking a customer's lock only to open a session or first-use window or to charge a failed item (and locating that customer's items again under it): each group sharing a period, meter cell and price print (`cardPrint`) is priced provisionally at the period position the running totals hold (`ListUsagePositions`: every usage stream's settled usage and what posted), `R(Q+q) − R(Q)` never below zero (`marginalPrice`), shared by quantity; where a volume tier's price falls, the fall is the group's `discount`, in history only: pending never nets it, so two gates pricing from one position cannot both take it off. An item of an event type no metered price prices charges nothing and counts in history at amount 0; one whose type a price prices only in other currencies is refused `usage_not_priced`. A `dynamic` card charges each item its stated amount. Each item counts in the lapse segment it occurred in (`lapseSegment`): the latest lapse at or before it of the customer's lots that hold units (`ListLotLapses`), else its period's start. Limits are located at `admitted_at` (`locateItems`); a failed item's grace is read from its windows' `limit_usage`, plus what the sync's earlier chunks took of them, which the store does not hold yet (OR-J24-S87), and what it leaves is charged with its own balance transactions. `CommitUsageTx`, in the caller's transaction, holds the customers' queued `money_accounts` rows by key share (`ShareUsagePosting`, which spends never wait on; it writes one only to move `usage_post_due_at` earlier), records the price prints, adds each item to its usage stream's running totals (`AddUsageTotals`), opens session and first-use windows and adds the events to the sync's `money.UsageSettlement`, which queues delivery in the same transaction. A successful ClickHouse insert waits until its accepted events are visible. A posting locks the queued account for update, so it waits for every intake that may have settled usage, and later intakes settle after it commits. Usage syncs lock affected customers in ID order and record balance alerts with settlement. Postings price the period's totals and settle provisional differences.

**Posting.** `MoneyService.postUsageTx` is the one choke point: under the customer lock and its queue row's, per pricing period it takes usage of, the price of the period's settled quantity (its posted row and the rows taken), card by card in print order (`usagePrints.cellPrice`), less the price of its posted row alone, which is what the period's earlier receipts took (`postingDelta`); and each running charge from its last posting through the posting's instant, no later than its stop, whose row moves first so the balance no longer counts it (`takeRunningCharge`). It writes one receipt of both (`postReceipt`) and settles its falls first (`settle`): the periods whose price fell (a volume tier) are credited at the receipt's source under their own key, as a lot (`usage_reversal`) the spend may draw, so a period's receipts sum to the price of its quantity after every posting; then the periods whose price rose and the running charges are spent together, the lots first (that lot included), one `spend` per lot, the rest owed: one `owed_accrual` per period whose price rose and meter, its `resource` the usage invoice line `metered:<meter>` and its `period_starts_at` the period's start, dated before its period's end and the cut, and one for the running charges (`running_charge`, from their last posting), dated before the instant they were posted through; none is dated before the last usage invoice's end, so revenue reads each on its date (OR-J24-S89, OR-J24-S90). A posting takes every settled usage: its cut is now plus `retention.UsageClockSkew`, and it draws the lots live at now; one before a lot's lapse takes the lapse segments before it, exactly the usage before the lapse, and the running charges through the lapse (OR-J24-S22, OR-J24-S61). It folds what it took into the posted rows (`FoldUsageTotals`), which ends their pending price, and leaves the queue row due at the end of the accounting day each running charge reached, or deletes it with nothing left. It runs (`usage_receipts.reason`): `daily`, once the accounting-zone day of a customer's oldest pending usage or running charge ended, its running charges through that zone's last midnight (`UsagePostingWorker`, the first scan of the hourly billing pass); `billing`, before a usage invoice bills what is owed, through the window's end; `credit`, before a credit lot's expiry or refund and before an invoice is paid from the balance, so lots are spent in time order (`db.UsageLedger`: an expiry posts through the lapse, expires, then posts the usage since); `purge`, before a merchant purge. Lots that lapsed expire first, each after what came before its lapse posted (`postEverything`). A running charge's start queues its customer at the end of the accounting day it started in; a stop posts nothing, and its final accrual is pending until the next posting (OR-J25-S45, OR-J25-S46). Deposits post nothing: they draw no lot, and spends are gated by the available amount, which already deducts pending usage. No posting reads the event store, so a store that lost usage (a restore, another store attached) changes nothing that posts, and a store out of reach stops none (OR-J24-S62, OR-J48-S20). A merchant's own unit is never owed: in a posting in one, a period whose price fell first takes back what its earlier receipts forgave and credits the rest; the rises take what the lots and that credit hold, and the rest is forgiven, shared across the periods whose price rose by their amounts and each period's across its positive lines, by largest remainder (`usage_receipts.lines` `forgiven`; [credits](credits.md)).

**Billing.** The usage pass (`UsageInvoiceWorker`), on every deployment, with or without an event store, checks each account whose `money_accounts.usage_due_at` has come (its bill date, or now once a threshold crossing or a reopened debt pulled it forward). The check posts first and bills a usage invoice when the bill date passed, what is owed reaches the threshold or a chargeback reopened debt (`BillDueUsageAccount`); a restore keeps the exported due date, its bill date if sooner. The pass then queues due collections as `invoice_collection` operations. An invoice, one per customer, currency and window (`GetUsageInvoiceOfWindow`), bills the owed transactions (`owed_accrual` and `owed_reopened`) stored after the previous usage invoice's cutoff, a line per `resource` (else `source`), and records its own cutoff, the last one's `created_at` (`invoices.owed_through_at`); its period starts where their charges began (a posting's pricing period, a running charge's last posting) and ends at its close. Owed is billed by when it was stored, not when it occurred: owed stored after its window's invoice is billed by the next, never missed and never twice (OR-J40-S68). The cutoff holds because every balance transaction is stored under its customer's lock (`balance.Post`), which the invoice holds too, with a `created_at` after the customer's last in the currency: none is in flight while an invoice reads, and a transaction that began earlier and commits later is stored after the cutoff. An account bills on its customer's own anchor (`money_accounts.usage_billing_anchor`), else on the merchant's `usage_billing.billing_day` as it is now: a changed day leaves the bill already scheduled, and the pricing period it ends, as they were; the next runs to the new day (`money_accounts.usage_period_starts_at` records each period's start). The threshold is its currency's `usage_billing` `collection_threshold`, else its credit limit; a billing policy's outstanding cap and `collection_threshold_amount` bind only an account in the policy's `policy_currency`, as they do in a gate's views (OR-J26-S61). A running charge's accrual is computed on read from its row and posts with the usage postings above.

**Staleness.** A gate decides on views that lag newly settled usage by the syncs in between, about four sync intervals (`limits.SyncInterval`, one second). A fresh view includes acknowledged usage. If a customer's accepted usage is still awaiting delivery, the sync leaves that customer's limit set unanswered for retry and continues with other customers. Failed-usage grace also retries while accepted usage would be missing. Spending past zero within the gate's existing interval posts as owed, or is forgiven in a merchant's unit (OR-J24-S71).

**Revenue.** Every owed accrual is usage revenue as it posts, and what is owed stays `money_accounts.owed` until settled: by a collection by card, remittance or observed provider payment, a repayment from credit (below its face a revenue adjustment), a waiver or an uncollectible invoice's write-off (a revenue adjustment). A chargeback of a usage invoice's payment owes again what it paid, billed at once on a usage invoice whatever its minimum or usage terms (in a currency whose terms are gone, that invoice bills all its pending owed, since nothing else would); a won dispute settles it again, and its cash beyond what is still owed and the chargeback's loss is the customer's credit. See [revenue and balances](revenue.md).

## Interfaces

- **Intake**: `SyncUsage` ([entitlements and limits](entitlements.md)).
- **Running charges** (`merchant:usage:manage`, reads `merchant:usage:read`):
  `StartRunningCharge` (`POST /v1/app/running-charges`), `StopRunningCharge`,
  `GetRunningCharge`, `ListRunningCharges`; `GetBalance`
  ([running charges](../client.md#usage-and-running-charges)); in a host transaction
  (`LocalClient`) `StartRunningChargeTx`, `StopRunningChargeTx`.
- **Catalog** uses `ListMeters`, `GetMeter` and `SetMeter` for measurement. Create or archive a metered Price with `CreatePrice` and `UpdatePrice`, or declare both objects in one catalog document.
- **Staff**: `UpdateCustomer` (`usage_billing`); `WaiveInvoiceBalance`,
  `MarkInvoiceUncollectible`, `RecordExternalPayment`; `GetUsage`,
  `GetUsageSeries` (the customer's reads).
- **Customer**: `GET /v1/me/usage` (totals on any zone's days) and `GET /v1/me/usage/series` (by hour, day, week or month in any zone; at most `billing.MaxUsageBuckets` buckets), both from history by event type or meter (`UsageHistory`), by invoker from raw events within 90 days; `/v1/me/balance/transactions`.
- **Metrics and events**: `usage_units` and `usage_charged` by `charge` (charged, forgiven; forgiveness by metered price, with no invoker) (`POST /v1/metrics/query`); `delinquency.*`; customer facts `invoice_due`, `invoice_overdue`, `invoice_collection_stopped`.
- **Configuration**: merchant `usage_billing` (its terms turn usage billing on), `billing_period_boundary`
  ([usage billing](../client.md#usage-and-running-charges)).

## Guarantees

### 1. Exactly-once provider calls
Usage billing calls no provider. A usage invoice's card charge is an
`invoice_collection` provider intent bound to the invoice as its collection
(`enqueueUsageCollection`) and run by its own job, as
[collection and dunning](dunning.md) describes.
Checks:
- `enqueueUsageCollection` (`internal/modules/money/usage_collection.go`) writes
  the intent and the invoice's attempt in one transaction under the customer and
  invoice locks; a repeated operation key replays the first intent.
- The usage pass only queues and never waits on a gateway (OR-J26-S53).
- A collection refused before dispatch keeps its proof and pays once (OR-J26-S55).

### 2. Agreement with providers
Does not apply: usage comes from the merchant's backend, not a provider; a usage invoice's payment reconciles in [collection and dunning](dunning.md).

### 3. Exact money
Amounts are `int64` native units of their currency end to end. A period is priced on its total, so its receipts sum to R of its quantity however the usage arrived, and two gates that priced from the same position are trued up by the next posting with no lock between them (OR-J24-S84); one receipt may hold a period that rose and one that fell (OR-J24-S88). History keeps each charge at the price intake took it at, which never falls below zero, and where a volume tier's price fell its `discount`, so a period's amounts less discounts telescope to R as well (OR-J24-S81); intakes of one customer that price from the same position at once differ, as their pending amounts do. History is kept by UTC quarter hour; reads group the quarter hours into a zone's dates (`toDate` in the zone) and Go places each at its first instant, so a 23- or 25-hour day holds its hours, a half- or quarter-hour offset is exact and a zone change regroups all of it (OR-J24-S57, OR-J24-S67, OR-J24-S76, OR-J24-S77). Buckets of a series come from `calendarutil.Buckets`, from each day's first instant. Each item is one event (a UUIDv7 derived from merchant, usage stream and number at the usage stream's time), sorted by customer and event id; its stream number settles it once in PostgreSQL, and the store takes it only after that commits, so a resend is never charged or counted twice (OR-J24-S47). Each receipt has its own balance key (`OpUsagePosting`, `usage_receipt:<id>`, `1`); a running charge's total through its posting is `running_charges_posted_check`'s. Postings are per currency; the one FX use, a spend window's cap, is in [entitlements and limits](entitlements.md).
Checks:
- `usage_price_test.go` prices a period's total, a card revision and a volume crossing; `usage_posting_test.go` a period's total across usage streams less what posted, a receipt holding both signs and forgiveness by line; OR-J24-S49 posts them, OR-J24-S57 reads them by local day and OR-J24-S81 shows a volume fall as the discount.
- `postReceipt` fails if the balance already holds the receipt.
- A usage invoice's lines are its owed transactions by line (OR-J40-S67); `invoices_usage_owed_through_key` keeps two invoices from billing past one cutoff.
- No `fx` import in `internal/modules/money/usage_intake.go`, `usage_price.go` or `usage_posting.go`.
- Resends post once: OR-J24-S01, OR-J24-S06 to S08, OR-J24-S47, OR-J24-S73, OR-J24-S74, OR-J23-S21.

### 4. Access control and tenant isolation
Running-charge routes declare the `merchant:usage:manage` or `merchant:usage:read`
pair; `/v1/me/usage` and `/v1/me/usage/series` read the signed-in customer, and
their staff twins (`GetUsage`, `GetUsageSeries`) need `merchant:customer:read`
(OR-J24-S80). The merchant comes from the
credential (`merchant.Require`) and every table is keyed by `merchant_id`. The
cross-merchant due scans run each row in its own merchant scope.
Checks:
- Each running-charge route in `internal/http/routes/metering.go` has a
  `Permission` pair.
- Every tenant query in `internal/db/queries/usage_posting.sql`, `running_charges.sql`, `usage_billing.sql`, `usage_invoices.sql` and `ListLotLapses` filters on `merchant_id`; due scans are marked `CROSS-MERCHANT`. Every event store query names the context's
  merchant (`internal/eventstore`); OR-J24-S55 keeps equal ids apart.

### 5. Contracts match the code
The running-charge types are in `api/go.txt`, the routes in the route catalog and
`api/openapi.json`, the tables in `api/schema.txt` and `api/clickhouse.txt`. Before
v1.0.0 a release may still break them.
Checks:
- `go run ./scripts/contracts` leaves the snapshots unchanged.
- `LocalClient`'s only running-charge methods in `api/go.txt` are the two `…Tx`
  forms above.

### 6. Data lifecycle
Classes, in each table comment and `internal/retention/tables.go`: permanent `usage_receipts`, `usage_card_prints` and `running_charges`; rows `usage_totals`, deleted by the cleanup job a day after their period's late usage window closes, once none of its rows is unposted (`DeleteClosedUsageTotals`); state `money_accounts` and the meter and rate-card tables. The event store's tables expire by TTL (`retention.EventStoreTTLs`): raw events 90 days (the owner's choice), limit windows a day after they end (usage settled later counts toward no window that ended, OR-J24-S83). Usage history has no TTL: it is kept, names no invoker, and a merchant purge deletes its rows (OR-J24-S78). A merchant archive carries every table as the store holds it (OR-J24-S54). A customer's erasure clears its invoker and metadata in its raw events under its lock and leaves history as it is; a run stopped part way converges when run again (`EraseCustomer`, OR-J24-S53, OR-J24-S63). A merchant purge deletes the merchant's usage there in a job queued with it (`openrails.merchant_usage_purge`, OR-J32-S07).
Checks:
- The table comments and `internal/retention/tables.go` agree on each class (`TestTablesMatchSchema`).

### 7. Work scales with activity
The daily posting reads only customers due (`money_accounts_usage_post_due_at_idx`), in keyset pages of 200: about one posting per active customer a day, each reading that customer's running totals (its open periods' posted rows and what its usage streams settled since) and its unposted running charges (`running_charges_unposted_idx`); a period whose price fell in a merchant's unit also reads the receipts cut since its start (`usage_receipts_customer_idx`). The usage pass reads due accounts (`money_accounts_usage_due_at_idx`) and due collections (`next_collection_attempt_at`); an invoice reads its customer's owed since the last cutoff (`balance_transactions_owed_idx`, after `invoices_usage_owed_through_key`). A sync reads its customers' period positions, lot lapses and its views' limit rows in one query each; a balance and a posting never read the store's rollups (OR-J25-S43, OR-J24-S52). Running totals stay bounded by open periods and the usage streams since the last posting: a posting folds what it took into one row per period, meter cell and print.
Checks:
- `UsagePostingWorker.Pass` pages `ListDueUsagePostings`; an idle pass reads no row.
- OR-J26-S40 and OR-J26-S52 bound the usage pass.

### 8. Abuse protection
Does not apply: usage enters through syncs, bounded in [entitlements and limits](entitlements.md); `/v1/me/usage` takes no OpenRails rate limit, and the proxy owns a generic ceiling ([limits](../standalone.md#abuse-limits)).

### 9. Destructive-action safeguards
Waiving or writing off a usage invoice is a `waive_order` or `mark_uncollectible`
command (`MoneyService.destructiveUsageInvoice`). Settled usage is never reversed,
and settling it is never refused for money.
Checks:
- `destructiveUsageInvoice` (`internal/modules/money/usage_invoice.go`) uses
  `destructive.WaiveInvoice` and `destructive.MarkUncollectible`.
- OR-J26-S03: paid, waived or written-off debt is not charged again; OR-J26-S50:
  each clears delinquency in the same change.

## Tests

Critical journeys, over real PostgreSQL, Redis and Vault:
- **J24**, intake and posting: OR-J24-S01, S02, S04 to S11, S21, S22, S36, S47 to S57, S61 to S63, S71 to S75, S84 to S88 (replay, pricing on totals, a posting equal to pending, daily posting, owed past the balance, owed dating, lots and their lapses, the store out of reach, a start without the store, erasure, archive, tenancy, recovery from failed syncs, a store that refuses inserts or lost usage, grace counted once, a receipt holding a fall). Its usage stream scenarios are in [entitlements and limits](entitlements.md).
- **J25**, running charges and balance alerts: OR-J25-S01 to S05, S37, S40 to S42, S45 (a charge posting at the accounting zone's midnight with the day's usage), S46 (a stop posts nothing until the daily posting), S47 to S49 (low amounts, exact crossings).
- **J48**, merchant units: OR-J48-S20 (a posting forgives with the event store out of reach).
- **J26**, usage billing and delinquency: OR-J26-S01 to S04, S30, S40, S50 to S58, S65, S67 to S69.
- **J40**, the usage receivable: OR-J40-S20 to S22, S27 to S29, S67 (invoice lines are the owed log), S68 (owed stored after its window's invoice is billed by the next, once).

Other tests: `internal/modules/money/rating_test.go` prices every accepted model; `usage_price_test.go` a period's total and a zone's days; `usage_posting_test.go` a period's total across usage streams less what posted, a receipt of both signs and the lapse segment an item counts in; `internal/modules/limits/window_test.go` a rate level from buckets.

Gaps:
- No scenario forces two gates to price from the same position at once; OR-J24-S84 shows the posting pricing the total across gates.
