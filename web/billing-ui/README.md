# @openrails/billing-ui

OpenRails billing in the browser: purchase, customer account billing, and
staff administration (`@openrails/billing-ui/admin`), inside your app. Card
data is tokenized in the PSP's own fields (Collect.js, Stripe Elements) and
never enters your app. How it fits an integration: the [client guide](https://github.com/open-rails/openrails/blob/master/docs/client.md#invoices-and-checkout).

| Import | Contents |
|---|---|
| `@openrails/billing-ui/client` | the typed client for `/v1/me` and `BillingError`, framework-free |
| `@openrails/billing-ui/react` | `BillingProvider` and headless hooks, no styles |
| `@openrails/billing-ui/notifications` | lightweight `BillingNotification` renderer and customer notice helpers |
| `@openrails/billing-ui/wire` | generated wire types, error codes and currency scales |
| `@openrails/billing-ui` | the provider, styled purchase and account components, i18n |
| `@openrails/billing-ui/locales/*` | `en de es ja ko zh` |
| `@openrails/billing-ui/admin` | `AdminConsole`, `AdminShell`, `BillingAdmin`, `BillingAdminProvider`, `BillingAdminPages`, `BillingNotifications`, `BillingCustomerSummary`, `useHistoryNavigation`, and helpers |
| `@openrails/billing-ui/admin/styles.css` | scoped admin stylesheet (`.orba`) |

Each OpenRails release `vX.Y.Z` publishes `@openrails/billing-ui@X.Y.Z` with
provenance; pin the exact version: `pnpm add @openrails/billing-ui@X.Y.Z`.
Supports React 18 and 19 (`>=18 <20`); the `./admin` subpath additionally
requires `@tanstack/react-query` (`>=5 <6`, optional peer dependency).
Customer-only imports tree-shake out `./admin` and its charting/table
dependencies completely.

## The client

```tsx
import { BillingProvider, createBillingClient } from "@openrails/billing-ui"

// Embedded: your app's own mount, with your auth's fetch (auth-ui's authFetch
// attaches the DPoP-bound token and its proof, and retries once after a refresh).
const billing = createBillingClient({ baseUrl: "/billing/v1", fetch: auth.authFetch })

<BillingProvider client={billing} appearance={{ theme: "auto" }}>
  <App />
</BillingProvider>
```

Standalone or hosted, the browser calls the billing API with a short
`openrails:self` token your backend mints. `tokenSource` keeps it in memory
only, fetches the next one `skew` seconds (60) before expiry with one request
however many calls wait, and resends a call answered 401 `credential_expired` once:

```ts
const billing = createBillingClient({
  baseUrl: "https://billing.example/v1",
  getToken: tokenSource({
    fetchToken: async () => {
      const { assertion } = await (await fetch("/api/billing/assertion", { method: "POST" })).json()
      return redeemAssertion({ tokenEndpoint: "https://billing.example/oauth2/token", assertion })
    },
  }),
})
```

A `fetch` that adds a DPoP proof (auth-ui's `dpopFetch`) binds the token to the
browser's key. Requests omit credentials; any origin may call.

If your app can switch signed-in accounts without a full page reload, pass a non-secret `sessionKey` (for example `sessionKey={user?.id ?? null}`, or key the provider itself with `key={user?.id ?? "signed-out"}`) on `<BillingProvider>` so cached session secrets, resource versions, and mounted hook state reset cleanly when the active customer changes:

```tsx
<BillingProvider sessionKey={user?.id ?? null} fetchClientSecret={fetchBillingSecret}>
  <App />
</BillingProvider>
```

## Buying

The browser never reads the catalog: your server reads the products it sells
(Go `Catalog.ListProducts`) and puts them, priced as a buyer sees them
(`billing.BuyerPrices`), in its own page.

```tsx
<BuyButton price={course.prices[0]} signedIn={signedIn}
  onSignInRequired={openSignIn} onPaid={() => navigate("/courses/css-101")} />
<ProductList products={products} signedIn={signedIn}
  onSignInRequired={openSignIn} onPaid={() => navigate("/courses/css-101")} />
```

- A button creates the signed-in customer's checkout session and pays it in a dialog. On a registered merchant origin, it frames the session's `pay_url` with `<EmbeddedPayment>`. OpenRails can reuse an open checkout with the same lines.
- `onPaid` receives the completed session, including its `invoice_id`. Grant access from your server's entitlement check or the `invoice.paid` event.
- `<CheckoutPayment sessionId>` pays a session using the same form as `InvoicePayment`. Pass `session` to show the result of a prior read or creation.
- `<InvoicePayment invoiceId>` pays an invoice your server created (`Invoices.Create`): saved cards, a new card, a hosted page, a Solana wallet, Apple and Google Pay through Stripe. `onSettled` follows completion. `returnUrl` must be on one of your app's return origins. Pass `invoice` when your page already read it: the form shows at once instead of reading it again.
- Saved cards pay by reference on any PSP. A new card on a `card_entry: server` PSP means raw card numbers in your page (PCI SAQ D / SAQ A-EP), so it is offered only with `serverCardEntry` on `SavePaymentMethod`, `PaymentMethodsPanel`, `SubscriptionsPanel` or `AccountBilling`; by default new cards use tokenized and hosted flows only (SAQ A). Invoices and checkouts take tokens only.
- A rail's next step comes from the bill or checkout's `payment.next_action`. It can be `redirect_to_url`
  (top window), `solana_pay` (a QR code or wallet link) or `authenticate` (the
  bank's challenge, in the page). In the EEA and UK a new card is kept only with
  `reusable: true`, the customer's own opt-in.
- Saved payment methods report `reusable` for one-click buys and `default_eligible` when making the card a default would be accepted.
- A card the customer pays with becomes their default card. When they have a default and pay with another card, the form offers an unticked "Keep … as my default card" checkbox; ticked, the payment sends `keep_default: true`.
- Fallback PSPs are configured server-side in the merchant's
  `checkout.fallbacks` (e.g. `{ ccbill: { for: ["nmi-main"], after_failures: 2 } }`).
  OpenRails withholds a fallback PSP from `payment_options` while its primaries
  are offered and have fewer failed attempts than `after_failures`, then
  surfaces it marked `fallback: true` so the payment form offers it under
  "Card payment isn't working?".
- A `customer_amount` price takes the buyer's `amount`: validate and normalize it with
  `parseAmount(text, currency.decimals)` and check the price's bounds with
  `compareDecimals`. `<Cart>` shows the customer's draft checkout session, their cart, and freezes it into the checkout it pays or hands to a host through `onCheckout`; hosts fill it with `client.setDraftLine`.

The form's fields, autofill and exact money rules: [payment form
contract](docs/payment-form-contract.md).

## Account billing

```tsx
<AccountBilling plansHref="/plans"
  sendSolanaTransaction={(tx) => wallet.signAndSend(tx)} />
```

`AccountBilling` stacks `SubscriptionsPanel` (cancel, resume, change card,
change plan), `PaymentMethodsPanel`, `PaymentHistory` and, with `usageCurrency`,
`UsagePanel`; `RenewalPrompt` invites a customer whose subscriptions all ended
back to `plansHref`. `UsagePanel` charts the customer's usage by hour, day, week
or month in a zone it picks (the browser's by default), from
`client.getUsageSeries`; it loads its chart only where it is shown. The hooks
(`useSubscriptions`, `useChangeOptions`, `usePaymentMethods`, `usePayments`,
`useUsageSeries`) resolve to `null` or a `BillingError`, never throwing.

- **Configuration.** The panels read `GET /v1/config` and `GET /v1/me/config`
  once per provider (`useConfig()`, `useCustomerConfig()`). A page your server
  renders can pass both as `config` and `customerConfig` (Go:
  `Engine.PublicConfig`, `Engine.CustomerConfig`), so nothing is fetched to load.
- **Plan changes.** `changeSubscription(id, { priceId?, quantity?, idempotencyKey })`
  is a money write: mint one key per attempt and reuse it until the change
  resolves. More seats and upgrades charge now; fewer and downgrades apply at
  the next renewal. `authenticateChange` runs a card challenge in the page;
  Solana changes sign in the wallet (`signWalletAction`).
- **Money and periods** are exact: amounts are major-unit decimal strings
  validated against OpenRails' currency registry precision (`formatAmount`),
  and 720 hours reads "every 30 days", never "monthly".
- **Words and styles.** English is complete and the fallback; pass `language`
  (e.g. `"ja"`, `"zh-CN"`) to `BillingProvider` or `BillingNotification` to
  lazily load built-in translations with automatic English fallback on load
  error (`loadBillingMessages` / `useBillingMessages` expose the same loader),
  `messages` layers overrides on top, and `t` lets your i18n win. Styles are
  scoped under `.orck`; `appearance.theme` is `light`, `dark`, `auto` or
  `inherit` (your shadcn tokens).
- **Notifications.** The inbox's UI (User Intelligence's `@openrails/user-intelligence-ui`) owns the inbox; `BillingNotification` and `isBillingNotification` render OpenRails' customer notices (kind `openrails.<event type>`, never an operator's `openrails.incident`) through its `renderItem`. A payment problem, an ended membership and an applied downgrade get billing's own localized words, their facts read from the notice's keyed `fields` (`retry_status`, `next_attempt_at`, `ended_at`); any other notice shows its own `title` and `body`. The action is the notice's `recovery_action` field (update the card, resubscribe, authenticate, contact support), linked to the URL you pass in `actions`, else your `manage_billing` URL, else the notice's own `link`. `billingNotificationContent` and `billingNotificationField` read a notice's data yourself.
- **Why they left.** The cancel dialog asks no reason and OpenRails stores none. To ask, your app composes User Intelligence's `FeedbackBox` itself, here after the cancel (`BillingProvider`'s `onChange` names it):

```tsx
const [left, setLeft] = useState<string | null>(null)
<BillingProvider client={billing} onChange={(c) => c.type === "subscription.canceled" && setLeft(c.subscriptionId)}>
  <AccountBilling />
</BillingProvider>
{left && <FeedbackBox key={left} client={inbox} prompt="cancellation"
  subject={{ system: "openrails", type: "subscription", id: left }} onSubmitted={() => setLeft(null)} />}
```

## Staff administration

Staff administration (`AdminConsole`, `AdminShell`, `BillingAdmin`, `BillingCustomerSummary`, and their helpers) ships under the tree-shakeable `@openrails/billing-ui/admin` subpath export with its isolated `.orba` stylesheet at `@openrails/billing-ui/admin/styles.css`. Requires `@tanstack/react-query` (`>=5 <6`).

### Quick drop-in (`<BillingAdmin />`)

Mount `<BillingAdmin />` directly at your billing route. By default (`navigationChrome="bar"`), it renders a compact built-in billing navigation bar (permission-filtered section links, active-section sub-navigation, and the `<BillingNotifications />` incident bell) above the active billing page:

```tsx
import { BillingAdmin } from "@openrails/billing-ui/admin"
import "@openrails/billing-ui/admin/styles.css"

<BillingAdmin
  baseUrl="/billing/v1"
  auth={auth}
  basePath="/admin/billing"
  navigation={{ pathname, search, navigate }}
  appearance={{ theme: "inherit" }}
/>
```

Pass `navigationChrome="none"` if you want `<BillingAdmin />` to render `<BillingAdminPages />` content-only.

### Unified multi-domain host shell

When composing billing alongside other admin domains (such as ContentKit or AuthKit) in `<AdminShell>` or your own custom sidebar, lift `<BillingAdminProvider>` above your shell so navigation and notifications live in the host shell while `<BillingAdminPages />` stays strictly content-only:

```tsx
import {
  AdminShell,
  BillingAdminPages,
  BillingAdminProvider,
  BillingNotifications,
  useBillingNav,
  type BillingAdminNavigation,
} from "@openrails/billing-ui/admin"
import "@openrails/billing-ui/admin/styles.css"

function HostShell({ navigation }: { navigation: BillingAdminNavigation }) {
  const billing = useBillingNav()
  const sections = billing
    ? [
        { label: "Billing", items: billing.items },
        { label: "Settings", items: [billing.settings] },
      ]
    : []
  return (
    <AdminShell
      navigation={navigation}
      sections={sections}
      loading={!billing}
      actions={<BillingNotifications />}
    >
      <BillingAdminPages />
    </AdminShell>
  )
}

<BillingAdminProvider
  baseUrl="/billing/v1"
  auth={auth}
  basePath="/admin/billing"
  navigation={navigation}
  appearance={{ theme: "inherit" }}
>
  <HostShell navigation={navigation} />
</BillingAdminProvider>
```

`billingNav(access, basePath)` returns the same permission-filtered item list for custom shells rendered outside `<BillingAdminProvider>`.

### `AdminConsole`

`AdminConsole` composes `AdminShell` and billing administration without coupling to any specific auth library. Pass your authenticated `auth` transport, optional `session` / `account` / `renderSignIn` controls, and an optional `accounts` section (for example AuthKit's `<AuthAdmin>` or your own user directory):

```tsx
import { AdminConsole } from "@openrails/billing-ui/admin"
import "@openrails/billing-ui/admin/styles.css"

<AdminConsole
  billingBaseUrl="/billing/v1"
  auth={{ authFetch }}
  merchant={merchant}
  basePath="/admin"
  session={{ status: session.status }}
  account={{ name: user.email, onSignOut: signOut }}
  renderSignIn={() => <YourSignIn />}
/>
```

- `auth` supplies `authFetch` (and `resourceFetch` with `exchange`); components store no tokens. Each page shows only to whoever holds its permission (`GET /v1/access`); the API enforces every request.
- `merchant` fixes the merchant; `AdminShell`'s `merchants` and `onMerchantChange` switch it. `settingsTabs`, `customerPanels`, and `userHref` add your content.
- Keep each prop the same object while it holds (memoize `navigation` and callbacks): a new reference re-renders every billing page.
- `useBillingAdminAccess` reads the staff member's access for your navigation; pass what it read as `access` so the console opens without reading it again.
- `BillingCustomerSummary` previews a customer's billing on your page; `billingConfirmWarnings` and `loadBillingConfirmWarnings` word a ban or deletion warning (neither cancels subscriptions).

## Developing

`pnpm critical:build` builds the package (buyer + `./admin`) and checks the browser driver types;
`pnpm critical:static` runs type, lint, packed-artifact, bundle-isolation, and admin unit checks;
`pnpm contract:check` fails when the generated wire types under
`src/client/generated` are stale (`pnpm contract` regenerates them with
OpenRails' contracts). Browser behaviour runs in OpenRails' critical suite.
`src/components/ui` is shadcn (`base-vega`, zinc; see `components.json`).

## License

MIT; see [LICENSE](LICENSE). Only the browser UI package (`@openrails/billing-ui`) is MIT: the rest of the OpenRails repository is under the Elastic License 2.0 (ELv2).
