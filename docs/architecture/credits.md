# Wallets and receivables

> **Closed-loop billing credits — NOT custodial cash.** ISO-currency billing credits (e.g. USD, EUR) and merchant-defined virtual units are **closed-loop prepaid or promotional invoice and usage offsets (deferred revenue)** redeemable solely against the issuing merchant's own charges. They are non-withdrawable, non-transferable, and **never** a custodial cash account, e-money wallet, or stored-value bank balance. Overpayments refund on the original payment rail (never mint credits), reopened chargeback debt is cash-only, and credit packs are purchased strictly via PSP payment (never paid with existing credits).

A customer holds a wallet per currency or merchant unit and owes through a receivable per registry currency. A wallet is a set of closed-loop billing credit grants: staff grants, credit packs, and prepaid top-ups a customer buys. Usage and running charges spend the grants in priority order; a grant expires at its deadline. Each grant is a `wallet_grants` row; every movement of its amount is a `wallet_transactions` row naming it in `grant_id`, carrying the wallet's balance after it, and the customer's `wallets` row moves with it. What the customer owes in a registry currency is its usage invoices' due: `receivables.amount_due`, moved by the usage invoice writes that bill and settle it, never by a wallet transaction ([revenue and balances](revenue.md)). A paid grant's money is recognised on read as its amount moves.

## Concepts

- **Wallet**: a `wallets` row per customer and currency or unit: `balance`, its grants' remaining amounts (`CHECK (balance >= 0)`), `overdraft` (always `0` for registry currencies via `wallets_overdraft_unit_check`; for merchant units, bounded async overrun above `balance` carried until settled by future unit grants), `opened_at` (the anchor of anniversary usage periods), its low-balance alerts and when its usage next posts.
- **Grant**: a `wallet_grants` row: `amount` in its `currency` (either a registry ISO currency for closed-loop billing credits, or one of the merchant's own units from `settings.currencies`; a grant lives in one wallet), `priority` (0 to 255, lowest spent first), `effective_at`, `expires_at` (NULL never lapses), `voided_at`, its `funding_source` (`purchase`, `grant`, `promotion`, `import`) and `unit_scale`, the scale its amounts were written at.
- **Spending order**: priority, then the soonest expiry (none last), then the oldest. A creator writes the priority: 1 for a free grant and 2 for a paid one by default, so free credit is spent before paid; a staff grant may set its own (`billing.CreateWalletGrantParams.Priority`). `ledger.Book.SpendInto` is the one spending path, and every read that projects spending uses the same order (`ListSpendableWalletGrants`, `wallet_grants_live_idx`).
- **Remaining**: the grant's amount plus its transactions. `ledger.Book.Post` moves it with each spend, expiry or refund that names the grant; it only falls, and `wallet_grants_remaining_check` keeps it between zero and `amount`. `emptied_at` is set when nothing is left.
- **Ending balance**: each transaction's `ending_balance` is the wallet's balance after it, written under the customer's lock; the next starts from it, and `Post` refuses a move that would leave the wallet elsewhere.
- **Face and paid**: `amount` is the face in the grant's currency; `paid_amount` and `paid_currency` are what was paid for it, always in a registry currency (`wallet_grants_paid_currency_registry_check`), 0 and NULL for a free grant. Face and paid need not match: a product sold for $80 may grant $100 of closed-loop USD billing credit. `payment_id` and `invoice_line_id` name what bought it.
- **Rate and grant money**: a paid grant's face is worth its `paid_amount` pro rata: n left are worth `paid - floor(paid × (amount - n) ÷ amount)` (`ledger.Worth`), so the last unit carries the remainder; what is left is the credit liability, `balance`'s `deferred_revenue_credit`.
- **Available**: `max(balance - overdraft - pending_amount - accrued_amount, 0)` (`ledger.ReadUnposted`, `billing.Wallet.AvailableAmount`) — never negative. A spend outside the gates (an invoice paid from a merchant-unit wallet) also leaves what live gates hold (`MoneyService.WalletAvailable`). Timed expiry posts lapsed grants; spending skips them as soon as they lapse.
- **Receivable**: a `receivables` row per customer and registry currency (never a unit): `amount_due` (`CHECK (amount_due >= 0)`), the sum of `total - amount_paid` over its draft, open and uncollectible usage invoices; `estimated_unbilled_due`, `max(pending_amount + accrued_amount - balance, 0)` (unposted usage and accrual expected to spill into arrears beyond live billing credits); `billing_mode`, `credit_limit`, optional per-customer overrides (`usage_collection_threshold`, `delinquency_grace_days`, `delinquency_floor`), the arrears billing schedule (`usage_billing_anchor`, `usage_next_bill_at`, `usage_period_starts_at`, `usage_minimum_invoice_amount`, `usage_due_at`), and its amount-due alert (`due_alert_amount`, `due_alerted_at`).
- **Grant state** (`billing.WalletGrantState`), in precedence order: `refunded` when settled payment reversals took all of it, `voided`, `expired` after lapse, `spent` when none remains, `scheduled` before it is effective, and `active`. `refunded_amount` counts settled refunds and chargebacks.

## How it works

### Funding

- **Staff**: `Service.CreateWalletGrants` validates 1 to `billing.MaxBatchItems` items in either a registry currency (closed-loop billing credit) or a declared merchant unit and calls `MoneyService.DepositBatch`: one transaction, wallets locked in (customer, currency) order. An item's `funding_source` (`billing.WalletGrantFunding`) is `grant` (the default), `promotion` or `import`; its invoker is at most 512 bytes. `depositTx` takes the customer lock and answers a known `source_id` (`wallet_grants_customer_id_source_id_key`) with the same amount, currency, expiry and, when the retry names them, funding source and priority as `Replayed`; other terms are `idempotency_key_reused`. Otherwise `ledger.Book.Issue` records the grant with its `deposit` at (`deposit`, `grant`, grant id). For a merchant unit with an open `overdraft`, `Issue` immediately settles up to `overdraft` from the newly issued live grant via an `overdraft_settle` spend transaction (`ReduceWalletOverdraft`).
- **Purchase**: a paid invoice line carrying its product's `credit_grant` reaches `fundPurchasedCredit` in the settlement transaction (`fundCreditLine`). Credit packs are strictly purchased via PSP payment (never paid with existing billing credits or merchant units). It checks the payment succeeded in a registry currency matching the line, keeps one grant per payment (`wallet_grants_payment_id_key`) and records it `purchase`. An invoice buys at most one credit product.
- **Overpayment**: a settlement larger than what a usage invoice has due never takes `amount_due` below zero, and what it brings beyond is never credit: grants expire and are deferred revenue, cash overpaid is the payer's. It is refunded through the payment's rail (`intents.RefundOverpayment`, refund reason `overpayment`, once per payment); a payment no rail refunds (a recorded remittance, Solana) is a `charge.unexpected` incident item for staff to refund. The sites: a remittance past what is due (`RecordUsageRemittance`) and a won dispute of a usage payment (`ledger.SyncUsageReversals`): each chargeback's reopened debt is its own invoice, payable in cash only (no credit repays it), and its win first takes what it recovered off what is still due (`usage.WriteDownReopened`), then refunds what it recovered beyond that on the payments that paid the invoice in cash (less what support refunded or a chargeback took back of each): a partial win leaves the rest due for a later win or the customer, and a $20 win of a $30 debt with $10 paid refunds nothing and leaves nothing owed. One whose collection was in flight resolves when the collection ends (`ledger.ResolveWonReopened`), and its revenue is dated then. What neither takes, up to what a chargeback of the reopened debt's own payment took back (a serial chargeback), is held (`payments.recovery_held`), no revenue, on a `charge.unexpected` item keyed by the win (subject `recovery_held`) for staff. Each refund no rail can reach is its own incident item, keyed by payment and source. A reopened debt staff voided was never paid, and a payment of it support refunded is the customer's already: what a win recovered of either is the merchant's recovery, revenue again, and nothing is held. Each refund is keyed by what brought it (the payment's settlement, or the won dispute), so a payment's later disputes refund their own. The `overpayment` reason is OpenRails' own: a staff refund naming it is refused. A card collection and a payment observed at NMI charge what is due rounded up to the rail's minor unit: that rounding, below what any rail refunds, stays with the charge. Each usage payment records what it settled (`payments.receivable_change`).
- **Deposit**: every grant is inserted with one `deposit` of its whole amount, in the same transaction; a unit's first grant reads its scale from the merchant's declaration under `ledger.UnitsLock`, while a registry currency uses its fixed ISO scale. Credits sold are what paid grants cost as each was made.
- **Catalog**: a product's `credit_grant` may be in a registry ISO currency (closed-loop billing credits) or in one of the merchant's own units (`models.AcceptCreditGrant`, `ledger.UnitScaleOf`). A fixed pack names its `amount` (e.g. `100 USD` or `500 CREDITS`), and any real-currency price of the product buys it. A top-up (`from_payment: true`) in a registry currency grants 1:1 with the payment amount in that currency (and forbids `unit_price`); a top-up in a merchant unit requires `unit_price` (one unit's price in a real currency) and grants what was paid divided by `unit_price`, rounded down at the unit's scale. Recurring prices never carry a `credit_grant`.

### Spending and what is owed

- A gate decides a request against available capacity: in a registry currency, live closed-loop billing credits (`balance`) plus remaining arrears headroom (`credit_limit - amount_due`), less unposted usage, running-charge accrual, and live gate holds; in a merchant unit, `balance - overdraft` less unposted usage, accrual, and holds. A hold moves no money. A usage sync takes its usage into the event store, whose running total less what posted is pending, priced, until it posts (OR-J22-S01).
- A posting (`postUsageTx`, of usage and running charges together) adds its lines to the period's draft usage invoice and runs `spendBalanceThenOwedTx` once for what it takes:
  - **Registry currencies**: live closed-loop billing credit grants are drawn first in spending order (`ledger.Book.Spend`, one `spend` per grant naming the invoice), reducing what the customer owes on the invoice; any remainder beyond live credits spills onto the receivable (`usage.AddDraftAmounts`), which moves `amount_due` in the same transaction. A posting is never re-gated: beyond the wallet it is due even without a credit line. When a period's price drops (`net < 0`), draft due falls first, then credit paid on the draft is restored (`ledger.Book.GiveBack`), then issued usage invoices are written down, cash-settled usage payments are refunded on rail, and finally previously credit-paid usage (`SumCustomerUsageCreditSpent`) is restored via `GiveBack`.
  - **Merchant units**: a unit is never owed (`receivables_currency_registry_check`). A posting draws live grants first; any bounded async overrun beyond live grants increments `wallets.overdraft` (`AddWalletOverdraft`) so future grants settle the overrun automatically (`overdraft_settle`). A period whose price drops in a unit reduces `wallets.overdraft` before restoring grants via `GiveBack`. A posting reads the event store's totals, so while it is out of reach the posting waits and is retried (OR-J48-S20).
- Usage invoices carry `metered:<meter>`, `running_charge`, `chargeback`, or `price_drop` lines.
- Every write that changes what a usage invoice has due moves the receivable with it, in its transaction: `usage.AddDraftAmounts` (a posting, failed usage's charge included, a chargeback's reopened line), `usage.Pay` (a collection, a remittance, an observed payment, a repayment, a won dispute), `usage.WriteDownIssued` (a price drop off an issued invoice, a negative `price_drop` line), `usage.WriteDownReopened` (a won dispute off a reopened debt's `chargeback` line) and `usage.VoidInvoice` (the write-off). Each is once-only by the write that calls it: a collection's payment row and its claim, a remittance's transaction id, an observed payment's provider transaction, a repayment's spend at (`deposit`, `grant`, grant id:invoice), a posting's positions, and a usage payment's reversal by `payments.receivable_change`, written once.
- A wallet's units never pay what is owed in a real currency. A won dispute refunds what was paid on its reopened debt in cash and takes the rest of what it recovered off what is still due, no wallet movement.
- A spend's money is recognised on read at the grant's rate ([revenue and balances](revenue.md)). A gift's spend is no revenue.
- A deposit posts nothing and reads no pending usage, so it needs no event store (OR-J24-S48): pending usage and running charges post at the end of their pricing period, or first when grants are drawn or retired. Before a grant is expired or refunded, or an invoice is paid from a merchant-unit wallet, the usage and the running charges that accrued while it lived post first, into the period's usage invoice (`SettleRunningCharges`, through the usage ledger the runtime binds, `db.UsageLedger`); an expiry posts through the lapse, then expires the grant, so usage after it never keeps the grant from what came before (OR-J22-S03, OR-J24-S61, OR-J24-S102).
- An invoice in a merchant's unit draws its grants the same way, one `spend` per grant naming the invoice (`invoices`' `payFromBalance`, `SpendInto`), from what the wallet holds less what live gates hold (OR-J48-S21): the line earns its grants' money, per currency they were paid in, over its service.

### Lapse

A grant with `expires_at` schedules a balance deadline. The credit-expiry phase of the hourly billing pass retries remaining due grants. Spending stops at `expires_at` because the grant query excludes it; the balance holds the grant until its expiry posts (OR-J22-S50, OR-J04-S44). `ledger.Book.ExpireLapsedBy` then posts the remainder as `expire` at (`credit_expire`, `credit_expiry`, grant id), after settling what accrued up to the lapse; a paid grant's money left is breakage, on read. Callers include the balance deadline (`MoneyService.CheckBalanceDeadline`), the period-end posting, an invoice paid from the balance, a reversal and a released refund (`MarkFailed`). The posting before a lapse adds the usage before it to the period's draft usage invoice, drawing the lapsing grant (OR-J24-S102).

### Refunds and chargebacks

Settling a refund or chargeback derives the purchased face from the credit line's immutable terms and the cumulative settled cash: a refund of the unspent rest returns its paid value, $40 for the $50 left of $100 bought for $80 (OR-J40-S71). The difference of the rounded entitlements before and after this reversal caps its adjustment. `ledger.Book.AdjustDown` posts usage and expires lapsed grants before withdrawing live amounts. A wallet is one balance: it draws the original grant first, then the customer's other live grants in its denomination, paid or not, in spending order, and never below zero. It runs once, in the transaction that settles or links the reversal, so a replay cannot debit credits added later; what it withdrew is the `refund` wallet transactions naming the reversal.

On read, the reversal's cash comes out of the money of the face its adjustment withdrew from the purchase's own grant first; amounts withdrawn from other grants are breakage, and the cash beyond, for credit already spent, is contra revenue. A refused refund leaves the credit available. A won dispute recovers the money and any affected schedule funding. A merchant can issue an ordinary grant to compensate a customer.

### Balance and amount-due alerts

Go checks the available balance at the end of the transaction that changes it; where the customer has usage not yet posted, whose pending amount is the event store's, by the `openrails.usage_balances` job that transaction queues, which the replica's check runs and deletes once it has committed (a usage sync's after it answers), so no commit reads the store and a crash after it loses nothing. A balance is low at or under the customer's override, the merchant's currency default, or no line when neither is configured. It is depleted at zero capacity. The transaction opens the alert and records the host and customer events together. Funding that restores capacity re-arms the relevant alert.

The credit expiry pass selects due grants by their own expiry times and posts what remains. A depletion caused by that posting records the reason `expired`. Running charges schedule a check at an exact projected crossing. The worker reads the current balance at that instant.

What is owed is stored, so its alert is judged in the transaction that moves it (`MoneyService.tellDueAlert`): a receivable is high at or over the customer's own line (`receivables.due_alert_amount`, `billing.AmountDueLine` in customer settings), else the merchant's (`settings.balance_notices.due_amounts`), else none; 0 is none. Crossing it records `receivable.high` (`billing.ReceivableHostEvent`) and the `receivable_high` customer notice together, once per crossing (`due_alerted_at`); it re-arms once what is owed is back under the line or the line changes, and a changed default line re-checks the receivables that inherit it (`FollowDefaultDueLines`, OR-J25-S304).

## Interfaces

- Go: `Customers.Credit`, `Customers.Get` (`billing.Wallet` per currency, with its `billing.Receivable`); HTTP: `GET /v1/admin/wallet-grants`, `GET /v1/admin/wallet-grants/{id}`, `GET /v1/admin/customers/{customer_id}/wallet`, `GET /v1/admin/customers/{customer_id}/wallet/transactions`; spending through a gate's usage (`POST /v1/app/usage/sync`) and running charges.
- HTTP: `POST /v1/admin/wallet-grants` (`merchant:customer:manage`); `GET /v1/admin/wallet-grants`,
  `GET /v1/admin/wallet-grants/{id}` (`merchant:customer:read`); the customer's
  `GET /v1/me/wallet/transactions` and `PUT /v1/me/low-balance-lines/{currency}`;
  `POST /v1/app/usage/sync` (`merchant:usage:manage`).
- Catalog: a product's `credit_grant` (`catalog.CreditGrantSpec`: its `amount` in a registry ISO
  currency or merchant unit, or `currency` + `from_payment` (+ `unit_price` for merchant units);
  `expires_after_days`); a price's `customer_amount`.
- Events: `balance.low`, `balance.depleted` (`billing.BalanceHostEvent`), `receivable.high` (`billing.ReceivableHostEvent`).
- Error codes: `wallet_grant_not_found`, `currency_unsupported`, `idempotency_key_reused`,
  `invalid_param`.
- Docs: [credits](../client.md#credits),
  [merchant operations](../client.md#credits).

## Guarantees

### 1. Exactly-once provider calls
Does not apply: credits call no provider; checkout charges a pack and refunds return it, and grants move inside their transactions.

### 2. Agreement with providers
A purchased grant is funded in the successful payment's transaction. `syncReversals` adjusts units when the refund or chargeback settles, using the same payment record and commit as the reversal. Pending and failed refund records have no unit movements.

Checks:
- OR-J22-S07 checks that a late refund posts usage first, then withdraws available credit.
- OR-J22-S51 and S52 check that a refused refund leaves credits alone through expiry.
- OR-J40-S42 checks that replay of a zero adjustment leaves a later purchase whole.
- OR-J46-S28 and S30 check that a chargeback's shortfall comes out of credit bought with another card, soonest expiry first, and stops at zero.

### 3. Exact money
Grants and spends are `int64` native units in one currency; a purchased grant is in
its payment's currency, or in a merchant's unit its payment bought. Proportional face uses `big.Int`:
withdrawals take the difference of cumulative rounded shares, so partial
reversals sum to the full one. Deposits and purchases refuse to
overflow the balance; `fundCreditLine` refuses an amount that overflows with
quantity.

Checks:
- `adjustPurchasedUnits` uses the difference of the cumulative rounded credit amounts after and before settlement.
- A grant's money is read as `ledger.Worth` of its units left, never by a per-spend rate, so rounding never drifts and the last unit releases the remainder (OR-J40-S10); `balance-audit` and the restore check (`check_billing_restore_balances`) compare each grant's `remaining` and each wallet with their transactions and their last ending balance, each receivable with its usage invoices, and each usage line's `amount` with its `usage_line_postings`.

### 4. Access control and tenant isolation
Staff routes need `merchant:customer:read` or `manage`, usage syncs `merchant:usage:manage`; a customer reads its own wallet and sets its own line (`selfAccountCustomer`). `wallet_grants` keys on `(merchant_id, id)` with composite foreign keys to `customers`, `payments`, `products` and `invoice_lines`; `wallet_transactions.grant_id` references it with the customer and unit. `wallets` and `receivables` key on (merchant, customer, currency).

Checks:
- Each query in `internal/db/queries/wallet_grants.sql`, `wallets.sql`, `receivables.sql` and `purchased_credits.sql` filters `merchant_id`, but for the due-work probes marked `CROSS-MERCHANT`.
- `GET /v1/admin/wallet-grants/{id}` resolves a grant by merchant and id, so another merchant's id is
  `wallet_grant_not_found`.
- OR-J22-S01 reads the customer through another merchant and sees nothing.

### 5. Contracts match the code
The methods, `billing.WalletGrant`, `WalletGrantState`, `CreateWalletGrantParams`,
`Wallet`, `Receivable`, `WalletTransaction` and the routes are in `api/go.txt` and `api/openapi.json`; the tables
are in `api/schema.txt`. The in-process client calls the same routes as the remote
one.

Checks:
- `go -C tools run ./contracts` verifies the generated credit API and schema.
- OR-J22-S62 verifies the current staff grant and read routes and the removal of the manual grant actions.

### 6. Data lifecycle
`wallet_grants`, `wallet_transactions` and `invoices` are permanent. `usage_totals` are deleted two days after their period is last read (`retention.UsageTotals`). Low-balance thresholds live on `customers`, which is state alongside `wallets` and `receivables`.

Checks:
- Those classes are in `internal/retention/tables.go` and the table comments.
- `wallet_grants`' `remaining` only falls.
- A restore proves at commit each grant's `remaining` and each wallet against the restored transactions and the last ending balance, and each receivable against its usage invoices (`check_billing_restore_balances`). Export and restore use the same fresh RC schema. Archives containing the retired manual grant fields or event table fail validation. Import credits through current grants or purchases and record provider reversals against the original payment.

### 7. Work scales with activity
The credit expiry pass uses `wallet_grants_expiry_due_idx`; daily usage postings use `usage_accounts_post_due_at_idx`. Running accrual schedules checks only for affected balances. A wallet read reads its `wallets` and `receivables` rows, its pending amounts and its running charges' rows. Grant reads are per customer and currency, and read a grant's columns, not its transactions: exhausted grants leave `wallet_grants_live_idx`.

Checks:
- `ListDueCreditExpiries` and `ListDueUsagePostings` filter on the due instant and page in key order.

### 8. Abuse protection
Customer credit purchases use checkout sessions and pass the purchase rate limit and card-testing checks. `middleware.AdminOperationGrant` meters each invoker by item: `billing.MaxBatchItems` (100) a minute, one full batch, shared by `Customers.Update`, `POST /v1/admin/customers/{customer_id}/allowance-refills`, `Customers.Credit` and `Access.Grant`; going over locks the invoker out for an hour. An application acting as itself is not metered. Usage syncs are server-to-server; they, the customer's wallet reads and its low-balance line are in no bucket.

Checks:
- `POST /v1/admin/wallet-grants` carries `Limit: middleware.AdminOperationGrant` in
  `internal/http/routes/credits.go`.
- Only staff grant credits through the admin route.

### 9. Destructive-action safeguards
Staff refunds run through `destructive.Refund`. A settled cash debit posts the matching credit adjustment under the customer lock and records its units once on the payment.

## Tests

- J22: OR-J22-S01 pending usage posted at the day's end (`TestCredits`); OR-J22-S03, OR-J22-S06,
  OR-J22-S50 usage before a lapse, the lapse and a view after it (`TestCreditExpiry`);
  OR-J22-S04 atomic batches (`TestCreditAtomicity`) and OR-J22-S302 replay
  (`TestLedgerMaintenance`);
  OR-J22-S07 to S09 and S51 refunds, chargebacks and won disputes of a mixed
  invoice, S52 a refund refused after the lapse, S55 a refused arrears refund
  still lapses, S56 a refund after expiry settles entirely in cash, and S57 a partial arrears refund leaves the remaining units to expire (`TestMixedInvoiceCreditRefunds`);
  OR-J22-S62 manual grant actions are absent and grants stay readable (`TestCreditLifecycleSurface`);
  OR-J22-S54 an already-expired or overflowing grant is refused (`TestCredits`);
  OR-J22-S59 packs sell, read and move by archive (`TestCreditBooksEdges`).
- J48 (merchant units): OR-J48-S01 packs at their own rates, S02 the same units bought in EUR, S03 a plan allowance and a gift, S04 a unit-priced product paid from the wallet, S05 usage by metered price soonest-expiring grant first and never owed, S06 expiry, S07 refund by grant, S08 a gate decides on the unit balance and an overrun posts to `wallets.overdraft` and settles against future grants, S09 a pack's reversals in the order they settle, S10 a price fall reduces overdraft first, S20 a posting waits when the event store is out of reach, S11 a usage sync takes usage in a declared unit only, S12 the first balance in a unit takes the units lock, S13 a unit-priced invoice's revenue per paid currency, recorded once and moved by an archive, S14 a pack's chargeback taking its spent units' money as contra and its won dispute giving it back, S15 a line paid with given units earning nothing, S16 a unit line earning its spends' grant money, S17 a refund at the provider, S18 a chargeback of a pack that paid usage and a pass, S19 a chargeback of one currency's pack (`TestMerchantUnits`); OR-J48-S21 a live gate hold keeps its units from an invoice paid from the wallet (`TestWallets`).
- OR-J22-S10 a grant's view equals its wallet transactions through spend, expiry, refund and recovery, and `balance-audit` names grant drift; OR-J22-S11 a refunded pack raises no refunded-source grant incident; OR-J22-S13 two lapsed grants expire only what each still holds; OR-J22-S63 a chargeback of a lapsed grant and its won dispute reconcile expired and refunded units; OR-J26-S62 a fractional-cent usage invoice's rounding is no grant (`TestWalletGrantCounters`).
- OR-J40-S10 a $50 pack of 55 credits is worth exactly $10 for 11 credits and the remainder with its last; OR-J40-S11 expiry; OR-J40-S12 what a merchant-unit wallet cannot pay posts to `wallets.overdraft`, never owed as money, and settles automatically against future grants; OR-J40-S13 refunds of spent and unspent credit and a won dispute (`TestCreditBooks`).
- OR-J22-S64 to S66: a wallet is its grants and transactions, each ending at the running balance, concurrent movements commit in lock order, and a unit's scale is its grants' (`TestBalance`).
- `TestWallets`: OR-J22-S303 free grants before paid ones whatever their expiry; OR-J22-S304 ending balances through concurrent writes; OR-J40-S69 a settlement past what is due leaves nothing owed, never less; OR-J40-S70 an overpayment is refunded through the payment's rail and nothing is granted; OR-J40-S72 a remittance's overpayment is recorded for staff, nothing granted; OR-J40-S71 credit bought below face earns and refunds what was paid pro rata; OR-J40-S73 to S88 won disputes of usage payments: each chargeback's reopened debt is its own invoice, payable in cash only, written down before anything is refunded, refunded only where paid in cash and not already refunded, once per payment, a partial win taking off only what it covered, a win during a collection resolving when it settles or declines, dated then, a void or a support refund leaving the win the merchant's, and only what a serial chargeback took held for staff; S75 a staff refund naming `overpayment` is refused; S76 a line grown across months dates each part; OR-J25-S304 the amount-due alert once per crossing; OR-J25-S305 and S306 a running charge's capacity is admission's.
- Also: OR-J24-S22 and OR-J04-S44 (a lapsed grant is never drawn); OR-J23-S14 and OR-J23-S69 to S73
  (an open ticket holds the balance and its windows, and moves no money); OR-J24-S71 (usage past
  the balance posts owed); OR-J25-S37, OR-J25-S40 to S42 (balance alerts); OR-J25-S47 to S49 (low amounts and exact running-charge crossings);
  OR-J34-S01 to S04 (access revocation ceilings).
- No Go package test covers this system; `sqlc vet` prepares its queries.

Gaps:
- No scenario buys a customer-chosen deposit (`customer_amount`, `from_payment`).
- Credit refunds are tested only on Stripe; no NMI-funded grant is reversed.
