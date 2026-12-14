# Imports

How a merchant's existing customers, cards and subscriptions come into OpenRails from another billing system. A host posts a book of what only its source knows; a roster import reads a PSP's own records and lands the ones a person links. Both land through `billingimport.Import`. Neither books money nor decides a subscription's dates: a read of its provider does.

## Concepts

- **Book** (`billing.DeclaredBilling`): customers, card and customer references at PSPs, provider subscriptions and the product each grants (with how and why one ended), comps and one-off sales' access. It carries no amounts, starts, periods or charges.
- **Source id**: the host's stable id of a row, which its outcome reports. A book is keyed by it and is a delta: post what is new or changed, as often as needed. A provider subscription is keyed instead by its PSP and normalized provider id, so a book and a roster share its record; one named by a charge keeps its source id.
- **Import** (`imports`): a merchant's one book import (`kind` `book`), or one roster pull of one PSP (`roster`; `pulling`, `pulled`, `applying`, `applied` or `failed`).
- **Import record** (`import_records`): the staged provider item or the outcome of applying an item. It stores its target (`object_id`), review state, and the evidence time of a subscription's applied declaration. A host book and a provider roster share an exact subscription record.
- **Provider read** (`subscriptions.provider_read_at`): when a read of its provider last settled a subscription (`subscriptions.StampProviderRead`). From then on a book never changes its end.

## How it works

### Book

Staff can upload a JSON book from Provider imports. Preview runs the import under the usual merchant authority and rolls back the transaction, including staged provider reads. It reports the items the importer would create, update, skip or block. Apply evaluates the same file against billing state at the time of apply. Hosts can use `POST /v1/billing-import` and `POST /v1/billing-import/preview`.

`internal/billingimport`, through `Merchant.Import` or `POST /v1/billing-import`. Card numbers in any reference refuse the book (`rejectDeclaredPANs`). Each post runs in one merchant transaction, holding the merchant's import lock, with its rows locked as they are decided. Over HTTP, `Merchant.Import` splits books larger than a single request's body budget into idempotent pages transparently and merges their results; in-process calls land directly without an HTTP body limit.

- **Customers, cards, PSP customers**: created when absent. A customer the book dates (`created_at`, its signup in the source) is created then: a later book only moves the date earlier, and no customer is created after its first record here (a subscription's start, a payment, a grant or access), which a provider read also enforces. A customer's `contact` (email, username, name) is kept on `customers` and dated by the book's `as_of`, as the directory's own reports are: a newer report wins, an erased contact stays erased, and a username another customer holds is left out (`username_taken`). A card or PSP customer another customer holds is refused alone (`foreign_customer`), never reassigned. A card's source id sent again with other references moves its active card to them, unverified until a read of the new vault.
- **Subscriptions** (NMI, Stripe, CCBill): a new one lands `unverified` (`awaiting_provider`) with no start or period, or `canceled` when the book ends it, its `end_reason` as the book states it (`unknown` when it does not). A book carries no customer's words: a host that kept them records them in User Intelligence itself. A live one keeps its member's access until a read of its provider decides it — unless the book declared `history` whose windows all ended strictly before `as_of` (capped at `now`), in which case the source itself recorded that the member held no access at `as_of` and no provisional grace opens: otherwise the landing opens an open-ended renewal-grace window of its product (`product_access`, source `grace`), which the read's paid period supersedes from its start and the read's end revokes; a read that cannot tell leaves it open. One with a future end opens a grace window from landing until that end; a past or undated end opens none. The book's transaction queues a read of each NMI subscription it created or ended (`psp_reads`, [provider reads](payment-providers.md#batched-reads)) and, for CCBill, its DataLink history (`openrails.ccbill_history`). The read states the start, period, terms, payments and card; a start it does not state is the earliest evidence OpenRails holds (its period, a charge, its cancel decision, its end, its record), and an ended one's end it does not state, the last (its start, its cancel decision, its paid period, a charge). A date the evidence gives opens no access: a subscription with no paid period holds only what its landing or its read gave. Stripe's are read when it converges.
- **A subscription named by a charge**: a source that lost an NMI schedule's id names one of its charges (`rail_transaction_id`). It lands as any other, with no provider id and its access held, its record `awaiting_schedule`, and a `resolve_schedule` read looks the charge up at NMI by transaction id, a batch at a time: the schedule NMI names on it becomes the subscription's (`reconcile.ResolveImportedSchedule`) and is read next. Live accounts usually name none: then the charge is tied, as the history read ties one, to the live schedule on its vault whose report filtered by that schedule returns it (the schedule roster, read once a run, states each schedule's vault). A charge NMI holds no transaction of or ties to no schedule, or a schedule another subscription holds, refuses it (an `import.review` item, reported to the next book as `unresolved`); it stays unverified, unread and with its access. The lookup itself stamps, ends and cancels nothing. Later books name it by its source id; one naming a schedule for it before its read finds one is refused (`schedule_held`).
- **Later books**: a re-sent row updates what the book owns: why it ended and when the cancel was decided; when it ended only while no read has settled it (`provider_read` otherwise), its access moving with it. A live row no read has settled keeps one window however often it is posted, and a book that ends it ends its access at that end, or now when it has passed. An end of a subscription a read has settled and not ended, `unverified` included, ends nothing: it is kept for when a read ends it, the subscription is read again and an `import.review` item is raised (`live_at_provider`). The kept end is the weakest evidence. When the provider ends the subscription (a read or notice), the end's own write takes it: its reason and decision date apply where that end states no reason (`provider_ended`, `unknown`), its date alone where the end has none, never to a chargeback; any other cancel that says why (a chargeback, a refund, a staff or member cancel, dunning) drops it. A re-sent row changes no subscription's price or product and no purchase's lines (`terms_kept`).
- **Older books**: a subscription's record keeps the `as_of` of the latest declaration applied to it (`applied_as_of`), a roster's pull included. A book older than that changes nothing a newer one stated and moves no end (`superseded`). Its end of an ended row fills only what is unrecorded, as a pending end would: a reason where the row states none, the decision date where it has none, never a chargeback's. Its end of a row still live ends nothing and is kept as the pending end, unless one is kept already; no conflict is raised.
- **Comps** (`AdminGrants`): a product window with no payment behind it. A later book may move or end it; a row naming only its source id and `ends_at` ends it. Each window a book grants is its own grant: the comp's current window sent again lands nothing (a revocation stands); once a book ended the comp (its record `ended`), a window declared again, its earlier one included, is granted from when it lands.
- **Purchases**: the access each line of a one-off sale grants from `paid_at`. Its money is the provider's.
- **Book access is provisional**: the grace window a book opens for a subscription is `product_access.provisional`. The first NMI read (`psp_reads`), CCBill DataLink row (pull or history) or converge pass that dates the subscription's paid-through settles it (`subscriptions.SettleBookAccess`): the paid-through is the latest of its latest paid bill's end, its latest charge plus a cycle of its price, CCBill's expiry, and (once read) its verified period end. A canceled subscription's window running past it ends there, never before now, and the subscription's own `ended_at` moves to the paid-through too (never before its cancel decision), its MRR history and churn written again from it; no later book moves that end back. A `past_due` subscription follows `access_during_dunning` (under `suspend`, or when access is not tied to the billing period, book access ends at paid-through, never before now; under `keep`, the window settles non-provisional without cutting). An active one's window keeps the renewal grace its policy gives on top (open-ended by default, settling non-provisional without cutting). The window keeps the book's end in `granted_ends_at`, the change is a `subscription_changes` row of kind `access` (decision `provider_paid_through`), each shortening recorded in the subscription's history (`subscriptionlog.AccessShortened`). A read that finds no charge leaves the window as the book gave it. Comps, purchases and windows a read created are never touched, and no destructive action is spent: it settles provisional imported data with provider evidence and never ends access the provider shows paid.

A book never cancels anything at a provider, records no payment, invoice, ledger entry or provider intent, and never deletes: a row it omits is not visited. An import raises no incident per subscription and none for an ended one: its subscriptions are items of their cause's incident ([incidents](incidents.md)). Live ones a read cannot place are one `import.review` incident per cause, keyed by their PSP and the cause (a plan or terms no price maps, no such subscription at the provider), each subscription an item of it; so are live ones a book ends while a read holds them live. Each resolves, telling its operators again should it return, once a read places them; a book that names an unplaced subscription again has it read again. Each source id's outcome is `Imported`, `Updated`, `Skipped` or `Blocked`; `Reasons` begins with a stable `billing.ImportReason` (`ImportReasonOf`; `Transient` for a refusal a later book may land).

When a read finds a schedule still live after the book declares an end, OpenRails raises a `drift.still_billing_canceled` item for staff and stops the schedule only after a fresh cancel, a chargeback or a terminal dunning outcome.

### Roster import

`internal/pspimport`. Each step (`StepPull`, `StepRelink`, `StepApply`) is an `openrails.import` River job on the `psp_import` queue.

1. **Create** (`Importer.Create`): a person names the PSP and its rules; one roster import per PSP pulls or applies at a time (`409 psp_import_in_progress`). Solana has no import.
2. **Pull**: read its roster read-only (an NMI roster under a tenth of the live book fails, `pull_roster_implausible`), stage its customers, subscriptions (each with its plan's terms as it states them) and history, read again by id each plan or price its provider prices bind (`provider_retired_at`), then link. `GET /v1/psp-imports/{id}/plans` lists the plans the staged subscriptions name, from what was staged.
3. **Link**: each rule (`email`, `mdf.<field>`, `metadata.<key>`, …) looked up `via` `directory` or `customer_id`, and manual links and CCBill price picks; customers link first, then their subscriptions. A record every rule does not agree on is a `conflict`.
4. **Apply** (`Person: true`): the linked records land as one book: their cards, PSP customers and subscriptions, ended ones as the provider states.
5. **Delete**: removes the import and its records; what landed stays.

### Provider reads

`GET /v1/provider-reads` is how far each PSP is read at its provider, the console's Provider imports: the catch-up (its imported subscriptions read of total, from `import_records`; the reads queued in `psp_reads`, verifications aside, and the next due; when it finishes at the last hour's pace) and the daily read (its `transactions` mark and how many transactions its latest read answered, `psp_refresh_watermarks.rows_read`). `POST /v1/provider-reads` is the one manual refresh: the subscriptions named or the named customers' on that PSP (`requested` reads), or the PSP's transactions in a window of at most 92 days read again (`openrails.psp_transactions` with `from` and `to`; the mark does not move); a new roster import reads the whole account. Only NMI is read.

Until a roster import is applied, fails or is deleted, the subscriptions it staged unlanded are its review's (`blocks.ImportHolds`); then what still cannot land is handed to its cause as an orphan, from what it staged and with no provider read (`Importer.handOff`, [incidents](incidents.md)), and mapping a plan returns the records blocked on it to linked for its next Apply. An unheld live NMI schedule seen by webhook lands through `Importer.AdoptNMISubscription`.

## Interfaces

- **Go**: `Merchant.Import`; **HTTP**: `POST /v1/billing-import/preview`, `POST /v1/psp-imports`, `GET /v1/psp-imports`, `GET /v1/psp-imports/{id}`, `PATCH /v1/psp-imports/{id}`, `DELETE /v1/psp-imports/{id}`, `GET /v1/psp-imports/{id}/records`, `POST /v1/psp-imports/{id}/link`, `POST /v1/psp-imports/{id}/apply`, `GET /v1/psp-imports/{id}/plans`, `GET /v1/provider-catalog`, `GET /v1/provider-reads`, `POST /v1/provider-reads`.
- **HTTP** (`MerchantConfig`): `POST /v1/billing-import` and its `preview`, `/v1/psp-imports` and its `records`, `plans`, `link` and `apply`, `GET /v1/provider-catalog` (read from the provider on each call), `GET` and `POST /v1/provider-reads`; `import.review` incidents, each naming its `import_id`, by `GET /v1/incidents`.
- **Docs**: [imports](../client.md#imports-and-archives).

## Guarantees

### 1. An import writes nothing to a provider

A roster pull and an adoption only read; a book calls no provider and queues no provider write.

Checks:
- `internal/pspimport/pull.go` sets `ReadOnly` on the NMI and DataLink clients and reads Stripe through `ReadOnlyClient`.
- OR-J61-S01 and S04: a book records no money or provider write and cancels nothing.
- OR-J61-S36 and S37: a preview reports what apply would do and writes nothing, through the API and the console.

### 2. Provider facts win

A book states only what a provider cannot. Once a read of its provider settles a subscription, no book moves its end; a book's end of a live one is an incident, not a cancel.

Until a read decides a live subscription, `unverified` keeps its member's access.

Checks:
- OR-J61-S02: a later book brings its new rows and reasons and keeps the end a read established.
- OR-J61-S03: an end keeps why the member left and their words.
- OR-J61-S11: an imported member keeps access from landing until a read decides it; the read's paid period or end replaces the window.
- OR-J61-S13: a read that dates nothing dates an import by its evidence, and a book's undated cancel by its end.
- OR-J61-S14: an import a read dates without a paid period derives no access.

### 3. Re-runnable

A book is idempotent by source id, a provider subscription by its PSP and provider id; absence is never deletion; a merchant's books share one `imports` row, its records upserted. Rows of one batch naming one subscription alike apply once; rows naming it differently are all refused (`invalid`), whatever their order. An older book keeps the newer facts and adds only what they left unrecorded.

Checks:
- OR-J61-S05: a delta book changes only its rows.
- OR-J61-S35: rows naming one subscription coalesce in any order, conflicting ones are refused together, and a replay changes nothing.
- OR-J27-S25: a comp a book ended and declares again, or set back to an end it had, is granted again from then, and a replay of any of its books changes nothing.
- OR-J61-S38: an older book fills only the reason and decision date a newer declaration left unrecorded, and keeps its end of a live row pending.
- OR-J61-S06: a subscription named by a charge is landed once and updated by source id once its schedule is found.
- OR-J61-S12: its PSP's read job finds that schedule from the charge, tied to its vault's schedule when NMI names none, or leaves the subscription unverified and unread with its access when NMI holds no such charge or ties it to no schedule.

### 4. A read corrects access a book over-extended

A book's access for a provider-owned subscription lasts only until a read dates what was paid: a canceled one's access and end then move to its paid-through, its churn with them, a live one keeps its renewal grace, an undated one keeps the book's end, and comps stand. A member whose book history ended before the book's `as_of` and whose read finds the renewal unpaid gets no dunning grace until a verified payment renews the subscription, and a member the book held entitled at cutover keeps the merchant's dunning grace.

Checks:
- OR-J61-S30: an imported cancel with a far-future book end ends at NMI's paid-through on its first read, access, end and churn alike, recorded and listed, with no destructive action spent.
- OR-J61-S31: one the read cannot date keeps its end.
- OR-J61-S32: a comp past the paid-through is untouched.
- OR-J61-S33: a live import keeps its paid period and renewal grace.
- OR-J61-S34: an imported CCBill cancel ends at CCBill's expiry, access, end and churn alike, and the same book again moves nothing back.
- OR-J61-S48: a book's cancel of a live NMI schedule goes to staff before paid-through, an already-queued stop is superseded unsent, and a fresh authenticated cancel still stops it.
- OR-J61-S49: a lapsed import's first read keeps it dark, a declined NMI rebill keeps it dark, and NMI's approved rebill restores access.

### 5. Access control and tenant isolation

Every route is `MerchantConfig` with a read or manage permission, and apply is `Person: true`. Jobs run in their merchant's scope, queries name `merchant_id`, and records reach their import by composite key.

### 6. Data lifecycle

`imports` and `import_records` are state: a roster import's records go with it; the book's stay while the merchant does.

### 7. Abuse protection

Staff routes only. A book is scanned for card numbers before anything is written (`internal/billingimport/pan_firewall.go`), and bodies are capped at 1 MiB.

## Tests

- `TestImportBook`: OR-J61-S01 to S09, S11 to S22, S35, S36 and S38; `TestImportPreviewBrowser`: OR-J61-S37.
- `TestBookAccess`: OR-J61-S30 to S34.
- `TestPSPImport`, `TestPSPReconcile`, `TestCCBillIdentity`: the roster import (journey J38).
