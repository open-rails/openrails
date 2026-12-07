# Checkout sessions

A checkout session freezes a purchase for one customer. It holds the lines, quantities, prices, currency and total for 24 hours. A merchant can issue a separate invoice for a bill it wants the customer to pay. Checkout settlement issues a numbered, paid invoice.

## The draft

A customer's cart is their draft checkout session: one per customer of a merchant, so every site of the merchant shares it. `PUT /v1/me/checkout-sessions/draft/lines/{price_id}` adds, changes or (quantity 0) removes a line and starts the draft when there is none; `GET /v1/me/checkout-sessions/draft` reads it and `DELETE` deletes it. Its lines are priced on every read, each refused line saying why, and it reserves, claims and charges nothing. It is read by its id too, but lists page purchases only and a draft takes no payment. Each change moves its `revision`. Creating a checkout session with its `draft_id` and the `expected_revision` the customer read freezes it under the draft's lock: a draft changed since, say on another device, is refused with `revision_mismatch`, so only what the customer saw freezes. The session keeps its id and opens with the terms its lines are priced at (refused with `total_changed` when they differ from `expected_total`), and its 24 hours start then. A frozen session's terms no longer change; the customer's next edit starts a new draft, a retry with the freeze's `Idempotency-Key` answers it, and any other freeze is refused with `checkout_session_not_draft`. A zero total, or one in the merchant's own unit (which needs an `Idempotency-Key`), completes as it freezes. A draft is deleted 30 days after its last change.

## Purchase lifecycle

1. The customer or merchant previews the lines. Preview reports prices, available payment options and line refusals. Creating a session freezes the accepted terms; it takes no lock but a draft's own and refuses only a unique line the customer already owns. Another open session or bill never refuses it. A customer can also freeze their draft or submit a payment when creating it with an idempotency key.
2. A payment request names the expected total and an idempotency key. When the charge is admitted, OpenRails records a collection, the provider operation that pays exactly one checkout session or invoice. One live collection can hold each document. Admission is where [ownership](#ownership) is enforced.
3. The provider result, callback or verified wallet transfer resolves the collection. For a successful checkout, one transaction creates the invoice from the frozen lines, records payment, and provisions the purchased access, subscription or wallet grant. It records both `invoice.paid` and `checkout.session.completed`. A zero-total or balance-funded purchase uses the same invoice settlement.
4. A decline retains the collection and returns the open session to its payment form. It lets the customer or merchant recover the result of the original payment request: read `…/payment-intent?idempotency_key=…` with the original payment key.

The session status is `draft`, `open`, `complete` or `expired`. Its payment state tracks whether the customer needs to choose a method, complete an action or wait for a provider. Confirm reads the provider or schedules its next verification of the current collection.

## Ownership

A customer holds one live copy of a unique product, or of one product of its tier group (`ownership.Holders`, one indexed query). A live subscription owns it: a canceled one while paid through or while its provider may still bill. So does purchased access until it ends or is revoked, and a grant that never ends.

- Creating or previewing a session or bill refuses an owned line, as a plain read.
- Starting a payment (`lockPayable`, and the invoice CCBill and Solana starts) takes the customer row lock. It refuses an owned line, and a line another open session or merchant bill of the customer is paying: a live collection bound to it, by the application's clock, within `ownership.InProgress` (15 minutes). The refusal is `already_owned` naming the holder (`owned_by`, `hint`). An older collection no longer blocks, so a stalled payment on one device holds another back for at most that window.
- Settlement (`invoices.Paid`, `checkout.Settle`) reads ownership under the same lock. Lines still free are delivered. Each owned line is not delivered, and its amount is refunded in one refund on the payment (`intents.RefundOwnedLines`, the late-payment incident naming the lines). When every line is owned, nothing is delivered and the payment is refunded in full: a checkout closes `expired` holding it, and a bill closes `void`.
- NMI and Stripe refunds are queued automatically, for any amount. A CCBill sale held whole is refunded through DataLink, which also cancels its subscription; Solana refunds nothing automatically: the incident names the amount to refund from the merchant wallet. A CCBill FlexForm and a Solana subscription buy one line, so an owned purchase there is refunded in full. A CCBill sale that settles a checkout or bill still open lands beside what the customer holds instead (`invoices.Charge.ProviderBills`): CCBill bills its subscription either way, so it is recorded and the duplicate incident takes over.

## Expiry and late money

The billing pass closes due sessions. A session with a processing payment stays open until the provider result releases or settles it. If the window has passed when the payment is released, the session is due for expiry. Expiring a session records `checkout.session.expired`.

A verified late payment can complete an expired checkout if the customer still qualifies to buy its products. Lines the customer owns by then are refunded, as for any settlement. A payment that cannot complete the checkout is recorded for refund or operator action. Card rails queue the refund where supported. A CCBill sale's refund goes through DataLink and cancels its subscription. Solana refunds use the merchant wallet. A second payment on a completed session is recorded against its invoice and handled as a duplicate.

A Stripe Checkout page or Solana Pay collection that expired with nothing paid is removed 90 days after it expired (a CCBill FlexForm link never expires, so its collection stays); an expired session with no payment and no collection is eligible for removal 397 days after expiry. Sessions with payment activity carry the evidence for receipts and late provider results.

## Interfaces and reporting

- Customers preview, create, list, read, pay, confirm and expire purchases under `/v1/me/checkout-sessions`.
- Merchant applications use `/v1/checkout-sessions` with the checkout-session permission. Merchant staff can read sessions under `/v1/checkout-sessions`.
- A hosted link at `/pay/cs_…` grants access to one checkout on the checkout origin until the session expires. The link's secret travels in the URL fragment. Embedded pages are framed by the merchant's registered origins.
- Checkout reports use session creation, page opening, payment submission and completion. Merchant reads show purchase count, customer type, locale, country and attribution when available. A settled invoice carries the checkout session ID so payments and renewal reporting can use its attribution.

The API routes and permission pairs are listed in the [route reference](../api/routes.md). [Invoices](invoices.md) covers bills and their collection.

## Review checks

- Admission locks the customer before the session and verifies the frozen terms and ownership before opening the collection; settlement reads ownership under the same lock.
- Payment evidence and the session's invoice, payment and fulfilment commit together. Replaying the same evidence returns the previous result.
- The payment origin pins a checkout capability to its exact session. The customer and staff read paths use their respective merchant and customer scopes.
- Reporting, expiry and retention use their indexed scope and timestamp filters.

The checkout lifecycle and pay-link cases are `OR-J03-S08` and `OR-J08-S76` through `OR-J08-S81`.
