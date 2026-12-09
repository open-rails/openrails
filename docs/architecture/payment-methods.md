# Cards and payment methods

How OpenRails keeps a customer's saved cards: who holds each card (its
custodian), who charges it (a PSP on a rail), how each card changes, the
agreements under which it may be charged without the customer (mandates), and
the firewall that keeps card numbers out of OpenRails (PCI SAQ A). Checkout,
renewals and dunning charge cards; this system decides which card, under which
agreement, and keeps each card true to its vault.

## Concepts

- **Payment method** (`payment_methods`): one stored card, with `rail`, its custodian (`card_vault_id`, and `custodian` its kind), `psp_id` when that custodian is a PSP's own vault, and the `billing_details` the customer gave with it (`billing.BillingDetails`, a typed column).
- **Custodian** (`card_vaults`): the vault holding a card; every card has one. A PSP's own vault (`nmi`, `stripe`) is created with its PSP and bound to it (`card_vaults.psp_id`): only that PSP charges its cards, so a card in NMI gateway A's vault is never charged through gateway B. A neutral vault (`basis_theory`, `hyperswitch`, or `platform`, the deployment's vault, one partition per merchant) is declared by key and bound to no PSP: any PSP of the merchant on a rail it reaches (`nmi` or `stripe`), in its money class, may charge its cards. Each kind is a `custodians.Custodian` (bound or not, the rails it reaches, how a charge presents its card, the operation that erases one, whether it is asked for reissues); a merchant declares neutral custodians of a kind. Concrete custodian adapters (`internal/custodians/<custodian>`) and their vendor clients (`internal/integrations/{basistheory,hyperswitch}`) stay behind `internal/custodians` capability interfaces, enforced by `tools/lint`'s `adapterboundary` analyzer: proxy-style vaults (`basis_theory`, `platform`) implement `custodians.DetokenizingTransportProvider` and compose with each rail's `rails.RawCardCharger` (`internal/rails/nmi`, `internal/rails/stripe`) with no vendor-to-rail pairing packages, while connector-based vaults (`hyperswitch`) implement `custodians.ProxyChargerProvider` (routing NMI via `hyperswitch.Charger` and Stripe via HyperSwitch's Stripe connector).
- **Who may charge a card**: `payments.MayCharge` answers from the card's record. Routing, renewals, dunning, retries and moves of a subscription onto a card ask it; it refuses any other PSP with `409 payment_method_psp_mismatch` (`payments.ErrPSPCannotCharge`) before any provider call. The database holds a card's `custodian` and `psp_id` equal to its custodian's kind and PSP (`payment_methods_card_vault_id_custodian_fkey`, `payment_methods_card_vault_id_psp_id_fkey`, `payment_methods_psp_vault_check`).
- **Card storage**: a card PSP's `custodian`, where the cards it takes are held: its own vault, a declared custodian of its environment, or `platform`. A PSP's `takes_new_payments` decides whether new checkouts may use it.
- **`pci_compliance`**: a deployment-level setting (`saq_a` by default, or opt-in `saq_d`). Under `saq_a`, raw card input is refused (`403 direct_card_not_enabled`) and browsers tokenize with the gateway or custodian. Under `saq_d`, non-custodial NMI PSPs also accept ephemeral direct-card pass-through (`card` field on card saves, checkout sessions, and invoice payments) with no per-merchant or per-PSP toggle.
- **Status**: `requires_action`, `active`, then `closed`, `replaced` or `removed`; chargeable only when `active` (`payments.Chargeable`). A card's state is its status: nothing else on the row stops a charge.
- **Card change**: a card is changed in place. `card_changed_at` and `card_change_source` record its last change of number, expiry, brand, holder handle or network token and who reported it; `version` counts every change and advice (`updated`, `brand_changed`, `closed`, `contact_cardholder`, `gone`), and a decision computed on the card compares it.
- **Default card** (`customers.default_payment_method_id`): one per customer and merchant. A card subscription without a card of its own (`subscriptions.payment_method_id` null) follows it; a purchase's settlement makes the card paid with the default (`subscriptions.AdoptPurchaseCard`), moving every follower's recurring mandate onto it in the same transaction and queueing each following NMI schedule's payment-source swap there, which the operation executor runs (settlement calls no provider), and the purchase's subscriptions keep the card as their own only when the customer kept their default or the default cannot move there. Only the customer's or staff's explicit choice gives an existing subscription its own card.
- **Mandate** (`mdt_`, `mandates`): one agreement on one card: `recurring` (a subscription), `unscheduled` (collection on the customer's default card, one per customer) or `card_on_file` (one-click reuse); `active`, `requires_reconsent`, `revoked` or `ended`.
- **Shared card**: a card two or more customers hold on file (not `requires_action` or `removed`), each with a live subscription: one `fingerprint`, else (NMI stores none) one brand, last four and expiry. `GET /v1/shared-cards` lists them for staff, newest shared subscription first, `customer_id` keeping one customer's: separate accounts that may be one person's. It is a view, never an incident: separate accounts are not duplicates.
- **Lineage**: the ids of the transaction that stored the card (`initial_transaction_id`, `network_transaction_id`), written once on the mandate and cited by later charges. Each card also records `payment_methods.network_transaction_id` write-once from its first approved customer-initiated charge across any rail, so merchant-initiated charges through another rail on a neutral vault (for example Stripe `payment_method_options[card][mit_exemption][network_transaction_id]`) carry the scheme transaction reference.

## How it works

### Saving a card

`POST /v1/me/payment-methods` follows the card storage of the PSP it names:

- **NMI** (`RailPaymentMethodService.CreatePaymentMethod`): vault a Collect.js
  token (`CreateCustomerVault`), or when deployment `pci_compliance` is `saq_d`
  the `card` field through the `nmi_card_vault` operation, whose vault and
  billing ids derive from the operation. A `validate` that moves no money
  verifies it for reuse (`VerifyStoredCredential`); then the row and the
  `card_on_file` mandate commit together (`CreateStored`). One vault per card.
- **Stripe** (`SaveStripeCard`): a SetupIntent on the PSP's own Stripe customer
  (`psp_customers`), keyed by the card's deterministic id; a bank challenge
  answers `requires_action`, finished by `POST /v1/me/payment-methods/{id}/confirm`.
- **Basis Theory or platform vault** (`SaveTokenVaultCard`), **HyperSwitch**
  (`SaveCustodianCard`, then confirm with `ConfirmCustodianCard`).

A card saved through a PSP lands in the vault the PSP names (its `custodian`): its own, which makes the card that PSP's alone, or a neutral one. A neutral vault's card has no `psp_id`: a charge no obligation binds to a PSP goes to the one live PSP of its rail that names the vault (`payments.RoutePSP`; none or two is `ErrNoRoute`), and one an obligation binds goes through its PSP when `payments.MayCharge` allows. A save left in `requires_action` is removed after 24 hours (`payment.SetupAbandonAfter`).

### Charging under a mandate

- `payments.MandateForSubscription`, `MandateForCollection` and `CitableMandate` find the active
  mandate for the customer, card and PSP; a merchant-initiated charge without
  one is refused (`stored_credential_required`). Lineage belongs to the PSP
  account that ran the storing transaction; another account's never stands in.
- The charge operation freezes the card and mandate; `payments.RecheckMandate`
  re-validates the lineage under a share lock before sending.
- One live mandate per scope (`mandates_recurring_live_key` and its twins);
  lineage is write-once (`guard_mandate_update`). A revoked agreement emits
  `mandate.revoked` ([charge agreements](../client.md#payments-and-refunds)).

An OpenRails-run subscription renews through its `psp_id`, the account holding its recurring mandate. When its customer chooses its card or the default card it follows (paying its renewal invoice with another card does one of them), and a Basis Theory vault (the merchant's or `platform`) holds that card, the subscription first moves to the merchant's most preferred PSP for its price (`psp_routing`) that `payments.MayCharge` allows: the agreement is stored there, by a verification when the card has none on that account, and in the same transaction its `psp_id` and its open renewal invoices on the old account follow. The preference is read before that transaction; a verification the preferred PSP refuses leaves the subscription where it is. A card in a PSP's own vault, a provider-run subscription and a staff change stay where they are; a card change waits (`rebill_terms_committed`) while a renewal attempt is unresolved, which finishes on its own account.

A Stripe PSP that declares a neutral `card_vault` (`basis_theory`, `platform`, or `hyperswitch`) charges that vault's cards through the same Stripe engine PaymentIntent lifecycle: proxy vaults compose `custodians.DetokenizingTransport` with Stripe's `rails.RawCardCharger` (`api.stripe.com/v1/payment_intents` with `payment_method_data[card]` placeholders, `Idempotency-Key` passthrough, `setup_future_usage=off_session` on storing charges, 3-D Secure `requires_action`, `payment_method_options[card][mit_exemption][network_transaction_id]` on merchant-initiated renewals, and `api.stripe.com/v1/setup_intents` for zero-dollar verification), while HyperSwitch routes through its Stripe connector (`/v2/payments`). Before arming a Stripe PSP with a neutral vault, OpenRails probes raw-card API permission via `api.stripe.com/v1/tokens` with `card[number]=0` (never a valid PAN, never charging) and refuses `409 stripe_raw_card_data_not_enabled` when the Stripe account lacks raw-card access.

### Card changes

`payments.ApplyCardLifecycle` is the one writer, for every source: Stripe
`payment_method.automatically_updated` and `.updated`, NMI Account Updater
notices, Basis Theory token events, reconcile and customer edits. Each change
updates the row and its `version`, `card_changed_at` and `card_change_source`; the
subscriptions it pays log nothing (their card did not change). A report of what the card
already holds changes nothing, so a replayed notice is harmless. An NMI
recurring confirmation freezes the version it was computed on and is refused
once it moves.

- A same-brand reissue updates the card and keeps its mandates; waiting
  memberships retry on it.
- A brand change sets its mandates `requires_reconsent` (`payments.RequireMandateReconsent`)
  until the customer re-consents (`POST /v1/me/mandates/{id}/reconsent`) or pays with the card present.
- A closed account closes the card and ends its mandates; its memberships wait
  for another card and are never canceled.
- A vault that reports a card gone (Basis Theory `token.deleted` or `token.expired`) removes it: nothing can charge it again. Its mandates end, its memberships ask for another card and are never canceled, and a `card.missing` incident names it.

NMI's Automatic Card Updater replaces vault and schedule cards on its own schedule (monthly by default), never on a decline, and sends a summary (`acu.summary.automaticallyupdated`, `.closedaccount`, `.contactcustomer`) naming each card by vault and billing id or by schedule. A schedule is the card it charges. An updated card's vault is read in an `openrails.nmi_card_update` job, so the stored card takes what NMI holds and a reissue wakes the subscription waiting on it; closed-account and contact-customer advice apply in the webhook. NMI pauses a schedule on that advice: a renewal the pause leaves uncharged past NMI's rebill deadline is a fix-card decline of that period (a pull reads the card's advice; the subscription is `awaiting_method`). A card NMI holds is not reread on a decline: until the updater runs, the vault holds the declined card.

Basis Theory's Account Updater is asked about due cards only: triggers mark
`stored_card_checks`, the hourly `openrails.stored_card_refresh_due` scan (and
an expired-card decline) queues `openrails.stored_card_refresh`, which runs an
`account_updater` operation whose id is the vendor's idempotency key.

A change of a vault's `account_updater`, `account_updater_lookahead_days` or `network_tokens` marks every active card of it a live subscription renews on (`openrails.settings_follow`): the scan checks a card whose window is open now unless it was checked since the window opened, and plans the others for their window. A vault that provisions network tokens has one provisioned for each such card without one, from its stored token with no customer present; never load-bearing, a failure only warns. Turned off, the cards keep their tokens.

The operation's key is the card, its handle, its last check and the day, so a retried job or a decline beside a renewal check shares one request. The vault holds that key 24 hours, so an attempt that would be sent past the window (a hold keeps its attempt, which expiry spares) ends unsent instead: the same key then would be a new billed request (OR-J12-S201). Every check moves `account_updater_checked_at` forward, even on a clock that has not moved, so a check after another is a new request (OR-J39-S49).

A declined card's refresh that finds no new card asks for one on the subscriptions in dunning on it, within their case (`AskForDeclinedCard`); one the card still pays is asked when its own renewal declines, so each customer hears once a case. A decline that lands while a refresh of its card runs queues its own refresh after it.

A card that still expires before its subscription's renewal a week before it (`subscriptions.CardExpiringNotice`), after the updaters had their turn (the vault's ahead of the renewal, NMI's and Stripe's on their own schedules), asks its member for another: the same scan finds active subscriptions renewing within the week on such cards (`ListExpiringCardRenewals`) and queues `payment_method_update_required` with reason `card_expiring` (`AskForExpiringCard`), once per paid period like every ask for a card. Expiry is what the card's provider or vault last reported.

A card's `default_eligible` and `SetDefaultPaymentMethod` apply one rule: the card can be charged now (active and not parked), its rail charges saved cards, one PSP routes it, and an active agreement on that PSP carries the references a default cites.

An NMI subscription has one card change (`nmi_payment_source_update`) unresolved at a time (`provider_intents_open_payment_source_update_key`): another, from either route, is refused `resource_conflict` until it resolves, so two never race at NMI and leave the subscription's card apart from the vault NMI bills (OR-J12-S202).

When NMI refuses a schedule move during `SetDefaultPaymentMethod`, the new default stands, but the subscription keeps its previous card as its own, protecting it from removal. The request answers 502 `payment_method_update_failed` so the customer knows the subscription did not move.

### Removal and automated retention

`DELETE /v1/customers/{customer_id}/payment-methods/{id}` is refused while a live subscription (`active` or `past_due`, including `awaiting_method` and `unverified`), an unresolved provider stop, an unresolved operation, an in-flight charge, an open payable, or an unresolved refund uses the card. The customer's own removal is admitted against the destructive-action breaker with its operation, which counts it; a staff or host removal is admitted as `delete_payment_method` instead. Every removal — customer DELETE, staff DELETE, automated retention, and merchant purge — routes through one batch-first `Erase` entrypoint producing a durable `method_delete` operation (`custodians.Custodian.DeleteOperation`), keyed `payment_method_delete:<card id>`, dispatched by the card's custodian (`rail`). Owner and staff DELETEs still execute synchronously inline so the caller receives an immediate answer, while background workers verify and finish any ambiguous or parked operation. The transaction that admits a removal ends a live card (`RemovePaymentMethodForDeletion`), clears it as default, and sets `erasure_operation_id`; a final card keeps its status. Once the vault confirms erasure, mandates end, `erased_at`, `erased_by`, and `erasure_reason` are stamped, and the fence clears; the row stays and an erased handle cannot be saved again. A removal held by the merchant's write posture or arming waits on its `hold.controls` incident and resumes automatically when the control lifts.

Dead cards are erased automatically on the PCI DSS v4 3.2.1 retention schedule by the hourly `openrails.card_retention` worker (`closed` after 30 days, confirmed `stolen_card`/`fraudulent` declines after 45 days, `expired` 13 calendar months after the latest of expiry, last approved charge, last rotation, or last dependency ending, and superseded handles in `retired_credentials` after 7 days). Valid unexpired cards are kept until deleted by the customer or staff, and unknown-expiry legacy cards never qualify as `expired`. Due-date writers populate `retention_due_at` on save, rotation, close, and confirmed stolen/fraud declines, and a lazy batched evaluator re-checks every fact and blocker when due, rescheduling blocked cards by 30 days. Retention runs on its own 1,000/day per-merchant budget and retention-only breaker (`card_retention`) so it never blocks subscription cancels, and `openrails card-retention preview --merchant <name>` runs the same evaluator read-only. On merchant purge, only platform-held credentials (`platform` vault) are erased before row deletion; merchant-owned vaults are left untouched.

An NMI removal that NMI cannot confirm under the key that saw the card answers `needs_support`, and no retry finishes it. Its `operation.unsettled` incident names the command that does: `openrails intents resolve --merchant id:<merchant> --intent <pin_ reference> --receipt <vault id> --reason <evidence>`.

An NMI vault OpenRails will not delete whole is refused before removal is admitted, answering 400 `payment_method_delete_unsupported`, and the card stays usable.

### Card-number firewall

`cardguard.ContainsPAN` is the one detector: 13 to 19 digits in a plausible grouping, Luhn-valid and in an issued range. Only a phone field (`billing_details.phone`) exempts one unseparated run of at most 15 digits right after a `+` (an E.164 phone number), unless it has a shape only a card has: an Amex number (15 digits from 34 or 37) or a 14-digit Diners one (36, 300-305), which no calling code there numbers (`cardOnlyShape`). Unknown request fields are refused, and every field of a card save, edit or confirmation, of a checkout session create and of a payment is scanned before anything else (`refuseCardNumber`, `cardguard.PANField`; `400 invalid_param` naming the field), as are idempotency keys, external transaction ids and declared books; an unknown field named by a card number is refused without echoing it. Checkout attribution is the exception: a field holding a card number is dropped, never stored and never refusing the sale. The typed `card` field (`billing.Card`), the one field a card number belongs in, is admitted only when deployment `pci_compliance` is `saq_d` (`403 direct_card_not_enabled` / `ErrDirectCardNotEnabled`), on a non-custodial NMI PSP, and over HTTPS unless the merchant has no live card PSP (`cardFieldAdmitted` / `cardPaymentAdmitted`); it prints as `[card]`, is read only by `Unseal`, is wiped by `Zero` once NMI has it (along with request body buffers), and only brand, last four and expiry are kept.

Tables owned: `payment_methods`, `retired_credentials`, `mandates`, `card_vaults`, `psp_customers`, `stored_card_checks`.

## Interfaces

- **HTTP**: `GET /v1/customers/{customer_id}/payment-methods`, `DELETE /v1/customers/{customer_id}/payment-methods/{id}`, `PUT /v1/subscriptions/{id}/payment-method`, `GET /v1/card-vaults`, `PUT /v1/card-vaults/{key}`.
- **HTTP**: `/v1/me/payment-methods` (GET, POST), `/v1/me/payment-methods/{id}`
  (PATCH, DELETE), `POST /v1/me/payment-methods/{id}/confirm`,
  `PUT /v1/me/default-payment-method`, `GET /v1/me/mandates`,
  `POST /v1/me/mandates/{id}/reconsent`,
  `POST /v1/me/mandates/{id}/revoke`,
  `GET /v1/customers/{customer_id}/payment-methods`,
  `DELETE /v1/customers/{customer_id}/payment-methods/{id}`,
  `GET /v1/card-vaults`, `PUT /v1/card-vaults/{key}`.
- **Configuration**: a PSP's `card_vault` and `takes_new_payments`, the deployment's `pci_compliance` (`saq_a` or `saq_d`) and `card_vault` (`tenant_id`, `kv_mount`).
- **Docs**: [custody](../client.md#merchant-configuration-and-psps), [agreements](../client.md#payments-and-refunds), [limits](../standalone.md#abuse-limits).

## Guarantees

### 1. Exactly-once provider calls

Removals, server-entered cards and Account Updater requests are
`provider_intents` operations recorded before they are sent. An uncertain
removal is re-verified, never re-sent; `nmi_card_vault` holds the card only in
the request (`cardguard.WithCard`), so no retry can send it again. NMI token
saves and verifications are direct calls that move no money; a lost reply
answers `provider_outcome_unknown`.

Checks:
- OR-J12-S71: an NMI erasure completes only after provider confirmation, with no second delete.
- OR-J12-S82: a removal NMI cannot confirm names the operator command that finishes it.
- OR-J12-S223: an ambiguous card erasure is verified and completed by the background runner without sending a second delete.
- OR-J12-S01: an owned capture reference is saved and confirmed exactly once.

### 2. Agreement with providers

Every card change goes through `ApplyCardLifecycle`; a replayed event writes
nothing. An NMI Account Updater notice is a reason to read the vault. A card's
mandates end on its removal only once the provider confirms the erasure, and
each Stripe account keeps its own customer.

Checks:
- OR-J12-S13: each Stripe account charges and saves on its own customer.
- OR-J12-S08, S203: an updater answer changes the card; OR-J12-S204: a throttled vault marks nothing checked.
- OR-J12-S86: an updater's change sets the card, `card_changed_at`, its source and `version`; the same notice again changes nothing.
- OR-J12-S88: a renewal collected after its card was updated is recovered by the updated card.
- OR-J12-S20 to S22: NMI's updater summaries, by vault or schedule: a reissue resumes a schedule waiting after an expired-card decline; closed-account and contact-customer advice ask for a card and never cancel, and the schedule NMI paused for it waits for another card.
- OR-J12-S06: changing new-card custody keeps existing mandates, and the renewal uses the original vault and mandate.
- OR-J12-S89, S90: an NMI-vault card is charged through its own gateway alone; a neutral-vault card through any PSP its vault reaches.
- OR-J12-S91: a person retrying a card removal reuses its operation.
- OR-J12-S92: a card its vault reports gone stops charging with an incident and cancels nothing.
- OR-J12-S93: billing details round-trip through the customer edit.
- OR-J12-S94: a removal set aside keeps a platform card from export until a retry revives it and erases the card.
- OR-J12-S97 to S104: a card change, a default change (from two PSPs) or paying a renewal with another card moves a merchant-vault card's subscription and its open invoice to the preferred PSP, where it then renews; an attempt in flight finishes on its account; a refused verification, a staff selection, a PSP-vault card, a provider-owned subscription and an account preferred for another currency move nothing.

### 3. Exact money

Does not apply: no amount is stored here, and verifications move no money (NMI `validate`, Stripe SetupIntents).

### 4. Access control and tenant isolation

Customer routes act only on the signed-in customer's cards (`ownedPaymentMethod`
answers 404 otherwise). Admin routes need `merchant:customer:read` or
`merchant:customer:manage`; custodian routes the config pair. Every query
names `merchant_id`, and cards and mandates are tied by composite
keys (`mandates_payment_method_id_fkey` on merchant, customer and card).

Checks:
- OR-J12-S07: another customer, a read-only key and another merchant's key are refused, and another customer's path is 404.
- OR-J12-S02: a foreign, reused or stale card reference is refused.
- OR-J06-S06: custody configuration keeps tenant ownership and never echoes secrets.

### 5. Contracts match the code

Routes are declared in `internal/http/routes/payment_methods.go`,
`mandates.go` and `psps.go`, and snapshotted in `api/openapi.json`; `Client`
methods in `api/go.txt`; the custody keys and CHECKs (`custodians_binding_check`,
`payment_methods_psp_vault_check`) in `api/schema.txt`.

Checks:
- `go -C tools run ./contracts` reports no change under `api/`; OR-J12-S06 and S07 run removal over HTTP and both clients alike.

### 6. Data lifecycle

`mandates` are `Permanent`; `payment_methods`, `retired_credentials`, `card_vaults`, `psp_customers` and `stored_card_checks` are `State`. An erased card keeps its row with `erased_at`, `erased_by`, and `erasure_reason` stamped rather than deleting the row. None is partitioned.

Checks:
- Each table is in `internal/retention/tables.go` and covered by `internal/merchantarchive/schema.go`.
- Removal leaves a `removed` row and ends its mandates (OR-J12-S72). The vault a refused sale left goes by a queued `nmi_vault_discard`, which the breaker counts on its decline-cleanup allowance.

### 7. Work scales with activity

Account Updater checks are marked by triggers and read by due time (`stored_card_checks_due_at_idx`); abandoned saves through `payment_methods_requires_action_idx`; automated card retention reads only due rows through `payment_methods_retention_due_idx` and `retired_credentials_retention_due_idx`.

Checks:
- OR-J12-S10: only due cards of armed vaults are asked; OR-J12-S30: marked cards never starve a planned check; OR-J12-S31: a card expiring before its renewal asks its member a week before, once.
- OR-J12-S70: a save past its 24-hour cutoff is removed without waiting for a pass.

### 8. Abuse protection

`/v1/me/payment-methods*` is in the `payment` rate-limit bucket (40 a minute) with captcha escalation. Every card save, whatever its PSP or custodian, and every invoice payment checks the card-testing ledger (`refuseBlockedCardAttempt`, `card_attempts_blocked`) before any provider call ([limits](../standalone.md#abuse-limits)). A saved-card payment by a customer with no declines in either ledger window is not refused for its address, including in attack mode; card saves and new-card payments still consult both subjects. The firewall above refuses card numbers.

An NMI sale, card verification or rebill the customer starts (`initiated_by=customer`, or a purchase that stores nothing) carries the customer's address as `ipaddress` for NMI's fraud screening and dispute evidence (`nmi.ApplyCustomerAddress`, on the direct rail and through the Basis Theory and HyperSwitch proxies). The customer route gate attaches it (`presence`) from the resolved client IP only when the customer acts in person, and only a public address; NMI documents IPv4, so an IPv6 customer sends none. It rides the request's context into the work that request runs inline and is never stored: a merchant-initiated charge, a worker's retry and a staff action send none.

Checks:
- OR-J12-S12 and OR-J38-S36: the detector's ranges, and numeric references that are not cards.
- OR-J12-S05: no card number, security code or secret in outputs or logs.
- OR-J12-S14: a card number in any billing detail of a token save or an invoice payment, in a token, a return URL or a token symbol is refused, and NMI sees nothing.
- OR-J12-S15: a customer the ledger blocks is refused before HyperSwitch is asked; `CreatePaymentMethod` checks the ledger once, before choosing a branch.
- OR-J12-S16: an E.164 phone, a UUID, a Solana address and a numeric order id pass on card saves, edits, confirmations and invoice pays, each of which refuses a card number; no request header is stored on a card.
- OR-J12-S83: a customer's purchase and card save reach NMI with its forwarded address; a save relayed from a private network or made over IPv6, and the engine's renewal, with none.

### 9. Destructive-action safeguards

Automated vault erasure applies only to confirmed dead cards (`closed`, `compromised`, `expired`) and superseded handles (`retired_credentials`) with no active dependency or blocker, independently re-verified at admission under row and handle locks; valid unexpired cards are kept until deleted by the customer or staff. Automated retention runs on its own 1,000/day per-merchant cap and retention-only breaker (`card_retention`), respects write posture and destructive arming, and never consumes the shared destructive-action breaker. A customer's removal and a staff one (a destructive admission, OR-J34-S34) count against the shared destructive-action breaker; every removal is attributed by `origin` and `actor`, and a user-origin removal must be the signed-in customer's (`validatePaymentMethodDeleteAuthority`).

Checks:
- OR-J12-S07: under a `readonly` write posture a removal sends nothing.
- OR-J12-S06: removal is refused while a subscription uses the card.
- `requestedPaymentMethodDelete` (`internal/intents/payment_method_delete_authority.go`) is the only path past the merchant's destructive arming.

## Tests

- J12: OR-J12-S01 to S04, S15 (`TestPaymentMethodContracts`), S05 (`TestFinancialFailures`), S06 (`TestMerchantOwnedBasisTheoryCardLifecycle`), S07, S71 (`TestMerchantCardRemoval`), S08 to S11, S30 (`TestStoredCardRefresh`), S20 to S22 (`TestNMIAccountUpdater`), S12, S14, S16 (`TestCardGuard`), S13 (`TestStripeCustomerPerAccount`), S70 (`TestInvoiceExpiryClock`), S89 to S94 (`TestCardCustody`), S212 (`TestHyperSwitchProxy`), S217 to S220 (`TestNeutralVaultStripeCharges`).
- Custody and imports: OR-J06-S06 (`TestMerchantCustodyConfiguration`), OR-J38-S36 (`TestCardGuard`).
- Agreements: OR-J14-S06 (`TestRenewalAgreements`), OR-J17-S04 (`TestCancellationRecoveryContracts`), OR-J26-S58 (`TestUsageBillingContracts`), OR-J16-S02 (`TestDunning`: a healthy card does not revive a terminal decline).

Package tests cover `internal/integrations/basistheory/accountupdater_test.go`, `internal/custodians/basistheory/detokenizing_transport_test.go`, `internal/rails/nmi/raw_card_test.go`, `internal/rails/stripe/raw_card_test.go`, `internal/integrations/hyperswitch/stripe_connector_test.go`, and `billing/card_test.go` (the card's redaction).

Gaps:

- No scenario covers HyperSwitch session capture, Stripe card-updater events, re-consent after a brand change, or a card edit's expiry.
- No test asserts the stored-credential fields NMI receives (`initiated_by`, `stored_credential_indicator`, `initial_transaction_id`), though `nmimock` records them.
- The `payment` bucket and the customer-action budget have no scenario here.
