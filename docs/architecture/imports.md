# Imports

How a merchant's existing subscribers, cards and payment history come into
OpenRails. A PSP import reads them from the provider, read-only, stages them,
links them to customers and lands what a person applies. A billing-book import
lands facts a host declares about its legacy book at an `as_of` horizon. Both
land through `billingimport.Import`, which classifies every subscription with
the decider webhooks and pulls use.

## Concepts

- **PSP import** (`pim_`, `psp_imports`): one read-only pull of one PSP; `pulling`, `pulled`, `applying`, `applied` or `failed`.
- **Staged record** (`pir_`, `psp_import_records`): a provider `customer` (a vault and its cards), `subscription` or `transaction`, with its identity facts.
- **Record state**: `unmatched`, `conflict`, `linked`, `imported`, `blocked`, or `held` (OpenRails already holds it).
- **Rule**: one fact (`email`, `invoice_id`, `mdf.<field>`, `metadata.<key>`, …) looked up `via` `directory`, `mapping` or `customer_id`.
- **Mapping** (`psp_import_mappings`): the merchant's own identifiers mapped to its customers.
- **Provider price**: a price bound to a provider plan (`price_psp_bindings`); a subscription lands only on one.
- **Observed catalog** (`provider_catalog_objects`): the PSP's products, prices and plans as last observed.
- **Basis** (`psp_import_basis`): every subscription of the PSP at its row version, recorded before the roster read.
- **Declared book** (`billing.DeclaredBilling`): customers, payment methods, PSP customers, subscriptions, transactions, purchases, historical payments and admin grants, true at `as_of`.
- **Facts authority** (`subscriptions.facts_authority`): `host` or `provider`, changing one way only, host to provider.

## How it works

### PSP import

`internal/pspimport`. Each step (`StepPull`, `StepRelink`, `StepApply`) is an
`openrails.psp_import` River job on its own `psp_import` queue.

1. **Create** (`Importer.Create`): a person names the PSP and rules; the row and
   its job commit together. One import per PSP pulls or applies at a time
   (`psp_imports_in_flight_key`, `409 psp_import_in_progress`). Loading or
   rotating a PSP pulls nothing. Solana has no import.
2. **Pull** (`Importer.Pull`): record the basis; list the catalog; read the
   roster and check it (`plausibleRoster`: an NMI roster under a tenth of the
   live book fails with `pull_roster_implausible`); stage records; read history
   in 30-day windows, committing `history_through` after each. Then link,
   classify held records and propose the differences as `pull.*` findings
   tagged `pull_id`.
3. **Link** (`Importer.Link`): manual links (`manual_customer_id`) and CCBill
   price picks (`manual_price_id`), then a relink without reading the provider.
   Customers link first, then subscriptions, then transactions; every rule and
   parent must agree, or the record is a `conflict`.
4. **Apply** (`Importer.RequestApply`, `Importer.Apply`): re-classify, so a row
   that landed since the pull is held; land linked customers, 50 per book,
   through `billingimport.Import` with `reconcile.ProviderFacts` at the pull's
   horizon; approve the access-keeping corrections (`ListPullCorrections`) in
   one approval run; flip unchanged host rows to `provider` (`FlipPSPImportBasis`).
5. **Delete**: removes the import, records and basis; what landed stays.

Per rail: NMI reads v5 customers and subscriptions and the Query API reports; a
live schedule lands with its own terms as an accepted schedule, and a sale no
subscription holds as a `DeclaredHistoricalPayment`. Stripe reads customers,
cards, subscriptions in every status, charges, refunds and invoices; a linked
customer lands in `psp_customers`.

CCBill reads DataLink's `ACTIVEMEMBERS` roster, in the guide's default fields or the eight an account may select instead (sub-account, subscription ID, timestamp, username, email, status, next rebill and expire date), and its daily signups and rebills; any other roster layout is refused. DataLink's amounts are USD accounting amounts ([guide](https://ccbill.com/doc/data-link-extract-system-user-guide)): a member lands on a picked price, else on the one recurring provider price its latest rebill and cadence match when all the PSP's prices are in USD, and a rebill of a price in another currency is never booked from it.

An import's book skips every held row (`reconcile.SkippedHeld`) and proposes its
differences instead; a host book skips `provider` rows
(`reconcile.SkippedProviderAuthority`). So provider facts win in either order.
While an import is pulling or holds a subscription staged it owns it
(`parking.ImportOwns`): converge adopts nothing and the park raises no finding.
Failing or deleting the import wakes those parks (`parking.WakeImportOwned`).
An unheld live NMI schedule seen by webhook lands through
`Importer.AdoptNMISubscription`.

### Billing-book import

`internal/billingimport`, through `Client.ImportBilling` or
`POST /v1/merchant/billing-import`.

1. Refuse card numbers in declared references (`rejectDeclaredPANs`), then, in
   one merchant transaction: customers, payment methods, PSP customers,
   transactions (a charge whose NMI or CCBill id is not digits becomes a finding,
   not a payment; an approved one without an amount, a `provider_charge_attributions`
   row), transaction refs, subscriptions (`reconcile.ImportDeclaredSubscriptions`), mandates, admin grants.
2. After commit, each in a short transaction: provider bill history
   (`reconcile.RecordDeclaredHistory`; `provider_pre_schedule` for a charge
   before the first accepted cycle), purchases, historical payments.

An import never invents what its source does not hold; a provider read fills what it can, and where the two disagree on what the provider records, the provider wins.

- A declared `end` is settled history: `at` (when access ends or ended), `reason` (`user_canceled`, `chargeback`, `payment_failed` or `unknown`) and `canceled_at`, the decision, only when the source recorded it (never after `as_of` or `at`). An `unknown` reason lands cancel type `unknown`, from a host's book or a PSP import alike, which a provider read or a later book refines; it is not `involuntary` churn, which needs a failed payment. The paid period ends at the paid-through. Its start is stored only for the subscription's first period (its own start, the paid-through within one cycle of its price); any other start is unknown, `current_period_starts_at` NULL, never derived: its access runs from the book's `as_of` to the end (a period that ended before `as_of` from the start of a paid bill of it, else it grants nothing), its cycle is the price's, and the next provider read or renewal writes the period. A canceled member's runway past `as_of` is a claim: its access is kept until its end or until a provider read settles it. An end the source did not date (`at` omitted) lands canceled with `ended_at` NULL and `last_seen_at` the latest evidence the book holds that it was live (a charge attempt, its cancel, else when it is known to exist from): it grants nothing, adds no MRR and no churn, the API shows no `ended_at`, and `life.import.end_unknown` (evidence `last_seen`) stays open until a later book dates it, or CCBill's expiry does; the churn then lands at that end. NMI records no end of a deleted schedule: its latest approved charge only raises `last_seen_at`. A later book that ends a row an earlier one held live lands that end at its own date, decision and reason: its churn at that end with that reason, never at the book's `as_of` (an undated one adds no MRR and no churn, its history written again as a first import's), its decision when the book records it. A cancel at period end whose decision the source did not date is an undated decision (`subscription_cancellations.decided_at` NULL, `first_seen_at` the book's `as_of`): it counts in no range's `cancellations`.
- A subscription without an end lands `unverified` and the decider resolves it at `as_of`. A live NMI or CCBill schedule without `accepted_schedule` takes its price's whole-day cadence as its terms only where the book proves its billing day: an approved charge of the price's amount on the day a cycle before the paid-through, or one whose stated next billing date is the paid-through; a charge elsewhere in the cycle anchors nothing, and `life.import.schedule_unresolved` keeps its receipts unresolved until its terms are declared or a provider read accepts them. A paid-through no declared approved charge of its cycle covers is the source's claim (`subscription_paid_through_claims`): the row stays `unverified`, its access kept, until the verifier's read of its provider settles it, from positive evidence only. A payment of the claimed cycle confirms it. An approved charge whose cycle ends short of it (NMI's next charge date proves no payment) refutes it: the period runs from that charge's own date through its price's cycle (to NMI's next charge date when that charge paid the cycle ending there), access beyond it ends, and `life.import.paid_through_refuted` says so, but only through the pass's cancel gate (an armed merchant, within the cancellation budget); held, the claim and its access stand and the finding says why. A read whose window holds only the schedule's declines, or its deletion tombstone, is read back to the subscription's start (its whole record when the start is unknown) for the charge that paid it: the read's floor is no paid-through. A record with no approved charge corrects nothing: the claim and its access stand, and the finding says NMI records none (`provider_paid_through` null). NMI's E_NOT_FOUND for a schedule proves nothing (the id may be another account's, or the key another gateway's): the row is decided from nothing NMI did not show, and `pull.subscription.provider_absent` says so.
- A transaction ref (`transaction_refs`) is an NMI charge known only by id and customer, and the schedule its source recorded it on when it has one (`rail_subscription_id`, a subscription of that customer the book or an earlier one imported). The charge attribution read takes its amount, date and outcome from NMI's transaction report, and its subscription from the schedule NMI's record ties it to: the schedule the transaction names, else the one of the customer's schedules a report filtered by schedule returns it for. A legacy member's schedules share one order id and one card, so neither says which schedule a charge was on. Without NMI's tie the ref's own schedule stands; where the two differ NMI's wins and `life.import.transaction_reattributed` says so. The same holds for an amount-less charge a book attached to a subscription. An approved charge on no subscription, or on one with no accepted schedule (once a missing price had seven days to arrive), is the customer's payment, with no access and no period. NMI's record must charge a card vault the customer holds on the PSP, or the one its subscription bills; otherwise no payment is recorded and the charge stays `life.import.transaction_unverified`. NMI answering nothing is no evidence: a later book declaring the ref again reopens one given up as unresolvable. A ref of a charge already declared for, or recorded as a payment of, another customer, or naming another customer's or no imported subscription, is refused alone (`Blocked` under its `source_id`, else its transaction id, and a `life.import.transaction_ref_refused` finding); the rest of the book lands.
- A book's `reported_attempts` are the charge attempts its source logged, outcome and time only: each a `renewal` or a `checkout`, with the schedule it was for and NMI's id when the source kept them. A renewal attempt is placed on the rebill cycle it tried to collect (the schedule it names, else the customer's one subscription on the PSP whose life spans it; the first renewal due a cycle after the start, an approval or a charge in the next cycle's opening moving the due date on) and counts in the renewal outcome measures (`rebills` and its rates, `expected_rebill_rate`, evidence `host_reported`) until NMI's record replaces it: the record of its id, which a ref reads, or a read of its cycle for one with no id. A contradiction raises `life.import.reported_attempt_corrected`; NMI's record wins. A checkout attempt is kept and counts in no renewal measure. Neither records a payment, a ledger entry or revenue, nor any end's reason: an imported end of unknown reason stays unknown however its reported declines run, until a provider's read or a later book records one.
- A provider-run subscription (NMI, CCBill, Stripe) whose price the source does not know omits `price` and names the `product` it grants (exactly one of the two). It lands `unverified` with no price, its access through the paid period its source records, its paid-through a claim; it adds no MRR (`unpriced_subscriptions` counts it), no bill holds its receipts, and its provider's renewal is the customer's payment at the provider's amount on a bill naming the product at no price, extending access to the provider's next billing date; no dunning or decline moves it until the price is known (`life.import.price_unknown`). The import queues a read of each NMI subscription it declared (`psp_reads`, read in NMI's batches by `openrails.psp_reads`, [provider reads](payment-providers.md#batched-reads)) and one recovery read for its other rails (`openrails.import_recovery`; a PSP without credentials holds it until they are added, [held PSPs](payment-providers.md#posture)): an NMI schedule's plan maps to the PSP's provider price billing its amount for that product; CCBill's own records name it (below); Stripe, or a plan that maps to none, keeps the finding with the reason, and a later book stating the price fills it in. A charge known by id waits up to seven days for the price.
- A start the source did not record (`started_at` omitted) is unknown: `started_at` is NULL and `first_seen_at` holds the earliest evidence the book holds that it had begun (a declared transaction of it, its cancel or end, else `as_of`; a paid-through and the cycle before it are no evidence). Its MRR enters as an `opening` movement there, never new MRR or a new subscriber, and its customer's cohort is unknown. The API shows no `started_at`, and `life.import.start_unknown` (evidence `first_seen`) stays open until NMI's schedule (its start date, deleted schedules included), CCBill's signup or a later book states it. NMI's start date is its schedule's: an approved sale of its customer before it (a signup the schedule followed) makes it a bound, `first_seen_at` moving to it and the finding naming that sale (`earlier_sale`), never the start. A stated start later than the evidence (a charge the record holds) is not the subscription's own: it is not stored, and the finding names both (`provider_start`).
- Either fill-in writes the subscription's MRR history again from its start (`billing.restate_mrr_history`), never at the read.
- On CCBill, whose reads name no billing option, CCBill's own records state what the source did not, and nothing else does. A record's terms name the price: the one provider price of the subscription's product on its PSP (archived ones too) billing what the record states, the record its evidence on the resolved `life.import.price_unknown`; none, or several, keep it unknown, the finding naming the terms or the prices. A RenewalSuccess states its billed amount, currency and cycle (its renewal date to the next); a subscription with no accepted schedule then takes the one those days state, so that renewal and the next bill the price. DataLink's NEW row states the signup's initial and recurring amounts and days, its REBILL row an amount alone, both accounting amounts in USD: beside a price of the product in another currency they name none. The recovery read takes CCBill's status read (`viewSubscriptionStatus`, no DataLink slot) for a start or end the source did not record and for an end of `unknown` reason: `signupDate` is the start, an inactive subscription's `expirationDate` its end, and the reason is the member's cancel (its chargeback count dates no chargeback, so it states none), dated by `cancelDate`: status 1 (CCBill documents it as the customer's cancel), or a cancel dated before the paid time ran out with no refund or void, since CCBill records a failed rebill's cancel when it runs out. A cancel on or after that day, beside a refund or void, or none stays `unknown`. A PSP whose subscriptions still wait for their price or start then has its DataLink history read back from now (`openrails.ccbill_history`), a day per request, a live account's an hour apart and only while its refresh is less than a day behind, to a day before the earliest known start still waiting, resuming from the PSP's `history` watermark. A start the source did not record bounds nothing (the import's placeholder is no evidence of when it began): while one waits, the read goes on until DataLink's history ends, 400 days, longer than any cycle, with no row before the earliest day DataLink answered with one; a CHARGEBACK row dated within the subscription's last paid period (from its period start, else a cycle of its price before its end, else the day before its end, to a day past the end) is its end's reason, an earlier one none, and a CANCELLATION or EXPIRE row's cancel before its expiry is the member's. Each CCBill refresh applies the rows it reads the same way. Nothing recovered overwrites a recorded fact, cuts or grants access, or writes to CCBill; a recovered reason refines the churn its end wrote.
- A sale line whose price the source did not record omits `price` and names the `product` sold (exactly one of the two); it grants access only through its `access_ends_at`. A purchase whose amount the source did not record omits `amount` and every line's `unit_amount` (all or none). It lands in `unpriced_purchases` with its lines and settlement, grants the access its lines bought (an import grant per product), and records no bill, payment or ledger entry (`life.import.purchase_amount_unknown`; `unpriced_purchases` measure). A later book stating the amount records the sale and its payment once; the purchase's grant then holds its access. A Solana sale is read by its signature (`openrails.import_recovery`): a USD sale its transaction paid in its network's USDC takes that quantity as its amount (USDC is USD 1:1, as the Solana rail bills it); one paid in SOL or another token stays unknown, since no rate is read, its finding saying what the chain shows, as does a transaction the chain dates more than a day from the sale. The settlement names the wallet the token left, not the fee payer.
- An admin grant whose start the source did not record (`starts_at` omitted) stays unknown: `grants.starts_at` is NULL and `first_seen_at` is when OpenRails first recorded it (the book's `as_of`); its window runs from there to its end or indefinitely, so access is unchanged. Its window reads no `starts_at`, access tenure through it is null, and `entitled_customers` counts it only from that record. Nothing fills it in; its end must be after that record (`Blocked` otherwise).
- A payment method the book does not date (`created_at` omitted) is dated when OpenRails recorded it, never by the book's `as_of`. `dunning.next_retry_at` is not read: OpenRails schedules the next attempt by the merchant's dunning policy from `retries` and `last_retry_at`.
- A recurring mandate cites the agreement a book names (`recurring_transaction_id`) only once NMI's record shows an approved sale on the card that NMI's recurring engine did not make; until then the schedule's mandate cites nothing and its declines are not retried (`life.import.anchor_unconfirmed` when NMI refutes it). An agreement the book states as an approved sale is cited at once, as is the schedule's earliest approved sale the book states when it falls on the recorded start's day; any other earliest sale waits for NMI's record as a named agreement does (the book may not reach back to the signup). No source records when the customer consented: an imported mandate's `accepted_at` is null.
An end whose schedule may still bill (`schedule_live`, or a decline that spends dunning) is an end claim (`subscription_end_claims`), its product held; so is an NMI end of `unknown` reason or of a failed payment, and an NMI runway past `as_of`, their product not held. Once the PSP can be read, its catch-up reads each claimed NMI schedule. A member's own cancel stands: the provider's later charges are recorded on the canceled subscription, grant nothing, each refund is a `refund_charge_after_cancel` proposal, and the schedule is stopped; any other end is refuted by an approved charge on that same schedule after it, which makes the subscription live again with `life.import.end_contradicted`, its period the one that charge paid, while NMI holds the schedule; one NMI's record shows deleted stays ended at its own end, the finding saying so. A runway the provider's payments do not cover ends where they do, never before now, through the cancel gate (`life.import.runway_refuted`). A schedule with no approved charge a dunning window past the end is a `cancel_provider_schedule` proposal a person approves; a schedule NMI's record shows deleted frees the product; one NMI says it never held is read again a day on. An unknown reason takes NMI's evidence: more than one decline from a cycle before the end, the schedule's last attempts, with no approved charge after them and the schedule deleted, make it `expired` (its cancel feedback saying so; an undated decision stays undated), and the churn its end wrote is refined with it (an `unknown` MRR cause is the one a movement may change, once). The same rule holds on every rail and path: CCBill's rebill after a member's cancel is recorded and its refund proposed, never a restore, unless the member reactivated at CCBill; a pull that sees a charge after a final cancel proposes its refund.

After an import, the access report (`openrails merchant access-report`, [standalone.md](../standalone.md#access-report)) reads every subscription holding access from its provider by id, as the verifier does, and gives each a verdict against what the import recorded: `current`, `ended`, `conflict` (the provider records less, and wins), `legacy_claim` (only the source's word holds the access) or `unread` (its PSP is not armed). It changes nothing: an access its provider's record does not cover, and a live subscription its provider ended, are proposals a person approves through the pending actions.
`subscriptions_exhaustive` claims the book is whole and needs
`expected_subscriptions` to equal the count; an omitted row is never visited.
A transaction naming no `type`, or a subscription its book does not declare, or one more than one of its subscriptions declares (a CCBill id also without its leading zeros), refuses the book. A live NMI schedule with no
recurring anchor stays provider-collected (`life.import.no_recurring_anchor`).

Tables owned: `psp_imports`, `psp_import_records`, `psp_import_basis`,
`psp_import_mappings`, `provider_catalog_objects`, `provider_charge_attributions`, `unpriced_purchases`.

## Interfaces

- **Go** (`*Client`): `CreatePSPImport`, `ListPSPImports`, `GetPSPImport`,
  `UpdatePSPImport`, `DeletePSPImport`, `ListPSPImportRecords`, `LinkPSPImport`,
  `ApplyPSPImport`, `SetPSPImportMappings`, `ListProviderCatalog`,
  `ListParkedSubscriptions`, `CreateProviderPrice`, `ImportBilling`.
- **HTTP** (`MerchantConfig`; `merchant:config:read` or `merchant:config:manage`):
  `/v1/merchant/psp-imports`, `/v1/merchant/psp-imports/{id}`,
  `GET /v1/merchant/psp-imports/{id}/records`,
  `POST /v1/merchant/psp-imports/{id}/link`,
  `POST /v1/merchant/psp-imports/{id}/apply` (`Person: true`),
  `POST /v1/merchant/psp-import-mappings`, `GET /v1/merchant/provider-catalog`,
  `POST /v1/merchant/billing-import`; proposals by `GET /v1/merchant/pending-actions/proposals` (`merchant:pending-actions:read`).
- **CLI**: `openrails proposals list --pull`, `openrails undo-run`; no import
  command. **Docs**: [PSP import](../client.md#imports-and-archives), [batch import](../client.md#imports-and-archives).

## Guarantees

### 1. Exactly-once provider calls

A PSP import and an adoption only read; a billing-book import calls no
provider and queues no provider write: its lifecycle's provider-cancel scheduler is `reconcile.EndClaims`, which records the end claim instead.

Checks:
- `internal/pspimport/pull.go` sets `ReadOnly` on the NMI and DataLink clients and reads Stripe through `ReadOnlyClient`.
- OR-J15-S81 to S84: a claimed end NMI still charges lands live, one it holds without a charge is a proposal sent only once a person approves, one it no longer holds needs nothing, and a host book's end of no recorded reason lands `unknown`.
- OR-J54-S01 to S03: the access report sorts NMI and CCBill subscriptions by their provider's record, changes nothing, reports a PSP without credentials unread, and its proposals apply through the pending actions.
- OR-J15-S89 to S93: a claimed paid-through stays `unverified` until NMI's payments correct it (S89); a transaction ref takes NMI's facts and the schedule NMI ties it to, and another customer's is refused alone (S90); a mandate cites a named agreement only once NMI confirms it (S91); an unknown end lands undated and churns `unknown`, a future cancel is refused (S92); NMI's declines recover it as a failed payment (S93).
- OR-J15-S94 to S96: a subscription of unknown price lands `unverified` without MRR and takes its price from NMI's plan, its history from its start (S94); a start the source did not record stays NULL, its MRR opening at the book's earliest evidence, until NMI's start date writes the history again from it (S95); a sale of unknown amount grants its access and no money until a later book states it (S96); a canceled member's runway ending many cycles ahead is entitled until its end, not after (S97); a Solana sale of unknown amount takes its USDC quantity from the chain, a SOL one stays unknown (S98).
- OR-J59-S01 to S11: a later book's dated end churns at that end of its reason, decided when the book says (S01); its undated end adds no churn or MRR, its decision undated (S02); an imported cancel of no recorded date counts in no range's `cancellations` (S03); a derived schedule anchors only on a charge on its billing day (S04); a first sale off the recorded start's day is cited only once NMI confirms it (S05); an imported mandate records no consent date (S06); a transaction of no type refuses the book (S07); a receipt's MRR is what it paid (S08); an unknown start's earliest receipt is of unknown kind (S09); NRR and GRR lose at most the base's MRR (S10); a card expiring before a claimed renewal is no risk (S11).
- OR-J60-S01 to S12: a claim whose read holds only declines is paid by the charge read back, its period from that charge (S01); a schedule with no approved charge leaves the claim standing (S02); a deleted schedule charged after a claimed end is not revived (S03); NMI's start after an earlier sale of its customer only bounds the start (S04); a declined month splits no inferred schedule and a vault NMI lists infers none (S05); a Stripe subscription none of whose charges the history holds ends undated (S06); a CCBill schedule bills the days CCBill states (S07); a Stripe subscription recorded late keeps Stripe's start and is not announced (S08), as does one a reconcile creates (S09); a resume dates no unknown period start (S10); a CCBill decline's attempt records no amount it was not given (S11); a paused Stripe subscription lands live (S12).
- OR-J58-S01 to S09: a book without starts stores NULL with its evidence (`first_seen_at`), and an unknown period start as NULL, access held to the paid-through (S01); an unknown start enters MRR as `opening`, never new MRR or a subscriber gain, its cohort unknown (S02); NMI's start date turns the opening into `new` at the real start (S03), unless it is later than a charge the record holds (S04); an undated end stores `ended_at` NULL with `last_seen_at`, no access, MRR or churn, NMI's later charge raising that bound and dating no end (S05); over a week spanning the import, `net_new_mrr` and `net_new_members` count only the member who began in it (S06); a start a later book states after a scheduled end has passed writes the history again with that end counted once (S07); a period of unknown start that ended before the book grants access only from a paid bill of it, else none (S08); access that begins on a renewal grace is an opening, not a join, and an ended membership none of whose access is recorded moves no member (S09).
- OR-J55-S20 to S24: a charge known by id lands on the schedule NMI ties it to, not the member's newest one sharing its order id, and a sale on no schedule is the customer's payment (S20); the book's schedule stands where NMI ties it to none, NMI's wins where it ties it to another, and another customer's schedule is refused (S21); a charge on a card the customer does not hold records nothing (S22); a ref NMI did not answer for is read again when a later book declares it (S23); a charge of a schedule with no accepted terms is the customer's payment of no period (S24).
- OR-J55-S01 to S12: a sale of no recorded price names its product and takes its USDC amount and sender from the chain (S01); NMI's not-found decides nothing (S02); a refuted claim waits for the cancel gate (S03); a runway is a claim NMI's payments settle (S04); a renewal of a subscription of unknown price extends access on CCBill (S05) and NMI (S06); a member's cancel stands against a later charge and any other end yields to it, on NMI (S07), CCBill (S08) and Stripe (S13); an undated end adds no MRR, and NMI dates its start, never its end (S09); a later book's end lands its own dates (S10); one decline is no failed payment (S11); a transaction outside its book is refused (S12), as is one whose subscription id two of its subscriptions declare (S15).
- OR-J56-S01 to S10: CCBill's renewal names the one price billing its amount, currency and cycle and states its schedule (S01); one two prices bill, or none, names none (S02); CCBill's status read states a start and a member's cancel, and nothing it does not (its chargeback count dates none) (S03); DataLink's history names prices and reasons back to the earliest start waiting, a chargeback only within the last paid period (S04); a live account's history waits for current state and reads a day an hour, each day once (S05); a refresh's rebill names the price (S06); a CCBill cancel, by callback (S07) or refresh (S08), is its member's only where CCBill dates it inside the paid period; an unknown start bounds no history read, which goes back until DataLink's history ends (S09); a DataLink rebill's USD accounting amount names no price beside one in another currency and is never booked in it (S10).
- Every `TestPSPImport` case asserts the `stripemock` and `ccbillmock` fakes record no `Mutations` and NMI saw no write; OR-J38-S35 asserts the same for an applied correction.

### 2. Agreement with providers

Nothing is guessed: an unlinked or conflicting record, or one on an unmapped
plan, stays staged. A state change is proposed only for a row still at its
basis version, and Apply re-classifies. Absence counts only from an exhaustive
roster (non-empty, not CCBill) that passes the NMI breaker.

Checks:
- `FlipPSPImportBasis` updates only rows whose `row_version` is unchanged.
- OR-J38-S20, S23, S24, S26, S29; OR-J38-S37 to S40 for CCBill ids stored without a leading zero.

### 3. Exact money

Provider decimals are read in the mapped price's currency
(`moneyutil.DecimalToRailMinor`, then `RailMinorToNative`); an amount not exact
in it blocks the record. Declared transactions must be whole minor units
(`NativeToRailMinorExact`); a schedule in another currency than its price is
refused.

Checks:
- OR-J38-S42: NMI `1000.00` lands as 1000 JPY and `12.50` as 12.50 EUR; an inexact amount stays blocked.
- OR-J38-S03; `denominate` (`internal/pspimport/apply.go`) returns a blocking reason, never a rounded amount.

### 4. Access control and tenant isolation

Every route is `MerchantConfig` with a read or manage permission, and Apply is `Person: true` (`403 person_required` for an API key or personal access token). Jobs run in their merchant's scope, queries name `merchant_id`, and records reach their import by composite key.

Checks:
- OR-J38-S27: only a person or the in-process host applies or approves; OR-J38-S34: a configuration reader writes nothing.
- `internal/db/queries/psp_imports.sql` filters every statement on `merchant_id`.

### 5. Contracts match the code

Routes are declared in `internal/http/routes/merchant.go` and snapshotted in
`api/openapi.json`, `Client` methods in `api/go.txt`, tables in
`api/schema.txt`. In-process and remote clients share the methods.

Checks:
- `go run ./scripts/contracts` reports no change under `api/`.
- `psp_imports_status_check` and `psp_import_records_state_check` fix the statuses and states.

### 6. Data lifecycle

`psp_imports`, `psp_import_records` and
`psp_import_basis` are `State` and go when a person deletes the import;
`psp_import_mappings` (until replaced) and `provider_catalog_objects` (the latest
observation) are `State` and outlive it; `provider_charge_attributions` is
`Permanent`. None is partitioned.

Checks:
- Each table is in `retention.Tables` and in `internal/merchantarchive/owned_tables.go`.
- Deleting an import cascades to its records and basis and sets `reconciliation_findings.pull_id` to NULL.

### 7. Work scales with activity

Nothing pulls on a schedule; only `Importer.Create` queues a pull, and history
resumes from `history_through`. Charge attributions read only declared rows,
once due. One pull reads the whole PSP, by design.

A billing book lands by the batch: what its rows name (prices, cards, products, price bindings, the provider ids OpenRails holds, the attributions and payments of its transaction refs, the customers' ungranted subscriptions) is read once, its transaction refs are declared in one statement, and its new ended subscriptions with no charge in the book are written together. Only a live or charged row runs the per-row decider and receipt path. A merchant's books still land one at a time: two would contend on its PSPs' freshness rows and its MRR lock, and their cancels must be weighed against one cancellation cap.

Checks:
- `internal/river/periodic.go` declares no import job; OR-J38-S06 and S12 pull nothing on load or rotation.
- OR-J38-S09: a retried pull resumes without re-reading the roster; OR-J21-S60: one attribution read per import.
- OR-J55-S25: a legacy book costs a bounded number of statements per row, the same at twice the batch; OR-J40-S63: a payment's ledger legs are read without a scan per leg.

### 8. Abuse protection

Staff routes only; no public or customer entry point. A declared book is
scanned for card numbers before anything is written (`rejectDeclaredPANs`,
`cardguard.ContainsPAN`), and bodies are capped at 1 MiB.

Checks:
- OR-J38-S36: numeric CCBill references pass, real card numbers are refused.
- `internal/billingimport/pan_firewall.go` lists the fields it scans.

### 9. Destructive-action safeguards

Apply approves only corrections that keep access, never one a person dismissed. Cancels, past due, refunds and product moves wait for `ApproveProposals`, which admits each cancel through the destructive policy and spends the actor's allowance. Each Apply is one approval run in its requester's name, reversible by `openrails undo-run`. A billing-book import is one merchant-level command (`reconcile.DeclaredBook`): its cancels, the terminal declines it lands and its owed provider stops are `cancel_subscription` actions in the caller's name, admitted and started together (`destructive.Admissions.StartMerchantOperation`) against the merchant's and the deployment's budgets, not the caller's. Every cancel and terminal decline waits for the merchant's destructive arming, and one of a row the book did not create also for its PSP's cancellation cap, all or nothing: a held cancel parks the row `unverified`, a held terminal decline raises `life.terminal_outcome.held`. A book larger than the merchant's remaining budget is refused with 429 `rate_limit_exceeded` and `Retry-After`, opening no hold: a large migration runs in process, where the host's own work spends no allowance. A merchant's books land one at a time, and a landing that fails after its admission, or whose admission's answer is lost, finishes its actions with no effect (`AbandonMerchantOperation`, which waits for an action's row without the deployment's admission lock). Absence cancels need `subscriptions_exhaustive` with a matching `expected_subscriptions`. A `failed` import is refused; a person creates it again.

Checks:
- `ListPullCorrections` (`internal/db/queries/reconciliation.sql`) selects only access-keeping kinds; OR-J38-S21, S25, S28, S32.
- OR-J38-S71: proposal cancels spend the allowance once per subscription; a replay spends nothing.
- OR-J34-S40: a book's cancel waits for the arming and the cap, spends the merchant's budget and records its actor, by the host or staff, and a book too large for the budget is refused for later; OR-J34-S35: a declined charge that spends dunning is an admitted cancel; OR-J34-S36: a lost admission answer counts nothing; OR-J34-S37: a merchant's books land one at a time; OR-J34-S38: an abandon stalls no other admission.
- OR-J38-S76: a `failed` import cannot be applied.
- `ImportDeclaredSubscriptions` refuses an exhaustive book whose `expected_subscriptions` differs from its count.

## Tests

- `TestPSPImport`: OR-J38-S01 to S06, S08 to S13, S42; `TestPSPImportSafeguards`: S76, S77.
- `TestPSPReconcile`: OR-J38-S20 to S29, S35, S71.
- `TestMerchantConsole`: OR-J38-S30 to S34, S41.
- `TestCCBillIdentity`: OR-J38-S37 to S40, S43; `TestCardGuard`: S36; `TestManualProviderRefresh`: S72.
- Elsewhere: OR-J06-S07, OR-J21-S05, S60 (`TestBackgroundJobs`), OR-J15-S14, S21 (`TestProviderTrailing`), OR-J21-S04 (`TestImportedReceipt`), OR-J13-S03 (`TestEnrollmentContracts`), OR-J27-S10 to S12 and S18 (admin grant imports; S18 a grant of unknown start).

Neither package has its own tests.

Gaps:

- The billing-book import has no scenario for classification at `as_of` (active, past due, `unverified`, stale cancel); tests use it to set up books.
- Untested: `historical_payments`, NMI standalone history through a PSP import, `life.import.no_recurring_anchor`, `life.import.schedule_unresolved`, `life.import.purchase_refused`.
