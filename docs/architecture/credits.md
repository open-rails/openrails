# Credits

A customer's prepaid balance in a currency is a set of wallet grants: staff grants, credit packs and deposits a customer buys, and the credit a recurring plan delivers each paid cycle. Usage and running charges spend the grants soonest expiry first; a grant expires at its deadline. When a payment that bought prepaid credit is reversed, settlement removes up to the matching amount of credit from the customer's available balance. Each grant is a `wallet_grants` row; every movement of its units is a `wallet_transactions` row naming it in `grant_id`, and the customer's `money_accounts` row moves with it ([revenue and balances](revenue.md)). A paid grant's money is recognised on read as its units move.

## Concepts

- **Grant**: a `wallet_grants` row: `units` of `unit` (a currency, or one of the merchant's own units: `settings.currencies`), `starts_at`, `expires_at` (NULL never lapses), its `funding_source` (`purchase`, `recurring`, `grant`, `promotion`, `import`) and `unit_scale`, the scale its units were written at.
- **Remaining**: `units_remaining`, the grant's units plus its transactions. `balance.Book.Post` moves it with each spend, repayment, expiry or refund that names the grant; it only falls, and `wallet_grants_remaining_check` keeps it between zero and `units`: a grant never gives more than it holds. `emptied_at` is set when nothing is left.
- **Purchased grant**: `paid_amount` and `paid_currency` are set, and `payment_id` and `invoice_line_id` name what bought it. Face is the credit delivered; paid is the cash of the invoice line that bought it, always in a registry currency (`wallet_grants_paid_currency_registry_check`): a pack of a merchant's unit is paid in any currency, its rate paid over units, bonus units included. A gift has neither; a grant imported without a payment is a gift unless the import declares a paid amount.
- **Rate and grant money**: a paid grant's `units` are worth its `paid_amount` at the rate paid ÷ units, a pack's bonus included ($50 for 55 credits: $0.909 a credit). n units left are worth `paid - floor(paid × (units - n) ÷ units)` (`revenue.Worth`), so the last unit carries the remainder; what is left is the credit liability, `balance`'s `deferred_revenue_credit`.
- **Available**: the balance less its pending usage and running-charge accrual (`balance.ReadUnposted` and `billing.Balance.AvailableAmount`). Timed expiry posts lapsed grants. Spending skips them as soon as they lapse.
- **Grant state** (`billing.WalletGrantState`), in precedence order: `refunded` when settled payment reversals took all units, `expired` after lapse, `spent` when none remain, `scheduled` before the start, and `active`. `refunded_amount` counts settled refunds and chargebacks.

## How it works

### Funding

- **Staff**: `Service.CreateWalletGrants` validates 1 to `billing.MaxBatchItems` items and calls `MoneyService.DepositBatch`: one transaction, balances locked in (customer, currency) order. An item's `funding_source` (`billing.WalletGrantFunding`) is `grant` (the default), `promotion` or `import`; its invoker is at most 512 bytes. `depositTx` takes the customer lock and answers a known `source_id` (`wallet_grants_customer_id_source_id_key`) with the same amount, currency, expiry and, when the retry names one, funding source as `Replayed`; other terms are `idempotency_key_reused`. Otherwise `balance.Book.Issue` records the grant with its `deposit` at (`deposit`, `grant`, grant id); `owed.Repay` pays existing owed from the new grant. Change a usage invoice's card charge leaves beyond the invoice, collected or observed at NMI, is a `purchase` grant paid at face, its invoker the customer.
- **Purchase**: a paid invoice line carrying its product's `credit_grant` reaches `fundPurchasedCredit` in the settlement transaction (`fundCreditLine`). It checks the payment succeeded in the grant's currency and matches its line, keeps one grant per payment (`wallet_grants_payment_id_key`) and records it `purchase` or, for a recurring price's line, `recurring`. Only the paid part repays owed. An invoice buys at most one credit product.
- **Deposit**: every grant is inserted with one `deposit` of all its units, in the same transaction; a unit's first grant reads its scale from the merchant's declaration under `balance.UnitsLock`. Credits sold are what paid grants cost as each was made.
- **Merchant units**: a `credit_grant` in one of the merchant's units names its amount, and any price of the product buys it (`models.AcceptCreditGrant`); `Fund` takes a payment in another currency for it. Its money is in that currency; nothing is owed in a unit, so it repays no owed.
- **Recurring**: each paid renewal of an engine-owned recurring credit price funds
  the invoice line's frozen promise (`internal/modules/invoices/renewal.go`), with its
  own expiry from delivery ([recurring credits](../client.md#credits)).

### Spending

- A gate decides a request against available (the balance less what is spent for sure and what other gates' usage holds claim) less what it holds itself; a hold moves no money. A usage sync takes its usage into the event store, whose running total less what posted is pending, priced, until it posts (OR-J22-S01).
- A posting (`postUsageTx`, of usage and running charges together) runs `spendBalanceThenOwedTx` once for what it takes. The balance leg is capped at what the spendable grants have available (`ListSpendableWalletGrants`: started and unexpired with units left, `wallet_grants_live_idx`), and `balance.Book.Spend` locks and draws them soonest expiry first, one `spend` per grant at the posting's key. The rest is owed: one `owed_accrual` per usage invoice line (each period's meter, the running charges), each dated in its period, usage revenue as it accrues; a period whose price fell gives its difference back as a new grant worth its units at face (`balance.Book.GiveBack`, a positive `spend`), a revenue adjustment. A posting of usage is never re-gated (`preAuthorized`): beyond the balance it is owed even without a credit line.
- A spend's money is recognised on read at the grant's rate: usage revenue unless it pays a bill (a usage invoice's posting is usage), the line's revenue for an invoice priced in the grant's unit (`balance.Book.SpendInto`). A gift's spend is no revenue.
- Owed repaid from a grant (`owed.Repay`) is an `owed_repayment` on the grant: the balance and owed fall together. Owed accrued at face; a grant worth less paid it at a discount, a revenue adjustment, and one worth more brings the rest as usage revenue.
- A deposit posts nothing and reads no pending usage, so it needs no event store (OR-J24-S48): pending usage and running charges post at the end of their pricing period, or first when grants are drawn or retired. Before a grant is expired or refunded, or an invoice is paid from the balance, the usage and the running charges that accrued while it lived post first, into the period's usage invoice (`SettleRunningCharges`, through the usage ledger the runtime binds, `db.UsageLedger`); an expiry posts through the lapse, then expires the grant, so usage after it never keeps the grant from what came before (OR-J22-S03, OR-J24-S61, OR-J24-S102).
- A merchant's unit is never owed (`balance.ErrMerchantUnitOwed`, `balances_owed_currency_check`). A gate decides a request in a unit against its balance alone (a billing policy's money limits do not bind it). Usage in a unit arrives on a usage sync, in a unit the merchant declares (`MoneyService.UsageCurrencies`). A posting in a unit credits a period whose price fell first (taking back what it forgave before), then takes what the grants live before its cut (`spendableUnits`) and that credit hold, and forgives the rest, never owed: shared across the periods whose price rose by their amounts and each period's across its positive lines, by largest remainder, as each usage invoice line's `forgiven`, out of the invoice's total. A period whose price fell takes back what its earlier invoices forgave (`SumUsagePeriodForgiveness`), on its falling lines, before it credits anything. A posting reads the event store's totals, so while it is out of reach the posting waits and is retried (OR-J48-S20). Forgiveness shows in the `usage_charged` measure as `charge: forgiven` by metered price with no invoker, moved out of `charged` when its invoice's period ends, read from the issued invoices' lines (`MoneyService.UsageForgiveness`, OR-J24-S103).
- An invoice in a merchant's unit draws its grants the same way, one `spend` per grant naming the invoice (`invoices`' `payFromBalance`, `SpendInto`): the line earns its grants' money, per currency they were paid in, over its service.

### Lapse

A grant with `expires_at` schedules a balance deadline. The credit-expiry phase of the hourly billing pass retries remaining due grants. Spending stops at `expires_at` because the grant query excludes it; the balance holds the grant until its expiry posts (OR-J22-S50, OR-J04-S44). `balance.Book.ExpireLapsedBy` then posts the remainder as `expire` at (`credit_expire`, `credit_expiry`, grant id), after settling what accrued up to the lapse; a paid grant's money left is breakage, on read. Callers include the balance deadline (`MoneyService.CheckBalanceDeadline`), the period-end posting, an invoice paid from the balance, a reversal and a released refund (`MarkFailed`). The posting before a lapse adds the usage before it to the period's draft usage invoice, drawing the lapsing grant (OR-J24-S102).

### Refunds and chargebacks

Settling a refund or chargeback derives the purchased units from the credit line's immutable terms and the cumulative settled cash. The difference of the rounded entitlements before and after this reversal caps its adjustment. `balance.Book.AdjustDown` posts usage and expires lapsed grants before withdrawing live units. Credits are one balance: it draws the original grant first, then the customer's other live grants in its denomination, paid or not, soonest expiry first, and never below zero. It runs once, in the transaction that settles or links the reversal, so a replay cannot debit credits added later; what it withdrew is the `refund` wallet transactions naming the reversal.

On read, the reversal's cash comes out of the money of the units its adjustment withdrew from the purchase's own grant first; units withdrawn from other grants are breakage, and the cash beyond, for credit already spent, is contra revenue. A refused refund leaves units available. A won dispute recovers the money and any affected schedule funding. A merchant can issue an ordinary grant to compensate a customer.

### Balance alerts

Go checks the available balance at the end of the transaction that changes it; where the customer has usage not yet posted, whose pending amount is the event store's, by the `openrails.usage_balances` job that transaction queues, which the replica's check runs and deletes once it has committed (a usage sync's after it answers), so no commit reads the store and a crash after it loses nothing. A balance is low at or under the customer's override, the merchant's currency default, or no line when neither is configured. It is depleted at zero capacity. The transaction opens the alert and records the host and customer events together. Funding that restores capacity re-arms the relevant alert.

The credit expiry pass selects due grants by their own expiry times and posts the remaining units. A depletion caused by that posting records the reason `expired`. Running charges schedule a check at an exact projected crossing. The worker reads the current balance at that instant.

## Interfaces

- Go: `Customers.Credit`, `Customers.Get` (`billing.Balance` per currency); HTTP: `GET /v1/admin/wallet-grants`, `GET /v1/admin/wallet-grants/{id}`,
  `GET /v1/admin/customers/{customer_id}/balance`, `GET /v1/admin/customers/{customer_id}/balance/transactions`; spending through
  a gate's usage (`POST /v1/app/usage/sync`) and running charges.
- HTTP: `POST /v1/admin/wallet-grants` (`merchant:customer:manage`); `GET /v1/admin/wallet-grants`,
  `GET /v1/admin/wallet-grants/{id}` (`merchant:customer:read`); the customer's
  `GET /v1/me/balance/transactions` and `PUT /v1/me/low-balance-lines/{currency}`;
  `POST /v1/app/usage/sync` (`merchant:usage:manage`).
- Catalog: a product's `credit_grant` (`catalog.CreditGrantSpec`: its `amount`, which a document
  writes in one of the merchant's units and never a currency, or `currency`, `from_payment` and
  `unit_price`; `expires_after_days`); a price's `customer_amount`.
- Events: `balance.low`, `balance.depleted` (`billing.BalanceHostEvent`).
- Error codes: `wallet_grant_not_found`, `currency_unsupported`, `idempotency_key_reused`,
  `invalid_param`.
- Docs: [credits](../client.md#credits), [recurring credits](../client.md#credits),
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
its payment's currency, or in a merchant's unit its payment bought. Proportional face uses `big.Int` :
withdrawals take the difference of cumulative rounded shares, so partial
reversals sum to the full one. Deposits and purchases refuse to
overflow the balance; `fundCreditLine` refuses an amount that overflows with
quantity.

Checks:
- `adjustPurchasedUnits` uses the difference of the cumulative rounded credit amounts after and before settlement.
- OR-J22-S05: $20 a cycle delivers 25 credits; refunds return only cash.
- A grant's money is read as `revenue.Worth` of its units left, never by a per-spend rate, so rounding never drifts and the last unit releases the remainder (OR-J40-S10); `balance-audit` compares each grant's `units_remaining` and each balance with their transactions.

### 4. Access control and tenant isolation
Staff routes need `merchant:customer:read` or `manage`, usage syncs `merchant:usage:manage`; a customer reads its own balance and sets its own line (`selfAccountCustomer`). `wallet_grants` keys on `(merchant_id, id)` with composite foreign keys to `customers`, `payments`, `products` and `invoice_lines`; `wallet_transactions.grant_id` references it with the customer and unit.

Checks:
- Each query in `internal/db/queries/wallet_grants.sql` and `purchased_credits.sql` filters `merchant_id`.
- `GET /v1/admin/wallet-grants/{id}` resolves a grant by merchant and id, so another merchant's id is
  `wallet_grant_not_found`.
- OR-J22-S01 reads the customer through another merchant and sees nothing.

### 5. Contracts match the code
The methods, `billing.WalletGrant`, `WalletGrantState`, `CreateWalletGrantParams`,
`Balance` and the routes are in `api/go.txt` and `api/openapi.json`; the tables
are in `api/schema.txt`. The in-process client calls the same routes as the remote
one.

Checks:
- `go -C tools run ./contracts` verifies the generated credit API and schema.
- OR-J22-S62 verifies the current staff grant and read routes and the removal of the manual grant actions.

### 6. Data lifecycle
`wallet_grants` and `invoices` are permanent. `usage_totals` are deleted two days after their period is last read (`retention.UsageTotals`). Low-balance thresholds live on `customers`, which is state alongside `money_accounts`.

Checks:
- Those classes are in `internal/retention/tables.go` and the table comments.
- `wallet_grants`' `units_remaining` only falls.
- A restore proves each grant's `units_remaining` and each balance against the restored transactions at commit. Export and restore use the same fresh RC schema. Archives containing the retired manual grant fields or event table fail validation. Import credits through current grants or purchases and record provider reversals against the original payment.

### 7. Work scales with activity
The credit expiry pass uses `wallet_grants_expiry_due_idx`; daily usage postings use `money_accounts_usage_post_due_at_idx`. Running accrual schedules checks only for affected balances. A balance reads its `money_accounts` row, its pending amounts and its running charges' rows. Grant reads are per customer and currency, and read a grant's columns, not its transactions: exhausted grants leave `wallet_grants_live_idx`.

Checks:
- `ListDueCreditExpiries` and `ListDueUsagePostings` filter on the due instant and page in key order.

### 8. Abuse protection
Customer credit purchases use checkout sessions and pass the purchase rate limit and card-testing checks. `middleware.AdminOperationGrant` meters each invoker by item: `billing.MaxBatchItems` (100) a minute, one full batch, shared by `Customers.Update`, `POST /v1/admin/customers/{customer_id}/allowance-refills`, `Customers.Credit` and `Access.Grant`; going over locks the invoker out for an hour. An application acting as itself is not metered. Usage syncs are server-to-server; they, the customer's balance reads and its low-balance line are in no bucket.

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
  (`TestLedgerMaintenance`); OR-J22-S05 recurring credits (`TestRecurringCredits`);
  OR-J22-S07 to S09 and S51 refunds, chargebacks and won disputes of a mixed
  invoice, S52 a refund refused after the lapse, S55 a refused arrears refund
  still lapses, S56 a refund after expiry settles entirely in cash, and S57 a partial arrears refund leaves the remaining units to expire (`TestMixedInvoiceCreditRefunds`);
  OR-J22-S62 manual grant actions are absent and grants stay readable (`TestCreditLifecycleSurface`);
  OR-J22-S54 an already-expired or overflowing grant is refused (`TestCredits`);
  OR-J22-S59 packs sell, read and move by archive (`TestCreditBooksEdges`).
- J48 (merchant units): OR-J48-S01 packs at their own rates, S02 the same units bought in EUR, S03 a plan allowance and a gift, S04 a unit-priced product paid from the balance, S05 usage by metered price soonest-expiring grant first and never owed, S06 expiry, S07 refund by grant, S08 a gate decides on the unit balance and an overrun is forgiven usage, S09 a pack's reversals in the order they settle, S10 a price fall takes back forgiveness first, S20 a posting forgives with the event store out of reach, S11 a usage sync takes usage in a declared unit only, S12 the first balance in a unit takes the units lock, S13 a unit-priced invoice's revenue per paid currency, recorded once and moved by an archive, S14 a pack's chargeback taking its spent units' money as contra and its won dispute giving it back, S15 a line paid with given units earning nothing, S16 a unit line earning its spends' grant money, S17 a refund at the provider, S18 a chargeback of a pack that paid usage and a pass, S19 a chargeback of one currency's pack (`TestMerchantUnits`).
- OR-J22-S10 a grant's view equals its wallet transactions through spend, expiry, refund and recovery, and `balance-audit` names grant drift; OR-J22-S11 a refunded pack raises no refunded-source grant incident; OR-J22-S13 two lapsed grants expire only what each still holds; OR-J22-S63 a chargeback of a lapsed grant and its won dispute reconcile expired and refunded units; OR-J26-S62 a usage invoice's change is a bought grant (`TestWalletGrantCounters`).
- OR-J40-S10 a $50 pack of 55 credits is worth exactly $10 for 11 credits and the remainder with its last; OR-J40-S11 expiry; OR-J40-S12 owed repaid from a gift and from a bonus pack below face; OR-J40-S13 refunds of spent and unspent credit and a won dispute (`TestCreditBooks`).
- OR-J22-S64 to S66: a balance is its grants and transactions, concurrent movements commit in lock order, and a unit's scale is its grants' (`TestBalance`).
- Also: OR-J24-S22 and OR-J04-S44 (a lapsed grant is never drawn); OR-J23-S14 and OR-J23-S69 to S73
  (an open ticket holds the balance and its windows, and moves no money); OR-J24-S71 (usage past
  the balance posts owed); OR-J25-S37, OR-J25-S40 to S42 (balance alerts); OR-J25-S47 to S49 (low amounts and exact running-charge crossings);
  OR-J34-S01 to S04 (access revocation ceilings).
- No Go package test covers this system; `sqlc vet` prepares its queries.

Gaps:
- No scenario buys a customer-chosen deposit (`customer_amount`, `from_payment`).
- Credit refunds are tested only on Stripe; no NMI-funded grant is reversed.
