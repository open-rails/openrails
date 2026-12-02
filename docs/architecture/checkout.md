# Checkout sessions

A checkout session freezes a purchase for one customer. It holds the lines, quantities, prices, currency and total for 24 hours. A merchant can issue a separate invoice for a bill it wants the customer to pay. Checkout settlement issues a numbered, paid invoice.

## Purchase lifecycle

1. The customer or merchant previews the lines. Preview reports prices, available payment options and line refusals. Creating a session freezes the accepted terms and reserves the ownership claims for unique products. A customer can also create a session from their cart or submit a payment when creating it with an idempotency key.
2. A payment request names the expected total and an idempotency key. When the charge is admitted, OpenRails records a collection attempt against exactly one checkout session or invoice. One live attempt can hold each document.
3. The provider result, callback or verified wallet transfer resolves the attempt. For a successful checkout, one transaction creates the invoice from the frozen lines, transfers the claims, records payment, and provisions the purchased access, subscription or credit lot. It records both `invoice.paid` and `checkout.session.completed`. A zero-total or balance-funded purchase uses the same invoice settlement.
4. A decline retains the attempt receipt and returns the open session to its payment form. The receipt helps the customer or merchant recover the result of the original payment request. Use the original payment key on the collection-attempt read.

The session status is `open`, `complete` or `expired`. Its payment state tracks whether the customer needs to choose a method, complete an action or wait for a provider. Confirm reads the provider or schedules its next verification. It shares the current attempt.

## Expiry and late money

The billing pass closes due sessions and releases their claims. A session with a processing payment stays open until the provider result releases or settles it. If the window has passed when the payment is released, the session is due for expiry. Expiring a session records `checkout.session.expired`.

A verified late payment can complete an expired checkout if the customer still qualifies to buy its products and OpenRails can reacquire its claims. A payment that cannot complete the checkout is recorded for refund or operator action. Card rails queue the refund where supported. CCBill refunds and cancellation use the provider's console. Solana refunds use the merchant wallet. A second payment on a completed session is recorded against its invoice and handled as a duplicate.

An expired session with no payment or attempt is eligible for removal 397 days after expiry. Sessions with payment activity carry the evidence for receipts and late provider results.

## Interfaces and reporting

- Customers preview, create, list, read, pay, confirm and expire purchases under `/v1/me/checkout-sessions`.
- Merchant applications use `/v1/app/checkout-sessions` with the checkout-session permission. Merchant staff can read sessions under `/v1/admin/checkout-sessions`.
- A hosted link at `/pay/cs_…` grants access to one checkout on the checkout origin until the session expires. The link's secret travels in the URL fragment. Embedded pages are framed by the merchant's registered origins.
- Checkout reports use session creation, page opening, payment submission and completion. Merchant reads show purchase count, customer type, locale, country and attribution when available. A settled invoice carries the checkout session ID so payments and renewal reporting can use its attribution.

The API routes and permission pairs are listed in the [route reference](../api/routes.md). [Invoices](invoices.md) covers bills and their collection.

## Review checks

- Admission locks the customer before the session and verifies the frozen terms and ownership claims before opening the attempt.
- Payment evidence and the session's invoice, payment and fulfilment commit together. Replaying the same evidence returns the previous result.
- The payment origin pins a checkout capability to its exact session. The customer and staff read paths use their respective merchant and customer scopes.
- Reporting, expiry and retention use their indexed scope and timestamp filters.

The checkout lifecycle and pay-link cases are `OR-J03-S08` and `OR-J08-S76` through `OR-J08-S81`.
