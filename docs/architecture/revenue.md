# Revenue and balances

OpenRails is a billing engine, not an accounting system. Money's record is `payments` (charges, refunds, chargebacks, won disputes) and `invoices` with their lines and the service each paid line sells; customers' prepaid balances are credit lots and an append-only log of `balance_transactions`. Recognised revenue, deferred revenue and the credit liability are computed on read from those facts; OpenRails keeps no general ledger. Closing a month belongs to the merchant's accounting system, which the monthly revenue report feeds.

## Concepts

- **Balance.** A customer's money in one currency or unit, on its `money_accounts` row: `balance` is what its credit lots hold, `owed` what it owes in arrears (never in a merchant's own unit). The same row holds the account's billing settings, trust tier and usage schedule; any writer opens it. Admission reads that one row.
- **Credit lot.** A `credit_lots` row: units bought, given, imported or given back, with its own expiry and the scale its units were written at (`unit_scale`). Its facts never change; `units_remaining` only falls, and `emptied_at` is set once it reaches zero. A paid lot's units are worth `paid_amount − ⌊paid_amount × consumed ÷ units⌋`, so the last unit carries the remainder; a lot of usage given back (`source` `usage_reversal`) is worth its units at face; a gift is worth nothing.
- **Balance transaction.** One movement, single-entry and immutable: `amount` moves the balance and the lot it names, `owed` what is owed. Types are the public `billing.BalanceTransactionType`: `deposit`, `spend` (positive: usage given back as a new lot), `expire`, `refund` (live units a settled reversal withdrew), `owed_accrual` (negative: usage taken back), `owed_payment`, `owed_writeoff`, `owed_repayment` (balance and owed fall together) and `owed_reopened`. Each happens once at its key `(operation, source, source_id)`, one per lot drawn, and is dated `occurred_at` on the clock of the write that made it, as payments are; a posting dates each owed accrual in its period.
- **Service.** What a paid line sells, set by fulfilment on the line (`service_starts_at`, `service_ends_at`): a subscription's period, a purchase's access window, or the payment instant for delivery at once. An immediate cancellation or a revocation writes `service_ended_at`, only ever earlier.
- **Recognition.** A line earns its money over its service: an equal share per calendar month for a service sold by the month, else by elapsed time, rounded down. It is recognised as the accounting month ends in `accounting.timezone` (dated the instant before the 1st), at the payment, at each change to the line's money and at its end, where an early end earns the rest; nothing past the clock.

## How it works

**Writing a balance.** `balance.Book.Post` is the one writer, in the caller's transaction: it takes the customer's lock (`LockCustomerForSpend`), inserts the transaction `ON CONFLICT DO NOTHING` and, only when it inserted, draws the lot it names and moves the customer's `money_accounts` row, stamping `balance_opened_at` at its first movement. A replay moves nothing and returns the transaction that landed. Its `created_at` is when it was stored, after the customer's every movement in the currency: under the lock, so storage order is commit order, which a usage invoice's cutoff reads ([usage billing](usage-billing.md)). `Issue` inserts a lot with its deposit; `Spend` and `SpendInto` lock the customer's live lots `FOR UPDATE` in spend order (soonest expiry first) and post one spend per lot, never below zero; `ExpireLapsedBy` lapses what is left of each expired lot once the usage before its lapse has posted; `AdjustDown` withdraws what a settled refund or chargeback bought, the reversed purchase's own lot first, then any other live lot (credits are one balance); `GiveBack` returns usage a period posted beyond its price as a new lot. The owed movements are `Accrue`, `Pay`, `WriteOff`, `Reopen`, `Repay` and `TakeBack`; `owed.Repay` pays debt from newly funded credit, oldest invoice first, and `owed.SyncUsageReversals` reopens what a charged-back usage payment paid and settles it again when the dispute is won. A unit's first lot reads its scale from the merchant's declaration under `balance.UnitsLock`, before any customer lock.

**Revenue on read.** `internal/modules/money/revenue` is a pure fold. A completed invoice's money is allocated as its payments paid it (`revenue.Bill.Apply`): the non-cash settlement and each payment in turn fill what the lines still lack, a provider's discount line reducing the others; the bill is paid when the last money it took arrived. A reversal takes the payment's credit lot first, then what it left unapplied, then each line it funds pro rata; a won dispute brings back what its chargeback took, in its proportions. Each line then recognises its money (`revenue.Line.Postings`): a reversal while the service runs reduces the price with catch-up, its earned share to `refunds` or `chargebacks`; from the service's end it is all contra. A line priced in a merchant's unit earns its spends' lot money, per currency the lots were paid in. Credit money is recognised as it moves: a spend outside an invoice is usage revenue at the lot's rate, an expiry or a withdrawal from a lot other than the reversed purchase's own is breakage. Usage owed is revenue as it accrues (positive `owed_accrual` transactions, by `occurred_at`); a write-off, usage given back and owed repaid from credit below its face are revenue adjustments, a usage payment's refund is contra and its chargeback's loss beyond the owed it reopened too.

**Figures.** The metrics engine reads the measures `recognized_revenue`, `scheduled_revenue` and `balance` (`deferred_revenue`, `deferred_revenue_credit`, `usage_receivable`, `customer_units`) through loaders that read by index for the range, and folds them in Go (`internal/modules/metrics/revenue.go`); `credits_sold` sums paid lots' `paid_amount` as each was made; `cash`'s `fee` kind reads `processor_fees`. `GET /v1/metrics/revenue-report` answers an accounting month's figures per currency and product, which the console downloads as CSV. Past months rest on append-only facts and read the same every time, except after a prune (a recorded run) or an early end written after its month closed. Changing `accounting.timezone` re-buckets past months.

**Processor fees.** `fees.StripeReader` reads each Stripe balance transaction of a charge, refund or dispute queued in `stripe_fee_reads` and records its fee once in `processor_fees` (`processing` or `dispute`, negative when given back), in the transaction's currency. A read that keeps failing raises `fees.unread`.

## Interfaces

- Go: `Client.GetBalance` (`billing.Balance`) and `Client.ListBalanceTransactions` (`billing.BalanceTransaction`; a usage deduction carries `Usage`) read balances; `Client.ListCreditGrants` and `Client.GetCreditGrant` read lots; `Client.GetRevenueReport` (`billing.RevenueReport`) reads a month's figures.
- HTTP: `GET /v1/admin/customers/{customer_id}/balance` and `GET /v1/admin/customers/{customer_id}/balance/transactions` (`merchant:customer:read`); the customer's `GET /v1/me` and `GET /v1/me/balance/transactions`; `GET /v1/metrics/revenue-report` (`merchant:metrics:read`).
- Metrics: `recognized_revenue`, `scheduled_revenue`, `balance`, `credits_sold`, `cash` ([reporting](reporting.md#measures)).
- Jobs: the `openrails.stripe_fees` and `openrails.credit_expiry` scans of `openrails.billing_pass` ([River jobs](../river-jobs.md)).
- Configuration: `accounting.timezone` ([merchant configuration](merchant-configuration.md)).
- CLI: `openrails balance-audit [--merchant=…] [--format=table|json]`.
- Findings: `credits.dispute_credit`, `fees.unread`.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: balances and revenue call no provider; they record what other systems commit, inside their transaction.

### 2. Agreement with providers
Does not apply: the processor fees are read from the provider once each; the rest holds no provider state.

### 3. Exact money
Amounts are `int64` native units. A lot's worth is floored in big integers and the fold's shares in 128 bits, spread with cumulative rounding so parts sum exactly (`revenue.Share`, `revenue.Spread`, `revenue.Worth`). Nothing converts between currencies.

Checks:
- `TestRecognitionFollowsTheMonth`, `TestReversalsReduceThePrice`, `TestAWonDisputeRestoresWhatItsChargebackTook`, `TestALotIsWorthItsRate` and `TestTheClockAndTheEndOrderRecognition` pin the micros (`internal/modules/money/revenue`).
- `credit_lots_remaining_check` and `money_accounts.balance >= 0` refuse an overdraw whichever writer inserts.

### 4. Access control and tenant isolation
Every balance table keys on `merchant_id`; a transaction's lot, invoice, payment and customer foreign keys include it and the customer, so a movement cannot reach another merchant's or customer's lot. `balance.New` binds one merchant and every query passes it.

Checks:
- `balance_transactions_lot_id_fkey` references `credit_lots (merchant_id, customer_id, unit, id)`.
- The metrics loaders filter `merchant_id` (`TestEveryMeasureCompiles`).

### 5. Contracts match the code
`billing.Balance`, `billing.BalanceTransaction`, `billing.CreditGrant`, `billing.RevenueReport` and the routes above are in `api/go.txt` and `api/openapi.json`; the tables are in `api/schema.txt`.

Checks:
- `go run ./scripts/contracts` shows no removed line for these types and routes.
- `balance_transactions_type_check` fixes each type's signs and whether it names a lot.

### 6. Data lifecycle
`balance_transactions`, `credit_lots` and `processor_fees` are `Permanent`; `money_accounts` and `stripe_fee_reads` are `State` (`internal/retention/tables.go`). All four tables move with the merchant archive (a money account without its earned tier, which the restore evaluates again), and a restore whose lot or balance disagrees with its transactions is refused at commit (`check_billing_restore_balances`).

Checks:
- `ownedTables` lists them (`internal/merchantarchive/owned_tables.go`).
- OR-J31-S02 refuses a corrupt restore.

### 7. Work scales with activity
Admission reads one `money_accounts` row. A spend locks its customer and that customer's live lots; no merchant-wide row is written. Expiry finds lots by `credit_lots_expiry_due_idx`. The revenue loaders read lines still earning by `invoice_lines_service_ends_at_idx`, invoices with a payment in the range by the payments' date index, open lots by `credit_lots_open_idx`, and movements, usage owed included, by `balance_transactions_occurred_at_idx`. `balance-audit` reads a merchant's whole log, on demand only.

Checks:
- OR-J53-S19 plans every measure by index with no book.

### 8. Abuse protection
Balances have no write route of their own; they move through the systems that carry their limits. The customer reads take the customer from the signed-in identity and a bounded page.

Checks:
- The customer reads use `selfAccountCustomer` and `pagination.Limit`.

### 9. Destructive-action safeguards
Nothing deletes or rewrites a balance transaction, a lot's facts, a processor fee or a line's service: a correction is a new movement. Staff commands that move money are admitted where they start: `destructive.Refund`, `destructive.WaiveInvoice`.

Checks:
- `immutable_balance_transactions`, `guard_credit_lot_facts`, `immutable_balance_facts`, `immutable_processor_fees` and `guard_invoice_line_service` exist (OR-J40-S64).

## Tests

Journeys J22 (credits), J40 (balances and fees), J41 (revenue recognition) and J53 (revenue reporting), plus restore in J31.

- OR-J22-S64: a balance is its lots and transactions, and none of them can be rewritten (`TestBalance`).
- OR-J22-S65: a spend, an expiry and a refund on one customer commit in lock order without overdraw; another customer never waits (`TestBalance`).
- OR-J22-S66: a unit's scale is its lots' and survives a restart; a unit only prices name takes a rescaled file's scale (`TestBalance`).
- OR-J40-S06 and OR-J40-S64: concurrent top-ups commit; the derived state is written by Go and the tables keep only their guards (`TestBalanceGuards`).
- OR-J40-S10 to S18, S20 to S22, S28, S29, S40 to S42, S66: credit money, usage owed and processor fees in pinned micros (`TestCreditBooks`, `TestCreditBooksEdges`, `TestUsageReceivable`, `TestProcessorFees`).
- OR-J41-S01 to S05, S07 to S12, S14, S16, S18 to S20, S22, S24 to S31, S34 to S36: recognition, early ends and reversals in pinned micros (`TestRevenueRecognition`, `TestRevenueReversals`).
- OR-J53-S10 to S12: revenue on both bases (`TestRevenueBases`); OR-J53-S15: a New York merchant's June and July reports (`TestRevenueReport`); OR-J53-S19: every measure plans by index and a past month stays (`TestRevenueOnRead`).
- OR-J31-S02: a restore whose lot or balance disagrees with its transactions is refused (`TestLedgerMaintenance`).
- `sqlc vet` prepares the queries.
