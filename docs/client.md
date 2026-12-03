# The Go client

`*openrails.Client` is one merchant's billing, the same type in every path:
in process from an embedded engine, over HTTP from a standalone server or the
hosted platform. Each staff and programmatic route has one method; this page
lists them by what you do, with the rules each flow depends on. Running the
engine is [embedded.md](embedded.md); running a server is
[standalone.md](standalone.md); the HTTP-only path is
[without the Go client](#without-the-go-client).

Import `github.com/open-rails/openrails` and its types from
`github.com/open-rails/openrails/billing` and `/catalog`. Every method takes
`ctx` first, then typed ids (`billing.CustomerID`, `billing.PriceID`, …) and a
params struct. Amounts are `int64` native units: micros for USD
(`4_990_000` is $4.99), each currency's scale in `catalog.Currencies()` (`Currency.Units()` for one). The
methods are generated from the route catalog, and each one's godoc is its
route's documentation; this page is about the tasks.

## Handles

| Handle | From | Is |
|---|---|---|
| `*Engine` | `openrails.New` | the embedded engine: workers, routes, every declared merchant ([embedded.md](embedded.md)) |
| `*Client` | `Engine.Merchant(id)`, `Remote.Merchant(id)` | one merchant's operations, in process or over HTTP |
| `*LocalClient` | `Engine.LocalMerchant(id)` | what only an engine in the same process can do: the `*Tx` methods that commit with your own rows |
| `*Remote` | `openrails.NewRemote(url, opts)` | the HTTP transport for one or more merchants, each with its credential |
| `*Gate`, `*Ticket` | `openrails.NewGate` | in-process admission against usage limits ([the Gate](#limits-and-the-gate)) |

- `Engine.Merchant(id)` reads the merchant directory on each call: a merchant
  provisioned while running is served at once, a deleted one is
  `403 merchant_unresolved`. `Engine.DeclaredMerchant(slug)` returns the id of
  a merchant `Config.Merchants` declares.
- `NewRemote(url, RemoteOptions{Credentials: …})` takes the service origin
  without `/v1` and one `RemoteCredential` per merchant id. `Remote.Merchant(id)`
  hands out that merchant's `*Client`; every request sends
  `OpenRails-Expected-Merchant`, so a credential bound to another merchant is
  refused (`412 merchant_mismatch`) before the operation, a first write
  included. `Remote.Ready(ctx)` checks reachability; any authenticated call,
  such as `GetMerchantConfiguration`, proves the credential. `Remote.Close`
  stops its background work.
- `Client.MerchantID()` is the merchant the handle acts on.
- `Client.ActingFor(invoker)` returns a handle whose calls act for a signed-in
  person: the destructive-action breaker names them exactly as on their own
  HTTP call. In process, a call that names no one is the host's own work.
  On a remote handle it is an error: there the credential names the caller.
- `Client.Uncached()` returns a handle that skips the read caches
  ([caching](#caching)).
- `RemoteOptions.Logger` is the handle's `*slog.Logger`, under the same rule as
  `Deps.Logger`: nil is `slog.Default()`, read once, never changed.
- A remote handle's `RemoteOptions.Timeout` bounds each request; `HTTPClient`
  replaces the transport. In-process calls run as long as their context allows.

```go guide:remote
remote, err := openrails.NewRemote(apiURL, openrails.RemoteOptions{ // the API URL, without /v1
	Credentials: map[billing.MerchantID]openrails.RemoteCredential{merchant: {APIKey: apiKey}},
	Timeout:     10 * time.Second,
	EntitlementCheckCache: openrails.EntitlementCheckCacheOptions{
		Redis: rdb, // optional: replicas share answers; nil keeps them in memory
	},
})
if err != nil {
	return nil, err
}
return remote.Merchant(merchant) // every call checks the server answered for this merchant
```

A customer is your user's UUID (`billing.CustomerID`). A customer who never touched billing holds nothing; that is never an error, but `GetCustomer` answers `404 customer_not_found`.

## Credentials

Who presents which credential in each mode, and why, is [authentication](authentication.md). Embedded, the handle is in process and needs none; over HTTP, each merchant's `RemoteCredential` carries one of the following.

**Standalone.** The server trusts your issuer for one merchant
(`remote_application` in its manifest, [standalone.md](standalone.md)).
Feed `golang.org/x/oauth2/clientcredentials` into `RemoteCredential.Token`; the
token source caches each token until it expires. The token's `aud` is the
server's resource, its `public_url`, and its permissions are what
your issuer grants the client, within the merchant's owner role:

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

A merchant API key (`RemoteCredential.APIKey`) works the same way and carries
its role's permissions. On a standalone server, a person signed in to the console with the server's own account mints it under **Team → API keys**, holding at most their own role there. Grant only what the backend needs:

| Purpose | Permissions |
|---|---|
| read or change the catalog | `merchant:catalog:read`, `merchant:catalog:manage` |
| read or change configuration, imports and archives | `merchant:config:read`, `merchant:config:manage` |
| admit and report usage, limits and running charges (a Gate needs both) | `merchant:usage:read`, `merchant:usage:manage` |
| check entitlements | `merchant:entitlements:read` |
| create invoices | `merchant:invoices:manage` |
| read the event log | `merchant:events:read` |
| read or act on customers | `merchant:customer:read`, `merchant:customer:manage` |
| read metrics | `merchant:metrics:read` |
| push the customer directory over SCIM, or mint its provisioning tokens | `merchant:provisioning:read`, `merchant:provisioning:manage` |

Each permission also has a `root:` name, held in your auth's root scope for
every merchant; `billing.Permissions()` lists them and roles should be built
from the `billing.Permission` constants, or taken from the presets
`billing.TeamRoles` (Admin, Billing manager, Support, Analyst, Developer). The
standalone server declares `owner` and those presets; a restricted API key's
custom role holds any `merchant:` permissions ([standalone.md](standalone.md)).

**SaaS.** On the hosted platform, create the merchant, its PSPs and an API key in the console; the console documents its own pages and routes. Copy **API URL** from **Integration** and the key from **API keys** (shown once). `GetAdminAccess` (`GET /v1/admin/access`) returns the key's `ScopeID`: the merchant UUID `NewRemote` files the key under. The PSP webhook URLs to give each provider are shown under **Integration**. Keep the key on your server.

**Customer tokens.** A backend whose signing key is registered as the merchant's application (standalone: the manifest's `remote_application` or the console's **Team → Signing keys**; SaaS: **Integration → Customer tokens**) sets `RemoteCredential.Assertion`. `CreateCustomerToken` redeems an RFC 7523 assertion for a short `openrails:self` token (about 15 minutes); `CreateCustomerAssertion` only signs one, for the browser to redeem with its own DPoP key. An API key alone cannot mint customer tokens.

The [hosted example](../examples/hosted) files its key as
`AssertionKey{Issuer, KeyID, Signer, TokenURL}` beside the API key and mints a
token for the signed-in user on request:

```go guide:hosted-token
r.POST("/api/billing/token", authkitgin.Required(ak), func(c *gin.Context) {
	claims, _ := verify.ClaimsFromContext(c.Request.Context())
	customer, err := billing.ParseCustomerID(claims.UserID) // each user is their own customer
	if err != nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	token, err := bill.CreateCustomerToken(c, billing.CustomerTokenParams{
		CustomerID: customer, Email: claims.Email, EmailVerified: claims.EmailVerified,
	})
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	c.JSON(http.StatusOK, gin.H{"access_token": token.AccessToken, "expires_in": int(time.Until(token.ExpiresAt).Seconds())})
})
```

In the browser, billing-ui's `tokenSource` keeps the token in memory, fetches the
next one shortly before expiry however many calls wait, and resends a call
answered `401 credential_expired` once.

An issuer of your own can mint RFC 9068 tokens (`typ: at+jwt`) for the billing resource with `openrails:self` and the buyer's UUID as `sub`; include verified contact claims to fill in the customer's contact. Clear tokens on sign-out.

## Customers

| Method | Use it to |
|---|---|
| `ListCustomers` | page or search customers (`search` matches email, username or name); `IDs` reads up to 100 |
| `GetCustomer` | read one: settings, balances, arrears, default card, contact |
| `UpdateCustomer` | set credit limits, trust levels, billing policy, invoice profile, low-balance lines, and usage-billing overrides. Currency settings merge by currency. |
| `EraseCustomer` | erase a deleted account's personal data while keeping its billing. An unknown customer is a no-op. |
| `GetBalance` | its balance in one currency (`GetBalanceParams.Currency`): available, accrued, rate and when it runs out |
| `ListBalanceTransactions` | its ledger lines, newest first, each usage posting with its per-meter detail |
| `GetUsage`, `GetUsageSeries` | its usage as the customer reads it: totals over a window, or over time by hour, day, week or month ([usage](#usage-and-running-charges)) |
| `ListPaymentMethods`, `DeletePaymentMethod` | its saved cards; remove one |
| `ListSharedCards` | cards two or more customers hold, each with a live subscription (by fingerprint, else brand, last four and expiry); `CustomerID` keeps one customer's; a view, never a finding |
| `GetAccessTenure` | how long it has held access (`GetAccessTenureParams`), for loyalty rules |
| `CreateProvisioningToken`, `ListProvisioningTokens`, `DeleteProvisioningToken` | SCIM tokens for a directory that cannot use your issuer |

`UpdateCustomer` creates a customer not billed yet; a credit limit of `"0"` allows no arrears and `Inherit: true` restores the merchant's default.

```go guide:customers
c, err := shop.GetCustomer(ctx, customer) // settings, balances, contact; 404 if it never billed
if err != nil {
	return err
}
_, err = shop.UpdateCustomer(ctx, c.ID, billing.UpdateCustomerParams{
	CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: 75_000_000}}, // $75 of arrears
})
return err
```

**Contacts.** OpenRails holds each customer's contact (email, username, name), from your directory, and emails its billing messages there. Embedded, `Deps.UserInfo` answers each read (AuthKit's `ak.UserInfo()`, or your own `Get` and `Search`); a customer it does not name is read from the contact your import declared. Without it, your directory pushes users over SCIM 2.0 to `{Prefix}/v1/app/scim/v2` with a provisioning token, or an application credential holding `merchant:provisioning:read` for reads and `merchant:provisioning:manage` for writes; `externalId` is the user's UUID at the host. OpenRails dates each SCIM write by its own clock and ignores `meta`. A deleted User can be provisioned again. A PATCH of an attribute not kept (`name.givenName`, `name.familyName`, `phoneNumbers` or another schema's attributes) is accepted and changes nothing. A declared `secrets.scim_token` is refused with `Deps.UserInfo`. A `DELETE` erases the contact within the merchant's own erasure budget (100 an hour and 1000 a day, floors that rise with the directory), which no refund or cancellation shares. The User leaves the directory and its contact's values go at once either way; the customer's message log, notifications (in the event log too) and checkouts' attribution, which cannot be restored, are erased within the budget. Past the budget the answer is still `204`, the rest waits, and the merchant's erasure [hold](#destructive-holds) opens until a person holding `merchant:provisioning:manage` clears it (`ClearErasureHold`), or a root operator holding `root:admin-rate-limits:unlock`. A Bulk or DELETE erasure that finds the drains busy answers `503`; retry later. Without `Deps.UserInfo`, a customer's own credential also fills its contact as it is used: the verified email and username your Authenticator reports for it are kept, undated, so they fill a contact your directory never pushed and never replace one it did, nor an erasure. On a standalone server or the hosted platform, your issuer pushes to the server's directory (`/directory/scim/v2`), and verified contact claims in customer tokens fill in as they are used, including the email your backend asserts in `CreateCustomerToken`. OpenRails emails a customer only at an address that was verified.

## Merchant configuration and PSPs

A merchant's configuration is its display name, settings, alert webhooks, PSPs
and custodians, credentials included. It lives in a file (`Config.Merchants`
embedded, the manifest standalone), read at startup and read-only, or in Vault
when the deployment names a KV mount, where staff and these methods edit it
live ([standalone.md](standalone.md#vault)). PostgreSQL never holds it.

| Method | Use it to |
|---|---|
| `GetMerchantConfiguration` | read name, settings and `revision`; never credentials |
| `UpdateMerchantConfiguration` | merge settings (Vault only); `ExpectedRevision` refuses a concurrent edit (`409 revision_mismatch`). While a newer revision is refused (`RefusedRevision`), only an update naming it is written, and it replaces it |
| `ListPSPs`, `GetPSP` | the merchant's PSPs, with each credential's state (set, required, last accepted), never its value, `Armed`: live with its full credential set resolving, so new payments can use it, `Status`: what its configuration lets it do (`active`, `not_configured` naming the required credential not set, `credentials_rejected` with what the provider's check found, `draining`, `archived`), and `Freshness`: how far OpenRails' record of it is complete, why not further, and the fix |
| `ListConnections` | each PSP still carrying work and its link to its provider: the PSP, its last accepted webhook and those refused or out of step since yesterday, and how many subscriptions wait for a read of it (the console's **Ops › Connections**) |
| `CreatePSP` | add a PSP (Vault only); credentials are checked with the provider before anything is stored; it takes no new payments until `UpdatePSP` turns them on |
| `UpdatePSP` | rotate credentials, change public keys, card storage (`Custodian`, one of the PSP's `CardStorageOptions`: its own vault, a custodian, or `platform`, the deployment's hosted vault; it moves no saved card) or `TakesNewPayments` (a PSP `CreatePSP` adds starts off), or archive (Vault only); the last active PSP of a rail archives only with `AllowLast` (else `409 psp_last_active`) |
| `PreviewPSPRouting` | which PSP a purchase would use, without charging |
| `ListCustodians`, `SetCustodian` | neutral card custodians (Basis Theory, HyperSwitch) a PSP charges through; `SetCustodian` (`SetCustodianParams`) needs Vault. An NMI or Stripe PSP's own vault is a custodian created with it and bound to it, listed with neither: only that PSP charges its cards |
| `GetMerchantControls`, `UpdateMerchantControls` | the operator controls: provider writes (`full`, `limited`, `readonly`), held rebills and destructive arming. A new merchant is `readonly`, rebills held and disarmed until they change; `UpdateMerchantControls` needs a `Reason`, a person or the in-process host (`403 person_required` for an API key) and records the change in `ListChanges` ([standalone.md](standalone.md#merchant-controls)) |
| `GetPublicConfig` | the deployment's public `GET /v1/config`: route groups, currencies, rails, captcha, and `usage`, whether the deployment serves usage |
| `GetAdminAccess` | what the credential may reach, and its merchant's `ScopeID` |
| `ListChanges` | the configuration history: each change to a product, price, meter, limit or configuration document, who made it and how (`LogListParams` filters by object and time) |

Every catalog and configuration change is kept in the configuration history, never pruned, and `ListChanges` reads it newest first: a `LogEntry` names the object, the action, the actor (`staff:<id>`, or `file` or `vault` for an edit made outside OpenRails, found when the configuration loads), how it arrived and the fields' values before and after. A credential reads `"changed"`, never its value. A product's entries carry its revision, so `ListChanges` with `ObjectType` `product` and its key answers which revision added a key, and when. A price change's payload adds `move: {price_id, archived}` when its key moves, saying which price it names from then, or none once archived. A move without another price change has its own `move` entry; `ListPriceHistory` reads both.

A merchant document, as `Config.Merchants` reads it and the server's manifest
nests under `merchants.<slug>`, with one PSP on each rail:

```yaml guide:psps
psps:
  nmi-main: # your name for the account; any key
    rail: nmi
    environment: sandbox # live (the default) | test | sandbox
    gateway_id: "1234567" # the NMI dashboard's Gateway ID
    tokenization_key: your-public-collect-js-key
    secrets:
      security_key: your-private-security-key
      webhook_signing_secret: your-webhook-signing-key
  stripe:
    rail: stripe
    environment: test # live | test; the keys' prefixes must agree
    account_id: acct_1Example0Account0
    publishable_key: pk_test_your-key # Elements, Apple Pay and Google Pay
    secrets:
      secret_key: sk_test_your-key # or a restricted rk_test_ key
      webhook_signing_secret: whsec_your-secret
  ccbill:
    rail: ccbill
    environment: sandbox # live | sandbox
    client_accnum: "900000" # quoted: YAML reads 0000 as 0
    client_subacc: "0000"
    secrets:
      salt: your-flexform-salt
      datalink_username: your-datalink-user # optional pair: cancels and reads
      datalink_password: your-datalink-password
  solana:
    rail: solana
    environment: devnet # mainnet | devnet | testnet
    treasury: 9hSR6S7WPtxmTojgo6GG3k4yDPecgJY292j7xrsUGWBu # where every payment lands
```

A document may also name where its customers' account-inbox notices go: a User Intelligence inbox's producer route, each delivery signed per [Standard Webhooks](https://www.standardwebhooks.com) with the secret both sides hold. Every customer is addressed by its customer ID; the inbox delivers to the users it knows.

```yaml guide:notifications
notifications:
  url: https://accounts.example/api/inbox # where the inbox handler is mounted; https, or http on loopback
  producer: billing # OpenRails' producer name there
  secrets:
    signing_secret: whsec_eW91ci0yNC10by02NC1yYW5kb20tYnl0ZXM= # whsec_ and the base64 of 24-64 random bytes
```

It may also name where your app is told that the merchant's event log has new facts ([event notices](#events)):

```yaml guide:event-notices
event_notices:
  url: https://shop.example/openrails/events # https, or http on loopback
  secrets:
    signing_secret: whsec_eW91ci0yNC10by02NC1yYW5kb20tYnl0ZXM= # whsec_ and the base64 of 24-64 random bytes
```

`openrails.ParseMerchantDocument` reads one, with its required `slug`, and returns the stale or retired fields it ignored for you to log. A field that nearly spells a key ("did you mean"), duplicate fields, several documents, anchors and tags are refused. Keep secrets out of the committed file: Vault, or a file mounted from a secret, supplies them ([standalone.md](standalone.md#configuration-reference)).

**Environments.** Each PSP declares whether it moves real money; omitted, it is the rail's real-money one, so production declares none. NMI: `live`, `test` (an account in test mode), `sandbox` (sandbox.nmi.com). Stripe: `live`, `test` (key prefixes must agree). CCBill: `live`, `sandbox`. Solana: `mainnet`, `devnet`, `testnet`. A merchant may mix them. OpenRails asks the provider when a PSP's credentials are given or change and when it is armed: NMI's `test_mode_status`, Solana's genesis hash on every RPC endpoint, and Stripe's `api.stripe.com/v1/account` against `account_id`, plus `api.stripe.com/v1/balance` for a test key. The answer stands until then, so an account switched to another environment afterwards keeps its old verdict: give test and live their own accounts. A PSP whose answer disagrees stays disarmed: reads work, writes fail before any byte is sent, and the `openrails_psp_posture` probe reports it. CCBill's sandbox has no signal, so its writes are always refused.

**Webhooks.** Each provider posts to `/v1/webhooks/{rail}/{account_id}` (beneath the mount when embedded). `{rail}` is `nmi`, `stripe`, `ccbill` or `basistheory`, never a PSP key, and `{account_id}` is the PSP's account fields joined with `-`. The account resolves the merchant, its own secret verifies the delivery, and the payload's account must agree. A CCBill PSP with a webhook token takes `/v1/webhooks/ccbill/{account_id}/{token}` ([CCBill](#ccbill)). Rotating a signing secret keeps the old one for 24 hours; `retire_webhook_overlap` on `UpdatePSP` refuses it at once.

A card PSP (NMI, Stripe, CCBill) may declare `dispute_ratio_limit`, its
acquirer's limit on a month's chargebacks over settled sales as a percentage
(`"0.9%"`): it is monitored like the card networks' programs.

### NMI

`gateway_id` is the dashboard's **Gateway ID**: the merchant account itself, not
the reseller, and not readable from the key, so declare it. `security_key` is
the private API key, `tokenization_key` the public Collect.js key (the browser
tokenizes; OpenRails sees only a token). `card_entry: server` takes card
numbers server side instead. A second live NMI PSP holding a key another one
holds is the same account twice: it stays disarmed and
`consistency.duplicate_gateway_account` names it. In the NMI dashboard, add a
webhook to `/v1/webhooks/nmi/{account_id}` (the Gateway ID) signed with `webhook_signing_secret`,
and enable exactly these 14 events:

- `recurring.subscription.add`, `.update`, `.delete`
- `transaction.sale.success`, `.failure`, `.unknown`
- `transaction.refund.success`, `.failure`
- `transaction.void.success`, `.failure`
- `chargeback.batch.complete`
- `acu.summary.automaticallyupdated`, `.closedaccount`, `.contactcustomer` (with
  NMI's Automatic Card Updater)

NMI sends `chargeback.batch.complete` only for processors that report
chargebacks: confirm yours does, or a PSP's dispute ratio reads 0% with no data
behind it (`ListDisputePrograms` says whether any dispute was reported).

Each NMI decline costs a fee; OpenRails retries renewals sparsely. A legacy NMI
schedule keeps billing at NMI; OpenRails mirrors it and retries its declines.
NMI files many declines under a catch-all code (200, 260, 300) and says what they mean only in the response text; OpenRails reads it, so an issuer that refuses your merchant category ("Issuer Declined MCC") or a stolen card is not retried.

An expired or reissued card waits for a new one. NMI's Automatic Card Updater can supply it, but it is a paid add-on your reseller (ISO) enables on the gateway; ask them to enable it, then in the merchant portal (Options, Settings, Transaction Options, Automatic Card Updater) tick both the Customer Vault and "All Active Recurring Subscriptions": without the latter the updater never touches a schedule. Subscribe the webhook to the three `acu.summary` events above. It runs on its own schedule (monthly by default), not on a decline: when its summary names a card, OpenRails reads the vault, and a subscription waiting on that card resumes on the new one. A closed account or "contact customer" result asks the customer for another card and never cancels. NMI pauses that schedule; once its renewal goes uncharged, the subscription waits for another card (`awaiting_method`), as after a decline that needs one. NMI's API reports no updater setting: its Query API (`report_type=account_updater`) lists vault records the updater changed, which shows that it ran, not that it is enabled, so confirm the settings with your reseller.

### Stripe

`account_id` is your `acct_…`; the key is checked against it, and a key of another account never arms. `secret_key` may be a restricted key with read access to its own account (`api.stripe.com/v1/account`; Stripe's refusal, which the posture probe reports, names the permission) and these permissions: `customer_write`, `payment_intent_write`, `setup_intent_write`, `payment_method_write`, `charge_write` (refunds), `subscription_write`, `invoice_write`, `checkout_session_write`, `customer_portal_write`, `webhook_write`, `payment_method_domain_write`, `product_read`, `plan_read` (prices), `dispute_read`, `event_read`, and `balance_read` on a test key.

OpenRails registers the
webhook endpoint itself when the configuration is in Vault, pinned to its Stripe
API version, and keeps its events current. With a file it cannot keep the new
signing secret, so register the endpoint once in the dashboard at
`/v1/webhooks/stripe/{account_id}` and declare its `whsec_…`; until then a
`consistency.stripe_webhook_endpoint` finding names what to register. With a
`publishable_key`, cards are taken in Stripe Elements (one PaymentIntent charges
and saves the card; 3-D Secure in the page) and the payment page offers Apple Pay
and Google Pay. Without one, one-off invoices pay on a Stripe-hosted Checkout
session. Saved Stripe cards are managed in Stripe's billing portal.

### CCBill

The PSP key and rail are both `ccbill`. Declare `client_accnum` and
`client_subacc` (quoted), the FlexForm `salt`, and optionally the DataLink pair,
without which merchant cancels and reads cannot run. CCBill owns the vault and the
rebill schedule. Each price links a FlexForm (`flex_id` and
`recurring_billing_option_id` in the catalog's `provider_prices`); an invoice sells
it by redirect. CCBill signs nothing, so declare a `webhook_token` secret (32 or
more of `A-Z`, `a-z`, `0-9`, `_` and `-`) and register
`/v1/webhooks/ccbill/{account_id}/{token}` as the Webhook URL in CCBill's admin,
the account being `client_accnum-client_subacc`; CCBill appends its own query,
so the token is the path's last segment. A delivery must come from CCBill's
published source ranges and carry the token, and the payload's account must
match; a missing or wrong token is `401 authentication_required`. Without a
token the PSP takes only `/v1/webhooks/ccbill/{account_id}`, as before, and
refuses the token URL. To add one to a PSP CCBill already calls: declare the
token with the setting `require_webhook_token: false` (deliveries to the old URL
are then still admitted, each logged as a warning), change the URL in CCBill,
then remove the setting. Without a token, or with `require_webhook_token: false`, the source-address check is all that stands, and anything that can set `X-Forwarded-For` through a trusted hop can forge it (Cloudflare's published ranges are trusted by default, so a request sent through Cloudflare may name a CCBill address): keep the transition short. Your proxy, ingress and CDN access logs record the full path: mask the token segment there too, since only OpenRails' own request log masks it. A tokenless delivery is refused
when any PSP of the account requires a token, so a live and a sandbox PSP
sharing an account each declare their own, even when they belong to different
merchants. While a PSP runs with `require_webhook_token: false` beside a
token-less PSP on the same account, a tokenless delivery verifies for both and
is refused 500 until one of them requires its token. A rotated token keeps the old one for 24 hours, like a
signing secret; in a file, declare the old one as `webhook_token_previous` with
`webhook_overlap_expires_at`. Refunds go through CCBill's own admin (`refund_unsupported`).
A card checkout can keep CCBill back as a fallback ([invoices](#invoices-and-checkout)).

### Solana

Solana is self-custody: `treasury` is the wallet every payment lands in, and OpenRails never holds its key. One-time payments use Solana Pay; subscriptions use the on-chain Subscriptions Delegation Program, pulled each period by the deployment's crankers (`solana.crankers`, or `Config.Solana`), which pay the fees and never receive money. Without a cranker, one-time payments work and recurring Solana prices are refused. `rpc_url`, a secret, is tried before the network's public endpoint. Prices are in USD and quoted in the merchant's accepted tokens at purchase; devnet and testnet fall back to $1.00 parity when the price feed is unavailable.

**Settings** (`billing.MerchantSettings`, flat on the merchant in a file): `profile` (`support_url`, `subscribe_url`, `billing_url`, `from_email`, `logo_url`, `terms_url`, `privacy_url`, `statement_descriptor`), `alert_email`, `psp_routing`, `dunning_policy`, `resumed_attempts_per_day` (the daily cap on attempts of [resumed dunning cases](architecture/dunning.md), default 50), `usage_billing` (per currency: `credit_limit`, `minimum_invoice_amount`, `collection_threshold`, the credit limit when absent, and `delinquency_floor`, one unit of the currency when absent), `billing_policies` and their bindings, arrears (`arrears_grace_days`, `billing_period_boundary`), `reprice_notice_window_days`, `balance_notices` (`low_amounts`: the default low-balance amount per currency), `checkout` (`embed_origins`, and `billing_fields`, [what a card form asks for](#invoices-and-checkout)), `provider_refund_access`, `fraud_warning_refund`, `delegated_invoker_wasted_spend_limits`, `currencies` and `accounting.timezone` (the IANA zone whose days and months MRR reports and usage history group in, and where usage posts at the end of each day; default UTC) and `accounting.basis` (`accrual`, the default, or `cash`: which view of revenue leads the overview's Revenue charts, recognised revenue or cash collected; both read the same postings). Rollups and usage history are kept in UTC quarter hours, so a change regroups every day and month, past ones too, exactly in any zone. Posted books keep their effective instants and never change. `from_email` and `alert_email` are each one mailbox, bare or named. Day counts (`arrears_grace_days`, `reprice_notice_window_days`, a billing policy's `delinquency_grace_days`) are 0 to 3650. Beside the settings, the merchant's `messages` document configures its [customer messages](#customer-messages).

`psp_routing` picks one PSP before a purchase is attempted: ordered rules (`currency`, `product`, `price`, `mode`), first match wins, and its `prefer` list ranks the only PSPs it allows. Without a matching rule: stripe, nmi, ccbill, solana, the first that can serve the price; a provider price always uses its own PSP. Only PSPs that take new payments are considered (`PSP.TakesNewPayments`): a rail's name resolves to its one PSP that does, a PSP keyed like the rail first while it is on; none on refuses the checkout. A PSP that is off keeps renewing its subscriptions, and refunds and webhooks still work. Fallback is pre-charge only: a decline never moves to a second processor.

`currencies` declares the merchant's own units (`billing.MerchantCurrency`: credits, API tokens, an in-game currency), at most 32: a `code` of 4 to 12 upper-case letters or digits starting with a letter that is not in OpenRails' registry (three-letter codes are ISO 4217's), a `name`, a `symbol` without a currency sign (the code when omitted) and a `scale` from 0 (whole units, the default) to 6, so `{code: GOLD, name: Gold coins, symbol: 🪙}` counts whole coins. A unit joins the registry for that merchant alone; `GET /v1/me/config` lists it beside `GET /v1/config`'s registry, and a balance in it names it in its `unit`. It is bought, given and spent ([credits](#credits)) but never money: the money settings above refuse it with `merchant_unit_unsupported`, a credit limit or running charge in it is `currency_unsupported`, and a declaration that names a registry currency or breaks these rules is refused like any other invalid settings. Once a balance, price or credit grant counts a unit, an edit may neither remove it nor change its scale.

## Catalog

The database is the catalog. It changes by **documents** an operator applies and
by **edits** through these methods and the console, usable together. Starting
OpenRails never applies one.

```yaml guide:catalog
schema_version: 1 # the file format
products:
  course-101:
    display_name: Course 101 — Intro to CSS
    entitlements: ["course:101"]
    prices:
      purchase:
        kind: fixed
        fixed:
          amount: 4.99 USD
          access_duration: forever
      rent:
        kind: fixed
        fixed:
          amount: 1.99 USD
          access_duration: 3 days
  course-102:
    display_name: Course 102 — Intro to Tailwind
    entitlements: ["course:102"]
    prices:
      purchase:
        kind: fixed
        fixed:
          amount: 4.99 USD
          access_duration: forever
      rent:
        kind: fixed
        fixed:
          amount: 1.99 USD
          access_duration: 3 days
  course-bundle:
    display_name: CSS courses 101 and 102
    entitlements: ["course:101", "course:102"] # the same keys as individual sales
    prices:
      purchase:
        kind: fixed
        fixed:
          amount: 8.99 USD
          access_duration: forever
  channel-membership:
    display_name: Channel membership
    entitlements: ["channel:membership"]
    prices:
      monthly:
        kind: fixed
        fixed:
          amount: 10 USD
          access_duration: 30 days
          billing_interval: 30 days
      yearly:
        kind: fixed
        fixed:
          amount: 99 USD
          access_duration: 365 days
          billing_interval: 365 days
```

Products, prices, meters and limits are maps keyed by stable keys you choose. `entitlements` are plain strings your app gives meaning to; `default_entitlements` grants keys to every customer and `tier_entitlements` to each trust tier's customers, product or not, and a key naming a limit grants it ([limits](#limits-and-the-gate)); `required_entitlements` must already be held to buy, to change a subscription into the product and to record a payment of an invoice for it, held when the customer paid (`403 entitlement_required`); `tier_group` and `tier_rank` make a plan family that upgrades and downgrades within itself; `credit_grant` makes a product top up a balance. A price's `amount` is `9.99 USD`; `billing_interval` (`30 days`, or `1 month` for a calendar month that keeps the billing day) makes it recurring; `access_duration` defaults to the interval, or `forever` for a one-off; `quantity: {min, max}` sells seats; `customer_amount` lets the buyer name the amount; `sell_via` restricts it to `card` or `solana`. A price with a trial is not sold in an invoice today.

```go guide:catalog-apply
products, err := catalog.ReadFile(path)
if err != nil {
	return err
}
receipt, err := shop.ApplyCatalog(ctx, products)
if err != nil {
	return err
}
if _, err := io.WriteString(out, receipt.String()); err != nil {
	return err
}
if n := len(receipt.Conflicts); n > 0 {
	return fmt.Errorf("%s skipped %d object(s) with stale revisions", path, n)
}
return nil
```

Start an edit with `GetCatalogDocument`. Each product, price key, meter and limit carries its current `expected_revision`. With a matching revision, its requested changes apply together. Omit the revision or use zero to create an absent object. An equal declaration changes nothing, so a bootstrap file can safely repeat an unchanged entry.

A stale declaration appears in the receipt's `Conflicts` with the expected and current revisions. Other valid entries still apply. Read the current catalog and reapply the intended changes with its revisions. A completed document replays its original receipt by content hash without repeating any changes. A partial application reports what it did and can be retried.

Omitted objects and fields stay unchanged. To retire a product or price, set `archived: true` with its current revision. `DeleteProduct` removes a product without billing history. Changing a price's financial terms creates an immutable version and archives the current one. `expected_revision` refers to the price key's revision. The `vN` suffix on a Price ID identifies one version. Accepted purchases and renewals retain their terms.

`default_entitlements` and `tier_entitlements` replace the list they name; changing a stored list takes `expected_catalog_revision`, else the receipt reports a `grant` conflict. `entitlement_replacements` renames or removes entitlement keys across products in one operation. It uses the exported `expected_catalog_revision` and runs before product declarations. A stale revision skips the entire replacement while independent declarations remain eligible.

| Method | Use it to |
|---|---|
| `ApplyCatalog` | apply a document (`catalog.ReadFile`, `catalog.ParseApplicationYAML`) at the supplied revisions |
| `GetCatalogDocument` | read an editable snapshot of the catalog and its revisions (`GET /v1/catalog/document`) |
| `ListProducts`, `GetProduct` | products with their current prices; filter by `Keys`, `Entitlements`, `ForSale`, `Archived` |
| `CreateProduct`, `UpdateProduct`, `DeleteProduct` | edit products; `ExpectedRevision` refuses an edit or delete of a product changed since it was read (`409 revision_mismatch`); delete only one nothing ever referred to (else `409 product_in_use`: archive it) |
| `ListPrices`, `GetPrice`, `ListPriceHistory` | prices and the movements of a price key |
| `VerifyPrice` | a price with each linked PSP's copy read and drift reported (`GET /v1/catalog/prices/{id}/verification`) |
| `CreatePrice`, `UpdatePrice` | edit prices; `ProductData` creates the product in the same call |
| `CreateProviderPrice` | link a provider's own price (an NMI plan, a Stripe price, a CCBill FlexForm) read-only |
| `ListMeters`, `GetMeter`, `SetMeter` | meter definitions and the IDs of their current metered prices |
| `ListLimits`, `GetLimit`, `SetLimit` | metered limits ([limits](#limits-and-the-gate)) |
| `PreviewPriceMigration`, `CreatePriceMigration`, `ListPriceMigrations`, `GetPriceMigration`, `CancelPriceMigration` | move existing subscribers to another price at their next renewal |

```go guide:create-price
return shop.CreatePrice(ctx, billing.CreatePriceParams{
	ProductData: &billing.CreatePriceProduct{Key: "post-" + slug, DisplayName: title},
	Key:         "usd", // the price key; the id becomes post-<slug>:usd:v1
	Currency:    "USD",
	Kind:        "fixed",
	FixedPriceTerms: &billing.FixedPriceTerms{
		UnitAmount: 4_990_000, // $4.99 in USD micros
	},
})
```

A price id is `product-key:price-key:v1` (`billing.ParsePriceID`). Edits are merge patches (`catalog.Field`, `catalog.Null` clears); send the `Revision` you read as `ExpectedRevision` to refuse a concurrent change. No public route reads the catalog: your server reads it and puts products in its own pages with `billing.BuyerPrices`. A price migration moves each subscription at its first renewal on or after `effective_at`, a renewal later for a rise inside the merchant's `reprice_notice_window_days` unless acknowledged, and blocks subscriptions a provider cannot move (CCBill, Solana). Creating one admits nothing to the destructive breaker and archives the sources; a source it could not archive is in `warnings`; a preview classifies every subscriber. Each subscriber's outcome is in its history (`GetSubscriptionHistory`): its price change naming the migration, its push with its result, or a `price_migration_blocked` change naming the migration and why. `openrails billing export` keeps the persisted catalog with ids and history in the merchant's billing archive ([standalone.md](standalone.md#commands)).

## Invoices and checkout

Create a checkout session when a customer is choosing and paying for a purchase. It freezes the selected lines and total for 24 hours. Once payment succeeds, the session becomes `complete` and its `invoice_id` identifies the numbered paid invoice. Issue an invoice directly when a customer owes a bill you want them to pay later. Subscription renewals and usage bills also use invoices. Their frozen lines describe what was billed, and the payments record the money that moved.

**In the browser** the signed-in customer buys with billing-ui. Your server reads
the products it sells (`ListProducts`, `billing.BuyerPrices`) into its page:

```go guide:buyer-prices
listed, err := bill.ListProducts(c, billing.ProductListParams{Archived: new(false), ForSale: new(true), Keys: keys, PageRequest: billing.PageRequest{Limit: len(keys)}})
if err != nil {
	c.AbortWithStatus(http.StatusServiceUnavailable)
	return
}
// Each product's prices as a buyer sees them, for the page's BuyButtons.
prices := map[string][]billing.Price{} // by product key
for _, product := range listed.Items {
	prices[product.Key] = billing.BuyerPrices(product.Prices)
}
```

```tsx
<BuyButton price={course.prices[0]} signedIn={signedIn}
  onSignInRequired={openSignIn} onPaid={() => refetchAccess()} />
<ProductList products={products} signedIn={signedIn}
  onSignInRequired={openSignIn} onPaid={() => refetchAccess()}
  fallbacks={{ ccbill: { for: ["stripe"], afterFailures: 2 } }} />
```

A button opens the customer's checkout session (`POST /v1/me/checkout-sessions`) and pays it with `<CheckoutPayment>`. On a site in `checkout.embed_origins`, it can frame the session's pay URL with `<EmbeddedPayment>`. `fallbacks` offers a backup provider after the selected providers have failed `afterFailures` times on that session. `onPaid` receives the completed session. Confirm access from your server before displaying purchased content.

**From your server**, create a checkout session with a hosted payment link and redirect the customer to that link.

```go guide:checkout
// key is made when the buyer decides, stored, and resent on every retry.
session, err := shop.CreateCheckoutSession(ctx, key, billing.CreateCheckoutSessionParams{
	CustomerID: customer,
	Lines:      []billing.LineParams{{PriceID: price}},
	PayURL: &billing.CheckoutPayURLParams{
		SuccessURL: "https://shop.example/thanks?checkout={CHECKOUT_SESSION_ID}",
		CancelURL:  new("https://shop.example/cart"),
	},
})
if err != nil {
	return "", err
}
return *session.PayURL, nil // redirect the buyer there
```

Keep the creation key with the purchase and resend it on retry to recover the same session and pay URL. The session has a separate key for each payment. If its response is lost, read `/{id}/collection` using the original payment key: the collection (`pin_`) that payment made, its status and payment. Customer preview, create, list, read, pay, confirm and expire are under `/v1/me/checkout-sessions`. Create can use the current cart or explicit price lines, and can include payment when it also supplies the expected total and a key. Payment success emits `checkout.session.completed` with the invoice ID and `invoice.paid`. Use [events](#events) or a server-side read to verify the purchase before fulfilling it in your application.

**Attribution.** Pass `Attribution` on `CreateCheckoutSession` or use billing-ui's `attribution` prop on `BuyButton`, `ProductList` and `Cart`. OpenRails drops invalid fields, reduces referrers to their host, and keeps campaign term and content for merchant reads. Set commission-bearing affiliate values through your server. Merchant session reads show the checkout facts, including attribution and funnel timestamps. billing-ui sends the `BillingProvider` locale as `Accept-Language`.

**Hosted links.** The pay page runs on a separate checkout origin ([embedded](embedded.md#checkout-page), [standalone](standalone.md#the-payment-page)). A checkout link is `/pay/<checkout_session>#<secret>` and expires with the session. Its `success_url` and `cancel_url` can use `{CHECKOUT_SESSION_ID}`. For a bill issued through `CreateInvoice`, the link is `/pay/<invoice>#<secret>` and the placeholder is `{INVOICE_ID}`. That link lasts an hour by default, configurable from 30 minutes to 24 hours. The bill stays open after the link expires. Set `SavedPaymentMethods` only for customers your site has signed in. Set `Embedded: true` to frame the page on a registered origin.

**Payment.** Send one of a saved card (`payment_method_id`), a PSP token and `psp_id`, a Solana token symbol, or a return URL for a provider-hosted page. Pay requests include the expected total and an idempotency key. An action-required response can ask the customer to authenticate, follow a hosted page, or sign a Solana wallet transaction. Use confirm after they take the requested action. In the EEA and UK a new card is kept for reuse only with the customer's opt-in (`reusable: true`).

**Billing fields.** The merchant's `checkout.billing_fields` controls the billing country and postal code requested with a new card. Country defaults to required and postal code defaults to required in the US. The NMI and platform vault flows enforce these settings for card saves and pays using `payment.billing_details`. Stripe's Payment Element collects its own fields. billing-ui reads the configuration from `GET /v1/me/config`.

| Method | Use it to |
|---|---|
| `PreviewCheckoutSession` | Price the purchase and see line refusals and available payment options |
| `CreateCheckoutSession` | Freeze a customer's purchase, optionally with a hosted link |
| `GetCheckoutSession`, `ListCheckoutSessions` | Read customer purchases as merchant staff |
| `GetCheckoutSessionCollection` | Recover the outcome of a checkout payment by its original key |
| `ExpireCheckoutSession` | Abandon an open checkout |
| `PreviewInvoice`, `CreateInvoice` | Price and issue a bill for separate collection |
| `GetInvoice`, `ListInvoices` | Read bills and the paid invoices produced by checkout |
| `GetInvoiceCollection` | Recover the outcome of an invoice payment by its original key |
| `VoidInvoice` | Close an open merchant bill while its payment is idle or waiting for the customer |
| `WaiveInvoiceBalance` | Void a usage invoice and write off what it owes |
| `MarkInvoiceUncollectible` | Stop collecting and keep the debt |
| `ListRenewals`, `GetRenewal` | Read renewal bills OpenRails runs |

### Content-Security-Policy

The payment page sends its own policy: its scripts, the PSPs' field origins, the captcha provider's, and `frame-ancestors` naming only the merchant's `checkout.embed_origins` (`'none'` without them). It needs nothing from you.

A page of yours that renders billing-ui runs the same PSP scripts in your origin. Beside your own sources, its policy allows the PSPs your merchants use:

| Directive | Sources |
|---|---|
| `script-src` | Stripe `https://js.stripe.com https://*.js.stripe.com`; NMI Collect.js `https://secure.nmi.com https://secure.networkmerchants.com`; the Basis Theory card vault `https://*.basistheory.com` |
| `frame-src` | the same, Stripe's `https://hooks.stripe.com` (a bank's challenge), and the checkout origin when the page frames a pay URL (`<EmbeddedPayment>`) |
| `connect-src` | the billing client's `baseUrl` origin, `https://api.stripe.com`, the NMI origins, `https://*.basistheory.com` |
| `style-src`, `font-src` | the NMI origins: Collect.js styles its fields |
| `frame-ancestors` | `'self'`: no other site frames a page that takes cards |

A page that frames a pay URL and sends `Permissions-Policy` lists the checkout origin under `payment`, so Apple Pay and Google Pay work in the frame.

## Subscriptions

A subscription's `status` is its billing lifecycle (`active`, `past_due`,
`awaiting_method`, `pending`, `unverified`, `canceled`), never its access: an
active one can have an expired short window, a canceled one can keep paid
access. Check entitlements. `unverified` means OpenRails could not confirm the
provider's state; it keeps access until evidence arrives.

| Method | Use it to |
|---|---|
| `ListSubscriptions`, `GetSubscription` | read them, with price, product, access, scheduled change, card and recovery, their `State` (active, overdue, needs_payment_method, ending, ended, unconfirmed or pending; `CancelType` says why one ended) and `Terms` (what each cycle bills and its `MonthlyAmount`: the provider's last stated terms, else the price's; new provider terms show from their acceptance though they bill from their first due, so until then `MonthlyAmount` can differ from MRR); `Dunning: true` lists open renewal cases, `State`, `ProductID` and `StartedAfter`/`StartedBefore` filter, `Sort: started_at` orders by the latest start |
| `GetSubscriptionHistory` | its status and billing changes |
| `GetDunningPlan` | the [resumed dunning](architecture/dunning.md) backlog as the daily budget will take it: each case's budget day, those awaiting a read, and those that end unpaid |
| `CancelSubscription` | stop renewal at period end; `RevokeAccess` ends access now; `AccountDeletion` cancels locally and holds the provider stop |
| `ResumeSubscription` | undo a scheduled cancel where the rail can (CCBill cannot); a merchant's or a chargeback's cancel, or one that ended the subscription at its provider, is final |
| `ListSubscriptionChangeOptions`, `PreviewSubscriptionChange` | the tiers it can move to, priced |
| `ChangeSubscription` | change tier or seats; takes `idempotencyKey`; staff changes never charge and take effect at the next renewal |
| `SetSubscriptionPaymentMethod` | its own card, or none to follow the customer's default |

```go guide:subscriptions
page, err := shop.ListSubscriptions(ctx, billing.SubscriptionListParams{
	CustomerID: customer, Status: billing.SubscriptionActive,
})
if err != nil {
	return err
}
for _, sub := range page.Items {
	_, err := shop.CancelSubscription(ctx, sub.ID, billing.CancelSubscriptionParams{
		Reason: "customer request", // RevokeAccess: true would also end access now
	})
	if err != nil {
		return err
	}
}
return nil
```

- **Changes.** An upgrade or more seats charge now (the new price less unused
  credit); a downgrade or fewer seats apply at period end as its
  `scheduled_change`. Another change while one is scheduled is
  `409 subscription_change_already_scheduled`. A price migration's move reads
  as the `scheduled_change` (`source` `migration`) while none is pending and
  waits while one is. An NMI schedule keeps its billing
  date, so only a price of the same cycle qualifies
  (`409 subscription_change_cadence_unsupported`), and a named NMI plan needs a
  linked plan on the target (`409 subscription_change_requires_linked_plan`).
  CCBill upgrades redirect; downgrades are refused.
- **Cancels.** A staff cancel of an NMI or CCBill schedule cancels it at once; while the merchant's destructive actions are disarmed its provider stop waits for their arming (`blocked_by` `merchant.destructive`), and the provider keeps billing until then. A customer's own cancel is never held or refused by the customer card-removal budget. A card renewal in flight no longer blocks a cancel: the cancel is recorded at once. If its pending charge succeeds, the customer keeps that paid period; a `revoke_access` cancel refunds it instead. A submitted Solana renewal still refuses a cancel (`409 payment_in_progress`); a Solana cancel needs no signature.
- **Dunning.** OpenRails retries the renewals it collects on a schedule sized to
  the cycle (a monthly one on days 3, 5, 7 and 10; the fifth failure cancels);
  `dunning_policy` replaces it. Stripe- and CCBill-billed subscriptions use the
  provider's own retries. A declined renewal is an open invoice the customer pays
  with a saved card (`POST /v1/me/subscriptions/{id}/retry-now` for a
  provider-scheduled one); a retry of a card past its limit is refused
  `payment_not_retryable` before any provider call.

## Payments and refunds

| Method | Use it to |
|---|---|
| `ListPayments`, `GetPayment` | payments and refunds, with their invoice |
| `ListPaymentAttempts`, `GetPaymentAttempt` | each provider attempt, with its decline |
| `ListDisputes`, `GetDispute` | each case a processor reports about a charge (inquiry, chargeback, prevented or fraud warning), with its network, reason family, code, dates and outcome, and a fraud warning's response |
| `RefundPayment` | refund through the PSP, in full or in part; `RefundReason` says why (default `requested_by_customer`), `Reason` in the merchant's words; `RevokeAccess` ends what the payment bought; takes `idempotencyKey` |
| `RecordExternalPayment` | money received outside OpenRails for one invoice, idempotent on its transaction id: part or all of what a usage invoice owes, or another invoice's total (else `409 payment_exceeds_due`); an invoice with a recurring line is refused |

```go guide:refund
// key: one per refund decision; a retry with it refunds once
return shop.RefundPayment(ctx, key, payment, billing.RefundPaymentParams{
	Full:         true,
	RefundReason: billing.RefundRequestedByCustomer,
	Reason:       "canceled within the first day",
	RevokeAccess: true,
})
```

A refund through CCBill or Solana is `refund_unsupported`. After an upgrade, refund the new plan's charge, not the old plan's: the upgrade already credited the old plan's unused part, and nothing stops a refund of the old charge from paying that part back a second time. A settled refund or chargeback of a credit pack takes the credit its cash bought from the customer's balance, the pack's own lot first, then other credit, never below zero. A chargeback revokes the access its payment bought; a refund does with `RevokeAccess`, and one made in the provider's own dashboard follows `provider_refund_access` (default `revoke_on_full`). A refund never cancels a subscription, even one that revokes access to its latest period: renewal stays scheduled, and the next successful charge grants its own access. Cancel it as a separate action (`CancelSubscription`). Staff never start a card charge.

**Disputes.** The processor handles the case and dispute correspondence. OpenRails records confirmed debits and recoveries, and a chargeback triggers the fixed policy for the access and saved card tied to the reversed payment. Each chargeback raises a customer review finding. An unmatched NMI entry waits for an operator to identify the charge with `openrails disputes attach`. Stripe early fraud warnings use the separate `fraud_warning_refund` setting. [Dispute accounting and payment protection](architecture/refunds.md#dispute-cases-and-payment-protection).

**Saved cards.** A method is `{id, rail, psp_id, status, card, billing_details, health, mandates, default, …}`; only `active` ones are charged. A customer has one default card (`PUT /v1/me/default-payment-method`), in every currency; a crypto or merchant-unit balance has none. Renewals and usage collection charge the subscription's own card, else the customer's default card; with neither, or with no active recurring agreement, the renewal waits for the customer (`awaiting_method`) and never charges another card. A card in a PSP's own vault is charged through that PSP alone, a neutral vault's card through any PSP its vault reaches; any other is refused before a provider is asked (`409 payment_method_psp_mismatch`), a default whose subscriptions sit on another PSP account than the card's included. A charge agreement is the customer's permission to charge a card without them present (`recurring` for one subscription, `unscheduled` for usage, one per customer); the customer revokes one at `POST /v1/me/agreements/{id}/revoke`, which cancels the subscription at period end, or bills the usage owed in every currency (`usage_invoices`), stops its collection and keeps each balance to what it holds until a default card is set again, and the merchant gets `mandate.revoked`. A card reissued under another brand waits for the customer's consent before it is charged again. A HyperSwitch-custodied card is saved in two steps: `POST /v1/me/payment-methods` answers a `capture` next action, then `/{id}/confirm` with the custodian's token.

## Credits

A product with a `credit_grant` tops up a currency balance that usage draws down.
It is money, not a counter: gates call it the built-in limit `balance`.

```yaml guide:gate-catalog
schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
limits:
  hourly:
    capacity: '1000'
    meter: work
    unit: units
    reset: {kind: rolling, window_seconds: 3600}
    overrun: admit_while_positive
  monthly:
    capacity: '100000'
    meter: work
    unit: units
    reset: {kind: billing_period}
products:
  starter: {display_name: Starter, entitlements: [hourly, monthly]} # its holders hold the limits
  usage:
    display_name: Usage
    prices:
      work:
        kind: metered
        currency: USD
        metered:
          meter: work
          pricing:
            model: per_unit
            per_unit:
              unit_amount: '100'
  credits-10:
    display_name: $10 of usage
    credit_grant: {currency: USD, amount: "10000000"} # a balance usage draws down; expires after 365 days
    prices:
      purchase:
        kind: fixed
        fixed:
          amount: 10 USD
```

`credits-10` above is a pack: each purchase is one credit lot, its amount and
expiry (`expires_after_days`, default 365) fixed at purchase. `from_payment: true`
grants what was paid, with a `customer_amount` price whose amount the buyer names
on the invoice line. A recurring price with a `credit_grant` grants its credit after
each paid renewal. A voluntary refund needs the lot's share unused: it leaves the balance when the refund is asked for, and comes back if the provider refuses it.

A `credit_grant` may count one of the merchant's own units (`settings.currencies`) instead of money: it then names its `amount` (never `from_payment`), and every price of the product buys that many units, in whatever currency the price is in, so a $50 pack of 55 credits is a product beside a $20 pack of 20. Each lot records its units, what was paid and in what currency. `CreateCreditGrants` gives units, and a recurring price's `credit_grant` in a unit is a plan's allowance, delivered each paid cycle. Units are spent by usage a metered price charges in the unit and by a one-off price in it: a checkout session (`POST /v1/me/checkout-sessions` with an `Idempotency-Key` and no `payment`) completes from the customer's balance as it is created, and `CreateInvoice` pays its invoice the same way, soonest-expiring lot first; either is refused with `insufficient_credits`. A unit is never owed: a gate decides a request in a unit against the unit balance, and views and lease syncs take the units the merchant declares. Its posting takes what the lots hold and forgives the rest, shown as `usage_charged` with `charge: forgiven`. `GET /v1/me/usage` reads usage in a unit at its price. When a refund of a pack settles, it removes up to its share of the units from the customer’s available balance. A won dispute recovers the money, and staff can issue a new grant to compensate. The amount shorthand (`50 GOLD`) cannot know a unit's scale: a fixed price in a unit names `currency` and `fixed.unit_amount` in native units.

A bought lot's price is deferred revenue, recognised at the lot's rate (paid ÷ credits, a pack's bonus included) as its credit is spent; what lapses is breakage. Granted credit is promotional: spending it counts as usage revenue offset by promotional credit. See [credits](architecture/credits.md).

| Method | Use it to |
|---|---|
| `CreateCreditGrants` | fund balances directly, idempotent per customer on `SourceID` (`Source` is a label); `FundingSource` marks a grant, a promotion or an import |
| `ListCreditGrants`, `GetCreditGrant` | the lots: what remains, what was spent, expired or refunded, and what was paid for each |

```go guide:credit-grant
_, err := shop.CreateCreditGrants(ctx, []billing.CreateCreditGrantParams{{
	CustomerID: customer,
	Currency:   "USD",
	Amount:     5_000_000, // $5
	Source:     "support", // with SourceID, the grant's identity: a retry grants nothing again
	SourceID:   ticket,
}})
return err
```

## Entitlements and access

An entitlement is a plain string a product grants. A customer holds a key during each window of a product that grants it now, and always holds the keys the catalog grants every customer (`default_entitlements`) or its trust tier (`tier_entitlements`); nothing stores a customer's keys. Editing a product's keys changes every holder at once, past and present: a key added later counts from the start of each holder's window, and a removed key is gone from every read. Staff grant products, never keys: a key with no product for sale gets a product with no live price. A key that names a limit is metered ([limits](#limits-and-the-gate)).

| Method | Use it to |
|---|---|
| `CheckEntitlements` | which of up to 100 keys (and 10 prefixes) a customer holds now or `At` an instant, with seat quantities |
| `ListEntitlements` | keys held, by customer or by key: a page of users in one call |
| `ListProductAccess` | the windows of products a customer holds, bought, subscribed or granted |
| `CreateProductAccess` | grant up to 100 products, all or none, for `Hours`, until `EndsAt`, or indefinitely; takes `idempotencyKey` |
| `RevokeProductAccess` | revoke one window, with a reason |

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
check, err := bill.CheckEntitlements(c, billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: entitlements})
if err != nil {
	return nil, err
}
return check.Entitlements, nil
```

```go guide:grant-access
_, err := shop.CreateProductAccess(ctx, key, []billing.CreateProductAccessParams{{
	CustomerID: customer,
	ProductID:  product,
	Hours:      new(7 * 24), // after its latest live window; nil with no EndsAt is indefinite
	Reason:     billing.GrantReasonComp,
}})
return err
```

Never infer access from subscription status. `subscription_canceled` means renewal stopped while paid access remains; `premium_ended` means access closed. A remote handle with an API key caches allowed keys ([caching](#caching)); a check for the present can ask for `IncludeValidity` (`ValidUntil`, the next scheduled change).

## Limits and the Gate

A limit under `limits` is what it counts and how much: `meter`, `capacity` and `reset`. A named-unit limit counts its meter's quantity; its optional `unit` defaults to the meter key with hyphens replaced by underscores. A currency limit names a currency in `unit`, the `rated-spend` meter, and counts the rated amount. Who holds a limit is an entitlement key: a limit's key granted every customer (`default_entitlements`), a trust tier (`tier_entitlements`) or a product's holders (its `entitlements`). A meter needs no price.

On each meter and reset the customer's line is the largest limit it holds, the lowest key on a tie; limits on one meter with different windows all bind; every rated-spend limit it holds applies. The limits on one meter and reset count usage alike, so a customer who upgrades or downgrades reads what it already used. A customer holding no limit on a meter some limit counts is refused `allowance_not_granted`. `ListCustomerLimits` answers each line with its `meter`.

```yaml guide:allowance-catalog
schema_version: 1
meters:
  translation-votes: {aggregation: count}
default_entitlements: [votes-free] # every customer, signed up or not
limits:
  votes-free: {meter: translation-votes, capacity: '1', reset: {kind: week}}
  votes-premium: {meter: translation-votes, capacity: '10', reset: {kind: week}}
products:
  premium:
    display_name: Premium
    entitlements: [votes-premium] # the larger grant on the meter wins
```

Every customer gets one vote a week, and `premium` holders ten. `Consume` decides an action rare enough to take one at a time exactly: it locks the customer, reads every window whole (other consumptions, settled and pending usage, gates' usage holds), and takes `Quantity` units (1 when zero) or refuses. A refusal is the answer's `Refusal`, and takes nothing. Release the consumption if the action fails; a retry with the same `Idempotency-Key` for the customer answers the same consumption. A meter a metered price prices is `409 meter_priced`: report its usage through a Gate.

```go guide:allowance-consume
vote, err := bill.Consume(ctx, idempotencyKey, billing.ConsumeParams{CustomerID: customer, Meter: "translation-votes"})
if err != nil {
	return err
}
if vote.Refusal != nil {
	return errNoVotesLeft(vote.Refusal.ResetsAt) // limit_reached until the line resets, or allowance_not_granted
}
if err := castVote(ctx, customer, gallery); err != nil {
	_, _ = bill.ReleaseConsumption(ctx, vote.ID)
	return err
}
for _, line := range vote.Limits { // the customer's line on the meter, after this vote
	if line.Meter == "translation-votes" {
		showVotesLeft(line.Remaining, line.ResetsAt)
	}
}
return nil
```

`reset.kind` accepts `week` and `month` for UTC calendar windows. Weeks start on Monday. Other supported windows are `fixed`, `billing_period`, `session`, `rolling`, `rate` and `lifetime`. Calendar limits count usage before a grant, so a customer who gains a larger limit sees the usage already counted in its window. `overrun: admit_while_positive` lets the crossing request finish. `require_estimate` admits only an estimate that fits.

`ResetCustomerLimit` restarts the customer's calendar week or month of a limit, and of the limits that count with it, now: usage admitted from then counts in the new window until the calendar window ends. Live usage holds stay counted until capture or release. Usage admitted before the reset stays in its previous window, even when reported later. A retry with the same `source_id` returns the current standing of the same reset without opening another. `reason` (1 to 500 characters) says why; the staff action audit (the `admin_limit_reset` log record) keeps it with who reset the limit.

Refusals are verdicts, not errors:

| Deny code | Means |
|---|---|
| `limit_reached` | the limit is spent until `resets_at` |
| `allowance_not_granted` | the customer holds no limit on a meter a limit counts |
| `insufficient_balance`, `insufficient_credit`, `outstanding_cap_reached` | the built-in `balance` limit: prepaid balance, credit line, unpaid arrears |
| `delinquent_unpaid_invoice` | an unpaid usage bill past grace |
| `failure_rate_limited` | a delegated invoker's failed usage passed its limit |
| `delegated_spend_not_allowed` | only the customer's own credential spends its balance |

**The Gate** admits in your process over any `*Client` whose credential holds `merchant:usage:manage` and `merchant:usage:read`. Each sync of its lease answers views: where each customer it serves stands on its limits, reserving nothing. A decision takes the request's cost from the view, less what the gate itself holds (open tickets and unsettled usage), with no network call; nothing is decided on OpenRails. What a gate holds across a sync reaches the other gates' views as its usage holds. A customer with no view waits for one `SyncLeases` round trip. Nothing tunes it.

A limit may be overshot by a small, bounded amount: what other gates (and batch jobs) admit for the customer within about four sync intervals, plus one request per gate. The balance sees other gates' usage once it settles; spending past zero posts as owed, or is forgiven in your own unit. While OpenRails is unreachable a gate keeps deciding on the views it had when the outage began, spending at most its share of what each had left (the remaining under the request's credit line and caps, less what running charges drain, divided by the merchant's live gates), so the gates together never spend more than was left; a request no share covers, or for a customer with no such view, is `openrails.ErrUnavailable`. A gate with nothing to do stops syncing and its lease lapses; its next request is decided on its last view, and the next waits for a sync. A request whose view OpenRails refuses (a currency or invoker type it does not take, or a billing policy it cannot resolve now) gets that error alone; the gate's other customers and usage go on.

```go guide:gate-new
gate, err := openrails.NewGate(client, openrails.GateDeps{})
if err != nil {
	log.Fatal(err)
}
```

```go guide:gate-admit
ticket, err := gate.Admit(r.Context(), billing.AdmitParams{
	RequestID: uuid.Must(uuid.NewV7()).String(), CustomerID: customer, Invoker: customer.String(), Currency: "USD",
	Usage: &billing.UsageEstimate{EventType: "work", Dimensions: map[string]int64{"units": estimate}},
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
if err := ticket.Capture(r.Context(), billing.CaptureUsage{Dimensions: map[string]int64{"units": used}}); err != nil {
	log.Print(err)
}
```

| Method | Use it to |
|---|---|
| `NewGate(client, GateDeps{…})` | start a gate; a handle made with `ActingFor` is refused |
| `Gate.Admit` | admit a request's estimate; returns a `*Ticket` |
| `Ticket.Allowed`, `Ticket.Refusal` | the verdict, and the `billing.Refusal` with its deny code, limit and reset |
| `Ticket.Capture` | report what the request used, sent on the next sync and priced exactly |
| `Ticket.Release` | give the request's take back when the work failed |
| `Gate.Consume` | admit a known cost and capture it at once |
| `Gate.Record` | report usage no ticket admitted |
| `Gate.ListCustomerLimits` | a customer's lines less usage not yet sent, for display |
| `Gate.Flush` | sync now and wait for settlement |
| `Gate.Close` | send pending usage and close the lease, clearing its usage holds |

Usage is never refused for money: the work happened, and admission is the check
before it. A Gate without an outbox keeps captured usage in memory until it is
sent: a crash loses it, never billed. `GateDeps.Outbox` stores it before
`Capture` returns, and a restarted process resends it. Each process is its own
gate with its own lease.

| Method | Use it to |
|---|---|
| `ListCustomerLimits` | where the customer `CustomerLimitListParams` names stands on each limit, then a `balance` line per currency (`GET /v1/me/limits` is the customer's own) |
| `ResetCustomerLimit` | restart the current calendar week or month now, with a reason; the customer keeps its grants |
| `Consume` | take units of a meter exactly, with an `Idempotency-Key`; answers the customer's lines on the meter, or a `Refusal` |
| `ReleaseConsumption` | give a consumption's units back when the action failed |

**Resource limits.** Each catalog limit names a meter, capacity and window; grants, tiers and products decide who holds it. The gate enforces each line through the same Admit, Capture and Release path. An event type a meter reads and no metered price prices costs nothing: the gate admits it past the balance, and it bills nothing; one no meter reads is refused `usage_not_priced`. Use the built-in `rated-spend` meter with a currency to cap rated usage. A USD limit counts USD and converts other billing currencies into USD before counting them in that same window. Grant changes carry prior usage in the same meter window. A reset starts a new calendar boundary and keeps active usage holds.

**Billing policies.** A billing policy sets what a customer may owe in its `policy_currency` and its collection, delinquency and failed-usage terms. Bindings select a named policy for a trust tier or merchant default. A customer's explicit policy assignment takes precedence. The balance check enforces available funds and arrears separately from resource quotas.

**Trust tiers.** The merchant declares `trust_tiers` in ascending order. A customer's settled payments, reversals, and first-paid age determine the highest tier it earns per currency. A tier staff assign (`trust_levels`) is a floor: the customer is at the higher of it and the tier it earns, in the declared order, and an assigned tier the merchant does not declare outranks the declared ones. Lowering a customer goes through its own credit line or a billing-policy assignment. Payment updates and the billing pass maintain the effective tier. Changed rules take effect at once and the tiers are recomputed under them after, a page at a time; until then, and while a replica serving other rules than the active ones records a payment, a tier keeps the last value earned; a customer whose first tier is still pending is refused alone at admission (`503 trust_tier_pending`), and its reported usage, failed requests included, counts in the default tier. Gates read it in their views. Rated-spend limits use the effective tier in the meter's currency, so choosing another request currency cannot bypass the quota.

```yaml guide:trust-tiers
billing_policies:
  - name: starter
  - name: tier-1
  - name: tier-2
billing_policy_bindings:
  - {policy: starter} # every customer below tier-1
  - {policy: tier-1, tier: tier-1}
  - {policy: tier-2, tier: tier-2}
trust_tiers: # lowest first; amounts in native units (USD micros)
  - name: tier-1
    requirements: [{currency: USD, net_paid_amount: "5000000"}] # $5 paid
  - name: tier-2
    requirements: [{currency: USD, net_paid_amount: "50000000", days_since_first_payment: 7}] # $50 and a week
```
For a $100 monthly cap on the free tier, declare a limit with `meter: rated-spend`, `unit: USD`, `capacity: "100000000"` and `reset: {kind: month}`, and grant its key in `tier_entitlements: {free: [...]}`.


## Usage and running charges

Usage needs the deployment's event store (ClickHouse). Without one `GET /v1/config` reports `usage: false`, and lease syncs (and so the gate), `GET /v1/me/usage`, usage metrics and metered prices answer `409 event_store_required` (`billing.ErrEventStoreRequired`); meters, limits, grants, `Consume`, customer limits and their resets, running charges and usage invoices still work.

`SyncLeases` (`POST /v1/app/leases/sync`) is the only usage intake; a gate sends it for you. A batch job picks one `lse_` lease id for its stream and sends up to 1,000 numbered items per sync, in order, and nothing else; the lease's highest settled number makes a resend harmless, a changed item is `422 idempotency_key_reused`, a gap `409 usage_out_of_order`. A sync settles as much as its time allows, at least its first chunk (up to 100 customers and 250 items); items past `usage.through_n` that it did not refuse are sent again. An item may be up to 35 days old, and its `metadata` at most 1,024 bytes as compact JSON (`billing.MaxUsageMetadataBytes`; a longer one is refused alone, `400 invalid_param` naming `metadata`). Usage counts toward every limit that applies to it: in the windows current when its request was admitted (`admitted_at`, else when it arrives), and in the rated-spend limits of the invoker attributes it reports (`trust_level`, `roles`, `resource`; the customer's own trust level when absent; none while their billing policy cannot be resolved, as in an FX outage). It is priced by the metered prices in force when it arrives. A priced meter that cannot price an item refuses it alone (`422 usage_not_priced`). `outcome: failed` states its own cost: forgiven up to the policy's `bad_spend_windows`, never charged to a delegated invoker, and what grace leaves posts at once.

Each item is one event in the event store, written once the sync commits and before it answers: once it answers, every view and limit reads it, and the balance holds its price as pending. A resend inserts nothing twice. While the store is out of reach a sync answers `503 service_unavailable` and settles nothing; resend it. Should the store fail after the commit, the usage is still charged but missing from history and limits.

Until it posts, usage is pending: `GetBalance`'s `PendingAmount` at the prices it was taken at, already off `AvailableAmount`, so gates refuse as if it had posted. It posts to the balance once a day, after the day ends in the merchant's `accounting.timezone`, before a usage invoice, before a credit lot's expiry, revocation or refund, and before an invoice is paid from the balance; a top-up or grant posts nothing. A posting takes, per pricing period, the price of the period's whole usage before it, less what earlier postings took, and what running charges accrued since they last posted, as one receipt: one deduction per credit lot drawn, then owed for the rest. So a tiered price is the price of the period's total however its usage arrived, and late usage posts with the next posting. A volume price that falls as the period grows credits the difference back at the posting that takes the usage. Read what was used with `GET /v1/me/usage` (staff: `GetUsage`), the posting's receipt on `ListBalanceTransactions` (`usage`: `through`, its `lines` per period and meter, its running `charges`), or `QueryMetrics`.

**Usage over time.** `GET /v1/me/usage` totals a window by event type, invoker or meter (`group_by`), on the days of `timezone` (any IANA zone; the merchant's `accounting.timezone` when absent). `GET /v1/me/usage/series` answers the same groups per bucket: `interval` is `hour`, `day`, `week` (from Monday) or `month`, and the window widens to whole buckets of the zone, each named by its local start as a UTC instant (`starts_at`), empty ones included. Buckets start at each day's first instant, so a day the clocks change has 23 or 25 hours. A series of more than 1,000 buckets (`billing.MaxUsageBuckets`; a month by hour fits) is `400 too_many_buckets`. Staff read both with `GetUsage` and `GetUsageSeries`. Each item counts at the price it was taken at, failed usage's charge included; where a volume tier's price falls as the period grows, the fall is the `discount` of the report and of its bucket, so amounts less discounts are what posts. History is kept by event type and meter for as long as the deployment runs; it does not keep the invoker, so `group_by=invoker` reads the raw events, kept 90 days, and a window that starts before them is `400 usage_events_expired`.

**Usage billing** follows the merchant's `usage_billing` terms: a merchant with
them turns owed usage and running charges into a usage invoice on the customer's
monthly date, or when debt reaches the credit limit, and charges the default card;
one without has none. No host setting turns it on or off, and
it needs only PostgreSQL: metered prices need the event store, running charges
do not. A
customer spends on credit only with a valid default card and its agreement.
Declined collection follows the renewal retry schedule; `send_invoice` invoices
are never charged.

A **running charge** bills a rate per hour from start to stop: a rented machine, a
reserved seat. The `reference` owns replay. Nothing is written while it runs, and a
stop only records its instant: the accrued amount is computed on read
(`GetBalance`'s `AccruedAmount`, the charge's `charged_amount`) and posts with the
day's usage, after the day ends in the merchant's `accounting.timezone`, or with
an earlier posting; `posted_amount` is what posted.
`GetBalance` answers `AvailableAmount`, the accrual rate and `DepletesAt`, so a
page can count down without reading again. `balance.low` is sent once what the
customer may spend is at or under its line: its own amount (`low_balance_lines`,
or `PUT /v1/me/low-balance-lines/{currency}`), else the merchant's
`balance_notices.low_amounts` for the currency, else none. `balance.depleted`
is always sent at zero capacity, exactly when a running charge brings it there.

| Method | Use it to |
|---|---|
| `SyncLeases` | report usage from a batch job, or a gate's lease |
| `StartRunningCharge`, `StopRunningCharge` | start and stop billing by the hour |
| `GetRunningCharge`, `ListRunningCharges` | what one has charged so far; which are depleted |

```go guide:running-charge
_, err := shop.StartRunningCharge(ctx, billing.StartRunningChargeParams{
	Reference:     "machine-" + machine, // the identity: a retry with the same terms answers the same charge
	CustomerID:    customer,
	Currency:      "USD",
	RatePerHour:   1_200_000, // $1.20 an hour, accrued per second
	MinimumAmount: 1_200_000, // refused (402) unless an hour is covered
})
if err != nil {
	return nil, err
}
stop := func(ctx context.Context) error {
	_, err := shop.StopRunningCharge(ctx, "machine-"+machine, billing.StopRunningChargeParams{})
	return err
}
```

## Events

OpenRails records billing facts in a retained, ordered log. It emails customers
the facts the merchant turns on ([customer messages](#customer-messages)); your
app reads the log for everything else: inboxes, other email, preferences. `ListEvents` (or
`GET /v1/app/events` with `merchant:events:read`) pages it by cursor; OpenRails
keeps no readers or acknowledgments.

```go guide:events
for {
	cursor, err := loadCursor(ctx, db) // "" starts at the oldest retained event
	if err != nil {
		return err
	}
	page, err := shop.ListEvents(ctx, billing.EventListParams{After: cursor, Limit: 100,
		Types: []string{string(billing.HostEventInvoicePaid)}})
	var status *billing.StatusError
	if errors.As(err, &status) && status.Code == billing.CodeEventCursorExpired {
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

Process each page idempotently by event id and save the cursor in the same
transaction as your effects, empty pages included; a reader never skips an
earlier uncommitted fact. The event log keeps 90 days; reading does not extend
it. `410 event_cursor_expired` means the cursor predates
retention: rebuild your state, then start a new cursor. `400 invalid_cursor` is
malformed or another merchant's or filter's cursor; filters are fixed for a
cursor. Cursors are not signed: one edited by hand may answer `410` rather than
`400`. An event id is unique within retention: a transition recorded again
after its first fact was pruned returns under the same id, so keep the ids
you dedupe by for as long as their effects last, not only 90 days.
`EventReader()` adapts the client to the helpers module's
`eventlog.Reader`, so one consumer runs in process and remote.

**Event notices.** Instead of polling on a timer, a merchant's document may name where OpenRails tells your app that its log moved (`event_notices`, [merchant configuration](#merchant-configuration-and-psps)). Each notice is a `POST` signed per [Standard Webhooks](https://www.standardwebhooks.com), whose body names the merchant and the log's position, never an event: `{"type": "event_log.updated", "data": {"merchant_id": "…", "position": 42}}`. Verify it with `openrails.VerifyEventNotice(r.Header, body, secret)`, answer `2xx`, then run the loop above from your cursor. Facts committed before a notice is sent, or while it is being sent, are told by one notice of the newest position (a follow-up waits a second); a failed delivery is retried for about a day, with backoff capped at an hour, each attempt naming the position then (one position keeps its `webhook-id`). Notices may repeat or arrive out of order, and one may be lost when its retries run out, so read on start and now and then as well. A merchant whose writes are readonly (a copied or restored book not yet armed) sends none: its notice waits and, once writes return, tells the latest position.

The envelope: `id`, `merchant_id`, `source`, `type`, `version`, `occurred_at`,
`recorded_at`, `subject` and `data`, money as decimal strings. Host events are
the `billing.HostEventType` constants: `checkout.session.completed`, `checkout.session.expired`, `invoice.paid`, `invoice.voided`,
`invoice.payment_failed`, `mandate.revoked`, `delinquency.*`, `balance.low`,
`balance.depleted`, `product.entitlements_changed`, `destructive.hold_opened`
and `destructive.hold_cleared`, among others. Customer notices
(`ntf_` ids) carry the recipient: match its `account_issuer` as well as the UUID.
In `data`, `customer_id` and `account_id` are bare UUIDs while object ids carry
their prefix (`in_`, `cs_`, `pay_`, `sub_`, `prod_`, `mdt_`); an invoice event names
the invoice's number `number`, a customer notice `invoice_number`.

- `subscription_canceled` is renewal stopped with access remaining;
  `premium_ended` with `data.access_ended: true` is access closed.
- `payment_method_failed`, `payment_method_update_required`,
  `payment_authentication_required` and `invoice_collection_stopped` carry the
  retry decision and a `recovery_action` you map to a page. Re-read before
  acting.
- `MerchantProfile.NotificationURL(type)` picks the profile URL for a notice.
- `notice_updated` and `notice_resolved` change a customer's account-inbox notice: an ongoing one's new content (a declined retry's `retries_left`) and its resolution, naming it by `notice_kind` and its `subscription_id` or `invoice_id`. Neither sends an email.
- Selected notices go to the merchant's inbox: embedded, `Deps.Notifications` ([embedded.md](embedded.md#account-inbox)); otherwise where its document's `notifications` names.

## Customer messages

OpenRails emails customers their receipts, payment problems, cancellation
confirmations and price-change notices; the merchant's `messages` document turns
each event type on or off and replaces its template
([guide](guide.md#customer-messages)).

| Method | Use it to |
|---|---|
| `PreviewMessage` | render an event type's message, or a candidate template, over sample data and the merchant's profile; nothing is saved (`merchant:config:read`) |
| `CreateTestMessage` | send that rendering to the merchant's `alert_email`, the only address a test goes to, ten an hour (`merchant:config:manage`) |
| `ListCustomerMessages` | read a customer's delivery log, newest first: event, status, attempts, last error, recipient; no body (`merchant:customer:read`) |

```go guide:messages-check
candidate := &billing.MessageTemplate{
	Subject: "Your {{.Merchant.Name}} receipt",
	Text:    "You paid {{.Event.Amount}} for {{.Event.ProductName}}.",
}
preview, err := shop.PreviewMessage(ctx, billing.PreviewMessageParams{EventType: "one_off_purchase_completed", Template: candidate})
if err != nil {
	return err // 400 message_template_invalid names what does not render
}
_ = preview.Subject
if _, err := shop.CreateTestMessage(ctx, billing.CreateTestMessageParams{EventType: "one_off_purchase_completed", Template: candidate}); err != nil {
	return err // sent to alert_email only, ten an hour
}
log, err := shop.ListCustomerMessages(ctx, customer, billing.CustomerMessageListParams{})
if err != nil {
	return err
}
for _, m := range log.Items { // newest first; no body
	_, _, _ = m.EventType, m.Status, m.LastError
}
return nil
```

## Imports and archives

| Method | Use it to |
|---|---|
| `CreatePSPImport` | pull a PSP's customers, cards, subscriptions and charges, read-only, into staging |
| `ListPSPImports`, `GetPSPImport`, `ListPSPImportRecords`, `ListPSPImportPlans` | follow it, review the staged records and the plans they name |
| `LinkPSPImport` | link records to customers (and set a CCBill subscription's price) |
| `UpdatePSPImport`, `ApplyPSPImport`, `DeletePSPImport` | change its rules, land the linked records (a person or the in-process host), or discard it |
| `ListProviderCatalog` | a PSP's own prices, read from the provider on each call |
| `ListProviderReads`, `CreateProviderRead` | how far each PSP is read at its provider; read named subscriptions, customers or a window of transactions now |
| `ImportBilling` | post a legacy book as facts at one `AsOf`; a re-post reports `skipped` |
| `PreviewBillingImport` | report what `ImportBilling` would do with a book, writing nothing |
| `ExportBillingArchive`, `ImportBillingArchive` | move one merchant's billing to another database |

A **PSP import** needs only the PSP's credentials: the provider is the source of truth. Its differences from what OpenRails holds become proposals. It brings ended subscriptions as well as live ones: each lands canceled at the provider's own dates (Stripe's `ended_at`, CCBill's expire date) with its charges, and nothing is canceled at the provider. A CCBill import reads members who left only as far back as its `history_since`. A paused NMI schedule or Stripe subscription lands live, paid through its next billing date: the provider may resume it, and a read of it decides. NMI lists no deleted schedule: one is inferred from its recurring sales on a vault NMI lists no schedule on (`rail_subscription_id` `inferred:` and its first sale), a declined month inside the run, ended with its start and end unknown (bounded by its first and last sale, so it adds no MRR), when one provider price matches their amount and cadence; otherwise its sales land as historical payments. An end no provider dates is, once read, its last evidence: its last charge, its cancel decision, else its start. Everything an import lands adds MRR from its own start to its end, never at the import's instant; a subscription that paid for nothing adds none. A **billing import** is for a book only your legacy system has: hand over facts (who, which price, the provider's subscription id, paid-through evidence, ends, vault references), not classifications, and never invent one your system does not hold. An end's `reason` is `unknown` and its `canceled_at` omitted when your system did not record them; a paid-through no declared payment of its cycle covers is a claim the provider's read confirms or corrects; a charge known only by its id goes in `transaction_refs`, read from NMI, with the schedule your system recorded it on when it holds one (`rail_subscription_id`). An end whose date your system did not record omits `at` (it grants nothing, and once read it ends at its last evidence; NMI records no end of a deleted schedule). A sale line whose price your system did not record names its `product` instead. A price your system does not hold is omitted, with the `product` the subscription grants (it lands `unverified`, adds no MRR, and takes its price from NMI's plan or a later book); a start it does not hold is omitted (a read dates it: NMI's start date, else the earliest evidence OpenRails holds); a sale whose amount it does not hold omits `amount` and every line's `unit_amount` (its access is granted, no money is recorded until a later book states it). OpenRails derives status and access, an evidence-starved subscription lands `unverified` with access kept, and missed periods are never back-billed. Imported members are entitled when the call returns. Provider schedules keep billing at the provider after the cutover. Once the rows a process has landed since its last analyze reach a thousand, and as many as it landed before, the book that brings them runs `ANALYZE` on the tables books fill before it answers, so a new merchant's lookups use their indexes while autovacuum catches up.

An **archive** is one merchant's portable copy, ledger and access included and
the event log excluded. Every writer must be stopped first; the source stays
readonly afterwards and the import lands readonly, rebills held, until an
operator turns them on ([standalone.md](standalone.md#backup-and-restore)).

```go guide:export-archive
f, err := os.Create(path) // a JSON Lines stream; every writer must be stopped first
if err != nil {
	return err
}
if err := shop.ExportBillingArchive(ctx, f); err != nil {
	_ = f.Close()
	return err
}
return f.Close()
```

## Proposals and findings

A finding is a divergence OpenRails detected: `pull.*` (a local mirror against the provider), `derive.*`, `life.*` (a record against its clock), `consistency.*`, `import.*` (a record a book landed that a read cannot settle or that the book contradicts). A `pull.*` finding with a change is a proposal: approving it applies that change. Findings need merchant configuration authority. Approving a finding whose recommendation refunds, cancels, or grants or revokes a product, or a proposal whose change refunds, revokes, cancels, collects a renewal or corrects a subscription's price or terms, also needs `merchant:customer:manage`, as that action's own route does, and spends that route's operation limit once per request, however many changes it carries; a proposal that only records what the provider already did and billed needs the configuration alone.

| Method | Use it to |
|---|---|
| `ListFindings`, `GetFinding`, `ResolveFinding` | the queue; resolve one by hand |
| `ListFindingSubjects` | the records a finding's cause affects |
| `GetFindingSummary` | what the bell counts: open issues needing a person |
| `AcknowledgeFindings`, `SnoozeFindings` | quiet up to 100 open findings until one opens again, or until a time |
| `ListProposals` | proposals by PSP, change kind or source |
| `ApproveProposals`, `DismissProposals` | apply or dismiss up to 100, each by a person or the in-process host; approving takes `idempotencyKey`, dismissing needs notes |

```go guide:proposals
page, err := shop.ListProposals(ctx, billing.ProposalListParams{PSPID: psp})
if err != nil {
	return err
}
ids := make([]billing.FindingID, 0, len(page.Items))
for _, p := range page.Items {
	ids = append(ids, p.ID) // each carries its Change: what applying it does
}
_, err = shop.ApproveProposals(ctx, key, billing.ApproveProposalsParams{IDs: ids, Notes: "reviewed"})
return err
```

Payment health findings stay open while their condition holds:
`life.payments.new_card_decline_spike`, `life.payments.rebill_failure_spike`,
`life.payments.system_errors`, `life.decline.unmapped` and `life.webhooks.silent`.
A proposal whose basis moved is superseded; one that ends access waits for the
merchant's destructive actions to be armed ([standalone.md](standalone.md#merchant-controls)).

`CancelProviderIntents` cancels the merchant's queued provider operations that never ran: those its `IDs`, `Type` and `OriginReason` name together, pending or waiting to retry. Each becomes `superseded`, its reason naming who and why; one in flight, unknown or past its submission is left and returned in `Skipped`. `DryRun` reports what it would cancel. Only a person, or the in-process host, cancels ([standalone.md](standalone.md#provider-intents)).

## Forecast and pending actions

`GetForecast` is everything OpenRails would do for the merchant at `At` (now by default) were its writes `full`, its rebills released and its destructive actions armed, computed from its current data without writing anything: each charge (customer, subscription, amount, card, PSP, why, when), end, provider write, customer message and change, with `Held` saying what would still stop it and `Blockers` the controls that hold it now, and `Totals` per category and currency. `ListPendingActions` pages the provider operations that have not run, each with its blockers.

`ApprovePendingActions` makes waiting system operations the approver's requests, each naming who approved it and why (`ApprovedBy`, `ApprovalReason`): under `limited` writes each runs at once, held rebills no longer hold it, `readonly` still does, and destructive arming still holds a destructive one. `DenyPendingActions` cancels operations that never reached their provider, as `CancelProviderIntents` does. Each names 1 to 100 `IDs`, or a `Filter` with `Expect`, the number it decides; `DryRun` reports that number and changes nothing. Both also take 1 to 100 `Proposals`: approved as `ApproveProposals` approves them, or dismissed with the reason, each outcome in the answer's `Proposals`. Both need `merchant:pending-actions:manage` and a person, or the in-process host; reading needs `merchant:pending-actions:read` ([standalone.md](standalone.md#forecast-and-pending-actions)).


## Metrics

| Method | Use it to |
|---|---|
| `GetMetricsSchema` | the measures, dimensions and grains a query may name, with each measure's group (`business` or `ops`), direction and thresholds |
| `QueryMetrics` | cash, payment, recurring revenue, retention, renewal, usage and ops measures, grouped and bucketed |
| `QueryMetricsBatch` | a page's queries in one request, each answered as soon as it is computed, the page's currency settled first and applied where a query's measures take one |
| `GetRevenueReport` | an accounting month's revenue per currency and product: recognised revenue by account, deferred revenue and unspent credit as it opened and closed, credits sold, breakage and what is owed; a past month reads the same every time |
| `ListDisputePrograms` | each card PSP's standing in the dispute monitoring programs (Visa VAMP, Mastercard's excessive chargeback and fraud programs, Stripe's guidance, the PSP's `dispute_ratio_limit`) for a month: ratio so far, projected, level and thresholds |
| `GetDashboard`, `SetDashboard` | the console dashboard's saved layout, or the health overview built for the merchant's profile |

```go guide:metrics
return shop.QueryMetrics(ctx, billing.QueryMetricsParams{
	Measures: []string{"cash", "mrr"},
	By:       []string{"time"},
	Grain:    "month",
	Range:    &billing.MetricsRange{Last: "12m"},
})
```

A fact is one measure split by its outcome or kind: `cash` by `cash_kind`, `payments` by `payment_kind`, `attempts`, `purchases` and `rebills` by `outcome`, `mrr_movements` and `subscriber_movements` by `movement`; rates such as `refund_rate` and `rebill_rate` divide its slices. Recurring measures (`mrr`, `cmrr`, `subscribers`, `subscriber_churn_rate`, `nrr`, `grr`, `cohort_retention`, `arpa`, `ltv`, `scheduled_mrr`) are computed from the MRR log when read; `cmrr` is MRR less the cancels and downgrades already scheduled, as known at each point; `expected_renewal_revenue` is `renewals_due` (the renewals due in the range, with `range.next`) × (1 − `expected_cancel_rate`) × `expected_rebill_rate`, the two rates over the three months before the range, each such column naming them as its `period`; `subscriber_churn_rate` is the period's own churn as a monthly rate at any grain, `ltv` divides ARPA by the monthly churn of the trailing three months, NRR and GRR read monthly with grain `month`, `subscribers` without a currency counts each customer once, and `scheduled_mrr` looks ahead with `range.next` (`{"next": "12w"}`). `grain: "auto"` picks day, week or month from the range, and `compare` is `previous_period` or `previous_year`. Money is split by currency unless one is named.

Every result carries each PSP's known-through (`Freshness`): where a PSP cannot be read, OpenRails' record of it ends there, and the result says so instead of reading the gap as churn. A figure or a series point summing several PSPs is known only through the earliest known-through of the stale PSPs holding records in the range that it sums (under the `psp` and `rail` filters, and its row's own `psp` or `rail`); a PSP with none there does not hold it back. A series reads null past it, never zero nor carried forward; a figure with no time is its last known value, read at it, and `KnownThrough` dates the result. Any range may be asked for. A stale PSP with no known-through leaves what it sums unknown throughout. A renewal due in the gap counts in no rebill measure, and each PSP's `Awaiting` holds the subscriptions and MRR waiting on it, which at-risk MRR never counts.

An unknown measure or a bad combination is a `400` naming what is wrong and what is allowed, so a caller (an agent included) can correct itself.

## Alerts

A finding that needs review goes, at medium severity and higher, to the merchant's alert webhooks, at high and critical also to `alert_email`, once per episode unless the severity rises; a low one stays in the console. Findings that are one record each (proposals) alert once per type and PSP while one stays open, and again for a graver one. A destructive hold goes to both. Each destination retries on its own; a webhook retry carries the same `Idempotency-Key`. A destination that cannot take alerts (no email sender, a refused webhook URL), or that fails for two days, raises `life.alerts.undeliverable`; its alerts wait and are sent once it is fixed.

| Method | Use it to |
|---|---|
| `ListAlertWebhooks`, `CreateAlertWebhook`, `UpdateAlertWebhook`, `DeleteAlertWebhook` | manage destinations (writes need Vault): `generic` JSON, `discord` or `slack`; a URL is write-only and a new URL keeps the webhook's identity |

```go guide:alert-webhook
_, err := shop.CreateAlertWebhook(ctx, billing.CreateAlertWebhookParams{
	Name:   "ops",
	URL:    url, // write-only: reads show only its host
	Format: billing.AlertWebhookSlack,
})
return err
```

## Destructive holds

Every destructive action, whoever asks, spends one unit per item it affects against one breaker: refunds, cancellations (a customer's own included), card removals, access and credit revocations, write-offs, substantive catalog or configuration changes and irreversible provider writes, the in-process host's own calls included. Its quotas are per rolling hour and day, per merchant and per deployment, and grow with active customers ([quotas](standalone.md#destructive-action-breaker)). Past one the action is denied `429` with `Retry-After` and the scope trips (a **hold**): staff are alerted, new destructive actions in the scope are refused and queued irreversible provider writes held, for 24 hours from the trip, or until a person resets it sooner. An admitted action that never starts stops counting after 15 minutes. SCIM contact erasures keep their own per-merchant budget and hold ([contacts](#customers)).

| Method | Use it to |
|---|---|
| `ListDestructiveHolds` | the merchant's trips and erasure holds, and the deployment's open trip wherever it opened; an open trip's `EndsAt` is a day after it tripped; an erasure hold's is nil, until a person clears it |
| `ClearDestructiveHold` | reset a trip after review, with a reason: a merchant trip with `merchant:config:manage`, a deployment trip with `root:admin-rate-limits:unlock` |
| `ClearErasureHold` | clear the merchant's contact-erasure hold, with `merchant:provisioning:manage` alone |

```go guide:destructive-holds
page, err := reviewer.ListDestructiveHolds(ctx, billing.DestructiveHoldListParams{})
if err != nil {
	return err
}
for _, hold := range page.Items {
	_, err := reviewer.ClearDestructiveHold(ctx, hold.ID, billing.ClearDestructiveHoldParams{
		Reason: "credential revoked; pending effects reviewed",
	})
	if err != nil {
		return err
	}
}
return nil
```

Clearing needs merchant configuration authority plus
`root:admin-rate-limits:unlock` (`billing.RootAdminRateLimitsUnlock`), from a
person acting in person who is not the one held; in process, a handle made with
`ActingFor` for that person. Hosts receive `destructive.hold_opened` and
`destructive.hold_cleared`.

## Errors

An unsuccessful request is a `*billing.StatusError`: the HTTP `Status`, the `RetryAfter` header and the envelope's `ErrorDetails` (`Type`, `Code`, `Message`, `Param`, `Metadata`, `RequestID`, and on a decline the `Invoice` left open). Every code is registered once with its status and type (`billing.ErrorCodes()`, [error-codes.md](api/error-codes.md)). Each code is a `billing.ErrorCode` constant (`billing.CodeCardDeclined`, …), and `billing.ErrorCodeFrom(err)` reads it from a `StatusError` or an in-process refusal; `billing.LookupErrorCode` returns its `ErrorCodeInfo`. Classify by `errors.Is` and the code, never the message: comparing strings, or an interface declaring `ErrorCode() string`, does not match. The wire carries the same string. The client validates nothing the server checks: a bad request is the server's `400 invalid_param`.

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

- A transport failure is not proof the request was rejected: it may have
  committed. Retry a financial operation with the same idempotency key and terms;
  the client never retries one for you. `errors.Is(err, billing.ErrUnreachable)`
  matches a lost response and any 5xx; `errors.As` tells them apart.
- A provider's refusal is `402` with `billing.ErrPaymentRefused`: `card_declined`
  with `metadata.decline_reason` (`billing.DeclineReasonFrom`) and the
  buyer-facing failure (`billing.PaymentFailureFrom`), or `payment_method_stale`.
  `payment_provider_rejected` (502) is a gateway or configuration problem another
  card will not fix. `409 payment_duplicate_refused` asks you to wait a few
  minutes.
- `insufficient_credits` (402) is the balance denial; other 402s are not.
  `idempotency_key_reused` (422) is a key resent with other terms.
- `403 merchant_unresolved` is a valid credential bound to no live merchant: fix
  the credential. `401 credential_expired`: get a new token, retry once.
  `403 captcha_required`: solve and send `X-Captcha-Token`.
- `409 idempotency_key_in_use`, `payment_in_progress`: the original is still
  running. `provider_outcome_unknown`: read before retrying.
- `409 event_store_required` (`billing.ErrEventStoreRequired`): the deployment has no event store, so usage reporting, the gate and metered prices are off ([usage](#usage-and-running-charges)); `param` and `metadata.paths` name what a refused document or setting declared. Retrying does not help.
- `429` with `Retry-After`: by default the customer routes allow 10 purchases, 20 subscription writes and 40 payment-method writes a minute; never retry purchases in a loop. `429 card_attempts_blocked`: too many recent declines.

## Idempotency

A route that can move money or grant something takes a key, and its method takes it as `idempotencyKey` after `ctx`: `CreateInvoice`, `ChangeSubscription`, `RefundPayment`, `CreateProductAccess`, `ApproveProposals`; `GetInvoiceCollection` reads the collection it made. The same key and terms recover the operation; other terms are `422 idempotency_key_reused`. Make the key when the person decides, store it with what it is for, and reuse it until the operation resolves. Other operations own their replay by a durable id instead: running charges by `Reference`, credit grants by customer and `SourceID`, external payments by `TransactionID`, lease usage by lease and item number, limit resets by `SourceID`. There is no response cache.

## Pagination

Every `List*` method returns a `*billing.ListPage[T]`: `Items` and `Next`, empty on the last page. Pass `Next` back as `PageRequest.Cursor`; `Limit` is 1–500 (default 50). There is no offset or total. Merchant lists of records take `IDs` (1–100) in place of a page. A `PSP` filter (`ListPSPImports`, `ListProviderCatalog`) takes a PSP's id (`psp_…`) or key; a `PSPID` filter takes the id. `ListEvents` is the exception: its own cursor and `HasMore`.

## Caching

A handle serves catalog and configuration reads from memory and refreshes them in
the background, serving the last good answer while refreshes fail; customer and
money reads always go to the server.

| Read | Embedded | Remote |
|---|---|---|
| `ReadCatalog` (products, prices), `ReadMeters` (meters, limits) | 1 m, stale ≤ 10 m | 10 m, stale ≤ 1 h |
| `ReadPublicConfig` | live | 10 m, stale ≤ 1 h |
| `ReadMerchantConfiguration` | live | 30 s, stale ≤ 10 m |

A handle's own write, and any change the embedded engine commits, drops the cache
at once; another replica's shows within its refresh interval. Override with
`Config.ReadCache` or `RemoteOptions.ReadCache` (a zero `ReadPolicy` reads live),
or read through `Uncached()`.

**Entitlement checks.** A remote handle with an API key caches `CheckEntitlements` answers for allowed keys only, never a denial: a check is answered from the cache only when every key is allowed there, so a newly bought key shows at once. A revocation or seat change can take up to `MaxAge` (2 minutes, `DefaultEntitlementCheckMaxAge`), and an allowed answer also expires at its next scheduled change, such as a rental's end. `Uncached().CheckEntitlements` always asks and drops the keys it finds denied. `EntitlementCheckCacheOptions.Redis`, your own client, shares entries between replicas with the same endpoint, merchant, credential and `MaxAge`; `Disabled` turns the cache off. Prefix and historical checks always ask.

## Without the Go client

Any stack calls the same HTTP API. Every route, with its permission, request and
response, is in [routes.md](api/routes.md); every error code in
[error-codes.md](api/error-codes.md); the schemas in
[`api/openapi.json`](../api/openapi.json).

| Path | Base URL | Backend credential |
|---|---|---|
| Embedded | your mount plus `/v1`, e.g. `https://shop.example/billing/v1` | whatever your `Routes.Auth` admits |
| Standalone | the server's origin plus `/v1` | `Authorization: Bearer` with your issuer's token or a merchant API key |
| SaaS | the console's **API URL** plus `/v1` | `Authorization: Bearer <API key>` |

```sh
curl --fail-with-body -X POST "$OPENRAILS_API_URL/v1/app/invoices" \
  -H "Authorization: Bearer $OPENRAILS_API_KEY" -H "Idempotency-Key: $CART_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"customer_id":"4d1c5f2e-…","lines":[{"price_id":"course-101:purchase:v1"}],
       "pay_url":{"success_url":"https://shop.example/thanks?invoice={INVOICE_ID}"}}'
curl --fail-with-body "$OPENRAILS_API_URL/v1/app/events?type=invoice.paid&after=$CURSOR" \
  -H "Authorization: Bearer $OPENRAILS_API_KEY"
curl --fail-with-body -X POST "$OPENRAILS_API_URL/v1/app/entitlements/check" \
  -H "Authorization: Bearer $OPENRAILS_API_KEY" -H 'Content-Type: application/json' \
  -d '{"customer_id":"4d1c5f2e-…","entitlements":["course:101"]}'
```

- **Merchant binding.** A request acts on the merchant its credential is bound
  to; nothing in the request selects one. Answers carry
  `OpenRails-Bound-Merchant`; send `OpenRails-Expected-Merchant: <uuid>` to refuse
  any other before the operation (`412 merchant_mismatch`).
- **Bodies.** JSON with only declared fields: an unknown field is
  `400 unknown_field`, a malformed query `400 invalid_query`, a body over 1 MiB
  `413 request_body_too_large`.
- **Lists** are `{"data": [...], "next_cursor": "..."}`; pass the cursor back as
  `?cursor=`, `null` on the last page. `?limit=` 1–500.
- **Money** is a decimal string of the currency's native units named `amount`
  beside a `currency` (`{"amount": "9990000", "currency": "USD"}`); a numeric
  amount is refused. Parse with `BigInt` or an exact decimal. `GET /v1/config`'s
  `currencies` gives each scale; a merchant's own units are in `GET /v1/me/config`'s `currencies`.
- **Ids** are prefixed text accepted only in their own spelling (`prod_`, `sub_`,
  `pay_`, `pm_`, `in_`, `psp_`, `pin_`, `lse_`, …); customers and merchants are
  UUIDs; a price id is URL-encoded as a path segment.
- **Times** are RFC 3339 UTC; absent values are `null`, empty lists `[]`.
  `DELETE` answers `204`.
- **Idempotency.** Routes marked `Idempotency-Key` in routes.md read the header.
- **Customer routes** (`/v1/me`) take the customer's own credential: embedded,
  your app's sign-in; otherwise an `openrails:self` token. Browser routes answer
  any origin without credentials (`Access-Control-Allow-Origin: *`); staff routes
  send no CORS headers.
- **Errors** are `{"error": {"type", "code", "message", "param", "metadata", "request_id"}}` ([errors](#errors)).
