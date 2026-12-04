# Revenue and balances

OpenRails is a billing engine, not an accounting system. Money's record is `payments` (charges, refunds, chargebacks, won disputes) and `invoices` with their lines and the service each paid line sells; customers' prepaid balances are wallet grants and an append-only log of `wallet_transactions`. Recognised revenue, deferred revenue and the credit liability are computed on read from those facts; OpenRails keeps no general ledger and records no processor fees: payments figures are gross on every rail. Closing a month belongs to the merchant's accounting system, which the monthly revenue report feeds.

## Concepts

- **Balance.** A customer's money in one currency or unit, on its `money_accounts` row: `balance` is what its wallet grants hold, `owed` what it owes in arrears (never in a merchant's own unit). The same row holds the account's billing settings, trust tier and usage schedule; any writer opens it. Admission reads that one row.
- **Wallet grant.** A `wallet_grants` row: units bought, given, imported or given back, with its own expiry and the scale its units were written at (`unit_scale`). Its facts never change; `units_remaining` only falls, and `emptied_at` is set once it reaches zero. A paid grant's units are worth `paid_amount − ⌊paid_amount × consumed ÷ units⌋`, so the last unit carries the remainder; a grant of usage given back (`source` `usage_reversal`) is worth its units at face; a gift is worth nothing.
- **Wallet transaction.** One movement, single-entry and immutable: `amount` moves the balance and the grant it names, `owed` what is owed. Types are the public `billing.WalletTransactionType`: `deposit`, `spend` (positive: usage given back as a new grant), `expire`, `refund` (live units a settled reversal withdrew), `owed_accrual` (negative: usage taken back), `owed_payment`, `owed_writeoff`, `owed_repayment` (balance and owed fall together) and `owed_reopened`. Each happens once at its key `(operation, source, source_id)`, one per grant drawn, and is dated `occurred_at` on the clock of the write that made it, as payments are; a posting dates each owed accrual in its period.
- **Service.** What a paid line sells, set by fulfilment on the line (`service_starts_at`, `service_ends_at`): a subscription's period, a purchase's access window, or the payment instant for delivery at once. An immediate cancellation or a revocation writes `service_ended_at`, only ever earlier.
- **Recognition.** A line earns its money over its service: an equal share per calendar month for a service sold by the month, else by elapsed time, rounded down. It is recognised as the accounting month ends in `accounting.timezone` (dated the instant before the 1st), at the payment, at each change to the line's money and at its end, where an early end earns the rest; nothing past the clock.

## How it works

**Writing a balance.** `balance.Book.Post` is the one writer, in the caller's transaction: it takes the customer's lock (`LockCustomerForSpend`), inserts the transaction `ON CONFLICT DO NOTHING` and, only when it inserted, draws the grant it names and moves the customer's `money_accounts` row, stamping `balance_opened_at` at its first movement. A replay moves nothing and returns the transaction that landed. Its `created_at` is when it was stored, after the customer's every movement in the currency: under the lock, so storage order is commit order. A usage posting's movements name the usage invoice that bills them (`invoice_id`, [usage billing](usage-billing.md)). `Issue` inserts a grant with its deposit; `Spend` and `SpendInto` lock the customer's live grants `FOR UPDATE` in spend order (soonest expiry first) and post one spend per grant, never below zero; `ExpireLapsedBy` lapses what is left of each expired grant once the usage before its lapse has posted; `AdjustDown` withdraws what a settled refund or chargeback bought, the reversed purchase's own grant first, then any other live grant (credits are one balance); `GiveBack` returns usage a period posted beyond its price as a new grant. The owed movements are `Accrue`, `Pay`, `WriteOff`, `Reopen`, `Repay` and `TakeBack`; `owed.Repay` pays debt from newly funded credit, oldest invoice first, and `owed.SyncUsageReversals` reopens what a charged-back usage payment paid and settles it again when the dispute is won. A unit's first grant reads its scale from the merchant's declaration under `balance.UnitsLock`, before any customer lock.

**Revenue on read.** `internal/modules/money/revenue` is a pure fold. A completed invoice's money is allocated as its payments paid it (`revenue.Bill.Apply`): the non-cash settlement (what a provider's bill totals beyond its payments; none on a bill OpenRails issued that no provider bill bound) and each payment in turn fill what the lines still lack, a provider's discount line reducing the others; the bill is paid when the last money it took arrived. A reversal takes the payment's wallet grant first, then what it left unapplied, then each line it funds pro rata; a won dispute brings back what its chargeback took, in its proportions. Each line then recognises its money (`revenue.Line.Postings`): a reversal while the service runs reduces the price with catch-up, its earned share to `refunds` or `chargebacks`; from the service's end it is all contra. A line priced in a merchant's unit earns its spends' grant money, per currency the grants were paid in. Credit money is recognised as it moves: a spend that pays no bill (none, or a usage invoice's posting) is usage revenue at the grant's rate, an expiry or a withdrawal from a grant other than the reversed purchase's own is breakage. Usage owed is revenue as it accrues (positive `owed_accrual` transactions, by `occurred_at`); a write-off, usage given back and owed repaid from credit below its face are revenue adjustments, a usage payment's refund is contra and its chargeback's loss beyond the owed it reopened too.

**Figures.** The metrics engine reads the measures `recognized_revenue`, `scheduled_revenue` and `balance` (`deferred_revenue`, `deferred_revenue_credit`, `usage_receivable`, `customer_units`) through loaders that read by index for the range, and folds them in Go (`internal/modules/metrics/revenue.go`); `credits_sold` sums paid grants' `paid_amount` as each was made; `cash` sums settled payments and their reversals. `GET /v1/metrics/revenue-report` answers an accounting month's figures per currency and product, which the console downloads as CSV. Past months rest on append-only facts and read the same every time, except after a prune (a recorded run) or an early end written after its month closed. Changing `accounting.timezone` re-buckets past months.

## Interfaces

- Go: `Customers.Get` (`billing.Balance` per currency); HTTP: `GET /v1/admin/customers/{customer_id}/balance` and `GET /v1/admin/customers/{customer_id}/balance/transactions` (`billing.WalletTransaction`; a usage deduction carries `Usage`) read balances; `GET /v1/admin/wallet-grants` and `GET /v1/admin/wallet-grants/{id}` read grants; `GET /v1/metrics/revenue-report` (`billing.RevenueReport`) reads a month's figures.
- HTTP: `GET /v1/admin/customers/{customer_id}/balance` and `GET /v1/admin/customers/{customer_id}/balance/transactions` (`merchant:customer:read`); the customer's `GET /v1/me` and `GET /v1/me/balance/transactions`; `GET /v1/metrics/revenue-report` (`merchant:metrics:read`).
- Metrics: `recognized_revenue`, `scheduled_revenue`, `balance`, `credits_sold`, `cash` ([reporting](reporting.md#measures)).
- Jobs: the `openrails.credit_expiry` scan of `openrails.billing_pass` ([River jobs](../river-jobs.md)).
- Configuration: `accounting.timezone` ([merchant configuration](merchant-configuration.md)).
- CLI: `openrails balance-audit [--merchant=…] [--format=table|json]`.

## Guarantees

### 1. Exactly-once provider calls
Does not apply: balances and revenue call no provider; they record what other systems commit, inside their transaction.

### 2. Agreement with providers
Does not apply: balances and revenue hold no provider state.

### 3. Exact money
Amounts are `int64` native units. A grant's worth is floored in big integers and the fold's shares in 128 bits, spread with cumulative rounding so parts sum exactly (`revenue.Share`, `revenue.Spread`, `revenue.Worth`). Nothing converts between currencies.

Checks:
- `TestRecognitionFollowsTheMonth`, `TestReversalsReduceThePrice`, `TestAWonDisputeRestoresWhatItsChargebackTook`, `TestAGrantIsWorthItsRate` and `TestTheClockAndTheEndOrderRecognition` pin the micros (`internal/modules/money/revenue`).
- `wallet_grants_remaining_check` and `money_accounts.balance >= 0` refuse an overdraw whichever writer inserts.

### 4. Access control and tenant isolation
Every balance table keys on `merchant_id`; a transaction's grant, invoice, payment and customer foreign keys include it and the customer, so a movement cannot reach another merchant's or customer's grant. `balance.New` binds one merchant and every query passes it.

Checks:
- `wallet_transactions_grant_id_fkey` references `wallet_grants (merchant_id, customer_id, unit, id)`.
- The metrics loaders filter `merchant_id` (`TestEveryMeasureCompiles`).

### 5. Contracts match the code
`billing.Balance`, `billing.WalletTransaction`, `billing.WalletGrant`, `billing.RevenueReport` and the routes above are in `api/go.txt` and `api/openapi.json`; the tables are in `api/schema.txt`.

Checks:
- `go -C tools run ./contracts` shows no removed line for these types and routes.
- `wallet_transactions_type_check` fixes each type's signs and whether it names a grant.

### 6. Data lifecycle
`wallet_transactions` and `wallet_grants` are `Permanent`; `money_accounts` is `State` (`internal/retention/tables.go`). All three tables move with the merchant archive (a money account without its earned tier, which the restore evaluates again), and a restore whose grant or balance disagrees with its transactions is refused at commit (`check_billing_restore_balances`).

Checks:
- `introspectSchema` discovers them via `pg_catalog` (`internal/merchantarchive/schema.go`).
- OR-J31-S02 refuses a corrupt restore.

### 7. Work scales with activity
Admission reads one `money_accounts` row. A spend locks its customer and that customer's live grants; no merchant-wide row is written. Expiry finds grants by `wallet_grants_expiry_due_idx`. The revenue loaders read lines still earning by `invoice_lines_service_ends_at_idx`, invoices with a payment in the range by the payments' date index, open grants by `wallet_grants_open_idx`, and movements, usage owed included, by `wallet_transactions_occurred_at_idx`. `balance-audit` reads a merchant's whole log, on demand only.

Checks:
- OR-J53-S19 plans every measure by index with no book.

### 8. Abuse protection
Balances have no write route of their own; they move through the systems that carry their limits. The customer reads take the customer from the signed-in identity and a bounded page.

Checks:
- The customer reads use `selfAccountCustomer` and `pagination.Limit`.

### 9. Destructive-action safeguards
Nothing deletes or rewrites a wallet transaction, a grant's facts or a line's service: a correction is a new movement. Staff commands that move money are admitted where they start: `destructive.Refund`, `destructive.WaiveInvoice`.

Checks:
- `immutable_wallet_transactions`, `guard_wallet_grant_facts`, `immutable_balance_facts` and `guard_invoice_line_service` exist (OR-J40-S64).

## Tests

Journeys J22 (credits), J40 (balances), J41 (revenue recognition) and J53 (revenue reporting), plus restore in J31.

- OR-J22-S64: a balance is its grants and transactions, and none of them can be rewritten (`TestBalance`).
- OR-J22-S65: a spend, an expiry and a refund on one customer commit in lock order without overdraw; another customer never waits (`TestBalance`).
- OR-J22-S66: a unit's scale is its grants' and survives a restart; a unit only prices name takes a rescaled file's scale (`TestBalance`).
- OR-J40-S06 and OR-J40-S64: concurrent top-ups commit; the derived state is written by Go and the tables keep only their guards (`TestBalanceGuards`).
- OR-J40-S10 to S18, S20 to S22, S28, S29, S42: credit money and usage owed in pinned micros (`TestCreditBooks`, `TestCreditBooksEdges`, `TestUsageReceivable`).
- OR-J41-S01 to S05, S07 to S12, S14, S16, S18 to S20, S22, S24 to S31, S34 to S36: recognition, early ends and reversals in pinned micros (`TestRevenueRecognition`, `TestRevenueReversals`).
- OR-J53-S10 to S12: revenue on both bases (`TestRevenueBases`); OR-J53-S15: a New York merchant's June and July reports (`TestRevenueReport`); OR-J53-S19: every measure plans by index and a past month stays (`TestRevenueOnRead`).
- OR-J31-S24: a restore whose grant or balance disagrees with its transactions is refused (`TestLedgerMaintenance`).
- `sqlc vet` prepares the queries.
