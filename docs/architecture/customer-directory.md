# Customer directory (SCIM)

Who a merchant's customers are: their email, name and username. OpenRails bills a customer by id, the subject UUID the host's auth reports, and reads contacts to email customers their billing messages, to show customers to staff, to match them in reconciliation and imports, and to name the buyer to a provider's own page. Contacts come from the host's directory, read in process on every use, and, for every customer it does not name, from a copy OpenRails keeps per merchant: what the merchant declared for its own customers in its import, and without a live directory what its directory pushes over SCIM 2.0 (RFC 7643, RFC 7644) and what its customers' verified credentials claim. Integration guide: [customer contacts](../client.md#customers).

## Concepts

- **Customer**: a `billing.customers` row `(merchant_id, issuer, id)`; `id` is the
  issuer's subject UUID, `issuer` NULL the host's own users. `signed_in_at` is when it first signed in there with a credential its issuer gave it, set by the customer gate (`db.AdmitCustomer`); never by a merchant's assertion, a pay URL, a host's mapping, an import or an archive.
- **Contact**: `identity.Contact`: email, name, username; `Active` and `SyncedAt`
  only for the kept copy. The API shape is `billing.CustomerContact`.
- **Directory**: `identity.Directory`, what every reader calls: `Contacts(ctx, merchantID, ids)`, `Search(ctx, merchantID, query, limit)` (people the directory holds, customers or not) and `SearchCustomers` (only the merchant's customers). A customer without a contact is absent, never an error.
- **Live directory**: `identity.Live` over `Deps.UserInfo` (AuthKit's `userinfo.Lookup`). Nothing is copied from it.
- **Kept copy**: `identity.Kept` over the contact fields on `billing.customers`: what the merchant's import declared (a host's book, `LandBookContacts`, dated its `as_of`), and without a live directory what SCIM pushed and the customer gate recorded from a verified credential's claims (`Kept.Record`).
- **Layered directory**: `identity.Layered`, a live directory with the merchant's kept copy behind it.
- **Provisioning token**: a merchant's SCIM bearer secret (`orscim_…`), kept as its
  SHA-256 in `billing.provisioning_tokens`.
- **Customer scope**: `customerscope.Scope`, the customer a `/v1/me` route acts
  as, bound by the route gate only.

## How it works

**The source is chosen once.** `internal/app/build_runtime.go` builds
`identity.Layered` (`identity.Live`, the kept copy behind it) when `Deps.UserInfo` is set, else `identity.Kept`, and records the
choice as `Runtime.HostUserInfo`. The SCIM and provisioning-token routes mount
only for the kept copy with `RouteGroups.Programmatic` on
(`FeatureCustomerProvisioning` in `internal/http/routes/mount.go`).

| Deployment | Directory | Copy |
|---|---|---|
| Embedded with `Deps.UserInfo` | `identity.Layered`: `identity.Live` over the host's lookup | Kept contact fields, what the merchant declared, for the customers the host's directory does not name; SCIM routes are 404 |
| Embedded without | `identity.Kept` | Kept contact fields, pushed over SCIM and recorded from customers' claims |
| Standalone server | `identity.Layered`: `identity.Live` over `customerDirectory` (`server/server.go`) | in the server's AuthKit, which records a trusted issuer's token claims itself; behind it the kept contact fields each merchant declared for its own customers |

The standalone server refuses a host `Engine.UserInfo` and installs `customerDirectory`, an `identity.IssuerLookup` over `ControlPlane.Customers`. A trusted issuer's customers are that merchant's group directory in AuthKit, which the issuer fills over AuthKit's SCIM (`/directory/scim/v2`) and AuthKit fills from its tokens' claims as it verifies them. The merchant's own customers (issuer `""`) are the server's accounts (`IssuerLookup.Accounts`, AuthKit's users) and the users its applications name in assertions (`CreateCustomerToken`, `assertedCustomers`). Every merchant shares the accounts, and any merchant can make a customer row for any id, so an account names a customer only once that customer signed in at the merchant itself (`signed_in_at`); any other is read from the merchant's applications, which AuthKit keeps under the asserting application's issuer, and one two applications hold differently is absent. OpenRails' own SCIM routes are not mounted there.

**Live reads.** `Live.Contacts` reads each id's issuer from `billing.customers` (`ListCustomersByIDs`), asks each issuer's directory for its own subjects, 500 at a time (`liveBatch`), and keeps an answer only from the customer's own issuer. On the standalone server the host's own customers have two sources (`Live.sources`): the accounts for those who signed in at the merchant, then the merchant's applications for the rest. `Live.Search` searches the host's directory, then each issuer the merchant trusts (`IssuerLookup.Issuers`). A directory knows no merchant, so its first matches can all be people who are not the merchant's customers: `Live.SearchCustomers` matches the contacts of the merchant's own customers, newest first, 500 at a time, when it has at most 5,000 (`customerScan`); a larger merchant keeps the customers among up to 999 matches per issuer (`searchWindow`, asking for one more: AuthKit answers at most 1,000), and a search with more matches that finds fewer than its limit is refused (`ErrSearchTooBroad`, `400 invalid_param` on `search`). `Kept.SearchCustomers` reads the merchant's customer rows in SQL (`SearchCustomerContactsOfCustomers`). Both rank a contact whose username or email is the query first, then the newest customers, and the list keeps that order. A provider's username or email (the CCBill bridge, PSP import links) names whoever holds it exactly (`Holders`): the merchant's customers holding it when any does, else the people among the directory's matches it reads in full; no one when the merchant's customers cannot all be read (`ErrSearchTooBroad`).

**The copy behind a live directory.** `Layered` asks the live sources first and the copy only for the customers none of them names, in reads and searches alike: a customer a live source names is never shown or found by its kept contact, so a stale copy never stands in for a live contact. The copy holds only what was declared for that merchant's own customers, so it names no account to a merchant the account never signed in at; behind a live directory the customer gate records no claims into it (`recordContact` writes only to `identity.Kept` alone). `Layered.SearchCustomers` ranks both answers together, an exact username or email first, then the newest customers; a live search too broad to answer is refused whatever the copy holds.

**SCIM writes.** `scim.Server` (`internal/scim`) serves Users only. `externalId` must be the user's id at the host, a UUID; it is the customer id and the SCIM `id`. Each write is one merchant transaction; `createUser` first ensures the customer row (`db.EnsureCustomerRowQ`), and updates go through `write` (`UpdateCustomerContact`).

- OpenRails dates each SCIM write by its own clock and ignores `meta`; `contact_directory_updated_at` holds that server date. Client dates order nothing.
- `DELETE /Users/{id}` clears the contact values and `contact_provisioned_at` and dates the erasure on the customer row. A deleted User can be provisioned again. It also erases the customer's notification facts in the event log (`eventlog.EraseCustomer`) and message log (`EraseCustomerMessages`); billing stays. It is a destructive command (`destructive.EraseContact`) with a budget of its own; past it the contact still goes at once and the rest waits (guarantee 9).
- A PATCH of an attribute not kept (`name.givenName`, `name.familyName`, `phoneNumbers` or another schema's attributes) is accepted and changes nothing, as discovery advertises; the name is kept through `displayName` or `name.formatted`.
- `userName` is unique per merchant, ignoring case, among provisioned rows (`customers_contact_user_name_key`); a clash is `409 uniqueness`.
- Bulk applies each operation alone, in order, up to `MaxOperations` (1000) and `MaxPayloadSize` (1 MiB); `failOnErrors` stops early. A list pages by `startIndex` and `count` (at most `MaxResults`, 200) with one `eq` filter.
- `active` is stored and shown, never enforced.

**IdP mapping (Okta, Entra ID).** Map `externalId` explicitly to the user's id at the host, a UUID. The defaults send none or a non-UUID such as `mailNickname`: create refuses either with `400`, and an `externalId` filter with a non-UUID matches nothing. Map `displayName` or `name.formatted` for the name: `name.givenName`, `name.familyName`, `phoneNumbers` and enterprise-extension attributes are accepted and not kept, so a default mapping that sends them still succeeds.

**Claims.** With the kept copy, the customer gate (`customerCheck` in `internal/http/routes/gate.go`) records what an admitted customer's credential claims, `email` (only with `email_verified`) and the username, as its contact (`Kept.Record`, `RecordCustomerContactClaims`), after the customer row is admitted. The Authenticator's `auth.Identity` carries no `name`, `phone_number` or `updated_at`, so these claims are undated. One statement writes only what changed, so a repeated token writes nothing: a new contact at once; a kept one only when the claims are dated no earlier than it, so undated claims replace only undated claims and never a SCIM push or an erasure, both dated; an absent claim keeps the kept value. A username another provisioned contact holds is left out. A failure to record is logged and never refuses the request. A mapped customer (`CustomerRoutes.Resolve`) and a pay URL's customer record nothing: their credential's subject is not the customer.

**Authentication.** `provisioningGate` (`internal/http/routes/gate.go`) admits a provisioning token, resolved by its SHA-256 (`scim.Tokens.Resolve`) and bound to its row's merchant, or else what the programmatic gates admit: an application bound to the merchant holding the route's permission (`merchant:provisioning:read` for reads, `merchant:provisioning:manage` for writes, or their `root:` twins), never a person. The token is the deliberate exception to a permission: it opens only these routes and acts as itself (`provisioningActor`, issuer `ProvisioningIssuer`, its id the subject). Both pass `boundMerchant`, which requires a live merchant. `scimMerchant` takes the merchant from the admitted token's or application's binding, never from the request. A refusal before the SCIM server runs is rewritten as a SCIM error (`scimRefusals`).

**Tokens.** `Tokens.Create` mints `TokenPrefix` plus 32 random bytes and answers it once; `Tokens.Delete` revokes. A declaration's `secrets.scim_token` (at least `MinDeclaredToken`, 32 characters) is applied by `scim.Declare` whenever the merchant's configuration loads (`syncMerchantConfig`); a shorter one rejects the merchant document. With `Deps.UserInfo`, a declared `secrets.scim_token` is refused because the deployment reads the host's directory and serves no SCIM. `TouchProvisioningToken` records `last_used_at`, at most once a minute.

**Readers.** Each reads `Runtime.Contacts` within one merchant.

| Reader | Use | Directory down |
|---|---|---|
| `messages.Service` (`internal/modules/messages/send.go`) | the recipient of a customer message; none is `no_contact` | the send is retried |
| `Service.GetCustomer`, `Service.ListCustomers` | `GET /v1/admin/customers/{customer_id}` and `?search=` | `503 service_unavailable` |
| `customerContacts` (`GetAdminSubscriptions`, `ListInvoices`, `writePaymentPage`) | contacts beside staff lists | the list loads without them |
| `adminChangeCustomer` | email for `POST /v1/admin/subscriptions/{id}/change` | `503 service_unavailable` |
| `PGLocalStateLoader.fillCustomerEmails` | email matching in reconciliation | the load fails |
| `Service.identify` | buyer's email and username for a provider page, after the credential's verified claims | the call fails |
| `Customers.GetUserIDByUsername` | the CCBill username bridge | the webhook fails |
| `linker.directory` (`internal/pspimport/link.go`) | PSP import linking by email or username | the link fails |

## Interfaces

- Go: `Deps.UserInfo`; `Client.GetCustomer` and `Client.ListCustomers` answer
  `Contact`; `Client.CreateProvisioningToken`, `ListProvisioningTokens`,
  `DeleteProvisioningToken`.
- HTTP: `{Prefix}/v1/app/scim/v2` (`/Users`, `/Users/{id}`, `/Bulk`, `/ServiceProviderConfig`, `/ResourceTypes`, `/Schemas`; `merchant:provisioning:read`, `merchant:provisioning:manage`) and
  `/v1/merchant/provisioning-tokens` (`merchant:provisioning:read`, `merchant:provisioning:manage`: a token grants SCIM's routes, so it is the provisioning permission's to mint or revoke). [Routes](../api/routes.md).
- Configuration: `secrets.scim_token` in a merchant declaration or Vault document
  ([merchant configuration](../client.md#merchant-configuration-and-psps)).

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
Every contact query names its merchant, and the merchant comes from the credential. Contact fields belong to the customer row keyed by `(merchant_id, id)`. A provisioning token names no subject to the gate (`provisioningToken.Identity`), so no issuer binds it to another merchant, and it opens only the SCIM routes. An application needs the route's provisioning permission. A live read keeps only the customer's own issuer's answer.

A standalone server's accounts are not one merchant's: an account names a customer only once that customer signed in at the merchant itself, never for a row the merchant made through the API, an import or an archive, nor for an id its backend asserts.

Checks:
- Every query in `internal/db/queries/customer_contacts.sql` and
  `provisioning_tokens.sql` filters by `merchant_id`, except
  `ResolveProvisioningToken`, which finds the merchant by the hash.
- `Live.Contacts`, `Live.Search` and `searchDirectories` keep a contact only from a source that may name the customer (`Live.sources`): its own issuer's, and the server's accounts only with `signed_in_at`.
- The hosted portal's merchants (`Server.ListMerchantsForSubject`) are those where the account has `signed_in_at`: a merchant cannot list itself by making a customer under the account's id (OR-J07-S23).
- `Layered` reads the copy only for the customers no live source names (`Layered.unnamed`); every copy query names the merchant, and the gate records claims only into `identity.Kept` alone.
- `merchantarchive` omits `customers.signed_in_at` and the contact fields.
- OR-J07-S17: on a standalone server, a merchant's declared contact names its customer to that merchant alone, never the account's, until the account signs in there.
- OR-J07-S15: on a standalone server, a customer a merchant made shows no account contact and is not found by its account's username or email; it does once the account signs in there itself; a sign-in at one merchant names it to no other; an id the merchant's backend asserts never shows that account's contact.
- OR-J07-S03: a provisioning token is refused on `/v1/admin/customers` and is
  `401` on `/v1/app/scim/v2` once deleted.
- OR-J07-S07: an application without the provisioning permission, one with only the other half, and a person are refused every SCIM read or write.
- `customerscope.Bind` is called only from `internal/http/routes`.

### 5. Contracts match the code
The routes are in the route catalog (`provisioningRoutes`); their bodies are the
RFC's (`scimBody`), so `api/openapi.json` leaves them out and `docs/api/routes.md`
lists them.

Checks:
- `api/go.txt` lists the three token methods on `*Client`.
- `Catalog()` includes `provisioningRoutes`; no second route table exists.
- `api/openapi.json` has no `/v1/app/scim` path.

### 6. Data lifecycle
`customers` and `provisioning_tokens` are `State` in `internal/retention/tables.go`. Erasure clears the contact and keeps the directory clock so older claims cannot restore it. The billing archive leaves contact fields and provisioning tokens at the source. A merchant purge clears the contact fields and deletes the tokens.

Checks:
- `internal/merchantarchive/checks.go` omits the contact columns and excludes `provisioning_tokens`.
- OR-J32-S06 checks the contact inventory count and proves a purge clears the contact while preserving customer identities.

### 7. Work scales with activity
No job runs: the copy changes only when a directory pushes or a customer's credential claims something it does not hold, and reads are per request. Live reads are batched, a customer search reads at most 5,000 customers or 1,000 matches per issuer, kept searches are capped (`maxSearch`, 1000), and a token's `last_used_at` written at most once a minute.

Checks:
- `internal/scim` and `internal/identity` register no River job.
- `TouchProvisioningToken` only updates a row older than one minute.
- `customers_contact_provisioned_idx` matches `ListProvisionedContacts`' filter and order.

### 8. Abuse protection
SCIM routes are in no rate-limit bucket ([limits](../standalone.md#abuse-limits): a per-address
ceiling belongs to the proxy). They are bounded by size instead, and a minted
token carries 256 random bits.

Checks:
- `readBody` caps every SCIM body at `MaxPayloadSize`; Bulk refuses more than
  `MaxOperations`; lists clamp `count` to `MaxResults`.
- `token_sha256` is unique and 32 bytes; only the hash is stored.
- `SearchCustomerContacts` receives a LIKE pattern escaped by `likeEscaper`.

### 9. Destructive-action safeguards
A `DELETE` erases only contact values, notification facts and the message log; the customer, its balances and subscriptions stay. Each erasure is a destructive command, `destructive.EraseContact`, naming the token or application that asked, admitted to the merchant's own erasure scope (`destructive.AdmitErasure`, under the merchant's own lock): its budget (`ErasurePerHour`, `ErasurePerDay`, floors that rise to a fiftieth an hour and a tenth a day of the provisioned contacts) and its hold count and hold only erasures, and no other command counts toward or is held by them. The User leaves the directory and its contact's values go at once either way (`clearContact`): the directory can push them again. Within the budget, with nothing queued before it and no hold, the rest runs at once (`RunErasure`): the notification facts in the event log and the message log, which nothing restores. Otherwise that waits and is never refused: the answer is still `204`, and the first erasure past the budget opens the erasure hold. Waiting erasures run oldest first within the budget (`DrainErasures`, job `openrails.contact_erasures`, which every admitted erasure queues) once the hold is cleared: by a person holding `merchant:provisioning:manage` (`ClearErasureHold`) or a root operator holding `root:admin-rate-limits:unlock`. A new token is under the same hold. A User created again after its erasure is provisioned anew, and a waiting erasure leaves the new provisioning's contact alone. Erasures do not read the merchant's destructive arming, which governs automated cancels and provider deletes and is off for a new merchant.

Checks:
- `withdraw` clears contact fields on `customers`. `RunErasure` also clears the personal data in the customer's notifications, delivery receipts and invoice attribution and records its outcome in the same transaction.
- Every budget query but `CountErasureUnits` leaves out `kind = 'erase_contact'`, and `holdKeys` fences an erasure with its scope's key alone.
- OR-J07-S08: two erasures run at once, name the token and queue their drain; the third waits under an erasure hold, its contact already gone; a rotated token's erasure waits too; two actors' revocations still fit the merchant's limit, the third opening the merchant's hold; a configuration-only person cannot clear the erasure hold, a provisioning-only person can, and so can a root operator holding the unlock.
- OR-J07-S09: a waiting erasure leaves no contact on a customer read, a search or a message, and the directory can provision the User again, even with an old client date.
- A retry is the same erasure: one by the same actor still pending for the customer under the same terms answers it (`FindPending`), so a contact never provisioned, which has no provisioning to key it by, spends the budget once. OR-J07-S22.

## Tests

- OR-J07-S01, OR-J07-S02 and the first part of OR-J07-S03 run against the
  standalone server fixture: they push to AuthKit's directory
  (`/directory/scim/v2`) and read contacts through `identity.Live`. They cover
  create, patch (an invalid operation rolls back), replace, delete, another
  merchant's `404`, issuer separation, `409 uniqueness`, Bulk results and
  revocation.
- The rest of OR-J07-S03 exercises `internal/scim`: a token from
  `CreateProvisioningToken` creates a User at `/v1/app/scim/v2/Users`, opens no
  admin route, and is `401` once deleted.
- OR-J07-S04: with `Deps.UserInfo`, contacts are live, both route families are `404`, and a declared `secrets.scim_token` is refused.
- OR-J07-S05: customer reads keep their contact and billing without hosted
  link storage.
- OR-J38-S41 (console, live directory): staff lists name the customer, still list
  with the directory down, and find a customer by name.
- OR-J38-S53 (console): every list names a customer by username, else email, the merchant's copy behind the directory alike, and shows its id only on its own page.
- OR-J07-S10: a search finds the merchant's customer after a dozen people of the host's directory who are not its customers match first. OR-J07-S11: a kept search lists the exact match first, then the newest.
- OR-J07-S12: a customer's verified email in its token becomes its kept contact and its receipt is sent there. OR-J07-S13: an unverified email is not kept, undated claims replace undated claims, and neither a SCIM push nor an erasure is undone by them. OR-J07-S14: on the standalone server, an asserted customer's verified email is its contact and finds it. OR-J07-S15: on the standalone server, an account names only a customer who signed in at the merchant itself. OR-J07-S16: behind a live directory, the merchant's copy names a customer no directory holds, in reads, lists and search, and never one the directory names. OR-J07-S17: on the standalone server, a merchant's declared contact names its customer to it alone, and the account wins once it signs in there. `internal/identity` tests the large-merchant path, the refusal, `Holders`, the server's sources and `Layered` against fakes.
- OR-J07-S18: the host's `EraseCustomer` erases the contact and message log while keeping billing, and is a no-op for a customer the merchant has no record of; over HTTP it takes `merchant:customer:manage`, refuses `merchant:provisioning:manage` alone, and erases a contact that came back. OR-J07-S19: client dates pin nothing, PUT ignores future and old `meta.lastModified`, and a deleted User can be provisioned again. OR-J07-S21: a PATCH naming `name.givenName`, `name.familyName`, a phone number and an enterprise attribute beside `displayName` succeeds and keeps the display name.
- `internal/scim`'s own tests: `meta` is ignored, malformed dates included; and the busy-drain `503` mapping and generic `500` erasure error.
- Gaps: no `internal/scim` scenario covers Bulk or filters; no scenario covers a busy drain or a search across trusted issuers.
