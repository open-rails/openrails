# The Go client

`*openrails.Client` is one merchant's billing, the same type in every path: in process from an embedded engine, over HTTP from a standalone server or the hosted platform. Its operations are grouped by task, each a short method on a group the handle hands out (`shop.Subscriptions().Cancel(ctx, id, params)`). Each operation names the route that serves it and runs that route's checks in both paths: in process it then calls OpenRails' service directly, with no JSON and no HTTP; remote it sends the route. A route with no operation is [HTTP-only](#http-only-operations). Running the engine is [embedded.md](embedded.md); running a server is [standalone.md](standalone.md); the HTTP API without Go is [without the Go client](#without-the-go-client).

Import `github.com/open-rails/openrails` and its types from `github.com/open-rails/openrails/billing` and `/catalog`. Every operation takes `ctx` first, then typed ids (`billing.CustomerID`, `billing.PriceID`, …), a params struct, and optional `openrails.CallOption`s (such as `openrails.WithIdempotencyKey`) where it moves money, applies a catalog, or grants something. Amounts and meter quantities are exact major-unit base-10 decimal strings (`catalog.Decimal`, e.g. `"4.99"`, `"10"`, `"0.25"`); each currency's maximum decimal precision is in `catalog.Currencies()` (`Currency.Units()` for one), and meter quantities allow up to 6 decimal places (`catalog.UnitScale`). Lists are `iter.Seq2[T, error]` that read page by page, stopping at the first error.

## Handles

| Handle | From | Is |
|---|---|---|
| `*embedded.Engine` | `embedded.New` | the embedded engine: workers, routes, every declared merchant ([embedded.md](embedded.md)) |
| `*Client` | `Engine.Merchant(id)`, `Remote.Merchant(id)` | one merchant's operations, in process or over HTTP |
| `*Remote` | `openrails.NewRemote(url, opts)` | the HTTP transport for one or more merchants, each with its credential |
| `*Gate`, `*Ticket` | `openrails.NewGate` | admission against allowances ([the Gate](#allowances-and-the-gate)) |

The groups are `Catalog`, `Commits`, `Discounts`, `Entitlements`, `Customers`, `Subscriptions`, `Checkouts`, `Invoices`, `CreditNotes`, `DuplicateResolutions`, `Payments`, `UsageSessions`, `Usage`, and `Merchant`, each from the `*Client` method of the same name; `Events` is the event log's reader. `openrails.Version()` and `openrails.BuildInfo()` report the running build's version and commit metadata. A group holds only its handle, so it costs nothing to make, and it is the capability to pass on: a content gate takes `shop.Entitlements()`, a sell page `shop.Catalog()`.

- `Engine.Merchant(id)` reads the merchant directory on each call: a merchant provisioned while running is served at once, a deleted one is `403 merchant_unresolved`. `Engine.DeclaredMerchant(slug)` returns the id of a merchant `Config.Merchants` declares.
- `NewRemote(url, RemoteOptions{Credentials: …})` takes the service origin without `/v1` and one `RemoteCredential` per merchant id. Every request sends `OpenRails-Expected-Merchant`, so a credential bound to another merchant is refused (`412 merchant_mismatch`) before the operation, and every answer must name the merchant (`BoundMerchantError` otherwise). `Remote.Ready(ctx)` checks reachability; any operation proves the credential. `Remote.Close` stops its background work. A remote handle never follows a redirect and never retries.
- `MerchantID()` is the merchant the handle acts on.
- `embedded.ActingFor(client, invoker)` returns an in-process handle whose calls act for a signed-in person: the destructive-action breaker and the admin operation limits count them exactly as on their own HTTP call. A call that names no one is the host's own work. On a remote handle it is an error: there the credential names the caller.
- `embedded.WithTx(client, tx)` returns an in-process handle whose `UsageSessions.Start` and `UsageSessions.Stop` join `tx`, a transaction from your pool on the engine's database, so a usage session starts or stops in the commit that records your work ([embedded.md](embedded.md#transactions)). OpenRails binds the merchant to `tx` and never commits or rolls it back; every other call on it is refused.
- `Uncached()` returns a handle that skips the read caches ([caching](#caching)).
- `RemoteOptions.Logger` is the handle's `*slog.Logger`, under the same rule as `Deps.Logger`: nil is `slog.Default()`, read once. `RemoteOptions.Timeout` bounds each request; `HTTPClient` replaces the transport. In-process calls run as long as their context allows, and nothing else of the context reaches the engine.

```go guide:remote
remote, err := openrails.NewRemote(apiURL, openrails.RemoteOptions{ // the API URL, without /v1
	Credentials: map[billing.MerchantID]openrails.RemoteCredential{merchant: {APIKey: apiKey}},
	Timeout:     10 * time.Second,
	EntitlementCheckCache: openrails.EntitlementCheckCacheOptions{
		Store: store, // optional: replicas share answers; nil keeps them in memory
	},
})
if err != nil {
	return nil, err
}
return remote.Merchant(merchant) // every call checks the server answered for this merchant
```

A customer is your user's UUID (`billing.CustomerID`). A customer who never touched billing holds nothing; that is never an error, but `Customers.Get` answers `404 resource_not_found` until `Customers.Ensure` makes it.

## Credentials

Who presents which credential in each mode, and why, is [authentication](authentication.md). Embedded, the handle is in process and needs none; over HTTP, each merchant's `RemoteCredential` carries one of the following.

**Standalone.** The server trusts your issuer for one merchant (`remote_application` in its manifest, [standalone.md](standalone.md)). Feed `golang.org/x/oauth2/clientcredentials` into `RemoteCredential.Token`; the token source caches each token until it expires. The token's `aud` is the server's resource, its `public_url`, and its permissions are what your issuer grants the client, within the merchant's owner role:

```go guide:standalone-client
tokens := (&clientcredentials.Config{
	ClientID: backendClient, ClientSecret: s.ClientSecret, TokenURL: s.PublicURL + "/oauth2/token",
	Scopes: []string{"openrails:merchant"}, EndpointParams: url.Values{"resource": {s.OpenRailsURL}},
}).TokenSource(context.WithoutCancel(ctx)) // caches each token until it expires
remote, err := openrails.NewRemote(s.OpenRailsURL, openrails.RemoteOptions{Credentials: map[billing.MerchantID]openrails.RemoteCredential{
	s.Merchant: {Token: func(context.Context) (string, error) {
		t, err := tokens.Token()
		if err != nil {
			return "", err
		}
		return t.AccessToken, nil
	}},
}})
if err != nil {
	return nil, err
}
return remote.Merchant(s.Merchant)
```

A merchant API key (`RemoteCredential.APIKey`) works the same way and carries its role's permissions. On a standalone server, a person signed in to the console with the server's own account mints it under **Team → API keys**, holding at most their own role there. Grant only what the backend needs:

| Purpose | Permissions |
|---|---|
| read or change the catalog | `merchant:catalog:read`, `merchant:catalog:manage` |
| read or change configuration, imports and archives | `merchant:config:read`, `merchant:config:manage` |
| admit and report usage, allowances and running charges (a Gate needs both) | `merchant:usage:read`, `merchant:usage:manage` |
| check entitlements | `merchant:entitlements:read` |
| create invoices | `merchant:invoices:manage` |
| read the event log | `merchant:events:read` |
| read or act on customers | `merchant:customer:read`, `merchant:customer:manage` |
| read metrics | `merchant:metrics:read` |

Each permission also has a `root:` name, held in your auth's root scope for every merchant; `billing.Permissions()` lists them and roles should be built from the `billing.Permission` constants, or taken from the presets `billing.TeamRoles` (Admin, Billing manager, Support, Analyst, Developer). The standalone server declares `owner` and those presets; a restricted API key's custom role holds any `merchant:` permissions ([standalone.md](standalone.md)).

**SaaS.** On the hosted platform, create the merchant, its PSPs and an API key in the console; the console documents its own pages and routes. Copy **API URL** from **Integration** and the key from **API keys** (shown once). `GET /v1/access` returns the key's `ScopeID`: the merchant UUID `NewRemote` files the key under. The PSP webhook URLs to give each provider are shown under **Integration**. Keep the key on your server.

**Customer tokens.** A backend whose signing key is registered as the merchant's application (standalone: the manifest's `remote_application` or the console's **Team → Signing keys**; SaaS: **Integration → Customer tokens**) sets `RemoteCredential.Assertion`. `Customers.CreateToken` signs an RFC 7523 assertion naming the customer and redeems it for a short `openrails:self` token (about 15 minutes). An API key alone cannot mint customer tokens.

The [hosted example](../examples/hosted) files its key as `AssertionKey{Issuer, KeyID, Signer, TokenURL}` beside the API key and mints a token for the signed-in user on request:

```go guide:hosted-token
r.POST("/api/billing/token", authkitgin.Required(ak), func(c *gin.Context) {
	claims, _ := verify.ClaimsFromContext(c.Request.Context())
	customer, err := billing.ParseCustomerID(claims.UserID) // each user is their own customer
	if err != nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	token, err := bill.Customers().CreateToken(c, billing.CustomerTokenParams{
		CustomerID: customer, Email: claims.Email, EmailVerified: claims.EmailVerified,
	})
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	c.JSON(http.StatusOK, gin.H{"access_token": token.AccessToken, "expires_in": int(time.Until(token.ExpiresAt).Seconds())})
})
```

In the browser, billing-ui's `tokenSource` keeps the token in memory, fetches the next one shortly before expiry however many calls wait, and resends a call answered `401 credential_expired` once.

An issuer of your own can mint RFC 9068 tokens (`typ: at+jwt`) for the billing resource with `openrails:self` and the buyer's UUID as `sub`; include verified contact claims to fill in the customer's contact. Clear tokens on sign-out.

## Catalog

| Method | Use it to |
|---|---|
| `Apply` | make the merchant's catalog a document (`catalog.ReadFile`, `catalog.ParseApplicationYAML`): it is the whole catalog, so every product and price key it leaves out is archived; a one-product document archives all the others; accepts `openrails.WithIdempotencyKey` |
| `GetDocument` | read the live catalog as a document that applies back unchanged, archived objects left out |
| `CreateProduct`, `GetProduct`, `ListProducts`, `UpdateProduct`, `DeleteProduct` | create, read, list (filter by `Keys`, `IDs`, `Entitlements`, `ForSale`, `Archived`), update, or delete a product without billing history |
| `CreatePrice`, `GetPrice`, `ListPrices`, `UpdatePrice` | create, read, list (archived versions included when asked), or update a price |
| `PreviewMigration` | what moving a price's subscribers would do, each rail's counts, writing nothing |
| `Migrate` | move the subscribers of one price, or every version of a price key, to another at their renewals |
| `ListMigrations`, `GetMigration`, `CancelMigration` | list, read, or cancel price migrations |


The database is the catalog. Each merchant's catalog has one writer, its `catalog_source` control: `file` (the default), where an operator applies **documents** (`Apply`, [the guide's example](guide.md#a-minimal-integration)) and the catalog routes refuse writes (`409 catalog_managed_by_file`), or `dashboard`, where the console and HTTP **edit** it and applying a document is refused (`409 catalog_managed_by_dashboard`). `Merchant().UpdateControls` or `openrails merchant catalog file|dashboard` switches it; the catalog stays as it is. Starting OpenRails never applies one.


Products, prices, meters and allowances are maps keyed by stable keys you choose. `entitlements` are plain strings your app gives meaning to; `default_entitlements` grants keys to every customer, product or not; none of them names an allowance, whose amount every customer gets and whose levels raise it ([allowances](#allowances-and-the-gate)); `required_entitlements` must already be held to buy, to change a subscription into the product and to record a payment of an invoice for it, held when the customer paid (`403 entitlement_required`); `tier_group` and `tier_rank` make a plan family that upgrades and downgrades within itself, and a metered price on a plan prices its holders' usage ([usage](#usage-and-running-charges)); `credit_grant` makes a product top up a balance. Every amount a document carries is written in major units with its currency, as `9.99 USD` or `0.001 USD`, a merchant's unit to six places (`1.5 CREDITS`), exactly: more places than the currency counts, a currency other than its price's, or the integer form (`unit_amount: "1000"`, refused with the `"0.001 USD"` it means) is refused. A fixed price's `amount` is `9.99 USD`; a metered price's rate card writes `unit_amount`, `maximum_amount`, `flat_amount` and a package's `amount` the same way, and names its currency unless it is `dynamic`; `billing_interval` (`30 days` / `P30D`, or `1 month` / `P1M` for a calendar month that keeps the billing day) makes it recurring; `access_duration` defaults to the interval (`P7D`, `PT24H`, etc.), or `forever` for a one-off; `quantity: {min, max}` sells seats; `customer_amount` lets the buyer name the amount; `sell_via` restricts it to `card` or `solana`. A quantity a document carries is a bare decimal in its meter's unit, to six places, never with a currency (`"0.5"`, `1000`), beside amounts that always name theirs: `tiers: [{up_to: "1.5", unit_amount: "1 USD"}, {unit_amount: "0.50 USD"}]`. The quantities are a metered price's tiers' `up_to`, a package's `package_size` and `free_units`, and a meter allowance's `amount`, levels and rollover amounts (a rated-spend allowance's are amounts, `"5 USD"`). The API and the Go client carry both amounts and meter quantities as exact major-unit decimal strings (`catalog.Decimal`, e.g. `"0.5"` for half a unit, `"9.99"` for $9.99), stored internally as integer micro-units.

```go guide:catalog-apply
products, err := catalog.ReadFile(path)
if err != nil {
	return err
}
receipt, err := shop.Catalog().Apply(ctx, products)
if receipt != nil {
	if _, werr := io.WriteString(out, receipt.String()); werr != nil {
		return werr
	}
}
return err
```

A document is the whole catalog. Applying it makes each product, price key, meter, allowance and grant it declares match its declaration, whole: an omitted field is its default. A product or price key it does not declare is archived, never deleted; a meter or allowance it does not declare is kept. Archiving a metered price stops rating usage on its meter. Applying it again changes nothing. `GET /v1/catalog/document` reads the live catalog, of any size, as a document that applies back unchanged, archived objects left out: the start of a file for a merchant moving from the dashboard. A catalog past a document's caps (2000 items, 1 MiB) is still read whole, with the reason it cannot be applied back as one file in the `OpenRails-Catalog-Not-Applicable` header. `DELETE /v1/products/{id}` removes a product without billing history. Changing a price's financial terms creates an immutable version and archives the current one; the `vN` suffix on a Price ID identifies one version. Accepted purchases and renewals retain their terms.

Objects apply independently. One that fails (a price no method can sell, a provider that does not answer for a new provider price, a write that refuses it) is named in the receipt's `Failed`, the others apply, and `Apply` answers the receipt with a `catalog_apply_failed` `*billing.StatusError` whose `CatalogReceipt` it is (`422` over HTTP). Fix the file and apply it again. A retry with the same `openrails.WithIdempotencyKey` (or `Idempotency-Key` header over HTTP) answers its receipt.

`default_entitlements` replaces the list of keys granted to every customer. `entitlement_replacements` renames or removes entitlement keys across products in one operation, before product declarations: a key's holders keep it under its new name. A document whose products still grant a key it replaces is refused.

A catalog built from code is one document holding every product:

```go guide:create-price
products := map[string]catalog.ApplyProduct{}
for _, post := range posts {
	products["post-"+post.Slug] = catalog.ApplyProduct{
		DisplayName: catalog.Value(post.Title),
		Prices: map[string]catalog.ApplyPrice{"usd": { // the price key; the id becomes post-<slug>:usd:v1
			Kind:            catalog.PriceFixed,
			Currency:        catalog.Value(catalog.Currency("USD")),
			ApplyFixedPrice: &catalog.ApplyFixedPrice{UnitAmount: catalog.Value(catalog.Decimal("4.99"))}, // $4.99
		}},
	}
}
return shop.Catalog().Apply(ctx, &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion, Products: products})
```

A price id is `product-key:price-key:v1` (`billing.ParsePriceID`). Your server reads the catalog and puts products in its own pages with `billing.BuyerPrices`, or a storefront reads the buyer-safe public pricing table at `GET /v1/merchants/{slug}/pricing`. A price migration moves each subscription at its first renewal on or after `EffectiveAt`, a renewal later for a rise inside the merchant's `reprice_notice_window_days` unless acknowledged, and blocks subscriptions a provider cannot move (CCBill, Solana). It archives its sources; a source it could not archive is in `Warnings`. Per-object edits for meters, allowances and provider prices, plus price history and verification, are the console's and HTTP's ([HTTP-only](#http-only-operations)).

## Entitlements and access

An entitlement is a plain string a product grants. A customer holds a key during each window of a product that grants it now, and always holds the keys the catalog grants every customer (`default_entitlements`); nothing stores a customer's keys. Editing a product's keys changes every holder at once, past and present: a key added later counts from the start of each holder's window, and a removed key is gone from every read. Staff grant products, never keys: a key with no product for sale gets a product with no live price. Keys are boolean: an allowance's level may name one to raise its amount for the key's holders ([allowances](#allowances-and-the-gate)).

### Entitlements

| Method | Use it to |
|---|---|
| `Check` | which of up to 100 keys (and 10 prefixes) a customer holds now or `At` an instant, with seat quantities; `Tenure` adds each key's elapsed access in seconds, for loyalty rules |
| `List` | keys held, by customer or by key: a page of users in one call |
| `CreateGrant` | grant one product free for `Hours`, until `EndsAt`, or indefinitely; accepts `openrails.WithIdempotencyKey` |
| `Grant` | grant up to 100 products free, all or none, for `Hours`, until `EndsAt`, or indefinitely; accepts `openrails.WithIdempotencyKey` |
| `RequestRenewal` | ask up to 100 customers holding one product free to subscribe by a deadline at least 24 hours ahead, when their access ends, optionally attaching a discount and queuing an `access_renewal_required` notice; who paid or was granted access by staff is skipped, and a later deadline already promised is kept; `DryRun` previews each outcome and the grants it would cut; accepts `openrails.WithIdempotencyKey` |
| `ListGrants` | the windows of products customers hold, bought, subscribed or granted: the grant to revoke |
| `Revoke` | revoke one window, with a reason |

Gate the feature where you serve it:

```go guide:entitlement-check
claims, signedIn := verify.ClaimsFromContext(c.Request.Context()) // set by authkitgin.Optional
if !signedIn {
	return map[string]bool{}, nil
}
customer, err := billing.ParseCustomerID(claims.UserID)
if err != nil {
	return nil, err
}
check, err := bill.Entitlements().Check(c, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: entitlements})
if err != nil {
	return nil, err
}
return check.Entitlements, nil
```

```go guide:grant-access
_, err := shop.Entitlements().Grant(ctx, []billing.CreateEntitlementGrantParams{{
	CustomerID: customer,
	ProductID:  product,
	Hours:      new(7 * 24), // after its latest live window; nil with no EndsAt is indefinite
	Reason:     billing.GrantReasonComp,
}}, openrails.WithIdempotencyKey(key))
return err
```

Never infer access from subscription status. `subscription_canceled` means renewal stopped while paid access remains; `subscription_ended` means access closed. A remote handle with an API key caches allowed keys ([caching](#caching)); a check for the present can ask for `IncludeValidity` (`ValidUntil`, the next scheduled change).

## Customers

| Method | Use it to |
|---|---|
| `List` | list and search customers |
| `Get` | read one: settings, balances (available, accrued, rate and when it runs out), arrears, payment summaries, default card, contact |
| `Create` | create one customer not billed yet |
| `Ensure` | make up to 100 customers not billed yet in a batch, so they are listed and read like any other; ensuring one again changes nothing |
| `Update` | set the customer's key, its own credit and collection terms, limits and usage suspension, invoice profile and low-balance lines; currency settings merge by currency, limits by key |
| `Delete` | the account's deletion: each live subscription is canceled as an account deletion, access ending now, then its personal data is erased; its billing stays |
| `CreateCreditGrant` | fund one customer's balance directly ([credits](#credits)) |
| `Credit` | fund up to 100 balances directly in a batch ([credits](#credits)) |
| `GetCreditGrant`, `ListCreditGrants` | read or list credit grants |
| `GetCreditBalance`, `ListCreditTransactions` | read a customer's credit balance or list its balance movements |
| `CreateToken` | a remote handle's customer token for billing-ui ([credentials](#credentials)) |
| `CreateSession`, `RevokeSession` | mint or immediately revoke a short-lived opaque browser session (`csess_`) scoped to `/v1/me/*` |
| `ListAddresses`, `GetAddress`, `CreateAddress`, `UpdateAddress`, `DeleteAddress` | manage a customer's saved shipping and billing addresses and default shipping address |
| `CreateDiscount`, `ApplyDiscount`, `ListDiscounts`, `RevokeDiscount` | attach a discount or claim an offer code onto a customer for automatic checkout application, list attachments, and revoke active attachments |
| `CreatePriceOverride`, `ListPriceOverrides`, `GetPriceOverride`, `SupersedePriceOverride` | create, list, inspect, and supersede bi-temporal per-customer negotiated metered rate overrides without cloning catalog products |

A credit limit of `"0"` allows no arrears and `Inherit: true` restores the merchant's default.

**Trust.** OpenRails earns no trust tier from what a customer paid. A trust system of your own reads each customer's `PaymentSummaries` (per currency, what it paid net of refunds and chargebacks, and when it first paid) and the event log, and sets with `Update` the customer's own credit limits, collection terms (`UsageBilling`'s `CollectionThreshold`, `DelinquencyGraceDays`, `DelinquencyFloor`), limits (`Limits`, on the merchant's [limits](merchant-configuration.md#usage-terms-and-limits)) and `UsageSuspended`, which refuses its usage (`usage_suspended`) and changes nothing else. Each such change needs a `Reason`; `GET /v1/customers/{customer_id}/changes` lists them with who made each. Catalog allowances, what customers buy, take no customer's own amount.

**Keys.** A customer's `key` is your own identifier for it, such as your account id, so usage and usage reads can name the customer without its UUID. Set it with `Update` (`Key: catalog.Value("acct-42")`; `catalog.Null[string]()` clears it). A key is 1 to 255 bytes of printable text without surrounding spaces, never a UUID in any spelling, `.` or `..` (`400 invalid_param`); one another of your customers holds is `409 customer_key_taken`. Keys are per merchant. Set a customer's key before sending usage by it: usage naming a key no customer holds is refused for good (`resource_not_found`), not held until one does. An account deletion (`Delete`) clears the customer's key with its other personal data; when the erasure is held past its budget, the key stays until the hold clears. A merchant purge clears every customer's key.

```go guide:customers
c, err := shop.Customers().Get(ctx, customer) // settings, balances, contact; 404 if it never billed
if err != nil {
	return err
}
_, err = shop.Customers().Update(ctx, c.ID, billing.UpdateCustomerParams{
	CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: "75"}}, // $75 of arrears
	Reason:       "a year of on-time payments",                           // recorded with who made the change
})
return err
```

**Contacts.** OpenRails reads each customer's contact (email, username, name) from your directory. Embedded, `Deps.UserInfo` answers staff reads, searches, and erasure matching (AuthKit's `ak.UserInfo()`, or your own `Get` and `Search`); a customer it does not name is read from the contact your import declared. That copy is kept only for customers whose notices are not published to a document endpoint. OpenRails serves no SCIM of its own: a host without a directory implements `userinfo.Lookup` or runs AuthKit's, whose SCIM endpoint other systems push to. Without `Deps.UserInfo`, a customer's own credential fills its contact as it is used: the verified email and username your Authenticator reports for it are kept, undated, so they fill a contact your import never declared and never replace one it did, nor an erasure. `Customers.Delete` ends the customer's access now: it cancels each live subscription, and revokes the paid period of one canceled before, as destructive actions admitted together within the merchant's destructive-action limits (none runs if any is refused; retry until it succeeds). It then erases the customer within the merchant's own erasure budget (100 an hour and 1000 a day), which no refund or cancellation shares: its contact, its key, notifications (in the event log too), checkouts' attribution and usage's invoker and metadata, permanently (a later import does not restore the contact). Erase the customer here before you hard-delete the user. If your purge hook runs after soft deletion, call `Customers.Delete(ctx, id, billing.DeleteCustomerParams{Emails: verifiedEmails})` with addresses you verified for that subject. The HTTP equivalent is an optional JSON body with an `emails` array on `DELETE /v1/customers/{customer_id}`. Admission combines those addresses with directory and kept addresses and saves the IDs of matching unmatched import records, including when the merchant has no customer row. If the directory lookup fails, the call answers `503`. Retry before hard deletion. As it runs it records `customer.erased` in the event log (`data`: `customer_id`, `account_id`, `account_issuer`; `billing.CustomerErasedHostEvent`): erase what you keep of the customer when you read it. A publishing destination's notices of the customer are withdrawn. An erasure waiting on the budget or hold returns state `held` (HTTP 202). A finished core erasure returns `committed` (HTTP 200). Keep the user available for retries until the result is `committed`. A retry with evidence already covered returns the existing erasure receipt. A held erasure waits while the merchant's erasure [hold](#destructive-holds) stands, until a person holding `merchant:config:manage` and `merchant:customer:manage` resolves its `hold.erasures` incident (`POST /v1/incidents/{id}/resolve` with a reason), or a root operator holding `root:admin-rate-limits:unlock`. An erasure that finds the drains busy answers `503`; retry later. On a standalone server or the hosted platform, your issuer pushes to the server's directory (`/directory/scim/v2`), and verified contact claims in customer tokens fill in as they are used, including the email your backend asserts in `Customers.CreateToken`. Host-supplied directory emails (from `Deps.UserInfo` and AuthKit's SCIM `/directory/scim/v2`) are trusted as given for customer messages, whereas AuthKit and credential token claims require a verified email (`email_verified`).

## Merchant configuration and PSPs

A merchant's configuration is its display name, settings, notification operators, PSPs and custodians, credentials included, in a file read at startup or in Vault; its format, every rail's PSP and the settings are [merchant configuration](merchant-configuration.md).

### Merchant

| Method | Use it to |
|---|---|
| `Get` | read name, settings and `revision`; never credentials |
| `Update` | merge settings (Vault only); `ExpectedRevision` refuses a concurrent edit (`409 revision_mismatch`) |
| `Import` | land a legacy book declared as facts at one `AsOf`, keyed by source ids; a re-post reports `skipped` ([imports](#imports-and-archives)) |
| `GetControls` | read the operator controls live: `writes` (`readonly`, `limited`, `full`), `destructive_armed` and the last change |
| `UpdateControls` | change them at once, with a `Reason` recorded in the history; the next operation runs under them |
| `GetPendingActions` | list concrete staged/held actions (`billing.actions`, plus held customer notices while `readonly`), with blockers and totals |
| `ApprovePendingActions` | approve named waiting system actions, or with destructive confirmation a person's own action held only by disarmed, with a `Reason` (records pre-approval under `readonly`, wakes immediately under `limited`, and optionally confirms single-action destructive admission) |
| `DiscardPendingActions` | permanently discard named unsubmitted staged actions or held customer notices under any write posture including `readonly` |

A new merchant is `readonly` and destructive actions disarmed until its controls change ([standalone.md](standalone.md#merchant-controls)). `UpdateControls` takes the host in process, or the person `embedded.ActingFor` names; over HTTP a person's credential (`403 person_required` for an API key), so a hosted product lets its merchants toggle them with their own sign-in. PSPs, custodians and the configuration history are the console's and the `openrails` CLI's ([HTTP-only](#http-only-operations)).

## Invoices and checkout

Create a checkout session when a customer is choosing and paying for a purchase. It freezes the selected lines and total for 24 hours. Once payment succeeds, the session becomes `complete` and its `invoice_id` identifies the numbered paid invoice. Issue an invoice directly when a customer owes a bill you want them to pay later. Subscription renewals and usage bills also use invoices. Their frozen lines describe what was billed, and the payments record the money that moved.

**In the browser** the signed-in customer buys with billing-ui. Your server reads the products it sells (`Catalog.ListProducts`, `billing.BuyerPrices`) into its page:

```go guide:buyer-prices
var listed []billing.Product
for product, err := range bill.Catalog().ListProducts(c, billing.ProductListParams{Archived: new(false), ForSale: new(true), Keys: keys}) {
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	listed = append(listed, product)
}
// Each product's prices as a buyer sees them, for the page's BuyButtons.
prices := map[string][]billing.Price{} // by product key
for _, product := range listed {
	prices[product.Key] = billing.BuyerPrices(product.Prices)
}
```

```tsx
<BuyButton price={course.prices[0]} signedIn={signedIn}
  onSignInRequired={openSignIn} onPaid={() => refetchAccess()} />
<ProductList products={products} signedIn={signedIn}
  onSignInRequired={openSignIn} onPaid={() => refetchAccess()} />
```

A button opens the customer's checkout session (`POST /v1/me/checkout-sessions`) and pays it with `<CheckoutPayment>`. On a site in `checkout.embed_origins`, it can frame the session's pay URL with `<EmbeddedPayment>`. Configure backup providers server-side in the merchant's `checkout.fallbacks`, by PSP key (e.g. `ccbill: { for: [nmi-primary], after_failures: 2 }`; a name that is not one of the merchant's PSP keys is refused): OpenRails withholds the fallback from `payment_options` until the primary providers fail `after_failures` times on that payable, or none of them is one a payment page can show. `onPaid` receives the completed session. Confirm access from your server before displaying purchased content.

**From your server**, create a checkout session with a hosted payment link and redirect the customer to that link.

```go guide:checkout
// key is made when the buyer decides, stored, and resent on every retry.
session, err := shop.Checkouts().Create(ctx, billing.CreateCheckoutSessionParams{
	CustomerID: customer,
	Lines:      []billing.LineParams{{PriceID: price}},
	PayURL: &billing.CheckoutPayURLParams{
		SuccessURL: "https://shop.example/thanks?checkout={CHECKOUT_SESSION_ID}",
		CancelURL:  new("https://shop.example/cart"),
	},
}, openrails.WithIdempotencyKey(key))
if err != nil {
	return "", err
}
return *session.PayURL, nil // redirect the buyer there
```

**Attribution.** Pass `Attribution` on `Checkouts.Create` or use billing-ui's `attribution` prop on `BuyButton`, `ProductList` and `Cart`. OpenRails drops invalid fields, reduces referrers to their host, and keeps campaign term and content for merchant reads. Set commission-bearing affiliate values through your server. Merchant session reads show the checkout facts, including attribution and funnel timestamps. billing-ui sends the `BillingProvider` locale as `Accept-Language`.

**Hosted links.** The pay page runs on a separate checkout origin ([embedded](embedded.md#checkout-page), [standalone](standalone.md#the-payment-page)). A checkout link is `/pay/<checkout_session>#<secret>` and expires with the session. Its `success_url` and `cancel_url` can use `{CHECKOUT_SESSION_ID}`. For a bill issued through `Invoices.Create`, the link is `/pay/<invoice>#<secret>` and the placeholder is `{INVOICE_ID}`. That link lasts an hour by default, configurable from 30 minutes to 24 hours. The bill stays open after the link expires. Set `SavedPaymentMethods` only for customers your site has signed in. Set `Embedded: true` to frame the page on a registered origin.

**Payment.** Send one of a saved card (`payment_method_id`), a PSP token and `psp_id`, a Solana token symbol, or a return URL for a provider-hosted page. Pay requests include the expected total and an idempotency key. An action-required response can ask the customer to authenticate, follow a hosted page, or sign a Solana wallet transaction. Use confirm after they take the requested action. In the EEA and UK a new card is kept for reuse only with the customer's opt-in (`reusable: true`). The card paid with becomes the customer's default card; `keep_default: true` keeps the one they have, and the subscriptions it buys then keep the new card as their own.

**Billing fields.** The merchant's `checkout.billing_fields` controls the billing country and postal code requested with a new card. Country defaults to required and postal code defaults to required in the US. The NMI and platform vault flows enforce these settings for card saves and pays using `payment.billing_details`. Stripe's Payment Element collects its own fields. billing-ui reads the configuration from `GET /v1/me/config`.

### Checkouts

| Method | Use it to |
|---|---|
| `Preview` | price a purchase: line refusals, the total and the payment options |
| `Create` | freeze a customer's purchase, optionally with a hosted link; accepts `openrails.WithIdempotencyKey` |
| `Get` | read a purchase: verify it at `success_url` before fulfilling |
| `List` | list checkout sessions |
| `Update` | bind a customer onto a pre-login checkout session or update its shipping and billing details (`PATCH /v1/checkout-sessions/{id}`) |
| `Expire` | expire an open checkout session early |

### Invoices

| Method | Use it to |
|---|---|
| `Preview` | price an invoice before issuing it |
| `Create` | issue a bill paid later on your site, or create an editable pre-finalization draft (`AutoFinalize: false`), or charge the customer's default card (`CollectionMethod`); one in the merchant's own units is paid from the balance at once; accepts `openrails.WithIdempotencyKey` |
| `Get` | read a bill, or the paid invoice a checkout produced |
| `List` | list invoices |
| `Update` | edit lines, memo, due date, or metadata on an editable draft merchant invoice (`PATCH /v1/invoices/{id}`) |
| `Delete` | delete an editable draft merchant invoice and its lines (`DELETE /v1/invoices/{id}`) |
| `Finalize` | assign a sequential invoice number, set `finalized_at`, transition a draft merchant invoice to `open` (or `paid` if zero-total / unit-funded), optionally attach a pay URL, and emit `invoice.finalized` (`POST /v1/invoices/{id}/finalize`) |
| `Void` | void an open invoice |

Waiving and marking invoices uncollectible and reading renewals are support work in the console; a lost create is recovered by replaying its key.

### CreditNotes

Issue and inspect immutable GAAP / EU-VAT credit notes (`Client.CreditNotes()`, `/v1/credit-notes`) adjusting finalized invoices with per-merchant gapless `CN-000001` numbering and allocations across cash refunds, customer wallet credit balance, open-invoice reductions, and out-of-band settlements.

| Method | Use it to |
|---|---|
| `Create` | issue an immutable credit note against a finalized invoice (`POST /v1/credit-notes`); accepts `openrails.WithIdempotencyKey` |
| `Preview` | compute line totals, allocations, and remaining ceilings without writing rows or consuming a sequence number (`POST /v1/credit-notes/preview`) |
| `Get` | read one immutable credit note with its lines (`GET /v1/credit-notes/{id}`) |
| `List` | list credit notes, newest first, optionally filtered by `InvoiceID` or `CustomerID` (`GET /v1/credit-notes`) |

### Commits

Create and manage first-class prepaid credit commitments and postpaid minimum spend commitments / MARCs (`Client.Commits()`, `/v1/commits`) layered onto scoped credit grants, invoices, and ASC 606 revenue recognition.

| Method | Use it to |
|---|---|
| `Create` | create a prepaid (`grant_on: "paid"` or `"invoiced"`, optional rollover cap/duration) or postpaid minimum-spend commit with an explicit or evenly split installment schedule (`POST /v1/commits`); accepts `openrails.WithIdempotencyKey` |
| `Get` | read one commit with its ordered installment tranches (`GET /v1/commits/{id}`) |
| `List` | list commits, newest first, optionally filtered by `CustomerID`, `Kind`, or `Status` (`GET /v1/commits`) |
| `Cancel` | cancel future scheduled installments of a commit while keeping already issued invoices and minted grants intact (`POST /v1/commits/{id}/cancel`) |

### DuplicateResolutions

Inspect duplicate-billing credit resolutions and convert remaining unspent credit into card refunds (`Client.DuplicateResolutions()`, `/v1/duplicate-resolutions`).

| Method | Use it to |
|---|---|
| `List` | list duplicate-billing credit resolutions newest first (`GET /v1/duplicate-resolutions`) |
| `Get` | read the cash paid out, refunds pending, spendable credit, and 180-day refundable preview (`GET /v1/duplicate-resolutions/{id}`) |
| `ConvertToRefund` | atomically debit remaining unspent credit and queue cash refunds newest-first within 180 days (`POST /v1/duplicate-resolutions/{id}/convert-to-refund`). Requires `openrails.WithIdempotencyKey` for each confirmation. Reuse the key and reason to read the original refunds’ current outcomes after a lost reply. Each refused, canceled, discarded or confirmed unexecuted refund returns its credit as a new grant with the original terms. Use a new key for a later confirmation. |

### Content-Security-Policy

The payment page sends its own policy: its scripts, the PSPs' field origins, the captcha provider's, and `frame-ancestors` naming only the merchant's `checkout.embed_origins` (`'none'` without them). It needs nothing from you.

A page of yours that renders billing-ui runs the same PSP scripts in your origin. Beside your own sources, its policy allows the PSPs your merchants use:

| Directive | Sources |
|---|---|
| `script-src` | Stripe `https://js.stripe.com https://*.js.stripe.com`; NMI Collect.js `https://secure.nmi.com https://secure.networkmerchants.com` for live and test, `https://sandbox.nmi.com` for sandbox; the Basis Theory card vault `https://*.basistheory.com` |
| `frame-src` | the same, Stripe's `https://hooks.stripe.com` (a bank's challenge), and the checkout origin when the page frames a pay URL (`<EmbeddedPayment>`) |
| `connect-src` | the billing client's `baseUrl` origin, `https://api.stripe.com`, the NMI origins, `https://*.basistheory.com` |
| `style-src`, `font-src` | `https://secure.nmi.com https://secure.networkmerchants.com` for live and test, `https://sandbox.nmi.com` for sandbox, for Collect.js field styles |
| `frame-ancestors` | `'self'`: no other site frames a page that takes cards |

For `environment: sandbox`, the NMI Collect.js script is `https://sandbox.nmi.com/token/Collect.js`. For `live` and `test`, it defaults to `https://secure.networkmerchants.com/token/Collect.js` and also accepts `https://secure.nmi.com/token/Collect.js`. Sandbox pages add `https://sandbox.nmi.com` to the same directives as the live NMI origins (`script-src`, `frame-src`, `connect-src`, `style-src`, `font-src`).

A page that frames a pay URL and sends `Permissions-Policy` lists the checkout origin under `payment`, so Apple Pay and Google Pay work in the frame.

## Subscriptions

A subscription's `status` is its billing lifecycle (`active`, `past_due`, `awaiting_method`, `pending`, `unverified`, `canceled`), never its access: an active one can have an expired short window, a canceled one can keep paid access. Check entitlements. `unverified` means OpenRails could not confirm the provider's state; it keeps access until evidence arrives.

| Method | Use it to |
|---|---|
| `List` | read them, with price, product, access, scheduled change, card and recovery, their `State` and `Terms`; `Dunning: true` lists open renewal cases |
| `Get` | read one |
| `Update` | update mutable engine-owned subscription settings such as `consolidate_with_usage` (`PATCH /v1/subscriptions/{id}`) |
| `Cancel` | stop renewal at period end; `RevokeAccess` ends access now; `AccountDeletion` cancels locally and holds the provider stop; `StopDunning` ends one in dunning now |
| `ListItems` | list the live recurring items of one subscription in position order |
| `CreateItem` | add a recurring add-on item to an active engine subscription; pass `WithIdempotencyKey` and `ProrationBehavior: "none"` for staff additions that charge nothing now |
| `UpdateItem` | update a subscription item's price, seats, or scheduled change; pass `WithIdempotencyKey` |
| `DeleteItem` | remove a non-primary subscription item at `period_end` (default) or immediately with `Effective: "now"` (and optional `RevokeAccess`); pass `WithIdempotencyKey` |
| `PreviewItemChange` | quote adding, updating, or removing a subscription item without mutating state |

```go guide:subscriptions
subs := shop.Subscriptions()
for sub, err := range subs.List(ctx, billing.SubscriptionListParams{CustomerID: customer, Status: billing.SubscriptionActive}) {
	if err != nil {
		return err
	}
	_, err := subs.Cancel(ctx, sub.ID, billing.CancelSubscriptionParams{
		Reason: "customer request", // RevokeAccess: true would also end access now
	})
	if err != nil {
		return err
	}
}
return nil
```

Customers change plans in billing-ui; staff change, resume and move them in the console.

- **Changes.** An upgrade or more seats charge now (the new price less unused credit); a downgrade or fewer seats apply at period end as its `scheduled_change`. Another change while one is scheduled is `409 subscription_change_already_scheduled`. A price migration's move reads as the `scheduled_change` (`source` `migration`) while none is pending and waits while one is. An NMI schedule keeps its billing date, so only a price of the same cycle qualifies (`409 subscription_change_cadence_unsupported`), and a named NMI plan needs a linked plan on the target (`409 subscription_change_requires_linked_plan`). CCBill upgrades redirect; downgrades are refused.
- **Cancels.** A staff cancel of an NMI or CCBill schedule cancels it at once; while the merchant's destructive actions are disarmed its provider stop waits for their arming (`blocked_by` the `disarmed` control's `hold.controls` incident), and the provider keeps billing until then. A customer's own cancel can stop the provider schedule while the merchant's destructive actions are disarmed. It counts against the [destructive-action breaker](standalone.md#destructive-action-breaker). Once the merchant or deployment trips its quota, new cancels are refused with `429 rate_limit_exceeded` and queued provider stops wait on the `hold.breaker` incident until the trip expires after a day or a person resolves it. A card renewal in flight no longer blocks a cancel: the cancel is recorded at once. If its pending charge succeeds, the customer keeps that paid period; a `revoke_access` cancel refunds it instead. A submitted Solana renewal still refuses a cancel (`409 payment_in_progress`); a Solana cancel needs no signature.
- **Dunning.** OpenRails automatically retries the renewals it collects using built-in smart heuristics sized to the cycle (2 retries for 4–27 day cycles, 4 retries for 28+ day cycles capped within 15 days of the failed payment, with the 5th failure canceling; transient try-again answers back off at 1h, 4h and 12h plus jitter; soft declines snap to weekday payday mornings — 1st, 15th, 25th, last business day, Fridays, or Monday clearing after a weekend payday — daily-limit resets, or local weekday banking hours within network limits). `dunning_policy` configures only `customer_retries` (0–5, default 3), `access_during_dunning`, and `access_while_renewal_held`. The case is on the renewal invoice (`Subscription.dunning.invoice_id`). Stripe- and CCBill-billed subscriptions use the provider's own retries. A declined renewal is an open invoice the customer pays with a saved card (`POST /v1/me/subscriptions/{id}/retry-now` for a provider-scheduled one); a retry of a card past its allowance is refused `payment_not_retryable` before any provider call.

## Payments and refunds

### Payments

| Method | Use it to |
|---|---|
| `List` | list payments |
| `Get` | a payment with its refunds and invoice |
| `Create` | record an external payment against an open invoice |
| `Refund` | refund through the PSP, in full or in part; `RefundReason` says why (default `requested_by_customer`), `Reason` in the merchant's words; a refund returning all of a period’s funding ends the access it bought unless `KeepAccess`, and a partial one keeps it; accepts `openrails.WithIdempotencyKey` |

```go guide:refund
// key: one per refund decision; a retry with it refunds once
return shop.Payments().Refund(ctx, payment, billing.RefundPaymentParams{
	Full:         true,
	RefundReason: billing.RefundRequestedByCustomer,
	Reason:       "canceled within the first day",
}, openrails.WithIdempotencyKey(key))
```

A refund through Solana is `refund_unsupported`, and so is a CCBill refund of anything but a subscription's one charge, whole: CCBill's DataLink refunds a subscription's first charge and cancels it, and its Refund notice books the refund, so the call answers `202` with the refund pending. After an upgrade, refund the new plan's charge, not the old plan's: the upgrade already credited the old plan's unused part, and nothing stops a refund of the old charge from paying that part back a second time. A settled refund or chargeback of a credit pack withdraws the credit its cash bought from the pack's own grant, as far as that grant still holds it; credit already spent stays spent, and no other credit is touched. A chargeback revokes the access its payment bought. A staff refund keeps access until the period is fully refunded, and `KeepAccess` preserves access after that. A provider dashboard refund follows the same default funding rule. Explicit `provider_refund_access` settings still apply to provider dashboard refunds. A refund never cancels a subscription, even one that revokes access to its latest period: renewal stays scheduled, and the next successful charge grants its own access. Cancel it as a separate action (`Subscriptions.Cancel`). Staff never start a card charge.

For a single membership period paid with card and prepaid credit, use `CreditNotes.Create` with `ReturnPrepaidCredit` and set `CreditAmount` to the invoice’s full prepaid share. Each returned lot keeps its funding kind and expiry. Include the remaining card refund as `RefundAmount`, or omit it to return the prepaid share separately. Under the default rule, the period ends only after both shares have been returned. If the provider declines the card leg, retry it through `Payments.Refund` with a new key. Reuse the credit note key to read the original result.

**Disputes.** The processor handles the case and dispute correspondence. OpenRails records confirmed debits and recoveries, and a chargeback triggers the fixed policy for the access and saved card tied to the reversed payment. Each chargeback raises a customer review incident. An unmatched NMI entry waits for an operator to identify the charge with `openrails disputes attach`. Stripe early fraud warnings use the separate `fraud_warning_refund` setting. [Dispute accounting and payment protection](architecture/refunds.md#dispute-cases-and-payment-protection).

**Saved cards.** A method is `{id, rail, psp_id, status, card, billing_details, health, mandates, default, …}`; only `active` ones are charged. A customer has one default card at each merchant (`PUT /v1/me/default-payment-method`), in every currency; a crypto or merchant-unit balance has none. The card a purchase is paid with becomes the default when the customer has none, or replaces theirs (the most recent card wins); every subscription following the default moves with it (an NMI schedule once its swap, queued by the purchase, runs), and the purchase's subscriptions follow it too. A subscription has its own card only when the customer or staff choose one (`PUT /v1/me/subscriptions/{id}/payment-method`, `PUT /v1/subscriptions/{id}/payment-method`; `null` follows the default again), when the purchase kept the default (`keep_default`), or when the card cannot become the default then (it holds no collection agreement, the customer revoked theirs, or a subscription following the default would need a verification or another rail's card). Paying a renewal invoice with another card makes it the default for a subscription following it, else the subscription's own card. Renewals and usage collection charge the subscription's own card, else the customer's default card; with neither, or with no active recurring agreement, the renewal waits for the customer (`awaiting_method`) and never charges another card. A card in a PSP's own vault is charged through that PSP alone, a neutral vault's card through any PSP its vault reaches; any other is refused before a provider is asked (`409 payment_method_psp_mismatch`), a default whose subscriptions sit on another PSP account than the card's included. A charge mandate is the customer's permission to charge a card without them present (`recurring` for one subscription, `unscheduled` for usage, one per customer); the customer revokes one at `POST /v1/me/mandates/{id}/revoke`, which cancels the subscription at period end, or bills the usage owed in every currency (`usage_invoices`), stops its collection and keeps each balance to what it holds until a default card is set again, and the merchant gets `mandate.revoked`. A card reissued under another brand waits for the customer's consent (`POST /v1/me/mandates/{id}/reconsent`, or paying with the card present) before it is charged again. A HyperSwitch-custodied card is saved in two steps: `POST /v1/me/payment-methods` answers a `capture` next action, then `/{id}/confirm` with the custodian's token.

## Credits

A product with a `credit_grant` (`credit_grant: {amount: 25 USD, expires_after_days: 365}`, or `{amount: 500 CREDITS}`) tops up a balance in a registry currency or one of the merchant's own pricing units (`settings.pricing_units`) that usage priced in it draws down; gates call it the built-in allowance `balance`. Credit offsets the merchant's own charges only: it is never withdrawn as cash or transferred. The [gate example's catalog](../examples/gate/catalog.yaml) sells one beside its meters and allowances.


A credit product is a fixed pack (`amount` + `expires_after_days`, default 365) or a one-off top-up (`from_payment: true`): each settled payment creates one wallet grant whose amount and expiry are frozen at purchase. Credit in a currency is sold in that currency, and may grant more than it costs (`{amount: 110 USD}` for $100). `from_payment: true` (with its `currency`) only applies to one-off deposit prices and grants what was paid, with a `customer_amount` price (`{min_amount: 5 USD, max_amount: 500 USD}`) whose amount the buyer names on the invoice line. A recurring engine-owned price carrying a fixed `credit_grant` (in a real currency or a declared merchant unit) delivers a distinct paid lot (`funding_source: "recurring"`) on each settled cycle with `expires_at = paid_at + expires_after_days` independent of the billing cycle: lots stack FIFO across renewals and survive cancellation until they expire. This is orthogonal to a resetting credit allowance (under `allowances`), which issues free per-customer fixed-window grants that reset and lapse with each window. A settled refund or chargeback of a purchase or renewal cycle withdraws its share of the credit from that payment's own grant, as far as that grant still holds it: credit already spent stays spent, nothing is owed for it, and no other cycle's or purchase's grant is touched. A refund the provider has not settled, or refused, withdraws nothing.

A `credit_grant` in one of the merchant's own units names its `amount`, and every price of the product buys that many units, in whatever currency the price is in, so a $50 pack of 55 credits is a product beside a $20 pack of 20. Each grant records its units, what was paid and in what currency. `Customers.Credit` gives units. Units are spent by usage a metered price charges in the unit and by a one-off price in it: a checkout session (`POST /v1/me/checkout-sessions` with an `Idempotency-Key` and no `payment`) completes from the customer's balance as it is created, and `Invoices.Create` pays its invoice the same way, soonest-expiring grant first; either is refused with `insufficient_credits`. A unit is never owed: a gate decides a request in a unit against the unit balance, and views and usage syncs take the units the merchant declares. Its posting takes what the grants hold; what they cannot pay is the wallet's `overdraft_amount`, which the grants live then (a later window's) and then its next grant pay first. `GET /v1/me/usage` reads usage in a unit at its price. A won dispute recovers the money, never the units, and staff can issue a new grant to compensate. A document writes a unit's amounts as money's (`amount: 50 GOLD`, `credit_grant: {amount: 500 CREDITS}`), to six places and no more than the unit's declared scale; a grant's `unit_price` (`"1 USD"`), what one unit costs, is read only on a `from_payment` grant. A unit's top-up (`from_payment: true` with `unit_price`, one unit's price in a real currency) grants what was paid divided by `unit_price`, rounded down at the unit's scale.

A bought grant's price is deferred revenue, recognised at the grant's rate (paid ÷ face, a pack's bonus included) as its credit is spent; what lapses is breakage. Granted credit is promotional: spending it counts as usage revenue offset by promotional credit. Grants are spent by `priority` (lowest first; free grants default to 1 and paid ones to 2, so free credit goes first), then soonest expiry, then oldest. Usage in a currency draws its credit first as it posts, and the rest is owed: its usage invoices' due, the balance's `Receivable.AmountDue`, never below zero; a payment beyond it is refunded to the payer. A price fall gives back as credit what credit paid, and refunds only what cash paid. `GET /v1/customers/{customer_id}/credit-balance` reads one credit balance; `GET /v1/customers/{customer_id}/credit-transactions` and the customer's `GET /v1/me/credit-transactions` list its movements, each with the `ending_balance` it left. See [wallets and receivables](architecture/credits.md).

`Customers.Credit` funds wallets directly, idempotent per customer on `SourceID` (`Source` is a label); `FundingSource` marks a grant, a promotion or an import, and `Priority` (0 to 255) overrides the default spending priority.

```go guide:wallet-grant
_, err := shop.Customers().Credit(ctx, []billing.CreateCreditGrantParams{{
	CustomerID: customer,
	Currency:   "USD",
	Amount:     "5",       // $5
	Source:     "support", // with SourceID, the grant's identity: a retry grants nothing again
	SourceID:   ticket,
}})
return err
```

## Allowances and the Gate

An allowance under `allowances` is what spends it and how much each customer gets per usage period. Its `amount`, in major units, says what spends it: a plain number with `meter` counts that meter's units (`"10"`); with the built-in `rated-spend` meter it names a real currency (`"100 USD"`) and caps what usage cost, never paying for it; without `meter` it names a currency or a unit the merchant declares (`"5 USD"`, `"10 CREDITS"`) and is credit in that wallet. A meter needs no price.

A credit allowance issues a free wallet grant for each window of its usage period the customer uses, spent before paid grants and lapsing a few minutes after the window ends (so usage admitted in the window and synced late still draws it); its windows are the customer's own, as every fixed window is (below), and rollover amounts, `rolling` and `rate` periods and `billing_period` are refused (`invalid_param`). It is issued lazily: the customer's own read (`GET /v1/me`, `GET /v1/me/allowances`) or a spend from the wallet issues the current window, and usage priced in its currency or unit issues the window it fell in when it posts, minutes after that window ends. Staff and host reads, views and gates count credit still owed without writing, and once a window ends they count its credit only for the usage it still pays, lapsed or not; a window nobody used issues nothing. A window holds the most the customer's levels gave it at any instant so far: an upgrade mid-window adds the difference, a downgrade keeps what was issued, and no later window issues without a qualifying level. Its currency or unit and its usage period are fixed once declared (`resource_conflict`): declare a new key to change them.

Every customer gets the base `amount`. `levels` raise it, in order: `{entitlement: premium, amount: "10"}` qualifies a customer holding the boolean entitlement `premium` (from a product, `default_entitlements` or a staff grant). The last level the customer qualifies for applies, else the base; levels never add up. An amount of `0` still binds: it refuses all the usage it counts (`allowance_not_granted`), never reading as unlimited. A level may override the rollover amounts. A level change mid-period applies at once: the period's balance becomes the new amount less what the period used. Distinct keys all apply: two allowances on one meter both bind, each at its own bound. An exact consumption's counters (a fixed window of a day or less, rolling or rate) take in Redis in one step with their check, less live gates' holds, before it commits; a rollback gives the take back, and a store that cannot answer refuses it `service_unavailable`. `Gate.Allowances` answers each line with its `meter`.

```yaml guide:allowance-catalog
schema_version: 1
meters:
  translation-votes: {aggregation: count}
allowances:
  votes: {meter: translation-votes, amount: "1", usage_period: {interval: "1 week"}, levels: [{entitlement: premium, amount: "10"}]}
products:
  premium:
    display_name: Premium
    entitlements: [premium] # a boolean entitlement the votes level names
```

Every customer gets one vote a week, and `premium` holders ten. A **strict** admission (`AdmitParams.Strict`) decides an action rare enough to take one at a time exactly: OpenRails locks the customer, reads every window whole (other strict admissions, settled and pending usage, gates' usage holds), and takes the units the request's usage counts on each meter reading its event type, all or none, or refuses. It needs no event store and replays by `RequestID`. `Ticket.Release` gives the units back if the action fails; `Ticket.Capture` confirms. A meter a metered price prices is `409 meter_priced`: admit its usage without `Strict`.

```go guide:allowance-consume
vote, err := gate.Admit(ctx, billing.AdmitParams{
	RequestID:  requestID, // a retry with it answers the same vote
	CustomerID: customer,
	Usage:      &billing.UsageEstimate{EventType: "translation-votes"}, // the meter's event type
	Strict:     true,                                                   // decided on OpenRails, under the customer's lock
})
if err != nil {
	return err
}
if r := vote.Refusal(); r != nil {
	return errNoVotesLeft(r.ResetsAt) // allowance_exhausted until the line resets, or allowance_not_granted
}
if err := castVote(ctx, customer, gallery); err != nil {
	_ = vote.Release(ctx)
	return err
}
if err := vote.Capture(ctx, nil); err != nil {
	return err
}
lines, err := gate.Allowances(ctx, customer)
if err != nil {
	return err
}
for _, line := range lines { // the customer's line on the meter, after this vote
	if line.Meter == "translation-votes" {
		showVotesLeft(line.Remaining, line.ResetsAt) // whole votes remaining
	}
}
return nil
```

`usage_period` says when it resets: `interval` in words as `billing_interval` writes them (`"1 minute"`, `"5 hours"`, `"1 day"`, `"1 week"`, `"1 month"`, `"30 days"`; `h`, `d` and `w` also, never `m`, which reads as minute or month) or `billing_period`, and `kind` `fixed` (the default), `rolling` or `rate` (refills continuously), the last two for an interval in minutes to weeks. Without `usage_period` it never resets. A fixed window is the customer's own: the UTC calendar's grid (lengths from the Unix epoch, whole weeks from a Monday, months from the 1st) shifted by a phase OpenRails derives from the customer's id, in whole hours for a period of a day or more, whole minutes for an hour or more and whole seconds below; a month starts on a day from the 1st to the 28th. So customers' resets spread over the period instead of all landing at once, a customer idle for months comes back to the same schedule, and nothing stores it; its daily, weekly and monthly resets fall at the same hour. Each line's `resets_at` says when. A document naming `anchor` is refused. `overage: refuse` (the default) refuses usage once it is used up. `overage: charge` includes usage instead, as OpenMeter's soft limit: usage that fits every `charge` allowance on its meter is free (one whose amount is 0 for the customer includes nothing and bounds nothing), and past any of them it continues, the meter's metered price rating only what is past them, paid as priced usage is (the wallet, then owed where the customer may owe, else refused `insufficient_balance`). A `refuse` allowance on the same meter still refuses. "Pro includes 100 tokens per 5 hours and 250 a week" is two `charge` allowances on `tokens` with Pro's levels; usage a billing period includes is one whose `usage_period` is `billing_period`. Each use is judged at its own instant, in the window the allowance places it in, against the amount the customer's levels gave it then: usage that reaches a window late is free while that window had room, a level counts from when it was held, and when anything was posted never changes a bill. A `charge` allowance names a meter, resets in fixed windows, and carries no overage, rollover or `overrun`. At a reset what is left carries over within `min_rollover_amount` and `max_rollover_amount` (both `0` by default: none): the new balance is `min(max, max(min, ending))` plus the amount, so 10 a week held up to 30 is `amount: "10"`, `max_rollover_amount: "20"`; an overspend carries into the next period only with `preserve_overage_at_reset`. A `refuse` allowance on a meter with a fixed window of a day or less, or a `rolling` or `rate` one, is a counter in Redis; any other is a balance computed when it is read or spent, so a customer that never spends one stores nothing. Allowances on one meter each bind at their own bound. `overrun: admit_while_positive` lets the crossing request finish; `require_estimate` admits only an estimate that fits.

Staff (`POST /v1/customers/{customer_id}/allowance-refills`) refill the customer's allowance now, in its current window: to the amount its levels give it, or with rollover by one refill. A `charge` allowance is not refilled: what is past it is paid. Live usage holds stay counted until capture or release. A retry with the same `source_id` returns the current standing without refilling again. `reason` (1 to 500 characters) says why; the staff action audit (the `admin_allowance_refill` log record) keeps it with who refilled the allowance.

Refusals are verdicts, not errors:

| Deny code | Means |
|---|---|
| `allowance_exhausted` | the allowance is spent until `resets_at` |
| `allowance_not_granted` | an allowance counts the meter at an amount of 0 for the customer, or none counts it |
| `insufficient_balance`, `insufficient_credit`, `outstanding_cap_reached` | the built-in `balance` allowance: prepaid balance, credit line, unpaid arrears |
| `delinquent_unpaid_invoice` | an unpaid usage bill past grace |

**The Gate** admits in your process over any `*Client` whose credential holds `merchant:usage:manage` and `merchant:usage:read`. Each sync of its usage stream answers views: where each customer it serves stands on its allowances, reserving nothing. A decision takes the request's cost from the view, less what the gate itself holds (open tickets and unsettled usage), with no network call; nothing is decided on OpenRails. What a gate holds across a sync reaches the other gates' views as its usage holds. A customer with no view waits for one usage sync. Nothing tunes it.

An allowance, the balance included, may be overshot by a small, bounded amount: what other gates (and batch jobs) admit for the customer within about four sync intervals, plus one request per gate. A long job counts against the other gates' views from its gate's second sync on, at its estimate, so the bound does not grow with how long it runs; its usage takes the hold's place when it settles. Spending past zero posts as owed, or in your own unit as the wallet's overdraft, which its next grant pays. While OpenRails is unreachable a gate keeps deciding on the views it had when the outage began, spending at most its share of what each had left (the remaining under the request's credit line and caps, less what running charges drain, divided by the merchant's live gates), so the gates together never spend more than was left; a request no share covers, or for a customer with no such view, is `openrails.ErrUnavailable`. A gate with nothing to do stops syncing and its usage stream lapses; its next request is decided on its last view, and the next waits for a sync. A request whose view OpenRails refuses (a currency it does not take, or a billing policy it cannot resolve now) gets that error alone; the gate's other customers and usage go on.

```go guide:gate-new
gate, err := openrails.NewGate(client, openrails.GateDeps{})
if err != nil {
	log.Fatal(err)
}
```

```go guide:gate-admit
ticket, err := gate.Admit(r.Context(), billing.AdmitParams{
	RequestID: uuid.Must(uuid.NewV7()).String(), CustomerID: customer, Invoker: customer.String(), Currency: "CREDITS",
	Usage: &billing.UsageEstimate{EventType: "work", Properties: billing.UsageProperties{"units": estimate}},
})
if err != nil {
	http.Error(w, err.Error(), status(err))
	return
}
if refusal := ticket.Refusal(); refusal != nil {
	if refusal.RetryAfterSeconds != nil {
		w.Header().Set("Retry-After", strconv.FormatInt(*refusal.RetryAfterSeconds, 10))
	} else if refusal.ResetsAt != nil {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(time.Until(*refusal.ResetsAt).Seconds())+1, 10))
	}
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(refusal)
	return
}
used, err := doWork(r.Context(), estimate)
if err != nil {
	_ = ticket.Release(r.Context())
	http.Error(w, err.Error(), http.StatusInternalServerError)
	return
}
if err := ticket.Capture(r.Context(), &billing.CaptureUsage{Properties: billing.UsageProperties{"units": used}}); err != nil {
	log.Print(err)
}
```

### Gate

| Method | Use it to |
|---|---|
| `Admit` | decide a request: on the gate's view, or with `Strict` on OpenRails; returns a `*Ticket` |
| `Record` | report a usage event no ticket admitted; one with no id is given one before it is queued, so its resends count once |
| `Allowances` | a customer's lines less usage not yet sent, for display |
| `Flush` | sync now and wait for settlement |
| `Close` | send pending usage and close the usage stream, clearing its usage holds |

`NewGate(client, GateDeps{…})` starts one; a handle made with `embedded.ActingFor` or `embedded.WithTx` is refused. Without the event store, every `Admit` but a strict one answers `409 event_store_required`.

### Ticket

| Method | Use it to |
|---|---|
| `Allowed`, `Refusal` | the verdict, and the `billing.Refusal` with its deny code, allowance and reset |
| `Allowances` | the customer's post-consume standing on each allowance a `Strict` admission checked (remaining units and reset time) |
| `Capture` | report what the request used as one event (its id the request id, from `admit`), sent on the next sync and priced exactly; nil captures the usage it was admitted with |
| `Release` | give the request's take back when the work failed |

Usage is never refused for money: the work happened, and admission is the check before it. A Gate without an outbox keeps captured usage in memory until it is sent: a crash loses it, never billed. `GateDeps.Outbox` stores it before `Capture` returns, and a restarted process resends it. Each process is its own gate with its own usage stream.

**Resource allowances.** Each catalog allowance names a meter, amount and usage period; grants and products decide who holds it. The gate enforces each line through the same Admit, Capture and Release path. An event type a meter reads and no metered price prices costs nothing: the gate admits it past the balance, and it bills nothing; one no meter reads is refused `usage_not_priced`. Use the built-in `rated-spend` meter with a currency to cap rated usage. A USD allowance counts USD and converts other billing currencies into USD before counting them in that same window. Grant changes carry prior usage in the same meter window. A reset starts a new calendar boundary and keeps active usage holds.

Credit and collection terms and abuse limits are merchant settings, with each customer's own set from outside ([merchant configuration](merchant-configuration.md#usage-terms-and-limits)).

## Usage and running charges

Usage needs the deployment's event store (ClickHouse). Without one `GET /v1/config` reports `usage: false`, and usage events, usage syncs (and so the gate), `GET /v1/me/usage`, usage metrics and metered prices answer `409 event_store_required` (`billing.ErrEventStoreRequired`); meters, limits, grants, strict admissions, customer limits and their resets, running charges and usage invoices still work.

Usage arrives as events (`billing.UsageEvent`): sent in batches with `Usage().Create` (`POST /v1/usage/events`), or by a gate, which sends one per captured request on its usage sync. [Sending usage events](usage-events.md) is the field-by-field guide, with what changes coming from Stripe meters or OpenMeter. An event is its `source` and `id`, one event of one customer: sent again, by either path, it counts once per customer while the deployment keeps raw events (7 days by default) and is answered as its first copy was, refused with that copy's code or not; the same id sent for two customers is a sender error and may count for both. An event that does not decode is refused alone. An event with no `id` is given one, so its retry counts again. It names its customer by `customer_id` or by `customer_key`, its [key](#customers), exactly one (`400 invalid_param` otherwise); a key none of your customers holds refuses it alone (`404 resource_not_found`). On this route it may be dated up to the raw event retention less a day back (6 days by default), older being refused `422 usage_expired` (a gate's first send up to 35 days back; `timestamp`, receipt when absent). An event retried after raw retention with no `timestamp` is dated at its new receipt and counts again: give every event you may retry a `timestamp` as well as an `id`. Its `properties` are what its meters read, at most 4 KiB as compact JSON (`billing.MaxUsagePropertiesBytes`; strings, numbers, booleans and objects of them). Its `currency` is, when it names none, the one currency your metered prices price its event type in; when none does, several do or a price takes any currency, it is required. A batch is 1 to 10,000 events (`billing.MaxUsageEvents`) in at most 4 MiB, all taken or none: the answer lists the refused events by index, each kept with its code. Usage counts toward every limit that applies to it, in the windows current when its request was admitted (`admitted_at`, else its `timestamp`). Each meter prices it at the metered price of the plan its customer held when it occurred (the highest-ranked of two), else at the meter's default, the price on a product outside any tier group; with neither, a meter only plans price refuses the event (`422 usage_not_priced`), as an event type no meter reads is refused. Each price is in the version in force when the event arrives. The plans pricing one meter share one tier group at distinct ranks, beside at most one default: a catalog that would let a customer hold two prices on one meter is refused (`409 metered_price_overlap`). `GET /v1/meters/{key}` names the meter's default (`price_id`) and its plans' prices (`plan_price_ids`).

Each event is written to the event store before its call answers: once it answers, every view and allowance reads it, and the balance holds its price as pending. While the store is out of reach a call answers `503 service_unavailable` and stores nothing; send it again.

**Meters.** A meter (`meters` in a document, `PUT /v1/meters/{key}`) reads the events of its `event_type` in OpenMeter's terms: a `sum` adds the integer at its `value_property`, `value` when it names none (Stripe's default key), and refuses an event that holds none (`422 usage_value_missing`); a `count` counts events whatever they carry; only these two bill. Its `dimensions` name the property each dimension reads, which a metered price's `filter` and per-unit `matrix` compare as text. A property is a key of the event's `properties` or a JSONPath into their nested objects (`$.usage.tokens`). A sum bills the same whether a sender reports each action or one event holding a window's total; a count needs an event per action.

Until it posts, usage is pending: a balance's `PendingAmount` (`Customers.Get`) at the prices it was taken at, already off `AvailableAmount`, so gates refuse as if it had posted. Usage is billed on one usage invoice per customer, currency and pricing period (`origin: usage`), `draft` while the period runs. It posts at the period's end, and earlier into the draft before a wallet grant's expiry, revocation or refund and before an invoice is paid from the balance; a top-up or grant posts nothing. A posting adds, per pricing period, meter cell and price version, the price of the period's whole usage less what earlier invoices billed, and what running charges accrued since they last posted, to the invoice's lines (a line's `usage`), and moves the balance with every movement naming the invoice (`invoice_id`): the grants first, then owed for the rest. At the period's end the invoice is issued: paid when the balance paid it all, else open with what is owed due, collected as its `collection_method` says. A tiered price is the price of the period's total however its usage arrived; a new price version or plan mid-period bills its own line from then on: a new version counts on from the old one's quantity, a new plan from zero, with its own tiers. A line bills the usage past what `charge` allowances include. Late usage of an issued period is billed on the next period's invoice, its line naming its period, negative where a volume price fell. Read what was used with `GET /v1/me/usage` (staff: `GET /v1/customers/{customer_id}/usage`), the period's invoice on `GET /v1/invoices?origin=usage`, or the metrics.

**Usage over time.** `GET /v1/me/usage` totals a window by event type, invoker or meter (`group_by`), on the days of `timezone` (any IANA zone; the merchant's `accounting.timezone` when absent). `GET /v1/me/usage/series` answers the same groups per bucket: `interval` is `hour`, `day`, `week` (from Monday) or `month`, and the window widens to whole buckets of the zone, each named by its local start as a UTC instant (`starts_at`), empty ones included. Buckets start at each day's first instant, so a day the clocks change has 23 or 25 hours. A series of more than 1,000 buckets (`billing.MaxUsageBuckets`; a month by hour fits) is `400 too_many_buckets`. Staff read both under `/v1/customers/{customer_id}/usage`, whose path names the customer by its id or its key: a UUID is an id, anything else a key, and a key none of your customers holds is `404 resource_not_found`. Each event counts at the price it was taken at; where a volume tier's price falls as the period grows, the fall is the `discount` of the report and of its bucket, so amounts less discounts are what posts. History is kept by event type and meter for as long as the deployment runs; it does not keep the invoker, so `group_by=invoker` reads the raw events, kept as long as the deployment keeps them (7 days by default), and a window that starts before them is `400 usage_events_expired`.

**Usage billing** follows the merchant's `usage_billing` terms: a merchant with them turns owed usage and running charges into a usage invoice on the customer's monthly date, or when debt reaches the credit limit, and charges the default card; one without has none. No host setting turns it on or off, and it needs only PostgreSQL: metered prices need the event store, running charges do not. A customer spends on credit only with a valid default card and its agreement. Declined collection follows the renewal retry schedule; `send_invoice` invoices are never charged. An open usage invoice is collected the way the customer's invoice profile now says, from its next step.

A **running charge** bills a rate per hour from start to stop: a rented machine, a reserved seat. It is in one of the merchant's units, drawn from the customer's wallet, or in a registry currency, owed. The `reference` owns replay. Nothing is written while it runs, and a stop only records its instant: the accrued amount is computed on read (a wallet's `AccruedAmount`, the charge's `charged_amount`) and posts with the day's usage, after the day ends in the merchant's `accounting.timezone`, or with an earlier posting; `posted_amount` is what posted. A wallet answers `AvailableAmount`, the accrual rate and `DepletesAt`, so a page can count down without reading again. `balance.low` is sent once what the customer may spend is at or under its line: its own amount (`low_balance_lines`, or `PUT /v1/me/low-balance-lines/{currency}`), else the merchant's `balance_notices.low_amounts` for the currency, else none. `balance.depleted` is always sent at zero capacity, exactly when a running charge brings it there. `receivable.high` is sent once what the customer owes in a currency is at or over its amount-due line: its own (`amount_due_lines`), else the merchant's `balance_notices.due_amounts`, else none.

### UsageSessions

| Method | Use it to |
|---|---|
| `Start` | start billing by the hour; on an `embedded.WithTx` handle, in your transaction |
| `Stop` | record its stop instant; the accrual posts with the day's usage; on an `embedded.WithTx` handle, in your transaction |
| `Get` | what one has charged so far |
| `List` | usage sessions, newest first; `Depleted` finds those to stop |

### Usage

| Method | Use it to |
|---|---|
| `Create` | send a batch of usage events no gate admits; a retry of the batch counts each event once |
| `IngestRaw` | ingest pure decoupled raw usage telemetry (`POST /v1/usage/raw`) directly to ClickHouse with zero PostgreSQL locks at intake; requires no active price or currency and is immediately queryable via `QueryMeter` |
| `ListRatingFailures` | list dead-letter raw usage rating failures (`GET /v1/usage/rating-failures`), newest-failed first |
| `AmendEvent` | replace mutable fields of an active usage event in an open billing period (`PUT /v1/usage/events/{id}`); accepts `openrails.WithIdempotencyKey` (required) |
| `VoidEvent` | cancel an active usage event in an open billing period (`POST /v1/usage/events/{id}/void`); accepts `openrails.WithIdempotencyKey` (required) |
| `CreateBackfill` | submit historical usage events or a closed-period re-rating window (`POST /v1/usage/backfills`); accepts `openrails.WithIdempotencyKey` and `ClosedPeriodMode` (`refuse` or `preview`). Preview reports the open events staged for automatic re-rating and the closed-period diffs without writing usage, queueing posting, or changing invoices |
| `GetBackfill` | read the status, per-event refusal details, and closed-period diffs of a usage backfill job (`GET /v1/usage/backfills/{id}`) |
| `ApplyBackfill` | confirm a `pending_confirmation` preview after verifying `ExpectedDiffDigest` to store and queue open events and apply eligible closed-period diffs (`POST /v1/usage/backfills/{id}/apply`); accepts `openrails.WithIdempotencyKey` (required) |
| `DiscardBackfill` | discard a `pending_confirmation` preview without storing usage, queueing posting, or changing invoices (`POST /v1/usage/backfills/{id}/discard`) |
| `QueryMeter` | aggregate a meter's deduplicated raw usage events (`POST /v1/meters/{key}/query`) over `[From, To)` by declared dimensions (plus optional `customer_id`), filters, and calendar time buckets (`hour`, `day`, `week`, `month`) with keyset pagination |

OpenRails rates a raw event sent with only `customer_key` to whichever customer holds the key when the event is rated. If you reuse or reassign keys, send `customer_id` with each event.

```go guide:usage-events
events := make([]billing.UsageEvent, 0, len(calls))
for _, c := range calls {
	events = append(events, billing.UsageEvent{
		ID:          c.ID,          // with Source, the identity: sent again, it counts once
		Source:      "api-gateway", // optional
		CustomerKey: customerKey,   // your own key for the customer, or CustomerID
		EventType:   "chat",        // the meters' event_type
		Timestamp:   c.At,          // optional: receipt when zero
		Properties:  billing.UsageProperties{"tokens": c.Tokens, "model": c.Model},
	})
}
res, err := shop.Usage().Create(ctx, billing.CreateUsageEventsParams{Events: events})
if err != nil {
	return err // nothing was stored: send the same batch again
}
for _, r := range res.Refused { // kept with their codes: sent again, they answer the same
	refused(r)
}
```

```go guide:running-charge
_, err := shop.UsageSessions().Start(ctx, billing.StartUsageSessionParams{
	Reference:     "machine-" + machine, // the identity: a retry with the same terms answers the same charge
	CustomerID:    customer,
	Currency:      "USD",
	RatePerHour:   "1.2", // $1.20 an hour, accrued per second
	MinimumAmount: "1.2", // refused (402) unless an hour is covered
})
if err != nil {
	return nil, err
}
stop := func(ctx context.Context) error {
	_, err := shop.UsageSessions().Stop(ctx, "machine-"+machine, billing.StopUsageSessionParams{})
	return err
}
```

## Events

OpenRails records billing facts in a retained, ordered log. It tells customers the facts the merchant turns on, through the merchant's notice destination ([customer messages](#customer-messages)); your app reads the log for everything else. `Events()` (or `GET /v1/events` with `merchant:events:read`) pages it by cursor; OpenRails keeps no readers or acknowledgments.

```go guide:events
for {
	cursor, err := loadCursor(ctx, db) // "" starts at the oldest retained event
	if err != nil {
		return err
	}
	page, err := shop.Events().ListEvents(ctx, eventlog.Query{After: cursor, Limit: 100,
		Types: []string{string(billing.HostEventInvoicePaid)}})
	if errors.Is(err, eventlog.ErrExpiredCursor) {
		return rebuild(ctx, db) // 410: re-derive your state, then start a new cursor
	}
	if err != nil {
		return err
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	for _, event := range page.Events {
		if err := fulfil(ctx, tx, event); err != nil { // idempotent by event.ID
			_ = tx.Rollback(ctx)
			return err
		}
	}
	if err := saveCursor(ctx, tx, page.NextCursor); err != nil { // with the effects, empty pages too
		_ = tx.Rollback(ctx)
		return err
	}
	if err := tx.Commit(ctx); err != nil || !page.HasMore {
		return err
	}
}
```

Process each page idempotently by event id and save the cursor in the same transaction as your effects, empty pages included; a reader never skips an earlier uncommitted fact. The event log keeps 90 days; reading does not extend it. `410 event_cursor_expired` means the cursor predates retention: rebuild your state, then start a new cursor. `400 invalid_cursor` is malformed or another merchant's or filter's cursor; filters are fixed for a cursor. Cursors are not signed: one edited by hand may answer `410` rather than `400`. An event id is unique within retention: a transition recorded again after its first fact was pruned returns under the same id, so keep the ids you dedupe by for as long as their effects last, not only 90 days. `Events()` is the helpers module's `eventlog.Reader`, in process and remote alike, so `eventlog.Consumer` runs on it. The Go client and its reader are bound to one merchant and that merchant's environment (book). Keep a separate cursor per book and filter.

**Event notices.** Instead of polling on a timer, a merchant's document may name where OpenRails tells your app that its log moved (`event_notices`, [merchant configuration](#merchant-configuration-and-psps)). Each notice is a `POST` signed per [Standard Webhooks](https://www.standardwebhooks.com), whose body names the merchant, environment and latest host position (`{"type": "event_log.updated", "data": {"merchant_id": "…", "environment": "live", "position": 42}}`). The destination is https (http on loopback) at a public or loopback address: a private, link-local or metadata address is refused, each connection's resolved address is checked, and no redirect is followed. Verify it with `openrails.VerifyEventNotice(r.Header, body, secret)`, answer `2xx`, then run the loop above from your cursor. A notice covers the latest committed host position. Host facts committed during the POST schedule one follow-up a second later. Failed deliveries retry for about a day with backoff capped at an hour. The `webhook-id` is `msg_<merchant>_<epoch>_<position>`, with hyphens removed from both UUIDs. Retries for the same position in the same epoch keep their ID. A restore starts a new epoch and positions begin again. Notices may repeat or arrive out of order. If retries run out or the destination is invalid, OpenRails logs `event notice delivery failed` with the merchant ID, job ID and cause. A later host fact queues a fresh wake. Catch up without waiting for a wake by paging from the last saved cursor until the reader reaches the head. Read on startup and periodically so a missed wake cannot stall processing. A merchant whose writes are readonly (a copied or restored book not yet armed) sends none: its notice waits and, once writes return, tells the latest position.

### Discounts

Manage reusable percentage or fixed-amount discounts and customer-facing promo codes (`Client.Discounts()`, `/v1/discounts` and `/v1/discount-codes`). Discount financial terms are immutable once created; operational fields (`Name`, redemption caps, `RedeemBy`, and archiving via `Status`) may be updated. Promo codes are unique case-insensitively per merchant and redeemed atomically at checkout with subtotal, discount, and net total breakdowns preserved on checkout sessions, invoices, and recurring engine-owned subscription renewals.

| Method | Use it to |
|---|---|
| `Create` | create a reusable discount (`POST /v1/discounts`) |
| `List` | list discounts, newest first, with optional `Status` filter (`GET /v1/discounts`) |
| `Get` | read one discount (`GET /v1/discounts/{id}`) |
| `Update` | update a discount's mutable operational fields or archive it (`PATCH /v1/discounts/{id}`) |
| `CreateCode` | create a customer-facing promo code for an active discount (`POST /v1/discount-codes`) |
| `ListCodes` | list promo codes, newest first, with optional `DiscountID`, `Status` or `Code` filters (`GET /v1/discount-codes`) |
| `GetCode` | read one promo code (`GET /v1/discount-codes/{id}`) |
| `UpdateCode` | update a promo code's status, caps or expiration (`PATCH /v1/discount-codes/{id}`) |

### TaxProviders

Manage per-merchant external tax provider configurations backed by Vault KV v2 for merchants configured with `tax.mode: "external"` (`Client.TaxProviders()`, `/v1/tax-providers`). OpenRails is a plug-in host for external tax-remittance providers (such as Anrok, Sphere, Numeral, or Avalara AvaTax) rather than a manual tax-rate engine; merchants using `tax.mode: "none"` (the default) incur zero tax overhead, while `tax.mode: "external"` routes calculation, durable commit, and durable reversal to the merchant's active Vault-backed provider (or the host's `embedded.Deps.TaxCalculator` fallback). Write-only secrets (`APIKey`) are never echoed back on reads, updates support compare-and-swap via `ExpectedRevision`, and archiving a provider (`Active: false`) preserves its credentials so historical `Commit` and `Reverse` jobs continue to resolve by `tax_provider_key`.

| Method | Use it to |
|---|---|
| `List` | list configured external tax providers for the merchant (`GET /v1/tax-providers`) |
| `Set` | create, update, or archive a per-merchant external tax provider configuration (`PUT /v1/tax-providers/{key}`) |

### ShippingProviders

Manage per-merchant external shipping provider configurations backed by Vault KV v2 for merchants configured with `shipping.mode: "external"` (`Client.ShippingProviders()`, `/v1/shipping-providers`). When `shipping.mode` is `"external"`, OpenRails routes quotes first to the merchant's active Vault-backed `shipping_providers/<key>` provider, falling back cleanly to `embedded.Deps.ShippingCalculator` when supplied or `ShippingSettings.Webhook` otherwise. Write-only credentials are never echoed back on reads, updates support compare-and-swap via `ExpectedRevision`, and at most one non-archived provider may be active per merchant.

| Method | Use it to |
|---|---|
| `List` | list configured external shipping providers for the merchant (`GET /v1/shipping-providers`) |
| `Set` | create, update, or archive a per-merchant external shipping provider configuration (`PUT /v1/shipping-providers/{key}`) |

### ShippingRates

Manage built-in manual shipping zone rates for merchants configured with `shipping.mode: "manual"` or `shipping.fallback_on_error: "manual"` (`Client.ShippingRates()`, `/v1/shipping-rates`). `Code` (stable speed tier key such as `"standard"` or `"express"`), `ShippingProfile`, `Currency`, destination scope (`Country`, `State`, `PostalCodePrefix`), pricing (`BaseAmount`, `PerExtraUnitAmount`, `FreeThresholdAmount`), and delivery-day bounds (`HandlingDaysMin`, `HandlingDaysMax`, `TransitDaysMin`, `TransitDaysMax`) are immutable once created; `DisplayName`, `Description`, and `Active` may be updated. Merchants using `shipping.mode: "none"` (the default) with digital products (`ShippingProfile == nil`) incur zero shipping queries or overhead, while merchants using `shipping.mode: "external"` delegate shipping quotes and delivery estimates to the merchant's active Vault-backed `shipping_providers/<key>` driver, falling back to the host's `embedded.Deps.ShippingCalculator` implementation or a standalone Standard-Webhooks-signed HTTP endpoint (`ShippingSettings.Webhook`).

| Method | Use it to |
|---|---|
| `Create` | create an immutable manual shipping zone rate (`POST /v1/shipping-rates`) |
| `List` | list manual shipping rates, newest first, with optional `Country`, `Currency`, `Code`, `ShippingProfile`, and `Active` filters (`GET /v1/shipping-rates`) |
| `Get` | read one manual shipping rate (`GET /v1/shipping-rates/{id}`) |
| `Update` | update a shipping rate's mutable `DisplayName`, `Description`, or `Active` status (`PATCH /v1/shipping-rates/{id}`) |

The envelope: `id` (`evt_` for new host events; retained `hev_` ids may appear during retention), `merchant_id`, `source` (`host`), `type`, `version`, `occurred_at`, `recorded_at`, `subject` and `data`, money as decimal strings. External `GET /v1/events` reads and `event_log.updated` notices emit host events only; internal customer notices (`ntf_`) are delivered through the customer-notice publisher and do not appear in `/v1/events`. A `type` filter names host event types; any other (a customer notice's type such as `balance_low`, now `balance.low`) is `400 invalid_query`. Host events are the `billing.HostEventType` constants: `payment.{settled,refunded,failed}`, `subscription.{created,updated,renewed,canceled,past_due,resumed,ended}`, `dispute.{created,updated,closed}`, `invoice.{created,finalized,paid,requires_action,payment_failed,voided,marked_uncollectible}`, `customer.{created,updated,erased}`, `payment_method.{attached,detached,updated}`, `credit_grant.{created,revoked,expired}`, `checkout.session.{completed,expired}`, `mandate.revoked`, `delinquency.*`, `balance.{low,depleted}`, `receivable.high`, `product.entitlements_changed`, `psp.{stale,recovered}`, and `incident.{opened,updated,resolved}`. In `data`, `customer_id` is a bare UUID (paired with `account_issuer`) while object ids carry their prefix (`in_`, `cs_`, `pay_`, `att_`, `pm_`, `sub_`, `dsp_`, `wgr_`, `prod_`, `mdt_`); an invoice event names the invoice's number `number`.

- `subscription_canceled` is renewal stopped with access remaining; `subscription_ended` with `data.access_ended: true` is access closed.
- `payment_method_failed`, `payment_method_update_required`, `payment_authentication_required` and `invoice_collection_stopped` carry the retry decision and a `recovery_action` you map to a page. Re-read before acting.
- `MerchantProfile.NotificationURL(type)` picks the profile URL for a notice.
- `notice_updated` and `notice_resolved` change a customer's ongoing notice: its new content (a declined retry's `retries_left`) and its resolution, naming it by `notice_kind` and its `subscription_id`, `invoice_id`, or `product_id` and `notice_id`. A publishing destination receives the update or withdrawal.
- Each notice goes to the merchant's publisher, which takes it where the customer's issuer says: the endpoint its document's `notifications` names for that issuer, else its default; else the embedded host's `Deps.Notifications` when it addresses the customer ([embedded.md](embedded.md#customer-notices)).

## HTTP-only operations

These routes have no Go operation: they are support, operator and reporting work the console and the `openrails` CLI do, and any stack reaches them over HTTP ([routes.md](api/routes.md)). Each needs its route's permission.

- **Catalog edits:** `/v1/meters`, `/v1/allowances`, `/v1/provider-prices`, and price history and verification.
- **Plan changes:** change, resume, preview, change options, a subscription's own card, its history and the dunning plan, under `/v1/subscriptions`; customers change plans in billing-ui (`/v1/me`).
- **Support:** payment methods, shared cards, usage, allowance refills, invoice waivers and write-offs, renewals, payment attempts and disputes.
- **Merchant operations:** PSPs (`/v1/psps`), custodians, connections, provider reads, the configuration history (`GET /v1/changes`), PSP imports, message previews and tests, the billing archive.
- **Incidents and actions:** incidents with their actions, pending actions (`GET /v1/pending-actions`), provider intents and holds.
- **Reporting:** metrics (`/v1/metrics/*`), the revenue report (`/v1/revenue-report`), dispute programs (`/v1/dispute-programs`), the dashboard (`/v1/dashboard`) and pending actions (`/v1/pending-actions`).
- **Meta:** `GET /v1/config` (embedded: `Engine.PublicConfig`) and `GET /v1/access`.

### Customer messages

OpenRails tells customers about their receipts, payment problems, cancellation confirmations and price-change notices through the merchant's publisher: the endpoint its document's `notifications` names for the customer's issuer, or the embedded host's `Deps.Notifications` publisher (such as User Intelligence's full inbox or `inbox.NewDirectEmail`); the merchant's `messages` document turns each event type on or off ([guide](guide.md#customer-messages)). No route reads what was told: OpenRails keeps no record of it, and the destination is where to look.

### Imports and archives

A **PSP import** (`/v1/psp-imports`) needs only the PSP's credentials: the provider is the source of truth, what it states is adopted and what needs a person is an incident, ended subscriptions land canceled at the provider's own dates, and nothing is canceled at the provider. It reads at most ten years of history: an older `history_since` is refused, and without one it starts at the provider's earliest record or ten years back, whichever is later. A **billing import** (`Merchant.Import`) is for a book only your legacy system has: hand over facts (who, which price, the provider's subscription id, paid-through evidence, ends, vault references), never classifications; OpenRails derives status and access, an evidence-starved subscription lands `unverified` with access kept, and missed periods are never back-billed. Over HTTP, `Merchant.Import` automatically pages books that exceed a single request's body cap into idempotent batches and merges their results; in-process calls land directly with no HTTP body limit. `POST /v1/billing-import/preview` reports what an import would do, writing nothing.

An **archive** is one merchant's portable copy, ledger and access included and the event log excluded: `openrails billing export` and `openrails billing import`. Every writer must be stopped first; the source stays readonly afterwards and the import lands readonly until an operator turns writes on ([standalone.md](standalone.md#backup-and-restore)).

### Incidents and actions

An incident is a problem OpenRails sees, one per type and subject, with the items it is about; `incidents.Types()` lists the types, who fixes each and the actions it offers. A person approves an action with `POST /v1/incidents/{id}/actions/{action}` (refund a charge, stop a provider's schedule, cancel a duplicate and refund it, release or discard what a hold holds): it re-reads the provider first and answers `incident_facts_moved`, sending nothing, when the facts moved. A refund, cancel or access change also needs `merchant:customer:manage`, a release or discard `merchant:pending-actions:manage`. Incidents are `/v1/incidents` (acknowledge, snooze, dismiss with a reason, resolve, act); a refund or cancel waits for the merchant's destructive actions to be armed ([standalone.md](standalone.md#merchant-controls)). The merchant event stream carries `incident.opened`, `incident.updated` and `incident.resolved` ([incidents](architecture/incidents.md)).

### Metrics

`POST /v1/metrics/query` answers cash, payment, recurring revenue, retention, renewal, usage and ops measures, grouped and bucketed (`GET /v1/metrics/schema` lists them); every result carries each PSP's known-through, and a figure past it reads null, never zero. `GET /v1/revenue-report` is an accounting month's revenue per currency and product. An unknown measure or a bad combination is a `400` naming what is allowed.

### Notices

An incident that needs a person is told to the merchant's operators as a notice through the notice inbox (`NotificationChannel.Publisher`, to the users returned by `NotificationChannel.Operators` or listed in the merchant document's `notifications.operators`), and withdrawn when it closes. Each notice links to the incident and names the actions available. The deployment's own incidents, and merchants' incidents only the deployment can fix, go to `Deps.DeploymentNotifications`.

### Destructive holds

Every destructive action, whoever asks, spends one unit per item against one breaker: refunds, cancellations, card removals, access and credit revocations, write-offs, substantive catalog or configuration changes and irreversible provider writes, the in-process host's own calls included ([quotas](standalone.md#destructive-action-breaker)). Past a quota the action is denied `429` and the scope trips: a `hold.breaker` incident, the merchant's or the deployment's, refuses new destructive actions in it and holds queued provider writes until its `expires_at`, 24 hours on, or until a person other than the one held resolves it (`POST /v1/incidents/{id}/resolve` with a reason). `Retry-After` and `retry_after_seconds` report the seconds remaining until the trip expires, rounded up. Contact erasures keep their own budget and hold (`hold.erasures`), with a one-hour retry interval because the hold has no scheduled end. Hosts receive the incidents' `incident.*` events.

## Errors

An unsuccessful call is a `*billing.StatusError` in both paths: the HTTP `Status`, `RetryAfter` and the envelope's `ErrorDetails` (`Type`, `Code`, `Message`, `Param`, `Metadata`, `RequestID`, and on a decline the `Invoice` left open). In process an operation refuses exactly as its route answers over HTTP, by the same mapping; a failure that is not a refusal is `500 internal_error`, logged with its request id. Every code is registered once with its status and type (`billing.ErrorCodes()`, [error-codes.md](api/error-codes.md)). Classify by `errors.Is` and the code, never the message: `openrails.IsNotFound`, `openrails.IsInsufficientCredits`, `openrails.ErrorCode`, and `openrails.IsCode` are top-level shortcuts over `billing`.

```go guide:errors
var status *billing.StatusError
switch {
case err == nil:
	return "done"
case errors.Is(err, billing.ErrPaymentRefused): // 402: nothing charged; another card may pay the same invoice
	return "declined"
case errors.Is(err, billing.ErrIdempotencyKeyReused): // the key was sent with other terms: a bug
	return "bug"
case errors.As(err, &status) && status.Status < 500: // a refusal: act on its code, never Message
	return string(status.Code) // a billing.ErrorCode, e.g. billing.CodeCardDeclined
default: // no answer, or a 5xx: it may have committed; retry with the same key and terms
	return "retry"
}
```

- A transport failure is not proof the request was rejected: it may have committed. Retry a financial operation with the same idempotency key and terms; the client never retries one for you. `errors.Is(err, billing.ErrUnreachable)` matches a lost response and any 5xx; `errors.As` tells them apart. An answer longer than the client reads (1 MiB; a gate's sync `billing.MaxSyncResponseBytes`) is `billing.ErrResponseTooLarge`: the server acted, so retry the same way, asking for less.
- A provider's refusal is `402` with `billing.ErrPaymentRefused`: `card_declined` with `metadata.decline_reason` (`billing.DeclineReasonFrom`) and the buyer-facing failure (`billing.PaymentFailureFrom`), or `payment_method_stale`. `payment_provider_rejected` (502) is a gateway or configuration problem another card will not fix. `409 payment_duplicate_refused` asks you to wait a few minutes.
- `insufficient_credits` (402) is the balance denial; other 402s are not. `idempotency_key_reused` (422) is a key resent with other terms.
- `403 merchant_unresolved` is a valid credential bound to no live merchant: fix the credential. `401 credential_expired`: get a new token, retry once. `403 captcha_required`: solve and send `X-Captcha-Token`.
- `409 idempotency_key_in_use`, `payment_in_progress`: the original is still running. `provider_outcome_unknown`: read before retrying.
- `409 event_store_required` (`billing.ErrEventStoreRequired`): the deployment has no event store, so usage reporting, the gate and metered prices are off ([usage](#usage-and-running-charges)); `param` and `metadata.paths` name what a refused document or setting declared. Retrying does not help.
- `429` with `Retry-After`: by default the customer routes allow 10 purchases, 20 subscription writes and 40 payment-method writes a minute; never retry purchases in a loop. `429 card_attempts_blocked`: too many recent declines.

## Idempotency

An operation that can move money, apply a catalog, or grant something accepts `openrails.WithIdempotencyKey(key)`: `Catalog.Apply`, `Entitlements.CreateGrant`, `Entitlements.Grant`, `Checkouts.Create`, `Invoices.Create`, and `Payments.Refund`; a strict admission's key is its `RequestID`. A key is 1 to 255 bytes and never card data. The same key and terms recover the operation in either path, a key used in process replaying over HTTP; other terms are `422 idempotency_key_reused`. Make the key when the person decides, store it with what it is for, and reuse it until the operation resolves. Other operations own their replay by a durable id instead: usage sessions by `Reference`, credit grants by customer and `SourceID`, usage events by source and id.

## Caching

A handle serves catalog and configuration reads from memory and refreshes them in the background, serving the last good answer while refreshes fail; customer and money reads always go to OpenRails. An in-process answer is kept encoded, so callers never share one.

| Read | Embedded | Remote |
|---|---|---|
| `ReadCatalog` (`Catalog.ListProducts`, `Catalog.ListPrices`) | 1 m, stale ≤ 10 m | 10 m, stale ≤ 1 h |
| `ReadMerchantConfiguration` (`Merchant.Get`) | live | 30 s, stale ≤ 10 m |

A handle's own write, and any change the embedded engine commits, drops the cache at once; another replica's shows within its refresh interval. Override with `Config.ReadCache` or `RemoteOptions.ReadCache` (a zero `ReadPolicy` reads live), or read through `Uncached()`.

**Entitlement checks.** A remote handle with an API key caches `Entitlements.Check` answers for allowed keys only, never a denial: a check is answered from the cache only when every key is allowed there, so a newly bought key shows at once. A revocation or seat change can take up to `MaxAge` (2 minutes, `DefaultEntitlementCheckMaxAge`), and an allowed answer also expires at its next scheduled change, such as a rental's end. An `Uncached()` check always asks and drops the keys it finds denied. `EntitlementCheckCacheOptions.Store` (`openrails.EntitlementCheckStore`, or `embedded.RedisEntitlementStore` for `go-redis`) shares entries between replicas with the same endpoint, merchant, credential and `MaxAge`; `Disabled` turns the cache off. Prefix, tenure and historical checks always ask.

## Without the Go client

Any stack calls the same HTTP API. Every route, with its permission, request and response, is in [routes.md](api/routes.md); every error code in [error-codes.md](api/error-codes.md); the schemas in [`api/openapi.json`](../api/openapi.json).

| Path | Base URL | Backend credential |
|---|---|---|
| Embedded | your mount plus `/v1`, e.g. `https://shop.example/billing/v1` | whatever your `Routes.Auth` admits |
| Standalone | the server's origin plus `/v1` | `Authorization: Bearer` with your issuer's token or a merchant API key |
| SaaS | the console's **API URL** plus `/v1` | `Authorization: Bearer <API key>` |

```sh
curl --fail-with-body -X POST "$OPENRAILS_API_URL/v1/invoices" \
  -H "Authorization: Bearer $OPENRAILS_API_KEY" -H "Idempotency-Key: $CART_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"customer_id":"4d1c5f2e-…","lines":[{"price_id":"course-101:purchase:v1"}],
       "pay_url":{"success_url":"https://shop.example/thanks?invoice={INVOICE_ID}"}}'
curl --fail-with-body "$OPENRAILS_API_URL/v1/events?type=invoice.paid&cursor=$CURSOR" \
  -H "Authorization: Bearer $OPENRAILS_API_KEY"
curl --fail-with-body -X POST "$OPENRAILS_API_URL/v1/entitlements/check" \
  -H "Authorization: Bearer $OPENRAILS_API_KEY" -H 'Content-Type: application/json' \
  -d '{"customer_id":"4d1c5f2e-…","entitlements":["course:101"]}'
```

- **Merchant binding.** A request acts on the merchant its credential is bound to; nothing in the request selects one. Answers carry `OpenRails-Bound-Merchant`; send `OpenRails-Expected-Merchant: <uuid>` to refuse any other before the operation (`412 merchant_mismatch`).
- **Bodies.** JSON with only declared fields: an unknown field is `400 unknown_field`, a malformed query `400 invalid_query`, a body over 1 MiB `413 request_body_too_large`.
- **Lists** are `{"data": [...], "has_more": true, "next_cursor": "..."}`; pass the cursor back as `?cursor=`, `has_more` is `false` and `next_cursor` is `null` on the last page. `?limit=` 1–500.
- **Money and quantities** are exact major-unit base-10 decimal strings (`{"amount": "9.99", "currency": "USD"}`, `"0.25"` for a quarter meter unit); a JSON number, scientific notation, or non-zero digits past the currency's scale is refused. Format with no trailing zeros (`"10"`, `"9.99"`, `"0.0001"`, `"0"`). `GET /v1/config`'s `currencies` gives each currency's decimal precision; a merchant's own units are in `GET /v1/me/config`'s `currencies`, and meter quantities allow up to 6 decimal places. An incident's `evidence` and items and a change log entry's field values are diagnostic records served as stored: their amounts are native units of the currency beside them.
- **Ids** are prefixed text accepted only in their own spelling (`prod_`, `sub_`, `pay_`, `pm_`, `in_`, `psp_`, `pin_`, `ust_`, …); customers and merchants are UUIDs; a price id is URL-encoded as a path segment.
- **Times** are RFC 3339 UTC; absent values are `null`, empty lists `[]`. `DELETE` answers `200` with `{"id": "...", "deleted": true}`.
- **Idempotency.** Routes marked `Idempotency-Key` in routes.md read the header.
- **Customer routes** (`/v1/me`) take the customer's own credential: embedded, your app's sign-in; otherwise an `openrails:self` token. Browser routes answer any origin without credentials (`Access-Control-Allow-Origin: *`); staff routes send no CORS headers.
- **Errors** are `{"error": {"type", "code", "message", "param", "metadata", "request_id"}}` ([errors](#errors)).
