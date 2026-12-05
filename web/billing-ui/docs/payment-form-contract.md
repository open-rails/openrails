# Payment form contract

`InvoicePayment` and `CheckoutPayment` use one form implementation. It renders a real `<form autocomplete="on">` and submits through its native submit event. Every host-owned billing field has a stable `id`, `name`, label, and standards-based autocomplete token.

## Money

Invoices and checkout sessions carry every amount as an exact major-unit
base-10 decimal string (`"9.99"`, `"10"`, `"0.0001"`, `"0"`). This includes
`total`, each line's `unit_amount` and `amount`, and a usage invoice's
`amount_paid` and `amount_due`. A JSON number, scientific notation or a value
exceeding the exact precision fails schema validation; maximum decimal places
come from OpenRails' currency registry (`catalog.ParseCurrency` and
`Currency.Units()`, the `currencies` of `GET /v1/config`).

Arithmetic and comparisons scale internally with `BigInt` fixed-point and hand
Intl the exact major-unit decimal string; `formatAmount`, `parseAmount`,
`addDecimals`, `subDecimals`, `compareDecimals` and `decimalToMinorUnits` are
exported for hosts that show or validate the same figures outside the
component. An amount the engine cannot show exactly is refused with a visible
notice, never rounded.

## NMI new cards

The host collects only:

- the cardholder's name: one visible “Full name” input with `autocomplete="cc-name"`;
- the country: a native ISO-3166 country select with `autocomplete="billing country"`;
- the postal code: a country-aware input with `autocomplete="billing postal-code"`.

Which of the country and postal code it asks for follows the merchant's billing fields (`GET /v1/me/config`'s `payment.billing_fields`; `useBillingFields`, or a form's `billingFields` prop). By default, as Stripe does, the country is always asked for, preselected from the browser locale, and the postal code only when the country is the US, where it is required. A hidden field is not shown and not sent. The UI does not collect street, city, or state for NMI.

Card number, expiration, and CVC remain inside NMI Collect.js cross-origin
iframes. NMI owns those inner inputs, including their browser-autofill behavior;
host markup cannot assign `cc-number`, `cc-exp`, or `cc-csc` to them. The
Collect.js configuration supplies the supported field titles and placeholders,
and the outer host page provides stable labelled containers. Verify saved-card
autofill against the real gateway in each supported browser because a DOM unit
test cannot inspect or control the cross-origin fields.

A PSP that takes cards on OpenRails itself (`card_entry: server`, PCI SAQ D / SAQ A-EP) takes no new card on an invoice or checkout: those take tokens only, and `InvoicePayment` and `CheckoutPayment` offer such a PSP's saved cards, which pay by reference. The card is saved first with `SavePaymentMethod`, which renders raw-PAN card fields only with `serverCardEntry={true}`; `AccountBilling`, `PaymentMethodsPanel` and `SubscriptionsPanel` pass the same opt-in to it. The default is off (SAQ A).

A new-card payment sends the one-time `token` and its `psp_id` plus
`billing_details`: `name`, and `address` with the uppercase ISO `country` and
`postal_code` when the form asked for them. Paying with an existing saved card sends only
`payment_method_id`; it does not overwrite the stored billing identity with
empty form values.

The package never shows separate first- and last-name inputs; OpenRails
projects the one name onto provider-specific fields at the rail boundary.

## Card subscriptions

Paying the checkout session with a `token` or a `payment_method_id` charges
the first period, starts the subscription and issues a paid invoice. A new
card is saved on success. A decline returns `402` with the checkout open for
another attempt.

## Solana Pay

A Solana payment sends a `token_symbol` from `GET /v1/me/config`'s
`payment.solana.tokens`. The `solana_pay` next action supplies the URL for
the QR code and wallet link. OpenRails watches the chain. While it waits, the
form reads the checkout or invoice every three seconds and confirms it every
30 seconds. A late read response cannot replace newer state.

## Pending payment outcomes

`processing` means the provider's outcome is unresolved. When `onSettled`
reports it, wait for the verified outcome from the checkout or invoice.
Keep the payment's Idempotency-Key until it has an answer. After a network
failure, `5xx`, `idempotency_key_in_use`, `idempotency_key_reused`, or
`payment_in_progress`, the form reads the collection under the same key using
`getCheckoutSessionCollection` or `getInvoiceCollection`.
It rereads the document when the collection is still live, uses a new key when
it ends, and keeps the original key if the key made none.

## Separate card setup

`SavePaymentMethod` saves a card to the customer's account without creating a
zero-dollar purchase or announcing a completed payment. For an NMI Collect.js
PSP, it reuses the same hosted fields and submits `payment_token` with
`billing_details` (`name`, and `country` and `postal_code` when asked for) to
OpenRails's authenticated `addPaymentMethod` endpoint. Raw-PAN server card
entry (`card_entry: server`) is refused unless the host explicitly passes
`serverCardEntry={true}`. After token submission it locks the form; a failed
save mounts a fresh tokenization session.

Saving a card does not authorize a recurring charge. The host separately obtains
and displays the immutable membership quote, then asks the signed-in customer
to confirm that agreement.

Hosts should key `SavePaymentMethod` by authenticated customer and provider
identity. A customer change must unmount the old form. The underlying hosted
fields form also discards an in-flight token if its tokenization configuration
changes or save consent is withdrawn before dispatch.
