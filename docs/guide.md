# OpenRails integration guide

OpenRails is a billing engine you add to an existing application. It holds a merchant's catalog, invoices, subscriptions, prepaid balances and metered usage, collects through NMI, Stripe, CCBill or Solana, emails customers their receipts and billing notices ([customer messages](#customer-messages)), and answers what each customer may access. Your app keeps its users and sign-in; a customer is your user's id.

## Choose a path

| Path | Billing runs | Your backend calls it with | Guide |
|---|---|---|---|
| Embedded | in your Go server's process, on your PostgreSQL | the in-process `*openrails.Client` | [Embedded](embedded.md) |
| Standalone | as the `openrails` server you host | the same `*openrails.Client` over HTTP, with your issuer's tokens or an API key | [Standalone](standalone.md) |
| SaaS | on the hosted platform | the same `*openrails.Client` over HTTP, with a console API key | [Client: credentials](client.md#credentials) |
| HTTP only | any of the three | JSON over HTTP from any language | [Without the Go client](client.md#without-the-go-client) |

Usage arrives as events, in the shape Stripe meters and OpenMeter take: [sending usage events](usage-events.md).

Your customers never sign in to OpenRails; who presents which credential, in each path, is [authentication](authentication.md).

Every path serves the same HTTP API and the same browser SDK,
[`@openrails/billing-ui`](../web/billing-ui/README.md). The [client guide](client.md)
covers everything the client does; the rest of this page is the shortest
working integration, embedded, as [`examples/embedded`](../examples/embedded) runs it.

## A minimal integration

**1. Install.** OpenRails needs PostgreSQL 18 or newer; it creates and migrates
its own schemas (`billing` and `billing_river`) through your pool.

```sh
go get github.com/open-rails/openrails@latest
```

**2. Declare the merchant and one PSP.** A merchant is the seller; a PSP is its
account on a payment rail. Start with the PSP's non-live environment and keep
the file out of version control. Per-rail fields:
[merchant configuration and PSPs](client.md#merchant-configuration-and-psps).

```yaml guide:merchant
slug: onlydemo # your merchant's name: lowercase letters, digits and hyphens
display_name: OnlyDemo
psps:
  nmi-main: # your name for this account; any key you like
    rail: nmi # the gateway kind: nmi, stripe, ccbill or solana
    environment: sandbox # live (real money; the default), test (an NMI account in test mode) or sandbox (a sandbox.nmi.com account)
    gateway_id: "000000" # the NMI dashboard's Gateway ID
    tokenization_key: your-public-tokenization-key # the browser's card fields use it
    secrets:
      security_key: your-private-security-key
      webhook_signing_secret: your-webhook-signing-key
```

Build the engine from it, on your pool, and take the merchant's handle:

```go guide:embedded-new
// You, the seller, and your payment processor accounts (PSPs), declared in
// merchant.yaml. It carries PSP credentials: keep it out of version control.
raw, err := os.ReadFile("merchant.yaml")
if err != nil {
	return nil, nil, err
}
merchant, ignored, err := embedded.ParseMerchantDocument(raw)
if err != nil {
	return nil, nil, err // a field that looks like a typo refuses the file
}
for _, field := range ignored {
	log.Printf("merchant.yaml: ignoring a field OpenRails does not read: %s", field)
}

cfg := embedded.Config{
	Database: billing.DatabaseConfig{Schema: "billing"}, // the Postgres schema OpenRails' tables go in
	Merchants: []billing.MerchantDeclaration{{
		MerchantDocument: merchant,
		Issuer:           issuer, // your users, signed in at your AuthKit, are this merchant's customers and staff
	}},
}

// Build the billing engine; it creates or upgrades its own tables. It has no logins
// of its own: your auth guards its routes when you mount them.
bill, err := embedded.New(ctx, cfg, embedded.Deps{
	Postgres: db,            // the same pool your app uses
	UserInfo: ak.UserInfo(), // AuthKit's user lookup: each answer is the user's current email, name and username
})
if err != nil {
	return nil, nil, err
}
// Your merchant's handle: the Go client your own code calls, in process.
id, err := bill.DeclaredMerchant(merchant.Slug)
if err != nil {
	_ = bill.Close(context.WithoutCancel(ctx))
	return nil, nil, err
}
shop, err := bill.Merchant(id)
if err != nil {
	_ = bill.Close(context.WithoutCancel(ctx))
	return nil, nil, err
}
```

**3. Mount the routes with your auth.** `Routes.Auth` says who a request is;
OpenRails decides what it may do. Public, customer (`/v1/me`) and webhook
routes always mount; staff groups mount only when `RouteGroups` turns them on,
and their roles hold `billing.Permissions()` ([auth](embedded.md#auth)).

```go guide:embedded-mount
// Billing. Public, customer (/me) and webhook routes are always mounted.
err = openrailsgin.Mount(r, bill, embedded.Routes{
	Auth:        ak.Authenticator(), // says who a request is; OpenRails decides what to admit
	Prefix:      "/billing",         // the API is served at /billing/v1/*
	RouteGroups: embedded.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Metrics: true},
})
if err != nil {
	return err
}
```

Then `bill.Start(ctx)` runs the workers: renewals, retries and provider operations.
Point the PSP's webhooks at `/billing/v1/webhooks/{rail}/{account_id}` on your
server. Starting OpenRails never changes the catalog.

**4. Apply a catalog.** Products grant entitlements, plain strings your app gives
meaning to; prices are their terms. Amounts are written `4.99 USD` in catalog
documents, carried on the API as major-unit decimal strings (`"4.99"`), and
stored internally as integer native units (micros for USD).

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

Applying is an operator step, like a deploy: run your app's own command, which prints what changed. The file is the catalog: each object it declares is made to match it, a product or price it drops is archived, and applying it again changes nothing. An object that fails is named and the command fails; the rest applied.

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

**5. Sell with billing-ui.** The browser never reads the catalog: your server
puts the products it sells, priced as a buyer sees them, in its own page.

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

The page sells them signed in as the customer, with the PSP's own card fields:

```tsx
const billing = createBillingClient({ baseUrl: "/billing/v1", fetch: auth.authFetch })

<BillingProvider client={billing}>
  <ProductList products={products} signedIn={signedIn}
    onSignInRequired={openSignIn} onPaid={() => navigate("/courses/css-101")} />
</BillingProvider>
```

`onPaid` is a hint for the page. Grant access from what OpenRails holds: an
entitlement check (below) or the `invoice.paid` event
([events](client.md#events)), never the browser's word.

**6. Gate access.** Ask OpenRails which keys the signed-in user holds, in one
call per page, where you serve the protected feature:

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

Never infer access from a subscription's status: a canceled subscription keeps
its paid access, and the keys follow the product's current entitlements.

**7. Go live.**

- Buy once in the PSP's sandbox: the invoice completes, the check answers `true`,
  and a refund or cancel behaves as you expect.
- Declare the live PSP (`environment` omitted means real money) and register its
  webhook URL and signing secret; OpenRails checks the credentials before arming it.
- A merchant writes to its providers unless its controls hold it (`openrails merchant writes`, [merchant controls](standalone.md#merchant-controls)).
- Register `Ready` and `Probes()` with your supervisor ([embedded](embedded.md#health)).

## Customer messages

OpenRails tells customers about their billing. Each notice is a notification [event](client.md#events) whose type is on; its job is queued with the fact, so a replayed fact is told once. OpenRails hands it to the merchant's one publisher, which takes it where the customer's issuer says:

- **An endpoint** the merchant document names (`notifications`, below), for the customer's issuer or by default: User Intelligence in the merchant's own application, posted signed batches. It decides how the customer hears: an inbox entry, an email or an SMS.
- **Your publisher**, embedded: `Deps.Notifications` publishes to your own User Intelligence in process — either a full inbox (`inbox.New`) or direct email (`inbox.NewDirectEmail`) ([embedded](embedded.md#customer-notices)) — for the customers it addresses. On the standalone server, setting `email_smtp` wires `inbox.NewDirectEmail` automatically for any merchant without a document endpoint.

OpenRails keeps no record of what it told.

**On by default:** receipts (`one_off_purchase_completed`, `subscription_started`, `refund_completed`), payment problems (`payment_method_failed`, `payment_method_update_required`, `payment_authentication_required`), the cancellation confirmations (`subscription_canceled`; `subscription_ended` when the customer, staff or failed payments ended it, or when access ended; `invoice_collection_stopped`), the annual renewal reminder (`subscription_renewal_upcoming` for annual-or-longer terms, 30 days ahead; shorter terms opt in via `events.subscription_renewal_upcoming`), the price-change notice (`subscription_reprice_scheduled`) and the access-renewal notices (`access_renewal_required` and its automatic 48-hour `access_renewal_reminder`). Every other notification type has an English message and is off. A declined checkout, the failure that ended a subscription and a refund the provider reports more than seven days late send none.

Nothing is emailed about money on a test or sandbox PSP: a publishing destination receives such a notice marked `livemode: false`, as its PSP was when the fact was recorded, and skips outbound email. Nothing is told of a one-time fact while the merchant's provider writes are readonly (nor later, once they change), and nothing is emailed to a customer without an address. Outbound delivery policy — holding messages in User Intelligence's outbox while `writes = readonly`, transactional rate caps (the standalone server caps at 6 transactional emails per 24 hours per customer), retries with backoff, permanent recipient refusals, and dropping queued mail past its max queue age (72 hours on the standalone server) — is owned by User Intelligence's outbox.

Each notice is a `message.Message`: category `openrails.<event type>`, a title, plain-text body, fields and one link, in English; the sender lays it out. Every field has a stable key, and facts the default layout does not print arrive as data fields, so a sender can render its own branded template from the category and keys ([keys by category](architecture/customer-messages.md)). Published, it is a `helpers/notify` publication: kind `openrails.<event type>`, data the message without its recipient or a greeting and with the merchant's slug as its `brand`, addressed to the customer ID, its id starting with the merchant's ID; the receiver greets the customer from its own contacts. A payment problem or lost access is published as state under its subscription's or invoice's key, updated as retries fail and withdrawn when it clears. A publishing destination that fails is called by one notice at a time, at most hourly, each in turn, until it takes one, and its other notices wait for that call, then go; an endpoint failing for a day raises `notices.endpoint`, a misconfigured one (refusing OpenRails' signature or producer, a blocked address, an invalid entry) at once. Changing the endpoint's configuration or resolving the incident tries them all at once. One that refuses a notice raises `notices.refused`. Pre-launch adopters rebuild their notification schema: notices published before this carry other ids and data. Pin a User Intelligence build that sends no `livemode: false` notice before taking OpenRails 0.289. While the merchant's writes are readonly, one-time notices are not told; ongoing notices and withdrawals are published to the destination, where User Intelligence holds outbound sends under `outbox.DeliveryModeHold` without sending them automatically when writes rise, so operators can inspect, release, or discard them explicitly ([held customer mail](standalone.md#held-customer-mail)).

`from_email` is checked for syntax only and becomes the From of the deployment's mail account: set it to an address that account may send for (SPF, DKIM), and let only people trusted to send as it edit it. No message sets Reply-To, so replies go to the From address.

**The `messages` document** turns types on or off, configures reminder lead times (`lead_days` on `subscription_renewal_upcoming`, 1–60 days) and sets an optional merchant `default_locale` (BCP-47 tag; each notice carries the customer's observed checkout language, else `default_locale`, else `en`). It sits beside the merchant document (`MerchantDocument.Messages`; in Vault, `<scope_prefix>/merchants/<merchant-id>/messages`):

```yaml guide:messages
messages:
  events:
    subscription_renewed:
      enabled: true # on: renewals send their message
    one_off_purchase_completed:
      enabled: false # off: you send receipts yourself
```

A document naming an event type no message is about is not served (the previous one keeps serving), and a `config.invalid` incident names it.

## Where next

- [Embedded](embedded.md): `Config` and `Deps`, River, several instances,
  routes and auth, the checkout page, transactions with your own rows.
- [Standalone](standalone.md): hosting the server: configuration, Helm, Vault,
  trust, upgrades, backups, monitoring and every operator command.
- [Authentication](authentication.md): who signs in, and with what, as a customer, a backend or staff, in each path.
- [Client](client.md): every method by capability (catalog, checkout,
  subscriptions, credits, allowances and the Gate, events, imports), SaaS and
  customer credentials, errors, idempotency, and the HTTP API without Go.
- Generated references: [routes](api/routes.md), [error codes](api/error-codes.md),
  [`api/openapi.json`](../api/openapi.json).
- Runnable examples: [`examples/`](../examples/README.md).
- [Architecture](architecture/README.md): how each system works and keeps its guarantees, for people changing or reviewing OpenRails.
