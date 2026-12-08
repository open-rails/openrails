# Invoices

An invoice records an issued bill and its frozen line items. A merchant can issue a numbered, open invoice for later payment. A completed [checkout session](checkout.md) issues a numbered, paid invoice. [Subscription renewals](subscriptions.md) and [usage billing](usage-billing.md) also issue numbered invoices on finalization. [Collection and dunning](dunning.md) covers recovery of unpaid renewals and usage charges.

## Concepts

- **Invoice** (`in_`, `invoices`) holds the customer, currency, total and collection state. The engine charges invoices with `collection_owner = engine`.
- **Invoice line** (`invoice_lines`) freezes the price, product, quantity, amounts, ownership rule and cadence. Later catalog edits leave existing lines as sold.
- **Collection** (`pin_`, a `provider_intents` row naming the invoice or checkout session) is one operation that pays a document: a card sale, a renewal or usage charge, a hosted page or a wallet payment. Each document has at most one live collection. A new try can use a different provider or method after the previous one ends.
- **Payment attempt** (`att_`, `payment_attempts`) is one answer a PSP gave; a collection can have several.
- **Payment** records money received. The collection records what happened when OpenRails tried to take it, including a decline, challenge or unresolved answer.

## How it works

**Issue.** `Invoices.Create` quotes requested lines and freezes the total under the customer lock. Repeating its creation key returns the same bill. Its `collection_method` says how it is collected: `send_invoice` (the default) waits for the customer to pay it; `charge_automatically` charges their default card at once and retries a decline on the merchant's dunning policy ([dunning](dunning.md)). One charged automatically is in a card currency, in whole minor units, and sells no recurring price. An invoice in a merchant's own unit can draw from the customer's balance as it is issued.

**Number.** An invoice is numbered when it is finalized (issued `open` or `paid`) and keeps its number through `paid`, `void` and `uncollectible`; a `draft` usage invoice has none until it is issued. Each merchant numbers its own invoices from 1 (`merchant_document_sequences`, `doc_kind = 'invoice'`): finalizing takes the next number under the merchant's sequence row lock, held until the transaction ends, so the numbers follow one another in commit order with no gaps, and a rolled-back finalization takes none. One merchant's finalizations therefore commit one at a time. A database upgraded from an earlier build keeps the numbers its invoices had, and each merchant continues from its highest.

**Collect.** The customer pays the bill in person on the merchant's site or through an invoice pay link. The payment carries the amount the customer saw and its own idempotency key. After a lost response the application can read the attempt by that key. A challenge asks the customer to authenticate or use a provider's page or wallet before confirming. OpenRails uses provider evidence to finish the attempt. An open bill holds nothing: its payment's start and its settlement follow the [ownership](checkout.md#ownership) rules, and money that lands after the customer owns every line closes the bill `void` holding it for refund.

**Settle.** The payment, invoice completion, fulfilment, notice and `invoice.paid` event commit together, preserving the `number` assigned at issue. A recorded off-channel payment must equal the total and is replayed by `transaction_id`. A second payment of an already paid invoice is recorded for refund or review.

**Service.** The service record on each paid line describes when the service was delivered. It can be a subscription period, an access window or delivery at payment. Purchased credit carries its value in the wallet grant. [Revenue and balances](revenue.md) uses the service records and payments to compute revenue.

**Close.** A merchant can void an open bill while the attempt is idle or waiting for the customer. A pending checkout uses its own expiry operation. Waivers and write-offs for usage invoices follow the [usage collection rules](dunning.md).

**Hosted pay link.** `/pay/<invoice>#<secret>` works on the checkout origin and for the named invoice. The link expires independently of the bill. Embedded links follow `checkout.embed_origins`.

## Interfaces

| Caller | Routes |
|---|---|
| Customer | `GET /v1/me/invoices`, `GET /v1/me/invoices/{id}`, `GET …/payment-intent`, `POST …/pay`, `POST …/confirm` |
| Merchant application | `POST /v1/invoices/preview`, `POST /v1/invoices`, `GET /v1/invoices/{id}/payment-intent`, `POST …/void` |
| Staff | `GET /v1/invoices`, `GET /v1/invoices/{id}`, `POST /v1/payments` |
| Wallet | `GET/POST /v1/invoices/{id}/solana-pay` |

- Go: `Invoices.Create`, `Invoices.Get`; HTTP also `POST /v1/invoices/preview`, `POST /v1/invoices/{id}/void`, `GET /v1/invoices/{id}/payment-intent`, `GET /v1/invoices` and `POST /v1/payments`.
- See the [integration guide](../client.md#invoices-and-checkout) and [provider intents](../standalone.md#provider-intents).

## Guarantees

### 1. Exactly-once provider calls
A card sale is the invoice's collection: a `provider_intents` row (`card_sale`, `NMISaleIdempotencyKey`) bound to the invoice and committed before any provider call. `fenceSale` sets the `sale_submitted` fence (`RecordProgressIfAbsent`) so one execution submits; after it only a read-back runs (`Verify`, or `recoverStripeSale` on Stripe), which never resends. A replayed key must match its stored document, customer and request. A hosted page or wallet is a collection that waits on the customer (`requires_action`): OpenRails asks Stripe to open its Checkout Session after the collection commits, the customer pays on CCBill's page, or signs a Solana payment in their wallet.

Checks:
- `payCard` enqueues the sale bound to the invoice in one `MerchantTx`; the live-collection index (`provider_intents_invoice_live_key`) serializes admission for the document.
- `Verify` returns `Retryable` for an unsubmitted sale and never calls `RunSale`.
- OR-J10-S01 (one debit per key), OR-J10-S03 (key reused for another request), OR-J10-S07 (a merchant invoice's key is unique per merchant, whichever customer), OR-J29-S02 (death after acceptance).

### 2. Agreement with providers
`ConfirmInvoice` reads the provider, never trusting the browser. A lost sale answer
is settled by reads (`collect`, `absentSale`). NMI's definitive decline under
its order ends it unpaid. An empty order search keeps its payment `processing` with a
high `operation.unsettled` incident until 24 hours after `submitted_at`, then
releases it unpaid. A retained payment receipt prevents release. An operator may
release an empty order earlier with
`intents resolve --not-executed`, an actor and a reason. Both releases reopen
the invoice with a processing failure, clear the unsettled item and raise one
released unconfirmed: search absence is not proof that no money moved.
Failed searches and orders containing unqualified transactions stay processing.
A released checkout becomes eligible for expiry. A terminal released intent stops
verification and cannot accept a receipt resolution; later money is refunded
in the NMI dashboard, and neither the sale nor its refund is booked. A partial
approval settles at NMI only in full (`nmi.SettleOnlyInFull`) and never pays the
invoice. Stripe Checkout settles from `checkout.session.*` webhooks or confirm
(`confirmInvoiceHosted`). `settle` treats a replayed payment as done; a different
one on an invoice another payment holds (a card challenge answered after its
invoice closed and a lapsed CCBill page's sale completed it or was held on it) is
recorded and held for refund beside it (`holdBeside`).

Checks:
- OR-J09-S05 (lost NMI answer) and OR-J09-S06 (partial approval).
- OR-J28-S04 and OR-J28-S08: duplicate, old and thin Stripe events settle once.
- OR-J38-S43 (a second payment of a paid invoice), OR-J38-S51 and OR-J38-S52 (a
  second late payment) and OR-J37-S70 (a transfer after expiry): money the invoice
  no longer takes is held for refund or review.

An approved new-card sale whose card cannot be read still pays the invoice and
grants access. The intent retains its receipt and retries storage without charging
again; a `card.missing` incident identifies the customer, invoice and any opened
subscription until storage recovers. The subscription waits for its method. Late
storage also records the accepted card-on-file agreement for a reusable card,
including a one-time purchase, once. Gateway refusals retain `request_refused` and
`gateway_refused` evidence and use the response code for `last_payment_error`;
they do not count as card declines. A saved NMI card refused 300 "Invalid Customer
Vault Id" whose vault NMI then answers missing is kept, not parked: a key for
another gateway account answers the same. A `card.missing` incident, under the
card's PSP, asks the operator to check the PSP credentials, then the customer for a
new card; a successful sale on the card closes it (OR-J09-S79).

### 3. Exact money
Totals and line amounts are `int64` micros (`invoices.total`, `CHECK (total >= 0)`);
`quote` refuses overflow and mixed currencies, and `Paid` a charge whose amount or
currency differs from the invoice. NMI sales, Stripe sales and Stripe Checkout get
`moneyutil.NativeToRailMinorExact`, which refuses a sub-minor remainder; a card or Stripe
Checkout payment of such a total is refused `payment_option_unavailable` before anything is sent;
a purchase with payment supplied on creation rejects it before starting a charge. An
off-channel payment must equal the total (`payment_exceeds_due`).
A Stripe Checkout session turns Adaptive Pricing off (`adaptive_pricing[enabled]=false`), whatever the account's dashboard says: the customer pays the invoice's currency, never a local one the ledger would have to convert.

Checks:
- OR-J09-S01 pins 29,970,000 micros as 2997 `usd` cents at Stripe; OR-J09-S06
  pins NMI's decimals (a 0.70 sale approved for 0.30 leaves 0.40).
- OR-J08-S01: a draft checkout session, a preview and the frozen checkout return literal line totals.
- OR-J09-S77: a card payment of a sub-cent total is refused before any charge.
- OR-J09-S78: Stripe Checkout of a sub-cent total is refused before any session.
- OR-J08-S102: a Stripe Checkout session asks the bill's currency and amount, with Adaptive Pricing off.

### 4. Access control and tenant isolation
`/v1/me` routes act on the authenticated customer. Paying needs an interactive customer credential or a pay URL tied to that exact invoice and checkout origin. The application routes require `merchant:invoices:manage` or `root:invoices:manage`. Staff invoice reads use customer-support permissions. Invoice queries use the merchant scope.

Checks:
- Each programmatic (`Group: App`) route in `internal/http/routes/invoices.go` has `Permission: needInvoices`.
- `payURLScope` refuses another invoice's `{id}` and saved cards the URL does not offer.
- OR-J03-S01 to S03: a secret pays its invoice only; API and checkout authority stay apart.
- OR-J01-S17: a personal access token reads the invoice but cannot pay it; the session pays.

### 5. Contracts match the code
Every route is declared once in the route catalog; admin and app routes carry the
`Name` of their `Client` method. The in-process `Client` calls the same handlers
through the in-process transport, so both clients answer alike. Invoices, lines and collections are in `api/go.txt`, `api/openapi.json` and `api/schema.txt`.

Checks:
- `go -C tools run ./contracts` passes with no removed or changed line.
- Each `Name` in `internal/http/routes/invoices.go` is a `Client` method that calls
  that route.

### 6. Data lifecycle
Invoice lines stay with their invoice. Retained collections support retries and provider reconciliation. A live collection blocks the merchant archive. Checkout abandonment and retention follow the [checkout session lifecycle](checkout.md#expiry-and-late-money).

### 7. Work scales with activity
The request can start payment directly. Settlement follows provider evidence through intents, callbacks or confirmation. The billing pass looks up due [checkout sessions](checkout.md) separately from issued bills.

### 8. Abuse protection
The [purchase bucket](../standalone.md#abuse-limits) covers checkout creation and payment writes, including invoice payments and Solana Pay. Hosted links have per-document limits. Card-testing checks run before a card payment and use the customer and address. New card requests carry provider tokens. OpenRails refuses card numbers in requests or operation keys.

Checks:
- `PayInvoice` calls `GuardCardAttempt` before sending a charge.
- `payURLPayment` checks the hosted link's decline limit before payment.

### 9. Destructive-action safeguards
`POST /v1/invoices/{id}/void` closes an issued bill without moving money. `POST /v1/payments` records money received elsewhere, is limited per staff member and uses `transaction_id` for retries. [Dunning](dunning.md) covers usage waivers and write-offs.

Checks:
- The `POST /v1/payments` route declares `Limit: middleware.AdminOperationOffChannel`.
- `RecordRemittance` replays a repeated `transaction_id` and refuses changed terms.

## Tests

- OR-J03-S01 to S05 cover hosted pay links, including document scope, origin separation and iframe completion.
- OR-J09-S01 to S06 cover collection, card challenges, declines, lost answers and partial approvals.
- OR-J10-S01, OR-J10-S03 and OR-J10-S07 cover keys and replay. OR-J38-S43, OR-J38-S51 and OR-J38-S52 cover duplicate or late money.
- The [checkout session scenarios](checkout.md#review-checks) cover creation, expiry and the resulting paid invoice.
