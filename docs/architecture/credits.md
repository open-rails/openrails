# Wallets and receivables

A customer holds a wallet per currency or merchant unit and owes through a receivable per registry currency. A wallet is a set of wallet grants: staff grants, credit packs and deposits a customer buys, and the credit a recurring plan delivers each paid cycle. Usage and running charges spend the grants in priority order; a grant expires at its deadline. Each grant is a `credit_grants` row; every movement of its amount is a `credit_transactions` row naming it in `grant_id`, carrying the balance after it, and the customer's `credit_balances` row moves with it. What the customer owes is its usage invoices' due: `receivables.amount_due`, moved by the usage invoice writes that bill and settle it, never by a wallet transaction ([revenue and balances](revenue.md)). A paid grant's money is recognised on read as its amount moves. Credit, in a currency or a unit, is a closed-loop offset against the merchant's own charges: never withdrawn as cash or transferred.

## Concepts

- **Wallet**: a `credit_balances` row per customer and currency or unit: `balance`, its grants' remaining amounts (`CHECK (balance >= 0)`), `overdraft`, what a unit's usage took beyond its grants (0 in a currency), `opened_at` (the anchor of anniversary usage periods) and its low-balance alerts.
- **Grant**: a `credit_grants` row: `amount` in its `currency` (a registry currency, or one of the merchant's own units: `settings.currencies`; a grant is in one wallet), `priority` (0 to 255, lowest spent first), `effective_at`, `expires_at` (NULL never lapses), `voided_at`, its `funding_source` (`purchase`, `recurring`, `grant`, `promotion`, `import`) and `unit_scale`, the scale its amounts were written at.
- **Spending order**: priority, then the soonest expiry (none last), then the oldest. A creator writes the priority: 1 for a free grant and 2 for a paid one by default, so free credit is spent before paid; a staff grant may set its own (`billing.CreateCreditGrantParams.Priority`). `ledger.Book.SpendInto` is the one spending path, and every read that projects spending uses the same order (`ListSpendableWalletGrants`, `wallet_grants_live_idx`).
- **Remaining**: the grant's amount plus its transactions. `ledger.Book.Post` moves it with each spend, expiry or refund that names the grant; it only falls, and `wallet_grants_remaining_check` keeps it between zero and `amount`. `emptied_at` is set when nothing is left.
- **Ending balance**: each transaction's `ending_balance` is the wallet's balance after it, written under the customer's lock; the next starts from it, and `Post` refuses a move that would leave the wallet elsewhere.
- **Face and paid**: `amount` is the face in the grant's currency; `paid_amount` and `paid_currency` are what was paid for it, always in a registry currency (`wallet_grants_paid_currency_registry_check`), 0 and NULL for a free grant. Face and paid need not match: a product sold for $80 may grant $100 of credit. `payment_id` and `invoice_line_id` name what bought it;
- **Rate and grant money**: a paid grant's face is worth its `paid_amount` pro rata: n left are worth `paid - floor(paid × (amount - n) ÷ amount)` (`ledger.Worth`), so the last unit carries the remainder; what is left is the credit liability, `balance`'s `deferred_revenue_credit`.
- **Available**: the balance less its overdraft, pending usage and running-charge accrual (`ledger.ReadUnposted`, `billing.CreditBalance.AvailableAmount`). A spend outside the gates (an invoice paid from the wallet) also leaves what live gates hold (`MoneyService.WalletAvailable`). Timed expiry posts lapsed grants; spending skips them as soon as they lapse.
- **Receivable**: a `receivables` row per customer and registry currency (never a unit): `amount_due` (`CHECK (amount_due >= 0)`), the sum of `total - amount_paid` over its draft, open and uncollectible usage invoices; `billing_mode`, `credit_limit`, the arrears billing schedule (`usage_billing_anchor`, `usage_next_bill_at`, `usage_period_starts_at`, `usage_minimum_invoice_amount`, `usage_due_at`) and its amount-due alert (`due_alert_amount`, `due_alerted_at`).
- **Grant status** (`billing.CreditGrantStatus`), in precedence order: `refunded` when settled payment reversals took all of it, `voided`, `expired` after lapse, `spent` when none remains, `scheduled` before it is effective, and `active`. `refunded_amount` counts settled refunds and chargebacks.

## How it works

### Funding

- **Staff**: `Service.CreateWalletGrants` validates 1 to `billing.MaxBatchItems` items and calls `MoneyService.DepositBatch`: one transaction, wallets locked in (customer, currency) order. An item's `funding_source` (`billing.CreditGrantFunding`) is `grant` (the default), `promotion` or `import`; its invoker is at most 512 bytes. `depositTx` takes the customer lock and answers a known `source_id` (`credit_grants_customer_id_source_id_key`) with the same amount, currency, expiry and, when the retry names them, funding source and priority as `Replayed`; other terms are `idempotency_key_reused`. Otherwise `ledger.Book.Issue` records the grant with its `deposit` at (`deposit`, `grant`, grant id).
- **Purchase**: a paid invoice line carrying its product's `credit_grant` reaches `fundPurchasedCredit` in the settlement transaction (`fundCreditLine`). It checks the payment succeeded in the grant's currency and matches its line, keeps one grant per payment (`wallet_grants_payment_id_key`) and records it `purchase` or, for a recurring price's line, `recurring`. Only the paid part repays what is due. An invoice buys at most one credit product. Prepaid credit never pays for credit: a checkout or renewal whose lines buy a `credit_grant` draws none, and the card pays it whole.
- **Overpayment**: a settlement larger than what a usage invoice has due never takes `amount_due` below zero, and what it brings beyond is never credit: grants expire and are deferred revenue, cash overpaid is the payer's. It is refunded through the payment's rail (`intents.RefundOverpayment`, refund reason `overpayment`, once per payment); a payment no rail refunds (a recorded remittance, Solana) is a `charge.unexpected` incident item for staff to refund. The sites: a remittance past what is due (`RecordUsageRemittance`) and a won dispute of a usage payment (`ledger.SyncUsageReversals`): each chargeback's reopened debt is its own invoice, payable in cash only (no credit repays it), and its win first takes what it recovered off what is still due (`usage.WriteDownReopened`), then refunds what it recovered beyond that on the payments that paid the invoice in cash (less what support refunded or a chargeback took back of each): a partial win leaves the rest due for a later win or the customer, and a $20 win of a $30 debt with $10 paid refunds nothing and leaves nothing owed. One whose collection was in flight resolves when the collection ends (`ledger.ResolveWonReopened`), and its revenue is dated then. What neither takes, up to what a chargeback of the reopened debt's own payment took back (a serial chargeback), is held (`payments.recovery_held`), no revenue, on a `charge.unexpected` item keyed by the win (subject `recovery_held`) for staff. Each refund no rail can reach is its own incident item, keyed by payment and source. A reopened debt staff voided was never paid, and a payment of it support refunded is the customer's already: what a win recovered of either is the merchant's recovery, revenue again, and nothing is held. Each refund is keyed by what brought it (the payment's settlement, or the won dispute), so a payment's later disputes refund their own. The `overpayment` reason is OpenRails' own: a staff refund naming it is refused. A card collection and a payment observed at NMI charge what is due rounded up to the rail's minor unit: that rounding, below what any rail refunds, stays with the charge. Each usage payment records what it settled (`payments.receivable_change`).
- **Deposit**: every grant is inserted with one `deposit` of its whole amount, in the same transaction; a unit's first grant reads its scale from the merchant's declaration under `ledger.UnitsLock`. Credits sold are what paid grants cost as each was made.
- **Merchant units**: a `credit_grant` in one of the merchant's units names its amount, and any price of the product buys it (`models.AcceptCreditGrant`); `Fund` takes a payment in another currency for it. Its money is in that currency; nothing is owed in a unit, so it repays nothing.
- **Recurring**: each paid renewal of an engine-owned recurring credit price funds the invoice line's frozen promise (`internal/modules/invoices/renewal.go`), recording `funding_source = 'recurring'` with `expires_at = paid_at + expires_after_days` independent of the billing cycle. Unlike a resetting credit allowance (which issues free per-customer fixed-window grants that lapse at window end), recurring `credit_grant` lots are paid lots that stack FIFO across cycles, survive cancellation until expiry, and reverse individually on cycle refund ([credits](../client.md#credits), OR-J22-S05). A price migration that would cut the credit a subscriber accepted takes the notice a price rise takes ([catalog](catalog.md), OR-J22-S309).
- **Catalog**: a product's `credit_grant` is in a registry currency or one of the merchant's units. A pack names its `amount` (for a one-off or recurring price); credit in a currency is sold in it, never across an exchange. A top-up (`from_payment`) only applies to one-off deposit prices and grants what was paid: in a currency the payment itself, in a unit what was paid divided by its `unit_price`, one unit's price in a real currency, rounded down at the unit's scale (`models.AcceptCreditGrant`, `ledger.UnitScaleOf`). Resetting per-window credit is declared separately as a credit allowance (OR-J05-S40, S42, OR-J22-S05, OR-J22-S305 to S308, OR-J48-S22).

### Spending and what is owed

- A gate decides a request against available (the balance less what is spent for sure and what other gates' usage holds claim) less what it holds itself; a hold moves no money. A usage sync takes its usage into the event store, whose running total less what posted is pending, priced, until it posts (OR-J22-S01).
- A posting (`postUsageTx`, of usage and running charges together) adds its lines to the period's draft usage invoice and runs `spendBalanceThenOwedTx` once for what it takes: the wallet first, capped at what the spendable grants hold, `ledger.Book.Spend` drawing them in spending order, one `spend` per grant naming the invoice; the rest is due on the invoice (`usage.AddDraftAmounts`), which moves `amount_due` in the same statement's transaction, or in a unit, never owed, the wallet's `overdraft`. A posting is never re-gated: beyond the wallet it is due even without a credit line (OR-J48-S24, OR-J23-S173).
- A period whose price fell gives back what paid its lines. In a currency its fall splits in the proportion credit and cash paid them (`invoice_lines.credit`, less what earlier falls gave back as credit): the credit share pays first what the posting's other periods added, and the rest comes back as credit from the grants that paid the fallen periods' invoices (then those drawn since the earliest fallen period began), newest draw first, as new grants lapsing with those they came from (`ledger.Book.GiveBack`, a positive `spend`); what a lapsed grant paid is recorded as a grant given back and expired at once (`ledger.Book.GiveBackLapsed`), so no later fall takes it again, and what no draw explains never lapses. The cash share comes off what the draft has due, then off what earlier issued invoices still have due, then is refunded on the payments that paid the customer's usage; beyond those, a `charge.unexpected` item for staff (OR-J24-S197, S198, S239, S241 to S243). Credit is never refunded as cash, nor cash given back as credit. In a unit a net fall pays back the overdraft first, then comes back as credit the same way (OR-J48-S10, OR-J23-S151, S156). Usage given back is worth what the grant its credit first came from was (its `source_id` names it): a gift's is worth nothing.
- A fiat checkout quotes available credit when it opens. Payment admission locks the customer and draws credit with the confirmed amount due. If the balance changes the amount, the pay request returns `total_changed` with the refreshed checkout. A one-off fully funded by credit is confirmed through `/pay` with an empty `payment` object, zero `expected_total`, and an `Idempotency-Key`. Credit purchases exclude wallet draw.
- A payment whose outcome is unknown keeps its allocation. A verified decline or cancellation gives credit back once. If a late charge fulfills nothing, the allocation comes back once the charge is fully refunded. Each returned amount is a new grant of the original kind with the original expiry. A return from an already lapsed grant is recorded and expired together (`ledger.Book.GiveBackDrawn`).
- Usage invoices carry `metered:<meter>`, `usage_session`, `chargeback` or `price_drop` lines; an earlier build's `units:<unit>` lines were units bought on account (no usage revenue at face: the grant they bought earns as it is spent), and its `forgiven` lines what a merchant's unit forgave.
- Every write that changes what a usage invoice has due moves the receivable with it, in its transaction: `usage.AddDraftAmounts` (a posting, a chargeback's reopened line), `usage.Pay` (a collection, a remittance, an observed payment, a repayment, a won dispute), `usage.WriteDownIssued` (a price drop off an issued invoice, a negative `price_drop` line), `usage.WriteDownReopened` (a won dispute off a reopened debt's `chargeback` line) and `usage.VoidInvoice` (the write-off). Each is once-only by the write that calls it: a collection's payment row and its claim, a remittance's transaction id, an observed payment's provider transaction, a repayment's spend at (`deposit`, `grant`, grant id:invoice), a posting's positions, and a usage payment's reversal by `payments.receivable_change`, written once.
- Credit pays usage as it posts, in its own currency; it never pays what an issued invoice still has due, nor a reopened debt. A won dispute refunds what was paid on its reopened debt in cash and takes the rest of what it recovered off what is still due, no wallet movement.
- A spend's money is recognised on read at the grant's rate ([revenue and balances](revenue.md)). A gift's spend is no revenue.
- A deposit posts nothing and reads no pending usage, so it needs no event store (OR-J24-S48): pending usage and running charges post at the end of their pricing period, or first when grants are drawn or retired. Before a grant is expired or refunded, or an invoice is paid from the wallet, the usage and the running charges that accrued while it lived post first, into the period's usage invoice (`SettleRunningCharges`, through the usage ledger the runtime binds, `db.UsageLedger`); an expiry posts through the lapse, then expires the grant, so usage after it never keeps the grant from what came before (OR-J22-S03, OR-J24-S61, OR-J24-S102).
- A merchant's unit is never owed (`receivables_currency_registry_check`). A gate decides a request in a unit against its wallet alone, refused `insufficient_balance`; it never draws a real currency's credit line (OR-J48-S25). What a unit's grants could not pay when its usage posted is the wallet's `overdraft`: grants live at the posting but not when the usage was drawn (a later window's) pay it at once, and otherwise the next grant effective at once pays it first, in spending order (`ledger.Book.SettleOverdraft`, a `spend` at (`overdraft_settle`, `overdraft`, the posting's or the grant's id)), revenue as it is spent (OR-J48-S08, OR-J40-S12, OR-J48-S26). A posting reads the event store's totals, so while it is out of reach the posting waits and is retried (OR-J48-S20).
- An invoice in a merchant's unit draws its grants the same way, one `spend` per grant naming the invoice (`invoices`' `payFromBalance`, `SpendInto`), from what the wallet holds less what live gates hold (OR-J48-S21): the line earns its grants' money, per currency they were paid in, over its service.

### Lapse

A grant with `expires_at` schedules a balance deadline. The credit-expiry phase of the hourly billing pass retries remaining due grants. Spending stops at `expires_at` because the grant query excludes it; the balance holds the grant until its expiry posts (OR-J22-S50, OR-J04-S44), except a credit allowance's: once its window ends, reads count it only for the usage it still pays, never beside the next window's credit (OR-J23-S184). `ledger.Book.ExpireLapsedBy` then posts the remainder as `expire` at (`credit_expire`, `credit_expiry`, grant id), after settling what accrued up to the lapse; a paid grant's money left is breakage, on read. Callers include the balance deadline (`MoneyService.CheckBalanceDeadline`), the period-end posting, an invoice paid from the balance, a reversal and a released refund (`MarkFailed`). The posting before a lapse adds the usage before it to the period's draft usage invoice, drawing the lapsing grant (OR-J24-S102).

### Refunds and chargebacks

Settling a refund or chargeback derives the purchased face from the credit line's immutable terms and the cumulative settled cash: a refund of the unspent rest returns its paid value, $40 for the $50 left of $100 bought for $80 (OR-J40-S71). The difference of the rounded entitlements before and after this reversal caps its adjustment. `ledger.Book.RefundGrant` posts usage and expires lapsed grants, then withdraws that share from the grant the purchase bought, as far as the grant still holds it: credit already spent stays spent, no other grant is drawn and nothing is owed in the unit. A payment that bought no grant withdraws nothing. It runs once, in the transaction that settles or links the reversal; what it withdrew is the `refund` wallet transaction naming the reversal.

On read, the reversal's cash comes out of the money of the face its adjustment withdrew from the purchase's grant first; the cash beyond, for credit already spent, is contra revenue. A refused refund leaves the credit available. A won dispute recovers the money and any affected schedule funding. A merchant can issue an ordinary grant to compensate a customer.

### Balance and amount-due alerts

Go checks the available balance at the end of the transaction that changes it; where the customer has usage not yet posted, whose pending amount is the event store's, by the `openrails.usage_balances` job that transaction queues, which the replica's check runs and deletes once it has committed (a usage sync's after it answers), so no commit reads the store and a crash after it loses nothing. A balance is low at or under the customer's override, the merchant's currency default, or no line when neither is configured. It is depleted at zero capacity. The transaction opens the alert and records the host and customer events together. Funding that restores capacity re-arms the relevant alert.

The credit expiry pass selects due grants by their own expiry times and posts what remains. A depletion caused by that posting records the reason `expired`. Running charges schedule a check at an exact projected crossing. The worker reads the current balance at that instant.

What is owed is stored, so its alert is judged in the transaction that moves it (`MoneyService.tellDueAlert`): a receivable is high at or over the customer's own line (`receivables.due_alert_amount`, `billing.AmountDueLine` in customer settings), else the merchant's (`settings.balance_notices.due_amounts`), else none; 0 is none. Crossing it records `receivable.high` (`billing.ReceivableHostEvent`) and the `receivable_high` customer notice together, once per crossing (`due_alerted_at`); it re-arms once what is owed is back under the line or the line changes, and a changed default line re-checks the receivables that inherit it (`FollowDefaultDueLines`, OR-J25-S304).

## Interfaces

- Go: `Customers.Credit`, `Customers.Get` (`billing.CreditBalance` per currency, with its `billing.Receivable`); HTTP: `GET /v1/credit-grants`, `GET /v1/credit-grants/{id}`, `GET /v1/customers/{customer_id}/credit-balance`, `GET /v1/customers/{customer_id}/credit-transactions`; spending through a gate's usage (`POST /v1/usage/sync`) and running charges.
- HTTP: `POST /v1/credit-grants` (`merchant:customer:manage`); `GET /v1/credit-grants`,
  `GET /v1/credit-grants/{id}` (`merchant:customer:read`); the customer's
  `GET /v1/me/credit-transactions` and `PUT /v1/me/low-balance-lines/{currency}`;
  `POST /v1/usage/sync` (`merchant:usage:manage`).
- Catalog: a product's `credit_grant` (`catalog.CreditGrantSpec`: its `amount`, which a document writes with its currency or unit, or `currency`, `from_payment` and, in a unit, `unit_price`; `expires_after_days`); a price's `customer_amount`.
- Events: `balance.low`, `balance.depleted` (`billing.BalanceHostEvent`), `receivable.high` (`billing.ReceivableHostEvent`).
- Error codes: `resource_not_found`, `currency_unsupported`, `idempotency_key_reused`,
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
- OR-J40-S89 and OR-J46-S28 check that a refund and a chargeback of a partly spent pack withdraw only what its grant still holds, leaving other packs and gifts whole and nothing owed.

### 3. Exact money
Grants and spends are `int64` native units in one currency; a purchased grant is in
its payment's currency, or in a merchant's unit its payment bought. Proportional face uses `big.Int`:
withdrawals take the difference of cumulative rounded shares, so partial
reversals sum to the full one. Deposits and purchases refuse to
overflow the balance; `fundCreditLine` refuses an amount that overflows with
quantity.

Checks:
- `adjustPurchasedUnits` uses the difference of the cumulative rounded credit amounts after and before settlement.
- OR-J22-S05: $20 a cycle delivers a $25 USD credit lot with a 90-day lifespan; refunding a renewal withdraws only that cycle's lot and returns cash.
- OR-J22-S309: a renewal's lot is withdrawn by its chargeback (a won dispute reissues none) and pro rata by a partial refund after spending; a GOLD lot releases at its rate and lapses to breakage; a migration that cuts credit waits out the notice, and a cut under a live migration is refused.
- A grant's money is read as `ledger.Worth` of its units left, never by a per-spend rate, so rounding never drifts and the last unit releases the remainder (OR-J40-S10); `balance-audit` and the restore check (`check_billing_restore_balances`) compare each grant's `remaining` and each wallet with their transactions and their last ending balance, each receivable with its usage invoices, and each usage line's `amount` with its `usage_line_postings`.

### 4. Access control and tenant isolation
Staff routes need `merchant:customer:read` or `manage`, usage syncs `merchant:usage:manage`; a customer reads its own wallet and sets its own line (`selfAccountCustomer`). `credit_grants` keys on `(merchant_id, id)` with composite foreign keys to `customers`, `payments`, `products` and `invoice_lines`; `credit_transactions.grant_id` references it with the customer and unit. `credit_balances` and `receivables` key on (merchant, customer, currency).

Checks:
- Each query in `internal/db/queries/wallet_grants.sql`, `wallets.sql`, `receivables.sql` and `purchased_credits.sql` filters `merchant_id`, but for the due-work probes marked `CROSS-MERCHANT`.
- `GET /v1/credit-grants/{id}` resolves a grant by merchant and id, so another merchant's id is
  `resource_not_found`.
- OR-J22-S01 reads the customer through another merchant and sees nothing.

### 5. Contracts match the code
The methods, `billing.CreditGrant`, `CreditGrantStatus`, `CreateCreditGrantParams`,
`CreditBalance`, `Receivable`, `CreditTransaction` and the routes are in `api/go.txt` and `api/openapi.json`; the tables
are in `api/schema.txt`. The in-process client calls the same routes as the remote
one.

Checks:
- `go -C tools run ./contracts` verifies the generated credit API and schema.
- OR-J22-S62 verifies the current staff grant and read routes and the removal of the manual grant actions.

### 6. Data lifecycle
`credit_grants`, `credit_transactions` and `invoices` are permanent. `usage_totals` are deleted two days after their period is last read (`retention.UsageTotals`). Low-balance thresholds live on `customers`, which is state alongside `credit_balances` and `receivables`.

Checks:
- Those classes are in `internal/retention/tables.go` and the table comments.
- `credit_grants`' `remaining` only falls.
- A restore proves at commit each grant's `remaining` and each wallet against the restored transactions and the last ending balance, and each receivable against its usage invoices (`check_billing_restore_balances`). Export and restore use the same fresh RC schema. Archives containing the retired manual grant fields or event table fail validation. Import credits through current grants or purchases and record provider reversals against the original payment.

### 7. Work scales with activity
The credit expiry pass uses `credit_grants_expiry_due_idx`; daily usage postings use `usage_accounts_post_due_at_idx`. Running accrual schedules checks only for affected balances. A wallet read reads its `credit_balances` and `receivables` rows, its pending amounts and its running charges' rows. Grant reads are per customer and currency, and read a grant's columns, not its transactions: exhausted grants leave `credit_grants_live_idx`.

Checks:
- `ListDueCreditExpiries` and `ListDueUsagePostings` filter on the due instant and page in key order.

### 8. Abuse protection
Customer credit purchases use checkout sessions and pass the purchase rate limit and card-testing checks. `middleware.AdminOperationGrant` meters each invoker by item: `billing.MaxBatchItems` (100) a minute, one full batch, shared by `Customers.Update`, `POST /v1/customers/{customer_id}/allowance-refills`, `Customers.Credit` and `Entitlements.Grant`; going over locks the invoker out for an hour. An application acting as itself is not metered. Usage syncs are server-to-server; they, the customer's wallet reads and its low-balance line are in no bucket.

Checks:
- `POST /v1/credit-grants` carries `Limit: middleware.AdminOperationGrant` in
  `internal/http/routes/credits.go`.
- Only staff grant credits through the admin route.

### 9. Destructive-action safeguards
Staff refunds run through `destructive.Refund`. A settled cash debit posts the matching credit adjustment under the customer lock and records its units once on the payment.

## Tests

- J22: OR-J22-S01 pending usage posted at the day's end (`TestCredits`); OR-J22-S03, OR-J22-S06,
  OR-J22-S50 usage before a lapse, the lapse and a view after it (`TestCreditExpiry`);
  OR-J22-S04 atomic batches (`TestCreditAtomicity`) and OR-J22-S302 replay
  (`TestLedgerMaintenance`); OR-J22-S05 recurring credit lots (`TestRecurringCredits`) and S309 their reversals, revenue, units and migration notice (`TestRecurringCreditLots`);
  OR-J22-S07 to S09 and S51 refunds, chargebacks and won disputes of a mixed
  invoice, S52 a refund refused after the lapse, S55 a refused arrears refund
  still lapses, S56 a refund after expiry settles entirely in cash, and S57 a partial arrears refund leaves the remaining units to expire (`TestMixedInvoiceCreditRefunds`);
  OR-J22-S62 manual grant actions are absent and grants stay readable (`TestCreditLifecycleSurface`);
  OR-J22-S54 an already-expired or overflowing grant is refused (`TestCredits`);
  OR-J22-S59 packs sell, read and move by archive (`TestCreditBooksEdges`).
- J48 (merchant units): OR-J48-S01 packs at their own rates, S02 the same units bought in EUR, S03 a plan allowance and a gift, S04 a unit-priced product paid from the wallet, S24 dollar credit paying dollar usage first and the rest owed, S25 a unit's usage never drawing a dollar line, S05 usage by metered price soonest-expiring grant first and never owed, S06 expiry, S07 refund by grant, S08 a gate decides on the unit balance and an overrun is the overdraft the next grant settles, S09 a pack's reversals in the order they settle, S10 a price fall pays back the overdraft first, S20 a posting overdraws once with the event store out of reach, S11 a usage sync takes usage in a declared unit only, S12 the first balance in a unit takes the units lock, S13 a unit-priced invoice's revenue per paid currency, recorded once and moved by an archive, S14 a pack's chargeback taking its spent units' money as contra and its won dispute giving it back, S15 a line paid with given units earning nothing, S16 a unit line earning its spends' grant money, S17 a refund at the provider, S18 a chargeback of a pack that paid usage and a pass, S19 a chargeback of one currency's pack (`TestMerchantUnits`); OR-J48-S21 a live gate hold keeps its units from an invoice paid from the wallet (`TestWallets`).
- OR-J22-S10 a grant's view equals its wallet transactions through spend, expiry, refund and recovery, and `balance-audit` names grant drift; OR-J22-S11 a refunded pack raises no refunded-source grant incident; OR-J22-S13 two lapsed grants expire only what each still holds; OR-J22-S63 a chargeback of a lapsed grant and its won dispute reconcile expired and refunded units; OR-J26-S62 a fractional-cent usage invoice's rounding is no grant (`TestWalletGrantCounters`).
- OR-J40-S10 a $50 pack of 55 credits is worth exactly $10 for 11 credits and the remainder with its last; OR-J40-S11 expiry; OR-J40-S12 what a wallet cannot pay is its overdraft, never owed, and the next credit settles it; OR-J40-S13 refunds of spent and unspent credit and a won dispute; OR-J40-S89 a refund withdraws only its own pack's rest (`TestCreditBooks`).
- OR-J22-S64 to S66: a wallet is its grants and transactions, each ending at the running balance, concurrent movements commit in lock order, and a unit's scale is its grants' (`TestBalance`).
- `TestWallets`: OR-J22-S303 free grants before paid ones whatever their expiry; OR-J22-S304 ending balances through concurrent writes; OR-J40-S69 a settlement past what is due leaves nothing owed, never less; OR-J40-S70 an overpayment is refunded through the payment's rail and nothing is granted; OR-J40-S72 a remittance's overpayment is recorded for staff, nothing granted; OR-J40-S71 credit bought below face earns and refunds what was paid pro rata; OR-J40-S73 to S88 won disputes of usage payments: each chargeback's reopened debt is its own invoice, payable in cash only, written down before anything is refunded, refunded only where paid in cash and not already refunded, once per payment, a partial win taking off only what it covered, a win during a collection resolving when it settles or declines, dated then, a void or a support refund leaving the win the merchant's, and only what a serial chargeback took held for staff; S75 a staff refund naming `overpayment` is refused; S76 a line grown across months dates each part; OR-J25-S304 the amount-due alert once per crossing; OR-J25-S305 and S306 a running charge's capacity is admission's.
- Also: OR-J24-S22 and OR-J04-S44 (a lapsed grant is never drawn); OR-J23-S14 and OR-J23-S69 to S73
  (an open ticket holds the balance and its windows, and moves no money); OR-J24-S71 (usage past
  the balance is pending, then the overdraft); OR-J25-S37, OR-J25-S40 to S42 (balance alerts); OR-J25-S47 to S49 (low amounts and exact running-charge crossings);
  OR-J34-S01 to S04 (access revocation ceilings).
- No Go package test covers this system; `sqlc vet` prepares its queries.

Gaps:
- No scenario buys a customer-chosen deposit (`customer_amount`, `from_payment`).
- Credit refunds are tested only on Stripe; no NMI-funded grant is reversed.
