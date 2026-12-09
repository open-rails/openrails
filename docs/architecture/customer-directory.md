# Customer directory

Who a merchant's customers are: their email, name and username. OpenRails bills a customer by id, the subject UUID the host's auth reports, and reads contacts to email customers their billing messages, to show customers to staff, to match them in reconciliation and imports, and to name the buyer to a provider's own page. Contacts come from the host's directory, read in process on every use, and, for every customer it does not name, from the built-in notifier's own contacts (`billing.customer_contacts`): what the merchant declared for its own customers in its import, and without a live directory what its customers' verified credentials claim. SCIM is AuthKit's: a directory that pushes users runs AuthKit's (`/directory/scim/v2`), which OpenRails reads live and copies nowhere. Host-supplied directory emails (from `Deps.UserInfo`, `Deps.Contacts`, and AuthKit's SCIM `/directory/scim/v2`) are trusted as given for customer messages; only credential token claims (`identity.Claims`) are gated on `email_verified`. The customer row holds no contact. Integration guide: [customer contacts](../client.md#customers).

## Concepts

- **Customer**: a `billing.customers` row `(merchant_id, issuer, id)`; `id` is the
  issuer's subject UUID, `issuer` NULL the host's own users. `signed_in_at` is when it first signed in there with a credential its issuer gave it, set by the customer gate (`db.AdmitCustomer`); never by a merchant's assertion, a pay URL, a host's mapping, an import or an archive. `key` is the merchant's own identifier for it (`Customers.Update`), unique per merchant and never a UUID, which usage and the customer's usage reads may name it by (`internal/customerkey`); an erasure clears it (OR-J07-S33, OR-J07-S34).
- **Contact**: `identity.Contact`: email, name, username; `SyncedAt` only for
  the kept copy. The API shape is `billing.CustomerContact`.
- **Directory**: `identity.Directory`, what every reader calls: `Contacts(ctx, merchantID, ids)`, `Search(ctx, merchantID, query, limit)` (people the directory holds, customers or not) and `SearchCustomers` (only the merchant's customers). A customer without a contact is absent, never an error.
- **Live directory**: `identity.Live` over `Deps.UserInfo` (AuthKit's `userinfo.Lookup`). Nothing is copied from it.
- **Kept copy**: `identity.Kept` over the built-in notifier's contacts, `billing.customer_contacts`, one row per customer: what the merchant's import declared (a host's book, `LandBookContacts`, dated its `as_of`), and without a live directory what the customer gate recorded from a verified credential's claims (`Kept.Record`).
- **Layered directory**: `identity.Layered`, a live directory with the merchant's kept copy behind it.
- **Notifier's recipients**: `identity.Notifier`, where the built-in notifier reaches a customer: `Deps.Contacts` (a `helpers/message.Contacts`, AuthKit's `Client.Contacts()`), asked with `message.Scope{Tenant: merchant id, Issuer: customer's issuer}`, then the kept copy for the customers it does not hold. The standalone server's `Contacts` is `customerContacts`, its live directory (`identity.Live`) as a `message.Contacts`.
- **Kept only when sent direct**: a customer's contact is kept only while its notices go to the built-in notifier (`notificationinbox.Channels.Publishes` false for the merchant and the customer's issuer). Imports (`landing.published`) and claims (`recordContact`) skip any other. A change of a merchant's `notifications`, once configuration history records it, queues `openrails.customer_contacts_forget` an hour later (`merchants.ContactsForgetArgs`), when every replica serves it: the job reads the configuration fresh, does nothing when no customer has a publishing destination, and deletes the kept contacts of the issuers that now publish (`Kept.Forget`, `ForgetKeptContacts`), those written before its read included; an erasure's mark, which holds none, stays. No load forgets anything: replicas disagree during a deploy, and one still emailing direct needs the copy. A host's own channel (`Deps.Notifications`) is no recorded change: contacts kept before a host starts passing one stay until a `notifications` change. Readers of the kept copy (staff reads, `Holders`, email sharers) then have only the live directory for those customers; erasure finds their import records by the email `Deps.Contacts` holds (`erasure.Eraser.Recipients`).
- **Customer scope**: `request.CustomerScope`, the customer a `/v1/me` route acts
  as, bound by the route gate only.

## How it works

**The source is chosen once.** `internal/app/build_runtime.go` builds
`identity.Layered` (`identity.Live`, the kept copy behind it) when `Deps.UserInfo` is set, else `identity.Kept`. A host without a directory implements `userinfo.Lookup` or runs AuthKit's directory; OpenRails serves no SCIM of its own.

| Deployment | Directory | Copy |
|---|---|---|
| Embedded with `Deps.UserInfo` | `identity.Layered`: `identity.Live` over the host's lookup | `customer_contacts`, what the merchant declared, for the customers the host's directory does not name |
| Embedded without | `identity.Kept` | `customer_contacts`, declared by imports and recorded from customers' claims |
| Standalone server | `identity.Layered`: `identity.Live` over `customerDirectory` (`server/server.go`) | in the server's AuthKit, which records a trusted issuer's token claims itself; behind it the `customer_contacts` each merchant declared for its own customers |

The standalone server refuses a host `Engine.UserInfo` and installs `customerDirectory`, an `identity.IssuerLookup` over `ControlPlane.Customers`. A trusted issuer's customers are that merchant's group directory in AuthKit, which the issuer fills over AuthKit's SCIM (`/directory/scim/v2`) and AuthKit fills from its tokens' claims as it verifies them. The merchant's own customers (issuer `""`) are the server's accounts (`IssuerLookup.Accounts`, AuthKit's users) and the users its applications name in assertions (`Customers.CreateToken`, `assertedCustomers`). Every merchant shares the accounts, and any merchant can make a customer row for any id, so an account names a customer only once that customer signed in at the merchant itself (`signed_in_at`); any other is read from the merchant's applications, which AuthKit keeps under the asserting application's issuer, and one two applications hold differently is absent.

**Live reads.** `Live.Contacts` reads each id's issuer from `billing.customers` (`ListCustomersByIDs`), asks each issuer's directory for its own subjects, 500 at a time (`liveBatch`), and keeps an answer only from the customer's own issuer. On the standalone server the host's own customers have two sources (`Live.sources`): the accounts for those who signed in at the merchant, then the merchant's applications for the rest. `Live.Search` searches the host's directory, then each issuer the merchant trusts (`IssuerLookup.Issuers`). A directory knows no merchant, so its first matches can all be people who are not the merchant's customers: `Live.SearchCustomers` matches the contacts of the merchant's own customers, newest first, 500 at a time, when it has at most 5,000 (`customerScan`); a larger merchant keeps the customers among up to 999 matches per issuer (`searchWindow`, asking for one more: AuthKit answers at most 1,000), and a search with more matches that finds fewer than its limit is refused (`ErrSearchTooBroad`, `400 invalid_param` on `search`). `Kept.SearchCustomers` reads the merchant's kept contacts with their customer rows in SQL (`SearchCustomerContactsOfCustomers`). Both rank a contact whose username or email is the query first, then the newest customers, and the list keeps that order. A provider's username or email (the CCBill bridge, PSP import links) names whoever holds it exactly (`Holders`): the merchant's customers holding it when any does, else the people among the directory's matches it reads in full; no one when the merchant's customers cannot all be read (`ErrSearchTooBroad`).

**The copy behind a live directory.** `Layered` asks the live sources first and the copy only for the customers none of them names, in reads and searches alike: a customer a live source names is never shown or found by its kept contact, so a stale copy never stands in for a live contact. The copy holds only what was declared for that merchant's own customers, so it names no account to a merchant the account never signed in at; behind a live directory the customer gate records no claims into it (`recordContact` writes only to `identity.Kept` alone). `Layered.SearchCustomers` ranks both answers together, an exact username or email first, then the newest customers; a live search too broad to answer is refused whatever the copy holds.

**Claims.** With the kept copy, the customer gate (`customerCheck` in `internal/http/routes/gate.go`) records what an admitted customer's credential claims, `email` (only with `email_verified`) and the username, as its contact (`Kept.Record`, `RecordCustomerContactClaims`), after the customer row is admitted. The Authenticator's `auth.Identity` carries no `name`, `phone_number` or `updated_at`, so these claims are undated. One statement writes only what changed, so a repeated token writes nothing: a new contact at once; a kept one only when the claims are dated no earlier than it, so undated claims replace only undated claims and never an import's report or an erasure, both dated; an absent claim keeps the kept value. A failure to record is logged and never refuses the request. A mapped customer (`CustomerRoutes.Resolve`) and a pay URL's customer record nothing: their credential's subject is not the customer.

**Readers.** Each reads `Runtime.Contacts` within one merchant.

| Reader | Use | Directory down |
|---|---|---|
| the built-in notifier (`messages.Service.Direct`, `internal/modules/messages/direct.go`) | the recipient and greeting of a direct message, none being `no_contact`; a published notice reads no contact | the notice is held and tried again, never given up |
| `Service.GetCustomer`, `Service.ListCustomers` | `GET /v1/customers/{customer_id}` and `?search=` | `503 service_unavailable` |
| `customerContacts` (`GetAdminSubscriptions`, `GET /v1/invoices`, `writePaymentPage`) | contacts beside staff lists | the list loads without them |
| `adminChangeCustomer` | email for `POST /v1/subscriptions/{id}/change` | `503 service_unavailable` |
| `PGLocalStateLoader.fillCustomerEmails` | email matching in reconciliation | the load fails |
| `Service.identify` | buyer's email and username for a provider page, after the credential's verified claims | the call fails |
| `Customers.GetUserIDByUsername` | the CCBill username bridge | the webhook fails |
| `linker.directory` (`internal/pspimport/link.go`) | PSP import linking by email or username | the link fails |
| `erasure.Eraser` | the email the customer's import records may name: read when the erasure is admitted, and again when a waiting one runs | admission answers `503 service_unavailable`, nothing admitted; a waiting erasure waits, the drain running the rest and trying it again every ten minutes, and is an item of `erasures.held` after a day |

## Interfaces

- Go: `Deps.UserInfo`; `Customers.Get` and `GET /v1/customers` answer `Contact`; `Customers.Delete`.
- HTTP: `GET /v1/customers` and `GET /v1/customers/{customer_id}` (`merchant:customer:read`); `DELETE /v1/customers/{customer_id}` (`merchant:customer:manage`); `POST /v1/incidents/{id}/resolve` on the erasure hold (`merchant:config:manage` and `merchant:customer:manage`). [Routes](../api/routes.md).

## Guarantees

### 1. Exactly-once provider calls
Does not apply: the directory makes no provider calls.

### 2. Agreement with providers
The directory holds no provider record, but provider-facing work reads it, and an
unanswered or ambiguous read never stands in for a match.

Checks:
- `PGLocalStateLoader.fillCustomerEmails` returns the directory's error instead of
  matching without emails.
- `Customers.GetUserIDByUsername` answers `ErrUsernameUnknown` unless exactly one
  contact holds the username.
- `linker.directory` keeps only contacts whose email or username equals the key (`Holders`, `strings.EqualFold`), however many others merely contain it (OR-J38-S82 for the username bridge).

### 3. Exact money
Does not apply: the directory holds no amounts.

### 4. Access control and tenant isolation
Every contact query names its merchant, and the merchant comes from the credential. A kept contact is keyed by `(merchant_id, customer_id)`, its customer row's. A live read keeps only the customer's own issuer's answer.

A standalone server's accounts are not one merchant's: an account names a customer only once that customer signed in at the merchant itself, never for a row the merchant made through the API, an import or an archive, nor for an id its backend asserts.

Checks:
- Every query in `internal/db/queries/customer_contacts.sql` filters by `merchant_id`.
- `Live.Contacts`, `Live.Search` and `searchDirectories` keep a contact only from a source that may name the customer (`Live.sources`): its own issuer's, and the server's accounts only with `signed_in_at`.
- The hosted portal's merchants (`Server.ListMerchantsForSubject`) are those where the account has `signed_in_at`: a merchant cannot list itself by making a customer under the account's id (OR-J07-S23).
- `Layered` reads the copy only for the customers no live source names (`Layered.unnamed`); every copy query names the merchant, and the gate records claims only into `identity.Kept` alone.
- `merchantarchive` omits `customers.signed_in_at` and excludes `customer_contacts`.
- OR-J07-S17: on a standalone server, a merchant's declared contact names its customer to that merchant alone, never the account's, until the account signs in there.
- OR-J07-S15: on a standalone server, a customer a merchant made shows no account contact and is not found by its account's username or email; it does once the account signs in there itself; a sign-in at one merchant names it to no other; an id the merchant's backend asserts never shows that account's contact.
- OR-J07-S03: a revoked directory key of AuthKit's, a merchant's API key and a customer token cannot write the directory.
- `request.BindCustomerScope` is called only from `internal/http/routes`.

### 5. Contracts match the code
The customer and erasure routes are in the route catalog, which generates `api/openapi.json` and `docs/api/routes.md`.

Checks:
- OR-J07-S04: an embedded host answers `404` to `/v1/scim/v2` and `/v1/provisioning-tokens`; the standalone server never mounted them.

### 6. Data lifecycle
`customers` and `customer_contacts` are `State` in `internal/retention/tables.go`. Erasure empties the kept contact and keeps its report date so older claims cannot restore it. The billing archive leaves kept contacts at the source. A merchant purge deletes them.

Checks:
- `internal/merchantarchive/schema.go` excludes `customer_contacts`.
- OR-J32-S06 checks the contact inventory count and proves a purge clears the contact while preserving customer identities.

### 7. Work scales with activity
No job runs: the copy changes only when an import declares it or a customer's credential claims something it does not hold, and reads are per request. Live reads are batched, a customer search reads at most 5,000 customers or 1,000 matches per issuer, and kept searches are capped (`maxSearch`, 1000).

Checks:
- `internal/identity` registers no River job.

### 8. Abuse protection
The directory takes no writes of its own; reads are bounded by the searches' caps.

Checks:
- `SearchCustomerContacts` receives a LIKE pattern escaped by `likeEscaper`.

### 9. Destructive-action safeguards
An erasure (`Customers.Delete`, `internal/erasure`) erases only contact values, notification facts, checkouts' attribution and usage's invoker and metadata; the customer, its balances and subscriptions stay. What others keep of the customer it reaches two ways, in its own transaction: it records `customer.erased` on the merchant's [event log](events.md) (the customer's id and issuer only) for each host to erase its own copy, and queues the withdrawal of the notices its facts made at the customer's publishing destination ([customer notices](customer-messages.md#how-it-works)). Each is a destructive command, `destructive.EraseContact`, naming who asked, admitted to the merchant's own erasure scope (`destructive.AdmitErasure`, under the merchant's own lock): its budget (`ErasurePerHour`, `ErasurePerDay`) and its hold count and hold only erasures, and no other command counts toward or is held by them. Nothing of an erasure can be undone (an import refuses an erased contact, and claims are undated), so nothing of it runs before its brake allows: within the budget, with nothing queued before it and no hold, it runs at once; otherwise it waits, nothing erased, and is never refused, and the first erasure past the budget opens the merchant's `hold.erasures` incident. Waiting erasures run oldest first within the budget (`erasure.Drain`, job `openrails.contact_erasures`, which every admitted erasure queues) once a person resolves it (`POST /v1/incidents/{id}/resolve` with a reason): one holding both `merchant:config:manage` and `merchant:customer:manage`, so the permission that erases cannot release erasures alone, or a root operator holding `root:admin-rate-limits:unlock`. The in-process host's own erasure starts at once, uncounted. Admitting an erasure reads the customer's email from the directory, while the host still holds the person, and keeps with it the ids of the unmatched import records naming that email or the kept one (`destructive_actions.import_record_ids`): when it runs, perhaps after the host deleted the person, it scrubs those and any unmatched record naming an email the directory or the kept contact holds then, and the records linked to the customer. A record linked to another customer is never scrubbed for sharing an address. A directory that does not answer the admission refuses it, so the host retries before it deletes the person; a waiting erasure whose directory does not answer when it runs waits without holding back the others (`erasure.Eraser.Drain`; the drain snoozes, spending no attempt) and, a day after it started, raises its item of `erasures.held`, which clears when it runs. Erasures do not read the merchant's destructive arming, which governs automated cancels and provider deletes and is off for a new merchant.

Checks:
- `erasure.run` empties the customer's `customer_contacts` row, writing one if none was kept (`EraseCustomerContact`, dated so an older report cannot restore it), and its invoice billing contacts, with the personal data in the customer's notifications, delivery receipts, checkouts and usage, and records its outcome and `customer.erased` (`hostevents.Record`, keyed by the erasure) in the same transaction; a waiting erasure writes nothing. Its import records keep only their refs: those linked to it, and the unmatched ones its admission named or naming, in any case, its kept email or the one the host's directory holds as the built-in notifier reads it (`Deps.Contacts`, `identity.Notifier`; `ListErasureImportRecords`, `EraseCustomerImportRecordContacts`). OR-J07-S29: an email only the host's directory holds. OR-J07-S30: an erasure admitted before the host deletes the person still scrubs the records naming its email. OR-J07-S31: one the directory cannot read waits, holding back no other and spending no attempt, raises its item after a day, and runs once the directory answers. OR-J07-S32: a record linked to another customer sharing the address stays. OR-J07-S27: refused, the fact takes the erasure with it, and a retry writes both; a waiting erasure records none.
- Every budget query but `CountErasureUnits` leaves out `kind = 'erase_contact'`, and `holdKeys` fences an erasure with its scope's key alone.
- OR-J07-S08: two erasures run at once, name the application and queue their drain; the third waits under an erasure hold, its contact still kept; another key's erasure waits too, the same principal under its own credential; two actors' revocations still fit the merchant's limit, the third opening the merchant's hold; a configuration-only person and a customer-support-only person cannot clear the erasure hold, one holding both can, and so can a root operator holding the unlock.
- OR-J07-S09: a bulk erasure past the budget trips the hold; each held customer's contact stays on reads and searches while the hold stands and after a refused clear, and goes once the hold is cleared and its erasure runs.
- A retry is the same erasure: one by the same actor still pending for the customer under the same terms answers it (`FindPending`), so it spends the budget once. OR-J07-S22.

## Tests

- OR-J07-S01, OR-J07-S02 and OR-J07-S03 run against the standalone server fixture: they push to AuthKit's directory (`/directory/scim/v2`) and read contacts through `identity.Live`. They cover create, patch (an invalid operation rolls back), replace, delete, another merchant's `404`, issuer separation, `409 uniqueness`, Bulk results and revocation.
- OR-J07-S04: with or without `Deps.UserInfo`, an embedded host answers `404` to `/v1/scim/v2/Users` and `/v1/provisioning-tokens`.
- OR-J07-S05: customer reads keep their contact and billing without hosted link storage.
- OR-J38-S41 (console, live directory): staff lists name the customer, still list with the directory down, and find a customer by name.
- OR-J38-S53 (console): every list names a customer by username, else email, the merchant's copy behind the directory alike, and shows its id only on its own page.
- OR-J07-S10: a search finds the merchant's customer after a dozen people of the host's directory who are not its customers match first. OR-J07-S11: a kept search lists the exact match first, then the newest.
- OR-J07-S12: a customer's verified email in its token becomes its kept contact and its receipt is sent there. OR-J07-S13: an unverified email is not kept, undated claims replace undated claims, neither an import's dated report nor an erasure is undone by them, and a later import does not restore an erased contact. Scenarios seed kept contacts through `Merchant.Import` (`DeclaredCustomer.Contact`, `LandBookContacts`). OR-J07-S14: on the standalone server, an asserted customer's verified email is its contact and finds it. OR-J07-S15: on the standalone server, an account names only a customer who signed in at the merchant itself. OR-J07-S16: behind a live directory, the merchant's copy names a customer no directory holds, in reads, lists and search, and never one the directory names. OR-J07-S17: on the standalone server, a merchant's declared contact names its customer to it alone, and the account wins once it signs in there. `internal/identity` tests the large-merchant path, the refusal, `Holders`, the server's sources and `Layered` against fakes.
- OR-J07-S25: the built-in notifier emails the address the host's directory holds and the one its own contacts keep, keeps only the latter, and the customer row has no contact column; on a standalone server a contact pushed over SCIM is read from the server's directory and copied nowhere.
- OR-J07-S26: a customer whose issuer's endpoint tells it keeps no contact from its import, the direct ones keep theirs and their claims; a process loading a configuration that publishes every customer forgets nothing, and the forget its recorded change queued an hour later deletes them, keeping only an erasure's mark.
- OR-J39-S03: a direct message to a customer with no address is held, never dropped, and sent once an import gives it one. OR-J39-S89: `New` refuses `Deps.Email` and `Deps.UserInfo` without `Deps.Contacts` (`ErrContactsRequired`).
- OR-J39-S88: the built-in notifier emails a customer the merchant's application pushed into the host's AuthKit at the pushed address, read through `Deps.Contacts` by its issuer, and the host's own at its verified address; nothing is copied.
- OR-J07-S18: the host's `Customers.Delete` erases the contact while keeping billing, and is a no-op for a customer the merchant has no record of; over HTTP it takes `merchant:customer:manage`, refuses `merchant:config:manage` alone, and erases a contact that came back.
- Gaps: no scenario covers a busy drain or a search across trusted issuers.
